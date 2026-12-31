import 'dart:async';
import 'dart:ffi';
import 'dart:isolate';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/native/tunn_ffi_isolate_ops.dart';
import 'package:tunn_app/core/native/tunn_ssh_backend.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';
import 'package:tunn_app/core/ssh/tunn_ssh_protocol.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/data/tunn_ctrl_client.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/roaming_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

/// Opens an independent shared [SftpSession] on an already-connected Go SSH
/// session handle [sessionId] without taking ownership of [sessionId].
typedef NativeSharedSftpOpener = Future<SftpSession> Function(int sessionId);

/// [SshTerminalRepository] backed by `cmd/libtunn`'s Go inner-SSH engine.
class NativeSshTerminalRepository implements SshTerminalRepository {
  NativeSshTerminalRepository(
    this._backend, {
    this.openSharedSftp,
    this.eventSink,
    this.onStatusRoute,
    Pointer<Void>? dartApi,
    @visibleForTesting ReceivePort Function()? createReceivePort,
    @visibleForTesting Duration? connectTimeoutSafetyBuffer,
  }) : _dartApi = dartApi ?? NativeApi.initializeApiDLData,
       _createReceivePort = createReceivePort ?? ReceivePort.new,
       _connectTimeoutSafetyBuffer =
           connectTimeoutSafetyBuffer ?? const Duration(seconds: 2);

  final TunnSshBackend? _backend;
  final NativeSharedSftpOpener? openSharedSftp;
  final TerminalEventSink? eventSink;
  final void Function(TunnelRoute route)? onStatusRoute;
  final Pointer<Void> _dartApi;
  final ReceivePort Function() _createReceivePort;
  final Duration _connectTimeoutSafetyBuffer;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  }) async {
    final backend = _backend;
    if (backend == null) {
      throw AppFailure(
        'Could not connect to ${host.host}:${host.port}.',
        'The embedded tunn SSH engine is unavailable.',
      );
    }

    final req = buildSshConnectRequest(
      host,
      mode: 'terminal',
      cols: columns,
      rows: rows,
      initialTabId: initialTabId,
      keepSize: keepSize,
    );

    if (req.keySpec.trim().isEmpty) {
      throw AppFailure(
        'Could not connect to ${host.host}:${host.port}.',
        'No tunn.sh identity key is available to dial with.',
      );
    }

    final receivePort = _createReceivePort();
    int? sessionId;
    final route = ValueNotifier<TunnelRoute?>(null);
    final stdoutController = StreamController<Uint8List>();
    final stderrController = StreamController<Uint8List>();
    final doneCompleter = Completer<void>();
    doneCompleter.future.ignore();
    final readyCompleter = Completer<TunnSshReadyEvent>();
    var remoteClosed = false;
    var closed = false;
    StreamSubscription<dynamic>? portSub;

    void handleMessage(dynamic message) {
      if (message is Uint8List) {
        if (message.isNotEmpty && !stdoutController.isClosed) {
          stdoutController.add(message);
        }
        return;
      }
      if (message is! String) return;
      final event = parseTunnSshEvent(message);
      switch (event) {
        case TunnSshStatusEvent(route: final nextRoute):
          if (nextRoute != null && nextRoute != route.value) {
            route.value = nextRoute;
            onStatusRoute?.call(nextRoute);
          }
        case TunnSshReadyEvent():
          if (!readyCompleter.isCompleted) {
            readyCompleter.complete(event);
          }
        case TunnSshStderrEvent(:final bytes):
          if (bytes.isNotEmpty && !stderrController.isClosed) {
            stderrController.add(bytes);
          }
        case TunnSshClosedEvent(:final error, :final code):
          remoteClosed = true;
          final wasReady = readyCompleter.isCompleted;
          if (!wasReady) {
            readyCompleter.completeError(
              TunnSshException(
                code: code ?? 'transport_closed',
                message: error ?? 'SSH session closed before becoming ready.',
              ),
            );
          }
          final sub = portSub;
          portSub = null;
          if (sub != null) {
            unawaited(sub.cancel());
          }
          receivePort.close();
          if (!stdoutController.isClosed) {
            unawaited(stdoutController.close());
          }
          if (!stderrController.isClosed) {
            unawaited(stderrController.close());
          }
          if (!doneCompleter.isCompleted) {
            if (wasReady && !closed && error != null && error.isNotEmpty) {
              doneCompleter.completeError(
                TunnSshException(
                  code: code ?? 'transport_closed',
                  message: error,
                ),
              );
            } else {
              doneCompleter.complete();
            }
          }
        case null:
          break;
      }
    }

    portSub = receivePort.listen(handleMessage);

    try {
      final reply = backend.connect(
        requestJson: req.toJsonString(),
        dartPort: receivePort.sendPort.nativePort,
        dartApi: _dartApi,
      );
      sessionId = parseTunnSshConnect(reply);

      final dartTimeout =
          Duration(seconds: host.connectionTimeoutSeconds) +
          _connectTimeoutSafetyBuffer;
      final ready = await readyCompleter.future.timeout(
        dartTimeout,
        onTimeout: () {
          throw const TunnSshException(
            code: 'timeout',
            message: 'Timed out waiting for SSH session to become ready.',
          );
        },
      );

      return NativeSshTerminalSession._(
        backend: backend,
        sessionId: sessionId,
        receivePort: receivePort,
        portSub: portSub,
        stdoutController: stdoutController,
        stderrController: stderrController,
        doneCompleter: doneCompleter,
        route: route,
        isRemoteClosed: () => remoteClosed,
        onLocalClose: () => closed = true,
        openSharedSftp: openSharedSftp,
        eventSink: eventSink,
        initialTabAccepted: ready.initialTabAccepted,
        dartApi: _dartApi,
        createReceivePort: _createReceivePort,
      );
    } catch (error) {
      closed = true;
      if (sessionId != null) {
        try {
          backend.close(sessionId);
        } catch (_) {}
      }
      final sub = portSub;
      portSub = null;
      if (sub != null) {
        unawaited(sub.cancel());
      }
      receivePort.close();
      if (!stdoutController.isClosed) {
        unawaited(stdoutController.close());
      }
      if (!stderrController.isClosed) {
        unawaited(stderrController.close());
      }
      if (!doneCompleter.isCompleted) {
        doneCompleter.complete();
      }
      route.dispose();
      throw AppFailure(
        'Could not connect to ${host.host}:${host.port}.',
        describeSshConnectionError(error),
      );
    }
  }
}

class NativeSshTerminalSession
    implements
        SshTerminalSession,
        SshSessionAux,
        InitialTabAwareSession,
        RoamingTerminalSession {
  NativeSshTerminalSession._({
    required this._backend,
    required this._sessionId,
    required this._receivePort,
    required this._portSub,
    required this._stdoutController,
    required this._stderrController,
    required this._doneCompleter,
    required this._route,
    required this._isRemoteClosed,
    required this._onLocalClose,
    this._openSharedSftp,
    this._eventSink,
    required this.initialTabAccepted,
    required this._dartApi,
    required this._createReceivePort,
  });

  final TunnSshBackend _backend;
  final int _sessionId;
  final ReceivePort _receivePort;
  StreamSubscription<dynamic>? _portSub;
  final StreamController<Uint8List> _stdoutController;
  final StreamController<Uint8List> _stderrController;
  final Completer<void> _doneCompleter;
  final ValueNotifier<TunnelRoute?> _route;
  final bool Function() _isRemoteClosed;
  final VoidCallback _onLocalClose;
  final NativeSharedSftpOpener? _openSharedSftp;
  final TerminalEventSink? _eventSink;
  final Pointer<Void> _dartApi;
  final ReceivePort Function() _createReceivePort;

  @override
  final bool initialTabAccepted;

  bool _closed = false;

  late final TunnCtrlChannel _ctrlChannel = TunnCtrlChannel(
    openTransport: () => NativeCtrlTransport.open(
      backend: _backend,
      sessionId: _sessionId,
      dartApi: _dartApi,
      createReceivePort: _createReceivePort,
    ),
    eventSink: _eventSink,
  );

  /// The Go `tunn_ssh` numeric session handle.
  int get sessionId => _sessionId;

  @override
  ValueListenable<TunnelRoute?> get tunnelRoute => _route;

  @override
  bool get isAlive => !_closed && !_isRemoteClosed();

  @override
  Stream<List<int>> get stdout => _stdoutController.stream;

  @override
  Stream<List<int>> get stderr => _stderrController.stream;

  @override
  Future<void> get done => _doneCompleter.future;

  @override
  Future<void> send(List<int> data) async {
    if (_closed || _isRemoteClosed()) {
      throw const AppFailure('The SSH session is closed.');
    }
    if (data.isEmpty) return;
    final bytes = data is Uint8List ? data : Uint8List.fromList(data);
    final rc = _backend.write(_sessionId, bytes);
    if (rc == -1) {
      throw const AppFailure('The SSH session is closed.');
    }
    if (rc == -2) {
      throw const AppFailure('The SSH write buffer is full.');
    }
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {
    if (_closed || _isRemoteClosed()) return;
    _backend.resize(_sessionId, columns, rows, pixelWidth, pixelHeight);
  }

  @override
  Future<TermState?> fetchState() async =>
      _closed ? null : _ctrlChannel.fetchState();

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) async => _closed
      ? null
      : _ctrlChannel.tabAction(
          action,
          id: id,
          cwd: cwd,
          harness: harness,
          prompt: prompt,
          workspace: workspace,
        );

  @override
  Future<void> focus() async {
    if (_closed) return;
    await _ctrlChannel.focus();
  }

  @override
  Future<void> blur() async {
    if (_closed) return;
    await _ctrlChannel.blur();
  }

  @override
  Future<void> releaseSize() async {
    if (_closed) return;
    await _ctrlChannel.releaseSize();
  }

  @override
  void resetCtrlBackoff() {
    if (_closed) return;
    _ctrlChannel.resetBackoff();
  }

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async {
    if (_closed || _isRemoteClosed()) {
      throw const AppFailure('The SSH session is closed.');
    }
    final reply = await sshExecOffUiThread(
      _backend,
      sessionId: _sessionId,
      command: command,
      timeoutMs: timeout.inMilliseconds,
    );
    final parsed = parseTunnSshExec(reply);
    return ExecOutput(
      stdout: parsed.stdout,
      stderr: parsed.stderr,
      exitCode: parsed.exitCode,
    );
  }

  @override
  Future<SftpSession> openSftp() async {
    if (_closed || _isRemoteClosed()) {
      throw const AppFailure('The SSH session is closed.');
    }
    final openShared = _openSharedSftp;
    if (openShared == null) {
      throw const AppFailure('Shared SFTP is not configured for this session.');
    }
    return openShared(_sessionId);
  }

  @override
  Future<void> rehome() async {
    if (_closed || _isRemoteClosed()) return;
    _backend.probe(_sessionId);
  }

  @override
  Future<void> close() async {
    if (_closed) return;
    _closed = true;
    _onLocalClose();
    unawaited(_ctrlChannel.close());
    final sub = _portSub;
    _portSub = null;
    if (sub != null) {
      unawaited(sub.cancel());
    }
    _receivePort.close();
    if (!_stdoutController.isClosed) {
      unawaited(_stdoutController.close());
    }
    if (!_stderrController.isClosed) {
      unawaited(_stderrController.close());
    }
    if (!_doneCompleter.isCompleted) {
      _doneCompleter.complete();
    }
    _backend.close(_sessionId);
    _route.dispose();
  }
}
