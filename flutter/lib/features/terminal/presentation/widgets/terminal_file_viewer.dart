import 'dart:async';
import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/markdown/tunn_markdown.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';

/// Files larger than this are not previewed at all.
const int previewMaxBytes = 16 << 20;

/// Head bytes sniffed to tell text from binary.
const int binarySniffBytes = 8192;

/// Text past this is cut; a bigger file would crawl the renderer.
const int textMaxBytes = 1 << 20;

/// What a file's name says it is: a document to render, an image to show, or
/// plain text.
enum TerminalFileKind { markdown, image, text }

const Set<String> _markdownExtensions = {'md', 'markdown', 'mdx'};
const Set<String> _imageExtensions = {'png', 'jpg', 'jpeg', 'gif', 'webp'};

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

/// Snapshot of a [TerminalFileViewer]'s reading position and loaded content,
/// captured when minimizing the viewer to an edge-docked floating window.
@immutable
class TerminalFileViewerSnapshot {
  const TerminalFileViewerSnapshot({
    required this.scrollOffset,
    required this.showSource,
    this.cachedText,
    this.cachedImageBytes,
    this.cachedTruncated = false,
    this.cachedSize = 0,
  });

  final double scrollOffset;
  final bool showSource;
  final String? cachedText;
  final Uint8List? cachedImageBytes;
  final bool cachedTruncated;
  final int cachedSize;
}

/// One file from the node: Markdown rendered with a source toggle, images in
/// a pinch-zoom viewer, code and text with line numbers.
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
    this.onOpenLink,
    this.linkReconnecting = false,
    this.initialScrollOffset = 0,
    this.initialShowSource = false,
    this.initialText,
    this.initialImageBytes,
    this.initialTruncated = false,
    this.initialSize = 0,
    this.onMinimize,
    super.key,
  });

  final SftpSession? sftp;
  final String path;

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

  /// Whether [initialText] was truncated at [textMaxBytes].
  final bool initialTruncated;

  /// Byte size associated with [initialText] or [initialImageBytes].
  final int initialSize;

  /// Minimizes the viewer into a floating window, passing a snapshot of its
  /// current scroll position, mode, and loaded content.
  final ValueChanged<TerminalFileViewerSnapshot>? onMinimize;

  @override
  State<TerminalFileViewer> createState() => _TerminalFileViewerState();
}

enum _ViewerPhase { loading, error, large, binary, image, text }

class _TerminalFileViewerState extends State<TerminalFileViewer> {
  late final ScrollController _scrollController = ScrollController(
    initialScrollOffset: widget.initialScrollOffset,
  );
  _ViewerPhase _phase = _ViewerPhase.loading;
  String? _error;
  Uint8List? _imageBytes;
  String? _text;
  bool _truncated = false;
  int _size = 0;
  bool _showSource = false;
  bool _copied = false;

  TerminalFileKind get _kind => terminalFileKind(widget.name);

  @override
  void initState() {
    super.initState();
    _showSource = widget.initialShowSource;
    if (_kind == TerminalFileKind.image && widget.initialImageBytes != null) {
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
      _showSource = widget.initialShowSource;
      if (_scrollController.hasClients) {
        _scrollController.jumpTo(0);
      }
      if (widget.sftp != null) {
        unawaited(_load(silent: false));
      }
    } else if (oldWidget.sftp != widget.sftp && widget.sftp != null) {
      final hasCached =
          _phase == _ViewerPhase.text || _phase == _ViewerPhase.image;
      unawaited(_load(silent: hasCached));
    }
  }

  @override
  void dispose() {
    _scrollController.dispose();
    super.dispose();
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

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final text = _text;
    final rendered =
        _kind == TerminalFileKind.markdown && !_showSource && text != null;
    return Material(
      color: palette.panelFor(brightness),
      child: SafeArea(
        child: Column(
          children: [
            _viewerHeader(context, text != null),
            Expanded(
              child: _phase == _ViewerPhase.loading
                  ? TunnSurfaceOverlay(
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
                  : SingleChildScrollView(
                      controller: _scrollController,
                      child: _viewerBody(context, rendered: rendered),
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
                final offset = _scrollController.hasClients
                    ? _scrollController.offset
                    : widget.initialScrollOffset;
                widget.onMinimize!(
                  TerminalFileViewerSnapshot(
                    scrollOffset: offset,
                    showSource: _showSource,
                    cachedText: _text,
                    cachedImageBytes: _imageBytes,
                    cachedTruncated: _truncated,
                    cachedSize: _size,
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
      case _ViewerPhase.text:
        final text = _text ?? '';
        return Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            if (rendered)
              TunnMarkdown(
                data: text,
                palette: palette,
                brightness: brightness,
                fontSize: 14,
                selectable: true,
                onOpenLink: widget.onOpenLink,
                padding: const EdgeInsets.fromLTRB(16, 12, 16, 24),
              )
            else
              _CodeView(text: text, palette: palette, brightness: brightness),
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

/// Snapshot of a [TerminalDiffView]'s reading position and loaded diff text,
/// captured when minimizing the diff viewer to an edge-docked floating window.
@immutable
class TerminalDiffViewerSnapshot {
  const TerminalDiffViewerSnapshot({
    required this.scrollOffset,
    this.cachedText,
  });

  final double scrollOffset;
  final String? cachedText;
}

/// One change's diff: monospace lines tinted green for additions, red for
/// deletions and muted for hunk headers.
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
    this.linkReconnecting = false,
    this.initialScrollOffset = 0,
    this.onMinimize,
    super.key,
  });

  final String path;
  final String name;
  final String subtitle;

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

  /// Minimizes the diff viewer into a floating window, passing a snapshot of
  /// its current scroll position and loaded diff text.
  final ValueChanged<TerminalDiffViewerSnapshot>? onMinimize;

  @override
  State<TerminalDiffView> createState() => _TerminalDiffViewState();
}

class _TerminalDiffViewState extends State<TerminalDiffView> {
  late final ScrollController _scrollController = ScrollController(
    initialScrollOffset: widget.initialScrollOffset,
  );

  @override
  void didUpdateWidget(TerminalDiffView oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.text != widget.text && widget.text != null) {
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
  }

  @override
  void dispose() {
    _scrollController.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final text = widget.text;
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
              child: text == null
                  ? TunnSurfaceOverlay(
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
                  : _diffBody(text, foreground),
            ),
          ],
        ),
      ),
    );
  }

  Widget _diffBody(String text, Color foreground) {
    final lines = text.split('\n');
    return SingleChildScrollView(
      controller: _scrollController,
      child: SingleChildScrollView(
        scrollDirection: Axis.horizontal,
        child: IntrinsicWidth(
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              for (final line in lines)
                Container(
                  color: _diffLineColor(line),
                  padding: const EdgeInsets.symmetric(
                    horizontal: 10,
                    vertical: 1,
                  ),
                  child: Text(
                    line.isEmpty ? ' ' : line,
                    softWrap: false,
                    style: _monoStyle(foreground, 12),
                  ),
                ),
            ],
          ),
        ),
      ),
    );
  }

  Color? _diffLineColor(String line) {
    if (line.startsWith('+') && !line.startsWith('+++')) {
      return widget.palette.success.withValues(alpha: 0.14);
    }
    if (line.startsWith('-') && !line.startsWith('---')) {
      return widget.palette
          .dangerFor(widget.brightness)
          .withValues(alpha: 0.14);
    }
    if (line.startsWith('@@')) {
      return widget.palette
          .accentFor(widget.brightness)
          .withValues(alpha: 0.12);
    }
    return null;
  }
}

TextStyle _monoStyle(Color color, double size) => TextStyle(
  color: color,
  fontFamily: 'monospace',
  fontSize: size,
  height: 1.35,
);

/// Source with line numbers: two text nodes, cheap for long files.
class _CodeView extends StatelessWidget {
  const _CodeView({
    required this.text,
    required this.palette,
    required this.brightness,
  });

  final String text;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final count = _lineCount(text);
    final gutter = List.generate(count, (i) => '${i + 1}').join('\n');
    return SingleChildScrollView(
      scrollDirection: Axis.horizontal,
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Padding(
            padding: const EdgeInsets.fromLTRB(12, 10, 10, 10),
            child: Text(
              gutter,
              textAlign: TextAlign.right,
              style: _monoStyle(muted, 12),
            ),
          ),
          Padding(
            padding: const EdgeInsets.fromLTRB(0, 10, 12, 10),
            child: Text(text, style: _monoStyle(foreground, 12)),
          ),
        ],
      ),
    );
  }
}

int _lineCount(String text) {
  if (text.isEmpty) {
    return 1;
  }
  var count = 1;
  for (var i = 0; i < text.length; i++) {
    if (text.codeUnitAt(i) == 0x0A) {
      count += 1;
    }
  }
  if (text.endsWith('\n')) {
    count -= 1;
  }
  return count < 1 ? 1 : count;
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

/// Looks up one file's size from its parent listing, so an oversized file is
/// refused before it is downloaded. Null when the size cannot be read.
Future<int?> _remoteSize(SftpSession sftp, String path) async {
  final slash = path.lastIndexOf('/');
  if (slash < 0) {
    return null;
  }
  final parent = slash == 0 ? '/' : path.substring(0, slash);
  final name = path.substring(slash + 1);
  try {
    final entries = await sftp.list(parent);
    for (final entry in entries) {
      if (entry.name == name) {
        return entry.size;
      }
    }
  } catch (_) {
    // The parent may not be listable; fall back to reading the file.
  }
  return null;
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
