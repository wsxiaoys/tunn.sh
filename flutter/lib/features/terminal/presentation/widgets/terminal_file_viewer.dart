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
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/core/presentation/inline_comments/inline_comments_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_code_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer_params.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer_parts.dart';
import 'package:tunn_app/core/presentation/inline_comments/inline_comments_widgets.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_video_player.dart';

export 'package:tunn_app/features/terminal/presentation/widgets/terminal_diff_view.dart'
    show TerminalDiffView, TerminalDiffViewerSnapshot;
export 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer_params.dart';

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

/// One file from the node: Markdown rendered with a source toggle, images in
/// a pinch-zoom viewer, videos with a playback bar, code and text with line
/// numbers, and inline comments that batch-send to the active terminal agent.
class TerminalFileViewer extends StatefulWidget {
  const TerminalFileViewer({
    required this.sftp,
    required this.file,
    required this.palette,
    required this.brightness,
    required this.actions,
    this.comments = const TerminalFileViewerCommentsConfig(),
    this.initialSnapshot,
    this.linkReconnecting = false,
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
  final TerminalFileViewerTarget file;
  final AppPalette palette;
  final Brightness brightness;
  final TerminalFileViewerActions actions;
  final TerminalFileViewerCommentsConfig comments;

  /// Optional snapshot captured from a minimized floating window for instant
  /// restore of scroll offset, Markdown mode, cached content, and queued
  /// comments.
  final TerminalFileViewerSnapshot? initialSnapshot;

  /// Whether the underlying terminal session's resume link is currently
  /// reconnecting, surfaced as causal copy while the file is loading.
  final bool linkReconnecting;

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
    initialScrollOffset: widget.initialSnapshot?.scrollOffset ?? 0,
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
  Completer<void>? _videoDownloadCancel;
  bool _minimizedToFloat = false;
  String? _text;
  bool _truncated = false;
  int _size = 0;
  bool _showSource = false;
  bool _copied = false;
  Timer? _copyResetTimer;
  String _selectedText = '';
  double? _pendingScrollOffset;

  TerminalFileKind get _kind => terminalFileKind(widget.file.name);

  String get _displayPath {
    final override = widget.file.displayPath;
    return override != null && override.isNotEmpty ? override : widget.file.path;
  }

  void _handleCommentsControllerChanged() {
    if (mounted) {
      setState(() {});
    }
  }

  void _seedFromSnapshotAndLoad() {
    final snapshot = widget.initialSnapshot;
    _showSource = snapshot?.showSource ?? false;
    _phase = _ViewerPhase.loading;
    _error = null;
    _imageBytes = null;
    _text = null;
    _truncated = false;
    _size = 0;
    _pendingScrollOffset = snapshot?.scrollOffset ?? 0;

    if (_kind == TerminalFileKind.video &&
        snapshot?.cachedVideoPath != null &&
        File(snapshot!.cachedVideoPath!).existsSync()) {
      _phase = _ViewerPhase.video;
      _videoPath = snapshot.cachedVideoPath;
      _ownsVideoFile = false;
      _size = snapshot.cachedSize;
    } else if (_kind == TerminalFileKind.image &&
        snapshot?.cachedImageBytes != null) {
      _phase = _ViewerPhase.image;
      _imageBytes = snapshot!.cachedImageBytes;
      _size = snapshot.cachedSize;
      if (widget.sftp != null) {
        unawaited(_load(silent: true));
      }
    } else if (snapshot?.cachedText != null) {
      _phase = _ViewerPhase.text;
      _text = snapshot!.cachedText;
      _truncated = snapshot.cachedTruncated;
      _size = snapshot.cachedSize;
      if (widget.sftp != null) {
        unawaited(_load(silent: true));
      }
    } else if (widget.sftp != null) {
      unawaited(_load(silent: false));
    }

    _syncScrollPostFrame();
  }

  @override
  void initState() {
    super.initState();
    final snapshot = widget.initialSnapshot;
    _commentsController = TerminalInlineCommentsController(
      initialComments: snapshot?.comments ?? const <TerminalInlineComment>[],
      initialTrayOpen: widget.comments.initialTrayOpen,
      onCommentsChanged: (comments) =>
          widget.comments.onCommentsChanged?.call(comments),
    );
    _commentsController.addListener(_handleCommentsControllerChanged);
    _seedFromSnapshotAndLoad();
  }

  void _cancelActiveVideoDownload() {
    final completer = _videoDownloadCancel;
    _videoDownloadCancel = null;
    if (completer != null && !completer.isCompleted) {
      completer.complete();
    }
  }

  @override
  void didUpdateWidget(TerminalFileViewer oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.file.path != widget.file.path) {
      final snapshot = widget.initialSnapshot;
      _loadGeneration++;
      _cancelActiveVideoDownload();
      if (_ownsVideoFile && !_minimizedToFloat) {
        _deleteTempVideoFile(_videoPath);
      }
      _videoPath = null;
      _ownsVideoFile = false;
      _videoBytesRead = 0;
      _videoTotalBytes = null;
      _videoWasCancelled = false;
      _minimizedToFloat = false;
      _copyResetTimer?.cancel();
      _copyResetTimer = null;
      _copied = false;
      _selectedText = '';
      _commentsController.reset(
        initialComments: snapshot?.comments ?? const <TerminalInlineComment>[],
        initialTrayOpen: widget.comments.initialTrayOpen,
        notify: false,
      );
      _seedFromSnapshotAndLoad();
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
    _copyResetTimer?.cancel();
    _copyResetTimer = null;
    _loadGeneration++;
    _cancelActiveVideoDownload();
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

  void _syncScrollPostFrame() {
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted || !_scrollController.hasClients) {
        return;
      }
      final position = _scrollController.position;
      if (!position.hasContentDimensions) {
        return;
      }
      final pending = _pendingScrollOffset;
      if (pending != null) {
        _pendingScrollOffset = null;
        _scrollController.jumpTo(
          pending.clamp(0.0, position.maxScrollExtent),
        );
      } else if (position.pixels > position.maxScrollExtent) {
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
    final path = widget.file.path;
    final generation = ++_loadGeneration;
    _cancelActiveVideoDownload();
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
      if (!mounted ||
          generation != _loadGeneration ||
          widget.file.path != path) {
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
      final data = await sftp.read(path, maxBytes: previewMaxBytes);
      if (!mounted ||
          generation != _loadGeneration ||
          widget.file.path != path) {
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
        if (silent || _pendingScrollOffset != null) {
          _syncScrollPostFrame();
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
      if (silent || _pendingScrollOffset != null) {
        _syncScrollPostFrame();
      }
    } on SftpFileTooLargeException catch (error) {
      if (!mounted ||
          generation != _loadGeneration ||
          widget.file.path != path) {
        return;
      }
      setState(() {
        _phase = _ViewerPhase.large;
        _text = null;
        _imageBytes = null;
        _truncated = false;
        _size = error.bytesRead > 0 ? error.bytesRead : error.maxBytes;
      });
    } catch (error) {
      if (!mounted ||
          generation != _loadGeneration ||
          widget.file.path != path) {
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
        path: widget.file.path,
        expectedSize: expectedSize,
        generation: generation,
      ),
    );
  }

  void _cancelVideoDownload() {
    _loadGeneration++;
    _cancelActiveVideoDownload();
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
    _cancelActiveVideoDownload();
    final cancelCompleter = Completer<void>();
    _videoDownloadCancel = cancelCompleter;
    final localPath = _createVideoTempPath(widget.file.name);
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
          if (!mounted ||
              generation != _loadGeneration ||
              widget.file.path != path) {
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
        cancel: cancelCompleter.future,
      );
      if (!mounted ||
          generation != _loadGeneration ||
          widget.file.path != path) {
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
      if (!mounted ||
          generation != _loadGeneration ||
          widget.file.path != path) {
        return;
      }
      setState(() {
        _phase = _ViewerPhase.videoConfirm;
        _videoWasCancelled = true;
        _videoBytesRead = 0;
      });
    } on SftpFileTooLargeException catch (error) {
      _deleteTempVideoFile(localPath);
      if (!mounted ||
          generation != _loadGeneration ||
          widget.file.path != path) {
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
      if (!mounted ||
          generation != _loadGeneration ||
          widget.file.path != path) {
        return;
      }
      setState(() {
        _phase = _ViewerPhase.error;
        _error = '$error';
      });
    } finally {
      if (identical(_videoDownloadCancel, cancelCompleter)) {
        _videoDownloadCancel = null;
      }
    }
  }

  Future<void> _copy(String text) async {
    await Clipboard.setData(ClipboardData(text: text));
    if (!mounted) {
      return;
    }
    _copyResetTimer?.cancel();
    setState(() => _copied = true);
    showTunnToast(context, 'Copied contents');
    _copyResetTimer = Timer(const Duration(milliseconds: 1500), () {
      _copyResetTimer = null;
      if (mounted) {
        setState(() => _copied = false);
      }
    });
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
    final text = _text;
    final rendered =
        _kind == TerminalFileKind.markdown && !_showSource && text != null;
    final isCodeBody = _phase == _ViewerPhase.text && !rendered;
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
                      fileName: widget.file.name,
                      filePath: widget.file.path,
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
                    widget.actions.videoPlayerBuilder != null
                        ? widget.actions.videoPlayerBuilder!(
                            context,
                            _videoPath!,
                            palette,
                            brightness,
                          )
                        : TerminalVideoPlayer(
                            filePath: _videoPath!,
                            title: widget.file.name,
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
                  ...buildTerminalViewerInlineCommentsOverlays(
                    context: context,
                    controller: _commentsController,
                    palette: palette,
                    brightness: brightness,
                    displayPath: _displayPath,
                    onSendComments: widget.comments.onSendComments,
                    keys: const TerminalInlineCommentsOverlayKeys(
                      trayTriggerKey: TerminalFileViewer.commentsTrayTriggerKey,
                      trayKey: TerminalFileViewer.commentsTrayKey,
                      summaryFieldKey:
                          TerminalFileViewer.commentsSummaryFieldKey,
                      traySendButtonKey:
                          TerminalFileViewer.sendCommentsButtonKey,
                      clearAllKey: TerminalFileViewer.clearCommentsButtonKey,
                      removeKeyFor: TerminalFileViewer.commentRemoveKeyFor,
                      editKeyFor: TerminalFileViewer.commentEditKeyFor,
                      popoverKey: TerminalFileViewer.inlineCommentPopoverKey,
                      inputKey: TerminalFileViewer.inlineCommentInputKey,
                      submitKey: TerminalFileViewer.inlineCommentSubmitKey,
                      popoverSendButtonKey:
                          TerminalFileViewer.sendCommentsButtonKey,
                    ),
                  ),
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
    return TerminalViewerHeader(
      name: widget.file.name,
      subtitle: widget.file.subtitle,
      palette: palette,
      brightness: brightness,
      onBack: widget.actions.onBack,
      onInsert: () => widget.actions.onInsert(widget.file.path),
      extraActions: <Widget>[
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
      ],
      minimizeButtonKey: const ValueKey('terminal-file-viewer-minimize'),
      onMinimize: widget.actions.onMinimize == null
          ? null
          : () {
              _minimizedToFloat = true;
              final offset = _scrollController.hasClients
                  ? _scrollController.offset
                  : (widget.initialSnapshot?.scrollOffset ?? 0);
              widget.actions.onMinimize!(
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
                  onOpenLink: widget.actions.onOpenLink,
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

/// Looks up one file's size via `stat` (falling back to its parent listing),
/// so an oversized file is refused or confirmed before it is downloaded. Null
/// when the size cannot be read.
Future<int?> _remoteSize(SftpSession sftp, String path) async {
  try {
    final size = (await sftp.stat(path))?.size;
    if (size != null) {
      return size;
    }
  } catch (_) {
    // Fall back to listing the parent directory when stat fails.
  }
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
      // The parent may not be listable.
    }
  }
  return null;
}
