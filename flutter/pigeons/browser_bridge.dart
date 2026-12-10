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
