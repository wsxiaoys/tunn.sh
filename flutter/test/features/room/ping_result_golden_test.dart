import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/room/data/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';

import '../../support/golden_vectors.dart';

void main() {
  final doc = loadGoldenContractDoc('ping_result');
  final cases = indexGoldenVectors(doc['cases']);
  final edgeCases = indexGoldenVectors(doc['edge_cases']);

  group('ping_result.json contract vectors', () {
    test('envelope metadata and case inventory match expected vectors', () {
      expect(doc['version'], 1);
      expect(doc['contract'], 'ping_result');
      expect(cases.keys.toList(), const [
        'full_four_routes_with_bw',
        'old_node_all_skipped',
        'empty_routes_no_answer',
        'relay_only_with_integer_rtts_and_unknown_status',
      ]);
      expect(edgeCases.keys.toList(), const [
        'bridge_error_object',
        'null_routes_rejected',
        'malformed_route_entries_dropped',
      ]);
    });

    test('full_four_routes_with_bw', () {
      final wire = cases['full_four_routes_with_bw']!;
      final wireJson = jsonEncode(wire);
      expect(PingResult.errorOf(wireJson), isNull);

      final fromJson = PingResult.fromJson(wire);
      final fromString = PingResult.tryParse(wireJson);
      expect(fromString, isNotNull);

      for (final ping in [fromJson, fromString!]) {
        expect(ping.target, 'workstation-a.tunn');
        expect(ping.callerNat, 'cone');
        expect(ping.nodeNat, 'symmetric');
        expect(ping.region, 'sjc');
        expect(
          ping.verdict,
          'fastest: direct-lan (1.2ms vs relay 28.4ms, 23.7x faster)',
        );
        expect(ping.routes.map((r) => r.route), pingRoutes);

        final lan = ping.routeNamed('direct-lan')!;
        expect(lan.status, PingRouteStatus.ok);
        expect(lan.isOk, isTrue);
        expect(lan.detail, '192.0.2.10:42420');
        expect(lan.count, 5);
        expect(lan.lost, 0);
        expect(lan.sent, 5);
        expect(lan.minMs, 1.2);
        expect(lan.avgMs, 1.5);
        expect(lan.p95Ms, 1.9);
        expect(lan.connectMs, 8.4);
        expect(lan.error, isEmpty);

        final wan = ping.routeNamed('direct-wan')!;
        expect(wan.status, PingRouteStatus.skipped);
        expect(wan.isOk, isFalse);
        expect(wan.detail, 'node behind symmetric NAT');
        expect(wan.count, 0);
        expect(wan.lost, 0);
        expect(wan.sent, 0);
        expect(wan.minMs, 0);
        expect(wan.avgMs, 0);
        expect(wan.p95Ms, 0);
        expect(wan.connectMs, 0);
        expect(wan.error, isEmpty);

        final peer = ping.routeNamed('peer-relay')!;
        expect(peer.status, PingRouteStatus.failed);
        expect(peer.isOk, isFalse);
        expect(peer.detail, 'via build-box: timeout');
        expect(peer.count, 0);
        expect(peer.lost, 0);
        expect(peer.minMs, 0);
        expect(peer.avgMs, 0);
        expect(peer.p95Ms, 0);
        expect(peer.connectMs, 600.5);
        expect(peer.error, 'dial timeout');

        final relay = ping.routeNamed('relay')!;
        expect(relay.status, PingRouteStatus.ok);
        expect(relay.isOk, isTrue);
        expect(relay.detail, 'tunn.sh');
        expect(relay.count, 4);
        expect(relay.lost, 1);
        expect(relay.sent, 5);
        expect(relay.minMs, 28.4);
        expect(relay.avgMs, 31.2);
        expect(relay.p95Ms, 36.8);
        expect(relay.connectMs, 42.5);
        expect(relay.error, isEmpty);

        expect(ping.best?.route, 'direct-lan');
      }
    });

    test('old_node_all_skipped', () {
      final wire = cases['old_node_all_skipped']!;
      final ping = PingResult.fromJson(wire);

      expect(ping.target, 'workstation-a.tunn');
      expect(ping.callerNat, isEmpty);
      expect(ping.nodeNat, isEmpty);
      expect(ping.region, isEmpty);
      expect(ping.verdict, 'no route: unsupported (old node)');
      expect(ping.routes.map((r) => r.route), pingRoutes);
      expect(ping.best, isNull);

      for (final route in ping.routes) {
        expect(route.status, PingRouteStatus.skipped);
        expect(route.isOk, isFalse);
        expect(route.detail, 'unsupported (old node)');
        expect(route.count, 0);
        expect(route.lost, 0);
        expect(route.minMs, 0);
        expect(route.avgMs, 0);
        expect(route.p95Ms, 0);
        expect(route.connectMs, 0);
        expect(route.error, isEmpty);
      }
    });

    test('empty_routes_no_answer', () {
      final wire = cases['empty_routes_no_answer']!;
      final ping = PingResult.fromJson(wire);

      expect(ping.target, 'workstation-a.tunn');
      expect(ping.callerNat, isEmpty);
      expect(ping.nodeNat, isEmpty);
      expect(ping.region, isEmpty);
      expect(ping.routes, isEmpty);
      expect(ping.verdict, 'no route: nothing answered');
      expect(ping.best, isNull);
      expect(ping.routeNamed('peer-relay'), isNull);
    });

    test('relay_only_with_integer_rtts_and_unknown_status', () {
      final wire = cases['relay_only_with_integer_rtts_and_unknown_status']!;
      final ping = PingResult.fromJson(wire);

      expect(ping.target, 'workstation-a.tunn');
      expect(ping.callerNat, isEmpty);
      expect(ping.nodeNat, isEmpty);
      expect(ping.region, 'fra');
      expect(ping.verdict, 'fastest: relay (30.0ms)');
      expect(ping.routes, hasLength(2));

      final lan = ping.routeNamed('direct-lan')!;
      expect(lan.status, 'degraded');
      expect(lan.isOk, isFalse);
      expect(lan.detail, 'high jitter');
      expect(lan.connectMs, 12.0);
      expect(lan.count, 0);
      expect(lan.minMs, 0.0);

      final relay = ping.routeNamed('relay')!;
      expect(relay.status, PingRouteStatus.ok);
      expect(relay.isOk, isTrue);
      expect(relay.detail, 'tunn.sh');
      expect(relay.count, 5);
      expect(relay.lost, 0);
      expect(relay.sent, 5);
      expect(relay.minMs, 30.0);
      expect(relay.avgMs, 35.5);
      expect(relay.p95Ms, 40.0);
      expect(relay.connectMs, 50.0);
      expect(relay.error, isEmpty);

      expect(ping.best?.route, 'relay');
    });

    test('edge: bridge_error_object', () {
      final wire = edgeCases['bridge_error_object']!;
      final wireJson = jsonEncode(wire);
      expect(() => PingResult.fromJson(wire), throwsA(isA<FormatException>()));
      expect(PingResult.tryParse(wireJson), isNull);
      expect(
        PingResult.errorOf(wireJson),
        'tunn.sh: ping needs a target node',
      );
    });

    test('edge: null_routes_rejected', () {
      final wire = edgeCases['null_routes_rejected']!;
      final wireJson = jsonEncode(wire);
      expect(() => PingResult.fromJson(wire), throwsA(isA<FormatException>()));
      expect(PingResult.tryParse(wireJson), isNull);
      expect(PingResult.errorOf(wireJson), isNull);
    });

    test('edge: malformed_route_entries_dropped', () {
      final wire = edgeCases['malformed_route_entries_dropped']!;
      final ping = PingResult.fromJson(wire);
      expect(PingResult.tryParse(jsonEncode(wire)), isNotNull);

      expect(ping.target, 'workstation-a.tunn');
      expect(ping.callerNat, isEmpty);
      expect(ping.nodeNat, isEmpty);
      expect(ping.region, isEmpty);
      expect(ping.verdict, isEmpty);
      expect(ping.routes, hasLength(1));

      final relay = ping.routes.single;
      expect(relay.route, 'relay');
      expect(relay.status, PingRouteStatus.ok);
      expect(relay.isOk, isTrue);
      expect(relay.detail, 'tunn.sh');
      expect(relay.count, 0);
      expect(relay.lost, 0);
      expect(relay.minMs, 0.0);
      expect(relay.avgMs, 25.0);
      expect(relay.p95Ms, 30.5);
      expect(relay.connectMs, 0.0);
      expect(relay.error, isEmpty);
      expect(ping.best?.route, 'relay');
    });

    test('parses amp flag on peer-relay and computes displayRoute', () {
      const json = '''
{
  "target": "gpu",
  "routes": [
    {"route": "peer-relay", "amp": true, "status": "ok", "detail": "via amp-fra-1", "count": 5, "min_ms": 12.0, "avg_ms": 14.0, "p95_ms": 18.0},
    {"route": "relay", "status": "ok", "detail": "relay", "count": 5, "min_ms": 48.0, "avg_ms": 50.0, "p95_ms": 55.0}
  ],
  "verdict": "fastest: amp (12.0ms vs relay 48.0ms, 4.0x faster)"
}
''';
      final ping = PingResult.tryParse(json)!;
      final peer = ping.routeNamed('peer-relay')!;
      expect(peer.amp, isTrue);
      expect(peer.displayRoute, 'amp');
      expect(ping.best?.displayRoute, 'amp');

      const inRoom = PingRouteResult(
        route: 'peer-relay',
        status: PingRouteStatus.ok,
      );
      expect(inRoom.amp, isFalse);
      expect(inRoom.displayRoute, 'peer-relay');
    });
  });

  group('parsePingReply and malformed JSON', () {
    test('surfaces bridge error object message as AppFailure', () {
      const json = '{"error":"no such node: gpu"}';

      expect(PingResult.tryParse(json), isNull);
      expect(PingResult.errorOf(json), 'no such node: gpu');
      expect(
        () => parsePingReply(json),
        throwsA(
          isA<AppFailure>().having(
            (f) => f.message,
            'message',
            'no such node: gpu',
          ),
        ),
      );
    });

    test('malformed JSON yields no result and no error', () {
      for (final json in [
        '',
        'not json',
        '{"target":',
        '[]',
        '"string"',
        '{"routes": []}',
        '{"target": "gpu", "routes": "nope"}',
      ]) {
        expect(PingResult.tryParse(json), isNull, reason: json);
        expect(PingResult.errorOf(json), isNull, reason: json);
        expect(() => parsePingReply(json), throwsA(isA<AppFailure>()));
      }
    });
  });
}
