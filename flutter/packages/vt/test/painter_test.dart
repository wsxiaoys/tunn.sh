import 'dart:typed_data';
import 'dart:ui';

import 'package:flutter/painting.dart' show TextDecoration, TextStyle;
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

import 'recording_canvas.dart';

const _kTheme = TerminalTheme(
  cursor: Color(0xFFFFFFFF),
  foreground: Color(0xFFE0E0E0),
  background: Color(0xFF101010),
);

const _kStyle = TerminalStyle(fontSize: 14);

/// Independent, hand-written oracle for the base typography.
///
/// Deliberately built from raw [TextStyle] values instead of
/// [TerminalStyle.toTextStyle] so that a bug inside the builder cannot mask
/// itself by producing a matching "expected" style.
TextStyle _rawTextStyle({
  required Color? color,
  FontWeight weight = FontWeight.normal,
  FontStyle fontStyle = FontStyle.normal,
  TextDecoration decoration = TextDecoration.none,
  Color? decorationColor,
}) {
  return TextStyle(
    fontSize: _kStyle.fontSize,
    height: _kStyle.height,
    fontFamily: _kStyle.fontFamily,
    fontFamilyFallback: _kStyle.fontFamilyFallback,
    color: color,
    fontWeight: weight,
    fontStyle: fontStyle,
    decoration: decoration,
    decorationColor: decorationColor,
  );
}

VtImagePlacement _placement({
  ImageProtocol protocol = ImageProtocol.kitty,
  required int imageId,
  int imageGeneration = 1,
  required ImageLayer layer,
  required int z,
  int viewportCol = 0,
  int viewportRow = 0,
  int gridCols = 1,
  int gridRows = 1,
  int cellOffsetX = 0,
  int cellOffsetY = 0,
  int pixelWidth = 4,
  int pixelHeight = 4,
  int sourceX = 0,
  int sourceY = 0,
  int sourceWidth = 1,
  int sourceHeight = 1,
}) {
  return VtImagePlacement(
    protocol: protocol,
    imageId: imageId,
    imageGeneration: imageGeneration,
    layer: layer,
    z: z,
    viewportCol: viewportCol,
    viewportRow: viewportRow,
    gridCols: gridCols,
    gridRows: gridRows,
    cellOffsetX: cellOffsetX,
    cellOffsetY: cellOffsetY,
    pixelWidth: pixelWidth,
    pixelHeight: pixelHeight,
    sourceX: sourceX,
    sourceY: sourceY,
    sourceWidth: sourceWidth,
    sourceHeight: sourceHeight,
  );
}

VtFrameRow _makeRow({
  required int viewportY,
  required List<String> cells,
  required List<CellWidth> widths,
  List<Color?>? foregrounds,
  List<Color?>? backgrounds,
  List<VtCellAttributes>? attributes,
  bool isDirty = true,
}) {
  return VtFrameRow(
    viewportY: viewportY,
    cells: cells,
    widths: widths,
    foregrounds: foregrounds ?? List<Color?>.filled(cells.length, null),
    backgrounds: backgrounds ?? List<Color?>.filled(cells.length, null),
    attributes:
        attributes ??
        List<VtCellAttributes>.filled(cells.length, VtCellAttributes.none),
    isDirty: isDirty,
  );
}

Paragraph _buildParagraph(String text, TextStyle style) {
  final builder = ParagraphBuilder(style.getParagraphStyle())
    ..pushStyle(style.getTextStyle())
    ..addText(text);
  return builder.build()
    ..layout(const ParagraphConstraints(width: double.infinity));
}

Future<Uint8List> _rasterizeParagraph(
  Paragraph paragraph, {
  int width = 32,
  int height = 32,
}) async {
  final recorder = PictureRecorder();
  final canvas = Canvas(recorder);
  canvas.drawParagraph(paragraph, Offset.zero);
  final picture = recorder.endRecording();
  final image = await picture.toImage(width, height);
  final bytes = await image.toByteData();
  image.dispose();
  picture.dispose();
  return bytes!.buffer.asUint8List();
}

Future<Uint8List> _rasterizeStyled(String text, TextStyle style) async {
  final paragraph = _buildParagraph(text, style);
  try {
    return await _rasterizeParagraph(paragraph);
  } finally {
    paragraph.dispose();
  }
}

VtFrame _makeFrame(
  TerminalPainter painter,
  List<VtFrameRow> viewportRows, {
  int? cols,
  double? widthPx,
  double? heightPx,
  RenderCursor? cursor,
  TerminalTheme theme = _kTheme,
  Color? defaultForeground,
  Color? defaultBackground,
  RenderDirtyState dirty = RenderDirtyState.full,
  List<int>? dirtyRowIndices,
  List<VtImagePlacement> imagePlacements = const [],
  int imagePlacementsGeneration = 0,
}) {
  final effectiveCols = cols ?? viewportRows.first.cells.length;
  final rows = viewportRows.length;
  return VtFrame(
    cols: effectiveCols,
    rows: rows,
    widthPx: widthPx ?? painter.cellSize.width * effectiveCols,
    heightPx: heightPx ?? painter.cellSize.height * rows,
    viewportRows: viewportRows,
    cursor: cursor,
    defaultForeground: defaultForeground ?? theme.foreground,
    defaultBackground: defaultBackground ?? theme.background,
    dirty: dirty,
    dirtyRowIndices:
        dirtyRowIndices ??
        (dirty == RenderDirtyState.clean
            ? const []
            : [for (var i = 0; i < rows; i++) i]),
    imagePlacements: imagePlacements,
    imagePlacementsGeneration: imagePlacementsGeneration,
  );
}

({RecordingCanvas canvas, bool painted}) _paintFrame(
  TerminalPainter painter,
  VtFrame frame, {
  Offset offset = Offset.zero,
  bool paintAll = false,
}) {
  final recorder = PictureRecorder();
  final canvas = RecordingCanvas(Canvas(recorder));
  try {
    final painted = painter.paint(
      canvas,
      frame,
      offset: offset,
      paintAll: paintAll,
    );
    return (canvas: canvas, painted: painted);
  } finally {
    recorder.endRecording().dispose();
  }
}

void main() {
  test(
    'paints wide cell once, skips spacerTail, and applies default fallback',
    () {
      final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
      addTearDown(painter.dispose);

      const defaultFg = Color(0xFFCCCCCC);
      const defaultBg = Color(0xFF181818);
      const customFg = Color(0xFF00FF00);
      const customBg = Color(0xFF223344);

      // 4 columns: 'A' (narrow, default), '中' (wide, custom fg/bg), '' (spacerTail), 'B' (narrow, default).
      final row = _makeRow(
        viewportY: 0,
        cells: const ['A', '\u4e2d', '', 'B'],
        widths: const [
          CellWidth.narrow,
          CellWidth.wide,
          CellWidth.spacerTail,
          CellWidth.narrow,
        ],
        foregrounds: const [null, customFg, null, null],
        backgrounds: const [null, customBg, null, null],
      );

      final frame = _makeFrame(
        painter,
        [row],
        defaultForeground: defaultFg,
        defaultBackground: defaultBg,
      );

      final (:canvas, :painted) = _paintFrame(painter, frame);
      expect(painted, isTrue);

      // 3 non-spacer cells -> exactly 3 background rects and 3 paragraphs.
      // The spacerTail at column 2 produced zero draws.
      expect(canvas.drawnRects.length, 3);
      expect(canvas.drawnParagraphOffsets.length, 3);

      final cellW = painter.cellSize.width;
      final cellH = painter.cellSize.height;

      // Paint stores RGBA channels internally as 32-bit floats, so reading
      // paint.color back introduces float32 rounding relative to a float64
      // Color constant; comparing toARGB32() checks the exact 8-bit colour.
      // Column 0: narrow, default background fallback.
      expect(canvas.drawnRects[0].$1, Rect.fromLTWH(0, 0, cellW, cellH));
      expect(canvas.drawnRects[0].$2.toARGB32(), defaultBg.toARGB32());
      expect(canvas.drawnParagraphOffsets[0], Offset.zero);

      // Column 1: wide cell spans 2 * cellW with customBg, painted once.
      expect(
        canvas.drawnRects[1].$1,
        Rect.fromLTWH(cellW, 0, cellW * 2, cellH),
      );
      expect(canvas.drawnRects[1].$2.toARGB32(), customBg.toARGB32());
      expect(canvas.drawnParagraphOffsets[1], Offset(cellW, 0));

      // Column 3: narrow cell after skipped spacerTail at column 2.
      expect(
        canvas.drawnRects[2].$1,
        Rect.fromLTWH(cellW * 3, 0, cellW, cellH),
      );
      expect(canvas.drawnRects[2].$2.toARGB32(), defaultBg.toARGB32());
      expect(canvas.drawnParagraphOffsets[2], Offset(cellW * 3, 0));
    },
  );

  test('clean frame returns early without issuing any draw calls', () {
    final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
    addTearDown(painter.dispose);

    final row = _makeRow(
      viewportY: 0,
      cells: const ['X'],
      widths: const [CellWidth.narrow],
      isDirty: false,
    );
    final frame = _makeFrame(
      painter,
      [row],
      cursor: const RenderCursor(
        style: VtCursorStyle.block,
        isVisible: true,
        isBlinking: false,
        isPasswordInput: false,
        position: GridPoint.viewport(0, 0),
      ),
      dirty: RenderDirtyState.clean,
    );

    final (:canvas, :painted) = _paintFrame(painter, frame);
    expect(painted, isFalse);
    expect(canvas.drawnRects, isEmpty);
    expect(canvas.drawnParagraphOffsets, isEmpty);
    expect(canvas.drawnLines, isEmpty);
  });

  test('partial frame paints only dirtyRowIndices and visible cursor', () {
    final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
    addTearDown(painter.dispose);

    final rows = [
      _makeRow(
        viewportY: 0,
        cells: const ['A'],
        widths: const [CellWidth.narrow],
        isDirty: false,
      ),
      _makeRow(
        viewportY: 1,
        cells: const ['B'],
        widths: const [CellWidth.narrow],
      ),
      _makeRow(
        viewportY: 2,
        cells: const ['C'],
        widths: const [CellWidth.narrow],
        isDirty: false,
      ),
    ];

    final frame = _makeFrame(
      painter,
      rows,
      cursor: const RenderCursor(
        style: VtCursorStyle.underline,
        isVisible: true,
        isBlinking: false,
        isPasswordInput: false,
        position: GridPoint.viewport(0, 1),
      ),
      dirty: RenderDirtyState.partial,
      dirtyRowIndices: const [1],
    );

    final (:canvas, :painted) = _paintFrame(painter, frame);
    expect(painted, isTrue);

    // Only row 1 was painted: 1 cell rect, 1 paragraph, 1 underline cursor.
    expect(canvas.drawnRects.length, 1);
    expect(canvas.drawnParagraphOffsets, [Offset(0, painter.cellSize.height)]);
    expect(canvas.drawnLines.length, 1);
  });

  test(
    'block cursor on wide cell head or tail aligns to head and spans two cells',
    () {
      final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
      addTearDown(painter.dispose);

      final cellW = painter.cellSize.width;
      final cellH = painter.cellSize.height;

      // 3 columns: 'A' (narrow), '中' (wide head at col 1), '' (spacerTail at col 2).
      final row = _makeRow(
        viewportY: 0,
        cells: const ['A', '\u4e2d', ''],
        widths: const [CellWidth.narrow, CellWidth.wide, CellWidth.spacerTail],
      );

      const cursors = [
        RenderCursor(
          style: VtCursorStyle.block,
          isVisible: true,
          isBlinking: false,
          isPasswordInput: false,
          position: GridPoint.viewport(1, 0),
        ),
        RenderCursor(
          style: VtCursorStyle.block,
          isVisible: true,
          isBlinking: false,
          isPasswordInput: false,
          position: GridPoint.viewport(2, 0),
          isOnWideTail: true,
        ),
      ];

      for (final cursor in cursors) {
        final frame = _makeFrame(painter, [row], cursor: cursor);
        final (:canvas, :painted) = _paintFrame(painter, frame);
        expect(painted, isTrue);

        final cursorRects = [
          for (final (rect, color) in canvas.drawnRects)
            if (color.toARGB32() == _kTheme.cursor.toARGB32()) rect,
        ];
        expect(cursorRects, [Rect.fromLTWH(cellW, 0, cellW * 2, cellH)]);
      }
    },
  );

  test(
    'paints bold, italic, underline, strikethrough, faint, inverse, and invisible',
    () async {
      final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
      addTearDown(painter.dispose);

      const defaultFg = Color(0xFFEEEEEE);
      const defaultBg = Color(0xFF112233);
      const ulColor = Color(0xFFFF4422);

      const styledAttrs = VtCellAttributes(
        bold: true,
        italic: true,
        underline: UnderlineStyle.single,
        strikethrough: true,
        underlineColor: ulColor,
      );
      const boldOnly = VtCellAttributes(bold: true);
      const faintOnly = VtCellAttributes(faint: true);
      const inverseOnly = VtCellAttributes(inverse: true);
      const invisibleOnly = VtCellAttributes(invisible: true);

      // Same glyph 'A' across columns to also verify cache-key separation.
      final row = _makeRow(
        viewportY: 0,
        cells: const ['A', 'A', 'A', 'A', 'A', 'A'],
        widths: List<CellWidth>.filled(6, CellWidth.narrow),
        attributes: const [
          VtCellAttributes.none,
          styledAttrs,
          boldOnly,
          faintOnly,
          inverseOnly,
          invisibleOnly,
        ],
      );

      final frame = _makeFrame(
        painter,
        [row],
        defaultForeground: defaultFg,
        defaultBackground: defaultBg,
      );

      final (:canvas, :painted) = _paintFrame(painter, frame);
      expect(painted, isTrue);

      // All 6 columns paint a background rect; invisible (col 5) skips glyph
      // so only 5 paragraphs are drawn.
      expect(canvas.drawnRects.length, 6);
      expect(canvas.drawnParagraphs.length, 5);

      // Inverse cell (col 4) swapped defaultFg and defaultBg for background.
      expect(canvas.drawnRects[0].$2.toARGB32(), defaultBg.toARGB32());
      expect(canvas.drawnRects[4].$2.toARGB32(), defaultFg.toARGB32());
      // Invisible cell (col 5) still painted its background.
      expect(canvas.drawnRects[5].$2.toARGB32(), defaultBg.toARGB32());

      // Expected styles are raw literals, NOT `_kStyle.toTextStyle(...)`, so a
      // bug inside the builder cannot make actual and expected agree.
      final expectedDefaultStyle = _rawTextStyle(color: defaultFg);
      final expectedStyledStyle = _rawTextStyle(
        color: defaultFg,
        weight: FontWeight.bold,
        fontStyle: FontStyle.italic,
        decoration: TextDecoration.combine(const [
          TextDecoration.underline,
          TextDecoration.lineThrough,
        ]),
        decorationColor: ulColor,
      );
      final expectedBoldStyle = _rawTextStyle(
        color: defaultFg,
        weight: FontWeight.bold,
      );
      final expectedFaintStyle = _rawTextStyle(
        color: defaultFg.withValues(alpha: 0.5),
      );
      final expectedInverseStyle = _rawTextStyle(color: defaultBg);

      // Compare rasterized bytes of each drawn Paragraph against independently
      // built expected Paragraphs.
      final expectedStyles = [
        expectedDefaultStyle,
        expectedStyledStyle,
        expectedBoldStyle,
        expectedFaintStyle,
        expectedInverseStyle,
      ];
      final actualBytes = <Uint8List>[];
      for (var i = 0; i < expectedStyles.length; i++) {
        final actual = await _rasterizeParagraph(canvas.drawnParagraphs[i].$1);
        final expected = await _rasterizeStyled('A', expectedStyles[i]);
        actualBytes.add(actual);
        expect(actual, expected, reason: 'column $i raster mismatch');
      }

      // Styled, bold, faint, and inverse must each render differently from
      // the default cell (verifies the style genuinely changes pixels and
      // cache keys do not collide).
      expect(actualBytes[1], isNot(actualBytes[0]));
      expect(actualBytes[2], isNot(actualBytes[0]));
      expect(actualBytes[3], isNot(actualBytes[0]));
      expect(actualBytes[4], isNot(actualBytes[0]));
      expect(actualBytes[1], isNot(actualBytes[2]));
    },
  );

  test(
    'toTextStyle maps each attribute flag to the raw TextStyle (independent oracle)',
    () {
      const style = _kStyle;
      const fg = Color(0xFFABCDEF);
      const ul = Color(0xFF00FF00);

      // (flag args, expected raw TextStyle, human label)
      final cases = <(String, TextStyle Function(), TextStyle)>[
        ('plain', () => style.toTextStyle(color: fg), _rawTextStyle(color: fg)),
        (
          'bold',
          () => style.toTextStyle(color: fg, bold: true),
          _rawTextStyle(color: fg, weight: FontWeight.bold),
        ),
        (
          'italic',
          () => style.toTextStyle(color: fg, italic: true),
          _rawTextStyle(color: fg, fontStyle: FontStyle.italic),
        ),
        (
          'underline-only',
          () => style.toTextStyle(color: fg, underline: true),
          _rawTextStyle(color: fg, decoration: TextDecoration.underline),
        ),
        (
          'strikethrough-only',
          () => style.toTextStyle(color: fg, strikethrough: true),
          _rawTextStyle(color: fg, decoration: TextDecoration.lineThrough),
        ),
        (
          'overline-only',
          () => style.toTextStyle(color: fg, overline: true),
          _rawTextStyle(color: fg, decoration: TextDecoration.overline),
        ),
        (
          'underline+strikethrough',
          () => style.toTextStyle(
            color: fg,
            underline: true,
            strikethrough: true,
          ),
          _rawTextStyle(
            color: fg,
            decoration: TextDecoration.combine(const [
              TextDecoration.underline,
              TextDecoration.lineThrough,
            ]),
          ),
        ),
        (
          'underline+overline',
          () => style.toTextStyle(color: fg, underline: true, overline: true),
          _rawTextStyle(
            color: fg,
            decoration: TextDecoration.combine(const [
              TextDecoration.underline,
              TextDecoration.overline,
            ]),
          ),
        ),
        (
          'strikethrough+overline',
          () =>
              style.toTextStyle(color: fg, strikethrough: true, overline: true),
          _rawTextStyle(
            color: fg,
            decoration: TextDecoration.combine(const [
              TextDecoration.lineThrough,
              TextDecoration.overline,
            ]),
          ),
        ),
        (
          'underline+strikethrough+overline',
          () => style.toTextStyle(
            color: fg,
            underline: true,
            strikethrough: true,
            overline: true,
          ),
          _rawTextStyle(
            color: fg,
            decoration: TextDecoration.combine(const [
              TextDecoration.underline,
              TextDecoration.lineThrough,
              TextDecoration.overline,
            ]),
          ),
        ),
        (
          'underline with decorationColor',
          () => style.toTextStyle(
            color: fg,
            underline: true,
            decorationColor: ul,
          ),
          _rawTextStyle(
            color: fg,
            decoration: TextDecoration.underline,
            decorationColor: ul,
          ),
        ),
      ];

      for (final (label, build, expected) in cases) {
        final actual = build();
        // Whole-style equality against the raw literal...
        expect(actual, expected, reason: '$label style mismatch');
        // ...and explicit per-property asserts so a dropped attribute reports
        // precisely which one regressed.
        expect(actual.fontWeight, expected.fontWeight, reason: '$label weight');
        expect(actual.fontStyle, expected.fontStyle, reason: '$label style');
        expect(actual.decoration, expected.decoration, reason: '$label deco');
        expect(
          actual.decorationColor,
          expected.decorationColor,
          reason: '$label decoColor',
        );
        expect(actual.color, expected.color, reason: '$label color');
      }

      // decorationColor is carried only when a decoration needs it.
      expect(style.toTextStyle(color: fg).decorationColor, isNull);
      expect(
        style.toTextStyle(color: fg, strikethrough: true).decorationColor,
        isNull,
      );
      expect(
        style
            .toTextStyle(color: fg, underline: true, decorationColor: ul)
            .decorationColor,
        ul,
      );
    },
  );

  test('painter drops underlineColor when cell is not underlined', () async {
    final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
    addTearDown(painter.dispose);

    const defaultFg = Color(0xFFEEEEEE);
    const defaultBg = Color(0xFF112233);
    const ulColor = Color(0xFF00FF00);

    final row = _makeRow(
      viewportY: 0,
      cells: const ['A'],
      widths: const [CellWidth.narrow],
      attributes: const [
        VtCellAttributes(strikethrough: true, underlineColor: ulColor),
      ],
    );
    final frame = _makeFrame(
      painter,
      [row],
      defaultForeground: defaultFg,
      defaultBackground: defaultBg,
    );

    final (:canvas, :painted) = _paintFrame(painter, frame);
    expect(painted, isTrue);
    expect(canvas.drawnParagraphs.length, 1);

    final actual = await _rasterizeParagraph(canvas.drawnParagraphs[0].$1);
    final expected = await _rasterizeStyled(
      'A',
      _rawTextStyle(color: defaultFg, decoration: TextDecoration.lineThrough),
    );
    final wrong = await _rasterizeStyled(
      'A',
      _rawTextStyle(
        color: defaultFg,
        decoration: TextDecoration.lineThrough,
        decorationColor: ulColor,
      ),
    );
    expect(actual, expected);
    expect(actual, isNot(wrong));
  });

  test(
    'paints Kitty image placement at expected rect and ImageLayer z-order, and evicts on generation bump',
    () async {
      final rgba2x2 = Uint8List.fromList([
        0xFF,
        0x00,
        0x00,
        0xFF,
        0x00,
        0xFF,
        0x00,
        0xFF,
        0x00,
        0x00,
        0xFF,
        0xFF,
        0xFF,
        0xFF,
        0xFF,
        0xFF,
      ]);

      final imageLayer = TerminalImageLayer(
        pixelResolver: (imageId) {
          if (imageId == 1 || imageId == 2 || imageId == 3) {
            return VtImagePixels(
              bytes: rgba2x2,
              width: 2,
              height: 2,
              format: KittyImageFormat.rgba,
            );
          }
          return null;
        },
      );
      addTearDown(imageLayer.dispose);
      final painter = TerminalPainter(
        theme: _kTheme,
        textStyle: _kStyle,
        imageLayer: imageLayer,
      );
      addTearDown(painter.dispose);

      final cellW = painter.cellSize.width;

      final row = _makeRow(
        viewportY: 0,
        cells: const ['A', 'B', 'C'],
        widths: const [CellWidth.narrow, CellWidth.narrow, CellWidth.narrow],
      );

      // Single placement in belowText layer at cell (1, 0) + offset (3, 4),
      // painted as 12x10px from full 2x2 source.
      final placement = _placement(
        imageId: 1,
        layer: ImageLayer.belowText,
        z: -1,
        viewportCol: 1,
        gridCols: 2,
        cellOffsetX: 3,
        cellOffsetY: 4,
        pixelWidth: 12,
        pixelHeight: 10,
        sourceWidth: 2,
        sourceHeight: 2,
      );

      final frame1 = _makeFrame(
        painter,
        [row],
        cursor: const RenderCursor(
          style: VtCursorStyle.block,
          isVisible: true,
          isBlinking: false,
          isPasswordInput: false,
          position: GridPoint.viewport(0, 0),
        ),
        imagePlacements: [placement],
        imagePlacementsGeneration: 1,
      );

      await imageLayer.prime(frame1);
      expect(imageLayer.cachedImageCount, 1);
      expect(imageLayer.containsImage(1, 1), isTrue);

      final (canvas: canvas1, painted: painted1) = _paintFrame(
        painter,
        frame1,
        offset: const Offset(5, 7),
      );
      expect(painted1, isTrue);

      // Exactly one drawImageRect at expected src/dst rects.
      expect(canvas1.drawnImageRects.length, 1);
      final (drawnImage1, src1, dst1) = canvas1.drawnImageRects.single;
      expect(src1, const Rect.fromLTWH(0, 0, 2, 2));
      expect(dst1, Rect.fromLTWH(5 + cellW + 3, 7 + 4, 12, 10));

      // Verify ImageLayer.belowText z-order:
      // cell backgrounds (3 rects) -> image -> glyphs (3 paragraphs) -> cursor (1 rect).
      final bgHex = _kTheme.background.toARGB32().toRadixString(16);
      final cursorHex = _kTheme.cursor.toARGB32().toRadixString(16);
      final imgIdx = canvas1.drawOrder.indexWhere(
        (e) => e.startsWith('image:'),
      );
      final lastBgIdx = canvas1.drawOrder.lastIndexOf('rect:$bgHex');
      final firstParaIdx = canvas1.drawOrder.indexOf('paragraph');
      final cursorIdx = canvas1.drawOrder.indexOf('rect:$cursorHex');
      expect(imgIdx, greaterThan(lastBgIdx));
      expect(imgIdx, lessThan(firstParaIdx));
      expect(cursorIdx, greaterThan(firstParaIdx));

      // Generation bump: imageGeneration 1 -> 2, imagePlacementsGeneration 1 -> 2.
      // Eviction must drop and dispose the stale ui.Image handle immediately.
      final updatedPlacement = _placement(
        imageId: 1,
        imageGeneration: 2,
        layer: ImageLayer.aboveText,
        z: 0,
        pixelWidth: 2,
        pixelHeight: 2,
        sourceWidth: 2,
        sourceHeight: 2,
      );
      final frame2 = _makeFrame(
        painter,
        [row],
        imagePlacements: [updatedPlacement],
        imagePlacementsGeneration: 2,
      );

      imageLayer.evictStale(frame2);
      expect(imageLayer.containsImage(1, 1), isFalse);
      expect(imageLayer.cachedImageCount, 0);
      expect(drawnImage1.debugDisposed, isTrue);

      // Prime generation 2 and verify aboveText paints after glyphs.
      await imageLayer.prime(frame2);
      expect(imageLayer.containsImage(1, 2), isTrue);
      expect(imageLayer.cachedImageCount, 1);

      final (canvas: canvas2, painted: painted2) = _paintFrame(painter, frame2);
      expect(painted2, isTrue);
      expect(canvas2.drawnImageRects.length, 1);
      final (drawnImage2, _, _) = canvas2.drawnImageRects.single;
      final imgIdx2 = canvas2.drawOrder.indexWhere(
        (e) => e.startsWith('image:'),
      );
      final lastParaIdx2 = canvas2.drawOrder.lastIndexOf('paragraph');
      expect(imgIdx2, greaterThan(lastParaIdx2));

      // Removing placements on a generation bump evicts and disposes image 2.
      final frame3 = _makeFrame(painter, [row], imagePlacementsGeneration: 3);
      final (canvas: canvas3, painted: painted3) = _paintFrame(painter, frame3);
      expect(painted3, isTrue);
      expect(canvas3.drawnImageRects, isEmpty);
      expect(imageLayer.cachedImageCount, 0);
      expect(drawnImage2.debugDisposed, isTrue);
    },
  );

  test(
    'paints all three ImageLayer bands in z-order and skips unknown protocol',
    () async {
      final rgba1x1 = Uint8List.fromList([0xFF, 0x80, 0x40, 0xFF]);
      final imageLayer = TerminalImageLayer(
        pixelResolver: (_) => VtImagePixels(
          bytes: rgba1x1,
          width: 1,
          height: 1,
          format: KittyImageFormat.rgba,
        ),
      );
      addTearDown(imageLayer.dispose);
      final painter = TerminalPainter(
        theme: _kTheme,
        textStyle: _kStyle,
        imageLayer: imageLayer,
      );
      addTearDown(painter.dispose);

      final row = _makeRow(
        viewportY: 0,
        cells: const ['X'],
        widths: const [CellWidth.narrow],
      );

      final belowBg = _placement(
        imageId: 10,
        layer: ImageLayer.belowBackground,
        z: -2000000000,
        cellOffsetX: 1,
      );
      final belowText = _placement(
        imageId: 11,
        layer: ImageLayer.belowText,
        z: -1,
        cellOffsetX: 2,
      );
      final aboveText = _placement(
        imageId: 12,
        layer: ImageLayer.aboveText,
        z: 0,
        cellOffsetX: 3,
      );
      final unknownProtocol = _placement(
        protocol: ImageProtocol.unknown,
        imageId: 13,
        layer: ImageLayer.aboveText,
        z: 1,
        cellOffsetX: 4,
      );

      final frame = _makeFrame(
        painter,
        [row],
        cursor: const RenderCursor(
          style: VtCursorStyle.block,
          isVisible: true,
          isBlinking: false,
          isPasswordInput: false,
          position: GridPoint.viewport(0, 0),
        ),
        imagePlacements: [aboveText, belowBg, unknownProtocol, belowText],
        imagePlacementsGeneration: 1,
      );

      await imageLayer.prime(frame);
      expect(imageLayer.cachedImageCount, 3);

      final (:canvas, :painted) = _paintFrame(painter, frame);
      expect(painted, isTrue);

      // Exactly 3 images drawn (unknown protocol skipped).
      expect(canvas.drawnImageRects.length, 3);

      final bgHex = _kTheme.background.toARGB32().toRadixString(16);
      final cursorHex = _kTheme.cursor.toARGB32().toRadixString(16);
      expect(canvas.drawOrder, [
        'image:1,0', // belowBackground
        'rect:$bgHex', // cell background
        'image:2,0', // belowText
        'paragraph', // cell glyph
        'image:3,0', // aboveText
        'rect:$cursorHex', // cursor
      ]);
    },
  );

  test(
    'paints multiple Kitty placements in the same ImageLayer in ascending z order',
    () async {
      final rgba1x1 = Uint8List.fromList([0xFF, 0x80, 0x40, 0xFF]);
      final imageLayer = TerminalImageLayer(
        pixelResolver: (_) => VtImagePixels(
          bytes: rgba1x1,
          width: 1,
          height: 1,
          format: KittyImageFormat.rgba,
        ),
      );
      addTearDown(imageLayer.dispose);
      final painter = TerminalPainter(
        theme: _kTheme,
        textStyle: _kStyle,
        imageLayer: imageLayer,
      );
      addTearDown(painter.dispose);

      final row = _makeRow(
        viewportY: 0,
        cells: const ['X'],
        widths: const [CellWidth.narrow],
      );

      // Two placements in the SAME ImageLayer (aboveText), deliberately
      // supplied with higher z first so paint order must sort by z ascending.
      final highZ = _placement(
        imageId: 20,
        layer: ImageLayer.aboveText,
        z: 10,
        cellOffsetX: 10,
      );
      final lowZ = _placement(
        imageId: 21,
        layer: ImageLayer.aboveText,
        z: 2,
        cellOffsetX: 2,
      );

      final frame = _makeFrame(
        painter,
        [row],
        imagePlacements: [highZ, lowZ],
        imagePlacementsGeneration: 1,
      );

      await imageLayer.prime(frame);
      expect(imageLayer.cachedImageCount, 2);

      final (:canvas, :painted) = _paintFrame(painter, frame);
      expect(painted, isTrue);

      expect(canvas.drawnImageRects.length, 2);
      // lowZ (z=2, offset x=2) must be painted before highZ (z=10, offset x=10).
      expect(canvas.drawnImageRects.map((entry) => entry.$3.left).toList(), [
        2.0,
        10.0,
      ]);
      final imageDraws = canvas.drawOrder
          .where((entry) => entry.startsWith('image:'))
          .toList();
      expect(imageDraws, ['image:2,0', 'image:10,0']);
    },
  );

  test(
    'TerminalStyle.fromTextStyle handles empty fontFamilyFallback without throwing and prefers non-empty fallback over default',
    () {
      final defaultFamily = const TerminalStyle().fontFamily;

      // Empty fallback list with null fontFamily must not throw StateError.
      final fromEmpty = TerminalStyle.fromTextStyle(
        const TextStyle(fontFamilyFallback: <String>[]),
      );
      expect(fromEmpty.fontFamily, defaultFamily);
      expect(fromEmpty.fontFamilyFallback, isEmpty);

      // Non-empty fallback list with null fontFamily still wins over default.
      final fromFallback = TerminalStyle.fromTextStyle(
        const TextStyle(fontFamilyFallback: <String>['CustomMono', 'Menlo']),
      );
      expect(fromFallback.fontFamily, 'CustomMono');
      expect(fromFallback.fontFamilyFallback, const <String>[
        'CustomMono',
        'Menlo',
      ]);

      // Explicit fontFamily wins over fallback.
      final fromExplicit = TerminalStyle.fromTextStyle(
        const TextStyle(
          fontFamily: 'ExplicitMono',
          fontFamilyFallback: <String>['CustomMono'],
        ),
      );
      expect(fromExplicit.fontFamily, 'ExplicitMono');
    },
  );

  test(
    'paints selection highlight after glyphs and aboveText images, and before cursor',
    () async {
      const selectionColor = Color(0x883366FF);
      const cursorColor = Color(0xFFFFAA00);
      const theme = TerminalTheme(
        cursor: cursorColor,
        foreground: Color(0xFFE0E0E0),
        background: Color(0xFF101010),
        selection: selectionColor,
      );

      final imageLayer = TerminalImageLayer(
        pixelResolver: (imageId) => VtImagePixels(
          bytes: Uint8List.fromList([0xFF, 0x00, 0x00, 0xFF]),
          width: 1,
          height: 1,
          format: KittyImageFormat.rgba,
          generation: 1,
        ),
      );
      addTearDown(imageLayer.dispose);
      final painter = TerminalPainter(
        theme: theme,
        textStyle: _kStyle,
        imageLayer: imageLayer,
      );
      addTearDown(painter.dispose);

      final row = VtFrameRow(
        viewportY: 0,
        cells: const ['H', 'e', 'l', 'l', 'o'],
        widths: List<CellWidth>.filled(5, CellWidth.narrow),
        foregrounds: List<Color?>.filled(5, null),
        backgrounds: List<Color?>.filled(5, null),
        attributes: List<VtCellAttributes>.filled(5, VtCellAttributes.none),
        isDirty: true,
        selectionStart: 1,
        selectionEnd: 3,
      );
      expect(row.isSelectedAt(0), isFalse);
      expect(row.isSelectedAt(1), isTrue);
      expect(row.isSelectedAt(2), isTrue);
      expect(row.isSelectedAt(3), isTrue);
      expect(row.isSelectedAt(4), isFalse);

      final placements = [
        _placement(imageId: 1, layer: ImageLayer.belowBackground, z: -2),
        _placement(
          imageId: 2,
          layer: ImageLayer.belowText,
          z: -1,
          cellOffsetX: 2,
        ),
        _placement(
          imageId: 3,
          layer: ImageLayer.aboveText,
          z: 1,
          cellOffsetX: 4,
        ),
      ];

      final frame = _makeFrame(
        painter,
        [row],
        cursor: const RenderCursor(
          style: VtCursorStyle.block,
          isVisible: true,
          isBlinking: false,
          isPasswordInput: false,
          position: GridPoint.viewport(4, 0),
        ),
        theme: theme,
        imagePlacements: placements,
        imagePlacementsGeneration: 1,
      );

      // Prime async image decoding so all 3 placements paint synchronously.
      await imageLayer.prime(frame);

      final (:canvas, :painted) = _paintFrame(painter, frame);
      expect(painted, isTrue);

      final selHex = 'rect:${selectionColor.toARGB32().toRadixString(16)}';
      final cursorHex = 'rect:${cursorColor.toARGB32().toRadixString(16)}';

      final lastParagraphIdx = canvas.drawOrder.lastIndexOf('paragraph');
      final aboveTextImageIdx = canvas.drawOrder.indexOf('image:4,0');
      final selectionIdx = canvas.drawOrder.indexOf(selHex);
      final cursorIdx = canvas.drawOrder.indexOf(cursorHex);

      expect(lastParagraphIdx, greaterThanOrEqualTo(0));
      expect(aboveTextImageIdx, greaterThan(lastParagraphIdx));
      expect(selectionIdx, greaterThan(aboveTextImageIdx));
      expect(cursorIdx, greaterThan(selectionIdx));

      final selRect = canvas.drawnRects
          .firstWhere(
            (entry) => entry.$2.toARGB32() == selectionColor.toARGB32(),
          )
          .$1;
      expect(selRect.left, closeTo(1 * painter.cellSize.width, 0.01));
      expect(selRect.width, closeTo(3 * painter.cellSize.width, 0.01));
      expect(selRect.top, closeTo(0, 0.01));
      expect(selRect.height, closeTo(painter.cellSize.height, 0.01));
    },
  );

  test(
    'VtViewport copies engine selection into VtFrameRow and paints highlight',
    () {
      const selectionColor = Color(0x883399FF);
      const theme = TerminalTheme(
        cursor: Color(0xFFFFFFFF),
        foreground: Color(0xFFE0E0E0),
        background: Color(0xFF101010),
        selection: selectionColor,
      );
      final terminal = VtTerminal(cols: 20, rows: 4);
      addTearDown(terminal.dispose);
      final viewport = VtViewport(terminal: terminal);
      addTearDown(viewport.dispose);
      final painter = TerminalPainter(theme: theme, textStyle: _kStyle);
      addTearDown(painter.dispose);

      terminal.write(
        Uint8List.fromList('hello world\r\nsecond line'.codeUnits),
      );
      terminal.selection = terminal.selectRange(
        const GridPoint.viewport(6, 0),
        const GridPoint.viewport(10, 0),
      );

      final frame = viewport.update();
      expect(frame.viewportRows[0].selectionStart, 6);
      expect(frame.viewportRows[0].selectionEnd, 10);
      expect(frame.viewportRows[1].selectionStart, isNull);
      expect(frame.viewportRows[1].selectionEnd, isNull);

      final (:canvas, painted: _) = _paintFrame(painter, frame, paintAll: true);

      final selRects = canvas.drawnRects
          .where((entry) => entry.$2.toARGB32() == selectionColor.toARGB32())
          .toList();
      expect(selRects.length, 1);
      expect(
        selRects.single.$1.left,
        closeTo(6 * painter.cellSize.width, 0.01),
      );
      expect(
        selRects.single.$1.width,
        closeTo(5 * painter.cellSize.width, 0.01),
      );
    },
  );

  group('WCAG contrast legibility', () {
    const darkTheme = TerminalTheme(
      cursor: Color(0xFFFFFFFF),
      foreground: Color(0xFFE4E4E4),
      background: Color(0xFF161616),
    );
    const lightTheme = TerminalTheme(
      cursor: Color(0xFF1F1F1F),
      foreground: Color(0xFF1F1F1F),
      background: Color(0xFFF6F6F4),
    );

    test('cell on default background is untouched', () async {
      const lowContrastInk = Color(0xFF222222);
      final painter = TerminalPainter(theme: darkTheme, textStyle: _kStyle);
      addTearDown(painter.dispose);

      final row = _makeRow(
        viewportY: 0,
        cells: const ['A'],
        widths: const [CellWidth.narrow],
        foregrounds: const [lowContrastInk],
        backgrounds: const [null],
      );
      final frame = _makeFrame(painter, [row], theme: darkTheme);

      final (:canvas, painted: _) = _paintFrame(painter, frame);
      expect(
        canvas.drawnRects.single.$2.toARGB32(),
        darkTheme.background.toARGB32(),
      );

      final actual = await _rasterizeParagraph(
        canvas.drawnParagraphs.single.$1,
      );
      final expected = await _rasterizeStyled(
        'A',
        _rawTextStyle(color: lowContrastInk),
      );
      expect(actual, expected);
    });

    test(
      'reverse-video cell adjusts in the background slot (glyph) and keeps highlight rect',
      () async {
        // Under reverse video, cellFg is painted as the background rect and
        // cellBg is painted as the glyph. Contrast adjustment nudges the glyph
        // (background slot) without flipping or altering the highlight rect.
        const cellFg = Color(0xFF282C34);
        const cellBg = Color(0xFF1F1F1F);
        final expectedGlyphColor = readable(cellBg, cellFg)!;
        expect(
          contrastRatio(expectedGlyphColor, cellFg),
          greaterThanOrEqualTo(4.5),
        );

        final painter = TerminalPainter(theme: lightTheme, textStyle: _kStyle);
        addTearDown(painter.dispose);

        final row = _makeRow(
          viewportY: 0,
          cells: const ['R'],
          widths: const [CellWidth.narrow],
          foregrounds: const [cellFg],
          backgrounds: const [cellBg],
          attributes: const [VtCellAttributes(inverse: true)],
        );
        final frame = _makeFrame(painter, [row], theme: lightTheme);

        final (:canvas, painted: _) = _paintFrame(painter, frame);
        // Highlight rect stays cellFg (never panel-flipped under reverse).
        expect(canvas.drawnRects.single.$2.toARGB32(), cellFg.toARGB32());

        final actual = await _rasterizeParagraph(
          canvas.drawnParagraphs.single.$1,
        );
        final expected = await _rasterizeStyled(
          'R',
          _rawTextStyle(color: expectedGlyphColor),
        );
        final unadjusted = await _rasterizeStyled(
          'R',
          _rawTextStyle(color: cellBg),
        );
        expect(actual, expected);
        expect(actual, isNot(unadjusted));
      },
    );

    test(
      'box-drawing cell in a fixed neutral gray is flipped on default background',
      () async {
        const darkLineGray = Color(0xFF3A3E46);
        const blueInk = Color(0xFF89B4FA);
        final flippedGray = flipPanel(darkLineGray, lightTheme.background)!;

        final painter = TerminalPainter(theme: lightTheme, textStyle: _kStyle);
        addTearDown(painter.dispose);

        // Col 0: fixed neutral gray box-drawing -> flipped.
        // Col 1: default (null) ink box-drawing -> untouched.
        // Col 2: coloured (blue) box-drawing -> untouched.
        final row = _makeRow(
          viewportY: 0,
          cells: const ['\u2500', '\u2500', '\u2500'],
          widths: const [CellWidth.narrow, CellWidth.narrow, CellWidth.narrow],
          foregrounds: const [darkLineGray, null, blueInk],
          backgrounds: const [null, null, null],
        );
        final frame = _makeFrame(painter, [row], theme: lightTheme);

        final (:canvas, painted: _) = _paintFrame(painter, frame);

        final actual0 = await _rasterizeParagraph(canvas.drawnParagraphs[0].$1);
        final actual1 = await _rasterizeParagraph(canvas.drawnParagraphs[1].$1);
        final actual2 = await _rasterizeParagraph(canvas.drawnParagraphs[2].$1);

        expect(
          actual0,
          await _rasterizeStyled('\u2500', _rawTextStyle(color: flippedGray)),
        );
        expect(
          actual0,
          isNot(
            await _rasterizeStyled(
              '\u2500',
              _rawTextStyle(color: darkLineGray),
            ),
          ),
        );
        expect(
          actual1,
          await _rasterizeStyled(
            '\u2500',
            _rawTextStyle(color: lightTheme.foreground),
          ),
        );
        expect(
          actual2,
          await _rasterizeStyled('\u2500', _rawTextStyle(color: blueInk)),
        );
      },
    );

    test(
      'repro guard: dark theme cell with #282c34 bg and #1f1f1f fg paints at >= 4.5:1',
      () async {
        const boxBg = Color(0xFF282C34);
        const rawFg = Color(0xFF1F1F1F);
        expect(contrastRatio(rawFg, boxBg), lessThan(1.5));
        final adjustedFg = readable(rawFg, boxBg)!;
        expect(contrastRatio(adjustedFg, boxBg), greaterThanOrEqualTo(4.5));

        final terminal = VtTerminal(cols: 16, rows: 1);
        addTearDown(terminal.dispose);
        final viewport = VtViewport(terminal: terminal);
        addTearDown(viewport.dispose);
        final painter = TerminalPainter(theme: darkTheme, textStyle: _kStyle);
        addTearDown(painter.dispose);

        terminal.write(
          Uint8List.fromList(
            '\x1b[48;2;40;44;52m\x1b[38;2;31;31;31mX\x1b[0m'.codeUnits,
          ),
        );
        final frame = viewport.update();

        final (:canvas, painted: _) = _paintFrame(
          painter,
          frame,
          paintAll: true,
        );

        expect(canvas.drawnRects.first.$2.toARGB32(), boxBg.toARGB32());

        final actual = await _rasterizeParagraph(
          canvas.drawnParagraphs.first.$1,
        );
        expect(
          actual,
          await _rasterizeStyled('X', _rawTextStyle(color: adjustedFg)),
        );
        expect(
          actual,
          isNot(await _rasterizeStyled('X', _rawTextStyle(color: rawFg))),
        );
      },
    );

    test(
      'minimumContrastRatio: 1 disables contrast adjustment and panel flip',
      () async {
        const boxBg = Color(0xFF282C34);
        const darkInk = Color(0xFF1F1F1F);

        final painter = TerminalPainter(
          theme: lightTheme,
          textStyle: _kStyle,
          minimumContrastRatio: 1.0,
        );
        addTearDown(painter.dispose);

        final row = _makeRow(
          viewportY: 0,
          cells: const ['A'],
          widths: const [CellWidth.narrow],
          foregrounds: const [darkInk],
          backgrounds: const [boxBg],
        );
        final frame = _makeFrame(painter, [row], theme: lightTheme);

        final (:canvas, painted: _) = _paintFrame(painter, frame);
        // Neither panel flip nor contrast push occurred.
        expect(canvas.drawnRects.single.$2.toARGB32(), boxBg.toARGB32());

        final actual = await _rasterizeParagraph(
          canvas.drawnParagraphs.single.$1,
        );
        expect(
          actual,
          await _rasterizeStyled('A', _rawTextStyle(color: darkInk)),
        );

        // Raising minimumContrastRatio via setter clears caches and enables
        // panel flip + contrast adjustment.
        painter.minimumContrastRatio = kDefaultMinimumContrastRatio;
        final (canvas: canvas2, painted: _) = _paintFrame(painter, frame);
        final expectedFlippedBg = flipPanel(boxBg, lightTheme.background)!;
        expect(
          canvas2.drawnRects.single.$2.toARGB32(),
          expectedFlippedBg.toARGB32(),
        );
      },
    );

    test(
      'bounds contrast and line-flip caches under 24-bit truecolor churn',
      () {
        final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
        addTearDown(painter.dispose);

        final recorder = PictureRecorder();
        final canvas = RecordingCanvas(Canvas(recorder));
        try {
          // Paint more than maxColorCacheEntries unique (fg, bg) pairs with own
          // background and unique box-drawing foreground colors.
          const total = TerminalPainter.maxColorCacheEntries + 128;
          for (var i = 0; i < total; i++) {
            final color = Color(0xFF000000 | (i + 1));
            final row = _makeRow(
              viewportY: 0,
              cells: const <String>['A', '─'],
              widths: const <CellWidth>[CellWidth.narrow, CellWidth.narrow],
              foregrounds: <Color?>[color, color],
              backgrounds: const <Color?>[Color(0xFF202020), null],
            );
            final frame = _makeFrame(painter, <VtFrameRow>[
              row,
            ], theme: _kTheme);
            painter.paint(canvas, frame, offset: Offset.zero, paintAll: true);
          }
        } finally {
          recorder.endRecording().dispose();
        }

        expect(
          painter.contrastCacheLength,
          lessThanOrEqualTo(TerminalPainter.maxColorCacheEntries),
        );
        expect(
          painter.lineFlipCacheLength,
          lessThanOrEqualTo(TerminalPainter.maxColorCacheEntries),
        );
        expect(painter.contrastCacheLength, greaterThan(0));
        expect(painter.lineFlipCacheLength, greaterThan(0));
      },
    );

    test('paragraph cache distinguishes cells by value-typed record keys', () {
      final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
      addTearDown(painter.dispose);

      final recorder = PictureRecorder();
      final canvas = RecordingCanvas(Canvas(recorder));
      try {
        painter.paintCellForeground(
          canvas,
          Offset.zero,
          text: 'A',
          width: CellWidth.narrow,
          foreground: const Color(0xFFFF0000),
        );
        painter.paintCellForeground(
          canvas,
          Offset.zero,
          text: 'A',
          width: CellWidth.narrow,
          foreground: const Color(0xFFFF0000),
        );
        expect(painter.paragraphCacheLength, 1);

        painter.paintCellForeground(
          canvas,
          Offset.zero,
          text: 'A',
          width: CellWidth.narrow,
          foreground: const Color(0xFF00FF00),
        );
        painter.paintCellForeground(
          canvas,
          Offset.zero,
          text: 'A',
          width: CellWidth.narrow,
          foreground: const Color(0xFFFF0000),
          attributes: const VtCellAttributes(bold: true),
        );
        expect(painter.paragraphCacheLength, 3);
      } finally {
        recorder.endRecording().dispose();
      }
    });
  });

  group('Kitty graphics HiDPI scaling', () {
    test(
      'destinationRectFor defaults to 1.0 scale, applies explicit scaleX/scaleY, and leaves sourceRectFor unscaled',
      () {
        final placement = _placement(
          imageId: 1,
          layer: ImageLayer.aboveText,
          z: 0,
          viewportCol: 3,
          viewportRow: 2,
          gridCols: 4,
          gridRows: 2,
          cellOffsetX: 6,
          cellOffsetY: 9,
          pixelWidth: 80,
          pixelHeight: 60,
          sourceX: 12,
          sourceY: 18,
          sourceWidth: 128,
          sourceHeight: 96,
        );
        const cellSize = Size(10, 20);
        const offset = Offset(5, 7);

        expect(
          TerminalImageLayer.destinationRectFor(
            placement,
            cellSize: cellSize,
            offset: offset,
          ),
          const Rect.fromLTWH(5 + 30 + 6, 7 + 40 + 9, 80, 60),
        );

        expect(
          TerminalImageLayer.destinationRectFor(
            placement,
            cellSize: cellSize,
            offset: offset,
            scaleX: 0.5,
            scaleY: 1 / 3,
          ),
          const Rect.fromLTWH(5 + 30 + 3, 7 + 40 + 3, 40, 20),
        );

        // sourceRectFor stays strictly in decoded ui.Image source texels.
        expect(
          TerminalImageLayer.sourceRectFor(placement),
          const Rect.fromLTWH(12, 18, 128, 96),
        );
      },
    );

    test(
      'paintLayer preserves 1x behavior and scales 2x and 3x HiDPI placements to exact logical cell bounds',
      () async {
        final rgba4x4 = Uint8List(4 * 4 * 4)..fillRange(0, 4 * 4 * 4, 0xFF);
        final imageLayer = TerminalImageLayer(
          pixelResolver: (_) => VtImagePixels(
            bytes: rgba4x4,
            width: 4,
            height: 4,
            format: KittyImageFormat.rgba,
          ),
        );
        addTearDown(imageLayer.dispose);

        final painter = TerminalPainter(
          theme: _kTheme,
          textStyle: _kStyle,
          imageLayer: imageLayer,
        );
        addTearDown(painter.dispose);

        const cols = 10;
        const rows = 4;
        const imgCols = 4;
        const imgRows = 2;
        const viewportCol = 2;
        const viewportRow = 1;
        const offset = Offset(11, 13);
        final cell = painter.cellSize;

        final viewportRows = [
          for (var y = 0; y < rows; y++)
            _makeRow(
              viewportY: y,
              cells: List<String>.filled(cols, 'a'),
              widths: List<CellWidth>.filled(cols, CellWidth.narrow),
            ),
        ];

        for (final dpr in [1.0, 2.0, 3.0]) {
          final cellWidthPx = (cell.width * dpr).round();
          final cellHeightPx = (cell.height * dpr).round();
          final frameWidthPx = (cols * cellWidthPx).toDouble();
          final frameHeightPx = (rows * cellHeightPx).toDouble();
          final expectedScaleX = (cols * cell.width) / frameWidthPx;
          final expectedScaleY = (rows * cell.height) / frameHeightPx;
          const cellOffsetX = 6;
          const cellOffsetY = 9;

          final placement = _placement(
            imageId: 42,
            layer: ImageLayer.aboveText,
            z: 1,
            viewportCol: viewportCol,
            viewportRow: viewportRow,
            gridCols: imgCols,
            gridRows: imgRows,
            cellOffsetX: cellOffsetX,
            cellOffsetY: cellOffsetY,
            pixelWidth: imgCols * cellWidthPx,
            pixelHeight: imgRows * cellHeightPx,
            sourceX: 1,
            sourceY: 1,
            sourceWidth: 3,
            sourceHeight: 2,
          );

          final frame = _makeFrame(
            painter,
            viewportRows,
            cols: cols,
            widthPx: frameWidthPx,
            heightPx: frameHeightPx,
            imagePlacements: [placement],
            imagePlacementsGeneration: dpr.toInt(),
          );

          await imageLayer.prime(frame);
          final (:canvas, :painted) = _paintFrame(
            painter,
            frame,
            offset: offset,
            paintAll: true,
          );
          expect(painted, isTrue);
          expect(canvas.drawnImageRects.length, 1);

          final (_, src, dst) = canvas.drawnImageRects.single;
          // Source rect stays unscaled in decoded ui.Image texels.
          expect(src, const Rect.fromLTWH(1, 1, 3, 2));
          // Destination rect matches exact logical cell dimensions and scaled offsets.
          expect(
            dst.left,
            closeTo(
              offset.dx +
                  viewportCol * cell.width +
                  cellOffsetX * expectedScaleX,
              1e-6,
            ),
            reason: 'dpr=$dpr left',
          );
          expect(
            dst.top,
            closeTo(
              offset.dy +
                  viewportRow * cell.height +
                  cellOffsetY * expectedScaleY,
              1e-6,
            ),
            reason: 'dpr=$dpr top',
          );
          expect(
            dst.width,
            closeTo(imgCols * cell.width, 1e-6),
            reason: 'dpr=$dpr width',
          );
          expect(
            dst.height,
            closeTo(imgRows * cell.height, 1e-6),
            reason: 'dpr=$dpr height',
          );
        }
      },
    );

    test(
      'paintLayer cancels fractional DPR integer cell-rounding error (e.g. 8.4x17.3 at 2.625x)',
      () async {
        final rgba8x6 = Uint8List(8 * 6 * 4)..fillRange(0, 8 * 6 * 4, 0xFF);
        final imageLayer = TerminalImageLayer(
          pixelResolver: (_) => VtImagePixels(
            bytes: rgba8x6,
            width: 8,
            height: 6,
            format: KittyImageFormat.rgba,
          ),
        );
        addTearDown(imageLayer.dispose);

        const cellSize = Size(8.4, 17.3);
        const dpr = 2.625;
        const cols = 80;
        const rows = 24;
        final cellWidthPx = (cellSize.width * dpr)
            .round(); // 22 (22.05 rounded)
        final cellHeightPx = (cellSize.height * dpr)
            .round(); // 45 (45.4125 rounded)

        const imgCols = 12;
        const imgRows = 5;
        const viewportCol = 10;
        const viewportRow = 3;
        const cellOffsetX = 7;
        const cellOffsetY = 11;
        const offset = Offset(4.5, 6.25);

        final placement = _placement(
          imageId: 7,
          layer: ImageLayer.belowText,
          z: -1,
          viewportCol: viewportCol,
          viewportRow: viewportRow,
          gridCols: imgCols,
          gridRows: imgRows,
          cellOffsetX: cellOffsetX,
          cellOffsetY: cellOffsetY,
          pixelWidth: imgCols * cellWidthPx,
          pixelHeight: imgRows * cellHeightPx,
          sourceX: 2,
          sourceY: 1,
          sourceWidth: 6,
          sourceHeight: 5,
        );

        final frame = VtFrame(
          cols: cols,
          rows: rows,
          widthPx: (cols * cellWidthPx).toDouble(),
          heightPx: (rows * cellHeightPx).toDouble(),
          viewportRows: const [],
          cursor: null,
          defaultForeground: _kTheme.foreground,
          defaultBackground: _kTheme.background,
          dirty: RenderDirtyState.full,
          dirtyRowIndices: const [],
          imagePlacements: [placement],
          imagePlacementsGeneration: 1,
        );

        await imageLayer.prime(frame);

        final recorder = PictureRecorder();
        final canvas = RecordingCanvas(Canvas(recorder));
        try {
          imageLayer.paintLayer(
            canvas,
            frame,
            ImageLayer.belowText,
            cellSize: cellSize,
            offset: offset,
          );
        } finally {
          recorder.endRecording().dispose();
        }

        expect(canvas.drawnImageRects.length, 1);
        final (_, src, dst) = canvas.drawnImageRects.single;
        final expectedScaleX = cellSize.width / cellWidthPx;
        final expectedScaleY = cellSize.height / cellHeightPx;

        expect(src, const Rect.fromLTWH(2, 1, 6, 5));
        expect(
          dst.left,
          closeTo(
            offset.dx +
                viewportCol * cellSize.width +
                cellOffsetX * expectedScaleX,
            1e-9,
          ),
        );
        expect(
          dst.top,
          closeTo(
            offset.dy +
                viewportRow * cellSize.height +
                cellOffsetY * expectedScaleY,
            1e-9,
          ),
        );
        expect(dst.width, closeTo(imgCols * cellSize.width, 1e-9));
        expect(dst.height, closeTo(imgRows * cellSize.height, 1e-9));
      },
    );

    test(
      'paintLayer falls back to 1.0 scale without NaN/Infinity when frame widthPx/heightPx is zero or invalid',
      () async {
        final rgba2x2 = Uint8List(2 * 2 * 4)..fillRange(0, 2 * 2 * 4, 0xFF);
        final imageLayer = TerminalImageLayer(
          pixelResolver: (_) => VtImagePixels(
            bytes: rgba2x2,
            width: 2,
            height: 2,
            format: KittyImageFormat.rgba,
          ),
        );
        addTearDown(imageLayer.dispose);

        const cellSize = Size(10, 20);
        final placement = _placement(
          imageId: 9,
          layer: ImageLayer.aboveText,
          z: 0,
          viewportCol: 1,
          viewportRow: 2,
          cellOffsetX: 3,
          cellOffsetY: 4,
          pixelWidth: 24,
          pixelHeight: 16,
          sourceWidth: 2,
          sourceHeight: 2,
        );

        for (final dims in const [
          (0.0, 0.0),
          (-10.0, -20.0),
          (double.nan, double.infinity),
        ]) {
          final frame = VtFrame(
            cols: 10,
            rows: 5,
            widthPx: dims.$1,
            heightPx: dims.$2,
            viewportRows: const [],
            cursor: null,
            defaultForeground: _kTheme.foreground,
            defaultBackground: _kTheme.background,
            dirty: RenderDirtyState.full,
            dirtyRowIndices: const [],
            imagePlacements: [placement],
            imagePlacementsGeneration: 1,
          );

          await imageLayer.prime(frame);

          final recorder = PictureRecorder();
          final canvas = RecordingCanvas(Canvas(recorder));
          try {
            imageLayer.paintLayer(
              canvas,
              frame,
              ImageLayer.aboveText,
              cellSize: cellSize,
            );
          } finally {
            recorder.endRecording().dispose();
          }

          expect(canvas.drawnImageRects.length, 1);
          final (_, _, dst) = canvas.drawnImageRects.single;
          expect(dst.left.isFinite, isTrue);
          expect(dst.top.isFinite, isTrue);
          expect(dst.width.isFinite, isTrue);
          expect(dst.height.isFinite, isTrue);
          expect(dst, const Rect.fromLTWH(10 + 3, 40 + 4, 24, 16));
        }
      },
    );
  });
}
