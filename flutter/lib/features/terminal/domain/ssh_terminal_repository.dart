import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';

abstract interface class SshTerminalRepository {
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
  });
}
