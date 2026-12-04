import 'package:conduit/core/app_failure.dart';

/// The relay a pairing link uses when it names none (the hosted service).
const String defaultPairingRelay = 'wss://relay.tunn.sh';

/// The relay's control WebSocket path (`relayproto.PathControl`).
const String controlPath = '/v1/control';

/// A pairing link the room TUI shows as a QR code and copies to the clipboard:
/// `https://<app-host>/pair#t=<secret>[&relay=<ws-url>]`.
///
/// The secret and the relay ride in the `#fragment`, so neither ever reaches
/// a server log; the app host only supplies the page [origin] the relay checks
/// and the sign-in signature binds.
class PairingLink {
  const PairingLink({
    required this.secret,
    required this.origin,
    required this.controlUri,
  });

  /// Parses a pasted or scanned pairing link, throwing [PairingLinkException]
  /// with a user-facing message when it is not one. Nothing is opened before
  /// the link parses.
  factory PairingLink.parse(String raw) {
    final text = raw.trim();
    if (text.isEmpty) {
      throw const PairingLinkException('Paste a pairing link first.');
    }
    final uri = Uri.tryParse(text);
    if (uri == null ||
        (uri.scheme != 'https' && uri.scheme != 'http') ||
        uri.host.isEmpty) {
      throw const PairingLinkException(
        'This is not a tunn.sh pairing link. It should look like '
        'https://app.tunn.sh/pair#t=…',
      );
    }
    final path = uri.path.endsWith('/')
        ? uri.path.substring(0, uri.path.length - 1)
        : uri.path;
    if (path != '/pair') {
      throw const PairingLinkException(
        'This is not a tunn.sh pairing link. It should look like '
        'https://app.tunn.sh/pair#t=…',
      );
    }
    final Map<String, String> fragment;
    try {
      fragment = Uri.splitQueryString(uri.fragment);
    } on FormatException {
      throw const PairingLinkException('The pairing link is malformed.');
    }
    final secret = fragment['t']?.trim() ?? '';
    if (secret.isEmpty) {
      throw const PairingLinkException(
        'The pairing link is missing its secret. Copy the whole link from '
        'ssh tunn.sh.',
      );
    }
    final relay = fragment['relay']?.trim() ?? '';
    return PairingLink(
      secret: secret,
      origin: _origin(uri),
      controlUri: _controlUri(relay.isEmpty ? defaultPairingRelay : relay),
    );
  }

  /// The pairing secret (`t=`), sent as the hello's `token`.
  final String secret;

  /// The page origin (`<scheme>://<host>[:<port>]`), sent as the WebSocket
  /// `Origin` header and signed into the sign-in message.
  final String origin;

  /// The relay's control socket: the link's relay (default
  /// [defaultPairingRelay]) plus [controlPath].
  final Uri controlUri;

  /// The relay's own host as its HTTP `Host` header reads it — the port only
  /// when it is not the scheme's default — which is what the relay signs
  /// against (`r.Host`).
  String get relayHost => hostHeader(controlUri);

  static String _origin(Uri uri) {
    final defaultPort = uri.scheme == 'https' ? 443 : 80;
    final host = _bracketed(uri.host);
    if (uri.hasPort && uri.port != defaultPort) {
      return '${uri.scheme}://$host:${uri.port}';
    }
    return '${uri.scheme}://$host';
  }

  static Uri _controlUri(String relay) {
    final uri = Uri.tryParse(relay);
    if (uri == null ||
        (uri.scheme != 'wss' && uri.scheme != 'ws') ||
        uri.host.isEmpty) {
      throw const PairingLinkException(
        'The pairing link names an invalid relay (expected a ws:// or wss:// '
        'address).',
      );
    }
    var base = relay;
    while (base.endsWith('/')) {
      base = base.substring(0, base.length - 1);
    }
    return Uri.parse('$base$controlPath');
  }

  @override
  bool operator ==(Object other) =>
      other is PairingLink &&
      other.secret == secret &&
      other.origin == origin &&
      other.controlUri == controlUri;

  @override
  int get hashCode => Object.hash(secret, origin, controlUri);
}

/// The HTTP `Host` header for [uri]: host (bracketed when IPv6) plus the port
/// when it is not the scheme's default.
String hostHeader(Uri uri) {
  final secure = uri.scheme == 'wss' || uri.scheme == 'https';
  final defaultPort = secure ? 443 : 80;
  final host = _bracketed(uri.host);
  if (uri.hasPort && uri.port != defaultPort) {
    return '$host:${uri.port}';
  }
  return host;
}

String _bracketed(String host) => host.contains(':') ? '[$host]' : host;

/// A pasted or scanned text that is not a usable pairing link.
class PairingLinkException extends AppFailure {
  const PairingLinkException(super.message);
}
