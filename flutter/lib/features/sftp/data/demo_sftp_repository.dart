import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/sftp/data/demo_sftp_session.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';

/// Serves the demo's in-memory files sessions, so the terminal's upload flow
/// writes into the bundled [DemoSftpSession] tree instead of reaching a node.
class DemoSftpRepository implements SftpRepository {
  const DemoSftpRepository();

  @override
  Future<SftpSession> connect(RoomTarget host) async => DemoSftpSession();
}
