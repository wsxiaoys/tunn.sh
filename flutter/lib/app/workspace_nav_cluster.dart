import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/inbox_toolbar_button.dart';
import 'package:tunn_app/core/presentation/sidebar_toggle_button.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// Leading workspace navigation cluster used whenever the sidebar is not shown
/// inline: the sidebar toggle followed by an Inbox button with unread count.
class WorkspaceNavCluster extends StatelessWidget {
  const WorkspaceNavCluster({
    required this.onToggleSidebar,
    required this.onOpenInbox,
    required this.inboxCount,
    required this.hasBlockedAgent,
    required this.sidebarVisible,
    required this.palette,
    required this.brightness,
    this.dimension = 40,
    super.key,
  });

  final VoidCallback onToggleSidebar;
  final VoidCallback onOpenInbox;
  final int inboxCount;
  final bool hasBlockedAgent;
  final bool sidebarVisible;
  final AppPalette palette;
  final Brightness brightness;
  final double dimension;

  @override
  Widget build(BuildContext context) {
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        WideSidebarToggleButton(
          key: const ValueKey('wide-sidebar-toggle'),
          sidebarVisible: sidebarVisible,
          palette: palette,
          brightness: brightness,
          dimension: dimension,
          onPressed: onToggleSidebar,
        ),
        const SizedBox(width: 4),
        InboxToolbarButton(
          key: const ValueKey('workspace-inbox-button'),
          unreadCount: inboxCount,
          hasBlockedAgent: hasBlockedAgent,
          palette: palette,
          brightness: brightness,
          dimension: dimension,
          onPressed: onOpenInbox,
        ),
      ],
    );
  }
}
