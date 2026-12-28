import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/shell_layout_class.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_tab_display.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';

/// One workspace group's `+` in the sheet: opens the in-sheet New tab view
/// prefilled with that workspace/folder.
Key terminalTabSelectorGroupNewTabKey(String workspace) =>
    Key('terminalTabSelectorGroupNew:$workspace');

/// One tab's row in the sheet.
Key terminalTabRowKey(String id) => Key('terminalTabRow:$id');

/// One tab's close button in the sheet.
Key terminalTabCloseKey(String id) => Key('terminalTabClose:$id');

/// One tab's agent status dot in the sheet.
Key terminalTabStatusDotKey(String id) => Key('terminalTabStatusDot:$id');

/// The inline tab-action failure banner inside the tab sheet.
const terminalTabActionErrorKey = Key('terminalTabActionError');

/// The horizontal scrollable workspace/session underline tab bar replacing the
/// sheet title row when 2+ native workspaces/sessions exist.
const terminalTabWorkspaceBarKey = Key('terminalTabWorkspaceBar');

/// One workspace/session tab item in [TerminalTabWorkspaceBar].
Key terminalTabWorkspaceTabKey(String workspaceId) =>
    Key('terminalTabWorkspaceTab:$workspaceId');

/// The urgent status dot inside a workspace/session tab item.
Key terminalTabWorkspaceAlertDotKey(String workspaceId) =>
    Key('terminalTabWorkspaceAlertDot:$workspaceId');

/// The live tabs list view inside the tab selector bottom sheet: header,
/// action-error banner, grouped tab rows, and bottom footer bar.
class TerminalTabListView extends StatelessWidget {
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
    this.wideDialog = false,
    this.onCloseDialog,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final DateTime now;
  final Widget footer;
  final ValueChanged<TerminalTab> onSelectTab;
  final Future<bool> Function(String tabId) onCloseTab;
  final ValueChanged<String?> onOpenNewTab;
  final List<TerminalTabWorkspace> workspaces;
  final String? selectedWorkspaceId;
  final ValueChanged<String>? onSelectWorkspace;

  /// Whether the list is hosted in the floating wide dialog (dialog header
  /// with a close button) rather than a bottom sheet.
  final bool wideDialog;
  final VoidCallback? onCloseDialog;

  static String _title(String muxer, int count) {
    final noun = count == 1 ? 'tab' : 'tabs';
    return muxer.isEmpty ? '$count $noun' : '$count $noun · $muxer';
  }

  Widget _buildWorkspaceTabList({
    Key? key,
    required List<TerminalTab> tabs,
    required bool hasMultiWorkspace,
    required Color muted,
    bool? primary,
  }) {
    if (tabs.isEmpty) {
      return Padding(
        key: key,
        padding: EdgeInsets.all(wideDialog ? 16 : 20),
        child: Text('No tabs', style: TextStyle(color: muted)),
      );
    }
    final groups = groupTerminalTabsByFolder(tabs);
    final grouped = groups.length > 1 || groups.first.workspace.isNotEmpty;
    return ListView(
      key: key,
      shrinkWrap: true,
      primary: primary,
      padding: wideDialog
          ? const EdgeInsets.fromLTRB(8, 6, 8, 6)
          : EdgeInsets.fromLTRB(12, hasMultiWorkspace ? 4 : 0, 12, 8),
      children: [
        for (final group in groups) ...[
          if (grouped)
            TerminalTabWorkspaceHeader(
              workspace: group.workspace,
              label: group.label,
              palette: palette,
              brightness: brightness,
              onNewTab: () => onOpenNewTab(group.workspace),
            ),
          for (final tab in group.tabs)
            TerminalTabRow(
              tab: tab,
              palette: palette,
              brightness: brightness,
              now: now,
              groupLabel: grouped
                  ? (group.label.isNotEmpty ? group.label : group.workspace)
                  : '',
              confirmCloseBeforeDismiss:
                  session.isCtrlDegraded || !session.isConnected,
              onSelect: () => onSelectTab(tab),
              onClose: () => onCloseTab(tab.id),
            ),
        ],
      ],
    );
  }

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);

    final allTabs = session.tabs;
    final hasMultiWorkspace = workspaces.length > 1;
    var selectedIndex = 0;
    TerminalTabWorkspace? selectedWorkspace;
    if (hasMultiWorkspace) {
      final index = workspaces.indexWhere(
        (item) => item.id == selectedWorkspaceId,
      );
      selectedIndex = index >= 0 ? index : 0;
      selectedWorkspace = workspaces[selectedIndex];
    }
    final actionError = session.tabActionFailure;

    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        if (hasMultiWorkspace && selectedWorkspace != null)
          TerminalTabWorkspaceBar(
            workspaces: workspaces,
            selectedWorkspaceId: selectedWorkspace.id,
            palette: palette,
            brightness: brightness,
            onSelectWorkspace: onSelectWorkspace,
          )
        else if (wideDialog) ...[
          Padding(
            padding: const EdgeInsets.fromLTRB(16, 10, 8, 10),
            child: Row(
              children: [
                Expanded(
                  child: Text(
                    _title(session.muxer, allTabs.length),
                    style: TextStyle(
                      color: foreground,
                      fontSize: 13.5,
                      fontWeight: FontWeight.w700,
                      letterSpacing: -0.1,
                    ),
                  ),
                ),
                if (onCloseDialog != null)
                  IconButton(
                    key: const ValueKey('terminalTabSelectorCloseDialog'),
                    tooltip: 'Close',
                    onPressed: onCloseDialog,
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
          Divider(height: 1, color: hairline),
        ] else
          Padding(
            padding: const EdgeInsets.fromLTRB(20, 0, 20, 8),
            child: Text(
              _title(session.muxer, allTabs.length),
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
              wideDialog ? 12 : 16,
              wideDialog || hasMultiWorkspace ? 8 : 0,
              wideDialog ? 12 : 16,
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
          child: hasMultiWorkspace && selectedWorkspace != null
              // Defaults to AlignmentDirectional.topStart so shorter
              // workspaces stay top-aligned below the workspace bar while
              // sizing the sheet to the tallest workspace.
              ? IndexedStack(
                  index: selectedIndex,
                  children: [
                    for (final ws in workspaces)
                      _buildWorkspaceTabList(
                        key: ValueKey('workspace-list:${ws.id}'),
                        tabs: ws.tabs,
                        hasMultiWorkspace: true,
                        muted: muted,
                        primary: false,
                      ),
                  ],
                )
              : _buildWorkspaceTabList(
                  tabs: allTabs,
                  hasMultiWorkspace: false,
                  muted: muted,
                ),
        ),
        Divider(height: 1, color: hairline),
        footer,
      ],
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

  bool get hasError => tabs.any((tab) => tab.status?.state == AgentState.error);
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
      TerminalTabGroup(folder, byFolder[folder]!, label: labels[folder] ?? ''),
  ];
}

/// Zero-extra-row horizontal scrollable underline tab bar replacing the sheet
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
        padding: const EdgeInsets.symmetric(horizontal: 16),
        child: Row(
          children: [
            for (var i = 0; i < widget.workspaces.length; i += 1) ...[
              if (i > 0) const SizedBox(width: 14),
              _WorkspaceUnderlineTab(
                key: _keyFor(widget.workspaces[i].id),
                workspace: widget.workspaces[i],
                selected: widget.workspaces[i].id == widget.selectedWorkspaceId,
                foreground: foreground,
                muted: muted,
                palette: widget.palette,
                brightness: widget.brightness,
                onTap: widget.onSelectWorkspace == null
                    ? null
                    : () => widget.onSelectWorkspace!(widget.workspaces[i].id),
              ),
            ],
          ],
        ),
      ),
    );
  }
}

class _WorkspaceUnderlineTab extends StatelessWidget {
  const _WorkspaceUnderlineTab({
    required this.workspace,
    required this.selected,
    required this.foreground,
    required this.muted,
    required this.palette,
    required this.brightness,
    required this.onTap,
    super.key,
  });

  final TerminalTabWorkspace workspace;
  final bool selected;
  final Color foreground;
  final Color muted;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final alertColor = workspace.hasBlocked
        ? agentStatusDotColor(AgentState.blocked, palette, brightness)
        : workspace.hasError
        ? agentStatusDotColor(AgentState.error, palette, brightness)
        : null;

    return InkWell(
      key: terminalTabWorkspaceTabKey(workspace.id),
      onTap: onTap,
      borderRadius: const BorderRadius.vertical(top: Radius.circular(6)),
      child: Stack(
        alignment: Alignment.bottomCenter,
        children: [
          Padding(
            padding: const EdgeInsets.fromLTRB(4, 2, 4, 10),
            child: Row(
              mainAxisSize: MainAxisSize.min,
              children: [
                Text(
                  workspace.displayLabel,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    color: selected ? foreground : muted,
                    fontSize: 15,
                    fontWeight: selected ? FontWeight.w800 : FontWeight.w600,
                  ),
                ),
                const SizedBox(width: 5),
                Text(
                  '${workspace.tabs.length}',
                  style: TextStyle(
                    color: selected
                        ? foreground.withValues(alpha: 0.62)
                        : muted.withValues(alpha: 0.72),
                    fontSize: 12,
                    fontWeight: FontWeight.w600,
                    fontFeatures: const [FontFeature.tabularFigures()],
                  ),
                ),
                if (alertColor != null) ...[
                  const SizedBox(width: 6),
                  AgentStatusDot(
                    key: terminalTabWorkspaceAlertDotKey(workspace.id),
                    color: alertColor,
                    size: 7,
                  ),
                ],
              ],
            ),
          ),
          Positioned(
            left: 2,
            right: 2,
            bottom: 0,
            child: AnimatedContainer(
              duration: const Duration(milliseconds: 140),
              height: 2,
              decoration: BoxDecoration(
                color: selected ? foreground : Colors.transparent,
                borderRadius: BorderRadius.circular(1),
              ),
            ),
          ),
        ],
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

  @override
  Widget build(BuildContext context) {
    final text = label.isNotEmpty
        ? label
        : (workspace.isEmpty ? 'Other' : workspace);
    return Padding(
      padding: const EdgeInsets.fromLTRB(8, 10, 4, 4),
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
            key: terminalTabSelectorGroupNewTabKey(workspace),
            tooltip: 'New tab in $text',
            onPressed: onNewTab,
            iconSize: 18,
            visualDensity: VisualDensity.compact,
            padding: EdgeInsets.zero,
            constraints: const BoxConstraints(minWidth: 32, minHeight: 32),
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
    final display = resolveTerminalTabDisplay(tab);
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
                        outlined:
                            shellLayoutClassOf(context).isTablet &&
                            agentStatusDotIsRing(status.state),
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
