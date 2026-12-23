import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_floating_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_pip_previews.dart';

/// Opens the compact Floating Windows switcher sheet for [nodeId] and returns
/// the selected [TerminalFloatingItem] when the user taps a row to restore it.
Future<TerminalFloatingItem?> showTerminalFloatingSwitcher({
  required BuildContext context,
  required TerminalFloatingController controller,
  required String nodeId,
  required AppPalette palette,
  required Brightness brightness,
}) {
  final wide = isAdaptiveSheetWide(context);
  return showTunnAdaptiveSheet<TerminalFloatingItem>(
    context: context,
    maxWidth: 460,
    backgroundColor: wide ? palette.panelFor(brightness) : Colors.transparent,
    builder: (sheetContext) => _TerminalFloatingSwitcherSheet(
      controller: controller,
      nodeId: nodeId,
      palette: palette,
      brightness: brightness,
      onRestoreItem: (item) => Navigator.of(sheetContext).pop(item),
    ),
  );
}

class _TerminalFloatingSwitcherSheet extends StatelessWidget {
  const _TerminalFloatingSwitcherSheet({
    required this.controller,
    required this.nodeId,
    required this.palette,
    required this.brightness,
    required this.onRestoreItem,
  });

  final TerminalFloatingController controller;
  final String nodeId;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<TerminalFloatingItem> onRestoreItem;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final hairline = palette.hairlineFor(brightness);

    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        final items = controller.itemsForNode(nodeId);
        final wide = isAdaptiveSheetWide(context);
        return Material(
          color: palette.panelFor(brightness),
          shape: wide
              ? null
              : RoundedRectangleBorder(
                  borderRadius: const BorderRadius.vertical(
                    top: Radius.circular(18),
                  ),
                  side: BorderSide(color: hairline),
                ),
          clipBehavior: Clip.antiAlias,
          child: SafeArea(
            top: false,
            child: Column(
              mainAxisSize: MainAxisSize.min,
              children: [
                Padding(
                  padding: const EdgeInsets.fromLTRB(16, 12, 8, 8),
                  child: Row(
                    children: [
                      Expanded(
                        child: Row(
                          children: [
                            Flexible(
                              child: Text(
                                'Floating windows',
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: TextStyle(
                                  color: foreground,
                                  fontSize: 15,
                                  fontWeight: FontWeight.w700,
                                ),
                              ),
                            ),
                            const SizedBox(width: 8),
                            Container(
                              padding: const EdgeInsets.symmetric(
                                horizontal: 7,
                                vertical: 2,
                              ),
                              decoration: BoxDecoration(
                                color: accent.withValues(alpha: 0.14),
                                borderRadius: BorderRadius.circular(10),
                              ),
                              child: Text(
                                '${items.length}',
                                style: TextStyle(
                                  color: accent,
                                  fontSize: 11,
                                  fontWeight: FontWeight.w700,
                                ),
                              ),
                            ),
                          ],
                        ),
                      ),
                      const SizedBox(width: 8),
                      TextButton(
                        onPressed: () {
                          controller.clearNode(nodeId);
                          Navigator.maybeOf(context)?.maybePop();
                        },
                        child: Text(
                          'Clear all',
                          style: TextStyle(
                            color: palette.dangerFor(brightness),
                            fontSize: 13,
                            fontWeight: FontWeight.w600,
                          ),
                        ),
                      ),
                    ],
                  ),
                ),
                Divider(height: 1, thickness: 1, color: hairline),
                Flexible(
                  child: ListView.separated(
                    shrinkWrap: true,
                    padding: const EdgeInsets.symmetric(vertical: 4),
                    itemCount: items.length,
                    separatorBuilder: (_, _) =>
                        Divider(height: 1, thickness: 1, color: hairline),
                    itemBuilder: (context, index) {
                      final item = items[index];
                      final iconColor = item.isDiff && item.diffStaged
                          ? palette.success
                          : accent;
                      return ListTile(
                        dense: true,
                        leading: Icon(
                          terminalFloatingItemIcon(item),
                          size: 20,
                          color: iconColor,
                        ),
                        title: Text(
                          item.title,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            color: foreground,
                            fontSize: 14,
                            fontWeight: FontWeight.w600,
                          ),
                        ),
                        subtitle: Text(
                          item.subtitle,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(color: muted, fontSize: 11),
                        ),
                        trailing: IconButton(
                          tooltip: 'Remove',
                          visualDensity: VisualDensity.compact,
                          color: muted,
                          icon: const Icon(Icons.close_rounded, size: 18),
                          onPressed: () {
                            controller.removeItem(nodeId, item.id);
                            if (!controller.hasItemsForNode(nodeId)) {
                              Navigator.maybeOf(context)?.maybePop();
                            }
                          },
                        ),
                        onTap: () => onRestoreItem(item),
                      );
                    },
                  ),
                ),
              ],
            ),
          ),
        );
      },
    );
  }
}
