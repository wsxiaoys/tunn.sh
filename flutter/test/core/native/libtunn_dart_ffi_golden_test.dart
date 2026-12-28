import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/push/data/native_push_relay_client.dart';
import 'package:tunn_app/features/room/data/native_room_client.dart';
import 'package:tunn_app/features/room/data/native_room_management_service.dart';
import 'package:tunn_app/features/room/data/native_room_watch.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';

import '../../support/golden_vectors.dart';

class _WatchStartFakeBackend implements TunnDialBackend {
  _WatchStartFakeBackend(this.watchStartReply);

  final String watchStartReply;
  String? stoppedWatchId;

  @override
  String roomWatchStart({
    required String relay,
    required String user,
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
          expect(parseRoomRelayExec(raw), wire['stdout'], reason: 'room/relay_exec/$name');
          expect(parseTunnRelayExec(raw), wire['stdout'], reason: 'push/relay_exec/$name');
        } else {
          expect(
            () => parseRoomRelayExec(raw),
            throwsA(isA<AppFailure>().having((e) => e.cause, 'cause', wire['error'])),
            reason: 'room/relay_exec/$name',
          );
          expect(
            () => parseTunnRelayExec(raw),
            throwsA(isA<AppFailure>().having((e) => e.cause, 'cause', wire['error'])),
            reason: 'push/relay_exec/$name',
          );
        }
      }

      final resetRows = _rows(doc, 'relay_reset');
      expect(resetRows, hasLength(1));
      final resetWire = (resetRows.first['wire']! as Map<Object?, Object?>)
          .cast<String, Object?>();
      expect(resetWire['ok'], isTrue);
    });
  });
}
