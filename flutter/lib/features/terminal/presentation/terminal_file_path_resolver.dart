import 'package:conduit/core/paths/posix_paths.dart';
import 'package:conduit/features/sftp/domain/sftp_entry.dart';
import 'package:conduit/features/terminal/domain/terminal_url_extractor.dart';
import 'package:conduit/features/terminal/presentation/terminal_files_cache.dart';

/// A tapped terminal file or directory path that has been resolved and verified
/// to exist on the remote host via SFTP `stat`.
class ResolvedTerminalFile {
  const ResolvedTerminalFile({
    required this.entry,
    required this.displayPath,
    this.line,
    this.column,
  });

  final SftpEntry entry;
  final String displayPath;
  final int? line;
  final int? column;
}

/// Resolves [target] against the remote session's [cwd], cached git repo root,
/// or home directory, and confirms existence via [TerminalFilesCache.stat].
///
/// Returns `null` when none of the candidate paths exist on the remote host.
Future<ResolvedTerminalFile?> resolveTerminalFilePath({
  required TerminalFilePathTarget target,
  required TerminalFilesCache filesCache,
  String? cwd,
}) async {
  final rawPath = target.rawPath.trim();
  if (rawPath.isEmpty) {
    return null;
  }

  final candidates = <String>[];
  void addCandidate(String path) {
    final normalized = normalizePosixPath(path);
    if (normalized.isNotEmpty && !candidates.contains(normalized)) {
      candidates.add(normalized);
    }
  }

  if (rawPath == '~' || rawPath.startsWith('~/')) {
    final home = await filesCache.resolveHome();
    addCandidate(expandTildePath(rawPath, home));
  } else if (rawPath.startsWith('/')) {
    addCandidate(rawPath);
  } else if (cwd != null && cwd.startsWith('/')) {
    addCandidate(joinPath(cwd, rawPath));
    final repo = filesCache.peekGitStatus(cwd)?.repo;
    if (repo != null && repo.isNotEmpty && repo != cwd && repo.startsWith('/')) {
      addCandidate(joinPath(repo, rawPath));
    }
  } else {
    final home = await filesCache.resolveHome();
    addCandidate(joinPath(home, rawPath));
  }

  for (final candidate in candidates) {
    final entry = await filesCache.stat(candidate);
    if (entry != null) {
      final home = filesCache.peekHome;
      final displayPath = home != null && home.isNotEmpty
          ? tildePath(entry.path, home)
          : entry.path;
      return ResolvedTerminalFile(
        entry: entry,
        displayPath: displayPath,
        line: target.line,
        column: target.column,
      );
    }
  }
  return null;
}
