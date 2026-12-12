import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/markdown/tunn_markdown.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_inline_comments_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_code_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer_parts.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_inline_comments.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_video_player.dart';

export 'package:tunn_app/features/terminal/presentation/widgets/terminal_diff_view.dart'
    show TerminalDiffView, TerminalDiffViewerSnapshot;

/// Files larger than this are not previewed at all (for text and images).
const int previewMaxBytes = 16 << 20;

/// Videos up to this size auto-download immediately when opened.
const int videoAutoPreviewMaxBytes = 16 << 20;

/// Videos up to this size can be manually downloaded and previewed.
const int videoManualPreviewMaxBytes = 100 << 20;

/// Head bytes sniffed to tell text from binary.
const int binarySniffBytes = 8192;

/// Text past this is cut; a bigger file would crawl the renderer.
const int textMaxBytes = 1 << 20;

/// What a file's name says it is: a document to render, an image to show, a
/// video to play, or plain text.
enum TerminalFileKind { markdown, image, video, text }

const Set<String> _markdownExtensions = {'md', 'markdown', 'mdx'};
const Set<String> _imageExtensions = {'png', 'jpg', 'jpeg', 'gif', 'webp'};
const Set<String> _videoExtensions = {'mp4', 'mov', 'm4v', 'webm'};

String _extensionOf(String name) {
  final dot = name.lastIndexOf('.');
  return dot > 0 ? name.substring(dot + 1).toLowerCase() : '';
}

TerminalFileKind terminalFileKind(String name) {
  final ext = _extensionOf(name);
  if (_markdownExtensions.contains(ext)) {
    return TerminalFileKind.markdown;
  }
  if (_imageExtensions.contains(ext)) {
    return TerminalFileKind.image;
  }
  if (_videoExtensions.contains(ext)) {
    return TerminalFileKind.video;
  }
  return TerminalFileKind.text;
}

String imageMimeType(String name) => switch (_extensionOf(name)) {
  'png' => 'image/png',
  'jpg' || 'jpeg' => 'image/jpeg',
  'gif' => 'image/gif',
  'webp' => 'image/webp',
  _ => 'application/octet-stream',
};

/// Text unless a NUL byte shows up early on.
bool looksBinary(Uint8List bytes) {
  final n = bytes.length < binarySniffBytes ? bytes.length : binarySniffBytes;
  for (var i = 0; i < n; i++) {
    if (bytes[i] == 0) {
      return true;
    }
  }
  return false;
}

/// Snapshot of a [TerminalFileViewer]'s reading position, loaded content, and
/// queued inline comments, captured when minimizing the viewer to an
/// edge-docked floating window.
@immutable
class TerminalFileViewerSnapshot {
  const TerminalFileViewerSnapshot({
    required this.scrollOffset,
    required this.showSource,
    this.cachedText,
    this.cachedImageBytes,
    this.cachedVideoPath,
    this.cachedTruncated = false,
    this.cachedSize = 0,
    this.comments = const <TerminalInlineComment>[],
  });

  final double scrollOffset;
  final bool showSource;
  final String? cachedText;
  final Uint8List? cachedImageBytes;
  final String? cachedVideoPath;
  final bool cachedTruncated;
  final int cachedSize;
  final List<TerminalInlineComment> comments;
}

/// Builder override for rendering a downloaded video file in
/// [TerminalFileViewer], primarily for tests and golden checks.
typedef TerminalVideoPlayerBuilder =
    Widget Function(
      BuildContext context,
      String filePath,
      AppPalette palette,
      Brightness brightness,
    );

/// One file from the node: Markdown rendered with a source toggle, images in
/// a pinch-zoom viewer, videos with a playback bar, code and text with line
/// numbers, and inline comments that batch-send to the active terminal agent.
class TerminalFileViewer extends StatefulWidget {
  const TerminalFileViewer({
    required this.sftp,
    required this.path,
    required this.name,
    required this.subtitle,
    required this.palette,
    required this.brightness,
    required this.onBack,
    required this.onInsert,
    this.displayPath,
    this.onOpenLink,
    this.linkReconnecting = false,
    this.initialScrollOffset = 0,
    this.initialShowSource = false,
    this.initialText,
    this.initialImageBytes,
    this.initialVideoPath,
    this.initialTruncated = false,
    this.initialSize = 0,
    this.initialComments = const <TerminalInlineComment>[],
    this.initialInlineDraft,
    this.initialCommentsTrayOpen = false,
    this.onSendComments,
    this.onCommentsChanged,
    this.onMinimize,
    this.videoPlayerBuilder,
    super.key,
  });

  static const Key commentsTrayTriggerKey = Key(
    'terminal_file_viewer_comments_tray_trigger',
  );
  static const Key commentsTrayKey = Key('terminal_file_viewer_comments_tray');
  static const Key inlineCommentPopoverKey = Key(
    'terminal_file_viewer_inline_comment_popover',
  );
  static const Key inlineCommentInputKey = Key(
    'terminal_file_viewer_inline_comment_input',
  );
  static const Key inlineCommentSubmitKey = Key(
    'terminal_file_viewer_inline_comment_submit',
  );
  static const Key sendCommentsButtonKey = Key(
    'terminal_file_viewer_send_comments',
  );
  static const Key clearCommentsButtonKey = Key(
    'terminal_file_viewer_clear_comments',
  );
  static const Key commentsSummaryFieldKey = Key(
    'terminal_file_viewer_comments_summary',
  );

  static Key codeLineGutterKeyFor(int lineNumber) =>
      TerminalCodeView.lineGutterKeyFor(lineNumber);

  static Key codeLineCommentIndicatorKeyFor(int lineNumber) =>
      TerminalCodeView.lineCommentIndicatorKeyFor(lineNumber);

  static Key commentRemoveKeyFor(String id) =>
      Key('terminal_file_viewer_comment_remove_$id');

  static Key commentEditKeyFor(String id) =>
      Key('terminal_file_viewer_comment_edit_$id');

  final SftpSession? sftp;
  final String path;

  /// Shortened path used in inline comment anchors and agent prompts; falls
  /// back to [path] when omitted.
  final String? displayPath;

  /// The file's name, shown as the title.
  final String name;

  /// The file's folder, already shortened for display.
  final String subtitle;

  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onBack;
  final ValueChanged<String> onInsert;

  /// Opens a link tapped in a rendered document; null leaves links inert.
  final ValueChanged<String>? onOpenLink;

  /// Whether the underlying terminal session's resume link is currently
  /// reconnecting, surfaced as causal copy while the file is loading.
  final bool linkReconnecting;

  /// Initial vertical scroll offset when restoring a floated viewer.
  final double initialScrollOffset;

  /// Initial Markdown source-mode toggle when restoring a floated viewer.
  final bool initialShowSource;

  /// Cached text content for instant restore while refreshing in background.
  final String? initialText;

  /// Cached image bytes for instant restore while refreshing in background.
  final Uint8List? initialImageBytes;

  /// Cached local video file path for instant restore from a floating window.
  final String? initialVideoPath;

  /// Whether [initialText] was truncated at [textMaxBytes].
  final bool initialTruncated;

  /// Byte size associated with [initialText], [initialImageBytes], or
  /// [initialVideoPath].
  final int initialSize;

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

  /// Minimizes the viewer into a floating window, passing a snapshot of its
  /// current scroll position, mode, loaded content, and queued comments.
  final ValueChanged<TerminalFileViewerSnapshot>? onMinimize;

  /// Optional builder for the video player body; defaults to
  /// [TerminalVideoPlayer].
  final TerminalVideoPlayerBuilder? videoPlayerBuilder;

  @override
  State<TerminalFileViewer> createState() => _TerminalFileViewerState();
}

enum _ViewerPhase {
  loading,
  error,
  large,
  binary,
  image,
  videoConfirm,
  videoDownloading,
  video,
  text,
}

class _TerminalFileViewerState extends State<TerminalFileViewer> {
  static int _videoTempFileSeq = 0;

  late final ScrollController _scrollController = ScrollController(
    initialScrollOffset: widget.initialScrollOffset,
  );
  late final TerminalInlineCommentsController _commentsController;
  _ViewerPhase _phase = _ViewerPhase.loading;
  String? _error;
  Uint8List? _imageBytes;
  String? _videoPath;
  bool _ownsVideoFile = false;
  int _videoBytesRead = 0;
  int? _videoTotalBytes;
  bool _videoWasCancelled = false;
  bool _minimizedToFloat = false;
  String? _text;
  bool _truncated = false;
  int _size = 0;
  bool _showSource = false;
  bool _copied = false;
  String _selectedText = '';

  TerminalFileKind get _kind => terminalFileKind(widget.name);

  String get _displayPath {
    final override = widget.displayPath;
    return override != null && override.isNotEmpty ? override : widget.path;
  }

  void _handleCommentsControllerChanged() {
    if (mounted) {
      setState(() {});
    }
  }

  @override
  void initState() {
    super.initState();
    _showSource = widget.initialShowSource;
    _commentsController = TerminalInlineCommentsController(
      initialComments: widget.initialComments,
      initialDraft: widget.initialInlineDraft,
      initialTrayOpen: widget.initialCommentsTrayOpen,
      onCommentsChanged: (comments) => widget.onCommentsChanged?.call(comments),
    );
    _commentsController.addListener(_handleCommentsControllerChanged);

    if (_kind == TerminalFileKind.video &&
        widget.initialVideoPath != null &&
        File(widget.initialVideoPath!).existsSync()) {
      _phase = _ViewerPhase.video;
      _videoPath = widget.initialVideoPath;
      _ownsVideoFile = false;
      _size = widget.initialSize;
    } else if (_kind == TerminalFileKind.image &&
        widget.initialImageBytes != null) {
      _phase = _ViewerPhase.image;
      _imageBytes = widget.initialImageBytes;
      _size = widget.initialSize;
      if (widget.sftp != null) {
        unawaited(_load(silent: true));
      }
    } else if (widget.initialText != null) {
      _phase = _ViewerPhase.text;
      _text = widget.initialText;
      _truncated = widget.initialTruncated;
      _size = widget.initialSize;
      if (widget.sftp != null) {
        unawaited(_load(silent: true));
      }
    } else if (widget.sftp != null) {
      unawaited(_load(silent: false));
    }
  }

  @override
  void didUpdateWidget(TerminalFileViewer oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.path != widget.path) {
      _loadGeneration++;
      if (_ownsVideoFile && !_minimizedToFloat) {
        _deleteTempVideoFile(_videoPath);
      }
      _videoPath = null;
      _ownsVideoFile = false;
      _videoBytesRead = 0;
      _videoTotalBytes = null;
      _videoWasCancelled = false;
      _minimizedToFloat = false;
      _showSource = widget.initialShowSource;
      _selectedText = '';
      _commentsController.reset(
        initialComments: widget.initialComments,
        initialDraft: widget.initialInlineDraft,
        initialTrayOpen: widget.initialCommentsTrayOpen,
        notify: false,
      );
      if (_scrollController.hasClients) {
        _scrollController.jumpTo(0);
      }
      if (widget.sftp != null) {
        unawaited(_load(silent: false));
      }
    } else if (oldWidget.sftp != widget.sftp && widget.sftp != null) {
      if (_phase == _ViewerPhase.video) {
        return;
      }
      final hasCached =
          _phase == _ViewerPhase.text || _phase == _ViewerPhase.image;
      unawaited(_load(silent: hasCached));
    }
  }

  @override
  void dispose() {
    _loadGeneration++;
    if (_ownsVideoFile && !_minimizedToFloat) {
      _deleteTempVideoFile(_videoPath);
    }
    _commentsController.removeListener(_handleCommentsControllerChanged);
    _commentsController.dispose();
    _scrollController.dispose();
    super.dispose();
  }

  String _createVideoTempPath(String fileName) {
    final ext = _extensionOf(fileName);
    final suffix = ext.isNotEmpty ? '.$ext' : '';
    final dir = '${Directory.systemTemp.path}/tunn_video_preview';
    final id =
        '${DateTime.now().microsecondsSinceEpoch}_${++_videoTempFileSeq}';
    return '$dir/preview_$id$suffix';
  }

  void _deleteTempVideoFile(String? path) {
    if (path == null || path.isEmpty) {
      return;
    }
    try {
      final file = File(path);
      if (file.existsSync()) {
        file.deleteSync();
      }
    } catch (_) {
      // Best-effort temp cleanup.
    }
  }

  void _clampScrollAfterRefresh() {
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

  int _loadGeneration = 0;

  Future<void> _load({required bool silent}) async {
    final sftp = widget.sftp;
    if (sftp == null) {
      return;
    }
    final path = widget.path;
    final generation = ++_loadGeneration;
    if (!silent) {
      setState(() {
        _phase = _ViewerPhase.loading;
        _error = null;
        _imageBytes = null;
        _text = null;
        _truncated = false;
        _size = 0;
      });
    }
    try {
      final size = await _remoteSize(sftp, path);
      if (!mounted || generation != _loadGeneration || widget.path != path) {
        return;
      }
      if (_kind == TerminalFileKind.video) {
        if (size != null && size > videoManualPreviewMaxBytes) {
          setState(() {
            _phase = _ViewerPhase.large;
            _text = null;
            _imageBytes = null;
            _truncated = false;
            _size = size;
          });
          return;
        }
        if (size != null && size > videoAutoPreviewMaxBytes) {
          setState(() {
            _phase = _ViewerPhase.videoConfirm;
            _text = null;
            _imageBytes = null;
            _truncated = false;
            _size = size;
            _videoTotalBytes = size;
            _videoBytesRead = 0;
            _videoWasCancelled = false;
          });
          return;
        }
        await _downloadVideo(
          sftp: sftp,
          path: path,
          expectedSize: size,
          generation: generation,
        );
        return;
      }
      if (size != null && size > previewMaxBytes) {
        setState(() {
          _phase = _ViewerPhase.large;
          _text = null;
          _imageBytes = null;
          _truncated = false;
          _size = size;
        });
        return;
      }
      final data = await sftp.read(path);
      if (!mounted || generation != _loadGeneration || widget.path != path) {
        return;
      }
      if (data.length > previewMaxBytes) {
        setState(() {
          _phase = _ViewerPhase.large;
          _text = null;
          _imageBytes = null;
          _truncated = false;
          _size = data.length;
        });
        return;
      }
      if (_kind == TerminalFileKind.image) {
        setState(() {
          _phase = _ViewerPhase.image;
          _imageBytes = data;
          _text = null;
          _truncated = false;
          _size = data.length;
        });
        if (silent) {
          _clampScrollAfterRefresh();
        }
        return;
      }
      if (looksBinary(data)) {
        setState(() {
          _phase = _ViewerPhase.binary;
          _text = null;
          _imageBytes = null;
          _truncated = false;
          _size = data.length;
        });
        return;
      }
      final cut = data.length > textMaxBytes;
      final text = utf8.decode(
        cut ? data.sublist(0, textMaxBytes) : data,
        allowMalformed: true,
      );
      setState(() {
        _phase = _ViewerPhase.text;
        _text = text;
        _imageBytes = null;
        _truncated = cut;
        _size = data.length;
      });
      if (silent) {
        _clampScrollAfterRefresh();
      }
    } catch (error) {
      if (!mounted || generation != _loadGeneration || widget.path != path) {
        return;
      }
      if (silent) {
        // Keep the already-rendered cached content visible on silent refresh
        // failure.
        return;
      }
      setState(() {
        _phase = _ViewerPhase.error;
        _error = '$error';
      });
    }
  }

  void _startManualVideoDownload() {
    final sftp = widget.sftp;
    if (sftp == null) {
      return;
    }
    final generation = ++_loadGeneration;
    final expectedSize = _size > 0 ? _size : _videoTotalBytes;
    unawaited(
      _downloadVideo(
        sftp: sftp,
        path: widget.path,
        expectedSize: expectedSize,
        generation: generation,
      ),
    );
  }

  void _cancelVideoDownload() {
    _loadGeneration++;
    setState(() {
      _phase = _ViewerPhase.videoConfirm;
      _videoWasCancelled = true;
      _videoBytesRead = 0;
    });
  }

  Future<void> _downloadVideo({
    required SftpSession sftp,
    required String path,
    required int? expectedSize,
    required int generation,
  }) async {
    final localPath = _createVideoTempPath(widget.name);
    setState(() {
      _phase = _ViewerPhase.videoDownloading;
      _error = null;
      _videoBytesRead = 0;
      _videoTotalBytes = expectedSize;
      _videoWasCancelled = false;
    });
    try {
      final progressWatch = Stopwatch()..start();
      var reportedFirst = false;
      var lastProgressMs = 0;
      final bytesWritten = await sftp.readToFile(
        path,
        localPath,
        maxBytes: videoManualPreviewMaxBytes,
        onProgress: (bytesRead, total) {
          if (!mounted || generation != _loadGeneration || widget.path != path) {
            return;
          }
          final nowMs = progressWatch.elapsedMilliseconds;
          final isDone = total != null && total > 0 && bytesRead >= total;
          if (reportedFirst && !isDone && nowMs - lastProgressMs < 80) {
            return;
          }
          reportedFirst = true;
          lastProgressMs = nowMs;
          setState(() {
            _videoBytesRead = bytesRead;
            if (total != null && total > 0) {
              _videoTotalBytes = total;
            }
          });
        },
        isCancelled: () =>
            !mounted || generation != _loadGeneration || widget.path != path,
      );
      if (!mounted || generation != _loadGeneration || widget.path != path) {
        _deleteTempVideoFile(localPath);
        return;
      }
      final previousPath = _videoPath;
      if (_ownsVideoFile && previousPath != null && previousPath != localPath) {
        _deleteTempVideoFile(previousPath);
      }
      setState(() {
        _phase = _ViewerPhase.video;
        _videoPath = localPath;
        _ownsVideoFile = true;
        _size = bytesWritten;
        _videoBytesRead = bytesWritten;
        _videoTotalBytes = bytesWritten;
      });
    } on SftpDownloadCancelledException {
      _deleteTempVideoFile(localPath);
      if (!mounted || generation != _loadGeneration || widget.path != path) {
        return;
      }
      setState(() {
        _phase = _ViewerPhase.videoConfirm;
        _videoWasCancelled = true;
        _videoBytesRead = 0;
      });
    } on SftpFileTooLargeException catch (error) {
      _deleteTempVideoFile(localPath);
      if (!mounted || generation != _loadGeneration || widget.path != path) {
        return;
      }
      setState(() {
        _phase = _ViewerPhase.large;
        _text = null;
        _imageBytes = null;
        _truncated = false;
        _size = error.bytesRead;
      });
    } catch (error) {
      _deleteTempVideoFile(localPath);
      if (!mounted || generation != _loadGeneration || widget.path != path) {
        return;
      }
      setState(() {
        _phase = _ViewerPhase.error;
        _error = '$error';
      });
    }
  }

  Future<void> _copy(String text) async {
    await Clipboard.setData(ClipboardData(text: text));
    if (!mounted) {
      return;
    }
    setState(() => _copied = true);
    showTunnToast(context, 'Copied contents');
    Future<void>.delayed(const Duration(milliseconds: 1500), () {
      if (mounted) {
        setState(() => _copied = false);
      }
    });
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
          summary: summary,
        );
        return callback(prompt, items.length);
      },
    );
  }

  void _openCodeLineDraft(int lineNumber, String lineText) {
    final target = '$_displayPath:L$lineNumber';
    _commentsController.openDraft(
      TerminalInlineCommentDraft(
        kind: TerminalInlineCommentKind.line,
        targetLabel: target,
        anchor: target,
        lineNumber: lineNumber,
        snippet: lineText.trim(),
      ),
    );
  }

  Widget _buildSelectionContextMenu(
    BuildContext context,
    SelectableRegionState selectableRegionState, {
    required bool isMarkdown,
  }) {
    final items = List<ContextMenuButtonItem>.of(
      selectableRegionState.contextMenuButtonItems,
    );
    final selected = _selectedText.trim();
    if (selected.isNotEmpty) {
      items.insert(
        0,
        ContextMenuButtonItem(
          label: 'Comment',
          onPressed: () {
            final quote = _selectedText.trim();
            selectableRegionState.hideToolbar();
            selectableRegionState.clearSelection();
            _selectedText = '';
            if (quote.isEmpty) {
              return;
            }
            if (isMarkdown) {
              final heading = findMarkdownHeadingForSelection(
                _text ?? '',
                quote,
              );
              _commentsController.openDraft(
                TerminalInlineCommentDraft(
                  kind: TerminalInlineCommentKind.quote,
                  targetLabel: compactTerminalInlineDraftLabel(quote),
                  anchor: heading ?? _displayPath,
                  snippet: quote,
                ),
              );
            } else {
              final lineNumber = findCodeLineNumberForSelection(
                _text ?? '',
                quote,
              );
              if (lineNumber != null) {
                final target = '$_displayPath:L$lineNumber';
                _commentsController.openDraft(
                  TerminalInlineCommentDraft(
                    kind: TerminalInlineCommentKind.line,
                    targetLabel: target,
                    anchor: target,
                    lineNumber: lineNumber,
                    snippet: quote,
                  ),
                );
              } else {
                _commentsController.openDraft(
                  TerminalInlineCommentDraft(
                    kind: TerminalInlineCommentKind.quote,
                    targetLabel: compactTerminalInlineDraftLabel(quote),
                    anchor: _displayPath,
                    snippet: quote,
                  ),
                );
              }
            }
          },
        ),
      );
    }
    return AdaptiveTextSelectionToolbar.buttonItems(
      anchors: selectableRegionState.contextMenuAnchors,
      buttonItems: items,
    );
  }

  Map<int, int> _commentCountsByCodeLine() {
    final counts = <int, int>{};
    for (final comment in _commentsController.comments) {
      final lineNumber = comment.lineNumber;
      if (lineNumber != null) {
        counts[lineNumber] = (counts[lineNumber] ?? 0) + 1;
      }
    }
    return counts;
  }

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final dark = brightness == Brightness.dark;
    final text = _text;
    final rendered =
        _kind == TerminalFileKind.markdown && !_showSource && text != null;
    final isCodeBody = _phase == _ViewerPhase.text && !rendered;
    final comments = _commentsController.comments;
    final activeDraft = _commentsController.activeDraft;
    final showTray = _commentsController.showTray;

    return Material(
      color: palette.panelFor(brightness),
      child: SafeArea(
        child: Column(
          children: [
            _viewerHeader(context, text != null),
            Expanded(
              child: Stack(
                fit: StackFit.expand,
                children: [
                  if (_phase == _ViewerPhase.loading)
                    TunnSurfaceOverlay(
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
                  else if (isCodeBody)
                    TerminalCodeView(
                      text: text ?? '',
                      fileName: widget.name,
                      filePath: widget.path,
                      truncated: _truncated,
                      scrollController: _scrollController,
                      palette: palette,
                      brightness: brightness,
                      commentCountsByLine: _commentCountsByCodeLine(),
                      onTapLineNumber: _openCodeLineDraft,
                      onSelectionChanged: (selected) =>
                          _selectedText = selected,
                      contextMenuBuilder: (ctx, state) =>
                          _buildSelectionContextMenu(
                            ctx,
                            state,
                            isMarkdown: false,
                          ),
                    )
                  else if (_phase == _ViewerPhase.video && _videoPath != null)
                    widget.videoPlayerBuilder != null
                        ? widget.videoPlayerBuilder!(
                            context,
                            _videoPath!,
                            palette,
                            brightness,
                          )
                        : TerminalVideoPlayer(
                            filePath: _videoPath!,
                            title: widget.name,
                            palette: palette,
                            brightness: brightness,
                          )
                  else if (_phase == _ViewerPhase.videoConfirm ||
                      _phase == _ViewerPhase.videoDownloading)
                    Center(
                      child: SingleChildScrollView(
                        padding: const EdgeInsets.all(24),
                        child: _viewerBody(context, rendered: rendered),
                      ),
                    )
                  else
                    SingleChildScrollView(
                      controller: _scrollController,
                      child: _viewerBody(context, rendered: rendered),
                    ),
                  if (comments.isNotEmpty && activeDraft == null && !showTray)
                    Positioned(
                      right: 14,
                      bottom: 16,
                      child: TerminalInlineCommentsTrayTrigger(
                        count: comments.length,
                        palette: palette,
                        brightness: brightness,
                        onPressed: _commentsController.openTray,
                        buttonKey: TerminalFileViewer.commentsTrayTriggerKey,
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
                            TerminalFileViewer.commentsSummaryFieldKey,
                        trayKey: TerminalFileViewer.commentsTrayKey,
                        sendButtonKey: TerminalFileViewer.sendCommentsButtonKey,
                        clearAllKey: TerminalFileViewer.clearCommentsButtonKey,
                        removeKeyFor: TerminalFileViewer.commentRemoveKeyFor,
                        editKeyFor: TerminalFileViewer.commentEditKeyFor,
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
                          popoverKey:
                              TerminalFileViewer.inlineCommentPopoverKey,
                          inputKey: TerminalFileViewer.inlineCommentInputKey,
                          submitKey: TerminalFileViewer.inlineCommentSubmitKey,
                          sendButtonKey:
                              TerminalFileViewer.sendCommentsButtonKey,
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

  Widget _viewerHeader(BuildContext context, bool hasText) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    return Container(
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
          if (_kind == TerminalFileKind.markdown && hasText)
            IconButton(
              tooltip: _showSource ? 'Preview' : 'Source',
              color: foreground,
              visualDensity: VisualDensity.compact,
              icon: Icon(
                _showSource ? Icons.menu_book_rounded : Icons.code_rounded,
              ),
              onPressed: () => setState(() => _showSource = !_showSource),
            ),
          if (hasText)
            IconButton(
              tooltip: 'Copy contents',
              color: foreground,
              visualDensity: VisualDensity.compact,
              icon: Icon(_copied ? Icons.check_rounded : Icons.copy_rounded),
              onPressed: () => _copy(_text!),
            ),
          if (widget.onMinimize != null)
            IconButton(
              key: const ValueKey('terminal-file-viewer-minimize'),
              tooltip: 'Float window',
              color: foreground,
              visualDensity: VisualDensity.compact,
              icon: const Icon(Icons.picture_in_picture_alt_rounded),
              onPressed: () {
                _minimizedToFloat = true;
                final offset = _scrollController.hasClients
                    ? _scrollController.offset
                    : widget.initialScrollOffset;
                widget.onMinimize!(
                  TerminalFileViewerSnapshot(
                    scrollOffset: offset,
                    showSource: _showSource,
                    cachedText: _text,
                    cachedImageBytes: _imageBytes,
                    cachedVideoPath: _videoPath,
                    cachedTruncated: _truncated,
                    cachedSize: _size,
                    comments: _commentsController.comments,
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
    );
  }

  Widget _viewerBody(BuildContext context, {required bool rendered}) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    switch (_phase) {
      case _ViewerPhase.loading:
        return const SizedBox.shrink();
      case _ViewerPhase.error:
        return TerminalViewerNotice(
          palette: palette,
          brightness: brightness,
          message: _error ?? 'Could not open the file',
        );
      case _ViewerPhase.large:
        return TerminalViewerNotice(
          palette: palette,
          brightness: brightness,
          message: 'File too large to preview',
          detail: humanReadableFileSize(_size),
        );
      case _ViewerPhase.binary:
        return TerminalViewerNotice(
          palette: palette,
          brightness: brightness,
          message: 'Binary file',
          detail: humanReadableFileSize(_size),
        );
      case _ViewerPhase.image:
        return Padding(
          padding: const EdgeInsets.all(12),
          child: InteractiveViewer(
            maxScale: 6,
            child: Image.memory(
              _imageBytes!,
              fit: BoxFit.contain,
              errorBuilder: (context, _, _) => TerminalViewerNotice(
                palette: palette,
                brightness: brightness,
                message: 'Could not decode the image',
              ),
            ),
          ),
        );
      case _ViewerPhase.videoConfirm:
        return TerminalVideoConfirmCard(
          palette: palette,
          brightness: brightness,
          sizeBytes: _size > 0 ? _size : _videoTotalBytes,
          wasCancelled: _videoWasCancelled,
          onDownload: _startManualVideoDownload,
        );
      case _ViewerPhase.videoDownloading:
        return TerminalVideoDownloadingCard(
          palette: palette,
          brightness: brightness,
          bytesRead: _videoBytesRead,
          totalBytes: _videoTotalBytes,
          onCancel: _cancelVideoDownload,
        );
      case _ViewerPhase.video:
        return const SizedBox.shrink();
      case _ViewerPhase.text:
        final text = _text ?? '';
        return Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            if (rendered)
              SelectionArea(
                onSelectionChanged: (content) {
                  _selectedText = content?.plainText ?? '';
                },
                contextMenuBuilder: (ctx, state) =>
                    _buildSelectionContextMenu(ctx, state, isMarkdown: true),
                child: TunnMarkdown(
                  data: text,
                  palette: palette,
                  brightness: brightness,
                  fontSize: 14,
                  selectable: true,
                  onOpenLink: widget.onOpenLink,
                  padding: const EdgeInsets.fromLTRB(16, 12, 16, 72),
                ),
              ),
            if (_truncated)
              Padding(
                padding: const EdgeInsets.fromLTRB(12, 8, 12, 12),
                child: Text(
                  'Showing first 1 MB',
                  style: TextStyle(
                    color: palette.mutedForegroundFor(brightness),
                    fontSize: 11,
                  ),
                ),
              ),
          ],
        );
    }
  }
}

/// Looks up one file's size from its parent listing (falling back to `stat`),
/// so an oversized file is refused or confirmed before it is downloaded. Null
/// when the size cannot be read.
Future<int?> _remoteSize(SftpSession sftp, String path) async {
  final slash = path.lastIndexOf('/');
  if (slash >= 0) {
    final parent = slash == 0 ? '/' : path.substring(0, slash);
    final name = path.substring(slash + 1);
    try {
      final entries = await sftp.list(parent);
      for (final entry in entries) {
        if (entry.name == name && entry.size != null) {
          return entry.size;
        }
      }
    } catch (_) {
      // The parent may not be listable; fall back to stat.
    }
  }
  try {
    return (await sftp.stat(path))?.size;
  } catch (_) {
    return null;
  }
}
