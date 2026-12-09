import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/agent_display.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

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

/// The subtle degraded-control-channel notice banner inside the tab sheet.
const terminalTabDegradedNoticeKey = Key('terminalTabDegradedNotice');

/// The compact Reconnect action button inside the tab sheet's degraded banner.
const terminalTabDegradedReconnectKey = Key('terminalTabDegradedReconnect');

/// The inline tab-action failure banner inside the tab sheet.
const terminalTabActionErrorKey = Key('terminalTabActionError');

/// The live tabs list view inside the tab selector bottom sheet: header,
/// error/degraded banner, grouped tab rows, and bottom footer bar.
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
    this.onReconnect,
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
  final VoidCallback? onReconnect;

  static String _title(String muxer, int count) {
    final noun = count == 1 ? 'tab' : 'tabs';
    return muxer.isEmpty ? '$count $noun' : '$count $noun · $muxer';
  }

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);

    final tabs = session.tabs;
    final groups = groupTerminalTabs(tabs);
    final grouped = groups.length > 1 || groups.first.workspace.isNotEmpty;
    final degraded = session.isCtrlDegraded || session.isUsingSnapshotTabs;
    final actionError = session.tabActionFailure;

    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Padding(
          padding: const EdgeInsets.fromLTRB(20, 0, 20, 8),
          child: Text(
            _title(session.muxer, tabs.length),
            style: TextStyle(
              color: foreground,
              fontSize: 15,
              fontWeight: FontWeight.w800,
            ),
          ),
        ),
        if (actionError != null)
          Padding(
            padding: const EdgeInsets.fromLTRB(16, 0, 16, 8),
            child: TerminalTabSheetStatusBanner(
              key: terminalTabActionErrorKey,
              icon: Icons.error_outline_rounded,
              color: palette.dangerFor(brightness),
              textColor: foreground,
              message: actionError,
              actionLabel: degraded && onReconnect != null ? 'Reconnect' : null,
              onAction: degraded ? onReconnect : null,
              actionKey: degraded && onReconnect != null
                  ? terminalTabDegradedReconnectKey
                  : null,
            ),
          )
        else if (degraded)
          Padding(
            padding: const EdgeInsets.fromLTRB(16, 0, 16, 8),
            child: TerminalTabSheetStatusBanner(
              key: terminalTabDegradedNoticeKey,
              icon: Icons.sync_problem_rounded,
              color: palette.warningFor(brightness),
              textColor: muted,
              message: session.isUsingSnapshotTabs
                  ? 'Control channel unavailable · showing room snapshot'
                  : 'Control channel unavailable · retrying',
              actionLabel: onReconnect != null ? 'Reconnect' : null,
              onAction: onReconnect,
              actionKey: terminalTabDegradedReconnectKey,
            ),
          ),
        Flexible(
          child: tabs.isEmpty
              ? Padding(
                  padding: const EdgeInsets.all(20),
                  child: Text('No tabs', style: TextStyle(color: muted)),
                )
              : ListView(
                  shrinkWrap: true,
                  padding: const EdgeInsets.fromLTRB(12, 0, 12, 8),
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
                              ? (group.label.isNotEmpty
                                    ? group.label
                                    : group.workspace)
                              : '',
                          confirmCloseBeforeDismiss:
                              session.isUsingSnapshotTabs,
                          onSelect: () => onSelectTab(tab),
                          onClose: () => onCloseTab(tab.id),
                        ),
                    ],
                  ],
                ),
        ),
        Divider(height: 1, color: hairline),
        footer,
      ],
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

/// Inline status banner inside the tab selector sheet (action error or
/// degraded control channel notice).
class TerminalTabSheetStatusBanner extends StatelessWidget {
  const TerminalTabSheetStatusBanner({
    required this.icon,
    required this.color,
    required this.textColor,
    required this.message,
    this.actionLabel,
    this.onAction,
    this.actionKey,
    super.key,
  });

  final IconData icon;
  final Color color;
  final Color textColor;
  final String message;
  final String? actionLabel;
  final VoidCallback? onAction;
  final Key? actionKey;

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
          if (actionLabel != null && onAction != null) ...[
            const SizedBox(width: 8),
            TextButton(
              key: actionKey,
              onPressed: onAction,
              style: TextButton.styleFrom(
                foregroundColor: color,
                padding: const EdgeInsets.symmetric(
                  horizontal: 8,
                  vertical: 4,
                ),
                minimumSize: Size.zero,
                tapTargetSize: MaterialTapTargetSize.shrinkWrap,
              ),
              child: Text(
                actionLabel!,
                style: const TextStyle(
                  fontSize: 12,
                  fontWeight: FontWeight.w600,
                ),
              ),
            ),
          ],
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
    final rawCwdLabel = trimmedCwd.isNotEmpty
        ? fishShortenPath(trimmedCwd)
        : tab.cwdLabel.trim();
    final effectiveCwdLabel =
        rawCwdLabel.isNotEmpty &&
            rawCwdLabel != groupLabel &&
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
