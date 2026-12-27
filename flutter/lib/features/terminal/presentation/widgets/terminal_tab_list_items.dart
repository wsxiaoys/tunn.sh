import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/agent_display.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';

/// One workspace/folder group's `+` in the sheet: opens the in-sheet New tab
/// view prefilled with that folder (and native [workspaceId] when rendered
/// inside a multi-workspace unified list).
Key terminalTabSelectorGroupNewTabKey(
  String workspace, {
  String? workspaceId,
}) => workspaceId == null || workspaceId.isEmpty
    ? Key('terminalTabSelectorGroupNew:$workspace')
    : Key('terminalTabSelectorGroupNew:$workspaceId:$workspace');

/// One tab's row in the sheet.
Key terminalTabRowKey(String id) => Key('terminalTabRow:$id');

/// One tab's close button in the sheet.
Key terminalTabCloseKey(String id) => Key('terminalTabClose:$id');

/// One tab's agent status dot in the sheet.
Key terminalTabStatusDotKey(String id) => Key('terminalTabStatusDot:$id');

/// The inline tab-action failure banner inside the tab sheet.
const terminalTabActionErrorKey = Key('terminalTabActionError');

/// The horizontal scrollable workspace/session anchor tag bar replacing the
/// sheet title row when 2+ native workspaces/sessions exist.
const terminalTabWorkspaceBarKey = Key('terminalTabWorkspaceBar');

/// One workspace/session anchor tag item in [TerminalTabWorkspaceBar].
Key terminalTabWorkspaceTabKey(String workspaceId) =>
    Key('terminalTabWorkspaceTab:$workspaceId');

/// The urgent status dot inside a workspace/session anchor tag item.
Key terminalTabWorkspaceAlertDotKey(String workspaceId) =>
    Key('terminalTabWorkspaceAlertDot:$workspaceId');

/// One workspace/session section header inside the multi-workspace unified list.
Key terminalTabWorkspaceSectionKey(String workspaceId) =>
    Key('terminalTabWorkspaceSection:$workspaceId');

/// The live tabs list view inside the tab selector bottom sheet: header (or
/// horizontal anchor tag bar when 2+ native workspaces exist), action-error
/// banner, unified/grouped tab rows, and bottom footer bar.
class TerminalTabListView extends StatefulWidget {
  const TerminalTabListView({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.now,
    required this.footer,
    required this.onSelectTab,
    required this.onCloseTab,
    required this.onOpenNewTab,
    this.workspaces = const [],
    this.selectedWorkspaceId,
    this.onSelectWorkspace,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final DateTime now;
  final Widget footer;
  final ValueChanged<TerminalTab> onSelectTab;
  final Future<bool> Function(String tabId) onCloseTab;
  final void Function({String? cwd, String? workspaceId}) onOpenNewTab;
  final List<TerminalTabWorkspace> workspaces;
  final String? selectedWorkspaceId;
  final ValueChanged<String>? onSelectWorkspace;

  @override
  State<TerminalTabListView> createState() => _TerminalTabListViewState();
}

class _TerminalTabListViewState extends State<TerminalTabListView> {
  static const double _scrollSpyTopThreshold = 24.0;
  static const Duration _jumpDuration = Duration(milliseconds: 220);

  final ScrollController _scrollController = ScrollController();
  final GlobalKey _viewportKey = GlobalKey();
  final Map<String, GlobalKey> _sectionKeys = <String, GlobalKey>{};

  bool _suppressScrollSpy = false;
  int _jumpGeneration = 0;

  GlobalKey _sectionKeyFor(String workspaceId) =>
      _sectionKeys.putIfAbsent(workspaceId, GlobalKey.new);

  static String _title(String muxer, int count) {
    final noun = count == 1 ? 'tab' : 'tabs';
    return muxer.isEmpty ? '$count $noun' : '$count $noun · $muxer';
  }

  TerminalTabWorkspace? _resolveSelectedWorkspace(
    List<TerminalTabWorkspace> workspaces,
  ) {
    if (workspaces.length <= 1) {
      return null;
    }
    for (final item in workspaces) {
      if (item.id == widget.selectedWorkspaceId) {
        return item;
      }
    }
    for (final item in workspaces) {
      if (item.hasActive) {
        return item;
      }
    }
    return workspaces.first;
  }

  @override
  void initState() {
    super.initState();
    if (widget.workspaces.length > 1) {
      _scheduleInitialAlignment();
    }
  }

  @override
  void didUpdateWidget(covariant TerminalTabListView oldWidget) {
    super.didUpdateWidget(oldWidget);
    final validIds = {for (final ws in widget.workspaces) ws.id};
    _sectionKeys.removeWhere((id, _) => !validIds.contains(id));
    if (oldWidget.workspaces.length > 1 && widget.workspaces.length <= 1) {
      _jumpGeneration += 1;
      _suppressScrollSpy = false;
    } else if (oldWidget.workspaces.length <= 1 &&
        widget.workspaces.length > 1) {
      _scheduleInitialAlignment();
    }
  }

  @override
  void dispose() {
    _scrollController.dispose();
    super.dispose();
  }

  void _scheduleInitialAlignment() {
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted || widget.workspaces.length <= 1) {
        return;
      }
      final selected = _resolveSelectedWorkspace(widget.workspaces);
      if (selected == null || selected.id == widget.workspaces.first.id) {
        return;
      }
      _jumpToWorkspace(selected.id, animate: false);
    });
  }

  void _handleAnchorTap(String workspaceId) {
    widget.onSelectWorkspace?.call(workspaceId);
    _jumpToWorkspace(workspaceId, animate: true);
  }

  void _jumpToWorkspace(String workspaceId, {required bool animate}) {
    if (!_scrollController.hasClients) {
      return;
    }
    final position = _scrollController.position;
    if (position.maxScrollExtent <= 0) {
      return;
    }
    final index = widget.workspaces.indexWhere((ws) => ws.id == workspaceId);
    if (index < 0) {
      return;
    }
    final generation = ++_jumpGeneration;
    _suppressScrollSpy = true;

    Future<void> finishJump() async {
      if (mounted && _jumpGeneration == generation) {
        _suppressScrollSpy = false;
      }
    }

    if (index == 0) {
      if (animate) {
        unawaited(
          _scrollController
              .animateTo(
                0,
                duration: _jumpDuration,
                curve: Curves.easeOutCubic,
              )
              .whenComplete(finishJump),
        );
      } else {
        _scrollController.jumpTo(0);
        _suppressScrollSpy = false;
      }
      return;
    }

    final sectionContext = _sectionKeys[workspaceId]?.currentContext;
    if (sectionContext == null) {
      _suppressScrollSpy = false;
      return;
    }
    unawaited(
      Scrollable.ensureVisible(
        sectionContext,
        duration: animate ? _jumpDuration : Duration.zero,
        curve: Curves.easeOutCubic,
      ).whenComplete(finishJump),
    );
  }

  bool _handleScrollNotification(ScrollNotification notification) {
    if (widget.workspaces.length <= 1 ||
        notification.metrics.axis != Axis.vertical) {
      return false;
    }
    // If the user begins dragging mid-jump, immediately hand control back to
    // scroll-spy so manual scrolling stays responsive.
    if (notification is ScrollStartNotification &&
        notification.dragDetails != null &&
        _suppressScrollSpy) {
      _jumpGeneration += 1;
      _suppressScrollSpy = false;
    }
    if (_suppressScrollSpy || notification is! ScrollUpdateNotification) {
      return false;
    }
    final metrics = notification.metrics;
    if (metrics.maxScrollExtent <= 0) {
      return false;
    }
    final detectedId = _detectVisibleWorkspaceId(metrics);
    if (detectedId != null && detectedId != widget.selectedWorkspaceId) {
      widget.onSelectWorkspace?.call(detectedId);
    }
    return false;
  }

  String? _detectVisibleWorkspaceId(ScrollMetrics metrics) {
    if (widget.workspaces.isEmpty) {
      return null;
    }
    if (metrics.pixels >= metrics.maxScrollExtent - 2.0) {
      return widget.workspaces.last.id;
    }
    final viewportRender = _viewportKey.currentContext?.findRenderObject();
    if (viewportRender is! RenderBox || !viewportRender.attached) {
      return null;
    }
    String candidate = widget.workspaces.first.id;
    for (final ws in widget.workspaces) {
      final sectionRender = _sectionKeys[ws.id]?.currentContext
          ?.findRenderObject();
      if (sectionRender is! RenderBox || !sectionRender.attached) {
        continue;
      }
      final topInViewport = sectionRender
          .localToGlobal(Offset.zero, ancestor: viewportRender)
          .dy;
      if (topInViewport <= _scrollSpyTopThreshold) {
        candidate = ws.id;
      } else {
        break;
      }
    }
    return candidate;
  }

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);

    final allTabs = widget.session.tabs;
    final hasMultiWorkspace = widget.workspaces.length > 1;
    final selectedWorkspace = _resolveSelectedWorkspace(widget.workspaces);
    final actionError = widget.session.tabActionFailure;

    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        if (hasMultiWorkspace && selectedWorkspace != null)
          TerminalTabWorkspaceBar(
            workspaces: widget.workspaces,
            selectedWorkspaceId: selectedWorkspace.id,
            palette: palette,
            brightness: brightness,
            onSelectWorkspace: _handleAnchorTap,
          )
        else
          Padding(
            padding: const EdgeInsets.fromLTRB(20, 0, 20, 8),
            child: Text(
              _title(widget.session.muxer, allTabs.length),
              style: TextStyle(
                color: foreground,
                fontSize: 15,
                fontWeight: FontWeight.w800,
              ),
            ),
          ),
        if (actionError != null)
          Padding(
            padding: EdgeInsets.fromLTRB(
              16,
              hasMultiWorkspace ? 8 : 0,
              16,
              8,
            ),
            child: TerminalTabSheetStatusBanner(
              key: terminalTabActionErrorKey,
              icon: Icons.error_outline_rounded,
              color: palette.dangerFor(brightness),
              textColor: foreground,
              message: actionError,
            ),
          ),
        Flexible(
          child: allTabs.isEmpty
              ? Padding(
                  padding: const EdgeInsets.all(20),
                  child: Text('No tabs', style: TextStyle(color: muted)),
                )
              : hasMultiWorkspace
              ? _buildMultiWorkspaceList(
                  foreground: foreground,
                  muted: muted,
                  hairline: hairline,
                )
              : _buildSingleWorkspaceList(allTabs),
        ),
        Divider(height: 1, color: hairline),
        widget.footer,
      ],
    );
  }

  Widget _buildSingleWorkspaceList(List<TerminalTab> allTabs) {
    final groups = groupTerminalTabsByFolder(allTabs);
    final grouped = groups.length > 1 || groups.first.workspace.isNotEmpty;
    return ListView(
      shrinkWrap: true,
      padding: const EdgeInsets.fromLTRB(12, 0, 12, 8),
      children: [
        for (final group in groups) ...[
          if (grouped)
            TerminalTabWorkspaceHeader(
              workspace: group.workspace,
              label: group.label,
              palette: widget.palette,
              brightness: widget.brightness,
              onNewTab: () => widget.onOpenNewTab(cwd: group.workspace),
            ),
          for (final tab in group.tabs)
            TerminalTabRow(
              tab: tab,
              palette: widget.palette,
              brightness: widget.brightness,
              now: widget.now,
              groupLabel: grouped
                  ? (group.label.isNotEmpty ? group.label : group.workspace)
                  : '',
              confirmCloseBeforeDismiss:
                  widget.session.isCtrlDegraded || !widget.session.isConnected,
              onSelect: () => widget.onSelectTab(tab),
              onClose: () => widget.onCloseTab(tab.id),
            ),
        ],
      ],
    );
  }

  Widget _buildMultiWorkspaceList({
    required Color foreground,
    required Color muted,
    required Color hairline,
  }) {
    final confirmClose =
        widget.session.isCtrlDegraded || !widget.session.isConnected;
    return NotificationListener<ScrollNotification>(
      onNotification: _handleScrollNotification,
      child: SingleChildScrollView(
        key: _viewportKey,
        controller: _scrollController,
        padding: const EdgeInsets.fromLTRB(12, 2, 12, 10),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            for (
              var sectionIndex = 0;
              sectionIndex < widget.workspaces.length;
              sectionIndex += 1
            )
              _buildWorkspaceSection(
                ws: widget.workspaces[sectionIndex],
                sectionIndex: sectionIndex,
                foreground: foreground,
                muted: muted,
                hairline: hairline,
                confirmClose: confirmClose,
              ),
          ],
        ),
      ),
    );
  }

  Widget _buildWorkspaceSection({
    required TerminalTabWorkspace ws,
    required int sectionIndex,
    required Color foreground,
    required Color muted,
    required Color hairline,
    required bool confirmClose,
  }) {
    final groups = groupTerminalTabsByFolder(ws.tabs);
    final grouped = groups.length > 1 || groups.first.workspace.isNotEmpty;
    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        KeyedSubtree(
          key: _sectionKeyFor(ws.id),
          child: _WorkspaceSectionHeader(
            key: terminalTabWorkspaceSectionKey(ws.id),
            workspace: ws,
            foreground: foreground,
            muted: muted,
            hairline: hairline,
            topPadding: sectionIndex == 0 ? 2 : 10,
            onNewTab: grouped
                ? null
                : () => widget.onOpenNewTab(cwd: null, workspaceId: ws.id),
          ),
        ),
        for (var groupIndex = 0; groupIndex < groups.length; groupIndex += 1) ...[
          if (grouped)
            TerminalTabWorkspaceHeader(
              workspace: groups[groupIndex].workspace,
              label: groups[groupIndex].label,
              palette: widget.palette,
              brightness: widget.brightness,
              topPadding: groupIndex == 0 ? 0 : 6,
              compact: true,
              newTabKey: terminalTabSelectorGroupNewTabKey(
                groups[groupIndex].workspace,
                workspaceId: ws.id,
              ),
              onNewTab: () => widget.onOpenNewTab(
                cwd: groups[groupIndex].workspace,
                workspaceId: ws.id,
              ),
            ),
          for (final tab in groups[groupIndex].tabs)
            TerminalTabRow(
              tab: tab,
              palette: widget.palette,
              brightness: widget.brightness,
              now: widget.now,
              groupLabel: grouped
                  ? (groups[groupIndex].label.isNotEmpty
                        ? groups[groupIndex].label
                        : groups[groupIndex].workspace)
                  : '',
              confirmCloseBeforeDismiss: confirmClose,
              onSelect: () => widget.onSelectTab(tab),
              onClose: () => widget.onCloseTab(tab.id),
            ),
        ],
      ],
    );
  }
}

class _WorkspaceSectionHeader extends StatelessWidget {
  const _WorkspaceSectionHeader({
    required this.workspace,
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.topPadding,
    this.onNewTab,
    super.key,
  });

  final TerminalTabWorkspace workspace;
  final Color foreground;
  final Color muted;
  final Color hairline;
  final double topPadding;
  final VoidCallback? onNewTab;

  @override
  Widget build(BuildContext context) {
    final label = workspace.displayLabel;
    return Padding(
      padding: EdgeInsets.fromLTRB(8, topPadding, onNewTab != null ? 10 : 8, 2),
      child: LayoutBuilder(
        builder: (context, constraints) {
          final maxLabelWidth = constraints.maxWidth.isFinite
              ? constraints.maxWidth * 0.6
              : 180.0;
          return Row(
            children: [
              ConstrainedBox(
                constraints: BoxConstraints(maxWidth: maxLabelWidth),
                child: Text(
                  label,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    color: foreground.withValues(alpha: 0.78),
                    fontSize: 12,
                    fontWeight: FontWeight.w700,
                    letterSpacing: 0.2,
                  ),
                ),
              ),
              const SizedBox(width: 5),
              Text(
                '${workspace.tabs.length}',
                style: TextStyle(
                  color: muted.withValues(alpha: 0.72),
                  fontSize: 11,
                  fontWeight: FontWeight.w600,
                  fontFeatures: const [FontFeature.tabularFigures()],
                ),
              ),
              const SizedBox(width: 8),
              Expanded(
                child: Divider(height: 1, thickness: 1, color: hairline),
              ),
              if (onNewTab != null) ...[
                const SizedBox(width: 6),
                IconButton(
                  key: terminalTabSelectorGroupNewTabKey(
                    '',
                    workspaceId: workspace.id,
                  ),
                  tooltip: 'New tab in $label',
                  onPressed: onNewTab,
                  iconSize: 17,
                  padding: EdgeInsets.zero,
                  constraints: const BoxConstraints(
                    minWidth: 28,
                    minHeight: 28,
                  ),
                  style: const ButtonStyle(
                    tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  ),
                  icon: Icon(Icons.add_rounded, color: muted),
                ),
              ],
            ],
          );
        },
      ),
    );
  }
}

/// Tabs sharing one native muxer workspace or session (`rex`/`hc` session,
/// `herdr`/`tuios` workspace), in first-seen order.
class TerminalTabWorkspace {
  const TerminalTabWorkspace({
    required this.id,
    required this.label,
    required this.tabs,
  });

  /// The muxer-native workspace/session id.
  final String id;

  /// Human-readable label; display falls back to [id] or `Default`.
  final String label;

  final List<TerminalTab> tabs;

  String get displayLabel =>
      label.isNotEmpty ? label : (id.isNotEmpty ? id : 'Default');

  bool get hasActive => tabs.any((tab) => tab.active);

  bool get hasBlocked => tabs.any((tab) => tab.status?.isBlocked ?? false);

  bool get hasError =>
      tabs.any((tab) => tab.status?.state == AgentState.error);
}

/// Groups [tabs] by native (non-path) [TerminalTab.workspace] in first-seen
/// order. Returns an empty list when tabs do not span 2+ distinct native
/// workspaces (so single-session and path-fallback lists keep the flat header).
List<TerminalTabWorkspace> groupTerminalWorkspaces(List<TerminalTab> tabs) {
  if (tabs.isEmpty) {
    return const [];
  }
  final nativeIds = <String>{};
  for (final tab in tabs) {
    if (isNativeTerminalWorkspace(tab.workspace)) {
      nativeIds.add(tab.workspace);
    }
  }
  if (nativeIds.length <= 1) {
    return const [];
  }
  final order = <String>[];
  final byWorkspace = <String, List<TerminalTab>>{};
  final labels = <String, String>{};
  for (final tab in tabs) {
    final key = isNativeTerminalWorkspace(tab.workspace) ? tab.workspace : '';
    final list = byWorkspace.putIfAbsent(key, () {
      order.add(key);
      return [];
    });
    if ((labels[key] ?? '').isEmpty &&
        isNativeTerminalWorkspace(tab.workspace) &&
        tab.workspaceLabel.isNotEmpty) {
      labels[key] = tab.workspaceLabel;
    }
    list.add(tab);
  }
  return [
    for (final workspaceId in order)
      TerminalTabWorkspace(
        id: workspaceId,
        label: labels[workspaceId] ?? '',
        tabs: List<TerminalTab>.unmodifiable(byWorkspace[workspaceId]!),
      ),
  ];
}

/// Groups [tabs] by working directory (`cwd` / `cwdLabel`, falling back to
/// legacy path-based `workspace` / `workspaceLabel` when `cwd` is absent) in
/// first-seen order. With no directory metadata at all, returns one flat group.
List<TerminalTabGroup> groupTerminalTabsByFolder(List<TerminalTab> tabs) {
  final order = <String>[];
  final byFolder = <String, List<TerminalTab>>{};
  final labels = <String, String>{};
  for (final tab in tabs) {
    final String folderKey;
    final String folderLabel;
    if (tab.cwd.isNotEmpty) {
      folderKey = tab.cwd;
      folderLabel = tab.cwdLabel.isNotEmpty
          ? tab.cwdLabel
          : (tab.cwd == '~' ? '~' : baseName(tab.cwd));
    } else if (tab.workspace.startsWith('/')) {
      folderKey = tab.workspace;
      folderLabel = tab.workspaceLabel.isNotEmpty
          ? tab.workspaceLabel
          : baseName(tab.workspace);
    } else {
      folderKey = '';
      folderLabel = '';
    }
    final list = byFolder.putIfAbsent(folderKey, () {
      order.add(folderKey);
      return [];
    });
    if ((labels[folderKey] ?? '').isEmpty && folderLabel.isNotEmpty) {
      labels[folderKey] = folderLabel;
    }
    list.add(tab);
  }
  if (order.isEmpty) {
    return const [TerminalTabGroup('', [])];
  }
  return [
    for (final folder in order)
      TerminalTabGroup(
        folder,
        byFolder[folder]!,
        label: labels[folder] ?? '',
      ),
  ];
}

/// Zero-extra-row horizontal scrollable anchor tag bar replacing the sheet
/// title row when 2+ native workspaces/sessions exist.
class TerminalTabWorkspaceBar extends StatefulWidget {
  const TerminalTabWorkspaceBar({
    required this.workspaces,
    required this.selectedWorkspaceId,
    required this.palette,
    required this.brightness,
    this.onSelectWorkspace,
    super.key,
  });

  final List<TerminalTabWorkspace> workspaces;
  final String selectedWorkspaceId;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<String>? onSelectWorkspace;

  @override
  State<TerminalTabWorkspaceBar> createState() =>
      _TerminalTabWorkspaceBarState();
}

class _TerminalTabWorkspaceBarState extends State<TerminalTabWorkspaceBar> {
  final Map<String, GlobalKey> _tabKeys = <String, GlobalKey>{};

  GlobalKey _keyFor(String id) => _tabKeys.putIfAbsent(id, GlobalKey.new);

  @override
  void initState() {
    super.initState();
    _scheduleEnsureSelectedVisible();
  }

  @override
  void didUpdateWidget(covariant TerminalTabWorkspaceBar oldWidget) {
    super.didUpdateWidget(oldWidget);
    final validIds = {for (final ws in widget.workspaces) ws.id};
    _tabKeys.removeWhere((id, _) => !validIds.contains(id));
    if (oldWidget.selectedWorkspaceId != widget.selectedWorkspaceId) {
      _scheduleEnsureSelectedVisible();
    }
  }

  void _scheduleEnsureSelectedVisible() {
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted) {
        return;
      }
      final ctx = _tabKeys[widget.selectedWorkspaceId]?.currentContext;
      if (ctx != null) {
        unawaited(
          Scrollable.ensureVisible(
            ctx,
            alignment: 0.25,
            duration: const Duration(milliseconds: 180),
            curve: Curves.easeOutCubic,
          ),
        );
      }
    });
  }

  @override
  Widget build(BuildContext context) {
    final foreground = widget.palette.foregroundFor(widget.brightness);
    final muted = widget.palette.mutedForegroundFor(widget.brightness);
    final hairline = widget.palette.hairlineFor(widget.brightness);

    return DecoratedBox(
      decoration: BoxDecoration(
        border: Border(bottom: BorderSide(color: hairline)),
      ),
      child: SingleChildScrollView(
        key: terminalTabWorkspaceBarKey,
        scrollDirection: Axis.horizontal,
        padding: const EdgeInsets.fromLTRB(16, 0, 16, 8),
        child: Row(
          children: [
            for (var i = 0; i < widget.workspaces.length; i += 1) ...[
              if (i > 0) const SizedBox(width: 8),
              _WorkspaceAnchorTag(
                key: _keyFor(widget.workspaces[i].id),
                workspace: widget.workspaces[i],
                selected:
                    widget.workspaces[i].id == widget.selectedWorkspaceId,
                foreground: foreground,
                muted: muted,
                hairline: hairline,
                palette: widget.palette,
                brightness: widget.brightness,
                onTap: widget.onSelectWorkspace == null
                    ? null
                    : () =>
                          widget.onSelectWorkspace!(widget.workspaces[i].id),
              ),
            ],
          ],
        ),
      ),
    );
  }
}

class _WorkspaceAnchorTag extends StatelessWidget {
  const _WorkspaceAnchorTag({
    required this.workspace,
    required this.selected,
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.palette,
    required this.brightness,
    required this.onTap,
    super.key,
  });

  final TerminalTabWorkspace workspace;
  final bool selected;
  final Color foreground;
  final Color muted;
  final Color hairline;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final isDark = brightness == Brightness.dark;
    final alertColor = workspace.hasBlocked
        ? agentStatusDotColor(AgentState.blocked, palette, brightness)
        : workspace.hasError
        ? agentStatusDotColor(AgentState.error, palette, brightness)
        : null;
    final surfaceColor = selected
        ? foreground.withValues(alpha: isDark ? 0.14 : 0.10)
        : palette.panelElevatedFor(brightness);
    final borderColor = selected
        ? foreground.withValues(alpha: isDark ? 0.45 : 0.40)
        : (isDark ? hairline : foreground.withValues(alpha: 0.14));

    return Material(
      color: surfaceColor,
      shape: StadiumBorder(side: BorderSide(color: borderColor)),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        key: terminalTabWorkspaceTabKey(workspace.id),
        onTap: onTap,
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 4),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              Text(
                workspace.displayLabel,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                style: TextStyle(
                  color: selected ? foreground : muted,
                  fontSize: 12.5,
                  fontWeight: selected ? FontWeight.w700 : FontWeight.w600,
                ),
              ),
              const SizedBox(width: 5),
              Text(
                '${workspace.tabs.length}',
                style: TextStyle(
                  color: selected
                      ? foreground.withValues(alpha: 0.68)
                      : muted.withValues(alpha: 0.72),
                  fontSize: 11,
                  fontWeight: FontWeight.w600,
                  fontFeatures: const [FontFeature.tabularFigures()],
                ),
              ),
              if (alertColor != null) ...[
                const SizedBox(width: 5),
                AgentStatusDot(
                  key: terminalTabWorkspaceAlertDotKey(workspace.id),
                  color: alertColor,
                  size: 6,
                ),
              ],
            ],
          ),
        ),
      ),
    );
  }
}

/// Tabs sharing one workspace, in first-seen order.
class TerminalTabGroup {
  const TerminalTabGroup(this.workspace, this.tabs, {this.label = ''});

  /// The opaque herdr workspace id; empty in a flat list.
  final String workspace;

  /// The workspace's human label, taken from the first tab that carries one;
  /// empty when herdr reports none for the workspace.
  final String label;

  final List<TerminalTab> tabs;
}

/// Groups [tabs] by workspace, keeping the muxer's order inside each group and
/// the groups in the order their first tab appears. With no workspaces at all
/// the result is one group with an empty workspace — a flat list.
List<TerminalTabGroup> groupTerminalTabs(List<TerminalTab> tabs) {
  final order = <String>[];
  final byWorkspace = <String, List<TerminalTab>>{};
  final labels = <String, String>{};
  for (final tab in tabs) {
    final list = byWorkspace.putIfAbsent(tab.workspace, () {
      order.add(tab.workspace);
      return [];
    });
    if ((labels[tab.workspace] ?? '').isEmpty &&
        tab.workspaceLabel.isNotEmpty) {
      labels[tab.workspace] = tab.workspaceLabel;
    }
    list.add(tab);
  }
  if (order.isEmpty) {
    return const [TerminalTabGroup('', [])];
  }
  return [
    for (final workspace in order)
      TerminalTabGroup(
        workspace,
        byWorkspace[workspace]!,
        label: labels[workspace] ?? '',
      ),
  ];
}

/// Header row for a workspace group in the tab selector sheet.
class TerminalTabWorkspaceHeader extends StatelessWidget {
  const TerminalTabWorkspaceHeader({
    required this.workspace,
    required this.label,
    required this.palette,
    required this.brightness,
    required this.onNewTab,
    this.topPadding = 10,
    this.compact = false,
    this.newTabKey,
    super.key,
  });

  final String workspace;

  /// The workspace's human label; the opaque [workspace] id is the fallback,
  /// and `Other` the last resort for a tab in no workspace at all.
  final String label;

  final AppPalette palette;
  final Brightness brightness;

  /// Opens a new tab in this workspace.
  final VoidCallback onNewTab;

  /// Top padding above the folder header row (tighter directly beneath a
  /// multi-workspace section header).
  final double topPadding;

  /// Uses a slimmer 28px trailing `+` button and tighter bottom padding when
  /// nested beneath a multi-workspace divider-header.
  final bool compact;

  /// Optional disambiguated key for the `+` button in multi-workspace lists.
  final Key? newTabKey;

  @override
  Widget build(BuildContext context) {
    final text = label.isNotEmpty
        ? label
        : (workspace.isEmpty ? 'Other' : workspace);
    return Padding(
      padding: EdgeInsets.fromLTRB(8, topPadding, compact ? 10 : 4, compact ? 2 : 4),
      child: Row(
        children: [
          Expanded(
            child: Text(
              text,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: palette.mutedForegroundFor(brightness),
                fontSize: 11,
                fontWeight: FontWeight.w700,
                letterSpacing: 0.4,
              ),
            ),
          ),
          IconButton(
            key: newTabKey ?? terminalTabSelectorGroupNewTabKey(workspace),
            tooltip: 'New tab in $text',
            onPressed: onNewTab,
            iconSize: compact ? 17 : 18,
            visualDensity: compact ? null : VisualDensity.compact,
            padding: EdgeInsets.zero,
            constraints: compact
                ? const BoxConstraints(minWidth: 28, minHeight: 28)
                : const BoxConstraints(minWidth: 32, minHeight: 32),
            style: compact
                ? const ButtonStyle(
                    tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  )
                : null,
            icon: Icon(
              Icons.add_rounded,
              color: palette.mutedForegroundFor(brightness),
            ),
          ),
        ],
      ),
    );
  }
}

/// Inline status banner inside the tab selector sheet (tab action error).
class TerminalTabSheetStatusBanner extends StatelessWidget {
  const TerminalTabSheetStatusBanner({
    required this.icon,
    required this.color,
    required this.textColor,
    required this.message,
    super.key,
  });

  final IconData icon;
  final Color color;
  final Color textColor;
  final String message;

  @override
  Widget build(BuildContext context) {
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 7),
      decoration: BoxDecoration(
        color: color.withValues(alpha: 0.12),
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: color.withValues(alpha: 0.35)),
      ),
      child: Row(
        children: [
          Icon(icon, size: 15, color: color),
          const SizedBox(width: 8),
          Expanded(
            child: Text(
              message,
              style: TextStyle(
                color: textColor,
                fontSize: 12,
                height: 1.25,
                fontWeight: FontWeight.w500,
              ),
            ),
          ),
        ],
      ),
    );
  }
}

/// One tab row in the tab selector sheet, with swipe-to-close and status dot.
class TerminalTabRow extends StatelessWidget {
  const TerminalTabRow({
    required this.tab,
    required this.palette,
    required this.brightness,
    required this.now,
    required this.groupLabel,
    required this.confirmCloseBeforeDismiss,
    required this.onSelect,
    required this.onClose,
    super.key,
  });

  final TerminalTab tab;
  final AppPalette palette;
  final Brightness brightness;
  final DateTime now;
  final String groupLabel;
  final bool confirmCloseBeforeDismiss;
  final VoidCallback onSelect;
  final Future<bool> Function() onClose;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final status = tab.status;
    final dotColor = status == null
        ? null
        : agentStatusDotColor(status.state, palette, brightness);
    final display = resolveAgentRowDisplay(
      title: tab.title,
      app: tab.app,
      status: status,
      fallbackId: tab.id,
      cwd: tab.cwd,
      cwdLabel: tab.cwdLabel,
      workspaceLabel: tab.workspaceLabel,
    );
    final trimmedCwd = tab.cwd.trim();
    final trimmedCwdLabel = tab.cwdLabel.trim();
    final rawCwdLabel = trimmedCwd.isNotEmpty
        ? fishShortenPath(trimmedCwd)
        : trimmedCwdLabel;
    final cwdBase = trimmedCwd.isNotEmpty
        ? (trimmedCwd == '~' ? '~' : baseName(trimmedCwd))
        : trimmedCwdLabel;
    final matchesGroup =
        groupLabel.isNotEmpty &&
        (rawCwdLabel == groupLabel ||
            cwdBase == groupLabel ||
            (trimmedCwdLabel.isNotEmpty && trimmedCwdLabel == groupLabel));
    final effectiveCwdLabel =
        rawCwdLabel.isNotEmpty &&
            !matchesGroup &&
            rawCwdLabel != display.primaryText
        ? rawCwdLabel
        : '';
    final hasSecondary =
        display.secondaryMsg != null || effectiveCwdLabel.isNotEmpty;
    final metaText = formatAgentStatusMeta(status, now: now);

    final Color primaryColor;
    final FontWeight primaryWeight;
    if (display.primaryIsPrevMsg) {
      primaryColor = foreground.withValues(alpha: tab.active ? 0.85 : 0.72);
      primaryWeight = tab.active ? FontWeight.w500 : FontWeight.w400;
    } else if (display.primaryIsBlockedFallback) {
      primaryColor = dotColor ?? foreground;
      primaryWeight = tab.active ? FontWeight.w700 : FontWeight.w500;
    } else {
      primaryColor = foreground;
      primaryWeight = tab.active ? FontWeight.w700 : FontWeight.w500;
    }

    final Color secondaryMsgColor =
        status != null && status.isBlocked && !display.secondaryIsPrevMsg
        ? (dotColor ?? muted)
        : display.secondaryIsPrevMsg
        ? muted.withValues(alpha: 0.72)
        : muted;
    // A placeholder for a tab the node has not created yet has no muxer id to
    // close: it can be neither swiped away nor closed until the reply lands.
    final pending = TerminalSessionController.isPendingTabId(tab.id);
    return Dismissible(
      key: ValueKey('dismiss:${tab.id}'),
      direction: pending ? DismissDirection.none : DismissDirection.endToStart,
      confirmDismiss: confirmCloseBeforeDismiss ? (_) => onClose() : null,
      onDismissed: confirmCloseBeforeDismiss
          ? null
          : (_) => unawaited(onClose()),
      background: Container(
        alignment: Alignment.centerRight,
        padding: const EdgeInsets.only(right: 20),
        decoration: BoxDecoration(
          color: palette.dangerFor(brightness).withValues(alpha: 0.16),
          borderRadius: BorderRadius.circular(10),
        ),
        child: Icon(Icons.close_rounded, color: palette.dangerFor(brightness)),
      ),
      child: Padding(
        padding: const EdgeInsets.symmetric(vertical: 2),
        child: Material(
          color: tab.active
              ? foreground.withValues(alpha: 0.08)
              : Colors.transparent,
          shape: RoundedRectangleBorder(
            borderRadius: BorderRadius.circular(10),
            side: tab.active
                ? BorderSide(color: foreground.withValues(alpha: 0.28))
                : BorderSide.none,
          ),
          clipBehavior: Clip.antiAlias,
          child: InkWell(
            key: terminalTabRowKey(tab.id),
            onTap: onSelect,
            child: ConstrainedBox(
              constraints: const BoxConstraints(minHeight: 48),
              child: Row(
                children: [
                  const SizedBox(width: 12),
                  AgentHarnessIcon(
                    harness: tab.app,
                    size: 18,
                    color: tab.active ? foreground : muted,
                  ),
                  const SizedBox(width: 12),
                  Expanded(
                    child: Padding(
                      padding: EdgeInsets.symmetric(
                        vertical: hasSecondary ? 6 : 0,
                      ),
                      child: Column(
                        mainAxisSize: MainAxisSize.min,
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Text(
                            display.primaryText,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TextStyle(
                              color: primaryColor,
                              fontSize: 14,
                              fontWeight: primaryWeight,
                            ),
                          ),
                          if (hasSecondary) ...[
                            const SizedBox(height: 2),
                            if (display.secondaryMsg != null &&
                                effectiveCwdLabel.isNotEmpty)
                              Text.rich(
                                TextSpan(
                                  children: [
                                    TextSpan(
                                      text: '$effectiveCwdLabel · ',
                                      style: TextStyle(color: muted),
                                    ),
                                    TextSpan(
                                      text: display.secondaryMsg!,
                                      style: TextStyle(
                                        color: secondaryMsgColor,
                                      ),
                                    ),
                                  ],
                                ),
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: const TextStyle(
                                  fontSize: 12,
                                  height: 1.2,
                                ),
                              )
                            else
                              Text(
                                display.secondaryMsg ?? effectiveCwdLabel,
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: TextStyle(
                                  color: display.secondaryMsg != null
                                      ? secondaryMsgColor
                                      : muted,
                                  fontSize: 12,
                                  height: 1.2,
                                ),
                              ),
                          ],
                        ],
                      ),
                    ),
                  ),
                  if (dotColor != null) ...[
                    const SizedBox(width: 8),
                    if (metaText.isNotEmpty) ...[
                      Text(
                        metaText,
                        style: TextStyle(
                          color: muted,
                          fontSize: 11.5,
                          fontWeight: FontWeight.w500,
                          fontFeatures: const [FontFeature.tabularFigures()],
                        ),
                      ),
                      const SizedBox(width: 6),
                    ],
                    Tooltip(
                      message: agentStatusLabel(status!),
                      child: AgentStatusDot(
                        key: terminalTabStatusDotKey(tab.id),
                        color: dotColor,
                      ),
                    ),
                  ],
                  IconButton(
                    key: terminalTabCloseKey(tab.id),
                    tooltip: 'Close tab',
                    onPressed: pending ? null : () => unawaited(onClose()),
                    icon: Icon(Icons.close_rounded, size: 18, color: muted),
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}
