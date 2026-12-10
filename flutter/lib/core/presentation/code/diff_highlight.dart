import 'dart:math' as math;

import 'package:flutter/foundation.dart';
import 'package:flutter/painting.dart';
import 'package:tunn_app/core/presentation/code/code_syntax_highlighter.dart';

/// Maximum token count per line for intraline word-level LCS diffing.
/// Minified/long lines beyond this limit skip intraline diff to stay fast.
const int kMaxIntralineTokens = 256;

/// Maximum consecutive removed or added lines in a single change block that
/// undergo similarity-guided intraline pairing.
const int kMaxIntralineBlockLines = 32;

/// Line classification mirrored from unified diff parsing so `core/` stays
/// completely independent of `features/`.
enum DiffHighlightLineKind { header, hunk, added, removed, context }

/// Isolate-safe input line for 3-layer diff highlighting.
@immutable
class DiffHighlightInputLine {
  const DiffHighlightInputLine({required this.kind, required this.rawLine});

  final DiffHighlightLineKind kind;
  final String rawLine;
}

/// Half-open character range `[start, end)` within a prefix-stripped diff line
/// marking tokens that changed on that line.
@immutable
class IntralineRange {
  const IntralineRange(this.start, this.end);

  final int start;
  final int end;

  bool get isEmpty => end <= start;

  @override
  bool operator ==(Object other) =>
      other is IntralineRange && other.start == start && other.end == end;

  @override
  int get hashCode => Object.hash(start, end);

  @override
  String toString() => 'IntralineRange($start, $end)';
}

/// Result of Layer 2 (syntax foreground) + Layer 3 (intraline word diff) for
/// one line of a unified diff.
@immutable
class DiffHighlightedLine {
  const DiffHighlightedLine({
    required this.segments,
    this.intralineRanges = const <IntralineRange>[],
  });

  final List<CodeHighlightSegment> segments;
  final List<IntralineRange> intralineRanges;
}

final RegExp _hunkSplitPattern = RegExp(
  r'^(@@ -\d+(?:,\d+)? \+\d+(?:,\d+)? @@)(.*)$',
);

/// Splits a unified diff hunk header `@@ -a,b +c,d @@ trailing context` into
/// its range part and optional trailing function/section context.
({String range, String context}) splitDiffHunkHeader(String rawLine) {
  final match = _hunkSplitPattern.firstMatch(rawLine);
  if (match == null) {
    return (range: rawLine, context: '');
  }
  return (range: match.group(1)!, context: match.group(2)!);
}

/// Strips the leading `+`, `-`, or `' '` unified-diff marker from [rawLine]
/// when [kind] is added, removed, or context.
String stripDiffLinePrefix(String rawLine, DiffHighlightLineKind kind) {
  if (rawLine.isEmpty) {
    return '';
  }
  return switch (kind) {
    DiffHighlightLineKind.added =>
      rawLine.startsWith('+') ? rawLine.substring(1) : rawLine,
    DiffHighlightLineKind.removed =>
      rawLine.startsWith('-') ? rawLine.substring(1) : rawLine,
    DiffHighlightLineKind.context =>
      rawLine.startsWith(' ') ? rawLine.substring(1) : rawLine,
    DiffHighlightLineKind.header || DiffHighlightLineKind.hunk => rawLine,
  };
}

class _WordToken {
  const _WordToken(this.text, this.start, this.end);

  final String text;
  final int start;
  final int end;
}

final RegExp _wordTokenPattern = RegExp(r'[A-Za-z0-9_]+|\s+|.', unicode: true);

List<_WordToken> _tokenizeForIntraline(String text) {
  if (text.isEmpty) {
    return const <_WordToken>[];
  }
  final tokens = <_WordToken>[];
  for (final match in _wordTokenPattern.allMatches(text)) {
    tokens.add(_WordToken(match.group(0)!, match.start, match.end));
  }
  return tokens;
}

List<IntralineRange> _coalesceUnmatched(
  List<_WordToken> tokens,
  List<bool> matched,
) {
  final ranges = <IntralineRange>[];
  int? runStart;
  var runEnd = 0;
  for (var i = 0; i < tokens.length; i++) {
    if (!matched[i]) {
      runStart ??= tokens[i].start;
      runEnd = tokens[i].end;
    } else if (runStart != null) {
      ranges.add(IntralineRange(runStart, runEnd));
      runStart = null;
    }
  }
  if (runStart != null) {
    ranges.add(IntralineRange(runStart, runEnd));
  }
  return ranges;
}

/// Pure-Dart token/word LCS intraline diff between [oldText] and [newText].
///
/// Splits on identifiers/numbers (`[A-Za-z0-9_]+`), whitespace (`\s+`), and
/// single punctuation characters, returning coalesced changed character ranges
/// for the old and new lines.
({List<IntralineRange> oldRanges, List<IntralineRange> newRanges})
computeIntralineDiff(String oldText, String newText) {
  if (oldText == newText) {
    return (
      oldRanges: const <IntralineRange>[],
      newRanges: const <IntralineRange>[],
    );
  }
  if (oldText.isEmpty) {
    return (
      oldRanges: const <IntralineRange>[],
      newRanges: <IntralineRange>[IntralineRange(0, newText.length)],
    );
  }
  if (newText.isEmpty) {
    return (
      oldRanges: <IntralineRange>[IntralineRange(0, oldText.length)],
      newRanges: const <IntralineRange>[],
    );
  }

  final oldTokens = _tokenizeForIntraline(oldText);
  final newTokens = _tokenizeForIntraline(newText);
  final n = oldTokens.length;
  final m = newTokens.length;
  if (n > kMaxIntralineTokens || m > kMaxIntralineTokens) {
    return (
      oldRanges: const <IntralineRange>[],
      newRanges: const <IntralineRange>[],
    );
  }

  // Flat (n + 1) x (m + 1) LCS length table.
  final cols = m + 1;
  final dp = Int32List((n + 1) * cols);
  for (var i = n - 1; i >= 0; i--) {
    final oldVal = oldTokens[i].text;
    final rowOffset = i * cols;
    final nextRowOffset = (i + 1) * cols;
    for (var j = m - 1; j >= 0; j--) {
      if (oldVal == newTokens[j].text) {
        dp[rowOffset + j] = dp[nextRowOffset + j + 1] + 1;
      } else {
        final down = dp[nextRowOffset + j];
        final right = dp[rowOffset + j + 1];
        dp[rowOffset + j] = down >= right ? down : right;
      }
    }
  }

  final oldMatched = List<bool>.filled(n, false);
  final newMatched = List<bool>.filled(m, false);
  var i = 0;
  var j = 0;
  while (i < n && j < m) {
    if (oldTokens[i].text == newTokens[j].text) {
      oldMatched[i] = true;
      newMatched[j] = true;
      i += 1;
      j += 1;
    } else if (dp[(i + 1) * cols + j] >= dp[i * cols + j + 1]) {
      i += 1;
    } else {
      j += 1;
    }
  }

  return (
    oldRanges: _coalesceUnmatched(oldTokens, oldMatched),
    newRanges: _coalesceUnmatched(newTokens, newMatched),
  );
}

double _lineTokenSimilarity(String a, String b) {
  if (a == b) {
    return 1.0;
  }
  final ta = _tokenizeForIntraline(a.trim());
  final tb = _tokenizeForIntraline(b.trim());
  if (ta.isEmpty || tb.isEmpty) {
    return 0.0;
  }
  if (ta.length > kMaxIntralineTokens || tb.length > kMaxIntralineTokens) {
    return 0.0;
  }
  final counts = <String, int>{};
  for (final t in ta) {
    counts[t.text] = (counts[t.text] ?? 0) + 1;
  }
  var common = 0;
  for (final t in tb) {
    final c = counts[t.text];
    if (c != null && c > 0) {
      common += 1;
      counts[t.text] = c - 1;
    }
  }
  return (2.0 * common) / (ta.length + tb.length);
}

/// Finds a monotone similarity-guided pairing between a block of consecutive
/// removed lines and immediately following added lines.
List<(int oldIdx, int newIdx)> _pairChangeBlock(
  List<String> removedTexts,
  List<String> addedTexts,
) {
  final r = removedTexts.length;
  final a = addedTexts.length;
  if (r == 0 ||
      a == 0 ||
      r > kMaxIntralineBlockLines ||
      a > kMaxIntralineBlockLines) {
    return const <(int, int)>[];
  }

  if (r == 1 && a == 1) {
    final sim = _lineTokenSimilarity(removedTexts[0], addedTexts[0]);
    if (sim >= 0.15) {
      return const <(int, int)>[(0, 0)];
    }
    return const <(int, int)>[];
  }

  const double minSim = 0.30;
  final cols = a + 1;
  final sim = Float64List(r * a);
  for (var i = 0; i < r; i++) {
    for (var j = 0; j < a; j++) {
      sim[i * a + j] = _lineTokenSimilarity(removedTexts[i], addedTexts[j]);
    }
  }

  // Monotone DP maximizing total similarity of paired lines.
  final dp = Float64List((r + 1) * cols);
  final choice = Uint8List((r + 1) * cols); // 1=pair, 2=skip old, 3=skip new
  for (var i = r - 1; i >= 0; i--) {
    for (var j = a - 1; j >= 0; j--) {
      final skipOld = dp[(i + 1) * cols + j];
      final skipNew = dp[i * cols + j + 1];
      var best = skipOld >= skipNew ? skipOld : skipNew;
      var bestChoice = skipOld >= skipNew ? 2 : 3;

      final s = sim[i * a + j];
      if (s >= minSim) {
        final take = s + dp[(i + 1) * cols + j + 1];
        if (take > best) {
          best = take;
          bestChoice = 1;
        }
      }
      dp[i * cols + j] = best;
      choice[i * cols + j] = bestChoice;
    }
  }

  final pairs = <(int, int)>[];
  var i = 0;
  var j = 0;
  while (i < r && j < a) {
    final c = choice[i * cols + j];
    if (c == 1) {
      pairs.add((i, j));
      i += 1;
      j += 1;
    } else if (c == 2) {
      i += 1;
    } else {
      j += 1;
    }
  }
  return pairs;
}

/// Computes Layer 2 (per-hunk 2-stream real-language syntax highlighting) and
/// Layer 3 (intraline word-level diff) for [lines].
List<DiffHighlightedLine> highlightDiffLines(
  List<DiffHighlightInputLine> lines,
  String? language,
) {
  if (lines.isEmpty) {
    return const <DiffHighlightedLine>[];
  }

  final segmentsByIndex = List<List<CodeHighlightSegment>>.generate(
    lines.length,
    (i) {
      final stripped = stripDiffLinePrefix(lines[i].rawLine, lines[i].kind);
      if (stripped.isEmpty) {
        return const <CodeHighlightSegment>[];
      }
      return <CodeHighlightSegment>[
        CodeHighlightSegment(stripped, CodeHighlightToken.plain),
      ];
    },
    growable: false,
  );
  final intralineByIndex = List<List<IntralineRange>>.filled(
    lines.length,
    const <IntralineRange>[],
  );

  // Process each hunk independently.
  var i = 0;
  while (i < lines.length) {
    if (lines[i].kind != DiffHighlightLineKind.hunk) {
      i += 1;
      continue;
    }
    final hunkStart = i + 1;
    var hunkEnd = hunkStart;
    while (hunkEnd < lines.length &&
        lines[hunkEnd].kind != DiffHighlightLineKind.hunk &&
        !(lines[hunkEnd].kind == DiffHighlightLineKind.header &&
            lines[hunkEnd].rawLine.startsWith('diff --git '))) {
      hunkEnd += 1;
    }

    // Layer 2: 2-stream syntax highlighting for this hunk.
    if (language != null && kRegisteredCodeLanguages.contains(language)) {
      final oldIndices = <int>[];
      final oldTexts = <String>[];
      final newIndices = <int>[];
      final newTexts = <String>[];

      for (var k = hunkStart; k < hunkEnd; k++) {
        final line = lines[k];
        if (line.kind == DiffHighlightLineKind.context) {
          final text = stripDiffLinePrefix(line.rawLine, line.kind);
          oldIndices.add(k);
          oldTexts.add(text);
          newIndices.add(k);
          newTexts.add(text);
        } else if (line.kind == DiffHighlightLineKind.removed) {
          oldIndices.add(k);
          oldTexts.add(stripDiffLinePrefix(line.rawLine, line.kind));
        } else if (line.kind == DiffHighlightLineKind.added) {
          newIndices.add(k);
          newTexts.add(stripDiffLinePrefix(line.rawLine, line.kind));
        }
      }

      if (oldTexts.isNotEmpty) {
        final oldHighlighted = highlightCodeLineList(oldTexts, language);
        for (var idx = 0; idx < oldIndices.length; idx++) {
          final target = oldIndices[idx];
          if (lines[target].kind == DiffHighlightLineKind.removed) {
            segmentsByIndex[target] = oldHighlighted[idx];
          }
        }
      }
      if (newTexts.isNotEmpty) {
        final newHighlighted = highlightCodeLineList(newTexts, language);
        for (var idx = 0; idx < newIndices.length; idx++) {
          final target = newIndices[idx];
          if (lines[target].kind == DiffHighlightLineKind.added ||
              lines[target].kind == DiffHighlightLineKind.context) {
            segmentsByIndex[target] = newHighlighted[idx];
          }
        }
      }
    }

    // Layer 3: Intraline word diff for adjacent removed/added blocks.
    var k = hunkStart;
    while (k < hunkEnd) {
      if (lines[k].kind != DiffHighlightLineKind.removed) {
        k += 1;
        continue;
      }
      final remStart = k;
      while (k < hunkEnd && lines[k].kind == DiffHighlightLineKind.removed) {
        k += 1;
      }
      final remEnd = k;
      final addStart = k;
      while (k < hunkEnd && lines[k].kind == DiffHighlightLineKind.added) {
        k += 1;
      }
      final addEnd = k;
      if (addEnd > addStart) {
        final removedTexts = <String>[
          for (var r = remStart; r < remEnd; r++)
            stripDiffLinePrefix(lines[r].rawLine, DiffHighlightLineKind.removed),
        ];
        final addedTexts = <String>[
          for (var a = addStart; a < addEnd; a++)
            stripDiffLinePrefix(lines[a].rawLine, DiffHighlightLineKind.added),
        ];
        final pairs = _pairChangeBlock(removedTexts, addedTexts);
        for (final (oldOff, newOff) in pairs) {
          final diff = computeIntralineDiff(
            removedTexts[oldOff],
            addedTexts[newOff],
          );
          intralineByIndex[remStart + oldOff] = diff.oldRanges;
          intralineByIndex[addStart + newOff] = diff.newRanges;
        }
      }
    }

    i = hunkEnd;
  }

  return List<DiffHighlightedLine>.generate(
    lines.length,
    (idx) => DiffHighlightedLine(
      segments: segmentsByIndex[idx],
      intralineRanges: intralineByIndex[idx],
    ),
    growable: false,
  );
}

List<DiffHighlightedLine> _highlightDiffLinesEntry(
  (List<DiffHighlightInputLine>, String?) args,
) {
  return highlightDiffLines(args.$1, args.$2);
}

/// Asynchronously runs 3-layer diff highlighting in a background isolate.
Future<List<DiffHighlightedLine>> highlightDiffLinesAsync(
  List<DiffHighlightInputLine> lines,
  String? language,
) {
  return compute(_highlightDiffLinesEntry, (lines, language));
}

/// Builds a [TextSpan] intersecting Layer 2 syntax foreground [segments] with
/// Layer 3 [intralineRanges] background highlights.
TextSpan buildHighlightedDiffLineSpan({
  required List<CodeHighlightSegment> segments,
  required List<IntralineRange> intralineRanges,
  required CodeSyntaxTheme theme,
  required TextStyle baseStyle,
  required Color? intralineBackground,
}) {
  if (segments.isEmpty) {
    return TextSpan(text: ' ', style: baseStyle);
  }
  if (intralineRanges.isEmpty || intralineBackground == null) {
    return buildHighlightedCodeSpan(
      segments: segments,
      theme: theme,
      baseStyle: baseStyle,
    );
  }

  final spans = <InlineSpan>[];
  var rangeIdx = 0;
  var offset = 0;

  for (final seg in segments) {
    final segStart = offset;
    final segEnd = offset + seg.text.length;
    offset = segEnd;
    if (seg.text.isEmpty) {
      continue;
    }
    final fgStyle = theme.styleFor(seg.token, baseStyle);

    // Advance past ranges that end before this segment.
    while (rangeIdx < intralineRanges.length &&
        intralineRanges[rangeIdx].end <= segStart) {
      rangeIdx += 1;
    }

    var cursor = segStart;
    var r = rangeIdx;
    while (r < intralineRanges.length && intralineRanges[r].start < segEnd) {
      final range = intralineRanges[r];
      if (range.isEmpty) {
        r += 1;
        continue;
      }
      final hlStart = math.max(cursor, range.start);
      final hlEnd = math.min(segEnd, range.end);

      if (hlStart > cursor) {
        spans.add(
          TextSpan(
            text: seg.text.substring(cursor - segStart, hlStart - segStart),
            style: fgStyle,
          ),
        );
      }
      if (hlEnd > hlStart) {
        spans.add(
          TextSpan(
            text: seg.text.substring(hlStart - segStart, hlEnd - segStart),
            style: fgStyle.copyWith(backgroundColor: intralineBackground),
          ),
        );
      }
      cursor = math.max(cursor, hlEnd);
      if (range.end <= segEnd) {
        r += 1;
      } else {
        break;
      }
    }

    if (cursor < segEnd) {
      spans.add(
        TextSpan(
          text: seg.text.substring(cursor - segStart),
          style: fgStyle,
        ),
      );
    }
  }

  if (spans.isEmpty) {
    return TextSpan(text: ' ', style: baseStyle);
  }
  if (spans.length == 1) {
    return spans.first as TextSpan;
  }
  return TextSpan(style: baseStyle, children: spans);
}
