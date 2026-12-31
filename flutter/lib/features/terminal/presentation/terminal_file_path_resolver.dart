import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';

/// A tapped terminal file or directory path that has been resolved and verified
/// to exist on the remote host via SFTP `stat` or a fresh browse cache hit.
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

bool _isSupportedFileEntry(SftpEntry entry) =>
    entry.kind == SftpEntryKind.file || entry.kind == SftpEntryKind.directory;

String? _normalizeBaseDir(String? dir) {
  if (dir == null) {
    return null;
  }
  final trimmed = dir.trim();
  if (trimmed.isEmpty || isDisallowedWindowsUncOrDevicePath(trimmed)) {
    return null;
  }
  if (isWindowsDrivePath(trimmed)) {
    final sftp = toSftpWindowsPath(trimmed);
    final normalized = normalizePosixPath(sftp);
    return normalized.isEmpty ? null : normalized;
  }
  if (trimmed.startsWith('/')) {
    final normalized = normalizePosixPath(trimmed);
    return normalized.isEmpty ? null : normalized;
  }
  return null;
}

List<String> _buildCandidatePaths({
  required String rawPath,
  required TerminalFilesCache filesCache,
  required String? cwd,
  required String? home,
}) {
  if (isDisallowedWindowsUncOrDevicePath(rawPath)) {
    return const <String>[];
  }
  final candidates = <String>[];
  void addCandidate(String path) {
    final normalized = normalizePosixPath(path);
    if (normalized.isNotEmpty && !candidates.contains(normalized)) {
      candidates.add(normalized);
    }
  }

  final normalizedCwd = _normalizeBaseDir(cwd);
  final normalizedHome = _normalizeBaseDir(home);
  final isWindowsContext =
      isWindowsPlatform(filesCache.nodePlatform) ||
      (normalizedCwd != null && isWindowsDrivePath(normalizedCwd)) ||
      (normalizedHome != null && isWindowsDrivePath(normalizedHome));

  if (isWindowsDrivePath(rawPath)) {
    addCandidate(toSftpWindowsPath(rawPath));
  } else if (rawPath == '~' ||
      rawPath.startsWith('~/') ||
      rawPath.startsWith(r'~\')) {
    if (normalizedHome != null) {
      final slashTilde = rawPath.startsWith(r'~\') || isWindowsContext
          ? rawPath.replaceAll('\\', '/')
          : rawPath;
      addCandidate(expandTildePath(slashTilde, normalizedHome));
    }
  } else if (rawPath.startsWith('/')) {
    addCandidate(rawPath);
  } else {
    final rel = isWindowsContext ? rawPath.replaceAll('\\', '/') : rawPath;
    if (normalizedCwd != null) {
      addCandidate(joinPath(normalizedCwd, rel));
      final rawRepo =
          filesCache.peekGitStatus(normalizedCwd)?.repo ??
          (cwd != null && cwd != normalizedCwd
              ? filesCache.peekGitStatus(cwd)?.repo
              : null);
      final normalizedRepo = _normalizeBaseDir(rawRepo);
      if (normalizedRepo != null && normalizedRepo != normalizedCwd) {
        addCandidate(joinPath(normalizedRepo, rel));
      }
    } else if (normalizedHome != null) {
      addCandidate(joinPath(normalizedHome, rel));
    }
  }
  return candidates;
}

ResolvedTerminalFile _toResolvedFile(
  SftpEntry entry,
  TerminalFilePathTarget target,
  String? home,
) {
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

/// Synchronously checks the fresh positive browse cache for [target]'s
/// highest-priority candidate (`cwd` before cached git repo root).
///
/// Only short-circuits when the #1 priority candidate itself is positively
/// cached — a cache miss on `cwd` never proves non-existence, so a cached
/// lower-priority `repo` hit must not shadow an uncached `cwd` file.
/// Returns `null` on any cache miss, stale entry, root `/`, symlink, or
/// special file — never proves non-existence.
ResolvedTerminalFile? peekResolvedTerminalFilePath({
  required TerminalFilePathTarget target,
  required TerminalFilesCache filesCache,
  String? cwd,
}) {
  final rawPath = target.rawPath.trim();
  if (rawPath.isEmpty) {
    return null;
  }
  final home = filesCache.peekHome;
  final candidates = _buildCandidatePaths(
    rawPath: rawPath,
    filesCache: filesCache,
    cwd: cwd,
    home: home,
  );
  if (candidates.isEmpty) {
    return null;
  }
  final entry = filesCache.peekFreshEntry(candidates.first);
  if (entry != null && _isSupportedFileEntry(entry)) {
    return _toResolvedFile(entry, target, home);
  }
  return null;
}

/// Resolves [target] against the remote session's [cwd], cached git repo root,
/// or home directory, and confirms existence via [TerminalFilesCache.stat].
///
/// Short-circuits in 0 RTT only when the highest-priority candidate hits the
/// fresh positive browse cache; otherwise probes uncached candidates in
/// parallel (reusing any lower-priority fresh cached hit without a redundant
/// `stat`) and returns the highest-priority regular file or directory. Rejects
/// special files (`SftpEntryKind.other`) and unresolved symlinks. Returns
/// `null` when none of the candidate paths exist on the remote host.
Future<ResolvedTerminalFile?> resolveTerminalFilePath({
  required TerminalFilePathTarget target,
  required TerminalFilesCache filesCache,
  String? cwd,
}) async {
  final rawPath = target.rawPath.trim();
  if (rawPath.isEmpty) {
    return null;
  }

  if (isDisallowedWindowsUncOrDevicePath(rawPath)) {
    return null;
  }

  final isAbsolute = rawPath.startsWith('/') || isWindowsDrivePath(rawPath);
  final normalizedCwd = _normalizeBaseDir(cwd);
  final needsHome =
      rawPath == '~' ||
      rawPath.startsWith('~/') ||
      rawPath.startsWith(r'~\') ||
      (!isAbsolute && normalizedCwd == null);
  final home = needsHome ? await filesCache.resolveHome() : filesCache.peekHome;
  final candidates = _buildCandidatePaths(
    rawPath: rawPath,
    filesCache: filesCache,
    cwd: cwd,
    home: home,
  );
  if (candidates.isEmpty) {
    return null;
  }

  // 0-RTT positive cache fast-path is only sound when the #1 priority
  // candidate itself hits the fresh cache.
  final firstCached = filesCache.peekFreshEntry(candidates.first);
  if (firstCached != null && _isSupportedFileEntry(firstCached)) {
    return _toResolvedFile(firstCached, target, filesCache.peekHome ?? home);
  }

  // Probe candidates in parallel up to (and including) the first lower-priority
  // cached hit, preserving priority (`cwd` over cached git repo root) while
  // avoiding a redundant `stat` on an already-cached fallback.
  final probes =
      <Future<({SftpEntry? entry, Object? error, StackTrace? stack})>>[];
  for (final candidate in candidates) {
    final cached = filesCache.peekFreshEntry(candidate);
    if (cached != null && _isSupportedFileEntry(cached)) {
      probes.add(Future.value((entry: cached, error: null, stack: null)));
      break;
    }
    probes.add(
      filesCache
          .stat(candidate)
          .then<({SftpEntry? entry, Object? error, StackTrace? stack})>(
            (entry) => (entry: entry, error: null, stack: null),
            onError: (Object error, StackTrace stack) =>
                (entry: null, error: error, stack: stack),
          ),
    );
  }
  final results = await Future.wait(probes);

  Object? firstError;
  StackTrace? firstStack;
  var errorCount = 0;
  for (final result in results) {
    if (result.error != null) {
      errorCount += 1;
      firstError ??= result.error;
      firstStack ??= result.stack;
      continue;
    }
    final entry = result.entry;
    if (entry != null && _isSupportedFileEntry(entry)) {
      return _toResolvedFile(entry, target, filesCache.peekHome ?? home);
    }
  }
  if (errorCount == results.length && firstError != null) {
    Error.throwWithStackTrace(firstError, firstStack!);
  }
  return null;
}
