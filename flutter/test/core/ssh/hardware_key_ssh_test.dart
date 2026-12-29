import 'dart:convert';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/platform/key_bridge.g.dart';
import 'package:tunn_app/core/platform/pigeon_hardware_key_service.dart';
import 'package:tunn_app/core/ssh/ssh_client_factory.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';

import '../../support/hardware_key_doubles.dart';
import '../../support/test_ssh_key.dart';

String _hex(Uint8List bytes) => bytes
    .map((b) => b.toRadixString(16).padLeft(2, '0'))
    .join();

class _RecordingTunnDial implements TunnDial {
  String? lastKeyPem;
  TunnDialTarget? lastTarget;

  @override
  Future<SSHSocket> connect(
    TunnDialTarget target, {
    required String keyPem,
    required Duration timeout,
  }) async {
    lastTarget = target;
    lastKeyPem = keyPem;
    throw StateError('stop after capture');
  }
}

class _ThrowingKeyBridge extends KeyBridge {
  _ThrowingKeyBridge(this.error);

  final Object error;

  @override
  Future<bool> isHardwareKeySupported() async => throw error;

  @override
  Future<void> deleteHardwareKey(String keyId) async => throw error;
}

void main() {
  group('P-256 OpenSSH & DER codecs', () {
    test(
      'parseP256OpenSshPublicKeyUncompressed matches golden test vector',
      () {
        final parsed = parseP256OpenSshPublicKeyUncompressed(
          testP256PublicKeyOpenSsh,
        );
        expect(parsed, isNotNull);
        expect(parsed!.length, 65);
        expect(_hex(parsed), testP256PublicKeyUncompressedHex);

        // Comments are allowed on authorized_keys lines.
        final withComment = parseP256OpenSshPublicKeyUncompressed(
          '$testP256PublicKeyOpenSsh tunn-ios',
        );
        expect(withComment, parsed);

        // Wire re-encoding matches base64 blob from the OpenSSH public key line.
        final wire = encodeSshEcdsaP256PublicKeyBlob(parsed);
        final expectedWire = base64Decode(
          testP256PublicKeyOpenSsh.split(' ')[1],
        );
        expect(wire, expectedWire);
      },
    );

    test('parseP256OpenSshPublicKeyUncompressed rejects invalid inputs', () {
      expect(parseP256OpenSshPublicKeyUncompressed(''), isNull);
      expect(
        parseP256OpenSshPublicKeyUncompressed(testEd25519PublicKeyOpenSsh),
        isNull,
      );
      expect(
        parseP256OpenSshPublicKeyUncompressed('ecdsa-sha2-nistp256 not-b64!!'),
        isNull,
      );

      // Corrupt the last byte of Q so the point falls off the NIST P-256 curve.
      final validWire = Uint8List.fromList(
        base64Decode(testP256PublicKeyOpenSsh.split(' ')[1]),
      );
      validWire[validWire.length - 1] ^= 0x01;
      final offCurveLine = 'ecdsa-sha2-nistp256 ${base64Encode(validWire)}';
      expect(parseP256OpenSshPublicKeyUncompressed(offCurveLine), isNull);
    });

    test(
      'parseEcdsaP256SignatureDer decodes canonical DER and encodes RFC 5656 SSH signature',
      () {
        final r = FakeHardwareKeyService.defaultR; // MSB >= 0x80
        final s = FakeHardwareKeyService.defaultS; // MSB < 0x80
        final der = encodeEcdsaSignatureDer(r, s);

        final parsed = parseEcdsaP256SignatureDer(der);
        expect(parsed.r, r);
        expect(parsed.s, s);

        final sshSig = encodeSshEcdsaP256SignatureBlob(parsed.r, parsed.s);
        final view = ByteData.sublistView(sshSig);
        final algLen = view.getUint32(0);
        final alg = ascii.decode(sshSig.sublist(4, 4 + algLen));
        expect(alg, 'ecdsa-sha2-nistp256');

        final innerLen = view.getUint32(4 + algLen);
        final inner = sshSig.sublist(8 + algLen);
        expect(inner.length, innerLen);

        final innerView = ByteData.sublistView(inner);
        final rLen = innerView.getUint32(0);
        // r has MSB 0x8b so RFC 4251 mpint prepends a 0x00 sign byte (33 bytes).
        expect(rLen, 33);
        expect(inner[4], 0x00);
        expect(inner[5], 0x8b);

        final sOffset = 4 + rLen;
        final sLen = innerView.getUint32(sOffset);
        // s has MSB 0x12 so no 0x00 prefix (32 bytes).
        expect(sLen, 32);
        expect(inner[sOffset + 4], 0x12);
      },
    );

    test('parseEcdsaP256SignatureDer fails closed on malformed DER', () {
      final validDer = encodeEcdsaSignatureDer(
        FakeHardwareKeyService.defaultR,
        FakeHardwareKeyService.defaultS,
      );

      // Empty & trailing bytes.
      expect(
        () => parseEcdsaP256SignatureDer(Uint8List(0)),
        throwsFormatException,
      );
      expect(
        () => parseEcdsaP256SignatureDer(Uint8List.fromList([...validDer, 0])),
        throwsFormatException,
      );

      // Non-minimal leading zero on INTEGER.
      final nonMinimal = Uint8List.fromList([
        0x30,
        0x07,
        0x02,
        0x02,
        0x00,
        0x01,
        0x02,
        0x01,
        0x01,
      ]);
      expect(
        () => parseEcdsaP256SignatureDer(nonMinimal),
        throwsFormatException,
      );

      // Negative INTEGER (MSB set without leading 0x00).
      final negative = Uint8List.fromList([
        0x30,
        0x06,
        0x02,
        0x01,
        0x80,
        0x02,
        0x01,
        0x01,
      ]);
      expect(() => parseEcdsaP256SignatureDer(negative), throwsFormatException);

      // Zero component.
      final zeroR = Uint8List.fromList([
        0x30,
        0x06,
        0x02,
        0x01,
        0x00,
        0x02,
        0x01,
        0x01,
      ]);
      expect(() => parseEcdsaP256SignatureDer(zeroR), throwsFormatException);
    });
  });

  group('SshClientFactory hardware key wiring', () {
    test(
      'builds SSHCallbackKeyPair backed by KeyBridge.signHardwareKey for hardware targets',
      () async {
        final hw = FakeHardwareKeyService();
        final factory = SshClientFactory(hardwareKeyService: hw);
        const target = RoomTarget(
          id: 'tunn.room.node.workstation-a',
          name: 'workstation-a',
          host: 'workstation-a.tunn',
          port: 22,
          hardwareKeyId: 'tunn-device-hw1',
          hardwarePublicKeyOpenSsh: testP256PublicKeyOpenSsh,
        );

        final identities = factory.identitiesForTesting(target);
        expect(identities, isNotNull);
        expect(identities, hasLength(1));
        final pair = identities!.single;
        expect(pair, isA<SSHCallbackKeyPair>());
        expect(pair.type, 'ecdsa-sha2-nistp256');
        expect(pair.name, 'ecdsa-sha2-nistp256');

        // Public key blob matches canonical OpenSSH wire encoding.
        final expectedBlob = base64Decode(
          testP256PublicKeyOpenSsh.split(' ')[1],
        );
        expect(pair.toPublicKey().encode(), expectedBlob);

        // Async signing invokes KeyBridge and returns OpenSSH ECDSA signature.
        final challenge = Uint8List.fromList(utf8.encode('ssh-auth-challenge'));
        final signature = await pair.signAsync(challenge);
        expect(hw.signCalls, hasLength(1));
        expect(hw.signCalls.single.keyId, 'tunn-device-hw1');
        expect(hw.signCalls.single.payload, challenge);
        expect(
          signature.encode(),
          encodeSshEcdsaP256SignatureBlob(
            FakeHardwareKeyService.defaultR,
            FakeHardwareKeyService.defaultS,
          ),
        );

        // Synchronous sign throws on async callback; PEM export is forbidden.
        expect(() => pair.sign(challenge), throwsUnsupportedError);
        expect(pair.toPem, throwsUnsupportedError);
      },
    );

    test('fails closed when hardwareKeyService is not injected for a hardware target', () {
      final factory = SshClientFactory();
      const target = RoomTarget(
        id: 'tunn.room.node.a',
        name: 'a',
        host: 'a.tunn',
        port: 22,
        hardwareKeyId: 'hw-1',
        hardwarePublicKeyOpenSsh: testP256PublicKeyOpenSsh,
      );
      expect(
        () => factory.identitiesForTesting(target),
        throwsA(
          isA<AppFailure>().having(
            (e) => e.message,
            'message',
            'Hardware key signing is not configured for this SSH connection.',
          ),
        ),
      );
    });

    test('rejects invalid hardware public key fail-closed', () {
      final factory = SshClientFactory(
        hardwareKeyService: FakeHardwareKeyService(),
      );
      const badTarget = RoomTarget(
        id: 'tunn.room.node.a',
        name: 'a',
        host: 'a.tunn',
        port: 22,
        hardwareKeyId: 'hw-bad',
        hardwarePublicKeyOpenSsh: 'ssh-ed25519 invalid',
      );
      expect(
        () => factory.identitiesForTesting(badTarget),
        throwsA(isA<AppFailure>()),
      );
    });

    test('software PEM targets continue using SSHKeyPair.fromPem', () {
      final factory = SshClientFactory(
        hardwareKeyService: FakeHardwareKeyService(),
      );
      const swTarget = RoomTarget(
        id: 'tunn.room.node.a',
        name: 'a',
        host: 'a.tunn',
        port: 22,
        privateKey: testEd25519PrivateKeyPem,
      );
      final identities = factory.identitiesForTesting(swTarget);
      expect(identities, isNotNull);
      expect(identities, hasLength(1));
      expect(identities!.single, isNot(isA<SSHCallbackKeyPair>()));
      expect(identities.single.type, 'ssh-ed25519');
    });

    test('_tryTunnDial passes hardware JSON key specifier to TunnDial', () async {
      final dial = _RecordingTunnDial();
      const relay = RoomTarget(
        id: 'tunn.room.relay',
        name: 'tunn.sh',
        host: 'tunn.sh',
        port: 22,
        hardwareKeyId: 'tunn-device-hw1',
        hardwarePublicKeyOpenSsh: testP256PublicKeyOpenSsh,
        roomId: 'calm-otter-42',
      );
      const node = RoomTarget(
        id: 'tunn.room.node.workstation-a',
        name: 'workstation-a',
        host: 'workstation-a.tunn',
        port: 22,
        bastionHostId: 'tunn.room.relay',
        hardwareKeyId: 'tunn-device-hw1',
        hardwarePublicKeyOpenSsh: testP256PublicKeyOpenSsh,
        roomId: 'calm-otter-42',
      );
      final factory = SshClientFactory(
        tunnDial: dial,
        resolveBastionHost: (id) => id == relay.id ? relay : null,
        log: (_) {},
      );

      final socket = await factory.tunnDialForTesting(node);
      expect(socket, isNull); // _RecordingTunnDial threw after capturing
      expect(dial.lastKeyPem, isNotNull);
      final decoded = jsonDecode(dial.lastKeyPem!) as Map<String, Object?>;
      expect(decoded['hw_key_id'], 'tunn-device-hw1');
      expect(decoded['hw_public_key_openssh'], testP256PublicKeyOpenSsh);
    });

    test(
      'PigeonHardwareKeyService degrades gracefully when native plugin is absent',
      () async {
        final service = PigeonHardwareKeyService(
          bridge: _ThrowingKeyBridge(MissingPluginException('no KeyBridge')),
        );
        expect(await service.isHardwareKeySupported(), isFalse);
        await expectLater(service.deleteHardwareKey('any-key'), completes);

        final platformErrService = PigeonHardwareKeyService(
          bridge: _ThrowingKeyBridge(PlatformException(code: 'unavailable')),
        );
        expect(await platformErrService.isHardwareKeySupported(), isFalse);
      },
    );
  });
}
