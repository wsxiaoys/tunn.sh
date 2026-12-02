import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:conduit/features/room/data/secure_room_repository.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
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
  });
}
