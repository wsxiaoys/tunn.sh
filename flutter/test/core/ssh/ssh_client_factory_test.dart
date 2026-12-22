import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:crypto/crypto.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/ssh/bastion_ssh_socket.dart';
import 'package:tunn_app/core/ssh/ssh_client_factory.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';

import '../../support/core_doubles.dart';
import '../../support/test_ssh_key.dart';

Uint8List _md5OfBase64(String b64) =>
    Uint8List.fromList(md5.convert(base64Decode(b64)).bytes);

void main() {
  group('verifySshHostKey', () {
    final ed25519Blob = testEd25519PublicKeyOpenSsh.split(' ')[1];
    final ed25519Fp = _md5OfBase64(ed25519Blob);

    final rsaRawBlob = Uint8List.fromList(List<int>.generate(40, (i) => i + 7));
    final rsaB64 = base64Encode(rsaRawBlob);
    final rsaLine = 'ssh-rsa $rsaB64';
    final rsaFp = Uint8List.fromList(md5.convert(rsaRawBlob).bytes);

    test('fails closed when expectedAuthorizedKey is empty or blank by default', () {
      expect(verifySshHostKey('', 'ssh-ed25519', ed25519Fp), isFalse);
      expect(verifySshHostKey('   \t\n  ', 'ssh-ed25519', ed25519Fp), isFalse);
    });

    test('accepts empty or blank expectedAuthorizedKey only when allowUnpinned is true', () {
      expect(
        verifySshHostKey('', 'ssh-ed25519', ed25519Fp, allowUnpinned: true),
        isTrue,
      );
      expect(
        verifySshHostKey(
          '   \t\n  ',
          'ssh-ed25519',
          ed25519Fp,
          allowUnpinned: true,
        ),
        isTrue,
      );
      // Even with allowUnpinned: true, a non-empty malformed or mismatched key
      // must still fail closed.
      final badFp = Uint8List.fromList(ed25519Fp)..[0] ^= 0x01;
      expect(
        verifySshHostKey(
          testEd25519PublicKeyOpenSsh,
          'ssh-ed25519',
          badFp,
          allowUnpinned: true,
        ),
        isFalse,
      );
      expect(
        verifySshHostKey(
          'ssh-ed25519',
          'ssh-ed25519',
          ed25519Fp,
          allowUnpinned: true,
        ),
        isFalse,
      );
    });

    test('accepts matching pinned ed25519 key with optional whitespace and comment', () {
      expect(
        verifySshHostKey(
          testEd25519PublicKeyOpenSsh,
          'ssh-ed25519',
          ed25519Fp,
        ),
        isTrue,
      );
      expect(
        verifySshHostKey(
          '  $testEd25519PublicKeyOpenSsh   relay@tunn.sh  ',
          'ssh-ed25519',
          ed25519Fp,
        ),
        isTrue,
      );
    });

    test('accepts ssh-rsa pin for ssh-rsa, rsa-sha2-256, and rsa-sha2-512', () {
      expect(verifySshHostKey(rsaLine, 'ssh-rsa', rsaFp), isTrue);
      expect(verifySshHostKey(rsaLine, 'rsa-sha2-256', rsaFp), isTrue);
      expect(verifySshHostKey(rsaLine, 'rsa-sha2-512', rsaFp), isTrue);
    });

    test('rejects key type mismatch including reverse rsa-sha2 alias', () {
      expect(
        verifySshHostKey(testEd25519PublicKeyOpenSsh, 'ssh-rsa', ed25519Fp),
        isFalse,
      );
      expect(
        verifySshHostKey(
          testEd25519PublicKeyOpenSsh,
          'ecdsa-sha2-nistp256',
          ed25519Fp,
        ),
        isFalse,
      );
      expect(
        verifySshHostKey('rsa-sha2-256 $rsaB64', 'ssh-rsa', rsaFp),
        isFalse,
      );
    });

    test('rejects mismatched fingerprint bytes (first or last byte flipped)', () {
      final firstFlipped = Uint8List.fromList(ed25519Fp)..[0] ^= 0x01;
      final lastFlipped = Uint8List.fromList(ed25519Fp)
        ..[ed25519Fp.length - 1] ^= 0x80;

      expect(
        verifySshHostKey(
          testEd25519PublicKeyOpenSsh,
          'ssh-ed25519',
          firstFlipped,
        ),
        isFalse,
      );
      expect(
        verifySshHostKey(
          testEd25519PublicKeyOpenSsh,
          'ssh-ed25519',
          lastFlipped,
        ),
        isFalse,
      );
    });

    test('rejects presented fingerprint with wrong digest length', () {
      final shortFp = Uint8List.sublistView(ed25519Fp, 0, 15);
      final sha256Fp = Uint8List.fromList(
        sha256.convert(base64Decode(ed25519Blob)).bytes,
      );

      expect(
        verifySshHostKey(testEd25519PublicKeyOpenSsh, 'ssh-ed25519', shortFp),
        isFalse,
      );
      expect(
        verifySshHostKey(testEd25519PublicKeyOpenSsh, 'ssh-ed25519', sha256Fp),
        isFalse,
      );
    });

    test('fails closed on malformed authorized_keys line or bad base64', () {
      expect(verifySshHostKey('ssh-ed25519', 'ssh-ed25519', ed25519Fp), isFalse);
      expect(
        verifySshHostKey(
          'ssh-ed25519 !!!not-base64!!!',
          'ssh-ed25519',
          ed25519Fp,
        ),
        isFalse,
      );
    });
  });

  group('defaultTunnDial configuration', () {
    tearDown(() => setDefaultTunnDialForTesting(null));

    test('caches injected dial and null without re-probing', () {
      final fakeDial = FakeTunnDial();
      configureDefaultTunnDial(fakeDial);
      expect(defaultTunnDial(), same(fakeDial));

      setDefaultTunnDialForTesting(null);
      expect(defaultTunnDial(), isNull);
    });
  });

  group('SshClientFactory bastion profile resolution', () {
    const relay = RoomTarget(
      id: 'relay-1',
      name: 'relay',
      host: 'relay.example.com',
      port: 2222,
      bastionHostId: 'chained-bastion',
    );

    test('returns null when bastionHostId is empty or whitespace', () {
      final factory = SshClientFactory(tunnDial: FakeTunnDial());
      const direct = RoomTarget(
        id: 'n1',
        name: 'n1',
        host: '10.0.0.1',
        port: 22,
        bastionHostId: '   ',
      );
      expect(factory.referencedBastionProfileForTesting(direct), isNull);
    });

    test('trims bastionHostId and clears nested bastionHostId on resolved target', () {
      String? requestedId;
      final factory = SshClientFactory(
        resolveBastionHost: (id) {
          requestedId = id;
          return id == 'relay-1' ? relay : null;
        },
        tunnDial: FakeTunnDial(),
      );
      const node = RoomTarget(
        id: 'node-1',
        name: 'node-1',
        host: 'node.tunn',
        port: 22,
        bastionHostId: '  relay-1  ',
      );

      final resolved = factory.referencedBastionProfileForTesting(node);
      expect(requestedId, 'relay-1');
      expect(resolved, isNotNull);
      expect(resolved!.id, 'relay-1');
      expect(resolved.host, 'relay.example.com');
      expect(resolved.port, 2222);
      expect(resolved.bastionHostId, isEmpty);
      expect(resolved.hasBastion, isFalse);
    });

    test('throws AppFailure when bastion cannot be resolved', () {
      final factory = SshClientFactory(
        resolveBastionHost: (_) => null,
        tunnDial: FakeTunnDial(),
      );
      const node = RoomTarget(
        id: 'node-1',
        name: 'node-1',
        host: 'node.tunn',
        port: 22,
        bastionHostId: 'missing',
      );

      expect(
        () => factory.referencedBastionProfileForTesting(node),
        throwsA(
          isA<AppFailure>().having(
            (e) => e.message,
            'message',
            'The bastion machine for this host is no longer available.',
          ),
        ),
      );
    });

    test('throws AppFailure when a host references itself as its own bastion', () {
      const selfHost = RoomTarget(
        id: 'same-id',
        name: 'self',
        host: 'self.tunn',
        port: 22,
        bastionHostId: 'same-id',
      );
      final factory = SshClientFactory(
        resolveBastionHost: (_) => selfHost,
        tunnDial: FakeTunnDial(),
      );

      expect(
        () => factory.referencedBastionProfileForTesting(selfHost),
        throwsA(
          isA<AppFailure>().having(
            (e) => e.message,
            'message',
            'A machine cannot use itself as its own bastion.',
          ),
        ),
      );
    });
  });

  group('SshClientFactory.tunnDialForTesting', () {
    const relay = RoomTarget(
      id: 'relay-1',
      name: 'tunn.sh',
      host: 'relay.example.com',
      port: 2222,
      hostKey: testEd25519PublicKeyOpenSsh,
    );

    tearDown(() => setDefaultTunnDialForTesting(null));

    test('returns null when defaultTunnDial is null', () async {
      setDefaultTunnDialForTesting(null);
      final factory = SshClientFactory(
        resolveBastionHost: (id) => id == 'relay-1' ? relay : null,
      );
      const node = RoomTarget(
        id: 'gpu',
        name: 'gpu',
        host: 'gpu.tunn',
        port: 22,
        privateKey: testEd25519PrivateKeyPem,
        bastionHostId: 'relay-1',
      );

      expect(await factory.tunnDialForTesting(node), isNull);
    });

    test('trims host and key, forwards port, relayHostKey, and timeout', () async {
      final dial = _RecordingTunnDial();
      final factory = SshClientFactory(
        resolveBastionHost: (id) => id == 'relay-1' ? relay : null,
        tunnDial: dial,
      );
      const node = RoomTarget(
        id: 'gpu',
        name: 'gpu',
        host: '  gpu.tunn  ',
        port: 2202,
        privateKey: '  $testEd25519PrivateKeyPem  ',
        connectionTimeoutSeconds: 27,
        bastionHostId: 'relay-1',
      );

      final socket = await factory.tunnDialForTesting(node);

      expect(socket, same(dial.socket));
      expect(dial.lastTarget!.relay, 'relay.example.com');
      expect(dial.lastTarget!.relayPort, 2222);
      expect(dial.lastTarget!.target, 'gpu.tunn');
      expect(dial.lastTarget!.port, 2202);
      expect(dial.lastTarget!.relayHostKey, testEd25519PublicKeyOpenSsh);
      expect(dial.lastKeyPem, testEd25519PrivateKeyPem.trim());
      expect(dial.lastTimeout, const Duration(seconds: 27));
    });
  });

  group('SshClientFactory.connect', () {
    tearDown(() => setDefaultTunnDialForTesting(null));

    test(
      'direct TCP connect trims host/username, passes timeout, loads key, and wires host-key verification',
      () async {
        final fakeSocket = FakeSshSocket();
        String? dialedHost;
        int? dialedPort;
        Duration? dialedTimeout;

        final factory = SshClientFactory(
          tunnDial: FakeTunnDial(),
          tcpConnect: (host, port, {required Duration timeout}) async {
            dialedHost = host;
            dialedPort = port;
            dialedTimeout = timeout;
            return fakeSocket;
          },
        );

        const target = RoomTarget(
          id: 'direct-1',
          name: 'direct',
          host: '  192.168.1.50  ',
          port: 2222,
          username: '  alice  ',
          privateKey: testEd25519PrivateKeyPem,
          connectionTimeoutSeconds: 9,
          hostKey: testEd25519PublicKeyOpenSsh,
        );

        final client = await factory.connect(target);
        addTearDown(() async {
          client.close();
          await fakeSocket.close();
        });

        expect(dialedHost, '192.168.1.50');
        expect(dialedPort, 2222);
        expect(dialedTimeout, const Duration(seconds: 9));
        expect(client.socket, same(fakeSocket));
        expect(client.username, 'alice');
        expect(client.identities, isNotNull);
        expect(client.identities, hasLength(1));

        final ed25519Blob = testEd25519PublicKeyOpenSsh.split(' ')[1];
        final goodFp = _md5OfBase64(ed25519Blob);
        final badFp = Uint8List.fromList(goodFp)..[0] ^= 0xFF;

        expect(
          await client.onVerifyHostKey!('ssh-ed25519', goodFp),
          isTrue,
        );
        expect(
          await client.onVerifyHostKey!('ssh-ed25519', badFp),
          isFalse,
        );
      },
    );

    test('direct TCP connect leaves identities null when privateKey is empty and fails closed when hostKey is empty', () async {
      final fakeSocket = FakeSshSocket();
      final factory = SshClientFactory(
        tunnDial: FakeTunnDial(),
        tcpConnect: (_, _, {required Duration timeout}) async => fakeSocket,
      );

      const target = RoomTarget(
        id: 'direct-nokey',
        name: 'direct-nokey',
        host: '10.0.0.2',
        port: 22,
      );

      final client = await factory.connect(target);
      addTearDown(() async {
        client.close();
        await fakeSocket.close();
      });

      expect(client.identities, isNull);
      final ed25519Blob = testEd25519PublicKeyOpenSsh.split(' ')[1];
      final fp = _md5OfBase64(ed25519Blob);
      expect(await client.onVerifyHostKey!('ssh-ed25519', fp), isFalse);
    });

    test('destroys opened socket and throws AppFailure when privateKey PEM is invalid', () async {
      final fakeSocket = FakeSshSocket();
      final factory = SshClientFactory(
        tunnDial: FakeTunnDial(),
        tcpConnect: (_, _, {required Duration timeout}) async => fakeSocket,
      );

      const target = RoomTarget(
        id: 'bad-key',
        name: 'bad-key',
        host: '10.0.0.2',
        port: 22,
        privateKey: 'not-a-valid-pem-key',
      );

      await expectLater(
        factory.connect(target),
        throwsA(
          isA<AppFailure>()
              .having(
                (e) => e.message,
                'message',
                'Private key could not be loaded.',
              )
              .having((e) => e.cause, 'cause', isNotNull),
        ),
      );
      expect(fakeSocket.destroyed, isTrue);
    });

    test('connects tunn node via tunnDial without invoking tcpConnect', () async {
      final dial = FakeTunnDial();
      var tcpCalled = false;
      const relay = RoomTarget(
        id: 'relay-1',
        name: 'relay',
        host: 'tunn.sh',
        port: 22,
      );
      const node = RoomTarget(
        id: 'node-gpu',
        name: 'gpu',
        host: 'gpu.tunn',
        port: 22,
        privateKey: testEd25519PrivateKeyPem,
        bastionHostId: 'relay-1',
      );

      final factory = SshClientFactory(
        resolveBastionHost: (id) => id == 'relay-1' ? relay : null,
        tunnDial: dial,
        tcpConnect: (_, _, {required Duration timeout}) async {
          tcpCalled = true;
          return FakeSshSocket();
        },
      );

      final client = await factory.connect(node);
      addTearDown(() async {
        client.close();
        await dial.socket.close();
      });

      expect(tcpCalled, isFalse);
      expect(client.socket, same(dial.socket));
      expect(dial.lastTarget!.target, 'gpu.tunn');
    });

    test(
      'falls back to bastion when tunnDial fails, logs dial error, and wraps bastion dial failure in AppFailure',
      () async {
        final dial = FakeTunnDial(fail: true);
        final logs = <String>[];
        String? tcpHost;
        int? tcpPort;
        const relay = RoomTarget(
          id: 'relay-1',
          name: 'relay',
          host: 'relay.example.com',
          port: 2222,
          username: 'jump',
        );
        const node = RoomTarget(
          id: 'node-gpu',
          name: 'gpu',
          host: 'gpu.tunn',
          port: 22,
          privateKey: testEd25519PrivateKeyPem,
          bastionHostId: 'relay-1',
        );

        final factory = SshClientFactory(
          resolveBastionHost: (id) => id == 'relay-1' ? relay : null,
          tunnDial: dial,
          tcpConnect: (host, port, {required Duration timeout}) async {
            tcpHost = host;
            tcpPort = port;
            throw const SocketException('Network unreachable');
          },
          log: logs.add,
        );

        await expectLater(
          factory.connect(node),
          throwsA(
            isA<AppFailure>()
                .having(
                  (e) => e.message,
                  'message',
                  'Could not reach gpu.tunn:22 through the bastion jump@relay.example.com:2222.',
                )
                .having((e) => e.cause, 'cause', isA<SocketException>()),
          ),
        );
        expect(tcpHost, 'relay.example.com');
        expect(tcpPort, 2222);
        expect(logs, hasLength(1));
        expect(logs.single, contains('tunnDial failed for gpu.tunn'));
        expect(logs.single, contains('falling back to bastion'));
      },
    );

    test(
      'rethrows and logs host-key verification errors from tunnDial without falling back to bastion',
      () async {
        final logs = <String>[];
        var tcpCalled = false;
        const relay = RoomTarget(
          id: 'relay-1',
          name: 'relay',
          host: 'relay.example.com',
          port: 2222,
          hostKey: testEd25519PublicKeyOpenSsh,
        );
        const node = RoomTarget(
          id: 'node-gpu',
          name: 'gpu',
          host: 'gpu.tunn',
          port: 22,
          privateKey: testEd25519PrivateKeyPem,
          bastionHostId: 'relay-1',
        );

        final factory = SshClientFactory(
          resolveBastionHost: (id) => id == 'relay-1' ? relay : null,
          tunnDial: _ThrowingTunnDial(
            const AppFailure(
              'Could not start the tunn dial link.',
              'ssh: handshake failed: knownhosts: key mismatch',
            ),
          ),
          tcpConnect: (_, _, {required Duration timeout}) async {
            tcpCalled = true;
            return FakeSshSocket();
          },
          log: logs.add,
        );

        await expectLater(
          factory.connect(node),
          throwsA(
            isA<AppFailure>().having(
              (e) => e.cause,
              'cause',
              'ssh: handshake failed: knownhosts: key mismatch',
            ),
          ),
        );
        expect(tcpCalled, isFalse);
        expect(logs, hasLength(1));
        expect(
          logs.single,
          contains('tunnDial host-key verification failed for gpu.tunn'),
        );
      },
    );

    test(
      'bastion fallback rethrows AppFailure from bastion connect without double-wrapping',
      () async {
        final bastionSocket = FakeSshSocket();
        const badKeyRelay = RoomTarget(
          id: 'relay-bad-key',
          name: 'relay',
          host: 'relay.example.com',
          port: 22,
          privateKey: 'corrupted-key',
        );
        const node = RoomTarget(
          id: 'node-gpu',
          name: 'gpu',
          host: 'gpu.tunn',
          port: 22,
          privateKey: testEd25519PrivateKeyPem,
          bastionHostId: 'relay-bad-key',
        );

        final factory = SshClientFactory(
          resolveBastionHost: (id) => id == 'relay-bad-key' ? badKeyRelay : null,
          tunnDial: FakeTunnDial(fail: true),
          tcpConnect: (_, _, {required Duration timeout}) async => bastionSocket,
        );

        await expectLater(
          factory.connect(node),
          throwsA(
            isA<AppFailure>().having(
              (e) => e.message,
              'message',
              'Private key could not be loaded.',
            ),
          ),
        );
        expect(bastionSocket.destroyed, isTrue);
      },
    );
  });

  group('BastionSshSocket', () {
    test('forwards stream/sink/done and closes tunnel and bastion once', () async {
      final tunnel = FakeSshSocket();
      var bastionCloseCount = 0;
      final socket = BastionSshSocket(
        tunnel: tunnel,
        closeBastion: () => bastionCloseCount += 1,
      );

      final received = <Uint8List>[];
      final sub = socket.stream.listen(received.add);
      addTearDown(sub.cancel);

      tunnel.receive([1, 2, 3]);
      socket.sink.add([4, 5]);
      expect(received, [Uint8List.fromList([1, 2, 3])]);
      expect(tunnel.written, [
        [4, 5],
      ]);
      expect(socket.done, same(tunnel.done));

      await socket.close();
      expect(tunnel.closed, isTrue);
      expect(bastionCloseCount, 1);

      // Subsequent close and destroy are idempotent.
      await socket.close();
      socket.destroy();
      expect(bastionCloseCount, 1);
    });

    test('destroys tunnel and still closes bastion when tunnel.close throws', () async {
      final tunnel = _ThrowingCloseSocket();
      var bastionCloseCount = 0;
      final socket = BastionSshSocket(
        tunnel: tunnel,
        closeBastion: () => bastionCloseCount += 1,
      );

      await socket.close();
      expect(tunnel.destroyed, isTrue);
      expect(bastionCloseCount, 1);
    });

    test('destroy tears down tunnel and bastion once', () async {
      final tunnel = FakeSshSocket();
      var bastionCloseCount = 0;
      final socket = BastionSshSocket(
        tunnel: tunnel,
        closeBastion: () => bastionCloseCount += 1,
      );

      socket.destroy();
      expect(tunnel.destroyed, isTrue);
      expect(bastionCloseCount, 1);

      socket.destroy();
      await socket.close();
      expect(bastionCloseCount, 1);
    });

    test('close times out and destroys a stuck tunnel', () async {
      final tunnel = FakeSshSocket()..completeClose = false;
      var bastionClosed = false;
      final bastion = BastionSshSocket(
        tunnel: tunnel,
        closeBastion: () => bastionClosed = true,
        closeTimeout: const Duration(milliseconds: 20),
      );

      await bastion.close();

      expect(tunnel.destroyed, isTrue);
      expect(bastionClosed, isTrue);
    });
  });
}

class _RecordingTunnDial extends FakeTunnDial {
  Duration? lastTimeout;

  @override
  Future<SSHSocket> connect(
    TunnDialTarget target, {
    required String keyPem,
    required Duration timeout,
  }) {
    lastTimeout = timeout;
    return super.connect(target, keyPem: keyPem, timeout: timeout);
  }
}

class _ThrowingTunnDial implements TunnDial {
  _ThrowingTunnDial(this.error);

  final Object error;

  @override
  Future<SSHSocket> connect(
    TunnDialTarget target, {
    required String keyPem,
    required Duration timeout,
  }) async {
    throw error;
  }
}

class _ThrowingCloseSocket extends FakeSshSocket {
  @override
  Future<void> close() async {
    throw StateError('tunnel close failed');
  }
}
