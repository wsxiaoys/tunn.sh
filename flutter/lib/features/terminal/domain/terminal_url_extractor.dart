import 'dart:math' as math;

import 'package:tunn_app/features/terminal/domain/terminal_buffer_bounds.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/domain/terminal_hard_wrap_matcher.dart';
import 'package:vt/vt.dart';

/// An `http://` or `https://` link target.
final class TerminalUrlTarget extends TerminalTapTarget {
  const TerminalUrlTarget(this.url);

  final String url;

  @override
  bool operator ==(Object other) =>
      other is TerminalUrlTarget && other.url == url;

  @override
  int get hashCode => url.hashCode;

  @override
  String toString() => 'TerminalUrlTarget($url)';
}

/// Maximum number of non-`isWrapped` rows to scan upward or downward when
/// rejoining a URL or path that a multiplexer or TUI wrapped across rows with
/// explicit cursor positioning.
const _maxHardWrapRows = 30;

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
/// File paths and OSC 8 `file://` links are intentionally excluded here; use
/// [extractTerminalTapTargetAt] to extract both URLs and file paths.
String? extractTerminalUrlAt(
  VtTerminal terminal,
  VtCellOffset offset, {
  VtFrame? frame,
}) {
  return switch (extractTerminalTapTargetAt(terminal, offset, frame: frame)) {
    TerminalUrlTarget(:final url) => url,
    _ => null,
  };
}

/// Returns the URL or file-path target printed under [offset], or null when
/// the tapped cell is not part of one.
///
/// Precedence:
/// 1. OSC 8 hyperlinks (`http://`, `https://`, `file://`).
/// 2. Plain-text `http://` / `https://` URLs (always winning over file paths).
/// 3. Plain-text POSIX file paths (`~/...`, `/...`, `./...`, `../...`, and
///    multi-segment relative paths such as `docs/dev/BACKLOG.md`).
///
/// Long targets on narrow screens wrap across multiple rows in two ways:
/// - Soft wraps, where the terminal marks continuation rows with `isWrapped`.
/// - Hard wraps, where a multiplexer (tmux/screen) or full-screen TUI draws
///   each row with explicit cursor positioning or `\r\n` (optionally inside a
///   padded or box-bordered column) so `isWrapped` is false.
///
/// Both are rejoined into a single logical string while mapping the tapped cell
/// column accurately across double-width characters (CJK, emoji) and surrogate
/// pairs. Out-of-range offsets yield null rather than throwing.
TerminalTapTarget? extractTerminalTapTargetAt(
  VtTerminal terminal,
  VtCellOffset offset, {
  VtFrame? frame,
}) {
  if (terminal.isDisposed || offset.x < 0 || offset.y < 0) {
    return null;
  }
  // An OSC 8 hyperlink wins: its visible label (`#376` or a short filename)
  // usually carries no full target at all, and when it does the program's own
  // target is authoritative.
  if (offset.x < terminal.cols && offset.y < terminal.rows) {
    final hyperlink = terminal.gridRef(offset.toGridPoint())?.hyperlinkUri;
    if (hyperlink != null && hyperlink.isNotEmpty) {
      final uri = Uri.tryParse(hyperlink);
      if (uri != null) {
        if (uri.scheme == 'http' || uri.scheme == 'https') {
          return TerminalUrlTarget(hyperlink);
        }
        if (uri.scheme == 'file' &&
            uri.hasAuthority &&
            _hasExplicitFilePath(hyperlink, uri)) {
          return parseOsc8FileUri(uri);
        }
      }
    }
  }

  late final VtFrame resolvedFrame;
  if (frame != null) {
    resolvedFrame = frame;
  } else {
    final viewport = VtViewport(terminal: terminal);
    try {
      resolvedFrame = viewport.update();
    } finally {
      viewport.dispose();
    }
  }

  final lines = resolvedFrame.viewportRows;
  if (offset.y < 0 || offset.y >= lines.length) {
    return null;
  }
  final tappedLine = lines[offset.y];
  final width = math.min(tappedLine.cells.length, resolvedFrame.cols);
  if (offset.x < 0 || offset.x >= width) {
    return null;
  }
  final tappedCp = tappedLine.codePointAt(offset.x);
  if (isVerticalBorder(tappedCp)) {
    return null;
  }
  if (width >= 4 && offset.x == width - 1 && isScrollbarGlyph(tappedCp)) {
    return null;
  }

  final bounds = detectTerminalHorizontalBounds(
    resolvedFrame,
    offset.y,
    offset.x,
    resolvedFrame.cols,
  );
  if (offset.x < bounds.contentLeft ||
      offset.x >= bounds.rightFor(tappedLine)) {
    return null;
  }

  // Walk upward and downward from the tapped row, following soft wraps
  // (`isWrapped`) unconditionally and hard wraps when adjacent rows look like
  // a split URL or path within the same pane/box.
  var first = offset.y;
  final hardJoinUp = <bool>[];
  var hardStepsUp = 0;
  int? inferredRightEdge;

  void walkUp() {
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
      if (hardStepsUp < _maxHardWrapRows) {
        final match = checkHardWrappedContinuation(
          resolvedFrame,
          upperRow: first - 1,
          lowerRow: first,
          bounds: bounds,
          inferredRightEdge: inferredRightEdge,
        );
        if (match.isContinuation) {
          inferredRightEdge ??= match.inferredRightEdge;
          hardJoinUp.add(true);
          hardStepsUp++;
          first--;
          continue;
        }
      }
      break;
    }
  }

  walkUp();
  final hadInferredBeforeDown = inferredRightEdge != null;

  var last = offset.y;
  final hardJoinDown = <bool>[];
  var hardStepsDown = 0;
  while (last + 1 < lines.length) {
    final lower = lines[last + 1];
    if (!bounds.matchesRow(lower)) {
      break;
    }
    if (!bounds.hasBorders && lower.isWrapped) {
      hardJoinDown.add(false);
      last++;
      continue;
    }
    if (hardStepsDown < _maxHardWrapRows) {
      final match = checkHardWrappedContinuation(
        resolvedFrame,
        upperRow: last,
        lowerRow: last + 1,
        bounds: bounds,
        inferredRightEdge: inferredRightEdge,
      );
      if (match.isContinuation) {
        inferredRightEdge ??= match.inferredRightEdge;
        hardJoinDown.add(true);
        hardStepsDown++;
        last++;
        continue;
      }
    }
    break;
  }

  // If walking downward inferred a fixed-width column edge that wasn't known
  // during the initial upward walk, retry extending upward so tapping a middle
  // row is symmetric with tapping the top or bottom row.
  if (!hadInferredBeforeDown && inferredRightEdge != null) {
    walkUp();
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
        ? firstNonSpaceCol(line, bounds.contentLeft, rowLimit)
        : bounds.contentLeft;
    if (rowFrom < 0 || rowFrom >= rowLimit) {
      continue;
    }
    final rowLast = joinedToBelow
        ? lastNonSpaceCol(line, rowFrom, rowLimit)
        : lastNonBlankCol(line, rowFrom, rowLimit);
    if (rowLast < rowFrom) {
      continue;
    }

    final targetX = row == offset.y ? offset.x : null;
    final mapped = appendRowCells(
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
    final url = trimTrailingTargetPunctuation(match.group(0)!);
    if (url.isEmpty || !_hasNonEmptyHost(url)) {
      continue;
    }
    if (tappedIndex >= match.start && tappedIndex < match.start + url.length) {
      return TerminalUrlTarget(url);
    }
  }

  return extractPlainTextFilePathAt(text, tappedIndex);
}

/// True when a `file://` [uri] carries an explicit path segment in [raw] rather
/// than an empty authority-only string (`file://`, `file://host`, `file://#a`).
bool _hasExplicitFilePath(String raw, Uri uri) {
  final afterScheme = raw.indexOf('://');
  if (afterScheme < 0) return false;
  final rest = raw.substring(afterScheme + 3);
  final slash = rest.indexOf('/');
  if (slash < 0) return false;
  final query = rest.indexOf('?');
  final frag = rest.indexOf('#');
  if (query >= 0 && query < slash) return false;
  if (frag >= 0 && frag < slash) return false;
  return uri.path.isNotEmpty;
}

/// True when [url] has a non-empty host after `://`, rejecting degenerate
/// matches like `https://`, `http:///`, `https://?a=1`, or `https://:8080`.
bool _hasNonEmptyHost(String url) {
  final schemeEnd = url.indexOf('://');
  if (schemeEnd < 0) {
    return false;
  }
  final hostStart = schemeEnd + 3;
  if (hostStart >= url.length) {
    return false;
  }
  var authorityEnd = url.length;
  for (var i = hostStart; i < url.length; i++) {
    final cu = url.codeUnitAt(i);
    if (cu == 0x2F /* '/' */ || cu == 0x3F /* '?' */ || cu == 0x23 /* '#' */) {
      authorityEnd = i;
      break;
    }
  }
  if (authorityEnd == hostStart) {
    return false;
  }
  var hostFrom = hostStart;
  final at = url.indexOf('@', hostStart);
  if (at >= 0 && at < authorityEnd) {
    hostFrom = at + 1;
  }
  if (hostFrom >= authorityEnd) {
    return false;
  }
  if (url.codeUnitAt(hostFrom) == 0x5B /* '[' */) {
    final close = url.indexOf(']', hostFrom + 1);
    return close > hostFrom + 1 && close < authorityEnd;
  }
  var hostTo = authorityEnd;
  final colon = url.indexOf(':', hostFrom);
  if (colon >= 0 && colon < authorityEnd) {
    hostTo = colon;
  }
  if (hostTo <= hostFrom) {
    return false;
  }
  for (var i = hostFrom; i < hostTo; i++) {
    final cu = url.codeUnitAt(i);
    if ((cu >= 0x30 && cu <= 0x39) ||
        (cu >= 0x41 && cu <= 0x5A) ||
        (cu >= 0x61 && cu <= 0x7A)) {
      return true;
    }
  }
  return false;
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
