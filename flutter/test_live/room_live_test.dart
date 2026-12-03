// Live end-to-end check of the room client against a real tunn.sh relay.
//
// It is NOT part of `flutter test` (which scans `test/` only): it needs a
// network path to the relay, a key already enrolled in a room, and the built
// embedded engine (`make dial-lib` on macOS, or set TUNN_DIAL_LIB). Run it
// explicitly on a machine whose SSH key is in the room:
//
//   TUNN_E2E_NODE=tinybox flutter test test_live/room_live_test.dart
//
// Env overrides: TUNN_E2E_KEY (default ~/.ssh/id_rsa), TUNN_E2E_RELAY
// (default tunn.sh), TUNN_E2E_NODE (default tinybox).
import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:conduit/features/room/data/native_room_client.dart';
import 'package:conduit/features/room/domain/room_client.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/domain/room_repository.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/sftp/data/dart_ssh_sftp_repository.dart';
import 'package:conduit/features/terminal/data/dart_ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/host_key_verifier.dart';
import 'package:flutter_test/flutter_test.dart';

class _TrustAll implements HostKeyVerifier {
  @override
  Future<bool> verify({
    required String host,
    required int port,
    required String type,
    required String fingerprint,
  }) async => true;

  @override
  Future<List<HostKeyRecord>> loadTrustedKeys() async => const [];

  @override
  Future<void> saveTrustedKeys(List<HostKeyRecord> records) async {}

  @override
  Future<void> removeTrustedKey(String host, int port) async {}
}

class _LiveRoomRepository implements RoomRepository {
  _LiveRoomRepository(this.identity);

  final RoomIdentity identity;

  @override
  Future<RoomIdentity?> loadIdentity() async => identity;

  @override
  Future<RoomIdentity> createIdentity() async => identity;

  @override
  Future<void> clearIdentity() async {}

  @override
  Future<RelayConfig> loadRelay() async => RelayConfig(
    host: Platform.environment['TUNN_E2E_RELAY'] ?? RelayConfig.defaultHost,
  );

  @override
  Future<void> saveRelay(RelayConfig config) async {}

  @override
  Future<bool?> loadPaired() async => null;

  @override
  Future<void> savePaired(bool paired) async {}

  @override
  Future<RoomInfo?> loadCachedRoom() async => null;

  @override
  Future<void> saveCachedRoom(RoomInfo? room) async {}
}

class _UnusedClient implements RoomClient {
  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async => throw UnsupportedError('the live test drives the client directly');
}

RoomIdentity? _loadIdentity() {
  final path =
      Platform.environment['TUNN_E2E_KEY'] ??
      '${Platform.environment['HOME']}/.ssh/id_rsa';
  final file = File(path);
  if (!file.existsSync()) {
    return null;
  }
  return RoomIdentity(
    privateKeyPem: file.readAsStringSync(),
    publicKeyOpenSsh: 'enrolled key at $path',
    fingerprintSha256: '',
  );
}

void main() {
  final identity = _loadIdentity();
  final relay = RelayConfig(
    host: Platform.environment['TUNN_E2E_RELAY'] ?? RelayConfig.defaultHost,
  );
  final nodeName = Platform.environment['TUNN_E2E_NODE'] ?? 'tinybox';

  if (identity == null) {
    test('live room e2e skipped (no enrolled key)', () {}, skip: 'no key');
    return;
  }

  final verifier = _TrustAll();
  late RoomController controller;
  late RoomTarget nodeHost;

  setUpAll(() async {
    controller = RoomController(_LiveRoomRepository(identity), _UnusedClient());
    await controller.init();
    nodeHost = controller.hostFor(RoomNode(name: nodeName, online: true));
  });

  RoomTarget? resolve(String id) {
    if (controller.isRelayHost(id)) {
      return controller.relayHost;
    }
    return null;
  }

  test('the embedded engine lists the room and its nodes', () async {
    final info = await NativeRoomClient().fetchRoom(
      relay: relay,
      identity: identity,
    );

    expect(info.room, isNotEmpty);
    expect(info.nodes, isNotEmpty);
    expect(
      info.nodes.map((n) => n.name),
      contains(nodeName),
      reason: 'expected node "$nodeName" in room ${info.room}',
    );
    // ignore: avoid_print
    print(
      'room=${info.room} self=${info.self} manage=${info.manage} '
      'nodes=${info.nodes.map((n) => '${n.name}:${n.online}').join(', ')}',
    );
  });

  test('opens a two-hop terminal session and runs a command', () async {
    final repository = DartSshTerminalRepository(
      verifier,
      resolveBastionHost: resolve,
    );
    final marker = 'TUNN_E2E_OK_${DateTime.now().millisecondsSinceEpoch}';
    final session = await repository.connect(nodeHost, columns: 80, rows: 24);
    final buffer = StringBuffer();
    final seen = Completer<void>();
    final sub = session.stdout.listen((data) {
      buffer.write(utf8.decode(data, allowMalformed: true));
      if (buffer.toString().contains(marker) && !seen.isCompleted) {
        seen.complete();
      }
    });

    await session.send(utf8.encode('echo $marker\n'));
    await seen.future.timeout(const Duration(seconds: 20));
    await sub.cancel();
    await session.close();

    expect(buffer.toString(), contains(marker));
    // ignore: avoid_print
    print('terminal on $nodeName produced: ${buffer.toString().trim()}');
  });

  test('opens an SFTP session and lists the home directory', () async {
    final repository = DartSshSftpRepository(
      verifier,
      resolveBastionHost: resolve,
    );
    final session = await repository.connect(nodeHost);
    try {
      final home = await session.resolve('.');
      final entries = await session.list(home);
      expect(home, isNotEmpty);
      // ignore: avoid_print
      print('sftp on $nodeName $home -> ${entries.length} entries');
    } finally {
      await session.close();
    }
  });
}
