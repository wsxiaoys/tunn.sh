import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:flutter/foundation.dart';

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

  final List<String> loads = <String>[];
  int backs = 0;
  int forwards = 0;
  int reloads = 0;
  int stops = 0;
  int clears = 0;

  @override
  Future<void> loadUrl(String url) async {
    loads.add(url);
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

  void dispose() {
    navigation.dispose();
    error.dispose();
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
