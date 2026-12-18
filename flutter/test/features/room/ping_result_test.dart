import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/room/data/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';

/// The JSON `internal/device/ping.PingResult.WriteJSON` produces for the Go tests'
/// `sampleResult()`: two answering routes, a skip, and the relay.
const _fullJson = '''
{
  "target": "gpu",
  "caller_nat": "cone",
  "node_nat": "cone",
  "region": "fra",
  "routes": [
    {"route": "direct-lan", "status": "ok", "detail": "10.0.0.5:53412",
     "count": 5, "min_ms": 0.4, "avg_ms": 0.6, "p95_ms": 1.1,
     "connect_ms": 3.2},
    {"route": "direct-wan", "status": "skipped",
     "detail": "node symmetric NAT"},
    {"route": "peer-relay", "status": "ok", "detail": "via mac", "count": 4,
     "lost": 1, "min_ms": 12.3, "avg_ms": 15.1, "p95_ms": 22.0,
     "up_mbs": 3.2, "down_mbs": 9.9, "connect_ms": 145.5},
    {"route": "relay", "status": "ok", "detail": "relay", "count": 5,
     "min_ms": 41.0, "avg_ms": 44.2, "p95_ms": 60.5, "connect_ms": 210.0}
  ],
  "verdict": "fastest: direct-lan (0.4ms vs relay 41.0ms, 102.5x faster)"
}
''';

void main() {
  test('parses a full four-route result', () {
    final result = PingResult.tryParse(_fullJson)!;

    expect(result.target, 'gpu');
    expect(result.callerNat, 'cone');
    expect(result.nodeNat, 'cone');
    expect(result.region, 'fra');
    expect(result.verdict, startsWith('fastest: direct-lan'));
    expect(result.routes.map((r) => r.route), pingRoutes);

    final lan = result.routeNamed('direct-lan')!;
    expect(lan.isOk, isTrue);
    expect(lan.detail, '10.0.0.5:53412');
    expect(lan.count, 5);
    expect(lan.lost, 0);
    expect(lan.minMs, 0.4);
    expect(lan.avgMs, 0.6);
    expect(lan.p95Ms, 1.1);
    expect(lan.connectMs, 3.2);

    final peer = result.routeNamed('peer-relay')!;
    expect(peer.detail, 'via mac');
    expect(peer.count, 4);
    expect(peer.lost, 1);
    expect(peer.sent, 5);

    // The best route matches the verdict's pick: lowest min RTT among ok.
    expect(result.best?.route, 'direct-lan');
  });

  test('parses skipped and failed routes with their reasons', () {
    final result = PingResult.tryParse('''
{
  "target": "nas",
  "routes": [
    {"route": "direct-lan", "status": "skipped", "detail": "no LAN candidate"},
    {"route": "direct-wan", "status": "failed", "detail": "punch timeout",
     "connect_ms": 3000, "error": "punch timeout"},
    {"route": "peer-relay", "status": "skipped", "detail": "no peer relay"},
    {"route": "relay", "status": "ok", "detail": "relay", "count": 5,
     "min_ms": 30, "avg_ms": 31.5, "p95_ms": 40}
  ],
  "verdict": "fastest: relay (30.0ms)"
}
''')!;

    expect(result.callerNat, '');
    expect(result.nodeNat, '');
    expect(result.region, '');

    final lan = result.routeNamed('direct-lan')!;
    expect(lan.status, PingRouteStatus.skipped);
    expect(lan.isOk, isFalse);
    expect(lan.detail, 'no LAN candidate');
    expect(lan.count, 0);
    expect(lan.minMs, 0);
    expect(lan.connectMs, 0);

    final wan = result.routeNamed('direct-wan')!;
    expect(wan.status, PingRouteStatus.failed);
    expect(wan.error, 'punch timeout');
    expect(wan.connectMs, 3000);

    // Integer JSON numbers parse as doubles.
    expect(result.routeNamed('relay')!.minMs, 30.0);
    expect(result.best?.route, 'relay');
  });

  test('a result where nothing answered has no best route', () {
    final result = PingResult.tryParse('''
{"target": "old", "routes": [
  {"route": "direct-lan", "status": "skipped", "detail": "unsupported (old node)"},
  {"route": "relay", "status": "failed", "detail": "unsupported (old node)"}
], "verdict": "no route: unsupported (old node)"}
''')!;

    expect(result.best, isNull);
    expect(result.routeNamed('peer-relay'), isNull);
  });

  test('an error object is not a result, and its message is surfaced', () {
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

  test('a malformed route entry is dropped, the rest still parse', () {
    final result = PingResult.tryParse('''
{"target": "gpu", "routes": [
  "garbage",
  {"status": "ok"},
  {"route": "relay", "status": "ok", "count": "five", "min_ms": "x"}
], "verdict": 7}
''')!;

    expect(result.routes, hasLength(1));
    final relay = result.routes.single;
    expect(relay.route, 'relay');
    expect(relay.count, 0);
    expect(relay.minMs, 0);
    expect(result.verdict, '');
  });
}
