import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/agent_widgets.dart';
import 'package:tunn_app/features/room/presentation/inbox_page_params.dart';
import 'package:tunn_app/features/room/presentation/relay_host_key_dialog.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

export 'package:tunn_app/features/room/presentation/inbox_page_params.dart';

/// Single-stream agent reminder inbox across all nodes in the room:
/// 1. `Needs Action` pinned at the top for live `blocked` / `error` items.
/// 2. `Recent` chronological activity feed below so resolved/read entries stay
///    scannable instead of vanishing into a blank screen.
class InboxPage extends StatelessWidget {
  const InboxPage({
    required this.controller,
    required this.hasOpenWork,
    required this.palette,
    required this.entries,
    required this.actions,
    this.pushHint = const InboxPushHintConfig(),
    this.options = const InboxPageOptions(),
    super.key,
  });

  final RoomController controller;
  final bool Function() hasOpenWork;
  final AppPalette palette;
  final List<InboxEntry> entries;
  final InboxPageActions actions;
  final InboxPushHintConfig pushHint;
  final InboxPageOptions options;

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        final room = controller.room;
        final projection = room == null
            ? null
            : (options.projectRoom?.call(room) ?? projectInbox(room, entries));
        final showMarkAllRead =
            projection != null && projection.hasMarkableUnreadItems;

        return Scaffold(
          appBar: AppBar(
            title: const Text('Inbox'),
            actions: [
              if (showMarkAllRead)
                IconButton(
                  key: const ValueKey('inbox-mark-all-read'),
                  icon: const Icon(Icons.done_all_rounded),
                  tooltip: 'Mark all read',
                  onPressed: actions.onMarkAllRead,
                ),
              ...buildRoomAppBarActions(
                context: context,
                controller: controller,
                hasOpenWork: hasOpenWork,
                onOpenAppearance: actions.onOpenAppearance,
                onOpenNetwork: actions.onOpenNetwork,
                networkSubtitle: actions.networkSubtitle,
                onSendFeedback: actions.onSendFeedback,
                onDisconnect: actions.onDisconnect,
                bodyOwnsInitialLoading: true,
              ),
            ],
          ),
          body: TunnBackdrop(
            palette: palette,
            child: SafeArea(
              child: _buildBody(context, room: room, projection: projection),
            ),
          ),
        );
      },
    );
  }

  Widget _buildBody(
    BuildContext context, {
    required RoomInfo? room,
    required InboxProjection? projection,
  }) {
    if (room == null || projection == null) {
      if (controller.status == RoomStatus.error) {
        return _InboxErrorState(
          message: controller.errorMessage ?? 'Could not load the room.',
          isHostKeyMismatch: controller.isHostKeyMismatch,
          onRetry: controller.refresh,
          onReenroll: actions.onDisconnect,
          onResetHostKey: () => unawaited(
            confirmResetRelayHostKey(context, controller),
          ),
        );
      }
      return const TunnSurfaceOverlay(
        loading: true,
        title: 'Connecting to your room…',
      );
    }

    final colorScheme = Theme.of(context).colorScheme;
    final now = options.clock();
    final deniedHint = pushHint.show
        ? _PushDeniedHintBanner(
            onOpenSettings: pushHint.onOpenSettings,
            onDismiss: pushHint.onDismiss,
          )
        : null;

    if (projection.isEmpty) {
      return RefreshIndicator(
        color: colorScheme.primary,
        onRefresh: controller.pullRefresh,
        child: LayoutBuilder(
          builder: (context, constraints) => SingleChildScrollView(
            physics: const AlwaysScrollableScrollPhysics(),
            child: ConstrainedBox(
              constraints: BoxConstraints(minHeight: constraints.maxHeight),
              child: Column(
                mainAxisAlignment: MainAxisAlignment.spaceBetween,
                children: [
                  if (deniedHint != null)
                    Padding(
                      padding: const EdgeInsets.fromLTRB(
                        TunnSpace.lg,
                        TunnSpace.md,
                        TunnSpace.lg,
                        0,
                      ),
                      child: deniedHint,
                    )
                  else
                    const SizedBox.shrink(),
                  _InboxEmptyState(
                    workingCount: projection.workingCount,
                    idleCount: projection.idleCount,
                    onOpenRoomTab: actions.onOpenRoomTab,
                  ),
                  if (controller.errorMessage != null)
                    Padding(
                      padding: const EdgeInsets.fromLTRB(
                        TunnSpace.lg,
                        0,
                        TunnSpace.lg,
                        TunnSpace.lg,
                      ),
                      child: Column(
                        mainAxisSize: MainAxisSize.min,
                        children: [
                          Text(
                            controller.errorMessage!,
                            textAlign: TextAlign.center,
                            style: TextStyle(color: colorScheme.error),
                          ),
                          if (controller.isHostKeyMismatch) ...[
                            const SizedBox(height: TunnSpace.sm),
                            RelayHostKeyMismatchNotice(
                              onResetHostKey: () => unawaited(
                                confirmResetRelayHostKey(context, controller),
                              ),
                            ),
                          ],
                        ],
                      ),
                    )
                  else
                    const SizedBox.shrink(),
                ],
              ),
            ),
          ),
        ),
      );
    }

    final needsAction = projection.needsActionItems;
    final recent = projection.recentItems;

    return RefreshIndicator(
      color: colorScheme.primary,
      onRefresh: controller.pullRefresh,
      child: ListView(
        physics: const AlwaysScrollableScrollPhysics(),
        padding: const EdgeInsets.fromLTRB(
          TunnSpace.lg,
          TunnSpace.md,
          TunnSpace.lg,
          TunnSpace.xxl,
        ),
        children: [
          if (deniedHint != null) ...[
            deniedHint,
            const SizedBox(height: TunnSpace.md),
          ],
          if (needsAction.isNotEmpty) ...[
            TunnSectionHeader(
              key: const ValueKey('inbox-section-needs-action'),
              label: TunnSectionLabel(
                'Needs action · ${needsAction.length}',
              ),
            ),
            const SizedBox(height: TunnSpace.sm),
            for (final item in needsAction) ...[
              _InboxEntryRow(
                item: item,
                isNeedsActionSection: true,
                palette: palette,
                now: now,
                onTap: () => actions.onOpenItem(item),
                onMarkRead: () => actions.onMarkRead(item),
                onMarkUnread: () => actions.onMarkUnread(item),
              ),
              const SizedBox(height: 8),
            ],
            if (recent.isNotEmpty) const SizedBox(height: TunnSpace.md),
          ],
          if (recent.isNotEmpty) ...[
            const TunnSectionHeader(
              key: ValueKey('inbox-section-recent'),
              label: TunnSectionLabel('Recent'),
            ),
            const SizedBox(height: TunnSpace.sm),
            for (final item in recent) ...[
              _InboxEntryRow(
                item: item,
                isNeedsActionSection: false,
                palette: palette,
                now: now,
                onTap: () => actions.onOpenItem(item),
                onMarkRead: () => actions.onMarkRead(item),
                onMarkUnread: () => actions.onMarkUnread(item),
              ),
              const SizedBox(height: 8),
            ],
          ],
          if (controller.errorMessage != null) ...[
            const SizedBox(height: 12),
            Text(
              controller.errorMessage!,
              style: TextStyle(color: colorScheme.error),
            ),
            if (controller.isHostKeyMismatch) ...[
              const SizedBox(height: TunnSpace.sm),
              RelayHostKeyMismatchNotice(
                onResetHostKey: () => unawaited(
                  confirmResetRelayHostKey(context, controller),
                ),
              ),
            ],
          ],
        ],
      ),
    );
  }
}

class _InboxEntryRow extends StatelessWidget {
  const _InboxEntryRow({
    required this.item,
    required this.isNeedsActionSection,
    required this.palette,
    required this.now,
    required this.onTap,
    required this.onMarkRead,
    required this.onMarkUnread,
  });

  final InboxProjectionItem item;
  final bool isNeedsActionSection;
  final AppPalette palette;
  final DateTime now;
  final VoidCallback onTap;
  final VoidCallback onMarkRead;
  final VoidCallback onMarkUnread;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final entry = item.entry;
    final needsAttention = item.needsAttention;
    final isUnread = entry.status == InboxItemStatus.unread;
    final isLive = item.isLiveAlert;
    final isHighEmphasis = isNeedsActionSection || needsAttention;
    final agent = isLive && item.liveAgent != null
        ? item.liveAgent!
        : entry.toSnapshotAgent();

    final alertColor = agentStatusColor(
      entry.alertState,
      palette,
      theme.brightness,
    );
    final isLiveUrgent =
        isLive &&
        (entry.alertState == AgentState.blocked ||
            entry.alertState == AgentState.error);
    final isLiveDone = isLive && needsAttention && entry.alertState == AgentState.done;
    final Color? iconWellTint = isLiveUrgent ? alertColor : null;
    final Color iconColor;
    final Color leadingDotColor;
    if (isLiveUrgent && alertColor != null) {
      iconColor = alertColor;
      leadingDotColor = alertColor;
    } else if (isLiveDone || isUnread) {
      iconColor = scheme.onSurface.withValues(alpha: 0.72);
      leadingDotColor = scheme.onSurface.withValues(alpha: 0.52);
    } else {
      iconColor = scheme.onSurface.withValues(alpha: 0.45);
      leadingDotColor = scheme.onSurface.withValues(alpha: 0.32);
    }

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

    final relativeTime = formatCompactRelativeTime(
      item.effectiveTimestamp,
      now: now,
    );

    final baseTitleStyle = TunnListRow.titleStyleOf(context);
    final TextStyle? titleStyle;
    if (!isHighEmphasis) {
      titleStyle = baseTitleStyle?.copyWith(
        color: scheme.onSurface.withValues(alpha: 0.72),
        fontWeight: FontWeight.w500,
      );
    } else if (display.primaryIsBlockedFallback &&
        isLiveUrgent &&
        alertColor != null) {
      titleStyle = baseTitleStyle?.copyWith(
        color: alertColor,
        fontWeight: FontWeight.w600,
      );
    } else {
      titleStyle = baseTitleStyle?.copyWith(fontWeight: FontWeight.w600);
    }

    final Widget? trailingStatus;
    if (isLiveUrgent && alertColor != null) {
      final pillLabel = display.primaryIsBlockedFallback
          ? 'Blocked'
          : agentStatusPillLabel(agent.status);
      trailingStatus = fittedAccessory(
        context,
        TunnStatusPill(label: pillLabel, color: alertColor, compact: true),
      );
    } else if (isLiveDone) {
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
    } else {
      trailingStatus = null;
    }

    final leading = TunnIconWell(
      tint: iconWellTint,
      child: agent.app.isNotEmpty
          ? AgentHarnessIcon(harness: agent.app, color: iconColor, size: 18)
          : AgentStatusDot(
              color: leadingDotColor,
              size: 10,
              outlined: !isHighEmphasis,
            ),
    );

    final locationTag = AgentLocationText(
      nodeName: entry.nodeName,
      location: locationLabel,
    );
    final nodeReachable =
        (item.liveNode?.online ?? false) || (item.liveNode?.sleeping ?? false);
    final trimmedSnippet = isInboxSnippetState(entry.alertState)
        ? entry.snippet.trim()
        : '';

    final mainRow = Row(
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
                  if (isUnread) ...[
                    Container(
                      key: ValueKey('inbox-unread-dot:${entry.id}'),
                      width: 7,
                      height: 7,
                      decoration: BoxDecoration(
                        color: alertColor ?? scheme.primary,
                        shape: BoxShape.circle,
                      ),
                    ),
                    const SizedBox(width: 6),
                  ],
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
                    color:
                        isLiveUrgent &&
                            entry.alertState == AgentState.blocked &&
                            alertColor != null
                        ? alertColor
                        : (isHighEmphasis
                              ? scheme.onSurfaceVariant
                              : scheme.onSurfaceVariant.withValues(
                                  alpha: 0.72,
                                )),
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
    );

    final rowContent = trimmedSnippet.isEmpty
        ? mainRow
        : Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              mainRow,
              const SizedBox(height: 8),
              _InboxSnippetShelf(
                entryId: entry.id,
                snippet: trimmedSnippet,
                isLive: isLiveUrgent,
                alertColor: alertColor,
                palette: palette,
              ),
            ],
          );

    final cardColor = isHighEmphasis
        ? scheme.surfaceContainerHighest
        : scheme.surfaceContainer;
    final cardBorderColor = isNeedsActionSection && alertColor != null
        ? alertColor.withValues(alpha: 0.42)
        : scheme.outlineVariant;

    final card = Card(
      key: ValueKey('inbox-item:${entry.nodeName}:${entry.tab}'),
      elevation: 0,
      color: cardColor,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(TunnRadius.control),
        side: BorderSide(color: cardBorderColor),
      ),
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
            child: nodeReachable
                ? rowContent
                : Opacity(opacity: 0.72, child: rowContent),
          ),
        ),
      ),
    );

    final direction = item.canMarkRead
        ? DismissDirection.endToStart
        : DismissDirection.none;
    final swipeIcon = isUnread
        ? Icons.mark_email_read_outlined
        : Icons.mark_email_unread_outlined;

    return Dismissible(
      key: ValueKey('inbox-dismiss:${entry.id}'),
      direction: direction,
      background: const SizedBox.shrink(),
      secondaryBackground: Container(
        alignment: Alignment.centerRight,
        padding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
        decoration: BoxDecoration(
          color: scheme.surfaceContainerHigh,
          borderRadius: BorderRadius.circular(10),
        ),
        child: Icon(swipeIcon, color: scheme.primary),
      ),
      confirmDismiss: (dir) async {
        if (!item.canMarkRead || dir != DismissDirection.endToStart) {
          return false;
        }
        if (isUnread) {
          onMarkRead();
        } else {
          onMarkUnread();
        }
        // Row stays visible in the single-stream feed; return false so
        // Dismissible snaps back cleanly instead of removing the widget.
        return false;
      },
      child: card,
    );
  }
}

class _InboxSnippetShelf extends StatelessWidget {
  const _InboxSnippetShelf({
    required this.entryId,
    required this.snippet,
    required this.isLive,
    required this.alertColor,
    required this.palette,
  });

  final String entryId;
  final String snippet;
  final bool isLive;
  final Color? alertColor;
  final AppPalette palette;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final background = theme.brightness == Brightness.dark
        ? Color.alphaBlend(
            Colors.black.withValues(alpha: 0.34),
            palette.canvasFor(theme.brightness),
          )
        : Color.alphaBlend(
            scheme.onSurface.withValues(alpha: 0.045),
            scheme.surfaceContainerLow,
          );
    final borderColor = scheme.outlineVariant.withValues(
      alpha: isLive ? 0.85 : 0.55,
    );
    final stripeColor = isLive
        ? (alertColor ?? scheme.primary).withValues(alpha: 0.85)
        : scheme.outlineVariant;

    return Container(
      key: ValueKey('inbox-snippet:$entryId'),
      decoration: BoxDecoration(
        color: background,
        borderRadius: BorderRadius.circular(6),
        border: Border.all(color: borderColor, width: 0.75),
      ),
      child: ClipRRect(
        borderRadius: BorderRadius.circular(5.25),
        child: IntrinsicHeight(
          child: Row(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Container(width: 2.5, color: stripeColor),
              Expanded(
                child: Padding(
                  padding: const EdgeInsets.fromLTRB(9, 7, 10, 7),
                  child: Text(
                    snippet,
                    maxLines: isLive ? 5 : 2,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(
                      fontFamily: kMonospaceFontFamily,
                      fontSize: 11.0,
                      height: 1.38,
                      color: isLive
                          ? scheme.onSurface.withValues(alpha: 0.88)
                          : scheme.onSurfaceVariant.withValues(alpha: 0.72),
                    ),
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

class _InboxEmptyState extends StatelessWidget {
  const _InboxEmptyState({
    required this.workingCount,
    required this.idleCount,
    required this.onOpenRoomTab,
  });

  final int workingCount;
  final int idleCount;
  final VoidCallback onOpenRoomTab;

  String _roomHint() {
    final parts = <String>[
      if (workingCount > 0) '$workingCount working',
      if (idleCount > 0) '$idleCount idle',
    ];
    if (parts.isEmpty) return 'Open Room →';
    return '${parts.join(', ')} in Room →';
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.xl),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(
              Icons.inbox_outlined,
              size: 44,
              color: scheme.onSurfaceVariant.withValues(alpha: 0.7),
            ),
            const SizedBox(height: TunnSpace.md),
            Text(
              'No reminders yet',
              style: theme.textTheme.titleMedium?.copyWith(
                fontWeight: FontWeight.w700,
              ),
            ),
            const SizedBox(height: TunnSpace.xs),
            Text(
              'Blocked, error, and completed agent alerts appear here',
              textAlign: TextAlign.center,
              style: theme.textTheme.bodyMedium?.copyWith(
                color: scheme.onSurfaceVariant,
              ),
            ),
            const SizedBox(height: TunnSpace.lg),
            OutlinedButton(
              key: const ValueKey('inbox-zero-room-hint'),
              onPressed: onOpenRoomTab,
              style: OutlinedButton.styleFrom(
                minimumSize: const Size(0, 40),
                padding: const EdgeInsets.symmetric(
                  horizontal: TunnSpace.lg,
                  vertical: TunnSpace.sm,
                ),
              ),
              child: Text(_roomHint()),
            ),
          ],
        ),
      ),
    );
  }
}

class _PushDeniedHintBanner extends StatelessWidget {
  const _PushDeniedHintBanner({
    required this.onOpenSettings,
    required this.onDismiss,
  });

  final VoidCallback? onOpenSettings;
  final VoidCallback? onDismiss;

  String _deniedMessage() => switch (defaultTargetPlatform) {
    TargetPlatform.iOS => 'Alerts are off in iOS Settings.',
    TargetPlatform.android => 'Alerts are off in Android Settings.',
    TargetPlatform.macOS ||
    TargetPlatform.linux ||
    TargetPlatform.windows ||
    TargetPlatform.fuchsia => 'Alerts are off in System Settings.',
  };

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Container(
      key: const ValueKey('inbox-push-denied-hint'),
      padding: const EdgeInsets.symmetric(
        horizontal: TunnSpace.md,
        vertical: TunnSpace.sm,
      ),
      decoration: BoxDecoration(
        color: scheme.surfaceContainerHigh,
        borderRadius: BorderRadius.circular(10),
        border: Border.all(
          color: scheme.outlineVariant.withValues(alpha: 0.6),
        ),
      ),
      child: Row(
        children: [
          Icon(
            Icons.notifications_off_outlined,
            size: 18,
            color: scheme.onSurfaceVariant,
          ),
          const SizedBox(width: TunnSpace.sm),
          Expanded(
            child: Text(
              _deniedMessage(),
              style: theme.textTheme.bodySmall?.copyWith(
                color: scheme.onSurfaceVariant,
              ),
            ),
          ),
          if (onOpenSettings != null)
            TextButton(
              key: const ValueKey('inbox-push-denied-settings'),
              onPressed: onOpenSettings,
              style: TextButton.styleFrom(
                visualDensity: VisualDensity.compact,
                padding: const EdgeInsets.symmetric(horizontal: TunnSpace.sm),
              ),
              child: const Text('Settings'),
            ),
          if (onDismiss != null)
            IconButton(
              key: const ValueKey('inbox-push-denied-dismiss'),
              onPressed: onDismiss,
              icon: const Icon(Icons.close_rounded, size: 18),
              tooltip: 'Dismiss',
              visualDensity: VisualDensity.compact,
              padding: EdgeInsets.zero,
              constraints: const BoxConstraints(minWidth: 28, minHeight: 28),
            ),
        ],
      ),
    );
  }
}

class _InboxErrorState extends StatelessWidget {
  const _InboxErrorState({
    required this.message,
    required this.isHostKeyMismatch,
    required this.onRetry,
    required this.onReenroll,
    required this.onResetHostKey,
  });

  final String message;
  final bool isHostKeyMismatch;
  final VoidCallback onRetry;
  final VoidCallback onReenroll;
  final VoidCallback onResetHostKey;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.cloud_off_rounded, size: 40, color: colorScheme.error),
            const SizedBox(height: 12),
            Text(message, textAlign: TextAlign.center),
            if (isHostKeyMismatch) ...[
              const SizedBox(height: 8),
              Text(
                relayHostKeyMismatchHint,
                key: const ValueKey('room-error-host-key-hint'),
                textAlign: TextAlign.center,
                style: theme.textTheme.bodySmall?.copyWith(
                  color: colorScheme.onSurfaceVariant,
                  height: 1.35,
                ),
              ),
            ],
            const SizedBox(height: 16),
            Wrap(
              alignment: WrapAlignment.center,
              spacing: 8,
              runSpacing: 8,
              children: [
                TextButton(
                  onPressed: onReenroll,
                  child: const Text('Re-enroll'),
                ),
                if (isHostKeyMismatch)
                  OutlinedButton(
                    key: const ValueKey('room-error-reset-host-key'),
                    onPressed: onResetHostKey,
                    child: const Text('Reset host key'),
                  ),
                FilledButton(onPressed: onRetry, child: const Text('Retry')),
              ],
            ),
          ],
        ),
      ),
    );
  }
}
