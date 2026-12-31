import 'dart:convert';

import 'package:tunn_app/core/paths/posix_paths.dart';

export 'package:tunn_app/core/paths/posix_paths.dart'
    show toSftpWindowsPath, toWindowsGitPath;

/// One node resource sample: percentages `0..100`, or `-1` when the node could
/// not read that metric (an older node, or a platform without it). The status
/// bar shows only the values that are `>= 0`.
class NodeStats {
  const NodeStats({required this.cpu, required this.mem, required this.disk});

  final int cpu;
  final int mem;
  final int disk;

  /// Whether the node reported at least one metric; when false the status bar
  /// has nothing to show and stays hidden.
  bool get hasAny => cpu >= 0 || mem >= 0 || disk >= 0;

  factory NodeStats.fromJson(Map<String, Object?> json) {
    int read(String key) {
      final value = json[key];
      return value is int ? value : -1;
    }

    return NodeStats(cpu: read('cpu'), mem: read('mem'), disk: read('disk'));
  }

  @override
  bool operator ==(Object other) =>
      other is NodeStats &&
      other.cpu == cpu &&
      other.mem == mem &&
      other.disk == disk;

  @override
  int get hashCode => Object.hash(cpu, mem, disk);

  @override
  String toString() => 'NodeStats(cpu: $cpu, mem: $mem, disk: $disk)';
}

/// The captured result of one non-interactive remote command: the two output
/// streams as UTF-8 text plus the exit code (`-1` when the channel closed
/// without reporting one, e.g. after a timeout).
class ExecOutput {
  const ExecOutput({
    required this.stdout,
    required this.stderr,
    required this.exitCode,
  });

  final String stdout;
  final String stderr;
  final int exitCode;

  @override
  bool operator ==(Object other) =>
      other is ExecOutput &&
      other.stdout == stdout &&
      other.stderr == stderr &&
      other.exitCode == exitCode;

  @override
  int get hashCode => Object.hash(stdout, stderr, exitCode);

  @override
  String toString() =>
      'ExecOutput(exitCode: $exitCode, stdout: ${jsonEncode(stdout)}, '
      'stderr: ${jsonEncode(stderr)})';
}

/// Whether [platform] (in `os/arch` form, e.g. `windows/amd64`,
/// `windows/arm64`) identifies a Windows node.
bool isWindowsPlatform(String? platform) {
  if (platform == null || platform.isEmpty) {
    return false;
  }
  return platform.trim().split('/').first.toLowerCase() == 'windows';
}

/// Quotes one argument as a single POSIX shell word. A plain word passes
/// through unchanged; anything else is wrapped in single quotes with embedded
/// quotes escaped.
String shellQuote(String arg) {
  if (RegExp(r'^[\w@%+=:,./-]+$').hasMatch(arg)) {
    return arg;
  }
  return "'${arg.replaceAll("'", r"'\''")}'";
}

/// Quotes one argument as a single PowerShell 5.1 / 7 verbatim string literal.
/// Always wraps in single quotes so PowerShell metacharacters (`,`, `@`, `%`,
/// `$`, `;`, `#`, `--`, etc.) are never interpreted.
String psQuote(String arg) => "'${arg.replaceAll("'", "''")}'";

final RegExp _windowsSafeUnquotedPathRe = RegExp(
  r'^(?:[A-Za-z]:[/\\][A-Za-z0-9._/\\-]*|[A-Za-z0-9._/\\][A-Za-z0-9._/\\-]*)$',
);

/// Formats an SFTP or Win32 path for insertion into a Windows PowerShell
/// terminal: converts `/C:/...` to a full Windows drive path (`C:/...`) and
/// quotes with [psQuote] whenever the path contains spaces, quotes, or any
/// PowerShell metacharacters (`` ` ``, `,`, `@`, `%`, `$`, `&`, `;`, `(`, `)`,
/// `{`, `}`, `[`, `]`, `#`, `~`, etc.). Never emits `~/'...'`.
String windowsShellQuotePath(String path) {
  final winPath = toWindowsGitPath(path);
  if (winPath.isNotEmpty && _windowsSafeUnquotedPathRe.hasMatch(winPath)) {
    return winPath;
  }
  return psQuote(winPath);
}

/// One read-only git invocation rooted at [root]. It never prompts, never
/// pages, never touches the optional locks or fsmonitor, and treats pathspecs
/// literally — the same command line the web client runs over `exec`.
///
/// When [isWindows] is true, emits a PowerShell 5.1 / 7 invocation targeting
/// [toWindowsGitPath] quoted with [psQuote].
String gitCmd(String root, String args, {bool isWindows = false}) {
  if (isWindows) {
    final winRoot = psQuote(toWindowsGitPath(root));
    return r"$env:GIT_TERMINAL_PROMPT='0'; $env:GIT_PAGER='cat'; "
        '& git --no-pager --no-optional-locks --literal-pathspecs '
        "-c 'core.fsmonitor=' -C $winRoot $args";
  }
  return 'GIT_TERMINAL_PROMPT=0 GIT_PAGER=cat git --no-pager --no-optional-locks '
      '--literal-pathspecs -c core.fsmonitor= -C ${shellQuote(root)} $args';
}
