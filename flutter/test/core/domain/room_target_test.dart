import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';

void main() {
  test('RoomTarget defaults connectionTimeoutSeconds to 25', () {
    const target = RoomTarget(id: 'n', name: 'n', host: 'n.tunn', port: 22);
    expect(
      const RoomTarget(
        id: 'n',
        name: 'n',
        host: 'n.tunn',
        port: 22,
      ).connectionTimeoutSeconds,
      25,
    );
    expect(target.copyWith().connectionTimeoutSeconds, 25);
    expect(
      target.copyWith(connectionTimeoutSeconds: 40).connectionTimeoutSeconds,
      40,
    );
  });
}
