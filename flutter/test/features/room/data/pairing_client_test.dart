import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';

import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/data/pairing_client.dart';
import 'package:tunn_app/features/room/domain/pairing_client.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';

import '../../../support/core_doubles.dart';
import '../../../support/test_ssh_key.dart';

RoomIdentity _generateIdentity() {
  final generated = const TestSshKeyService().generateEd25519();
  return RoomIdentity(
    privateKeyPem: generated.privateKeyPem,
    publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
    fingerprintSha256: generated.details.fingerprintSha256,
  );
}

void main() {
  test('defaultPairingLabel names the platform', () {
    expect(defaultPairingLabel(TargetPlatform.iOS), 'iphone');
    expect(defaultPairingLabel(TargetPlatform.macOS), 'macos');
  });

  group('NativePairingClient', () {
    final identity = _generateIdentity();
    const rawLink =
        'https://app.tunn.sh/#t=secret123&relay=wss%3A%2F%2Frelay.example.com%3A8443';
    final link = PairingLink.parse('  $rawLink  ');

    late FakeTunnDialBackend backend;
    late List<ReceivePort> ports;
    late NativePairingClient client;

    setUp(() {
      backend = FakeTunnDialBackend('{}', pairStartReply: '{"id":"p7"}');
      ports = [];
      client = NativePairingClient(
        backend,
        dartApi: nullptr,
        createReceivePort: () {
          final port = ReceivePort();
          ports.add(port);
          return port;
        },
      );
    });

    test('forwards link, key, label and resolves pending -> welcome', () async {
      final pending = <String>[];
      final session = client.start(
        link: link,
        identity: identity,
        label: 'iphone',
        onPending: pending.add,
      );

      expect(backend.pairStarts, hasLength(1));
      final call = backend.pairStarts.single;
      expect(call['link'], rawLink);
      expect(call['keyPem'], identity.privateKeyPem);
      expect(call['label'], 'iphone');
      expect(call['port'], ports.single.sendPort.nativePort);
      expect(call['dartApi'], nullptr);

      ports.single.sendPort.send(
        jsonEncode({'type': 'pending', 'fingerprint': 'SHA256:abc'}),
      );
      await Future<void>.delayed(Duration.zero);
      expect(pending, ['SHA256:abc']);

      ports.single.sendPort.send(
        jsonEncode({
          'type': 'welcome',
          'room': 'ab12',
          'name': 'iphone',
          'jump': 'relay.example.com:2222',
        }),
      );
      final welcome = await session.result;
      expect(welcome.room, 'ab12');
      expect(welcome.name, 'iphone');
      expect(welcome.jump, 'relay.example.com:2222');

      // Cancelling after completion is a no-op and does not call pairStop.
      session.cancel();
      expect(backend.pairStops, isEmpty);
    });

    test('a welcome with no jump still resolves', () async {
      final session = client.start(link: link, identity: identity);
      ports.single.sendPort.send(
        jsonEncode({'type': 'welcome', 'room': 'ab12', 'name': 'macos'}),
      );
      final welcome = await session.result;
      expect(welcome.room, 'ab12');
      expect(welcome.name, 'macos');
      expect(welcome.jump, isNull);
    });

    test('a relay error surfaces its message and code', () async {
      final session = client.start(link: link, identity: identity);
      ports.single.sendPort.send(
        jsonEncode({
          'type': 'error',
          'code': 'pairing',
          'error': 'pairing link expired or already used',
        }),
      );
      await expectLater(
        session.result,
        throwsA(
          isA<PairingFailure>()
              .having((e) => e.code, 'code', 'pairing')
              .having(
                (e) => e.message,
                'message',
                'Pairing link expired or already used',
              )
              .having((e) => e.cancelled, 'cancelled', isFalse),
        ),
      );
    });

    test('a cancelled error event marks PairingFailure.cancelled', () async {
      final session = client.start(link: link, identity: identity);
      ports.single.sendPort.send(
        jsonEncode({
          'type': 'error',
          'error': 'Pairing cancelled.',
          'cancelled': true,
        }),
      );
      await expectLater(
        session.result,
        throwsA(
          isA<PairingFailure>()
              .having((e) => e.cancelled, 'cancelled', isTrue)
              .having((e) => e.message, 'message', 'Pairing cancelled.'),
        ),
      );
    });

    test('cancel calls pairStop once and completes with cancelled', () async {
      final session = client.start(link: link, identity: identity);
      ports.single.sendPort.send(
        jsonEncode({'type': 'pending', 'fingerprint': 'SHA256:abc'}),
      );
      await Future<void>.delayed(Duration.zero);

      session
        ..cancel()
        ..cancel();

      await expectLater(
        session.result,
        throwsA(isA<PairingFailure>().having((e) => e.cancelled, 'c', isTrue)),
      );
      expect(backend.pairStops, ['p7']);
    });

    test('synchronous error reply from pairStart fails cleanly', () async {
      backend.pairStartReply = '{"error":"pair: bad key"}';
      final session = client.start(link: link, identity: identity);

      await expectLater(
        session.result,
        throwsA(
          isA<PairingFailure>()
              .having((e) => e.cancelled, 'cancelled', isFalse)
              .having((e) => e.message, 'message', 'Pair: bad key'),
        ),
      );
      session.cancel();
      expect(backend.pairStops, isEmpty);
    });

    test('synchronous exception from pairStart fails cleanly', () async {
      final throwingBackend = FakeTunnDialBackend(
        '{}',
        onPairStart: ({
          required String link,
          required String keyPem,
          required String label,
          required int port,
          required Pointer<Void> dartApi,
        }) => throw StateError('native boom'),
      );
      final failingClient = NativePairingClient(
        throwingBackend,
        dartApi: nullptr,
      );
      final session = failingClient.start(link: link, identity: identity);

      await expectLater(
        session.result,
        throwsA(
          isA<PairingFailure>().having(
            (e) => e.message,
            'message',
            contains('native boom'),
          ),
        ),
      );
      expect(throwingBackend.pairStops, isEmpty);
    });
  });
}
