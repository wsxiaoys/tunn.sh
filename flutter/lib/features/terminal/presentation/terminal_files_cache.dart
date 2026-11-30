// ignore_for_file: prefer_initializing_formals

import 'dart:async';

import 'package:conduit/features/sftp/domain/sftp_entry.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/git_changes.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/presentation/terminal_files_paths.dart';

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

/// A docs scan kept for [TerminalFilesCache.docsTtl].
class CachedDocs {
  const CachedDocs({required this.docs, required this.fetchedAt});

  final List<TerminalDoc> docs;
  final DateTime fetchedAt;
}

/// One document found by a docs scan: its absolute path, file name, and the
/// folder holding it.
class TerminalDoc {
  const TerminalDoc({required this.path, required this.name, required this.dir});

  final String path;
  final String name;
  final String dir;
}

/// How many documents a scan returns, matching the panel's old inline scan.
const int _docsLimit = 500;

/// Session-level cache and prefetch coordinator for the in-terminal files
/// panel, owned by `TerminalSessionController`.
///
/// It holds one shared [SftpSession] and the resolved home folder for the whole
/// terminal connection, so opening the panel never pays an SFTP handshake, plus
/// TTL caches for folder listings, git status, and the docs scan. The terminal
/// calls [prefetch] as its folder moves and [reset] on disconnect / reconnect /
/// dispose. Ported from the web client's `prefetchRepo`
/// (`web/app/src/views/Files.tsx`).
class TerminalFilesCache {
  TerminalFilesCache({
    required Future<SftpSession> Function() openSftp,
    required Future<ExecOutput> Function(String command) exec,
    this.browseTtl = const Duration(seconds: 10),
    this.gitTtl = const Duration(seconds: 10),
    this.docsTtl = const Duration(seconds: 60),
  }) : _openSftp = openSftp,
       _exec = exec;

  final Future<SftpSession> Function() _openSftp;
  final Future<ExecOutput> Function(String command) _exec;

  /// How long a prefetched folder listing stays worth showing.
  final Duration browseTtl;

  /// How long a prefetched git status stays worth showing.
  final Duration gitTtl;

  /// How long a prefetched docs scan stays worth showing.
  final Duration docsTtl;

  SftpSession? _sftp;
  Future<SftpSession>? _sftpOpening;
  String? _home;
  Future<String>? _homeResolving;

  final Map<String, CachedEntries> _entries = {};
  final Map<String, CachedGitStatus> _statuses = {};
  final Map<String, CachedDocs> _docs = {};

  final Map<String, Future<CachedEntries>> _entryFetches = {};
  final Map<String, Future<CachedGitStatus>> _statusFetches = {};
  final Map<String, Future<CachedDocs>> _docFetches = {};

  // ── Shared SFTP + home ─────────────────────────────────────────────────────

  /// The shared files session, opened once on first use and kept for the
  /// connection's lifetime. Concurrent callers await the same open; a failed
  /// open is not remembered, so a later caller can retry.
  Future<SftpSession> sharedSftp() {
    final open = _sftp;
    if (open != null) {
      return Future.value(open);
    }
    final pending = _sftpOpening;
    if (pending != null) {
      return pending;
    }
    final future = _openSharedSftp();
    _sftpOpening = future;
    return future;
  }

  Future<SftpSession> _openSharedSftp() async {
    try {
      final sftp = await _openSftp();
      _sftp = sftp;
      return sftp;
    } finally {
      _sftpOpening = null;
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
    final future = _resolveHome();
    _homeResolving = future;
    return future;
  }

  Future<String> _resolveHome() async {
    try {
      final sftp = await sharedSftp();
      final path = await sftp.resolve('.');
      final home = path.isEmpty ? '/' : path;
      _home = home;
      return home;
    } finally {
      _homeResolving = null;
    }
  }

  /// Whether [path] is a readable directory, reusing the browse cache when it
  /// already has a listing for it (so a warm panel validates for free).
  Future<bool> isDirectory(String path) async {
    if (_entries[path] != null) {
      return true;
    }
    try {
      await loadEntries(path);
      return true;
    } catch (_) {
      return false;
    }
  }

  // ── Cache-first peeks (synchronous, for the first paint) ───────────────────

  /// The cached folder listing for [path], or null when none was fetched.
  CachedEntries? peekEntries(String path) => _entries[path];

  /// The cached repo status for [cwd], or null when none was fetched.
  CachedGitStatus? peekGitStatus(String cwd) => _statuses[cwd];

  /// The cached docs scan for [cwd], or null when none was fetched.
  CachedDocs? peekDocs(String cwd) => _docs[cwd];

  // ── Loads (cache-first, deduplicated per key) ──────────────────────────────

  /// The folder listing for [path]: the cached one when fresh (unless [force]),
  /// else a fetch shared with any in-flight fetch for the same folder.
  Future<CachedEntries> loadEntries(String path, {bool force = false}) {
    final cached = _entries[path];
    if (!force && cached != null && _fresh(cached.fetchedAt, browseTtl)) {
      return Future.value(cached);
    }
    final existing = _entryFetches[path];
    if (existing != null) {
      return existing;
    }
    final future = _fetchEntries(path);
    _entryFetches[path] = future;
    return future;
  }

  Future<CachedEntries> _fetchEntries(String path) async {
    try {
      final sftp = await sharedSftp();
      final raw = await sftp.list(path);
      final sorted = [...raw]..sort(_compareEntries);
      final cached = CachedEntries(entries: sorted, fetchedAt: DateTime.now());
      _entries[path] = cached;
      return cached;
    } finally {
      unawaited(_entryFetches.remove(path));
    }
  }

  /// The repo status for [cwd]: the cached one when fresh (unless [force]),
  /// else a fetch shared with any in-flight fetch for the same folder.
  ///
  /// Never throws: a failed or absent `git` becomes a non-repo status so the
  /// panel shows its calm state, matching the web client.
  Future<CachedGitStatus> loadGitStatus(String cwd, {bool force = false}) {
    final cached = _statuses[cwd];
    if (!force && cached != null && _fresh(cached.fetchedAt, gitTtl)) {
      return Future.value(cached);
    }
    final existing = _statusFetches[cwd];
    if (existing != null) {
      return existing;
    }
    final future = _fetchGitStatus(cwd);
    _statusFetches[cwd] = future;
    return future;
  }

  Future<CachedGitStatus> _fetchGitStatus(String cwd) async {
    try {
      final result = await _exec(statusCmd(cwd));
      final parsed = parseStatus(result.stdout);
      if (parsed == null || parsed.repo.isEmpty || result.exitCode != 0) {
        return _cacheStatus(cwd, isRepo: false, message: _repoMessage(result));
      }
      return _cacheStatus(
        cwd,
        isRepo: true,
        repo: parsed.repo,
        branch: parseBranch(parsed.status),
        changes: parseChanges(parsed.status),
      );
    } on Object {
      return _cacheStatus(
        cwd,
        isRepo: false,
        message: 'Git is unavailable on this node',
      );
    } finally {
      unawaited(_statusFetches.remove(cwd));
    }
  }

  CachedGitStatus _cacheStatus(
    String cwd, {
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
    _statuses[cwd] = cached;
    return cached;
  }

  String _repoMessage(ExecOutput result) {
    final stderr = result.stderr.toLowerCase();
    if (stderr.contains('not found') || stderr.contains('no such file')) {
      return 'Git is unavailable on this node';
    }
    return 'Not a git repository';
  }

  /// The docs scan for [cwd]: the cached one when fresh (unless [force]), else a
  /// fetch shared with any in-flight scan for the same folder.
  Future<CachedDocs> loadDocs(String cwd, {bool force = false}) {
    final cached = _docs[cwd];
    if (!force && cached != null && _fresh(cached.fetchedAt, docsTtl)) {
      return Future.value(cached);
    }
    final existing = _docFetches[cwd];
    if (existing != null) {
      return existing;
    }
    final future = _fetchDocs(cwd);
    _docFetches[cwd] = future;
    return future;
  }

  Future<CachedDocs> _fetchDocs(String cwd) async {
    try {
      final sftp = await sharedSftp();
      final docs = <TerminalDoc>[];
      final seen = <String>{};
      await _collectDocs(sftp, cwd, docs, seen);
      await _collectDocs(sftp, joinPath(cwd, 'docs'), docs, seen);
      if (docs.length < _docsLimit) {
        try {
          final result = await _exec(
            gitCmd(
              cwd,
              'ls-files -z --cached --others --exclude-standard -- '
              "'*.md' '*.mdx' '*.txt' '*.rst' '*.adoc'",
            ),
          );
          if (result.exitCode == 0) {
            for (final rel in result.stdout.split('\u0000')) {
              if (rel.isEmpty) {
                continue;
              }
              final path = joinPath(cwd, rel);
              if (seen.add(path)) {
                docs.add(
                  TerminalDoc(
                    path: path,
                    name: baseName(path),
                    dir: dirName(path),
                  ),
                );
              }
              if (docs.length >= _docsLimit) {
                break;
              }
            }
          }
        } catch (_) {
          // No git on the node: the SFTP scan above already answered.
        }
      }
      docs.sort((a, b) => a.path.toLowerCase().compareTo(b.path.toLowerCase()));
      final cached = CachedDocs(docs: docs, fetchedAt: DateTime.now());
      _docs[cwd] = cached;
      return cached;
    } finally {
      unawaited(_docFetches.remove(cwd));
    }
  }

  Future<void> _collectDocs(
    SftpSession sftp,
    String dir,
    List<TerminalDoc> docs,
    Set<String> seen,
  ) async {
    if (docs.length >= _docsLimit) {
      return;
    }
    List<SftpEntry> entries;
    try {
      entries = await sftp.list(dir);
    } catch (_) {
      return;
    }
    for (final entry in entries) {
      if (entry.isDirectory || !_isDocName(entry.name)) {
        continue;
      }
      if (seen.add(entry.path)) {
        docs.add(
          TerminalDoc(path: entry.path, name: entry.name, dir: dirName(entry.path)),
        );
      }
      if (docs.length >= _docsLimit) {
        return;
      }
    }
  }

  // ── Prefetch ───────────────────────────────────────────────────────────────

  /// Warms the repo status and the folder listing + docs for [cwd] in parallel,
  /// skipping anything already fresh and swallowing every error so a background
  /// prefetch never surfaces to the terminal.
  Future<void> prefetch(String cwd) async {
    try {
      await Future.wait([warmGitStatus(cwd), warmBrowseAndDocs(cwd)]);
    } catch (_) {
      // Background prefetch never surfaces errors.
    }
  }

  /// Warms the repo status for [cwd] (a no-op while it is fresh).
  Future<void> warmGitStatus(String cwd) async {
    await loadGitStatus(cwd);
  }

  /// Warms the shared SFTP, home, folder listing and docs scan for [cwd].
  Future<void> warmBrowseAndDocs(String cwd) async {
    await resolveHome();
    try {
      await loadEntries(cwd);
    } catch (_) {
      // The panel will show the browse error when it opens.
    }
    try {
      await loadDocs(cwd);
    } catch (_) {
      // The panel will show an empty Docs tab when it opens.
    }
  }

  // ── Lifecycle ──────────────────────────────────────────────────────────────

  /// Closes the shared session and drops every cached answer. Called on
  /// disconnect / reconnect / dispose.
  Future<void> reset() async {
    final sftp = _sftp;
    _sftp = null;
    _sftpOpening = null;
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

  bool _fresh(DateTime at, Duration ttl) =>
      DateTime.now().difference(at) < ttl;

  static int _compareEntries(SftpEntry a, SftpEntry b) {
    if (a.isDirectory != b.isDirectory) {
      return a.isDirectory ? -1 : 1;
    }
    return a.name.toLowerCase().compareTo(b.name.toLowerCase());
  }

  static bool _isDocName(String name) {
    final dot = name.lastIndexOf('.');
    if (dot <= 0) {
      return false;
    }
    return const {'md', 'mdx', 'txt', 'rst', 'adoc'}.contains(
      name.substring(dot + 1).toLowerCase(),
    );
  }
}
