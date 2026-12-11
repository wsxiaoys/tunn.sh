import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';

abstract interface class SshTerminalRepository {
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  });
}
