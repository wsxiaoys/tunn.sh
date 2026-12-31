import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_docs_view.dart';

/// State controller for `TerminalFilesPanel`: manages Browse / Changes / Docs
/// loading through [TerminalSessionController.filesCache] and reconnect
/// healing.
class TerminalFilesPanelController extends ChangeNotifier {
  TerminalFilesPanelController({
    required this.session,
    required TerminalFilesTab initialTab,
    String? initialDirectory,
  }) : _tab = initialTab {
    _sftp = _cache.peekSftp;
    _home = _cache.peekHome;
    if (initialDirectory != null) {
      _cwd = _normalizePanelPath(initialDirectory);
      _ready = true;
      _seedFromCache();
    } else {
      final reported = session.cwd;
      if (reported != null && reported.isNotEmpty) {
        _cwd = _normalizePanelPath(reported);
        _ready = true;
        _seedFromCache();
      }
    }
    _wasConnected = session.isConnected;
    _wasLinkReconnecting = session.linkReconnecting;
    session.addListener(_onSessionChanged);
    unawaited(_init());
  }

  final TerminalSessionController session;

  SftpSession? _sftp;
  String? _home;
  String? _cwd;
  String? _fatalError;
  bool _ready = false;
  bool _disposed = false;
  // Guards against overlapping `_init()` runs: a reconnect notification or a
  // rapid Refresh must not stack two inits.
  bool _initializing = false;
  bool _pendingReinit = false;
  bool _pendingForceReload = false;
  // The connection state last seen from the session, so a false → true edge
  // (the session came back) re-runs `_init()`.
  bool _wasConnected = false;
  bool _wasLinkReconnecting = false;
  bool _manualRefreshing = false;

  TerminalFilesTab _tab;
  bool _showHidden = false;

  List<SftpEntry>? _entries;
  bool _browseBusy = false;
  String? _browseError;

  CachedGitStatus? _git;
  bool _changesBusy = false;

  List<TerminalDoc> _docs = const [];
  bool _docsBusy = false;
  bool _docsPartial = false;

  TerminalFilesCache get _cache => session.filesCache;

  SftpSession? get sftp => _sftp;
  String? get home => _home;
  String? get cwd => _cwd;
  String? get fatalError => _fatalError;
  bool get ready => _ready;
  bool get manualRefreshing => _manualRefreshing;
  TerminalFilesTab get tab => _tab;
  bool get showHidden => _showHidden;
  List<SftpEntry>? get entries => _entries;
  bool get browseBusy => _browseBusy;
  String? get browseError => _browseError;
  CachedGitStatus? get git => _git;
  bool get changesBusy => _changesBusy;
  List<TerminalDoc> get docs => _docs;
  bool get docsBusy => _docsBusy;
  bool get docsPartial => _docsPartial;

  bool get showsBodySpinner {
    if (_fatalError != null) {
      return false;
    }
    if (!_ready || _cwd == null) {
      return true;
    }
    return switch (_tab) {
      TerminalFilesTab.browse => _browseBusy && _entries == null,
      TerminalFilesTab.changes => _changesBusy && _git == null,
      TerminalFilesTab.docs => _docsBusy && _docs.isEmpty,
    };
  }

  /// Active git repository root when the Changes tab is inside a repo.
  String? get repo {
    final repo = _git?.repo;
    return (repo != null && repo.isNotEmpty) ? repo : null;
  }

  void _emit() {
    if (!_disposed) {
      notifyListeners();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    session.removeListener(_onSessionChanged);
    // The shared SFTP session is owned by the session cache and stays open for
    // the next panel; the controller never closes it.
    super.dispose();
  }

  /// Re-runs `_init()` when the session comes back, so a panel opened during a
  /// reconnect (or a relay flap) heals itself instead of staying fatal until
  /// the user closes and reopens the sheet.
  void _onSessionChanged() {
    final connected = session.isConnected;
    final reconnected = connected && !_wasConnected;
    final linkReconnecting = session.linkReconnecting;
    final linkChanged = linkReconnecting != _wasLinkReconnecting;
    final linkRecovered =
        connected && _wasLinkReconnecting && !linkReconnecting;
    _wasConnected = connected;
    _wasLinkReconnecting = linkReconnecting;
    if (linkChanged) {
      _emit();
    }
    if (!reconnected && !linkRecovered) {
      return;
    }
    if (_fatalError != null || _browseError != null) {
      _fatalError = null;
      _browseError = null;
      _emit();
    }
    unawaited(_init(force: true));
  }

  /// Paints the active tab from a warm cache before the async init resolves, so
  /// opening the panel never flashes a spinner when a prefetch already ran.
  void _seedFromCache() {
    final cwd = _cwd;
    if (cwd == null) {
      return;
    }
    switch (_tab) {
      case TerminalFilesTab.browse:
        final cached = _cache.peekEntries(cwd);
        if (cached != null) {
          _entries = cached.entries;
        } else {
          _browseBusy = true;
        }
      case TerminalFilesTab.changes:
        final cached = _cache.peekGitStatus(cwd);
        if (cached != null) {
          _git = cached;
        } else {
          _changesBusy = true;
        }
      case TerminalFilesTab.docs:
        final cached = _cache.peekDocs(cwd);
        if (cached != null) {
          _docs = cached.docs;
          _docsPartial = cached.partial;
        } else {
          _docsBusy = true;
        }
    }
  }

  Future<void> _init({bool force = false}) async {
    if (_initializing) {
      _pendingReinit = true;
      if (force) {
        _pendingForceReload = true;
      }
      return;
    }
    _initializing = true;
    try {
      final home = await _cache.resolveHome();
      final sftp = await _cache.sharedSftp();
      if (_disposed) {
        return;
      }
      _sftp = sftp;
      var cwd = _cwd;
      if (cwd == null || cwd.isEmpty) {
        final reported = session.cwd;
        cwd = (reported != null && reported.isNotEmpty)
            ? _normalizePanelPath(reported)
            : home;
      } else {
        cwd = _normalizePanelPath(cwd);
      }
      // The reported folder may be gone; fall back to home. A cached listing
      // already proves it is a directory, so this costs nothing when warm.
      if (cwd != home &&
          _cache.peekEntries(cwd) == null &&
          !await _cache.isDirectory(cwd)) {
        cwd = home;
      }
      if (_disposed) {
        return;
      }
      _home = home;
      _cwd = cwd;
      _ready = true;
      _fatalError = null;
      _emit();
      await _reload(force: force);
    } catch (error) {
      if (_disposed) {
        return;
      }
      _fatalError = '$error';
      _emit();
    } finally {
      _initializing = false;
      if (_pendingReinit && !_disposed) {
        final retryForce = _pendingForceReload;
        _pendingReinit = false;
        _pendingForceReload = false;
        if (_fatalError != null || _browseError != null) {
          _fatalError = null;
          _browseError = null;
          _emit();
        }
        unawaited(_init(force: retryForce));
      }
    }
  }

  /// Clears a latched fatal state and re-runs [_init], returning true when a
  /// retry was started.
  bool _retryInit() {
    if (_fatalError == null && _ready) {
      return false;
    }
    if (_fatalError != null) {
      _fatalError = null;
      _emit();
    }
    unawaited(_init());
    return true;
  }

  Future<void> _reload({bool force = false}) async {
    switch (_tab) {
      case TerminalFilesTab.browse:
        await loadBrowse(force: force);
      case TerminalFilesTab.changes:
        await _loadChanges(force: force);
      case TerminalFilesTab.docs:
        await _loadDocs(force: force);
    }
  }

  Future<void> loadBrowse({bool force = false}) async {
    final cwd = _cwd;
    if (cwd == null) {
      return;
    }
    final cached = _cache.peekEntries(cwd);
    if (cached != null) {
      _entries = cached.entries;
      _browseError = null;
      _browseBusy = false;
    } else {
      _browseBusy = true;
      _browseError = null;
    }
    _emit();
    try {
      final result = await _cache.loadEntries(cwd, force: force);
      if (_disposed || _cwd != cwd) {
        return;
      }
      _entries = result.entries;
      _browseError = null;
      _browseBusy = false;
      _emit();
    } catch (error) {
      if (_disposed || _cwd != cwd) {
        return;
      }
      _entries = null;
      _browseError = '$error';
      _browseBusy = false;
      _emit();
    }
  }

  String _normalizePanelPath(String path) {
    final trimmed = path.trim();
    if (trimmed.isEmpty) {
      return '';
    }
    final sftpPath =
        isWindowsPlatform(session.host.platform) || isWindowsDrivePath(trimmed)
        ? toSftpWindowsPath(trimmed)
        : trimmed;
    final normalized = normalizeFolderPath(sftpPath);
    return normalized.isNotEmpty ? normalized : sftpPath;
  }

  Future<void> navigate(String path) async {
    final target = _normalizePanelPath(path);
    final resolvedPath = target.isNotEmpty ? target : path;
    final cached = _cache.peekEntries(resolvedPath);
    _cwd = resolvedPath;
    _entries = cached?.entries;
    _browseBusy = cached == null;
    _browseError = null;
    _emit();
    await loadBrowse();
  }

  /// Navigates into [entry] if it is a directory (or a symlink resolving to
  /// one) and returns `null`. Otherwise returns the file path so the panel can
  /// open it in a standalone viewer route.
  Future<String?> openEntry(SftpEntry entry) async {
    if (entry.isDirectory) {
      await navigate(entry.path);
      return null;
    }
    if (entry.isSymlink && await _cache.isDirectory(entry.path)) {
      await navigate(entry.path);
      return null;
    }
    return entry.path;
  }

  Future<void> _loadChanges({bool force = false}) async {
    final cwd = _cwd;
    if (cwd == null) {
      return;
    }
    final cached = _cache.peekGitStatus(cwd);
    if (cached != null) {
      _git = cached;
      _changesBusy = false;
    } else {
      _changesBusy = true;
    }
    _emit();
    final result = await _cache.loadGitStatus(cwd, force: force);
    if (_disposed || _cwd != cwd) {
      return;
    }
    _git = result;
    _changesBusy = false;
    _emit();
  }

  Future<void> _loadDocs({bool force = false}) async {
    final cwd = _cwd;
    if (cwd == null) {
      return;
    }
    final cached = _cache.peekDocs(cwd);
    if (cached != null) {
      _docs = cached.docs;
      _docsPartial = cached.partial;
      _docsBusy = false;
    } else {
      _docsBusy = true;
    }
    _emit();
    try {
      final result = await _cache.loadDocs(cwd, force: force);
      if (_disposed || _cwd != cwd) {
        return;
      }
      _docs = result.docs;
      _docsPartial = result.partial;
      _docsBusy = false;
      _emit();
    } catch (_) {
      if (_disposed || _cwd != cwd) {
        return;
      }
      _docs = const [];
      _docsPartial = false;
      _docsBusy = false;
      _emit();
    }
  }

  void selectTab(TerminalFilesTab tab) {
    if (tab == _tab) {
      return;
    }
    _tab = tab;
    _emit();
    if (_retryInit()) {
      return;
    }
    unawaited(_reload());
  }

  void toggleHidden() {
    _showHidden = !_showHidden;
    _emit();
  }

  void refresh() {
    if (_retryInit() || _manualRefreshing) {
      return;
    }
    _manualRefreshing = true;
    _emit();
    unawaited(
      _reload(force: true).whenComplete(() {
        if (!_disposed) {
          _manualRefreshing = false;
          _emit();
        }
      }),
    );
  }
}
