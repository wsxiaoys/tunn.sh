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
  group('PairingLink.parse & hostHeader', () {
    test('parses hosted, custom relay, unescaped/default-port, and non-default port links', () {
      final hosted = PairingLink.parse(
        'https://app.tunn.sh/#t=0123456789abcdef0123456789abcdef',
      );
      expect(hosted.secret, '0123456789abcdef0123456789abcdef');
      expect(hosted.origin, 'https://app.tunn.sh');
      expect(hosted.pairUri.toString(), 'wss://tunn.sh/v1/pair');
      expect(hosted.relayHost, 'tunn.sh');

      final custom = PairingLink.parse(
        'https://app.tunn.sh/#t=s3cret&relay=ws%3A%2F%2F127.0.0.1%3A8080',
      );
      expect(custom.pairUri.toString(), 'ws://127.0.0.1:8080/v1/pair');
      expect(custom.relayHost, '127.0.0.1:8080');

      final unescaped = PairingLink.parse(
        '  https://app.tunn.sh:443/#relay=wss://relay.example.com:443/&t=abc \n',
      );
      expect(unescaped.secret, 'abc');
      expect(unescaped.origin, 'https://app.tunn.sh');
      expect(unescaped.relayHost, 'relay.example.com');

      expect(PairingLink.parse('https://app.tunn.sh:8443/#t=x').origin, 'https://app.tunn.sh:8443');
      expect(PairingLink.parse('https://app.tunn.sh#t=abc').secret, 'abc');

      expect(hostHeader(Uri.parse('wss://[::1]:9000/v1/pair')), '[::1]:9000');
      expect(hostHeader(Uri.parse('ws://example.com:80/v1/pair')), 'example.com');
      expect(hostHeader(Uri.parse('wss://example.com/v1/pair')), 'example.com');
    });

    test('rejects invalid origins, missing secrets, and non-WebSocket relays', () {
      for (final bad in const [
        '',
        '   ',
        'not a link',
        'ssh tunn.sh',
        'ftp://app.tunn.sh/#t=abc',
        'http://app.tunn.sh/#t=abc',
        'http://localhost:5173/app#t=abc',
        'https://tunn.sh/app#t=abc',
        'https://tunn.sh/#t=abc',
        'https://app.tunn.sh/app#t=abc',
        'https://app.tunn.sh/pair#t=abc',
        'https://app.example.com/#t=abc',
        'https:///#t=abc',
      ]) {
        expect(
          () => PairingLink.parse(bad),
          throwsA(isA<PairingLinkException>()),
          reason: bad,
        );
      }

      for (final noSecret in const [
        'https://app.tunn.sh',
        'https://app.tunn.sh/',
        'https://app.tunn.sh/#',
        'https://app.tunn.sh/#t=',
        'https://app.tunn.sh/#relay=wss://r.example.com',
      ]) {
        expect(
          () => PairingLink.parse(noSecret),
          throwsA(
            isA<PairingLinkException>().having(
              (e) => e.message,
              'message',
              contains('missing its secret'),
            ),
          ),
          reason: noSecret,
        );
      }

      expect(
        () => PairingLink.parse(
          'https://app.tunn.sh/#t=abc&relay=https://tunn.sh',
        ),
        throwsA(
          isA<PairingLinkException>().having(
            (e) => e.message,
            'message',
            contains('invalid relay'),
          ),
        ),
      );
    });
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

    test('defaultPairingLabel names the platform', () {
      expect(defaultPairingLabel(TargetPlatform.iOS), 'iphone');
      expect(defaultPairingLabel(TargetPlatform.macOS), 'macos');
    });

    test('forwards link/key/label, resolves pending -> welcome (with & without jump), and closes port', () async {
      final pending = <String>[];
      final session = client.start(
        link: link,
        identity: identity,
        label: 'iphone',
        onPending: pending.add,
      );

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
      expect(welcome.jump, 'relay.example.com:2222');
      expect(ports.single.closed, isTrue);

      // Post-completion messages & cancel are no-ops.
      ports.single.sendPort.send(
        jsonEncode({'type': 'pending', 'fingerprint': 'SHA256:late'}),
      );
      await Future<void>.delayed(Duration.zero);
      expect(pending, ['SHA256:abc']);
      session.cancel();
      expect(backend.pairStops, isEmpty);

      // Welcome without jump still resolves.
      final s2 = client.start(link: link, identity: identity);
      ports.last.sendPort.send(
        jsonEncode({'type': 'welcome', 'room': 'ab12', 'name': 'macos'}),
      );
      expect((await s2.result).jump, isNull);
      expect(ports.last.closed, isTrue);
    });

    test('handles relay error, cancelled error event, and idempotent cancel()', () async {
      final s1 = client.start(link: link, identity: identity);
      ports.last.sendPort.send(
        jsonEncode({
          'type': 'error',
          'code': 'pairing',
          'error': 'pairing link expired or already used',
        }),
      );
      await expectLater(
        s1.result,
        throwsA(
          isA<PairingFailure>()
              .having((e) => e.code, 'code', 'pairing')
              .having((e) => e.message, 'm', 'Pairing link expired or already used')
              .having((e) => e.cancelled, 'c', isFalse),
        ),
      );
      expect(ports.last.closed, isTrue);

      final s2 = client.start(link: link, identity: identity);
      ports.last.sendPort.send(
        jsonEncode({'type': 'error', 'error': 'Pairing cancelled.', 'cancelled': true}),
      );
      await expectLater(
        s2.result,
        throwsA(isA<PairingFailure>().having((e) => e.cancelled, 'c', isTrue)),
      );
      expect(ports.last.closed, isTrue);

      final s3 = client.start(link: link, identity: identity);
      s3
        ..cancel()
        ..cancel();
      await expectLater(
        s3.result,
        throwsA(isA<PairingFailure>().having((e) => e.cancelled, 'c', isTrue)),
      );
      expect(backend.pairStops, ['p7']);
      expect(ports.last.closed, isTrue);
    });

    test('handles synchronous error reply and synchronous exception from pairStart', () async {
      backend.pairStartReply = '{"error":"pair: bad key"}';
      final s1 = client.start(link: link, identity: identity);
      await expectLater(
        s1.result,
        throwsA(
          isA<PairingFailure>().having((e) => e.message, 'm', 'Pair: bad key'),
        ),
      );
      expect(ports.last.closed, isTrue);
      s1.cancel();
      expect(backend.pairStops, isEmpty);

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
      final s2 = NativePairingClient(
        throwingBackend,
        dartApi: nullptr,
        createReceivePort: () => port = _TrackingReceivePort(),
      ).start(link: link, identity: identity);
      await expectLater(
        s2.result,
        throwsA(
          isA<PairingFailure>().having((e) => e.message, 'm', contains('native boom')),
        ),
      );
      expect(port.closed, isTrue);
    });
  });
}
