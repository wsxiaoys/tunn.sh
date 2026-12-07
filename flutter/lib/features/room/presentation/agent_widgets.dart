import 'dart:async';

import 'package:conduit/core/domain/agent_display.dart';
import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/core/presentation/agent_harness_icon.dart';
import 'package:conduit/core/presentation/agent_status_dot.dart';
import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/presentation/tunn_loading.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:flutter/material.dart';

/// A subtle muted pill tag showing a node's name, used in Inbox and Room agent
/// row subtitles instead of middot or slash separators.
class NodeTagChip extends StatelessWidget {
  const NodeTagChip({required this.name, this.onCard = false, super.key});

  final String name;

  /// Whether the chip sits inside a card (`surfaceContainerHighest`) rather
  /// than directly on the canvas backdrop.
  final bool onCard;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final background = onCard
        ? Color.alphaBlend(
            scheme.onSurface.withValues(alpha: 0.08),
            scheme.surfaceContainerHigh,
          )
        : scheme.surfaceContainerHighest;
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 1.5),
      decoration: BoxDecoration(
        color: background,
        borderRadius: BorderRadius.circular(5),
        border: Border.all(
          color: scheme.outlineVariant.withValues(alpha: 0.7),
          width: 0.5,
        ),
      ),
      child: Text(
        name,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.labelSmall?.copyWith(
          color: scheme.onSurfaceVariant,
          fontWeight: FontWeight.w500,
          letterSpacing: 0.1,
        ),
      ),
    );
  }
}

/// Renders an optional workspace label followed by a subtle [NodeTagChip]
/// without middot or slash separators. When [workspace] is empty, renders only
/// the [NodeTagChip].
class WorkspaceNodeTag extends StatelessWidget {
  const WorkspaceNodeTag({
    required this.nodeName,
    this.workspace = '',
    this.onCard = false,
    this.workspaceStyle,
    super.key,
  });

  final String nodeName;
  final String workspace;
  final bool onCard;
  final TextStyle? workspaceStyle;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final chip = NodeTagChip(name: nodeName, onCard: onCard);
    if (workspace.isEmpty) {
      return Align(alignment: Alignment.centerLeft, child: chip);
    }
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        Flexible(
          child: Text(
            workspace,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style:
                workspaceStyle ??
                theme.textTheme.bodySmall?.copyWith(
                  color: scheme.onSurfaceVariant,
                ),
          ),
        ),
        const SizedBox(width: 6),
        Flexible(child: chip),
      ],
    );
  }
}

/// Bounds a status pill / accessory inside `TunnListRow`'s non-flexible
/// accessory slot so narrow viewports (e.g. 320pt) scale it down instead of
/// overflowing or squeezing the title/subtitle to zero width.
Widget fittedAccessory(BuildContext context, Widget child) {
  final maxWidth = (MediaQuery.sizeOf(context).width * 0.42).clamp(96.0, 220.0);
  return ConstrainedBox(
    constraints: BoxConstraints(maxWidth: maxWidth),
    child: FittedBox(
      fit: BoxFit.scaleDown,
      alignment: Alignment.centerRight,
      child: child,
    ),
  );
}

/// Shared list row for an agent across Inbox and Room's Agents section.
///
/// Uses the unified 4-slot layout:
/// 1. Leading: harness icon (or status dot when `app` is unknown) in a
///    status-tinted [TunnIconWell].
/// 2. Primary line: resolved title (or promoted status `msg` when title is
///    generic/redundant with `app`).
/// 3. Subtitle: optional secondary `msg` (when an explicit title occupies line
///    1) above a [WorkspaceNodeTag] showing location + node chip.
/// 4. Accessory: structured status pill (with optional working progress %) and
///    compact elapsed time.
class AgentListRow extends StatelessWidget {
  const AgentListRow({
    required this.nodeName,
    required this.agent,
    required this.palette,
    required this.onTap,
    this.rowKey,
    this.relativeTime = '',
    super.key,
  });

  final String nodeName;
  final RoomAgent agent;
  final AppPalette palette;
  final VoidCallback? onTap;
  final Key? rowKey;
  final String relativeTime;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final statusColor = agentStatusColor(
      agent.state,
      palette,
      theme.brightness,
    );
    final isPassive = statusColor == null;
    final isIdle = agent.state == AgentState.idle;
    // Passive states (working / idle) do not need human attention, so they
    // render in toned-down achromatic surface foreground shades rather than a
    // semantic accent or palette-tinted muted token.
    final pillColor =
        statusColor ?? scheme.onSurface.withValues(alpha: isIdle ? 0.48 : 0.65);
    final leadingDotColor =
        statusColor ?? scheme.onSurface.withValues(alpha: isIdle ? 0.34 : 0.48);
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

    final baseTitleStyle = TunnListRow.titleStyleOf(context);
    final TextStyle? titleStyle;
    if (display.primaryIsPrevMsg) {
      titleStyle = baseTitleStyle?.copyWith(
        color: scheme.onSurface.withValues(alpha: 0.78),
        fontWeight: FontWeight.w500,
      );
    } else if (display.primaryIsBlockedFallback) {
      titleStyle = baseTitleStyle?.copyWith(color: pillColor);
    } else {
      titleStyle = null;
    }

    final locationTag = WorkspaceNodeTag(
      nodeName: nodeName,
      workspace: locationLabel,
      onCard: true,
    );
    final pillLabel = display.primaryIsBlockedFallback
        ? 'Blocked'
        : agentStatusPillLabel(agent.status);
    final pill = TunnStatusPill(
      label: pillLabel,
      color: pillColor,
      subtle: isPassive,
      outlinedDot: isIdle,
    );

    final leading = TunnIconWell(
      tint: statusColor,
      child: agent.app.isNotEmpty
          ? AgentHarnessIcon(harness: agent.app, color: pillColor, size: 18)
          : AgentStatusDot(
              color: leadingDotColor,
              size: 10,
              outlined: isIdle,
            ),
    );

    return Card(
      key: rowKey,
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onTap,
        child: ConstrainedBox(
          constraints: const BoxConstraints(minHeight: tunnRowMinHeight),
          child: Padding(
            padding: EdgeInsets.fromLTRB(
              TunnSpace.md,
              10,
              onTap != null ? TunnSpace.sm : TunnSpace.md,
              10,
            ),
            child: Row(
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
                              style: titleStyle ?? baseTitleStyle,
                            ),
                          ),
                          if (relativeTime.isNotEmpty) ...[
                            const SizedBox(width: TunnSpace.sm),
                            Text(
                              relativeTime,
                              style: theme.textTheme.labelSmall?.copyWith(
                                color: scheme.onSurfaceVariant,
                                fontFeatures: const [
                                  FontFeature.tabularFigures(),
                                ],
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
                            color:
                                agent.status.isBlocked &&
                                    !display.secondaryIsPrevMsg
                                ? pillColor
                                : display.secondaryIsPrevMsg
                                ? scheme.onSurfaceVariant.withValues(
                                    alpha: 0.72,
                                  )
                                : scheme.onSurfaceVariant,
                          ),
                        ),
                      ],
                      const SizedBox(height: 5),
                      Row(
                        children: [
                          Expanded(child: locationTag),
                          const SizedBox(width: TunnSpace.sm),
                          fittedAccessory(context, pill),
                        ],
                      ),
                    ],
                  ),
                ),
                if (onTap != null) ...[
                  const SizedBox(width: TunnSpace.xs),
                  Icon(
                    Icons.chevron_right_rounded,
                    size: 20,
                    color: scheme.onSurfaceVariant,
                  ),
                ],
              ],
            ),
          ),
        ),
      ),
    );
  }
}

enum RoomMenuAction { appearance, liveActivity, lock, disconnect }

/// Shared AppBar actions (Refresh + Appearance / Live Activity / Lock /
/// Disconnect menu) for the Room, Inbox, and Browser tabs.
///
/// Pass [bodyOwnsInitialLoading] = true when the tab renders a full-surface
/// loading overlay while `controller.room == null`, so the AppBar refresh
/// button does not display a competing spinner during cold-start connect.
List<Widget> buildRoomAppBarActions({
  required BuildContext context,
  required RoomController controller,
  required bool Function() hasOpenWork,
  required VoidCallback onOpenAppearance,
  VoidCallback? onOpenLiveActivity,
  required VoidCallback onLock,
  required VoidCallback onDisconnect,
  bool bodyOwnsInitialLoading = false,
}) {
  return [
    ListenableBuilder(
      listenable: controller,
      builder: (context, _) => TunnRefreshButton(
        key: const ValueKey('room-appbar-refresh'),
        tooltip: 'Refresh',
        busy: controller.status == RoomStatus.connecting,
        suppressed:
            controller.refreshTrigger == RefreshTrigger.pull ||
            (bodyOwnsInitialLoading && controller.room == null),
        onPressed: controller.refresh,
      ),
    ),
    PopupMenuButton<RoomMenuAction>(
      position: PopupMenuPosition.under,
      offset: const Offset(0, 12),
      constraints: const BoxConstraints(minWidth: 224, maxWidth: 280),
      menuPadding: const EdgeInsets.symmetric(vertical: 6),
      onSelected: (action) {
        switch (action) {
          case RoomMenuAction.appearance:
            onOpenAppearance();
          case RoomMenuAction.liveActivity:
            onOpenLiveActivity?.call();
          case RoomMenuAction.lock:
            onLock();
          case RoomMenuAction.disconnect:
            unawaited(
              _confirmAndDisconnect(
                context: context,
                hasOpenWork: hasOpenWork,
                onDisconnect: onDisconnect,
              ),
            );
        }
      },
      itemBuilder: (context) => [
        const PopupMenuItem(
          value: RoomMenuAction.appearance,
          padding: EdgeInsets.symmetric(horizontal: 18),
          child: Text('Appearance'),
        ),
        if (onOpenLiveActivity != null)
          const PopupMenuItem(
            value: RoomMenuAction.liveActivity,
            padding: EdgeInsets.symmetric(horizontal: 18),
            child: Text('Live Activity'),
          ),
        const PopupMenuItem(
          value: RoomMenuAction.lock,
          padding: EdgeInsets.symmetric(horizontal: 18),
          child: Text('Lock'),
        ),
        const PopupMenuItem(
          value: RoomMenuAction.disconnect,
          padding: EdgeInsets.symmetric(horizontal: 18),
          child: Text('Disconnect'),
        ),
      ],
    ),
  ];
}

Future<void> _confirmAndDisconnect({
  required BuildContext context,
  required bool Function() hasOpenWork,
  required VoidCallback onDisconnect,
}) async {
  if (hasOpenWork()) {
    final confirmed = await showDialog<bool>(
      context: context,
      builder: (context) => AlertDialog(
        title: const Text('Disconnect?'),
        content: const Text(
          'This closes your open terminal sessions and browser tabs and '
          'returns to the connection screen.',
        ),
        actions: [
          TextButton(
            onPressed: () => Navigator.of(context).pop(false),
            child: const Text('Cancel'),
          ),
          FilledButton(
            onPressed: () => Navigator.of(context).pop(true),
            child: const Text('Disconnect'),
          ),
        ],
      ),
    );
    if (confirmed ?? false) {
      onDisconnect();
    }
    return;
  }
  onDisconnect();
}
