import 'package:conduit/core/domain/room_target.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';

abstract class SftpRepository {
  Future<SftpSession> connect(RoomTarget host);
}
