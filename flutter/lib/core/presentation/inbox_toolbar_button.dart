import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/inbox_unread_pill.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// Toolbar Inbox shortcut rendered in the workspace nav cluster when the
/// sidebar is not shown inline (collapsed sidebar or tablet overlay).
class InboxToolbarButton extends StatelessWidget {
  const InboxToolbarButton({
    required this.unreadCount,
    required this.hasBlockedAgent,
    required this.palette,
    required this.brightness,
    required this.onPressed,
    this.dimension = 40,
    super.key,
  });

  final int unreadCount;
  final bool hasBlockedAgent;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onPressed;
  final double dimension;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hasUnread = unreadCount > 0;
    final badgeColor = hasBlockedAgent
        ? agentStatusColor(AgentState.blocked, palette, brightness)!
        : palette.accentFor(brightness);
    final semanticLabel = hasUnread ? 'Inbox, $unreadCount unread' : 'Inbox';

    return Semantics(
      button: true,
      label: semanticLabel,
      child: ExcludeSemantics(
        child: IconButton(
          tooltip: 'Inbox',
          onPressed: onPressed,
          style: IconButton.styleFrom(
            minimumSize: Size.square(dimension),
            fixedSize: Size.square(dimension),
            padding: EdgeInsets.zero,
            tapTargetSize: MaterialTapTargetSize.shrinkWrap,
            shape: RoundedRectangleBorder(
              borderRadius: BorderRadius.circular(8),
            ),
            hoverColor: foreground.withValues(alpha: 0.07),
          ),
          icon: Stack(
            clipBehavior: Clip.none,
            children: [
              Icon(
                hasUnread ? Icons.inbox_rounded : Icons.inbox_outlined,
                size: 19,
                color: hasUnread ? badgeColor : muted,
              ),
              if (hasUnread)
                Positioned(
                  right: -7,
                  top: -5,
                  child: InboxUnreadPill(
                    key: const ValueKey('workspace-inbox-button-badge'),
                    count: unreadCount,
                    color: badgeColor,
                  ),
                ),
            ],
          ),
        ),
      ),
    );
  }
}
