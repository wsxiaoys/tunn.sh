import 'dart:math' as math;

import 'package:conduit_vt/conduit_vt.dart';

/// A tappable target extracted from a terminal cell: either an `http://` /
/// `https://` URL or a file/directory path (from an OSC 8 `file://` hyperlink
/// or plain terminal text).
sealed class TerminalTapTarget {
  const TerminalTapTarget();
}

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

/// A remote file or directory path target extracted from an OSC 8 `file://`
/// hyperlink or plain terminal text.
final class TerminalFilePathTarget extends TerminalTapTarget {
  const TerminalFilePathTarget({
    required this.rawPath,
    required this.fromOsc8,
    this.line,
    this.column,
  });

  final String rawPath;
  final bool fromOsc8;
  final int? line;
  final int? column;

  @override
  bool operator ==(Object other) =>
      other is TerminalFilePathTarget &&
      other.rawPath == rawPath &&
      other.fromOsc8 == fromOsc8 &&
      other.line == line &&
      other.column == column;

  @override
  int get hashCode => Object.hash(rawPath, fromOsc8, line, column);

  @override
  String toString() =>
      'TerminalFilePathTarget(rawPath: $rawPath, fromOsc8: $fromOsc8, '
      'line: $line, column: $column)';
}

/// Characters that commonly trail a URL or file path in terminal output —
/// `done (see http://localhost:3000).` or `-> "docs/README.md"` — and must not
/// be treated as part of the target.
const _trailingPunctuation = '.,;:!?)]"\'>';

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

/// Matches candidate plain-text POSIX file paths with an optional trailing
/// `#L<line>(-L?<end>)` or `:<line>(:<col>)` anchor:
/// - Home-relative: `~/...`
/// - Absolute: `/...` (not starting with `//`)
/// - Explicit relative: `./...`, `../...`
/// - Bare multi-segment relative: `seg1/seg2...`
final _filePathPattern = RegExp(
  r'(?:'
  r'~/(?:[A-Za-z0-9._~+\-@%$()\[\]][A-Za-z0-9._~+\-@%$()\[\]/]*)'
  r'|/(?!/)[A-Za-z0-9._~+\-@%$()\[\]][A-Za-z0-9._~+\-@%$()\[\]/]*'
  r'|\.\.?/[A-Za-z0-9._~+\-@%$()\[\]][A-Za-z0-9._~+\-@%$()\[\]/]*'
  r'|[A-Za-z0-9._@\-+][A-Za-z0-9._~+\-@%$]*/[A-Za-z0-9._~+\-@%$()\[\]][A-Za-z0-9._~+\-@%$()\[\]/]*'
  r')(?:(?:#L\d+(?:-L?\d+)?)|(?::\d+(?::\d+)?))?',
);

final _osc8LineFragmentPattern = RegExp(r'^L(\d+)(?:(?:-L?\d+)|(?::(\d+)))?$');
final _trailingHashLinePattern = RegExp(r'#L(\d+)(?:-L?\d+)?$');
final _trailingLineColPattern = RegExp(r':(\d+)(?::(\d+))?$');
final _digitsOnlyPattern = RegExp(r'^[0-9]+$');

/// Matches a list bullet, numbered list item, shell prompt, or comment marker
/// followed by whitespace (e.g. `- `, `* `, `2. `, `$ `, `# `), which starts a
/// new item/command rather than continuing a wrapped URL.
final _listOrPromptPrefixPattern = RegExp(r'^(?:[-*+$#]|\d+[.)])\s');

/// Matches a `Key: ` label at the start of a continuation row (e.g.
/// `Status: 200 OK`, `Network: http://...`), which indicates a new field rather
/// than a wrapped URL.
final _labelPrefixPattern = RegExp(r'^[A-Za-z][A-Za-z0-9_-]*:\s');

/// Matches a Title-case English sentence at the start of a row (e.g.
/// `Then open your browser`, `Run make test`).
final _titleCaseSentencePattern = RegExp(r'^[A-Z][a-z]+\s+[A-Za-z]');

/// Matches a capitalized word ending in sentence/clause punctuation, space, or
/// end-of-line (e.g. `Done!`, `Done.`, `Run ...`), rejected after sentence
/// punctuation on the upper row while allowing lowercase/digit continuations
/// like `accounts.google.` + `com/o/oauth2`.
final _sentenceStartWordPattern = RegExp(
  r'^[A-Z][a-z]*(?:[.!?,;:](?:\s|$)|\s|$)',
);

/// Hosts that mean "this machine" to a program running on a node. A URL printed
/// by a dev server on a node uses one of these, so a Browser on another device
/// has to reach it through the node's room hostname instead.
const _loopbackHosts = {'localhost', '127.0.0.1', '0.0.0.0', '::1'};

/// Box-drawing vertical borders, left/right bar gutters, and vertical junctions
/// used by tmux split panes, TUI frames, and quote bars.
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
  0x258E, // ▎
  0x258D, // ▍
  0x258C, // ▌
  0x2590, // ▐
  0x251C, // ├
  0x2524, // ┤
  0x2523, // ┣
  0x252B, // ┫
  0x255F, // ╟
  0x2562, // ╢
  0x255E, // ╞
  0x2561, // ╡
  0x2560, // ╠
  0x2563, // ╣
};

/// Box corners and tee/cross connectors that confirm a vertical border column
/// on an adjacent row.
const _boxConnectorCodePoints = {
  0x250C, // ┌
  0x250D, // ┍
  0x250E, // ┎
  0x250F, // ┏
  0x2510, // ┐
  0x2511, // ┑
  0x2512, // ┒
  0x2513, // ┓
  0x2514, // └
  0x2515, // ┕
  0x2516, // ┖
  0x2517, // ┗
  0x2518, // ┘
  0x2519, // ┙
  0x251A, // ┚
  0x251B, // ┛
  0x252C, // ┬
  0x252F, // ┯
  0x2530, // ┰
  0x2533, // ┳
  0x2534, // ┴
  0x2537, // ┷
  0x2538, // ┸
  0x253B, // ┻
  0x253C, // ┼
  0x2542, // ╂
  0x254B, // ╋
  0x2552, // ╒
  0x2553, // ╓
  0x2554, // ╔
  0x2555, // ╕
  0x2556, // ╖
  0x2557, // ╗
  0x2558, // ╘
  0x2559, // ╙
  0x255A, // ╚
  0x255B, // ╛
  0x255C, // ╜
  0x255D, // ╝
  0x2564, // ╤
  0x2565, // ╥
  0x2566, // ╦
  0x2567, // ╧
  0x2568, // ╨
  0x2569, // ╩
  0x256A, // ╪
  0x256B, // ╫
  0x256C, // ╬
  0x256D, // ╭
  0x256E, // ╮
  0x256F, // ╯
  0x2570, // ╰
};

/// Glyphs drawn in the rightmost cell (`width - 1`) by TUI scrollbars.
const _scrollbarCodePoints = {
  0x2588, // █
  0x2593, // ▓
  0x2592, // ▒
  0x2591, // ░
  0x2590, // ▐
  0x2595, // ▕
  0x2502, // │
  0x2503, // ┃
  0x257D, // ╽
  0x257F, // ╿
  0x2575, // ╵
  0x2577, // ╷
  0x2579, // ╹
  0x257B, // ╻
};

/// Delimiters at the end of a wrapped row where word-wrapping renderers (Ink,
/// wrap-ansi, textwrap, Rich, Lipgloss) commonly break long URLs.
const _breakDelimiterCodePoints = {
  0x2D, // -
  0x2F, // /
  0x3F, // ?
  0x26, // &
  0x3D, // =
  0x2B, // +
  0x2E, // .
  0x5F, // _
  0x25, // %
};

/// URL continuation delimiters that a word-wrapping renderer may push onto the
/// start of the next line.
const _continuationDelimiterCodePoints = {
  0x2F, // /
  0x3F, // ?
  0x26, // &
  0x3D, // =
  0x2B, // +
  0x23, // #
  0x25, // %
};

/// Trailing URL operators that unambiguously expect a continuation on the next
/// line, exempting the seam from the prose-sentence guard (though `Key: `
/// labels and list/prompt prefixes are still rejected unconditionally).
const _unfinishedUrlOperatorCodePoints = {
  0x3D, // =
  0x3F, // ?
  0x26, // &
  0x2B, // +
  0x25, // %
  0x3A, // :
};

/// Sentence/clause punctuation that strengthens the prose guard when it ends
/// the upper row.
const _sentencePunctuationCodePoints = {
  0x2E, // .
  0x21, // !
  0x3B, // ;
  0x2C, // ,
};

/// Returns the `http://` / `https://` URL printed under [offset], or null when
/// the tapped cell is not part of one.
///
/// File paths and OSC 8 `file://` links are intentionally excluded here; use
/// [extractTerminalTapTargetAt] to extract both URLs and file paths.
String? extractTerminalUrlAt(Terminal terminal, CellOffset offset) {
  return switch (extractTerminalTapTargetAt(terminal, offset)) {
    TerminalUrlTarget(:final url) => url,
    TerminalFilePathTarget() || null => null,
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
  Terminal terminal,
  CellOffset offset,
) {
  // An OSC 8 hyperlink wins: its visible label (`#376` or a short filename)
  // usually carries no full target at all, and when it does the program's own
  // target is authoritative.
  final hyperlink = terminal.linkAt(offset);
  if (hyperlink != null) {
    final uri = Uri.tryParse(hyperlink);
    if (uri != null) {
      if (uri.scheme == 'http' || uri.scheme == 'https') {
        return TerminalUrlTarget(hyperlink);
      }
      if (uri.scheme == 'file') {
        return _parseOsc8FileUri(uri);
      }
    }
  }
  final buffer = terminal.buffer;
  final lines = buffer.lines;
  if (offset.y < 0 || offset.y >= lines.length) {
    return null;
  }
  final tappedLine = lines[offset.y];
  final width = math.min(tappedLine.length, terminal.viewWidth);
  if (offset.x < 0 || offset.x >= width) {
    return null;
  }
  final tappedCp = tappedLine.getCodePoint(offset.x);
  if (_isVerticalBorder(tappedCp)) {
    return null;
  }
  if (width >= 4 && offset.x == width - 1 && _isScrollbarGlyph(tappedCp)) {
    return null;
  }

  final bounds = _detectHorizontalBounds(
    buffer,
    offset.y,
    offset.x,
    terminal.viewWidth,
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
        final match = _checkHardWrappedContinuation(
          buffer,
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
      final match = _checkHardWrappedContinuation(
        buffer,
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
    if (url.isEmpty || !_hasNonEmptyHost(url)) {
      continue;
    }
    if (tappedIndex >= match.start && tappedIndex < match.start + url.length) {
      return TerminalUrlTarget(url);
    }
  }

  return _extractPlainTextFilePathAt(text, tappedIndex);
}

TerminalFilePathTarget? _parseOsc8FileUri(Uri uri) {
  final rawUriPath = uri.host == '~' ? '~${uri.path}' : uri.path;
  var decodedPath = _decodePercentEncodedPath(rawUriPath);
  if (decodedPath.isEmpty) {
    return null;
  }

  int? line;
  int? column;
  final fragment = uri.fragment;
  if (fragment.isNotEmpty) {
    final fragMatch = _osc8LineFragmentPattern.firstMatch(fragment);
    if (fragMatch != null) {
      line = int.tryParse(fragMatch.group(1)!);
      final colGroup = fragMatch.group(2);
      if (colGroup != null) {
        column = int.tryParse(colGroup);
      }
    }
  }

  final lineColMatch = _trailingLineColPattern.firstMatch(decodedPath);
  if (lineColMatch != null && lineColMatch.start > 0) {
    decodedPath = decodedPath.substring(0, lineColMatch.start);
    line ??= int.tryParse(lineColMatch.group(1)!);
    final colGroup = lineColMatch.group(2);
    if (colGroup != null) {
      column ??= int.tryParse(colGroup);
    }
  }

  if (decodedPath.isEmpty) {
    return null;
  }
  return TerminalFilePathTarget(
    rawPath: decodedPath,
    fromOsc8: true,
    line: line,
    column: column,
  );
}

String _decodePercentEncodedPath(String path) {
  if (!path.contains('%')) {
    return path;
  }
  return path
      .split('/')
      .map((segment) {
        if (!segment.contains('%')) {
          return segment;
        }
        try {
          return Uri.decodeComponent(segment);
        } on ArgumentError {
          return segment;
        }
      })
      .join('/');
}

TerminalFilePathTarget? _extractPlainTextFilePathAt(
  String text,
  int tappedIndex,
) {
  for (final match in _filePathPattern.allMatches(text)) {
    if (tappedIndex < match.start || tappedIndex >= match.end) {
      continue;
    }
    if (match.start > 0 &&
        !_isPathLeftBoundary(text.codeUnitAt(match.start - 1))) {
      continue;
    }
    if (_isInsideUriScheme(text, match.start)) {
      continue;
    }

    final trimmed = _trimTrailingPunctuation(match.group(0)!);
    if (trimmed.isEmpty) {
      continue;
    }
    if (tappedIndex >= match.start + trimmed.length) {
      continue;
    }

    var path = trimmed;
    int? line;
    int? column;

    final hashMatch = _trailingHashLinePattern.firstMatch(path);
    if (hashMatch != null) {
      line = int.tryParse(hashMatch.group(1)!);
      path = path.substring(0, hashMatch.start);
    } else {
      final lineColMatch = _trailingLineColPattern.firstMatch(path);
      if (lineColMatch != null) {
        line = int.tryParse(lineColMatch.group(1)!);
        final colGroup = lineColMatch.group(2);
        if (colGroup != null) {
          column = int.tryParse(colGroup);
        }
        path = path.substring(0, lineColMatch.start);
      }
    }

    path = _trimTrailingPunctuation(path);
    if (!_isValidPlainTextPath(path)) {
      continue;
    }

    return TerminalFilePathTarget(
      rawPath: path,
      fromOsc8: false,
      line: line,
      column: column,
    );
  }
  return null;
}

bool _isPathLeftBoundary(int codeUnit) {
  if (codeUnit > 0x7F) {
    return true;
  }
  switch (codeUnit) {
    case 0x09: // \t
    case 0x0A: // \n
    case 0x0D: // \r
    case 0x20: // space
    case 0x22: // "
    case 0x27: // '
    case 0x28: // (
    case 0x2C: // ,
    case 0x3A: // :
    case 0x3B: // ;
    case 0x3C: // <
    case 0x3D: // =
    case 0x5B: // [
    case 0x60: // `
    case 0x7B: // {
      return true;
    default:
      return false;
  }
}

/// True when [index] sits inside the body of a `<scheme>://...` URI token
/// (e.g. `ftp://host:21/dir/file.txt` where `:` precedes `21/dir/file.txt`).
bool _isInsideUriScheme(String text, int index) {
  var i = index - 1;
  while (i >= 0) {
    final cu = text.codeUnitAt(i);
    if (cu <= 0x20 ||
        cu > 0x7F ||
        cu == 0x22 /* '"' */ ||
        cu == 0x27 /* "'" */ ||
        cu == 0x28 /* '(' */ ||
        cu == 0x29 /* ')' */ ||
        cu == 0x2C /* ',' */ ||
        cu == 0x3B /* ';' */ ||
        cu == 0x3C /* '<' */ ||
        cu == 0x3D /* '=' */ ||
        cu == 0x3E /* '>' */ ||
        cu == 0x5B /* '[' */ ||
        cu == 0x5D /* ']' */ ||
        cu == 0x60 /* '`' */ ||
        cu == 0x7B /* '{' */ ||
        cu == 0x7D /* '}' */) {
      break;
    }
    if (cu == 0x3A /* ':' */ &&
        i + 2 < text.length &&
        text.codeUnitAt(i + 1) == 0x2F /* '/' */ &&
        text.codeUnitAt(i + 2) == 0x2F /* '/' */) {
      return true;
    }
    i--;
  }
  return false;
}

bool _isValidPlainTextPath(String path) {
  if (path.isEmpty || path == '/' || path.startsWith('//')) {
    return false;
  }
  if (path.startsWith('~/')) {
    if (path.length <= 2) {
      return false;
    }
  } else if (path.startsWith('./')) {
    if (path.length <= 2) {
      return false;
    }
  } else if (path.startsWith('../')) {
    if (path.length <= 3) {
      return false;
    }
  } else if (!path.startsWith('/')) {
    final segments = path.split('/').where((s) => s.isNotEmpty).toList();
    if (segments.length < 2) {
      return false;
    }
  }
  return !_isAllNumericPathSegments(path);
}

bool _isAllNumericPathSegments(String path) {
  final segments = path.split('/').where((s) => s.isNotEmpty);
  if (segments.isEmpty) {
    return true;
  }
  for (final segment in segments) {
    if (!_digitsOnlyPattern.hasMatch(segment)) {
      return false;
    }
  }
  return true;
}

enum _BorderKind { box, pipe }

/// Horizontal slice of a row that belongs to the tapped pane, TUI box, table,
/// or Markdown blockquote.
class _HorizontalBounds {
  const _HorizontalBounds({
    required this.contentLeft,
    required this.contentRight,
    this.leftBorderCol,
    this.leftBorderKind,
    this.rightBorderCol,
    this.rightBorderKind,
    this.blockquoteCol,
  });

  final int contentLeft;
  final int contentRight;
  final int? leftBorderCol;
  final _BorderKind? leftBorderKind;
  final int? rightBorderCol;
  final _BorderKind? rightBorderKind;
  final int? blockquoteCol;

  bool get hasBorders =>
      leftBorderCol != null || rightBorderCol != null || blockquoteCol != null;

  int rightFor(BufferLine line) {
    final r = line.length < contentRight ? line.length : contentRight;
    if (rightBorderCol == null &&
        r == contentRight &&
        r >= 4 &&
        _isScrollbarGlyph(line.getCodePoint(r - 1))) {
      return r - 1;
    }
    return r;
  }

  bool matchesRow(BufferLine line) {
    final left = leftBorderCol;
    if (left != null) {
      if (left >= line.length ||
          !_matchesBorderKind(line.getCodePoint(left), leftBorderKind!)) {
        return false;
      }
    }
    final right = rightBorderCol;
    if (right != null) {
      if (right >= line.length ||
          !_matchesBorderKind(line.getCodePoint(right), rightBorderKind!)) {
        return false;
      }
    }
    final quote = blockquoteCol;
    if (quote != null) {
      final baseLeft = left == null ? 0 : left + 1;
      final r = rightFor(line);
      if (quote >= r ||
          line.getCodePoint(quote) != 0x3E /* '>' */ ||
          _firstNonSpaceCol(line, baseLeft, r) != quote) {
        return false;
      }
    }
    return true;
  }
}

bool _matchesBorderKind(int codePoint, _BorderKind kind) => switch (kind) {
  _BorderKind.box => _isVerticalBorder(codePoint),
  _BorderKind.pipe => codePoint == 0x7C /* '|' */,
};

bool _confirmsBorderKind(int codePoint, _BorderKind kind) => switch (kind) {
  _BorderKind.box =>
    _isVerticalBorder(codePoint) || _boxConnectorCodePoints.contains(codePoint),
  _BorderKind.pipe => codePoint == 0x7C /* '|' */ || codePoint == 0x2B /* '+' */,
};

bool _isConfirmedBorderCol(
  Buffer buffer,
  int tapY,
  int col,
  _BorderKind kind,
) {
  final lines = buffer.lines;
  final line = lines[tapY];
  // If this line is soft-wrapped from above (or soft-wraps into the line
  // below) and the connected line does not carry a border at `col`, then `col`
  // is a stray glyph inside wrapped content (e.g. a shell prompt `│ $ curl`).
  if (line.isWrapped && tapY > 0) {
    final prev = lines[tapY - 1];
    if (col >= prev.length || !_matchesBorderKind(prev.getCodePoint(col), kind)) {
      return false;
    }
  }
  if (tapY + 1 < lines.length && lines[tapY + 1].isWrapped) {
    final next = lines[tapY + 1];
    if (col >= next.length || !_matchesBorderKind(next.getCodePoint(col), kind)) {
      return false;
    }
  }

  var confirmed = false;
  if (tapY > 0) {
    final prev = lines[tapY - 1];
    if (col < prev.length && _confirmsBorderKind(prev.getCodePoint(col), kind)) {
      confirmed = true;
    }
  }
  if (!confirmed && tapY + 1 < lines.length) {
    final next = lines[tapY + 1];
    if (col < next.length && _confirmsBorderKind(next.getCodePoint(col), kind)) {
      confirmed = true;
    }
  }
  return confirmed;
}

bool _isConfirmedBlockquoteCol(
  Buffer buffer,
  int tapY,
  int col,
  int baseLeft,
  int width,
) {
  final lines = buffer.lines;
  final line = lines[tapY];
  if (line.isWrapped && tapY > 0) {
    final prev = lines[tapY - 1];
    final prevRight = math.min(prev.length, width);
    if (col >= prevRight ||
        prev.getCodePoint(col) != 0x3E ||
        _firstNonSpaceCol(prev, baseLeft, prevRight) != col) {
      return false;
    }
  }
  if (tapY + 1 < lines.length && lines[tapY + 1].isWrapped) {
    final next = lines[tapY + 1];
    final nextRight = math.min(next.length, width);
    if (col >= nextRight ||
        next.getCodePoint(col) != 0x3E ||
        _firstNonSpaceCol(next, baseLeft, nextRight) != col) {
      return false;
    }
  }

  for (final adjY in [tapY - 1, tapY + 1]) {
    if (adjY < 0 || adjY >= lines.length) {
      continue;
    }
    final adj = lines[adjY];
    final adjRight = math.min(adj.length, width);
    if (col < adjRight &&
        adj.getCodePoint(col) == 0x3E /* '>' */ &&
        _firstNonSpaceCol(adj, baseLeft, adjRight) == col) {
      return true;
    }
  }
  return false;
}

_HorizontalBounds _detectHorizontalBounds(
  Buffer buffer,
  int tapY,
  int tapX,
  int viewWidth,
) {
  final line = buffer.lines[tapY];
  final width = math.min(line.length, viewWidth);

  int? leftBorder;
  _BorderKind? leftKind;
  for (var x = tapX - 1; x >= 0; x--) {
    final cp = line.getCodePoint(x);
    final _BorderKind? candidate = _isVerticalBorder(cp)
        ? _BorderKind.box
        : cp == 0x7C /* '|' */
            ? _BorderKind.pipe
            : null;
    if (candidate != null &&
        _isConfirmedBorderCol(buffer, tapY, x, candidate)) {
      leftBorder = x;
      leftKind = candidate;
      break;
    }
  }

  int? rightBorder;
  _BorderKind? rightKind;
  for (var x = tapX + 1; x < width; x++) {
    final cp = line.getCodePoint(x);
    // Leave rightmost-edge scrollbar glyphs (including `│` / `┃` used as a
    // scrollbar track alongside `█` / spaces) to per-row `rightFor(line)`.
    if (x == width - 1 && width >= 4 && _isScrollbarGlyph(cp)) {
      continue;
    }
    final _BorderKind? candidate = _isVerticalBorder(cp)
        ? _BorderKind.box
        : cp == 0x7C /* '|' */
            ? _BorderKind.pipe
            : null;
    if (candidate != null &&
        _isConfirmedBorderCol(buffer, tapY, x, candidate)) {
      rightBorder = x;
      rightKind = candidate;
      break;
    }
  }

  final baseLeft = leftBorder == null ? 0 : leftBorder + 1;
  final baseRight = rightBorder ?? width;
  int? blockquoteCol;
  final firstNonSpace = _firstNonSpaceCol(line, baseLeft, baseRight);
  if (firstNonSpace >= baseLeft &&
      firstNonSpace < tapX &&
      line.getCodePoint(firstNonSpace) == 0x3E /* '>' */ &&
      _isConfirmedBlockquoteCol(
        buffer,
        tapY,
        firstNonSpace,
        baseLeft,
        baseRight,
      )) {
    blockquoteCol = firstNonSpace;
  }

  return _HorizontalBounds(
    contentLeft: blockquoteCol == null ? baseLeft : blockquoteCol + 1,
    contentRight: baseRight,
    leftBorderCol: leftBorder,
    leftBorderKind: leftKind,
    rightBorderCol: rightBorder,
    rightBorderKind: rightKind,
    blockquoteCol: blockquoteCol,
  );
}

bool _isVerticalBorder(int codePoint) =>
    _verticalBorderCodePoints.contains(codePoint);

bool _isScrollbarGlyph(int codePoint) =>
    _scrollbarCodePoints.contains(codePoint);

class _HardWrapMatch {
  const _HardWrapMatch(this.isContinuation, {this.inferredRightEdge});

  static const none = _HardWrapMatch(false);

  final bool isContinuation;
  final int? inferredRightEdge;
}

/// Checks whether `buffer.lines[lowerRow]` looks like a hard-wrapped
/// continuation of a URL token ending on `buffer.lines[upperRow]` inside
/// [bounds].
_HardWrapMatch _checkHardWrappedContinuation(
  Buffer buffer, {
  required int upperRow,
  required int lowerRow,
  required _HorizontalBounds bounds,
  required int? inferredRightEdge,
}) {
  final lines = buffer.lines;
  final upper = lines[upperRow];
  final lower = lines[lowerRow];
  final upperRight = bounds.rightFor(upper);
  final lowerRight = bounds.rightFor(lower);
  if (bounds.contentLeft >= upperRight || bounds.contentLeft >= lowerRight) {
    return _HardWrapMatch.none;
  }

  final upperEnd = _lastNonSpaceCol(upper, bounds.contentLeft, upperRight);
  if (upperEnd < bounds.contentLeft) {
    return _HardWrapMatch.none;
  }
  final lowerStart = _firstNonSpaceCol(lower, bounds.contentLeft, lowerRight);
  if (lowerStart < bounds.contentLeft) {
    return _HardWrapMatch.none;
  }

  final upperEndChar = upper.getCodePoint(upperEnd);
  final lowerStartChar = lower.getCodePoint(lowerStart);
  if (!_isUrlCodePoint(upperEndChar) || !_isUrlCodePoint(lowerStartChar)) {
    return _HardWrapMatch.none;
  }

  // Locate the trailing URL-shaped token on `upper` and any `http(s)://`
  // scheme inside it (used for query checks, unbalanced-delimiter checks, and
  // label-aligned continuations).
  final rawTokenStart = _trailingUrlTokenStart(
    upper,
    bounds.contentLeft,
    upperEnd,
  );
  final schemeStart = _findHttpSchemeInRange(
    upper,
    rawTokenStart,
    upperEnd + 1,
  );
  final urlTokenStart = schemeStart ?? rawTokenStart;

  // Guard against joining past an unmatched closing delimiter on `upper`:
  // e.g. `(https://example.com/foo)` + `Done!`, `[https://example.com/foo]`,
  // or `'https://example.com/foo'`.
  if (_endsWithUnbalancedCloser(
    upper,
    bounds.contentLeft,
    urlTokenStart,
    upperEnd,
    upperEndChar,
  )) {
    return _HardWrapMatch.none;
  }

  // Never glue two separate URLs stacked on consecutive lines, unless `upper`
  // ended right after a query/nested-URL separator (`=`, `+`, `&`, `?`, `%20`,
  // or `,` inside a query string).
  final endsWithPercent20 = _endsWithPercent20(
    upper,
    bounds.contentLeft,
    upperEnd,
  );
  if (_startsWithHttpScheme(lower, lowerStart, lowerRight)) {
    final allowsNestedScheme =
        upperEndChar == 0x3D /* '=' */ ||
        upperEndChar == 0x2B /* '+' */ ||
        upperEndChar == 0x26 /* '&' */ ||
        upperEndChar == 0x3F /* '?' */ ||
        endsWithPercent20 ||
        (upperEndChar == 0x2C /* ',' */ &&
            _containsCodePoint(upper, urlTokenStart, upperEnd, 0x3F /* '?' */));
    if (!allowsNestedScheme) {
      return _HardWrapMatch.none;
    }
  }

  // Never glue a new home-relative path (`~/...`) onto the previous line.
  if (lowerStartChar == 0x7E /* '~' */ &&
      lowerStart + 1 < lowerRight &&
      lower.getCodePoint(lowerStart + 1) == 0x2F /* '/' */) {
    return _HardWrapMatch.none;
  }

  // Flexible indentation / alignment check: covers flush-left / outer-margin
  // return (`<= upperStart`), hanging indents (`+1..+4`, e.g. `- `, `10. `,
  // `● `, `⎿  `), and alignment directly under `http://` / `https://` or the
  // trailing path token after a label (`Preview: https://...`, `File: /...`).
  final upperStart = _firstNonSpaceCol(upper, bounds.contentLeft, upperRight);
  final alignedWithToken = urlTokenStart > upperStart && lowerStart == urlTokenStart;
  final validIndent = lowerStart <= upperStart + 4 || alignedWithToken;
  if (!validIndent) {
    return _HardWrapMatch.none;
  }

  // Unconditionally reject `Key: ` labels, list markers, and shell prompts on
  // `lower`, and apply the prose-sentence guard when `upper` does not end with
  // an unfinished URL operator.
  final lowerEnd = _lastNonSpaceCol(lower, lowerStart, lowerRight);
  final lowerText = _sliceRowText(lower, lowerStart, lowerEnd, lowerRight);
  if (_labelPrefixPattern.hasMatch(lowerText) ||
      _listOrPromptPrefixPattern.hasMatch(lowerText)) {
    return _HardWrapMatch.none;
  }
  if (!_unfinishedUrlOperatorCodePoints.contains(upperEndChar)) {
    if (_titleCaseSentencePattern.hasMatch(lowerText)) {
      return _HardWrapMatch.none;
    }
    if (_sentencePunctuationCodePoints.contains(upperEndChar) &&
        _sentenceStartWordPattern.hasMatch(lowerText)) {
      return _HardWrapMatch.none;
    }
  }

  // Right-margin / wrap-column check:
  final leftMargin = lowerStart - bounds.contentLeft;
  final symmetricMargin = math.min(leftMargin, 4);
  final rightGap = (upperRight - 1) - upperEnd;

  // (a) Upper row reaches near the right edge of the pane/box.
  if (rightGap <= symmetricMargin + 2) {
    return const _HardWrapMatch(true);
  }

  // (b) Delimiter / word-wrap break where `lower`'s leading segment genuinely
  // could not have fit on `upper`.
  final endsWithColonSlash =
      upperEndChar == 0x2F /* '/' */ &&
      upperEnd > bounds.contentLeft &&
      upper.getCodePoint(upperEnd - 1) == 0x3A /* ':' */;
  final isDoubleSlashSeam =
      upperEndChar == 0x2F /* '/' */ &&
      lowerStartChar == 0x2F /* '/' */ &&
      !endsWithColonSlash;
  var upperIsBreakDelimiter =
      endsWithPercent20 || _breakDelimiterCodePoints.contains(upperEndChar);
  if (upperEndChar == 0x2E /* '.' */) {
    if (schemeStart != null) {
      // Only treat `.` as a wrap delimiter while still inside the host
      // (no `/` after `://`), not at the end of a path sentence.
      final schemeLen =
          _matchesAsciiPrefix(upper, schemeStart, upperEnd + 1, 'https://')
              ? 8
              : 7;
      upperIsBreakDelimiter = !_containsCodePoint(
        upper,
        schemeStart + schemeLen,
        upperEnd,
        0x2F /* '/' */,
      );
    } else {
      // On a continuation row without a scheme, only allow `.` if `upper` has
      // no interior spaces (a pure wrapped URL row, not prose).
      upperIsBreakDelimiter = !_hasInteriorSpace(upper, upperStart, upperEnd);
    }
  }
  final isContinuationDash =
      lowerStartChar == 0x2D /* '-' */ &&
      lowerStart + 1 < lowerRight &&
      _isAsciiWordCodePoint(lower.getCodePoint(lowerStart + 1));
  final isBreakBoundary =
      !isDoubleSlashSeam &&
      (upperIsBreakDelimiter ||
          _continuationDelimiterCodePoints.contains(lowerStartChar) ||
          isContinuationDash);
  if (isBreakBoundary) {
    final tokenLen =
        lowerStartChar == 0x2F /* '/' */ && !endsWithColonSlash
            ? _firstSlashSegmentLength(lower, lowerStart, lowerRight)
            : _firstTokenLength(lower, lowerStart, lowerRight);
    final effectiveRightGap =
        inferredRightEdge != null && upperEnd <= inferredRightEdge
            ? inferredRightEdge - upperEnd
            : rightGap;
    if (tokenLen > math.max(0, effectiveRightGap - symmetricMargin)) {
      return const _HardWrapMatch(true);
    }
  }

  // (c) Fixed-width column wrap on wider viewports (e.g. 60/72/76/80-col TUI
  // layout inside a 100–140 col terminal).
  if (upperEnd - bounds.contentLeft >= 40) {
    if (inferredRightEdge != null && (inferredRightEdge - upperEnd).abs() <= 2) {
      return _HardWrapMatch(true, inferredRightEdge: inferredRightEdge);
    }
    if (upperRow > 0) {
      final lowerHasNoSpaces = !_hasInteriorSpace(lower, lowerStart, lowerEnd);
      final prevEnd = _matchingRowEnd(
        lines[upperRow - 1],
        bounds,
        upperEnd,
        requireNoInteriorSpaces: !lowerHasNoSpaces,
      );
      if (prevEnd != null) {
        return _HardWrapMatch(
          true,
          inferredRightEdge: math.max(upperEnd, prevEnd),
        );
      }
    }
    final matchingLowerEnd = _matchingRowEnd(
      lower,
      bounds,
      upperEnd,
      requireNoInteriorSpaces: true,
    );
    if (matchingLowerEnd != null) {
      return _HardWrapMatch(
        true,
        inferredRightEdge: math.max(upperEnd, matchingLowerEnd),
      );
    }
  }

  return _HardWrapMatch.none;
}

/// Returns [line]'s last non-space column when [line] matches [bounds], ends
/// within ±2 columns of [targetEnd], and (when [requireNoInteriorSpaces] is
/// true) contains no spaces inside its content.
int? _matchingRowEnd(
  BufferLine line,
  _HorizontalBounds bounds,
  int targetEnd, {
  required bool requireNoInteriorSpaces,
}) {
  if (!bounds.matchesRow(line)) {
    return null;
  }
  final right = bounds.rightFor(line);
  if (bounds.contentLeft >= right) {
    return null;
  }
  final end = _lastNonSpaceCol(line, bounds.contentLeft, right);
  if (end < bounds.contentLeft || (end - targetEnd).abs() > 2) {
    return null;
  }
  if (requireNoInteriorSpaces) {
    final start = _firstNonSpaceCol(line, bounds.contentLeft, right);
    if (start < 0 || _hasInteriorSpace(line, start, end)) {
      return null;
    }
  }
  return end;
}

bool _hasInteriorSpace(BufferLine line, int start, int endInclusive) {
  for (var i = start; i <= endInclusive; i++) {
    final cp = line.getCodePoint(i);
    if (cp == 0 || cp == 0x20) {
      if (i > start && line.getWidth(i - 1) == 2) {
        continue;
      }
      return true;
    }
  }
  return false;
}

int _trailingUrlTokenStart(BufferLine line, int contentLeft, int endCol) {
  var start = endCol;
  while (start > contentLeft &&
      _isUrlCodePoint(line.getCodePoint(start - 1))) {
    start--;
  }
  return start;
}

int? _findHttpSchemeInRange(BufferLine line, int from, int to) {
  for (var i = from; i < to; i++) {
    if (line.getCodePoint(i) == 0x68 /* 'h' */ &&
        _startsWithHttpScheme(line, i, to)) {
      return i;
    }
  }
  return null;
}

bool _endsWithUnbalancedCloser(
  BufferLine upper,
  int contentLeft,
  int urlTokenStart,
  int upperEnd,
  int upperEndChar,
) {
  if (upperEndChar == 0x29 /* ')' */) {
    var open = 0;
    var close = 0;
    for (var i = urlTokenStart; i <= upperEnd; i++) {
      final cp = upper.getCodePoint(i);
      if (cp == 0x28) {
        open++;
      } else if (cp == 0x29) {
        close++;
      }
    }
    return close > open;
  }
  if (upperEndChar == 0x5D /* ']' */) {
    var open = 0;
    var close = 0;
    for (var i = urlTokenStart; i <= upperEnd; i++) {
      final cp = upper.getCodePoint(i);
      if (cp == 0x5B) {
        open++;
      } else if (cp == 0x5D) {
        close++;
      }
    }
    return close > open;
  }
  if (upperEndChar == 0x27 /* '\'' */) {
    return urlTokenStart > contentLeft &&
        upper.getCodePoint(urlTokenStart - 1) == 0x27;
  }
  return false;
}

bool _endsWithPercent20(BufferLine line, int contentLeft, int endCol) {
  if (endCol - 2 < contentLeft) {
    return false;
  }
  return line.getCodePoint(endCol - 2) == 0x25 /* '%' */ &&
      line.getCodePoint(endCol - 1) == 0x32 /* '2' */ &&
      line.getCodePoint(endCol) == 0x30 /* '0' */;
}

bool _containsCodePoint(BufferLine line, int from, int to, int target) {
  for (var i = from; i < to; i++) {
    if (line.getCodePoint(i) == target) {
      return true;
    }
  }
  return false;
}

int _firstTokenLength(BufferLine line, int start, int limit) {
  var i = start;
  while (i < limit) {
    final cp = line.getCodePoint(i);
    if (cp == 0 || cp == 0x20) {
      if (i > start && line.getWidth(i - 1) == 2) {
        i++;
        continue;
      }
      break;
    }
    i++;
  }
  return i - start;
}

/// Length of the leading `/`-delimited path segment starting at [start]
/// (e.g. `/api/v1/health` -> `/api` = 4, `/callback/complete` -> `/callback` = 9).
int _firstSlashSegmentLength(BufferLine line, int start, int limit) {
  var i = start + 1;
  while (i < limit) {
    final cp = line.getCodePoint(i);
    if (cp == 0 || cp == 0x20) {
      if (line.getWidth(i - 1) == 2) {
        i++;
        continue;
      }
      break;
    }
    if (cp == 0x2F /* '/' */) {
      break;
    }
    i++;
  }
  return i - start;
}

String _sliceRowText(BufferLine line, int from, int lastInclusive, int limit) {
  if (lastInclusive < from) {
    return '';
  }
  final buffer = StringBuffer();
  _appendRowCells(
    buffer,
    line,
    from: from,
    lastInclusive: lastInclusive,
    limit: limit,
    targetCellX: null,
  );
  return buffer.toString();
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

/// True for ASCII letters, digits, and `_`.
bool _isAsciiWordCodePoint(int cp) =>
    (cp >= 0x30 && cp <= 0x39) ||
    (cp >= 0x41 && cp <= 0x5A) ||
    (cp >= 0x61 && cp <= 0x7A) ||
    cp == 0x5F;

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
