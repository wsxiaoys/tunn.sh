import 'package:tunn_app/core/paths/posix_paths.dart';

/// Machine resource usage reported by the node over `GET /v1/status`
/// (`stats`). Each field is an integer percentage `0..100`, or `-1` when the
/// metric could not be sampled on the node's platform.
class NodeStats {
  const NodeStats({required this.cpu, required this.mem, required this.disk});

  static const NodeStats empty = NodeStats(cpu: -1, mem: -1, disk: -1);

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
