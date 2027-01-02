import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/room/data/ping_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import '../../support/golden_vectors.dart';

void main() {
  group('netcheck_result.json contract vectors', () {
    final doc = loadGoldenContractDoc('netcheck_result');
    final cases = indexGoldenVectors(doc['cases']);
    final edgeCases = indexGoldenVectors(doc['edge_cases']);

    test('envelope metadata, case inventory, and all vector cases match', () {
      expect(doc['version'], 1);
      expect(doc['contract'], 'netcheck_result');
      expect(cases.keys.toList(), const [
        'full_healthy_cone',
        'port22_blocked_fallback443_with_notes',
        'degraded_unclassified_offline',
        'stun_disabled_and_zero_rtt',
        'udp_blocked_min_positive_rtt',
      ]);
      expect(edgeCases.keys.toList(), const [
        'bridge_error_object',
        'missing_relay_and_null_notes',
        'zero_rtt_and_wrong_types',
        'future_unknown_nat_and_ipv6_external',
      ]);

      final expectedCases =
          <
            String,
            ({
              String nat,
              String ext,
              Duration? rtt,
              String region,
              List<String> notes,
            })
          >{
            'full_healthy_cone': (
              nat: 'cone',
              ext: '198.51.100.42:54321',
              rtt: const Duration(milliseconds: 18),
              region: 'sjc',
              notes: const [],
            ),
            'port22_blocked_fallback443_with_notes': (
              nat: 'symmetric',
              ext: '192.0.2.55:41000',
              rtt: null,
              region: 'fra',
              notes: const [
                'mapped address is not globally routable: 192.0.2.55:41000',
              ],
            ),
            'degraded_unclassified_offline': (
              nat: '',
              ext: '',
              rtt: null,
              region: '',
              notes: const [
                'udp socket: operation not permitted',
                'stun: context deadline exceeded',
              ],
            ),
            'stun_disabled_and_zero_rtt': (
              nat: 'disabled',
              ext: '',
              rtt: null,
              region: 'local',
              notes: const [],
            ),
            'udp_blocked_min_positive_rtt': (
              nat: 'udp-blocked',
              ext: '',
              rtt: const Duration(milliseconds: 1),
              region: '',
              notes: const [],
            ),
          };

      for (final e in expectedCases.entries) {
        final wire = cases[e.key]!;
        for (final r in [
          NetcheckResult.fromJson(wire),
          NetcheckResult.tryParse(jsonEncode(wire))!,
        ]) {
          expect(r.nat, e.value.nat, reason: e.key);
          expect(r.external, e.value.ext, reason: e.key);
          expect(r.relayRtt, e.value.rtt, reason: e.key);
          expect(r.relayRegion, e.value.region, reason: e.key);
          expect(r.notes, e.value.notes, reason: e.key);
        }
      }

      // Edge cases.
      expect(
        () => NetcheckResult.fromJson(edgeCases['bridge_error_object']!),
        throwsA(isA<FormatException>()),
      );
      expect(
        NetcheckResult.tryParse(jsonEncode(edgeCases['bridge_error_object'])),
        isNull,
      );
      expect(NetcheckResult.tryParse('not json'), isNull);

      final missing = NetcheckResult.fromJson(
        edgeCases['missing_relay_and_null_notes']!,
      );
      expect(missing.nat, 'unknown');
      expect(missing.relayRtt, isNull);
      expect(missing.notes, isEmpty);

      final wrong = NetcheckResult.fromJson(
        edgeCases['zero_rtt_and_wrong_types']!,
      );
      expect(wrong.nat, 'cone');
      expect(wrong.relayRtt, isNull);
      expect(wrong.notes, const ['ok']);

      final ipv6 = NetcheckResult.fromJson(
        edgeCases['future_unknown_nat_and_ipv6_external']!,
      );
      expect(ipv6.nat, 'carrier-grade-nat');
      expect(ipv6.external, '[2001:db8::1]:44321');
      expect(ipv6.relayRtt, const Duration(milliseconds: 26));
      expect(ipv6.relayRegion, 'nrt');
    });
  });

  group('ping_result.json contract vectors', () {
    final doc = loadGoldenContractDoc('ping_result');
    final cases = indexGoldenVectors(doc['cases']);
    final edgeCases = indexGoldenVectors(doc['edge_cases']);

    test('envelope metadata, case inventory, and all vector cases match', () {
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

      // full_four_routes_with_bw
      final fullWire = cases['full_four_routes_with_bw']!;
      expect(PingResult.errorOf(jsonEncode(fullWire)), isNull);
      for (final ping in [
        PingResult.fromJson(fullWire),
        PingResult.tryParse(jsonEncode(fullWire))!,
      ]) {
        expect(ping.target, 'workstation-a.tunn');
        expect(ping.callerNat, 'cone');
        expect(ping.nodeNat, 'symmetric');
        expect(ping.region, 'sjc');
        expect(ping.routes.map((r) => r.route), pingRoutes);
        expect(ping.best?.route, 'direct-lan');

        final lan = ping.routeNamed('direct-lan')!;
        expect(lan.isOk, isTrue);
        expect(lan.sent, 5);
        expect(lan.minMs, 1.2);
        expect(lan.avgMs, 1.5);
        expect(lan.p95Ms, 1.9);
        expect(lan.connectMs, 8.4);

        final peer = ping.routeNamed('peer-relay')!;
        expect(peer.status, PingRouteStatus.failed);
        expect(peer.error, 'dial timeout');
        expect(peer.connectMs, 600.5);

        final relay = ping.routeNamed('relay')!;
        expect(relay.count, 4);
        expect(relay.lost, 1);
        expect(relay.sent, 5);
      }

      // old_node_all_skipped
      final skipped = PingResult.fromJson(cases['old_node_all_skipped']!);
      expect(skipped.best, isNull);
      expect(
        skipped.routes.every(
          (r) =>
              r.status == PingRouteStatus.skipped &&
              r.detail == 'unsupported (old node)',
        ),
        isTrue,
      );

      // empty_routes_no_answer
      final empty = PingResult.fromJson(cases['empty_routes_no_answer']!);
      expect(empty.routes, isEmpty);
      expect(empty.best, isNull);
      expect(empty.routeNamed('peer-relay'), isNull);

      // relay_only_with_integer_rtts_and_unknown_status
      final relayOnly = PingResult.fromJson(
        cases['relay_only_with_integer_rtts_and_unknown_status']!,
      );
      expect(relayOnly.routeNamed('direct-lan')!.status, 'degraded');
      expect(relayOnly.routeNamed('direct-lan')!.isOk, isFalse);
      expect(relayOnly.best?.route, 'relay');

      // Edge cases.
      final bridgeErrJson = jsonEncode(edgeCases['bridge_error_object']);
      expect(
        () => PingResult.fromJson(edgeCases['bridge_error_object']!),
        throwsA(isA<FormatException>()),
      );
      expect(
        PingResult.errorOf(bridgeErrJson),
        'tunn.sh: ping needs a target node',
      );
      expect(
        () => PingResult.fromJson(edgeCases['null_routes_rejected']!),
        throwsA(isA<FormatException>()),
      );

      final dropped = PingResult.fromJson(
        edgeCases['malformed_route_entries_dropped']!,
      );
      expect(dropped.routes.single.route, 'relay');
      expect(dropped.routes.single.avgMs, 25.0);
    });

    test('parses amp flag, parsePingReply errors, and malformed JSON', () {
      const json = '''
{"target":"gpu","routes":[
  {"route":"peer-relay","amp":true,"status":"ok","detail":"via amp-fra-1","count":5,"min_ms":12.0,"avg_ms":14.0,"p95_ms":18.0},
  {"route":"relay","status":"ok","detail":"relay","count":5,"min_ms":48.0,"avg_ms":50.0,"p95_ms":55.0}
],"verdict":"fastest: amp"}''';
      final ping = PingResult.tryParse(json)!;
      expect(ping.routeNamed('peer-relay')!.amp, isTrue);
      expect(ping.best?.displayRoute, 'amp');
      expect(
        const PingRouteResult(
          route: 'peer-relay',
          status: PingRouteStatus.ok,
        ).displayRoute,
        'peer-relay',
      );

      expect(
        () => parsePingReply('{"error":"no such node: gpu"}'),
        throwsA(
          isA<AppFailure>().having((f) => f.message, 'm', 'no such node: gpu'),
        ),
      );
      for (final bad in [
        '',
        'not json',
        '{"target":',
        '[]',
        '"string"',
        '{"routes": []}',
        '{"target": "gpu", "routes": "nope"}',
      ]) {
        expect(PingResult.tryParse(bad), isNull, reason: bad);
        expect(PingResult.errorOf(bad), isNull, reason: bad);
        expect(() => parsePingReply(bad), throwsA(isA<AppFailure>()));
      }
    });
  });

  group('room_info.json contract vectors', () {
    final doc = loadGoldenContractDoc('room_info');
    final cases = indexGoldenVectors(doc['cases']);
    final edgeCases = indexGoldenVectors(doc['edge_cases']);

    const expectedWsHostKey =
        'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICmsuuFBvMrwsi4alNNNC8c2HlJtC/4SyJeUvJMilm3X';
    const expectedDevFingerprint =
        'SHA256:Z0AReG1azeB9NlpmfJRnotTPyLgtcHd7F1I/AiXjOns';
    const expectedRelayHostKey =
        'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIIuwThwbg93fMR9bzd98UO3jwIAvR+x5bioTHPQSmNnz';

    test('envelope metadata, case inventory, and all vector cases match', () {
      expect(doc['version'], 1);
      expect(doc['contract'], 'room_info');
      expect(cases.keys.toList(), const [
        'full_online_and_offline_nodes',
        'empty_nodes_list',
        'online_node_with_empty_blob_keys',
        'minimal_room_empty_self',
        'restricted_node',
        'sleeping_node',
        'devices_for_device_caller',
        'devices_omitted_for_node_caller',
        'relay_node',
      ]);
      expect(edgeCases.keys.toList(), const [
        'null_nodes_and_cached_relay_host_key',
        'malformed_blob_and_legacy_agents_ignored',
        'watch_error_envelope',
        'missing_room_field',
      ]);

      // full_online_and_offline_nodes + round-trip omits agents/blob.
      final full = RoomInfo.fromJson(cases['full_online_and_offline_nodes']!);
      expect(
        RoomInfo.tryParse(jsonEncode(cases['full_online_and_offline_nodes'])),
        isNotNull,
      );
      expect(full.room, 'calm-otter-42');
      expect(full.nodes, hasLength(3));
      expect(full.nodes[0].status, NodeStatus.offline);
      expect(full.nodes[1].platform, 'darwin/arm64');
      final ws = full.nodes[2];
      expect(ws.hostKey, expectedWsHostKey);
      expect(ws.shell, 'herdr');
      expect(ws.agentsPresence!.keys, {
        expectedDevFingerprint: 'dGVzdC1zZWFsZWQtZGVr',
      });
      final rtFull = RoomInfo.fromJson(full.toJson());
      expect(rtFull.nodes[2].agentsPresence, isNull);
      expect(rtFull.nodes[2].hostKey, expectedWsHostKey);

      expect(RoomInfo.fromJson(cases['empty_nodes_list']!).nodes, isEmpty);
      expect(
        RoomInfo.fromJson(
          cases['online_node_with_empty_blob_keys']!,
        ).nodes.single.agentsPresence!.keys,
        isEmpty,
      );
      expect(
        RoomInfo.fromJson(cases['minimal_room_empty_self']!).self,
        isEmpty,
      );

      final restricted = RoomInfo.fromJson(cases['restricted_node']!);
      expect(restricted.nodes[0].restricted, isTrue);
      expect(restricted.nodes[1].restricted, isFalse);
      expect(
        RoomInfo.fromJson(restricted.toJson()).nodes[0].restricted,
        isTrue,
      );

      final sleeping = RoomInfo.fromJson(cases['sleeping_node']!);
      expect(sleeping.nodes[0].status, NodeStatus.sleeping);
      expect(sleeping.nodes[0].sleeping, isTrue);
      expect(sleeping.nodes[0].online, isFalse);
      final encodedSleeping =
          (sleeping.toJson()['nodes']! as List<Object?>).first!
              as Map<String, Object?>;
      expect(encodedSleeping['status'], 'sleeping');
      expect(encodedSleeping.containsKey('online'), isFalse);
      expect(encodedSleeping.containsKey('wakeable'), isFalse);
      expect(
        sleeping.nodes[0].withAgents(const [], verified: true).status,
        NodeStatus.sleeping,
      );

      final withDevices = RoomInfo.fromJson(
        cases['devices_for_device_caller']!,
      );
      expect(withDevices.devices, hasLength(2));
      expect(withDevices.devices[0].isSelf, isTrue);
      expect(withDevices.devices[0].addedAt, DateTime.utc(2026, 12, 5, 10));
      expect(
        RoomInfo.fromJson(withDevices.toJson()).devices,
        withDevices.devices,
      );

      final noDevices = RoomInfo.fromJson(
        cases['devices_omitted_for_node_caller']!,
      );
      expect(noDevices.devices, isEmpty);
      expect(noDevices.toJson().containsKey('devices'), isFalse);

      final relayInfo = RoomInfo.fromJson(cases['relay_node']!);
      expect(relayInfo.nodes[0].relay, isTrue);
      expect(relayInfo.nodes[0].nat, 'cone');
      expect(relayInfo.nodes[1].relay, isFalse);
      expect(RoomInfo.fromJson(relayInfo.toJson()).nodes[0].relay, isTrue);

      // Edge cases.
      final cachedKey = RoomInfo.fromJson(
        edgeCases['null_nodes_and_cached_relay_host_key']!,
      );
      expect(cachedKey.relayHostKey, expectedRelayHostKey);
      expect(cachedKey.nodes, isEmpty);

      final malformed = RoomInfo.fromJson(
        edgeCases['malformed_blob_and_legacy_agents_ignored']!,
      );
      expect(malformed.nodes[0].agents, isEmpty);
      expect(malformed.nodes[0].agentsPresence, isNull);
      expect(malformed.nodes[1].status, NodeStatus.offline);

      for (final errKey in ['watch_error_envelope', 'missing_room_field']) {
        expect(
          () => RoomInfo.fromJson(edgeCases[errKey]!),
          throwsA(isA<FormatException>()),
        );
        expect(RoomInfo.tryParse(jsonEncode(edgeCases[errKey])), isNull);
      }
    });

    test(
      'tryParse skips login banner, toJson excludes live agents/blob, NodeStatus falls back, and malformed devices parse safely',
      () {
        const sampleLine =
            '{"room":"ab12","self":"meng","nodes":['
            '{"name":"laptop","status":"online","platform":"darwin/arm64","note":"my laptop","host_key":"ssh-ed25519 AAAAC3 test","shell":"herdr"}]}';
        expect(RoomInfo.tryParse('Welcome\n$sampleLine\n')!.room, 'ab12');
        expect(RoomInfo.tryParse('ssh: command failed'), isNull);
        expect(RoomInfo.tryParse(''), isNull);

        const node = RoomNode(
          name: 'laptop',
          status: NodeStatus.online,
          agents: [
            RoomAgent(
              tab: 'pane-1',
              title: 'claude',
              status: AgentStatus(state: AgentState.blocked),
            ),
          ],
          presence: {
            'agents': PresenceBlob(ct: 'Y3Q=', sig: 'c2ln', keys: {'k': 'v'}),
          },
        );
        expect(node.toJson().containsKey('agents'), isFalse);
        expect(node.toJson().containsKey('blob'), isFalse);
        expect(node.toJson().containsKey('presence'), isFalse);

        expect(NodeStatus.fromWire('online'), NodeStatus.online);
        expect(NodeStatus.fromWire('sleeping'), NodeStatus.sleeping);
        expect(NodeStatus.fromWire('rebooting'), NodeStatus.offline);
        expect(NodeStatus.fromWire(null), NodeStatus.offline);
        expect(
          RoomNode.fromJson(const {'name': 'legacy', 'online': true}).status,
          NodeStatus.offline,
        );

        final parsedRelay = RoomNode.fromJson(const {
          'name': 'tokyo',
          'status': 'online',
          'relay': true,
          'nat': ' cone ',
        });
        expect(parsedRelay.withAgents(const [], verified: true).nat, 'cone');

        final badDevices = RoomInfo.fromJson(const {
          'room': 'r1',
          'self': 'dev',
          'nodes': [],
          'devices': [
            123,
            null,
            {
              'name': 'valid-dev',
              'fingerprint': 'SHA256:abc',
              'self': true,
              'added': 'not-a-date',
            },
          ],
        });
        expect(badDevices.devices.single.name, 'valid-dev');
        expect(
          badDevices.devices.single.addedAt,
          DateTime.fromMillisecondsSinceEpoch(0, isUtc: true),
        );
        expect(
          RoomInfo.fromJson(const {
            'room': 'r1',
            'self': 'dev',
            'nodes': [],
            'devices': 'nope',
          }).devices,
          isEmpty,
        );
      },
    );
  });
}
