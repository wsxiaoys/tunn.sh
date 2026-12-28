import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_address_bar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/network_sheet.dart';

/// Top-level Web hub view: Omnibox (+ Exit badge), Bookmarks with live slot
/// ownership indicators, deduplicated temporary `Open tabs`, and `Recent`.
class RoomWebHubView extends StatefulWidget {
  const RoomWebHubView({
    required this.workspace,
    required this.onOpenBrowser,
    this.isActive = true,
    this.focusAddress = false,
    this.onFocusAddressConsumed,
    super.key,
  });

  final BrowserWorkspaceController workspace;
  final VoidCallback onOpenBrowser;

  /// Whether this view is currently visible in its parent shell (e.g. `false`
  /// while another root tab is active inside an `IndexedStack`). Transitioning
  /// to `false` dismisses any active address-bar focus so the soft keyboard
  /// does not linger over non-input views.
  final bool isActive;

  /// When true (and [isActive] is true), focuses the address bar on the next
  /// frame and invokes [onFocusAddressConsumed].
  final bool focusAddress;
  final VoidCallback? onFocusAddressConsumed;

  @override
  State<RoomWebHubView> createState() => _RoomWebHubViewState();
}

class _RoomWebHubViewState extends State<RoomWebHubView> {
  final TextEditingController _addressController = TextEditingController();
  final FocusNode _addressFocus = FocusNode();
  bool _focusScheduled = false;

  @override
  void initState() {
    super.initState();
    _maybeScheduleFocus();
  }

  @override
  void didUpdateWidget(covariant RoomWebHubView oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.isActive && !widget.isActive) {
      _addressFocus.unfocus();
    } else if (widget.isActive &&
        widget.focusAddress &&
        (!oldWidget.focusAddress || !oldWidget.isActive)) {
      _maybeScheduleFocus();
    }
  }

  void _maybeScheduleFocus() {
    if (!widget.isActive || !widget.focusAddress || _focusScheduled) return;
    _focusScheduled = true;
    WidgetsBinding.instance.addPostFrameCallback((_) {
      _focusScheduled = false;
      if (!mounted || !widget.isActive) return;
      widget.onFocusAddressConsumed?.call();
      _addressFocus.requestFocus();
    });
  }

  @override
  void dispose() {
    _addressController.dispose();
    _addressFocus.dispose();
    super.dispose();
  }

  void _submitAddress(String value) {
    final url = normalizeBrowserUrl(
      value,
      knownNodes: [for (final node in widget.workspace.nodes) node.name],
    );
    if (url.isEmpty) {
      return;
    }
    _addressController.clear();
    _addressFocus.unfocus();
    unawaited(widget.workspace.openSmartUrl(url));
    widget.onOpenBrowser();
  }

  void _openTab(BrowserTab tab) {
    _addressFocus.unfocus();
    widget.workspace.switchTab(tab.id);
    widget.onOpenBrowser();
  }

  static String _compactTunnDisplay(String url) {
    final display = formatBrowserDisplayUrl(url);
    return display
        .replaceFirst('.tunn:', ':')
        .replaceFirst(RegExp(r'\.tunn(?=/|\?|#|$)'), '');
  }

  void _openBookmark(BrowserBookmark bookmark) {
    _addressFocus.unfocus();
    unawaited(widget.workspace.openBookmark(bookmark, inNewTab: true));
    widget.onOpenBrowser();
  }

  void _resetBookmarkHome(BrowserBookmark bookmark) {
    _addressFocus.unfocus();
    unawaited(widget.workspace.resetBookmarkSlot(bookmark));
    widget.onOpenBrowser();
  }

  void _openBookmarkInNewTab(BrowserBookmark bookmark) {
    _addressFocus.unfocus();
    unawaited(
      widget.workspace.openBookmark(
        bookmark,
        inNewTab: true,
        forceUnbound: true,
      ),
    );
    widget.onOpenBrowser();
  }

  void _openRecent(String url) {
    _addressFocus.unfocus();
    unawaited(widget.workspace.openSmartUrl(url));
    widget.onOpenBrowser();
  }

  Future<void> _openExitSheet() {
    _addressFocus.unfocus();
    return showWorkspaceNetworkSheet(
      context,
      workspace: widget.workspace,
    );
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      key: const ValueKey('room-web-hub-view'),
      listenable: Listenable.merge([
        widget.workspace.tabState,
        widget.workspace.libraryState,
      ]),
      builder: (context, _) => _buildContent(context),
    );
  }

  Widget _buildContent(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final muted = scheme.onSurfaceVariant;
    final tabs = widget.workspace.tabs;
    final temporaryTabs = <BrowserTab>[
      for (final tab in tabs)
        if (tab.bookmarkUrl == null) tab,
    ];
    final activeTabId = widget.workspace.activeTab?.id;
    final bookmarks = widget.workspace.libraryState.bookmarks;
    final recents = widget.workspace.libraryState.recentUrls;

    Widget mutedAction({
      required String label,
      required VoidCallback onPressed,
      Key? key,
    }) => TextButton(
      key: key,
      onPressed: onPressed,
      style: TextButton.styleFrom(
        foregroundColor: muted,
        visualDensity: VisualDensity.compact,
        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
        minimumSize: Size.zero,
        padding: const EdgeInsets.symmetric(horizontal: TunnSpace.sm),
      ),
      child: Text(label),
    );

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

    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        ListenableBuilder(
          listenable: widget.workspace.proxyState,
          builder: (context, _) => _RoomWebAddressInput(
            controller: _addressController,
            focusNode: _addressFocus,
            exitNodeName: widget.workspace.exitNodeName,
            onTapExit: () => unawaited(_openExitSheet()),
            onSubmitted: _submitAddress,
          ),
        ),
        const SizedBox(height: TunnSpace.lg),
        if (bookmarks.isNotEmpty)
          ...section(
            label: 'Bookmarks',
            rows: [
              for (final bookmark in bookmarks)
                () {
                  final liveTab = widget.workspace.liveTabForBookmark(bookmark);
                  final displayUrl = liveTab != null && liveTab.url.isNotEmpty
                      ? _compactTunnDisplay(liveTab.url)
                      : _compactTunnDisplay(bookmark.url);
                  return BrowserBookmarkTile(
                    bookmark: bookmark,
                    isLive: liveTab != null,
                    subtitleOverride: displayUrl,
                    onTap: () => _openBookmark(bookmark),
                    onCloseTab: liveTab == null
                        ? null
                        : () => unawaited(
                            widget.workspace.closeTab(liveTab.id),
                          ),
                    onResetHome: liveTab == null
                        ? null
                        : () => _resetBookmarkHome(bookmark),
                    onOpenInNewTab: () => _openBookmarkInNewTab(bookmark),
                    onEdit: () => unawaited(
                      editBrowserBookmark(
                        context,
                        workspace: widget.workspace,
                        bookmark: bookmark,
                      ),
                    ),
                    onRemove: () => unawaited(
                      widget.workspace.removeBookmark(bookmark.url),
                    ),
                  );
                }(),
            ],
          ),
        if (temporaryTabs.isNotEmpty)
          ...section(
            label: 'Open tabs',
            action: temporaryTabs.length > 1
                ? mutedAction(
                    key: const ValueKey('room-web-close-all-tabs'),
                    label: 'Close all',
                    onPressed: () =>
                        unawaited(widget.workspace.closeTemporaryTabs()),
                  )
                : null,
            rows: [
              for (final tab in temporaryTabs)
                TunnListRow(
                  key: ValueKey('room-web-tab:${tab.id}'),
                  onTap: () => _openTab(tab),
                  leading: TunnIconWell.icon(
                    Icons.public_rounded,
                    tint: tab.id == activeTabId ? scheme.primary : null,
                  ),
                  title: browserTabTitle(tab).replaceFirst(
                    RegExp(r'\.tunn$'),
                    '',
                  ),
                  subtitle: tab.url.isEmpty
                      ? 'Start page'
                      : _compactTunnDisplay(tab.url),
                  trailing: [
                    TunnRowAction(
                      tooltip: 'Close tab',
                      icon: Icons.close_rounded,
                      onPressed: () =>
                          unawaited(widget.workspace.closeTab(tab.id)),
                    ),
                  ],
                ),
            ],
          ),
        if (recents.isNotEmpty)
          ...section(
            label: 'Recent',
            action: mutedAction(
              key: const ValueKey('room-web-clear-recents'),
              label: 'Clear',
              onPressed: () =>
                  unawaited(widget.workspace.libraryState.clearRecents()),
            ),
            rows: [
              for (final url in recents)
                BrowserRecentTile(
                  url: url,
                  titleOverride: _compactTunnDisplay(url),
                  onTap: () => _openRecent(url),
                  onRemove: () =>
                      unawaited(widget.workspace.libraryState.removeRecent(url)),
                ),
            ],
          ),
        if (tabs.isEmpty && bookmarks.isEmpty && recents.isEmpty)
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
                  'No open web tabs',
                  style: theme.textTheme.titleSmall?.copyWith(
                    color: scheme.onSurface,
                    fontWeight: FontWeight.w600,
                  ),
                ),
                const SizedBox(height: TunnSpace.xs),
                Text(
                  'Enter a *.tunn:<port> address above or tap the globe icon '
                  'on any online node.',
                  textAlign: TextAlign.center,
                  style: theme.textTheme.bodyMedium?.copyWith(color: muted),
                ),
              ],
            ),
          ),
      ],
    );
  }
}

class _RoomWebAddressInput extends StatelessWidget {
  const _RoomWebAddressInput({
    required this.controller,
    required this.focusNode,
    required this.onSubmitted,
    this.exitNodeName,
    this.onTapExit,
  });

  final TextEditingController controller;
  final FocusNode focusNode;
  final ValueChanged<String> onSubmitted;
  final String? exitNodeName;
  final VoidCallback? onTapExit;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        return TextField(
          key: const ValueKey('room-web-address-input'),
          controller: controller,
          focusNode: focusNode,
          keyboardType: TextInputType.url,
          textInputAction: TextInputAction.go,
          autocorrect: false,
          enableSuggestions: false,
          onSubmitted: onSubmitted,
          style: theme.textTheme.bodyLarge?.copyWith(fontSize: 15, height: 1.3),
          decoration: InputDecoration(
            isDense: true,
            filled: true,
            fillColor: scheme.surfaceContainerHighest,
            contentPadding: const EdgeInsets.symmetric(
              horizontal: TunnSpace.md,
              vertical: 12,
            ),
            hintText: 'Enter URL or node:port',
            prefixIcon: Icon(
              Icons.public_rounded,
              size: 20,
              color: scheme.onSurfaceVariant,
            ),
            prefixIconConstraints: const BoxConstraints(minWidth: 42),
            enabledBorder: OutlineInputBorder(
              borderRadius: BorderRadius.circular(TunnRadius.control),
              borderSide: BorderSide.none,
            ),
            suffixIcon: controller.text.isEmpty
                ? Center(
                    widthFactor: 1.0,
                    child: Padding(
                      padding: const EdgeInsets.only(right: TunnSpace.xs),
                      child: BrowserExitIconButton(
                        key: const ValueKey('hub-exit-badge'),
                        exitNodeName: exitNodeName,
                        accent: scheme.primary,
                        onTap: onTapExit,
                      ),
                    ),
                  )
                : IconButton(
                    tooltip: 'Clear',
                    icon: const Icon(Icons.cancel_rounded, size: 18),
                    onPressed: () {
                      controller.clear();
                      focusNode.requestFocus();
                    },
                  ),
            suffixIconConstraints: const BoxConstraints(minWidth: 38),
          ),
        );
      },
    );
  }
}
