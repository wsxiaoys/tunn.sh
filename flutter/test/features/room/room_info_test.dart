import 'dart:convert';

import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:flutter_test/flutter_test.dart';

const _roomLine =
    '{"room":"ab12","self":"meng","nodes":['
    '{"name":"laptop","online":true,"platform":"darwin/arm64",'
    '"note":"my laptop","host_key":"ssh-ed25519 AAAAC3 test","reachable":true,'
    '"uploads":"/Users/meng/.local/share/tunn.sh/uploads","shell":"herdr"},'
    '{"name":"gpu","online":false,"note":"build box","reachable":true}]}';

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
      expect(laptop.reachable, isTrue);
      expect(laptop.uploads, '/Users/meng/.local/share/tunn.sh/uploads');
      expect(laptop.shell, 'herdr');

      final gpu = info.nodes.last;
      expect(gpu.name, 'gpu');
      expect(gpu.online, isFalse);
      expect(gpu.platform, '');
      expect(gpu.hostKey, '');
      expect(gpu.uploads, '');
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
      expect(info.nodes.single.reachable, isTrue);
    });

    test('returns null when there is no JSON object', () {
      expect(RoomInfo.tryParse('ssh: command failed'), isNull);
      expect(RoomInfo.tryParse(''), isNull);
    });

    test('returns null for a watch error line', () {
      expect(RoomInfo.tryParse('{"error":"unexpected EOF"}'), isNull);
    });

    test('parses nodes[].agents[] and drops invalid entries', () {
      const line =
          '{"room":"ab12","self":"meng","nodes":['
          '{"name":"laptop","online":true,"agents":['
          '{"tab":"pane-1","title":"claude fix","workspace":"ws1",'
          '"workspace_label":"backend","harness":"claude","state":"blocked",'
          '"kind":"permission","since":"2026-12-04T12:00:00Z"},'
          '{"tab":"pane-2","title":"codex","state":"working","kind":"permission"},'
          '{"tab":"","title":"no-tab","state":"working"},'
          '{"tab":"pane-3","title":"bad-state","state":"exploding"},'
          '{"tab":"pane-4","state":"idle"}'
          ']}]}';

      final info = RoomInfo.tryParse(line);

      expect(info, isNotNull);
      final agents = info!.nodes.single.agents;
      expect(agents, hasLength(3));

      expect(agents[0].tab, 'pane-1');
      expect(agents[0].title, 'claude fix');
      expect(agents[0].workspace, 'ws1');
      expect(agents[0].workspaceLabel, 'backend');
      expect(agents[0].harness, 'claude');
      expect(agents[0].state, AgentState.blocked);
      expect(agents[0].kind, AgentBlockedKind.permission);
      expect(agents[0].since, '2026-12-04T12:00:00Z');

      // kind is only kept when state == blocked.
      expect(agents[1].tab, 'pane-2');
      expect(agents[1].state, AgentState.working);
      expect(agents[1].kind, isNull);

      expect(agents[2].tab, 'pane-4');
      expect(agents[2].state, AgentState.idle);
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
            reachable: false,
            uploads: '/Users/meng/.local/share/tunn.sh/uploads',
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
      expect(laptop.reachable, isFalse);
      expect(laptop.uploads, '/Users/meng/.local/share/tunn.sh/uploads');
      expect(laptop.shell, 'zellij attach -c tunn');
      final gpu = copy.nodes.last;
      expect(gpu.name, 'gpu');
      expect(gpu.online, isFalse);
      expect(gpu.reachable, isTrue);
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
            'reachable': true,
            'uploads': '/Users/meng/.local/share/tunn.sh/uploads',
            'shell': 'herdr',
          },
          {
            'name': 'gpu',
            'online': false,
            'platform': '',
            'note': 'build box',
            'host_key': '',
            'reachable': true,
            'uploads': '',
            'shell': '',
          },
        ],
      });
    });

    test('RoomInfo.toJson and RoomNode.toJson exclude agents', () {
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
      );
      const room = RoomInfo(
        room: 'ab12',
        self: 'meng',
        nodes: [nodeWithAgents],
      );

      final nodeJson = nodeWithAgents.toJson();
      expect(nodeJson.containsKey('agents'), isFalse);

      final roomJson = room.toJson();
      final nodesJson = roomJson['nodes']! as List<Object?>;
      expect(
        (nodesJson.single! as Map<String, Object?>).containsKey('agents'),
        isFalse,
      );
      // Re-parsing cached JSON never carries a stale agent badge.
      final roundTripped = RoomInfo.fromJson(roomJson);
      expect(roundTripped.nodes.single.agents, isEmpty);
    });
  });
}
