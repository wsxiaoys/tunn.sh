import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_docs_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_float_route.dart';

/// Opens [TerminalFileViewerPage] as a standalone full-screen route.
///
/// Returns `true` if the user tapped **Insert path** (so a caller like
/// `TerminalFilesPanel` can also dismiss itself to return to the terminal), or
/// `false` if the user navigated back or minimized the viewer to a floating
/// window.
Future<bool> showTerminalFileViewer({
  required BuildContext context,
  required TerminalSessionController session,
  required AppPalette palette,
  required Brightness brightness,
  required String path,
  TerminalFloatingItem? initialFloatingItem,
  ValueChanged<String>? onOpenLink,
  ValueChanged<String>? onInsertPath,
  FutureOr<bool> Function(String prompt, int commentCount)? onSendComments,
  ValueChanged<List<TerminalInlineComment>>? onCommentsChanged,
  ValueChanged<TerminalFloatingItem>? onFloatItem,
  Alignment Function()? floatTargetAlignment,
  bool expandFromFloat = false,
}) async {
  final result = await Navigator.of(context).push<bool>(
    TerminalFloatablePageRoute<bool>(
      floatTargetAlignment: floatTargetAlignment,
      expandFromFloat: expandFromFloat,
      builder: (_) => TerminalFileViewerPage(
        session: session,
        palette: palette,
        brightness: brightness,
        path: path,
        initialFloatingItem: initialFloatingItem,
        onOpenLink: onOpenLink,
        onInsertPath: onInsertPath,
        onSendComments: onSendComments,
        onCommentsChanged: onCommentsChanged,
        onFloatItem: onFloatItem,
      ),
    ),
  );
  return result ?? false;
}

/// Standalone full-screen route hosting [TerminalFileViewer].
///
/// Reads SFTP and home directly from [TerminalSessionController.filesCache] and
/// listens to [session] for reconnect healing and `linkReconnecting` status.
class TerminalFileViewerPage extends StatefulWidget {
  const TerminalFileViewerPage({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.path,
    this.initialFloatingItem,
    this.onOpenLink,
    this.onInsertPath,
    this.onSendComments,
    this.onCommentsChanged,
    this.onFloatItem,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final String path;
  final TerminalFloatingItem? initialFloatingItem;
  final ValueChanged<String>? onOpenLink;
  final ValueChanged<String>? onInsertPath;
  final FutureOr<bool> Function(String prompt, int commentCount)?
  onSendComments;
  final ValueChanged<List<TerminalInlineComment>>? onCommentsChanged;
  final ValueChanged<TerminalFloatingItem>? onFloatItem;

  @override
  State<TerminalFileViewerPage> createState() => _TerminalFileViewerPageState();
}

class _TerminalFileViewerPageState extends State<TerminalFileViewerPage> {
  SftpSession? _sftp;
  String? _home;
  String? _fatalError;
  bool _initializing = false;
  bool _pendingReinit = false;
  bool _wasConnected = false;
  bool _wasLinkReconnecting = false;

  bool get _hasCachedContent {
    final item = widget.initialFloatingItem;
    if (item == null) {
      return false;
    }
    return item.cachedText != null ||
        item.cachedImageBytes != null ||
        (item.cachedVideoPath != null && File(item.cachedVideoPath!).existsSync());
  }

  @override
  void initState() {
    super.initState();
    _sftp = widget.session.filesCache.peekSftp;
    _home = widget.session.filesCache.peekHome;
    _wasConnected = widget.session.isConnected;
    _wasLinkReconnecting = widget.session.linkReconnecting;
    widget.session.addListener(_onSessionChanged);
    unawaited(_init());
  }

  @override
  void didUpdateWidget(covariant TerminalFileViewerPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.session != widget.session) {
      oldWidget.session.removeListener(_onSessionChanged);
      _sftp = widget.session.filesCache.peekSftp;
      _home = widget.session.filesCache.peekHome;
      _fatalError = null;
      _wasConnected = widget.session.isConnected;
      _wasLinkReconnecting = widget.session.linkReconnecting;
      widget.session.addListener(_onSessionChanged);
      unawaited(_init());
    }
  }

  @override
  void dispose() {
    widget.session.removeListener(_onSessionChanged);
    super.dispose();
  }

  void _onSessionChanged() {
    final connected = widget.session.isConnected;
    final reconnected = connected && !_wasConnected;
    final linkReconnecting = widget.session.linkReconnecting;
    final linkChanged = linkReconnecting != _wasLinkReconnecting;
    final linkRecovered =
        connected && _wasLinkReconnecting && !linkReconnecting;
    _wasConnected = connected;
    _wasLinkReconnecting = linkReconnecting;
    if (linkChanged && mounted) {
      setState(() {});
    }
    if (!reconnected && !linkRecovered) {
      return;
    }
    if (_fatalError != null && mounted) {
      setState(() => _fatalError = null);
    }
    unawaited(_init());
  }

  Future<void> _init() async {
    if (_initializing) {
      _pendingReinit = true;
      return;
    }
    _initializing = true;
    try {
      final home = await widget.session.filesCache.resolveHome();
      final sftp = await widget.session.filesCache.sharedSftp();
      if (!mounted) {
        return;
      }
      setState(() {
        _home = home;
        _sftp = sftp;
        _fatalError = null;
      });
    } catch (error) {
      if (!mounted) {
        return;
      }
      if (!_hasCachedContent) {
        setState(() => _fatalError = '$error');
      }
    } finally {
      _initializing = false;
      if (_pendingReinit && mounted) {
        _pendingReinit = false;
        if (_fatalError != null) {
          setState(() => _fatalError = null);
        }
        unawaited(_init());
      }
    }
  }

  void _pop({bool inserted = false}) {
    Navigator.maybeOf(context)?.maybePop(inserted);
  }

  void _insertPath(String path) {
    final quoted = shellQuote(path);
    final onInsertPath = widget.onInsertPath;
    if (onInsertPath != null) {
      onInsertPath(quoted);
    } else {
      widget.session.sendText('$quoted ');
    }
    _pop(inserted: true);
  }

  Future<bool> _sendComments(String prompt, int commentCount) async {
    final onSendComments = widget.onSendComments;
    final bool sent;
    if (onSendComments != null) {
      sent = await onSendComments(prompt, commentCount);
    } else {
      widget.session.sendText(prompt);
      sent = true;
    }
    if (sent && mounted) {
      _pop(inserted: true);
    }
    return sent;
  }

  void _floatFile(TerminalFileViewerSnapshot snapshot) {
    final onFloatItem = widget.onFloatItem;
    if (onFloatItem == null) {
      return;
    }
    onFloatItem(
      TerminalFloatingItem(
        id: TerminalFloatingItem.idFor(widget.path),
        nodeId: widget.session.host.id,
        path: widget.path,
        title: baseName(widget.path),
        subtitle: tildePath(dirName(widget.path), _home ?? ''),
        scrollOffset: snapshot.scrollOffset,
        showSource: snapshot.showSource,
        cachedText: snapshot.cachedText,
        cachedImageBytes: snapshot.cachedImageBytes,
        cachedVideoPath: snapshot.cachedVideoPath,
        cachedTruncated: snapshot.cachedTruncated,
        cachedSize: snapshot.cachedSize,
        comments: snapshot.comments,
        floatedAt: DateTime.now(),
      ),
    );
    TerminalFloatablePageRoute.popAsFloat<bool>(context, result: false);
  }

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final subtitle = tildePath(dirName(widget.path), _home ?? '');
    if (_fatalError != null && !_hasCachedContent) {
      final foreground = palette.foregroundFor(brightness);
      return Material(
        color: palette.panelFor(brightness),
        child: SafeArea(
          child: Column(
            children: [
              Container(
                padding: const EdgeInsets.fromLTRB(4, 6, 4, 6),
                decoration: BoxDecoration(
                  border: Border(
                    bottom: BorderSide(color: palette.hairlineFor(brightness)),
                  ),
                ),
                child: Row(
                  children: [
                    IconButton(
                      tooltip: 'Back',
                      color: foreground,
                      visualDensity: VisualDensity.compact,
                      icon: const Icon(Icons.arrow_back_rounded),
                      onPressed: _pop,
                    ),
                    Expanded(
                      child: Column(
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Text(
                            baseName(widget.path),
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TextStyle(
                              color: foreground,
                              fontWeight: FontWeight.w700,
                              fontSize: 14,
                            ),
                          ),
                          Text(
                            subtitle,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TextStyle(
                              color: palette.mutedForegroundFor(brightness),
                              fontSize: 11,
                            ),
                          ),
                        ],
                      ),
                    ),
                  ],
                ),
              ),
              Expanded(
                child: TerminalFilesEmptyState(
                  icon: Icons.folder_off_rounded,
                  message: _fatalError!,
                  palette: palette,
                  brightness: brightness,
                ),
              ),
            ],
          ),
        ),
      );
    }

    final restore = widget.initialFloatingItem;
    return TerminalFileViewer(
      sftp: _sftp,
      file: TerminalFileViewerTarget(
        path: widget.path,
        displayPath: tildePath(widget.path, _home ?? ''),
        name: baseName(widget.path),
        subtitle: subtitle,
      ),
      palette: palette,
      brightness: brightness,
      actions: TerminalFileViewerActions(
        onBack: _pop,
        onInsert: _insertPath,
        onOpenLink: widget.onOpenLink,
        onMinimize: widget.onFloatItem != null ? _floatFile : null,
      ),
      comments: TerminalFileViewerCommentsConfig(
        onSendComments: _sendComments,
        onCommentsChanged: widget.onCommentsChanged,
      ),
      initialSnapshot: restore == null
          ? null
          : TerminalFileViewerSnapshot(
              scrollOffset: restore.scrollOffset,
              showSource: restore.showSource,
              cachedText: restore.cachedText,
              cachedImageBytes: restore.cachedImageBytes,
              cachedVideoPath: restore.cachedVideoPath,
              cachedTruncated: restore.cachedTruncated,
              cachedSize: restore.cachedSize,
              comments: restore.comments,
            ),
      linkReconnecting: widget.session.linkReconnecting,
    );
  }
}

/// Opens [TerminalDiffViewerPage] as a standalone full-screen route.
///
/// Returns `true` if the user tapped **Insert path**, or `false` if the user
/// navigated back or minimized the diff to a floating window.
Future<bool> showTerminalDiffViewer({
  required BuildContext context,
  required TerminalSessionController session,
  required AppPalette palette,
  required Brightness brightness,
  required String path,
  required String repo,
  String? relativePath,
  bool staged = false,
  TerminalFloatingItem? initialFloatingItem,
  ValueChanged<String>? onInsertPath,
  FutureOr<bool> Function(String prompt, int commentCount)? onSendComments,
  ValueChanged<List<TerminalInlineComment>>? onCommentsChanged,
  ValueChanged<TerminalFloatingItem>? onFloatItem,
  Alignment Function()? floatTargetAlignment,
  bool expandFromFloat = false,
}) async {
  final resolvedRelative =
      relativePath ?? _relativePathFromRepo(path: path, repo: repo);
  final result = await Navigator.of(context).push<bool>(
    TerminalFloatablePageRoute<bool>(
      floatTargetAlignment: floatTargetAlignment,
      expandFromFloat: expandFromFloat,
      builder: (_) => TerminalDiffViewerPage(
        session: session,
        palette: palette,
        brightness: brightness,
        path: path,
        repo: repo,
        relativePath: resolvedRelative,
        staged: staged,
        initialFloatingItem: initialFloatingItem,
        onInsertPath: onInsertPath,
        onSendComments: onSendComments,
        onCommentsChanged: onCommentsChanged,
        onFloatItem: onFloatItem,
      ),
    ),
  );
  return result ?? false;
}

String _relativePathFromRepo({required String path, required String repo}) {
  final normalizedRepo = repo.endsWith('/') && repo.length > 1
      ? repo.substring(0, repo.length - 1)
      : repo;
  if (normalizedRepo == '/') {
    return path.startsWith('/') ? path.substring(1) : path;
  }
  final prefix = '$normalizedRepo/';
  if (path.startsWith(prefix)) {
    return path.substring(prefix.length);
  }
  return path;
}

/// Standalone full-screen route hosting [TerminalDiffView].
///
/// Loads and refreshes `git diff` via [TerminalSessionController.filesCache],
/// supports instant restore from [initialFloatingItem], and listens to
/// [session] for reconnect healing and `linkReconnecting` status.
class TerminalDiffViewerPage extends StatefulWidget {
  const TerminalDiffViewerPage({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.path,
    required this.repo,
    required this.relativePath,
    this.staged = false,
    this.initialFloatingItem,
    this.onInsertPath,
    this.onSendComments,
    this.onCommentsChanged,
    this.onFloatItem,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final String path;
  final String repo;
  final String relativePath;
  final bool staged;
  final TerminalFloatingItem? initialFloatingItem;
  final ValueChanged<String>? onInsertPath;
  final FutureOr<bool> Function(String prompt, int commentCount)?
  onSendComments;
  final ValueChanged<List<TerminalInlineComment>>? onCommentsChanged;
  final ValueChanged<TerminalFloatingItem>? onFloatItem;

  @override
  State<TerminalDiffViewerPage> createState() => _TerminalDiffViewerPageState();
}

class _TerminalDiffViewerPageState extends State<TerminalDiffViewerPage> {
  String? _home;
  String? _diffText;
  int _loadGeneration = 0;
  bool _wasConnected = false;
  bool _wasLinkReconnecting = false;

  @override
  void initState() {
    super.initState();
    _home = widget.session.filesCache.peekHome;
    _diffText = widget.initialFloatingItem?.cachedText;
    _wasConnected = widget.session.isConnected;
    _wasLinkReconnecting = widget.session.linkReconnecting;
    widget.session.addListener(_onSessionChanged);
    unawaited(_resolveHome());
    unawaited(_loadDiff(silent: _diffText != null));
  }

  @override
  void didUpdateWidget(covariant TerminalDiffViewerPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.session != widget.session) {
      oldWidget.session.removeListener(_onSessionChanged);
      _home = widget.session.filesCache.peekHome;
      _wasConnected = widget.session.isConnected;
      _wasLinkReconnecting = widget.session.linkReconnecting;
      widget.session.addListener(_onSessionChanged);
      unawaited(_resolveHome());
      unawaited(_loadDiff(silent: _diffText != null));
    }
  }

  @override
  void dispose() {
    widget.session.removeListener(_onSessionChanged);
    super.dispose();
  }

  void _onSessionChanged() {
    final connected = widget.session.isConnected;
    final reconnected = connected && !_wasConnected;
    final linkReconnecting = widget.session.linkReconnecting;
    final linkChanged = linkReconnecting != _wasLinkReconnecting;
    final linkRecovered =
        connected && _wasLinkReconnecting && !linkReconnecting;
    _wasConnected = connected;
    _wasLinkReconnecting = linkReconnecting;
    if (linkChanged && mounted) {
      setState(() {});
    }
    if (!reconnected && !linkRecovered) {
      return;
    }
    unawaited(_resolveHome());
    unawaited(_loadDiff(silent: _diffText != null));
  }

  Future<void> _resolveHome() async {
    if (_home != null) {
      return;
    }
    try {
      final home = await widget.session.filesCache.resolveHome();
      if (mounted && _home != home) {
        setState(() => _home = home);
      }
    } catch (_) {
      // Home shortening is best-effort; diff loading is independent of SFTP.
    }
  }

  Future<void> _loadDiff({required bool silent}) async {
    final generation = ++_loadGeneration;
    if (!silent && _diffText != null && mounted) {
      setState(() => _diffText = null);
    }
    try {
      final text = await widget.session.filesCache.diff(
        widget.repo,
        widget.relativePath,
        staged: widget.staged,
      );
      if (!mounted || generation != _loadGeneration) {
        return;
      }
      setState(() => _diffText = text);
    } catch (error) {
      if (!mounted || generation != _loadGeneration) {
        return;
      }
      if (silent && _diffText != null) {
        // Keep the already-rendered cached diff visible on silent refresh
        // failure.
        return;
      }
      setState(() => _diffText = '$error');
    }
  }

  String get _subtitle {
    final dir = tildePath(dirName(widget.path), _home ?? '');
    final prefix = widget.staged ? 'Staged' : 'Diff';
    return dir.isEmpty ? prefix : '$prefix · $dir';
  }

  void _pop({bool inserted = false}) {
    Navigator.maybeOf(context)?.maybePop(inserted);
  }

  void _insertPath(String path) {
    final quoted = shellQuote(path);
    final onInsertPath = widget.onInsertPath;
    if (onInsertPath != null) {
      onInsertPath(quoted);
    } else {
      widget.session.sendText('$quoted ');
    }
    _pop(inserted: true);
  }

  Future<bool> _sendComments(String prompt, int commentCount) async {
    final onSendComments = widget.onSendComments;
    final bool sent;
    if (onSendComments != null) {
      sent = await onSendComments(prompt, commentCount);
    } else {
      widget.session.sendText(prompt);
      sent = true;
    }
    if (sent && mounted) {
      _pop(inserted: true);
    }
    return sent;
  }

  void _floatDiff(TerminalDiffViewerSnapshot snapshot) {
    final onFloatItem = widget.onFloatItem;
    if (onFloatItem == null) {
      return;
    }
    onFloatItem(
      TerminalFloatingItem(
        id: TerminalFloatingItem.idForDiff(widget.path, staged: widget.staged),
        nodeId: widget.session.host.id,
        path: widget.path,
        title: baseName(widget.path),
        subtitle: _subtitle,
        kind: TerminalFloatingItemKind.diff,
        diffRepo: widget.repo,
        diffStaged: widget.staged,
        scrollOffset: snapshot.scrollOffset,
        cachedText: snapshot.cachedText,
        comments: snapshot.comments,
        floatedAt: DateTime.now(),
      ),
    );
    TerminalFloatablePageRoute.popAsFloat<bool>(context, result: false);
  }

  @override
  Widget build(BuildContext context) {
    final restore = widget.initialFloatingItem;
    return TerminalDiffView(
      path: widget.path,
      displayPath: widget.relativePath.isNotEmpty
          ? widget.relativePath
          : widget.path,
      name: baseName(widget.path),
      subtitle: _subtitle,
      staged: widget.staged,
      text: _diffText,
      palette: widget.palette,
      brightness: widget.brightness,
      onBack: _pop,
      onInsert: _insertPath,
      linkReconnecting: widget.session.linkReconnecting,
      initialScrollOffset: restore?.scrollOffset ?? 0,
      initialComments: restore?.comments ?? const <TerminalInlineComment>[],
      onSendComments: _sendComments,
      onCommentsChanged: widget.onCommentsChanged,
      onMinimize: widget.onFloatItem != null ? _floatDiff : null,
    );
  }
}
