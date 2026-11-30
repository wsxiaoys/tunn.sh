import 'dart:async';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/sftp/domain/sftp_entry.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/git_changes.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:flutter/material.dart';

/// The three views of the files panel.
enum TerminalFilesTab { browse, changes, docs }

/// A width at or above which the panel opens as a right-side drawer rather
/// than a phone bottom sheet.
const double filesPanelDrawerBreakpoint = 720;

/// Opens the in-terminal files panel: a drawer on wide screens, a draggable
/// bottom sheet on phones. The panel shares the terminal's own SSH connection
/// through [TerminalSessionController.openSftp] and [TerminalSessionController.exec].
Future<void> showTerminalFilesPanel({
  required BuildContext context,
  required TerminalSessionController session,
  required AppPalette palette,
  required Brightness brightness,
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
        scrollController: scrollController,
      ),
    ),
  );
}

/// The files panel itself: Browse (folders), Changes (git status + diff) and
/// Docs (documents under the folder), plus a built-in file viewer.
class TerminalFilesPanel extends StatefulWidget {
  const TerminalFilesPanel({
    required this.session,
    required this.palette,
    required this.brightness,
    this.initialTab = TerminalFilesTab.browse,
    this.scrollController,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final TerminalFilesTab initialTab;

  /// The sheet's own controller, so dragging the list resizes a phone sheet;
  /// null (the wide drawer) uses an internal one.
  final ScrollController? scrollController;

  @override
  State<TerminalFilesPanel> createState() => _TerminalFilesPanelState();
}

const int _docsLimit = 500;

class _DocEntry {
  const _DocEntry({required this.path, required this.name, required this.dir});
  final String path;
  final String name;
  final String dir;
}

class _TerminalFilesPanelState extends State<TerminalFilesPanel> {
  SftpSession? _sftp;
  String? _home;
  String? _cwd;
  String? _fatalError;
  bool _ready = false;

  late TerminalFilesTab _tab = widget.initialTab;
  bool _showHidden = false;

  List<SftpEntry>? _entries;
  bool _browseBusy = false;
  String? _browseError;

  String? _repo;
  GitBranch? _branch;
  GitChangeGroup? _groups;
  bool _changesBusy = false;
  String? _changesEmpty;

  List<_DocEntry> _docs = const [];
  bool _docsBusy = false;

  String? _viewing;
  String? _diffPath;
  String? _diffText;

  ScrollController? _ownScroll;
  ScrollController get _scroll =>
      widget.scrollController ?? (_ownScroll ??= ScrollController());

  @override
  void initState() {
    super.initState();
    unawaited(_init());
  }

  @override
  void dispose() {
    // Close only this files session; the terminal's SSH connection stays up.
    unawaited(_sftp?.close());
    _ownScroll?.dispose();
    super.dispose();
  }

  Future<void> _init() async {
    try {
      final sftp = await widget.session.openSftp();
      if (!mounted) {
        unawaited(sftp.close());
        return;
      }
      _sftp = sftp;
      final home = await _resolveHome(sftp);
      var cwd = '';
      final reported = widget.session.cwd;
      if (reported != null &&
          reported.isNotEmpty &&
          await _isDirectory(sftp, reported)) {
        cwd = reported;
      }
      if (cwd.isEmpty) {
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
    }
  }

  Future<String> _resolveHome(SftpSession sftp) async {
    try {
      final resolved = await sftp.resolve('.');
      return resolved.isEmpty ? '/' : resolved;
    } catch (_) {
      return '/';
    }
  }

  Future<bool> _isDirectory(SftpSession sftp, String path) async {
    try {
      await sftp.list(path);
      return true;
    } catch (_) {
      return false;
    }
  }

  Future<void> _reload() async {
    switch (_tab) {
      case TerminalFilesTab.browse:
        await _loadBrowse();
      case TerminalFilesTab.changes:
        await _loadChanges();
      case TerminalFilesTab.docs:
        await _loadDocs();
    }
  }

  // ── Browse ───────────────────────────────────────────────────────────────

  Future<void> _loadBrowse() async {
    final sftp = _sftp;
    final cwd = _cwd;
    if (sftp == null || cwd == null) {
      return;
    }
    setState(() {
      _browseBusy = true;
      _browseError = null;
    });
    try {
      final entries = await sftp.list(cwd);
      if (!mounted || _cwd != cwd) {
        return;
      }
      final sorted = [...entries]..sort(_compareEntries);
      setState(() {
        _entries = sorted;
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

  int _compareEntries(SftpEntry a, SftpEntry b) {
    if (a.isDirectory != b.isDirectory) {
      return a.isDirectory ? -1 : 1;
    }
    return a.name.toLowerCase().compareTo(b.name.toLowerCase());
  }

  Future<void> _navigate(String path) async {
    setState(() {
      _cwd = path;
      _entries = null;
      _browseError = null;
    });
    await _loadBrowse();
  }

  Future<void> _openEntry(SftpEntry entry) async {
    if (entry.isDirectory) {
      await _navigate(entry.path);
      return;
    }
    final sftp = _sftp;
    if (entry.isSymlink && sftp != null && await _isDirectory(sftp, entry.path)) {
      await _navigate(entry.path);
      return;
    }
    setState(() => _viewing = entry.path);
  }

  // ── Changes ──────────────────────────────────────────────────────────────

  Future<void> _loadChanges() async {
    final cwd = _cwd;
    if (cwd == null) {
      return;
    }
    setState(() {
      _changesBusy = true;
      _changesEmpty = null;
    });
    try {
      final result = await widget.session.exec(statusCmd(cwd));
      if (!mounted) {
        return;
      }
      final parsed = parseStatus(result.stdout);
      if (parsed == null || parsed.repo.isEmpty || result.exitCode != 0) {
        setState(() {
          _changesEmpty = _repoMessage(result);
          _repo = null;
          _branch = null;
          _groups = null;
          _changesBusy = false;
        });
        return;
      }
      setState(() {
        _repo = parsed.repo;
        _branch = parseBranch(parsed.status);
        _groups = groupChanges(parseChanges(parsed.status));
        _changesEmpty = null;
        _changesBusy = false;
      });
    } on Object {
      if (!mounted) {
        return;
      }
      setState(() {
        _changesEmpty = 'Git is unavailable on this node';
        _repo = null;
        _branch = null;
        _groups = null;
        _changesBusy = false;
      });
    }
  }

  String _repoMessage(ExecOutput result) {
    final stderr = result.stderr.toLowerCase();
    if (stderr.contains('not found') || stderr.contains('no such file')) {
      return 'Git is unavailable on this node';
    }
    return 'Not a git repository';
  }

  Future<void> _openChange(GitChange change, bool staged) async {
    if (change.x == '?' && change.y == '?') {
      final root = _repo ?? _cwd;
      if (root != null) {
        setState(() => _viewing = _joinPath(root, change.path));
      }
      return;
    }
    final repo = _repo ?? _cwd;
    if (repo == null) {
      return;
    }
    try {
      final result = await widget.session.exec(
        diffCmd(repo, change, staged: staged),
      );
      if (!mounted) {
        return;
      }
      setState(() {
        _diffPath = _joinPath(repo, change.path);
        _diffText = result.stdout.isEmpty ? '(no changes)' : result.stdout;
      });
    } catch (error) {
      if (!mounted) {
        return;
      }
      setState(() {
        _diffPath = _joinPath(repo, change.path);
        _diffText = '$error';
      });
    }
  }

  // ── Docs ─────────────────────────────────────────────────────────────────

  Future<void> _loadDocs() async {
    final sftp = _sftp;
    final cwd = _cwd;
    if (sftp == null || cwd == null) {
      return;
    }
    setState(() => _docsBusy = true);
    final docs = <_DocEntry>[];
    final seen = <String>{};
    await _collectDocs(sftp, cwd, docs, seen);
    await _collectDocs(sftp, _joinPath(cwd, 'docs'), docs, seen);
    if (docs.length < _docsLimit && widget.session.isConnected) {
      try {
        final result = await widget.session.exec(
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
            final path = _joinPath(cwd, rel);
            if (seen.add(path)) {
              docs.add(
                _DocEntry(path: path, name: _baseName(path), dir: _dirName(path)),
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
    if (!mounted) {
      return;
    }
    setState(() {
      _docs = docs;
      _docsBusy = false;
    });
  }

  Future<void> _collectDocs(
    SftpSession sftp,
    String dir,
    List<_DocEntry> docs,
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
          _DocEntry(
            path: entry.path,
            name: entry.name,
            dir: _dirName(entry.path),
          ),
        );
      }
      if (docs.length >= _docsLimit) {
        return;
      }
    }
  }

  bool _isDocName(String name) {
    final dot = name.lastIndexOf('.');
    if (dot <= 0) {
      return false;
    }
    return const {'md', 'mdx', 'txt', 'rst', 'adoc'}.contains(
      name.substring(dot + 1).toLowerCase(),
    );
  }

  // ── Actions ──────────────────────────────────────────────────────────────

  void _selectTab(TerminalFilesTab tab) {
    if (tab == _tab) {
      return;
    }
    setState(() => _tab = tab);
    unawaited(_reload());
  }

  void _refresh() {
    setState(() {
      _entries = null;
      _browseError = null;
      _repo = null;
      _branch = null;
      _groups = null;
      _changesEmpty = null;
      _docs = const [];
    });
    unawaited(_reload());
  }

  void _insertPath(String path) {
    widget.session.sendText('${shellQuote(path)} ');
    Navigator.maybeOf(context)?.maybePop();
  }

  void _close() => Navigator.maybeOf(context)?.maybePop();

  // ── Build ────────────────────────────────────────────────────────────────

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    if (_diffText != null) {
      final path = _diffPath ?? '';
      return TerminalDiffView(
        path: path,
        name: _baseName(path),
        subtitle: _tilde(_dirName(path)),
        text: _diffText!,
        palette: palette,
        brightness: brightness,
        onBack: () => setState(() {
          _diffText = null;
          _diffPath = null;
        }),
        onInsert: _insertPath,
      );
    }
    final viewing = _viewing;
    final sftp = _sftp;
    if (viewing != null && sftp != null) {
      return TerminalFileViewer(
        sftp: sftp,
        path: viewing,
        name: _baseName(viewing),
        subtitle: _tilde(_dirName(viewing)),
        palette: palette,
        brightness: brightness,
        onBack: () => setState(() => _viewing = null),
        onInsert: _insertPath,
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
          IconButton(
            tooltip: 'Refresh',
            color: foreground,
            visualDensity: VisualDensity.compact,
            icon: const Icon(Icons.refresh_rounded),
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

  Widget _body(BuildContext context) {
    if (_fatalError != null) {
      return _emptyState(Icons.folder_off_rounded, _fatalError!);
    }
    if (!_ready || _cwd == null) {
      return const Center(child: CircularProgressIndicator());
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
            onTap: cwd == '/' ? null : () => unawaited(_navigate(_parentPath(cwd))),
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
      return const Center(child: CircularProgressIndicator());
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
    if (_changesBusy) {
      return const Center(child: CircularProgressIndicator());
    }
    final empty = _changesEmpty;
    if (empty != null) {
      return _emptyState(Icons.account_tree_outlined, empty);
    }
    final groups = _groups;
    if (groups == null) {
      return _emptyState(Icons.account_tree_outlined, 'Not a git repository');
    }
    final total =
        groups.staged.length + groups.changes.length + groups.untracked.length;
    return Column(
      children: [
        _branchHeader(context),
        Expanded(
          child: total == 0
              ? _emptyState(Icons.check_circle_outline_rounded, 'Working tree clean')
              : _changesList(context, groups),
        ),
      ],
    );
  }

  Widget _branchHeader(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final branch = _branch;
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
              _tilde(_repo ?? _cwd ?? ''),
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
    final dir = _dirName(change.path);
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
        _baseName(change.path),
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
    if (_docsBusy) {
      return const Center(child: CircularProgressIndicator());
    }
    if (_docs.isEmpty) {
      return _emptyState(Icons.description_outlined, 'No documents found');
    }
    return ListView.builder(
      controller: _scroll,
      itemCount: _docs.length,
      itemBuilder: (context, index) => _docRow(context, _docs[index]),
    );
  }

  Widget _docRow(BuildContext context, _DocEntry doc) {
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

  // ── Path helpers ─────────────────────────────────────────────────────────

  String _baseName(String path) {
    if (path.isEmpty) {
      return path;
    }
    var trimmed = path;
    while (trimmed.length > 1 && trimmed.endsWith('/')) {
      trimmed = trimmed.substring(0, trimmed.length - 1);
    }
    if (trimmed == '/') {
      return '/';
    }
    final slash = trimmed.lastIndexOf('/');
    return slash == -1 ? trimmed : trimmed.substring(slash + 1);
  }

  String _dirName(String path) {
    final slash = path.lastIndexOf('/');
    if (slash < 0) {
      return '';
    }
    if (slash == 0) {
      return '/';
    }
    return path.substring(0, slash);
  }

  String _joinPath(String parent, String name) {
    if (parent.isEmpty || parent == '/') {
      return '/$name';
    }
    final base = parent.endsWith('/')
        ? parent.substring(0, parent.length - 1)
        : parent;
    return '$base/$name';
  }

  String _parentPath(String path) {
    if (path == '/') {
      return '/';
    }
    var trimmed = path;
    while (trimmed.length > 1 && trimmed.endsWith('/')) {
      trimmed = trimmed.substring(0, trimmed.length - 1);
    }
    final slash = trimmed.lastIndexOf('/');
    if (slash <= 0) {
      return '/';
    }
    return trimmed.substring(0, slash);
  }

  String _tilde(String path) {
    final home = _home;
    if (home == null || home.isEmpty || home == '/') {
      return path;
    }
    if (path == home) {
      return '~';
    }
    if (path.startsWith('$home/')) {
      return '~${path.substring(home.length)}';
    }
    return path;
  }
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
