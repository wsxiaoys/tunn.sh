import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/ipad_mock/domain/ipad_mock_models.dart';

/// Expanded 292pt iPad sidebar featuring room header, Inbox destination,
/// segmented node filters, expandable node tree with nested agent tabs,
/// and a pinned footer utility bar.
class IpadExpandedSidebar extends StatelessWidget {
  const IpadExpandedSidebar({
    required this.controller,
    required this.onCollapse,
    super.key,
    this.isOverlay = false,
  });

  static const double width = 292;

  final IpadWorkspaceMockController controller;
  final VoidCallback onCollapse;
  final bool isOverlay;

  @override
  Widget build(BuildContext context) {
    final brightness = controller.brightness;
    final palette = controller.palette;
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);

    final filteredNodes = controller.filteredNodes;
    final unreadCount = controller.unreadInboxCount;
    final hasUrgentInbox = controller.attentionInboxCount > 0;
    final urgentColor = hasUrgentInbox
        ? agentStatusColor(AgentState.blocked, palette, brightness)!
        : accent;

    return Material(
      color: panel,
      elevation: isOverlay ? 16 : 0,
      child: Container(
        width: width,
        decoration: BoxDecoration(
          color: panel,
          border: Border(right: BorderSide(color: hairline)),
        ),
        child: Column(
          children: <Widget>[
            // macOS window traffic lights strip in Desktop preview mode
            if (controller.desktopMode)
              Padding(
                key: const Key('desktop_window_controls'),
                padding: const EdgeInsets.fromLTRB(14, 10, 12, 2),
                child: Row(
                  children: <Widget>[
                    const _MacTrafficLights(),
                    const Spacer(),
                    Text(
                      '~/.ssh/id_ed25519',
                      style: TextStyle(
                        color: muted.withValues(alpha: 0.78),
                        fontSize: 10.5,
                        fontFamily: 'IoskeleyMonoTermNerdFontMono',
                      ),
                    ),
                  ],
                ),
              ),

            // Top room header (tappable to open Room Info & Diagnostics modal)
            Padding(
              padding: EdgeInsets.fromLTRB(
                14,
                controller.desktopMode ? 8 : 12,
                10,
                10,
              ),
              child: Row(
                children: <Widget>[
                  Expanded(
                    child: InkWell(
                      key: const Key('sidebar_room_header'),
                      borderRadius: BorderRadius.circular(TunnRadius.well),
                      onTap: controller.openRoomInfo,
                      child: Padding(
                        padding: const EdgeInsets.symmetric(vertical: 2),
                        child: Row(
                          children: <Widget>[
                            const TunnGlyph(size: 24),
                            const SizedBox(width: 10),
                            Expanded(
                              child: Column(
                                crossAxisAlignment: CrossAxisAlignment.start,
                                mainAxisSize: MainAxisSize.min,
                                children: <Widget>[
                                  Text(
                                    controller.roomName,
                                    maxLines: 1,
                                    overflow: TextOverflow.ellipsis,
                                    style: TextStyle(
                                      color: fg,
                                      fontSize: 13.5,
                                      fontWeight: FontWeight.w700,
                                      letterSpacing: -0.1,
                                    ),
                                  ),
                                  const SizedBox(height: 1),
                                  Text(
                                    '${controller.onlineNodeCount}/${controller.nodes.length} online',
                                    style: TextStyle(
                                      color: muted,
                                      fontSize: 11,
                                      fontWeight: FontWeight.w500,
                                    ),
                                  ),
                                ],
                              ),
                            ),
                          ],
                        ),
                      ),
                    ),
                  ),
                  _SidebarIconButton(
                    key: const Key('sidebar_search_button'),
                    icon: Icons.search_rounded,
                    tooltip: 'Quick Switcher (⌘K)',
                    color: muted,
                    onPressed: controller.openQuickSwitcher,
                  ),
                  _SidebarIconButton(
                    key: const Key('sidebar_collapse_button'),
                    icon: isOverlay
                        ? Icons.close_rounded
                        : Icons.view_sidebar_outlined,
                    tooltip: isOverlay
                        ? 'Close Sidebar'
                        : 'Collapse to Rail (⌘\\)',
                    color: muted,
                    onPressed: onCollapse,
                  ),
                ],
              ),
            ),

            // Quick destinations: Inbox
            Padding(
              padding: const EdgeInsets.fromLTRB(10, 0, 10, 8),
              child: _InboxSidebarRow(
                selected: controller.destination == IpadMainDestination.inbox,
                badgeCount: unreadCount,
                badgeColor: urgentColor,
                palette: palette,
                brightness: brightness,
                onTap: controller.openInbox,
              ),
            ),

            Divider(height: 1, thickness: 1, color: hairline),

            // Nodes header + full-width segmented filter pills
            Padding(
              padding: const EdgeInsets.fromLTRB(12, 10, 12, 8),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.stretch,
                children: <Widget>[
                  const Padding(
                    padding: EdgeInsets.only(left: 2, bottom: 6),
                    child: TunnSectionLabel('Nodes'),
                  ),
                  _NodeFilterControl(
                    selected: controller.nodeFilter,
                    palette: palette,
                    brightness: brightness,
                    onChanged: controller.setNodeFilter,
                  ),
                ],
              ),
            ),

            // Expandable node tree
            Expanded(
              child: filteredNodes.isEmpty
                  ? Center(
                      child: Padding(
                        padding: const EdgeInsets.all(20),
                        child: Text(
                          'No nodes match this filter',
                          style: TextStyle(color: muted, fontSize: 12.5),
                        ),
                      ),
                    )
                  : ListView.builder(
                      padding: const EdgeInsets.fromLTRB(8, 2, 8, 12),
                      itemCount: filteredNodes.length,
                      itemBuilder: (context, index) {
                        final node = filteredNodes[index];
                        return _NodeTreeGroup(
                          node: node,
                          controller: controller,
                        );
                      },
                    ),
            ),

            // Footer utility bar
            Container(
              padding: const EdgeInsets.fromLTRB(10, 8, 10, 10),
              decoration: BoxDecoration(
                border: Border(top: BorderSide(color: hairline)),
              ),
              child: Row(
                children: <Widget>[
                  Expanded(
                    child: InkWell(
                      key: const Key('sidebar_exit_node_button'),
                      borderRadius: BorderRadius.circular(TunnRadius.well),
                      onTap: controller.toggleExitNode,
                      child: Container(
                        padding: const EdgeInsets.symmetric(
                          horizontal: 8,
                          vertical: 6,
                        ),
                        decoration: BoxDecoration(
                          color: controller.exitNodeEnabled
                              ? accent.withValues(alpha: 0.14)
                              : palette
                                    .panelElevatedFor(brightness)
                                    .withValues(alpha: 0.8),
                          borderRadius: BorderRadius.circular(TunnRadius.well),
                          border: Border.all(
                            color: controller.exitNodeEnabled
                                ? accent.withValues(alpha: 0.35)
                                : hairline,
                          ),
                        ),
                        child: Row(
                          mainAxisSize: MainAxisSize.min,
                          children: <Widget>[
                            Icon(
                              controller.exitNodeEnabled
                                  ? Icons.vpn_lock_rounded
                                  : Icons.public_rounded,
                              size: 14,
                              color: controller.exitNodeEnabled
                                  ? accent
                                  : muted,
                            ),
                            const SizedBox(width: 6),
                            Expanded(
                              child: Text(
                                controller.exitNodeLabel,
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: TextStyle(
                                  color: controller.exitNodeEnabled
                                      ? accent
                                      : fg,
                                  fontSize: 11.5,
                                  fontWeight: FontWeight.w600,
                                ),
                              ),
                            ),
                          ],
                        ),
                      ),
                    ),
                  ),
                  const SizedBox(width: 6),
                  _SidebarIconButton(
                    key: const Key('sidebar_palette_button'),
                    icon: Icons.palette_outlined,
                    tooltip: 'Cycle Palette (${palette.label})',
                    color: muted,
                    onPressed: controller.cyclePalette,
                  ),
                  _SidebarIconButton(
                    key: const Key('sidebar_brightness_button'),
                    icon: brightness == Brightness.dark
                        ? Icons.light_mode_outlined
                        : Icons.dark_mode_outlined,
                    tooltip: brightness == Brightness.dark
                        ? 'Switch to Light Mode'
                        : 'Switch to Dark Mode',
                    color: muted,
                    onPressed: controller.toggleBrightness,
                  ),
                ],
              ),
            ),
          ],
        ),
      ),
    );
  }
}

/// 56pt slim vertical navigation rail shown when collapsed or in portrait mode.
class IpadSlimRail extends StatelessWidget {
  const IpadSlimRail({
    required this.controller,
    required this.onExpand,
    super.key,
  });

  static const double width = 56;

  final IpadWorkspaceMockController controller;
  final VoidCallback onExpand;

  @override
  Widget build(BuildContext context) {
    final brightness = controller.brightness;
    final palette = controller.palette;
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final unreadCount = controller.unreadInboxCount;
    final urgentColor = agentStatusColor(
      AgentState.blocked,
      palette,
      brightness,
    )!;

    return Container(
      width: width,
      decoration: BoxDecoration(
        color: panel,
        border: Border(right: BorderSide(color: hairline)),
      ),
      child: Column(
        children: <Widget>[
          const SizedBox(height: 10),
          _SidebarIconButton(
            key: const Key('rail_expand_button'),
            icon: Icons.view_sidebar_rounded,
            tooltip: 'Expand Sidebar (⌘\\)',
            color: muted,
            onPressed: onExpand,
          ),
          const SizedBox(height: 6),
          // Inbox icon with badge
          Stack(
            clipBehavior: Clip.none,
            children: <Widget>[
              _RailTileButton(
                key: const Key('rail_inbox_button'),
                selected: controller.destination == IpadMainDestination.inbox,
                tooltip: 'Inbox',
                palette: palette,
                brightness: brightness,
                onTap: controller.openInbox,
                child: Icon(
                  Icons.inbox_rounded,
                  size: 19,
                  color: controller.destination == IpadMainDestination.inbox
                      ? accent
                      : muted,
                ),
              ),
              if (unreadCount > 0)
                Positioned(
                  right: -2,
                  top: -2,
                  child: Container(
                    padding: const EdgeInsets.symmetric(
                      horizontal: 4.5,
                      vertical: 1,
                    ),
                    decoration: BoxDecoration(
                      color: urgentColor,
                      borderRadius: BorderRadius.circular(999),
                    ),
                    child: Text(
                      '$unreadCount',
                      style: const TextStyle(
                        color: Colors.white,
                        fontSize: 9.5,
                        fontWeight: FontWeight.w700,
                      ),
                    ),
                  ),
                ),
            ],
          ),
          Padding(
            padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 10),
            child: Divider(height: 1, thickness: 1, color: hairline),
          ),
          // Node avatars
          Expanded(
            child: ListView.separated(
              padding: const EdgeInsets.symmetric(horizontal: 10),
              itemCount: controller.nodes.length,
              separatorBuilder: (_, _) => const SizedBox(height: 8),
              itemBuilder: (context, index) {
                final node = controller.nodes[index];
                final isSelected =
                    controller.destination == IpadMainDestination.terminal &&
                    controller.selectedNodeId == node.id;
                final statusColor = _nodeStatusColor(node, palette, brightness);
                final initials = node.name.length >= 2
                    ? node.name.substring(0, 2).toUpperCase()
                    : node.name.toUpperCase();
                return Stack(
                  clipBehavior: Clip.none,
                  children: <Widget>[
                    _RailTileButton(
                      key: Key('rail_node_${node.id}'),
                      selected: isSelected,
                      tooltip: node.name,
                      palette: palette,
                      brightness: brightness,
                      onTap: () => controller.selectNode(node.id),
                      child: Text(
                        initials,
                        style: TextStyle(
                          color: isSelected
                              ? accent
                              : palette.foregroundFor(brightness),
                          fontSize: 11.5,
                          fontWeight: FontWeight.w700,
                          letterSpacing: 0.3,
                        ),
                      ),
                    ),
                    Positioned(
                      right: 2,
                      bottom: 2,
                      child: AgentStatusDot(
                        color: statusColor,
                        size: 7.5,
                        ring: panel,
                      ),
                    ),
                    if (node.attentionCount > 0)
                      Positioned(
                        right: -1,
                        top: -1,
                        child: AgentStatusDot(
                          color: urgentColor,
                          size: 8.5,
                          ring: panel,
                        ),
                      ),
                  ],
                );
              },
            ),
          ),
          // Bottom utility icons
          _SidebarIconButton(
            key: const Key('rail_search_button'),
            icon: Icons.search_rounded,
            tooltip: 'Quick Switcher (⌘K)',
            color: muted,
            onPressed: controller.openQuickSwitcher,
          ),
          const SizedBox(height: 4),
          _SidebarIconButton(
            key: const Key('rail_brightness_button'),
            icon: brightness == Brightness.dark
                ? Icons.light_mode_outlined
                : Icons.dark_mode_outlined,
            tooltip: 'Toggle Theme',
            color: muted,
            onPressed: controller.toggleBrightness,
          ),
          const SizedBox(height: 10),
        ],
      ),
    );
  }
}

class _InboxSidebarRow extends StatelessWidget {
  const _InboxSidebarRow({
    required this.selected,
    required this.badgeCount,
    required this.badgeColor,
    required this.palette,
    required this.brightness,
    required this.onTap,
  });

  final bool selected;
  final int badgeCount;
  final Color badgeColor;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final accent = palette.accentFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    return Material(
      color: selected ? accent.withValues(alpha: 0.14) : Colors.transparent,
      borderRadius: BorderRadius.circular(TunnRadius.well),
      child: InkWell(
        key: const Key('sidebar_inbox_row'),
        borderRadius: BorderRadius.circular(TunnRadius.well),
        onTap: onTap,
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 8),
          child: Row(
            children: <Widget>[
              Icon(
                Icons.inbox_rounded,
                size: 17,
                color: selected ? accent : muted,
              ),
              const SizedBox(width: 10),
              Expanded(
                child: Text(
                  'Inbox',
                  style: TextStyle(
                    color: selected ? fg : fg.withValues(alpha: 0.9),
                    fontSize: 13.5,
                    fontWeight: selected ? FontWeight.w700 : FontWeight.w600,
                  ),
                ),
              ),
              if (badgeCount > 0)
                Container(
                  key: const Key('sidebar_inbox_badge'),
                  padding: const EdgeInsets.symmetric(
                    horizontal: 7,
                    vertical: 2,
                  ),
                  decoration: BoxDecoration(
                    color: badgeColor.withValues(alpha: 0.16),
                    borderRadius: BorderRadius.circular(999),
                    border: Border.all(
                      color: badgeColor.withValues(alpha: 0.4),
                    ),
                  ),
                  child: Text(
                    '$badgeCount',
                    style: TextStyle(
                      color: badgeColor,
                      fontSize: 11,
                      fontWeight: FontWeight.w700,
                    ),
                  ),
                ),
            ],
          ),
        ),
      ),
    );
  }
}

class _NodeFilterControl extends StatelessWidget {
  const _NodeFilterControl({
    required this.selected,
    required this.palette,
    required this.brightness,
    required this.onChanged,
  });

  final IpadNodeFilter selected;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<IpadNodeFilter> onChanged;

  @override
  Widget build(BuildContext context) {
    final hairline = palette.hairlineFor(brightness);
    final elevated = palette.panelElevatedFor(brightness);
    return Container(
      padding: const EdgeInsets.all(2),
      decoration: BoxDecoration(
        color: palette.canvasFor(brightness),
        borderRadius: BorderRadius.circular(TunnRadius.well),
        border: Border.all(color: hairline),
      ),
      child: Row(
        children: <Widget>[
          Expanded(child: _filterPill('All', IpadNodeFilter.all, elevated)),
          Expanded(
            child: _filterPill('Active', IpadNodeFilter.active, elevated),
          ),
          Expanded(
            child: _filterPill('Attention', IpadNodeFilter.attention, elevated),
          ),
        ],
      ),
    );
  }

  Widget _filterPill(String label, IpadNodeFilter value, Color activeBg) {
    final isSelected = selected == value;
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    return InkWell(
      key: Key('node_filter_${value.name}'),
      borderRadius: BorderRadius.circular(6),
      onTap: () => onChanged(value),
      child: Container(
        alignment: Alignment.center,
        padding: const EdgeInsets.symmetric(horizontal: 4, vertical: 4),
        decoration: BoxDecoration(
          color: isSelected ? activeBg : Colors.transparent,
          borderRadius: BorderRadius.circular(6),
        ),
        child: Text(
          label,
          maxLines: 1,
          overflow: TextOverflow.ellipsis,
          style: TextStyle(
            color: isSelected ? fg : muted,
            fontSize: 11,
            fontWeight: isSelected ? FontWeight.w700 : FontWeight.w500,
          ),
        ),
      ),
    );
  }
}

class _NodeTreeGroup extends StatelessWidget {
  const _NodeTreeGroup({
    required this.node,
    required this.controller,
  });

  final MockIpadNode node;
  final IpadWorkspaceMockController controller;

  @override
  Widget build(BuildContext context) {
    final brightness = controller.brightness;
    final palette = controller.palette;
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final isExpanded = node.isOnline && controller.isNodeExpanded(node.id);
    final isSelectedNode =
        controller.destination == IpadMainDestination.terminal &&
        controller.selectedNodeId == node.id;

    final statusColor = _nodeStatusColor(node, palette, brightness);
    final blockedColor = agentStatusColor(
      AgentState.blocked,
      palette,
      brightness,
    )!;
    final errorColor = agentStatusColor(AgentState.error, palette, brightness)!;

    return Padding(
      padding: const EdgeInsets.only(bottom: 4),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: <Widget>[
          // Node header row
          Material(
            color: isSelectedNode && !node.isOnline
                ? palette.accentFor(brightness).withValues(alpha: 0.12)
                : Colors.transparent,
            borderRadius: BorderRadius.circular(TunnRadius.well),
            child: InkWell(
              key: Key('node_header_${node.id}'),
              borderRadius: BorderRadius.circular(TunnRadius.well),
              onTap: () {
                if (node.isOnline) {
                  controller.toggleNodeExpanded(node.id);
                } else {
                  controller.selectNode(node.id);
                }
              },
              child: Padding(
                padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 6),
                child: Row(
                  children: <Widget>[
                    SizedBox(
                      width: 16,
                      child: node.isOnline
                          ? Icon(
                              isExpanded
                                  ? Icons.keyboard_arrow_down_rounded
                                  : Icons.keyboard_arrow_right_rounded,
                              size: 16,
                              color: muted,
                            )
                          : const SizedBox.shrink(),
                    ),
                    const SizedBox(width: 2),
                    AgentStatusDot(color: statusColor, size: 7.5),
                    const SizedBox(width: 8),
                    Expanded(
                      child: Column(
                        crossAxisAlignment: CrossAxisAlignment.start,
                        mainAxisSize: MainAxisSize.min,
                        children: <Widget>[
                          Text(
                            node.name,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TextStyle(
                              color: node.isOnline ? fg : muted,
                              fontSize: 13,
                              fontWeight: FontWeight.w600,
                            ),
                          ),
                          Text(
                            node.routeLabel,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TextStyle(
                              color: palette.subtleForegroundFor(brightness),
                              fontSize: 10.5,
                            ),
                          ),
                        ],
                      ),
                    ),
                    // Collapsed attention / tab count summary
                    if (node.isOnline && !isExpanded) ...<Widget>[
                      if (node.blockedCount > 0)
                        TunnStatusPill(
                          key: Key('node_collapsed_attention_${node.id}'),
                          label: '${node.blockedCount} blocked',
                          color: blockedColor,
                          compact: true,
                        )
                      else if (node.errorCount > 0)
                        TunnStatusPill(
                          key: Key('node_collapsed_attention_${node.id}'),
                          label: '${node.errorCount} error',
                          color: errorColor,
                          compact: true,
                        )
                      else
                        Text(
                          '${node.tabs.length} tabs',
                          style: TextStyle(color: muted, fontSize: 11),
                        ),
                      const SizedBox(width: 2),
                    ],
                    if (node.isOnline) ...<Widget>[
                      if (node.webPorts.isNotEmpty)
                        _CompactNodeAction(
                          key: Key('node_preview_${node.id}'),
                          icon: Icons.language_rounded,
                          tooltip: 'Preview :${node.webPorts.first}',
                          color: muted,
                          onPressed: () {
                            if (node.tabs.isNotEmpty) {
                              controller.selectTab(node.id, node.tabs.first.id);
                            }
                            controller.openWebPreview();
                          },
                        ),
                      _CompactNodeAction(
                        key: Key('node_add_tab_${node.id}'),
                        icon: Icons.add_rounded,
                        tooltip: 'New tab on ${node.name}',
                        color: muted,
                        onPressed: () => controller.addTab(node.id),
                      ),
                    ],
                  ],
                ),
              ),
            ),
          ),

          // Expanded nested tabs
          if (isExpanded && node.tabs.isNotEmpty)
            Container(
              margin: const EdgeInsets.only(left: 14, top: 2, bottom: 4),
              padding: const EdgeInsets.only(left: 8),
              decoration: BoxDecoration(
                border: Border(left: BorderSide(color: hairline)),
              ),
              child: Column(
                children: <Widget>[
                  for (final tab in node.tabs)
                    _SidebarTabRow(
                      tab: tab,
                      selected:
                          controller.destination ==
                              IpadMainDestination.terminal &&
                          controller.selectedTabId == tab.id,
                      palette: palette,
                      brightness: brightness,
                      onTap: () => controller.selectTab(node.id, tab.id),
                    ),
                ],
              ),
            ),
        ],
      ),
    );
  }
}

class _SidebarTabRow extends StatelessWidget {
  const _SidebarTabRow({
    required this.tab,
    required this.selected,
    required this.palette,
    required this.brightness,
    required this.onTap,
  });

  final MockIpadTab tab;
  final bool selected;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final accent = palette.accentFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final subtle = palette.subtleForegroundFor(brightness);
    final statusAccent = agentStatusColor(tab.state, palette, brightness);
    final dotColor = agentStatusDotColor(tab.state, palette, brightness);

    final iconColor = tab.needsAttention
        ? (statusAccent ?? muted)
        : (selected ? fg : muted);

    return Padding(
      padding: const EdgeInsets.only(bottom: 2),
      child: Material(
        color: selected
            ? Color.alphaBlend(
                accent.withValues(alpha: 0.14),
                palette.panelElevatedFor(brightness),
              )
            : Colors.transparent,
        borderRadius: BorderRadius.circular(TunnRadius.well),
        child: InkWell(
          key: Key('sidebar_tab_${tab.id}'),
          borderRadius: BorderRadius.circular(TunnRadius.well),
          onTap: onTap,
          child: Padding(
            padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 7),
            child: Row(
              children: <Widget>[
                Container(
                  width: 3,
                  height: 22,
                  decoration: BoxDecoration(
                    color: selected ? accent : Colors.transparent,
                    borderRadius: BorderRadius.circular(999),
                  ),
                ),
                const SizedBox(width: 7),
                AgentHarnessIcon(
                  harness: tab.harness,
                  color: iconColor,
                  size: 15,
                ),
                const SizedBox(width: 8),
                Expanded(
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    mainAxisSize: MainAxisSize.min,
                    children: <Widget>[
                      Text(
                        tab.title,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(
                          color: selected ? fg : fg.withValues(alpha: 0.9),
                          fontSize: 12.5,
                          fontWeight: selected
                              ? FontWeight.w700
                              : FontWeight.w500,
                        ),
                      ),
                      Text(
                        tab.cwd,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(
                          color: subtle,
                          fontSize: 10.5,
                          fontFamily: 'IoskeleyMonoTermNerdFontMono',
                        ),
                      ),
                    ],
                  ),
                ),
                const SizedBox(width: 6),
                _buildTrailingStatus(statusAccent, dotColor, muted),
              ],
            ),
          ),
        ),
      ),
    );
  }

  Widget _buildTrailingStatus(
    Color? statusAccent,
    Color? dotColor,
    Color muted,
  ) {
    return switch (tab.state) {
      AgentState.blocked => TunnStatusPill(
        label: 'Blocked',
        color: statusAccent!,
        compact: true,
      ),
      AgentState.error => TunnStatusPill(
        label: 'Error',
        color: statusAccent!,
        compact: true,
      ),
      AgentState.working => Row(
        mainAxisSize: MainAxisSize.min,
        children: <Widget>[
          if (tab.progress != null)
            Text(
              '${tab.progress}%',
              style: TextStyle(
                color: muted,
                fontSize: 10.5,
                fontWeight: FontWeight.w600,
                fontFeatures: const <FontFeature>[FontFeature.tabularFigures()],
              ),
            ),
          if (dotColor != null) ...<Widget>[
            const SizedBox(width: 5),
            AgentStatusDot(color: dotColor, size: 6.5),
          ],
        ],
      ),
      AgentState.done =>
        dotColor != null
            ? AgentStatusDot(color: dotColor, size: 7)
            : const SizedBox.shrink(),
      AgentState.idle => const SizedBox.shrink(),
    };
  }
}

class _RailTileButton extends StatelessWidget {
  const _RailTileButton({
    required this.selected,
    required this.tooltip,
    required this.palette,
    required this.brightness,
    required this.onTap,
    required this.child,
    super.key,
  });

  final bool selected;
  final String tooltip;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onTap;
  final Widget child;

  @override
  Widget build(BuildContext context) {
    final accent = palette.accentFor(brightness);
    return Tooltip(
      message: tooltip,
      child: Material(
        color: selected
            ? accent.withValues(alpha: 0.16)
            : palette.panelElevatedFor(brightness).withValues(alpha: 0.7),
        borderRadius: BorderRadius.circular(TunnRadius.well),
        child: InkWell(
          borderRadius: BorderRadius.circular(TunnRadius.well),
          onTap: onTap,
          child: Container(
            width: 36,
            height: 36,
            alignment: Alignment.center,
            decoration: BoxDecoration(
              borderRadius: BorderRadius.circular(TunnRadius.well),
              border: Border.all(
                color: selected
                    ? accent.withValues(alpha: 0.45)
                    : palette.hairlineFor(brightness),
              ),
            ),
            child: child,
          ),
        ),
      ),
    );
  }
}

class _SidebarIconButton extends StatelessWidget {
  const _SidebarIconButton({
    required this.icon,
    required this.tooltip,
    required this.color,
    required this.onPressed,
    super.key,
  });

  final IconData icon;
  final String tooltip;
  final Color color;
  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    return IconButton(
      tooltip: tooltip,
      icon: Icon(icon, size: 18, color: color),
      onPressed: onPressed,
      style: IconButton.styleFrom(
        fixedSize: const Size.square(32),
        minimumSize: const Size.square(32),
        padding: EdgeInsets.zero,
        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
      ),
    );
  }
}

class _CompactNodeAction extends StatelessWidget {
  const _CompactNodeAction({
    required this.icon,
    required this.tooltip,
    required this.color,
    required this.onPressed,
    super.key,
  });

  final IconData icon;
  final String tooltip;
  final Color color;
  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    return IconButton(
      tooltip: tooltip,
      icon: Icon(icon, size: 16, color: color),
      onPressed: onPressed,
      style: IconButton.styleFrom(
        fixedSize: const Size.square(26),
        minimumSize: const Size.square(26),
        padding: EdgeInsets.zero,
        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
      ),
    );
  }
}

Color _nodeStatusColor(
  MockIpadNode node,
  AppPalette palette,
  Brightness brightness,
) {
  return switch (node.status) {
    MockNodeStatus.online => palette.success,
    MockNodeStatus.sleeping => palette.warningFor(brightness),
    MockNodeStatus.offline => palette.subtleForegroundFor(brightness),
  };
}


class _MacTrafficLights extends StatelessWidget {
  const _MacTrafficLights();

  @override
  Widget build(BuildContext context) {
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: const <Widget>[
        _TrafficDot(Color(0xFFFF5F57)),
        SizedBox(width: 7),
        _TrafficDot(Color(0xFFFEBC2E)),
        SizedBox(width: 7),
        _TrafficDot(Color(0xFF28C840)),
      ],
    );
  }
}

class _TrafficDot extends StatelessWidget {
  const _TrafficDot(this.color);

  final Color color;

  @override
  Widget build(BuildContext context) {
    return Container(
      width: 11,
      height: 11,
      decoration: BoxDecoration(
        color: color,
        shape: BoxShape.circle,
      ),
    );
  }
}
