import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';

/// Exclusive primary body state for [BrowserPage].
enum BrowserBodyView {
  /// The embedded SOCKS5 proxy is starting up.
  proxyStarting,

  /// The proxy could not start.
  unavailable,

  /// No open tab is available to display.
  empty,

  /// A fresh tab navigation is in flight before first paint.
  connecting,

  /// The active tab reported a load failure.
  error,

  /// The live web view is visible.
  page,
}

/// Derived chrome + body presentation state for [BrowserPage].
///
/// Keeping both the body view and the top AppBar progress indicator in one
/// pure resolver ensures the top `LinearProgressIndicator` never competes with
/// the centered connecting overlay, empty state, address-bar suggestions, or
/// load-error screen.
class BrowserSurfaceState {
  const BrowserSurfaceState({
    required this.body,
    required this.showTopProgressBar,
    required this.showStopAction,
  });

  final BrowserBodyView body;
  final bool showTopProgressBar;
  final bool showStopAction;

  @override
  bool operator ==(Object other) =>
      other is BrowserSurfaceState &&
      other.body == body &&
      other.showTopProgressBar == showTopProgressBar &&
      other.showStopAction == showStopAction;

  @override
  int get hashCode => Object.hash(body, showTopProgressBar, showStopAction);
}

/// Computes the exclusive [BrowserSurfaceState] from current proxy, tab, and
/// chrome flags.
BrowserSurfaceState resolveBrowserSurfaceState({
  required BrowserProxyStatus proxyStatus,
  required bool hasTabs,
  required bool addressEditing,
  required BrowserTab? activeTab,
}) {
  final BrowserBodyView body;
  switch (proxyStatus) {
    case BrowserProxyStatus.idle:
    case BrowserProxyStatus.starting:
      body = BrowserBodyView.proxyStarting;
    case BrowserProxyStatus.unavailable:
      body = BrowserBodyView.unavailable;
    case BrowserProxyStatus.ready:
      if (!hasTabs || activeTab == null) {
        body = BrowserBodyView.empty;
      } else if (activeTab.lastError != null) {
        body = BrowserBodyView.error;
      } else if (activeTab.isConnecting) {
        body = BrowserBodyView.connecting;
      } else {
        body = BrowserBodyView.page;
      }
  }

  final activeLoading = activeTab?.isLoading ?? false;
  // Only show the AppBar progress bar when the live page is actually visible
  // and neither the connecting overlay, empty state, error view, nor
  // address-bar suggestions are covering it.
  final showTopProgressBar =
      body == BrowserBodyView.page && !addressEditing && activeLoading;
  final showStopAction =
      (body == BrowserBodyView.page || body == BrowserBodyView.connecting) &&
      activeLoading;

  return BrowserSurfaceState(
    body: body,
    showTopProgressBar: showTopProgressBar,
    showStopAction: showStopAction,
  );
}
