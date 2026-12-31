import 'package:tunn_app/core/app_failure.dart';

/// A pairing link the room TUI shows as a QR code and copies to the clipboard:
/// `https://app.tunn.sh/#t=<secret>[&relay=<ws-url>]`.
///
/// The secret and the relay ride in the `#fragment`, so neither ever reaches
/// a server log; the trimmed [raw] link is handed directly to `tunn_pair_start`
/// (`internal/tnet/pair.go` is the authoritative protocol parser).
class PairingLink {
  const PairingLink({required this.raw, required this.secret});

  /// Returns true when [rawUrl] matches the `https://app.tunn.sh/` pairing
  /// endpoint prefix (before validating `#t=` or `#relay=`), so malformed deep
  /// links still route into pairing and surface a user-facing error.
  static bool isPairingUrl(String rawUrl) {
    final uri = Uri.tryParse(rawUrl.trim());
    return uri != null && _isPairingUri(uri);
  }

  /// Parses a pasted or scanned pairing link, throwing [PairingLinkException]
  /// with a user-facing message when it is not one. Nothing is opened before
  /// the link parses.
  factory PairingLink.parse(String raw) {
    final text = raw.trim();
    if (text.isEmpty) {
      throw const PairingLinkException('Paste a pairing link first.');
    }
    final uri = Uri.tryParse(text);
    if (uri == null || !_isPairingUri(uri)) {
      throw const PairingLinkException(
        'This is not a tunn.sh pairing link. It should look like '
        'https://app.tunn.sh/#t=…',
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
    if (relay.isNotEmpty) {
      _validateRelay(relay);
    }
    return PairingLink(raw: text, secret: secret);
  }

  /// The trimmed original pairing link string handed to `tunn_pair_start`.
  final String raw;

  /// The pairing secret (`t=`).
  final String secret;

  static bool _isPairingUri(Uri uri) =>
      uri.scheme.toLowerCase() == 'https' &&
      uri.host.toLowerCase() == 'app.tunn.sh' &&
      (uri.path.isEmpty || uri.path == '/');

  static void _validateRelay(String relay) {
    final uri = Uri.tryParse(relay);
    if (uri == null ||
        (uri.scheme != 'wss' && uri.scheme != 'ws') ||
        uri.host.isEmpty) {
      throw const PairingLinkException(
        'The pairing link names an invalid relay (expected a ws:// or wss:// '
        'address).',
      );
    }
  }

  @override
  bool operator ==(Object other) =>
      other is PairingLink && other.raw == raw && other.secret == secret;

  @override
  int get hashCode => Object.hash(raw, secret);
}

/// A pasted or scanned text that is not a usable pairing link.
class PairingLinkException extends AppFailure {
  const PairingLinkException(super.message);
}
