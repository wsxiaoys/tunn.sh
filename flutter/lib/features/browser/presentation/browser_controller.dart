import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter/foundation.dart';

/// Turns what the user typed in the browser's address bar into a URL the web
/// view can load.
///
/// Surrounding whitespace is dropped; an explicit `http://` or `https://` scheme
/// is kept exactly as typed; and anything else — a bare `laptop.tunn:8080`, or
/// `laptop.tunn:3000/app?q=1` — is prefixed with `http://`, so the user never
/// has to type the scheme for the common `http://<node>.tunn:<port>` case.
String normalizeBrowserUrl(String input) {
  final trimmed = input.trim();
  if (trimmed.isEmpty) {
    return '';
  }
  final lower = trimmed.toLowerCase();
  if (lower.startsWith('http://') || lower.startsWith('https://')) {
    return trimmed;
  }
  return 'http://$trimmed';
}

/// The startup state of the room's SOCKS5 proxy, as the browser UI shows it.
enum BrowserProxyStatus {
  /// Nothing has been requested yet.
  idle,

  /// The embedded engine is being started.
  starting,

  /// The proxy is up and an endpoint is available.
  ready,

  /// The engine could not be started (e.g. the native library is missing).
  unavailable,
}

/// `NSURLErrorCannotConnectToHost` — "nothing is listening on that host:port",
/// the common failure when a node's dev server is down.
const int browserCannotConnectToHostErrorCode = -1004;

/// Builds the "why did this fail" hint shown under a load error, or null when
/// the failure carries no useful, specific advice.
///
/// A failure against a `<node>.tunn` host whose node is offline (or unknown)
/// points at the Room screen; a plain connection refusal points at the service
/// on the port.
String? browserLoadErrorHint(BrowserLoadError error, Iterable<RoomNode> nodes) {
  final host = _hostOf(error.url);
  if (host == null) {
    return null;
  }
  const suffix = '.tunn';
  if (host.endsWith(suffix)) {
    final nodeName = host.substring(0, host.length - suffix.length);
    if (nodeName.isNotEmpty) {
      RoomNode? match;
      for (final node in nodes) {
        if (node.name == nodeName) {
          match = node;
          break;
        }
      }
      if (match == null || !match.online) {
        return '`$nodeName` looks offline — bring it online from the Room '
            'screen, then retry.';
      }
    }
  }
  if (error.code == browserCannotConnectToHostErrorCode) {
    return 'Nothing answered on $host. Check that your server is running on '
        'that port.';
  }
  return null;
}

String? _hostOf(String url) {
  final uri = Uri.tryParse(url);
  final host = uri?.host ?? '';
  return host.isEmpty ? null : host;
}

/// The state and behavior behind the standalone Browser page: the address bar's
/// current URL and navigation state, the recent-URL list, and the lifecycle of
/// the SOCKS5 proxy the embedded web view is routed through.
///
/// The web view and the proxy starter are both injectable, so the controller —
/// and the widget tests that drive it — run with no platform view and no native
/// engine present.
class BrowserController extends ChangeNotifier {
  BrowserController({
    required this.startProxy,
    BrowserWebViewDriver? webView,
    List<String> initialRecent = const [],
    this.onRecentChanged,
    int maxRecent = 10,
  })  : _webView = webView ?? NativeBrowserController(),
        _maxRecent = maxRecent,
        _recent = _capacity(initialRecent, maxRecent) {
    _webView.navigation.addListener(_onWebViewChanged);
    _webView.error.addListener(_onWebViewChanged);
  }

  /// Starts (or returns the already-running) room SOCKS5 proxy.
  final Future<TunnSocksEndpoint> Function() startProxy;

  final BrowserWebViewDriver _webView;

  /// Called with the recent list whenever it changes, so the owner can persist
  /// it across Browser openings.
  final void Function(List<String> recents)? onRecentChanged;

  final int _maxRecent;
  final List<String> _recent;

  BrowserProxyStatus _status = BrowserProxyStatus.idle;
  TunnSocksEndpoint? _endpoint;
  String? _proxyError;

  /// The last URL the user submitted (or a load error we retried). It backs the
  /// address bar before the web view reports its first navigation.
  String _address = '';

  /// The startup state of the proxy the web view routes through.
  BrowserProxyStatus get status => _status;

  /// The running proxy's loopback endpoint and credentials, or null until it is
  /// ready.
  TunnSocksEndpoint? get endpoint => _endpoint;

  /// The proxy's startup error, or null.
  String? get proxyError => _proxyError;

  /// The native web-view controller, when the driver is a real
  /// [NativeBrowserController] (i.e. not a test fake). Null means the page
  /// should render its "browsing is unavailable" placeholder instead of a
  /// platform view.
  NativeBrowserController? get nativeController {
    final driver = _webView;
    return driver is NativeBrowserController ? driver : null;
  }

  BrowserNavigationState? get _navigation => _webView.navigation.value;

  /// The current page URL: the web view's reported URL once it has one, else the
  /// last address the user submitted.
  String get url {
    final navigation = _navigation;
    if (navigation != null && navigation.url.isNotEmpty) {
      return navigation.url;
    }
    return _address;
  }

  /// The current page title, or `""` before it is known.
  String get title => _navigation?.title ?? '';

  bool get canGoBack => _navigation?.canGoBack ?? false;

  bool get canGoForward => _navigation?.canGoForward ?? false;

  bool get isLoading => _navigation?.isLoading ?? false;

  /// The load progress, 0..1.
  double get progress => _navigation?.progress ?? 0;

  /// The last load failure, or null when the last navigation did not fail.
  BrowserLoadError? get lastError => _webView.error.value;

  /// Whether the browser has a page to show (a submitted URL or a navigation
  /// the web view reported), as opposed to the empty home state.
  bool get hasPage =>
      _address.isNotEmpty || (_navigation?.url.isNotEmpty ?? false);

  /// The recent URLs, most recent first.
  List<String> get recentUrls => List<String>.unmodifiable(_recent);

  /// The message shown when the proxy could not start.
  String get unavailableMessage =>
      _proxyError ?? 'Browsing needs the embedded tunn.sh engine.';

  /// Starts the room's SOCKS5 proxy (once) and records its endpoint. Idempotent
  /// while starting or ready: a second call is a no-op. On failure the status
  /// becomes [BrowserProxyStatus.unavailable] with [unavailableMessage] set.
  Future<void> ensureProxy() async {
    if (_status == BrowserProxyStatus.starting ||
        _status == BrowserProxyStatus.ready) {
      return;
    }
    _status = BrowserProxyStatus.starting;
    _proxyError = null;
    notifyListeners();
    try {
      final endpoint = await startProxy();
      _endpoint = endpoint;
      _status = BrowserProxyStatus.ready;
    } catch (error) {
      _endpoint = null;
      _proxyError = error is AppFailure ? error.toString() : '$error';
      _status = BrowserProxyStatus.unavailable;
    }
    notifyListeners();
  }

  /// Normalizes [input] and navigates to it, remembering the URL in the recent
  /// list. A blank input is ignored. Returns the web view's load future.
  Future<void> load(String input) {
    final url = normalizeBrowserUrl(input);
    if (url.isEmpty) {
      return Future<void>.value();
    }
    _address = url;
    _remember(url);
    notifyListeners();
    return _webView.loadUrl(url);
  }

  Future<void> goBack() => _webView.goBack();

  Future<void> goForward() => _webView.goForward();

  Future<void> reload() => _webView.reload();

  Future<void> stop() => _webView.stopLoading();

  /// Clears the last load error and re-navigates to the failed URL (or the
  /// current one), so the Retry button recovers a transient failure.
  Future<void> retry() {
    final failure = lastError;
    _webView.clearError();
    final target = (failure != null && failure.url.isNotEmpty)
        ? failure.url
        : url;
    notifyListeners();
    if (target.isEmpty) {
      return Future<void>.value();
    }
    _address = target;
    return _webView.loadUrl(target);
  }

  /// Remembers [url] as the most recent, de-duplicating and capping the list.
  void _remember(String url) {
    _recent.remove(url);
    _recent.insert(0, url);
    if (_recent.length > _maxRecent) {
      _recent.removeRange(_maxRecent, _recent.length);
    }
    onRecentChanged?.call(List<String>.unmodifiable(_recent));
  }

  void _onWebViewChanged() => notifyListeners();

  static List<String> _capacity(List<String> urls, int max) {
    final result = <String>[];
    for (final url in urls) {
      if (!result.contains(url)) {
        result.add(url);
      }
      if (result.length == max) {
        break;
      }
    }
    return result;
  }

  @override
  void dispose() {
    _webView.navigation.removeListener(_onWebViewChanged);
    _webView.error.removeListener(_onWebViewChanged);
    nativeController?.dispose();
    super.dispose();
  }
}
