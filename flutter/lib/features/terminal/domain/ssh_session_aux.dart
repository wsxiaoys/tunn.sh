import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';

/// The extra, optional capabilities a live terminal session may expose on top
/// of [SshTerminalSession]: node stats and cwd over the `tunn.ctrl:0` control
/// channel, one-shot commands over `exec`, and a files session over `sftp` —
/// all multiplexed on the terminal's own SSH connection.
///
/// It is a separate interface so the plain `SshTerminalSession` test doubles
/// stay clean: a session that does not implement it (or an older node that
/// rejects the control channel) simply reports nothing and the status bar
/// degrades silently.
abstract interface class SshSessionAux {
  /// The node's latest cpu/memory/disk sample, or null when unavailable.
  Future<NodeStats?> fetchStats();

  /// The active shell's working directory, or null when unavailable.
  Future<String?> fetchCwd();

  /// Runs one non-interactive command on the same SSH connection.
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  });

  /// Opens a files session sharing this connection's [SSHClient].
  Future<SftpSession> openSftp();
}
