import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

/// The extra, optional capabilities a live terminal session may expose on top
/// of [SshTerminalSession]: node state & muxer tab actions over `daemon.sock`
/// HTTP (`direct-streamlocal@openssh.com`) and per-PTY SSH channel requests,
/// structured git/docs endpoints (`/ext/app/v1/git/*`), and a files session over
/// `sftp` — all multiplexed on the terminal's own SSH connection.
///
/// It is a separate interface so the plain `SshTerminalSession` test doubles
/// stay clean: a session that does not implement it simply reports nothing and
/// the status bar degrades silently.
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

  /// Signals that the terminal gained focus (`focus@tunn.sh`) on the active
  /// PTY channel so dynamic multi-platform ownership (e.g. Rex) can follow.
  /// Best-effort.
  Future<void> focus();

  /// Signals that the terminal lost focus (`blur@tunn.sh`) on the active PTY
  /// channel. Best-effort.
  Future<void> blur();

  /// Releases remote size control (`release-size@tunn.sh`) on the active PTY
  /// channel when switching into non-fit mode so competing viewers keep their
  /// geometry. Best-effort.
  Future<void> releaseSize();

  /// Queries `GET /ext/app/v1/git/status?cwd=...` on the node daemon, or returns null
  /// when unavailable or unreachable.
  Future<NodeGitStatus?> fetchGitStatus(String cwd);

  /// Queries `GET /ext/app/v1/git/diff?repo=...&path=...&staged=0|1` on the node
  /// daemon, or returns null when unavailable or unreachable.
  Future<NodeGitDiff?> fetchGitDiff(
    String repo,
    String path, {
    bool staged = false,
  });

  /// Queries `GET /ext/app/v1/git/docs?cwd=...` on the node daemon, or returns null
  /// when unavailable or unreachable.
  Future<NodeGitDocs?> fetchGitDocs(String cwd);

  /// Opens a files session sharing this connection's SSH client.
  Future<SftpSession> openSftp();
}
