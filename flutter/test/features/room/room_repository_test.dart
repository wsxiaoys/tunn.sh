import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:conduit/features/room/data/secure_room_repository.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  group('SecureRoomRepository', () {
    late InMemorySecureStorage secureStorage;
    late MemoryKvStore kvStore;
    late SecureRoomRepository repository;

    setUp(() {
      secureStorage = InMemorySecureStorage();
      kvStore = MemoryKvStore();
      repository = SecureRoomRepository(
        secureStorage,
        kvStore,
        const Dartssh2SshKeyService(),
      );
    });

    test('generates a real ed25519 identity and persists it', () async {
      final created = await repository.createIdentity();

      expect(created.privateKeyPem, contains('OPENSSH PRIVATE KEY'));
      expect(created.publicKeyOpenSsh, startsWith('ssh-ed25519 '));
      expect(created.fingerprintSha256, startsWith('SHA256:'));

      final loaded = await repository.loadIdentity();
      expect(loaded, isNotNull);
      expect(loaded!.publicKeyOpenSsh, created.publicKeyOpenSsh);
      expect(loaded.privateKeyPem, created.privateKeyPem);
    });

    test('returns null before an identity has been generated', () async {
      expect(await repository.loadIdentity(), isNull);
    });

    test('clearIdentity forgets the key and resets the paired flag', () async {
      await repository.createIdentity();
      await repository.savePaired(true);

      await repository.clearIdentity();

      expect(await repository.loadIdentity(), isNull);
      expect(await repository.loadPaired(), isFalse);
    });

    test('defaults the relay to tunn.sh:22', () async {
      final relay = await repository.loadRelay();

      expect(relay, const RelayConfig());
      expect(relay.host, 'tunn.sh');
      expect(relay.port, 22);
    });

    test('round-trips a custom relay address', () async {
      await repository.saveRelay(
        const RelayConfig(host: 'relay.example.com', port: 2222),
      );

      final relay = await repository.loadRelay();
      expect(relay.host, 'relay.example.com');
      expect(relay.port, 2222);
    });

    test('distinguishes unset, paired and explicitly disconnected', () async {
      // Never written: null, so init() can treat it as a fresh install or an
      // iOS reinstall (Keychain kept, local storage wiped).
      expect(await repository.loadPaired(), isNull);

      await repository.savePaired(true);
      expect(await repository.loadPaired(), isTrue);

      await repository.savePaired(false);
      expect(await repository.loadPaired(), isFalse);
    });

    test('keeps only the identity key in the Keychain', () async {
      await repository.createIdentity();
      await repository.saveRelay(
        const RelayConfig(host: 'relay.example.com', port: 2222),
      );
      await repository.savePaired(true);

      expect(secureStorage.keys, {'tunn.room.identity.v1'});
      expect(await kvStore.read('tunn.room.relay.v1'), isNotNull);
      expect(await kvStore.read('tunn.room.paired.v1'), 'true');
    });

    group('cached room', () {
      const room = RoomInfo(
        room: 'ab12',
        self: 'meng',
        manage: true,
        nodes: [
          RoomNode(
            name: 'laptop',
            online: true,
            hostKey: 'ssh-ed25519 LAPTOP',
            shell: 'herdr',
          ),
        ],
      );

      test('is null before anything is cached', () async {
        expect(await repository.loadCachedRoom(), isNull);
      });

      test(
        'persists to local storage, not the Keychain, and reloads',
        () async {
          await repository.saveCachedRoom(room);

          expect(await kvStore.read('tunn.room.cache.v1'), isNotNull);
          expect(secureStorage.keys, isNot(contains('tunn.room.cache.v1')));

          // A fresh repository over the same store reads it back.
          final reloaded = await SecureRoomRepository(
            secureStorage,
            kvStore,
            const Dartssh2SshKeyService(),
          ).loadCachedRoom();
          expect(reloaded, isNotNull);
          expect(reloaded!.room, 'ab12');
          expect(reloaded.self, 'meng');
          expect(reloaded.manage, isTrue);
          expect(reloaded.nodes.single.name, 'laptop');
          expect(reloaded.nodes.single.hostKey, 'ssh-ed25519 LAPTOP');
          expect(reloaded.nodes.single.shell, 'herdr');
        },
      );

      test('saving null clears it', () async {
        await repository.saveCachedRoom(room);
        await repository.saveCachedRoom(null);

        expect(await repository.loadCachedRoom(), isNull);
        expect(await kvStore.read('tunn.room.cache.v1'), isNull);
      });

      test('tolerates corrupt JSON', () async {
        for (final raw in [
          '{not json',
          '[1,2,3]',
          '{"self":"meng"}',
          '{"room":"ab12","nodes":"oops"}',
          '{"room":"ab12","manage":"yes"}',
        ]) {
          await kvStore.write('tunn.room.cache.v1', raw);
          expect(await repository.loadCachedRoom(), isNull, reason: raw);
        }
      });

      test('clearIdentity clears it', () async {
        await repository.createIdentity();
        await repository.saveCachedRoom(room);

        await repository.clearIdentity();

        expect(await repository.loadCachedRoom(), isNull);
      });
    });
  });
}
