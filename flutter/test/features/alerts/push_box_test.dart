import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:conduit/features/alerts/domain/alert_prefs.dart';
import 'package:conduit/features/alerts/domain/push_box.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:pinenacl/ed25519.dart' as ed25519;

Uint8List _hex(String s) => Uint8List.fromList([
  for (var i = 0; i < s.length; i += 2)
    int.parse(s.substring(i, i + 2), radix: 16),
]);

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

void main() {
  group('push_box cross-language vectors', () {
    test('opens the Go-sealed box from testdata/webproto/vectors.json', () {
      final raw = File('../testdata/webproto/vectors.json').readAsStringSync();
      final vectors = (jsonDecode(raw) as Map).cast<String, Object?>();
      final push = (vectors['push']! as Map).cast<String, Object?>();

      final identity = _identityFromSeed(_hex(push['box_seed']! as String));
      final sealed = push['box_ciphertext_b64']! as String;
      final expectedJson =
          (jsonDecode(push['box_plaintext']! as String) as Map)
              .cast<String, Object?>();
      final expected = PushAlertPayload.fromJson(expectedJson);

      final opened = openPushBox(identity, sealed);
      expect(opened, isNotNull);
      expect(opened, expected);
      expect(opened!.room, 'calm-otter-01');
      expect(opened.node, 'workstation-a');
      expect(opened.tab, 'w1:t1');
      expect(opened.kind, AlertKind.permission);
      expect(opened.body, 'Allow git push?');

      // A different key (e.g. the edge's own key) cannot open the box.
      final other = _identityFromSeed(
        Uint8List.fromList(List<int>.generate(32, (i) => i + 1)),
      );
      expect(openPushBox(other, sealed), isNull);

      // The Go push registration vector matches Dart's AlertPrefs JSON shape.
      final reg = (jsonDecode(push['register']! as String) as Map)
          .cast<String, Object?>();
      final parsedPrefs = AlertPrefs.fromJson(
        (reg['prefs']! as Map).cast<String, Object?>(),
      );
      expect(parsedPrefs.toJson(), reg['prefs']);
    });

    test('round-trips a sealed box with x25519 public key and rejects tampering', () {
      final identity = _identityFromSeed(
        Uint8List.fromList(List<int>.generate(32, (i) => i * 7 + 3)),
      );
      final priv = x25519PrivateKeyFromIdentity(identity);
      expect(priv, isNotNull);

      const payload = PushAlertPayload(
        room: 'amber-otter-01',
        node: 'workstation-b',
        tab: 'w2:t3',
        kind: AlertKind.done,
        title: 'workstation-b · build',
        body: 'Finished',
        ts: 1700000100,
      );
      final sealed = sealPushBoxForPublicKey(priv!.publicKey, payload);
      expect(openPushBox(identity, sealed), payload);

      // Flipping a bit in the ciphertext fails authentication.
      final bytes = Uint8List.fromList(base64.decode(sealed));
      bytes[bytes.length - 1] ^= 0xff;
      expect(openPushBox(identity, base64.encode(bytes)), isNull);
    });
  });
}
