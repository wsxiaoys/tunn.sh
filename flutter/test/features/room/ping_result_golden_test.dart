import 'dart:io';

import 'package:conduit/features/room/domain/ping_result.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  final fixtureFile = File('../internal/proto/testdata/ping_result.json');

  test('PingResult.tryParse decodes golden fixture (ping_result.json)', () {
    final result = PingResult.tryParse(fixtureFile.readAsStringSync());
    expect(result, isNotNull);
    final ping = result!;

    expect(ping.target, 'tunn.sh+workstation-a');
    expect(ping.callerNat, 'endpoint-independent');
    expect(ping.nodeNat, 'symmetric');
    expect(ping.region, 'sjc');
    expect(ping.verdict, 'fastest: direct-lan (1.2ms min)');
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
    expect(wan.minMs, 0);
    expect(wan.connectMs, 0);
    expect(wan.error, isEmpty);

    final peer = ping.routeNamed('peer-relay')!;
    expect(peer.status, PingRouteStatus.failed);
    expect(peer.isOk, isFalse);
    expect(peer.detail, 'via build-box: timeout');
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
  });
}
