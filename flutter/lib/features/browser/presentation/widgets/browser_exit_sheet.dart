import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// Outcome returned by [showBrowserExitSheet].
///
/// Distinguishes explicitly picking "Direct (Off)" ([BrowserExitSelection.direct])
/// from dismissing the sheet without making a change (`null` return from
/// [showBrowserExitSheet]).
class BrowserExitSelection {
  const BrowserExitSelection.direct() : nodeName = null;
  const BrowserExitSelection.node(String this.nodeName);

  /// Selected exit node name, or `null` when Direct (Off) was chosen.
  final String? nodeName;

  @override
  bool operator ==(Object other) =>
      other is BrowserExitSelection && other.nodeName == nodeName;

  @override
  int get hashCode => nodeName.hashCode;

  @override
  String toString() => nodeName == null
      ? 'BrowserExitSelection.direct()'
      : 'BrowserExitSelection.node($nodeName)';
}

/// Shows the Browser Exit Node picker modal bottom sheet.
///
/// Returns a [BrowserExitSelection] when the user taps an option, or `null`
/// when the sheet is dismissed without a selection.
Future<BrowserExitSelection?> showBrowserExitSheet(
  BuildContext context, {
  required List<RoomNode> nodes,
  required String? selectedNodeName,
  required BrowserExitStatus status,
}) {
  return showModalBottomSheet<BrowserExitSelection>(
    context: context,
    showDragHandle: true,
    isScrollControlled: true,
    useSafeArea: true,
    builder: (context) => BrowserExitSheet(
      nodes: nodes,
      selectedNodeName: selectedNodeName,
      status: status,
    ),
  );
}

/// Bottom sheet for choosing whether public browser traffic goes directly
/// from this device or exits via an eligible room node over direct QUIC.
class BrowserExitSheet extends StatelessWidget {
  const BrowserExitSheet({
    required this.nodes,
    required this.selectedNodeName,
    required this.status,
    super.key,
  });

  final List<RoomNode> nodes;
  final String? selectedNodeName;
  final BrowserExitStatus status;

  static bool isEligible(RoomNode node) =>
      node.online && node.relay && node.nat.toLowerCase() != 'symmetric';

  static String _ineligibleReason(RoomNode node) {
    if (!node.online) {
      return 'Offline';
    }
    if (node.nat.toLowerCase() == 'symmetric') {
      return 'Symmetric NAT';
    }
    return 'Exit unavailable';
  }

  static String _selectedSubtitle(BrowserExitStatus status) {
    switch (status) {
      case BrowserExitStatus.directWan:
        return 'Connected · direct-wan';
      case BrowserExitStatus.direct:
        return 'Connected · direct';
      case BrowserExitStatus.connecting:
        return 'Connecting…';
      case BrowserExitStatus.udpBlocked:
        return 'UDP blocked';
      case BrowserExitStatus.off:
        return 'Online · QUIC ready';
    }
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final accent = scheme.primary;
    final rowTitle = theme.textTheme.bodyLarge?.copyWith(
      fontSize: 15,
      fontWeight: FontWeight.w500,
    );
    final directSelected =
        selectedNodeName == null || selectedNodeName!.isEmpty;

    final eligible = <RoomNode>[];
    final ineligible = <RoomNode>[];
    for (final node in nodes) {
      if (isEligible(node)) {
        eligible.add(node);
      } else {
        ineligible.add(node);
      }
    }

    return BrowserSheetBody(
      key: const ValueKey('browser-exit-sheet'),
      scrollable: true,
      children: [
        BrowserSheetHeader(
          leading: TunnIconWell.icon(Icons.outbound_rounded),
          title: 'Exit node',
          subtitle: 'Route public sites via direct QUIC',
        ),
        ListTile(
          key: const ValueKey('exit-option-direct'),
          minTileHeight: tunnRowMinHeight,
          contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
          horizontalTitleGap: TunnSpace.md,
          selected: directSelected,
          leading: TunnIconWell.icon(
            Icons.public_rounded,
            tint: directSelected ? accent : null,
          ),
          title: Text(
            'Direct (Off)',
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: directSelected
                ? rowTitle?.copyWith(color: accent, fontWeight: FontWeight.w600)
                : rowTitle,
          ),
          subtitle: Text(
            "Use this device's network",
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: theme.textTheme.bodySmall?.copyWith(
              color: scheme.onSurfaceVariant,
            ),
          ),
          trailing: directSelected
              ? Icon(Icons.check_rounded, color: accent)
              : null,
          onTap: () =>
              Navigator.of(context).pop(const BrowserExitSelection.direct()),
        ),
        const BrowserSheetDivider(),
        const Padding(
          padding: EdgeInsets.fromLTRB(
            TunnSpace.lg,
            TunnSpace.xs,
            TunnSpace.lg,
            TunnSpace.xs,
          ),
          child: TunnSectionLabel('Room nodes'),
        ),
        if (nodes.isEmpty)
          Padding(
            padding: const EdgeInsets.fromLTRB(
              TunnSpace.lg,
              TunnSpace.sm,
              TunnSpace.lg,
              TunnSpace.md,
            ),
            child: Text(
              'No nodes in this room yet',
              style: theme.textTheme.bodyMedium?.copyWith(
                color: scheme.onSurfaceVariant,
              ),
            ),
          )
        else ...[
          for (final node in eligible)
            _buildEligibleRow(
              context,
              node: node,
              selected: selectedNodeName == node.name,
              rowTitle: rowTitle,
              accent: accent,
              theme: theme,
              scheme: scheme,
            ),
          for (final node in ineligible)
            _buildIneligibleRow(
              node: node,
              rowTitle: rowTitle,
              theme: theme,
              scheme: scheme,
            ),
        ],
      ],
    );
  }

  Widget _buildEligibleRow(
    BuildContext context, {
    required RoomNode node,
    required bool selected,
    required TextStyle? rowTitle,
    required Color accent,
    required ThemeData theme,
    required ColorScheme scheme,
  }) {
    final subtitleText = selected
        ? _selectedSubtitle(status)
        : 'Online · QUIC ready';
    final subtitleColor = selected && status == BrowserExitStatus.udpBlocked
        ? scheme.error
        : scheme.onSurfaceVariant;
    Widget? trailing;
    if (selected) {
      trailing = status == BrowserExitStatus.connecting
          ? SizedBox.square(
              dimension: 18,
              child: CircularProgressIndicator(strokeWidth: 2, color: accent),
            )
          : Icon(Icons.check_rounded, color: accent);
    }
    return ListTile(
      key: ValueKey('exit-option-${node.name}'),
      minTileHeight: tunnRowMinHeight,
      contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
      horizontalTitleGap: TunnSpace.md,
      selected: selected,
      leading: TunnIconWell.icon(
        Icons.outbound_rounded,
        tint: selected ? accent : null,
      ),
      title: Text(
        node.name,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: selected
            ? rowTitle?.copyWith(color: accent, fontWeight: FontWeight.w600)
            : rowTitle,
      ),
      subtitle: Text(
        subtitleText,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.bodySmall?.copyWith(color: subtitleColor),
      ),
      trailing: trailing,
      onTap: () => Navigator.of(context).pop(BrowserExitSelection.node(node.name)),
    );
  }

  Widget _buildIneligibleRow({
    required RoomNode node,
    required TextStyle? rowTitle,
    required ThemeData theme,
    required ColorScheme scheme,
  }) {
    return ListTile(
      key: ValueKey('exit-option-${node.name}'),
      enabled: false,
      minTileHeight: tunnRowMinHeight,
      contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
      horizontalTitleGap: TunnSpace.md,
      leading: Opacity(
        opacity: 0.45,
        child: TunnIconWell.icon(Icons.computer_rounded),
      ),
      title: Text(
        node.name,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: rowTitle?.copyWith(
          color: scheme.onSurface.withValues(alpha: 0.45),
        ),
      ),
      subtitle: Text(
        _ineligibleReason(node),
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.bodySmall?.copyWith(
          color: scheme.onSurfaceVariant.withValues(alpha: 0.6),
        ),
      ),
    );
  }
}
