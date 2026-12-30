import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/ssh/tunn_ssh_protocol.dart';

import '../../support/hardware_key_doubles.dart';
import '../../support/test_ssh_key.dart';

String _bytesToHex(Uint8List bytes) {
  final buf = StringBuffer();
  for (final b in bytes) {
    buf.write(b.toRadixString(16).padLeft(2, '0'));
  }
  return buf.toString();
}

void main() {
  group('P-256 public key parsing & hardware key specs', () {
    test('parseP256OpenSshPublicKeyUncompressed matches golden test vector', () {
      final parsed = parseP256OpenSshPublicKeyUncompressed(
        testP256PublicKeyOpenSsh,
      );
      expect(parsed, isNotNull);
      expect(parsed!.length, 65);
      expect(parsed[0], 0x04);
      expect(_bytesToHex(parsed), testP256PublicKeyUncompressedHex);

      final withComment = parseP256OpenSshPublicKeyUncompressed(
        '$testP256PublicKeyOpenSsh phone@tunn.sh',
      );
      expect(withComment, parsed);
    });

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

      // Corrupt last byte of Y coordinate so the point is off the NIST P-256 curve.
      final parts = testP256PublicKeyOpenSsh.split(' ');
      final wire = Uint8List.fromList(base64Decode(parts[1]));
      wire[wire.length - 1] ^= 0x01;
      final offCurveLine = 'ecdsa-sha2-nistp256 ${base64Encode(wire)}';
      expect(parseP256OpenSshPublicKeyUncompressed(offCurveLine), isNull);
    });

    test('RoomTarget.libtunnKeySpec and buildSshConnectRequest forward hardware key spec to libtunn', () {
      const relay = RoomTarget(
        id: '__room_relay__',
        name: 'tunn.sh',
        host: 'relay.example.com',
        port: 2222,
        hostKey: testEd25519PublicKeyOpenSsh,
      );
      const node = RoomTarget(
        id: 'room-node:workstation-a',
        name: 'workstation-a',
        host: 'workstation-a.tunn',
        port: 22,
        hardwareKeyId: 'tunn-device-hw1',
        hardwarePublicKeyOpenSsh: testP256PublicKeyOpenSsh,
        bastionHostId: '__room_relay__',
        hostKey: testEd25519PublicKeyOpenSsh,
        roomId: 'calm-otter-42',
      );

      expect(node.isHardwareKey, isTrue);
      final spec = jsonDecode(node.libtunnKeySpec) as Map<String, Object?>;
      expect(spec['hw_key_id'], 'tunn-device-hw1');
      expect(spec['hw_public_key_openssh'], testP256PublicKeyOpenSsh);

      final req = buildSshConnectRequest(
        node,
        mode: 'terminal',
        resolveRelayHost: (id) => id == relay.id ? relay : null,
        cols: 120,
        rows: 40,
        initialTabId: 'tab-2',
        keepSize: true,
      );
      final wire = req.toJson();
      expect(wire['mode'], 'terminal');
      expect(wire['relay'], 'relay.example.com:2222');
      expect(wire['target'], 'workstation-a.tunn');
      expect(wire['port'], '22');
      expect(wire['key_spec'], node.libtunnKeySpec);
      expect(wire['relay_host_key'], testEd25519PublicKeyOpenSsh);
      expect(wire['host_keys'], [testEd25519PublicKeyOpenSsh]);
      expect(wire['room'], 'calm-otter-42');
      expect(wire['cols'], 120);
      expect(wire['rows'], 40);
      expect(wire['initial_tab'], 'tab-2');
      expect(wire['keep_size'], isTrue);
    });

    test('buildSshConnectRequest falls back to relay roomId when host roomId is blank', () {
      const relay = RoomTarget(
        id: '__room_relay__',
        name: 'tunn.sh',
        host: 'relay.example.com',
        port: 22,
        hostKey: testEd25519PublicKeyOpenSsh,
        roomId: 'fallback-room-99',
      );
      const node = RoomTarget(
        id: 'room-node:workstation-b',
        name: 'workstation-b',
        host: 'workstation-b.tunn',
        port: 22,
        hardwareKeyId: 'tunn-device-hw1',
        hardwarePublicKeyOpenSsh: testP256PublicKeyOpenSsh,
        bastionHostId: '__room_relay__',
        hostKey: testEd25519PublicKeyOpenSsh,
        roomId: '   ',
      );

      final req = buildSshConnectRequest(
        node,
        mode: 'terminal',
        resolveRelayHost: (id) => id == relay.id ? relay : null,
      );
      expect(req.room, 'fallback-room-99');
      expect(req.toJson()['room'], 'fallback-room-99');
    });
  });
}
