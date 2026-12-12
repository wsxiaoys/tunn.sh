import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:tunn_app/features/room/data/pairing_client.dart';
import 'package:tunn_app/features/room/domain/pairing_client.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/room_agents_decoder.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';

import '../../../support/test_doubles.dart';

Uint8List _hex(String s) => Uint8List.fromList([
  for (var i = 0; i < s.length; i += 2)
    int.parse(s.substring(i, i + 2), radix: 16),
]);

String _toHex(List<int> b) =>
    b.map((x) => x.toRadixString(16).padLeft(2, '0')).join();

/// Builds an app identity from a raw 32-byte Ed25519 seed and its OpenSSH
/// public key line, stored as an OpenSSH PEM.
RoomIdentity _identityFromSeedAndPublicKey(
  Uint8List seed,
  String publicKeyOpenSsh,
) {
  final pub = parseEd25519HostKey(publicKeyOpenSsh)!;
  final secret64 = Uint8List(64)
    ..setRange(0, 32, seed)
    ..setRange(32, 64, pub);
  final pair = OpenSSHEd25519KeyPair(pub, secret64, '');
  return RoomIdentity(
    privateKeyPem: pair.toPem(),
    publicKeyOpenSsh:
        'ssh-ed25519 ${base64.encode(pair.toPublicKey().encode())}',
    fingerprintSha256: '',
  );
}

RoomIdentity _generateIdentity() {
  final generated = const Dartssh2SshKeyService().generateEd25519();
  return RoomIdentity(
    privateKeyPem: generated.privateKeyPem,
    publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
    fingerprintSha256: generated.details.fingerprintSha256,
  );
}

Map<String, Object?> _vectors() {
  // `flutter test` runs from flutter/; the vectors are shared with Go at the
  // repository root.
  final file = File('../testdata/relayproto/vectors.json');
  return (jsonDecode(file.readAsStringSync()) as Map).cast<String, Object?>();
}

void main() {
  group('signInMessage', () {
    test('matches testdata/relayproto byte for byte, and so does the sig', () {
      final v = (_vectors()['signin']! as Map).cast<String, Object?>();
      final message = signInMessage(
        _hex(v['nonce']! as String),
        v['origin']! as String,
        v['host']! as String,
      );
      expect(_toHex(message), v['message']);

      final identity = _identityFromSeedAndPublicKey(
        _hex(v['seed']! as String),
        v['key']! as String,
      );
      expect(identity.publicKeyOpenSsh, v['key']);
      final sig = signWithIdentity(identity, message);
      expect(_toHex(sig), v['sig']);
    });

    test('is context ‖ nonce ‖ origin ‖ 0x00 ‖ host', () {
      final m = signInMessage([1, 2, 3], 'o', 'h');
      expect(m, [...utf8.encode('tunn-relay-v1\x00'), 1, 2, 3, 0x6f, 0, 0x68]);
    });
  });

  test('defaultPairingLabel names the platform', () {
    expect(defaultPairingLabel(TargetPlatform.iOS), 'iphone');
    expect(defaultPairingLabel(TargetPlatform.macOS), 'macos');
  });

  group('PairingClient', () {
    final identity = _generateIdentity();
    final link = PairingLink.parse(
      'https://tunn.sh/app#t=secret123&relay=wss%3A%2F%2Frelay.example.com%3A8443',
    );
    final nonce = Uint8List.fromList(List<int>.generate(32, (i) => 255 - i));

    late ScriptedPairingSocket socket;
    late List<(Uri, String)> connects;
    late PairingClient client;

    setUp(() {
      socket = ScriptedPairingSocket();
      connects = [];
      client = SocketPairingClient(
        connect: (uri, {required origin}) async {
          connects.add((uri, origin));
          return socket;
        },
      );
    });

    test('challenge → hello → pending → welcome resolves and closes', () async {
      final pending = <String>[];
      final session = client.start(
        link: link,
        identity: identity,
        label: 'iphone',
        onPending: pending.add,
      );
      await Future<void>.delayed(Duration.zero);
      expect(
        connects.single.$1.toString(),
        'wss://relay.example.com:8443/v1/pair',
      );
      expect(connects.single.$2, 'https://tunn.sh');

      socket.push({'type': 'challenge', 'nonce': base64.encode(nonce)});
      await socket.sentHello.future;
      final hello = socket.sent.single;
      expect(hello.keys.toSet(), {'type', 'key', 'sig', 'token', 'label'});
      expect(hello['key'], identity.publicKeyOpenSsh);
      expect(hello['token'], 'secret123');
      expect(hello['label'], 'iphone');
      // The signature verifies over the relay's own Host (port kept).
      final pair =
          SSHKeyPair.fromPem(identity.privateKeyPem).first
              as OpenSSHEd25519KeyPair;
      final expected = signInMessage(
        nonce,
        'https://tunn.sh',
        'relay.example.com:8443',
      );
      expect(
        base64.decode(hello['sig']! as String),
        pair.sign(expected).signature,
      );

      socket.push({'type': 'pending', 'fingerprint': 'SHA256:abc'});
      await Future<void>.delayed(Duration.zero);
      expect(pending, ['SHA256:abc']);

      socket.push({
        'type': 'welcome',
        'room': 'ab12',
        'name': 'iphone',
        'jump': 'relay.example.com:2222',
      });
      final welcome = await session.result;
      expect(welcome.room, 'ab12');
      expect(welcome.name, 'iphone');
      expect(welcome.jump, 'relay.example.com:2222');
      expect(socket.closed, isTrue);
    });

    test('a welcome with no jump still resolves', () async {
      final session = client.start(link: link, identity: identity);
      await Future<void>.delayed(Duration.zero);
      socket
        ..push({'type': 'challenge', 'nonce': base64.encode(nonce)})
        ..push({'type': 'welcome', 'room': 'ab12', 'name': 'macos'});
      final welcome = await session.result;
      expect(welcome.room, 'ab12');
      expect(welcome.jump, isNull);
      expect(socket.closed, isTrue);
    });

    test('a relay error surfaces its message and code', () async {
      final session = client.start(link: link, identity: identity);
      await Future<void>.delayed(Duration.zero);
      socket
        ..push({'type': 'challenge', 'nonce': base64.encode(nonce)})
        ..push({
          'type': 'error',
          'code': 'pairing',
          'error': 'pairing link expired or already used',
        });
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
      expect(socket.closed, isTrue);
    });

    test('an unexpected close fails with a clear message', () async {
      final session = client.start(link: link, identity: identity);
      await Future<void>.delayed(Duration.zero);
      socket.push({'type': 'challenge', 'nonce': base64.encode(nonce)});
      await socket.sentHello.future;
      await socket.server.close();
      await expectLater(
        session.result,
        throwsA(
          isA<PairingFailure>().having(
            (e) => e.message,
            'message',
            contains('closed the connection'),
          ),
        ),
      );
    });

    test('cancel closes the socket at once', () async {
      final session = client.start(link: link, identity: identity);
      await Future<void>.delayed(Duration.zero);
      socket
        ..push({'type': 'challenge', 'nonce': base64.encode(nonce)})
        ..push({'type': 'pending', 'fingerprint': 'SHA256:abc'});
      await socket.sentHello.future;
      session.cancel();
      await expectLater(
        session.result,
        throwsA(isA<PairingFailure>().having((e) => e.cancelled, 'c', isTrue)),
      );
      expect(socket.closed, isTrue);
    });

    test('a connect failure names the relay', () async {
      final failing = SocketPairingClient(
        connect: (uri, {required origin}) async =>
            throw const SocketException('refused'),
      );
      final session = failing.start(link: link, identity: identity);
      await expectLater(
        session.result,
        throwsA(
          isA<PairingFailure>().having(
            (e) => e.message,
            'message',
            contains('relay.example.com:8443'),
          ),
        ),
      );
    });
  });

  test('pairs against a real dart:io relay that closes right after welcome', () async {
    // A loopback relay that checks what the Go relay checks -- the Origin
    // header and the sign-in signature over its own Host header -- and, like
    // the real relay, closes the pairing socket right after it sends
    // `welcome`. This is the only test that drives the production dart:io
    // transport (`_ioConnect` / `_IoPairingSocket`), so it must keep using the
    // default connector: it proves the client resolves on `welcome` and
    // tolerates the relay closing immediately after, which the real relay does.
    final server = await HttpServer.bind(InternetAddress.loopbackIPv4, 0);
    addTearDown(() => server.close(force: true));
    final identity = _generateIdentity();
    final nonce = Uint8List.fromList(List<int>.generate(32, (i) => i + 7));
    final seen = Completer<Map<String, Object?>>();
    final relayClosed = Completer<void>();
    server.listen((request) async {
      final origin = request.headers.value('origin');
      final host = request.headers.value('host')!;
      final ws = await WebSocketTransformer.upgrade(request);
      ws.add(jsonEncode({'type': 'challenge', 'nonce': base64.encode(nonce)}));
      ws.listen((data) {
        final hello = (jsonDecode(data as String) as Map)
            .cast<String, Object?>();
        final pair =
            SSHKeyPair.fromPem(identity.privateKeyPem).first
                as OpenSSHEd25519KeyPair;
        final expectedSig = pair
            .sign(signInMessage(nonce, origin ?? '', host))
            .signature;
        final ok =
            hello['key'] == identity.publicKeyOpenSsh &&
            listEquals(base64.decode(hello['sig']! as String), expectedSig);
        seen.complete({...hello, 'origin': origin, 'verified': ok});
        ws
          ..add(jsonEncode({'type': 'pending', 'fingerprint': 'SHA256:x'}))
          ..add(
            jsonEncode({
              'type': 'welcome',
              'room': 'r1',
              'name': 'iphone',
              'jump': 'tunn.sh',
            }),
          );
        // The relay closes the pairing socket right after `welcome`, with a
        // normal close -- exactly what the Go relay does.
        unawaited(ws.close(WebSocketStatus.normalClosure));
      }, onDone: relayClosed.complete);
    });

    final link = PairingLink.parse(
      'http://localhost:5173/app#t=tok&relay=ws://127.0.0.1:${server.port}',
    );
    final pending = <String>[];
    final session = SocketPairingClient().start(
      link: link,
      identity: identity,
      label: 'iphone',
      onPending: pending.add,
    );
    final welcome = await session.result.timeout(const Duration(seconds: 10));
    final hello = await seen.future;
    expect(hello['origin'], 'http://localhost:5173');
    expect(hello['verified'], isTrue);
    expect(hello['token'], 'tok');
    expect(pending, ['SHA256:x']);
    expect(welcome.room, 'r1');
    expect(welcome.jump, 'tunn.sh');
    // The relay closed the pairing socket right after `welcome`; the client
    // already resolved on `welcome`, so this only confirms the loopback saw
    // the close (it never blocks the result).
    await relayClosed.future.timeout(const Duration(seconds: 5));
  });
}
