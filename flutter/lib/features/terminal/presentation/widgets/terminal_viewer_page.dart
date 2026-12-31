import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_prompt_delivery.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer_parts.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_docs_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_float_route.dart';

mixin _TerminalViewerSessionMixin<T extends StatefulWidget> on State<T> {
  String? _home;
  bool _wasConnected = false;
  bool _wasLinkReconnecting = false;

  TerminalSessionController get viewerSession;
  ValueChanged<String>? get viewerOnInsertPath;
  TerminalViewerSendCommentsCallback? get viewerOnSendComments;

  void onViewerSessionRecovered();

  @override
  void initState() {
    super.initState();
    _attachViewerSession();
  }

  @override
  void dispose() {
    viewerSession.removeListener(_onSessionChanged);
    super.dispose();
  }

  void _attachViewerSession() {
    final session = viewerSession;
    _home = session.filesCache.peekHome;
    _wasConnected = session.isConnected;
    _wasLinkReconnecting = session.linkReconnecting;
    session.addListener(_onSessionChanged);
  }

  bool _syncViewerSession(TerminalSessionController oldSession) {
    if (oldSession == viewerSession) {
      return false;
    }
    oldSession.removeListener(_onSessionChanged);
    _attachViewerSession();
    return true;
  }

  void _onSessionChanged() {
    final session = viewerSession;
    final connected = session.isConnected;
    final reconnected = connected && !_wasConnected;
    final linkReconnecting = session.linkReconnecting;
    final linkChanged = linkReconnecting != _wasLinkReconnecting;
    final linkRecovered =
        connected && _wasLinkReconnecting && !linkReconnecting;
    _wasConnected = connected;
    _wasLinkReconnecting = linkReconnecting;
    if (linkChanged && mounted) {
      setState(() {});
    }
    if (reconnected || linkRecovered) {
      onViewerSessionRecovered();
    }
  }

  void _pop({bool inserted = false}) {
    Navigator.maybeOf(context)?.maybePop(inserted);
  }

  void _insertPath(String path) {
    final quoted = isWindowsPlatform(viewerSession.host.platform)
        ? windowsShellQuotePath(path)
        : shellQuote(path);
    final onInsertPath = viewerOnInsertPath;
    if (onInsertPath != null) {
      onInsertPath(quoted);
    } else {
      viewerSession.sendText('$quoted ');
    }
    _pop(inserted: true);
  }

  Future<bool> _sendComments(String prompt, int commentCount) async {
    final onSendComments = viewerOnSendComments;
    final bool sent;
    if (onSendComments != null) {
      sent = await onSendComments(prompt, commentCount);
    } else {
      // Do not pass shouldSubmitEnter: () => mounted because _pop runs right
      // after sending; rely on sendTerminalLineWithDelayedEnter's isConnected
      // check for the 120ms delayed Enter.
      sendTerminalLineWithDelayedEnter(viewerSession, prompt);
      sent = true;
    }
    if (sent && mounted) {
      _pop(inserted: true);
    }
    return sent;
  }
}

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

class _TerminalFileViewerPageState extends State<TerminalFileViewerPage>
    with _TerminalViewerSessionMixin<TerminalFileViewerPage> {
  SftpSession? _sftp;
  String? _fatalError;
  bool _initializing = false;
  bool _pendingReinit = false;

  @override
  TerminalSessionController get viewerSession => widget.session;
  @override
  ValueChanged<String>? get viewerOnInsertPath => widget.onInsertPath;
  @override
  TerminalViewerSendCommentsCallback? get viewerOnSendComments =>
      widget.onSendComments;

  bool get _hasCachedContent {
    final item = widget.initialFloatingItem;
    if (item == null) {
      return false;
    }
    return item.cachedText != null ||
        item.cachedImageBytes != null ||
        (item.cachedVideoPath != null &&
            File(item.cachedVideoPath!).existsSync());
  }

  @override
  void initState() {
    super.initState();
    _sftp = widget.session.filesCache.peekSftp;
    unawaited(_init());
  }

  @override
  void didUpdateWidget(covariant TerminalFileViewerPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (_syncViewerSession(oldWidget.session)) {
      _sftp = widget.session.filesCache.peekSftp;
      _fatalError = null;
      unawaited(_init());
    }
  }

  @override
  void onViewerSessionRecovered() {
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
      return Material(
        color: palette.panelFor(brightness),
        child: SafeArea(
          child: Column(
            children: [
              TerminalViewerHeader(
                name: baseName(widget.path),
                subtitle: subtitle,
                palette: palette,
                brightness: brightness,
                onBack: _pop,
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

    final isWindows = isWindowsPlatform(widget.session.host.platform);
    final restore = widget.initialFloatingItem;
    return TerminalFileViewer(
      sftp: _sftp,
      file: TerminalFileViewerTarget(
        path: widget.path,
        displayPath: formatRemotePathForAgentPrompt(
          widget.path,
          isWindows: isWindows,
          home: _home,
        ),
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
  final normalizedPath = normalizeFolderPath(path);
  final normalizedRepo = normalizeFolderPath(repo);
  final effectivePath = normalizedPath.isNotEmpty ? normalizedPath : path;
  final effectiveRepo = normalizedRepo.isNotEmpty
      ? normalizedRepo
      : (repo.endsWith('/') && repo.length > 1
            ? repo.substring(0, repo.length - 1)
            : repo);
  if (effectiveRepo == '/') {
    return effectivePath.startsWith('/')
        ? effectivePath.substring(1)
        : effectivePath;
  }
  final prefix = effectiveRepo.endsWith('/')
      ? effectiveRepo
      : '$effectiveRepo/';
  if (effectivePath.startsWith(prefix)) {
    return effectivePath.substring(prefix.length);
  }
  return effectivePath;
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

class _TerminalDiffViewerPageState extends State<TerminalDiffViewerPage>
    with _TerminalViewerSessionMixin<TerminalDiffViewerPage> {
  String? _diffText;
  int _loadGeneration = 0;

  @override
  TerminalSessionController get viewerSession => widget.session;
  @override
  ValueChanged<String>? get viewerOnInsertPath => widget.onInsertPath;
  @override
  TerminalViewerSendCommentsCallback? get viewerOnSendComments =>
      widget.onSendComments;

  @override
  void initState() {
    super.initState();
    _diffText = widget.initialFloatingItem?.cachedText;
    unawaited(_resolveHome());
    unawaited(_loadDiff(silent: _diffText != null));
  }

  @override
  void didUpdateWidget(covariant TerminalDiffViewerPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    final sessionChanged = _syncViewerSession(oldWidget.session);
    final targetChanged =
        oldWidget.path != widget.path ||
        oldWidget.repo != widget.repo ||
        oldWidget.relativePath != widget.relativePath ||
        oldWidget.staged != widget.staged;
    if (targetChanged) {
      _diffText = widget.initialFloatingItem?.cachedText;
    }
    if (sessionChanged) {
      unawaited(_resolveHome());
    }
    if (sessionChanged || targetChanged) {
      unawaited(_loadDiff(silent: _diffText != null));
    }
  }

  @override
  void onViewerSessionRecovered() {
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
    final isWindows = isWindowsPlatform(widget.session.host.platform);
    final rawDisplayPath = widget.relativePath.isNotEmpty
        ? widget.relativePath
        : widget.path;
    final restore = widget.initialFloatingItem;
    return TerminalDiffView(
      path: widget.path,
      displayPath: formatRemotePathForAgentPrompt(
        rawDisplayPath,
        isWindows: isWindows,
        home: _home,
      ),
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
