import 'dart:async';

import 'package:conduit/core/presentation/markdown/tunn_code_highlight.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:flutter/foundation.dart' show defaultTargetPlatform;
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:markdown_engine_flutter/markdown_engine_flutter.dart';
// The built-in diagram widget, to wrap it with the phone affordance below. The
// package does not export it from its barrel, and both packages are pinned
// exactly, so this path cannot move under us.
// ignore: implementation_imports
import 'package:markdown_engine_flutter/src/built_in_mermaid.dart'
    show BuiltInMermaidDiagram;

/// The one Markdown dialect every surface renders: GitHub-flavoured
/// (tables, task lists, strikethrough, footnotes, autolinks) plus TeX math
/// and `> [!NOTE]` alerts. `$5 and $10` stays prose; `$E = mc^2$` is math.
///
/// A single const instance, so [MarkdownView] sees equal options across
/// rebuilds and re-parses a grown message incrementally (only the blocks
/// past the first change) instead of from scratch.
const MarkdownOptions tunnMarkdownOptions = MarkdownOptions.gfm(
  math: true,
  alerts: true,
  maxInputLength: tunnMarkdownMaxLength,
  // Only web links are links. A bare path or `#anchor` has nowhere to go
  // from a phone, so it stays plain text rather than a dead blue span.
  urlPolicy: MarkdownUrlPolicy.strict(
    allowedSchemes: {'http', 'https'},
    allowRelative: false,
    allowFragments: false,
  ),
);

/// The longest source rendered; past it the engine would throw, so the tail
/// is cut. Matches the file viewer's 1 MiB preview cap.
const int tunnMarkdownMaxLength = 1 << 20;

/// The corner affordance on a diagram that a phone user can scroll sideways
/// and open full screen; absent on desktop, where hover already shows the
/// package's own zoom control.
const Key tunnMarkdownDiagramHintKey = Key('tunnMarkdownDiagramHint');

/// Maps an [AppPalette] onto the package's [MarkdownThemeData], so tables,
/// alerts, math and Mermaid diagrams draw in the app's own colours.
MarkdownThemeData tunnMarkdownTheme(
  AppPalette palette,
  Brightness brightness, {
  double fontSize = 15,
  String? codeFontFamily,
}) {
  final ansi = palette.terminalThemeFor(brightness);
  final foreground = palette.foregroundFor(brightness);
  final accent = palette.accentFor(brightness);
  final dark = brightness == Brightness.dark;

  MarkdownAlertColors alert(Color color) => MarkdownAlertColors(
    border: color,
    background: color.withValues(alpha: dark ? 0.12 : 0.08),
    foreground: color,
  );

  return MarkdownThemeData(
    brightness: brightness,
    foreground: foreground,
    muted: palette.mutedForegroundFor(brightness),
    accent: accent,
    linkColor: accent,
    codeBackground: palette.panelElevatedFor(brightness),
    codeForeground: foreground,
    border: palette.borderFor(brightness),
    blockquoteBorder: accent.withValues(alpha: 0.6),
    blockquoteBackground: accent.withValues(alpha: 0.05),
    tableBorder: palette.borderFor(brightness),
    tableHeaderBackground: palette.panelElevatedFor(brightness),
    tableStripeBackground: foreground.withValues(alpha: 0.03),
    highlightFill: palette.warningFor(brightness).withValues(alpha: 0.35),
    alertPalette: MarkdownAlertPalette(
      note: alert(ansi.blue),
      tip: alert(ansi.green),
      important: alert(ansi.magenta),
      warning: alert(palette.warningFor(brightness)),
      caution: alert(palette.dangerFor(brightness)),
    ),
    fontSize: fontSize,
    lineHeight: 1.5,
    codeFontSize: (fontSize * 0.86).roundToDouble(),
    codeLineHeight: 1.4,
    blockSpacing: 10,
    h1Scale: 1.5,
    h2Scale: 1.3,
    h3Scale: 1.15,
    h4Scale: 1.05,
    h5Scale: 1,
    h6Scale: 0.95,
    codeFontFamily: codeFontFamily,
  );
}

/// Markdown rendered the same way everywhere in the app: agent replies in
/// the Chat view and documents in the file viewer.
///
/// Built on `markdown_engine_flutter`: GFM tables and task lists, footnotes,
/// syntax-highlighted fences, TeX math, and Mermaid diagrams drawn natively
/// (pure Dart, no WebView). CJK text wraps per character through the
/// package's fast text path.
///
/// When [data] grows (a streaming reply re-sent whole on each poll), only
/// the changed tail is re-parsed.
class TunnMarkdown extends StatefulWidget {
  const TunnMarkdown({
    required this.data,
    required this.palette,
    required this.brightness,
    this.fontSize = 15,
    this.codeFontFamily,
    this.onOpenLink,
    this.selectable = false,
    this.scrollable = false,
    this.padding = EdgeInsets.zero,
    super.key,
  });

  final String data;
  final AppPalette palette;
  final Brightness brightness;
  final double fontSize;

  /// Font for code spans and blocks; the platform monospace when null.
  final String? codeFontFamily;

  /// Called with a tapped link's URL. Only absolute `http`/`https` links get
  /// this far: relative paths and fragments have nowhere to go yet, and
  /// `javascript:` and friends are refused by the URL policy first.
  final ValueChanged<String>? onOpenLink;

  /// Whether text can be selected. Off in chat, where a long press copies
  /// the whole message.
  final bool selectable;

  /// Whether the view scrolls itself (lazily, for a long document) or lays
  /// out at its full height inside a parent scroll view.
  final bool scrollable;

  final EdgeInsetsGeometry padding;

  @override
  State<TunnMarkdown> createState() => _TunnMarkdownState();
}

class _TunnMarkdownState extends State<TunnMarkdown> {
  late MarkdownThemeData _theme;

  // Built once and kept: the renderer compares delegates with ==, and a
  // fresh bundle of closures per build would throw away its inline caches.
  // The callbacks are tear-offs of this state, which read the current widget.
  late final MarkdownBuilderDelegates _delegates = MarkdownBuilderDelegates(
    codeBlockBuilder: _buildCodeBlock,
    diagramBuilder: _buildDiagram,
    onTapLink: _onTapLink,
    onTapMermaid: _onTapMermaid,
  );

  @override
  void initState() {
    super.initState();
    _theme = _resolveTheme();
  }

  @override
  void didUpdateWidget(TunnMarkdown oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.palette != widget.palette ||
        oldWidget.brightness != widget.brightness ||
        oldWidget.fontSize != widget.fontSize ||
        oldWidget.codeFontFamily != widget.codeFontFamily) {
      _theme = _resolveTheme();
    }
  }

  MarkdownThemeData _resolveTheme() => tunnMarkdownTheme(
    widget.palette,
    widget.brightness,
    fontSize: widget.fontSize,
    codeFontFamily: widget.codeFontFamily,
  );

  /// Phones and tablets get the diagram affordance; a desktop keeps hover.
  static bool get _isTouchPlatform =>
      defaultTargetPlatform == TargetPlatform.iOS ||
      defaultTargetPlatform == TargetPlatform.android;

  void _onTapLink(String destination, String? title) {
    final uri = Uri.tryParse(destination);
    if (uri == null ||
        !(uri.scheme == 'http' || uri.scheme == 'https') ||
        !uri.hasAuthority) {
      return;
    }
    widget.onOpenLink?.call(destination);
  }

  /// A diagram squeezed to phone width opens full screen at its natural
  /// size, pinch-zoomable.
  void _onTapMermaid(BuildContext context, MarkdownMermaidDiagram diagram) {
    unawaited(
      Navigator.of(context).push(
        MaterialPageRoute<void>(
          fullscreenDialog: true,
          builder: (_) => TunnMermaidViewer(
            code: diagram.code,
            size: diagram.logicalSize,
            theme: _theme,
            palette: widget.palette,
            brightness: widget.brightness,
          ),
        ),
      ),
    );
  }

  Widget _buildCodeBlock(BuildContext context, CodeBlockNode node) {
    return TunnCodeBlock(
      code: node.literal,
      language: node.language,
      theme: _theme,
      palette: widget.palette,
      brightness: widget.brightness,
    );
  }

  /// A `mermaid` fence: the package's diagram, plus a corner affordance on
  /// touch platforms. Anything else returns null, which hands the fence back
  /// to the code renderer.
  ///
  /// A graph wider than the bubble goes into a horizontal scroll view — the
  /// package scales down only to a 0.55 readability floor — and its zoom
  /// button appears on mouse hover, so on a phone nothing else says the
  /// diagram scrolls sideways and opens full screen on tap.
  Widget? _buildDiagram(BuildContext context, CodeBlockNode node) {
    if (node.language?.toLowerCase() != 'mermaid') {
      return null;
    }
    return Stack(
      children: <Widget>[
        BuiltInMermaidDiagram(
          node: node,
          theme: _theme,
          // `isStreamingIncomplete` is left at its `false` default: TunnMarkdown
          // renders through plain `MarkdownView`, never its streaming
          // constructor, so the package computes the same value today.
          onTapMermaid: _onTapMermaid,
        ),
        if (_isTouchPlatform)
          Positioned(
            right: 8,
            bottom: 8,
            child: IgnorePointer(
              child: Semantics(
                label: 'Expand diagram',
                child: Container(
                  key: tunnMarkdownDiagramHintKey,
                  padding: const EdgeInsets.all(3),
                  decoration: BoxDecoration(
                    color: _theme.codeBackground,
                    borderRadius: BorderRadius.circular(6),
                    border: Border.all(color: _theme.border),
                  ),
                  child: Icon(
                    Icons.open_in_full,
                    size: 12,
                    color: _theme.muted,
                  ),
                ),
              ),
            ),
          ),
      ],
    );
  }

  @override
  Widget build(BuildContext context) {
    final data = widget.data;
    return MarkdownView(
      data.length > tunnMarkdownMaxLength
          ? data.substring(0, tunnMarkdownMaxLength)
          : data,
      options: tunnMarkdownOptions,
      theme: _theme,
      delegates: _delegates,
      selectable: widget.selectable,
      scrollable: widget.scrollable,
      showFrontmatter: false,
      padding: widget.padding,
    );
  }
}

/// A fenced code block: a language badge, a copy button, and the code
/// coloured by [highlightCode] with the palette's terminal colours. Long
/// lines scroll sideways rather than wrap.
class TunnCodeBlock extends StatefulWidget {
  const TunnCodeBlock({
    required this.code,
    required this.language,
    required this.theme,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final String code;
  final String? language;
  final MarkdownThemeData theme;
  final AppPalette palette;
  final Brightness brightness;

  @override
  State<TunnCodeBlock> createState() => _TunnCodeBlockState();
}

class _TunnCodeBlockState extends State<TunnCodeBlock> {
  bool _copied = false;
  Timer? _reset;

  // Tokenising is cheap but not free; a streaming reply rebuilds settled
  // blocks on every poll, so the spans are kept until the code changes.
  String? _spansFor;
  TextSpan? _spans;
  MarkdownThemeData? _spansTheme;

  @override
  void dispose() {
    _reset?.cancel();
    super.dispose();
  }

  String get _trimmed => widget.code.endsWith('\n')
      ? widget.code.substring(0, widget.code.length - 1)
      : widget.code;

  Future<void> _copy() async {
    await Clipboard.setData(ClipboardData(text: _trimmed));
    if (!mounted) {
      return;
    }
    _reset?.cancel();
    setState(() => _copied = true);
    _reset = Timer(const Duration(milliseconds: 1500), () {
      if (mounted) {
        setState(() => _copied = false);
      }
    });
  }

  TextSpan _highlighted() {
    // Flutter draws a tab as one narrow space; Go and Makefiles indent with
    // tabs, so display them at four columns (copy keeps the real tabs).
    final code = _trimmed.replaceAll('\t', '    ');
    final cached = _spans;
    if (cached != null && _spansFor == code && _spansTheme == widget.theme) {
      return cached;
    }
    final ansi = widget.palette.terminalThemeFor(widget.brightness);
    final muted = widget.theme.muted;
    TextStyle? styleFor(CodeTokenKind kind) => switch (kind) {
      CodeTokenKind.plain => null,
      CodeTokenKind.keyword => TextStyle(color: ansi.magenta),
      CodeTokenKind.literal => TextStyle(color: ansi.yellow),
      CodeTokenKind.type => TextStyle(color: ansi.cyan),
      CodeTokenKind.string => TextStyle(color: ansi.green),
      CodeTokenKind.number => TextStyle(color: ansi.yellow),
      CodeTokenKind.comment => TextStyle(
        color: muted,
        fontStyle: FontStyle.italic,
      ),
    };
    final spans = TextSpan(
      style: widget.theme.codeTextStyle(),
      children: [
        for (final token in highlightCode(code, widget.language))
          TextSpan(text: token.text, style: styleFor(token.kind)),
      ],
    );
    _spans = spans;
    _spansFor = code;
    _spansTheme = widget.theme;
    return spans;
  }

  @override
  Widget build(BuildContext context) {
    final theme = widget.theme;
    final language = widget.language;
    final badge = language != null && language.isNotEmpty ? language : 'code';
    return Container(
      width: double.infinity,
      decoration: BoxDecoration(
        color: theme.codeBackground,
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: theme.border),
      ),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        mainAxisSize: MainAxisSize.min,
        children: [
          Padding(
            padding: const EdgeInsets.fromLTRB(10, 2, 2, 0),
            child: Row(
              children: [
                Expanded(
                  child: SelectionContainer.disabled(
                    child: Text(
                      badge,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: TextStyle(
                        color: theme.muted,
                        fontSize: theme.codeFontSize * 0.82,
                        fontFamily: theme.effectiveCodeFontFamily,
                        fontFamilyFallback:
                            MarkdownThemeData.defaultCodeFontFallback,
                      ),
                    ),
                  ),
                ),
                IconButton(
                  tooltip: _copied ? 'Copied' : 'Copy code',
                  visualDensity: VisualDensity.compact,
                  iconSize: 15,
                  color: _copied ? theme.accent : theme.muted,
                  icon: Icon(
                    _copied ? Icons.check_rounded : Icons.copy_rounded,
                  ),
                  onPressed: _copy,
                ),
              ],
            ),
          ),
          SingleChildScrollView(
            scrollDirection: Axis.horizontal,
            padding: const EdgeInsets.fromLTRB(12, 0, 12, 10),
            child: Text.rich(_highlighted(), softWrap: false),
          ),
        ],
      ),
    );
  }
}

/// A Mermaid diagram full screen: it opens fitted to the screen width and
/// pinch-zooms up to its natural size and beyond, instead of the card a
/// phone-width reply squeezes it into.
class TunnMermaidViewer extends StatefulWidget {
  const TunnMermaidViewer({
    required this.code,
    required this.size,
    required this.theme,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final String code;
  final Size size;
  final MarkdownThemeData theme;
  final AppPalette palette;
  final Brightness brightness;

  @override
  State<TunnMermaidViewer> createState() => _TunnMermaidViewerState();
}

class _TunnMermaidViewerState extends State<TunnMermaidViewer> {
  static const double _margin = 16;

  final TransformationController _transform = TransformationController();
  double? _fittedFor;

  @override
  void dispose() {
    _transform.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final scale = (widget.theme.fontSize / 16).clamp(0.75, 2.5);
    // The card pads the graphic by 14 on each side and draws a 1px border.
    final cardWidth = widget.size.width * scale + 30;
    final palette = widget.palette;
    final brightness = widget.brightness;
    return Scaffold(
      backgroundColor: palette.canvasFor(brightness),
      appBar: AppBar(
        backgroundColor: palette.panelFor(brightness),
        foregroundColor: palette.foregroundFor(brightness),
        title: const Text('Diagram'),
      ),
      body: LayoutBuilder(
        builder: (context, constraints) {
          // Fit once per viewport width; afterwards the user's zoom stands.
          final width = constraints.maxWidth;
          if (_fittedFor != width) {
            _fittedFor = width;
            final fit = ((width - 2 * _margin) / cardWidth).clamp(0.1, 1.0);
            _transform.value = Matrix4.identity()
              ..translateByDouble(_margin, _margin, 0, 1)
              ..scaleByDouble(fit, fit, 1, 1);
          }
          return InteractiveViewer(
            transformationController: _transform,
            constrained: false,
            minScale: 0.1,
            maxScale: 6,
            boundaryMargin: const EdgeInsets.all(400),
            child: SizedBox(
              width: cardWidth,
              child: MarkdownView(
                '```mermaid\n${widget.code}\n```\n',
                options: tunnMarkdownOptions,
                theme: widget.theme,
                selectable: false,
                scrollable: false,
              ),
            ),
          );
        },
      ),
    );
  }
}
