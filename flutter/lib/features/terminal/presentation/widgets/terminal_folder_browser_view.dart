import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

/// The in-sheet folder browser view.
const terminalFolderBrowserViewKey = Key('terminalFolderBrowserView');

/// Back button returning from the folder browser to the New tab view.
const terminalFolderBrowserBackKey = Key('terminalFolderBrowserBack');

/// Home button jumping the folder browser to the node's home directory.
const terminalFolderBrowserHomeKey = Key('terminalFolderBrowserHome');

/// Toggles the inline new-folder input inside the folder browser.
const terminalFolderBrowserMkdirKey = Key('terminalFolderBrowserMkdir');

/// Text field for creating a subfolder in the folder browser.
const terminalFolderBrowserMkdirFieldKey = Key(
  'terminalFolderBrowserMkdirField',
);

/// Confirms creating the subfolder in the folder browser.
const terminalFolderBrowserMkdirConfirmKey = Key(
  'terminalFolderBrowserMkdirConfirm',
);

/// Primary CTA selecting the currently browsed folder.
const terminalFolderBrowserSelectKey = Key('terminalFolderBrowserSelect');

/// A directory row inside the folder browser.
Key terminalFolderBrowserRowKey(String path) =>
    Key('terminalFolderBrowserRow:$path');

/// The `..` parent row inside the folder browser.
const terminalFolderBrowserParentKey = Key('terminalFolderBrowserParent');

/// In-sheet directory picker backed by [TerminalSessionController.filesCache].
///
/// Renders only folders (and symlinks to folders), supports navigating up and
/// to home, toggling dotfiles, and creating a new subfolder inline without
/// stacking another modal dialog.
class TerminalFolderBrowserView extends StatefulWidget {
  const TerminalFolderBrowserView({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.onBack,
    required this.onSelect,
    this.initialPath,
    this.knownHome,
    this.wideDialog = false,
    this.onCloseDialog,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onBack;
  final ValueChanged<String> onSelect;
  final String? initialPath;
  final String? knownHome;
  final bool wideDialog;
  final VoidCallback? onCloseDialog;

  @override
  State<TerminalFolderBrowserView> createState() =>
      _TerminalFolderBrowserViewState();
}

class _TerminalFolderBrowserViewState extends State<TerminalFolderBrowserView> {
  late String _cwd;
  String? _home;
  List<SftpEntry>? _entries;
  bool _busy = false;
  String? _error;
  bool _showHidden = false;

  bool _creatingFolder = false;
  bool _mkdirBusy = false;
  String? _mkdirError;
  bool _wasLinkReconnecting = false;
  final TextEditingController _mkdirController = TextEditingController();

  TerminalFilesCache get _cache => widget.session.filesCache;

  @override
  void initState() {
    super.initState();
    _home = widget.knownHome;
    final initial = widget.initialPath == null
        ? ''
        : normalizeFolderPath(widget.initialPath!);
    _cwd = initial.isNotEmpty
        ? initial
        : ((_home != null && _home!.isNotEmpty) ? _home! : '/');
    final cached = _cache.peekEntries(_cwd);
    if (cached != null) {
      _entries = cached.entries;
    } else {
      _busy = true;
    }
    _wasLinkReconnecting = widget.session.linkReconnecting;
    widget.session.addListener(_onSessionChanged);
    unawaited(_init());
  }

  @override
  void didUpdateWidget(covariant TerminalFolderBrowserView oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.session != widget.session) {
      oldWidget.session.removeListener(_onSessionChanged);
      _wasLinkReconnecting = widget.session.linkReconnecting;
      widget.session.addListener(_onSessionChanged);
    }
  }

  @override
  void dispose() {
    widget.session.removeListener(_onSessionChanged);
    _mkdirController.dispose();
    super.dispose();
  }

  void _onSessionChanged() {
    final reconnecting = widget.session.linkReconnecting;
    if (reconnecting != _wasLinkReconnecting) {
      _wasLinkReconnecting = reconnecting;
      if (mounted) {
        setState(() {});
      }
    }
  }

  Future<void> _init() async {
    try {
      final home = await _cache.resolveHome();
      if (!mounted) {
        return;
      }
      var target = _cwd;
      if (widget.initialPath == null ||
          normalizeFolderPath(widget.initialPath!).isEmpty) {
        target = home;
      } else if (target != home &&
          _cache.peekEntries(target) == null &&
          !await _cache.isDirectory(target)) {
        target = home;
      }
      if (!mounted) {
        return;
      }
      setState(() {
        _home = home;
        _cwd = target;
      });
      await _load(target);
    } catch (error) {
      if (!mounted) {
        return;
      }
      setState(() {
        _busy = false;
        _error = '$error';
      });
    }
  }

  Future<void> _load(String path, {bool force = false}) async {
    final cached = force ? null : _cache.peekEntries(path);
    if (cached != null) {
      setState(() {
        _entries = cached.entries;
        _error = null;
        _busy = false;
      });
    } else {
      setState(() {
        _busy = true;
        _error = null;
      });
    }
    try {
      final loaded = await _cache.loadEntries(path, force: force);
      if (!mounted || _cwd != path) {
        return;
      }
      setState(() {
        _entries = loaded.entries;
        _error = null;
        _busy = false;
      });
    } catch (error) {
      if (!mounted || _cwd != path) {
        return;
      }
      setState(() {
        _entries = null;
        _error = '$error';
        _busy = false;
      });
    }
  }

  Future<void> _navigate(String path) async {
    final normalized = normalizeFolderPath(path);
    if (normalized.isEmpty) {
      return;
    }
    final cached = _cache.peekEntries(normalized);
    setState(() {
      _cwd = normalized;
      _entries = cached?.entries;
      _busy = cached == null;
      _error = null;
      _creatingFolder = false;
      _mkdirError = null;
      _mkdirController.clear();
    });
    await _load(normalized);
  }

  Future<void> _openEntry(SftpEntry entry) async {
    if (entry.isDirectory) {
      await _navigate(entry.path);
      return;
    }
    if (entry.isSymlink && await _cache.isDirectory(entry.path)) {
      await _navigate(entry.path);
    }
  }

  Future<void> _createFolder() async {
    if (_mkdirBusy) {
      return;
    }
    final name = _mkdirController.text.trim();
    if (name.isEmpty || name == '.' || name == '..' || name.contains('/')) {
      setState(() => _mkdirError = 'Enter a folder name without "/"');
      return;
    }
    final target = joinPath(_cwd, name);
    setState(() {
      _mkdirBusy = true;
      _mkdirError = null;
    });
    try {
      final sftp = await _cache.sharedSftp();
      await sftp.makeDirectory(target);
      if (!mounted) {
        return;
      }
      // Refresh the parent cache in the background without blocking or showing
      // a second loading state; the brand-new directory is already known to be
      // empty so we step straight into it cleanly.
      final parentDir = _cwd;
      unawaited(
        _cache
            .loadEntries(parentDir, force: true)
            .then<void>((_) {}, onError: (Object _) {}),
      );
      setState(() {
        _cwd = target;
        _entries = const <SftpEntry>[];
        _busy = false;
        _error = null;
        _mkdirBusy = false;
        _creatingFolder = false;
        _mkdirController.clear();
      });
    } catch (error) {
      if (!mounted) {
        return;
      }
      setState(() {
        _mkdirBusy = false;
        _mkdirError = '$error';
      });
    }
  }

  String _displayPath(String path) => tildePath(path, _home ?? '');

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final canvas = palette.canvasFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final display = _displayPath(_cwd);
    final initialLoading = _busy && _entries == null;

    return Column(
      key: terminalFolderBrowserViewKey,
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Padding(
          padding: widget.wideDialog
              ? const EdgeInsets.fromLTRB(6, 10, 8, 8)
              : const EdgeInsets.fromLTRB(8, 0, 8, 4),
          child: Row(
            children: [
              IconButton(
                key: terminalFolderBrowserBackKey,
                tooltip: 'Back',
                visualDensity: widget.wideDialog
                    ? VisualDensity.standard
                    : VisualDensity.compact,
                color: foreground,
                padding: widget.wideDialog ? EdgeInsets.zero : null,
                constraints: widget.wideDialog
                    ? const BoxConstraints.tightFor(width: 44, height: 44)
                    : null,
                icon: Icon(
                  Icons.chevron_left_rounded,
                  size: widget.wideDialog ? 20 : 22,
                ),
                onPressed: widget.onBack,
              ),
              Expanded(
                child: Text(
                  'Choose folder',
                  style: TextStyle(
                    color: foreground,
                    fontSize: widget.wideDialog ? 13.5 : 15,
                    fontWeight: widget.wideDialog
                        ? FontWeight.w700
                        : FontWeight.w800,
                    letterSpacing: widget.wideDialog ? -0.1 : null,
                  ),
                ),
              ),
              if (_home != null && _home!.isNotEmpty)
                IconButton(
                  key: terminalFolderBrowserHomeKey,
                  tooltip: 'Home',
                  visualDensity: widget.wideDialog
                      ? VisualDensity.standard
                      : VisualDensity.compact,
                  color: _cwd == _home ? foreground : muted,
                  constraints: widget.wideDialog
                      ? const BoxConstraints.tightFor(width: 44, height: 44)
                      : null,
                  icon: Icon(
                    Icons.home_outlined,
                    size: widget.wideDialog ? 18 : 20,
                  ),
                  onPressed: () => unawaited(_navigate(_home!)),
                ),
              IconButton(
                key: terminalFolderBrowserMkdirKey,
                tooltip: 'New folder',
                visualDensity: widget.wideDialog
                    ? VisualDensity.standard
                    : VisualDensity.compact,
                color: _creatingFolder ? foreground : muted,
                constraints: widget.wideDialog
                    ? const BoxConstraints.tightFor(width: 44, height: 44)
                    : null,
                icon: Icon(
                  Icons.create_new_folder_outlined,
                  size: widget.wideDialog ? 18 : 20,
                ),
                onPressed: (initialLoading || _mkdirBusy)
                    ? null
                    : () => setState(() {
                        _creatingFolder = !_creatingFolder;
                        _mkdirError = null;
                        if (!_creatingFolder) {
                          _mkdirController.clear();
                        }
                      }),
              ),
              if (widget.wideDialog && widget.onCloseDialog != null)
                IconButton(
                  key: const ValueKey('terminalTabSelectorCloseDialog'),
                  tooltip: 'Close',
                  onPressed: widget.onCloseDialog,
                  iconSize: 17,
                  color: muted,
                  padding: EdgeInsets.zero,
                  constraints: const BoxConstraints.tightFor(
                    width: 44,
                    height: 44,
                  ),
                  icon: const Icon(Icons.close_rounded),
                ),
            ],
          ),
        ),
        if (widget.wideDialog) Divider(height: 1, color: hairline),
        Padding(
          padding: const EdgeInsets.fromLTRB(20, 0, 12, 6),
          child: Row(
            children: [
              Expanded(
                child: Text(
                  display,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    color: muted,
                    fontFamily: kMonospaceFontFamily,
                    fontFamilyFallback: kMonospaceFontFallback,
                    fontSize: 12,
                  ),
                ),
              ),
              IconButton(
                tooltip: _showHidden
                    ? 'Hide hidden folders'
                    : 'Show hidden folders',
                visualDensity: VisualDensity.compact,
                color: muted,
                iconSize: 18,
                icon: Icon(
                  _showHidden
                      ? Icons.visibility_rounded
                      : Icons.visibility_off_rounded,
                ),
                onPressed: () => setState(() => _showHidden = !_showHidden),
              ),
            ],
          ),
        ),
        if (_creatingFolder) ...[
          Padding(
            padding: const EdgeInsets.fromLTRB(16, 0, 16, 8),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                Row(
                  children: [
                    Expanded(
                      child: TextField(
                        key: terminalFolderBrowserMkdirFieldKey,
                        controller: _mkdirController,
                        autofocus: true,
                        enabled: !_mkdirBusy,
                        textInputAction: TextInputAction.done,
                        onSubmitted: (_) => unawaited(_createFolder()),
                        style: TextStyle(
                          color: foreground,
                          fontSize: 13,
                          fontFamily: kMonospaceFontFamily,
                          fontFamilyFallback: kMonospaceFontFallback,
                        ),
                        decoration: InputDecoration(
                          hintText: 'New folder name',
                          hintStyle: TextStyle(color: muted, fontSize: 13),
                          isDense: true,
                          contentPadding: const EdgeInsets.symmetric(
                            horizontal: 12,
                            vertical: 10,
                          ),
                          border: OutlineInputBorder(
                            borderRadius: BorderRadius.circular(8),
                            borderSide: BorderSide(color: hairline),
                          ),
                          enabledBorder: OutlineInputBorder(
                            borderRadius: BorderRadius.circular(8),
                            borderSide: BorderSide(color: hairline),
                          ),
                          focusedBorder: OutlineInputBorder(
                            borderRadius: BorderRadius.circular(8),
                            borderSide: BorderSide(
                              color: foreground.withValues(alpha: 0.55),
                            ),
                          ),
                        ),
                      ),
                    ),
                    const SizedBox(width: 8),
                    FilledButton(
                      key: terminalFolderBrowserMkdirConfirmKey,
                      onPressed: _mkdirBusy
                          ? null
                          : () => unawaited(_createFolder()),
                      style: FilledButton.styleFrom(
                        backgroundColor: foreground,
                        foregroundColor: canvas,
                        minimumSize: const Size(0, 38),
                        padding: const EdgeInsets.symmetric(horizontal: 14),
                      ),
                      child: _mkdirBusy
                          ? const SizedBox(
                              width: 14,
                              height: 14,
                              child: CircularProgressIndicator(strokeWidth: 2),
                            )
                          : const Text('Create'),
                    ),
                  ],
                ),
                if (_mkdirError != null) ...[
                  const SizedBox(height: 4),
                  Text(
                    _mkdirError!,
                    style: TextStyle(
                      color: palette.dangerFor(brightness),
                      fontSize: 12,
                    ),
                  ),
                ],
              ],
            ),
          ),
        ],
        Divider(height: 1, color: hairline),
        Flexible(child: _buildList(context)),
        Divider(height: 1, color: hairline),
        SafeArea(
          top: false,
          child: Padding(
            padding: const EdgeInsets.fromLTRB(16, 10, 16, 10),
            child: FilledButton(
              key: terminalFolderBrowserSelectKey,
              onPressed: (_cwd.isEmpty || _mkdirBusy)
                  ? null
                  : () => widget.onSelect(_cwd),
              style: FilledButton.styleFrom(
                backgroundColor: foreground,
                foregroundColor: canvas,
                minimumSize: const Size.fromHeight(44),
                shape: RoundedRectangleBorder(
                  borderRadius: BorderRadius.circular(10),
                ),
              ),
              child: Text(
                'Use "$display"',
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                style: const TextStyle(fontWeight: FontWeight.w700),
              ),
            ),
          ),
        ),
      ],
    );
  }

  Widget _buildList(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);

    if (_busy && _entries == null) {
      final waitingOnLink = widget.session.linkReconnecting;
      return TunnSurfaceOverlay(
        loading: true,
        spinnerColor: palette.accentFor(brightness),
        title: waitingOnLink ? 'Waiting for link to reconnect…' : '',
        titleStyle: TextStyle(
          color: muted,
          fontSize: 13,
          fontWeight: FontWeight.w500,
        ),
      );
    }
    if (_error != null) {
      return Padding(
        padding: const EdgeInsets.all(20),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.folder_off_rounded, color: muted, size: 28),
            const SizedBox(height: 8),
            Text(
              _error!,
              textAlign: TextAlign.center,
              style: TextStyle(color: muted, fontSize: 13),
            ),
            const SizedBox(height: 10),
            TextButton(
              onPressed: () => unawaited(_load(_cwd, force: true)),
              child: const Text('Retry'),
            ),
          ],
        ),
      );
    }
    final dirs = <SftpEntry>[
      for (final entry in _entries ?? const <SftpEntry>[])
        if ((entry.isDirectory || entry.isSymlink) &&
            (_showHidden || !entry.name.startsWith('.')))
          entry,
    ];
    final hasParent = _cwd != '/';
    if (!hasParent && dirs.isEmpty) {
      return Padding(
        padding: const EdgeInsets.all(24),
        child: Center(
          child: Text(
            'No subfolders',
            style: TextStyle(color: muted, fontSize: 13),
          ),
        ),
      );
    }
    return ListView(
      shrinkWrap: true,
      padding: const EdgeInsets.symmetric(vertical: 4),
      children: [
        if (hasParent)
          ListTile(
            key: terminalFolderBrowserParentKey,
            dense: true,
            leading: Icon(
              Icons.subdirectory_arrow_left_rounded,
              size: 18,
              color: muted,
            ),
            title: Text(
              '..',
              style: TextStyle(
                color: foreground,
                fontFamily: kMonospaceFontFamily,
                fontFamilyFallback: kMonospaceFontFallback,
                fontSize: 13,
              ),
            ),
            onTap: () => unawaited(_navigate(parentPath(_cwd))),
          ),
        if (dirs.isEmpty)
          Padding(
            padding: const EdgeInsets.fromLTRB(20, 12, 20, 16),
            child: Text(
              'No subfolders',
              style: TextStyle(color: muted, fontSize: 13),
            ),
          )
        else
          for (final entry in dirs)
            ListTile(
              key: terminalFolderBrowserRowKey(entry.path),
              dense: true,
              leading: Icon(
                Icons.folder_rounded,
                size: 19,
                color: entry.isDirectory
                    ? foreground.withValues(alpha: 0.78)
                    : muted,
              ),
              title: Text(
                entry.name,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                style: TextStyle(color: foreground, fontSize: 14),
              ),
              trailing: Icon(
                Icons.chevron_right_rounded,
                size: 18,
                color: muted,
              ),
              onTap: () => unawaited(_openEntry(entry)),
            ),
      ],
    );
  }
}
