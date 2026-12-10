import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_panel_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_browse_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_changes_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_docs_view.dart';

export 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_browse_view.dart'
    show terminalFilesOpenTabKey;
export 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_docs_view.dart'
    show TerminalFilesTab;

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
  TerminalFloatingItem? initialFloatingItem,
  ValueChanged<String>? onOpenLink,
  ValueChanged<String>? onOpenNewTabInDirectory,
  ValueChanged<String>? onInsertPath,
  ValueChanged<TerminalFloatingItem>? onFloatItem,
}) {
  Widget buildPanel({ScrollController? scrollController}) => TerminalFilesPanel(
    session: session,
    palette: palette,
    brightness: brightness,
    initialDirectory: initialDirectory,
    initialFile: initialFile,
    initialFloatingItem: initialFloatingItem,
    scrollController: scrollController,
    onOpenLink: onOpenLink,
    onOpenNewTabInDirectory: onOpenNewTabInDirectory,
    onInsertPath: onInsertPath,
    onFloatItem: onFloatItem,
  );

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
          child: buildPanel(),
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
      builder: (context, scrollController) =>
          buildPanel(scrollController: scrollController),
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
    this.initialFloatingItem,
    this.scrollController,
    this.onOpenLink,
    this.onOpenNewTabInDirectory,
    this.onInsertPath,
    this.onFloatItem,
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

  /// Optional floated item to restore immediately with cached content, scroll
  /// position, and background refresh.
  final TerminalFloatingItem? initialFloatingItem;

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

  /// Minimizes the active file viewer into an edge-docked floating window and
  /// closes the panel.
  final ValueChanged<TerminalFloatingItem>? onFloatItem;

  @override
  State<TerminalFilesPanel> createState() => _TerminalFilesPanelState();
}

class _TerminalFilesPanelState extends State<TerminalFilesPanel> {
  late final TerminalFilesPanelController _ctrl;
  ScrollController? _ownScroll;
  TerminalFloatingItem? _pendingRestore;

  ScrollController get _scroll =>
      widget.scrollController ?? (_ownScroll ??= ScrollController());

  @override
  void initState() {
    super.initState();
    _pendingRestore = widget.initialFloatingItem;
    _ctrl = TerminalFilesPanelController(
      session: widget.session,
      initialTab: widget.initialTab,
      initialDirectory: widget.initialDirectory,
      initialFile: widget.initialFile,
      initialFloatingItem: widget.initialFloatingItem,
    );
  }

  @override
  void dispose() {
    _ctrl.dispose();
    _ownScroll?.dispose();
    super.dispose();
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

  void _handleCloseViewer() {
    _pendingRestore = null;
    _ctrl.closeViewer();
  }

  void _floatFile(String viewing, TerminalFileViewerSnapshot snapshot) {
    final onFloatItem = widget.onFloatItem;
    if (onFloatItem == null) {
      return;
    }
    onFloatItem(
      TerminalFloatingItem(
        id: TerminalFloatingItem.idFor(viewing),
        nodeId: widget.session.host.id,
        path: viewing,
        title: baseName(viewing),
        subtitle: tildePath(dirName(viewing), _ctrl.home ?? ''),
        scrollOffset: snapshot.scrollOffset,
        showSource: snapshot.showSource,
        cachedText: snapshot.cachedText,
        cachedImageBytes: snapshot.cachedImageBytes,
        cachedTruncated: snapshot.cachedTruncated,
        cachedSize: snapshot.cachedSize,
        floatedAt: DateTime.now(),
      ),
    );
    _close();
  }

  Widget _loadingBody() => TerminalFilesLoadingBody(
    waitingOnLink: widget.session.linkReconnecting,
    palette: widget.palette,
    brightness: widget.brightness,
  );

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: _ctrl,
      builder: (context, _) {
        final palette = widget.palette;
        final brightness = widget.brightness;
        final diffPath = _ctrl.diffPath;
        if (diffPath != null) {
          return TerminalDiffView(
            path: diffPath,
            name: baseName(diffPath),
            subtitle: tildePath(dirName(diffPath), _ctrl.home ?? ''),
            text: _ctrl.diffText,
            palette: palette,
            brightness: brightness,
            onBack: _ctrl.closeDiff,
            onInsert: _insertPath,
            linkReconnecting: widget.session.linkReconnecting,
          );
        }
        final viewing = _ctrl.viewing;
        final sftp = _ctrl.sftp;
        if (viewing != null && _ctrl.fatalError == null) {
          if (sftp == null) {
            return Material(
              color: palette.panelFor(brightness),
              child: SafeArea(top: false, child: _loadingBody()),
            );
          }
          final restore =
              _pendingRestore != null && _pendingRestore!.path == viewing
              ? _pendingRestore
              : null;
          return TerminalFileViewer(
            sftp: sftp,
            path: viewing,
            name: baseName(viewing),
            subtitle: tildePath(dirName(viewing), _ctrl.home ?? ''),
            palette: palette,
            brightness: brightness,
            onBack: _handleCloseViewer,
            onInsert: _insertPath,
            onOpenLink: widget.onOpenLink,
            linkReconnecting: widget.session.linkReconnecting,
            initialScrollOffset: restore?.scrollOffset ?? 0,
            initialShowSource: restore?.showSource ?? false,
            initialText: restore?.cachedText,
            initialImageBytes: restore?.cachedImageBytes,
            initialTruncated: restore?.cachedTruncated ?? false,
            initialSize: restore?.cachedSize ?? 0,
            onMinimize: widget.onFloatItem != null
                ? (snapshot) => _floatFile(viewing, snapshot)
                : null,
          );
        }
        return Material(
          color: palette.panelFor(brightness),
          child: SafeArea(
            top: false,
            child: Column(
              children: [
                TerminalFilesTopBar(
                  selected: _ctrl.tab,
                  onSelectTab: _ctrl.selectTab,
                  manualRefreshing: _ctrl.manualRefreshing,
                  showsBodySpinner: _ctrl.showsBodySpinner,
                  onRefresh: _ctrl.refresh,
                  onClose: _close,
                  palette: palette,
                  brightness: brightness,
                ),
                Expanded(child: _body(context)),
              ],
            ),
          ),
        );
      },
    );
  }

  Widget _body(BuildContext context) {
    if (_ctrl.fatalError != null) {
      return TerminalFilesEmptyState(
        icon: Icons.folder_off_rounded,
        message: _ctrl.fatalError!,
        palette: widget.palette,
        brightness: widget.brightness,
      );
    }
    if (!_ctrl.ready || _ctrl.cwd == null) {
      return _loadingBody();
    }
    final cwd = _ctrl.cwd!;
    switch (_ctrl.tab) {
      case TerminalFilesTab.browse:
        final openNewTab = widget.onOpenNewTabInDirectory;
        return TerminalFilesBrowseView(
          cwd: cwd,
          entries: _ctrl.entries,
          busy: _ctrl.browseBusy,
          error: _ctrl.browseError,
          showHidden: _ctrl.showHidden,
          scrollController: _scroll,
          palette: widget.palette,
          brightness: widget.brightness,
          loadingBody: _loadingBody(),
          onNavigate: (path) => unawaited(_ctrl.navigate(path)),
          onOpenEntry: (entry) => unawaited(_ctrl.openEntry(entry)),
          onInsertPath: _insertPath,
          onToggleHidden: _ctrl.toggleHidden,
          onOpenNewTabHere:
              openNewTab != null && widget.session.muxer.isNotEmpty
              ? () {
                  openNewTab(cwd);
                  Navigator.maybeOf(context)?.maybePop();
                }
              : null,
        );
      case TerminalFilesTab.changes:
        return TerminalFilesChangesView(
          git: _ctrl.git,
          busy: _ctrl.changesBusy,
          cwd: cwd,
          home: _ctrl.home,
          scrollController: _scroll,
          palette: widget.palette,
          brightness: widget.brightness,
          loadingBody: _loadingBody(),
          onOpenChange: (change, staged) =>
              unawaited(_ctrl.openChange(change, staged)),
        );
      case TerminalFilesTab.docs:
        return TerminalFilesDocsView(
          docs: _ctrl.docs,
          busy: _ctrl.docsBusy,
          partial: _ctrl.docsPartial,
          home: _ctrl.home,
          scrollController: _scroll,
          palette: widget.palette,
          brightness: widget.brightness,
          loadingBody: _loadingBody(),
          onOpenDoc: _ctrl.openDoc,
        );
    }
  }
}
