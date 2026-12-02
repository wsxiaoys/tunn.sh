import 'dart:convert';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/room/data/native_room_client.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../../support/test_doubles.dart';

const _roomLine =
    '{"room":"ab12","self":"meng","admin":true,"nodes":['
    '{"name":"laptop","online":true,"host_key":"ssh-ed25519 AAAAC3 test"}]}';

const _identity = RoomIdentity(
  privateKeyPem: 'KEY-PEM',
  publicKeyOpenSsh: 'ssh-ed25519 AAAA caller',
  fingerprintSha256: 'fp',
);

const _relay = RelayConfig();

void main() {
  group('NativeRoomClient', () {
    test('parses the native room-info output and passes the identity', () async {
      final calls = <Map<String, String>>[];
      final client = NativeRoomClient(
        fallback: FakeRoomClient(),
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
            }) async {
              calls.add({
                'relay': relay,
                'user': user,
                'keyPem': keyPem,
                'relayHostKey': relayHostKey,
              });
              return jsonEncode({'output': _roomLine});
            },
      );

      final info = await client.fetchRoom(relay: _relay, identity: _identity);

      expect(info.room, 'ab12');
      expect(info.nodes.single.name, 'laptop');
      expect(calls, hasLength(1));
      expect(calls.single['relay'], 'tunn.sh:22');
      expect(calls.single['user'], 'tunn.sh');
      expect(calls.single['keyPem'], 'KEY-PEM');
    });

    test('surfaces a relay refusal without falling back', () async {
      final fallback = FakeRoomClient();
      final client = NativeRoomClient(
        fallback: fallback,
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
            }) async => '{"error":"permission denied"}',
      );

      await expectLater(
        client.fetchRoom(relay: _relay, identity: _identity),
        throwsA(
          isA<AppFailure>().having(
            (e) => e.cause.toString(),
            'detail',
            contains('permission denied'),
          ),
        ),
      );
      expect(fallback.fetchCount, 0);
    });

    test('falls back to the relay client when the engine is unavailable', () async {
      final fallback = FakeRoomClient();
      final client = NativeRoomClient(
        fallback: fallback,
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
            }) async => null,
      );

      final info = await client.fetchRoom(relay: _relay, identity: _identity);

      expect(info.room, 'r'); // the FakeRoomClient's canned room
      expect(fallback.fetchCount, 1);
    });

    test('rejects an invalid relay before calling the engine', () async {
      var called = false;
      final client = NativeRoomClient(
        fallback: FakeRoomClient(),
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
            }) async {
              called = true;
              return '{"output":$_roomLine}';
            },
      );

      await expectLater(
        client.fetchRoom(
          relay: const RelayConfig(host: ''),
          identity: _identity,
        ),
        throwsA(isA<AppFailure>()),
      );
      expect(called, isFalse);
    });
  });

  group('parseTunnRoomInfo', () {
    test('throws on a malformed reply', () {
      expect(
        () => parseTunnRoomInfo('not json'),
        throwsA(isA<AppFailure>()),
      );
    });

    test('throws when the reply carries no output', () {
      expect(
        () => parseTunnRoomInfo('{"ok":true}'),
        throwsA(isA<AppFailure>()),
      );
    });

    test('throws when the output carries no room object', () {
      expect(
        () => parseTunnRoomInfo(jsonEncode({'output': 'not a room'})),
        throwsA(isA<AppFailure>()),
      );
    });
  });
}
