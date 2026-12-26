import 'package:pigeon/pigeon.dart';

@ConfigurePigeon(
  PigeonOptions(
    dartOut: 'lib/core/platform/browser_bridge.g.dart',
    swiftOut: 'ios/Runner/BrowserBridge.g.swift',
    swiftOptions: SwiftOptions(errorClassName: 'BrowserBridgeError'),
    kotlinOut: 'android/app/src/main/kotlin/sh/tunn/app/BrowserBridge.g.kt',
    kotlinOptions: KotlinOptions(
      package: 'sh.tunn.app',
      errorClassName: 'BrowserBridgeError',
    ),
    dartPackageName: 'tunn_app',
  ),
)
class BridgeBrowserNavigationState {
  const BridgeBrowserNavigationState({
    required this.url,
    required this.title,
    required this.canGoBack,
    required this.canGoForward,
    required this.isLoading,
    required this.progress,
  });

  final String url;
  final String title;
  final bool canGoBack;
  final bool canGoForward;
  final bool isLoading;
  final double progress;
}

class BridgeBrowserLoadError {
  const BridgeBrowserLoadError({
    required this.url,
    required this.code,
    required this.message,
  });

  final String url;
  final int code;
  final String message;
}

class BridgeBrowserFindResult {
  const BridgeBrowserFindResult({
    required this.activeMatch,
    required this.totalMatches,
  });

  final int activeMatch;
  final int totalMatches;
}

class BridgeBrowserProxyConfig {
  const BridgeBrowserProxyConfig({
    required this.host,
    required this.port,
    required this.user,
    required this.password,
  });

  final String host;
  final int port;
  final String user;
  final String password;
}

@HostApi()
abstract class TunnBrowserHostApi {
  void loadUrl(String url);

  void goBack();

  void goForward();

  void reload();

  void stopLoading();

  @async
  BridgeBrowserFindResult findInPage(String query, bool forward);

  @async
  void clearFindInPage();

  void setPageZoom(double zoom);

  @async
  void clearSiteData();

  @async
  void updateProxy(BridgeBrowserProxyConfig proxy);

  @async
  String? evaluateJavaScript(String script);

  @async
  Uint8List? takeSnapshot();
}

@FlutterApi()
abstract class TunnBrowserFlutterApi {
  void onNavigationState(BridgeBrowserNavigationState state);

  void onLoadError(BridgeBrowserLoadError error);

  void onOpenNewTab(String url);

  void onChromeCollapsed(bool collapsed);

  void onFavicon(String? iconDataUrl);
}

/// Pool-level channel for the native browser keep-alive view pool. Unlike
/// [TunnBrowserHostApi] / [TunnBrowserFlutterApi] — which are PER VIEW (their
/// channel is suffixed by the platform view id) — this channel is the DEFAULT
/// (unsuffixed) channel: it addresses parked views by their stable tab id,
/// across every platform view.
@HostApi()
abstract class TunnBrowserViewPoolHostApi {
  /// Destroys the parked native view for [tabId] NOW. Dart state — the tab, its
  /// float item, its thumbnail, its comments — is untouched.
  @async
  void releaseView(String tabId);

  /// Destroys every parked native view (tab close-all / session teardown).
  @async
  void releaseAllViews();
}

/// Native -> Dart: the parked view for [tabId] is dead (e.g. its renderer was
/// killed) and the next reopen must reload instead of presenting a blank page.
@FlutterApi()
abstract class TunnBrowserViewPoolFlutterApi {
  void onViewDead(String tabId);
}
