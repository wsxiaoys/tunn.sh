import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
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

enum RoomMenuAction { network, appearance, feedback, disconnect }

/// Shared AppBar actions (Refresh + Network / Appearance / Send feedback /
/// Disconnect menu) for the Room and Inbox tabs.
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
  bool bodyOwnsInitialLoading = false,
}) {
  return [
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
