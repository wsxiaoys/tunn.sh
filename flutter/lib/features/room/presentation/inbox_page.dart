import 'dart:async';

import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/room/domain/inbox.dart';
import 'package:conduit/features/room/presentation/agent_widgets.dart';
import 'package:conduit/features/room/presentation/relay_host_key_dialog.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_page.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:flutter/material.dart';

/// Actionable agent inbox across all online nodes in the room.
class InboxPage extends StatelessWidget {
  const InboxPage({
    required this.controller,
    required this.workspace,
    required this.palette,
    required this.ackedSince,
    required this.onAck,
    required this.onOpenTerminal,
    required this.onOpenRoomTab,
    required this.onOpenAppearance,
    required this.onLock,
    required this.onDisconnect,
    this.browser,
    this.clock = DateTime.now,
    super.key,
  });

  final RoomController controller;
  final TerminalWorkspaceController workspace;
  final AppPalette palette;
  final Map<String, String> ackedSince;
  final ValueChanged<InboxItem> onAck;
  final OpenTerminalCallback onOpenTerminal;
  final VoidCallback onOpenRoomTab;
  final VoidCallback onOpenAppearance;
  final VoidCallback onLock;
  final VoidCallback onDisconnect;
  final BrowserWorkspaceController? browser;

  /// Injectable clock for deterministic relative time formatting in tests.
  final DateTime Function() clock;

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(
        title: const Text('Inbox'),
        actions: buildRoomAppBarActions(
          context: context,
          controller: controller,
          workspace: workspace,
          browser: browser,
          onOpenAppearance: onOpenAppearance,
          onLock: onLock,
          onDisconnect: onDisconnect,
        ),
      ),
      body: TunnBackdrop(
        palette: palette,
        child: SafeArea(
          child: ListenableBuilder(
            listenable: controller,
            builder: (context, _) => _buildBody(context),
          ),
        ),
      ),
    );
  }

  Widget _buildBody(BuildContext context) {
    final room = controller.room;
    if (room == null) {
      if (controller.status == RoomStatus.error) {
        return _InboxErrorState(
          message: controller.errorMessage ?? 'Could not load the room.',
          isHostKeyMismatch: controller.isHostKeyMismatch,
          onRetry: controller.refresh,
          onReenroll: controller.showOnboarding,
          onResetHostKey: () =>
              unawaited(confirmResetRelayHostKey(context, controller)),
        );
      }
      return const Center(child: CircularProgressIndicator());
    }

    final colorScheme = Theme.of(context).colorScheme;
    final projection = projectInbox(room, ackedSince);
    final now = clock();

    if (projection.items.isEmpty) {
      return RefreshIndicator(
        color: colorScheme.primary,
        onRefresh: controller.refresh,
        child: LayoutBuilder(
          builder: (context, constraints) => SingleChildScrollView(
            physics: const AlwaysScrollableScrollPhysics(),
            child: ConstrainedBox(
              constraints: BoxConstraints(minHeight: constraints.maxHeight),
              child: _InboxZeroState(
                workingCount: projection.workingCount,
                idleCount: projection.idleCount,
                onOpenRoomTab: onOpenRoomTab,
              ),
            ),
          ),
        ),
      );
    }

    return RefreshIndicator(
      color: colorScheme.primary,
      onRefresh: controller.refresh,
      child: ListView(
        physics: const AlwaysScrollableScrollPhysics(),
        padding: const EdgeInsets.fromLTRB(
          TunnSpace.lg,
          TunnSpace.md,
          TunnSpace.lg,
          TunnSpace.xxl,
        ),
        children: [
          for (final item in projection.items) ...[
            _InboxItemRow(
              item: item,
              palette: palette,
              now: now,
              onTap: () {
                if (item.agent.state == AgentState.done) {
                  onAck(item);
                }
                onOpenTerminal(item.node, initialTabId: item.agent.tab);
              },
              onDismiss: item.agent.state == AgentState.blocked
                  ? null
                  : () => onAck(item),
            ),
            const SizedBox(height: 8),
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
                onResetHostKey: () =>
                    unawaited(confirmResetRelayHostKey(context, controller)),
              ),
            ],
          ],
        ],
      ),
    );
  }
}

class _InboxItemRow extends StatelessWidget {
  const _InboxItemRow({
    required this.item,
    required this.palette,
    required this.now,
    required this.onTap,
    required this.onDismiss,
  });

  final InboxItem item;
  final AppPalette palette;
  final DateTime now;
  final VoidCallback onTap;
  final VoidCallback? onDismiss;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final agent = item.agent;
    final color =
        agentStatusColor(agent.state, palette, theme.brightness) ??
        scheme.primary;
    final title = agent.title.isNotEmpty ? agent.title : agent.tab;
    final relativeTime = formatCompactRelativeTime(agent.since, now: now);

    final row = TunnListRow(
      key: ValueKey('inbox-item:${item.node.name}:${agent.tab}'),
      onTap: onTap,
      leading: TunnIconWell(
        tint: color,
        child: AgentStatusDot(color: color, size: 10),
      ),
      title: title,
      subtitleWidget: WorkspaceNodeTag(
        nodeName: item.node.name,
        workspace: agent.workspaceLabel,
        onCard: true,
      ),
      accessory: fittedAccessory(
        context,
        Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            TunnStatusPill(
              label: agentStatusLabel(agent.status),
              color: color,
            ),
            if (relativeTime.isNotEmpty) ...[
              const SizedBox(width: 6),
              Text(
                relativeTime,
                style: theme.textTheme.labelSmall?.copyWith(
                  color: scheme.onSurfaceVariant,
                ),
              ),
            ],
          ],
        ),
      ),
      trailing: [
        Icon(
          Icons.chevron_right_rounded,
          color: scheme.onSurfaceVariant,
        ),
      ],
    );

    final dismiss = onDismiss;
    if (dismiss == null) {
      return row;
    }

    return Dismissible(
      key: ValueKey(
        'inbox-dismiss:${item.node.name}:${agent.tab}:${agent.since}',
      ),
      direction: DismissDirection.endToStart,
      onDismissed: (_) => dismiss(),
      background: Container(
        alignment: Alignment.centerRight,
        padding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
        decoration: BoxDecoration(
          color: scheme.surfaceContainerHigh,
          borderRadius: BorderRadius.circular(10),
        ),
        child: Icon(
          Icons.done_rounded,
          color: scheme.onSurfaceVariant,
        ),
      ),
      child: row,
    );
  }
}

class _InboxZeroState extends StatelessWidget {
  const _InboxZeroState({
    required this.workingCount,
    required this.idleCount,
    required this.onOpenRoomTab,
  });

  final int workingCount;
  final int idleCount;
  final VoidCallback onOpenRoomTab;

  String? _roomHint() {
    final parts = <String>[
      if (workingCount > 0) '$workingCount working',
      if (idleCount > 0) '$idleCount idle',
    ];
    if (parts.isEmpty) return null;
    return '${parts.join(', ')} in Room →';
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final hint = _roomHint();
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.xl),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(
              Icons.check_circle_outline_rounded,
              size: 44,
              color: scheme.onSurfaceVariant.withValues(alpha: 0.7),
            ),
            const SizedBox(height: TunnSpace.md),
            Text(
              'All clear',
              style: theme.textTheme.titleMedium?.copyWith(
                fontWeight: FontWeight.w700,
              ),
            ),
            const SizedBox(height: TunnSpace.xs),
            Text(
              'Nothing needs attention',
              style: theme.textTheme.bodyMedium?.copyWith(
                color: scheme.onSurfaceVariant,
              ),
            ),
            if (hint != null) ...[
              const SizedBox(height: TunnSpace.lg),
              InkWell(
                key: const ValueKey('inbox-zero-room-hint'),
                onTap: onOpenRoomTab,
                borderRadius: BorderRadius.circular(TunnRadius.well),
                child: Padding(
                  padding: const EdgeInsets.symmetric(
                    horizontal: TunnSpace.md,
                    vertical: TunnSpace.sm,
                  ),
                  child: Text(
                    hint,
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: scheme.onSurfaceVariant,
                      fontWeight: FontWeight.w500,
                    ),
                  ),
                ),
              ),
            ],
          ],
        ),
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
