import 'package:conduit_vt/conduit_vt.dart';

/// Characters that commonly trail a URL in terminal output — `done (see
/// http://localhost:3000).` or `-> "http://127.0.0.1:8080"` — and must not be
/// treated as part of the link.
const _trailingPunctuation = '.,;:!?)"\'>';

/// The URL body is restricted to characters that are legal in a URL, so the
/// match ends at the first character outside that set. In particular a non-ASCII
/// character — a full-width comma or bracket, a CJK character — terminates the
/// match, so a URL printed immediately beside such prose (`http://x/（绑定`) is
/// not swallowed together with the trailing text. The ASCII punctuation that
/// commonly trails a link (`).`, `,`) stays in the match and is trimmed below.
final _urlPattern = RegExp(r"https?://[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%\-]+");

/// Hosts that mean "this machine" to a program running on a node. A URL printed
/// by a dev server on a node uses one of these, so a Browser on another device
/// has to reach it through the node's room hostname instead.
const _loopbackHosts = {'localhost', '127.0.0.1', '0.0.0.0', '::1'};

/// Returns the `http://` / `https://` URL printed under [offset], or null when
/// the tapped cell is not part of one.
///
/// The terminal wraps long lines across rows, and a wrapped row carries no
/// newline. The rows of the logical line containing [offset] are therefore
/// re-joined before the URL is looked up at the tapped character. Out-of-range
/// offsets (an empty buffer, a tap past the last row) yield null rather than
/// throwing.
String? extractTerminalUrlAt(Terminal terminal, CellOffset offset) {
  // An OSC 8 hyperlink wins: its visible label (`#376`) usually carries no
  // URL at all, and when it does the program's own target is authoritative.
  final hyperlink = terminal.linkAt(offset);
  if (hyperlink != null) {
    return hyperlink;
  }
  final lines = terminal.buffer.lines;
  if (offset.y < 0 || offset.y >= lines.length) {
    return null;
  }
  final tappedLine = lines[offset.y];
  if (offset.x < 0 || offset.x >= tappedLine.length) {
    return null;
  }

  // The first row of the logical line: walk up while a row is a wrapped
  // continuation of the one above it (`isWrapped` marks the continuation).
  var first = offset.y;
  while (first > 0 && lines[first].isWrapped) {
    first--;
  }
  // The last row: walk down while the next row continues this one.
  var last = offset.y;
  while (last + 1 < lines.length && lines[last + 1].isWrapped) {
    last++;
  }

  final logical = StringBuffer();
  var tappedIndex = -1;
  for (var row = first; row <= last; row++) {
    if (row == offset.y) {
      tappedIndex = logical.length + offset.x;
    }
    logical.write(lines[row].getText());
  }
  final text = logical.toString();
  if (tappedIndex < 0 || tappedIndex >= text.length) {
    return null;
  }

  for (final match in _urlPattern.allMatches(text)) {
    final url = _trimTrailingPunctuation(match.group(0)!);
    if (url.isEmpty) {
      continue;
    }
    if (tappedIndex >= match.start && tappedIndex < match.start + url.length) {
      return url;
    }
  }
  return null;
}

/// True when [url] is an `http://` / `https://` URL whose host is loopback —
/// the one kind of tapped link the room can serve, by rewriting it to the
/// node's `<node>.tunn` name in the in-app Browser. Every other link leaves
/// the app for the system browser.
bool isLoopbackUrl(String url) {
  final uri = Uri.tryParse(url);
  return uri != null &&
      (uri.scheme == 'http' || uri.scheme == 'https') &&
      _loopbackHosts.contains(uri.host.toLowerCase());
}

/// Rewrites a loopback URL to the node's room hostname.
///
/// A dev server on node `box` prints `http://localhost:5173`, but `localhost`
/// on the user's phone is the phone. When [url]'s host is loopback and
/// [nodeName] is non-empty, the host becomes `$nodeName.tunn`, preserving the
/// scheme, port, path, query, and fragment:
/// `http://localhost:5173/app?a=1` -> `http://box.tunn:5173/app?a=1`. Every
/// other URL (a public site, an already-`*.tunn` address) is returned verbatim.
String rewriteLoopbackForNode(String url, String nodeName) {
  final name = nodeName.trim();
  if (name.isEmpty) {
    return url;
  }
  final uri = Uri.tryParse(url);
  if (uri == null ||
      (uri.scheme != 'http' && uri.scheme != 'https') ||
      !_loopbackHosts.contains(uri.host.toLowerCase())) {
    return url;
  }
  return uri.replace(host: '$name.tunn').toString();
}

String _trimTrailingPunctuation(String url) {
  var end = url.length;
  while (end > 0) {
    final char = url[end - 1];
    if (!_trailingPunctuation.contains(char)) {
      break;
    }
    // Keep a closing bracket/quote pair that belongs to the URL itself, e.g.
    // the `]` in `http://[::1]:5173`; strip one that merely follows the link,
    // e.g. the `)` in `see http://localhost:3000).`.
    if (char == ')') {
      if (_countChar(url, '(', end) >= _countChar(url, ')', end)) {
        break;
      }
    } else if (char == ']') {
      if (_countChar(url, '[', end) >= _countChar(url, ']', end)) {
        break;
      }
    }
    end--;
  }
  return url.substring(0, end);
}

int _countChar(String text, String char, int end) {
  var count = 0;
  for (var i = 0; i < end; i++) {
    if (text[i] == char) {
      count++;
    }
  }
  return count;
}
