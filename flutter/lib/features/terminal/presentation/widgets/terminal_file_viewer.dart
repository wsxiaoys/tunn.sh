import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/code/code_syntax_highlighter.dart';
import 'package:tunn_app/core/presentation/code/diff_highlight.dart';
import 'package:tunn_app/core/presentation/markdown/tunn_markdown.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_inline_comments.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_video_player.dart';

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

String _compactDraftLabel(String raw, {int maxChars = 64}) {
  final collapsed = raw.replaceAll(RegExp(r'\s+'), ' ').trim();
  if (collapsed.length <= maxChars) {
    return collapsed;
  }
  return '${collapsed.substring(0, maxChars)}…';
}

double _estimateLineWidth(String line, double charWidth) {
  var units = 0;
  for (var i = 0; i < line.length; i++) {
    final codeUnit = line.codeUnitAt(i);
    if (codeUnit == 0x09) {
      units += 4;
    } else if (codeUnit > 0x7F) {
      units += 2;
    } else {
      units += 1;
    }
  }
  return units * charWidth;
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
      Key('terminal_file_viewer_code_line_$lineNumber');

  static Key codeLineCommentIndicatorKeyFor(int lineNumber) =>
      Key('terminal_file_viewer_code_line_indicator_$lineNumber');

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

  late List<TerminalInlineComment> _comments;
  int _nextCommentSeq = 1;
  TerminalInlineCommentDraft? _activeDraft;
  bool _commentsTrayOpen = false;
  bool _sendingComments = false;
  late final TextEditingController _commentController;
  final TextEditingController _summaryController = TextEditingController();
  String _selectedText = '';

  TerminalFileKind get _kind => terminalFileKind(widget.name);

  String get _displayPath {
    final override = widget.displayPath;
    return override != null && override.isNotEmpty ? override : widget.path;
  }

  @override
  void initState() {
    super.initState();
    _showSource = widget.initialShowSource;
    _comments = List<TerminalInlineComment>.of(widget.initialComments);
    _nextCommentSeq = nextTerminalInlineCommentSeq(_comments.map((c) => c.id));
    _activeDraft = widget.initialInlineDraft;
    _commentsTrayOpen = widget.initialCommentsTrayOpen && _comments.isNotEmpty;
    _commentController = TextEditingController(
      text: widget.initialInlineDraft?.initialText ?? '',
    );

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
      _comments = List<TerminalInlineComment>.of(widget.initialComments);
      _nextCommentSeq = nextTerminalInlineCommentSeq(
        _comments.map((c) => c.id),
      );
      _activeDraft = widget.initialInlineDraft;
      _commentsTrayOpen =
          widget.initialCommentsTrayOpen && _comments.isNotEmpty;
      _selectedText = '';
      _commentController.text = widget.initialInlineDraft?.initialText ?? '';
      _summaryController.clear();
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
    _scrollController.dispose();
    _commentController.dispose();
    _summaryController.dispose();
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

  void _openDraft(TerminalInlineCommentDraft draft) {
    setState(() {
      _activeDraft = draft;
      _commentsTrayOpen = false;
      _commentController
        ..text = draft.initialText
        ..selection = TextSelection.collapsed(offset: draft.initialText.length);
    });
  }

  void _cancelDraft() {
    setState(() {
      _activeDraft = null;
      _commentController.clear();
    });
  }

  void _openCommentsTray() {
    if (_comments.isEmpty) {
      return;
    }
    setState(() {
      _commentsTrayOpen = true;
      _activeDraft = null;
    });
  }

  void _closeCommentsTray() {
    setState(() => _commentsTrayOpen = false);
  }

  void _notifyCommentsChanged() {
    widget.onCommentsChanged?.call(
      List<TerminalInlineComment>.unmodifiable(_comments),
    );
  }

  void _removeComment(String id) {
    setState(() {
      _comments = _comments.where((item) => item.id != id).toList();
      if (_comments.isEmpty) {
        _commentsTrayOpen = false;
        _summaryController.clear();
      }
    });
    _notifyCommentsChanged();
  }

  void _editComment(TerminalInlineComment item) {
    _openDraft(
      TerminalInlineCommentDraft(
        kind: item.kind,
        targetLabel: item.targetLabel,
        anchor: item.anchor,
        initialText: item.comment,
        editingCommentId: item.id,
        lineNumber: item.lineNumber,
        diffLineIndex: item.diffLineIndex,
        snippet: item.snippet,
      ),
    );
  }

  void _clearAllComments() {
    if (_comments.isEmpty || _sendingComments) {
      return;
    }
    setState(() {
      _comments = <TerminalInlineComment>[];
      _commentsTrayOpen = false;
      _summaryController.clear();
    });
    _notifyCommentsChanged();
  }

  void _commitDraft({bool sendImmediately = false}) {
    if (sendImmediately && _sendingComments) {
      return;
    }
    final draft = _activeDraft;
    if (draft == null) {
      return;
    }
    final trimmed = _commentController.text.trim();
    final mutated = trimmed.isNotEmpty;
    List<TerminalInlineComment>? toSend;
    setState(() {
      if (mutated) {
        final editingId = draft.editingCommentId;
        if (editingId != null) {
          _comments = <TerminalInlineComment>[
            for (final item in _comments)
              if (item.id == editingId)
                item.copyWith(comment: trimmed)
              else
                item,
          ];
        } else {
          _comments = <TerminalInlineComment>[
            ..._comments,
            TerminalInlineComment(
              id: 'comment-${_nextCommentSeq++}',
              kind: draft.kind,
              targetLabel: draft.targetLabel,
              anchor: draft.anchor,
              comment: trimmed,
              lineNumber: draft.lineNumber,
              diffLineIndex: draft.diffLineIndex,
              snippet: draft.snippet,
            ),
          ];
        }
      }
      _activeDraft = null;
      _commentController.clear();
      if (sendImmediately && _comments.isNotEmpty) {
        toSend = List<TerminalInlineComment>.unmodifiable(_comments);
      }
    });
    if (mutated) {
      _notifyCommentsChanged();
    }
    if (toSend != null) {
      unawaited(_dispatchSendComments(toSend!));
    }
  }

  void _sendQueuedComments() {
    if (_comments.isEmpty || _sendingComments) {
      return;
    }
    unawaited(
      _dispatchSendComments(
        List<TerminalInlineComment>.unmodifiable(_comments),
      ),
    );
  }

  Future<void> _dispatchSendComments(
    List<TerminalInlineComment> payload,
  ) async {
    if (_sendingComments || payload.isEmpty) {
      return;
    }
    final callback = widget.onSendComments;
    if (callback == null) {
      return;
    }
    final prompt = formatTerminalViewerCommentsPrompt(
      displayPath: _displayPath,
      comments: payload,
      summary: _summaryController.text,
    );
    setState(() => _sendingComments = true);
    var sent = false;
    try {
      sent = await callback(prompt, payload.length);
    } catch (_) {
      sent = false;
    } finally {
      if (mounted) {
        setState(() {
          _sendingComments = false;
          if (sent) {
            _comments = <TerminalInlineComment>[];
            _commentsTrayOpen = false;
            _activeDraft = null;
            _commentController.clear();
            _summaryController.clear();
          }
        });
        if (sent) {
          _notifyCommentsChanged();
        }
      }
    }
  }

  void _openCodeLineDraft(int lineNumber, String lineText) {
    final target = '$_displayPath:L$lineNumber';
    _openDraft(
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
              _openDraft(
                TerminalInlineCommentDraft(
                  kind: TerminalInlineCommentKind.quote,
                  targetLabel: _compactDraftLabel(quote),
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
                _openDraft(
                  TerminalInlineCommentDraft(
                    kind: TerminalInlineCommentKind.line,
                    targetLabel: target,
                    anchor: target,
                    lineNumber: lineNumber,
                    snippet: quote,
                  ),
                );
              } else {
                _openDraft(
                  TerminalInlineCommentDraft(
                    kind: TerminalInlineCommentKind.quote,
                    targetLabel: _compactDraftLabel(quote),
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
    for (final comment in _comments) {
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
    final activeDraft = _activeDraft;
    final showTray =
        _commentsTrayOpen && _comments.isNotEmpty && activeDraft == null;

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
                    _CodeView(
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
                  if (_comments.isNotEmpty && activeDraft == null && !showTray)
                    Positioned(
                      right: 14,
                      bottom: 16,
                      child: TerminalInlineCommentsTrayTrigger(
                        count: _comments.length,
                        palette: palette,
                        brightness: brightness,
                        onPressed: _openCommentsTray,
                        buttonKey: TerminalFileViewer.commentsTrayTriggerKey,
                      ),
                    ),
                  if (showTray) ...[
                    Positioned.fill(
                      child: GestureDetector(
                        behavior: HitTestBehavior.opaque,
                        onTap: _closeCommentsTray,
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
                        comments: _comments,
                        palette: palette,
                        brightness: brightness,
                        sending: _sendingComments,
                        onCollapse: _closeCommentsTray,
                        onRemoveComment: _removeComment,
                        onEditComment: _editComment,
                        onClearAll: _clearAllComments,
                        onSendComments: _sendQueuedComments,
                        summaryController: _summaryController,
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
                        onTap: _cancelDraft,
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
                          controller: _commentController,
                          palette: palette,
                          brightness: brightness,
                          sending: _sendingComments,
                          onCancel: _cancelDraft,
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
                    comments: List<TerminalInlineComment>.unmodifiable(
                      _comments,
                    ),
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
        return _Notice(
          palette: palette,
          brightness: brightness,
          message: _error ?? 'Could not open the file',
        );
      case _ViewerPhase.large:
        return _Notice(
          palette: palette,
          brightness: brightness,
          message: 'File too large to preview',
          detail: _humanSize(_size),
        );
      case _ViewerPhase.binary:
        return _Notice(
          palette: palette,
          brightness: brightness,
          message: 'Binary file',
          detail: _humanSize(_size),
        );
      case _ViewerPhase.image:
        return Padding(
          padding: const EdgeInsets.all(12),
          child: InteractiveViewer(
            maxScale: 6,
            child: Image.memory(
              _imageBytes!,
              fit: BoxFit.contain,
              errorBuilder: (context, _, _) => _Notice(
                palette: palette,
                brightness: brightness,
                message: 'Could not decode the image',
              ),
            ),
          ),
        );
      case _ViewerPhase.videoConfirm:
        return _VideoConfirmCard(
          palette: palette,
          brightness: brightness,
          sizeBytes: _size > 0 ? _size : _videoTotalBytes,
          wasCancelled: _videoWasCancelled,
          onDownload: _startManualVideoDownload,
        );
      case _ViewerPhase.videoDownloading:
        return _VideoDownloadingCard(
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
  late List<TerminalInlineComment> _comments;
  int _nextCommentSeq = 1;
  TerminalInlineCommentDraft? _activeDraft;
  bool _commentsTrayOpen = false;
  bool _sendingComments = false;
  late final TextEditingController _commentController;
  final TextEditingController _summaryController = TextEditingController();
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
      final w = _estimateLineWidth(line.rawLine, 8.2);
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
    _comments = List<TerminalInlineComment>.of(widget.initialComments);
    _nextCommentSeq = nextTerminalInlineCommentSeq(_comments.map((c) => c.id));
    _activeDraft = widget.initialInlineDraft;
    _commentsTrayOpen = widget.initialCommentsTrayOpen && _comments.isNotEmpty;
    _commentController = TextEditingController(
      text: widget.initialInlineDraft?.initialText ?? '',
    );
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
    _scrollController.dispose();
    _commentController.dispose();
    _summaryController.dispose();
    super.dispose();
  }

  void _openDraft(TerminalInlineCommentDraft draft) {
    setState(() {
      _activeDraft = draft;
      _commentsTrayOpen = false;
      _commentController
        ..text = draft.initialText
        ..selection = TextSelection.collapsed(offset: draft.initialText.length);
    });
  }

  void _cancelDraft() {
    setState(() {
      _activeDraft = null;
      _commentController.clear();
    });
  }

  void _openCommentsTray() {
    if (_comments.isEmpty) {
      return;
    }
    setState(() {
      _commentsTrayOpen = true;
      _activeDraft = null;
    });
  }

  void _closeCommentsTray() {
    setState(() => _commentsTrayOpen = false);
  }

  void _notifyCommentsChanged() {
    widget.onCommentsChanged?.call(
      List<TerminalInlineComment>.unmodifiable(_comments),
    );
  }

  void _removeComment(String id) {
    setState(() {
      _comments = _comments.where((item) => item.id != id).toList();
      if (_comments.isEmpty) {
        _commentsTrayOpen = false;
        _summaryController.clear();
      }
    });
    _notifyCommentsChanged();
  }

  void _editComment(TerminalInlineComment item) {
    _openDraft(
      TerminalInlineCommentDraft(
        kind: item.kind,
        targetLabel: item.targetLabel,
        anchor: item.anchor,
        initialText: item.comment,
        editingCommentId: item.id,
        lineNumber: item.lineNumber,
        diffLineIndex: item.diffLineIndex,
        snippet: item.snippet,
      ),
    );
  }

  void _clearAllComments() {
    if (_comments.isEmpty || _sendingComments) {
      return;
    }
    setState(() {
      _comments = <TerminalInlineComment>[];
      _commentsTrayOpen = false;
      _summaryController.clear();
    });
    _notifyCommentsChanged();
  }

  void _commitDraft({bool sendImmediately = false}) {
    if (sendImmediately && _sendingComments) {
      return;
    }
    final draft = _activeDraft;
    if (draft == null) {
      return;
    }
    final trimmed = _commentController.text.trim();
    final mutated = trimmed.isNotEmpty;
    List<TerminalInlineComment>? toSend;
    setState(() {
      if (mutated) {
        final editingId = draft.editingCommentId;
        if (editingId != null) {
          _comments = <TerminalInlineComment>[
            for (final item in _comments)
              if (item.id == editingId)
                item.copyWith(comment: trimmed)
              else
                item,
          ];
        } else {
          _comments = <TerminalInlineComment>[
            ..._comments,
            TerminalInlineComment(
              id: 'comment-${_nextCommentSeq++}',
              kind: draft.kind,
              targetLabel: draft.targetLabel,
              anchor: draft.anchor,
              comment: trimmed,
              lineNumber: draft.lineNumber,
              diffLineIndex: draft.diffLineIndex,
              snippet: draft.snippet,
            ),
          ];
        }
      }
      _activeDraft = null;
      _commentController.clear();
      if (sendImmediately && _comments.isNotEmpty) {
        toSend = List<TerminalInlineComment>.unmodifiable(_comments);
      }
    });
    if (mutated) {
      _notifyCommentsChanged();
    }
    if (toSend != null) {
      unawaited(_dispatchSendComments(toSend!));
    }
  }

  void _sendQueuedComments() {
    if (_comments.isEmpty || _sendingComments) {
      return;
    }
    unawaited(
      _dispatchSendComments(
        List<TerminalInlineComment>.unmodifiable(_comments),
      ),
    );
  }

  Future<void> _dispatchSendComments(
    List<TerminalInlineComment> payload,
  ) async {
    if (_sendingComments || payload.isEmpty) {
      return;
    }
    final callback = widget.onSendComments;
    if (callback == null) {
      return;
    }
    final prompt = formatTerminalViewerCommentsPrompt(
      displayPath: _displayPath,
      comments: payload,
      isDiff: true,
      staged: widget.staged,
      summary: _summaryController.text,
    );
    setState(() => _sendingComments = true);
    var sent = false;
    try {
      sent = await callback(prompt, payload.length);
    } catch (_) {
      sent = false;
    } finally {
      if (mounted) {
        setState(() {
          _sendingComments = false;
          if (sent) {
            _comments = <TerminalInlineComment>[];
            _commentsTrayOpen = false;
            _activeDraft = null;
            _commentController.clear();
            _summaryController.clear();
          }
        });
        if (sent) {
          _notifyCommentsChanged();
        }
      }
    }
  }

  void _handleTapDiffLine(ParsedDiffLine line) {
    if (!line.isCommentable) {
      return;
    }
    if (line.kind == DiffLineKind.hunk) {
      _openDraft(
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
    _openDraft(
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
    for (final comment in _comments) {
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
    final activeDraft = _activeDraft;
    final showTray =
        _commentsTrayOpen && _comments.isNotEmpty && activeDraft == null;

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
                            comments: List<TerminalInlineComment>.unmodifiable(
                              _comments,
                            ),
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
                  if (_comments.isNotEmpty && activeDraft == null && !showTray)
                    Positioned(
                      right: 14,
                      bottom: 16,
                      child: TerminalInlineCommentsTrayTrigger(
                        count: _comments.length,
                        palette: palette,
                        brightness: brightness,
                        onPressed: _openCommentsTray,
                        buttonKey: TerminalDiffView.commentsTrayTriggerKey,
                      ),
                    ),
                  if (showTray) ...[
                    Positioned.fill(
                      child: GestureDetector(
                        behavior: HitTestBehavior.opaque,
                        onTap: _closeCommentsTray,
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
                        comments: _comments,
                        palette: palette,
                        brightness: brightness,
                        sending: _sendingComments,
                        onCollapse: _closeCommentsTray,
                        onRemoveComment: _removeComment,
                        onEditComment: _editComment,
                        onClearAll: _clearAllComments,
                        onSendComments: _sendQueuedComments,
                        summaryController: _summaryController,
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
                        onTap: _cancelDraft,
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
                          controller: _commentController,
                          palette: palette,
                          brightness: brightness,
                          sending: _sendingComments,
                          onCancel: _cancelDraft,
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
    final gutterNumStyle = _monoStyle(
      muted.withValues(alpha: 0.72),
      11,
      tabularFigures: true,
    );
    final codeBaseStyle = _monoStyle(foreground, 12);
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
                          style: _monoStyle(accent.withValues(alpha: 0.90), 12),
                        ),
                        if (parts.context.isNotEmpty)
                          TextSpan(
                            text: parts.context,
                            style: _monoStyle(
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
                    style: _monoStyle(muted.withValues(alpha: 0.78), 12),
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
                                    child: _InlineLineCommentBadge(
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
                          style: _monoStyle(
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

class _InlineLineCommentBadge extends StatelessWidget {
  const _InlineLineCommentBadge({
    required this.count,
    required this.accent,
    required this.onAccent,
    super.key,
  });

  final int count;
  final Color accent;
  final Color onAccent;

  @override
  Widget build(BuildContext context) {
    return Container(
      padding: EdgeInsets.symmetric(horizontal: count > 1 ? 4 : 3, vertical: 1),
      decoration: BoxDecoration(
        color: accent,
        borderRadius: BorderRadius.circular(6),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          Icon(Icons.chat_bubble_outline_rounded, size: 8.5, color: onAccent),
          if (count > 1) ...[
            const SizedBox(width: 2),
            Text(
              '$count',
              style: TextStyle(
                color: onAccent,
                fontSize: 8,
                fontWeight: FontWeight.w800,
                height: 1.0,
              ),
            ),
          ],
        ],
      ),
    );
  }
}

TextStyle _monoStyle(
  Color color,
  double size, {
  bool tabularFigures = false,
  FontWeight? fontWeight,
}) => TextStyle(
  color: color,
  fontFamily: kMonospaceFontFamily,
  fontFamilyFallback: kMonospaceFontFallback,
  fontSize: size,
  fontWeight: fontWeight,
  fontFeatures: tabularFigures
      ? const <FontFeature>[FontFeature.tabularFigures()]
      : null,
  height: 1.35,
);

/// Virtualized code/plain-text view with syntax highlighting, tappable
/// line-number gutter, inline comment indicators, and SelectionArea text
/// selection that excludes line numbers.
class _CodeView extends StatefulWidget {
  const _CodeView({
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
  });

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
  State<_CodeView> createState() => _CodeViewState();
}

class _CodeViewState extends State<_CodeView> {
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
  void didUpdateWidget(_CodeView oldWidget) {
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
      final w = _estimateLineWidth(line, 8.2);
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
    final codeBaseStyle = _monoStyle(foreground, 12);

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
                            key: TerminalFileViewer.codeLineGutterKeyFor(
                              lineNumber,
                            ),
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
                                        child: _InlineLineCommentBadge(
                                          key:
                                              TerminalFileViewer.codeLineCommentIndicatorKeyFor(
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
                                      style: _monoStyle(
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

class _VideoConfirmCard extends StatelessWidget {
  const _VideoConfirmCard({
    required this.palette,
    required this.brightness,
    required this.sizeBytes,
    required this.wasCancelled,
    required this.onDownload,
  });

  final AppPalette palette;
  final Brightness brightness;
  final int? sizeBytes;
  final bool wasCancelled;
  final VoidCallback onDownload;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);
    final formattedSize = sizeBytes != null && sizeBytes! > 0
        ? _humanSize(sizeBytes!)
        : null;

    return ConstrainedBox(
      constraints: const BoxConstraints(maxWidth: 340),
      child: Container(
        padding: const EdgeInsets.all(24),
        decoration: BoxDecoration(
          color: palette.panelElevatedFor(brightness),
          borderRadius: BorderRadius.circular(14),
          border: Border.all(color: palette.hairlineFor(brightness)),
        ),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.movie_outlined, size: 40, color: accent),
            const SizedBox(height: 12),
            Text(
              wasCancelled
                  ? 'Download cancelled'
                  : (formattedSize ?? 'Video preview'),
              textAlign: TextAlign.center,
              style: TextStyle(
                color: foreground,
                fontSize: 15,
                fontWeight: FontWeight.w600,
              ),
            ),
            const SizedBox(height: 6),
            Text(
              wasCancelled
                  ? (formattedSize != null
                        ? '$formattedSize · Download to preview this video'
                        : 'Download to preview this video')
                  : 'Video exceeds 16 MB auto-preview limit',
              textAlign: TextAlign.center,
              style: TextStyle(color: muted, fontSize: 12.5, height: 1.35),
            ),
            const SizedBox(height: 18),
            FilledButton.icon(
              key: const ValueKey('terminal-file-viewer-video-download'),
              style: FilledButton.styleFrom(
                backgroundColor: accent,
                foregroundColor: onAccent,
                padding: const EdgeInsets.symmetric(
                  horizontal: 18,
                  vertical: 11,
                ),
              ),
              onPressed: onDownload,
              icon: const Icon(Icons.download_rounded, size: 18),
              label: const Text('Download & preview'),
            ),
          ],
        ),
      ),
    );
  }
}

class _VideoDownloadingCard extends StatelessWidget {
  const _VideoDownloadingCard({
    required this.palette,
    required this.brightness,
    required this.bytesRead,
    required this.totalBytes,
    required this.onCancel,
  });

  final AppPalette palette;
  final Brightness brightness;
  final int bytesRead;
  final int? totalBytes;
  final VoidCallback onCancel;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final total = totalBytes;
    final hasTotal = total != null && total > 0;
    final fraction = hasTotal ? (bytesRead / total).clamp(0.0, 1.0) : null;

    final String progressLabel;
    if (hasTotal) {
      final percent = (fraction! * 100).round();
      progressLabel =
          '${_humanSize(bytesRead)} / ${_humanSize(total)} · $percent%';
    } else if (bytesRead > 0) {
      progressLabel = '${_humanSize(bytesRead)} downloaded';
    } else {
      progressLabel = 'Starting download…';
    }

    return ConstrainedBox(
      constraints: const BoxConstraints(maxWidth: 340),
      child: Container(
        padding: const EdgeInsets.all(24),
        decoration: BoxDecoration(
          color: palette.panelElevatedFor(brightness),
          borderRadius: BorderRadius.circular(14),
          border: Border.all(color: hairline),
        ),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.movie_outlined, size: 36, color: accent),
            const SizedBox(height: 12),
            Text(
              'Downloading video…',
              textAlign: TextAlign.center,
              style: TextStyle(
                color: foreground,
                fontSize: 15,
                fontWeight: FontWeight.w600,
              ),
            ),
            const SizedBox(height: 14),
            ClipRRect(
              borderRadius: BorderRadius.circular(4),
              child: LinearProgressIndicator(
                value: fraction,
                minHeight: 6,
                color: accent,
                backgroundColor: hairline,
              ),
            ),
            const SizedBox(height: 10),
            Text(
              progressLabel,
              textAlign: TextAlign.center,
              style: TextStyle(
                color: muted,
                fontSize: 12.5,
                fontFeatures: const [FontFeature.tabularFigures()],
              ),
            ),
            const SizedBox(height: 16),
            OutlinedButton(
              key: const ValueKey('terminal-file-viewer-video-cancel'),
              style: OutlinedButton.styleFrom(
                foregroundColor: foreground,
                side: BorderSide(color: hairline),
                padding: const EdgeInsets.symmetric(
                  horizontal: 18,
                  vertical: 9,
                ),
              ),
              onPressed: onCancel,
              child: const Text('Cancel'),
            ),
          ],
        ),
      ),
    );
  }
}

class _Notice extends StatelessWidget {
  const _Notice({
    required this.palette,
    required this.brightness,
    required this.message,
    this.detail,
  });

  final AppPalette palette;
  final Brightness brightness;
  final String message;
  final String? detail;

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.all(32),
      child: Column(
        mainAxisSize: MainAxisSize.min,
        children: [
          Icon(
            Icons.insert_drive_file_outlined,
            size: 40,
            color: palette.mutedForegroundFor(brightness),
          ),
          const SizedBox(height: 12),
          Text(
            message,
            textAlign: TextAlign.center,
            style: TextStyle(
              color: palette.foregroundFor(brightness),
              fontSize: 14,
              fontWeight: FontWeight.w600,
            ),
          ),
          if (detail != null) ...[
            const SizedBox(height: 4),
            Text(
              detail!,
              textAlign: TextAlign.center,
              style: TextStyle(
                color: palette.mutedForegroundFor(brightness),
                fontSize: 12,
              ),
            ),
          ],
        ],
      ),
    );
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

String _humanSize(int bytes) {
  if (bytes < 1000) {
    return '$bytes B';
  }
  const units = ['KB', 'MB', 'GB', 'TB'];
  var value = bytes / 1000;
  var unit = 0;
  while (value >= 1000 && unit < units.length - 1) {
    value /= 1000;
    unit += 1;
  }
  return '${value < 10 ? value.toStringAsFixed(1) : value.round()} ${units[unit]}';
}
