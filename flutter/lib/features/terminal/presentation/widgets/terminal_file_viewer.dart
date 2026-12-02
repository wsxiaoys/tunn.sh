import 'dart:convert';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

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
    super.key,
  });

  final SftpSession sftp;
  final String path;

  /// The file's name, shown as the title.
  final String name;

  /// The file's folder, already shortened for display.
  final String subtitle;

  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onBack;
  final ValueChanged<String> onInsert;

  @override
  State<TerminalFileViewer> createState() => _TerminalFileViewerState();
}

enum _ViewerPhase { loading, error, large, binary, image, text }

class _TerminalFileViewerState extends State<TerminalFileViewer> {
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
    _load();
  }

  @override
  void didUpdateWidget(TerminalFileViewer oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.path != widget.path) {
      _showSource = false;
      _load();
    }
  }

  Future<void> _load() async {
    setState(() {
      _phase = _ViewerPhase.loading;
      _error = null;
      _imageBytes = null;
      _text = null;
      _truncated = false;
      _size = 0;
    });
    try {
      final size = await _remoteSize(widget.sftp, widget.path);
      if (!mounted) {
        return;
      }
      if (size != null && size > previewMaxBytes) {
        setState(() {
          _phase = _ViewerPhase.large;
          _size = size;
        });
        return;
      }
      final data = await widget.sftp.read(widget.path);
      if (!mounted) {
        return;
      }
      if (data.length > previewMaxBytes) {
        setState(() {
          _phase = _ViewerPhase.large;
          _size = data.length;
        });
        return;
      }
      if (_kind == TerminalFileKind.image) {
        setState(() {
          _phase = _ViewerPhase.image;
          _imageBytes = data;
          _size = data.length;
        });
        return;
      }
      if (looksBinary(data)) {
        setState(() {
          _phase = _ViewerPhase.binary;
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
        _truncated = cut;
        _size = data.length;
      });
    } catch (error) {
      if (!mounted) {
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
    ScaffoldMessenger.maybeOf(context)?.showSnackBar(
      const SnackBar(
        content: Text('Copied contents'),
        duration: Duration(seconds: 1),
      ),
    );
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
        top: false,
        child: Column(
          children: [
            _viewerHeader(context, text != null),
            Expanded(
              child: SingleChildScrollView(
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
                _showSource
                    ? Icons.menu_book_rounded
                    : Icons.code_rounded,
              ),
              onPressed: () => setState(() => _showSource = !_showSource),
            ),
          if (hasText)
            IconButton(
              tooltip: 'Copy contents',
              color: foreground,
              visualDensity: VisualDensity.compact,
              icon: Icon(
                _copied ? Icons.check_rounded : Icons.copy_rounded,
              ),
              onPressed: () => _copy(_text!),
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
        return const Padding(
          padding: EdgeInsets.all(32),
          child: Center(child: CircularProgressIndicator()),
        );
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
              _MarkdownView(
                text: text,
                palette: palette,
                brightness: brightness,
              )
            else
              _CodeView(
                text: text,
                palette: palette,
                brightness: brightness,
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

/// One change's diff: monospace lines tinted green for additions, red for
/// deletions and muted for hunk headers.
class TerminalDiffView extends StatelessWidget {
  const TerminalDiffView({
    required this.path,
    required this.name,
    required this.subtitle,
    required this.text,
    required this.palette,
    required this.brightness,
    required this.onBack,
    required this.onInsert,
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

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final text = this.text;
    return Material(
      color: palette.panelFor(brightness),
      child: SafeArea(
        top: false,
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
                    onPressed: onBack,
                  ),
                  Expanded(
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Text(
                          name,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            color: foreground,
                            fontWeight: FontWeight.w700,
                            fontSize: 14,
                          ),
                        ),
                        Text(
                          subtitle,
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
                  IconButton(
                    tooltip: 'Insert path',
                    color: foreground,
                    visualDensity: VisualDensity.compact,
                    icon: const Icon(Icons.input_rounded),
                    onPressed: () => onInsert(path),
                  ),
                ],
              ),
            ),
            Expanded(
              child: text == null
                  ? const Padding(
                      key: ValueKey('terminal-diff-loading'),
                      padding: EdgeInsets.all(32),
                      child: Align(
                        alignment: Alignment.topCenter,
                        child: CircularProgressIndicator(),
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
      return palette.success.withValues(alpha: 0.14);
    }
    if (line.startsWith('-') && !line.startsWith('---')) {
      return palette.dangerFor(brightness).withValues(alpha: 0.14);
    }
    if (line.startsWith('@@')) {
      return palette.accentFor(brightness).withValues(alpha: 0.12);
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

// ── Markdown: a small built-in renderer ────────────────────────────────────

/// One parsed Markdown block. The renderer only understands the shapes a
/// README uses: headings, paragraphs, lists, fenced code and quotes.
sealed class MarkdownBlock {
  const MarkdownBlock();
}

class MarkdownHeading extends MarkdownBlock {
  const MarkdownHeading(this.level, this.text);
  final int level;
  final String text;
}

class MarkdownParagraph extends MarkdownBlock {
  const MarkdownParagraph(this.text);
  final String text;
}

class MarkdownListItem extends MarkdownBlock {
  const MarkdownListItem({required this.text, required this.marker});
  final String text;
  final String marker;
}

class MarkdownCodeBlock extends MarkdownBlock {
  const MarkdownCodeBlock({required this.code, required this.language});
  final String code;
  final String language;
}

class MarkdownQuote extends MarkdownBlock {
  const MarkdownQuote(this.text);
  final String text;
}

final RegExp _headingPattern = RegExp(r'^(#{1,6})\s+(.*)$');
final RegExp _bulletPattern = RegExp(r'^[-*+]\s+(.*)$');
final RegExp _orderedPattern = RegExp(r'^(\d+)\.\s+(.*)$');
final RegExp _inlinePattern = RegExp(r'`([^`]*)`|\*\*([^*]+)\*\*');

/// Splits Markdown source into block shapes. Fenced code wins over everything
/// inside it, so a `#` in a code block stays code.
List<MarkdownBlock> parseMarkdownBlocks(String source) {
  final blocks = <MarkdownBlock>[];
  final paragraph = StringBuffer();
  final fence = <String>[];
  var inFence = false;
  var language = '';

  void flushParagraph() {
    final text = paragraph.toString().trim();
    if (text.isNotEmpty) {
      blocks.add(MarkdownParagraph(text));
    }
    paragraph.clear();
  }

  for (final raw in source.split('\n')) {
    final line = raw.trimRight();
    if (inFence) {
      if (line.startsWith('```')) {
        blocks.add(MarkdownCodeBlock(code: fence.join('\n'), language: language));
        fence.clear();
        inFence = false;
      } else {
        fence.add(raw);
      }
      continue;
    }
    if (line.startsWith('```')) {
      flushParagraph();
      inFence = true;
      language = line.substring(3).trim();
      continue;
    }
    if (line.isEmpty) {
      flushParagraph();
      continue;
    }
    final heading = _headingPattern.firstMatch(line);
    if (heading != null) {
      flushParagraph();
      blocks.add(
        MarkdownHeading(heading.group(1)!.length, heading.group(2)!.trim()),
      );
      continue;
    }
    if (line.startsWith('> ')) {
      flushParagraph();
      blocks.add(MarkdownQuote(line.substring(2).trim()));
      continue;
    }
    final bullet = _bulletPattern.firstMatch(line);
    if (bullet != null) {
      flushParagraph();
      blocks.add(MarkdownListItem(text: bullet.group(1)!, marker: '•'));
      continue;
    }
    final ordered = _orderedPattern.firstMatch(line);
    if (ordered != null) {
      flushParagraph();
      blocks.add(
        MarkdownListItem(
          text: ordered.group(2)!,
          marker: '${ordered.group(1)}.',
        ),
      );
      continue;
    }
    paragraph.write(paragraph.isEmpty ? line : ' $line');
  }
  if (inFence) {
    blocks.add(MarkdownCodeBlock(code: fence.join('\n'), language: language));
  }
  flushParagraph();
  return blocks;
}

/// Inline `` `code` `` and `**bold**` as spans over [base].
List<InlineSpan> markdownInlineSpans(
  String text, {
  required TextStyle base,
  required TextStyle codeStyle,
  required TextStyle boldStyle,
}) {
  final spans = <InlineSpan>[];
  var index = 0;
  for (final match in _inlinePattern.allMatches(text)) {
    if (match.start > index) {
      spans.add(TextSpan(text: text.substring(index, match.start)));
    }
    final code = match.group(1);
    if (code != null) {
      spans.add(TextSpan(text: code, style: codeStyle));
    } else {
      spans.add(TextSpan(text: match.group(2), style: boldStyle));
    }
    index = match.end;
  }
  if (index < text.length) {
    spans.add(TextSpan(text: text.substring(index)));
  }
  if (spans.isEmpty) {
    spans.add(TextSpan(text: text));
  }
  return spans;
}

class _MarkdownView extends StatelessWidget {
  const _MarkdownView({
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
    final accent = palette.accentFor(brightness);
    final base = TextStyle(color: foreground, fontSize: 14, height: 1.45);
    final codeStyle = TextStyle(
      color: accent,
      fontFamily: 'monospace',
      fontSize: 13,
    );
    final boldStyle = TextStyle(
      color: foreground,
      fontWeight: FontWeight.w700,
    );
    final blocks = parseMarkdownBlocks(text);
    return Padding(
      padding: const EdgeInsets.fromLTRB(16, 12, 16, 24),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          for (final block in blocks)
            Padding(
              padding: const EdgeInsets.only(bottom: 10),
              child: _block(
                block,
                base: base,
                codeStyle: codeStyle,
                boldStyle: boldStyle,
                muted: muted,
                accent: accent,
              ),
            ),
        ],
      ),
    );
  }

  Widget _block(
    MarkdownBlock block, {
    required TextStyle base,
    required TextStyle codeStyle,
    required TextStyle boldStyle,
    required Color muted,
    required Color accent,
  }) {
    switch (block) {
      case MarkdownHeading(:final level, :final text):
        final size = switch (level) {
          1 => 22.0,
          2 => 18.0,
          3 => 15.0,
          _ => 13.5,
        };
        return Text(
          text,
          style: base.copyWith(
            fontSize: size,
            fontWeight: FontWeight.w800,
            height: 1.25,
          ),
        );
      case MarkdownParagraph(:final text):
        return Text.rich(
          TextSpan(
            children: markdownInlineSpans(
              text,
              base: base,
              codeStyle: codeStyle,
              boldStyle: boldStyle,
            ),
          ),
          style: base,
        );
      case MarkdownListItem(:final text, :final marker):
        return Row(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            SizedBox(
              width: 22,
              child: Text(marker, style: base.copyWith(color: muted)),
            ),
            Expanded(
              child: Text.rich(
                TextSpan(
                  children: markdownInlineSpans(
                    text,
                    base: base,
                    codeStyle: codeStyle,
                    boldStyle: boldStyle,
                  ),
                ),
                style: base,
              ),
            ),
          ],
        );
      case MarkdownQuote(:final text):
        return Container(
          padding: const EdgeInsets.fromLTRB(10, 4, 10, 4),
          decoration: BoxDecoration(
            border: Border(left: BorderSide(color: accent, width: 3)),
          ),
          child: Text.rich(
            TextSpan(
              children: markdownInlineSpans(
                text,
                base: base,
                codeStyle: codeStyle,
                boldStyle: boldStyle,
              ),
            ),
            style: base.copyWith(color: muted, fontStyle: FontStyle.italic),
          ),
        );
      case MarkdownCodeBlock(:final code, :final language):
        return Container(
          width: double.infinity,
          decoration: BoxDecoration(
            color: palette.canvasFor(brightness),
            borderRadius: BorderRadius.circular(6),
            border: Border.all(color: palette.hairlineFor(brightness)),
          ),
          padding: const EdgeInsets.fromLTRB(10, 8, 10, 8),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              if (language.isNotEmpty)
                Padding(
                  padding: const EdgeInsets.only(bottom: 6),
                  child: Text(
                    language,
                    style: TextStyle(
                      color: muted,
                      fontSize: 10.5,
                      fontFamily: 'monospace',
                    ),
                  ),
                ),
              SingleChildScrollView(
                scrollDirection: Axis.horizontal,
                child: Text(code, style: _monoStyle(base.color!, 12.5)),
              ),
            ],
          ),
        );
    }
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
