import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import '../../support/golden_vectors.dart';

void main() {
  final doc = loadGoldenContractDoc('room_info');
  final cases = indexGoldenVectors(doc['cases']);
  final edgeCases = indexGoldenVectors(doc['edge_cases']);

  const expectedWsHostKey =
      'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICmsuuFBvMrwsi4alNNNC8c2HlJtC/4SyJeUvJMilm3X';
  const expectedDevFingerprint =
      'SHA256:Z0AReG1azeB9NlpmfJRnotTPyLgtcHd7F1I/AiXjOns';
  const expectedRelayHostKey =
      'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIIuwThwbg93fMR9bzd98UO3jwIAvR+x5bioTHPQSmNnz';

  group('room_info.json contract vectors', () {
    test('envelope metadata and case inventory match expected vectors', () {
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
    });

    test('full_online_and_offline_nodes', () {
      final wire = cases['full_online_and_offline_nodes']!;
      final info = RoomInfo.fromJson(wire);
      final viaTryParse = RoomInfo.tryParse(jsonEncode(wire));
      expect(viaTryParse, isNotNull);

      for (final parsed in [info, viaTryParse!]) {
        expect(parsed.room, 'calm-otter-42');
        expect(parsed.self, 'dev');
        expect(parsed.relayHostKey, isEmpty);
        expect(parsed.nodes, hasLength(3));

        final buildBox = parsed.nodes[0];
        expect(buildBox.name, 'build-box');
        expect(buildBox.status, NodeStatus.offline);
        expect(buildBox.online, isFalse);
        expect(buildBox.sleeping, isFalse);
        expect(buildBox.platform, isEmpty);
        expect(buildBox.note, isEmpty);
        expect(buildBox.hostKey, isEmpty);
        expect(buildBox.shell, isEmpty);
        expect(buildBox.agents, isEmpty);
        expect(buildBox.agentsBlob, isNull);
        expect(buildBox.hasVerifiedAgentsSnapshot, isFalse);

        final legacyBox = parsed.nodes[1];
        expect(legacyBox.name, 'legacy-box');
        expect(legacyBox.status, NodeStatus.online);
        expect(legacyBox.online, isTrue);
        expect(legacyBox.sleeping, isFalse);
        expect(legacyBox.platform, 'darwin/arm64');
        expect(legacyBox.note, 'plain shell');
        expect(legacyBox.hostKey, isEmpty);
        expect(legacyBox.shell, isEmpty);
        expect(legacyBox.agents, isEmpty);
        expect(legacyBox.agentsBlob, isNull);
        expect(legacyBox.hasVerifiedAgentsSnapshot, isFalse);

        final ws = parsed.nodes[2];
        expect(ws.name, 'workstation-a');
        expect(ws.status, NodeStatus.online);
        expect(ws.online, isTrue);
        expect(ws.sleeping, isFalse);
        expect(ws.platform, 'linux/amd64');
        expect(ws.note, 'primary dev box');
        expect(ws.hostKey, expectedWsHostKey);
        expect(ws.shell, 'herdr');
        expect(ws.agents, isEmpty);
        expect(ws.hasVerifiedAgentsSnapshot, isFalse);
        expect(ws.agentsBlob, isNotNull);
        expect(ws.agentsBlob!.ct, 'dGVzdC1jaXBoZXJ0ZXh0');
        expect(ws.agentsBlob!.sig, 'dGVzdC1zaWduYXR1cmU=');
        expect(ws.agentsBlob!.keys, {
          expectedDevFingerprint: 'dGVzdC1zZWFsZWQtZGVr',
        });
      }

      // Verify toJson() -> RoomInfo.fromJson round-trip preserves cached fields
      // and intentionally omits live-only agents/blob.
      final roundTripped = RoomInfo.fromJson(info.toJson());
      expect(roundTripped.room, info.room);
      expect(roundTripped.self, info.self);
      expect(roundTripped.relayHostKey, info.relayHostKey);
      expect(roundTripped.nodes, hasLength(3));
      for (var i = 0; i < info.nodes.length; i++) {
        expect(roundTripped.nodes[i].name, info.nodes[i].name);
        expect(roundTripped.nodes[i].status, info.nodes[i].status);
        expect(roundTripped.nodes[i].online, info.nodes[i].online);
        expect(roundTripped.nodes[i].platform, info.nodes[i].platform);
        expect(roundTripped.nodes[i].note, info.nodes[i].note);
        expect(roundTripped.nodes[i].hostKey, info.nodes[i].hostKey);
        expect(roundTripped.nodes[i].shell, info.nodes[i].shell);
        expect(roundTripped.nodes[i].agents, isEmpty);
        expect(roundTripped.nodes[i].agentsBlob, isNull);
      }
    });

    test('empty_nodes_list', () {
      final wire = cases['empty_nodes_list']!;
      final info = RoomInfo.fromJson(wire);
      expect(info.room, 'calm-otter-42');
      expect(info.self, 'dev');
      expect(info.relayHostKey, isEmpty);
      expect(info.nodes, isEmpty);

      final roundTripped = RoomInfo.fromJson(info.toJson());
      expect(roundTripped.room, 'calm-otter-42');
      expect(roundTripped.self, 'dev');
      expect(roundTripped.nodes, isEmpty);
    });

    test('online_node_with_empty_blob_keys', () {
      final wire = cases['online_node_with_empty_blob_keys']!;
      final info = RoomInfo.fromJson(wire);
      expect(info.room, 'calm-otter-42');
      expect(info.self, 'dev');
      expect(info.relayHostKey, isEmpty);
      expect(info.nodes, hasLength(1));

      final ws = info.nodes.single;
      expect(ws.name, 'workstation-a');
      expect(ws.online, isTrue);
      expect(ws.platform, 'linux/amd64');
      expect(ws.note, isEmpty);
      expect(ws.hostKey, expectedWsHostKey);
      expect(ws.shell, 'zellij attach -c tunn');
      expect(ws.agents, isEmpty);
      expect(ws.agentsBlob, isNotNull);
      expect(ws.agentsBlob!.ct, 'dGVzdC1jaXBoZXJ0ZXh0');
      expect(ws.agentsBlob!.sig, 'dGVzdC1zaWduYXR1cmU=');
      expect(ws.agentsBlob!.keys, isEmpty);
    });

    test('minimal_room_empty_self', () {
      final wire = cases['minimal_room_empty_self']!;
      final info = RoomInfo.fromJson(wire);
      expect(info.room, 'calm-otter-42');
      expect(info.self, isEmpty);
      expect(info.relayHostKey, isEmpty);
      expect(info.nodes, hasLength(1));

      final edge = info.nodes.single;
      expect(edge.name, 'edge-node');
      expect(edge.online, isFalse);
      expect(edge.platform, isEmpty);
      expect(edge.note, 'standby edge');
      expect(edge.hostKey, isEmpty);
      expect(edge.shell, isEmpty);
      expect(edge.agents, isEmpty);
      expect(edge.agentsBlob, isNull);
    });

    test('restricted_node', () {
      final wire = cases['restricted_node']!;
      final info = RoomInfo.fromJson(wire);
      expect(info.room, 'calm-otter-42');
      expect(info.self, 'dev');
      expect(info.nodes, hasLength(2));

      final sandbox = info.nodes[0];
      expect(sandbox.name, 'sandbox');
      expect(sandbox.online, isTrue);
      expect(sandbox.platform, 'linux/amd64');
      expect(sandbox.note, 'isolated runner');
      expect(sandbox.restricted, isTrue);

      final worker = info.nodes[1];
      expect(worker.name, 'worker');
      expect(worker.online, isFalse);
      expect(worker.restricted, isFalse);

      final encoded = info.toJson();
      final roundTripped = RoomInfo.fromJson(encoded);
      expect(roundTripped.nodes[0].restricted, isTrue);
      expect(roundTripped.nodes[1].restricted, isFalse);
    });

    test('sleeping_node', () {
      final wire = cases['sleeping_node']!;
      final info = RoomInfo.fromJson(wire);
      expect(info.room, 'calm-otter-42');
      expect(info.self, 'dev');
      expect(info.nodes, hasLength(2));

      final sandbox = info.nodes[0];
      expect(sandbox.name, 'sb-a1b2');
      expect(sandbox.status, NodeStatus.sleeping);
      expect(sandbox.online, isFalse);
      expect(sandbox.sleeping, isTrue);
      expect(sandbox.note, 'on-demand sandbox');

      final worker = info.nodes[1];
      expect(worker.name, 'worker');
      expect(worker.status, NodeStatus.offline);
      expect(worker.online, isFalse);
      expect(worker.sleeping, isFalse);

      // Verify toJson always writes status and omits legacy online/wakeable keys.
      final encoded = info.toJson();
      final encodedNodes = encoded['nodes']! as List<Object?>;
      final n0 = encodedNodes[0]! as Map<String, Object?>;
      final n1 = encodedNodes[1]! as Map<String, Object?>;
      expect(n0['status'], 'sleeping');
      expect(n1['status'], 'offline');
      expect(n0.containsKey('online'), isFalse);
      expect(n0.containsKey('wakeable'), isFalse);

      final roundTripped = RoomInfo.fromJson(encoded);
      expect(roundTripped.nodes[0].status, NodeStatus.sleeping);
      expect(roundTripped.nodes[1].status, NodeStatus.offline);

      // withAgents must preserve status.
      final copied = sandbox.withAgents(const [], verified: true);
      expect(copied.status, NodeStatus.sleeping);
    });

    test('devices_for_device_caller', () {
      final wire = cases['devices_for_device_caller']!;
      final info = RoomInfo.fromJson(wire);
      expect(info.room, 'calm-otter-42');
      expect(info.self, 'dev');
      expect(info.devices, hasLength(2));

      final d0 = info.devices[0];
      expect(d0.name, 'dev');
      expect(d0.fingerprint, expectedDevFingerprint);
      expect(d0.isSelf, isTrue);
      expect(d0.addedAt, DateTime.utc(2026, 12, 5, 10));

      final d1 = info.devices[1];
      expect(d1.name, 'phone');
      expect(
        d1.fingerprint,
        'SHA256:TwNiJoKCQWluNzT7uFDS0tmFUkAzf0giqbjEjYSACHE',
      );
      expect(d1.isSelf, isFalse);
      expect(d1.addedAt, DateTime.utc(2026, 12, 6, 8, 15));

      final roundTripped = RoomInfo.fromJson(info.toJson());
      expect(roundTripped.devices, info.devices);
    });

    test('devices_omitted_for_node_caller', () {
      final wire = cases['devices_omitted_for_node_caller']!;
      final info = RoomInfo.fromJson(wire);
      expect(info.room, 'calm-otter-42');
      expect(info.self, 'worker');
      expect(info.devices, isEmpty);
      expect(info.toJson().containsKey('devices'), isFalse);
    });

    test('relay_node', () {
      final wire = cases['relay_node']!;
      final info = RoomInfo.fromJson(wire);
      expect(info.room, 'calm-otter-42');
      expect(info.self, 'dev');
      expect(info.nodes, hasLength(2));

      final exitBox = info.nodes[0];
      expect(exitBox.name, 'exit-box');
      expect(exitBox.online, isTrue);
      expect(exitBox.platform, 'linux/amd64');
      expect(exitBox.note, 'exit relay');
      expect(exitBox.nat, 'cone');
      expect(exitBox.relay, isTrue);

      final worker = info.nodes[1];
      expect(worker.name, 'worker');
      expect(worker.online, isTrue);
      expect(worker.relay, isFalse);

      final encoded = info.toJson();
      final encodedNodes = encoded['nodes']! as List<Object?>;
      expect((encodedNodes[0]! as Map<String, Object?>)['relay'], isTrue);
      expect(
        (encodedNodes[1]! as Map<String, Object?>).containsKey('relay'),
        isFalse,
      );

      final roundTripped = RoomInfo.fromJson(encoded);
      expect(roundTripped.nodes[0].relay, isTrue);
      expect(roundTripped.nodes[0].nat, 'cone');
      expect(roundTripped.nodes[1].relay, isFalse);
    });

    test('edge: null_nodes_and_cached_relay_host_key', () {
      final wire = edgeCases['null_nodes_and_cached_relay_host_key']!;
      final info = RoomInfo.fromJson(wire);
      expect(info.room, 'calm-otter-42');
      expect(info.self, 'dev');
      expect(info.nodes, isEmpty);
      expect(info.relayHostKey, expectedRelayHostKey);

      final roundTripped = RoomInfo.fromJson(info.toJson());
      expect(roundTripped.relayHostKey, expectedRelayHostKey);
      expect(roundTripped.nodes, isEmpty);
    });

    test('edge: malformed_blob_and_legacy_agents_ignored', () {
      final wire = edgeCases['malformed_blob_and_legacy_agents_ignored']!;
      final info = RoomInfo.fromJson(wire);
      expect(RoomInfo.tryParse(jsonEncode(wire)), isNotNull);

      expect(info.room, 'calm-otter-42');
      expect(info.self, isEmpty);
      expect(info.relayHostKey, isEmpty);
      expect(info.nodes, hasLength(2));

      final n0 = info.nodes[0];
      expect(n0.name, 'workstation-a');
      expect(n0.online, isTrue);
      expect(n0.platform, isEmpty);
      expect(n0.note, 'legacy fields');
      expect(n0.hostKey, isEmpty);
      expect(n0.shell, isEmpty);
      expect(n0.agents, isEmpty);
      expect(n0.agentsBlob, isNull);

      final n1 = info.nodes[1];
      expect(n1.name, isEmpty);
      expect(n1.status, NodeStatus.offline);
      expect(n1.online, isFalse);
      expect(n1.platform, isEmpty);
      expect(n1.note, isEmpty);
      expect(n1.hostKey, isEmpty);
      expect(n1.shell, isEmpty);
      expect(n1.agents, isEmpty);
      expect(n1.agentsBlob, isNull);
    });

    test('edge: watch_error_envelope', () {
      final wire = edgeCases['watch_error_envelope']!;
      expect(() => RoomInfo.fromJson(wire), throwsA(isA<FormatException>()));
      expect(RoomInfo.tryParse(jsonEncode(wire)), isNull);
    });

    test('edge: missing_room_field', () {
      final wire = edgeCases['missing_room_field']!;
      expect(() => RoomInfo.fromJson(wire), throwsA(isA<FormatException>()));
      expect(RoomInfo.tryParse(jsonEncode(wire)), isNull);
    });
  });

  group('RoomInfo.tryParse and toJson edge behavior', () {
    const sampleLine =
        '{"room":"ab12","self":"meng","nodes":['
        '{"name":"laptop","status":"online","platform":"darwin/arm64",'
        '"note":"my laptop","host_key":"ssh-ed25519 AAAAC3 test",'
        '"shell":"herdr"},'
        '{"name":"gpu","status":"offline","note":"build box"}]}';

    test('skips a login banner printed before the JSON object', () {
      final info = RoomInfo.tryParse('Welcome to tunn.sh\n$sampleLine\n');

      expect(info, isNotNull);
      expect(info!.room, 'ab12');
    });

    test('returns null when there is no JSON object', () {
      expect(RoomInfo.tryParse('ssh: command failed'), isNull);
      expect(RoomInfo.tryParse(''), isNull);
    });

    test('toJson uses the relay wire keys', () {
      final room = RoomInfo.tryParse(sampleLine)!;

      expect(room.toJson(), {
        'room': 'ab12',
        'self': 'meng',
        'nodes': [
          {
            'name': 'laptop',
            'status': 'online',
            'platform': 'darwin/arm64',
            'note': 'my laptop',
            'host_key': 'ssh-ed25519 AAAAC3 test',
            'shell': 'herdr',
          },
          {
            'name': 'gpu',
            'status': 'offline',
            'platform': '',
            'note': 'build box',
            'host_key': '',
            'shell': '',
          },
        ],
      });
    });

    test('RoomInfo.toJson and RoomNode.toJson exclude agents and blob', () {
      const nodeWithAgents = RoomNode(
        name: 'laptop',
        status: NodeStatus.online,
        agents: [
          RoomAgent(
            tab: 'pane-1',
            title: 'claude',
            status: AgentStatus(
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
            ),
          ),
        ],
        agentsBlob: RoomAgentsBlob(
          ct: 'Y3Q=',
          sig: 'c2ln',
          keys: {'SHA256:abc': 'a2V5'},
        ),
      );
      const room = RoomInfo(
        room: 'ab12',
        self: 'meng',
        nodes: [nodeWithAgents],
      );

      final nodeJson = nodeWithAgents.toJson();
      expect(nodeJson.containsKey('agents'), isFalse);
      expect(nodeJson.containsKey('blob'), isFalse);

      final roomJson = room.toJson();
      final nodesJson = roomJson['nodes']! as List<Object?>;
      final cachedNode = nodesJson.single! as Map<String, Object?>;
      expect(cachedNode.containsKey('agents'), isFalse);
      expect(cachedNode.containsKey('blob'), isFalse);
      // Re-parsing cached JSON never carries a stale agent badge or blob.
      final roundTripped = RoomInfo.fromJson(roomJson);
      expect(roundTripped.nodes.single.agents, isEmpty);
      expect(roundTripped.nodes.single.agentsBlob, isNull);
    });

    test('RoomNode parses, serializes, and preserves relay and nat', () {
      final parsed = RoomNode.fromJson(const {
        'name': 'tokyo-vps',
        'status': 'online',
        'relay': true,
        'nat': ' cone ',
      });
      expect(parsed.relay, isTrue);
      expect(parsed.nat, 'cone');
      expect(parsed.toJson()['relay'], isTrue);
      expect(parsed.toJson()['nat'], 'cone');

      final withAgents = parsed.withAgents(const [], verified: true);
      expect(withAgents.relay, isTrue);
      expect(withAgents.nat, 'cone');

      const defaults = RoomNode(
        name: 'workstation-a',
        status: NodeStatus.online,
      );
      expect(defaults.relay, isFalse);
      expect(defaults.nat, '');
      expect(defaults.toJson().containsKey('relay'), isFalse);
      expect(defaults.toJson().containsKey('nat'), isFalse);
    });

    test('NodeStatus.fromWire falls back to offline for unknown or missing values', () {
      expect(NodeStatus.fromWire('online'), NodeStatus.online);
      expect(NodeStatus.fromWire('sleeping'), NodeStatus.sleeping);
      expect(NodeStatus.fromWire('offline'), NodeStatus.offline);
      expect(NodeStatus.fromWire('rebooting'), NodeStatus.offline);
      expect(NodeStatus.fromWire(null), NodeStatus.offline);
      expect(NodeStatus.fromWire(true), NodeStatus.offline);

      // Legacy boolean fields without status are ignored.
      final legacyOnly = RoomNode.fromJson(const {
        'name': 'legacy',
        'online': true,
      });
      expect(legacyOnly.status, NodeStatus.offline);
    });

    test('legacy cached room without devices key parses and round-trips', () {
      final info = RoomInfo.fromJson(const {
        'room': 'legacy-room-1',
        'self': 'phone',
        'nodes': [
          {'name': 'box', 'status': 'online', 'platform': 'linux/amd64'},
        ],
      });
      expect(info.devices, isEmpty);
      final encoded = info.toJson();
      expect(encoded.containsKey('devices'), isFalse);
      final roundTripped = RoomInfo.fromJson(encoded);
      expect(roundTripped.devices, isEmpty);
      expect(roundTripped.nodes.single.name, 'box');
    });

    test('malformed devices field parses without throwing', () {
      final nonList = RoomInfo.fromJson(const {
        'room': 'r1',
        'self': 'dev',
        'nodes': [],
        'devices': 'nope',
      });
      expect(nonList.devices, isEmpty);

      final mixedList = RoomInfo.fromJson(const {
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
      expect(mixedList.devices, hasLength(1));
      expect(mixedList.devices.single.name, 'valid-dev');
      expect(mixedList.devices.single.isSelf, isTrue);
      expect(
        mixedList.devices.single.addedAt,
        DateTime.fromMillisecondsSinceEpoch(0, isUtc: true),
      );
    });
  });
}
