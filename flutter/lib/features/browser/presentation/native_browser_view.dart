import 'dart:async';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// The view type the iOS and macOS `WKWebView` PlatformView factories register
/// (`AppDelegate.swift` / `MainFlutterWindow.swift`).
const String nativeBrowserViewType = 'sh.tunn/browser_webview';

/// The per-view method channel a platform view's Dart side talks to: the
/// `WKWebView` at [viewId] handles commands on it and pushes navigation events
/// back.
String nativeBrowserChannelName(int viewId) =>
    'sh.tunn/browser_webview_$viewId';

/// The navigation state a `WKWebView` reports, pushed up on `onNavigationState`.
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

  /// `WKWebView.estimatedProgress`, 0..1.
  final double progress;

  /// Reads a state out of an `onNavigationState` payload, or null when the
  /// payload is not one (so a malformed event is ignored, not a crash).
  static BrowserNavigationState? tryParse(Object? arguments) {
    if (arguments is! Map) {
      return null;
    }
    final url = arguments['url'];
    final title = arguments['title'];
    final canGoBack = arguments['canGoBack'];
    final canGoForward = arguments['canGoForward'];
    final isLoading = arguments['isLoading'];
    if (url is! String ||
        title is! String ||
        canGoBack is! bool ||
        canGoForward is! bool ||
        isLoading is! bool) {
      return null;
    }
    final progress = arguments['progress'];
    return BrowserNavigationState(
      url: url,
      title: title,
      canGoBack: canGoBack,
      canGoForward: canGoForward,
      isLoading: isLoading,
      progress: progress is num ? progress.toDouble() : 0,
    );
  }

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

/// A page-load failure a `WKWebView` reports, pushed up on `onLoadError`. A
/// cancelled navigation (`NSURLErrorCancelled`, -999) is never reported.
@immutable
class BrowserLoadError {
  const BrowserLoadError({
    required this.url,
    required this.code,
    required this.message,
  });

  final String url;

  /// The `NSError` code (e.g. `-1004` for "cannot connect to host").
  final int code;
  final String message;

  /// Reads an error out of an `onLoadError` payload, or null when the payload
  /// is not one.
  static BrowserLoadError? tryParse(Object? arguments) {
    if (arguments is! Map) {
      return null;
    }
    final url = arguments['url'];
    final code = arguments['code'];
    final message = arguments['message'];
    if (url is! String || code is! int || message is! String) {
      return null;
    }
    return BrowserLoadError(url: url, code: code, message: message);
  }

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

  /// Reads a result out of a `findInPage` reply, or null when the reply is not
  /// one (so a malformed native answer reads as "no matches", not a crash).
  static BrowserFindResult? tryParse(Object? value) {
    if (value is! Map) {
      return null;
    }
    final active = value['activeMatch'];
    final total = value['totalMatches'];
    if (active is! int || total is! int) {
      return null;
    }
    return BrowserFindResult(activeMatch: active, totalMatches: total);
  }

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

  /// Sets the page zoom factor the web view renders at (`WKWebView.pageZoom`),
  /// where `1.0` is the site's natural size. The page keeps its scroll
  /// position; the change is not a reload.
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
}

/// Drives one native `WKWebView` platform view and observes its navigation
/// state. The controller talks to the view over the per-view method channel
/// [nativeBrowserChannelName]; call [attach] with the view id the engine hands
/// to the platform view's `onPlatformViewCreated`.
class NativeBrowserController implements BrowserWebViewDriver {
  NativeBrowserController();

  MethodChannel? _channel;
  int? _viewId;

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
    final channel = MethodChannel(nativeBrowserChannelName(viewId));
    channel.setMethodCallHandler(_handleCall);
    _channel = channel;
  }

  /// Unbinds the controller from its view and clears the last navigation state.
  /// Safe to call when nothing is attached.
  void detach() {
    _channel?.setMethodCallHandler(null);
    _channel = null;
    _viewId = null;
    navigation.value = null;
    error.value = null;
    favicon.value = null;
  }

  /// Loads [url]. A no-op before [attach]. Clears any stale load error first, so
  /// a recovered navigation does not leave the banner over a working page.
  @override
  Future<void> loadUrl(String url) {
    error.value = null;
    // A new navigation starts from a clean slate: the previous page's icon
    // must not be pinned onto the next page.
    favicon.value = null;
    return _invoke('loadUrl', {'url': url});
  }

  /// Goes back one history entry. A no-op before [attach].
  @override
  Future<void> goBack() => _invoke('goBack');

  /// Goes forward one history entry. A no-op before [attach].
  @override
  Future<void> goForward() => _invoke('goForward');

  /// Reloads the current page. A no-op before [attach].
  @override
  Future<void> reload() => _invoke('reload');

  /// Stops the in-flight load. A no-op before [attach].
  @override
  Future<void> stopLoading() => _invoke('stopLoading');

  /// Clears the last load failure.
  @override
  void clearError() => error.value = null;

  /// Highlights every [query] match, scrolls the active one into view, and
  /// reports it. A no-op returning [BrowserFindResult.none] before [attach].
  @override
  Future<BrowserFindResult> findInPage(String query, {bool forward = true}) async {
    final channel = _channel;
    if (channel == null) {
      return BrowserFindResult.none;
    }
    final reply = await channel.invokeMethod<Object?>('findInPage', {
      'query': query,
      'forward': forward,
    });
    return BrowserFindResult.tryParse(reply) ?? BrowserFindResult.none;
  }

  /// Removes the find-in-page highlights. A no-op before [attach].
  @override
  Future<void> clearFindInPage() => _invoke('clearFindInPage');

  /// Sets the page zoom factor and leaves the page where it is. A no-op before
  /// [attach].
  @override
  Future<void> setPageZoom(double zoom) => _invoke('setPageZoom', {'zoom': zoom});

  /// Clears every site's cookies, cache, and local storage. A no-op before
  /// [attach].
  @override
  Future<void> clearSiteData() => _invoke('clearSiteData');

  /// Re-points the view's data store at a new loopback proxy endpoint (the port
  /// changed on a foreground resume). A no-op before [attach].
  @override
  Future<void> updateProxy({
    required String host,
    required int port,
    required String user,
    required String password,
  }) => _invoke('updateProxy', {
    'proxyHost': host,
    'proxyPort': port,
    'proxyUser': user,
    'proxyPass': password,
  });

  /// Releases the channel, the notifiers, and the new-tab event stream.
  void dispose() {
    detach();
    _openNewTab.close();
    _chromeCollapsed.close();
    navigation.dispose();
    error.dispose();
    favicon.dispose();
  }

  Future<void> _invoke(String method, [Map<String, Object?>? arguments]) async {
    final channel = _channel;
    if (channel == null) {
      return;
    }
    await channel.invokeMethod<void>(method, arguments);
  }

  Future<Object?> _handleCall(MethodCall call) async {
    switch (call.method) {
      case 'onNavigationState':
        final state = BrowserNavigationState.tryParse(call.arguments);
        if (state != null) {
          navigation.value = state;
          // A committed or finished navigation means the previous failure no
          // longer applies; drop the stale error so the banner does not stick
          // over a page that has since loaded.
          if (!state.isLoading && state.url.isNotEmpty) {
            error.value = null;
          }
        }
      case 'onLoadError':
        final failure = BrowserLoadError.tryParse(call.arguments);
        if (failure != null) {
          error.value = failure;
        }
      case 'onOpenNewTab':
        final url = _openNewTabUrl(call.arguments);
        if (url != null && url.isNotEmpty) {
          _openNewTab.add(url);
        }
      case 'onChromeCollapsed':
        final collapsed = chromeCollapsedFlag(call.arguments);
        if (collapsed != null) {
          _chromeCollapsed.add(collapsed);
        }
      case 'onFavicon':
        // A null (or malformed) payload means the page has no usable icon.
        favicon.value = faviconDataUrl(call.arguments);
    }
    return null;
  }

  /// Reads the `{"iconDataUrl": String}` payload of an `onFavicon` event, or
  /// null when it is not one or the URI is not a raster `data:image/` (SVG is
  /// dropped — Flutter cannot decode it).
  static String? faviconDataUrl(Object? arguments) {
    if (arguments is! Map) {
      return null;
    }
    final value = arguments['iconDataUrl'];
    if (value is! String ||
        !value.startsWith('data:image/') ||
        value.startsWith('data:image/svg')) {
      return null;
    }
    return value;
  }

  /// Reads the `{"collapsed": Bool}` payload of an `onChromeCollapsed` event, or
  /// null when the payload is not one (so a malformed event is ignored, not a
  /// crash).
  static bool? chromeCollapsedFlag(Object? arguments) {
    if (arguments is! Map) {
      return null;
    }
    final collapsed = arguments['collapsed'];
    return collapsed is bool ? collapsed : null;
  }

  static String? _openNewTabUrl(Object? arguments) {
    if (arguments is! Map) {
      return null;
    }
    final url = arguments['url'];
    return url is String ? url : null;
  }
}

/// Embeds the native `WKWebView` platform view, configured to route through the
/// room's SOCKS5 proxy ([proxyHost]:[proxyPort] with [proxyUser]/[proxyPass]).
///
/// It renders a `UiKitView` on iOS and an `AppKitView` on macOS; on any other
/// platform it renders a placeholder, so a widget test (or a desktop build
/// without the view registered) degrades instead of failing.
class NativeBrowserView extends StatelessWidget {
  const NativeBrowserView({
    super.key,
    required this.controller,
    required this.proxyHost,
    required this.proxyPort,
    required this.proxyUser,
    required this.proxyPass,
    this.initialUrl,
    this.isIOS,
    this.isMacOS,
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

  /// Test-only overrides of the host platform checks; null means "ask [Platform]".
  final bool? isIOS;
  final bool? isMacOS;

  @override
  Widget build(BuildContext context) {
    final ios = isIOS ?? Platform.isIOS;
    final macos = isMacOS ?? Platform.isMacOS;
    final params = <String, Object?>{
      'proxyHost': proxyHost,
      'proxyPort': proxyPort,
      'proxyUser': proxyUser,
      'proxyPass': proxyPass,
      if (initialUrl != null) 'initialUrl': initialUrl,
    };
    if (ios) {
      return UiKitView(
        viewType: nativeBrowserViewType,
        onPlatformViewCreated: controller.attach,
        creationParams: params,
        creationParamsCodec: const StandardMessageCodec(),
      );
    }
    if (macos) {
      return AppKitView(
        viewType: nativeBrowserViewType,
        onPlatformViewCreated: controller.attach,
        creationParams: params,
        creationParamsCodec: const StandardMessageCodec(),
      );
    }
    return const _UnsupportedBrowserPlaceholder();
  }
}

/// Rendered where no native `WKWebView` platform view is registered.
class _UnsupportedBrowserPlaceholder extends StatelessWidget {
  const _UnsupportedBrowserPlaceholder();

  @override
  Widget build(BuildContext context) {
    return const ColoredBox(
      color: Color(0xFF11111B),
      child: Center(
        child: Text(
          'Browsing is available on iOS and macOS.',
          textAlign: TextAlign.center,
        ),
      ),
    );
  }
}
