import 'dart:async';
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

/// Wraps a real [ReceivePort] so tests can assert `close()` was called on every
/// terminal path (welcome, error, synchronous failure, cancel).
class _TrackingReceivePort extends Stream<dynamic> implements ReceivePort {
  _TrackingReceivePort() : _inner = ReceivePort();

  final ReceivePort _inner;
  bool closed = false;

  @override
  SendPort get sendPort => _inner.sendPort;

  @override
  void close() {
    closed = true;
    _inner.close();
  }

  @override
  StreamSubscription<dynamic> listen(
    void Function(dynamic message)? onData, {
    Function? onError,
    void Function()? onDone,
    bool? cancelOnError,
  }) => _inner.listen(
    onData,
    onError: onError,
    onDone: onDone,
    cancelOnError: cancelOnError,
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
    late List<_TrackingReceivePort> ports;
    late NativePairingClient client;

    setUp(() {
      backend = FakeTunnDialBackend('{}', pairStartReply: '{"id":"p7"}');
      ports = [];
      client = NativePairingClient(
        backend,
        dartApi: nullptr,
        createReceivePort: () {
          final port = _TrackingReceivePort();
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
      expect(ports.single.closed, isTrue);

      // Post-completion messages on the closed port are ignored.
      ports.single.sendPort.send(
        jsonEncode({'type': 'pending', 'fingerprint': 'SHA256:late'}),
      );
      await Future<void>.delayed(Duration.zero);
      expect(pending, ['SHA256:abc']);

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
      expect(ports.single.closed, isTrue);
    });

    test('a relay error surfaces its message and code and closes port', () async {
      final pending = <String>[];
      final session = client.start(
        link: link,
        identity: identity,
        onPending: pending.add,
      );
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
      expect(ports.single.closed, isTrue);

      ports.single.sendPort.send(
        jsonEncode({'type': 'pending', 'fingerprint': 'SHA256:late'}),
      );
      await Future<void>.delayed(Duration.zero);
      expect(pending, isEmpty);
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
      expect(ports.single.closed, isTrue);
    });

    test('cancel calls pairStop once, closes port, and ignores late events', () async {
      final pending = <String>[];
      final session = client.start(
        link: link,
        identity: identity,
        onPending: pending.add,
      );
      ports.single.sendPort.send(
        jsonEncode({'type': 'pending', 'fingerprint': 'SHA256:abc'}),
      );
      await Future<void>.delayed(Duration.zero);
      expect(pending, ['SHA256:abc']);

      session
        ..cancel()
        ..cancel();

      await expectLater(
        session.result,
        throwsA(isA<PairingFailure>().having((e) => e.cancelled, 'c', isTrue)),
      );
      expect(backend.pairStops, ['p7']);
      expect(ports.single.closed, isTrue);

      ports.single.sendPort.send(
        jsonEncode({'type': 'pending', 'fingerprint': 'SHA256:late'}),
      );
      await Future<void>.delayed(Duration.zero);
      expect(pending, ['SHA256:abc']);
    });

    test('synchronous error reply from pairStart fails cleanly and closes port', () async {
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
      expect(ports.single.closed, isTrue);
      session.cancel();
      expect(backend.pairStops, isEmpty);
    });

    test('synchronous exception from pairStart fails cleanly and closes port', () async {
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
      late _TrackingReceivePort port;
      final failingClient = NativePairingClient(
        throwingBackend,
        dartApi: nullptr,
        createReceivePort: () => port = _TrackingReceivePort(),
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
      expect(port.closed, isTrue);
      expect(throwingBackend.pairStops, isEmpty);
    });
  });
}
