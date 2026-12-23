import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_panel_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_browse_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_changes_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_docs_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_viewer_page.dart';

export 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_browse_view.dart'
    show terminalFilesOpenTabKey;
export 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_docs_view.dart'
    show TerminalFilesTab;

/// A width at or above which the panel opens as a right-side drawer rather
/// than a phone bottom sheet on compact/mobile layouts.
const double filesPanelDrawerBreakpoint = 720;

/// Opens the in-terminal files panel: a right-side drawer on tablet/wide
/// layouts, a draggable bottom sheet on phones. The panel reads the terminal session's
/// [TerminalSessionController.filesCache], so it shares the session's SFTP
/// connection and its TTL caches.
Future<void> showTerminalFilesPanel({
  required BuildContext context,
  required TerminalSessionController session,
  required AppPalette palette,
  required Brightness brightness,
  String? initialDirectory,
  ValueChanged<String>? onOpenLink,
  ValueChanged<String>? onOpenNewTabInDirectory,
  ValueChanged<String>? onInsertPath,
  FutureOr<bool> Function(String prompt, int commentCount)? onSendComments,
  void Function(String itemId, List<TerminalInlineComment> comments)?
  onCommentsChanged,
  ValueChanged<TerminalFloatingItem>? onFloatItem,
  Alignment Function()? floatTargetAlignment,
}) {
  Widget buildPanel({ScrollController? scrollController}) => TerminalFilesPanel(
    session: session,
    palette: palette,
    brightness: brightness,
    initialDirectory: initialDirectory,
    scrollController: scrollController,
    onOpenLink: onOpenLink,
    onOpenNewTabInDirectory: onOpenNewTabInDirectory,
    onInsertPath: onInsertPath,
    onSendComments: onSendComments,
    onCommentsChanged: onCommentsChanged,
    onFloatItem: onFloatItem,
    floatTargetAlignment: floatTargetAlignment,
  );

  if (isAdaptiveSheetWide(context)) {
    return showTunnAdaptiveSheet<void>(
      context: context,
      widePresentation: AdaptiveWidePresentation.rightDrawer,
      drawerWidth: 440,
      backgroundColor: palette.panelFor(brightness),
      barrierLabel: 'Files',
      builder: (_) => buildPanel(),
    );
  }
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
      builder: (context, scrollController) =>
          buildPanel(scrollController: scrollController),
    ),
  );
}

/// The files browser panel: Browse (folders), Changes (git status) and Docs
/// (documents under the folder). Tapping a file, document, or git change pushes
/// a standalone full-screen viewer route above the panel.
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
    this.scrollController,
    this.onOpenLink,
    this.onOpenNewTabInDirectory,
    this.onInsertPath,
    this.onSendComments,
    this.onCommentsChanged,
    this.onFloatItem,
    this.floatTargetAlignment,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final TerminalFilesTab initialTab;

  /// Optional directory to open the Browse tab in, overriding [session.cwd].
  final String? initialDirectory;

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

  /// Receives formatted inline comments when the user sends queued comments
  /// from a file or diff viewer to the active terminal agent.
  final FutureOr<bool> Function(String prompt, int commentCount)?
  onSendComments;

  /// Invoked whenever inline comments change on a file or diff viewer opened
  /// from this panel, keyed by its deterministic [TerminalFloatingItem.id].
  final void Function(String itemId, List<TerminalInlineComment> comments)?
  onCommentsChanged;

  /// Minimizes a standalone file or diff viewer opened from this panel into an
  /// edge-docked floating window and dismisses the panel to reveal the
  /// terminal.
  final ValueChanged<TerminalFloatingItem>? onFloatItem;

  /// Resolves the floating dock target alignment for shrink-to-float viewer
  /// pops.
  final Alignment Function()? floatTargetAlignment;

  @override
  State<TerminalFilesPanel> createState() => _TerminalFilesPanelState();
}

class _TerminalFilesPanelState extends State<TerminalFilesPanel> {
  late final TerminalFilesPanelController _ctrl;
  ScrollController? _ownScroll;

  ScrollController get _scroll =>
      widget.scrollController ?? (_ownScroll ??= ScrollController());

  @override
  void initState() {
    super.initState();
    _ctrl = TerminalFilesPanelController(
      session: widget.session,
      initialTab: widget.initialTab,
      initialDirectory: widget.initialDirectory,
    );
  }

  @override
  void dispose() {
    _ctrl.dispose();
    _ownScroll?.dispose();
    super.dispose();
  }

  void _deliverInsertPath(String quoted) {
    final onInsertPath = widget.onInsertPath;
    if (onInsertPath != null) {
      onInsertPath(quoted);
    } else {
      widget.session.sendText('$quoted ');
    }
  }

  void _insertPath(String path) {
    _deliverInsertPath(shellQuote(path));
    _close();
  }

  void _close() => Navigator.maybeOf(context)?.maybePop();

  ValueChanged<TerminalFloatingItem>? _floatItemHandler() {
    final onFloatItem = widget.onFloatItem;
    if (onFloatItem == null) {
      return null;
    }
    final panelRoute = ModalRoute.of(context);
    final navigator = Navigator.maybeOf(context);
    return (item) {
      onFloatItem(item);
      // Remove the underlying panel route synchronously while the full-screen
      // viewer still covers the viewport, so the viewer's shrink-to-dock
      // animation lands directly on the terminal without a second sheet-close
      // transition.
      if (navigator != null &&
          panelRoute != null &&
          panelRoute.isActive &&
          !panelRoute.isFirst) {
        navigator.removeRoute(panelRoute);
      }
    };
  }

  Future<void> _openFile(String path) async {
    final inserted = await showTerminalFileViewer(
      context: context,
      session: widget.session,
      palette: widget.palette,
      brightness: widget.brightness,
      path: path,
      onOpenLink: widget.onOpenLink,
      onInsertPath: _deliverInsertPath,
      onSendComments: widget.onSendComments,
      onCommentsChanged: widget.onCommentsChanged == null
          ? null
          : (comments) => widget.onCommentsChanged!(
              TerminalFloatingItem.idFor(path),
              comments,
            ),
      onFloatItem: _floatItemHandler(),
      floatTargetAlignment: widget.floatTargetAlignment,
    );
    if (inserted && mounted) {
      _close();
    }
  }

  Future<void> _openEntry(SftpEntry entry) async {
    final filePath = await _ctrl.openEntry(entry);
    if (filePath != null && mounted) {
      await _openFile(filePath);
    }
  }

  Future<void> _openChange(GitChange change, bool staged) async {
    final root = _ctrl.repo ?? _ctrl.cwd;
    if (root == null) {
      return;
    }
    final fullPath = joinPath(root, change.path);
    if (change.x == '?' && change.y == '?') {
      await _openFile(fullPath);
      return;
    }
    final inserted = await showTerminalDiffViewer(
      context: context,
      session: widget.session,
      palette: widget.palette,
      brightness: widget.brightness,
      path: fullPath,
      repo: root,
      relativePath: change.path,
      staged: staged,
      onInsertPath: _deliverInsertPath,
      onSendComments: widget.onSendComments,
      onCommentsChanged: widget.onCommentsChanged == null
          ? null
          : (comments) => widget.onCommentsChanged!(
              TerminalFloatingItem.idForDiff(fullPath, staged: staged),
              comments,
            ),
      onFloatItem: _floatItemHandler(),
      floatTargetAlignment: widget.floatTargetAlignment,
    );
    if (inserted && mounted) {
      _close();
    }
  }

  void _openDoc(TerminalDoc doc) => unawaited(_openFile(doc.path));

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
          onOpenEntry: (entry) => unawaited(_openEntry(entry)),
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
              unawaited(_openChange(change, staged)),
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
          onOpenDoc: _openDoc,
        );
    }
  }
}
