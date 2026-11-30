import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter_test/flutter_test.dart';

const _roomLine =
    '{"room":"ab12","self":"meng","admin":true,"nodes":['
    '{"name":"laptop","online":true,"platform":"darwin/arm64",'
    '"note":"my laptop","host_key":"ssh-ed25519 AAAAC3 test","reachable":true,'
    '"uploads":"/Users/meng/.local/share/tunn.sh/uploads","shell":"herdr"},'
    '{"name":"gpu","online":false,"note":"build box","reachable":true}]}';

void main() {
  group('RoomInfo.tryParse', () {
    test('parses the relay JSON line into room, self, admin and nodes', () {
      final info = RoomInfo.tryParse(_roomLine);

      expect(info, isNotNull);
      expect(info!.room, 'ab12');
      expect(info.self, 'meng');
      expect(info.admin, isTrue);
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
        '{"room":"r","self":"me","admin":false,"nodes":[{"name":"n"}]}',
      );

      expect(info!.nodes.single.online, isFalse);
      expect(info.nodes.single.note, '');
      expect(info.nodes.single.reachable, isTrue);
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
}
