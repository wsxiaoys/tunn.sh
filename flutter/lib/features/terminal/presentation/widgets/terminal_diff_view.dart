import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/code/code_syntax_highlighter.dart';
import 'package:tunn_app/core/presentation/code/diff_highlight.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_inline_comments_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer_parts.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_inline_comments.dart';

/// Snapshot of a [TerminalDiffView]'s reading position, loaded diff text, and
/// queued inline comments, captured when minimizing the diff viewer to an
/// edge-docked floating window.
@immutable
class TerminalDiffViewerSnapshot {
  const TerminalDiffViewerSnapshot({
    required this.scrollOffset,
    this.cachedText,
    this.comments = const <TerminalInlineComment>[],
  });

  final double scrollOffset;
  final String? cachedText;
  final List<TerminalInlineComment> comments;
}

/// One change's diff: monospace lines tinted green for additions, red for
/// deletions and accent for hunk headers, with tap-to-comment inline review
/// and batch handoff to the active terminal agent.
class TerminalDiffView extends StatefulWidget {
  const TerminalDiffView({
    required this.path,
    required this.name,
    required this.subtitle,
    required this.text,
    required this.palette,
    required this.brightness,
    required this.onBack,
    required this.onInsert,
    this.displayPath,
    this.staged = false,
    this.linkReconnecting = false,
    this.initialScrollOffset = 0,
    this.initialComments = const <TerminalInlineComment>[],
    this.initialInlineDraft,
    this.initialCommentsTrayOpen = false,
    this.onSendComments,
    this.onCommentsChanged,
    this.onMinimize,
    super.key,
  });

  static const Key commentsTrayTriggerKey = Key(
    'terminal_diff_viewer_comments_tray_trigger',
  );
  static const Key commentsTrayKey = Key('terminal_diff_viewer_comments_tray');
  static const Key inlineCommentPopoverKey = Key(
    'terminal_diff_viewer_inline_comment_popover',
  );
  static const Key inlineCommentInputKey = Key(
    'terminal_diff_viewer_inline_comment_input',
  );
  static const Key inlineCommentSubmitKey = Key(
    'terminal_diff_viewer_inline_comment_submit',
  );
  static const Key sendCommentsButtonKey = Key(
    'terminal_diff_viewer_send_comments',
  );
  static const Key clearCommentsButtonKey = Key(
    'terminal_diff_viewer_clear_comments',
  );
  static const Key commentsSummaryFieldKey = Key(
    'terminal_diff_viewer_comments_summary',
  );

  static Key diffLineKeyFor(int rawIndex) =>
      Key('terminal_diff_viewer_line_$rawIndex');

  static Key diffLineCommentIndicatorKeyFor(int rawIndex) =>
      Key('terminal_diff_viewer_line_indicator_$rawIndex');

  static Key commentRemoveKeyFor(String id) =>
      Key('terminal_diff_viewer_comment_remove_$id');

  static Key commentEditKeyFor(String id) =>
      Key('terminal_diff_viewer_comment_edit_$id');

  final String path;
  final String? displayPath;
  final String name;
  final String subtitle;
  final bool staged;

  /// The unified diff; null while `git diff` is still running, in which case
  /// the header is shown with an inline loading indicator below it.
  final String? text;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onBack;
  final ValueChanged<String> onInsert;

  /// Whether the underlying terminal session's resume link is currently
  /// reconnecting, surfaced as causal copy while `git diff` is loading.
  final bool linkReconnecting;

  /// Initial vertical scroll offset when restoring a floated diff viewer.
  final double initialScrollOffset;

  /// Initial queued inline comments (e.g. restored from a floating window).
  final List<TerminalInlineComment> initialComments;

  /// Optional initial inline comment draft to open immediately.
  final TerminalInlineCommentDraft? initialInlineDraft;

  /// Optional initial open state for the comments review tray.
  final bool initialCommentsTrayOpen;

  /// Invoked when the user sends queued inline comments to the terminal agent.
  /// Returns `true` on success so the viewer clears its queue.
  final FutureOr<bool> Function(String prompt, int commentCount)?
  onSendComments;

  /// Invoked whenever the queued inline comments change so a hosting route can
  /// keep a persisted floating window in sync.
  final ValueChanged<List<TerminalInlineComment>>? onCommentsChanged;

  /// Minimizes the diff viewer into a floating window, passing a snapshot of
  /// its current scroll position, loaded diff text, and queued comments.
  final ValueChanged<TerminalDiffViewerSnapshot>? onMinimize;

  @override
  State<TerminalDiffView> createState() => _TerminalDiffViewState();
}

class _TerminalDiffViewState extends State<TerminalDiffView> {
  late final ScrollController _scrollController = ScrollController(
    initialScrollOffset: widget.initialScrollOffset,
  );
  late final TerminalInlineCommentsController _commentsController;
  List<ParsedDiffLine> _parsedLines = const <ParsedDiffLine>[];
  int _maxOldNum = 1;
  int _maxNewNum = 1;
  double _maxBaseContentWidth = 0.0;
  List<DiffHighlightedLine>? _highlightedLines;
  int _highlightGeneration = 0;

  String get _displayPath {
    final override = widget.displayPath;
    return override != null && override.isNotEmpty ? override : widget.path;
  }

  void _handleCommentsControllerChanged() {
    if (mounted) {
      setState(() {});
    }
  }

  void _recomputeParsedDiff() {
    final parsed = widget.text != null
        ? parseUnifiedDiffLines(widget.text!)
        : const <ParsedDiffLine>[];
    var maxOld = 1;
    var maxNew = 1;
    var maxWidth = 0.0;
    for (final line in parsed) {
      final oldN = line.oldLineNumber;
      if (oldN != null && oldN > maxOld) {
        maxOld = oldN;
      }
      final newN = line.newLineNumber;
      if (newN != null && newN > maxNew) {
        maxNew = newN;
      }
      final w = estimateTerminalViewerLineWidth(line.rawLine, 8.2);
      if (w > maxWidth) {
        maxWidth = w;
      }
    }
    _parsedLines = parsed;
    _maxOldNum = maxOld;
    _maxNewNum = maxNew;
    _maxBaseContentWidth = maxWidth;
  }

  DiffHighlightLineKind _toHighlightKind(DiffLineKind kind) => switch (kind) {
    DiffLineKind.header => DiffHighlightLineKind.header,
    DiffLineKind.hunk => DiffHighlightLineKind.hunk,
    DiffLineKind.added => DiffHighlightLineKind.added,
    DiffLineKind.removed => DiffHighlightLineKind.removed,
    DiffLineKind.context => DiffHighlightLineKind.context,
  };

  void _rebuildDiffHighlights() {
    final generation = ++_highlightGeneration;
    if (_parsedLines.isEmpty) {
      _highlightedLines = const <DiffHighlightedLine>[];
      return;
    }
    final inputs = <DiffHighlightInputLine>[
      for (final line in _parsedLines)
        DiffHighlightInputLine(
          kind: _toHighlightKind(line.kind),
          rawLine: line.rawLine,
        ),
    ];
    final language =
        resolveCodeLanguage(widget.name) ?? resolveCodeLanguage(widget.path);
    if (inputs.length <= kSyncHighlightLineLimit) {
      _highlightedLines = highlightDiffLines(inputs, language);
      return;
    }
    _highlightedLines = null;
    unawaited(
      highlightDiffLinesAsync(inputs, language).then((result) {
        if (!mounted || generation != _highlightGeneration) {
          return;
        }
        setState(() => _highlightedLines = result);
      }),
    );
  }

  @override
  void initState() {
    super.initState();
    _commentsController = TerminalInlineCommentsController(
      initialComments: widget.initialComments,
      initialDraft: widget.initialInlineDraft,
      initialTrayOpen: widget.initialCommentsTrayOpen,
      onCommentsChanged: (comments) => widget.onCommentsChanged?.call(comments),
    );
    _commentsController.addListener(_handleCommentsControllerChanged);
    _recomputeParsedDiff();
    _rebuildDiffHighlights();
  }

  @override
  void didUpdateWidget(TerminalDiffView oldWidget) {
    super.didUpdateWidget(oldWidget);
    final textChanged = oldWidget.text != widget.text;
    final identityChanged =
        oldWidget.name != widget.name || oldWidget.path != widget.path;
    if (textChanged) {
      _recomputeParsedDiff();
      _rebuildDiffHighlights();
      if (widget.text != null) {
        WidgetsBinding.instance.addPostFrameCallback((_) {
          if (!mounted || !_scrollController.hasClients) {
            return;
          }
          final position = _scrollController.position;
          if (!position.hasContentDimensions) {
            return;
          }
          if (position.pixels > position.maxScrollExtent) {
            _scrollController.jumpTo(position.maxScrollExtent);
          }
        });
      }
    } else if (identityChanged) {
      _rebuildDiffHighlights();
    }
  }

  @override
  void dispose() {
    _commentsController.removeListener(_handleCommentsControllerChanged);
    _commentsController.dispose();
    _scrollController.dispose();
    super.dispose();
  }

  void _commitDraft({bool sendImmediately = false}) {
    final result = _commentsController.commitDraft(
      sendImmediately: sendImmediately,
    );
    final toSend = result.queuedPayloadToSend;
    if (toSend != null) {
      unawaited(_dispatchSendComments(toSend));
    }
  }

  void _sendQueuedComments() {
    final comments = _commentsController.comments;
    if (comments.isEmpty || _commentsController.sending) {
      return;
    }
    unawaited(_dispatchSendComments(comments));
  }

  Future<void> _dispatchSendComments(
    List<TerminalInlineComment> payload,
  ) async {
    final callback = widget.onSendComments;
    if (callback == null) {
      return;
    }
    await _commentsController.sendQueued(
      payload: payload,
      onSend: (items, summary) {
        final prompt = formatTerminalViewerCommentsPrompt(
          displayPath: _displayPath,
          comments: items,
          isDiff: true,
          staged: widget.staged,
          summary: summary,
        );
        return callback(prompt, items.length);
      },
    );
  }

  void _handleTapDiffLine(ParsedDiffLine line) {
    if (!line.isCommentable) {
      return;
    }
    if (line.kind == DiffLineKind.hunk) {
      _commentsController.openDraft(
        TerminalInlineCommentDraft(
          kind: TerminalInlineCommentKind.hunk,
          targetLabel: line.rawLine.trim(),
          anchor: _displayPath,
          diffLineIndex: line.rawIndex,
        ),
      );
      return;
    }
    final lineNumber = line.primaryLineNumber;
    final target = lineNumber != null
        ? '$_displayPath:L$lineNumber'
        : _displayPath;
    final raw = line.rawLine;
    final body =
        raw.isNotEmpty && (raw[0] == '+' || raw[0] == '-' || raw[0] == ' ')
        ? raw.substring(1).trim()
        : raw.trim();
    final snippet = switch (line.kind) {
      DiffLineKind.added => body.isEmpty ? '+' : '+ $body',
      DiffLineKind.removed => body.isEmpty ? '-' : '- $body',
      DiffLineKind.context || DiffLineKind.hunk || DiffLineKind.header => body,
    };
    _commentsController.openDraft(
      TerminalInlineCommentDraft(
        kind: TerminalInlineCommentKind.line,
        targetLabel: target,
        anchor: target,
        lineNumber: lineNumber,
        diffLineIndex: line.rawIndex,
        snippet: snippet,
      ),
    );
  }

  Map<int, int> _commentCountsByDiffIndex() {
    final counts = <int, int>{};
    for (final comment in _commentsController.comments) {
      final idx = comment.diffLineIndex;
      if (idx != null) {
        counts[idx] = (counts[idx] ?? 0) + 1;
      }
    }
    return counts;
  }

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final dark = brightness == Brightness.dark;
    final foreground = palette.foregroundFor(brightness);
    final text = widget.text;
    final comments = _commentsController.comments;
    final activeDraft = _commentsController.activeDraft;
    final showTray = _commentsController.showTray;

    return Material(
      color: palette.panelFor(brightness),
      child: SafeArea(
        child: Column(
          children: [
            Container(
              padding: const EdgeInsets.fromLTRB(4, 6, 4, 6),
              decoration: BoxDecoration(
                border: Border(
                  bottom: BorderSide(color: palette.hairlineFor(brightness)),
                ),
              ),
              child: Row(
                children: [
                  IconButton(
                    tooltip: 'Back',
                    color: foreground,
                    visualDensity: VisualDensity.compact,
                    icon: const Icon(Icons.arrow_back_rounded),
                    onPressed: widget.onBack,
                  ),
                  Expanded(
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Text(
                          widget.name,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            color: foreground,
                            fontWeight: FontWeight.w700,
                            fontSize: 14,
                          ),
                        ),
                        Text(
                          widget.subtitle,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            color: palette.mutedForegroundFor(brightness),
                            fontSize: 11,
                          ),
                        ),
                      ],
                    ),
                  ),
                  if (widget.onMinimize != null)
                    IconButton(
                      key: const ValueKey('terminal-diff-viewer-minimize'),
                      tooltip: 'Float window',
                      color: foreground,
                      visualDensity: VisualDensity.compact,
                      icon: const Icon(Icons.picture_in_picture_alt_rounded),
                      onPressed: () {
                        final offset = _scrollController.hasClients
                            ? _scrollController.offset
                            : widget.initialScrollOffset;
                        widget.onMinimize!(
                          TerminalDiffViewerSnapshot(
                            scrollOffset: offset,
                            cachedText: widget.text,
                            comments: comments,
                          ),
                        );
                      },
                    ),
                  IconButton(
                    tooltip: 'Insert path',
                    color: foreground,
                    visualDensity: VisualDensity.compact,
                    icon: const Icon(Icons.input_rounded),
                    onPressed: () => widget.onInsert(widget.path),
                  ),
                ],
              ),
            ),
            Expanded(
              child: Stack(
                fit: StackFit.expand,
                children: [
                  if (text == null)
                    TunnSurfaceOverlay(
                      key: const ValueKey('terminal-diff-loading'),
                      loading: true,
                      spinnerColor: palette.accentFor(brightness),
                      title: widget.linkReconnecting
                          ? 'Waiting for link to reconnect…'
                          : '',
                      titleStyle: TextStyle(
                        color: palette.mutedForegroundFor(brightness),
                        fontSize: 13,
                        fontWeight: FontWeight.w500,
                      ),
                    )
                  else
                    _diffBody(foreground),
                  if (comments.isNotEmpty && activeDraft == null && !showTray)
                    Positioned(
                      right: 14,
                      bottom: 16,
                      child: TerminalInlineCommentsTrayTrigger(
                        count: comments.length,
                        palette: palette,
                        brightness: brightness,
                        onPressed: _commentsController.openTray,
                        buttonKey: TerminalDiffView.commentsTrayTriggerKey,
                      ),
                    ),
                  if (showTray) ...[
                    Positioned.fill(
                      child: GestureDetector(
                        behavior: HitTestBehavior.opaque,
                        onTap: _commentsController.closeTray,
                        child: ColoredBox(
                          color: Colors.black.withValues(
                            alpha: dark ? 0.36 : 0.16,
                          ),
                        ),
                      ),
                    ),
                    Align(
                      alignment: Alignment.bottomCenter,
                      child: TerminalInlineCommentsReviewTray(
                        comments: comments,
                        palette: palette,
                        brightness: brightness,
                        sending: _commentsController.sending,
                        onCollapse: _commentsController.closeTray,
                        onRemoveComment: _commentsController.removeComment,
                        onEditComment: _commentsController.editComment,
                        onClearAll: _commentsController.clearAll,
                        onSendComments: _sendQueuedComments,
                        summaryController:
                            _commentsController.summaryController,
                        summaryFieldKey:
                            TerminalDiffView.commentsSummaryFieldKey,
                        trayKey: TerminalDiffView.commentsTrayKey,
                        sendButtonKey: TerminalDiffView.sendCommentsButtonKey,
                        clearAllKey: TerminalDiffView.clearCommentsButtonKey,
                        removeKeyFor: TerminalDiffView.commentRemoveKeyFor,
                        editKeyFor: TerminalDiffView.commentEditKeyFor,
                      ),
                    ),
                  ],
                  if (activeDraft != null) ...[
                    Positioned.fill(
                      child: GestureDetector(
                        behavior: HitTestBehavior.opaque,
                        onTap: _commentsController.cancelDraft,
                        child: ColoredBox(
                          color: Colors.black.withValues(
                            alpha: dark ? 0.34 : 0.14,
                          ),
                        ),
                      ),
                    ),
                    Align(
                      alignment: Alignment.bottomCenter,
                      child: Padding(
                        padding: EdgeInsets.fromLTRB(
                          14,
                          12,
                          14,
                          16 + MediaQuery.viewInsetsOf(context).bottom,
                        ),
                        child: TerminalInlineCommentPopover(
                          draft: activeDraft,
                          controller: _commentsController.commentController,
                          palette: palette,
                          brightness: brightness,
                          sending: _commentsController.sending,
                          onCancel: _commentsController.cancelDraft,
                          onSaveComment: _commitDraft,
                          onSendToAgent: () =>
                              _commitDraft(sendImmediately: true),
                          popoverKey: TerminalDiffView.inlineCommentPopoverKey,
                          inputKey: TerminalDiffView.inlineCommentInputKey,
                          submitKey: TerminalDiffView.inlineCommentSubmitKey,
                          sendButtonKey: TerminalDiffView.sendCommentsButtonKey,
                        ),
                      ),
                    ),
                  ],
                ],
              ),
            ),
          ],
        ),
      ),
    );
  }

  Widget _diffBody(Color foreground) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final dark = brightness == Brightness.dark;
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final success = palette.success;
    final danger = palette.dangerFor(brightness);
    final syntaxTheme = CodeSyntaxTheme.fromPalette(palette, brightness);
    final lines = _parsedLines;
    final highlighted = _highlightedLines;
    final countsByIndex = _commentCountsByDiffIndex();
    final textScale = MediaQuery.textScalerOf(context).scale(12) / 12;
    final hasComments = countsByIndex.isNotEmpty;
    final oldColWidth = math.max(
      22.0,
      _maxOldNum.toString().length * 7.5 * textScale + 4.0,
    );
    final newColWidth = math.max(
      22.0,
      _maxNewNum.toString().length * 7.5 * textScale + 4.0,
    );
    final badgeColWidth = hasComments ? 26.0 : 0.0;
    final signColWidth = math.max(14.0, 14.0 * textScale);
    final gutterWidth =
        badgeColWidth + oldColWidth + 6.0 + newColWidth + 6.0 + signColWidth;
    final maxContentWidth = _maxBaseContentWidth * textScale;
    final gutterNumStyle = terminalViewerMonoStyle(
      muted.withValues(alpha: 0.72),
      11,
      tabularFigures: true,
    );
    final codeBaseStyle = terminalViewerMonoStyle(foreground, 12);
    final addedIntralineBg = success.withValues(alpha: dark ? 0.34 : 0.28);
    final removedIntralineBg = danger.withValues(alpha: dark ? 0.34 : 0.28);

    return LayoutBuilder(
      builder: (context, constraints) {
        final totalWidth = math.max(
          constraints.maxWidth,
          gutterWidth + maxContentWidth + 44,
        );
        return SingleChildScrollView(
          scrollDirection: Axis.horizontal,
          child: SizedBox(
            width: totalWidth,
            height: constraints.maxHeight,
            child: ListView.builder(
              controller: _scrollController,
              padding: const EdgeInsets.only(bottom: 72),
              itemCount: lines.length,
              itemBuilder: (context, index) {
                final line = lines[index];
                final commentCount = countsByIndex[line.rawIndex] ?? 0;
                final baseColor = _diffLineColor(line.kind);
                final bgColor = commentCount > 0
                    ? Color.alphaBlend(
                        accent.withValues(alpha: 0.12),
                        baseColor ?? Colors.transparent,
                      )
                    : baseColor;
                final oldNumText = line.oldLineNumber?.toString() ?? '';
                final newNumText = line.newLineNumber?.toString() ?? '';

                final String signChar;
                final Color signColor;
                switch (line.kind) {
                  case DiffLineKind.added:
                    signChar = '+';
                    signColor = success;
                  case DiffLineKind.removed:
                    signChar = '-';
                    signColor = danger;
                  case DiffLineKind.context ||
                      DiffLineKind.hunk ||
                      DiffLineKind.header:
                    signChar = ' ';
                    signColor = muted;
                }

                final Widget contentWidget;
                if (line.kind == DiffLineKind.hunk) {
                  final parts = splitDiffHunkHeader(line.rawLine);
                  contentWidget = Text.rich(
                    TextSpan(
                      children: <InlineSpan>[
                        TextSpan(
                          text: parts.range,
                          style: terminalViewerMonoStyle(
                            accent.withValues(alpha: 0.90),
                            12,
                          ),
                        ),
                        if (parts.context.isNotEmpty)
                          TextSpan(
                            text: parts.context,
                            style: terminalViewerMonoStyle(
                              foreground,
                              12,
                              fontWeight: FontWeight.w500,
                            ),
                          ),
                      ],
                    ),
                    softWrap: false,
                  );
                } else if (line.kind == DiffLineKind.header) {
                  contentWidget = Text(
                    line.rawLine.isEmpty ? ' ' : line.rawLine,
                    softWrap: false,
                    style: terminalViewerMonoStyle(
                      muted.withValues(alpha: 0.78),
                      12,
                    ),
                  );
                } else if (highlighted != null && index < highlighted.length) {
                  final hl = highlighted[index];
                  final intralineBg = switch (line.kind) {
                    DiffLineKind.added => addedIntralineBg,
                    DiffLineKind.removed => removedIntralineBg,
                    _ => null,
                  };
                  contentWidget = Text.rich(
                    buildHighlightedDiffLineSpan(
                      segments: hl.segments,
                      intralineRanges: hl.intralineRanges,
                      theme: syntaxTheme,
                      baseStyle: codeBaseStyle,
                      intralineBackground: intralineBg,
                    ),
                    softWrap: false,
                  );
                } else {
                  final stripped = stripDiffLinePrefix(
                    line.rawLine,
                    _toHighlightKind(line.kind),
                  );
                  contentWidget = Text(
                    stripped.isEmpty ? ' ' : stripped,
                    softWrap: false,
                    style: codeBaseStyle,
                  );
                }

                final row = Container(
                  decoration: BoxDecoration(
                    color: bgColor,
                    border: commentCount > 0
                        ? Border(left: BorderSide(color: accent, width: 3))
                        : null,
                  ),
                  padding: EdgeInsets.fromLTRB(
                    commentCount > 0 ? 5 : 8,
                    1.5,
                    10,
                    1.5,
                  ),
                  child: Row(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      if (hasComments)
                        SizedBox(
                          width: badgeColWidth,
                          child: Align(
                            alignment: Alignment.centerRight,
                            child: commentCount > 0
                                ? Padding(
                                    padding: const EdgeInsets.only(right: 4),
                                    child: TerminalInlineLineCommentBadge(
                                      key:
                                          TerminalDiffView.diffLineCommentIndicatorKeyFor(
                                            line.rawIndex,
                                          ),
                                      count: commentCount,
                                      accent: accent,
                                      onAccent: palette.onAccentFor(brightness),
                                    ),
                                  )
                                : const SizedBox.shrink(),
                          ),
                        ),
                      SizedBox(
                        width: oldColWidth,
                        child: Text(
                          oldNumText,
                          textAlign: TextAlign.right,
                          style: gutterNumStyle,
                        ),
                      ),
                      const SizedBox(width: 6),
                      SizedBox(
                        width: newColWidth,
                        child: Text(
                          newNumText,
                          textAlign: TextAlign.right,
                          style: gutterNumStyle,
                        ),
                      ),
                      const SizedBox(width: 6),
                      SizedBox(
                        width: signColWidth,
                        child: Text(
                          signChar,
                          textAlign: TextAlign.center,
                          style: terminalViewerMonoStyle(
                            signColor,
                            12,
                            fontWeight: FontWeight.w600,
                          ),
                        ),
                      ),
                      const SizedBox(width: 4),
                      Expanded(child: contentWidget),
                    ],
                  ),
                );

                if (!line.isCommentable) {
                  return row;
                }
                return GestureDetector(
                  key: TerminalDiffView.diffLineKeyFor(line.rawIndex),
                  behavior: HitTestBehavior.opaque,
                  onTap: () => _handleTapDiffLine(line),
                  child: row,
                );
              },
            ),
          ),
        );
      },
    );
  }

  Color? _diffLineColor(DiffLineKind kind) {
    final dark = widget.brightness == Brightness.dark;
    return switch (kind) {
      DiffLineKind.added => widget.palette.success.withValues(
        alpha: dark ? 0.14 : 0.12,
      ),
      DiffLineKind.removed =>
        widget.palette
            .dangerFor(widget.brightness)
            .withValues(alpha: dark ? 0.14 : 0.12),
      DiffLineKind.hunk =>
        widget.palette
            .accentFor(widget.brightness)
            .withValues(alpha: dark ? 0.12 : 0.10),
      DiffLineKind.header || DiffLineKind.context => null,
    };
  }
}
