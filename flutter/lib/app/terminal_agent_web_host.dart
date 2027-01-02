import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page_deps.dart';

/// App-layer host that wires `TerminalPage`'s below-header Standalone Chat slot
/// to the room's SOCKS5 proxy ([BrowserWorkspaceController]) and a single
/// node-level pooled [NativeBrowserView] + [NativeBrowserController].
///
/// Lives under `lib/app/` so `features/terminal/` never depends on
/// `features/browser/`.
class TerminalAgentWebHost extends StatefulWidget {
  const TerminalAgentWebHost({
    required this.browserWorkspace,
    required this.request,
    this.palette,
    this.loadingOverlayDelay = defaultLoadingOverlayDelay,
    this.dismissOverlayTimeout = defaultDismissOverlayTimeout,
    this.createController,
    this.isIOS,
    this.isAndroid,
    super.key,
  });

  /// Default grace period before showing the centered `Connecting to <node>…`
  /// overlay while the SOCKS5 proxy starts, preventing transient flashes on
  /// fast/pre-warmed starts.
  static const Duration defaultLoadingOverlayDelay = Duration(
    milliseconds: 180,
  );

  /// Bounded timeout for [TerminalAgentWebHostState.dismissEmbeddedOverlay] so
  /// an unresponsive WebView never stalls Android Back navigation.
  static const Duration defaultDismissOverlayTimeout =
      TerminalAgentWebController.defaultDismissTimeout;

  /// Dispatches a cancelable `Escape` keydown event to `window` inside
  /// `tunn-sh-chat` and returns `"1"` iff an in-page overlay (`ModelPicker`,
  /// `SlashMenu`, `SubagentView`) consumed it via `preventDefault()`.
  static const String dismissEmbeddedOverlayScript = '''
(() => {
  try {
    const ev = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
    window.dispatchEvent(ev);
    return ev.defaultPrevented ? "1" : "0";
  } catch (_) {
    return "0";
  }
})()
''';

  static const Key containerKey = Key('terminal_agent_web_container');
  static const Key loadingCanvasKey = Key('terminal_agent_web_loading_canvas');
  static const Key loadingKey = Key('terminal_agent_web_loading');
  static const Key loadingTitleKey = Key('terminal_agent_web_loading_title');
  static const Key proxyErrorKey = Key('terminal_agent_web_proxy_error');
  static const Key proxyRetryKey = Key('terminal_agent_web_proxy_retry');
  static const Key loadErrorKey = Key('terminal_agent_web_load_error');
  static const Key loadErrorRetryKey = Key(
    'terminal_agent_web_load_error_retry',
  );

  /// Stable node-scoped pool identifier passed to [NativeBrowserView] so all
  /// chat-enabled tabs on a node share 1 persistent pooled native WebView and
  /// switch panes/themes in-place via `#` hash routing.
  static String scopedTabId(TerminalAgentWebViewRequest request) =>
      'terminal-chat:${request.nodeId}';

  final BrowserWorkspaceController browserWorkspace;
  final TerminalAgentWebViewRequest request;

  /// Active app palette used for the WebView container and loading/error
  /// surfaces (`palette.canvasFor(brightness)`) so there is no white/black
  /// flash before the first HTML frame paints. Falls back to
  /// `Theme.of(context).scaffoldBackgroundColor` when omitted.
  final AppPalette? palette;

  /// Brief grace delay before revealing [loadingKey] while
  /// [BrowserWorkspaceController.status] is `idle` or `starting`. During this
  /// window the host paints the solid themed canvas (`palette.canvasFor`) so
  /// fast or eagerly pre-warmed proxy starts never flash a loading card.
  final Duration loadingOverlayDelay;

  /// Bounded timeout for [TerminalAgentWebHostState.dismissEmbeddedOverlay].
  @visibleForTesting
  final Duration dismissOverlayTimeout;

  /// Optional controller factory used by tests to inject or observe the
  /// [NativeBrowserController].
  @visibleForTesting
  final NativeBrowserController Function()? createController;

  /// Test-only overrides of the host platform checks forwarded to
  /// [NativeBrowserView]; null means "ask [Platform]".
  @visibleForTesting
  final bool? isIOS;

  @visibleForTesting
  final bool? isAndroid;

  @override
  State<TerminalAgentWebHost> createState() => TerminalAgentWebHostState();
}

class TerminalAgentWebHostState extends State<TerminalAgentWebHost> {
  late NativeBrowserController _controller;
  StreamSubscription<String>? _openNewTabSub;
  VoidCallback? _detachRequestController;
  late String _tabId;
  late String _initialUrlForMount;
  String? _mountedInitialUrl;
  bool _viewMounted = false;
  bool _dismissedOnDeactivate = false;
  bool _syncedInitialNavigation = false;
  String? _appliedProxyHost;
  int? _appliedProxyPort;
  String? _registeredPoolTabId;
  Timer? _loadingOverlayTimer;
  bool _showLoadingOverlay = false;

  bool _isProxyPending(BrowserProxyStatus status) =>
      status == BrowserProxyStatus.idle ||
      status == BrowserProxyStatus.starting;

  void _cancelLoadingOverlayTimer() {
    _loadingOverlayTimer?.cancel();
    _loadingOverlayTimer = null;
  }

  void _syncLoadingOverlayTimer() {
    if (!_isProxyPending(widget.browserWorkspace.status)) {
      _cancelLoadingOverlayTimer();
      _showLoadingOverlay = false;
      return;
    }
    if (_showLoadingOverlay || _loadingOverlayTimer != null) {
      return;
    }
    if (widget.loadingOverlayDelay <= Duration.zero) {
      _showLoadingOverlay = true;
      return;
    }
    _loadingOverlayTimer = Timer(widget.loadingOverlayDelay, () {
      _loadingOverlayTimer = null;
      if (!mounted || !_isProxyPending(widget.browserWorkspace.status)) {
        return;
      }
      setState(() {
        _showLoadingOverlay = true;
      });
    });
  }

  NativeBrowserController _newController() {
    unawaited(_openNewTabSub?.cancel());
    final created = (widget.createController ?? NativeBrowserController.new)();
    created.error.addListener(_handleLoadErrorChanged);
    created.navigation.addListener(_handleNavigationChanged);
    _openNewTabSub = created.openNewTab.listen(
      (url) => _handleOpenNewTab(created, url),
    );
    return created;
  }

  void _disposeController(NativeBrowserController controller) {
    unawaited(_openNewTabSub?.cancel());
    _openNewTabSub = null;
    controller.error.removeListener(_handleLoadErrorChanged);
    controller.navigation.removeListener(_handleNavigationChanged);
    controller.dispose();
  }

  void _handleOpenNewTab(NativeBrowserController controller, String url) {
    if (!mounted || !identical(controller, _controller)) {
      return;
    }
    final trimmed = url.trim();
    if (trimmed.isEmpty) {
      return;
    }
    widget.request.onOpenLink?.call(trimmed);
  }

  void _scheduleEnsureProxy() {
    final workspace = widget.browserWorkspace;
    if (workspace.isDisposed ||
        (workspace.status == BrowserProxyStatus.ready &&
            workspace.endpoint != null)) {
      return;
    }
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted ||
          !identical(widget.browserWorkspace, workspace) ||
          workspace.isDisposed) {
        return;
      }
      unawaited(workspace.ensureProxy());
    });
  }

  void _attachRequestController(TerminalAgentWebController? controller) {
    _detachRequestController?.call();
    _detachRequestController = controller?.attach(
      dismissOverlay: dismissEmbeddedOverlay,
    );
  }

  /// Evaluates [TerminalAgentWebHost.dismissEmbeddedOverlayScript] in the
  /// embedded Chat WebView with a bounded timeout. Returns `true` iff an open
  /// in-chat overlay (`ModelPicker`, `SlashMenu`, `SubagentView`) consumed the
  /// `Escape` event via `preventDefault()`.
  Future<bool> dismissEmbeddedOverlay() async {
    if (!mounted || !_viewMounted || _controller.isDisposed) {
      return false;
    }
    try {
      final raw = await _controller
          .evaluateJavaScript(TerminalAgentWebHost.dismissEmbeddedOverlayScript)
          .timeout(widget.dismissOverlayTimeout);
      return raw?.trim() == '1';
    } catch (_) {
      return false;
    }
  }

  void _dismissEmbeddedOverlayFireAndForget() {
    if (!_viewMounted || _controller.isDisposed) {
      return;
    }
    unawaited(
      _controller
          .evaluateJavaScript(TerminalAgentWebHost.dismissEmbeddedOverlayScript)
          .catchError((Object _) => null),
    );
  }

  void _handleViewAttached(int viewId) {
    if (!mounted ||
        !_viewMounted ||
        _controller.isDisposed ||
        _controller.viewId != viewId) {
      return;
    }
    _dismissedOnDeactivate = false;
    // Also dismiss any stale in-chat popover (ModelPicker/SlashMenu/SubagentView)
    // right after platform view attach / re-attach so a warm pooled WebView
    // never reveals an overlay from a previous visit even if native
    // `platform_views.dispose` won the unmount race.
    _dismissEmbeddedOverlayFireAndForget();
  }

  @override
  void initState() {
    super.initState();
    _controller = _newController();
    _attachRequestController(widget.request.controller);
    _tabId = TerminalAgentWebHost.scopedTabId(widget.request);
    _initialUrlForMount = widget.request.url;
    widget.browserWorkspace.proxyState.addListener(_handleProxyStateChanged);
    _syncLoadingOverlayTimer();
    // Defer `ensureProxy()` to post-frame because it notifies
    // `BrowserWorkspaceController` synchronously (which sibling shell
    // `ListenableBuilder`s observe) and this host mounts inside build/layout.
    _scheduleEnsureProxy();
  }

  @override
  void didUpdateWidget(covariant TerminalAgentWebHost oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.request.controller != widget.request.controller) {
      _attachRequestController(widget.request.controller);
    }

    final workspaceChanged =
        oldWidget.browserWorkspace != widget.browserWorkspace;
    final nextTabId = TerminalAgentWebHost.scopedTabId(widget.request);
    final nodeChanged = nextTabId != _tabId;

    if (workspaceChanged) {
      if (!oldWidget.browserWorkspace.isDisposed) {
        oldWidget.browserWorkspace.proxyState.removeListener(
          _handleProxyStateChanged,
        );
        _releaseActivePoolView(oldWidget.browserWorkspace);
      }
      widget.browserWorkspace.proxyState.addListener(_handleProxyStateChanged);
      _scheduleEnsureProxy();
    }

    if (workspaceChanged ||
        oldWidget.loadingOverlayDelay != widget.loadingOverlayDelay) {
      _cancelLoadingOverlayTimer();
      _showLoadingOverlay = false;
      _syncLoadingOverlayTimer();
    }

    if (workspaceChanged || nodeChanged) {
      if (!workspaceChanged) {
        _releaseActivePoolView(widget.browserWorkspace);
      }
      _disposeController(_controller);
      _controller = _newController();
      _tabId = nextTabId;
      _initialUrlForMount = widget.request.url;
      _mountedInitialUrl = null;
      _viewMounted = false;
      _dismissedOnDeactivate = false;
      _syncedInitialNavigation = false;
      _appliedProxyHost = null;
      _appliedProxyPort = null;
      return;
    }

    if (oldWidget.request.isVisible &&
        !widget.request.isVisible &&
        _viewMounted) {
      _dismissEmbeddedOverlayFireAndForget();
    }

    if (widget.request.url != oldWidget.request.url) {
      _initialUrlForMount = widget.request.url;
      _controller.clearError();
      if (_viewMounted) {
        if (_controller.viewId != null) {
          _syncedInitialNavigation = true;
        }
        unawaited(
          _controller.loadUrl(widget.request.url).catchError((Object _) {}),
        );
      }
      return;
    }

    if (widget.request.reloadToken != oldWidget.request.reloadToken &&
        _viewMounted) {
      _controller.clearError();
      unawaited(_controller.reload().catchError((Object _) {}));
    }
  }

  void _markPoolVisible(String tabId) {
    if (_registeredPoolTabId == tabId) {
      return;
    }
    final pool = widget.browserWorkspace.rootTabState.browserViews;
    pool?.takeViewDead(tabId);
    pool?.markVisible(tabId);
    _registeredPoolTabId = tabId;
  }

  void _parkActivePoolView(BrowserWorkspaceController workspace) {
    final tabId = _registeredPoolTabId;
    if (tabId == null) {
      return;
    }
    _registeredPoolTabId = null;
    if (workspace.isDisposed) {
      return;
    }
    final pool = workspace.rootTabState.browserViews;
    if (pool != null) {
      unawaited(pool.markHidden(tabId));
    }
  }

  void _releaseActivePoolView(BrowserWorkspaceController workspace) {
    final tabId = _registeredPoolTabId;
    if (tabId == null) {
      return;
    }
    _registeredPoolTabId = null;
    if (workspace.isDisposed) {
      return;
    }
    final pool = workspace.rootTabState.browserViews;
    if (pool != null) {
      unawaited(pool.release(tabId));
    }
  }

  void _handleNavigationChanged() {
    if (!mounted || _syncedInitialNavigation) {
      return;
    }
    final nav = _controller.navigation.value;
    if (nav == null || nav.url.isEmpty || nav.url == 'about:blank') {
      return;
    }
    final targetUrl = widget.request.url;
    if (nav.url == targetUrl) {
      _syncedInitialNavigation = true;
      return;
    }
    // When the platform view was created with `initialUrl == targetUrl` and
    // reports a stale pre-switch URL on the same document base (same origin,
    // path, and query, differing only in its `#` fragment), native `.reused`
    // init is already switching to `targetUrl` in-document; skip firing a
    // redundant `loadUrl(targetUrl)` that could race with or reload the view.
    // Keep genuine stale-URL recovery intact when `widget.request.url` changed
    // after mount before attach (`_mountedInitialUrl != targetUrl`) or when the
    // reused view was on a different origin/path/query.
    if (_mountedInitialUrl == targetUrl &&
        _isSameDocumentFragmentChange(from: nav.url, to: targetUrl)) {
      return;
    }
    _syncedInitialNavigation = true;
    _controller.clearError();
    unawaited(_controller.loadUrl(targetUrl).catchError((Object _) {}));
  }

  static bool _isSameDocumentFragmentChange({
    required String from,
    required String to,
  }) {
    final current = Uri.tryParse(from);
    final target = Uri.tryParse(to);
    if (current == null || target == null) {
      return false;
    }
    final currentScheme = current.scheme.toLowerCase();
    final targetScheme = target.scheme.toLowerCase();
    if (currentScheme != targetScheme ||
        (currentScheme != 'http' && currentScheme != 'https')) {
      return false;
    }
    final currentHost = current.host.toLowerCase();
    final targetHost = target.host.toLowerCase();
    if (currentHost.isEmpty || currentHost != targetHost) {
      return false;
    }
    if (current.port != target.port || current.userInfo != target.userInfo) {
      return false;
    }
    final currentPath = current.path.isEmpty ? '/' : current.path;
    final targetPath = target.path.isEmpty ? '/' : target.path;
    if (currentPath != targetPath) {
      return false;
    }
    if (current.hasQuery != target.hasQuery || current.query != target.query) {
      return false;
    }
    if (!target.hasFragment || target.fragment.isEmpty) {
      return false;
    }
    return current.fragment != target.fragment;
  }

  void _handleProxyStateChanged() {
    if (!mounted) {
      return;
    }
    final status = widget.browserWorkspace.status;
    final endpoint = widget.browserWorkspace.endpoint;
    if (status == BrowserProxyStatus.ready && endpoint != null) {
      final bypassSocks = widget.browserWorkspace.isSystemVpnActive;
      final nextHost = bypassSocks ? '' : endpoint.host;
      final nextPort = bypassSocks ? 0 : endpoint.port;
      if (_viewMounted &&
          (_appliedProxyHost != nextHost || _appliedProxyPort != nextPort)) {
        _appliedProxyHost = nextHost;
        _appliedProxyPort = nextPort;
        final controller = _controller;
        unawaited(
          _applyProxyChangeAndReload(
            controller: controller,
            host: nextHost,
            port: nextPort,
          ),
        );
      }
    } else {
      if (_viewMounted) {
        _dismissEmbeddedOverlayFireAndForget();
        _parkActivePoolView(widget.browserWorkspace);
      }
      _mountedInitialUrl = null;
      _viewMounted = false;
      _dismissedOnDeactivate = false;
      _syncedInitialNavigation = false;
      _appliedProxyHost = null;
      _appliedProxyPort = null;
    }
    _syncLoadingOverlayTimer();
    setState(() {});
  }

  Future<void> _applyProxyChangeAndReload({
    required NativeBrowserController controller,
    required String host,
    required int port,
  }) async {
    try {
      await controller.updateProxy(host: host, port: port);
      if (!mounted ||
          !_viewMounted ||
          !identical(_controller, controller) ||
          _appliedProxyHost != host ||
          _appliedProxyPort != port) {
        return;
      }
      controller.clearError();
      await controller.reload();
    } catch (_) {
      // Non-fatal: proxy update or reload failure must not leak unhandled
      // async errors into the zone.
    }
  }

  void _handleLoadErrorChanged() {
    if (!mounted) {
      return;
    }
    setState(() {});
  }

  void _retryProxy() {
    if (widget.browserWorkspace.status == BrowserProxyStatus.ready &&
        widget.browserWorkspace.endpoint == null) {
      widget.browserWorkspace.stopSocksProxy();
    }
    unawaited(widget.browserWorkspace.ensureProxy());
  }

  void _retryLoad() {
    _controller.clearError();
    unawaited(
      _controller.loadUrl(widget.request.url).catchError((Object _) {}),
    );
  }

  @override
  void deactivate() {
    // Dismiss any open in-chat popover (ModelPicker/SlashMenu/SubagentView)
    // here rather than in `dispose()`: Flutter runs `deactivate()` top-down
    // before child `_NativeBrowserViewState.dispose()` detaches `_controller`
    // and before `AndroidView`/`UiKitView.dispose()` queues
    // `platform_views.dispose`.
    if (_viewMounted && !_dismissedOnDeactivate) {
      _dismissedOnDeactivate = true;
      _dismissEmbeddedOverlayFireAndForget();
    }
    super.deactivate();
  }

  @override
  void activate() {
    super.activate();
    _dismissedOnDeactivate = false;
  }

  @override
  void dispose() {
    _detachRequestController?.call();
    _detachRequestController = null;
    _cancelLoadingOverlayTimer();
    if (!widget.browserWorkspace.isDisposed) {
      widget.browserWorkspace.proxyState.removeListener(
        _handleProxyStateChanged,
      );
      // Park rather than release on routine unmount (e.g. route exit or
      // temporary plain-shell tab switch) so the node-level native WebView
      // stays warm in `TunnBrowserViewPool` under `BrowserViewPool` LRU.
      _parkActivePoolView(widget.browserWorkspace);
    }
    _disposeController(_controller);
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final workspace = widget.browserWorkspace;
    final status = workspace.status;
    final endpoint = workspace.endpoint;
    final nodeName = widget.request.nodeName.trim();
    final brightness = Theme.of(context).brightness;
    final backgroundColor =
        widget.palette?.canvasFor(brightness) ??
        Theme.of(context).scaffoldBackgroundColor;

    if (_isProxyPending(status)) {
      if (!_showLoadingOverlay) {
        return ColoredBox(
          key: TerminalAgentWebHost.loadingCanvasKey,
          color: backgroundColor,
          child: const SizedBox.expand(),
        );
      }
      return TunnSurfaceOverlay(
        key: TerminalAgentWebHost.loadingKey,
        backgroundColor: backgroundColor,
        loading: true,
        framedIndicator: true,
        title: nodeName.isEmpty ? 'Connecting…' : 'Connecting to $nodeName…',
        titleKey: TerminalAgentWebHost.loadingTitleKey,
      );
    }

    if (status == BrowserProxyStatus.unavailable || endpoint == null) {
      return TunnSurfaceOverlay(
        key: TerminalAgentWebHost.proxyErrorKey,
        backgroundColor: backgroundColor,
        framedIndicator: true,
        indicator: Icon(
          Icons.public_off_rounded,
          size: 24,
          color: Theme.of(context).colorScheme.error,
        ),
        title: 'Chat view unavailable',
        subtitle: workspace.proxyState.unavailableMessage,
        actions: [
          FilledButton.icon(
            key: TerminalAgentWebHost.proxyRetryKey,
            onPressed: _retryProxy,
            icon: const Icon(Icons.refresh_rounded, size: 18),
            label: const Text('Retry'),
          ),
        ],
      );
    }

    final bypassSocks = workspace.isSystemVpnActive;
    final proxyHost = bypassSocks ? '' : endpoint.host;
    final proxyPort = bypassSocks ? 0 : endpoint.port;
    if (!_viewMounted) {
      _mountedInitialUrl = _initialUrlForMount;
    }
    _viewMounted = true;
    _appliedProxyHost ??= proxyHost;
    _appliedProxyPort ??= proxyPort;
    _markPoolVisible(_tabId);

    final loadError = _controller.error.value;
    return ColoredBox(
      key: TerminalAgentWebHost.containerKey,
      color: backgroundColor,
      child: Stack(
        fit: StackFit.expand,
        children: [
          NativeBrowserView(
            key: ObjectKey(_controller),
            controller: _controller,
            proxyHost: proxyHost,
            proxyPort: proxyPort,
            initialUrl: _initialUrlForMount,
            tabId: _tabId,
            backgroundColor: backgroundColor,
            hideInputAccessoryView: true,
            allowsBackForwardNavigationGestures: false,
            pullToRefreshEnabled: false,
            onViewAttached: _handleViewAttached,
            isIOS: widget.isIOS,
            isAndroid: widget.isAndroid,
          ),
          if (loadError != null)
            Positioned.fill(
              child: TunnSurfaceOverlay(
                key: TerminalAgentWebHost.loadErrorKey,
                backgroundColor: backgroundColor,
                framedIndicator: true,
                indicator: Icon(
                  Icons.cloud_off_rounded,
                  size: 24,
                  color: Theme.of(context).colorScheme.onSurfaceVariant,
                ),
                title: browserLoadErrorTitle(
                  loadError,
                  workspace.nodes,
                  fallbackUrl: widget.request.url,
                ),
                subtitle:
                    browserLoadErrorHint(
                      loadError,
                      workspace.nodes,
                      fallbackUrl: widget.request.url,
                    ) ??
                    loadError.message,
                actions: [
                  FilledButton.icon(
                    key: TerminalAgentWebHost.loadErrorRetryKey,
                    onPressed: _retryLoad,
                    icon: const Icon(Icons.refresh_rounded, size: 18),
                    label: const Text('Retry'),
                  ),
                ],
              ),
            ),
        ],
      ),
    );
  }
}
