import 'dart:math' as math;
import 'dart:typed_data';

/// Kind of target anchored by a [TerminalInlineComment].
enum TerminalInlineCommentKind { text, element, screenshot, line, hunk, quote }

/// Pure Dart domain model for an inline comment anchored to a target in
/// the Browser, the File Viewer (Markdown / Code), or the Git Diff Viewer.
///
/// Kept strictly free of Flutter UI imports so `architecture_boundary_test.dart`
/// enforces a clean domain boundary.
class TerminalInlineComment {
  const TerminalInlineComment({
    required this.id,
    required this.kind,
    required this.targetLabel,
    required this.anchor,
    required this.comment,
    this.lineNumber,
    this.diffLineIndex,
    this.snippet,
    this.screenshotBytes,
  });

  final String id;
  final TerminalInlineCommentKind kind;
  final String targetLabel;
  final String anchor;
  final String comment;
  final int? lineNumber;
  final int? diffLineIndex;
  final String? snippet;
  final Uint8List? screenshotBytes;

  TerminalInlineComment copyWith({
    String? id,
    TerminalInlineCommentKind? kind,
    String? targetLabel,
    String? anchor,
    String? comment,
    int? lineNumber,
    int? diffLineIndex,
    String? snippet,
    Uint8List? screenshotBytes,
  }) {
    return TerminalInlineComment(
      id: id ?? this.id,
      kind: kind ?? this.kind,
      targetLabel: targetLabel ?? this.targetLabel,
      anchor: anchor ?? this.anchor,
      comment: comment ?? this.comment,
      lineNumber: lineNumber ?? this.lineNumber,
      diffLineIndex: diffLineIndex ?? this.diffLineIndex,
      snippet: snippet ?? this.snippet,
      screenshotBytes: screenshotBytes ?? this.screenshotBytes,
    );
  }

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is TerminalInlineComment &&
          other.id == id &&
          other.kind == kind &&
          other.targetLabel == targetLabel &&
          other.anchor == anchor &&
          other.comment == comment &&
          other.lineNumber == lineNumber &&
          other.diffLineIndex == diffLineIndex &&
          other.snippet == snippet &&
          _bytesEqual(other.screenshotBytes, screenshotBytes);

  @override
  int get hashCode => Object.hash(
    id,
    kind,
    targetLabel,
    anchor,
    comment,
    lineNumber,
    diffLineIndex,
    snippet,
    screenshotBytes == null ? null : Object.hashAll(screenshotBytes!),
  );
}

bool _bytesEqual(Uint8List? a, Uint8List? b) {
  if (identical(a, b)) return true;
  if (a == null || b == null || a.length != b.length) return false;
  for (var i = 0; i < a.length; i++) {
    if (a[i] != b[i]) return false;
  }
  return true;
}

/// Pure Dart draft model for opening the inline comment composer, either for a
/// new comment or editing an existing one ([editingCommentId] != null).
class TerminalInlineCommentDraft {
  const TerminalInlineCommentDraft({
    required this.kind,
    required this.targetLabel,
    required this.anchor,
    this.initialText = '',
    this.editingCommentId,
    this.lineNumber,
    this.diffLineIndex,
    this.snippet,
  });

  final TerminalInlineCommentKind kind;
  final String targetLabel;
  final String anchor;
  final String initialText;
  final String? editingCommentId;
  final int? lineNumber;
  final int? diffLineIndex;
  final String? snippet;

  bool get isEditing => editingCommentId != null;
}

/// Returns the next monotonic sequence number for `comment-<n>` IDs so newly
/// added comments never collide with existing IDs across float/restore or
/// delete/add cycles.
int nextTerminalInlineCommentSeq(Iterable<String> existingIds) {
  var count = 0;
  var maxParsed = 0;
  for (final id in existingIds) {
    count += 1;
    if (id.startsWith('comment-')) {
      final parsed = int.tryParse(id.substring('comment-'.length));
      if (parsed != null && parsed > maxParsed) {
        maxParsed = parsed;
      }
    }
  }
  return math.max(count, maxParsed) + 1;
}

/// Collapses whitespace and truncates [raw] to [maxChars] for compact composer
/// and badge labels.
String compactTerminalInlineDraftLabel(String raw, {int maxChars = 64}) {
  final collapsed = raw.replaceAll(RegExp(r'\s+'), ' ').trim();
  if (collapsed.length <= maxChars) {
    return collapsed;
  }
  return '${collapsed.substring(0, maxChars)}…';
}

String _compactSnippet(String? raw) {
  if (raw == null) {
    return '';
  }
  final collapsed = raw.replaceAll(RegExp(r'\s+'), ' ').trim();
  if (collapsed.length <= 120) {
    return collapsed;
  }
  return '${collapsed.substring(0, 120)}…';
}

/// Formats queued inline comments on a file or unified diff for handoff to the
/// active terminal agent.
String formatTerminalViewerCommentsPrompt({
  required String displayPath,
  required List<TerminalInlineComment> comments,
  bool isDiff = false,
  bool staged = false,
  String? summary,
}) {
  if (comments.isEmpty) {
    return 'Inline comments on $displayPath: (none)';
  }
  final header = isDiff
      ? 'Inline comments on $displayPath (${staged ? 'staged diff' : 'diff'}):'
      : 'Inline comments on $displayPath:';
  final buffer = StringBuffer()..writeln(header);
  for (var i = 0; i < comments.length; i++) {
    final item = comments[i];
    final num = i + 1;
    switch (item.kind) {
      case TerminalInlineCommentKind.line:
        final snippet = _compactSnippet(item.snippet);
        final loc = item.lineNumber != null
            ? 'Line ${item.lineNumber}'
            : item.targetLabel;
        if (snippet.isNotEmpty) {
          buffer.writeln('$num. [$loc] "$snippet": ${item.comment}');
        } else {
          buffer.writeln('$num. [$loc]: ${item.comment}');
        }
      case TerminalInlineCommentKind.hunk:
        buffer.writeln('$num. [Hunk ${item.targetLabel}]: ${item.comment}');
      case TerminalInlineCommentKind.quote:
        final quote = _compactSnippet(
          item.snippet != null && item.snippet!.trim().isNotEmpty
              ? item.snippet
              : item.targetLabel,
        );
        if (item.anchor.isNotEmpty && item.anchor != displayPath) {
          buffer.writeln('$num. [${item.anchor}] "$quote": ${item.comment}');
        } else {
          buffer.writeln('$num. "$quote": ${item.comment}');
        }
      case TerminalInlineCommentKind.text:
        buffer.writeln(
          '$num. [Text] "${item.targetLabel}" (${item.anchor}): ${item.comment}',
        );
      case TerminalInlineCommentKind.element:
        buffer.writeln(
          '$num. [Element] ${item.targetLabel} (${item.anchor}): ${item.comment}',
        );
      case TerminalInlineCommentKind.screenshot:
        buffer.writeln(
          '$num. [Screenshot] ${item.targetLabel} (${item.anchor}): ${item.comment}',
        );
    }
  }
  final body = buffer.toString().trimRight();
  final trimmedSummary = summary?.trim() ?? '';
  if (trimmedSummary.isNotEmpty) {
    return '$body\n\n$trimmedSummary';
  }
  return body;
}

/// Formats queued inline UI, copy, element, and screenshot comments on a web
/// page [url] for handoff to the active terminal agent.
String formatWebPageCommentsPrompt({
  required String url,
  required List<TerminalInlineComment> comments,
  Map<String, String> uploadedScreenshotPaths = const <String, String>{},
  String? summary,
}) {
  if (comments.isEmpty) {
    return 'Inline UI comments on $url: (none)';
  }
  final buffer = StringBuffer()..writeln('Inline UI comments on $url:');
  for (var i = 0; i < comments.length; i++) {
    final item = comments[i];
    final kindLabel = switch (item.kind) {
      TerminalInlineCommentKind.text ||
      TerminalInlineCommentKind.line ||
      TerminalInlineCommentKind.hunk ||
      TerminalInlineCommentKind.quote => 'Text',
      TerminalInlineCommentKind.element => 'Element',
      TerminalInlineCommentKind.screenshot => 'Screenshot',
    };
    final targetLabel = switch (item.kind) {
      TerminalInlineCommentKind.text ||
      TerminalInlineCommentKind.line ||
      TerminalInlineCommentKind.hunk ||
      TerminalInlineCommentKind.quote => '"${item.targetLabel}"',
      TerminalInlineCommentKind.element ||
      TerminalInlineCommentKind.screenshot => item.targetLabel,
    };
    buffer.writeln(
      '${i + 1}. [$kindLabel] $targetLabel (${item.anchor}): ${item.comment}',
    );
    if (item.kind == TerminalInlineCommentKind.screenshot) {
      final uploadedPath = uploadedScreenshotPaths[item.id];
      if (uploadedPath != null && uploadedPath.isNotEmpty) {
        buffer.writeln('  Image: $uploadedPath');
      }
    }
  }
  final body = buffer.toString().trimRight();
  final trimmedSummary = summary?.trim() ?? '';
  if (trimmedSummary.isNotEmpty) {
    return '$body\n\n$trimmedSummary';
  }
  return body;
}

/// Formats queued inline comments on terminal output for handoff to the active
/// terminal agent.
String formatTerminalOutputCommentsPrompt({
  required List<TerminalInlineComment> comments,
  String? summary,
}) {
  if (comments.isEmpty) {
    return 'Inline comments on terminal output: (none)';
  }
  final buffer = StringBuffer()..writeln('Inline comments on terminal output:');
  for (var i = 0; i < comments.length; i++) {
    final item = comments[i];
    final num = i + 1;
    final quote = _compactSnippet(
      item.snippet != null && item.snippet!.trim().isNotEmpty
          ? item.snippet
          : item.targetLabel,
    );
    buffer.writeln('$num. "$quote": ${item.comment}');
  }
  final body = buffer.toString().trimRight();
  final trimmedSummary = summary?.trim() ?? '';
  if (trimmedSummary.isNotEmpty) {
    return '$body\n\n$trimmedSummary';
  }
  return body;
}

/// Classification of a single line in a unified git diff.
enum DiffLineKind { header, hunk, added, removed, context }

/// One parsed line from a unified diff with tracked old/new line numbers.
class ParsedDiffLine {
  const ParsedDiffLine({
    required this.rawIndex,
    required this.rawLine,
    required this.kind,
    this.oldLineNumber,
    this.newLineNumber,
    this.hunkHeader,
  });

  final int rawIndex;
  final String rawLine;
  final DiffLineKind kind;
  final int? oldLineNumber;
  final int? newLineNumber;
  final String? hunkHeader;

  bool get isCommentable => kind != DiffLineKind.header;

  /// Primary line number to display and anchor comments to (prefers new line
  /// number for added/context lines, falls back to old line number for removed
  /// lines).
  int? get primaryLineNumber => newLineNumber ?? oldLineNumber;
}

final RegExp _hunkHeaderPattern = RegExp(
  r'^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@',
);

bool _isDiffHeaderLine(String line) {
  return line.startsWith('diff --git ') ||
      line.startsWith('index ') ||
      line.startsWith('--- ') ||
      line.startsWith('+++ ') ||
      line.startsWith('new file mode') ||
      line.startsWith('deleted file mode') ||
      line.startsWith('old mode') ||
      line.startsWith('new mode') ||
      line.startsWith('rename from') ||
      line.startsWith('rename to') ||
      line.startsWith('similarity index') ||
      line.startsWith('Binary files');
}

/// Parses unified diff text into [ParsedDiffLine]s with tracked old/new line
/// numbers for added, removed, and context lines.
List<ParsedDiffLine> parseUnifiedDiffLines(String diffText) {
  if (diffText.isEmpty) {
    return const <ParsedDiffLine>[];
  }
  final rawLines = diffText.split('\n');
  final result = <ParsedDiffLine>[];
  int? oldLine;
  int? newLine;
  String? currentHunk;

  for (var i = 0; i < rawLines.length; i++) {
    final line = rawLines[i];
    if (line.startsWith('@@')) {
      final match = _hunkHeaderPattern.firstMatch(line);
      if (match != null) {
        oldLine = int.tryParse(match.group(1)!);
        newLine = int.tryParse(match.group(2)!);
      } else {
        oldLine = null;
        newLine = null;
      }
      currentHunk = line;
      result.add(
        ParsedDiffLine(
          rawIndex: i,
          rawLine: line,
          kind: DiffLineKind.hunk,
          hunkHeader: line,
        ),
      );
      continue;
    }

    if (line.startsWith('diff --git ')) {
      oldLine = null;
      newLine = null;
      currentHunk = null;
      result.add(
        ParsedDiffLine(rawIndex: i, rawLine: line, kind: DiffLineKind.header),
      );
      continue;
    }

    if (currentHunk == null || _isDiffHeaderLine(line)) {
      result.add(
        ParsedDiffLine(
          rawIndex: i,
          rawLine: line,
          kind: DiffLineKind.header,
          hunkHeader: currentHunk,
        ),
      );
      continue;
    }

    if (line.startsWith(r'\ No newline at end of file')) {
      result.add(
        ParsedDiffLine(
          rawIndex: i,
          rawLine: line,
          kind: DiffLineKind.header,
          hunkHeader: currentHunk,
        ),
      );
      continue;
    }

    if (line.startsWith('+')) {
      result.add(
        ParsedDiffLine(
          rawIndex: i,
          rawLine: line,
          kind: DiffLineKind.added,
          newLineNumber: newLine,
          hunkHeader: currentHunk,
        ),
      );
      if (newLine != null) {
        newLine += 1;
      }
      continue;
    }

    if (line.startsWith('-')) {
      result.add(
        ParsedDiffLine(
          rawIndex: i,
          rawLine: line,
          kind: DiffLineKind.removed,
          oldLineNumber: oldLine,
          hunkHeader: currentHunk,
        ),
      );
      if (oldLine != null) {
        oldLine += 1;
      }
      continue;
    }

    // Trailing empty line after final '\n' is not a real context line.
    if (i == rawLines.length - 1 && line.isEmpty) {
      result.add(
        ParsedDiffLine(
          rawIndex: i,
          rawLine: line,
          kind: DiffLineKind.header,
          hunkHeader: currentHunk,
        ),
      );
      continue;
    }

    result.add(
      ParsedDiffLine(
        rawIndex: i,
        rawLine: line,
        kind: DiffLineKind.context,
        oldLineNumber: oldLine,
        newLineNumber: newLine,
        hunkHeader: currentHunk,
      ),
    );
    if (oldLine != null) {
      oldLine += 1;
    }
    if (newLine != null) {
      newLine += 1;
    }
  }

  return result;
}

final RegExp _markdownHeadingPattern = RegExp(
  r'^\s{0,3}(#{1,6})\s+(.+?)\s*#*\s*$',
);
final RegExp _markdownFencePattern = RegExp(r'^\s{0,3}(`{3,}|~{3,})');

int _findSelectionOffset(String source, String selectedText) {
  final trimmed = selectedText.trim();
  if (trimmed.isEmpty) {
    return -1;
  }
  final direct = source.indexOf(trimmed);
  if (direct >= 0) {
    return direct;
  }
  for (final line in trimmed.split('\n')) {
    final candidate = line.trim();
    if (candidate.isEmpty) {
      continue;
    }
    final match = source.indexOf(candidate);
    if (match >= 0) {
      return match;
    }
  }
  return -1;
}

/// Locates the first match of [selectedText] in [markdownSource] and returns
/// the nearest preceding ATX heading (`#`..`######`), or `null` if none exists.
String? findMarkdownHeadingForSelection(
  String markdownSource,
  String selectedText,
) {
  final offset = _findSelectionOffset(markdownSource, selectedText);
  if (offset < 0) {
    return null;
  }
  var targetLine = 0;
  for (var i = 0; i < offset; i++) {
    if (markdownSource.codeUnitAt(i) == 0x0A) {
      targetLine += 1;
    }
  }
  final lines = markdownSource.split('\n');
  final limit = math.min(targetLine, lines.length - 1);
  var inFence = false;
  String? lastHeading;
  for (var i = 0; i <= limit; i++) {
    final line = lines[i];
    if (_markdownFencePattern.hasMatch(line)) {
      inFence = !inFence;
      continue;
    }
    if (inFence) {
      continue;
    }
    final match = _markdownHeadingPattern.firstMatch(line);
    if (match != null) {
      lastHeading = '${match.group(1)} ${match.group(2)!.trim()}';
    }
  }
  return lastHeading;
}

/// Returns the 1-based line number of the first occurrence of [selectedText] in
/// [source], or `null` when not found.
int? findCodeLineNumberForSelection(String source, String selectedText) {
  final offset = _findSelectionOffset(source, selectedText);
  if (offset < 0) {
    return null;
  }
  var line = 1;
  for (var i = 0; i < offset; i++) {
    if (source.codeUnitAt(i) == 0x0A) {
      line += 1;
    }
  }
  return line;
}
