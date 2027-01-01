import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_address_suggestions.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_find_bar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_chrome.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_start_page_view.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_state_views.dart';

/// The `<displayHost>` the connecting state names for [tab]: the host it is
/// dialing, or its clean display form when the URL has no parseable host.
String browserConnectingHost(BrowserTab tab) {
  final url = tab.url;
  return browserHostOf(url) ?? formatBrowserDisplayUrl(url);
}

/// The main viewport of the browser page: proxy starting / unavailable states,
/// the keep-alive `IndexedStack` of mounted tab views, connecting/error
/// overlays, the inline find-in-page bar, and the address-bar suggestions
/// overlay.
class BrowserPageBody extends StatelessWidget {
  const BrowserPageBody({
    required this.workspace,
    required this.mountedTabIds,
    required this.addressEditing,
    required this.suggestionQuery,
    required this.findVisible,
    required this.findController,
    required this.findFocus,
    required this.findResult,
    required this.onDismissSuggestions,
    required this.onSelectSuggestion,
    required this.onOpenNodePicker,
    required this.onFindChanged,
    required this.onFindPrevious,
    required this.onFindNext,
    required this.onFindClose,
    this.tabBodyBuilder,
    super.key,
  });

  final BrowserWorkspaceController workspace;
  final Set<String> mountedTabIds;
  final bool addressEditing;
  final String suggestionQuery;
  final bool findVisible;
  final TextEditingController findController;
  final FocusNode findFocus;
  final BrowserFindResult findResult;
  final VoidCallback onDismissSuggestions;
  final ValueChanged<BrowserAddressSuggestion> onSelectSuggestion;
  final VoidCallback onOpenNodePicker;
  final ValueChanged<String> onFindChanged;
  final VoidCallback onFindPrevious;
  final VoidCallback onFindNext;
  final VoidCallback onFindClose;
  final Widget Function(BuildContext context, BrowserTab tab)? tabBodyBuilder;

  Widget _suggestionOverlay() {
    return Positioned.fill(
      child: BrowserAddressSuggestionsOverlay(
        workspace: workspace,
        query: suggestionQuery,
        onDismiss: onDismissSuggestions,
        onSelect: onSelectSuggestion,
      ),
    );
  }

  Widget _tabView(
    BuildContext context,
    BrowserTab tab,
    TunnSocksEndpoint? endpoint,
  ) {
    final customBuilder = tabBodyBuilder;
    if (customBuilder != null) {
      return customBuilder(context, tab);
    }
    final native = tab.nativeController;
    if (native == null || endpoint == null) {
      return const UnsupportedBrowserBody();
    }
    final bypassSocks = workspace.isSystemVpnActive;
    return NativeBrowserView(
      controller: native,
      proxyHost: bypassSocks ? '' : endpoint.host,
      proxyPort: bypassSocks ? 0 : endpoint.port,
      initialUrl: tab.url.isEmpty ? null : tab.url,
      tabId: tab.id,
    );
  }

  @override
  Widget build(BuildContext context) {
    switch (workspace.status) {
      case BrowserProxyStatus.idle:
      case BrowserProxyStatus.starting:
        final active = workspace.activeTab;
        final host = active == null ? '' : browserConnectingHost(active);
        return TunnSurfaceOverlay(
          key: const ValueKey('browser-proxy-starting'),
          loading: true,
          framedIndicator: true,
          title: host.isEmpty ? 'Starting browser…' : 'Connecting to $host…',
          titleKey: const ValueKey('browser-proxy-starting-label'),
        );
      case BrowserProxyStatus.unavailable:
        return BrowserUnavailableState(
          message: workspace.proxyState.unavailableMessage,
          onRetry: () => unawaited(workspace.ensureProxy()),
        );
      case BrowserProxyStatus.ready:
        final tabs = workspace.tabs;
        if (tabs.isEmpty) {
          return Stack(
            children: <Widget>[
              const SizedBox.expand(),
              if (addressEditing) _suggestionOverlay(),
            ],
          );
        }
        final active = workspace.activeTab!;
        final children = <Widget>[
          Positioned.fill(
            child: IndexedStack(
              index: workspace.activeIndex,
              children: [
                for (final tab in tabs)
                  KeyedSubtree(
                    key: ValueKey(tab.id),
                    child: mountedTabIds.contains(tab.id)
                        ? _tabView(context, tab, workspace.endpoint)
                        : const SizedBox.shrink(),
                  ),
              ],
            ),
          ),
        ];
        if (!active.hasPage) {
          children.add(
            Positioned.fill(
              child: BrowserStartPageView(workspace: workspace),
            ),
          );
        }
        if (active.isConnecting) {
          // A fresh load that has not painted yet: a minimal connecting state
          // on the dark canvas, so the viewport never looks dead/frozen.
          children.add(
            Positioned.fill(
              key: const ValueKey('browser-connecting'),
              child: BrowserConnectingOverlay(
                host: browserConnectingHost(active),
              ),
            ),
          );
        }
        final error = active.lastError;
        if (error != null) {
          children.add(
            Positioned.fill(
              key: const ValueKey('browser-error'),
              child: ListenableBuilder(
                listenable: workspace.libraryState,
                builder: (context, _) {
                  // A provisional failure often arrives with an empty URL (the
                  // web view's `url` is still nil), so fall back to the address
                  // the tab is on — host extraction must never see "".
                  final failingUrl = error.url.isNotEmpty
                      ? error.url
                      : active.url;
                  final sleepingNode = browserSleepingNodeName(
                    failingUrl,
                    workspace.nodes,
                  );
                  final offlineNode = browserOfflineNodeName(
                    failingUrl,
                    workspace.nodes,
                  );
                  return BrowserLoadErrorView(
                    title: browserLoadErrorTitle(
                      error,
                      workspace.nodes,
                      fallbackUrl: active.url,
                    ),
                    hint: browserLoadErrorHint(
                      error,
                      workspace.nodes,
                      fallbackUrl: active.url,
                    ),
                    message: error.message,
                    offline: offlineNode != null,
                    sleeping: sleepingNode != null,
                    onRetry: () => unawaited(active.retry()),
                    onNodes: onOpenNodePicker,
                  );
                },
              ),
            ),
          );
        }
        if (findVisible && active.hasPage) {
          // Directly beneath the AppBar, over the page.
          children.add(
            Positioned(
              key: const ValueKey('find-in-page-bar'),
              left: 0,
              right: 0,
              top: 0,
              child: BrowserFindInPageBar(
                controller: findController,
                focusNode: findFocus,
                result: findResult,
                onChanged: onFindChanged,
                onPrevious: onFindPrevious,
                onNext: onFindNext,
                onClose: onFindClose,
              ),
            ),
          );
        }
        // The autocomplete dropdown sits above everything else in the body,
        // so it is never hidden behind the web view or the find bar.
        if (addressEditing) {
          children.add(_suggestionOverlay());
        }
        return Stack(children: children);
    }
  }
}
