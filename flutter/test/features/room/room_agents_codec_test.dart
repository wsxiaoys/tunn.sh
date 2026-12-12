import 'dart:convert';
import 'dart:io';

import 'package:crypto/crypto.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:pinenacl/ed25519.dart' as ed;
import 'package:pinenacl/x25519.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/push/domain/push_keychain_material.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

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
  final fixtureFile = File('../testdata/envelopes/vectors.json');
  final fixture =
      jsonDecode(fixtureFile.readAsStringSync()) as Map<String, Object?>;

  final identities = fixture['identities']! as Map<String, Object?>;
  final hostIdentity = identities['host']! as Map<String, Object?>;
  final recipientIdentityMap = identities['recipient']! as Map<String, Object?>;
  final otherRecipientIdentityMap =
      identities['other_recipient']! as Map<String, Object?>;

  final agentsEnvelope = fixture['agents_envelope']! as Map<String, Object?>;
  final validVectors = (agentsEnvelope['valid']! as List<Object?>)
      .cast<Map<String, Object?>>();
  final invalidVectors = (agentsEnvelope['invalid']! as List<Object?>)
      .cast<Map<String, Object?>>();

  final hostSeed = _hexDecode(hostIdentity['seed']! as String);
  final recipientSeed = _hexDecode(recipientIdentityMap['seed']! as String);
  final hostKeyLine = hostIdentity['ssh_pub']! as String;

  final firstValid = validVectors.first;
  final roomId = firstValid['room_id']! as String;
  final ct = firstValid['ct']! as String;
  final sig = firstValid['sig']! as String;
  final keys = (firstValid['keys']! as Map<String, Object?>).map(
    (k, v) => MapEntry(k, v! as String),
  );

  RoomIdentity buildIdentityFromSeed(
    Uint8List seed, {
    required String fingerprint,
  }) {
    final signing = ed.SigningKey.fromSeed(seed);
    final pub = Uint8List.fromList(signing.verifyKey.asTypedList);
    final keyPair = OpenSSHEd25519KeyPair(
      pub,
      Uint8List.fromList(signing.asTypedList),
      '',
    );
    return RoomIdentity(
      privateKeyPem: keyPair.toPem(),
      publicKeyOpenSsh: _openSshAuthorizedKey(pub),
      fingerprintSha256: fingerprint,
    );
  }

  /// Seals [entries] with the golden host/recipient/room and opens the result,
  /// optionally rewriting the values the opener sees to model a replay,
  /// wrong-recipient, or malformed-host-key frame.
  List<RoomAgent> openEntries(
    List<Map<String, Object?>> entries, {
    String? openRoomId,
    String? openHostKey,
    Uint8List? openSeed,
  }) {
    final blob = _sealPayload(
      hostSeed: hostSeed,
      recipientSeed: recipientSeed,
      roomId: roomId,
      plaintext: jsonEncode({'agents': entries}),
    );
    return openRoomAgentsBlob(
      blob: blob,
      roomId: openRoomId ?? roomId,
      hostKey: openHostKey ?? hostKeyLine,
      recipientSeed: openSeed ?? recipientSeed,
    );
  }

  group('golden vectors (testdata/envelopes/vectors.json)', () {
    test(
      'identities derivations match golden fixture (Dart -> Swift NSE keychain contract)',
      () {
        final parsedHostPub = parseEd25519HostKey(
          hostIdentity['ssh_pub']! as String,
        );
        expect(parsedHostPub, isNotNull);
        expect(
          bytesToLowerHexForTest(parsedHostPub!),
          hostIdentity['ed25519_pub'],
        );

        for (final entry in [
          ('recipient', recipientIdentityMap),
          ('other_recipient', otherRecipientIdentityMap),
        ]) {
          final label = entry.$1;
          final map = entry.$2;
          final seed = _hexDecode(map['seed']! as String);
          final parsedPub = parseEd25519HostKey(map['ssh_pub']! as String);
          expect(parsedPub, isNotNull, reason: '$label ssh_pub');
          expect(
            bytesToLowerHexForTest(parsedPub!),
            map['ed25519_pub'],
            reason: '$label ed25519_pub',
          );

          final identity = buildIdentityFromSeed(
            seed,
            fingerprint: map['fingerprint']! as String,
          );
          expect(identitySeed32(identity), seed, reason: '$label seed');
          expect(
            deriveX25519PrivHex(
              identity,
              decoder: const CryptoRoomAgentsDecoder(),
            ),
            map['x25519_priv_unclamped'],
            reason: '$label x25519_priv_unclamped',
          );
        }

        final roomInfo = RoomInfo.fromJson({
          'room': roomId,
          'self': 'me',
          'nodes': [
            {
              'name': 'workstation-a',
              'online': true,
              'host_key': hostKeyLine,
            },
          ],
        });
        expect(extractNodeHostKeysHex(roomInfo), {
          'workstation-a': hostIdentity['ed25519_pub'],
        });
      },
    );

    for (final vec in validVectors) {
      test('valid vector: ${vec['name']}', () {
        final vecKeys = (vec['keys']! as Map<String, Object?>).map(
          (k, v) => MapEntry(k, v! as String),
        );
        final blob = RoomAgentsBlob(
          ct: vec['ct']! as String,
          sig: vec['sig']! as String,
          keys: vecKeys,
        );
        final agents = openRoomAgentsBlob(
          blob: blob,
          roomId: vec['room_id']! as String,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        );

        final expected = (vec['expected_agents']! as List<Object?>)
            .cast<Map<String, Object?>>();
        expect(agents, hasLength(expected.length));

        for (var i = 0; i < expected.length; i++) {
          final got = agents[i];
          final exp = expected[i];
          expect(got.tab, exp['tab']);
          expect(got.title, exp['title'] as String? ?? '');
          expect(got.app, exp['app'] as String? ?? '');
          expect(got.workspace, exp['workspace'] as String? ?? '');
          expect(got.workspaceLabel, exp['workspace_label'] as String? ?? '');
          expect(got.cwdLabel, exp['cwd_label'] as String? ?? '');
          expect(got.state, AgentState.fromWire(exp['state']));
          final expKind = exp['kind'] as String?;
          expect(
            got.kind,
            expKind == null ? null : AgentBlockedKind.fromWire(expKind),
          );
          expect(got.status.msg, exp['msg'] as String? ?? '');
          expect(got.status.prevMsg, exp['prev_msg'] as bool? ?? false);
          expect(got.status.progress, exp['progress'] as int?);
          expect(got.since, exp['since'] as String? ?? '');
          expect(got.status.since, exp['since'] as String? ?? '');
        }
      });
    }

    for (final vec in invalidVectors) {
      test('invalid vector fails closed: ${vec['name']}', () {
        final vecKeys = (vec['keys']! as Map<String, Object?>).map(
          (k, v) => MapEntry(k, v! as String),
        );
        final blob = RoomAgentsBlob(
          ct: vec['ct']! as String,
          sig: vec['sig']! as String,
          keys: vecKeys,
        );
        final agents = openRoomAgentsBlob(
          blob: blob,
          roomId: vec['room_id']! as String,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        );
        expect(agents, isEmpty, reason: vec['reason']! as String);
      });
    }

    test('RoomInfo.withDecodedAgents extracts seed from identity PEM', () {
      final identity = buildIdentityFromSeed(
        recipientSeed,
        fingerprint: recipientIdentityMap['fingerprint']! as String,
      );

      final info = RoomInfo.fromJson({
        'room': roomId,
        'self': 'me',
        'nodes': [
          {
            'name': 'workstation-a',
            'online': true,
            'host_key': hostKeyLine,
            'blob': {'ct': ct, 'sig': sig, 'keys': keys},
          },
        ],
      });

      expect(info.nodes.single.agents, isEmpty);
      final decoded = info.withDecodedAgents(
        identity,
        decoder: const CryptoRoomAgentsDecoder(),
      );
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
        expect(
          info
              .withDecodedAgents(
                identity,
                decoder: const CryptoRoomAgentsDecoder(),
              )
              .nodes
              .single
              .agents,
          isEmpty,
        );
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

  group('since / kind mirror the Go producer bounds', () {
    List<Map<String, Object?>> one(
      String since, {
      String state = 'idle',
      String? kind,
    }) => [
      {
        'tab': 'p1',
        'state': state,
        'kind': ?kind,
        if (since.isNotEmpty) 'since': since,
      },
    ];

    test('accepts canonical and valid-offset since values', () {
      for (final since in const [
        '2026-12-04T12:00:00Z',
        '2026-12-04T12:00:00.123456789Z',
        '2026-12-04T12:00:00+07:00',
        '2026-12-04T12:00:00-00:00',
        '2024-02-29T12:00:00Z', // leap day
      ]) {
        expect(openEntries(one(since)), hasLength(1), reason: since);
      }
    });

    test('rejects out-of-range and oversized since values', () {
      final oversized = '2026-12-04T12:00:00.${'0' * 500}Z';
      for (final since in [
        '2026-02-31T12:00:00Z', // day out of range
        '2026-13-45T25:61:61+99:99', // every component out of range
        '2026-00-00T00:00:00Z',
        '2026-12-04T12:00:60Z', // second out of range
        '2026-12-04T12:00:00+99:99', // offset minute out of range
        '2026-12-04T12:00:00+24:00', // offset hour out of range
        'yesterday',
        '2026-12-04T12:00:00', // missing zone
        '2026-12-04T12:00:00.Z', // dot with no digits
        '2026-12-04t12:00:00z', // lowercase, rejected by Go too
        oversized,
      ]) {
        expect(openEntries(one(since)), isEmpty, reason: since);
      }
    });

    test('keeps the entries with a valid since and drops the ones without', () {
      final agents = openEntries([
        {'tab': 'good', 'state': 'working', 'since': '2026-12-04T12:00:00Z'},
        {'tab': 'bad', 'state': 'working', 'since': '2026-02-31T12:00:00Z'},
      ]);
      expect(agents.map((a) => a.tab), ['good']);
    });

    test('drops a non-empty kind on a non-blocked state (Go ValidAgentKind)', () {
      expect(
        openEntries(one('', state: 'working', kind: 'permission')),
        isEmpty,
      );
    });

    test('drops an unknown kind on blocked', () {
      expect(openEntries(one('', state: 'blocked', kind: 'bogus')), isEmpty);
    });

    test('keeps a known kind on blocked', () {
      final agents = openEntries(one('', state: 'blocked', kind: 'auth'));
      expect(agents, hasLength(1));
      expect(agents.single.kind, AgentBlockedKind.auth);
    });
  });

  group('fail-closed on adversarial frames', () {
    test('a frame sealed for another room does not replay', () {
      expect(
        openEntries([
          {'tab': 'p1', 'state': 'idle'},
        ], openRoomId: 'other-room'),
        isEmpty,
      );
    });

    test('a malformed host key yields no agents', () {
      expect(
        openEntries([
          {'tab': 'p1', 'state': 'idle'},
        ], openHostKey: 'ssh-ed25519 not-base64!!'),
        isEmpty,
      );
    });

    test('a different recipient seed cannot unseal the DEK', () {
      final wrongSeed = Uint8List.fromList(List<int>.filled(32, 0xAB));
      expect(
        openEntries([
          {'tab': 'p1', 'state': 'idle'},
        ], openSeed: wrongSeed),
        isEmpty,
      );
    });

    test('a tampered keys entry yields no agents', () {
      final sealed = Uint8List.fromList(base64Decode(keys.values.single));
      sealed[sealed.length - 1] ^= 0x01;
      final blob = RoomAgentsBlob(
        ct: ct,
        sig: sig,
        keys: {keys.keys.single: base64Encode(sealed)},
      );
      expect(
        openRoomAgentsBlob(
          blob: blob,
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        ),
        isEmpty,
      );
    });

    test('invalid JSON inside an authentic blob yields no agents', () {
      final blob = _sealPayload(
        hostSeed: hostSeed,
        recipientSeed: recipientSeed,
        roomId: roomId,
        plaintext: 'not json at all',
      );
      expect(
        openRoomAgentsBlob(
          blob: blob,
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        ),
        isEmpty,
      );
    });
  });

  group('rich metadata fields (app, msg, prev_msg, progress, cwd_label)', () {
    test('parses and sanitizes rich agent fields onto RoomAgent and AgentStatus', () {
      final agents = openEntries([
        {
          'tab': 't-1',
          'title': 'Antigravity',
          'app': 'antigravity\x07',
          'workspace': '/home/dev/app',
          'workspace_label': 'app',
          'cwd': '  ~/Projects/app\x1b  ',
          'cwd_label': 'app\x1b',
          'state': 'working',
          'msg': '  Investigating\nreconnect  ',
          'prev_msg': true,
          'progress': 45,
          'since': '2026-12-06T08:01:00Z',
        },
        {
          'tab': 't-2',
          'title': 'Done tab',
          'app': 'claude',
          'state': 'done',
          'msg': '',
          'prev_msg': true,
          'progress': 100,
          'since': '2026-12-06T07:50:00Z',
        },
        {
          'tab': 't-3',
          'title': 'Zero progress',
          'state': 'working',
          'progress': 0,
        },
      ]);

      expect(agents, hasLength(3));
      final a1 = agents[0];
      expect(a1.app, 'antigravity');
      expect(a1.cwd, '~/Projects/app');
      expect(a1.cwdLabel, 'app');
      expect(a1.since, '2026-12-06T08:01:00Z');
      expect(a1.status.msg, 'Investigatingreconnect');
      expect(a1.status.prevMsg, isTrue);
      expect(a1.status.progress, 45);
      expect(a1.status.since, '2026-12-06T08:01:00Z');

      // Empty msg forces prevMsg to false.
      final a2 = agents[1];
      expect(a2.status.msg, isEmpty);
      expect(a2.status.prevMsg, isFalse);
      expect(a2.status.progress, 100);

      // 0 is a valid progress boundary.
      expect(agents[2].status.progress, 0);
    });

    test('rejects entries with invalid progress or prev_msg while keeping valid siblings', () {
      final agents = openEntries([
        {'tab': 'bad-high', 'state': 'working', 'progress': 101},
        {'tab': 'bad-neg', 'state': 'working', 'progress': -1},
        {'tab': 'bad-float', 'state': 'working', 'progress': 50.5},
        {'tab': 'bad-str', 'state': 'working', 'progress': '50'},
        {'tab': 'bad-prev', 'state': 'working', 'prev_msg': 'yes'},
        {
          'tab': 'good',
          'state': 'working',
          'app': 'codex',
          'msg': 'Running checks',
          'progress': 80,
        },
      ]);

      expect(agents, hasLength(1));
      expect(agents.single.tab, 'good');
      expect(agents.single.app, 'codex');
      expect(agents.single.status.progress, 80);
    });
  });
}
