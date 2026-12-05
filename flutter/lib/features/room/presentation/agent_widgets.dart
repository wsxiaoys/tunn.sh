import 'dart:async';

import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';

/// A subtle muted pill tag showing a node's name, used in Inbox row subtitles
/// and Room agent group headers instead of middot or slash separators.
class NodeTagChip extends StatelessWidget {
  const NodeTagChip({
    required this.name,
    this.onCard = false,
    super.key,
  });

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

enum RoomMenuAction { appearance, lock, disconnect }

/// Shared AppBar actions (Refresh + Appearance / Lock / Disconnect menu) for
/// the Room and Inbox tabs.
List<Widget> buildRoomAppBarActions({
  required BuildContext context,
  required RoomController controller,
  required TerminalWorkspaceController workspace,
  required VoidCallback onOpenAppearance,
  required VoidCallback onLock,
  required VoidCallback onDisconnect,
  BrowserWorkspaceController? browser,
}) {
  return [
    IconButton(
      tooltip: 'Refresh',
      onPressed: controller.refresh,
      icon: const Icon(Icons.refresh_rounded),
    ),
    PopupMenuButton<RoomMenuAction>(
      onSelected: (action) {
        switch (action) {
          case RoomMenuAction.appearance:
            onOpenAppearance();
          case RoomMenuAction.lock:
            onLock();
          case RoomMenuAction.disconnect:
            unawaited(
              _confirmAndDisconnect(
                context: context,
                workspace: workspace,
                browser: browser,
                onDisconnect: onDisconnect,
              ),
            );
        }
      },
      itemBuilder: (context) => const [
        PopupMenuItem(
          value: RoomMenuAction.appearance,
          child: Text('Appearance'),
        ),
        PopupMenuItem(value: RoomMenuAction.lock, child: Text('Lock')),
        PopupMenuItem(
          value: RoomMenuAction.disconnect,
          child: Text('Disconnect'),
        ),
      ],
    ),
  ];
}

Future<void> _confirmAndDisconnect({
  required BuildContext context,
  required TerminalWorkspaceController workspace,
  required VoidCallback onDisconnect,
  BrowserWorkspaceController? browser,
}) async {
  final hasOpenWork =
      workspace.sessions.isNotEmpty || (browser?.tabCount ?? 0) > 0;
  if (hasOpenWork) {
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
