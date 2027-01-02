import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/native/tunn_native_library.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import '../../support/native_test_helpers.dart';
import '../../support/test_ssh_key.dart';

Uint8List _hexDecode(String hex) {
  final out = Uint8List(hex.length ~/ 2);
  for (var i = 0; i < out.length; i++) {
    out[i] = int.parse(hex.substring(i * 2, i * 2 + 2), radix: 16);
  }
  return out;
}

void main() {
  final fixtureFile = File('../testdata/envelopes/vectors.json');
  final fixture =
      jsonDecode(fixtureFile.readAsStringSync()) as Map<String, Object?>;

  final identities = fixture['identities']! as Map<String, Object?>;
  final hostIdentity = identities['host']! as Map<String, Object?>;
  final recipientIdentityMap = identities['recipient']! as Map<String, Object?>;
  final agentsEnvelope = fixture['agents_envelope']! as Map<String, Object?>;
  final validVectors = (agentsEnvelope['valid']! as List<Object?>)
      .cast<Map<String, Object?>>();
  final invalidVectors = (agentsEnvelope['invalid']! as List<Object?>)
      .cast<Map<String, Object?>>();

  final recipientSeed = _hexDecode(recipientIdentityMap['seed']! as String);
  final hostKeyLine = hostIdentity['ssh_pub']! as String;

  CryptoRoomAgentsDecoder? openNativeDecoder() {
    final existingDylib = requireOrSkipBuiltLibtunnDylib();
    if (existingDylib == null) {
      return null;
    }
    final native = TunnNativeLibrary.tryLoad(
      isIOS: false,
      overridePath: existingDylib,
      environment: const {},
    );
    final dial = native?.dial;
    if (dial == null) {
      fail('Failed to load libtunn dial symbols from $existingDylib');
    }
    return CryptoRoomAgentsDecoder(backend: dial);
  }

  group(
    'PresenceBlob FFI golden vectors (testdata/envelopes/vectors.json)',
    () {
      for (final vec in validVectors) {
        test('valid vector: ${vec['name']}', () {
          final decoder = openNativeDecoder();
          if (decoder == null) {
            return;
          }

          final vecKeys = (vec['keys']! as Map<String, Object?>).map(
            (k, v) => MapEntry(k, v! as String),
          );
          final blob = PresenceBlob(
            ct: vec['ct']! as String,
            sig: vec['sig']! as String,
            keys: vecKeys,
          );
          final agents = decoder.tryOpenPresenceBlob(
            blob: blob,
            roomId: vec['room_id']! as String,
            hostKey: hostKeyLine,
            recipientSeed: recipientSeed,
          );

          expect(agents, isNotNull);
          final expected = (vec['expected_agents']! as List<Object?>)
              .cast<Map<String, Object?>>();
          expect(agents, hasLength(expected.length));

          for (var i = 0; i < expected.length; i++) {
            final got = agents![i];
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
          final decoder = openNativeDecoder();
          if (decoder == null) {
            return;
          }

          final vecKeys = (vec['keys']! as Map<String, Object?>).map(
            (k, v) => MapEntry(k, v! as String),
          );
          final blob = PresenceBlob(
            ct: vec['ct']! as String,
            sig: vec['sig']! as String,
            keys: vecKeys,
          );
          final agents = decoder.tryOpenPresenceBlob(
            blob: blob,
            roomId: vec['room_id']! as String,
            hostKey: hostKeyLine,
            recipientSeed: recipientSeed,
          );
          expect(agents, isNull, reason: vec['reason']! as String);
        });
      }

      test(
        'RoomInfo.withDecodedAgents end-to-end through real libtunn FFI',
        () {
          final decoder = openNativeDecoder();
          if (decoder == null) {
            return;
          }

          final firstValid = validVectors.first;
          final sshPub = recipientIdentityMap['ssh_pub']! as String;
          final pub = parseEd25519HostKey(sshPub)!;
          final identity = RoomIdentity(
            privateKeyPem: encodeOpenSshEd25519Pem(recipientSeed, pub),
            publicKeyOpenSsh: sshPub,
            fingerprintSha256: recipientIdentityMap['fingerprint']! as String,
          );

          final info = RoomInfo.fromJson({
            'room': firstValid['room_id']! as String,
            'self': 'me',
            'nodes': [
              {
                'name': 'workstation-a',
                'status': 'online',
                'host_key': hostKeyLine,
                'presence': {
                  'agents': {
                    'ct': firstValid['ct'],
                    'sig': firstValid['sig'],
                    'keys': firstValid['keys'],
                  },
                },
              },
            ],
          });

          final decoded = info.withDecodedAgents(identity, decoder: decoder);
          expect(decoded.nodes.single.hasVerifiedAgentsSnapshot, isTrue);
          expect(decoded.nodes.single.agents, hasLength(1));
          expect(decoded.nodes.single.agents.single.title, 'fix bug');
        },
      );
    },
  );
}
