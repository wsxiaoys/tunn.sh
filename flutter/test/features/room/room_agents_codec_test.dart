import 'dart:convert';
import 'dart:io';

import 'package:conduit/features/room/domain/room_agents_codec.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:crypto/crypto.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:pinenacl/ed25519.dart' as ed;
import 'package:pinenacl/x25519.dart';

Uint8List _hexDecode(String hex) {
  final out = Uint8List(hex.length ~/ 2);
  for (var i = 0; i < out.length; i++) {
    out[i] = int.parse(hex.substring(i * 2, i * 2 + 2), radix: 16);
  }
  return out;
}

/// Encodes a raw 32-byte Ed25519 public key into the OpenSSH wire blob:
/// `uint32(11) || "ssh-ed25519" || uint32(32) || pub(32)`.
Uint8List _encodeOpenSshEd25519Wire(Uint8List pub32) {
  const keyType = 'ssh-ed25519';
  final keyTypeBytes = ascii.encode(keyType);
  final out = Uint8List(4 + keyTypeBytes.length + 4 + pub32.length);
  final view = ByteData.sublistView(out);
  view.setUint32(0, keyTypeBytes.length);
  out.setRange(4, 4 + keyTypeBytes.length, keyTypeBytes);
  view.setUint32(4 + keyTypeBytes.length, pub32.length);
  out.setRange(4 + keyTypeBytes.length + 4, out.length, pub32);
  return out;
}

String _openSshAuthorizedKey(Uint8List pub32) =>
    'ssh-ed25519 ${base64Encode(_encodeOpenSshEd25519Wire(pub32))}';

String _sshFingerprint(Uint8List pub32) {
  final wire = _encodeOpenSshEd25519Wire(pub32);
  final digest = sha256.convert(wire).bytes;
  return 'SHA256:${base64Encode(digest).replaceAll('=', '')}';
}

RoomAgentsBlob _sealPayload({
  required Uint8List hostSeed,
  required Uint8List recipientSeed,
  required String roomId,
  required String plaintext,
}) {
  final hostSigning = ed.SigningKey.fromSeed(hostSeed);
  final recipientPriv = PrivateKey.fromSeed(recipientSeed);
  final recipientSigning = ed.SigningKey.fromSeed(recipientSeed);
  final recipientPub = Uint8List.fromList(
    recipientSigning.verifyKey.asTypedList,
  );
  final dek = Uint8List.fromList(List<int>.generate(32, (i) => i + 7));
  final sealedDek = SealedBox(recipientPriv.publicKey).encrypt(dek);
  final encrypted = SecretBox(
    dek,
  ).encrypt(Uint8List.fromList(utf8.encode(plaintext)));
  final ct = base64Encode(encrypted.asTypedList);
  final sig = hostSigning
      .sign(Uint8List.fromList(utf8.encode('$roomId:$ct')))
      .signature
      .asTypedList;
  return RoomAgentsBlob(
    ct: ct,
    sig: base64Encode(sig),
    keys: {_sshFingerprint(recipientPub): base64Encode(sealedDek)},
  );
}

void main() {
  final fixtureFile = File('../internal/proto/testdata/agents_envelope.json');
  final fixture =
      jsonDecode(fixtureFile.readAsStringSync()) as Map<String, Object?>;

  final hostSeed = _hexDecode(fixture['host_seed']! as String);
  final recipientSeed = _hexDecode(fixture['recipient_seed']! as String);
  final roomId = fixture['room_id']! as String;
  final plaintext = fixture['plaintext']! as String;
  final expectedDek = _hexDecode(fixture['dek']! as String);
  final ct = fixture['ct']! as String;
  final sig = fixture['sig']! as String;
  final keys = (fixture['keys']! as Map<String, Object?>).map(
    (k, v) => MapEntry(k, v! as String),
  );

  final hostPub = Uint8List.fromList(
    ed.SigningKey.fromSeed(hostSeed).verifyKey.asTypedList,
  );
  final hostKeyLine = _openSshAuthorizedKey(hostPub);
  final goldenBlob = RoomAgentsBlob(ct: ct, sig: sig, keys: keys);

  group('golden vector (internal/proto/testdata/agents_envelope.json)', () {
    test('recipient seed derives the SSH fingerprint present in keys', () {
      final recipientSigning = ed.SigningKey.fromSeed(recipientSeed);
      final recipientPub = Uint8List.fromList(
        recipientSigning.verifyKey.asTypedList,
      );
      final fp = _sshFingerprint(recipientPub);

      expect(keys.keys, hasLength(1));
      expect(keys.keys.single, fp);
      // Confirm X25519 private key derivation succeeds from the same 32B seed.
      expect(PrivateKey.fromSeed(recipientSeed).length, 32);
    });

    test('verifies sig against host pub over room_id + ":" + ct', () {
      final sigBytes = base64Decode(sig);
      final message = Uint8List.fromList(utf8.encode('$roomId:$ct'));
      final verified = ed.VerifyKey(
        hostPub,
      ).verify(signature: ed.Signature(sigBytes), message: message);

      expect(verified, isTrue);
    });

    test('unseals keys.single with recipient X25519 private key to DEK', () {
      final recipientX25519 = PrivateKey.fromSeed(recipientSeed);
      final unsealedDek = SealedBox(
        recipientX25519,
      ).decrypt(base64Decode(keys.values.single));

      expect(unsealedDek, expectedDek);
    });

    test('decrypts ct with DEK to UTF-8 plaintext', () {
      final decrypted = SecretBox(
        expectedDek,
      ).decrypt(EncryptedMessage.fromList(base64Decode(ct)));

      expect(utf8.decode(decrypted), plaintext);
    });

    test('openRoomAgentsBlob decodes golden fixture end to end', () {
      final agents = openRoomAgentsBlob(
        blob: goldenBlob,
        roomId: roomId,
        hostKey: hostKeyLine,
        recipientSeed: recipientSeed,
      );

      expect(agents, hasLength(1));
      final agent = agents.single;
      expect(agent.tab, 'pane-1');
      expect(agent.title, 'fix bug');
      expect(agent.workspace, 'ws-1');
      expect(agent.workspaceLabel, 'api');
      expect(agent.state, AgentState.blocked);
      expect(agent.kind, AgentBlockedKind.permission);
      expect(agent.since, '2026-12-04T12:00:00Z');
    });

    test('RoomInfo.withDecodedAgents extracts seed from identity PEM', () {
      final recipientSigning = ed.SigningKey.fromSeed(recipientSeed);
      final keyPair = OpenSSHEd25519KeyPair(
        Uint8List.fromList(recipientSigning.verifyKey.asTypedList),
        Uint8List.fromList(recipientSigning.asTypedList),
        '',
      );
      final identity = RoomIdentity(
        privateKeyPem: keyPair.toPem(),
        publicKeyOpenSsh: _openSshAuthorizedKey(
          Uint8List.fromList(recipientSigning.verifyKey.asTypedList),
        ),
        fingerprintSha256: keys.keys.single,
      );

      final info = RoomInfo.fromJson({
        'room': roomId,
        'self': 'me',
        'nodes': [
          {
            'name': 'laptop',
            'online': true,
            'host_key': hostKeyLine,
            'blob': {'ct': ct, 'sig': sig, 'keys': keys},
          },
        ],
      });

      expect(info.nodes.single.agents, isEmpty);
      final decoded = info.withDecodedAgents(identity);
      expect(decoded.nodes.single.agents, hasLength(1));
      expect(decoded.nodes.single.agents.single.title, 'fix bug');
    });
  });

  group('fail-closed negative cases', () {
    test('tampered ct returns empty list', () {
      final tamperedCtBytes = Uint8List.fromList(base64Decode(ct));
      tamperedCtBytes[tamperedCtBytes.length - 1] ^= 0xff;
      final tampered = RoomAgentsBlob(
        ct: base64Encode(tamperedCtBytes),
        sig: sig,
        keys: keys,
      );

      expect(
        openRoomAgentsBlob(
          blob: tampered,
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        ),
        isEmpty,
      );
    });

    test('tampered sig returns empty list', () {
      final tamperedSigBytes = Uint8List.fromList(base64Decode(sig));
      tamperedSigBytes[0] ^= 0x01;
      final tampered = RoomAgentsBlob(
        ct: ct,
        sig: base64Encode(tamperedSigBytes),
        keys: keys,
      );

      expect(
        openRoomAgentsBlob(
          blob: tampered,
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        ),
        isEmpty,
      );
    });

    test('empty keys map returns empty list', () {
      final emptyKeys = RoomAgentsBlob(ct: ct, sig: sig, keys: const {});

      expect(
        openRoomAgentsBlob(
          blob: emptyKeys,
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        ),
        isEmpty,
      );
    });

    test('keys map with two entries returns empty list', () {
      final twoKeys = RoomAgentsBlob(
        ct: ct,
        sig: sig,
        keys: {...keys, 'SHA256:second': keys.values.single},
      );

      expect(
        openRoomAgentsBlob(
          blob: twoKeys,
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        ),
        isEmpty,
      );
    });

    test(
      'node with no blob yields no agents even if legacy agents field exists',
      () {
        final recipientSigning = ed.SigningKey.fromSeed(recipientSeed);
        final keyPair = OpenSSHEd25519KeyPair(
          Uint8List.fromList(recipientSigning.verifyKey.asTypedList),
          Uint8List.fromList(recipientSigning.asTypedList),
          '',
        );
        final identity = RoomIdentity(
          privateKeyPem: keyPair.toPem(),
          publicKeyOpenSsh: _openSshAuthorizedKey(
            Uint8List.fromList(recipientSigning.verifyKey.asTypedList),
          ),
          fingerprintSha256: keys.keys.single,
        );

        final info = RoomInfo.fromJson({
          'room': roomId,
          'self': 'me',
          'nodes': [
            {
              'name': 'laptop',
              'online': true,
              'host_key': hostKeyLine,
              'agents': [
                {'tab': 'p1', 'title': 'plaintext-spoof', 'state': 'working'},
              ],
            },
          ],
        });

        expect(info.nodes.single.agentsBlob, isNull);
        expect(info.nodes.single.agents, isEmpty);
        expect(info.withDecodedAgents(identity).nodes.single.agents, isEmpty);
      },
    );
  });

  group('payload entry validation', () {
    test(
      'drops invalid entries, strips control bytes, truncates UTF-8 safely, caps at 32',
      () {
        // 45 three-byte UTF-8 runes ('é' is 2 bytes, '€' is 3 bytes -> 40 * 3 = 120 bytes).
        final longUtf8 = List.filled(45, '€').join();
        final entries = <Map<String, Object?>>[
          // Valid entry with control chars and >120-byte UTF-8 title.
          {
            'tab': 'tab\x00-\x1f1\x7f\u0085',
            'title': '\x07$longUtf8',
            'workspace': 'ws\n1',
            'workspace_label': 'lbl\t1',
            'state': 'working',
            'kind': 'permission', // ignored because not blocked
            'since': '2026-12-04T12:00:00Z',
          },
          // Invalid: empty tab.
          {'tab': '', 'title': 'no-tab', 'state': 'working'},
          // Invalid: unknown state.
          {'tab': 'bad-state', 'state': 'exploding'},
          // Invalid: unparseable since.
          {'tab': 'bad-since', 'state': 'idle', 'since': 'yesterday'},
          // Add 35 more valid entries to test the 32-entry cap.
          for (var i = 0; i < 35; i++)
            {'tab': 'extra-$i', 'title': 't$i', 'state': 'idle'},
        ];

        final blob = _sealPayload(
          hostSeed: hostSeed,
          recipientSeed: recipientSeed,
          roomId: roomId,
          plaintext: jsonEncode({'agents': entries}),
        );

        final agents = openRoomAgentsBlob(
          blob: blob,
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        );

        expect(agents, hasLength(32));
        expect(agents.first.tab, 'tab-1');
        expect(utf8.encode(agents.first.title).length, lessThanOrEqualTo(120));
        expect(agents.first.title, List.filled(40, '€').join());
        expect(agents.first.workspace, 'ws1');
        expect(agents.first.workspaceLabel, 'lbl1');
        expect(agents.first.state, AgentState.working);
        expect(agents.first.kind, isNull);
      },
    );
  });
}
