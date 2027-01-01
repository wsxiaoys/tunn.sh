import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';

/// In-browser Start Page shown when the active tab is empty (`!active.hasPage`).
///
/// Matches [RoomWebHubView] styling without duplicating the top address bar or
/// `Open tabs`: shows `Bookmarks` above `Recent`, and a calm empty hint when
/// both are empty.
class BrowserStartPageView extends StatelessWidget {
  const BrowserStartPageView({required this.workspace, super.key});

  final BrowserWorkspaceController workspace;

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      key: const ValueKey('browser-start-page'),
      listenable: Listenable.merge([
        workspace.tabState,
        workspace.libraryState,
      ]),
      builder: (context, _) {
        final theme = Theme.of(context);
        final scheme = theme.colorScheme;
        final muted = scheme.onSurfaceVariant;
        final bookmarks = workspace.libraryState.bookmarks;
        final recents = workspace.libraryState.recentUrls;

        List<Widget> section({
          required String label,
          Widget? action,
          required List<Widget> rows,
        }) => [
          TunnSectionHeader(label: TunnSectionLabel(label), action: action),
          const SizedBox(height: TunnSpace.sm),
          for (var i = 0; i < rows.length; i++) ...[
            if (i > 0) const SizedBox(height: TunnSpace.sm),
            rows[i],
          ],
          const SizedBox(height: TunnSpace.lg),
        ];

        return SingleChildScrollView(
          padding: const EdgeInsets.fromLTRB(
            TunnSpace.lg,
            TunnSpace.md,
            TunnSpace.lg,
            TunnSpace.xxl,
          ),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              if (bookmarks.isNotEmpty)
                ...section(
                  label: 'Bookmarks',
                  rows: [
                    for (final bookmark in bookmarks)
                      _buildBookmarkTile(context, bookmark),
                  ],
                ),
              if (recents.isNotEmpty)
                ...section(
                  label: 'Recent',
                  action: TextButton(
                    key: const ValueKey('browser-start-page-clear-recents'),
                    onPressed: () =>
                        unawaited(workspace.libraryState.clearRecents()),
                    style: TextButton.styleFrom(
                      foregroundColor: muted,
                      visualDensity: VisualDensity.compact,
                      tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                      minimumSize: Size.zero,
                      padding: const EdgeInsets.symmetric(
                        horizontal: TunnSpace.sm,
                      ),
                    ),
                    child: const Text('Clear'),
                  ),
                  rows: [
                    for (final url in recents)
                      BrowserRecentTile(
                        url: url,
                        titleOverride: formatCompactTunnUrl(url),
                        onTap: () => unawaited(workspace.openSmartUrl(url)),
                        onRemove: () => unawaited(
                          workspace.libraryState.removeRecent(url),
                        ),
                      ),
                  ],
                ),
              if (bookmarks.isEmpty && recents.isEmpty)
                Padding(
                  padding: const EdgeInsets.symmetric(
                    horizontal: TunnSpace.sm,
                    vertical: TunnSpace.xl,
                  ),
                  child: Column(
                    children: [
                      Icon(
                        Icons.public_rounded,
                        size: 32,
                        color: muted.withValues(alpha: 0.7),
                      ),
                      const SizedBox(height: TunnSpace.sm),
                      Text(
                        'Start page',
                        style: theme.textTheme.titleSmall?.copyWith(
                          color: scheme.onSurface,
                          fontWeight: FontWeight.w600,
                        ),
                      ),
                      const SizedBox(height: TunnSpace.xs),
                      Text(
                        'Enter a URL or *.tunn:<port> address in the bar above.',
                        textAlign: TextAlign.center,
                        style: theme.textTheme.bodyMedium?.copyWith(
                          color: muted,
                        ),
                      ),
                    ],
                  ),
                ),
            ],
          ),
        );
      },
    );
  }

  Widget _buildBookmarkTile(BuildContext context, BrowserBookmark bookmark) {
    final liveTab = workspace.liveTabForBookmark(bookmark);
    final displayUrl = liveTab != null && liveTab.url.isNotEmpty
        ? formatCompactTunnUrl(liveTab.url)
        : formatCompactTunnUrl(bookmark.url);
    return BrowserBookmarkTile(
      bookmark: bookmark,
      isLive: liveTab != null,
      subtitleOverride: displayUrl,
      onTap: () => unawaited(workspace.openBookmark(bookmark)),
      onCloseTab: liveTab == null
          ? null
          : () => unawaited(workspace.closeTab(liveTab.id)),
      onResetHome: liveTab == null
          ? null
          : () => unawaited(workspace.resetBookmarkSlot(bookmark)),
      onOpenInNewTab: () => unawaited(
        workspace.openBookmark(bookmark, forceUnbound: true),
      ),
      onEdit: () => unawaited(
        editBrowserBookmark(
          context,
          workspace: workspace,
          bookmark: bookmark,
        ),
      ),
      onRemove: () => unawaited(workspace.removeBookmark(bookmark.url)),
    );
  }
}
