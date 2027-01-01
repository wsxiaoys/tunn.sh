import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/presentation/browser_address_suggestions.dart';
import 'package:tunn_app/features/browser/presentation/browser_surface_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_address_bar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_toolbar.dart';

/// The top chrome, clipped to [size] (1.0 expanded, 0.0 hidden) so scrolling
/// down slides the AppBar up out of the way while the body takes the space.
class BrowserChromeTopBar extends StatelessWidget
    implements PreferredSizeWidget {
  const BrowserChromeTopBar({
    required this.fullHeight,
    required this.size,
    required this.child,
    super.key,
  });

  final double fullHeight;
  final double size;
  final Widget child;

  @override
  Size get preferredSize => Size.fromHeight(fullHeight * size);

  @override
  Widget build(BuildContext context) {
    return ClipRect(
      child: Align(
        alignment: Alignment.bottomCenter,
        heightFactor: size,
        child: SizedBox(
          height: fullHeight,
          width: double.infinity,
          child: child,
        ),
      ),
    );
  }
}

/// The bottom toolbar, clipped to [size] so scrolling down slides it down out
/// of the way. The bar keeps its natural height (including any safe-area
/// inset), so only the visible fraction is reserved.
class BrowserChromeBottomBar extends StatelessWidget {
  const BrowserChromeBottomBar({
    required this.size,
    required this.child,
    super.key,
  });

  final double size;
  final Widget child;

  @override
  Widget build(BuildContext context) {
    return ClipRect(
      child: Align(
        alignment: Alignment.topCenter,
        heightFactor: size,
        child: child,
      ),
    );
  }
}

/// The three symmetrical 5-button bottom toolbar layouts supported by
/// [BrowserPageToolbar].
enum BrowserToolbarMode { bookmark, web, tui }

/// The browser's top AppBar: address bar, editing `Cancel` or bookmark +
/// reload/stop actions, and the 2px loading progress / hairline bottom edge.
class BrowserPageAppBar extends StatelessWidget {
  const BrowserPageAppBar({
    required this.workspace,
    required this.palette,
    required this.addressController,
    required this.addressFocus,
    required this.editing,
    required this.onBeginEditing,
    required this.onEndEditing,
    required this.onSubmitted,
    required this.onChanged,
    required this.onReload,
    required this.onStop,
    this.showReloadAction = true,
    this.hideReloadOnBookmarkTab = false,
    this.onTapExitBadge,
    super.key,
  });

  final BrowserWorkspaceController workspace;
  final AppPalette palette;
  final TextEditingController addressController;
  final FocusNode addressFocus;
  final bool editing;
  final VoidCallback onBeginEditing;
  final VoidCallback onEndEditing;
  final ValueChanged<String> onSubmitted;
  final ValueChanged<String> onChanged;
  final Future<void> Function() onReload;
  final Future<void> Function() onStop;
  final bool showReloadAction;
  final bool hideReloadOnBookmarkTab;
  final VoidCallback? onTapExitBadge;

  BrowserSurfaceState _surfaceState() {
    return resolveBrowserSurfaceState(
      proxyStatus: workspace.status,
      hasTabs: workspace.tabs.isNotEmpty,
      addressEditing: editing,
      activeTab: workspace.activeTab,
    );
  }

  @override
  Widget build(BuildContext context) {
    // While the address bar is focused the surrounding chrome collapses: the
    // bookmark star and the reload control step aside so the URL field can span
    // the whole top bar, with a compact `Cancel` on the right (the iOS editing
    // layout). This also stops the field from being squeezed into a handful of
    // points while the selection handles are up.
    return AppBar(
      // No leading button: leaving for the Room is the iOS edge swipe, so
      // the address bar starts at the page's edge inset.
      automaticallyImplyLeading: false,
      titleSpacing: TunnSpace.md,
      title: ListenableBuilder(
        listenable: Listenable.merge([
          workspace.tabState,
          workspace.proxyState,
        ]),
        builder: (context, _) => BrowserAddressBar(
          controller: addressController,
          focusNode: addressFocus,
          url: workspace.url,
          accent: palette.accentFor(Theme.of(context).brightness),
          editing: editing,
          rewriteHostActive: workspace.tabState.activeRewriteHost,
          exitNodeName: workspace.exitNodeName,
          onTapExitBadge: onTapExitBadge,
          onTap: onBeginEditing,
          onSubmitted: onSubmitted,
          onChanged: onChanged,
        ),
      ),
      actions: editing
          ? [
              // The compact `Cancel` that leaves the editing layout and
              // restores the full chrome.
              Padding(
                padding: const EdgeInsets.only(right: 6),
                child: TextButton(
                  key: const ValueKey('address-cancel'),
                  onPressed: onEndEditing,
                  style: TextButton.styleFrom(
                    minimumSize: Size.zero,
                    padding: const EdgeInsets.symmetric(horizontal: 10),
                    tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                    visualDensity: VisualDensity.compact,
                  ),
                  child: const Text('Cancel'),
                ),
              ),
            ]
          : [
              ListenableBuilder(
                listenable: Listenable.merge([
                  workspace.tabState,
                  workspace.libraryState,
                ]),
                builder: (context, _) {
                  final url = workspace.url;
                  final bookmarked = workspace.libraryState.isBookmarked(url);
                  return IconButton(
                    tooltip: bookmarked ? 'Remove bookmark' : 'Bookmark',
                    visualDensity: VisualDensity.compact,
                    icon: Icon(
                      bookmarked
                          ? Icons.star_rounded
                          : Icons.star_border_rounded,
                      color: bookmarked
                          ? palette.accentFor(Theme.of(context).brightness)
                          : null,
                    ),
                    onPressed: workspace.tabState.hasPage && url.isNotEmpty
                        ? () => unawaited(
                            workspace.toggleBookmark(
                              url: url,
                              title: workspace.title,
                              iconDataUrl: workspace.activeTab?.favicon,
                              tab: workspace.activeTab,
                            ),
                          )
                        : null,
                  );
                },
              ),
              if (showReloadAction)
                ListenableBuilder(
                  listenable: Listenable.merge([
                    workspace.proxyState,
                    workspace.tabState,
                  ]),
                  builder: (context, _) {
                    if (hideReloadOnBookmarkTab &&
                        workspace.activeTab?.bookmarkUrl != null) {
                      return const SizedBox.shrink();
                    }
                    final surface = _surfaceState();
                    final showStop = surface.showStopAction;
                    return IconButton(
                      tooltip: showStop ? 'Stop loading' : 'Reload page',
                      visualDensity: VisualDensity.compact,
                      icon: Icon(
                        showStop ? Icons.close_rounded : Icons.refresh_rounded,
                      ),
                      onPressed: !workspace.tabState.hasPage
                          ? null
                          : () => unawaited(showStop ? onStop() : onReload()),
                    );
                  },
                ),
            ],
      bottom: PreferredSize(
        preferredSize: const Size.fromHeight(2),
        child: ListenableBuilder(
          listenable: Listenable.merge([
            workspace.proxyState,
            workspace.tabState,
          ]),
          builder: (context, _) {
            final surface = _surfaceState();
            return SizedBox(
              height: 2,
              child: surface.showTopProgressBar
                  ? ValueListenableBuilder<double>(
                      valueListenable: workspace.tabState.progressListenable,
                      builder: (context, progress, _) =>
                          LinearProgressIndicator(
                            minHeight: 2,
                            value: progress > 0 && progress < 1
                                ? progress
                                : null,
                          ),
                    )
                  // At rest (or when a full-surface overlay or address-bar
                  // dropdown is shown) the strip stays a calm hairline edge,
                  // avoiding duplicate progress indicators.
                  : Align(
                      alignment: Alignment.bottomCenter,
                      child: Divider(
                        height: 1,
                        color: Theme.of(context).colorScheme.outlineVariant,
                      ),
                    ),
            );
          },
        ),
      ),
    );
  }
}

/// The bottom toolbar with three symmetrical 5-slot layouts:
/// - [BrowserToolbarMode.bookmark]: `[Back, Forward, Home, Reload/Stop, More]`
///   (horizontal swipe disabled).
/// - [BrowserToolbarMode.web]: `[Back, Forward, New tab, Tabs, More]`
///   (horizontal swipe steps between non-bookmark temporary tabs).
/// - [BrowserToolbarMode.tui]: `[Back, Forward, Minimize to float, Comment mode, More]`
///   (horizontal swipe disabled).
class BrowserPageToolbar extends StatelessWidget {
  const BrowserPageToolbar({
    required this.workspace,
    required this.palette,
    required this.mode,
    required this.onSwitchAdjacentTab,
    required this.onBookmarkHome,
    required this.onNewTab,
    required this.onReload,
    required this.onStop,
    required this.onOpenTabSwitcher,
    required this.onOpenPageActions,
    this.addressEditing = false,
    this.onFloatToTerminal,
    this.commentModeAvailable = false,
    this.onToggleCommentMode,
    super.key,
  });

  final BrowserWorkspaceController workspace;
  final AppPalette palette;
  final BrowserToolbarMode mode;
  final bool addressEditing;
  final ValueChanged<int> onSwitchAdjacentTab;
  final VoidCallback onBookmarkHome;
  final VoidCallback onNewTab;
  final VoidCallback onReload;
  final VoidCallback onStop;
  final VoidCallback onOpenTabSwitcher;
  final VoidCallback onOpenPageActions;
  final VoidCallback? onFloatToTerminal;
  final bool commentModeAvailable;
  final VoidCallback? onToggleCommentMode;

  List<Widget> _buildModeSlots(BuildContext context) {
    final backSlot = BrowserToolbarIconButton(
      tooltip: 'Back',
      icon: Icons.arrow_back_ios_new_rounded,
      onPressed: workspace.tabState.canGoBack
          ? () => unawaited(workspace.activeTab!.goBack())
          : null,
    );
    final forwardSlot = BrowserToolbarIconButton(
      tooltip: 'Forward',
      icon: Icons.arrow_forward_ios_rounded,
      onPressed: workspace.tabState.canGoForward
          ? () => unawaited(workspace.activeTab!.goForward())
          : null,
    );
    final moreSlot = BrowserToolbarIconButton(
      tooltip: 'More',
      icon: Icons.more_horiz_rounded,
      onPressed: onOpenPageActions,
    );

    switch (mode) {
      case BrowserToolbarMode.bookmark:
        final showStop = resolveBrowserSurfaceState(
          proxyStatus: workspace.status,
          hasTabs: workspace.tabs.isNotEmpty,
          addressEditing: addressEditing,
          activeTab: workspace.activeTab,
        ).showStopAction;
        return [
          backSlot,
          forwardSlot,
          BrowserToolbarIconButton(
            key: const ValueKey('browser-home-button'),
            tooltip: 'Home',
            icon: Icons.home_outlined,
            onPressed: onBookmarkHome,
          ),
          BrowserToolbarIconButton(
            key: const ValueKey('browser-toolbar-reload-button'),
            tooltip: showStop ? 'Stop loading' : 'Reload page',
            icon: showStop ? Icons.close_rounded : Icons.refresh_rounded,
            onPressed: !workspace.tabState.hasPage
                ? null
                : (showStop ? onStop : onReload),
          ),
          moreSlot,
        ];
      case BrowserToolbarMode.web:
        return [
          backSlot,
          forwardSlot,
          BrowserToolbarIconButton(
            key: const ValueKey('browser-new-tab-button'),
            tooltip: 'New tab',
            icon: Icons.add_rounded,
            onPressed: onNewTab,
          ),
          BrowserTabCountButton(
            count: workspace.tabCount,
            onPressed: onOpenTabSwitcher,
          ),
          moreSlot,
        ];
      case BrowserToolbarMode.tui:
        final canFloat =
            onFloatToTerminal != null &&
            workspace.tabState.hasPage &&
            workspace.url.isNotEmpty;
        final canToggleComment =
            commentModeAvailable &&
            onToggleCommentMode != null &&
            workspace.tabState.hasPage;
        final commentActive =
            canToggleComment && workspace.tabState.activeCommentMode;
        final accent = palette.accentFor(Theme.of(context).brightness);
        return [
          backSlot,
          forwardSlot,
          BrowserToolbarIconButton(
            key: const ValueKey('browser-float-button'),
            tooltip: 'Minimize to floating window',
            icon: Icons.picture_in_picture_alt_rounded,
            onPressed: canFloat ? onFloatToTerminal : null,
          ),
          BrowserToolbarIconButton(
            key: const ValueKey('browser-toolbar-comment-button'),
            tooltip: 'Comment mode',
            icon: commentActive
                ? Icons.chat_bubble_rounded
                : Icons.chat_bubble_outline_rounded,
            color: commentActive ? accent : null,
            onPressed: canToggleComment ? onToggleCommentMode : null,
          ),
          moreSlot,
        ];
    }
  }

  @override
  Widget build(BuildContext context) {
    final toolbar = BrowserToolbar(slots: _buildModeSlots(context));
    if (mode != BrowserToolbarMode.web) {
      return toolbar;
    }
    // A horizontal swipe across the bottom bar switches temporary tabs in Web
    // mode (Safari / Arc Search's one-handed gesture). The bar's own buttons
    // keep their taps; the drag recognizer only claims a horizontal drag.
    return GestureDetector(
      behavior: HitTestBehavior.translucent,
      onHorizontalDragEnd: (details) {
        final velocity = details.primaryVelocity ?? 0;
        if (velocity < -200) {
          onSwitchAdjacentTab(1);
        } else if (velocity > 200) {
          onSwitchAdjacentTab(-1);
        }
      },
      child: toolbar,
    );
  }
}

/// The autocomplete dropdown shown over the page while the address bar is
/// focused. Empty (so the body gains no overlay) when no suggestion matches.
///
/// Until the user types, [query] is empty, so tapping the bar on an active
/// page immediately surfaces the top Bookmarks and Online Nodes — jumping to a
/// saved bookmark is a one-tap action from any tab. A dark translucent scrim
/// sits beneath the list (and over the page body), so the dropdown no longer
/// visually slices the cards underneath; tapping the scrim blurs the bar and
/// dismisses the overlay.
class BrowserAddressSuggestionsOverlay extends StatelessWidget {
  const BrowserAddressSuggestionsOverlay({
    required this.workspace,
    required this.query,
    required this.onDismiss,
    required this.onSelect,
    super.key,
  });

  final BrowserWorkspaceController workspace;
  final String query;
  final VoidCallback onDismiss;
  final ValueChanged<BrowserAddressSuggestion> onSelect;

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: workspace.libraryState,
      builder: (context, _) {
        final suggestions = browserAddressSuggestions(
          query: query,
          bookmarks: workspace.libraryState.bookmarks,
          recents: workspace.libraryState.recentUrls,
          nodes: workspace.nodes,
        );
        if (suggestions.isEmpty) {
          return const SizedBox.shrink();
        }
        return Stack(
          children: <Widget>[
            Positioned.fill(
              key: const ValueKey('address-suggestions-scrim'),
              child: GestureDetector(
                behavior: HitTestBehavior.opaque,
                onTap: onDismiss,
                child: ColoredBox(color: Colors.black.withValues(alpha: 0.45)),
              ),
            ),
            Positioned(
              key: const ValueKey('address-suggestions'),
              left: 0,
              right: 0,
              top: 0,
              child: BrowserAddressSuggestionsList(
                suggestions: suggestions,
                onSelect: onSelect,
              ),
            ),
          ],
        );
      },
    );
  }
}
