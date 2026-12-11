import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';

/// The mobile tab switcher: every open tab (title + host/URL, active tab
/// highlighted, a close button each, swipe-left to close) and a `New tab`
/// action, with a `Close all` action in the header. Closing a tab that had a
/// URL offers a brief `Undo` SnackBar that reopens it in its old slot.
class TabSwitcherSheet extends StatelessWidget {
  const TabSwitcherSheet({
    required this.workspace,
    this.onNewTab,
    super.key,
  });

  final BrowserWorkspaceController workspace;

  /// Called when the user taps `New tab`, so the browser can return to the
  /// Browser Hub with the address bar focused instead of creating a blank tab.
  final VoidCallback? onNewTab;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return ListenableBuilder(
      listenable: workspace,
      builder: (context, _) {
        final tabs = workspace.tabs;
        final activeId = workspace.activeTab?.id;
        final count = workspace.tabCount;
        final rowTitle = theme.textTheme.bodyLarge?.copyWith(
          fontSize: 15,
          fontWeight: FontWeight.w500,
        );
        return BrowserSheetBody(
          children: [
            BrowserSheetHeader(
              title: 'Tabs',
              subtitle: count == 0 ? null : '$count open',
              // `Close all` is only meaningful with more than one tab open —
              // with a single tab the row's own `×` says the same thing — and
              // it is the destructive bulk action, so it is tinted with the
              // danger colour rather than the accent.
              trailing: count > 1
                  ? TextButton(
                      key: const ValueKey('close-all-tabs'),
                      onPressed: () => unawaited(_closeAll(context)),
                      // Compact; the sheet header's right inset lines the text
                      // up with the rows' trailing `×` column.
                      style: TextButton.styleFrom(
                        foregroundColor: scheme.error,
                        visualDensity: VisualDensity.compact,
                        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                        minimumSize: Size.zero,
                        padding: const EdgeInsets.symmetric(
                          horizontal: TunnSpace.sm,
                        ),
                      ),
                      child: const Text('Close all'),
                    )
                  : null,
            ),
            if (tabs.isEmpty)
              Padding(
                padding: const EdgeInsets.fromLTRB(
                  TunnSpace.lg,
                  0,
                  TunnSpace.lg,
                  TunnSpace.md,
                ),
                child: Text(
                  'No open tabs.',
                  style: theme.textTheme.bodyMedium?.copyWith(
                    color: scheme.onSurfaceVariant,
                  ),
                ),
              )
            else
              for (final tab in tabs)
                Dismissible(
                  key: ValueKey('dismiss-${tab.id}'),
                  direction: DismissDirection.endToStart,
                  onDismissed: (_) => unawaited(_closeTab(context, tab)),
                  background: const BrowserRemoveBackground(
                    alignment: Alignment.centerRight,
                  ),
                  child: ListTile(
                    key: ValueKey('tab-row-${tab.id}'),
                    minTileHeight: tunnRowMinHeight,
                    // The right inset matches the header's, so every row's
                    // trailing `×` sits in the same column as `Close all`.
                    contentPadding: const EdgeInsets.only(
                      left: TunnSpace.lg,
                      right: TunnSpace.sm,
                    ),
                    horizontalTitleGap: TunnSpace.md,
                    selected: tab.id == activeId,
                    leading: TunnIconWell.icon(
                      tab.id == activeId
                          ? Icons.check_rounded
                          : Icons.language_rounded,
                      tint: tab.id == activeId ? scheme.primary : null,
                    ),
                    title: Text(
                      _tabTitle(tab),
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: tab.id == activeId
                          ? rowTitle?.copyWith(
                              color: scheme.primary,
                              fontWeight: FontWeight.w600,
                            )
                          : rowTitle,
                    ),
                    // The URL is secondary information: always muted, even on
                    // the accented active row, and stripped of its scheme.
                    subtitle: Text(
                      _tabSubtitle(tab),
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: theme.textTheme.bodySmall?.copyWith(
                        color: scheme.onSurfaceVariant,
                      ),
                    ),
                    onTap: () {
                      workspace.switchTab(tab.id);
                      Navigator.of(context).pop();
                    },
                    trailing: _TabCloseButton(
                      onPressed: () => unawaited(_closeTab(context, tab)),
                    ),
                  ),
                ),
            const BrowserSheetDivider(),
            ListTile(
              minTileHeight: tunnRowMinHeight,
              contentPadding: const EdgeInsets.symmetric(
                horizontal: TunnSpace.lg,
              ),
              horizontalTitleGap: TunnSpace.md,
              leading: TunnIconWell.icon(Icons.add_rounded),
              title: Text('New tab', style: rowTitle),
              onTap: () {
                Navigator.of(context).pop();
                if (onNewTab != null) {
                  onNewTab!();
                } else {
                  workspace.newTab();
                }
              },
            ),
          ],
        );
      },
    );
  }

  /// Closes [tab]. The switcher is dismissed so the page (and its `Undo`
  /// SnackBar) is visible behind it; when the closed tab had a URL, a brief
  /// `Undo` action reopens it at the slot it just left.
  Future<void> _closeTab(BuildContext context, BrowserTab tab) async {
    final url = tab.url;
    final index = workspace.tabs.indexOf(tab);
    final label = _tabTitle(tab);
    final messenger = ScaffoldMessenger.maybeOf(context);
    Navigator.of(context).pop();
    await workspace.closeTab(tab.id);
    if (url.isEmpty || tab.transient) {
      return;
    }
    showTunnToastForMessenger(
      messenger,
      'Closed $label',
      action: SnackBarAction(
        label: 'Undo',
        onPressed: () => workspace.reopenTab(url: url, index: index),
      ),
      duration: const Duration(seconds: 4),
    );
  }

  /// Closes every tab. With more than one open, a brief confirmation guards the
  /// bulk action; a single tab closes directly. The switcher is dismissed
  /// afterwards.
  Future<void> _closeAll(BuildContext context) async {
    final count = workspace.tabCount;
    if (count == 0) {
      return;
    }
    final navigator = Navigator.of(context);
    if (count > 1) {
      final confirmed = await showDialog<bool>(
        context: context,
        builder: (context) => AlertDialog(
          title: Text('Close $count tabs?'),
          actions: [
            TextButton(
              onPressed: () => Navigator.of(context).pop(false),
              child: const Text('Cancel'),
            ),
            FilledButton(
              onPressed: () => Navigator.of(context).pop(true),
              child: const Text('Close all'),
            ),
          ],
        ),
      );
      if (confirmed != true) {
        return;
      }
    }
    navigator.pop();
    await workspace.closeAllTabs();
  }

  static String _tabTitle(BrowserTab tab) => browserTabTitle(tab);

  static String _tabSubtitle(BrowserTab tab) => browserTabSubtitle(tab);
}

/// The tab switcher's trailing close control: a 40×40 tap target whose glyph
/// sits in the same right-edge column as the header's `Close all`.
class _TabCloseButton extends StatelessWidget {
  const _TabCloseButton({required this.onPressed});

  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    return TunnRowAction(
      tooltip: 'Close tab',
      icon: Icons.close_rounded,
      onPressed: onPressed,
    );
  }
}
