import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/ssh_client_factory.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/data/tunn_ctrl_client.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/roaming_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

/// Opens a shared [SftpSession] on an already-connected [SSHClient] without
/// taking ownership of [client].
typedef SharedSftpOpener = Future<SftpSession> Function(SSHClient client);

class DartSshTerminalRepository implements SshTerminalRepository {
  DartSshTerminalRepository({
    this.resolveBastionHost,
    this.tunnDial,
    this.hardwareKeyService,
    SshClientFactory? clientFactory,
    this.openSharedSftp,
    this.eventSink,
    @visibleForTesting this.connectClient,
  }) : _clientFactory =
           clientFactory ??
           SshClientFactory(
             resolveBastionHost: resolveBastionHost,
             tunnDial: tunnDial,
             hardwareKeyService: hardwareKeyService,
           );

  final BastionHostResolver? resolveBastionHost;
  final TunnDial? tunnDial;
  final HardwareKeyService? hardwareKeyService;
  final SshClientFactory _clientFactory;
  final SharedSftpOpener? openSharedSftp;
  final TerminalEventSink? eventSink;
  final Future<SSHClient> Function(RoomTarget host)? connectClient;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  }) async {
    SSHClient? client;
    try {
      final timeout = Duration(seconds: host.connectionTimeoutSeconds);
      client = await (connectClient?.call(host) ?? _clientFactory.connect(host));

      final ptyConfig = SSHPtyConfig(width: columns, height: rows);
      final trimmedTab = initialTabId?.trim();
      final hasInitialTab = trimmedTab != null && trimmedTab.isNotEmpty;

      SSHSession shell;
      var initialTabAccepted = false;
      if (hasInitialTab && keepSize) {
        try {
          shell = await client
              .shell(
                pty: ptyConfig,
                environment: {
                  'TUNN_INITIAL_TAB': trimmedTab,
                  'TUNN_KEEP_SIZE': '1',
                },
              )
              .timeout(timeout);
          initialTabAccepted = true;
        } on SSHChannelRequestError {
          // Older node may reject TUNN_KEEP_SIZE while still accepting
          // TUNN_INITIAL_TAB; retry with TUNN_INITIAL_TAB alone before falling
          // back to no env.
          try {
            shell = await client
                .shell(
                  pty: ptyConfig,
                  environment: {'TUNN_INITIAL_TAB': trimmedTab},
                )
                .timeout(timeout);
            initialTabAccepted = true;
          } on SSHChannelRequestError {
            shell = await client.shell(pty: ptyConfig).timeout(timeout);
            initialTabAccepted = false;
          }
        }
      } else if (hasInitialTab) {
        try {
          shell = await client
              .shell(
                pty: ptyConfig,
                environment: {'TUNN_INITIAL_TAB': trimmedTab},
              )
              .timeout(timeout);
          initialTabAccepted = true;
        } on SSHChannelRequestError {
          shell = await client.shell(pty: ptyConfig).timeout(timeout);
          initialTabAccepted = false;
        }
      } else if (keepSize) {
        try {
          shell = await client
              .shell(
                pty: ptyConfig,
                environment: const {'TUNN_KEEP_SIZE': '1'},
              )
              .timeout(timeout);
        } on SSHChannelRequestError {
          shell = await client.shell(pty: ptyConfig).timeout(timeout);
        }
      } else {
        shell = await client.shell(pty: ptyConfig).timeout(timeout);
      }

      // A session opened over the embedded dial bridge exposes its live route
      // and non-blocking liveness probe through the socket; any other
      // transport has none.
      final socket = client.socket;
      return DartSshTerminalSession(
        client: client,
        shell: shell,
        openSharedSftp: openSharedSftp,
        tunnelRoute: socket is TunnDialSocket ? socket.route : null,
        onRehome: socket is TunnDialSocket ? socket.probe : null,
        eventSink: eventSink,
        initialTabAccepted: initialTabAccepted,
      );
    } catch (error) {
      client?.close();
      throw AppFailure(
        'Could not connect to ${host.host}:${host.port}.',
        describeSshConnectionError(error),
      );
    }
  }
}

class DartSshTerminalSession
    implements
        SshTerminalSession,
        SshSessionAux,
        InitialTabAwareSession,
        RoamingTerminalSession {
  DartSshTerminalSession({
    required this.client,
    required this.shell,
    this._openSharedSftp,
    this.tunnelRoute,
    this._onRehome,
    this.eventSink,
    this.initialTabAccepted = false,
  }) {
    unawaited(
      shell.done.then(
        (_) => _shellEnded = true,
        onError: (_) => _shellEnded = true,
      ),
    );
  }

  final SSHClient client;
  final SSHSession shell;
  final SharedSftpOpener? _openSharedSftp;

  @override
  final ValueListenable<TunnelRoute?>? tunnelRoute;

  final VoidCallback? _onRehome;
  final TerminalEventSink? eventSink;

  @override
  final bool initialTabAccepted;

  bool _closed = false;
  bool _shellEnded = false;
  late final TunnCtrlChannel _ctrlChannel = TunnCtrlChannel(
    openTransport: () async =>
        SshForwardChannelTransport(await client.forwardLocal('tunn.ctrl', 0)),
    eventSink: eventSink,
  );

  @override
  bool get isAlive => !_closed && !client.isClosed && !_shellEnded;

  @override
  Stream<List<int>> get stdout => shell.stdout;

  @override
  Stream<List<int>> get stderr => shell.stderr;

  @override
  Future<void> get done => shell.done;

  @override
  Future<void> send(List<int> data) async {
    if (_closed) {
      throw const AppFailure('The SSH session is closed.');
    }

    shell.write(Uint8List.fromList(data));
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {
    if (_closed) {
      return;
    }

    shell.resizeTerminal(columns, rows, pixelWidth, pixelHeight);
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
    if (_closed) {
      return;
    }
    await _ctrlChannel.focus();
  }

  @override
  Future<void> blur() async {
    if (_closed) {
      return;
    }
    await _ctrlChannel.blur();
  }

  @override
  Future<void> releaseSize() async {
    if (_closed) {
      return;
    }
    await _ctrlChannel.releaseSize();
  }

  @override
  void resetCtrlBackoff() {
    if (_closed) {
      return;
    }
    _ctrlChannel.resetBackoff();
  }

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async {
    if (_closed) {
      throw const AppFailure('The SSH session is closed.');
    }

    final session = await client.execute(command);
    final stdout = BytesBuilder(copy: false);
    final stderr = BytesBuilder(copy: false);
    // Subscribe before awaiting `done` so a non-broadcast channel buffers its
    // output until the stream is drained below.
    final stdoutDone = session.stdout.forEach(stdout.add);
    final stderrDone = session.stderr.forEach(stderr.add);

    var timedOut = false;
    try {
      await session.done.timeout(timeout);
    } on TimeoutException {
      timedOut = true;
      session.close();
    }
    await Future.wait<void>(
      [stdoutDone, stderrDone],
    ).catchError((Object _) => <void>[]);

    return ExecOutput(
      stdout: utf8.decode(stdout.takeBytes(), allowMalformed: true),
      stderr: utf8.decode(stderr.takeBytes(), allowMalformed: true),
      // A channel closed without reporting an exit status (e.g. after the
      // timeout above) reports -1 rather than throwing.
      exitCode: timedOut ? -1 : (session.exitCode ?? -1),
    );
  }

  @override
  Future<SftpSession> openSftp() async {
    if (_closed) {
      throw const AppFailure('The SSH session is closed.');
    }

    final openShared = _openSharedSftp;
    if (openShared == null) {
      throw const AppFailure('Shared SFTP is not configured for this session.');
    }
    return openShared(client);
  }

  @override
  Future<void> rehome() async {
    if (_closed) {
      return;
    }
    _onRehome?.call();
  }

  @override
  Future<void> close() async {
    if (_closed) {
      return;
    }

    _closed = true;
    unawaited(_ctrlChannel.close());
    shell.close();
    client.close();
    await client.done;
  }
}
