import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';

abstract class SftpRepository {
  Future<SftpSession> connect(RoomTarget host);
}
