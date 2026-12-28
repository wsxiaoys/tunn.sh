import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/agent_widgets.dart';

/// Leading machine icon well with a status dot at its bottom-right corner
/// (green online, amber sleeping, muted gray offline).
class RoomNodeStatusIndicator extends StatelessWidget {
  const RoomNodeStatusIndicator({
    required this.status,
    this.size = 32,
    super.key,
  });

  final NodeStatus status;
  final double size;

  static const Color onlineColor = Color(0xFF22C55E);
  static const Color sleepingColor = Color(0xFFF59E0B);

  @override
  Widget build(BuildContext context) {
    final colorScheme = Theme.of(context).colorScheme;
    final dotColor = switch (status) {
      NodeStatus.online => onlineColor,
      NodeStatus.sleeping => sleepingColor,
      NodeStatus.offline => colorScheme.outline,
    };
    final dotSize = size <= 30 ? 10.0 : 11.0;
    return SizedBox.square(
      dimension: size,
      child: Stack(
        clipBehavior: Clip.none,
        children: [
          TunnIconWell(
            size: size,
            child: Icon(
              Icons.computer_rounded,
              size: size * 0.56,
              color: colorScheme.onSurfaceVariant,
            ),
          ),
          Positioned(
            right: -2,
            bottom: -2,
            child: Container(
              key: const ValueKey('node-status-dot'),
              width: dotSize,
              height: dotSize,
              decoration: BoxDecoration(
                shape: BoxShape.circle,
                color: dotColor,
                border: Border.all(
                  color: colorScheme.surfaceContainerHighest,
                  width: 2,
                ),
              ),
            ),
          ),
        ],
      ),
    );
  }
}

/// Compact node row used inside grouped containers (Tier 2 online nodes,
/// expanded Sleeping/Offline sections, and the header of [RoomNodeGroupCard]).
class RoomCompactNodeRow extends StatelessWidget {
  const RoomCompactNodeRow({
    required this.node,
    required this.onOpenTerminal,
    this.onOpenNodeWeb,
    this.onTogglePin,
    this.isPinned = false,
    this.isGroupHeader = false,
    this.rowKey,
    super.key,
  });

  final RoomNode node;
  final VoidCallback onOpenTerminal;
  final VoidCallback? onOpenNodeWeb;
  final VoidCallback? onTogglePin;
  final bool isPinned;
  final bool isGroupHeader;
  final Key? rowKey;

  static String subtitleFor(RoomNode node) {
    final statusSubtitle = switch (node.status) {
      NodeStatus.online => node.platform.isEmpty ? 'online' : node.platform,
      NodeStatus.sleeping => 'sleeps · wakes on connect',
      NodeStatus.offline => 'offline',
    };
    return [
      statusSubtitle,
      if (node.note.isNotEmpty) node.note,
    ].join(' · ');
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final status = node.status;
    final tappable =
        status == NodeStatus.online || status == NodeStatus.sleeping;
    final subtitle = subtitleFor(node);

    final row = InkWell(
      key: rowKey,
      onTap: tappable ? onOpenTerminal : null,
      onLongPress: onTogglePin,
      child: ConstrainedBox(
        constraints: BoxConstraints(minHeight: isGroupHeader ? 54 : 50),
        child: Padding(
          padding: EdgeInsets.fromLTRB(
            TunnSpace.md,
            isGroupHeader ? 10 : 8,
            tappable || (status == NodeStatus.online && onOpenNodeWeb != null)
                ? TunnSpace.xs
                : TunnSpace.md,
            isGroupHeader ? 10 : 8,
          ),
          child: Row(
            children: [
              RoomNodeStatusIndicator(
                status: status,
                size: isGroupHeader ? 32 : 28,
              ),
              const SizedBox(width: TunnSpace.md),
              Expanded(
                child: Column(
                  mainAxisSize: MainAxisSize.min,
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Row(
                      children: [
                        Flexible(
                          child: Text(
                            node.name,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TunnListRow.titleStyleOf(context)?.copyWith(
                              fontSize: isGroupHeader ? 15 : 14.5,
                              fontWeight: isGroupHeader
                                  ? FontWeight.w700
                                  : FontWeight.w600,
                            ),
                          ),
                        ),
                        if (isPinned) ...[
                          const SizedBox(width: 5),
                          Tooltip(
                            message: 'Pinned node',
                            child: Icon(
                              Icons.push_pin_rounded,
                              key: ValueKey('room-node-pin:${node.name}'),
                              size: 13,
                              color: scheme.primary,
                            ),
                          ),
                        ],
                      ],
                    ),
                    const SizedBox(height: 1),
                    Text(
                      subtitle,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: theme.textTheme.bodySmall?.copyWith(
                        fontSize: 12,
                        color: scheme.onSurfaceVariant,
                      ),
                    ),
                  ],
                ),
              ),
              if (status == NodeStatus.online && onOpenNodeWeb != null) ...[
                const SizedBox(width: TunnSpace.xs),
                SizedBox.square(
                  dimension: 36,
                  child: Center(
                    child: TunnRowAction(
                      key: ValueKey('room-node-web:${node.name}'),
                      tooltip: 'Open web service on ${node.name}',
                      icon: Icons.public_rounded,
                      onPressed: onOpenNodeWeb,
                    ),
                  ),
                ),
              ],
              if (tappable)
                SizedBox(
                  width: 28,
                  height: 36,
                  child: Center(
                    child: Icon(
                      Icons.chevron_right_rounded,
                      size: 20,
                      color: scheme.onSurfaceVariant,
                    ),
                  ),
                ),
            ],
          ),
        ),
      ),
    );

    if (tappable) {
      return row;
    }
    return Opacity(opacity: 0.55, child: row);
  }
}

/// One Tier-1 grouped card pairing a node header with its nested child agents
/// and an optional collapsible footer for idle tabs.
class RoomNodeGroupCard extends StatelessWidget {
  const RoomNodeGroupCard({
    required this.node,
    required this.nonIdleAgents,
    required this.idleAgents,
    required this.collapseIdle,
    required this.idleExpanded,
    required this.isPinned,
    required this.palette,
    required this.now,
    required this.onOpenTerminal,
    required this.onToggleIdleExpanded,
    required this.onTogglePin,
    required this.agentRowBuilder,
    this.onOpenNodeWeb,
    super.key,
  });

  final RoomNode node;
  final List<RoomAgent> nonIdleAgents;
  final List<RoomAgent> idleAgents;
  final bool collapseIdle;
  final bool idleExpanded;
  final bool isPinned;
  final AppPalette palette;
  final DateTime now;
  final VoidCallback onOpenTerminal;
  final VoidCallback onToggleIdleExpanded;
  final VoidCallback onTogglePin;
  final Widget Function(RoomAgent agent) agentRowBuilder;
  final VoidCallback? onOpenNodeWeb;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final hasAnyAgents = nonIdleAgents.isNotEmpty || idleAgents.isNotEmpty;
    final visibleDirectAgents = collapseIdle
        ? nonIdleAgents
        : <RoomAgent>[...nonIdleAgents, ...idleAgents];
    final showIdleToggle = collapseIdle && idleAgents.isNotEmpty;

    final dividerColor = scheme.outlineVariant.withValues(alpha: 0.7);
    final childZoneColor = theme.brightness == Brightness.dark
        ? Color.alphaBlend(
            Colors.black.withValues(alpha: 0.16),
            scheme.surfaceContainerHighest,
          )
        : Color.alphaBlend(
            scheme.onSurface.withValues(alpha: 0.025),
            scheme.surfaceContainerHighest,
          );

    return Card(
      key: ValueKey('room-node-group:${node.name}'),
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(12),
        side: BorderSide(color: scheme.outlineVariant),
      ),
      clipBehavior: Clip.antiAlias,
      child: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          RoomCompactNodeRow(
            node: node,
            rowKey: ValueKey('room-node-header:${node.name}'),
            isPinned: isPinned,
            isGroupHeader: true,
            onOpenTerminal: onOpenTerminal,
            onOpenNodeWeb: onOpenNodeWeb,
            onTogglePin: onTogglePin,
          ),
          if (hasAnyAgents) ...[
            Divider(height: 1, thickness: 0.75, color: dividerColor),
            ColoredBox(
              color: childZoneColor,
              child: Column(
                mainAxisSize: MainAxisSize.min,
                crossAxisAlignment: CrossAxisAlignment.stretch,
                children: [
                  for (var i = 0; i < visibleDirectAgents.length; i++) ...[
                    if (i > 0)
                      Divider(
                        height: 1,
                        thickness: 0.5,
                        indent: 56,
                        endIndent: TunnSpace.md,
                        color: dividerColor,
                      ),
                    agentRowBuilder(visibleDirectAgents[i]),
                  ],
                  if (showIdleToggle) ...[
                    if (visibleDirectAgents.isNotEmpty)
                      Divider(
                        height: 1,
                        thickness: 0.5,
                        indent: TunnSpace.md,
                        endIndent: TunnSpace.md,
                        color: dividerColor,
                      ),
                    _IdleCollapseRow(
                      nodeName: node.name,
                      idleCount: idleAgents.length,
                      expanded: idleExpanded,
                      onTap: onToggleIdleExpanded,
                    ),
                    if (idleExpanded)
                      for (var i = 0; i < idleAgents.length; i++) ...[
                        Divider(
                          height: 1,
                          thickness: 0.5,
                          indent: 56,
                          endIndent: TunnSpace.md,
                          color: dividerColor,
                        ),
                        agentRowBuilder(idleAgents[i]),
                      ],
                  ],
                ],
              ),
            ),
          ],
        ],
      ),
    );
  }
}

class _IdleCollapseRow extends StatelessWidget {
  const _IdleCollapseRow({
    required this.nodeName,
    required this.idleCount,
    required this.expanded,
    required this.onTap,
  });

  final String nodeName;
  final int idleCount;
  final bool expanded;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final label = '$idleCount idle ${idleCount == 1 ? 'tab' : 'tabs'}';
    return InkWell(
      key: ValueKey('room-node-idle-toggle:$nodeName'),
      onTap: onTap,
      child: Padding(
        padding: const EdgeInsets.fromLTRB(
          TunnSpace.lg,
          8,
          TunnSpace.md,
          8,
        ),
        child: Row(
          children: [
            Icon(
              expanded
                  ? Icons.expand_more_rounded
                  : Icons.chevron_right_rounded,
              size: 16,
              color: scheme.onSurfaceVariant,
            ),
            const SizedBox(width: 6),
            Text(
              label,
              style: theme.textTheme.labelMedium?.copyWith(
                fontSize: 12,
                fontWeight: FontWeight.w500,
                color: scheme.onSurfaceVariant,
              ),
            ),
          ],
        ),
      ),
    );
  }
}

/// Nested child agent row rendered inside [RoomNodeGroupCard].
///
/// Omits the redundant `nodeName:` prefix since the agent sits directly beneath
/// its parent node header.
class RoomNestedAgentRow extends StatelessWidget {
  const RoomNestedAgentRow({
    required this.agent,
    required this.palette,
    required this.onTap,
    this.rowKey,
    this.relativeTime = '',
    super.key,
  });

  final RoomAgent agent;
  final AppPalette palette;
  final VoidCallback? onTap;
  final Key? rowKey;
  final String relativeTime;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final isUrgent =
        agent.state == AgentState.blocked || agent.state == AgentState.error;
    final isDone = agent.state == AgentState.done;
    final isWorking = agent.state == AgentState.working;
    final isIdle = agent.state == AgentState.idle;
    final urgentColor = isUrgent
        ? agentStatusColor(agent.state, palette, theme.brightness)
        : null;
    final iconColor =
        urgentColor ?? scheme.onSurface.withValues(alpha: isIdle ? 0.48 : 0.68);
    final leadingDotColor =
        urgentColor ?? scheme.onSurface.withValues(alpha: isIdle ? 0.34 : 0.48);

    final display = resolveAgentRowDisplay(
      title: agent.title,
      app: agent.app,
      status: agent.status,
      fallbackId: agent.tab,
      cwd: agent.cwd,
      cwdLabel: agent.cwdLabel,
      workspaceLabel: agent.workspaceLabel,
    );
    final locationLabel = resolveAgentLocationLabel(
      workspaceLabel: agent.workspaceLabel,
      cwd: agent.cwd,
      cwdLabel: agent.cwdLabel,
      primaryText: display.primaryText,
    );
    final showSecondaryMsg =
        display.secondaryMsg != null && !display.secondaryIsBlockedFallback;

    final baseTitleStyle = TunnListRow.titleStyleOf(context)?.copyWith(
      fontSize: 14,
      fontWeight: isIdle ? FontWeight.w500 : FontWeight.w600,
    );
    final TextStyle? titleStyle;
    if (isIdle) {
      titleStyle = baseTitleStyle?.copyWith(
        color: scheme.onSurface.withValues(alpha: 0.78),
      );
    } else if (display.primaryIsPrevMsg) {
      titleStyle = baseTitleStyle?.copyWith(
        color: scheme.onSurface.withValues(alpha: 0.78),
        fontWeight: FontWeight.w500,
      );
    } else if (display.primaryIsBlockedFallback && urgentColor != null) {
      titleStyle = baseTitleStyle?.copyWith(color: urgentColor);
    } else {
      titleStyle = baseTitleStyle;
    }

    final Widget? trailingStatus;
    if (isUrgent && urgentColor != null) {
      final pillLabel = display.primaryIsBlockedFallback
          ? 'Blocked'
          : agentStatusPillLabel(agent.status);
      trailingStatus = fittedAccessory(
        context,
        TunnStatusPill(label: pillLabel, color: urgentColor, compact: true),
      );
    } else if (isDone) {
      trailingStatus = Tooltip(
        message: agentStatusPillLabel(agent.status),
        child: AgentStatusDot(
          color: agentStatusDotColor(
            AgentState.done,
            palette,
            theme.brightness,
          )!,
          size: 8,
        ),
      );
    } else if (isWorking) {
      final progress = agent.status.progress;
      final workingDot = AgentStatusDot(
        color: scheme.onSurface.withValues(alpha: 0.45),
        size: 8,
      );
      trailingStatus = Tooltip(
        message: agentStatusPillLabel(agent.status),
        child: progress != null
            ? Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  Text(
                    '$progress%',
                    style: theme.textTheme.labelSmall?.copyWith(
                      color: scheme.onSurfaceVariant,
                      fontWeight: FontWeight.w500,
                      fontFeatures: const [FontFeature.tabularFigures()],
                    ),
                  ),
                  const SizedBox(width: 6),
                  workingDot,
                ],
              )
            : workingDot,
      );
    } else {
      trailingStatus = null;
    }

    final leading = TunnIconWell(
      size: 28,
      tint: urgentColor,
      child: agent.app.isNotEmpty
          ? AgentHarnessIcon(harness: agent.app, color: iconColor, size: 15)
          : AgentStatusDot(color: leadingDotColor, size: 8, outlined: isIdle),
    );

    final showBottomMeta = locationLabel.isNotEmpty || trailingStatus != null;

    return InkWell(
      key: rowKey,
      onTap: onTap,
      child: Padding(
        padding: const EdgeInsets.fromLTRB(
          TunnSpace.lg,
          9,
          TunnSpace.md,
          9,
        ),
        child: Row(
          crossAxisAlignment: CrossAxisAlignment.center,
          children: [
            leading,
            const SizedBox(width: TunnSpace.md),
            Expanded(
              child: Column(
                mainAxisSize: MainAxisSize.min,
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Row(
                    children: [
                      Expanded(
                        child: Text(
                          display.primaryText,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: titleStyle,
                        ),
                      ),
                      if (relativeTime.isNotEmpty) ...[
                        const SizedBox(width: TunnSpace.sm),
                        Text(
                          relativeTime,
                          style: theme.textTheme.labelSmall?.copyWith(
                            color: scheme.onSurfaceVariant,
                            fontFeatures: const [FontFeature.tabularFigures()],
                          ),
                        ),
                      ],
                    ],
                  ),
                  if (showSecondaryMsg) ...[
                    const SizedBox(height: 2),
                    Text(
                      display.secondaryMsg!,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: theme.textTheme.bodySmall?.copyWith(
                        fontSize: 12,
                        color:
                            agent.status.isBlocked &&
                                !display.secondaryIsPrevMsg &&
                                urgentColor != null
                            ? urgentColor
                            : display.secondaryIsPrevMsg
                            ? scheme.onSurfaceVariant.withValues(alpha: 0.72)
                            : scheme.onSurfaceVariant,
                      ),
                    ),
                  ],
                  if (showBottomMeta) ...[
                    const SizedBox(height: 4),
                    Row(
                      children: [
                        Expanded(
                          child: locationLabel.isNotEmpty
                              ? Text(
                                  locationLabel,
                                  maxLines: 1,
                                  overflow: TextOverflow.ellipsis,
                                  style: theme.textTheme.bodySmall?.copyWith(
                                    fontSize: 12,
                                    color: scheme.onSurfaceVariant,
                                  ),
                                )
                              : const SizedBox.shrink(),
                        ),
                        if (trailingStatus != null) ...[
                          const SizedBox(width: TunnSpace.sm),
                          trailingStatus,
                        ],
                      ],
                    ),
                  ],
                ],
              ),
            ),
          ],
        ),
      ),
    );
  }
}

/// Expandable disclosure card for collapsed `Sleeping (N)` / `Offline (M)`
/// node groups at the bottom of the Room list.
class RoomCollapsibleNodeSection extends StatelessWidget {
  const RoomCollapsibleNodeSection({
    required this.toggleKey,
    required this.label,
    required this.dotColor,
    required this.expanded,
    required this.onToggle,
    required this.children,
    super.key,
  });

  final Key toggleKey;
  final String label;
  final Color dotColor;
  final bool expanded;
  final VoidCallback onToggle;
  final List<Widget> children;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final dividerColor = scheme.outlineVariant.withValues(alpha: 0.7);

    return Card(
      elevation: 0,
      color: scheme.surfaceContainer,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(12),
        side: BorderSide(color: scheme.outlineVariant),
      ),
      clipBehavior: Clip.antiAlias,
      child: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          InkWell(
            key: toggleKey,
            onTap: onToggle,
            child: Padding(
              padding: const EdgeInsets.symmetric(
                horizontal: TunnSpace.md,
                vertical: 11,
              ),
              child: Row(
                children: [
                  Container(
                    width: 8,
                    height: 8,
                    decoration: BoxDecoration(
                      color: dotColor,
                      shape: BoxShape.circle,
                    ),
                  ),
                  const SizedBox(width: 10),
                  Expanded(
                    child: Text(
                      label,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: theme.textTheme.titleSmall?.copyWith(
                        fontSize: 13.5,
                        fontWeight: FontWeight.w600,
                        color: scheme.onSurfaceVariant,
                      ),
                    ),
                  ),
                  Icon(
                    expanded
                        ? Icons.expand_more_rounded
                        : Icons.chevron_right_rounded,
                    size: 20,
                    color: scheme.onSurfaceVariant,
                  ),
                ],
              ),
            ),
          ),
          if (expanded) ...[
            Divider(height: 1, thickness: 0.75, color: dividerColor),
            for (var i = 0; i < children.length; i++) ...[
              if (i > 0)
                Divider(
                  height: 1,
                  thickness: 0.5,
                  indent: 52,
                  endIndent: TunnSpace.md,
                  color: dividerColor,
                ),
              children[i],
            ],
          ],
        ],
      ),
    );
  }
}
