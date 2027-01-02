import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/push/domain/push_keychain_material.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import '../../support/core_doubles.dart';
import '../../support/test_ssh_key.dart';

Uint8List _hexDecode(String hex) {
  final out = Uint8List(hex.length ~/ 2);
  for (var i = 0; i < out.length; i++) {
    out[i] = int.parse(hex.substring(i * 2, i * 2 + 2), radix: 16);
  }
  return out;
}

RoomIdentity _buildIdentityFromFixture(Map<String, Object?> map) {
  final seed = _hexDecode(map['seed']! as String);
  final sshPub = map['ssh_pub']! as String;
  final pub = parseEd25519HostKey(sshPub)!;
  return RoomIdentity(
    privateKeyPem: encodeOpenSshEd25519Pem(seed, pub),
    publicKeyOpenSsh: sshPub,
    fingerprintSha256: map['fingerprint']! as String,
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
  final firstValid =
      (agentsEnvelope['valid']! as List<Object?>).first!
          as Map<String, Object?>;

  final recipientSeed = _hexDecode(recipientIdentityMap['seed']! as String);
  final hostKeyLine = hostIdentity['ssh_pub']! as String;
  final roomId = firstValid['room_id']! as String;
  final ct = firstValid['ct']! as String;
  final sig = firstValid['sig']! as String;
  final keys = (firstValid['keys']! as Map<String, Object?>).map(
    (k, v) => MapEntry(k, v! as String),
  );
  final sampleBlob = PresenceBlob(ct: ct, sig: sig, keys: keys);

  group('golden identity & host key helpers', () {
    test(
      'identities derivations match golden fixture (Dart -> Swift NSE keychain contract)',
      () {
        final parsedHostPub = parseEd25519HostKey(hostKeyLine);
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

          final identity = _buildIdentityFromFixture(map);
          expect(identitySeed32(identity), seed, reason: '$label seed');
          expect(
            deriveX25519PrivHex(
              identity,
              decoder: CryptoRoomAgentsDecoder(backendProvider: () => null),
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
              'status': 'online',
              'host_key': hostKeyLine,
            },
          ],
        });
        expect(extractNodeHostKeysHex(roomInfo), {
          'workstation-a': hostIdentity['ed25519_pub'],
        });
      },
    );

    test('parseEd25519HostKey rejects malformed lines', () {
      expect(parseEd25519HostKey(''), isNull);
      expect(parseEd25519HostKey('ssh-ed25519'), isNull);
      expect(parseEd25519HostKey('ssh-ed25519 not-base64!!'), isNull);
      expect(parseEd25519HostKey('ssh-rsa AAAA'), isNull);
      expect(parseEd25519HostKey('no-pty $hostKeyLine'), isNull);
      expect(parseEd25519HostKey('  $hostKeyLine user@host  '), isNotNull);
    });

    test('identitySeed32 returns null for non-Ed25519 or invalid PEM', () {
      const invalid = RoomIdentity(
        privateKeyPem: 'not a pem',
        publicKeyOpenSsh: '',
        fingerprintSha256: '',
      );
      expect(identitySeed32(invalid), isNull);
    });
  });

  group('CryptoRoomAgentsDecoder FFI wiring', () {
    test(
      'forwards arguments to TunnDialBackend and decodes full agent list',
      () {
        final backend = FakeTunnDialBackend.named(
          openRoomAgentsBlobReply: jsonEncode({
            'ok': true,
            'agents': [
              {
                'tab': 't-1',
                'title': 'Antigravity',
                'app': 'antigravity',
                'workspace': '/home/dev/app',
                'workspace_label': 'app',
                'cwd': '~/Projects/app',
                'cwd_label': 'app',
                'state': 'blocked',
                'kind': 'permission',
                'msg': 'Allow command?',
                'prev_msg': true,
                'progress': 45,
                'since': '2026-12-06T08:01:00Z',
              },
              {
                'tab': 't-2',
                'state': 'done',
                'msg': '',
                'prev_msg': true,
                'progress': 100,
              },
            ],
          }),
        );
        final decoder = CryptoRoomAgentsDecoder(backend: backend);

        final agents = decoder.tryOpenPresenceBlob(
          blob: sampleBlob,
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        );

        expect(backend.openRoomAgentsBlobCalls, hasLength(1));
        final call = backend.openRoomAgentsBlobCalls.single;
        expect(jsonDecode(call['blobJson']!), {
          'ct': ct,
          'sig': sig,
          'keys': keys,
        });
        expect(call['roomId'], roomId);
        expect(call['hostKey'], hostKeyLine);
        expect(call['recipientSeedB64'], base64Encode(recipientSeed));

        expect(agents, isNotNull);
        expect(agents, hasLength(2));
        final a1 = agents![0];
        expect(a1.tab, 't-1');
        expect(a1.title, 'Antigravity');
        expect(a1.app, 'antigravity');
        expect(a1.workspace, '/home/dev/app');
        expect(a1.workspaceLabel, 'app');
        expect(a1.cwd, '~/Projects/app');
        expect(a1.cwdLabel, 'app');
        expect(a1.state, AgentState.blocked);
        expect(a1.kind, AgentBlockedKind.permission);
        expect(a1.status.msg, 'Allow command?');
        expect(a1.status.prevMsg, isTrue);
        expect(a1.status.progress, 45);
        expect(a1.since, '2026-12-06T08:01:00Z');
        expect(a1.status.since, '2026-12-06T08:01:00Z');

        // Empty msg forces prevMsg to false even if native reply set it.
        final a2 = agents[1];
        expect(a2.tab, 't-2');
        expect(a2.state, AgentState.done);
        expect(a2.status.msg, isEmpty);
        expect(a2.status.prevMsg, isFalse);
        expect(a2.status.progress, 100);
      },
    );

    test('distinguishes verified empty list from fail-closed null', () {
      final backend = FakeTunnDialBackend.named(
        openRoomAgentsBlobReply: '{"ok":true,"agents":[]}',
      );
      final decoder = CryptoRoomAgentsDecoder(backend: backend);

      final agents = decoder.tryOpenPresenceBlob(
        blob: sampleBlob,
        roomId: roomId,
        hostKey: hostKeyLine,
        recipientSeed: recipientSeed,
      );
      expect(agents, isNotNull);
      expect(agents, isEmpty);
    });

    test('fails closed to null when backend is unavailable or omitted', () {
      for (final decoder in [
        const CryptoRoomAgentsDecoder(),
        CryptoRoomAgentsDecoder(backendProvider: () => null),
      ]) {
        expect(
          decoder.tryOpenPresenceBlob(
            blob: sampleBlob,
            roomId: roomId,
            hostKey: hostKeyLine,
            recipientSeed: recipientSeed,
          ),
          isNull,
        );
      }
    });

    test('fails closed without calling backend on invalid preconditions', () {
      final backend = FakeTunnDialBackend.named(
        openRoomAgentsBlobReply: '{"ok":true,"agents":[]}',
      );
      final decoder = CryptoRoomAgentsDecoder(backend: backend);

      expect(
        decoder.tryOpenPresenceBlob(
          blob: sampleBlob,
          roomId: '',
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        ),
        isNull,
      );
      expect(
        decoder.tryOpenPresenceBlob(
          blob: sampleBlob,
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: Uint8List(31),
        ),
        isNull,
      );
      expect(
        decoder.tryOpenPresenceBlob(
          blob: PresenceBlob(ct: '', sig: sig, keys: keys),
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        ),
        isNull,
      );
      expect(
        decoder.tryOpenPresenceBlob(
          blob: PresenceBlob(ct: ct, sig: '', keys: keys),
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        ),
        isNull,
      );
      expect(
        decoder.tryOpenPresenceBlob(
          blob: PresenceBlob(ct: ct, sig: sig, keys: const {}),
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        ),
        isNull,
      );
      expect(
        decoder.tryOpenPresenceBlob(
          blob: PresenceBlob(
            ct: ct,
            sig: sig,
            keys: {...keys, 'SHA256:second': keys.values.single},
          ),
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        ),
        isNull,
      );
      expect(backend.openRoomAgentsBlobCalls, isEmpty);
    });

    test(
      'fails closed to null on ok:false, malformed JSON, or backend throw',
      () {
        for (final reply in [
          '{"ok":false}',
          '{"ok":false,"error":"bad sig"}',
          '{"ok":true}',
          '{"ok":true,"agents":null}',
          '{"ok":true,"agents":"not-a-list"}',
          'not json',
          '[]',
        ]) {
          final backend = FakeTunnDialBackend(
            '{}',
            openRoomAgentsBlobReply: reply,
          );
          final decoder = CryptoRoomAgentsDecoder(backend: backend);
          expect(
            decoder.tryOpenPresenceBlob(
              blob: sampleBlob,
              roomId: roomId,
              hostKey: hostKeyLine,
              recipientSeed: recipientSeed,
            ),
            isNull,
            reason: reply,
          );
        }

        final throwingBackend = FakeTunnDialBackend(
          '{}',
          onOpenRoomAgentsBlob:
              ({
                required blobJson,
                required roomId,
                required hostKey,
                required recipientSeedB64,
              }) => throw StateError('ffi boom'),
        );
        expect(
          CryptoRoomAgentsDecoder(backend: throwingBackend).tryOpenPresenceBlob(
            blob: sampleBlob,
            roomId: roomId,
            hostKey: hostKeyLine,
            recipientSeed: recipientSeed,
          ),
          isNull,
        );
      },
    );

    test(
      'RoomInfo.withDecodedAgents extracts seed and ignores legacy plaintext agents',
      () {
        final identity = _buildIdentityFromFixture(recipientIdentityMap);
        final backend = FakeTunnDialBackend.named(
          openRoomAgentsBlobReply: jsonEncode({
            'ok': true,
            'agents': [
              {'tab': 'pane-1', 'title': 'fix bug', 'state': 'blocked'},
            ],
          }),
        );
        final decoder = CryptoRoomAgentsDecoder(backend: backend);

        final info = RoomInfo.fromJson({
          'room': roomId,
          'self': 'me',
          'nodes': [
            {
              'name': 'workstation-a',
              'status': 'online',
              'host_key': hostKeyLine,
              'presence': {
                'agents': {'ct': ct, 'sig': sig, 'keys': keys},
              },
            },
            {
              'name': 'legacy-node',
              'status': 'online',
              'host_key': hostKeyLine,
              'agents': [
                {'tab': 'p1', 'title': 'plaintext-spoof', 'state': 'working'},
              ],
            },
          ],
        });

        final decoded = info.withDecodedAgents(identity, decoder: decoder);
        final ws = decoded.nodes.firstWhere((n) => n.name == 'workstation-a');
        expect(ws.hasVerifiedAgentsSnapshot, isTrue);
        expect(ws.agents, hasLength(1));
        expect(ws.agents.single.title, 'fix bug');

        final legacy = decoded.nodes.firstWhere((n) => n.name == 'legacy-node');
        expect(legacy.agentsPresence, isNull);
        expect(legacy.hasVerifiedAgentsSnapshot, isFalse);
        expect(legacy.agents, isEmpty);
      },
    );

    test(
      'parses multiline snippet preserving newlines, stripping controls, and enforcing bounds',
      () {
        final longCjk = List.filled(120, '中').join(); // 360 UTF-8 bytes > 300
        final backend = FakeTunnDialBackend.named(
          openRoomAgentsBlobReply: jsonEncode({
            'ok': true,
            'agents': [
              {
                'tab': 'p1',
                'state': 'blocked',
                'kind': 'permission',
                'snippet':
                    'drop0\r\n\r\n  line1\x00\x07  \n\tline2\x7f\nline3\u0085\nline4\nline5\n\n',
              },
              {'tab': 'p2', 'state': 'error', 'snippet': longCjk},
              {'tab': 'p3', 'state': 'done', 'snippet': 'All tests passed'},
              {'tab': 'p4', 'state': 'error', 'snippet': 12345},
            ],
          }),
        );
        final decoder = CryptoRoomAgentsDecoder(backend: backend);
        final got = decoder.tryOpenPresenceBlob(
          blob: sampleBlob,
          roomId: roomId,
          hostKey: hostKeyLine,
          recipientSeed: recipientSeed,
        );
        expect(got, isNotNull);
        expect(got, hasLength(4));
        expect(got![0].snippet, 'line1\nline2\nline3\nline4\nline5');
        expect(utf8.encode(got[1].snippet).length, 300);
        expect(got[1].snippet, List.filled(100, '中').join());
        expect(got[2].snippet, isEmpty);
        expect(got[3].snippet, isEmpty);
      },
    );
  });

  group('parseOpenSshEd25519Seed32', () {
    test(
      'extracts exact 32-byte seed from valid PEM and rejects malformed/encrypted/non-ed25519 PEMs',
      () {
        final pub = parseEd25519HostKey(
          recipientIdentityMap['ssh_pub']! as String,
        )!;
        final pem = encodeOpenSshEd25519Pem(
          recipientSeed,
          pub,
          comment: 'dev@box',
        );
        expect(parseOpenSshEd25519Seed32(pem), recipientSeed);

        // Missing headers / invalid base64 / wrong magic
        expect(parseOpenSshEd25519Seed32(''), isNull);
        expect(parseOpenSshEd25519Seed32('not a pem'), isNull);
        expect(
          parseOpenSshEd25519Seed32(
            '-----BEGIN OPENSSH PRIVATE KEY-----\n!!!not-b64!!!\n-----END OPENSSH PRIVATE KEY-----\n',
          ),
          isNull,
        );
        expect(
          parseOpenSshEd25519Seed32(
            '-----BEGIN OPENSSH PRIVATE KEY-----\n${base64Encode(utf8.encode('wrong-magic'))}\n-----END OPENSSH PRIVATE KEY-----\n',
          ),
          isNull,
        );

        // Corrupt checkint / cipher / padding fails closed
        final rawBody = base64Decode(
          pem
              .replaceAll('-----BEGIN OPENSSH PRIVATE KEY-----', '')
              .replaceAll('-----END OPENSSH PRIVATE KEY-----', '')
              .replaceAll(RegExp(r'\s+'), ''),
        );
        final badCipher = Uint8List.fromList(rawBody);
        // Flip first byte of "none" cipher (offset 15 + 4 = 19)
        badCipher[19] ^= 0x01;
        expect(
          parseOpenSshEd25519Seed32(
            '-----BEGIN OPENSSH PRIVATE KEY-----\n${base64Encode(badCipher)}\n-----END OPENSSH PRIVATE KEY-----\n',
          ),
          isNull,
        );

        final badEnd = Uint8List.fromList(rawBody);
        badEnd[badEnd.length - 1] ^= 0xFF;
        expect(
          parseOpenSshEd25519Seed32(
            '-----BEGIN OPENSSH PRIVATE KEY-----\n${base64Encode(badEnd)}\n-----END OPENSSH PRIVATE KEY-----\n',
          ),
          isNull,
        );
      },
    );
  });
}
