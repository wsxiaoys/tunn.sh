import 'dart:async';

import 'package:conduit/core/presentation/tunn_loading.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/sftp/domain/sftp_entry.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/git_changes.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/presentation/terminal_files_cache.dart';
import 'package:conduit/features/terminal/presentation/terminal_files_paths.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:flutter/material.dart';

/// Button in the Browse path bar that opens the New tab sheet in the current
/// folder.
const terminalFilesOpenTabKey = Key('terminalFilesOpenTab');

/// The three views of the files panel.
enum TerminalFilesTab { browse, changes, docs }

/// A width at or above which the panel opens as a right-side drawer rather
/// than a phone bottom sheet.
const double filesPanelDrawerBreakpoint = 720;

/// Opens the in-terminal files panel: a drawer on wide screens, a draggable
/// bottom sheet on phones. The panel reads the terminal session's
/// [TerminalSessionController.filesCache], so it shares the session's SFTP
/// connection and its TTL caches.
Future<void> showTerminalFilesPanel({
  required BuildContext context,
  required TerminalSessionController session,
  required AppPalette palette,
  required Brightness brightness,
  String? initialDirectory,
  String? initialFile,
  ValueChanged<String>? onOpenLink,
  ValueChanged<String>? onOpenNewTabInDirectory,
  ValueChanged<String>? onInsertPath,
}) {
  final wide = MediaQuery.sizeOf(context).width >= filesPanelDrawerBreakpoint;
  if (wide) {
    return showGeneralDialog<void>(
      context: context,
      barrierDismissible: true,
      barrierLabel: 'Files',
      barrierColor: Colors.black.withValues(alpha: 0.45),
      transitionDuration: const Duration(milliseconds: 180),
      pageBuilder: (context, _, _) => Align(
        alignment: Alignment.centerRight,
        child: SizedBox(
          width: 520,
          height: double.infinity,
          child: TerminalFilesPanel(
            session: session,
            palette: palette,
            brightness: brightness,
            initialDirectory: initialDirectory,
            initialFile: initialFile,
            onOpenLink: onOpenLink,
            onOpenNewTabInDirectory: onOpenNewTabInDirectory,
            onInsertPath: onInsertPath,
          ),
        ),
      ),
      transitionBuilder: (context, animation, _, child) => SlideTransition(
        position: Tween<Offset>(
          begin: const Offset(1, 0),
          end: Offset.zero,
        ).animate(animation),
        child: child,
      ),
    );
  }
  return showModalBottomSheet<void>(
    context: context,
    isScrollControlled: true,
    useSafeArea: true,
    backgroundColor: Colors.transparent,
    builder: (context) => DraggableScrollableSheet(
      expand: false,
      initialChildSize: 0.85,
      minChildSize: 0.4,
      maxChildSize: 0.95,
      builder: (context, scrollController) => TerminalFilesPanel(
        session: session,
        palette: palette,
        brightness: brightness,
        initialDirectory: initialDirectory,
        initialFile: initialFile,
        scrollController: scrollController,
        onOpenLink: onOpenLink,
        onOpenNewTabInDirectory: onOpenNewTabInDirectory,
        onInsertPath: onInsertPath,
      ),
    ),
  );
}

/// The files panel itself: Browse (folders), Changes (git status + diff) and
/// Docs (documents under the folder), plus a built-in file viewer.
///
/// Every read goes through [TerminalSessionController.filesCache]: a warm cache
/// paints on the first frame, a fresh entry is reused instead of refetched, and
/// a stale one is shown while it refreshes in the background. The shared SFTP
/// session belongs to the cache and outlives the panel.
class TerminalFilesPanel extends StatefulWidget {
  const TerminalFilesPanel({
    required this.session,
    required this.palette,
    required this.brightness,
    this.initialTab = TerminalFilesTab.browse,
    this.initialDirectory,
    this.initialFile,
    this.scrollController,
    this.onOpenLink,
    this.onOpenNewTabInDirectory,
    this.onInsertPath,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final TerminalFilesTab initialTab;

  /// Optional directory to open the Browse tab in, overriding [session.cwd].
  final String? initialDirectory;

  /// Optional file to open immediately in [TerminalFileViewer].
  final String? initialFile;

  /// The sheet's own controller, so dragging the list resizes a phone sheet;
  /// null (the wide drawer) uses an internal one.
  final ScrollController? scrollController;

  /// Opens a link tapped in a rendered document; null leaves links inert.
  final ValueChanged<String>? onOpenLink;

  /// Opens the New tab sheet prefilled with the currently browsed directory.
  /// Shown only when the active muxer supports `--cwd`.
  final ValueChanged<String>? onOpenNewTabInDirectory;

  /// Receives a shell-quoted path when the user inserts a file or folder path.
  /// When null, falls back to sending `'$quoted '` directly to [session].
  final ValueChanged<String>? onInsertPath;

  @override
  State<TerminalFilesPanel> createState() => _TerminalFilesPanelState();
}

class _TerminalFilesPanelState extends State<TerminalFilesPanel> {
  SftpSession? _sftp;
  String? _home;
  String? _cwd;
  String? _fatalError;
  bool _ready = false;
  // Guards against overlapping `_init()` runs: a reconnect notification or a
  // rapid Refresh must not stack two inits.
  bool _initializing = false;
  // The connection state last seen from the session, so a false → true edge
  // (the session came back) re-runs `_init()`.
  bool _wasConnected = false;
  bool _wasLinkReconnecting = false;
  bool _manualRefreshing = false;

  late TerminalFilesTab _tab = widget.initialTab;
  bool _showHidden = false;

  List<SftpEntry>? _entries;
  bool _browseBusy = false;
  String? _browseError;

  CachedGitStatus? _git;
  bool _changesBusy = false;

  List<TerminalDoc> _docs = const [];
  bool _docsBusy = false;
  bool _docsPartial = false;

  String? _viewing;

  /// The file whose diff is open; non-null shows [TerminalDiffView]. The text
  /// is null while `git diff` is still running (the view shows a loader).
  String? _diffPath;
  String? _diffText;
  int _diffGeneration = 0;

  ScrollController? _ownScroll;
  ScrollController get _scroll =>
      widget.scrollController ?? (_ownScroll ??= ScrollController());

  TerminalFilesCache get _cache => widget.session.filesCache;

  @override
  void initState() {
    super.initState();
    _sftp = _cache.peekSftp;
    _home = _cache.peekHome;
    if (widget.initialFile != null) {
      final file = widget.initialFile!;
      _viewing = file;
      final parent = dirName(file);
      _cwd = widget.initialDirectory ?? (parent.isEmpty ? '/' : parent);
      if (baseName(file).startsWith('.')) {
        _showHidden = true;
      }
      _ready = true;
      _seedFromCache();
    } else if (widget.initialDirectory != null) {
      _cwd = widget.initialDirectory;
      _ready = true;
      _seedFromCache();
    } else {
      final reported = widget.session.cwd;
      if (reported != null && reported.isNotEmpty) {
        _cwd = reported;
        _ready = true;
        _seedFromCache();
      }
    }
    _wasConnected = widget.session.isConnected;
    _wasLinkReconnecting = widget.session.linkReconnecting;
    widget.session.addListener(_onSessionChanged);
    unawaited(_init());
  }

  @override
  void dispose() {
    widget.session.removeListener(_onSessionChanged);
    // The shared SFTP session is owned by the session cache and stays open for
    // the next panel; the panel never closes it.
    _ownScroll?.dispose();
    super.dispose();
  }

  /// Re-runs `_init()` when the session comes back, so a panel opened during a
  /// reconnect (or a relay flap) heals itself instead of staying fatal until
  /// the user closes and reopens the sheet.
  void _onSessionChanged() {
    final connected = widget.session.isConnected;
    final reconnected = connected && !_wasConnected;
    final linkReconnecting = widget.session.linkReconnecting;
    final linkChanged = linkReconnecting != _wasLinkReconnecting;
    _wasConnected = connected;
    _wasLinkReconnecting = linkReconnecting;
    if (linkChanged && mounted) {
      setState(() {});
    }
    if (!reconnected) {
      return;
    }
    // The session came back: the cache was reset on the drop, so re-resolve the
    // shared SFTP and reload. Clear a latched fatal so the panel heals with no
    // user action.
    if (_fatalError != null) {
      setState(() => _fatalError = null);
    }
    unawaited(_init());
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

  Future<void> _init() async {
    if (_initializing) {
      return;
    }
    _initializing = true;
    try {
      final home = await _cache.resolveHome();
      final sftp = await _cache.sharedSftp();
      if (!mounted) {
        return;
      }
      _sftp = sftp;
      var cwd = _cwd;
      if (cwd == null || cwd.isEmpty) {
        final reported = widget.session.cwd;
        cwd = (reported != null && reported.isNotEmpty) ? reported : home;
      }
      // The reported folder may be gone; fall back to home. A cached listing
      // already proves it is a directory, so this costs nothing when warm.
      if (cwd != home &&
          _cache.peekEntries(cwd) == null &&
          !await _cache.isDirectory(cwd)) {
        cwd = home;
      }
      if (!mounted) {
        return;
      }
      setState(() {
        _home = home;
        _cwd = cwd;
        _ready = true;
      });
      await _reload();
    } catch (error) {
      if (!mounted) {
        return;
      }
      setState(() => _fatalError = '$error');
    } finally {
      _initializing = false;
    }
  }

  /// Clears a latched fatal state and re-runs [_init], so Refresh and a tab
  /// switch retry a failed open instead of being dead on the one screen that
  /// needs them. Returns true when a retry was started (the caller then skips
  /// its ordinary reload).
  bool _retryInit() {
    if (_fatalError == null && _ready) {
      return false;
    }
    if (_fatalError != null) {
      setState(() => _fatalError = null);
    }
    unawaited(_init());
    return true;
  }

  Future<void> _reload({bool force = false}) async {
    switch (_tab) {
      case TerminalFilesTab.browse:
        await _loadBrowse(force: force);
      case TerminalFilesTab.changes:
        await _loadChanges(force: force);
      case TerminalFilesTab.docs:
        await _loadDocs(force: force);
    }
  }

  // ── Browse ───────────────────────────────────────────────────────────────

  Future<void> _loadBrowse({bool force = false}) async {
    final cwd = _cwd;
    if (cwd == null) {
      return;
    }
    final cached = _cache.peekEntries(cwd);
    if (cached != null) {
      // Stale-while-revalidate: show the last listing, no spinner.
      setState(() {
        _entries = cached.entries;
        _browseError = null;
        _browseBusy = false;
      });
    } else {
      setState(() {
        _browseBusy = true;
        _browseError = null;
      });
    }
    try {
      final result = await _cache.loadEntries(cwd, force: force);
      if (!mounted || _cwd != cwd) {
        return;
      }
      setState(() {
        _entries = result.entries;
        _browseError = null;
        _browseBusy = false;
      });
    } catch (error) {
      if (!mounted || _cwd != cwd) {
        return;
      }
      setState(() {
        _entries = null;
        _browseError = '$error';
        _browseBusy = false;
      });
    }
  }

  Future<void> _navigate(String path) async {
    // A warm folder paints its cached listing on this very frame; only a cold
    // one clears the list and shows the spinner while it loads.
    final cached = _cache.peekEntries(path);
    setState(() {
      _cwd = path;
      _entries = cached?.entries;
      _browseBusy = cached == null;
      _browseError = null;
    });
    await _loadBrowse();
  }

  Future<void> _openEntry(SftpEntry entry) async {
    if (entry.isDirectory) {
      await _navigate(entry.path);
      return;
    }
    if (entry.isSymlink && await _cache.isDirectory(entry.path)) {
      await _navigate(entry.path);
      return;
    }
    setState(() => _viewing = entry.path);
  }

  // ── Changes ──────────────────────────────────────────────────────────────

  Future<void> _loadChanges({bool force = false}) async {
    final cwd = _cwd;
    if (cwd == null) {
      return;
    }
    final cached = _cache.peekGitStatus(cwd);
    if (cached != null) {
      setState(() {
        _git = cached;
        _changesBusy = false;
      });
    } else {
      setState(() => _changesBusy = true);
    }
    final result = await _cache.loadGitStatus(cwd, force: force);
    if (!mounted || _cwd != cwd) {
      return;
    }
    setState(() {
      _git = result;
      _changesBusy = false;
    });
  }

  Future<void> _openChange(GitChange change, bool staged) async {
    if (change.x == '?' && change.y == '?') {
      final root = _repo ?? _cwd;
      if (root != null) {
        setState(() => _viewing = joinPath(root, change.path));
      }
      return;
    }
    final repo = _repo ?? _cwd;
    if (repo == null) {
      return;
    }
    // Open the diff view on this frame (header + loading indicator) and fill
    // it in when `git diff` returns. The generation drops a reply that lands
    // after Back (or after another file was opened).
    final generation = ++_diffGeneration;
    setState(() {
      _diffPath = joinPath(repo, change.path);
      _diffText = null;
    });
    String text;
    try {
      final result = await widget.session.exec(
        diffCmd(repo, change, staged: staged),
      );
      text = result.stdout.isEmpty ? '(no changes)' : result.stdout;
    } catch (error) {
      text = '$error';
    }
    if (!mounted || generation != _diffGeneration || _diffPath == null) {
      return;
    }
    setState(() => _diffText = text);
  }

  String? get _repo {
    final repo = _git?.repo;
    return (repo != null && repo.isNotEmpty) ? repo : null;
  }

  // ── Docs ─────────────────────────────────────────────────────────────────

  Future<void> _loadDocs({bool force = false}) async {
    final cwd = _cwd;
    if (cwd == null) {
      return;
    }
    final cached = _cache.peekDocs(cwd);
    if (cached != null) {
      setState(() {
        _docs = cached.docs;
        _docsPartial = cached.partial;
        _docsBusy = false;
      });
    } else {
      setState(() => _docsBusy = true);
    }
    try {
      final result = await _cache.loadDocs(cwd, force: force);
      if (!mounted || _cwd != cwd) {
        return;
      }
      setState(() {
        _docs = result.docs;
        _docsPartial = result.partial;
        _docsBusy = false;
      });
    } catch (_) {
      if (!mounted || _cwd != cwd) {
        return;
      }
      setState(() {
        _docs = const [];
        _docsPartial = false;
        _docsBusy = false;
      });
    }
  }

  // ── Actions ──────────────────────────────────────────────────────────────

  void _selectTab(TerminalFilesTab tab) {
    if (tab == _tab) {
      return;
    }
    setState(() => _tab = tab);
    if (_retryInit()) {
      return;
    }
    unawaited(_reload());
  }

  bool get _showsBodySpinner {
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

  void _refresh() {
    if (_retryInit()) {
      return;
    }
    if (_manualRefreshing) {
      return;
    }
    setState(() => _manualRefreshing = true);
    unawaited(
      _reload(force: true).whenComplete(() {
        if (mounted) {
          setState(() => _manualRefreshing = false);
        }
      }),
    );
  }

  void _insertPath(String path) {
    final quoted = shellQuote(path);
    final onInsertPath = widget.onInsertPath;
    if (onInsertPath != null) {
      onInsertPath(quoted);
    } else {
      widget.session.sendText('$quoted ');
    }
    Navigator.maybeOf(context)?.maybePop();
  }

  void _close() => Navigator.maybeOf(context)?.maybePop();

  // ── Build ────────────────────────────────────────────────────────────────

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final diffPath = _diffPath;
    if (diffPath != null) {
      return TerminalDiffView(
        path: diffPath,
        name: baseName(diffPath),
        subtitle: _tilde(dirName(diffPath)),
        text: _diffText,
        palette: palette,
        brightness: brightness,
        onBack: () => setState(() {
          _diffGeneration += 1;
          _diffText = null;
          _diffPath = null;
        }),
        onInsert: _insertPath,
        linkReconnecting: widget.session.linkReconnecting,
      );
    }
    final viewing = _viewing;
    final sftp = _sftp;
    if (viewing != null) {
      if (sftp == null) {
        return Material(
          color: palette.panelFor(brightness),
          child: SafeArea(
            top: false,
            child: _fatalError != null
                ? _emptyState(Icons.folder_off_rounded, _fatalError!)
                : _loadingBody(),
          ),
        );
      }
      return TerminalFileViewer(
        sftp: sftp,
        path: viewing,
        name: baseName(viewing),
        subtitle: _tilde(dirName(viewing)),
        palette: palette,
        brightness: brightness,
        onBack: () {
          setState(() => _viewing = null);
          if (_entries == null && !_browseBusy && _fatalError == null) {
            unawaited(_loadBrowse());
          }
        },
        onInsert: _insertPath,
        onOpenLink: widget.onOpenLink,
        linkReconnecting: widget.session.linkReconnecting,
      );
    }
    return Material(
      color: palette.panelFor(brightness),
      child: SafeArea(
        top: false,
        child: Column(
          children: [
            _topBar(context),
            Expanded(child: _body(context)),
          ],
        ),
      ),
    );
  }

  Widget _topBar(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    return Container(
      padding: const EdgeInsets.fromLTRB(8, 8, 4, 8),
      decoration: BoxDecoration(
        border: Border(
          bottom: BorderSide(color: palette.hairlineFor(brightness)),
        ),
      ),
      child: Row(
        children: [
          Expanded(
            child: _SegmentBar(
              selected: _tab,
              onSelect: _selectTab,
              palette: palette,
              brightness: brightness,
            ),
          ),
          TunnRefreshButton(
            tooltip: 'Refresh',
            color: foreground,
            visualDensity: VisualDensity.compact,
            busy: _manualRefreshing,
            suppressed: _showsBodySpinner,
            onPressed: _refresh,
          ),
          IconButton(
            tooltip: 'Close',
            color: foreground,
            visualDensity: VisualDensity.compact,
            icon: const Icon(Icons.close_rounded),
            onPressed: _close,
          ),
        ],
      ),
    );
  }

  Widget _loadingBody() {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final waitingOnLink = widget.session.linkReconnecting;
    return TunnSurfaceOverlay(
      loading: true,
      spinnerColor: palette.accentFor(brightness),
      title: waitingOnLink ? 'Waiting for link to reconnect…' : '',
      titleStyle: TextStyle(
        color: palette.mutedForegroundFor(brightness),
        fontSize: 13,
        fontWeight: FontWeight.w500,
      ),
    );
  }

  Widget _body(BuildContext context) {
    if (_fatalError != null) {
      return _emptyState(Icons.folder_off_rounded, _fatalError!);
    }
    if (!_ready || _cwd == null) {
      return _loadingBody();
    }
    switch (_tab) {
      case TerminalFilesTab.browse:
        return _browseBody(context);
      case TerminalFilesTab.changes:
        return _changesBody(context);
      case TerminalFilesTab.docs:
        return _docsBody(context);
    }
  }

  Widget _browseBody(BuildContext context) {
    final cwd = _cwd!;
    return Column(
      children: [
        _pathBar(context, cwd),
        Expanded(child: _browseList(context)),
      ],
    );
  }

  Widget _pathBar(BuildContext context, String cwd) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    return Padding(
      padding: const EdgeInsets.fromLTRB(8, 6, 4, 6),
      child: Row(
        children: [
          InkWell(
            onTap: cwd == '/' ? null : () => unawaited(_navigate(parentPath(cwd))),
            borderRadius: BorderRadius.circular(4),
            child: Padding(
              padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 6),
              child: Text(
                '..',
                style: TextStyle(
                  color: cwd == '/' ? muted : foreground,
                  fontFamily: 'monospace',
                  fontSize: 13,
                ),
              ),
            ),
          ),
          const SizedBox(width: 4),
          Expanded(
            child: Text(
              cwd,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: muted,
                fontFamily: 'monospace',
                fontSize: 12,
              ),
            ),
          ),
          if (widget.onOpenNewTabInDirectory != null &&
              widget.session.muxer.isNotEmpty)
            IconButton(
              key: terminalFilesOpenTabKey,
              tooltip: 'New tab here',
              color: foreground,
              visualDensity: VisualDensity.compact,
              icon: const Icon(Icons.add_rounded),
              onPressed: () {
                widget.onOpenNewTabInDirectory!.call(cwd);
                Navigator.maybeOf(context)?.maybePop();
              },
            ),
          IconButton(
            tooltip: _showHidden ? 'Hide hidden files' : 'Show hidden files',
            color: foreground,
            visualDensity: VisualDensity.compact,
            icon: Icon(
              _showHidden
                  ? Icons.visibility_rounded
                  : Icons.visibility_off_rounded,
            ),
            onPressed: () => setState(() => _showHidden = !_showHidden),
          ),
        ],
      ),
    );
  }

  Widget _browseList(BuildContext context) {
    if (_browseBusy && _entries == null) {
      return _loadingBody();
    }
    final error = _browseError;
    if (error != null) {
      return _emptyState(Icons.folder_off_rounded, error);
    }
    final entries = _entries ?? const <SftpEntry>[];
    final shown = [
      for (final entry in entries)
        if (_showHidden || !entry.name.startsWith('.')) entry,
    ];
    if (shown.isEmpty) {
      return _emptyState(Icons.folder_open_rounded, 'Empty folder');
    }
    return ListView.builder(
      controller: _scroll,
      itemCount: shown.length,
      itemBuilder: (context, index) => _browseRow(context, shown[index]),
    );
  }

  Widget _browseRow(BuildContext context, SftpEntry entry) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final accent = palette.accentFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    return ListTile(
      dense: true,
      contentPadding: const EdgeInsets.only(left: 16, right: 4),
      leading: Icon(
        entry.isDirectory
            ? Icons.folder_rounded
            : Icons.insert_drive_file_outlined,
        size: 20,
        color: entry.isDirectory ? accent : muted,
      ),
      title: Text(
        entry.name,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: TextStyle(color: palette.foregroundFor(brightness)),
      ),
      trailing: IconButton(
        tooltip: 'Insert path',
        visualDensity: VisualDensity.compact,
        color: muted,
        icon: const Icon(Icons.input_rounded, size: 18),
        onPressed: () => _insertPath(entry.path),
      ),
      onTap: () => unawaited(_openEntry(entry)),
    );
  }

  Widget _changesBody(BuildContext context) {
    final git = _git;
    if (_changesBusy && git == null) {
      return _loadingBody();
    }
    if (git == null) {
      return _emptyState(Icons.account_tree_outlined, 'Not a git repository');
    }
    if (!git.isRepo) {
      return _emptyState(
        Icons.account_tree_outlined,
        git.message ?? 'Not a git repository',
      );
    }
    final groups = groupChanges(git.changes);
    final total =
        groups.staged.length + groups.changes.length + groups.untracked.length;
    return Column(
      children: [
        _branchHeader(context, git),
        Expanded(
          child: total == 0
              ? _emptyState(Icons.check_circle_outline_rounded, 'Working tree clean')
              : _changesList(context, groups),
        ),
      ],
    );
  }

  Widget _branchHeader(BuildContext context, CachedGitStatus git) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final branch = git.branch;
    final muted = palette.mutedForegroundFor(brightness);
    return Padding(
      padding: const EdgeInsets.fromLTRB(12, 8, 12, 8),
      child: Row(
        children: [
          Icon(Icons.call_split_rounded, size: 14, color: muted),
          const SizedBox(width: 6),
          Flexible(
            child: Text(
              branch?.name ?? 'HEAD',
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: palette.foregroundFor(brightness),
                fontWeight: FontWeight.w700,
                fontSize: 13,
              ),
            ),
          ),
          if ((branch?.ahead ?? 0) > 0)
            Padding(
              padding: const EdgeInsets.only(left: 6),
              child: Text(
                '↑${branch!.ahead}',
                style: TextStyle(color: palette.accentFor(brightness), fontSize: 12),
              ),
            ),
          if ((branch?.behind ?? 0) > 0)
            Padding(
              padding: const EdgeInsets.only(left: 6),
              child: Text(
                '↓${branch!.behind}',
                style: TextStyle(color: palette.warningFor(brightness), fontSize: 12),
              ),
            ),
          const SizedBox(width: 8),
          Expanded(
            child: Text(
              _tilde(git.repo.isEmpty ? (_cwd ?? '') : git.repo),
              textAlign: TextAlign.right,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: muted,
                fontFamily: 'monospace',
                fontSize: 11,
              ),
            ),
          ),
        ],
      ),
    );
  }

  Widget _changesList(BuildContext context, GitChangeGroup groups) {
    final sections = <(String, List<GitChange>, bool)>[
      if (groups.staged.isNotEmpty) ('Staged', groups.staged, true),
      if (groups.changes.isNotEmpty) ('Changes', groups.changes, false),
      if (groups.untracked.isNotEmpty) ('Untracked', groups.untracked, false),
    ];
    return ListView.builder(
      controller: _scroll,
      itemCount: sections.length,
      itemBuilder: (context, index) {
        final (label, items, staged) = sections[index];
        return Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            _sectionHeader(context, label, items.length),
            for (final change in items) _changeRow(context, change, staged),
          ],
        );
      },
    );
  }

  Widget _sectionHeader(BuildContext context, String label, int count) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final muted = palette.mutedForegroundFor(brightness);
    return Padding(
      padding: const EdgeInsets.fromLTRB(14, 10, 14, 4),
      child: Row(
        children: [
          Text(
            label.toUpperCase(),
            style: TextStyle(
              color: muted,
              fontSize: 10.5,
              fontWeight: FontWeight.w700,
              letterSpacing: 0.6,
            ),
          ),
          const SizedBox(width: 6),
          Text(
            '$count',
            style: TextStyle(color: muted, fontSize: 10.5),
          ),
        ],
      ),
    );
  }

  Widget _changeRow(BuildContext context, GitChange change, bool staged) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final mark = changeMark(change);
    final dir = dirName(change.path);
    final where = (dir == '/' || dir == '.' || dir.isEmpty) ? '' : dir;
    final from = change.from;
    final subtitle = (where.isEmpty && from == null)
        ? null
        : (from == null ? where : '$where${where.isEmpty ? '' : ' · '}← $from');
    return ListTile(
      dense: true,
      leading: _MarkBadge(
        mark: mark,
        palette: palette,
        brightness: brightness,
      ),
      title: Text(
        baseName(change.path),
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: TextStyle(color: palette.foregroundFor(brightness)),
      ),
      subtitle: subtitle == null
          ? null
          : Text(
              subtitle,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: palette.mutedForegroundFor(brightness),
                fontSize: 11,
              ),
            ),
      onTap: () => unawaited(_openChange(change, staged)),
    );
  }

  Widget _docsBody(BuildContext context) {
    if (_docsBusy && _docs.isEmpty) {
      return _loadingBody();
    }
    if (_docs.isEmpty) {
      return _emptyState(Icons.description_outlined, 'No documents found');
    }
    return Column(
      children: [
        if (_docsPartial) _docsNote(context),
        Expanded(
          child: ListView.builder(
            controller: _scroll,
            itemCount: _docs.length,
            itemBuilder: (context, index) => _docRow(context, _docs[index]),
          ),
        ),
      ],
    );
  }

  /// The note a cut scan leaves: what the panel lists is its first slice.
  Widget _docsNote(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    return Padding(
      padding: const EdgeInsets.fromLTRB(16, 10, 16, 4),
      child: Text(
        'Stopped early: these are the first documents of a big tree. '
        'Browse into a project for all of it.',
        style: TextStyle(
          color: palette.mutedForegroundFor(brightness),
          fontSize: 11,
        ),
      ),
    );
  }

  Widget _docRow(BuildContext context, TerminalDoc doc) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final muted = palette.mutedForegroundFor(brightness);
    return ListTile(
      dense: true,
      leading: Icon(Icons.description_outlined, size: 20, color: muted),
      title: Text(
        doc.name,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: TextStyle(color: palette.foregroundFor(brightness)),
      ),
      subtitle: Text(
        _tilde(doc.dir),
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: TextStyle(color: muted, fontSize: 11),
      ),
      onTap: () => setState(() => _viewing = doc.path),
    );
  }

  Widget _emptyState(IconData icon, String message) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final muted = palette.mutedForegroundFor(brightness);
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(icon, size: 40, color: muted),
            const SizedBox(height: 12),
            Text(
              message,
              textAlign: TextAlign.center,
              style: TextStyle(
                color: palette.foregroundFor(brightness),
                fontSize: 14,
                fontWeight: FontWeight.w600,
              ),
            ),
          ],
        ),
      ),
    );
  }

  String _tilde(String path) => tildePath(path, _home ?? '');
}

/// The Browse | Changes | Docs segmented control.
class _SegmentBar extends StatelessWidget {
  const _SegmentBar({
    required this.selected,
    required this.onSelect,
    required this.palette,
    required this.brightness,
  });

  final TerminalFilesTab selected;
  final ValueChanged<TerminalFilesTab> onSelect;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    return Container(
      decoration: BoxDecoration(
        color: palette.canvasFor(brightness),
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: palette.hairlineFor(brightness)),
      ),
      padding: const EdgeInsets.all(2),
      child: Row(
        children: [
          for (final tab in TerminalFilesTab.values)
            Expanded(
              child: _segment(
                context,
                tab,
                switch (tab) {
                  TerminalFilesTab.browse => 'Browse',
                  TerminalFilesTab.changes => 'Changes',
                  TerminalFilesTab.docs => 'Docs',
                },
              ),
            ),
        ],
      ),
    );
  }

  Widget _segment(BuildContext context, TerminalFilesTab tab, String label) {
    final active = tab == selected;
    final foreground = active
        ? palette.onAccentFor(brightness)
        : palette.mutedForegroundFor(brightness);
    return GestureDetector(
      onTap: () => onSelect(tab),
      child: AnimatedContainer(
        duration: const Duration(milliseconds: 120),
        alignment: Alignment.center,
        padding: const EdgeInsets.symmetric(vertical: 7),
        decoration: BoxDecoration(
          color: active ? palette.accentFor(brightness) : Colors.transparent,
          borderRadius: BorderRadius.circular(6),
        ),
        child: Text(
          label,
          maxLines: 1,
          overflow: TextOverflow.ellipsis,
          style: TextStyle(
            color: foreground,
            fontSize: 12.5,
            fontWeight: FontWeight.w600,
          ),
        ),
      ),
    );
  }
}

/// The color-coded letter badge a change row leads with.
class _MarkBadge extends StatelessWidget {
  const _MarkBadge({
    required this.mark,
    required this.palette,
    required this.brightness,
  });

  final String mark;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final color = switch (mark) {
      'A' => palette.success,
      'D' || 'U' => palette.dangerFor(brightness),
      'R' || 'C' => palette.accentSecondary,
      '?' => palette.warningFor(brightness),
      _ => palette.accentFor(brightness),
    };
    return Container(
      width: 22,
      height: 22,
      alignment: Alignment.center,
      decoration: BoxDecoration(
        color: color.withValues(alpha: 0.16),
        borderRadius: BorderRadius.circular(5),
      ),
      child: Text(
        mark,
        style: TextStyle(
          color: color,
          fontSize: 12,
          fontWeight: FontWeight.w800,
          fontFamily: 'monospace',
        ),
      ),
    );
  }
}
