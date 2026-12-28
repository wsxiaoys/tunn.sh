import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/demo_mode.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/data/demo_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';

export 'package:tunn_app/core/demo_mode.dart' show demoRoomTarget;

/// Serves the demo's terminal sessions.
///
/// This is the place the app decides which session the demo's target gets:
/// [demoRoomTarget] always resolves to a network-free [DemoTerminalSession], so
/// the real SSH path is routed around rather than special-cased inside it.
///
/// [fallback] is the app's own terminal repository. The demo never connects
/// through it — nothing else in the demo opens a target — but threading it in
/// keeps that bypass explicit, and it lets a test inject an instrumented
/// repository that throws on any use and prove the demo path opens no SSH
/// client.
class DemoSshTerminalRepository implements SshTerminalRepository {
  const DemoSshTerminalRepository({this.fallback, this.sftpRepository});

  final SshTerminalRepository? fallback;
  final SftpRepository? sftpRepository;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  }) {
    if (host.id == demoRoomTarget.id) {
      final sftp = sftpRepository;
      return Future<SshTerminalSession>.value(
        DemoTerminalSession(
          openSftp: sftp == null ? null : () => sftp.connect(demoRoomTarget),
        ),
      );
    }
    final fallback = this.fallback;
    if (fallback == null) {
      throw const AppFailure('The demo only reaches its own local session.');
    }
    return fallback.connect(
      host,
      columns: columns,
      rows: rows,
      initialTabId: initialTabId,
      keepSize: keepSize,
    );
  }
}
