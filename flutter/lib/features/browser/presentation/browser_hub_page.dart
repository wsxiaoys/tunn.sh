import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/domain/browser_detected_port.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/agent_widgets.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

/// The dedicated Browser tab in the room shell: a home / launcher hub holding
/// the address input, open tabs, bookmarks, online room nodes, and recent URLs.
///
/// Opening any URL, tab, bookmark, node+port, or recent entry hands off to
/// [onOpenBrowser], which pushes `BrowserPage` on top of the shell and starts
/// the room's SOCKS5 proxy lazily.
class BrowserHubPage extends StatefulWidget {
  const BrowserHubPage({
    required this.workspace,
    required this.roomController,
    required this.hasOpenWork,
    required this.palette,
    required this.onOpenBrowser,
    required this.onOpenAppearance,
    required this.onLock,
    required this.onDisconnect,
    this.quickPorts = defaultBrowserPorts,
    this.focusAddress = false,
    this.onAddressFocused,
    super.key,
  });

  final BrowserWorkspaceController workspace;
  final RoomController roomController;
  final bool Function() hasOpenWork;
  final AppPalette palette;
  final VoidCallback onOpenBrowser;
  final VoidCallback onOpenAppearance;
  final VoidCallback onLock;
  final VoidCallback onDisconnect;
  final List<int> quickPorts;
  final bool focusAddress;
  final VoidCallback? onAddressFocused;

  @override
  State<BrowserHubPage> createState() => _BrowserHubPageState();
}

class _BrowserHubPageState extends State<BrowserHubPage> {
  final TextEditingController _addressController = TextEditingController();
  final FocusNode _addressFocus = FocusNode();

  @override
  void initState() {
    super.initState();
    if (widget.focusAddress) {
      _scheduleAddressFocus();
    }
  }

  @override
  void didUpdateWidget(covariant BrowserHubPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (widget.focusAddress && !oldWidget.focusAddress) {
      _scheduleAddressFocus();
    }
  }

  void _scheduleAddressFocus() {
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted) {
        return;
      }
      _addressFocus.requestFocus();
      widget.onAddressFocused?.call();
    });
  }

  @override
  void dispose() {
    _addressController.dispose();
    _addressFocus.dispose();
    super.dispose();
  }

  List<RoomNode> get _onlineNodes => [
    for (final node in widget.workspace.nodes)
      if (node.online) node,
  ];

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
    unawaited(widget.workspace.openUrl(url, inNewTab: true));
    widget.onOpenBrowser();
  }

  void _openTab(BrowserTab tab) {
    widget.workspace.switchTab(tab.id);
    widget.onOpenBrowser();
  }

  void _openBookmark(BrowserBookmark bookmark) {
    unawaited(widget.workspace.openBookmark(bookmark, inNewTab: true));
    widget.onOpenBrowser();
  }

  Future<void> _launchNode(RoomNode node) async {
    final port = await showBrowserPortSheet(
      context,
      node: node,
      ports: widget.quickPorts,
      // TODO: wire to ctrl op: "ports"
      loadDetectedPorts: (_) async => mockBrowserDetectedPorts,
    );
    if (!mounted || port == null) {
      return;
    }
    unawaited(
      widget.workspace.openUrl('${node.name}.tunn:$port', inNewTab: true),
    );
    widget.onOpenBrowser();
  }

  void _openRecent(String url) {
    unawaited(widget.workspace.openUrl(url, inNewTab: true));
    widget.onOpenBrowser();
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(
        title: const Text('Browser'),
        actions: buildRoomAppBarActions(
          context: context,
          controller: widget.roomController,
          hasOpenWork: widget.hasOpenWork,
          onOpenAppearance: widget.onOpenAppearance,
          onLock: widget.onLock,
          onDisconnect: widget.onDisconnect,
        ),
      ),
      body: TunnBackdrop(
        palette: widget.palette,
        child: SafeArea(
          child: ListenableBuilder(
            listenable: Listenable.merge([
              widget.roomController,
              widget.workspace,
            ]),
            builder: (context, _) => _buildBody(context),
          ),
        ),
      ),
    );
  }

  Widget _buildBody(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final muted = scheme.onSurfaceVariant;
    final tabs = widget.workspace.tabs;
    final activeTabId = widget.workspace.activeTab?.id;
    final bookmarks = widget.workspace.bookmarks;
    final nodes = _onlineNodes;
    final recents = widget.workspace.recentUrls;

    Widget emptyHint(String text) => Padding(
      padding: const EdgeInsets.symmetric(vertical: TunnSpace.xs),
      child: Text(
        text,
        style: theme.textTheme.bodyMedium?.copyWith(color: muted),
      ),
    );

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
      const SizedBox(height: TunnSpace.md),
      for (var i = 0; i < rows.length; i++) ...[
        if (i > 0) const SizedBox(height: TunnSpace.sm),
        rows[i],
      ],
      const SizedBox(height: TunnSpace.xl),
    ];

    return RefreshIndicator(
      color: scheme.primary,
      onRefresh: widget.roomController.pullRefresh,
      child: ListView(
        physics: const AlwaysScrollableScrollPhysics(),
        padding: const EdgeInsets.fromLTRB(
          TunnSpace.lg,
          TunnSpace.md,
          TunnSpace.lg,
          TunnSpace.xxl,
        ),
        children: [
          _HubAddressInput(
            controller: _addressController,
            focusNode: _addressFocus,
            onSubmitted: _submitAddress,
          ),
          const SizedBox(height: TunnSpace.xl),
          if (tabs.isNotEmpty)
            ...section(
              label: 'Open tabs',
              action: tabs.length > 1
                  ? mutedAction(
                      key: const ValueKey('browser-hub-close-all-tabs'),
                      label: 'Close all',
                      onPressed: () =>
                          unawaited(widget.workspace.closeAllTabs()),
                    )
                  : null,
              rows: [
                for (final tab in tabs)
                  TunnListRow(
                    key: ValueKey('browser-hub-tab:${tab.id}'),
                    onTap: () => _openTab(tab),
                    leading: TunnIconWell.icon(
                      Icons.public_rounded,
                      tint: tab.id == activeTabId ? scheme.primary : null,
                    ),
                    title: browserTabTitle(tab),
                    subtitle: browserTabSubtitle(tab),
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
          if (bookmarks.isNotEmpty)
            ...section(
              label: 'Bookmarks',
              rows: [
                for (final bookmark in bookmarks)
                  BrowserBookmarkTile(
                    bookmark: bookmark,
                    onTap: () => _openBookmark(bookmark),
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
                  ),
              ],
            ),
          ...section(
            label: 'Shortcuts',
            rows: [
              if (nodes.isEmpty)
                emptyHint('No nodes are online in this room yet.')
              else
                for (final node in nodes)
                  BrowserNodeLaunchTile(
                    node: node,
                    onTap: () => unawaited(_launchNode(node)),
                  ),
            ],
          ),
          ...section(
            label: 'Recent',
            action: recents.isEmpty
                ? null
                : mutedAction(
                    key: const ValueKey('browser-hub-clear-recents'),
                    label: 'Clear',
                    onPressed: () => unawaited(widget.workspace.clearRecents()),
                  ),
            rows: [
              if (recents.isEmpty)
                emptyHint(
                  'Nothing yet — type an address above or pick a shortcut.',
                )
              else
                for (final url in recents)
                  BrowserRecentTile(
                    url: url,
                    onTap: () => _openRecent(url),
                    onRemove: () =>
                        unawaited(widget.workspace.removeRecent(url)),
                  ),
            ],
          ),
        ],
      ),
    );
  }
}

class _HubAddressInput extends StatelessWidget {
  const _HubAddressInput({
    required this.controller,
    required this.focusNode,
    required this.onSubmitted,
  });

  final TextEditingController controller;
  final FocusNode focusNode;
  final ValueChanged<String> onSubmitted;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        return TextField(
          key: const ValueKey('browser-hub-address-input'),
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
            hintText: 'Search or enter *.tunn address',
            prefixIcon: Icon(
              Icons.search_rounded,
              size: 20,
              color: scheme.onSurfaceVariant,
            ),
            prefixIconConstraints: const BoxConstraints(minWidth: 42),
            enabledBorder: OutlineInputBorder(
              borderRadius: BorderRadius.circular(TunnRadius.control),
              borderSide: BorderSide.none,
            ),
            suffixIcon: controller.text.isEmpty
                ? null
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
