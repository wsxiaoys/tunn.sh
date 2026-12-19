import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

/// Renders an inline SSH-colon `host:location` label (`workstation-a:~/P/tunn.sh`)
/// with a slightly higher-contrast host prefix and single-line ellipsis.
///
/// When [location] is empty, renders only [nodeName]; when [nodeName] is empty,
/// renders only [location].
class AgentLocationText extends StatelessWidget {
  const AgentLocationText({
    required this.nodeName,
    this.location = '',
    this.style,
    super.key,
  });

  final String nodeName;
  final String location;
  final TextStyle? style;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final baseStyle =
        style ??
        theme.textTheme.bodySmall?.copyWith(color: scheme.onSurfaceVariant);
    final hostStyle = baseStyle?.copyWith(
      color: scheme.onSurface.withValues(alpha: 0.72),
      fontWeight: FontWeight.w500,
    );
    final colonStyle = baseStyle?.copyWith(
      color: scheme.onSurfaceVariant.withValues(alpha: 0.7),
    );

    final trimmedNode = nodeName.trim();
    final trimmedLocation = location.trim();
    if (trimmedNode.isEmpty && trimmedLocation.isEmpty) {
      return const SizedBox.shrink();
    }
    if (trimmedLocation.isEmpty) {
      return Text(
        trimmedNode,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: hostStyle,
      );
    }
    if (trimmedNode.isEmpty) {
      return Text(
        trimmedLocation,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: baseStyle,
      );
    }
    return Text.rich(
      TextSpan(
        style: baseStyle,
        children: [
          TextSpan(text: trimmedNode, style: hostStyle),
          TextSpan(text: ':', style: colonStyle),
          TextSpan(text: trimmedLocation),
        ],
      ),
      maxLines: 1,
      overflow: TextOverflow.ellipsis,
    );
  }
}

/// Bounds a status pill / accessory inside a non-flexible accessory slot so
/// narrow viewports (e.g. 320pt) scale it down instead of overflowing or
/// squeezing the title/subtitle to zero width.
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

/// Shared list row for an agent in Room's Agents section.
///
/// Uses the unified row grammar:
/// 1. Leading: harness icon (or status dot when `app` is unknown) in a
///    [TunnIconWell], tinted only for urgent (`blocked` / `error`) states.
/// 2. Primary line: resolved title (or promoted status `msg` when title is
///    generic/redundant with `app`) with optional relative elapsed time.
/// 3. Optional secondary `msg` when an explicit title occupies line 1.
/// 4. Bottom row: plain SSH-colon [AgentLocationText] on the left and a
///    state-appropriate trailing indicator on the right (compact chromatic pill
///    for `blocked` / `error`, muted mint dot for `done`, muted dot + optional
///    progress % for `working`, nothing for `idle`).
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
    final isUrgent =
        agent.state == AgentState.blocked || agent.state == AgentState.error;
    final isDone = agent.state == AgentState.done;
    final isWorking = agent.state == AgentState.working;
    final isIdle = agent.state == AgentState.idle;
    final urgentColor = isUrgent
        ? agentStatusColor(agent.state, palette, theme.brightness)
        : null;
    final iconColor =
        urgentColor ?? scheme.onSurface.withValues(alpha: isIdle ? 0.48 : 0.65);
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

    final baseTitleStyle = TunnListRow.titleStyleOf(context);
    final TextStyle? titleStyle;
    if (display.primaryIsPrevMsg) {
      titleStyle = baseTitleStyle?.copyWith(
        color: scheme.onSurface.withValues(alpha: 0.78),
        fontWeight: FontWeight.w500,
      );
    } else if (display.primaryIsBlockedFallback && urgentColor != null) {
      titleStyle = baseTitleStyle?.copyWith(color: urgentColor);
    } else {
      titleStyle = null;
    }

    final locationTag = AgentLocationText(
      nodeName: nodeName,
      location: locationLabel,
    );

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
      tint: urgentColor,
      child: agent.app.isNotEmpty
          ? AgentHarnessIcon(harness: agent.app, color: iconColor, size: 18)
          : AgentStatusDot(color: leadingDotColor, size: 10, outlined: isIdle),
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
            padding: const EdgeInsets.symmetric(
              horizontal: TunnSpace.md,
              vertical: 10,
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
                                    !display.secondaryIsPrevMsg &&
                                    urgentColor != null
                                ? urgentColor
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
                          if (trailingStatus != null) ...[
                            const SizedBox(width: TunnSpace.sm),
                            trailingStatus,
                          ],
                        ],
                      ),
                    ],
                  ),
                ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

enum RoomMenuAction { network, appearance, feedback, disconnect }

/// Shared AppBar actions (Refresh + Network / Appearance / Send feedback /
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
  required VoidCallback onDisconnect,
  VoidCallback? onOpenNetwork,
  String? networkSubtitle,
  VoidCallback? onSendFeedback,
  int activeWebTabCount = 0,
  VoidCallback? onOpenWebHub,
  Key webHubButtonKey = const ValueKey('room-appbar-web-hub'),
  Key webHubBadgeKey = const ValueKey('room-web-hub-badge'),
  bool bodyOwnsInitialLoading = false,
}) {
  final colorScheme = Theme.of(context).colorScheme;
  return [
    if (onOpenWebHub != null)
      IconButton(
        key: webHubButtonKey,
        tooltip: 'Web & browser',
        onPressed: onOpenWebHub,
        icon: Badge.count(
          key: webHubBadgeKey,
          count: activeWebTabCount,
          isLabelVisible: activeWebTabCount > 0,
          backgroundColor: colorScheme.surfaceContainerHighest,
          textColor: colorScheme.onSurface,
          child: const Icon(Icons.public_rounded),
        ),
      ),
    ListenableBuilder(
      listenable: controller,
      builder: (context, _) => TunnRefreshButton(
        key: const ValueKey('room-appbar-refresh'),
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
          case RoomMenuAction.network:
            onOpenNetwork?.call();
          case RoomMenuAction.appearance:
            onOpenAppearance();
          case RoomMenuAction.feedback:
            onSendFeedback?.call();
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
      itemBuilder: (context) {
        final theme = Theme.of(context);
        final scheme = theme.colorScheme;
        return [
          if (onOpenNetwork != null)
            PopupMenuItem<RoomMenuAction>(
              key: const ValueKey('room-menu-network'),
              value: RoomMenuAction.network,
              padding: const EdgeInsets.symmetric(horizontal: 18, vertical: 8),
              child: Column(
                mainAxisSize: MainAxisSize.min,
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  const Text('Network'),
                  if (networkSubtitle != null &&
                      networkSubtitle.isNotEmpty) ...[
                    const SizedBox(height: 2),
                    Text(
                      networkSubtitle,
                      key: const ValueKey('room-menu-network-subtitle'),
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: theme.textTheme.bodySmall?.copyWith(
                        color: scheme.onSurfaceVariant,
                      ),
                    ),
                  ],
                ],
              ),
            ),
          const PopupMenuItem(
            key: ValueKey('room-menu-appearance'),
            value: RoomMenuAction.appearance,
            padding: EdgeInsets.symmetric(horizontal: 18),
            child: Text('Appearance'),
          ),
          if (onSendFeedback != null)
            const PopupMenuItem(
              key: ValueKey('room-menu-send-feedback'),
              value: RoomMenuAction.feedback,
              padding: EdgeInsets.symmetric(horizontal: 18),
              child: Text('Send feedback'),
            ),
          const PopupMenuItem(
            value: RoomMenuAction.disconnect,
            padding: EdgeInsets.symmetric(horizontal: 18),
            child: Text('Disconnect'),
          ),
        ];
      },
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
