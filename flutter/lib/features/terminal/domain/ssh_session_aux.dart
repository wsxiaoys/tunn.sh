import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

/// The extra, optional capabilities a live terminal session may expose on top
/// of [SshTerminalSession]: the terminal's state (cwd, node stats, muxer tabs)
/// and tab actions over the `tunn.ctrl:0` control channel, one-shot commands
/// over `exec`, and a files session over `sftp` — all multiplexed on the
/// terminal's own SSH connection.
///
/// It is a separate interface so the plain `SshTerminalSession` test doubles
/// stay clean: a session that does not implement it (or an older node that
/// rejects the control channel) simply reports nothing and the status bar
/// degrades silently.
abstract interface class SshSessionAux {
  /// The active terminal's state snapshot, or null when unavailable.
  Future<TermState?> fetchState();

  /// Runs one tab [action] on the attached muxer and returns the updated
  /// state, or null when the node refused it or is unreachable. [id] addresses
  /// `select` / `close`; [cwd] sets the starting directory for `new`; [harness]
  /// starts a coding agent there (`claude` / `codex` / `opencode` / `pi` /
  /// `antigravity`), empty for a plain shell; [prompt] passes an optional
  /// initial interactive prompt to a coding agent harness.
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  });

  /// Signals that the terminal gained focus (`{"op":"focus"}`) over
  /// `tunn.ctrl:0` so dynamic multi-platform ownership (e.g. Rex) can follow.
  /// Best-effort: older nodes that do not recognize the op ignore it.
  Future<void> focus();

  /// Signals that the terminal lost focus (`{"op":"blur"}`) over
  /// `tunn.ctrl:0`. Best-effort: older nodes ignore it.
  Future<void> blur();

  /// Releases remote size control (`{"op":"release_size"}`) over `tunn.ctrl:0`
  /// when switching into non-fit mode so competing viewers keep their geometry.
  /// Best-effort: older nodes ignore it.
  Future<void> releaseSize();

  /// Clears any control-channel retry backoff so the next `tunn.ctrl:0`
  /// request attempts to open the channel immediately (e.g. on foreground
  /// resume or an explicit user tab action).
  void resetCtrlBackoff();

  /// Runs one non-interactive command on the same SSH connection.
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  });

  /// Opens a files session sharing this connection's [SSHClient].
  Future<SftpSession> openSftp();
}
