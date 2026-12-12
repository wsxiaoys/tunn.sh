import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/code/code_syntax_highlighter.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer_parts.dart';

/// Virtualized code/plain-text view with syntax highlighting, tappable
/// line-number gutter, inline comment indicators, and [SelectionArea] text
/// selection that excludes line numbers.
class TerminalCodeView extends StatefulWidget {
  const TerminalCodeView({
    required this.text,
    required this.fileName,
    required this.filePath,
    required this.truncated,
    required this.scrollController,
    required this.palette,
    required this.brightness,
    required this.commentCountsByLine,
    required this.onTapLineNumber,
    required this.onSelectionChanged,
    required this.contextMenuBuilder,
    super.key,
  });

  static Key lineGutterKeyFor(int lineNumber) =>
      Key('terminal_file_viewer_code_line_$lineNumber');

  static Key lineCommentIndicatorKeyFor(int lineNumber) =>
      Key('terminal_file_viewer_code_line_indicator_$lineNumber');

  final String text;
  final String fileName;
  final String filePath;
  final bool truncated;
  final ScrollController scrollController;
  final AppPalette palette;
  final Brightness brightness;
  final Map<int, int> commentCountsByLine;
  final void Function(int lineNumber, String lineText) onTapLineNumber;
  final ValueChanged<String> onSelectionChanged;
  final SelectableRegionContextMenuBuilder contextMenuBuilder;

  @override
  State<TerminalCodeView> createState() => _TerminalCodeViewState();
}

class _TerminalCodeViewState extends State<TerminalCodeView> {
  List<String> _lines = const <String>[''];
  double _maxBaseLineWidth = 0.0;
  List<List<CodeHighlightSegment>>? _highlightedLines;
  int _highlightGeneration = 0;

  @override
  void initState() {
    super.initState();
    _rebuildHighlights();
  }

  @override
  void didUpdateWidget(TerminalCodeView oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.text != widget.text ||
        oldWidget.fileName != widget.fileName ||
        oldWidget.filePath != widget.filePath) {
      _rebuildHighlights();
    }
  }

  void _rebuildHighlights() {
    final generation = ++_highlightGeneration;
    final lines = splitCodeLines(widget.text);
    var maxWidth = 0.0;
    for (final line in lines) {
      final w = estimateTerminalViewerLineWidth(line, 8.2);
      if (w > maxWidth) {
        maxWidth = w;
      }
    }
    _lines = lines;
    _maxBaseLineWidth = maxWidth;
    final language =
        resolveCodeLanguage(widget.fileName) ??
        resolveCodeLanguage(widget.filePath);
    if (language == null) {
      _highlightedLines = null;
      return;
    }
    if (_lines.length <= kSyncHighlightLineLimit) {
      _highlightedLines = highlightCodeLines(widget.text, language);
      return;
    }
    _highlightedLines = null;
    unawaited(
      highlightCodeLinesAsync(widget.text, language).then((result) {
        if (!mounted || generation != _highlightGeneration) {
          return;
        }
        setState(() => _highlightedLines = result);
      }),
    );
  }

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);
    final syntaxTheme = CodeSyntaxTheme.fromPalette(palette, brightness);
    final lines = _lines;
    final highlighted = _highlightedLines;
    final digits = lines.length.toString().length;
    final textScale = MediaQuery.textScalerOf(context).scale(12) / 12;
    final hasComments = widget.commentCountsByLine.isNotEmpty;
    final gutterWidth = math.max(
      hasComments ? 58.0 : 42.0,
      digits * 9.0 * textScale + (hasComments ? 44.0 : 24.0),
    );
    final maxLineWidth = _maxBaseLineWidth * textScale;
    final codeBaseStyle = terminalViewerMonoStyle(foreground, 12);

    return LayoutBuilder(
      builder: (context, constraints) {
        final totalWidth = math.max(
          constraints.maxWidth,
          gutterWidth + maxLineWidth + 32,
        );
        return SingleChildScrollView(
          scrollDirection: Axis.horizontal,
          child: SizedBox(
            width: totalWidth,
            height: constraints.maxHeight,
            child: SelectionArea(
              onSelectionChanged: (content) {
                widget.onSelectionChanged(content?.plainText ?? '');
              },
              contextMenuBuilder: widget.contextMenuBuilder,
              child: ListView.builder(
                controller: widget.scrollController,
                padding: const EdgeInsets.only(top: 10, bottom: 72),
                itemCount: lines.length + (widget.truncated ? 1 : 0),
                itemBuilder: (context, index) {
                  if (index >= lines.length) {
                    return SelectionContainer.disabled(
                      child: Padding(
                        padding: const EdgeInsets.fromLTRB(12, 8, 12, 12),
                        child: Text(
                          'Showing first 1 MB',
                          style: TextStyle(color: muted, fontSize: 11),
                        ),
                      ),
                    );
                  }
                  final lineNumber = index + 1;
                  final lineText = lines[index];
                  final commentCount =
                      widget.commentCountsByLine[lineNumber] ?? 0;

                  return Container(
                    decoration: BoxDecoration(
                      color: commentCount > 0
                          ? accent.withValues(alpha: 0.10)
                          : null,
                      border: commentCount > 0
                          ? Border(left: BorderSide(color: accent, width: 3))
                          : null,
                    ),
                    padding: EdgeInsets.fromLTRB(
                      commentCount > 0 ? 5 : 8,
                      0,
                      12,
                      0,
                    ),
                    child: Row(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        SelectionContainer.disabled(
                          child: GestureDetector(
                            key: TerminalCodeView.lineGutterKeyFor(lineNumber),
                            behavior: HitTestBehavior.opaque,
                            onTap: () =>
                                widget.onTapLineNumber(lineNumber, lineText),
                            child: SizedBox(
                              width: gutterWidth,
                              child: Padding(
                                padding: const EdgeInsets.only(right: 10),
                                child: Row(
                                  mainAxisAlignment: MainAxisAlignment.end,
                                  children: [
                                    if (commentCount > 0)
                                      Padding(
                                        padding: const EdgeInsets.only(
                                          right: 4,
                                        ),
                                        child: TerminalInlineLineCommentBadge(
                                          key: TerminalCodeView
                                              .lineCommentIndicatorKeyFor(
                                                lineNumber,
                                              ),
                                          count: commentCount,
                                          accent: accent,
                                          onAccent: onAccent,
                                        ),
                                      ),
                                    Text(
                                      '$lineNumber',
                                      textAlign: TextAlign.right,
                                      style: terminalViewerMonoStyle(
                                        commentCount > 0 ? accent : muted,
                                        12,
                                        tabularFigures: true,
                                      ),
                                    ),
                                  ],
                                ),
                              ),
                            ),
                          ),
                        ),
                        Expanded(
                          child:
                              highlighted != null && index < highlighted.length
                              ? Text.rich(
                                  buildHighlightedCodeSpan(
                                    segments: highlighted[index],
                                    theme: syntaxTheme,
                                    baseStyle: codeBaseStyle,
                                  ),
                                  softWrap: false,
                                )
                              : Text(
                                  lineText.isEmpty ? ' ' : lineText,
                                  softWrap: false,
                                  style: codeBaseStyle,
                                ),
                        ),
                      ],
                    ),
                  );
                },
              ),
            ),
          ),
        );
      },
    );
  }
}
