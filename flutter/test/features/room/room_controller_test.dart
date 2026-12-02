import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  RoomController build(InMemoryRoomRepository repository, FakeRoomClient client) {
    return RoomController(repository, client);
  }

  test('a fresh install generates a key and shows onboarding', () async {
    final repository = InMemoryRoomRepository();
    final controller = build(repository, FakeRoomClient());

    await controller.init();

    expect(repository.createCount, 1);
    expect(controller.identity, isNotNull);
    expect(controller.identity!.publicKeyOpenSsh, startsWith('ssh-ed25519 '));
    expect(controller.status, RoomStatus.needsSetup);
    expect(controller.room, isNull);
  });

  test('an enrolled install opens the room on launch', () async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: const RoomInfo(
        room: 'ab12',
        self: 'meng',
        admin: true,
        nodes: [RoomNode(name: 'laptop', online: true)],
      ),
    );
    final controller = build(repository, client);

    await controller.init();

    expect(controller.status, RoomStatus.ready);
    expect(controller.room!.room, 'ab12');
    expect(controller.room!.nodes.single.name, 'laptop');
    expect(client.fetchCount, 1);
  });

  test('a reinstall with an existing Keychain identity auto-connects', () async {
    // Storage wiped (unset paired flag) but the Keychain identity survived.
    final repository = InMemoryRoomRepository();
    await repository.createIdentity();
    final client = FakeRoomClient(
      info: const RoomInfo(
        room: 'ab12',
        self: 'meng',
        admin: true,
        nodes: [RoomNode(name: 'laptop', online: true)],
      ),
    );
    final controller = build(repository, client);

    await controller.init();

    expect(controller.status, RoomStatus.ready);
    expect(await repository.loadPaired(), isTrue);
    expect(client.fetchCount, 1);
  });

  test('an explicit disconnect keeps onboarding across a relaunch', () async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: const RoomInfo(room: 'ab12', self: 'meng', admin: true, nodes: []),
    );
    final controller = build(repository, client);
    await controller.init();
    expect(controller.status, RoomStatus.ready);
    expect(client.fetchCount, 1);

    await controller.disconnect();

    expect(controller.status, RoomStatus.needsSetup);
    expect(controller.room, isNull);
    expect(await repository.loadPaired(), isFalse);

    // Relaunch: a fresh controller over the same repository must NOT probe the
    // relay, or it would silently reconnect straight back into the room.
    final relaunched = build(repository, client);
    await relaunched.init();

    expect(relaunched.status, RoomStatus.needsSetup);
    expect(relaunched.room, isNull);
    expect(client.fetchCount, 1);
  });

  test('disconnect keeps the identity so the same key can be re-enrolled', () async {
    final repository = InMemoryRoomRepository(paired: true);
    final controller = build(repository, FakeRoomClient());
    await controller.init();
    final publicKey = controller.identity!.publicKeyOpenSsh;
    expect(repository.createCount, 1);

    await controller.disconnect();

    expect(controller.identity!.publicKeyOpenSsh, publicKey);
    expect(repository.createCount, 1);
  });

  test('connecting after onboarding stores the paired flag', () async {
    final repository = InMemoryRoomRepository();
    final controller = build(repository, FakeRoomClient());

    await controller.init();
    expect(controller.status, RoomStatus.needsSetup);

    await controller.connect();

    expect(controller.status, RoomStatus.ready);
    expect(await repository.loadPaired(), isTrue);
  });

  test('a relay failure surfaces as an error state with the message', () async {
    final repository = InMemoryRoomRepository(paired: true);
    final controller = build(
      repository,
      FakeRoomClient(error: const AppFailure('not in a room')),
    );

    await controller.init();

    expect(controller.status, RoomStatus.error);
    expect(controller.errorMessage, contains('not in a room'));
  });

  test('setRelay persists the new address', () async {
    final repository = InMemoryRoomRepository();
    final controller = build(repository, FakeRoomClient());
    await controller.init();

    await controller.setRelay(
      const RelayConfig(host: 'relay.example.com', port: 2200),
    );

    expect(controller.relay.host, 'relay.example.com');
    expect((await repository.loadRelay()).port, 2200);
  });

  group('RoomTarget builders', () {
    test('hostFor addresses the node through the relay bastion', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final controller = build(repository, FakeRoomClient());
      await controller.init();

      final host = controller.hostFor(
        const RoomNode(name: 'gpu', online: true),
      );

      expect(host.host, 'tunn.sh+gpu');
      expect(host.port, 22);
      expect(host.bastionHostId, roomRelayHostId);
      expect(host.privateKey, controller.identity!.privateKeyPem);
    });

    test('hostFor carries the uploads root the node advertised', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final controller = build(repository, FakeRoomClient());
      await controller.init();

      final host = controller.hostFor(
        const RoomNode(
          name: 'gpu',
          online: true,
          uploads: '/srv/data/tunn.sh/uploads',
          shell: 'tmux new -A -s tunn',
        ),
      );

      expect(host.nodeUploadDirectory, '/srv/data/tunn.sh/uploads');
      expect(host.shell, 'tmux new -A -s tunn');
      expect(
        controller.hostFor(const RoomNode(name: 'gpu', online: true))
            .nodeUploadDirectory,
        '',
      );
      expect(
        controller.hostFor(const RoomNode(name: 'gpu', online: true)).shell,
        '',
      );
    });

    test('relayHost is recognised by the bastion resolver', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final controller = build(repository, FakeRoomClient());
      await controller.init();

      expect(controller.relayHost.id, roomRelayHostId);
      expect(controller.relayHost.host, 'tunn.sh');
      expect(controller.isRelayHost(roomRelayHostId), isTrue);
      expect(controller.isRelayHost('something-else'), isFalse);
    });
  });

  group('refreshSilently', () {
    test('updates the node list without flashing connecting/loading', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          admin: true,
          nodes: [RoomNode(name: 'laptop', online: true)],
        ),
      );
      final controller = build(repository, client);
      await controller.init();
      expect(controller.status, RoomStatus.ready);

      final observedStatuses = <RoomStatus>[];
      controller.addListener(() => observedStatuses.add(controller.status));

      client.info = const RoomInfo(
        room: 'ab12',
        self: 'meng',
        admin: true,
        nodes: [
          RoomNode(name: 'gpu', online: true),
          RoomNode(name: 'laptop', online: false),
        ],
      );

      await controller.refreshSilently();

      expect(controller.status, RoomStatus.ready);
      expect(
        controller.room!.nodes.map((node) => node.name),
        ['gpu', 'laptop'],
      );
      expect(client.fetchCount, 2);
      expect(observedStatuses, isNot(contains(RoomStatus.connecting)));
      expect(observedStatuses, isNot(contains(RoomStatus.loading)));
    });

    test('keeps the last good room when the refresh throws', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          admin: true,
          nodes: [RoomNode(name: 'laptop', online: true)],
        ),
      );
      final controller = build(repository, client);
      await controller.init();
      expect(controller.status, RoomStatus.ready);

      client.error = const AppFailure('relay unreachable');

      await controller.refreshSilently();

      expect(controller.status, RoomStatus.ready);
      expect(controller.room!.room, 'ab12');
      expect(controller.room!.nodes.single.name, 'laptop');
      expect(controller.errorMessage, isNull);
    });
  });
}
