import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';

/// The mobile tab switcher: active Bookmark slots (labelled cleanly) alongside
/// temporary open tabs, each with active highlight, close button, and swipe-
/// left to close, plus `New tab` and header `Close all`.
class TabSwitcherSheet extends StatelessWidget {
  const TabSwitcherSheet({
    required this.workspace,
    this.onNewTab,
    super.key,
  });

  final BrowserWorkspaceController workspace;

  /// Called when the user taps `New tab`, so the browser can return to the
  /// Web tab with the address bar focused instead of creating a blank tab.
  final VoidCallback? onNewTab;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return ListenableBuilder(
      listenable: Listenable.merge([
        workspace.tabState,
        workspace.libraryState,
      ]),
      builder: (context, _) {
        final tabs = workspace.tabs;
        final bookmarkTabs = <BrowserTab>[
          for (final tab in tabs)
            if (tab.bookmarkUrl != null) tab,
        ];
        final temporaryTabs = <BrowserTab>[
          for (final tab in tabs)
            if (tab.bookmarkUrl == null) tab,
        ];
        final activeId = workspace.activeTab?.id;
        final count = workspace.tabCount;
        final rowTitle = theme.textTheme.bodyLarge?.copyWith(
          fontSize: 15,
          fontWeight: FontWeight.w500,
        );

        Widget buildRow(BrowserTab tab, {required bool isBookmarkSlot}) {
          final isActive = tab.id == activeId;
          final bookmark = isBookmarkSlot && tab.bookmarkUrl != null
              ? workspace.libraryState.bookmarkForUrl(tab.bookmarkUrl!)
              : null;
          final title = bookmark != null && tab.title.isEmpty
              ? bookmark.title
              : _tabTitle(tab);
          final leading = isBookmarkSlot
              ? BrowserBookmarkIcon(
                  name: bookmark?.title ?? title,
                  url: bookmark?.url ?? tab.url,
                  iconDataUrl: bookmark?.iconDataUrl,
                  size: 36,
                  highlightBorderColor: isActive ? scheme.primary : null,
                )
              : TunnIconWell.icon(
                  isActive ? Icons.check_rounded : Icons.language_rounded,
                  tint: isActive ? scheme.primary : null,
                );
          return Dismissible(
            key: ValueKey('dismiss-${tab.id}'),
            direction: DismissDirection.endToStart,
            onDismissed: (_) => unawaited(_closeTab(context, tab)),
            background: const BrowserRemoveBackground(
              alignment: Alignment.centerRight,
            ),
            child: ListTile(
              key: ValueKey('tab-row-${tab.id}'),
              minTileHeight: tunnRowMinHeight,
              contentPadding: const EdgeInsets.only(
                left: TunnSpace.lg,
                right: TunnSpace.sm,
              ),
              horizontalTitleGap: TunnSpace.md,
              selected: isActive,
              leading: leading,
              title: Row(
                children: [
                  Expanded(
                    child: Text(
                      title,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: isActive
                          ? rowTitle?.copyWith(
                              color: scheme.primary,
                              fontWeight: FontWeight.w600,
                            )
                          : rowTitle,
                    ),
                  ),
                  if (isBookmarkSlot) ...[
                    const SizedBox(width: 6),
                    Container(
                      key: ValueKey('tab-bookmark-badge-${tab.id}'),
                      padding: const EdgeInsets.symmetric(
                        horizontal: 6,
                        vertical: 2,
                      ),
                      decoration: BoxDecoration(
                        color: scheme.primary.withValues(alpha: 0.14),
                        borderRadius: BorderRadius.circular(999),
                      ),
                      child: Text(
                        'Bookmark',
                        style: theme.textTheme.labelSmall?.copyWith(
                          color: scheme.primary,
                          fontSize: 10.5,
                          fontWeight: FontWeight.w600,
                        ),
                      ),
                    ),
                  ],
                ],
              ),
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
          );
        }

        return BrowserSheetBody(
          scrollable: true,
          children: [
            BrowserSheetHeader(
              title: 'Tabs',
              subtitle: count == 0 ? null : '$count open',
              trailing: count > 1
                  ? TextButton(
                      key: const ValueKey('close-all-tabs'),
                      onPressed: () => unawaited(_closeAll(context)),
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
            else ...[
              if (bookmarkTabs.isNotEmpty) ...[
                const Padding(
                  padding: EdgeInsets.fromLTRB(
                    TunnSpace.lg,
                    0,
                    TunnSpace.lg,
                    TunnSpace.xs,
                  ),
                  child: TunnSectionLabel('Bookmarks'),
                ),
                for (final tab in bookmarkTabs)
                  buildRow(tab, isBookmarkSlot: true),
                if (temporaryTabs.isNotEmpty) ...[
                  const BrowserSheetDivider(),
                  const Padding(
                    padding: EdgeInsets.fromLTRB(
                      TunnSpace.lg,
                      TunnSpace.xs,
                      TunnSpace.lg,
                      TunnSpace.xs,
                    ),
                    child: TunnSectionLabel('Open tabs'),
                  ),
                ],
              ],
              for (final tab in temporaryTabs)
                buildRow(tab, isBookmarkSlot: false),
            ],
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

  Future<void> _closeTab(BuildContext context, BrowserTab tab) async {
    Navigator.of(context).pop();
    await workspace.closeTab(tab.id);
  }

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
