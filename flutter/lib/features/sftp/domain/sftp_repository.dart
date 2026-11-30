import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';

abstract class SftpRepository {
  Future<SftpSession> connect(RoomTarget host);
}
