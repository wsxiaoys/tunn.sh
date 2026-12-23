import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/ipad_mock/domain/ipad_mock_models.dart';

/// Dedicated iPad Inbox / Attention triage surface rendered in the main pane
/// with a centered max-width reading column (`760pt`).
class IpadInboxView extends StatelessWidget {
  const IpadInboxView({
    required this.controller,
    super.key,
  });

  final IpadWorkspaceMockController controller;

  @override
  Widget build(BuildContext context) {
    final brightness = controller.brightness;
    final palette = controller.palette;
    final canvas = palette.canvasFor(brightness);
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);

    final attentionItems = controller.inboxItems
        .where((i) => i.needsAttention)
        .toList();
    final completedItems = controller.inboxItems
        .where((i) => !i.needsAttention)
        .toList();

    return ColoredBox(
      key: const Key('ipad_inbox_view'),
      color: canvas,
      child: Column(
        children: <Widget>[
          // Top Inbox header bar (matches 52pt workspace header height)
          Container(
            height: 52,
            padding: const EdgeInsets.symmetric(horizontal: 18),
            decoration: BoxDecoration(
              color: panel,
              border: Border(bottom: BorderSide(color: hairline)),
            ),
            child: Row(
              children: <Widget>[
                Icon(Icons.inbox_rounded, size: 18, color: fg),
                const SizedBox(width: 10),
                Text(
                  'Inbox',
                  style: TextStyle(
                    color: fg,
                    fontSize: 15,
                    fontWeight: FontWeight.w700,
                  ),
                ),
                const SizedBox(width: 10),
                Expanded(
                  child: Text(
                    '${attentionItems.length} ${attentionItems.length == 1 ? 'item needs' : 'items need'} attention',
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(color: muted, fontSize: 12.5),
                  ),
                ),
                if (controller.unreadInboxCount > 0)
                  TextButton(
                    key: const Key('inbox_mark_all_read'),
                    onPressed: controller.markAllInboxRead,
                    child: const Text(
                      'Mark all read',
                      style: TextStyle(
                        fontSize: 12.5,
                        fontWeight: FontWeight.w600,
                      ),
                    ),
                  ),
              ],
            ),
          ),

          Expanded(
            child: Align(
              alignment: Alignment.topCenter,
              child: ConstrainedBox(
                constraints: const BoxConstraints(maxWidth: 760),
                child: ListView(
                  padding: const EdgeInsets.fromLTRB(24, 20, 24, 32),
                  children: <Widget>[
                    if (attentionItems.isNotEmpty) ...<Widget>[
                      const TunnSectionLabel('Needs Attention'),
                      const SizedBox(height: 10),
                      for (final item in attentionItems) ...<Widget>[
                        _InboxCard(
                          item: item,
                          palette: palette,
                          brightness: brightness,
                          onOpenTerminal: () =>
                              controller.selectTab(item.nodeId, item.tabId),
                          onApprove: item.state == AgentState.blocked
                              ? () => controller.approveBlockedTab(item.tabId)
                              : null,
                        ),
                        const SizedBox(height: 12),
                      ],
                      const SizedBox(height: 12),
                    ],
                    if (completedItems.isNotEmpty) ...<Widget>[
                      const TunnSectionLabel('Recently Completed'),
                      const SizedBox(height: 10),
                      for (final item in completedItems) ...<Widget>[
                        _InboxCard(
                          item: item,
                          palette: palette,
                          brightness: brightness,
                          onOpenTerminal: () =>
                              controller.selectTab(item.nodeId, item.tabId),
                        ),
                        const SizedBox(height: 12),
                      ],
                    ],
                  ],
                ),
              ),
            ),
          ),
        ],
      ),
    );
  }
}

class _InboxCard extends StatelessWidget {
  const _InboxCard({
    required this.item,
    required this.palette,
    required this.brightness,
    required this.onOpenTerminal,
    this.onApprove,
  });

  final MockInboxItem item;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onOpenTerminal;
  final VoidCallback? onApprove;

  @override
  Widget build(BuildContext context) {
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final statusColor =
        agentStatusColor(item.state, palette, brightness) ?? muted;

    final statusLabel = switch (item.state) {
      AgentState.blocked => 'Blocked',
      AgentState.error => 'Error',
      AgentState.done => 'Done',
      AgentState.working => 'Working',
      AgentState.idle => 'Idle',
    };

    return Container(
      key: Key('inbox_card_${item.id}'),
      padding: const EdgeInsets.all(16),
      decoration: BoxDecoration(
        color: panel,
        borderRadius: BorderRadius.circular(TunnRadius.control),
        border: Border.all(
          color: item.needsAttention
              ? statusColor.withValues(alpha: 0.45)
              : hairline,
        ),
      ),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: <Widget>[
          Row(
            children: <Widget>[
              AgentHarnessIcon(
                harness: item.harness,
                color: item.needsAttention ? statusColor : muted,
                size: 16,
              ),
              const SizedBox(width: 8),
              Expanded(
                child: Text(
                  '${item.nodeName} / ${item.tabTitle}',
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    color: fg,
                    fontSize: 13.5,
                    fontWeight: FontWeight.w700,
                  ),
                ),
              ),
              const SizedBox(width: 8),
              TunnStatusPill(
                label: statusLabel,
                color: statusColor,
                compact: true,
              ),
              const SizedBox(width: 8),
              Text(
                item.relativeTime,
                style: TextStyle(color: muted, fontSize: 11.5),
              ),
            ],
          ),
          const SizedBox(height: 10),
          Text(
            item.summary,
            style: TextStyle(
              color: fg,
              fontSize: 14,
              fontWeight: FontWeight.w600,
            ),
          ),
          const SizedBox(height: 4),
          Text(
            item.detail,
            style: TextStyle(color: muted, fontSize: 12.5, height: 1.45),
          ),
          const SizedBox(height: 14),
          Wrap(
            spacing: 8,
            runSpacing: 8,
            children: <Widget>[
              if (onApprove != null)
                FilledButton.icon(
                  key: Key('inbox_approve_${item.tabId}'),
                  onPressed: onApprove,
                  style: FilledButton.styleFrom(
                    backgroundColor: palette.success,
                    foregroundColor: Colors.black,
                    padding: const EdgeInsets.symmetric(
                      horizontal: 14,
                      vertical: 8,
                    ),
                    minimumSize: Size.zero,
                    tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                    shape: RoundedRectangleBorder(
                      borderRadius: BorderRadius.circular(TunnRadius.well),
                    ),
                  ),
                  icon: const Icon(Icons.check_rounded, size: 15),
                  label: const Text(
                    'Approve',
                    style: TextStyle(
                      fontSize: 12.5,
                      fontWeight: FontWeight.w700,
                    ),
                  ),
                ),
              OutlinedButton.icon(
                key: Key('inbox_open_terminal_${item.tabId}'),
                onPressed: onOpenTerminal,
                style: OutlinedButton.styleFrom(
                  foregroundColor: fg,
                  side: BorderSide(color: palette.borderFor(brightness)),
                  padding: const EdgeInsets.symmetric(
                    horizontal: 12,
                    vertical: 8,
                  ),
                  minimumSize: Size.zero,
                  tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  shape: RoundedRectangleBorder(
                    borderRadius: BorderRadius.circular(TunnRadius.well),
                  ),
                ),
                icon: const Icon(Icons.terminal_rounded, size: 15),
                label: const Text(
                  'Open Terminal',
                  style: TextStyle(fontSize: 12.5, fontWeight: FontWeight.w600),
                ),
              ),
            ],
          ),
        ],
      ),
    );
  }
}
