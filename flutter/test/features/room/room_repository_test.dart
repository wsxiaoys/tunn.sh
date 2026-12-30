import 'dart:convert';

import 'package:crypto/crypto.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/room/data/native_room_client.dart';
import 'package:tunn_app/features/room/data/native_ssh_key_service.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart';
import 'package:tunn_app/features/room/data/secure_room_repository.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import '../../support/core_doubles.dart';
import '../../support/test_ssh_key.dart';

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
        const TestSshKeyService(),
      );
    });

    test(
      'persists ed25519 identity in Keychain only, handles relay/paired tri-state, and clears cleanly',
      () async {
        expect(await repository.loadIdentity(), isNull);
        expect(await repository.loadPaired(), isNull);
        expect(await repository.loadRelay(), const RelayConfig());

        final created = await repository.createIdentity();
        expect(created.privateKeyPem, contains('OPENSSH PRIVATE KEY'));
        expect(created.publicKeyOpenSsh, startsWith('ssh-ed25519 '));
        expect(created.fingerprintSha256, startsWith('SHA256:'));
        expect((await repository.loadIdentity())?.privateKeyPem, created.privateKeyPem);

        await repository.saveRelay(
          const RelayConfig(host: 'relay.example.com', port: 2222),
        );
        await repository.savePaired(true);
        expect(secureStorage.keys, {'tunn.room.identity.v1'});
        expect(await kvStore.read('tunn.room.paired.v1'), 'true');
        expect((await repository.loadRelay()).port, 2222);

        await repository.savePaired(false);
        expect(await repository.loadPaired(), isFalse);

        await repository.clearIdentity();
        expect(await repository.loadIdentity(), isNull);
        expect(await repository.loadPaired(), isFalse);
      },
    );

    test(
      'cached room persists to kvStore (not Keychain), clears on null/clearIdentity, and tolerates corrupt JSON',
      () async {
        const room = RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 LAPTOP',
              shell: 'herdr',
            ),
          ],
        );
        expect(await repository.loadCachedRoom(), isNull);

        await repository.saveCachedRoom(room);
        expect(secureStorage.keys, isNot(contains('tunn.room.cache.v1')));
        final reloaded = await SecureRoomRepository(
          secureStorage,
          kvStore,
          const TestSshKeyService(),
        ).loadCachedRoom();
        expect(reloaded?.nodes.single.hostKey, 'ssh-ed25519 LAPTOP');
        expect(reloaded?.nodes.single.shell, 'herdr');

        await repository.saveCachedRoom(null);
        expect(await repository.loadCachedRoom(), isNull);

        for (final raw in [
          '{not json',
          '[1,2,3]',
          '{"self":"meng"}',
          '{"room":"ab12","nodes":"oops"}',
        ]) {
          await kvStore.write('tunn.room.cache.v1', raw);
          expect(await repository.loadCachedRoom(), isNull, reason: raw);
        }

        await repository.createIdentity();
        await repository.saveCachedRoom(room);
        await repository.clearIdentity();
        expect(await repository.loadCachedRoom(), isNull);
      },
    );
  });

  group('NativeSshKeyService.generateEd25519', () {
    String stubReply(String requestJson) {
      final comment =
          (jsonDecode(requestJson) as Map<String, Object?>)['comment']
              as String? ??
          '';
      return jsonEncode({
        'private_key_pem': testEd25519PrivateKeyPem,
        'public_key_openssh': comment.isEmpty
            ? testEd25519PublicKeyOpenSsh
            : '$testEd25519PublicKeyOpenSsh $comment',
        'fingerprint_sha256': testEd25519FingerprintSha256,
      });
    }

    test('maps Ed25519 reply, handles optional comment, and verifies fixture consistency', () {
      String? captured;
      final service = NativeSshKeyService((req) {
        captured = req;
        return stubReply(req);
      });

      final gen = service.generateEd25519(comment: 'me@tunn', passphrase: 's3');
      expect(jsonDecode(captured!), {'comment': 'me@tunn', 'passphrase': 's3'});
      expect(parseOpenSshEd25519Seed32(gen.privateKeyPem), hasLength(32));
      final pubBlob = base64Decode(gen.details.publicKeyOpenSsh.split(' ')[1]);
      expect(gen.details.publicKeyOpenSsh, '$testEd25519PublicKeyOpenSsh me@tunn');
      expect(
        gen.details.fingerprintSha256,
        'SHA256:${base64.encode(sha256.convert(pubBlob).bytes).replaceAll('=', '')}',
      );

      final bare = service.generateEd25519();
      expect(bare.details.comment, isEmpty);
      expect(bare.details.publicKeyOpenSsh.split(' '), hasLength(2));
    });

    test('throws AppFailure on null binding, error reply, or malformed replies', () {
      expect(
        const NativeSshKeyService(null).generateEd25519,
        throwsA(
          isA<AppFailure>().having(
            (e) => e.message,
            'm',
            contains('engine is not loaded'),
          ),
        ),
      );
      expect(
        NativeSshKeyService((_) => '{"error":"rng failed"}').generateEd25519,
        throwsA(
          isA<AppFailure>().having((e) => e.cause, 'c', 'rng failed'),
        ),
      );
      for (final bad in [
        'not json',
        '[]',
        '{}',
        jsonEncode({
          'private_key_pem': testEd25519PrivateKeyPem,
          'public_key_openssh': testEd25519PublicKeyOpenSsh,
        }),
        jsonEncode({
          'private_key_pem': '',
          'public_key_openssh': testEd25519PublicKeyOpenSsh,
          'fingerprint_sha256': testEd25519FingerprintSha256,
        }),
      ]) {
        expect(
          NativeSshKeyService((_) => bad).generateEd25519,
          throwsA(
            isA<AppFailure>().having(
              (e) => e.message,
              'm',
              contains('invalid SSH key reply'),
            ),
          ),
          reason: bad,
        );
      }
    });
  });

  group('NativeRoomClient & parseTunnRoomInfo', () {
    const roomLine =
        '{"room":"ab12","self":"meng","nodes":['
        '{"name":"laptop","status":"online","host_key":"ssh-ed25519 AAAAC3 test"}]}';
    const identity = RoomIdentity(
      privateKeyPem: 'KEY-PEM',
      publicKeyOpenSsh: 'ssh-ed25519 AAAA caller',
      fingerprintSha256: 'fp',
    );
    const relay = RelayConfig();

    test('parses native output, passes relay/identity, and rejects invalid relay/errors/null engine', () async {
      final calls = <Map<String, String>>[];
      final client = NativeRoomClient(
        invoke: ({required relay, required keyPem, required relayHostKey}) async {
          calls.add({'relay': relay, 'keyPem': keyPem});
          return jsonEncode({'output': roomLine});
        },
      );

      final info = await client.fetchRoom(relay: relay, identity: identity);
      expect(info.room, 'ab12');
      expect(info.nodes.single.name, 'laptop');
      expect(calls.single, {'relay': 'tunn.sh:22', 'keyPem': 'KEY-PEM'});

      await expectLater(
        client.fetchRoom(relay: const RelayConfig(host: ''), identity: identity),
        throwsA(isA<AppFailure>()),
      );
      expect(calls, hasLength(1));

      await expectLater(
        NativeRoomClient(
          invoke: ({required relay, required keyPem, required relayHostKey}) async =>
              '{"error":"permission denied"}',
        ).fetchRoom(relay: relay, identity: identity),
        throwsA(
          isA<AppFailure>().having(
            (e) => e.cause.toString(),
            'detail',
            contains('permission denied'),
          ),
        ),
      );

      await expectLater(
        NativeRoomClient(
          invoke: ({required relay, required keyPem, required relayHostKey}) async =>
              null,
        ).fetchRoom(relay: relay, identity: identity),
        throwsA(
          isA<AppFailure>().having(
            (e) => e.message,
            'message',
            contains('embedded tunn dial engine is unavailable'),
          ),
        ),
      );

      for (final bad in ['not json', '{"ok":true}', jsonEncode({'output': 'nope'})]) {
        expect(() => parseTunnRoomInfo(bad), throwsA(isA<AppFailure>()));
      }
    });
  });
}
