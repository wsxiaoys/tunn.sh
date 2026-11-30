import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/terminal/data/native_tunn_dial.dart';
import 'package:conduit/features/terminal/data/ssh_client_factory.dart';
import 'package:conduit/features/terminal/data/ssh_error_formatter.dart';
import 'package:conduit/features/terminal/domain/host_key_verifier.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';

class DartSshTerminalRepository implements SshTerminalRepository {
  const DartSshTerminalRepository(
    this._hostKeyVerifier, {
    this.resolveBastionHost,
  });

  final HostKeyVerifier _hostKeyVerifier;
  final BastionHostResolver? resolveBastionHost;
  SshClientFactory get _clientFactory => SshClientFactory(
    _hostKeyVerifier,
    resolveBastionHost: resolveBastionHost,
  );

  HostKeyVerifier get hostKeyVerifier => _hostKeyVerifier;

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

class DartSshTerminalSession implements SshTerminalSession {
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
  Future<void> close() async {
    if (_closed) {
      return;
    }

    _closed = true;
    shell.close();
    client.close();
    await client.done;
  }
}
