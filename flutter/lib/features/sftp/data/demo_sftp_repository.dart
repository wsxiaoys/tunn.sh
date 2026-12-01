import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/sftp/data/demo_sftp_session.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';

/// Serves the demo's in-memory files sessions, so the terminal's upload flow
/// writes into the bundled [DemoSftpSession] tree instead of reaching a node.
class DemoSftpRepository implements SftpRepository {
  const DemoSftpRepository();

  @override
  Future<SftpSession> connect(RoomTarget host) async => DemoSftpSession();
}
