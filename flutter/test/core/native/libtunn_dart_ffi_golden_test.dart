import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_relay_exec.dart';
import 'package:tunn_app/core/platform/network_bridge.g.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/room/data/native_room_client.dart';
import 'package:tunn_app/features/room/data/native_room_watch.dart';
import 'package:tunn_app/features/room/data/native_ssh_key_service.dart';
import 'package:tunn_app/features/room/data/pairing_client.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart';
import 'package:tunn_app/features/room/domain/pairing_client.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/data/native_network_connectivity.dart';

import '../../support/core_doubles.dart';
import '../../support/golden_vectors.dart';

class _WatchStartFakeBackend implements TunnDialBackend {
  _WatchStartFakeBackend(this.watchStartReply);

  final String watchStartReply;
  String? stoppedWatchId;

  @override
  String roomWatchStart({
    required String relay,
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  }) => watchStartReply;

  @override
  void roomWatchStop(String id) {
    stoppedWatchId = id;
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

class _PairStartFakeBackend implements TunnDialBackend {
  _PairStartFakeBackend(this.startReply);

  final String startReply;
  String? stoppedPairId;

  @override
  String pairStart({
    required String link,
    required String keyPem,
    required String label,
    required int port,
    required Pointer<Void> dartApi,
  }) => startReply;

  @override
  void pairStop(String id) {
    stoppedPairId = id;
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

List<Map<String, Object?>> _rows(Map<String, Object?> doc, String key) =>
    (doc[key]! as List<Object?>)
        .map((e) => (e! as Map<Object?, Object?>).cast<String, Object?>())
        .toList();

void main() {
  final doc = loadGoldenContractDoc('libtunn_dart_ffi');

  group('libtunn_dart_ffi.json contract vectors', () {
    test('envelope metadata matches', () {
      expect(doc['version'], 1);
      expect(doc['contract'], 'libtunn_dart_ffi');
    });

    test('dial_start replies match parseTunnDialStart', () {
      final rows = _rows(doc, 'dial_start');
      expect(rows.length, greaterThanOrEqualTo(2));
      for (final row in rows) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final raw = jsonEncode(wire);
        if (expectOk) {
          expect(parseTunnDialStart(raw), wire['id'], reason: 'dial_start/$name');
        } else {
          expect(
            () => parseTunnDialStart(raw),
            throwsA(
              isA<AppFailure>().having(
                (e) => e.cause,
                'cause',
                wire['error'],
              ),
            ),
            reason: 'dial_start/$name',
          );
        }
      }
    });

    test('dial_events match parseTunnDialEvent', () {
      final rows = _rows(doc, 'dial_events');
      expect(rows.length, greaterThanOrEqualTo(7));
      for (final row in rows) {
        final name = row['name']! as String;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final ev = parseTunnDialEvent(jsonEncode(wire));
        expect(ev, isNotNull, reason: 'dial_events/$name');

        switch (name) {
          case 'status_pending_link_up':
            expect(ev, isA<TunnDialStatusEvent>());
            expect((ev! as TunnDialStatusEvent).route, isNull);
          case 'status_ready_direct':
            final route = (ev! as TunnDialStatusEvent).route!;
            expect(route.kind, 'direct');
            expect(route.rtt, const Duration(milliseconds: 12));
            expect(route.amp, isFalse);
            expect(route.link, TunnelLink.up);
            expect(route.reconnect, isNull);
          case 'status_ready_peer_relay_amp':
            final route = (ev! as TunnDialStatusEvent).route!;
            expect(route.kind, 'peer-relay');
            expect(route.rtt, const Duration(milliseconds: 42));
            expect(route.amp, isTrue);
            expect(route.link, TunnelLink.up);
          case 'status_link_down_reconnecting':
            final route = (ev! as TunnDialStatusEvent).route!;
            expect(route.kind, 'direct-wan');
            expect(route.rtt, const Duration(milliseconds: 35));
            expect(route.link, TunnelLink.down);
            expect(route.reconnect, isNotNull);
            expect(route.reconnect!.phase, 'dialing');
            expect(route.reconnect!.attempt, 2);
            expect(route.reconnect!.lastError, 'i/o timeout');
          case 'closed_clean':
          case 'closed_canceled':
            expect(ev, isA<TunnDialClosedEvent>());
            expect((ev! as TunnDialClosedEvent).error, isNull);
          case 'closed_error':
            expect(ev, isA<TunnDialClosedEvent>());
            expect((ev! as TunnDialClosedEvent).error, 'session reset');
          default:
            fail('unhandled dial_events case: $name');
        }
      }
    });

    test('socks_inputs match encodeSocksNodes and origin list encoding', () {
      final inputs = (doc['socks_inputs']! as Map<Object?, Object?>)
          .cast<String, Object?>();
      final wantNodes = inputs['nodes']! as List<Object?>;
      final firstNode = (wantNodes.first! as Map<Object?, Object?>)
          .cast<String, Object?>();
      final encodedNodes = jsonDecode(
        encodeSocksNodes([
          SocksNode(
            name: firstNode['name']! as String,
            hostKey: firstNode['host_key']! as String,
          ),
        ]),
      );
      expect(encodedNodes, wantNodes);

      final wantOrigins = (inputs['origins']! as List<Object?>).cast<String>();
      expect(jsonDecode(jsonEncode(wantOrigins)), wantOrigins);
    });

    test('socks_start, socks_ack, socks_set_exit, socks_set_exit_route, and socks_reset match parsers', () {
      for (final row in _rows(doc, 'socks_start')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final raw = jsonEncode(wire);
        if (expectOk) {
          expect(parseTunnSocksStart(raw).addr, wire['addr'], reason: 'socks_start/$name');
        } else {
          expect(
            () => parseTunnSocksStart(raw),
            throwsA(isA<AppFailure>().having((e) => e.cause, 'cause', wire['error'])),
            reason: 'socks_start/$name',
          );
        }
      }

      for (final row in _rows(doc, 'socks_ack')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final raw = jsonEncode(wire);
        if (expectOk) {
          expect(() => parseTunnSocksAck(raw), returnsNormally, reason: 'socks_ack/$name');
        } else {
          expect(
            () => parseTunnSocksAck(raw),
            throwsA(isA<AppFailure>().having((e) => e.cause, 'cause', wire['error'])),
            reason: 'socks_ack/$name',
          );
        }
      }

      for (final row in _rows(doc, 'socks_set_exit')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final raw = jsonEncode(wire);
        if (expectOk) {
          expect(parseTunnSocksSetExit(raw), wire['status'], reason: 'socks_set_exit/$name');
        } else {
          expect(
            () => parseTunnSocksSetExit(raw),
            throwsA(isA<AppFailure>().having((e) => e.cause, 'cause', wire['error'])),
            reason: 'socks_set_exit/$name',
          );
        }
      }

      for (final row in _rows(doc, 'socks_set_exit_route')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final raw = jsonEncode(wire);
        if (expectOk) {
          expect(parseTunnSocksSetExitRoute(raw), wire['route'], reason: 'socks_set_exit_route/$name');
        } else {
          expect(
            () => parseTunnSocksSetExitRoute(raw),
            throwsA(isA<AppFailure>().having((e) => e.cause, 'cause', wire['error'])),
            reason: 'socks_set_exit_route/$name',
          );
        }
      }

      const current = TunnSocksEndpoint(addr: '127.0.0.1:54321');
      for (final row in _rows(doc, 'socks_reset')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final raw = jsonEncode(wire);
        if (expectOk) {
          expect(parseTunnSocksReset(raw, current).addr, wire['addr'], reason: 'socks_reset/$name');
        } else {
          expect(
            () => parseTunnSocksReset(raw, current),
            throwsA(isA<AppFailure>().having((e) => e.cause, 'cause', wire['error'])),
            reason: 'socks_reset/$name',
          );
        }
      }
    });

    test('room_info_reply, room_watch_start, relay_exec, and relay_reset match Dart parsers', () {
      for (final row in _rows(doc, 'room_info_reply')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final raw = jsonEncode(wire);
        if (expectOk) {
          final info = parseTunnRoomInfo(raw);
          expect(info.room, 'calm-otter-42', reason: 'room_info_reply/$name');
          expect(info.nodes.map((n) => n.name), ['workstation-a']);
          if (wire.containsKey('relay_host_key')) {
            expect(info.relayHostKey, wire['relay_host_key']);
          } else {
            expect(info.relayHostKey, isEmpty);
          }
        } else {
          expect(
            () => parseTunnRoomInfo(raw),
            throwsA(isA<AppFailure>().having((e) => e.cause, 'cause', wire['error'])),
            reason: 'room_info_reply/$name',
          );
        }
      }

      const identity = RoomIdentity(
        privateKeyPem: 'TEST-KEY',
        publicKeyOpenSsh: 'ssh-ed25519 AAAA',
        fingerprintSha256: 'SHA256:test',
      );
      const relay = RelayConfig(host: 'tunn.sh', port: 22);
      for (final row in _rows(doc, 'room_watch_start')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final backend = _WatchStartFakeBackend(jsonEncode(wire));
        final watch = NativeRoomWatch(
          backend,
          dartApi: Pointer<Void>.fromAddress(1),
          createReceivePort: ReceivePort.new,
        );
        final handle = watch.start(relay: relay, identity: identity);
        handle.stop();
        if (expectOk) {
          expect(backend.stoppedWatchId, wire['id'], reason: 'room_watch_start/$name');
        } else {
          expect(backend.stoppedWatchId, isNull, reason: 'room_watch_start/$name');
        }
      }

      for (final row in _rows(doc, 'relay_exec')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final raw = jsonEncode(wire);
        if (expectOk) {
          expect(parseTunnRelayExec(raw), wire['stdout'], reason: 'relay_exec/$name');
        } else {
          expect(
            () => parseTunnRelayExec(raw),
            throwsA(isA<AppFailure>().having((e) => e.cause, 'cause', wire['error'])),
            reason: 'relay_exec/$name',
          );
        }
      }

      final resetRows = _rows(doc, 'relay_reset');
      expect(resetRows, hasLength(1));
      final resetWire = (resetRows.first['wire']! as Map<Object?, Object?>)
          .cast<String, Object?>();
      expect(resetWire['ok'], isTrue);
    });

    test('hardware_key_spec matches encodeHardwareKeySpec and P-256 validator', () {
      final rows = _rows(doc, 'hardware_key_spec');
      expect(rows.length, greaterThanOrEqualTo(4));
      for (final row in rows) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        if (expectOk) {
          final keyId = wire['hw_key_id']! as String;
          final pub = wire['hw_public_key_openssh']! as String;
          expect(
            jsonDecode(
              encodeHardwareKeySpec(keyId: keyId, publicKeyOpenSsh: pub),
            ),
            wire,
            reason: 'hardware_key_spec/$name',
          );
          expect(
            parseP256OpenSshPublicKeyUncompressed(pub),
            isNotNull,
            reason: 'hardware_key_spec/$name',
          );
        } else if (name == 'error_unknown_field') {
          expect(wire.keys, isNot(unorderedEquals(['hw_key_id', 'hw_public_key_openssh'])));
        } else if (name == 'error_non_p256_key') {
          expect(
            parseP256OpenSshPublicKeyUncompressed(
              wire['hw_public_key_openssh']! as String,
            ),
            isNull,
            reason: 'hardware_key_spec/$name',
          );
        } else if (name == 'error_empty_key_id') {
          expect((wire['hw_key_id']! as String).trim(), isEmpty);
        }
      }
    });

    test('pair_start and pair_events match NativePairingClient', () async {
      const identity = RoomIdentity(
        privateKeyPem: 'TEST-KEY',
        publicKeyOpenSsh: 'ssh-ed25519 AAAA',
        fingerprintSha256: 'SHA256:test',
      );
      final link = PairingLink.parse('https://app.tunn.sh/#t=abc123');

      for (final row in _rows(doc, 'pair_start')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final backend = _PairStartFakeBackend(jsonEncode(wire));
        final client = NativePairingClient(
          backend,
          dartApi: Pointer<Void>.fromAddress(1),
        );
        final session = client.start(link: link, identity: identity);
        if (expectOk) {
          session.cancel();
          await expectLater(
            session.result,
            throwsA(isA<PairingFailure>().having((e) => e.cancelled, 'cancelled', isTrue)),
            reason: 'pair_start/$name',
          );
          expect(backend.stoppedPairId, wire['id'], reason: 'pair_start/$name');
        } else {
          await expectLater(
            session.result,
            throwsA(
              isA<PairingFailure>()
                  .having((e) => e.cancelled, 'cancelled', isFalse)
                  .having(
                    (e) => e.message.toLowerCase(),
                    'message',
                    (wire['error']! as String).toLowerCase(),
                  ),
            ),
            reason: 'pair_start/$name',
          );
        }
      }

      for (final row in _rows(doc, 'pair_events')) {
        final name = row['name']! as String;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final port = ReceivePort();
        final backend = _PairStartFakeBackend('{"id":"p1"}');
        final client = NativePairingClient(
          backend,
          dartApi: Pointer<Void>.fromAddress(1),
          createReceivePort: () => port,
        );
        String? pendingFp;
        final session = client.start(
          link: link,
          identity: identity,
          onPending: (fp) => pendingFp = fp,
        );
        port.sendPort.send(jsonEncode(wire));

        switch (name) {
          case 'pending':
            await Future<void>.delayed(Duration.zero);
            expect(pendingFp, wire['fingerprint'], reason: 'pair_events/$name');
            session.cancel();
            await expectLater(session.result, throwsA(isA<PairingFailure>()));
          case 'welcome_with_jump':
            final welcome = await session.result;
            expect(welcome.room, 'calm-otter-42');
            expect(welcome.name, 'iphone');
            expect(welcome.jump, 'relay.example.com:2222');
          case 'welcome_without_jump':
            final welcome = await session.result;
            expect(welcome.room, 'calm-otter-42');
            expect(welcome.name, 'iphone');
            expect(welcome.jump, isNull);
          case 'error_with_code':
            await expectLater(
              session.result,
              throwsA(
                isA<PairingFailure>()
                    .having((e) => e.code, 'code', 'expired')
                    .having((e) => e.cancelled, 'cancelled', isFalse)
                    .having((e) => e.message, 'message', 'Token expired'),
              ),
            );
          case 'error_plain':
            await expectLater(
              session.result,
              throwsA(
                isA<PairingFailure>()
                    .having((e) => e.code, 'code', isNull)
                    .having((e) => e.cancelled, 'cancelled', isFalse)
                    .having((e) => e.message, 'message', 'Dial failed'),
              ),
            );
          case 'error_cancelled':
            await expectLater(
              session.result,
              throwsA(
                isA<PairingFailure>()
                    .having((e) => e.cancelled, 'cancelled', isTrue)
                    .having((e) => e.message, 'message', 'Pairing cancelled.'),
              ),
            );
          default:
            fail('unhandled pair_events case: $name');
        }
      }
    });

    test('ed25519_generate request and replies match NativeSshKeyService', () {
      final wantReq = (doc['ed25519_generate_request']! as Map<Object?, Object?>)
          .cast<String, Object?>();
      for (final row in _rows(doc, 'ed25519_generate')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        String? sentRequest;
        final service = NativeSshKeyService((req) {
          sentRequest = req;
          return jsonEncode(wire);
        });
        if (expectOk) {
          final generated = service.generateEd25519(
            comment: wantReq['comment']! as String,
            passphrase: wantReq['passphrase']! as String,
          );
          expect(jsonDecode(sentRequest!), wantReq, reason: 'ed25519_generate/$name');
          expect(generated.privateKeyPem, wire['private_key_pem']);
          expect(generated.details.publicKeyOpenSsh, wire['public_key_openssh']);
          expect(generated.details.fingerprintSha256, wire['fingerprint_sha256']);
        } else {
          expect(
            () => service.generateEd25519(comment: 'tunn-ios'),
            throwsA(isA<AppFailure>().having((e) => e.cause, 'cause', wire['error'])),
            reason: 'ed25519_generate/$name',
          );
        }
      }
    });

    test('netiface_inputs and netiface_set match NativeNetworkConnectivity encoding', () {
      final wantInputs = (doc['netiface_inputs']! as List<Object?>)
          .map((e) => (e! as Map<Object?, Object?>).cast<String, Object?>())
          .toList();
      final snapshot = BridgeNetworkInterfacesSnapshot(
        interfaces: [
          for (final item in wantInputs)
            BridgeNetworkInterface(
              name: item['name']! as String,
              addrs: (item['addrs']! as List<Object?>).cast<String>(),
              isDefault: item['is_default']! as bool,
              isUp: item['is_up']! as bool,
              isLoopback: item['is_loopback']! as bool,
              isPointToPoint: item['is_point_to_point']! as bool,
            ),
        ],
      );
      expect(
        jsonDecode(NativeNetworkConnectivity.encodeInterfacesSnapshot(snapshot)),
        wantInputs,
      );

      final rows = _rows(doc, 'netiface_set');
      expect(rows, hasLength(2));
      for (final row in rows) {
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        if (expectOk) {
          expect(wire['ok'], isTrue);
        } else {
          expect(wire['error'], isA<String>());
          expect(wire['error']! as String, isNotEmpty);
        }
      }
    });

    test('open_room_agents_blob replies match CryptoRoomAgentsDecoder', () {
      const blob = RoomAgentsBlob(
        ct: 'dGVzdA==',
        sig: 'c2ln',
        keys: {'SHA256:test': 'a2V5'},
      );
      final seed = Uint8List(32);

      for (final row in _rows(doc, 'open_room_agents_blob')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        final decoder = CryptoRoomAgentsDecoder(
          backend: FakeTunnDialBackend(
            '{}',
            openRoomAgentsBlobReply: jsonEncode(wire),
          ),
        );
        final agents = decoder.tryOpenRoomAgentsBlob(
          blob: blob,
          roomId: 'calm-otter-42',
          hostKey: 'ssh-ed25519 AAAA',
          recipientSeed: seed,
        );
        if (!expectOk) {
          expect(agents, isNull, reason: 'open_room_agents_blob/$name');
          continue;
        }
        expect(agents, isNotNull, reason: 'open_room_agents_blob/$name');
        if (name == 'ok_empty') {
          expect(agents, isEmpty);
        } else if (name == 'ok_with_agent') {
          expect(agents, hasLength(1));
          final a = agents!.single;
          expect(a.tab, 't-1');
          expect(a.title, 'Claude');
          expect(a.app, 'claude');
          expect(a.workspace, '/home/dev/app');
          expect(a.workspaceLabel, 'app');
          expect(a.cwd, '~/Projects/app');
          expect(a.cwdLabel, 'app');
          expect(a.state, AgentState.blocked);
          expect(a.kind, AgentBlockedKind.permission);
          expect(a.status.msg, 'Allow command?');
          expect(a.status.prevMsg, isTrue);
          expect(a.status.progress, 45);
          expect(a.since, '2026-12-06T08:01:00Z');
          expect(a.snippet, 'line 1\nline 2');
        } else {
          fail('unhandled open_room_agents_blob case: $name');
        }
      }
    });
  });
}
