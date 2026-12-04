import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/alerts/domain/alert_prefs.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/sftp/data/dart_ssh_sftp_repository.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/data/native_tunn_dial.dart';
import 'package:conduit/features/terminal/data/ssh_client_factory.dart';
import 'package:conduit/features/terminal/data/ssh_error_formatter.dart';
import 'package:conduit/features/terminal/data/tunn_ctrl_client.dart';
import 'package:conduit/features/terminal/domain/conversation.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_session_push.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';

class DartSshTerminalRepository implements SshTerminalRepository {
  const DartSshTerminalRepository({this.resolveBastionHost});

  final BastionHostResolver? resolveBastionHost;
  SshClientFactory get _clientFactory => SshClientFactory(
    resolveBastionHost: resolveBastionHost,
  );

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
  }) async {
    SSHClient? client;
    try {
      client = await _clientFactory.connect(host);

      final shell = await client.shell(
        pty: SSHPtyConfig(width: columns, height: rows),
      );

      // A session opened over the embedded dial bridge exposes its live route
      // through the socket; any other transport has none.
      final socket = client.socket;
      return DartSshTerminalSession(
        client: client,
        shell: shell,
        tunnelRoute: socket is TunnDialSocket ? socket.route : null,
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
    implements SshTerminalSession, SshSessionAux, SshSessionPush {
  DartSshTerminalSession({
    required this.client,
    required this.shell,
    this.tunnelRoute,
  }) {
    shell.done.then(
      (_) => _shellEnded = true,
      onError: (_) => _shellEnded = true,
    );
  }

  final SSHClient client;
  final SSHSession shell;

  @override
  final ValueListenable<TunnelRoute?>? tunnelRoute;

  bool _closed = false;
  bool _shellEnded = false;
  TunnCtrlClient? _ctrlClient;
  Future<TunnCtrlClient?>? _ctrlOpening;
  // A node too old to accept `tunn.ctrl:0` rejects the forward; remember that
  // so the status bar polls stop asking instead of spamming forwardLocal.
  bool _ctrlUnsupported = false;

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
  Future<TermState?> fetchState() async => (await _ctrl())?.fetchState();

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? harness,
  }) async => (await _ctrl())?.tabAction(
    action,
    id: id,
    workspace: workspace,
    harness: harness,
  );

  @override
  Future<ConversationSnapshot?> fetchConversation({
    String? tabId,
    String? cursor,
    String? sessionId,
  }) async => (await _ctrl())?.fetchConversation(
    tabId: tabId,
    cursor: cursor,
    sessionId: sessionId,
  );

  @override
  Future<ConversationSendResult> sendConversationPrompt(
    String text, {
    String? tabId,
  }) async {
    final ctrl = await _ctrl();
    if (ctrl == null) {
      return const ConversationSendResult.refused(
        'This node does not support chat.',
      );
    }
    return ctrl.sendConversationPrompt(text, tabId: tabId);
  }

  @override
  Future<bool> registerPush(String token, AlertPrefs prefs) async {
    final ctrl = await _ctrl();
    if (ctrl == null) {
      return false;
    }
    return ctrl.registerPush(token, prefs);
  }

  @override
  Future<bool> sendHeartbeat({
    required String? watching,
    required bool visible,
  }) async {
    final ctrl = await _ctrl();
    if (ctrl == null) {
      return false;
    }
    return ctrl.sendHeartbeat(watching: watching, visible: visible);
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

    final sftp = await client.sftp();
    // Shared with the terminal: closing it must not tear down the terminal's
    // own SSH connection.
    return DartSshSftpSession(client: client, sftp: sftp, closeClient: false);
  }

  /// The lazily-opened control channel, or null when the node does not support
  /// it. Opening is attempted once; a failure is remembered for the session.
  Future<TunnCtrlClient?> _ctrl() {
    if (_closed || _ctrlUnsupported) {
      return Future<TunnCtrlClient?>.value();
    }
    final existing = _ctrlClient;
    if (existing != null) {
      return Future<TunnCtrlClient?>.value(existing);
    }
    return _ctrlOpening ??= _openCtrl().whenComplete(() {
      _ctrlOpening = null;
    });
  }

  Future<TunnCtrlClient?> _openCtrl() async {
    try {
      final channel = await client.forwardLocal('tunn.ctrl', 0);
      if (_closed) {
        unawaited(channel.close());
        return null;
      }
      final created = TunnCtrlClient(SshForwardChannelTransport(channel));
      _ctrlClient = created;
      return created;
    } catch (_) {
      // Older nodes reject the direct-tcpip target; degrade silently.
      _ctrlUnsupported = true;
      return null;
    }
  }

  @override
  Future<void> close() async {
    if (_closed) {
      return;
    }

    _closed = true;
    final ctrl = _ctrlClient;
    _ctrlClient = null;
    if (ctrl != null) {
      unawaited(ctrl.close());
    }
    shell.close();
    client.close();
    await client.done;
  }
}
