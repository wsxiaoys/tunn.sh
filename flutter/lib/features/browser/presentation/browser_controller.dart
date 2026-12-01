import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:conduit/features/room/domain/room_info.dart';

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
  final host = browserHostOf(error.url);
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

/// The host of [url], or null when it carries none (blank or unparseable).
String? browserHostOf(String url) {
  final uri = Uri.tryParse(url.trim());
  final host = uri?.host ?? '';
  return host.isEmpty ? null : host;
}
