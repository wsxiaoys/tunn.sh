import 'dart:async';
import 'dart:ffi';
import 'dart:isolate';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_relay_exec.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';

/// The embedded-transport [TunnDial]: it starts an in-process Go dial session
/// backed directly by a `Dart_Port` (`ReceivePort`) for Go → Dart bytes and
/// pushed status/close events, plus `tunn_dial_write` for Dart → Go bytes.
///
/// No `127.0.0.1` loopback TCP socket exists between Flutter and Go, so iOS
/// suspending the app cannot sever the local hop and tear down the underlying
/// Eternal Terminal (`internal/x/link/internal/resume`) session.
class NativeTunnDial implements TunnDial {
  NativeTunnDial(
    this._backend, {
    this.user = defaultRelayUsername,
    Pointer<Void>? dartApi,
    @visibleForTesting this._createRoute,
    @visibleForTesting ReceivePort Function()? createReceivePort,
  }) : _dartApi = dartApi ?? NativeApi.initializeApiDLData,
       _createReceivePort = createReceivePort ?? ReceivePort.new;

  final TunnDialBackend _backend;
  final Pointer<Void> _dartApi;
  final ValueNotifier<TunnelRoute?> Function()? _createRoute;
  final ReceivePort Function() _createReceivePort;

  /// The ssh username the relay expects; tunn.sh authorizes by public key and
  /// ignores it, but the client wants a non-empty one.
  final String user;

  @override
  Future<SSHSocket> connect(
    TunnDialTarget target, {
    required String keyPem,
    required Duration timeout,
  }) async {
    if (keyPem.trim().isEmpty) {
      throw const AppFailure(
        'No tunn.sh identity key is available to dial with.',
      );
    }
    final receivePort = _createReceivePort();
    final int sessionId;
    try {
      final reply = _backend.start(
        relay: target.relayAddress,
        target: target.target,
        port: '${target.port}',
        user: user,
        keyPem: keyPem,
        relayHostKey: target.relayHostKey,
        room: target.room,
        dartPort: receivePort.sendPort.nativePort,
        dartApi: _dartApi,
      );
      sessionId = parseTunnDialStart(reply);
    } catch (error) {
      receivePort.close();
      if (error is AppFailure) {
        rethrow;
      }
      throw AppFailure(
        'Could not open the tunn.sh direct link to ${target.target}.',
        error,
      );
    }
    final route = _createRoute?.call() ?? ValueNotifier<TunnelRoute?>(null);
    return TunnDialSocket(
      receivePort: receivePort,
      write: (bytes) => _backend.write(sessionId, bytes),
      stop: () => _backend.stop(sessionId),
      probe: () => _backend.probe(sessionId),
      route: route,
    );
  }
}

/// An in-process FFI [SSHSocket] backed by a Go `dialbridge.Session`:
///
/// - Go → Dart bytes arrive as `Uint8List` on `receivePort` and feed a
///   single-subscription [StreamController] (buffering early SSH banner bytes
///   pushed before `dartssh2` attaches its listener).
/// - Go → Dart control messages arrive as `String` JSON events on the same
///   port (`{"event":"status",...}` updates [route] immediately;
///   `{"event":"closed",...}` closes the stream and completes [done]).
/// - Dart → Go bytes flow synchronously without blocking through `write`
///   (`tunn_dial_write`).
class TunnDialSocket implements SSHSocket {
  TunnDialSocket({
    required this._receivePort,
    required this._write,
    required this.stop,
    required this._route,
    this._probe,
    this.onClose,
  }) {
    _sink = _TunnDialSink(this);
    _portSubscription = _receivePort.listen(_handlePortMessage);
  }

  final ReceivePort _receivePort;
  final int Function(Uint8List data) _write;
  final void Function() stop;
  final void Function()? _probe;
  final ValueNotifier<TunnelRoute?> _route;

  /// Called once when the socket is torn down locally via [close] or [destroy].
  final void Function()? onClose;

  final StreamController<Uint8List> _controller = StreamController<Uint8List>();
  final Completer<void> _done = Completer<void>();
  late final _TunnDialSink _sink;
  StreamSubscription<dynamic>? _portSubscription;

  bool _closed = false;
  bool _remoteClosed = false;
  bool _stopped = false;
  bool _disposed = false;
  String? _closeError;

  /// The live route and resume-link state pushed by the Go engine; updates in
  /// place on initial winner, link drop/reattach, and background path upgrades.
  /// Null until the race picks its first winner.
  ValueListenable<TunnelRoute?> get route => _route;

  /// Optional diagnostic error reported by the Go bridge's `{"event":"closed"}`
  /// event (or write-buffer overflow) when the session terminated with a
  /// failure.
  String? get closeError => _closeError;

  /// Triggers an immediate liveness probe of the underlying Go resume transport
  /// (and marks the UDP socket for rebinding on redial). No-op once closed or
  /// stopped.
  void probe() {
    if (_closed || _remoteClosed || _stopped) {
      return;
    }
    _probe?.call();
  }

  void _handlePortMessage(dynamic message) {
    if (_closed || _remoteClosed) {
      return;
    }
    if (message is Uint8List) {
      if (message.isNotEmpty && !_controller.isClosed) {
        _controller.add(message);
      }
      return;
    }
    if (message is String) {
      final event = parseTunnDialEvent(message);
      switch (event) {
        case TunnDialStatusEvent(:final route):
          if (route != null && !_disposed && route != _route.value) {
            _route.value = route;
          }
        case TunnDialClosedEvent(:final error):
          _closeError = error;
          _handleRemoteClosed();
        case null:
          break;
      }
    }
  }

  void _handleRemoteClosed() {
    if (_remoteClosed) {
      return;
    }
    _remoteClosed = true;
    _closeTransport();
  }

  void _handleWriteOverflow() {
    if (_closed || _remoteClosed) {
      return;
    }
    _closeError ??= 'dialbridge: write buffer full';
    _remoteClosed = true;
    _closeTransport();
    _stopOnce();
  }

  void _stopOnce() {
    if (_stopped) {
      return;
    }
    _stopped = true;
    stop();
  }

  void _closeTransport() {
    final sub = _portSubscription;
    _portSubscription = null;
    if (sub != null) {
      unawaited(sub.cancel());
    }
    _receivePort.close();
    _sink._forceClose();
    if (!_controller.isClosed) {
      unawaited(_controller.close());
    }
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  void _disposeRoute() {
    if (_disposed) {
      return;
    }
    _disposed = true;
    _route.dispose();
  }

  @override
  Stream<Uint8List> get stream => _controller.stream;

  @override
  StreamSink<List<int>> get sink => _sink;

  @override
  Future<void> get done => _done.future;

  @override
  Future<void> close() async {
    if (_closed) {
      return;
    }
    _closed = true;
    try {
      _closeTransport();
    } finally {
      _stopOnce();
      onClose?.call();
      _disposeRoute();
    }
  }

  @override
  void destroy() {
    if (_closed) {
      return;
    }
    _closed = true;
    try {
      _closeTransport();
    } finally {
      _stopOnce();
      onClose?.call();
      _disposeRoute();
    }
  }
}

class _TunnDialSink implements StreamSink<List<int>> {
  _TunnDialSink(this._socket);

  final TunnDialSocket _socket;
  final Completer<void> _done = Completer<void>();
  bool _closed = false;
  StreamSubscription<List<int>>? _activeSub;
  Completer<void>? _activeStreamCompleter;

  @override
  void add(List<int> event) {
    if (_closed || _socket._closed || _socket._remoteClosed) {
      return;
    }
    if (event.isEmpty) {
      return;
    }
    final bytes = event is Uint8List ? event : Uint8List.fromList(event);
    final rc = _socket._write(bytes);
    if (rc == -1) {
      // Session already closed on the Go side: stop further writes without
      // closing _receivePort so any unread tail chunks and {"event":"closed"}
      // already queued on the port still drain cleanly.
      _forceClose();
    } else if (rc == -2) {
      // Write buffer full means an encrypted SSH packet could not be enqueued;
      // tear down cleanly so dartssh2 does not wedge on a corrupted stream.
      _socket._handleWriteOverflow();
    }
  }

  @override
  void addError(Object error, [StackTrace? stackTrace]) {
    // SSHSocket's outbound sink carries raw SSH frames; swallow error injection
    // so callers tearing down a closed sink never crash the zone.
  }

  @override
  Future<void> addStream(Stream<List<int>> stream) async {
    if (_closed || _socket._closed || _socket._remoteClosed) {
      return;
    }
    final completer = Completer<void>();
    _activeStreamCompleter = completer;
    final sub = stream.listen(
      add,
      onError: addError,
      onDone: () {
        if (!completer.isCompleted) {
          completer.complete();
        }
      },
      cancelOnError: false,
    );
    _activeSub = sub;
    try {
      await completer.future;
    } finally {
      if (identical(_activeSub, sub)) {
        _activeSub = null;
      }
      if (identical(_activeStreamCompleter, completer)) {
        _activeStreamCompleter = null;
      }
      await sub.cancel();
    }
  }

  void _forceClose() {
    _closed = true;
    final sub = _activeSub;
    _activeSub = null;
    if (sub != null) {
      unawaited(sub.cancel());
    }
    final active = _activeStreamCompleter;
    _activeStreamCompleter = null;
    if (active != null && !active.isCompleted) {
      active.complete();
    }
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  Future<void> close() async {
    _forceClose();
    return _done.future;
  }

  @override
  Future<void> get done => _done.future;
}
