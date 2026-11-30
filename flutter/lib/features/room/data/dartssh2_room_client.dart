import 'dart:convert';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/room/domain/room_client.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/terminal/data/ssh_error_formatter.dart';
import 'package:conduit/features/terminal/data/ssh_fingerprint.dart';
import 'package:conduit/features/terminal/data/tcp_ssh_socket.dart';
import 'package:conduit/features/terminal/domain/host_key_verifier.dart';
import 'package:dartssh2/dartssh2.dart';

/// The relay's SSH username. tunn.sh authenticates callers by public key and
/// ignores the username, but dartssh2 wants a non-empty one.
const _relayUsername = 'tunn.sh';

/// Runs `ssh tunn.sh info --json` over a real SSH session to the relay and
/// returns the parsed room. The same identity key (and host-key verification)
/// the terminal uses authenticates this control session, so there is no second
/// credential path to reason about.
class Dartssh2RoomClient implements RoomClient {
  const Dartssh2RoomClient(this._hostKeyVerifier);

  final HostKeyVerifier _hostKeyVerifier;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {
    if (!relay.isValid) {
      throw const AppFailure('Enter a relay host and port.');
    }
    final host = relay.host.trim();
    SSHClient? client;
    try {
      final socket = await TcpSshSocket.connect(
        host,
        relay.port,
        timeout: const Duration(seconds: 15),
      );
      client = SSHClient(
        socket,
        username: _relayUsername,
        identities: SSHKeyPair.fromPem(identity.privateKeyPem),
        onVerifyHostKey: (type, fingerprint) {
          return _hostKeyVerifier.verify(
            host: host,
            port: relay.port,
            type: type,
            fingerprint: formatSshFingerprint(fingerprint),
          );
        },
      );

      final session = await client.execute('info --json');
      final streams = await Future.wait([
        _drain(session.stdout),
        _drain(session.stderr),
      ]);
      await session.done;
      final output = streams[0];
      final errorOutput = streams[1];
      final code = session.exitCode;

      if (code != 0) {
        final detail = errorOutput.trim();
        throw AppFailure(
          detail.isEmpty
              ? 'The relay refused the room request (exit $code).'
              : detail,
        );
      }

      final info = RoomInfo.tryParse(output);
      if (info == null) {
        throw const AppFailure(
          'The relay did not return room information. Is this a tunn.sh '
          'relay?',
        );
      }
      return info;
    } on AppFailure {
      rethrow;
    } catch (error) {
      throw AppFailure(
        'Could not reach the relay at ${relay.endpoint}.',
        describeSshConnectionError(error),
      );
    } finally {
      client?.close();
    }
  }

  Future<String> _drain(Stream<List<int>> stream) async {
    final bytes = <int>[];
    await for (final chunk in stream) {
      bytes.addAll(chunk);
    }
    return utf8.decode(bytes, allowMalformed: true);
  }
}
