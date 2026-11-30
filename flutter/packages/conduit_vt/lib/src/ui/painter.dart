import 'dart:ui';
import 'package:flutter/painting.dart';

import 'package:conduit_vt/src/ui/palette_builder.dart';
import 'package:conduit_vt/src/ui/paragraph_cache.dart';
import 'package:conduit_vt/xterm.dart';

/// Encapsulates the logic for painting various terminal elements.
class TerminalPainter {
  TerminalPainter({
    required TerminalTheme theme,
    required TerminalStyle textStyle,
    required TextScaler textScaler,
  })  : _textStyle = textStyle,
        _theme = theme,
        _textScaler = textScaler;

  /// A lookup table from terminal colors to Flutter colors.
  late var _colorPalette = PaletteBuilder(_theme).build();

  /// Size of each character in the terminal.
  late var _cellSize = _measureCharSize();

  /// The cached for cells in the terminal. Should be cleared when the same
  /// cell no longer produces the same visual output. For example, when
  /// [_textStyle] is changed, or when the system font changes.
  final _paragraphCache = ParagraphCache(10240);

  /// Contrast adjustments for cells with their own background, keyed by the
  /// resolved foreground/background pair. Cleared when the theme changes.
  final _contrastCache = <int, (Color?, Color?)>{};

  /// Flipped box-drawing ink on the default background, keyed by the resolved
  /// ink color. Cleared when the theme changes.
  final _lineFlipCache = <int, Color?>{};

  TerminalStyle get textStyle => _textStyle;
  TerminalStyle _textStyle;
  set textStyle(TerminalStyle value) {
    if (value == _textStyle) return;
    _textStyle = value;
    _cellSize = _measureCharSize();
    _paragraphCache.clear();
  }

  TextScaler get textScaler => _textScaler;
  TextScaler _textScaler = TextScaler.linear(1.0);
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
    _colorPalette = PaletteBuilder(value).build();
    _paragraphCache.clear();
    _contrastCache.clear();
    _lineFlipCache.clear();
  }

  Size _measureCharSize() {
    const test = 'mmmmmmmmmm';

    final textStyle = _textStyle.toTextStyle();
    final builder = ParagraphBuilder(textStyle.getParagraphStyle());
    builder.pushStyle(textStyle.getTextStyle(textScaler: _textScaler));
    builder.addText(test);

    final paragraph = builder.build();
    paragraph.layout(ParagraphConstraints(width: double.infinity));

    final result = Size(
      paragraph.maxIntrinsicWidth / test.length,
      paragraph.height,
    );

    paragraph.dispose();
    return result;
  }

  /// The size of each character in the terminal.
  Size get cellSize => _cellSize;

  /// When the set of font available to the system changes, call this method to
  /// clear cached state related to font rendering.
  void clearFontCache() {
    _cellSize = _measureCharSize();
    _paragraphCache.clear();
  }

  /// Paints the cursor based on the current cursor type.
  void paintCursor(
    Canvas canvas,
    Offset offset, {
    required TerminalCursorType cursorType,
    bool hasFocus = true,
  }) {
    final paint = Paint()
      ..color = _theme.cursor
      ..strokeWidth = 1;

    if (!hasFocus) {
      paint.style = PaintingStyle.stroke;
      canvas.drawRect(offset & _cellSize, paint);
      return;
    }

    switch (cursorType) {
      case TerminalCursorType.block:
        paint.style = PaintingStyle.fill;
        canvas.drawRect(offset & _cellSize, paint);
        return;
      case TerminalCursorType.underline:
        return canvas.drawLine(
          Offset(offset.dx, offset.dy + _cellSize.height - 1),
          Offset(
            offset.dx + _cellSize.width,
            offset.dy + _cellSize.height - 1,
          ),
          paint,
        );
      case TerminalCursorType.verticalBar:
        return canvas.drawLine(
          offset,
          Offset(offset.dx, offset.dy + _cellSize.height),
          paint,
        );
    }
  }

  @pragma('vm:prefer-inline')
  void paintHighlight(Canvas canvas, Offset offset, int length, Color color) {
    final endOffset = offset.translate(
      length * _cellSize.width,
      _cellSize.height,
    );

    final paint = Paint()
      ..color = color
      ..strokeWidth = 1;

    canvas.drawRect(Rect.fromPoints(offset, endOffset), paint);
  }

  /// Paints [line] to [canvas] at [offset]. The x offset of [offset] is usually
  /// 0, and the y offset is the top of the line.
  void paintLine(Canvas canvas, Offset offset, BufferLine line) {
    final cellData = CellData.empty();
    final cellWidth = _cellSize.width;

    for (var i = 0; i < line.length; i++) {
      line.getCellData(i, cellData);

      final charWidth = cellData.content >> CellContent.widthShift;
      final cellOffset = offset.translate(i * cellWidth, 0);

      paintCell(canvas, cellOffset, cellData);

      if (charWidth == 2) {
        i++;
      }
    }
  }

  void paintOverlayText(
    Canvas canvas,
    Offset offset, {
    required String text,
    Color? foreground,
    Color? background,
    double opacity = 1,
    bool erase = false,
  }) {
    if (text.isEmpty && !erase) return;

    final effectiveOpacity = opacity.clamp(0.0, 1.0);
    final backgroundColor = background ?? (erase ? _theme.background : null);
    if (backgroundColor != null) {
      final paint = Paint()
        ..color = backgroundColor.withValues(
          alpha: backgroundColor.a * effectiveOpacity,
        );
      canvas.drawRect(offset & _cellSize, paint);
    }

    if (text.isEmpty) return;

    final style = _textStyle.toTextStyle(
      color: (foreground ?? _theme.foreground).withValues(
        alpha: effectiveOpacity,
      ),
    );
    final builder = ParagraphBuilder(style.getParagraphStyle())
      ..pushStyle(style.getTextStyle(textScaler: _textScaler))
      ..addText(text);
    final paragraph = builder.build()
      ..layout(ParagraphConstraints(width: _cellSize.width));

    canvas.drawParagraph(paragraph, offset);
    paragraph.dispose();
  }

  @pragma('vm:prefer-inline')
  void paintCell(Canvas canvas, Offset offset, CellData cellData) {
    paintCellBackground(canvas, offset, cellData);
    paintCellForeground(canvas, offset, cellData);
  }

  /// Paints the character in the cell represented by [cellData] to [canvas] at
  /// [offset].
  @pragma('vm:prefer-inline')
  void paintCellForeground(Canvas canvas, Offset offset, CellData cellData) {
    final charCode = cellData.content & CellContent.codepointMask;
    if (charCode == 0) return;

    final cellFlags = cellData.flags;
    final (adjustedForeground, _) = _adjustedColors(cellData);

    var color = cellFlags & CellFlags.inverse == 0
        ? resolveForegroundColor(cellData.foreground)
        : resolveBackgroundColor(cellData.background);
    if (adjustedForeground != null) {
      color = adjustedForeground;
    }

    if (cellFlags & CellFlags.faint != 0) {
      color = color.withValues(alpha: color.a * 0.5);
    }

    // The resolved color is part of the key so two cells with the same
    // character and source color on different backgrounds never share a
    // paragraph.
    final cacheKey =
        cellData.getHash() ^ _textScaler.hashCode ^ color.toARGB32();
    var paragraph = _paragraphCache.getLayoutFromCache(cacheKey);

    if (paragraph == null) {
      final style = _textStyle.toTextStyle(
        color: color,
        bold: cellFlags & CellFlags.bold != 0,
        italic: cellFlags & CellFlags.italic != 0,
        underline: cellFlags & CellFlags.underline != 0,
      );

      // Flutter does not draw an underline below a space which is not between
      // other regular characters. As only single characters are drawn, this
      // will never produce an underline below a space in the terminal. As a
      // workaround the regular space CodePoint 0x20 is replaced with
      // the CodePoint 0xA0. This is a non breaking space and a underline can be
      // drawn below it.
      var char = String.fromCharCode(charCode);
      if (cellFlags & CellFlags.underline != 0 && charCode == 0x20) {
        char = String.fromCharCode(0xA0);
      }

      paragraph = _paragraphCache.performAndCacheLayout(
        char,
        style,
        _textScaler,
        cacheKey,
      );
    }

    canvas.drawParagraph(paragraph, offset);
  }

  /// Paints the background of a cell represented by [cellData] to [canvas] at
  /// [offset].
  @pragma('vm:prefer-inline')
  void paintCellBackground(Canvas canvas, Offset offset, CellData cellData) {
    final (_, background) = _adjustedColors(cellData);
    if (background == null) return;

    final paint = Paint()..color = background;
    final doubleWidth = cellData.content >> CellContent.widthShift == 2;
    final widthScale = doubleWidth ? 2 : 1;
    final size = Size(_cellSize.width * widthScale + 1, _cellSize.height);
    canvas.drawRect(offset & size, paint);
  }

  /// The effective (foreground, background) colors to paint a cell with, after
  /// WCAG minimum-contrast and panel-flip adjustments. The foreground is null
  /// when it already reads; the background is null when the cell paints no
  /// background. Memoized per theme.
  @pragma('vm:prefer-inline')
  (Color?, Color?) _adjustedColors(CellData cellData) {
    final reverse = (cellData.flags & CellFlags.inverse) != 0;
    final ownBackground =
        (cellData.background & CellColor.typeMask) != CellColor.normal;

    // Cells on the default background are left alone unless their ink is a
    // fixed non-ANSI color, which may have been picked for the other theme.
    if (!ownBackground && !reverse) {
      return (_adjustDefaultBackgroundForeground(cellData), null);
    }

    var foreground = resolveForegroundColor(cellData.foreground);
    var background = resolveBackgroundColor(cellData.background);
    if (reverse) {
      final swap = foreground;
      foreground = background;
      background = swap;
    }

    final key = Object.hash(
      foreground.toARGB32(),
      background.toARGB32(),
      reverse && !ownBackground,
    );
    final cached = _contrastCache[key];
    if (cached != null) return cached;

    // A program's own neutral background, picked for the other theme, flips to
    // this one. Not under reverse video: that is a highlight.
    final flippedBackground =
        reverse ? null : flipPanel(background, _theme.background);
    final effectiveBackground = flippedBackground ?? background;
    final result = (
      readable(foreground, effectiveBackground),
      effectiveBackground,
    );
    _contrastCache[key] = result;
    return result;
  }

  /// The adjusted foreground for a cell on the default background: a fixed
  /// non-ANSI ink that does not read is pushed to contrast, and a box-drawing
  /// divider made for the other theme has its lightness flipped.
  @pragma('vm:prefer-inline')
  Color? _adjustDefaultBackgroundForeground(CellData cellData) {
    if (!_isFixedForeground(cellData.foreground)) return null;

    final foreground = resolveForegroundColor(cellData.foreground);
    final charCode = cellData.content & CellContent.codepointMask;
    if (isBoxDrawingLine(charCode)) {
      final key = foreground.toARGB32();
      if (_lineFlipCache.containsKey(key)) {
        return _lineFlipCache[key];
      }
      final flipped = flipPanel(foreground, _theme.background);
      _lineFlipCache[key] = flipped;
      return flipped;
    }
    return readable(foreground, _theme.background);
  }

  /// True when [cellColor] is a fixed color chosen by the program rather than
  /// one of the 16 themed ANSI colors: TrueColor, or a palette index >= 16.
  static bool _isFixedForeground(int cellColor) {
    final colorType = cellColor & CellColor.typeMask;
    if (colorType == CellColor.rgb) return true;
    return colorType == CellColor.palette &&
        (cellColor & CellColor.valueMask) >= 16;
  }

  /// Get the effective foreground color for a cell from information encoded in
  /// [cellColor].
  @pragma('vm:prefer-inline')
  Color resolveForegroundColor(int cellColor) {
    final colorType = cellColor & CellColor.typeMask;
    final colorValue = cellColor & CellColor.valueMask;

    switch (colorType) {
      case CellColor.normal:
        return _theme.foreground;
      case CellColor.named:
      case CellColor.palette:
        return _colorPalette[colorValue];
      case CellColor.rgb:
      default:
        return Color(colorValue | 0xFF000000);
    }
  }

  /// Get the effective background color for a cell from information encoded in
  /// [cellColor].
  @pragma('vm:prefer-inline')
  Color resolveBackgroundColor(int cellColor) {
    final colorType = cellColor & CellColor.typeMask;
    final colorValue = cellColor & CellColor.valueMask;

    switch (colorType) {
      case CellColor.normal:
        return _theme.background;
      case CellColor.named:
      case CellColor.palette:
        return _colorPalette[colorValue];
      case CellColor.rgb:
      default:
        return Color(colorValue | 0xFF000000);
    }
  }
}
