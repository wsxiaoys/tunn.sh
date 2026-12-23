import 'dart:async';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/platform/browser_bridge.g.dart';

/// The view type the native WebView PlatformView factory registers
/// (`AppDelegate.swift` on iOS, `MainActivity.kt` on Android).
const String nativeBrowserViewType = 'sh.tunn/browser_webview';

/// The navigation state a native WebView reports, pushed up on `onNavigationState`.
@immutable
class BrowserNavigationState {
  const BrowserNavigationState({
    required this.url,
    required this.title,
    required this.canGoBack,
    required this.canGoForward,
    required this.isLoading,
    required this.progress,
  });

  /// The current page URL, or `""` before the first load.
  final String url;

  /// The current page title, or `""` before it is known.
  final String title;

  final bool canGoBack;
  final bool canGoForward;
  final bool isLoading;

  /// Estimated page load progress, 0..1.
  final double progress;

  @override
  bool operator ==(Object other) =>
      other is BrowserNavigationState &&
      other.url == url &&
      other.title == title &&
      other.canGoBack == canGoBack &&
      other.canGoForward == canGoForward &&
      other.isLoading == isLoading &&
      other.progress == progress;

  @override
  int get hashCode =>
      Object.hash(url, title, canGoBack, canGoForward, isLoading, progress);

  @override
  String toString() => 'BrowserNavigationState($url, loading: $isLoading)';
}

/// A page-load failure a native WebView reports, pushed up on `onLoadError`. A
/// cancelled navigation (`NSURLErrorCancelled`, -999) is never reported.
@immutable
class BrowserLoadError {
  const BrowserLoadError({
    required this.url,
    required this.code,
    required this.message,
  });

  final String url;

  /// The platform error code (e.g. `-1004` on iOS for "cannot connect to host").
  final int code;
  final String message;

  @override
  bool operator ==(Object other) =>
      other is BrowserLoadError &&
      other.url == url &&
      other.code == code &&
      other.message == message;

  @override
  int get hashCode => Object.hash(url, code, message);

  @override
  String toString() => 'BrowserLoadError($url, $code: $message)';
}

/// The result of a find-in-page request: the 1-based index of the match the web
/// view scrolled to, and how many matches the query found in total. A query
/// with no matches reports `0/0`.
@immutable
class BrowserFindResult {
  const BrowserFindResult({
    required this.activeMatch,
    required this.totalMatches,
  });

  /// The 1-based index of the active match, or 0 when nothing matched.
  final int activeMatch;

  /// How many matches the query found, or 0 when nothing matched.
  final int totalMatches;

  /// The query matched nothing (or no query was run).
  static const BrowserFindResult none = BrowserFindResult(
    activeMatch: 0,
    totalMatches: 0,
  );

  /// The `active/total` counter the find bar shows, e.g. `2/5`.
  String get label => '$activeMatch/$totalMatches';

  @override
  bool operator ==(Object other) =>
      other is BrowserFindResult &&
      other.activeMatch == activeMatch &&
      other.totalMatches == totalMatches;

  @override
  int get hashCode => Object.hash(activeMatch, totalMatches);

  @override
  String toString() => 'BrowserFindResult($label)';
}

/// The web-view commands the Browser workspace issues and the navigation state
/// it observes. [NativeBrowserController] is the production implementation; a
/// widget or unit test substitutes a fake so the workspace can be exercised
/// with no platform view (or native engine) present.
abstract interface class BrowserWebViewDriver {
  /// The latest navigation state, or null before the first report.
  ValueListenable<BrowserNavigationState?> get navigation;

  /// The latest load failure, or null when the last navigation did not fail.
  ValueListenable<BrowserLoadError?> get error;

  /// Emits the URL of each `target="_blank"` (or `window.open`) navigation the
  /// web view asks to open in a new tab. Each event is one request; the
  /// workspace opens and activates a tab for it.
  Stream<String> get openNewTab;

  /// Emits `true` while the native web view has scrolled far enough down that
  /// the browser chrome should collapse out of the way, and `false` when the
  /// user scrolls back up or reaches the top. Only state transitions are
  /// emitted (deduped natively).
  Stream<bool> get chromeCollapsed;

  /// The current page's favicon as an inlined `data:image/` URI, or null when
  /// the page has no usable icon (or has not reported one yet). Reset to null
  /// when a new navigation starts, so a stale icon never outlives its page.
  /// Captured onto a bookmark when the page is pinned.
  ValueListenable<String?> get favicon;

  /// Loads [url].
  Future<void> loadUrl(String url);

  /// Goes back one history entry.
  Future<void> goBack();

  /// Goes forward one history entry.
  Future<void> goForward();

  /// Reloads the current page.
  Future<void> reload();

  /// Stops the in-flight load.
  Future<void> stopLoading();

  /// Clears the last load failure, so a Retry starts from a clean slate.
  void clearError();

  /// Highlights every occurrence of [query] in the page, scrolls the active
  /// match into view, and reports it — advancing to the next match when
  /// [forward] is true, or the previous one when false. A blank query clears
  /// the highlights and reports [BrowserFindResult.none].
  Future<BrowserFindResult> findInPage(String query, {bool forward = true});

  /// Removes the find-in-page highlights and selection.
  Future<void> clearFindInPage();

  /// Sets the page zoom factor the web view renders at, where `1.0` is the
  /// site's natural size. Clamped to `[0.5, 3.0]` so iOS and Android enforce
  /// identical bounds. The page keeps its scroll position; the change is not a
  /// reload.
  Future<void> setPageZoom(double zoom);

  /// Clears every site's cookies, cache, and local storage.
  Future<void> clearSiteData();

  /// Re-points the web view at a new proxy endpoint: the room's SOCKS5 engine
  /// re-bound its loopback listener on a foreground resume, so the port the view
  /// was configured with may have changed. A no-op before [attach].
  Future<void> updateProxy({
    required String host,
    required int port,
    required String user,
    required String password,
  });

  /// Evaluates [script] in the page's JavaScript context and returns the
  /// stringified result, or null when unattached, failed, or the script
  /// returned null/undefined.
  Future<String?> evaluateJavaScript(String script);

  /// Captures the visible web view viewport as PNG bytes, or null when
  /// unattached or capture failed.
  Future<Uint8List?> takeSnapshot();
}

/// Drives one native WebView platform view and observes its navigation state.
/// The controller talks to the view over per-view Pigeon channels suffixed by
/// `viewId`; call [attach] with the view id the engine hands to the platform
/// view's `onPlatformViewCreated`.
class NativeBrowserController implements BrowserWebViewDriver {
  NativeBrowserController({this._binaryMessenger}) {
    _flutterApiHandler = _NativeBrowserFlutterApiHandler(this);
  }

  final BinaryMessenger? _binaryMessenger;
  late final _NativeBrowserFlutterApiHandler _flutterApiHandler;
  TunnBrowserHostApi? _hostApi;
  int? _viewId;

  /// Minimum and maximum page zoom bounds enforced across iOS and Android.
  static const double minPageZoom = 0.5;
  static const double maxPageZoom = 3.0;

  /// The latest navigation state the native view reported, or null until the
  /// first report (or after [detach]).
  @override
  final ValueNotifier<BrowserNavigationState?> navigation =
      ValueNotifier<BrowserNavigationState?>(null);

  /// The latest load failure the native view reported, or null when the last
  /// navigation did not fail.
  @override
  final ValueNotifier<BrowserLoadError?> error =
      ValueNotifier<BrowserLoadError?>(null);

  final StreamController<String> _openNewTab =
      StreamController<String>.broadcast();

  /// The URL of each `target="_blank"` request the native view reports.
  @override
  Stream<String> get openNewTab => _openNewTab.stream;

  final StreamController<bool> _chromeCollapsed =
      StreamController<bool>.broadcast();

  /// Whether the native web view reports the browser chrome should collapse.
  @override
  Stream<bool> get chromeCollapsed => _chromeCollapsed.stream;

  /// The latest favicon the native view reported for the current page.
  @override
  final ValueNotifier<String?> favicon = ValueNotifier<String?>(null);

  /// The id of the attached platform view, or null when none is attached.
  int? get viewId => _viewId;

  /// Binds the controller to the platform view [viewId] and starts listening
  /// for its navigation events. Re-attaching (a rebuilt view) detaches the
  /// previous channel first.
  void attach(int viewId) {
    detach();
    _viewId = viewId;
    final suffix = '$viewId';
    _hostApi = TunnBrowserHostApi(
      binaryMessenger: _binaryMessenger,
      messageChannelSuffix: suffix,
    );
    TunnBrowserFlutterApi.setUp(
      _flutterApiHandler,
      binaryMessenger: _binaryMessenger,
      messageChannelSuffix: suffix,
    );
  }

  /// Unbinds the controller from its view and clears the last navigation state.
  /// Safe to call when nothing is attached.
  void detach() {
    final currentViewId = _viewId;
    if (currentViewId != null) {
      TunnBrowserFlutterApi.setUp(
        null,
        binaryMessenger: _binaryMessenger,
        messageChannelSuffix: '$currentViewId',
      );
    }
    _hostApi = null;
    _viewId = null;
    navigation.value = null;
    error.value = null;
    favicon.value = null;
  }

  /// Loads [url]. A no-op before [attach]. Clears any stale load error first, so
  /// a recovered navigation does not leave the banner over a working page.
  @override
  Future<void> loadUrl(String url) async {
    error.value = null;
    // A new navigation starts from a clean slate: the previous page's icon
    // must not be pinned onto the next page.
    favicon.value = null;
    final hostApi = _hostApi;
    if (hostApi == null) return;
    await hostApi.loadUrl(url);
  }

  /// Goes back one history entry. A no-op before [attach].
  @override
  Future<void> goBack() async {
    final hostApi = _hostApi;
    if (hostApi == null) return;
    await hostApi.goBack();
  }

  /// Goes forward one history entry. A no-op before [attach].
  @override
  Future<void> goForward() async {
    final hostApi = _hostApi;
    if (hostApi == null) return;
    await hostApi.goForward();
  }

  /// Reloads the current page. A no-op before [attach].
  @override
  Future<void> reload() async {
    final hostApi = _hostApi;
    if (hostApi == null) return;
    await hostApi.reload();
  }

  /// Stops the in-flight load. A no-op before [attach].
  @override
  Future<void> stopLoading() async {
    final hostApi = _hostApi;
    if (hostApi == null) return;
    await hostApi.stopLoading();
  }

  /// Clears the last load failure.
  @override
  void clearError() => error.value = null;

  /// Highlights every [query] match, scrolls the active one into view, and
  /// reports it. A no-op returning [BrowserFindResult.none] before [attach].
  @override
  Future<BrowserFindResult> findInPage(
    String query, {
    bool forward = true,
  }) async {
    final hostApi = _hostApi;
    if (hostApi == null) {
      return BrowserFindResult.none;
    }
    final result = await hostApi.findInPage(query, forward);
    return BrowserFindResult(
      activeMatch: result.activeMatch,
      totalMatches: result.totalMatches,
    );
  }

  /// Removes the find-in-page highlights. A no-op before [attach].
  @override
  Future<void> clearFindInPage() async {
    final hostApi = _hostApi;
    if (hostApi == null) return;
    await hostApi.clearFindInPage();
  }

  /// Sets the page zoom factor (clamped to `[0.5, 3.0]`) and leaves the page
  /// where it is. A no-op before [attach].
  @override
  Future<void> setPageZoom(double zoom) async {
    final hostApi = _hostApi;
    if (hostApi == null) return;
    final clamped = zoom.clamp(minPageZoom, maxPageZoom).toDouble();
    await hostApi.setPageZoom(clamped);
  }

  /// Clears every site's cookies, cache, and local storage. A no-op before
  /// [attach].
  @override
  Future<void> clearSiteData() async {
    final hostApi = _hostApi;
    if (hostApi == null) return;
    await hostApi.clearSiteData();
  }

  /// Re-points the view's data store at a new loopback proxy endpoint (the port
  /// changed on a foreground resume). A no-op before [attach].
  @override
  Future<void> updateProxy({
    required String host,
    required int port,
    required String user,
    required String password,
  }) async {
    final hostApi = _hostApi;
    if (hostApi == null) return;
    await hostApi.updateProxy(
      BridgeBrowserProxyConfig(
        host: host,
        port: port,
        user: user,
        password: password,
      ),
    );
  }

  /// Evaluates [script] in the attached web view, returning null safely when
  /// unattached or on a platform channel error.
  @override
  Future<String?> evaluateJavaScript(String script) async {
    final hostApi = _hostApi;
    if (hostApi == null) return null;
    try {
      return await hostApi.evaluateJavaScript(script);
    } on PlatformException {
      return null;
    }
  }

  /// Captures the attached web view as PNG bytes, returning null safely when
  /// unattached or on a platform channel error.
  @override
  Future<Uint8List?> takeSnapshot() async {
    final hostApi = _hostApi;
    if (hostApi == null) return null;
    try {
      return await hostApi.takeSnapshot();
    } on PlatformException {
      return null;
    }
  }

  /// Releases the channel, the notifiers, and the new-tab event stream.
  void dispose() {
    detach();
    unawaited(_openNewTab.close());
    unawaited(_chromeCollapsed.close());
    navigation.dispose();
    error.dispose();
    favicon.dispose();
  }

  void _handleNavigationState(BridgeBrowserNavigationState raw) {
    final state = BrowserNavigationState(
      url: raw.url,
      title: raw.title,
      canGoBack: raw.canGoBack,
      canGoForward: raw.canGoForward,
      isLoading: raw.isLoading,
      progress: raw.progress,
    );
    navigation.value = state;
    // A committed or finished navigation means the previous failure no longer
    // applies; drop the stale error so the banner does not stick over a page
    // that has since loaded.
    if (!state.isLoading && state.url.isNotEmpty) {
      error.value = null;
    }
  }

  void _handleLoadError(BridgeBrowserLoadError raw) {
    error.value = BrowserLoadError(
      url: raw.url,
      code: raw.code,
      message: raw.message,
    );
  }

  void _handleOpenNewTab(String url) {
    if (url.isNotEmpty && !_openNewTab.isClosed) {
      _openNewTab.add(url);
    }
  }

  void _handleChromeCollapsed(bool collapsed) {
    if (!_chromeCollapsed.isClosed) {
      _chromeCollapsed.add(collapsed);
    }
  }

  void _handleFavicon(String? iconDataUrl) {
    favicon.value = faviconDataUrl(iconDataUrl);
  }

  /// Validates an inlined `onFavicon` URI, returning null when it is absent or
  /// not a raster `data:image/` (SVG is dropped — Flutter cannot decode it).
  static String? faviconDataUrl(String? iconDataUrl) {
    if (iconDataUrl == null ||
        !iconDataUrl.startsWith('data:image/') ||
        iconDataUrl.startsWith('data:image/svg')) {
      return null;
    }
    return iconDataUrl;
  }
}

class _NativeBrowserFlutterApiHandler implements TunnBrowserFlutterApi {
  _NativeBrowserFlutterApiHandler(this._controller);

  final NativeBrowserController _controller;

  @override
  void onNavigationState(BridgeBrowserNavigationState state) =>
      _controller._handleNavigationState(state);

  @override
  void onLoadError(BridgeBrowserLoadError error) =>
      _controller._handleLoadError(error);

  @override
  void onOpenNewTab(String url) => _controller._handleOpenNewTab(url);

  @override
  void onChromeCollapsed(bool collapsed) =>
      _controller._handleChromeCollapsed(collapsed);

  @override
  void onFavicon(String? iconDataUrl) => _controller._handleFavicon(iconDataUrl);
}

/// Embeds the native WebView platform view, configured to route through the
/// room's SOCKS5 proxy ([proxyHost]:[proxyPort] with [proxyUser]/[proxyPass]).
///
/// It renders a `UiKitView` on iOS and an `AndroidView` on Android; on any
/// other platform it renders a placeholder, so a widget test (or a desktop
/// build without the view registered) degrades instead of failing.
class NativeBrowserView extends StatelessWidget {
  const NativeBrowserView({
    super.key,
    required this.controller,
    required this.proxyHost,
    required this.proxyPort,
    required this.proxyUser,
    required this.proxyPass,
    this.initialUrl,
    this.tabId,
    this.isIOS,
    this.isAndroid,
  });

  /// The controller bound to the created view; it receives navigation events.
  final NativeBrowserController controller;

  /// The proxy's loopback host (`127.0.0.1` from [TunnSocksEndpoint.host]).
  final String proxyHost;

  /// The proxy's loopback port.
  final int proxyPort;

  /// The proxy's per-run username.
  final String proxyUser;

  /// The proxy's per-run password.
  final String proxyPass;

  /// A URL to load as soon as the view exists (the native side loads it), or
  /// null to leave the view blank.
  final String? initialUrl;

  /// Stable tab identifier for a pooled Dev Preview view, forwarded to native
  /// `creationParams` under `'tabId'`. Omitted when null or empty so plain
  /// browser tabs continue using their per-mount platform view id.
  final String? tabId;

  /// Test-only overrides of the host platform checks; null means "ask [Platform]".
  final bool? isIOS;
  final bool? isAndroid;

  @override
  Widget build(BuildContext context) {
    final ios = isIOS ?? Platform.isIOS;
    final android = isAndroid ?? Platform.isAndroid;
    if (ios || android) {
      final stableTabId = tabId;
      final params = <String, Object?>{
        'proxyHost': proxyHost,
        'proxyPort': proxyPort,
        'proxyUser': proxyUser,
        'proxyPass': proxyPass,
        if (initialUrl != null) 'initialUrl': initialUrl,
        if (stableTabId != null && stableTabId.isNotEmpty) 'tabId': stableTabId,
      };
      if (ios) {
        return UiKitView(
          viewType: nativeBrowserViewType,
          onPlatformViewCreated: controller.attach,
          creationParams: params,
          creationParamsCodec: const StandardMessageCodec(),
        );
      }
      return AndroidView(
        viewType: nativeBrowserViewType,
        onPlatformViewCreated: controller.attach,
        creationParams: params,
        creationParamsCodec: const StandardMessageCodec(),
      );
    }
    return const _UnsupportedBrowserPlaceholder();
  }
}

/// Rendered where no native WebView platform view is registered.
class _UnsupportedBrowserPlaceholder extends StatelessWidget {
  const _UnsupportedBrowserPlaceholder();

  @override
  Widget build(BuildContext context) {
    return const ColoredBox(
      color: Color(0xFF11111B),
      child: Center(
        child: Text(
          'Browsing is available on iOS and Android.',
          textAlign: TextAlign.center,
        ),
      ),
    );
  }
}
