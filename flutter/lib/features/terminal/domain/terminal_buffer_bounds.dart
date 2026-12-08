import 'dart:math' as math;

import 'package:conduit_vt/conduit_vt.dart';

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

/// Kind of vertical column border delimiting a pane, TUI box, or ASCII table.
enum TerminalBorderKind { box, pipe }

/// Horizontal slice of a row that belongs to the tapped pane, TUI box, table,
/// or Markdown blockquote.
class TerminalHorizontalBounds {
  const TerminalHorizontalBounds({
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
  final TerminalBorderKind? leftBorderKind;
  final int? rightBorderCol;
  final TerminalBorderKind? rightBorderKind;
  final int? blockquoteCol;

  bool get hasBorders =>
      leftBorderCol != null || rightBorderCol != null || blockquoteCol != null;

  int rightFor(BufferLine line) {
    final r = line.length < contentRight ? line.length : contentRight;
    if (rightBorderCol == null &&
        r == contentRight &&
        r >= 4 &&
        isScrollbarGlyph(line.getCodePoint(r - 1))) {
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
          firstNonSpaceCol(line, baseLeft, r) != quote) {
        return false;
      }
    }
    return true;
  }
}

/// Detects the horizontal content slice around `(tapX, tapY)` by checking for
/// confirmed box/pipe borders and Markdown blockquote prefixes on adjacent
/// rows.
TerminalHorizontalBounds detectTerminalHorizontalBounds(
  Buffer buffer,
  int tapY,
  int tapX,
  int viewWidth,
) {
  final line = buffer.lines[tapY];
  final width = math.min(line.length, viewWidth);

  int? leftBorder;
  TerminalBorderKind? leftKind;
  for (var x = tapX - 1; x >= 0; x--) {
    final cp = line.getCodePoint(x);
    final TerminalBorderKind? candidate = isVerticalBorder(cp)
        ? TerminalBorderKind.box
        : cp == 0x7C /* '|' */
            ? TerminalBorderKind.pipe
            : null;
    if (candidate != null &&
        _isConfirmedBorderCol(buffer, tapY, x, candidate)) {
      leftBorder = x;
      leftKind = candidate;
      break;
    }
  }

  int? rightBorder;
  TerminalBorderKind? rightKind;
  for (var x = tapX + 1; x < width; x++) {
    final cp = line.getCodePoint(x);
    // Leave rightmost-edge scrollbar glyphs (including `│` / `┃` used as a
    // scrollbar track alongside `█` / spaces) to per-row `rightFor(line)`.
    if (x == width - 1 && width >= 4 && isScrollbarGlyph(cp)) {
      continue;
    }
    final TerminalBorderKind? candidate = isVerticalBorder(cp)
        ? TerminalBorderKind.box
        : cp == 0x7C /* '|' */
            ? TerminalBorderKind.pipe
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
  final firstNonSpace = firstNonSpaceCol(line, baseLeft, baseRight);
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

  return TerminalHorizontalBounds(
    contentLeft: blockquoteCol == null ? baseLeft : blockquoteCol + 1,
    contentRight: baseRight,
    leftBorderCol: leftBorder,
    leftBorderKind: leftKind,
    rightBorderCol: rightBorder,
    rightBorderKind: rightKind,
    blockquoteCol: blockquoteCol,
  );
}

bool isVerticalBorder(int codePoint) =>
    _verticalBorderCodePoints.contains(codePoint);

bool isScrollbarGlyph(int codePoint) =>
    _scrollbarCodePoints.contains(codePoint);

bool _matchesBorderKind(int codePoint, TerminalBorderKind kind) =>
    switch (kind) {
      TerminalBorderKind.box => isVerticalBorder(codePoint),
      TerminalBorderKind.pipe => codePoint == 0x7C /* '|' */,
    };

bool _confirmsBorderKind(int codePoint, TerminalBorderKind kind) =>
    switch (kind) {
      TerminalBorderKind.box =>
        isVerticalBorder(codePoint) ||
            _boxConnectorCodePoints.contains(codePoint),
      TerminalBorderKind.pipe =>
        codePoint == 0x7C /* '|' */ || codePoint == 0x2B /* '+' */,
    };

bool _isConfirmedBorderCol(
  Buffer buffer,
  int tapY,
  int col,
  TerminalBorderKind kind,
) {
  final lines = buffer.lines;
  final line = lines[tapY];
  // If this line is soft-wrapped from above (or soft-wraps into the line
  // below) and the connected line does not carry a border at `col`, then `col`
  // is a stray glyph inside wrapped content (e.g. a shell prompt `│ $ curl`).
  if (line.isWrapped && tapY > 0) {
    final prev = lines[tapY - 1];
    if (col >= prev.length ||
        !_matchesBorderKind(prev.getCodePoint(col), kind)) {
      return false;
    }
  }
  if (tapY + 1 < lines.length && lines[tapY + 1].isWrapped) {
    final next = lines[tapY + 1];
    if (col >= next.length ||
        !_matchesBorderKind(next.getCodePoint(col), kind)) {
      return false;
    }
  }

  var confirmed = false;
  if (tapY > 0) {
    final prev = lines[tapY - 1];
    if (col < prev.length &&
        _confirmsBorderKind(prev.getCodePoint(col), kind)) {
      confirmed = true;
    }
  }
  if (!confirmed && tapY + 1 < lines.length) {
    final next = lines[tapY + 1];
    if (col < next.length &&
        _confirmsBorderKind(next.getCodePoint(col), kind)) {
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
        firstNonSpaceCol(prev, baseLeft, prevRight) != col) {
      return false;
    }
  }
  if (tapY + 1 < lines.length && lines[tapY + 1].isWrapped) {
    final next = lines[tapY + 1];
    final nextRight = math.min(next.length, width);
    if (col >= nextRight ||
        next.getCodePoint(col) != 0x3E ||
        firstNonSpaceCol(next, baseLeft, nextRight) != col) {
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
        firstNonSpaceCol(adj, baseLeft, adjRight) == col) {
      return true;
    }
  }
  return false;
}

/// Appends cells `[from, lastInclusive]` of [line] to [buffer] using the same
/// wide-character rules as [BufferLine.getText], returning the exact UTF-16
/// offset in [buffer] corresponding to [targetCellX] when it falls in range.
int? appendRowCells(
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

/// Returns the text contained in cells `[from, lastInclusive]` of [line].
String sliceRowText(BufferLine line, int from, int lastInclusive, int limit) {
  if (lastInclusive < from) {
    return '';
  }
  final buffer = StringBuffer();
  appendRowCells(
    buffer,
    line,
    from: from,
    lastInclusive: lastInclusive,
    limit: limit,
    targetCellX: null,
  );
  return buffer.toString();
}

int firstNonSpaceCol(BufferLine line, int from, int to) {
  for (var i = from; i < to; i++) {
    final cp = line.getCodePoint(i);
    if (cp != 0 && cp != 0x20) {
      return i;
    }
  }
  return -1;
}

int lastNonSpaceCol(BufferLine line, int from, int to) {
  for (var i = to - 1; i >= from; i--) {
    final cp = line.getCodePoint(i);
    if (cp != 0 && cp != 0x20) {
      return i;
    }
  }
  return -1;
}

int lastNonBlankCol(BufferLine line, int from, int to) {
  for (var i = to - 1; i >= from; i--) {
    if (line.getCodePoint(i) != 0) {
      return i;
    }
  }
  return -1;
}
