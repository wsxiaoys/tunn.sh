import 'dart:convert';

import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter_test/flutter_test.dart';

const _roomLine =
    '{"room":"ab12","self":"meng","manage":true,"nodes":['
    '{"name":"laptop","online":true,"platform":"darwin/arm64",'
    '"note":"my laptop","host_key":"ssh-ed25519 AAAAC3 test","reachable":true,'
    '"uploads":"/Users/meng/.local/share/tunn.sh/uploads","shell":"herdr"},'
    '{"name":"gpu","online":false,"note":"build box","reachable":true}]}';

void main() {
  group('RoomInfo.tryParse', () {
    test('parses the relay JSON line into room, self, manage and nodes', () {
      final info = RoomInfo.tryParse(_roomLine);

      expect(info, isNotNull);
      expect(info!.room, 'ab12');
      expect(info.self, 'meng');
      expect(info.manage, isTrue);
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
        '{"room":"r","self":"me","manage":false,"nodes":[{"name":"n"}]}',
      );

      expect(info!.nodes.single.online, isFalse);
      expect(info.nodes.single.note, '');
      expect(info.nodes.single.reachable, isTrue);
    });

    test('reports manage true for a member device that may manage', () {
      final info = RoomInfo.tryParse(
        '{"room":"ab12","self":"meng","manage":true,"nodes":[]}',
      );

      expect(info, isNotNull);
      expect(info!.manage, isTrue);
    });

    test('returns null when there is no JSON object', () {
      expect(RoomInfo.tryParse('ssh: command failed'), isNull);
      expect(RoomInfo.tryParse(''), isNull);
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
        manage: true,
        nodes: [
          RoomNode(
            name: 'laptop',
            online: true,
            platform: 'darwin/arm64',
            note: 'my laptop',
            hostKey: 'ssh-ed25519 AAAAC3 test',
            reachable: false,
            uploads: '/Users/meng/.local/share/tunn.sh/uploads',
            shell: 'tmux new -A -s tunn',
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
      expect(copy.manage, isTrue);
      expect(copy.nodes, hasLength(2));
      final laptop = copy.nodes.first;
      expect(laptop.name, 'laptop');
      expect(laptop.online, isTrue);
      expect(laptop.platform, 'darwin/arm64');
      expect(laptop.note, 'my laptop');
      expect(laptop.hostKey, 'ssh-ed25519 AAAAC3 test');
      expect(laptop.reachable, isFalse);
      expect(laptop.uploads, '/Users/meng/.local/share/tunn.sh/uploads');
      expect(laptop.shell, 'tmux new -A -s tunn');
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
        'manage': true,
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
  });
}
