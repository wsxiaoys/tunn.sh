import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// Turns what the user typed in the browser's address bar into a URL the web
/// view can load.
///
/// Surrounding whitespace is dropped; an explicit `http://` or `https://` scheme
/// is kept exactly as typed; and anything else — a bare `laptop.tunn:8080`, or
/// `laptop.tunn:3000/app?q=1` — is prefixed with `http://`, so the user never
/// has to type the scheme for the common `http://<node>.tunn:<port>` case.
///
/// When [knownNodes] names the room's nodes, a bare node name is qualified with
/// the room's `.tunn` suffix: on a room whose nodes include `laptop`, typing
/// `laptop:8080`, `laptop`, or `laptop:3000/app` resolves to
/// `http://laptop.tunn:8080`, `http://laptop.tunn`, or
/// `http://laptop.tunn:3000/app`. A host that already contains a dot — a real
/// FQDN, or an already-qualified `laptop.tunn` — is left untouched, as is an
/// explicit scheme.
String normalizeBrowserUrl(
  String input, {
  Iterable<String> knownNodes = const [],
}) {
  final trimmed = input.trim();
  if (trimmed.isEmpty) {
    return '';
  }
  final lower = trimmed.toLowerCase();
  if (lower.startsWith('http://') || lower.startsWith('https://')) {
    return trimmed;
  }
  return 'http://${_qualifyRoomNode(trimmed, knownNodes)}';
}

/// The clean, host-first form an *unfocused* address bar shows for [url]:
/// the `http://` / `https://` scheme prefix (case-insensitive) is dropped, and
/// a lone trailing `/` after the authority goes with it, so a narrow phone
/// screen fits `grafana.tunn:3000/dashboards` instead of the clipped
/// `http://grafana.tunn:3000/dash…`.
///
/// The leading address-bar icon already says whether the target is a room
/// tunnel, a secure site, or the open web, so the scheme is redundant when the
/// user is only reading the address. A URL that carries a path, query, or
/// fragment keeps its punctuation untouched; a blank input yields `""`; and any
/// non-HTTP input (a bare `laptop:8080`, an `ftp://` URL) is returned unchanged.
String formatBrowserDisplayUrl(String url) {
  final trimmed = url.trim();
  if (trimmed.isEmpty) {
    return '';
  }
  final lower = trimmed.toLowerCase();
  final String rest;
  if (lower.startsWith('http://')) {
    rest = trimmed.substring('http://'.length);
  } else if (lower.startsWith('https://')) {
    rest = trimmed.substring('https://'.length);
  } else {
    return trimmed;
  }
  if (rest.endsWith('/')) {
    final withoutSlash = rest.substring(0, rest.length - 1);
    final hasTail = withoutSlash.contains('/') ||
        withoutSlash.contains('?') ||
        withoutSlash.contains('#');
    if (!hasTail) {
      return withoutSlash;
    }
  }
  return rest;
}

/// Rewrites a bare `laptop[:port][/path]` into `laptop.tunn[:port][/path]` when
/// `laptop` is one of [knownNodes]. Anything already carrying a dot, or whose
/// host is not a known node, is returned unchanged.
String _qualifyRoomNode(String input, Iterable<String> knownNodes) {
  // The authority ends at the first path, query, or fragment separator.
  var splitAt = input.length;
  for (final separator in const ['/', '?', '#']) {
    final index = input.indexOf(separator);
    if (index != -1 && index < splitAt) {
      splitAt = index;
    }
  }
  final authority = input.substring(0, splitAt);
  final tail = input.substring(splitAt);
  final colon = authority.indexOf(':');
  final host = colon == -1 ? authority : authority.substring(0, colon);
  if (host.isEmpty || host.contains('.')) {
    return input;
  }
  var known = false;
  for (final node in knownNodes) {
    if (node == host) {
      known = true;
      break;
    }
  }
  if (!known) {
    return input;
  }
  final port = colon == -1 ? '' : authority.substring(colon);
  return '$host.tunn$port$tail';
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

/// `NSURLErrorCannotConnectToHost` (iOS/macOS `WKWebView`) — "nothing is
/// listening on that host:port", the common failure when a node's dev server
/// is down.
const int browserCannotConnectToHostErrorCode = -1004;

/// `WebViewClient.ERROR_CONNECT` (Android `WebView`) — the Android counterpart
/// to [browserCannotConnectToHostErrorCode] when a host refuses a connection.
const int browserAndroidCannotConnectErrorCode = -6;

/// Whether [code] indicates the host refused or could not accept a connection
/// on either Apple (`NSURLErrorCannotConnectToHost`, `-1004`) or Android
/// (`WebViewClient.ERROR_CONNECT`, `-6`) web views.
bool isBrowserCannotConnectError(int code) =>
    code == browserCannotConnectToHostErrorCode ||
    code == browserAndroidCannotConnectErrorCode;

/// Extracts the `<node>` label from a `<node>.tunn` URL, or null otherwise.
String? _tunnNodeName(String url) {
  final host = browserHostOf(url);
  if (host == null) {
    return null;
  }
  const suffix = '.tunn';
  if (!host.endsWith(suffix)) {
    return null;
  }
  final nodeName = host.substring(0, host.length - suffix.length);
  return nodeName.isEmpty ? null : nodeName;
}

/// The room-node name a `<name>.tunn` host names, when the room reports that
/// node as offline (or does not know it at all), or null when the host names no
/// room node — or one the room reports as online or sleeping.
String? browserOfflineNodeName(String url, Iterable<RoomNode> nodes) {
  final nodeName = _tunnNodeName(url);
  if (nodeName == null) {
    return null;
  }
  for (final node in nodes) {
    if (node.name == nodeName) {
      return (node.online || node.sleeping) ? null : nodeName;
    }
  }
  return nodeName;
}

/// The room-node name a `<name>.tunn` host names when the room reports that
/// node as sleeping, or null otherwise.
String? browserSleepingNodeName(String url, Iterable<RoomNode> nodes) {
  final nodeName = _tunnNodeName(url);
  if (nodeName == null) {
    return null;
  }
  for (final node in nodes) {
    if (node.name == nodeName) {
      return node.sleeping ? nodeName : null;
    }
  }
  return null;
}

/// The URL a load failure is described against: the failing URL the web view
/// reported, or [fallbackUrl] when the failure arrived with none. A provisional
/// failure (`didFailProvisionalNavigation`) frequently carries an empty URL
/// because the `WKWebView`'s own `url` is still nil, and host extraction must
/// never be handed an empty string.
String _errorUrl(BrowserLoadError error, String? fallbackUrl) =>
    error.url.isNotEmpty ? error.url : (fallbackUrl ?? '');

/// Builds the "why did this fail" hint shown under a load error, or null when
/// the failure carries no useful, specific advice.
///
/// A failure against a `<node>.tunn` host whose node is sleeping or offline
/// (or unknown) points at waking/starting it; a plain connection refusal points
/// at the service on the port. [fallbackUrl] stands in for a failure whose
/// payload carried no URL, so the hint still names the host the user asked for.
String? browserLoadErrorHint(
  BrowserLoadError error,
  Iterable<RoomNode> nodes, {
  String? fallbackUrl,
}) {
  final url = _errorUrl(error, fallbackUrl);
  final sleepingNode = browserSleepingNodeName(url, nodes);
  if (sleepingNode != null) {
    return '`$sleepingNode` is sleeping — retry to wake it, or open it from '
        'the Room screen.';
  }
  final offlineNode = browserOfflineNodeName(url, nodes);
  if (offlineNode != null) {
    return '`$offlineNode` looks offline — bring it online from the Room '
        'screen, then retry.';
  }
  final host = browserHostOf(url);
  if (host == null) {
    return null;
  }
  if (isBrowserCannotConnectError(error.code)) {
    return 'Nothing answered on $host. Check that your server is running on '
        'that port.';
  }
  return null;
}

/// The concise headline for a full-page load-failure state: `<node> is
/// sleeping` when the failing host names a sleeping room node, `<node> is
/// offline` when the room reports it as offline (or unknown), `Can't reach
/// <host>` otherwise, and a generic line when the URL carries no host at all.
/// [fallbackUrl] stands in for a failure whose payload carried no URL.
String browserLoadErrorTitle(
  BrowserLoadError error,
  Iterable<RoomNode> nodes, {
  String? fallbackUrl,
}) {
  final url = _errorUrl(error, fallbackUrl);
  final sleepingNode = browserSleepingNodeName(url, nodes);
  if (sleepingNode != null) {
    return '$sleepingNode is sleeping';
  }
  final offlineNode = browserOfflineNodeName(url, nodes);
  if (offlineNode != null) {
    return '$offlineNode is offline';
  }
  final host = browserHostOf(url);
  if (host == null) {
    return "Can't load this page";
  }
  return "Can't reach $host";
}

/// The host of [url], or null when it carries none (blank or unparseable).
String? browserHostOf(String url) {
  final uri = Uri.tryParse(url.trim());
  final host = uri?.host ?? '';
  return host.isEmpty ? null : host;
}

/// Whether [url] targets a single-label room tunnel host (`<node>.tunn`,
/// case-insensitive, with a non-empty label containing no dots before `.tunn`).
bool isTunnHostUrl(String url) {
  final host = browserHostOf(url)?.toLowerCase();
  if (host == null) {
    return false;
  }
  const suffix = '.tunn';
  if (!host.endsWith(suffix)) {
    return false;
  }
  final label = host.substring(0, host.length - suffix.length);
  return label.isNotEmpty && !label.contains('.');
}

/// Whether [url] supports rewriting the HTTP `Host` header to `localhost`:
/// true only for `http://*.tunn` pages (not `https://`, since TLS cannot
/// rewrite `Host` without MITM).
bool isRewriteHostSupportedUrl(String url) {
  final uri = Uri.tryParse(url.trim());
  if (uri == null || uri.scheme.toLowerCase() != 'http') {
    return false;
  }
  return isTunnHostUrl(url);
}

/// Canonical `<host>:<port>` origin key (lowercased, defaulting port to `80`
/// for `http`) when [url] supports Host rewriting, or `null` otherwise.
String? rewriteHostOriginKey(String url) {
  if (!isRewriteHostSupportedUrl(url)) {
    return null;
  }
  final uri = Uri.tryParse(url.trim());
  if (uri == null) {
    return null;
  }
  final host = uri.host.toLowerCase();
  final port = uri.hasPort ? uri.port : 80;
  return '$host:$port';
}

/// Display target for the rewritten `Host` header (`localhost:<port>`, or
/// `localhost` when the port is `80`), or `null` when [url] is not supported.
String? rewriteHostLocalhostTarget(String url) {
  if (!isRewriteHostSupportedUrl(url)) {
    return null;
  }
  final uri = Uri.tryParse(url.trim());
  if (uri == null) {
    return null;
  }
  final port = uri.hasPort ? uri.port : 80;
  return port == 80 ? 'localhost' : 'localhost:$port';
}
