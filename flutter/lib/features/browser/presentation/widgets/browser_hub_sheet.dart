import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_exit_sheet.dart';

/// Opens the modal Web & Browser Hub sheet over Inbox/Room, exposing the
/// URL bar, active tabs, bookmarks, and recent URLs without needing a
/// dedicated bottom navigation tab.
Future<void> showBrowserHubSheet(
  BuildContext context, {
  required BrowserWorkspaceController workspace,
  required VoidCallback onOpenBrowser,
  bool focusAddress = false,
}) {
  return showModalBottomSheet<void>(
    context: context,
    showDragHandle: true,
    isScrollControlled: true,
    useSafeArea: true,
    builder: (sheetContext) => BrowserHubSheet(
      workspace: workspace,
      onOpenBrowser: onOpenBrowser,
      focusAddress: focusAddress,
    ),
  );
}

/// Modal bottom sheet for launching URLs, switching open tabs, managing
/// bookmarks, and reopening recent URLs from the AppBar 🌐 button.
class BrowserHubSheet extends StatefulWidget {
  const BrowserHubSheet({
    required this.workspace,
    required this.onOpenBrowser,
    this.focusAddress = false,
    super.key,
  });

  final BrowserWorkspaceController workspace;
  final VoidCallback onOpenBrowser;
  final bool focusAddress;

  @override
  State<BrowserHubSheet> createState() => _BrowserHubSheetState();
}

class _BrowserHubSheetState extends State<BrowserHubSheet> {
  final TextEditingController _addressController = TextEditingController();
  final FocusNode _addressFocus = FocusNode();

  @override
  void initState() {
    super.initState();
    if (widget.focusAddress) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          _addressFocus.requestFocus();
        }
      });
    }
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
    Navigator.of(context).pop();
    unawaited(widget.workspace.openUrl(url, inNewTab: true));
    widget.onOpenBrowser();
  }

  void _openTab(BrowserTab tab) {
    Navigator.of(context).pop();
    widget.workspace.switchTab(tab.id);
    widget.onOpenBrowser();
  }

  static String _compactTunnDisplay(String url) {
    final display = formatBrowserDisplayUrl(url);
    return display
        .replaceFirst('.tunn:', ':')
        .replaceFirst(RegExp(r'\.tunn(?=/|\?|#|$)'), '');
  }

  static String _normalizeForMatch(String url) {
    final trimmed = url.trim().toLowerCase();
    return trimmed.endsWith('/') && trimmed.length > 1
        ? trimmed.substring(0, trimmed.length - 1)
        : trimmed;
  }

  void _openBookmark(BrowserBookmark bookmark) {
    Navigator.of(context).pop();
    final target = _normalizeForMatch(bookmark.url);
    for (final tab in widget.workspace.tabs) {
      if (_normalizeForMatch(tab.url) == target) {
        tab.setStandalone(bookmark.standalone);
        widget.workspace.switchTab(tab.id);
        widget.onOpenBrowser();
        return;
      }
    }
    unawaited(widget.workspace.openBookmark(bookmark, inNewTab: true));
    widget.onOpenBrowser();
  }

  void _openRecent(String url) {
    Navigator.of(context).pop();
    unawaited(widget.workspace.openUrl(url, inNewTab: true));
    widget.onOpenBrowser();
  }

  Future<void> _openExitSheet() async {
    final workspace = widget.workspace;
    final selection = await showBrowserExitSheet(
      context,
      nodes: workspace.nodes,
      selectedNodeName: workspace.exitNodeName,
      status: workspace.exitStatus,
      exitRoute: workspace.exitRoute,
      onExitRouteChanged: workspace.setExitRoute,
      vpnModeEnabled: workspace.vpnModeEnabled,
      vpnProfileInstalled: workspace.vpnProfileInstalled,
      vpnPermissionDenied: workspace.vpnPermissionDenied,
      vpnBusy: workspace.vpnBusy,
      onToggleVpnMode: workspace.toggleVpnMode,
      refreshListenable: workspace.proxyState,
      readSelectedNodeName: () => workspace.exitNodeName,
      readStatus: () => workspace.exitStatus,
      readExitRoute: () => workspace.exitRoute,
      readVpnModeEnabled: () => workspace.vpnModeEnabled,
      readVpnProfileInstalled: () => workspace.vpnProfileInstalled,
      readVpnPermissionDenied: () => workspace.vpnPermissionDenied,
      readVpnBusy: () => workspace.vpnBusy,
    );
    if (!mounted || selection == null) {
      return;
    }
    final error = await workspace.selectExitNode(selection.nodeName);
    if (!mounted) {
      return;
    }
    if (error != null) {
      showTunnToast(context, 'Exit failed: $error');
      return;
    }
    final selected = workspace.exitNodeName;
    showTunnToast(context, selected != null ? 'Exit: $selected' : 'Exit off');
  }

  @override
  Widget build(BuildContext context) {
    final maxHeight = MediaQuery.sizeOf(context).height * 0.82;
    return ConstrainedBox(
      key: const ValueKey('browser-hub-sheet'),
      constraints: BoxConstraints(maxHeight: maxHeight),
      child: Padding(
        padding: EdgeInsets.only(
          bottom: MediaQuery.viewInsetsOf(context).bottom,
        ),
        child: ListenableBuilder(
          listenable: Listenable.merge([
            widget.workspace.tabState,
            widget.workspace.libraryState,
          ]),
          builder: (context, _) => _buildContent(context),
        ),
      ),
    );
  }

  Widget _buildContent(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final muted = scheme.onSurfaceVariant;
    final tabs = widget.workspace.tabs;
    final activeTabId = widget.workspace.activeTab?.id;
    final bookmarks = widget.workspace.bookmarks;
    final recents = widget.workspace.recentUrls;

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

    return BrowserSheetBody(
      scrollable: true,
      children: [
        Padding(
          padding: const EdgeInsets.fromLTRB(
            TunnSpace.lg,
            TunnSpace.xs,
            TunnSpace.lg,
            0,
          ),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              ListenableBuilder(
                listenable: widget.workspace.proxyState,
                builder: (context, _) => _HubSheetAddressInput(
                  controller: _addressController,
                  focusNode: _addressFocus,
                  exitNodeName: widget.workspace.exitNodeName,
                  onTapExit: () => unawaited(_openExitSheet()),
                  onSubmitted: _submitAddress,
                ),
              ),
              const SizedBox(height: TunnSpace.lg),
              if (tabs.isNotEmpty)
                ...section(
                  label: 'Open tabs',
                  action: tabs.length > 1
                      ? mutedAction(
                          key: const ValueKey(
                            'browser-hub-sheet-close-all-tabs',
                          ),
                          label: 'Close all',
                          onPressed: () =>
                              unawaited(widget.workspace.closeAllTabs()),
                        )
                      : null,
                  rows: [
                    for (final tab in tabs)
                      TunnListRow(
                        key: ValueKey('browser-hub-sheet-tab:${tab.id}'),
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
              if (bookmarks.isNotEmpty)
                ...section(
                  label: 'Bookmarks',
                  rows: [
                    for (final bookmark in bookmarks)
                      BrowserBookmarkTile(
                        bookmark: bookmark,
                        subtitleOverride: _compactTunnDisplay(bookmark.url),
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
              if (recents.isNotEmpty)
                ...section(
                  label: 'Recent',
                  action: mutedAction(
                    key: const ValueKey('browser-hub-sheet-clear-recents'),
                    label: 'Clear',
                    onPressed: () => unawaited(widget.workspace.clearRecents()),
                  ),
                  rows: [
                    for (final url in recents)
                      BrowserRecentTile(
                        url: url,
                        titleOverride: _compactTunnDisplay(url),
                        onTap: () => _openRecent(url),
                        onRemove: () =>
                            unawaited(widget.workspace.removeRecent(url)),
                      ),
                  ],
                ),
              if (tabs.isEmpty && bookmarks.isEmpty && recents.isEmpty)
                Padding(
                  padding: const EdgeInsets.only(bottom: TunnSpace.md),
                  child: Text(
                    'Type a *.tunn:<port> address above or tap the globe icon '
                    'on any online node.',
                    style: theme.textTheme.bodyMedium?.copyWith(color: muted),
                  ),
                ),
            ],
          ),
        ),
      ],
    );
  }
}

class _HubSheetAddressInput extends StatelessWidget {
  const _HubSheetAddressInput({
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
    final exitActive = exitNodeName != null && exitNodeName!.isNotEmpty;
    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        return TextField(
          key: const ValueKey('browser-hub-sheet-address-input'),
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
                      padding: const EdgeInsets.only(right: TunnSpace.sm),
                      child: GestureDetector(
                        behavior: HitTestBehavior.opaque,
                        onTap: onTapExit,
                        child: Container(
                          key: const ValueKey('hub-exit-badge'),
                          constraints: const BoxConstraints(maxWidth: 112),
                          padding: const EdgeInsets.symmetric(
                            horizontal: 7,
                            vertical: 3,
                          ),
                          decoration: BoxDecoration(
                            color: exitActive
                                ? scheme.onSurface.withValues(alpha: 0.07)
                                : scheme.surfaceContainerHigh,
                            borderRadius: BorderRadius.circular(6),
                            border: Border.all(color: scheme.outlineVariant),
                          ),
                          child: Row(
                            mainAxisSize: MainAxisSize.min,
                            children: [
                              if (exitActive) ...[
                                Container(
                                  width: 6,
                                  height: 6,
                                  decoration: BoxDecoration(
                                    color: scheme.primary.withValues(
                                      alpha: 0.85,
                                    ),
                                    shape: BoxShape.circle,
                                  ),
                                ),
                                const SizedBox(width: 5),
                              ] else ...[
                                Icon(
                                  Icons.outbound_rounded,
                                  size: 12,
                                  color: scheme.onSurfaceVariant,
                                ),
                                const SizedBox(width: 3),
                              ],
                              Flexible(
                                child: Text(
                                  exitActive ? exitNodeName! : 'Exit',
                                  maxLines: 1,
                                  overflow: TextOverflow.ellipsis,
                                  style: theme.textTheme.labelSmall?.copyWith(
                                    color: exitActive
                                        ? scheme.onSurface
                                        : scheme.onSurfaceVariant,
                                    fontSize: 11,
                                    fontWeight: FontWeight.w500,
                                    height: 1.2,
                                  ),
                                ),
                              ),
                            ],
                          ),
                        ),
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
