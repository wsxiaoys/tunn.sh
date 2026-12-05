import 'package:conduit_vt/conduit_vt.dart';

/// Characters that commonly trail a URL in terminal output — `done (see
/// http://localhost:3000).` or `-> "http://127.0.0.1:8080"` — and must not be
/// treated as part of the link.
const _trailingPunctuation = '.,;:!?)"\'>';

/// Maximum number of non-`isWrapped` rows to scan upward or downward when
/// rejoining a URL that a multiplexer or TUI wrapped across rows with explicit
/// cursor positioning.
const _maxHardWrapRows = 20;

/// Maximum leading indent (in cells inside the active pane/box) accepted for a
/// hard-wrapped continuation line.
const _maxContinuationIndent = 8;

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

/// Box-drawing vertical borders used by tmux split panes and TUI frames.
const _verticalBorderCodePoints = {
  0x2502, // │
  0x2503, // ┃
  0x2506, // ┆
  0x2507, // ┇
  0x250A, // ┊
  0x250B, // ┋
  0x254E, // ╎
  0x254F, // ╏
  0x2551, // ║
  0x258F, // ▏
  0x2595, // ▕
};

/// Returns the `http://` / `https://` URL printed under [offset], or null when
/// the tapped cell is not part of one.
///
/// Long URLs on narrow screens wrap across multiple rows in two ways:
/// - Soft wraps, where the terminal marks continuation rows with `isWrapped`.
/// - Hard wraps, where a multiplexer (tmux/screen) or full-screen TUI draws
///   each row with explicit cursor positioning or `\r\n` (optionally inside a
///   padded or box-bordered column) so `isWrapped` is false.
///
/// Both are rejoined into a single logical string while mapping the tapped cell
/// column accurately across double-width characters (CJK, emoji) and surrogate
/// pairs. Out-of-range offsets yield null rather than throwing.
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
  if (_isVerticalBorder(tappedLine.getCodePoint(offset.x))) {
    return null;
  }

  final bounds = _detectHorizontalBounds(
    tappedLine,
    offset.x,
    terminal.viewWidth,
  );

  // Walk upward and downward from the tapped row, following soft wraps
  // (`isWrapped`) unconditionally and hard wraps when adjacent rows look like
  // a split URL within the same pane/box.
  var first = offset.y;
  final hardJoinUp = <bool>[];
  var hardStepsUp = 0;
  while (first > 0) {
    final upper = lines[first - 1];
    final lower = lines[first];
    if (!bounds.matchesRow(upper)) {
      break;
    }
    if (!bounds.hasBorders && lower.isWrapped) {
      hardJoinUp.add(false);
      first--;
      continue;
    }
    if (hardStepsUp < _maxHardWrapRows &&
        _isHardWrappedContinuation(upper, lower, bounds)) {
      hardJoinUp.add(true);
      hardStepsUp++;
      first--;
      continue;
    }
    break;
  }

  var last = offset.y;
  final hardJoinDown = <bool>[];
  var hardStepsDown = 0;
  while (last + 1 < lines.length) {
    final upper = lines[last];
    final lower = lines[last + 1];
    if (!bounds.matchesRow(lower)) {
      break;
    }
    if (!bounds.hasBorders && lower.isWrapped) {
      hardJoinDown.add(false);
      last++;
      continue;
    }
    if (hardStepsDown < _maxHardWrapRows &&
        _isHardWrappedContinuation(upper, lower, bounds)) {
      hardJoinDown.add(true);
      hardStepsDown++;
      last++;
      continue;
    }
    break;
  }

  // `hardJoined[i]` describes the boundary between row `first + i` and
  // `first + i + 1`: true when joined by the hard-wrap heuristic (trimming
  // indent/padding at the seam), false when joined by terminal `isWrapped`.
  final hardJoined = <bool>[...hardJoinUp.reversed, ...hardJoinDown];

  final logical = StringBuffer();
  var tappedIndex = -1;
  for (var row = first; row <= last; row++) {
    final line = lines[row];
    final boundaryIndex = row - first;
    final joinedFromAbove = boundaryIndex > 0 && hardJoined[boundaryIndex - 1];
    final joinedToBelow = row < last && hardJoined[boundaryIndex];

    final rowLimit = bounds.rightFor(line);
    final rowFrom = joinedFromAbove
        ? _firstNonSpaceCol(line, bounds.contentLeft, rowLimit)
        : bounds.contentLeft;
    if (rowFrom < 0 || rowFrom >= rowLimit) {
      continue;
    }
    final rowLast = joinedToBelow
        ? _lastNonSpaceCol(line, rowFrom, rowLimit)
        : _lastNonBlankCol(line, rowFrom, rowLimit);
    if (rowLast < rowFrom) {
      continue;
    }

    final targetX = row == offset.y ? offset.x : null;
    final mapped = _appendRowCells(
      logical,
      line,
      from: rowFrom,
      lastInclusive: rowLast,
      limit: rowLimit,
      targetCellX: targetX,
    );
    if (mapped != null) {
      tappedIndex = mapped;
    }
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

/// Horizontal slice of a row that belongs to the tapped pane or TUI box.
class _HorizontalBounds {
  const _HorizontalBounds({
    required this.contentLeft,
    required this.contentRight,
    this.leftBorderCol,
    this.rightBorderCol,
  });

  final int contentLeft;
  final int contentRight;
  final int? leftBorderCol;
  final int? rightBorderCol;

  bool get hasBorders => leftBorderCol != null || rightBorderCol != null;

  int rightFor(BufferLine line) =>
      line.length < contentRight ? line.length : contentRight;

  bool matchesRow(BufferLine line) {
    final left = leftBorderCol;
    if (left != null &&
        (left >= line.length || !_isVerticalBorder(line.getCodePoint(left)))) {
      return false;
    }
    final right = rightBorderCol;
    if (right != null &&
        (right >= line.length ||
            !_isVerticalBorder(line.getCodePoint(right)))) {
      return false;
    }
    return true;
  }
}

_HorizontalBounds _detectHorizontalBounds(
  BufferLine line,
  int tapX,
  int viewWidth,
) {
  final width = line.length < viewWidth ? line.length : viewWidth;
  int? leftBorder;
  for (var x = tapX - 1; x >= 0; x--) {
    if (_isVerticalBorder(line.getCodePoint(x))) {
      leftBorder = x;
      break;
    }
  }
  int? rightBorder;
  for (var x = tapX + 1; x < width; x++) {
    if (_isVerticalBorder(line.getCodePoint(x))) {
      rightBorder = x;
      break;
    }
  }
  return _HorizontalBounds(
    contentLeft: leftBorder == null ? 0 : leftBorder + 1,
    contentRight: rightBorder ?? width,
    leftBorderCol: leftBorder,
    rightBorderCol: rightBorder,
  );
}

bool _isVerticalBorder(int codePoint) =>
    _verticalBorderCodePoints.contains(codePoint);

/// True when [lower] looks like a hard-wrapped continuation of a URL token
/// ending at the right margin of [upper] inside [bounds].
bool _isHardWrappedContinuation(
  BufferLine upper,
  BufferLine lower,
  _HorizontalBounds bounds,
) {
  final upperRight = bounds.rightFor(upper);
  final lowerRight = bounds.rightFor(lower);
  if (bounds.contentLeft >= upperRight || bounds.contentLeft >= lowerRight) {
    return false;
  }

  final upperEnd = _lastNonSpaceCol(upper, bounds.contentLeft, upperRight);
  if (upperEnd < bounds.contentLeft) {
    return false;
  }
  final lowerStart = _firstNonSpaceCol(lower, bounds.contentLeft, lowerRight);
  if (lowerStart < bounds.contentLeft) {
    return false;
  }

  final upperEndChar = upper.getCodePoint(upperEnd);
  final lowerStartChar = lower.getCodePoint(lowerStart);
  if (!_isUrlCodePoint(upperEndChar) || !_isUrlCodePoint(lowerStartChar)) {
    return false;
  }

  // Never glue two separate URLs stacked on consecutive lines, unless the
  // upper row broke right after `=` (e.g. `redirect_uri=` + `https://...`).
  if (_startsWithHttpScheme(lower, lowerStart, lowerRight) &&
      upperEndChar != 0x3D /* '=' */) {
    return false;
  }

  final leftMargin = lowerStart - bounds.contentLeft;
  if (leftMargin > _maxContinuationIndent) {
    return false;
  }
  final upperStart = _firstNonSpaceCol(upper, bounds.contentLeft, upperRight);
  final upperLeftMargin = upperStart >= bounds.contentLeft
      ? upperStart - bounds.contentLeft
      : 0;
  if (leftMargin != 0 && leftMargin != upperLeftMargin && leftMargin > 4) {
    return false;
  }

  // The upper row must actually reach the right margin of the pane/box
  // (allowing symmetric padding or a 1-cell margin TUIs leave to avoid VT100
  // auto-wrap).
  final rightGap = (upperRight - 1) - upperEnd;
  return rightGap <= leftMargin + 1;
}

/// Appends cells `[from, lastInclusive]` of [line] to [buffer] using the same
/// wide-character rules as [BufferLine.getText], returning the exact UTF-16
/// offset in [buffer] corresponding to [targetCellX] when it falls in range.
int? _appendRowCells(
  StringBuffer buffer,
  BufferLine line, {
  required int from,
  required int lastInclusive,
  required int limit,
  required int? targetCellX,
}) {
  int? mapped;
  for (var i = from; i <= lastInclusive; i++) {
    final codePoint = line.getCodePoint(i);
    final width = line.getWidth(i);
    if (codePoint != 0 && i + width <= limit) {
      if (targetCellX != null &&
          (targetCellX == i || (width == 2 && targetCellX == i + 1))) {
        mapped = buffer.length;
      }
      buffer.writeCharCode(codePoint);
    } else if (i > from && line.getWidth(i - 1) == 2) {
      // Second cell of a double-width character; already emitted with cell i-1.
    } else {
      if (targetCellX != null && targetCellX == i) {
        mapped = buffer.length;
      }
      buffer.writeCharCode(0x20);
    }
  }
  return mapped;
}

int _firstNonSpaceCol(BufferLine line, int from, int to) {
  for (var i = from; i < to; i++) {
    final cp = line.getCodePoint(i);
    if (cp != 0 && cp != 0x20) {
      return i;
    }
  }
  return -1;
}

int _lastNonSpaceCol(BufferLine line, int from, int to) {
  for (var i = to - 1; i >= from; i--) {
    final cp = line.getCodePoint(i);
    if (cp != 0 && cp != 0x20) {
      return i;
    }
  }
  return -1;
}

int _lastNonBlankCol(BufferLine line, int from, int to) {
  for (var i = to - 1; i >= from; i--) {
    if (line.getCodePoint(i) != 0) {
      return i;
    }
  }
  return -1;
}

bool _startsWithHttpScheme(BufferLine line, int from, int to) {
  const http = 'http://';
  const https = 'https://';
  return _matchesAsciiPrefix(line, from, to, https) ||
      _matchesAsciiPrefix(line, from, to, http);
}

bool _matchesAsciiPrefix(BufferLine line, int from, int to, String prefix) {
  if (from + prefix.length > to) {
    return false;
  }
  for (var i = 0; i < prefix.length; i++) {
    if (line.getCodePoint(from + i) != prefix.codeUnitAt(i)) {
      return false;
    }
  }
  return true;
}

/// True for any character accepted by [_urlPattern]'s body.
bool _isUrlCodePoint(int cp) {
  if ((cp >= 0x30 && cp <= 0x39) || // 0-9
      (cp >= 0x41 && cp <= 0x5A) || // A-Z
      (cp >= 0x61 && cp <= 0x7A)) {
    // a-z
    return true;
  }
  switch (cp) {
    case 0x21: // !
    case 0x23: // #
    case 0x24: // $
    case 0x25: // %
    case 0x26: // &
    case 0x27: // '
    case 0x28: // (
    case 0x29: // )
    case 0x2A: // *
    case 0x2B: // +
    case 0x2C: // ,
    case 0x2D: // -
    case 0x2E: // .
    case 0x2F: // /
    case 0x3A: // :
    case 0x3B: // ;
    case 0x3D: // =
    case 0x3F: // ?
    case 0x40: // @
    case 0x5B: // [
    case 0x5D: // ]
    case 0x5F: // _
    case 0x7E: // ~
      return true;
    default:
      return false;
  }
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
