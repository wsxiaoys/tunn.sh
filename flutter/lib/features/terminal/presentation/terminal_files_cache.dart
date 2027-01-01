import 'dart:async';
import 'dart:io';
import 'dart:typed_data';

import 'package:tunn_app/core/domain/tunn_ssh_exception.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';

/// A folder listing kept for [TerminalFilesCache.browseTtl].
class CachedEntries {
  const CachedEntries({required this.entries, required this.fetchedAt});

  final List<SftpEntry> entries;
  final DateTime fetchedAt;
}

/// A repo read kept for [TerminalFilesCache.gitTtl]. When [isRepo] is false the
/// folder is not a repository (or has no `git`): [message] carries the calm
/// state the Changes tab shows, and [repo], [branch] and [changes] are empty.
class CachedGitStatus {
  const CachedGitStatus({
    required this.isRepo,
    required this.repo,
    required this.branch,
    required this.changes,
    required this.message,
    required this.fetchedAt,
  });

  final bool isRepo;
  final String repo;
  final GitBranch? branch;
  final List<GitChange> changes;
  final String? message;
  final DateTime fetchedAt;
}

/// A docs scan kept for [TerminalFilesCache.docsTtl]. [partial] records that a
/// limit stopped the scan before the folder ran out of documents.
class CachedDocs {
  const CachedDocs({
    required this.docs,
    required this.partial,
    required this.fetchedAt,
  });

  final List<TerminalDoc> docs;
  final bool partial;
  final DateTime fetchedAt;
}

/// One document found by a docs scan: its absolute path, file name, and the
/// folder holding it.
class TerminalDoc {
  const TerminalDoc({
    required this.path,
    required this.name,
    required this.dir,
  });

  final String path;
  final String name;
  final String dir;
}

/// One scan's answer: the documents it found, and whether a limit cut it short.
typedef DocsScan = ({List<TerminalDoc> docs, bool partial});

/// The limits a scan keeps, as the web client does: a count, a depth and a
/// clock, so a big tree answers with its first slice, marked partial.
const int _docsLimit = 500; // documents a scan returns
const int _docsEntriesLimit = 5000; // folders and documents a walk counts
const int _docsPerFolderLimit = 1000; // documents taken from one folder
const int _docsDepth = 6;
const Duration _docsBudget = Duration(seconds: 8);

/// Not worth descending into: dependencies, build output, OS folders.
const Set<String> _docsSkip = {
  'node_modules',
  'vendor',
  'dist',
  'build',
  'out',
  'target',
  'coverage',
  '__pycache__',
  'venv',
  'Library',
  'Applications',
  'Pictures',
  'Movies',
  'Music',
};

/// macOS TCC-protected folders: reading them is attributed to the node process
/// and raises a Desktop/Documents/Downloads privacy prompt that macOS re-raises
/// after every node rebuild. Skipped only on a `darwin` node — a Linux node
/// never prompts, so its walk is left unchanged.
const Set<String> _tccFolderSkip = {'Desktop', 'Documents', 'Downloads'};

/// Session-level cache and prefetch coordinator for the in-terminal files
/// panel, owned by `TerminalSessionController`.
///
/// It holds one shared [SftpSession] and the resolved home folder for the whole
/// terminal connection, so opening the panel never pays an SFTP handshake, plus
/// TTL caches for folder listings, git status, and the docs scan. The terminal
/// calls [prefetch] as its folder moves and [reset] on disconnect / reconnect /
/// dispose. It answers a repository with git and anything else with a bounded
/// walk.
class TerminalFilesCache {
  TerminalFilesCache({
    required this._openSftp,
    required this._exec,
    this.browseTtl = const Duration(seconds: 10),
    this.gitTtl = const Duration(seconds: 10),
    this.docsTtl = const Duration(seconds: 60),
    this.nodePlatform = '',
  });

  final Future<SftpSession> Function() _openSftp;
  final Future<ExecOutput> Function(String command) _exec;

  /// How long a prefetched folder listing stays worth showing.
  final Duration browseTtl;

  /// How long a prefetched git status stays worth showing.
  final Duration gitTtl;

  /// How long a prefetched docs scan stays worth showing.
  final Duration docsTtl;

  /// The node's platform in `os/arch` form (e.g. `darwin/arm64`).
  final String nodePlatform;

  /// Whether the node performs the read on macOS, where the three TCC-protected
  /// folders prompt. The wire form is `os/arch` (`darwin/arm64`): match the OS half.
  bool get _skipTccFolders => nodePlatform.split('/').first == 'darwin';

  /// Whether the node runs Windows (`windows/amd64`, `windows/arm64`, etc.).
  bool get _isWindows => isWindowsPlatform(nodePlatform);

  int _generation = 0;

  SftpSession? _sftp;
  Future<SftpSession>? _sftpOpening;
  _SharedSftpSession? _sharedProxy;
  String? _home;
  Future<String>? _homeResolving;

  final Map<String, CachedEntries> _entries = {};
  final Map<String, CachedGitStatus> _statuses = {};
  final Map<String, CachedDocs> _docs = {};

  final Map<String, Future<CachedEntries>> _entryFetches = {};
  final Map<String, Future<CachedGitStatus>> _statusFetches = {};
  final Map<String, Future<CachedDocs>> _docFetches = {};

  // ── Shared SFTP + home ─────────────────────────────────────────────────────

  /// Whether [error] indicates that the cached SFTP subsystem channel closed
  /// (for example after the node's 30s transport-detach SFTP grace elapsed
  /// while the underlying resumable SSH session survived) and can be healed by
  /// reopening a fresh SFTP channel.
  static bool isRecoverableDeadSftpError(Object error) =>
      error is TunnSshException && error.code == 'session_closed';

  /// Evicts [stale] as the cached raw SFTP session if and only if it is still
  /// the active handle, closing it asynchronously while ignoring close errors.
  ///
  /// Preserves `_home` and valid unrelated caches when the connection
  /// generation has not changed, and never clobbers a freshly reopened handle
  /// when another concurrent caller already healed it.
  void evictDeadSftp(SftpSession stale) {
    if (!identical(_sftp, stale)) {
      return;
    }
    _sftp = null;
    unawaited(stale.close().catchError((Object _) {}));
  }

  _SharedSftpSession _sharedProxyFor(int generation) {
    final existing = _sharedProxy;
    if (existing != null && existing.generation == generation) {
      return existing;
    }
    final created = _SharedSftpSession(this, generation: generation);
    if (_generation == generation) {
      _sharedProxy = created;
    }
    return created;
  }

  /// The shared files session, opened once on first use and kept for the
  /// connection's lifetime. Concurrent callers await the same open; a failed
  /// open is not remembered, so a later caller can retry.
  ///
  /// Returns a generation-scoped self-healing [SftpSession] facade so direct
  /// consumers recover transparently if the server aborts an idle SFTP channel
  /// while the underlying SSH session resumes.
  Future<SftpSession> sharedSftp() {
    final generation = _generation;
    if (_sftp != null) {
      return Future.value(_sharedProxyFor(generation));
    }
    return _acquireRawSftp().then((_) {
      if (_generation == generation) {
        return _sharedProxyFor(generation);
      }
      return _SharedSftpSession(this, generation: generation);
    });
  }

  Future<SftpSession> _acquireRawSftp() {
    final open = _sftp;
    if (open != null) {
      return Future.value(open);
    }
    final pending = _sftpOpening;
    if (pending != null) {
      return pending;
    }
    final generation = _generation;
    late final Future<SftpSession> future;
    future = _openSharedSftp(generation).whenComplete(() {
      if (_generation == generation && identical(_sftpOpening, future)) {
        _sftpOpening = null;
      }
    });
    _sftpOpening = future;
    return future;
  }

  Future<SftpSession> _openSharedSftp(int generation) async {
    final sftp = await _openSftp();
    if (_generation == generation) {
      _sftp = sftp;
    } else {
      unawaited(sftp.close().catchError((Object _) {}));
    }
    return sftp;
  }

  /// Runs [op] against the shared SFTP session, evicting a dead channel and
  /// retrying once on a fresh channel when [op] fails with
  /// `TunnSshException(code: 'session_closed')`.
  ///
  /// Concurrent callers hitting the same dead handle deduplicate onto a single
  /// reopened channel via [_sftpOpening]. If [canRetry] returns false (for
  /// example after a streaming transfer has already committed bytes or
  /// consumed a single-subscription stream), the dead handle is still evicted
  /// cleanly before rethrowing so subsequent calls start fresh.
  Future<T> _runWithSftp<T>(
    Future<T> Function(SftpSession sftp) op, {
    int? expectedGeneration,
    bool Function()? canRetry,
  }) async {
    final generation = expectedGeneration ?? _generation;
    if (_generation != generation) {
      throw const TunnSshException(
        code: 'session_closed',
        message: 'Shared SFTP session was reset.',
      );
    }
    final sftp = await _acquireRawSftp();
    try {
      return await op(sftp);
    } catch (error) {
      if (!isRecoverableDeadSftpError(error) || _generation != generation) {
        rethrow;
      }
      evictDeadSftp(sftp);
      if (canRetry != null && !canRetry()) {
        rethrow;
      }
      final fresh = await _acquireRawSftp();
      if (_generation != generation) {
        throw const TunnSshException(
          code: 'session_closed',
          message: 'Shared SFTP session was reset.',
        );
      }
      try {
        return await op(fresh);
      } catch (retryError) {
        if (isRecoverableDeadSftpError(retryError)) {
          evictDeadSftp(fresh);
        }
        rethrow;
      }
    }
  }

  /// The node's home directory (`sftp.resolve('.')`), resolved once per
  /// session and shared by concurrent callers.
  Future<String> resolveHome() {
    final resolved = _home;
    if (resolved != null) {
      return Future.value(resolved);
    }
    final pending = _homeResolving;
    if (pending != null) {
      return pending;
    }
    final generation = _generation;
    late final Future<String> future;
    future = _resolveHome(generation).whenComplete(() {
      if (_generation == generation && identical(_homeResolving, future)) {
        _homeResolving = null;
      }
    });
    _homeResolving = future;
    return future;
  }

  /// Canonicalizes [path] to the SFTP cache key (`/C:/...` on Windows,
  /// `/...` on POSIX). Returns `''` for empty, relative, or disallowed
  /// UNC/device paths.
  static String _canonicalKey(String path) => normalizePosixPath(path);

  Future<String> _resolveHome(int generation) async {
    final path = await _runWithSftp(
      (sftp) => sftp.resolve('.'),
      expectedGeneration: generation,
    );
    final normalized = _canonicalKey(path);
    final home = normalized.isEmpty ? '/' : normalized;
    if (_generation == generation) {
      _home = home;
    }
    return home;
  }

  /// Whether [path] is a readable directory, reusing the browse cache when it
  /// already has a listing for it (so a warm panel validates for free).
  Future<bool> isDirectory(String path) async {
    final key = _canonicalKey(path);
    if (key.isEmpty) {
      return false;
    }
    if (_entries[key] != null) {
      return true;
    }
    try {
      await loadEntries(key);
      return true;
    } catch (_) {
      return false;
    }
  }

  // ── Cache-first peeks (synchronous, for the first paint) ───────────────────

  /// The already-open shared SFTP session (wrapped in a self-healing facade),
  /// or null before it has been opened or after [reset] / eviction.
  SftpSession? get peekSftp {
    if (_sftp == null) {
      return null;
    }
    return _sharedProxyFor(_generation);
  }

  /// The already-resolved remote home directory, or null before resolution.
  String? get peekHome => _home;

  /// Inspects [path] on the remote host via the shared SFTP session.
  /// Never caches negative results so freshly created files are always found.
  Future<SftpEntry?> stat(String path) async {
    final key = _canonicalKey(path);
    if (key.isEmpty) {
      return null;
    }
    return _runWithSftp((sftp) => sftp.stat(key));
  }

  /// Returns a fresh cached regular-file or directory entry for [path] from
  /// its parent directory's browse cache, or null on a miss, stale cache, root
  /// `/`, symlink, or special file. Never used to prove non-existence.
  SftpEntry? peekFreshEntry(String path) {
    final normalized = _canonicalKey(path);
    if (normalized.isEmpty || isRootPath(normalized)) {
      return null;
    }
    final parent = parentPath(normalized);
    final cached = _entries[parent];
    if (cached == null || !_fresh(cached.fetchedAt, browseTtl)) {
      return null;
    }
    final name = baseName(normalized);
    for (final entry in cached.entries) {
      if (entry.name == name) {
        if (entry.kind == SftpEntryKind.file ||
            entry.kind == SftpEntryKind.directory) {
          return entry;
        }
        return null;
      }
    }
    return null;
  }

  /// The cached folder listing for [path], or null when none was fetched.
  CachedEntries? peekEntries(String path) {
    final key = _canonicalKey(path);
    return key.isEmpty ? null : _entries[key];
  }

  /// The cached repo status for [cwd], or null when none was fetched.
  CachedGitStatus? peekGitStatus(String cwd) {
    final key = _canonicalKey(cwd);
    return key.isEmpty ? null : _statuses[key];
  }

  /// The cached docs scan for [cwd], or null when none was fetched.
  CachedDocs? peekDocs(String cwd) {
    final key = _canonicalKey(cwd);
    return key.isEmpty ? null : _docs[key];
  }

  // ── Loads (cache-first, deduplicated per key) ──────────────────────────────

  /// The folder listing for [path]: the cached one when fresh (unless [force]),
  /// else a fetch shared with any in-flight fetch for the same folder.
  Future<CachedEntries> loadEntries(String path, {bool force = false}) {
    final key = _canonicalKey(path);
    if (key.isEmpty) {
      return Future.error(
        ArgumentError.value(path, 'path', 'Invalid remote directory path'),
      );
    }
    final cached = _entries[key];
    if (!force && cached != null && _fresh(cached.fetchedAt, browseTtl)) {
      return Future.value(cached);
    }
    final existing = _entryFetches[key];
    if (existing != null) {
      return existing;
    }
    final generation = _generation;
    late final Future<CachedEntries> future;
    future = _fetchEntries(key, generation).whenComplete(() {
      if (_generation == generation && identical(_entryFetches[key], future)) {
        unawaited(_entryFetches.remove(key));
      }
    });
    _entryFetches[key] = future;
    return future;
  }

  Future<CachedEntries> _fetchEntries(String path, int generation) async {
    final raw = await _runWithSftp(
      (sftp) => sftp.list(path),
      expectedGeneration: generation,
    );
    final sorted = [...raw]..sort(_compareEntries);
    final cached = CachedEntries(entries: sorted, fetchedAt: DateTime.now());
    if (_generation == generation) {
      _entries[path] = cached;
    }
    return cached;
  }

  /// The repo status for [cwd]: the cached one when fresh (unless [force]),
  /// else a fetch shared with any in-flight fetch for the same folder.
  ///
  /// Never throws: a failed or absent `git` becomes a non-repo status so the
  /// panel shows its calm state, matching the web client.
  Future<CachedGitStatus> loadGitStatus(String cwd, {bool force = false}) {
    final key = _canonicalKey(cwd);
    if (key.isEmpty) {
      return Future.value(
        CachedGitStatus(
          isRepo: false,
          repo: '',
          branch: null,
          changes: const [],
          message: 'Not a git repository',
          fetchedAt: DateTime.now(),
        ),
      );
    }
    final cached = _statuses[key];
    if (!force && cached != null && _fresh(cached.fetchedAt, gitTtl)) {
      return Future.value(cached);
    }
    final existing = _statusFetches[key];
    if (existing != null) {
      return existing;
    }
    final generation = _generation;
    late final Future<CachedGitStatus> future;
    future = _fetchGitStatus(key, generation).whenComplete(() {
      if (_generation == generation && identical(_statusFetches[key], future)) {
        unawaited(_statusFetches.remove(key));
      }
    });
    _statusFetches[key] = future;
    return future;
  }

  Future<CachedGitStatus> _fetchGitStatus(String cwd, int generation) async {
    try {
      final result = await _exec(statusCmd(cwd, isWindows: _isWindows));
      final parsed = parseStatus(result.stdout, isWindows: _isWindows);
      if (parsed == null || parsed.repo.isEmpty || result.exitCode != 0) {
        return _cacheStatus(
          cwd,
          generation: generation,
          isRepo: false,
          message: _repoMessage(result),
        );
      }
      return _cacheStatus(
        cwd,
        generation: generation,
        isRepo: true,
        repo: parsed.repo,
        branch: parseBranch(parsed.status),
        changes: parseChanges(parsed.status),
      );
    } on Object {
      return CachedGitStatus(
        isRepo: false,
        repo: '',
        branch: null,
        changes: const [],
        message: 'Git is unavailable on this node',
        fetchedAt: DateTime.now(),
      );
    }
  }

  CachedGitStatus _cacheStatus(
    String cwd, {
    required int generation,
    required bool isRepo,
    String repo = '',
    GitBranch? branch,
    List<GitChange> changes = const [],
    String? message,
  }) {
    final cached = CachedGitStatus(
      isRepo: isRepo,
      repo: repo,
      branch: branch,
      changes: changes,
      message: message,
      fetchedAt: DateTime.now(),
    );
    if (_generation == generation) {
      _statuses[cwd] = cached;
    }
    return cached;
  }

  String _repoMessage(ExecOutput result) {
    final stderr = result.stderr.toLowerCase();
    if (stderr.contains('not found') ||
        stderr.contains('no such file') ||
        stderr.contains('is not recognized')) {
      return 'Git is unavailable on this node';
    }
    return 'Not a git repository';
  }

  /// Runs `git diff` for [relativePath] inside [repo]. When [staged] is true,
  /// diffs the index against `HEAD`, else the work tree against the index.
  Future<String> diff(
    String repo,
    String relativePath, {
    bool staged = false,
  }) async {
    final canonicalRepo = _canonicalKey(repo);
    final change = GitChange(x: ' ', y: 'M', path: relativePath);
    final result = await _exec(
      diffCmd(
        canonicalRepo.isNotEmpty ? canonicalRepo : repo,
        change,
        staged: staged,
        isWindows: _isWindows,
      ),
    );
    return result.stdout.isEmpty ? '(no changes)' : result.stdout;
  }

  /// The docs scan for [cwd]: the cached one when fresh (unless [force]), else a
  /// fetch shared with any in-flight scan for the same folder.
  Future<CachedDocs> loadDocs(String cwd, {bool force = false}) {
    final key = _canonicalKey(cwd);
    if (key.isEmpty) {
      return Future.value(
        CachedDocs(docs: const [], partial: false, fetchedAt: DateTime.now()),
      );
    }
    final cached = _docs[key];
    if (!force && cached != null && _fresh(cached.fetchedAt, docsTtl)) {
      return Future.value(cached);
    }
    final existing = _docFetches[key];
    if (existing != null) {
      return existing;
    }
    final generation = _generation;
    late final Future<CachedDocs> future;
    future = _fetchDocs(key, generation).whenComplete(() {
      if (_generation == generation && identical(_docFetches[key], future)) {
        unawaited(_docFetches.remove(key));
      }
    });
    _docFetches[key] = future;
    return future;
  }

  /// A repository answers from git: one `ls-files` names every file git does
  /// not ignore, so the panel lists the whole repository wherever its folder
  /// sits inside it. Any other folder falls back to a bounded walk. Either
  /// answer is marked partial when a limit cut it short.
  Future<CachedDocs> _fetchDocs(String cwd, int generation) async {
    final scan = await _gitDocs(cwd) ?? await _walkDocs(cwd, generation);
    final cached = CachedDocs(
      docs: scan.docs,
      partial: scan.partial,
      fetchedAt: DateTime.now(),
    );
    if (_generation == generation) {
      _docs[cwd] = cached;
    }
    return cached;
  }

  /// The repository answer, rooted at the repository's top level so a panel
  /// opened in a subfolder still lists the whole repository. Null when the
  /// folder is no repository (or the node has no git), so the walk runs.
  ///
  /// No pathspec is passed: [gitCmd] adds `--literal-pathspecs`, which makes a
  /// `'*.md'` pathspec a literal name nothing matches — the document filter
  /// belongs here, not in git.
  Future<DocsScan?> _gitDocs(String cwd) async {
    final status = await loadGitStatus(cwd);
    final root = status.repo;
    if (!status.isRepo || root.isEmpty) {
      return null;
    }
    ExecOutput result;
    try {
      result = await _exec(
        gitCmd(
          root,
          'ls-files -z -co --exclude-standard',
          isWindows: _isWindows,
        ),
      );
    } catch (_) {
      return null;
    }
    if (result.exitCode != 0) {
      return null;
    }
    final docs = <TerminalDoc>[];
    var partial = false;
    for (final rel in result.stdout.split('\u0000')) {
      if (rel.isEmpty || !_isDocName(baseName(rel))) {
        continue;
      }
      if (docs.length >= _docsLimit) {
        partial = true;
        break;
      }
      docs.add(_docAt(joinPath(root, rel)));
    }
    docs.sort(_compareDocs);
    return (docs: docs, partial: partial);
  }

  /// Breadth first under the limits above, for a folder git does not answer
  /// for. Only documents count toward the budget, so a folder of other files
  /// cannot crowd them out.
  Future<DocsScan> _walkDocs(String cwd, int generation) async {
    await _acquireRawSftp();
    final docs = <TerminalDoc>[];
    final deadline = DateTime.now().add(_docsBudget);
    var entries = 0;
    var partial = false;
    var level = <String>[cwd];
    for (var depth = 0; depth <= _docsDepth && level.isNotEmpty; depth++) {
      final next = <String>[];
      for (final dir in level) {
        if (_spent(entries, deadline)) {
          partial = true;
          break;
        }
        entries += 1;
        List<SftpEntry> listed;
        try {
          listed = await _runWithSftp(
            (sftp) => sftp.list(dir),
            expectedGeneration: generation,
          );
        } catch (error) {
          if (isRecoverableDeadSftpError(error) ||
              _sftp == null ||
              _generation != generation) {
            rethrow;
          }
          continue;
        }
        var taken = 0;
        for (final entry in listed) {
          if (_spent(entries, deadline)) {
            partial = true;
            break;
          }
          if (entry.name.startsWith('.')) {
            continue;
          }
          if (entry.isDirectory) {
            if (!_docsSkip.contains(entry.name) &&
                !(_skipTccFolders && _tccFolderSkip.contains(entry.name))) {
              next.add(entry.path);
            }
            continue;
          }
          if (!_isDocName(entry.name)) {
            continue;
          }
          if (taken >= _docsPerFolderLimit || docs.length >= _docsLimit) {
            partial = true;
            continue;
          }
          entries += 1;
          taken += 1;
          docs.add(_docAt(entry.path));
        }
      }
      level = next;
    }
    if (level.isNotEmpty) {
      partial = true;
    }
    docs.sort(_compareDocs);
    return (docs: docs, partial: partial);
  }

  static bool _spent(int entries, DateTime deadline) =>
      entries >= _docsEntriesLimit || DateTime.now().isAfter(deadline);

  static TerminalDoc _docAt(String path) =>
      TerminalDoc(path: path, name: baseName(path), dir: dirName(path));

  static int _compareDocs(TerminalDoc a, TerminalDoc b) =>
      a.path.toLowerCase().compareTo(b.path.toLowerCase());

  // ── Prefetch ───────────────────────────────────────────────────────────────

  /// Warms the repo status and the folder listing + docs for [cwd] in parallel,
  /// skipping anything already fresh and swallowing every error so a background
  /// prefetch never surfaces to the terminal.
  Future<void> prefetch(String cwd) async {
    final key = _canonicalKey(cwd);
    if (key.isEmpty) {
      return;
    }
    try {
      await Future.wait([warmGitStatus(key), warmBrowseAndDocs(key)]);
    } catch (_) {
      // Background prefetch never surfaces errors.
    }
  }

  /// Warms the repo status for [cwd] (a no-op while it is fresh).
  Future<void> warmGitStatus(String cwd) async {
    final key = _canonicalKey(cwd);
    if (key.isEmpty) {
      return;
    }
    await loadGitStatus(key);
  }

  /// Warms the shared SFTP, home, folder listing and docs scan for [cwd].
  Future<void> warmBrowseAndDocs(String cwd) async {
    final key = _canonicalKey(cwd);
    if (key.isEmpty) {
      return;
    }
    await resolveHome();
    try {
      await loadEntries(key);
    } catch (_) {
      // The panel will show the browse error when it opens.
    }
    try {
      await loadDocs(key);
    } catch (_) {
      // The panel will show an empty Docs tab when it opens.
    }
  }

  // ── Lifecycle ──────────────────────────────────────────────────────────────

  /// Closes the shared session and drops every cached answer. Called on
  /// disconnect / reconnect / dispose.
  Future<void> reset() async {
    _generation += 1;
    final sftp = _sftp;
    _sftp = null;
    _sftpOpening = null;
    _sharedProxy = null;
    _home = null;
    _homeResolving = null;
    _entries.clear();
    _statuses.clear();
    _docs.clear();
    _entryFetches.clear();
    _statusFetches.clear();
    _docFetches.clear();
    if (sftp != null) {
      try {
        await sftp.close();
      } catch (_) {
        // The transport is already being discarded.
      }
    }
  }

  bool _fresh(DateTime at, Duration ttl) => DateTime.now().difference(at) < ttl;

  static int _compareEntries(SftpEntry a, SftpEntry b) {
    if (a.isDirectory != b.isDirectory) {
      return a.isDirectory ? -1 : 1;
    }
    return a.name.toLowerCase().compareTo(b.name.toLowerCase());
  }

  /// Whether [name] is a document: Markdown, as the web client counts them.
  static bool _isDocName(String name) {
    final dot = name.lastIndexOf('.');
    if (dot <= 0) {
      return false;
    }
    return const {
      'md',
      'markdown',
    }.contains(name.substring(dot + 1).toLowerCase());
  }
}

/// Generation-scoped self-healing [SftpSession] facade backed by
/// [TerminalFilesCache].
///
/// Routes all direct consumer operations (`TerminalFileViewer`,
/// `TerminalFilesPanelController`, `TerminalFolderBrowserView`, etc.) through
/// [TerminalFilesCache._runWithSftp] so a server-aborted SFTP channel heals on
/// the first call without tearing down the underlying SSH session.
class _SharedSftpSession implements LocalFileUploadSftpSession {
  const _SharedSftpSession(this._cache, {required this.generation});

  final TerminalFilesCache _cache;
  final int generation;

  @override
  Future<List<SftpEntry>> list(String path) => _cache._runWithSftp(
    (sftp) => sftp.list(path),
    expectedGeneration: generation,
  );

  @override
  Future<SftpEntry?> stat(String path) => _cache._runWithSftp(
    (sftp) => sftp.stat(path),
    expectedGeneration: generation,
  );

  @override
  Future<String> resolve(String path) => _cache._runWithSftp(
    (sftp) => sftp.resolve(path),
    expectedGeneration: generation,
  );

  @override
  Future<Uint8List> read(
    String path, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
  }) => _cache._runWithSftp(
    (sftp) => sftp.read(path, maxBytes: maxBytes, onProgress: onProgress),
    expectedGeneration: generation,
  );

  @override
  Future<int> readToFile(
    String path,
    String localPath, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
    Future<void>? cancel,
  }) {
    var cancelled = false;
    if (cancel != null) {
      unawaited(
        cancel
            .whenComplete(() => cancelled = true)
            .catchError((Object _, StackTrace _) {}),
      );
    }
    var bytesCommitted = false;
    void trackedProgress(int bytesRead, int? total) {
      if (bytesRead > 0) {
        bytesCommitted = true;
      }
      onProgress?.call(bytesRead, total);
    }

    return _cache._runWithSftp(
      (sftp) => sftp.readToFile(
        path,
        localPath,
        maxBytes: maxBytes,
        onProgress: trackedProgress,
        cancel: cancel,
      ),
      expectedGeneration: generation,
      canRetry: () => !bytesCommitted && !cancelled,
    );
  }

  @override
  Future<void> writeFile(
    String path,
    String localPath,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) {
    var bytesCommitted = false;
    void trackedProgress(int bytesSent) {
      if (bytesSent > 0) {
        bytesCommitted = true;
      }
      onProgress?.call(bytesSent);
    }

    return _cache._runWithSftp(
      (sftp) {
        if (sftp is LocalFileUploadSftpSession) {
          return sftp.writeFile(
            path,
            localPath,
            length,
            onProgress: trackedProgress,
          );
        }
        return sftp.write(
          path,
          File(localPath).openRead().map(Uint8List.fromList),
          length,
          onProgress: trackedProgress,
        );
      },
      expectedGeneration: generation,
      canRetry: () => !bytesCommitted,
    );
  }

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) {
    var listened = false;
    var bytesCommitted = false;
    void trackedProgress(int bytesSent) {
      if (bytesSent > 0) {
        bytesCommitted = true;
      }
      onProgress?.call(bytesSent);
    }

    Stream<Uint8List> observeStream() {
      late final StreamController<Uint8List> controller;
      StreamSubscription<Uint8List>? sub;
      controller = StreamController<Uint8List>(
        onListen: () {
          listened = true;
          sub = data.listen(
            controller.add,
            onError: controller.addError,
            onDone: controller.close,
          );
        },
        onPause: () => sub?.pause(),
        onResume: () => sub?.resume(),
        onCancel: () => sub?.cancel(),
      );
      return controller.stream;
    }

    var attempt = 0;
    return _cache._runWithSftp(
      (sftp) {
        final stream = attempt == 0 ? observeStream() : data;
        attempt += 1;
        return sftp.write(path, stream, length, onProgress: trackedProgress);
      },
      expectedGeneration: generation,
      canRetry: () => !listened && !bytesCommitted,
    );
  }

  @override
  Future<void> makeDirectory(String path) => _cache._runWithSftp(
    (sftp) => sftp.makeDirectory(path),
    expectedGeneration: generation,
  );

  @override
  Future<void> rename(String from, String to) => _cache._runWithSftp(
    (sftp) => sftp.rename(from, to),
    expectedGeneration: generation,
  );

  @override
  Future<void> delete(SftpEntry entry) => _cache._runWithSftp(
    (sftp) => sftp.delete(entry),
    expectedGeneration: generation,
  );

  @override
  Future<void> close() async {
    // Lifecycle of the shared SFTP session is owned by [TerminalFilesCache]
    // and torn down via [TerminalFilesCache.reset].
  }
}
