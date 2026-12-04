import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:conduit/features/room/data/pairing_client.dart';
import 'package:conduit/features/room/data/pairing_link.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:pinenacl/ed25519.dart' as ed25519;

Uint8List _hex(String s) => Uint8List.fromList([
  for (var i = 0; i < s.length; i += 2)
    int.parse(s.substring(i, i + 2), radix: 16),
]);

String _toHex(List<int> b) =>
    b.map((x) => x.toRadixString(16).padLeft(2, '0')).join();

/// An app identity from a raw Ed25519 seed, stored as the app stores it (an
/// OpenSSH PEM).
RoomIdentity _identityFromSeed(Uint8List seed) {
  final signing = ed25519.SigningKey.fromSeed(seed);
  final pub = Uint8List.fromList(signing.verifyKey.asTypedList);
  final pair = OpenSSHEd25519KeyPair(
    pub,
    Uint8List.fromList(signing.asTypedList),
    '',
  );
  return RoomIdentity(
    privateKeyPem: pair.toPem(),
    publicKeyOpenSsh:
        'ssh-ed25519 ${base64.encode(pair.toPublicKey().encode())}',
    fingerprintSha256: '',
  );
}

Map<String, Object?> _vectors() {
  // `flutter test` runs from flutter/; the vectors are shared with Go at the
  // repository root.
  final file = File('../testdata/relayproto/vectors.json');
  return (jsonDecode(file.readAsStringSync()) as Map).cast<String, Object?>();
}

/// A scripted relay socket: the test pushes server messages and reads what
/// the client sent.
class _FakeSocket implements PairingSocket {
  final StreamController<Object?> server = StreamController<Object?>();
  final List<Map<String, Object?>> sent = [];
  final Completer<void> sentHello = Completer<void>();
  bool closed = false;

  @override
  Stream<Object?> get messages => server.stream;

  @override
  void send(String text) {
    final m = (jsonDecode(text) as Map).cast<String, Object?>();
    sent.add(m);
    if (m['type'] == 'hello' && !sentHello.isCompleted) sentHello.complete();
  }

  @override
  Future<void> close() async {
    closed = true;
    if (!server.isClosed) unawaited(server.close());
  }

  void push(Map<String, Object?> m) => server.add(jsonEncode(m));
}

/// A dart:io pairing socket whose client-side [close] is dropped, so a test can
/// prove the RELAY is what ends the socket: the pairing socket is short-lived,
/// and the relay closes it right after `welcome`. [messages] is fed from a
/// listener the test owns, so dropping the close does not by itself end it.
class _RelayClosedSocket implements PairingSocket {
  _RelayClosedSocket(this._ws) {
    _ws.listen(
      _controller.add,
      onError: _controller.addError,
      onDone: _controller.close,
    );
  }

  final WebSocket _ws;
  final StreamController<Object?> _controller = StreamController<Object?>();

  @override
  Stream<Object?> get messages => _controller.stream;

  @override
  void send(String text) => _ws.add(text);

  @override
  Future<void> close() async {}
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

      final identity = _identityFromSeed(_hex(v['seed']! as String));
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
    final seed = Uint8List.fromList(List<int>.generate(32, (i) => i));
    final identity = _identityFromSeed(seed);
    final link = PairingLink.parse(
      'https://app.tunn.sh/pair#t=secret123&relay=wss%3A%2F%2Frelay.example.com%3A8443',
    );
    final nonce = Uint8List.fromList(List<int>.generate(32, (i) => 255 - i));

    late _FakeSocket socket;
    late List<(Uri, String)> connects;
    late PairingClient client;

    setUp(() {
      socket = _FakeSocket();
      connects = [];
      client = PairingClient(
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
      expect(connects.single.$2, 'https://app.tunn.sh');

      socket.push({'type': 'challenge', 'nonce': base64.encode(nonce)});
      await socket.sentHello.future;
      final hello = socket.sent.single;
      expect(hello.keys.toSet(), {'type', 'key', 'sig', 'token', 'label'});
      expect(hello['key'], identity.publicKeyOpenSsh);
      expect(hello['token'], 'secret123');
      expect(hello['label'], 'iphone');
      // The signature verifies over the relay's own Host (port kept).
      final verify = ed25519.VerifyKey(
        ed25519.SigningKey.fromSeed(seed).verifyKey.asTypedList,
      );
      final expected = signInMessage(
        nonce,
        'https://app.tunn.sh',
        'relay.example.com:8443',
      );
      expect(
        verify.verify(
          signature: ed25519.Signature(base64.decode(hello['sig']! as String)),
          message: expected,
        ),
        isTrue,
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
      final failing = PairingClient(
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
    // `welcome` (the socket is short-lived; the app's device presence rides its
    // SSH half). The client's own close is dropped for this test (see
    // _RelayClosedSocket), so the relay is the only side that can end the
    // socket: without its close, relayClosed never completes and the test
    // fails on the timeout.
    final server = await HttpServer.bind(InternetAddress.loopbackIPv4, 0);
    addTearDown(() => server.close(force: true));
    final seed = Uint8List.fromList(List<int>.generate(32, (i) => i * 3));
    final identity = _identityFromSeed(seed);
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
        final pubB64 = (hello['key']! as String).split(' ')[1];
        final blob = base64.decode(pubB64);
        final pub = blob.sublist(blob.length - 32);
        final ok = ed25519.VerifyKey(pub).verify(
          signature: ed25519.Signature(base64.decode(hello['sig']! as String)),
          message: signInMessage(nonce, origin ?? '', host),
        );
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
      'http://localhost:5173/pair#t=tok&relay=ws://127.0.0.1:${server.port}',
    );
    final pending = <String>[];
    final session = PairingClient(
      connect: (uri, {required origin}) async => _RelayClosedSocket(
        await WebSocket.connect(uri.toString(), headers: {'Origin': origin}),
      ),
    ).start(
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
    // The relay's close is what ends the socket; the client's own close was
    // dropped, so this never completes if the relay leaves the socket open.
    await relayClosed.future.timeout(const Duration(seconds: 5));
  });
}
