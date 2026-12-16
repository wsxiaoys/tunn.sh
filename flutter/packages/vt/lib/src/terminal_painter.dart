import 'dart:ui';

import 'package:flutter/foundation.dart' show visibleForTesting;
import 'package:flutter/painting.dart';
import 'package:ghostty_dart/ghostty_dart.dart'
    show CellWidth, ImageLayer, RenderDirtyState, VtCursorStyle;
import 'package:vt/src/contrast.dart';
import 'package:vt/src/image_layer.dart';
import 'package:vt/src/local_echo.dart';
import 'package:vt/src/paragraph_cache.dart';
import 'package:vt/src/terminal_text_style.dart';
import 'package:vt/src/terminal_theme.dart';
import 'package:vt/src/viewport_model.dart';

typedef _ParagraphCacheKey = (
  String text,
  int foregroundArgb,
  TextScaler textScaler,
  VtCellAttributes attributes,
);

typedef _ContrastCacheKey = (
  int cellFgArgb,
  int cellBgArgb,
  bool inverse,
  bool ownBackground,
);

/// Paints a [VtFrame] snapshot onto a Flutter [Canvas].
///
/// Uses a [ParagraphCache] for glyph layout and relies exclusively on the
/// plain-Dart [VtFrame] / [VtFrameRow] snapshot (never touching engine handles).
class TerminalPainter {
  TerminalPainter({
    required this._theme,
    required this._textStyle,
    this._textScaler = TextScaler.noScaling,
    this.imageLayer,
    this._minimumContrastRatio = kDefaultMinimumContrastRatio,
  });

  /// Maximum number of entries retained in [_contrastCache] and
  /// [_lineFlipCache] so 24-bit truecolor TUIs cannot grow them unboundedly.
  static const int maxColorCacheEntries = 4096;

  /// Optional Kitty graphics image layer. When supplied, [paint] draws cached
  /// image placements in z-order around cell backgrounds and glyphs. The caller
  /// retains ownership and is responsible for calling
  /// [TerminalImageLayer.dispose].
  final TerminalImageLayer? imageLayer;

  /// Size of one narrow terminal cell in logical pixels.
  late Size _cellSize = _measureCharSize();

  /// Cache of laid-out cell paragraphs.
  final _paragraphCache = ParagraphCache<_ParagraphCacheKey>(10240);

  /// Contrast adjustments for cells with their own background or under reverse
  /// video, keyed by `(cellFg, cellBg, inverse, ownBackground)`. Cleared when
  /// [theme] or [minimumContrastRatio] changes, or when exceeding
  /// [maxColorCacheEntries].
  final _contrastCache = <_ContrastCacheKey, (Color?, Color?)>{};

  /// Flipped box-drawing ink on the default background, keyed by the resolved
  /// ink ARGB value. Cleared when [theme] or [minimumContrastRatio] changes,
  /// or when exceeding [maxColorCacheEntries].
  final _lineFlipCache = <int, Color?>{};

  @visibleForTesting
  int get paragraphCacheLength => _paragraphCache.length;

  @visibleForTesting
  int get contrastCacheLength => _contrastCache.length;

  @visibleForTesting
  int get lineFlipCacheLength => _lineFlipCache.length;

  TerminalStyle get textStyle => _textStyle;
  TerminalStyle _textStyle;
  set textStyle(TerminalStyle value) {
    if (value == _textStyle) return;
    _textStyle = value;
    _cellSize = _measureCharSize();
    _paragraphCache.clear();
  }

  TextScaler get textScaler => _textScaler;
  TextScaler _textScaler;
  set textScaler(TextScaler value) {
    if (value == _textScaler) return;
    _textScaler = value;
    _cellSize = _measureCharSize();
    _paragraphCache.clear();
  }

  TerminalTheme get theme => _theme;
  TerminalTheme _theme;
  set theme(TerminalTheme value) {
    if (value == _theme) return;
    _theme = value;
    _paragraphCache.clear();
    _contrastCache.clear();
    _lineFlipCache.clear();
  }

  /// Minimum WCAG contrast ratio enforced for text on a program's own
  /// background (or under reverse video). Set to `1` (or lower) to disable
  /// contrast adjustment and panel flipping completely.
  double get minimumContrastRatio => _minimumContrastRatio;
  double _minimumContrastRatio;
  set minimumContrastRatio(double value) {
    if (value == _minimumContrastRatio) return;
    _minimumContrastRatio = value;
    _paragraphCache.clear();
    _contrastCache.clear();
    _lineFlipCache.clear();
  }

  /// The measured size of one narrow terminal cell.
  Size get cellSize => _cellSize;

  /// Measures the size of one narrow terminal cell in logical pixels for
  /// [textStyle] and [textScaler].
  static Size measureCellSize(
    TerminalStyle textStyle, {
    TextScaler textScaler = TextScaler.noScaling,
  }) {
    const sample = 'mmmmmmmmmm';
    final style = textStyle.toTextStyle();
    final builder = ParagraphBuilder(style.getParagraphStyle())
      ..pushStyle(style.getTextStyle(textScaler: textScaler))
      ..addText(sample);

    final paragraph = builder.build()
      ..layout(const ParagraphConstraints(width: double.infinity));

    final result = Size(
      paragraph.maxIntrinsicWidth / sample.length,
      paragraph.height,
    );
    paragraph.dispose();
    return result;
  }

  Size _measureCharSize() =>
      measureCellSize(_textStyle, textScaler: _textScaler);

  /// Clears cached font metrics and laid-out paragraphs (e.g. after system
  /// font changes).
  void clearFontCache() {
    _cellSize = _measureCharSize();
    _paragraphCache.clear();
  }

  /// Disposes cached native [Paragraph] resources.
  void dispose() {
    _paragraphCache.clear();
    _contrastCache.clear();
    _lineFlipCache.clear();
  }

  /// Paints [frame] onto [canvas] at [offset].
  ///
  /// Returns `false` without drawing when [paintAll] is `false` and
  /// [VtFrame.dirty] is [RenderDirtyState.clean] and no [localEcho] overlay is
  /// active. Callers using a retained canvas with `paintAll: false` should pass
  /// `paintAll: true` when [localEcho] transitions from active to cleared on a
  /// clean frame. When [paintAll] is `false` and [VtFrame.dirty] is
  /// [RenderDirtyState.partial], only the rows listed in
  /// [VtFrame.dirtyRowIndices] are painted; otherwise all [VtFrame.viewportRows]
  /// are painted.
  ///
  /// Z-order:
  /// 1. `ImageLayer.belowBackground` Kitty placements
  /// 2. Cell backgrounds
  /// 3. `ImageLayer.belowText` Kitty placements
  /// 4. Cell glyphs
  /// 5. `ImageLayer.aboveText` (and `ImageLayer.unknown`) Kitty placements
  /// 6. Selection highlight
  /// 7. Speculative local echo overlay (when active and viewport is at bottom)
  /// 8. Cursor
  bool paint(
    Canvas canvas,
    VtFrame frame, {
    Offset offset = Offset.zero,
    bool hasFocus = true,
    bool paintAll = false,
    LocalEchoOverlay? localEcho,
    bool isAtBottom = true,
  }) {
    final cursor = frame.cursor;
    final hasLocalEcho =
        localEcho != null &&
        localEcho.isNotEmpty &&
        isAtBottom &&
        cursor != null &&
        cursor.isVisible;

    if (!paintAll && frame.dirty == RenderDirtyState.clean && !hasLocalEcho) {
      return false;
    }

    final rowsByY = <int, VtFrameRow>{
      for (final row in frame.viewportRows) row.viewportY: row,
    };

    final List<VtFrameRow> rowsToPaint;
    if (!paintAll && frame.dirty == RenderDirtyState.clean) {
      rowsToPaint = [
        if (hasLocalEcho && rowsByY.containsKey(localEcho.row))
          rowsByY[localEcho.row]!,
      ];
    } else if (!paintAll && frame.dirty == RenderDirtyState.partial) {
      rowsToPaint = [
        for (final viewportY in frame.dirtyRowIndices) ?rowsByY[viewportY],
        if (hasLocalEcho &&
            !frame.dirtyRowIndices.contains(localEcho.row) &&
            rowsByY.containsKey(localEcho.row))
          rowsByY[localEcho.row]!,
      ];
    } else {
      rowsToPaint = frame.viewportRows;
    }

    final images = imageLayer;
    final hasImages = images != null && frame.imagePlacements.isNotEmpty;
    if (images != null) {
      images.sync(frame);
    }

    // (1) belowBackground images
    if (hasImages) {
      images.paintLayer(
        canvas,
        frame,
        ImageLayer.belowBackground,
        cellSize: _cellSize,
        offset: offset,
      );
    }

    // (2) cell backgrounds
    for (final row in rowsToPaint) {
      paintLineBackgrounds(
        canvas,
        offset.translate(0, row.viewportY * _cellSize.height),
        row,
        defaultForeground: frame.defaultForeground,
        defaultBackground: frame.defaultBackground,
      );
    }

    // (3) belowText images
    if (hasImages) {
      images.paintLayer(
        canvas,
        frame,
        ImageLayer.belowText,
        cellSize: _cellSize,
        offset: offset,
      );
    }

    // (4) cell glyphs
    for (final row in rowsToPaint) {
      paintLineForegrounds(
        canvas,
        offset.translate(0, row.viewportY * _cellSize.height),
        row,
        defaultForeground: frame.defaultForeground,
        defaultBackground: frame.defaultBackground,
      );
    }

    // (5) aboveText images (also draws ImageLayer.unknown)
    if (hasImages) {
      images.paintLayer(
        canvas,
        frame,
        ImageLayer.aboveText,
        cellSize: _cellSize,
        offset: offset,
      );
    }

    // (6) selection highlight
    for (final row in rowsToPaint) {
      paintLineSelection(
        canvas,
        offset.translate(0, row.viewportY * _cellSize.height),
        row,
      );
    }

    // (7) speculative local echo overlay
    if (hasLocalEcho && localEcho.row >= 0 && localEcho.row < frame.rows) {
      _paintLocalEcho(canvas, frame, localEcho, offset: offset);
    }

    // (8) cursor
    if (cursor != null && cursor.isVisible) {
      if (hasLocalEcho && frame.cols > 0 && frame.rows > 0) {
        final col = localEcho.cursorCol.clamp(0, frame.cols - 1);
        final row = localEcho.cursorRow.clamp(0, frame.rows - 1);
        paintCursor(
          canvas,
          offset.translate(col * _cellSize.width, row * _cellSize.height),
          cursorStyle: cursor.style,
          hasFocus: hasFocus,
        );
      } else if (cursor.position != null) {
        final pos = cursor.position!;
        final col = cursor.isOnWideTail && pos.x > 0 ? pos.x - 1 : pos.x;
        final cursorRow = rowsByY[pos.y];
        final isWideHead =
            cursorRow != null &&
            col >= 0 &&
            col < cursorRow.widths.length &&
            cursorRow.widths[col] == CellWidth.wide;
        paintCursor(
          canvas,
          offset.translate(col * _cellSize.width, pos.y * _cellSize.height),
          cursorStyle: cursor.style,
          hasFocus: hasFocus,
          isWide: cursor.isOnWideTail || isWideHead,
        );
      }
    }

    return true;
  }

  void _paintLocalEcho(
    Canvas canvas,
    VtFrame frame,
    LocalEchoOverlay overlay, {
    required Offset offset,
  }) {
    final bgColor = frame.defaultBackground;
    final fgColor = frame.defaultForeground;
    final predictedFg = fgColor.withValues(alpha: 0.58);
    final bgPaint = Paint()..color = bgColor;
    final underlinePaint = Paint()
      ..color = fgColor.withValues(alpha: 0.45)
      ..strokeWidth = 1.0;

    final rowDy = offset.dy + overlay.row * _cellSize.height;
    final underlineY = rowDy + _cellSize.height - 1.5;

    for (final cell in overlay.cells) {
      if (cell.col < 0 || cell.col >= frame.cols) continue;
      final cellOffset = Offset(offset.dx + cell.col * _cellSize.width, rowDy);
      canvas.drawRect(cellOffset & _cellSize, bgPaint);
      if (!cell.isErase && cell.text.isNotEmpty) {
        paintCellForeground(
          canvas,
          cellOffset,
          text: cell.text,
          width: CellWidth.narrow,
          foreground: predictedFg,
        );
        canvas.drawLine(
          Offset(cellOffset.dx, underlineY),
          Offset(cellOffset.dx + _cellSize.width, underlineY),
          underlinePaint,
        );
      }
    }
  }

  /// Paints the cursor at [offset] according to [cursorStyle] and [hasFocus].
  void paintCursor(
    Canvas canvas,
    Offset offset, {
    required VtCursorStyle cursorStyle,
    bool hasFocus = true,
    bool isWide = false,
  }) {
    final width = _cellSize.width * (isWide ? 2 : 1);
    final size = Size(width, _cellSize.height);
    final paint = Paint()
      ..color = _theme.cursor
      ..strokeWidth = 1;

    if (!hasFocus || cursorStyle == VtCursorStyle.blockHollow) {
      paint.style = PaintingStyle.stroke;
      canvas.drawRect(offset & size, paint);
      return;
    }

    switch (cursorStyle) {
      case VtCursorStyle.block:
      case VtCursorStyle.unknown:
        paint.style = PaintingStyle.fill;
        canvas.drawRect(offset & size, paint);
      case VtCursorStyle.underline:
        canvas.drawLine(
          Offset(offset.dx, offset.dy + size.height - 1),
          Offset(offset.dx + size.width, offset.dy + size.height - 1),
          paint,
        );
      case VtCursorStyle.bar:
        canvas.drawLine(
          offset,
          Offset(offset.dx, offset.dy + size.height),
          paint,
        );
      case VtCursorStyle.blockHollow:
        paint.style = PaintingStyle.stroke;
        canvas.drawRect(offset & size, paint);
    }
  }

  /// Paints the selection highlight span of [row] at [offset], if any cells in
  /// [row] are selected.
  void paintLineSelection(Canvas canvas, Offset offset, VtFrameRow row) {
    final rawStart = row.selectionStart;
    final rawEnd = row.selectionEnd;
    if (rawStart == null || rawEnd == null || row.cells.isEmpty) {
      return;
    }
    final maxCol = row.cells.length - 1;
    final start = rawStart.clamp(0, maxCol);
    final end = rawEnd.clamp(0, maxCol);
    if (start > end) {
      return;
    }
    final rect = Rect.fromLTWH(
      offset.dx + start * _cellSize.width,
      offset.dy,
      (end - start + 1) * _cellSize.width,
      _cellSize.height,
    );
    final paint = Paint()..color = _theme.selection;
    canvas.drawRect(rect, paint);
  }

  /// Resolves the painted `(foreground, background)` colours for a single cell,
  /// applying inverse-video swapping, neutral-panel lightness flipping, WCAG
  /// minimum-contrast adjustment, and box-drawing divider flipping.
  @pragma('vm:prefer-inline')
  (Color, Color) _resolveCellColors({
    required String text,
    required Color? foreground,
    required Color? background,
    required Color? defaultForeground,
    required Color? defaultBackground,
    required bool inverse,
  }) {
    final cellFg = foreground ?? defaultForeground ?? _theme.foreground;
    final cellBg = background ?? defaultBackground ?? _theme.background;
    final paintedFg = inverse ? cellBg : cellFg;
    final paintedBg = inverse ? cellFg : cellBg;

    if (_minimumContrastRatio <= 1.0) {
      return (paintedFg, paintedBg);
    }

    final ownBackground = background != null;

    // Skip cells on the default background, except box-drawing lines drawn in a
    // program-set neutral grey made for the other theme.
    if (!ownBackground && !inverse) {
      if (foreground != null &&
          text.isNotEmpty &&
          isBoxDrawingLine(text.codeUnitAt(0))) {
        // VtFrame exposes only resolved Colors, so we cannot distinguish ANSI
        // palette 0-15 from truecolor/256-color ink; gate on program-set
        // foreground plus flipPanel's neutral-chroma check.
        final key = cellFg.toARGB32();
        final Color? flipped;
        if (_lineFlipCache.containsKey(key)) {
          flipped = _lineFlipCache[key];
        } else {
          flipped = flipPanel(cellFg, _theme.background);
          if (_lineFlipCache.length >= maxColorCacheEntries) {
            _lineFlipCache.clear();
          }
          _lineFlipCache[key] = flipped;
        }
        if (flipped != null) {
          return (flipped, paintedBg);
        }
      }
      return (paintedFg, paintedBg);
    }

    final cacheKey = (
      cellFg.toARGB32(),
      cellBg.toARGB32(),
      inverse,
      ownBackground,
    );
    final cached = _contrastCache[cacheKey];
    if (cached != null) {
      return (cached.$1 ?? paintedFg, cached.$2 ?? paintedBg);
    }

    // A program's own neutral background, picked for the other theme, flips to
    // this one. Not under reverse video: that is a highlight.
    final flippedBackground = inverse
        ? null
        : flipPanel(paintedBg, _theme.background);
    final effectiveBackground = flippedBackground ?? paintedBg;
    final adjustedText = readable(
      paintedFg,
      effectiveBackground,
      ratio: _minimumContrastRatio,
    );

    // Under reverse video the background slot carries the painted text colour
    // (`paintedFg`), while the foreground slot (`paintedBg`, the painted
    // background rect) stays untouched.
    final result = (adjustedText, flippedBackground);
    if (_contrastCache.length >= maxColorCacheEntries) {
      _contrastCache.clear();
    }
    _contrastCache[cacheKey] = result;
    return (adjustedText ?? paintedFg, flippedBackground ?? paintedBg);
  }

  /// Paints only the cell background rectangles of [row] at [offset].
  void paintLineBackgrounds(
    Canvas canvas,
    Offset offset,
    VtFrameRow row, {
    Color? defaultForeground,
    Color? defaultBackground,
  }) {
    final cellWidth = _cellSize.width;
    for (var x = 0; x < row.cells.length; x++) {
      final width = row.widths[x];
      if (width.isSpacer) continue;

      final attributes = row.attributes[x];
      final (_, resolvedBackground) = _resolveCellColors(
        text: row.cells[x],
        foreground: row.foregrounds[x],
        background: row.backgrounds[x],
        defaultForeground: defaultForeground,
        defaultBackground: defaultBackground,
        inverse: attributes.inverse,
      );

      paintCellBackground(
        canvas,
        offset.translate(x * cellWidth, 0),
        width: width,
        background: resolvedBackground,
      );
    }
  }

  /// Paints only the foreground glyphs of [row] at [offset].
  void paintLineForegrounds(
    Canvas canvas,
    Offset offset,
    VtFrameRow row, {
    Color? defaultForeground,
    Color? defaultBackground,
  }) {
    final cellWidth = _cellSize.width;
    for (var x = 0; x < row.cells.length; x++) {
      final width = row.widths[x];
      if (width.isSpacer) continue;

      final attributes = row.attributes[x];
      final (resolvedForeground, _) = _resolveCellColors(
        text: row.cells[x],
        foreground: row.foregrounds[x],
        background: row.backgrounds[x],
        defaultForeground: defaultForeground,
        defaultBackground: defaultBackground,
        inverse: attributes.inverse,
      );

      paintCellForeground(
        canvas,
        offset.translate(x * cellWidth, 0),
        text: row.cells[x],
        width: width,
        foreground: resolvedForeground,
        attributes: attributes,
      );
    }
  }

  /// Paints a single copied [row] at [offset].
  ///
  /// Wide characters (`CellWidth.wide`) are painted once across two cells;
  /// their companion `CellWidth.spacerTail` (and `CellWidth.spacerHead`)
  /// columns are skipped and issue no draw calls.
  void paintLine(
    Canvas canvas,
    Offset offset,
    VtFrameRow row, {
    Color? defaultForeground,
    Color? defaultBackground,
  }) {
    final cellWidth = _cellSize.width;
    for (var x = 0; x < row.cells.length; x++) {
      final width = row.widths[x];
      if (width.isSpacer) continue;

      final cellOffset = offset.translate(x * cellWidth, 0);
      paintCell(
        canvas,
        cellOffset,
        text: row.cells[x],
        width: width,
        foreground: row.foregrounds[x],
        background: row.backgrounds[x],
        defaultForeground: defaultForeground,
        defaultBackground: defaultBackground,
        attributes: row.attributes[x],
      );
    }
  }

  /// Paints a single cell's background followed by its foreground glyph.
  void paintCell(
    Canvas canvas,
    Offset offset, {
    required String text,
    required CellWidth width,
    Color? foreground,
    Color? background,
    Color? defaultForeground,
    Color? defaultBackground,
    VtCellAttributes attributes = VtCellAttributes.none,
  }) {
    if (width.isSpacer) return;

    final (resolvedForeground, resolvedBackground) = _resolveCellColors(
      text: text,
      foreground: foreground,
      background: background,
      defaultForeground: defaultForeground,
      defaultBackground: defaultBackground,
      inverse: attributes.inverse,
    );

    paintCellBackground(
      canvas,
      offset,
      width: width,
      background: resolvedBackground,
    );
    paintCellForeground(
      canvas,
      offset,
      text: text,
      width: width,
      foreground: resolvedForeground,
      attributes: attributes,
    );
  }

  /// Paints a cell's background rectangle using [background] or falling back
  /// to [defaultBackground] / [TerminalTheme.background].
  void paintCellBackground(
    Canvas canvas,
    Offset offset, {
    required CellWidth width,
    Color? background,
    Color? defaultBackground,
  }) {
    if (width.isSpacer) return;
    final resolvedBackground =
        background ?? defaultBackground ?? _theme.background;
    final widthScale = width == CellWidth.wide ? 2 : 1;
    final size = Size(_cellSize.width * widthScale, _cellSize.height);
    final paint = Paint()..color = resolvedBackground;
    canvas.drawRect(offset & size, paint);
  }

  /// Paints a cell's foreground glyph using [foreground] or falling back to
  /// [defaultForeground] / [TerminalTheme.foreground].
  void paintCellForeground(
    Canvas canvas,
    Offset offset, {
    required String text,
    required CellWidth width,
    Color? foreground,
    Color? defaultForeground,
    VtCellAttributes attributes = VtCellAttributes.none,
  }) {
    if (width.isSpacer || text.isEmpty || attributes.invisible) return;

    var resolvedForeground =
        foreground ?? defaultForeground ?? _theme.foreground;
    if (attributes.faint) {
      resolvedForeground = resolvedForeground.withValues(alpha: 0.5);
    }

    final cacheKey = (
      text,
      resolvedForeground.toARGB32(),
      _textScaler,
      attributes,
    );

    var paragraph = _paragraphCache.getLayoutFromCache(cacheKey);
    if (paragraph == null) {
      final hasUnderline = attributes.hasUnderline;
      final style = _textStyle.toTextStyle(
        color: resolvedForeground,
        bold: attributes.bold,
        italic: attributes.italic,
        underline: hasUnderline,
        strikethrough: attributes.strikethrough,
        overline: attributes.overline,
        decorationColor: hasUnderline ? attributes.underlineColor : null,
      );
      paragraph = _paragraphCache.performAndCacheLayout(
        text,
        style,
        _textScaler,
        cacheKey,
      );
    }

    canvas.drawParagraph(paragraph, offset);
  }
}
