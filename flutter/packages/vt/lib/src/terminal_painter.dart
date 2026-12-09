import 'dart:ui';

import 'package:flutter/painting.dart';
import 'package:ghostty_dart/ghostty_dart.dart'
    show CellWidth, ImageLayer, RenderDirtyState, VtCursorStyle;
import 'package:vt/src/image_layer.dart';
import 'package:vt/src/paragraph_cache.dart';
import 'package:vt/src/terminal_text_style.dart';
import 'package:vt/src/terminal_theme.dart';
import 'package:vt/src/viewport_model.dart';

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
  });

  /// Optional Kitty graphics image layer. When supplied, [paint] draws cached
  /// image placements in z-order around cell backgrounds and glyphs. The caller
  /// retains ownership and is responsible for calling
  /// [TerminalImageLayer.dispose].
  final TerminalImageLayer? imageLayer;

  /// Size of one narrow terminal cell in logical pixels.
  late Size _cellSize = _measureCharSize();

  /// Cache of laid-out cell paragraphs.
  final _paragraphCache = ParagraphCache(10240);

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
  }

  /// The measured size of one narrow terminal cell.
  Size get cellSize => _cellSize;

  Size _measureCharSize() {
    const sample = 'mmmmmmmmmm';
    final style = _textStyle.toTextStyle();
    final builder = ParagraphBuilder(style.getParagraphStyle())
      ..pushStyle(style.getTextStyle(textScaler: _textScaler))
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

  /// Clears cached font metrics and laid-out paragraphs (e.g. after system
  /// font changes).
  void clearFontCache() {
    _cellSize = _measureCharSize();
    _paragraphCache.clear();
  }

  /// Disposes cached native [Paragraph] resources.
  void dispose() {
    _paragraphCache.clear();
  }

  /// Paints [frame] onto [canvas] at [offset].
  ///
  /// Returns `false` without drawing when [paintAll] is `false` and
  /// [VtFrame.dirty] is [RenderDirtyState.clean]. When [paintAll] is `false`
  /// and [VtFrame.dirty] is [RenderDirtyState.partial], only the rows listed in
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
  /// 7. Cursor
  bool paint(
    Canvas canvas,
    VtFrame frame, {
    Offset offset = Offset.zero,
    bool hasFocus = true,
    bool paintAll = false,
  }) {
    if (!paintAll && frame.dirty == RenderDirtyState.clean) {
      return false;
    }

    final rowsByY = <int, VtFrameRow>{
      for (final row in frame.viewportRows) row.viewportY: row,
    };

    final List<VtFrameRow> rowsToPaint;
    if (!paintAll && frame.dirty == RenderDirtyState.partial) {
      rowsToPaint = [
        for (final viewportY in frame.dirtyRowIndices) ?rowsByY[viewportY],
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

    // (7) cursor

    final cursor = frame.cursor;
    if (cursor != null && cursor.isVisible && cursor.position != null) {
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

    return true;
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
      final resolvedBackground = attributes.inverse
          ? (row.foregrounds[x] ?? defaultForeground ?? _theme.foreground)
          : (row.backgrounds[x] ?? defaultBackground ?? _theme.background);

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
      final resolvedForeground = attributes.inverse
          ? (row.backgrounds[x] ?? defaultBackground ?? _theme.background)
          : (row.foregrounds[x] ?? defaultForeground ?? _theme.foreground);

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

    var resolvedForeground =
        foreground ?? defaultForeground ?? _theme.foreground;
    var resolvedBackground =
        background ?? defaultBackground ?? _theme.background;

    if (attributes.inverse) {
      final swapped = resolvedForeground;
      resolvedForeground = resolvedBackground;
      resolvedBackground = swapped;
    }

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

    final cacheKey = Object.hash(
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
