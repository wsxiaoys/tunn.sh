import 'dart:convert';

import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:flutter_test/flutter_test.dart';

const _roomLine =
    '{"room":"ab12","self":"meng","nodes":['
    '{"name":"laptop","online":true,"platform":"darwin/arm64",'
    '"note":"my laptop","host_key":"ssh-ed25519 AAAAC3 test",'
    '"shell":"herdr"},'
    '{"name":"gpu","online":false,"note":"build box"}]}';

void main() {
  group('RoomInfo.tryParse', () {
    test('parses the relay JSON line into room, self and nodes', () {
      final info = RoomInfo.tryParse(_roomLine);

      expect(info, isNotNull);
      expect(info!.room, 'ab12');
      expect(info.self, 'meng');
      expect(info.nodes, hasLength(2));

      final laptop = info.nodes.first;
      expect(laptop.name, 'laptop');
      expect(laptop.online, isTrue);
      expect(laptop.platform, 'darwin/arm64');
      expect(laptop.note, 'my laptop');
      expect(laptop.hostKey, 'ssh-ed25519 AAAAC3 test');
      expect(laptop.shell, 'herdr');

      final gpu = info.nodes.last;
      expect(gpu.name, 'gpu');
      expect(gpu.online, isFalse);
      expect(gpu.platform, '');
      expect(gpu.hostKey, '');
      expect(gpu.shell, '');
    });

    test('skips a login banner printed before the JSON object', () {
      final info = RoomInfo.tryParse('Welcome to tunn.sh\n$_roomLine\n');

      expect(info, isNotNull);
      expect(info!.room, 'ab12');
    });

    test('tolerates a node missing optional fields', () {
      final info = RoomInfo.tryParse(
        '{"room":"r","self":"me","nodes":[{"name":"n"}]}',
      );

      expect(info!.nodes.single.online, isFalse);
      expect(info.nodes.single.note, '');
    });

    test('returns null when there is no JSON object', () {
      expect(RoomInfo.tryParse('ssh: command failed'), isNull);
      expect(RoomInfo.tryParse(''), isNull);
    });

    test('returns null for a watch error line', () {
      expect(RoomInfo.tryParse('{"error":"unexpected EOF"}'), isNull);
    });

    test('parses nodes[].blob and ignores legacy nodes[].agents', () {
      const line =
          '{"room":"ab12","self":"meng","nodes":['
          '{"name":"laptop","online":true,'
          '"agents":[{"tab":"pane-1","title":"spoof","state":"working"}],'
          '"blob":{"ct":"Y3Q=","sig":"c2ln","keys":{"SHA256:abc":"a2V5"}}},'
          '{"name":"bad-blob","online":true,"blob":{"ct":123,"sig":"x","keys":{}}}'
          ']}';

      final info = RoomInfo.tryParse(line);

      expect(info, isNotNull);
      final laptop = info!.nodes.first;
      expect(laptop.agents, isEmpty);
      expect(laptop.agentsBlob, isNotNull);
      expect(laptop.agentsBlob!.ct, 'Y3Q=');
      expect(laptop.agentsBlob!.sig, 'c2ln');
      expect(laptop.agentsBlob!.keys, {'SHA256:abc': 'a2V5'});

      final badBlob = info.nodes.last;
      expect(badBlob.agents, isEmpty);
      expect(badBlob.agentsBlob, isNull);
    });
  });

  group('RoomInfo.fromJson', () {
    test('throws when the room id is missing', () {
      expect(
        () => RoomInfo.fromJson(const {'self': 'me'}),
        throwsA(isA<FormatException>()),
      );
    });
  });

  group('RoomInfo.toJson', () {
    test('round-trips every RoomInfo and RoomNode field', () {
      const original = RoomInfo(
        room: 'ab12',
        self: 'meng',
        nodes: [
          RoomNode(
            name: 'laptop',
            online: true,
            platform: 'darwin/arm64',
            note: 'my laptop',
            hostKey: 'ssh-ed25519 AAAAC3 test',
            shell: 'zellij attach -c tunn',
          ),
          RoomNode(name: 'gpu', online: false),
        ],
      );

      // Through a real JSON string, as the cache stores it.
      final decoded =
          jsonDecode(jsonEncode(original.toJson())) as Map<String, Object?>;
      final copy = RoomInfo.fromJson(decoded);

      expect(copy.room, 'ab12');
      expect(copy.self, 'meng');
      expect(copy.nodes, hasLength(2));
      final laptop = copy.nodes.first;
      expect(laptop.name, 'laptop');
      expect(laptop.online, isTrue);
      expect(laptop.platform, 'darwin/arm64');
      expect(laptop.note, 'my laptop');
      expect(laptop.hostKey, 'ssh-ed25519 AAAAC3 test');
      expect(laptop.shell, 'zellij attach -c tunn');
      final gpu = copy.nodes.last;
      expect(gpu.name, 'gpu');
      expect(gpu.online, isFalse);
      expect(gpu.platform, isEmpty);
    });

    test('uses the relay wire keys', () {
      final room = RoomInfo.tryParse(_roomLine)!;

      expect(room.toJson(), {
        'room': 'ab12',
        'self': 'meng',
        'nodes': [
          {
            'name': 'laptop',
            'online': true,
            'platform': 'darwin/arm64',
            'note': 'my laptop',
            'host_key': 'ssh-ed25519 AAAAC3 test',
            'shell': 'herdr',
          },
          {
            'name': 'gpu',
            'online': false,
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
        online: true,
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
  });
}
