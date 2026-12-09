import 'dart:math' as math;

import 'package:tunn_app/features/terminal/domain/terminal_buffer_bounds.dart';
import 'package:vt/vt.dart';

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

/// Result of testing whether two adjacent non-`isWrapped` rows belong to the
/// same hard-wrapped URL or file path.
class TerminalHardWrapMatch {
  const TerminalHardWrapMatch(this.isContinuation, {this.inferredRightEdge});

  static const none = TerminalHardWrapMatch(false);

  final bool isContinuation;
  final int? inferredRightEdge;
}

/// Checks whether `frame.viewportRows[lowerRow]` looks like a hard-wrapped
/// continuation of a URL token ending on `frame.viewportRows[upperRow]` inside
/// [bounds].
TerminalHardWrapMatch checkHardWrappedContinuation(
  VtFrame frame, {
  required int upperRow,
  required int lowerRow,
  required TerminalHorizontalBounds bounds,
  required int? inferredRightEdge,
}) {
  final lines = frame.viewportRows;
  final upper = lines[upperRow];
  final lower = lines[lowerRow];
  final upperRight = bounds.rightFor(upper);
  final lowerRight = bounds.rightFor(lower);
  if (bounds.contentLeft >= upperRight || bounds.contentLeft >= lowerRight) {
    return TerminalHardWrapMatch.none;
  }

  final upperEnd = lastNonSpaceCol(upper, bounds.contentLeft, upperRight);
  if (upperEnd < bounds.contentLeft) {
    return TerminalHardWrapMatch.none;
  }
  final lowerStart = firstNonSpaceCol(lower, bounds.contentLeft, lowerRight);
  if (lowerStart < bounds.contentLeft) {
    return TerminalHardWrapMatch.none;
  }

  final upperEndChar = upper.codePointAt(upperEnd);
  final lowerStartChar = lower.codePointAt(lowerStart);
  if (!isUrlCodePoint(upperEndChar) || !isUrlCodePoint(lowerStartChar)) {
    return TerminalHardWrapMatch.none;
  }

  // Locate the trailing URL-shaped token on `upper` and any `http(s)://`
  // scheme inside it (used for query checks, unbalanced-delimiter checks, and
  // label-aligned continuations).
  final rawTokenStart = trailingUrlTokenStart(
    upper,
    bounds.contentLeft,
    upperEnd,
  );
  final schemeStart = findHttpSchemeInRange(upper, rawTokenStart, upperEnd + 1);
  final urlTokenStart = schemeStart ?? rawTokenStart;

  // Guard against joining past an unmatched closing delimiter on `upper`:
  // e.g. `(https://example.com/foo)` + `Done!`, `[https://example.com/foo]`,
  // or `'https://example.com/foo'`.
  if (endsWithUnbalancedCloser(
    upper,
    bounds.contentLeft,
    urlTokenStart,
    upperEnd,
    upperEndChar,
  )) {
    return TerminalHardWrapMatch.none;
  }

  // Never glue two separate URLs stacked on consecutive lines, unless `upper`
  // ended right after a query/nested-URL separator (`=`, `+`, `&`, `?`, `%20`,
  // or `,` inside a query string).
  final endsWithPercent20Flag = endsWithPercent20(
    upper,
    bounds.contentLeft,
    upperEnd,
  );
  if (startsWithHttpScheme(lower, lowerStart, lowerRight)) {
    final allowsNestedScheme =
        upperEndChar == 0x3D /* '=' */ ||
        upperEndChar == 0x2B /* '+' */ ||
        upperEndChar == 0x26 /* '&' */ ||
        upperEndChar == 0x3F /* '?' */ ||
        endsWithPercent20Flag ||
        (upperEndChar == 0x2C /* ',' */ &&
            containsCodePoint(upper, urlTokenStart, upperEnd, 0x3F /* '?' */));
    if (!allowsNestedScheme) {
      return TerminalHardWrapMatch.none;
    }
  }

  // Never glue a new home-relative path (`~/...`) onto the previous line.
  if (lowerStartChar == 0x7E /* '~' */ &&
      lowerStart + 1 < lowerRight &&
      lower.codePointAt(lowerStart + 1) == 0x2F /* '/' */) {
    return TerminalHardWrapMatch.none;
  }

  // Flexible indentation / alignment check: covers flush-left / outer-margin
  // return (`<= upperStart`), hanging indents (`+1..+4`, e.g. `- `, `10. `,
  // `● `, `⎿  `), and alignment directly under `http://` / `https://` or the
  // trailing path token after a label (`Preview: https://...`, `File: /...`).
  final upperStart = firstNonSpaceCol(upper, bounds.contentLeft, upperRight);
  final alignedWithToken =
      urlTokenStart > upperStart && lowerStart == urlTokenStart;
  final validIndent = lowerStart <= upperStart + 4 || alignedWithToken;
  if (!validIndent) {
    return TerminalHardWrapMatch.none;
  }

  // Unconditionally reject `Key: ` labels, list markers, and shell prompts on
  // `lower`, and apply the prose-sentence guard when `upper` does not end with
  // an unfinished URL operator.
  final lowerEnd = lastNonSpaceCol(lower, lowerStart, lowerRight);
  final lowerText = sliceRowText(lower, lowerStart, lowerEnd, lowerRight);
  if (_labelPrefixPattern.hasMatch(lowerText) ||
      _listOrPromptPrefixPattern.hasMatch(lowerText)) {
    return TerminalHardWrapMatch.none;
  }
  if (!_unfinishedUrlOperatorCodePoints.contains(upperEndChar)) {
    if (_titleCaseSentencePattern.hasMatch(lowerText)) {
      return TerminalHardWrapMatch.none;
    }
    if (_sentencePunctuationCodePoints.contains(upperEndChar) &&
        _sentenceStartWordPattern.hasMatch(lowerText)) {
      return TerminalHardWrapMatch.none;
    }
  }

  // Right-margin / wrap-column check:
  final leftMargin = lowerStart - bounds.contentLeft;
  final symmetricMargin = math.min(leftMargin, 4);
  final rightGap = (upperRight - 1) - upperEnd;

  // (a) Upper row reaches near the right edge of the pane/box.
  if (rightGap <= symmetricMargin + 2) {
    return const TerminalHardWrapMatch(true);
  }

  // (b) Delimiter / word-wrap break where `lower`'s leading segment genuinely
  // could not have fit on `upper`.
  final endsWithColonSlash =
      upperEndChar == 0x2F /* '/' */ &&
      upperEnd > bounds.contentLeft &&
      upper.codePointAt(upperEnd - 1) == 0x3A /* ':' */;
  final isDoubleSlashSeam =
      upperEndChar == 0x2F /* '/' */ &&
      lowerStartChar == 0x2F /* '/' */ &&
      !endsWithColonSlash;
  var upperIsBreakDelimiter =
      endsWithPercent20Flag || _breakDelimiterCodePoints.contains(upperEndChar);
  if (upperEndChar == 0x2E /* '.' */) {
    if (schemeStart != null) {
      // Only treat `.` as a wrap delimiter while still inside the host
      // (no `/` after `://`), not at the end of a path sentence.
      final schemeLen =
          matchesAsciiPrefix(upper, schemeStart, upperEnd + 1, 'https://')
              ? 8
              : 7;
      upperIsBreakDelimiter = !containsCodePoint(
        upper,
        schemeStart + schemeLen,
        upperEnd,
        0x2F /* '/' */,
      );
    } else {
      // On a continuation row without a scheme, only allow `.` if `upper` has
      // no interior spaces (a pure wrapped URL row, not prose).
      upperIsBreakDelimiter = !hasInteriorSpace(upper, upperStart, upperEnd);
    }
  }
  final isContinuationDash =
      lowerStartChar == 0x2D /* '-' */ &&
      lowerStart + 1 < lowerRight &&
      isAsciiWordCodePoint(lower.codePointAt(lowerStart + 1));
  final isBreakBoundary =
      !isDoubleSlashSeam &&
      (upperIsBreakDelimiter ||
          _continuationDelimiterCodePoints.contains(lowerStartChar) ||
          isContinuationDash);
  if (isBreakBoundary) {
    final tokenLen =
        lowerStartChar == 0x2F /* '/' */ && !endsWithColonSlash
            ? firstSlashSegmentLength(lower, lowerStart, lowerRight)
            : firstTokenLength(lower, lowerStart, lowerRight);
    final effectiveRightGap =
        inferredRightEdge != null && upperEnd <= inferredRightEdge
            ? inferredRightEdge - upperEnd
            : rightGap;
    if (tokenLen > math.max(0, effectiveRightGap - symmetricMargin)) {
      return const TerminalHardWrapMatch(true);
    }
  }

  // (c) Fixed-width column wrap on wider viewports (e.g. 60/72/76/80-col TUI
  // layout inside a 100–140 col terminal).
  if (upperEnd - bounds.contentLeft >= 40) {
    if (inferredRightEdge != null && (inferredRightEdge - upperEnd).abs() <= 2) {
      return TerminalHardWrapMatch(true, inferredRightEdge: inferredRightEdge);
    }
    if (upperRow > 0) {
      final lowerHasNoSpaces = !hasInteriorSpace(lower, lowerStart, lowerEnd);
      final prevEnd = matchingRowEnd(
        lines[upperRow - 1],
        bounds,
        upperEnd,
        requireNoInteriorSpaces: !lowerHasNoSpaces,
      );
      if (prevEnd != null) {
        return TerminalHardWrapMatch(
          true,
          inferredRightEdge: math.max(upperEnd, prevEnd),
        );
      }
    }
    final matchingLowerEnd = matchingRowEnd(
      lower,
      bounds,
      upperEnd,
      requireNoInteriorSpaces: true,
    );
    if (matchingLowerEnd != null) {
      return TerminalHardWrapMatch(
        true,
        inferredRightEdge: math.max(upperEnd, matchingLowerEnd),
      );
    }
  }

  return TerminalHardWrapMatch.none;
}

/// Returns [line]'s last non-space column when [line] matches [bounds], ends
/// within ±2 columns of [targetEnd], and (when [requireNoInteriorSpaces] is
/// true) contains no spaces inside its content.
int? matchingRowEnd(
  VtFrameRow line,
  TerminalHorizontalBounds bounds,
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
  final end = lastNonSpaceCol(line, bounds.contentLeft, right);
  if (end < bounds.contentLeft || (end - targetEnd).abs() > 2) {
    return null;
  }
  if (requireNoInteriorSpaces) {
    final start = firstNonSpaceCol(line, bounds.contentLeft, right);
    if (start < 0 || hasInteriorSpace(line, start, end)) {
      return null;
    }
  }
  return end;
}

bool hasInteriorSpace(VtFrameRow line, int start, int endInclusive) {
  for (var i = start; i <= endInclusive; i++) {
    final cp = line.codePointAt(i);
    if (cp == 0 || cp == 0x20) {
      if (i > start && line.widthAt(i - 1) == CellWidth.wide) {
        continue;
      }
      return true;
    }
  }
  return false;
}

int trailingUrlTokenStart(VtFrameRow line, int contentLeft, int endCol) {
  var start = endCol;
  while (start > contentLeft && isUrlCodePoint(line.codePointAt(start - 1))) {
    start--;
  }
  return start;
}

int? findHttpSchemeInRange(VtFrameRow line, int from, int to) {
  for (var i = from; i < to; i++) {
    if (line.codePointAt(i) == 0x68 /* 'h' */ &&
        startsWithHttpScheme(line, i, to)) {
      return i;
    }
  }
  return null;
}

bool endsWithUnbalancedCloser(
  VtFrameRow upper,
  int contentLeft,
  int urlTokenStart,
  int upperEnd,
  int upperEndChar,
) {
  if (upperEndChar == 0x29 /* ')' */) {
    var open = 0;
    var close = 0;
    for (var i = urlTokenStart; i <= upperEnd; i++) {
      final cp = upper.codePointAt(i);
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
      final cp = upper.codePointAt(i);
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
        upper.codePointAt(urlTokenStart - 1) == 0x27;
  }
  return false;
}

bool endsWithPercent20(VtFrameRow line, int contentLeft, int endCol) {
  if (endCol - 2 < contentLeft) {
    return false;
  }
  return line.codePointAt(endCol - 2) == 0x25 /* '%' */ &&
      line.codePointAt(endCol - 1) == 0x32 /* '2' */ &&
      line.codePointAt(endCol) == 0x30 /* '0' */;
}

bool containsCodePoint(VtFrameRow line, int from, int to, int target) {
  for (var i = from; i < to; i++) {
    if (line.codePointAt(i) == target) {
      return true;
    }
  }
  return false;
}

int firstTokenLength(VtFrameRow line, int start, int limit) {
  var i = start;
  while (i < limit) {
    final cp = line.codePointAt(i);
    if (cp == 0 || cp == 0x20) {
      if (i > start && line.widthAt(i - 1) == CellWidth.wide) {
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
int firstSlashSegmentLength(VtFrameRow line, int start, int limit) {
  var i = start + 1;
  while (i < limit) {
    final cp = line.codePointAt(i);
    if (cp == 0 || cp == 0x20) {
      if (line.widthAt(i - 1) == CellWidth.wide) {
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

bool startsWithHttpScheme(VtFrameRow line, int from, int to) {
  const http = 'http://';
  const https = 'https://';
  return matchesAsciiPrefix(line, from, to, https) ||
      matchesAsciiPrefix(line, from, to, http);
}

bool matchesAsciiPrefix(VtFrameRow line, int from, int to, String prefix) {
  if (from + prefix.length > to) {
    return false;
  }
  for (var i = 0; i < prefix.length; i++) {
    if (line.codePointAt(from + i) != prefix.codeUnitAt(i)) {
      return false;
    }
  }
  return true;
}

/// True for ASCII letters, digits, and `_`.
bool isAsciiWordCodePoint(int cp) =>
    (cp >= 0x30 && cp <= 0x39) ||
    (cp >= 0x41 && cp <= 0x5A) ||
    (cp >= 0x61 && cp <= 0x7A) ||
    cp == 0x5F;

/// True for any character accepted by a URL body.
bool isUrlCodePoint(int cp) {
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
