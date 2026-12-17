import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';

/// A [KvStore] that delegates to a [MemoryKvStore] and counts the writes per
/// key, so a test can assert the workspace does not rewrite unchanged state.
class CountingKvStore implements KvStore {
  final MemoryKvStore _inner = MemoryKvStore();
  final Map<String, int> _writes = <String, int>{};

  /// How many times [key] has been written.
  int writesFor(String key) => _writes[key] ?? 0;

  @override
  Future<String?> read(String key) => _inner.read(key);

  @override
  Future<void> write(String key, String value) {
    _writes[key] = (_writes[key] ?? 0) + 1;
    return _inner.write(key, value);
  }

  @override
  Future<void> delete(String key) => _inner.delete(key);
}

/// The loopback endpoint a fake proxy hand back in the browser tests.
const TunnSocksEndpoint testSocksEndpoint = TunnSocksEndpoint(
  addr: '127.0.0.1:54321',
  user: 'abcd',
  password: 'ef01',
);

/// A [BrowserWebViewDriver] with no platform view behind it: it records the
/// commands it receives and lets a test push navigation/error events in.
class FakeBrowserWebViewDriver implements BrowserWebViewDriver {
  @override
  final ValueNotifier<BrowserNavigationState?> navigation =
      ValueNotifier<BrowserNavigationState?>(null);

  @override
  final ValueNotifier<BrowserLoadError?> error =
      ValueNotifier<BrowserLoadError?>(null);

  @override
  final ValueNotifier<String?> favicon = ValueNotifier<String?>(null);

  /// Reports the page's favicon (or null to clear it), as the native view
  /// would after a page finishes loading.
  void emitFavicon(String? iconDataUrl) => favicon.value = iconDataUrl;

  final StreamController<String> _openNewTab =
      StreamController<String>.broadcast();

  @override
  Stream<String> get openNewTab => _openNewTab.stream;

  /// Emits a `target="_blank"` request, as the native view would.
  void emitOpenNewTab(String url) => _openNewTab.add(url);

  final StreamController<bool> _chromeCollapsed =
      StreamController<bool>.broadcast();

  @override
  Stream<bool> get chromeCollapsed => _chromeCollapsed.stream;

  /// Emits a scroll-to-collapse state change, as the native view would.
  void emitChromeCollapsed(bool collapsed) => _chromeCollapsed.add(collapsed);

  final List<String> loads = <String>[];
  int backs = 0;
  int forwards = 0;
  int reloads = 0;
  int stops = 0;
  int clears = 0;

  /// Each `findInPage` call, as `(query, forward)`.
  final List<(String, bool)> finds = <(String, bool)>[];

  /// The result the next `findInPage` returns. Tests set this to drive the find
  /// bar's counter; it defaults to "no matches".
  BrowserFindResult findResult = BrowserFindResult.none;

  /// Optional async handler for `findInPage` calls in tests (e.g. to reorder
  /// overlapping completions).
  Future<BrowserFindResult> Function(String query, {required bool forward})?
  onFindInPage;

  int findClears = 0;

  /// Each `setPageZoom` call, in order.
  final List<double> pageZooms = <double>[];

  int siteDataClears = 0;

  /// Each `updateProxy` call, as `(host, port, user, password)`.
  final List<(String, int, String, String)> proxyUpdates =
      <(String, int, String, String)>[];

  /// Each `evaluateJavaScript` script passed to the driver, in order.
  final List<String> evaluatedScripts = <String>[];

  /// Optional handler for `evaluateJavaScript` calls in tests.
  String? Function(String script)? onEvaluateJavaScript;

  /// Number of `takeSnapshot` calls received.
  int snapshotRequests = 0;

  /// Result returned by `takeSnapshot`.
  Uint8List? snapshotResult;

  /// When set, `updateProxy` waits on it before recording the update, so a test
  /// can close a tab while the workspace's re-point loop is suspended.
  Future<void>? proxyGate;

  @override
  Future<void> updateProxy({
    required String host,
    required int port,
    required String user,
    required String password,
  }) async {
    final gate = proxyGate;
    if (gate != null) {
      await gate;
    }
    proxyUpdates.add((host, port, user, password));
  }

  @override
  Future<void> loadUrl(String url) async {
    loads.add(url);
  }

  @override
  Future<BrowserFindResult> findInPage(String query, {bool forward = true}) async {
    finds.add((query, forward));
    final handler = onFindInPage;
    if (handler != null) {
      return handler(query, forward: forward);
    }
    return findResult;
  }

  @override
  Future<void> clearFindInPage() async {
    findClears += 1;
  }

  @override
  Future<void> setPageZoom(double zoom) async {
    pageZooms.add(zoom);
  }

  @override
  Future<void> clearSiteData() async {
    siteDataClears += 1;
  }

  @override
  Future<void> goBack() async {
    backs += 1;
  }

  @override
  Future<void> goForward() async {
    forwards += 1;
  }

  @override
  Future<void> reload() async {
    reloads += 1;
  }

  @override
  Future<void> stopLoading() async {
    stops += 1;
  }

  @override
  void clearError() {
    clears += 1;
    error.value = null;
  }

  @override
  Future<String?> evaluateJavaScript(String script) async {
    evaluatedScripts.add(script);
    return onEvaluateJavaScript?.call(script);
  }

  @override
  Future<Uint8List?> takeSnapshot() async {
    snapshotRequests += 1;
    return snapshotResult;
  }

  void dispose() {
    unawaited(_openNewTab.close());
    unawaited(_chromeCollapsed.close());
    navigation.dispose();
    error.dispose();
    favicon.dispose();
  }
}

/// Creates a fresh [FakeBrowserWebViewDriver] per tab and keeps every one, so a
/// test can drive each tab's web view after the workspace builds it.
class FakeBrowserDriverFactory {
  final List<FakeBrowserWebViewDriver> drivers = <FakeBrowserWebViewDriver>[];

  /// Usable directly as the workspace's `createDriver` callback.
  FakeBrowserWebViewDriver call() {
    final driver = FakeBrowserWebViewDriver();
    drivers.add(driver);
    return driver;
  }

  FakeBrowserWebViewDriver get last => drivers.last;

  void disposeAll() {
    for (final driver in drivers) {
      driver.dispose();
    }
    drivers.clear();
  }
}

/// A navigation state with sensible defaults for the browser tests.
BrowserNavigationState navigationState({
  String url = 'http://laptop.tunn:8080',
  String title = 'home',
  bool canGoBack = false,
  bool canGoForward = false,
  bool isLoading = false,
  double progress = 1,
}) {
  return BrowserNavigationState(
    url: url,
    title: title,
    canGoBack: canGoBack,
    canGoForward: canGoForward,
    isLoading: isLoading,
    progress: progress,
  );
}
