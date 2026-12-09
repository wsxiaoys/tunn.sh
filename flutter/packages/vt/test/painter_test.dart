// ignore_for_file: avoid_print

import 'dart:typed_data';
import 'dart:ui';

import 'package:flutter/painting.dart' show TextDecoration, TextStyle;
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

/// Records draw calls while forwarding them to a real [PictureRecorder] canvas
/// so tests verify both real Skia recording (no exceptions) and exact draw
/// counts / geometry.
class _RecordingCanvas implements Canvas {
  _RecordingCanvas(this._inner);

  final Canvas _inner;

  final List<(Rect, Color)> drawnRects = [];
  final List<(Paragraph, Offset)> drawnParagraphs = [];
  final List<Offset> drawnParagraphOffsets = [];
  final List<(Offset, Offset, Color)> drawnLines = [];
  final List<(Image, Rect, Rect)> drawnImageRects = [];
  final List<String> drawOrder = [];

  @override
  void drawRect(Rect rect, Paint paint) {
    drawnRects.add((rect, paint.color));
    drawOrder.add('rect:${paint.color.toARGB32().toRadixString(16)}');
    _inner.drawRect(rect, paint);
  }

  @override
  void drawParagraph(Paragraph paragraph, Offset offset) {
    drawnParagraphs.add((paragraph, offset));
    drawnParagraphOffsets.add(offset);
    drawOrder.add('paragraph');
    _inner.drawParagraph(paragraph, offset);
  }

  @override
  void drawLine(Offset p1, Offset p2, Paint paint) {
    drawnLines.add((p1, p2, paint.color));
    drawOrder.add('line');
    _inner.drawLine(p1, p2, paint);
  }

  @override
  void drawImageRect(Image image, Rect src, Rect dst, Paint paint) {
    drawnImageRects.add((image, src, dst));
    drawOrder.add('image:${dst.left.round()},${dst.top.round()}');
    _inner.drawImageRect(image, src, dst, paint);
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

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

void main() {
  test('paints wide cell once, skips spacerTail, and applies default fallback', () {
    final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
    final recorder = PictureRecorder();
    final canvas = _RecordingCanvas(Canvas(recorder));
    try {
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

      final frame = VtFrame(
        cols: 4,
        rows: 1,
        widthPx: painter.cellSize.width * 4,
        heightPx: painter.cellSize.height,
        viewportRows: [row],
        cursor: null,
        defaultForeground: defaultFg,
        defaultBackground: defaultBg,
        dirty: RenderDirtyState.full,
        dirtyRowIndices: const [0],
      );

      final painted = painter.paint(canvas, frame);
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
      expect(canvas.drawnRects[1].$1, Rect.fromLTWH(cellW, 0, cellW * 2, cellH));
      expect(canvas.drawnRects[1].$2.toARGB32(), customBg.toARGB32());
      expect(canvas.drawnParagraphOffsets[1], Offset(cellW, 0));

      // Column 3: narrow cell after skipped spacerTail at column 2.
      expect(
        canvas.drawnRects[2].$1,
        Rect.fromLTWH(cellW * 3, 0, cellW, cellH),
      );
      expect(canvas.drawnRects[2].$2.toARGB32(), defaultBg.toARGB32());
      expect(canvas.drawnParagraphOffsets[2], Offset(cellW * 3, 0));

      final picture = recorder.endRecording();
      picture.dispose();
    } finally {
      painter.dispose();
    }
  });

  test('clean frame returns early without issuing any draw calls', () {
    final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
    final recorder = PictureRecorder();
    final canvas = _RecordingCanvas(Canvas(recorder));
    try {
      final row = _makeRow(
        viewportY: 0,
        cells: const ['X'],
        widths: const [CellWidth.narrow],
        isDirty: false,
      );
      final frame = VtFrame(
        cols: 1,
        rows: 1,
        widthPx: painter.cellSize.width,
        heightPx: painter.cellSize.height,
        viewportRows: [row],
        cursor: const RenderCursor(
          style: VtCursorStyle.block,
          isVisible: true,
          isBlinking: false,
          isPasswordInput: false,
          position: GridPoint.viewport(0, 0),
        ),
        defaultForeground: _kTheme.foreground,
        defaultBackground: _kTheme.background,
        dirty: RenderDirtyState.clean,
        dirtyRowIndices: const [],
      );

      final painted = painter.paint(canvas, frame);
      expect(painted, isFalse);
      expect(canvas.drawnRects, isEmpty);
      expect(canvas.drawnParagraphOffsets, isEmpty);
      expect(canvas.drawnLines, isEmpty);

      final picture = recorder.endRecording();
      picture.dispose();
    } finally {
      painter.dispose();
    }
  });

  test('partial frame paints only dirtyRowIndices and visible cursor', () {
    final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
    final recorder = PictureRecorder();
    final canvas = _RecordingCanvas(Canvas(recorder));
    try {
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

      final frame = VtFrame(
        cols: 1,
        rows: 3,
        widthPx: painter.cellSize.width,
        heightPx: painter.cellSize.height * 3,
        viewportRows: rows,
        cursor: const RenderCursor(
          style: VtCursorStyle.underline,
          isVisible: true,
          isBlinking: false,
          isPasswordInput: false,
          position: GridPoint.viewport(0, 1),
        ),
        defaultForeground: _kTheme.foreground,
        defaultBackground: _kTheme.background,
        dirty: RenderDirtyState.partial,
        dirtyRowIndices: const [1],
      );

      final painted = painter.paint(canvas, frame);
      expect(painted, isTrue);

      // Only row 1 was painted: 1 cell rect, 1 paragraph, 1 underline cursor.
      expect(canvas.drawnRects.length, 1);
      expect(canvas.drawnParagraphOffsets, [Offset(0, painter.cellSize.height)]);
      expect(canvas.drawnLines.length, 1);

      final picture = recorder.endRecording();
      picture.dispose();
    } finally {
      painter.dispose();
    }
  });

  test('block cursor on wide cell head spans two cells', () {
    final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
    final recorder = PictureRecorder();
    final canvas = _RecordingCanvas(Canvas(recorder));
    try {
      final cellW = painter.cellSize.width;
      final cellH = painter.cellSize.height;

      // 3 columns: 'A' (narrow), '中' (wide head at col 1), '' (spacerTail at col 2).
      final row = _makeRow(
        viewportY: 0,
        cells: const ['A', '\u4e2d', ''],
        widths: const [
          CellWidth.narrow,
          CellWidth.wide,
          CellWidth.spacerTail,
        ],
      );

      final frame = VtFrame(
        cols: 3,
        rows: 1,
        widthPx: cellW * 3,
        heightPx: cellH,
        viewportRows: [row],
        cursor: const RenderCursor(
          style: VtCursorStyle.block,
          isVisible: true,
          isBlinking: false,
          isPasswordInput: false,
          position: GridPoint.viewport(1, 0),
        ),
        defaultForeground: _kTheme.foreground,
        defaultBackground: _kTheme.background,
        dirty: RenderDirtyState.full,
        dirtyRowIndices: const [0],
      );

      final painted = painter.paint(canvas, frame);
      expect(painted, isTrue);

      final cursorRects = [
        for (final (rect, color) in canvas.drawnRects)
          if (color.toARGB32() == _kTheme.cursor.toARGB32()) rect,
      ];
      expect(cursorRects, [Rect.fromLTWH(cellW, 0, cellW * 2, cellH)]);

      final picture = recorder.endRecording();
      picture.dispose();
    } finally {
      painter.dispose();
    }
  });

  test('block cursor on wide cell tail aligns to head and spans two cells', () {
    final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
    final recorder = PictureRecorder();
    final canvas = _RecordingCanvas(Canvas(recorder));
    try {
      final cellW = painter.cellSize.width;
      final cellH = painter.cellSize.height;

      final row = _makeRow(
        viewportY: 0,
        cells: const ['A', '\u4e2d', ''],
        widths: const [
          CellWidth.narrow,
          CellWidth.wide,
          CellWidth.spacerTail,
        ],
      );

      final frame = VtFrame(
        cols: 3,
        rows: 1,
        widthPx: cellW * 3,
        heightPx: cellH,
        viewportRows: [row],
        cursor: const RenderCursor(
          style: VtCursorStyle.block,
          isVisible: true,
          isBlinking: false,
          isPasswordInput: false,
          position: GridPoint.viewport(2, 0),
          isOnWideTail: true,
        ),
        defaultForeground: _kTheme.foreground,
        defaultBackground: _kTheme.background,
        dirty: RenderDirtyState.full,
        dirtyRowIndices: const [0],
      );

      final painted = painter.paint(canvas, frame);
      expect(painted, isTrue);

      final cursorRects = [
        for (final (rect, color) in canvas.drawnRects)
          if (color.toARGB32() == _kTheme.cursor.toARGB32()) rect,
      ];
      expect(cursorRects, [Rect.fromLTWH(cellW, 0, cellW * 2, cellH)]);

      final picture = recorder.endRecording();
      picture.dispose();
    } finally {
      painter.dispose();
    }
  });

  test('paints bold, italic, underline, strikethrough, faint, inverse, and invisible', () async {
    final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
    final recorder = PictureRecorder();
    final canvas = _RecordingCanvas(Canvas(recorder));
    try {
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

      final frame = VtFrame(
        cols: 6,
        rows: 1,
        widthPx: painter.cellSize.width * 6,
        heightPx: painter.cellSize.height,
        viewportRows: [row],
        cursor: null,
        defaultForeground: defaultFg,
        defaultBackground: defaultBg,
        dirty: RenderDirtyState.full,
        dirtyRowIndices: const [0],
      );

      final painted = painter.paint(canvas, frame);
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

      print('default TextStyle: $expectedDefaultStyle');
      print('styled  TextStyle: $expectedStyledStyle');
      print('faint   TextStyle: $expectedFaintStyle');
      print('inverse TextStyle: $expectedInverseStyle');

      // Compare rasterized bytes of each drawn Paragraph against independently
      // built expected Paragraphs.
      final expectedParagraphs = [
        _buildParagraph('A', expectedDefaultStyle),
        _buildParagraph('A', expectedStyledStyle),
        _buildParagraph('A', expectedBoldStyle),
        _buildParagraph('A', expectedFaintStyle),
        _buildParagraph('A', expectedInverseStyle),
      ];
      try {
        final actualBytes = <Uint8List>[];
        for (var i = 0; i < expectedParagraphs.length; i++) {
          final actual = await _rasterizeParagraph(canvas.drawnParagraphs[i].$1);
          final expected = await _rasterizeParagraph(expectedParagraphs[i]);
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
      } finally {
        for (final p in expectedParagraphs) {
          p.dispose();
        }
      }

      final picture = recorder.endRecording();
      picture.dispose();
    } finally {
      painter.dispose();
    }
  });

  test('default-path guard: VtCellAttributes.none matches pre-change default output', () async {
    final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
    final recorder = PictureRecorder();
    final canvas = _RecordingCanvas(Canvas(recorder));
    try {
      const defaultFg = Color(0xFFCCCCCC);
      const defaultBg = Color(0xFF181818);

      final defaultStyle = _kStyle.toTextStyle(color: defaultFg);
      final preChangeStyle = TextStyle(
        fontSize: _kStyle.fontSize,
        height: _kStyle.height,
        fontFamily: _kStyle.fontFamily,
        fontFamilyFallback: _kStyle.fontFamilyFallback,
        color: defaultFg,
        fontWeight: FontWeight.normal,
        fontStyle: FontStyle.normal,
        decoration: TextDecoration.none,
      );
      expect(defaultStyle, preChangeStyle);
      expect(defaultStyle.fontWeight, FontWeight.normal);
      expect(defaultStyle.fontStyle, FontStyle.normal);
      expect(defaultStyle.decoration, TextDecoration.none);
      expect(defaultStyle.decorationColor, isNull);

      final row = _makeRow(
        viewportY: 0,
        cells: const ['H'],
        widths: const [CellWidth.narrow],
        attributes: const [VtCellAttributes.none],
      );
      final frame = VtFrame(
        cols: 1,
        rows: 1,
        widthPx: painter.cellSize.width,
        heightPx: painter.cellSize.height,
        viewportRows: [row],
        cursor: null,
        defaultForeground: defaultFg,
        defaultBackground: defaultBg,
        dirty: RenderDirtyState.full,
        dirtyRowIndices: const [0],
      );

      expect(painter.paint(canvas, frame), isTrue);
      expect(canvas.drawnParagraphs.length, 1);

      final preChangeParagraph = _buildParagraph('H', preChangeStyle);
      try {
        final actualBytes = await _rasterizeParagraph(
          canvas.drawnParagraphs[0].$1,
        );
        final expectedBytes = await _rasterizeParagraph(preChangeParagraph);
        expect(actualBytes, expectedBytes);
      } finally {
        preChangeParagraph.dispose();
      }

      final picture = recorder.endRecording();
      picture.dispose();
    } finally {
      painter.dispose();
    }
  });

  test(
    'toTextStyle maps each attribute flag to the raw TextStyle (independent oracle)',
    () {
      const style = _kStyle;
      const fg = Color(0xFFABCDEF);
      const ul = Color(0xFF00FF00);

      // (flag args, expected raw TextStyle, human label)
      final cases = <(String, TextStyle Function(), TextStyle)>[
        (
          'plain',
          () => style.toTextStyle(color: fg),
          _rawTextStyle(color: fg),
        ),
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
          () => style.toTextStyle(
            color: fg,
            underline: true,
            overline: true,
          ),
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
          () => style.toTextStyle(
            color: fg,
            strikethrough: true,
            overline: true,
          ),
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
        print('$label -> $actual');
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
        style.toTextStyle(color: fg, underline: true, decorationColor: ul)
            .decorationColor,
        ul,
      );
    },
  );

  test(
    'painter drops underlineColor when cell is not underlined',
    () async {
      final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
      final recorder = PictureRecorder();
      final canvas = _RecordingCanvas(Canvas(recorder));
      try {
        const defaultFg = Color(0xFFEEEEEE);
        const defaultBg = Color(0xFF112233);
        const ulColor = Color(0xFF00FF00);

        final row = _makeRow(
          viewportY: 0,
          cells: const ['A'],
          widths: const [CellWidth.narrow],
          attributes: const [
            VtCellAttributes(
              strikethrough: true,
              underlineColor: ulColor,
            ),
          ],
        );
        final frame = VtFrame(
          cols: 1,
          rows: 1,
          widthPx: painter.cellSize.width,
          heightPx: painter.cellSize.height,
          viewportRows: [row],
          cursor: null,
          defaultForeground: defaultFg,
          defaultBackground: defaultBg,
          dirty: RenderDirtyState.full,
          dirtyRowIndices: const [0],
        );

        expect(painter.paint(canvas, frame), isTrue);
        expect(canvas.drawnParagraphs.length, 1);

        final expectedNoDecoColor = _buildParagraph(
          'A',
          _rawTextStyle(
            color: defaultFg,
            decoration: TextDecoration.lineThrough,
          ),
        );
        final wrongWithDecoColor = _buildParagraph(
          'A',
          _rawTextStyle(
            color: defaultFg,
            decoration: TextDecoration.lineThrough,
            decorationColor: ulColor,
          ),
        );
        try {
          final actual = await _rasterizeParagraph(canvas.drawnParagraphs[0].$1);
          final expected = await _rasterizeParagraph(expectedNoDecoColor);
          final wrong = await _rasterizeParagraph(wrongWithDecoColor);
          expect(actual, expected);
          expect(actual, isNot(wrong));
        } finally {
          expectedNoDecoColor.dispose();
          wrongWithDecoColor.dispose();
        }

        final picture = recorder.endRecording();
        picture.dispose();
      } finally {
        painter.dispose();
      }
    },
  );

  test(
    'paints Kitty image placement at expected rect and ImageLayer z-order, and evicts on generation bump',
    () async {
      final rgba2x2 = Uint8List.fromList([
        0xFF, 0x00, 0x00, 0xFF,
        0x00, 0xFF, 0x00, 0xFF,
        0x00, 0x00, 0xFF, 0xFF,
        0xFF, 0xFF, 0xFF, 0xFF,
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
      final painter = TerminalPainter(
        theme: _kTheme,
        textStyle: _kStyle,
        imageLayer: imageLayer,
      );
      try {
        final cellW = painter.cellSize.width;
        final cellH = painter.cellSize.height;

        final row = _makeRow(
          viewportY: 0,
          cells: const ['A', 'B', 'C'],
          widths: const [
            CellWidth.narrow,
            CellWidth.narrow,
            CellWidth.narrow,
          ],
        );

        // Single placement in belowText layer at cell (1, 0) + offset (3, 4),
        // painted as 12x10px from full 2x2 source.
        const placement = VtImagePlacement(
          protocol: ImageProtocol.kitty,
          imageId: 1,
          imageGeneration: 1,
          layer: ImageLayer.belowText,
          z: -1,
          viewportCol: 1,
          viewportRow: 0,
          gridCols: 2,
          gridRows: 1,
          cellOffsetX: 3,
          cellOffsetY: 4,
          pixelWidth: 12,
          pixelHeight: 10,
          sourceX: 0,
          sourceY: 0,
          sourceWidth: 2,
          sourceHeight: 2,
        );

        final frame1 = VtFrame(
          cols: 3,
          rows: 1,
          widthPx: cellW * 3,
          heightPx: cellH,
          viewportRows: [row],
          cursor: const RenderCursor(
            style: VtCursorStyle.block,
            isVisible: true,
            isBlinking: false,
            isPasswordInput: false,
            position: GridPoint.viewport(0, 0),
          ),
          defaultForeground: _kTheme.foreground,
          defaultBackground: _kTheme.background,
          dirty: RenderDirtyState.full,
          dirtyRowIndices: const [0],
          imagePlacements: const [placement],
          imagePlacementsGeneration: 1,
        );

        await imageLayer.prime(frame1);
        expect(imageLayer.cachedImageCount, 1);
        expect(imageLayer.containsImage(1, 1), isTrue);

        final recorder1 = PictureRecorder();
        final canvas1 = _RecordingCanvas(Canvas(recorder1));
        final painted1 = painter.paint(
          canvas1,
          frame1,
          offset: const Offset(5, 7),
        );
        expect(painted1, isTrue);

        // Exactly one drawImageRect at expected src/dst rects.
        expect(canvas1.drawnImageRects.length, 1);
        final (drawnImage1, src1, dst1) = canvas1.drawnImageRects.single;
        expect(src1, const Rect.fromLTWH(0, 0, 2, 2));
        expect(
          dst1,
          Rect.fromLTWH(5 + cellW + 3, 7 + 4, 12, 10),
        );

        // Verify ImageLayer.belowText z-order:
        // cell backgrounds (3 rects) -> image -> glyphs (3 paragraphs) -> cursor (1 rect).
        final bgHex = _kTheme.background.toARGB32().toRadixString(16);
        final cursorHex = _kTheme.cursor.toARGB32().toRadixString(16);
        final imgIdx = canvas1.drawOrder.indexWhere((e) => e.startsWith('image:'));
        final lastBgIdx = canvas1.drawOrder.lastIndexOf('rect:$bgHex');
        final firstParaIdx = canvas1.drawOrder.indexOf('paragraph');
        final cursorIdx = canvas1.drawOrder.indexOf('rect:$cursorHex');
        expect(imgIdx, greaterThan(lastBgIdx));
        expect(imgIdx, lessThan(firstParaIdx));
        expect(cursorIdx, greaterThan(firstParaIdx));

        final picture1 = recorder1.endRecording();
        picture1.dispose();

        // Generation bump: imageGeneration 1 -> 2, imagePlacementsGeneration 1 -> 2.
        // Eviction must drop and dispose the stale ui.Image handle immediately.
        const updatedPlacement = VtImagePlacement(
          protocol: ImageProtocol.kitty,
          imageId: 1,
          imageGeneration: 2,
          layer: ImageLayer.aboveText,
          z: 0,
          viewportCol: 0,
          viewportRow: 0,
          gridCols: 1,
          gridRows: 1,
          cellOffsetX: 0,
          cellOffsetY: 0,
          pixelWidth: 2,
          pixelHeight: 2,
          sourceX: 0,
          sourceY: 0,
          sourceWidth: 2,
          sourceHeight: 2,
        );
        final frame2 = VtFrame(
          cols: 3,
          rows: 1,
          widthPx: cellW * 3,
          heightPx: cellH,
          viewportRows: [row],
          cursor: null,
          defaultForeground: _kTheme.foreground,
          defaultBackground: _kTheme.background,
          dirty: RenderDirtyState.full,
          dirtyRowIndices: const [0],
          imagePlacements: const [updatedPlacement],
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

        final recorder2 = PictureRecorder();
        final canvas2 = _RecordingCanvas(Canvas(recorder2));
        expect(painter.paint(canvas2, frame2), isTrue);
        expect(canvas2.drawnImageRects.length, 1);
        final (drawnImage2, _, _) = canvas2.drawnImageRects.single;
        final imgIdx2 = canvas2.drawOrder.indexWhere((e) => e.startsWith('image:'));
        final lastParaIdx2 = canvas2.drawOrder.lastIndexOf('paragraph');
        expect(imgIdx2, greaterThan(lastParaIdx2));

        final picture2 = recorder2.endRecording();
        picture2.dispose();

        // Removing placements on a generation bump evicts and disposes image 2.
        final frame3 = VtFrame(
          cols: 3,
          rows: 1,
          widthPx: cellW * 3,
          heightPx: cellH,
          viewportRows: [row],
          cursor: null,
          defaultForeground: _kTheme.foreground,
          defaultBackground: _kTheme.background,
          dirty: RenderDirtyState.full,
          dirtyRowIndices: const [0],
          imagePlacementsGeneration: 3,
        );
        final recorder3 = PictureRecorder();
        final canvas3 = _RecordingCanvas(Canvas(recorder3));
        expect(painter.paint(canvas3, frame3), isTrue);
        expect(canvas3.drawnImageRects, isEmpty);
        expect(imageLayer.cachedImageCount, 0);
        expect(drawnImage2.debugDisposed, isTrue);

        final picture3 = recorder3.endRecording();
        picture3.dispose();
      } finally {
        imageLayer.dispose();
        painter.dispose();
      }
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
      final painter = TerminalPainter(
        theme: _kTheme,
        textStyle: _kStyle,
        imageLayer: imageLayer,
      );
      try {
        final cellW = painter.cellSize.width;
        final cellH = painter.cellSize.height;
        final row = _makeRow(
          viewportY: 0,
          cells: const ['X'],
          widths: const [CellWidth.narrow],
        );

        const belowBg = VtImagePlacement(
          protocol: ImageProtocol.kitty,
          imageId: 10,
          imageGeneration: 1,
          layer: ImageLayer.belowBackground,
          z: -2000000000,
          viewportCol: 0,
          viewportRow: 0,
          gridCols: 1,
          gridRows: 1,
          cellOffsetX: 1,
          cellOffsetY: 0,
          pixelWidth: 4,
          pixelHeight: 4,
          sourceX: 0,
          sourceY: 0,
          sourceWidth: 1,
          sourceHeight: 1,
        );
        const belowText = VtImagePlacement(
          protocol: ImageProtocol.kitty,
          imageId: 11,
          imageGeneration: 1,
          layer: ImageLayer.belowText,
          z: -1,
          viewportCol: 0,
          viewportRow: 0,
          gridCols: 1,
          gridRows: 1,
          cellOffsetX: 2,
          cellOffsetY: 0,
          pixelWidth: 4,
          pixelHeight: 4,
          sourceX: 0,
          sourceY: 0,
          sourceWidth: 1,
          sourceHeight: 1,
        );
        const aboveText = VtImagePlacement(
          protocol: ImageProtocol.kitty,
          imageId: 12,
          imageGeneration: 1,
          layer: ImageLayer.aboveText,
          z: 0,
          viewportCol: 0,
          viewportRow: 0,
          gridCols: 1,
          gridRows: 1,
          cellOffsetX: 3,
          cellOffsetY: 0,
          pixelWidth: 4,
          pixelHeight: 4,
          sourceX: 0,
          sourceY: 0,
          sourceWidth: 1,
          sourceHeight: 1,
        );
        const unknownProtocol = VtImagePlacement(
          protocol: ImageProtocol.unknown,
          imageId: 13,
          imageGeneration: 1,
          layer: ImageLayer.aboveText,
          z: 1,
          viewportCol: 0,
          viewportRow: 0,
          gridCols: 1,
          gridRows: 1,
          cellOffsetX: 4,
          cellOffsetY: 0,
          pixelWidth: 4,
          pixelHeight: 4,
          sourceX: 0,
          sourceY: 0,
          sourceWidth: 1,
          sourceHeight: 1,
        );

        final frame = VtFrame(
          cols: 1,
          rows: 1,
          widthPx: cellW,
          heightPx: cellH,
          viewportRows: [row],
          cursor: const RenderCursor(
            style: VtCursorStyle.block,
            isVisible: true,
            isBlinking: false,
            isPasswordInput: false,
            position: GridPoint.viewport(0, 0),
          ),
          defaultForeground: _kTheme.foreground,
          defaultBackground: _kTheme.background,
          dirty: RenderDirtyState.full,
          dirtyRowIndices: const [0],
          imagePlacements: const [aboveText, belowBg, unknownProtocol, belowText],
          imagePlacementsGeneration: 1,
        );

        await imageLayer.prime(frame);
        expect(imageLayer.cachedImageCount, 3);

        final recorder = PictureRecorder();
        final canvas = _RecordingCanvas(Canvas(recorder));
        expect(painter.paint(canvas, frame), isTrue);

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

        final picture = recorder.endRecording();
        picture.dispose();
      } finally {
        imageLayer.dispose();
        painter.dispose();
      }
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
      final painter = TerminalPainter(
        theme: _kTheme,
        textStyle: _kStyle,
        imageLayer: imageLayer,
      );
      try {
        final cellW = painter.cellSize.width;
        final cellH = painter.cellSize.height;
        final row = _makeRow(
          viewportY: 0,
          cells: const ['X'],
          widths: const [CellWidth.narrow],
        );

        // Two placements in the SAME ImageLayer (aboveText), deliberately
        // supplied with higher z first so paint order must sort by z ascending.
        const highZ = VtImagePlacement(
          protocol: ImageProtocol.kitty,
          imageId: 20,
          imageGeneration: 1,
          layer: ImageLayer.aboveText,
          z: 10,
          viewportCol: 0,
          viewportRow: 0,
          gridCols: 1,
          gridRows: 1,
          cellOffsetX: 10,
          cellOffsetY: 0,
          pixelWidth: 4,
          pixelHeight: 4,
          sourceX: 0,
          sourceY: 0,
          sourceWidth: 1,
          sourceHeight: 1,
        );
        const lowZ = VtImagePlacement(
          protocol: ImageProtocol.kitty,
          imageId: 21,
          imageGeneration: 1,
          layer: ImageLayer.aboveText,
          z: 2,
          viewportCol: 0,
          viewportRow: 0,
          gridCols: 1,
          gridRows: 1,
          cellOffsetX: 2,
          cellOffsetY: 0,
          pixelWidth: 4,
          pixelHeight: 4,
          sourceX: 0,
          sourceY: 0,
          sourceWidth: 1,
          sourceHeight: 1,
        );

        final frame = VtFrame(
          cols: 1,
          rows: 1,
          widthPx: cellW,
          heightPx: cellH,
          viewportRows: [row],
          cursor: null,
          defaultForeground: _kTheme.foreground,
          defaultBackground: _kTheme.background,
          dirty: RenderDirtyState.full,
          dirtyRowIndices: const [0],
          imagePlacements: const [highZ, lowZ],
          imagePlacementsGeneration: 1,
        );

        await imageLayer.prime(frame);
        expect(imageLayer.cachedImageCount, 2);

        final recorder = PictureRecorder();
        final canvas = _RecordingCanvas(Canvas(recorder));
        expect(painter.paint(canvas, frame), isTrue);

        expect(canvas.drawnImageRects.length, 2);
        // lowZ (z=2, offset x=2) must be painted before highZ (z=10, offset x=10).
        expect(
          canvas.drawnImageRects.map((entry) => entry.$3.left).toList(),
          [2.0, 10.0],
        );
        final imageDraws = canvas.drawOrder
            .where((entry) => entry.startsWith('image:'))
            .toList();
        expect(imageDraws, ['image:2,0', 'image:10,0']);

        final picture = recorder.endRecording();
        picture.dispose();
      } finally {
        imageLayer.dispose();
        painter.dispose();
      }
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
      final painter = TerminalPainter(
        theme: theme,
        textStyle: _kStyle,
        imageLayer: imageLayer,
      );

      try {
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

        const placements = [
          VtImagePlacement(
            protocol: ImageProtocol.kitty,
            imageId: 1,
            imageGeneration: 1,
            layer: ImageLayer.belowBackground,
            z: -2,
            viewportCol: 0,
            viewportRow: 0,
            gridCols: 1,
            gridRows: 1,
            cellOffsetX: 0,
            cellOffsetY: 0,
            pixelWidth: 4,
            pixelHeight: 4,
            sourceX: 0,
            sourceY: 0,
            sourceWidth: 1,
            sourceHeight: 1,
          ),
          VtImagePlacement(
            protocol: ImageProtocol.kitty,
            imageId: 2,
            imageGeneration: 1,
            layer: ImageLayer.belowText,
            z: -1,
            viewportCol: 0,
            viewportRow: 0,
            gridCols: 1,
            gridRows: 1,
            cellOffsetX: 2,
            cellOffsetY: 0,
            pixelWidth: 4,
            pixelHeight: 4,
            sourceX: 0,
            sourceY: 0,
            sourceWidth: 1,
            sourceHeight: 1,
          ),
          VtImagePlacement(
            protocol: ImageProtocol.kitty,
            imageId: 3,
            imageGeneration: 1,
            layer: ImageLayer.aboveText,
            z: 1,
            viewportCol: 0,
            viewportRow: 0,
            gridCols: 1,
            gridRows: 1,
            cellOffsetX: 4,
            cellOffsetY: 0,
            pixelWidth: 4,
            pixelHeight: 4,
            sourceX: 0,
            sourceY: 0,
            sourceWidth: 1,
            sourceHeight: 1,
          ),
        ];

        final frame = VtFrame(
          cols: 5,
          rows: 1,
          widthPx: 40,
          heightPx: 20,
          viewportRows: [row],
          cursor: const RenderCursor(
            style: VtCursorStyle.block,
            isVisible: true,
            isBlinking: false,
            isPasswordInput: false,
            position: GridPoint.viewport(4, 0),
          ),
          defaultForeground: theme.foreground,
          defaultBackground: theme.background,
          dirty: RenderDirtyState.full,
          dirtyRowIndices: const [0],
          imagePlacements: placements,
          imagePlacementsGeneration: 1,
        );

        // Prime async image decoding so all 3 placements paint synchronously.
        imageLayer.sync(frame);
        await Future<void>.delayed(const Duration(milliseconds: 50));

        final recorder = PictureRecorder();
        final canvas = _RecordingCanvas(Canvas(recorder));
        final painted = painter.paint(canvas, frame);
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

        final picture = recorder.endRecording();
        picture.dispose();
      } finally {
        imageLayer.dispose();
        painter.dispose();
      }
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
      final viewport = VtViewport(terminal: terminal);
      final painter = TerminalPainter(theme: theme, textStyle: _kStyle);

      try {
        terminal.write(Uint8List.fromList('hello world\r\nsecond line'.codeUnits));
        terminal.selection = terminal.selectRange(
          const GridPoint.viewport(6, 0),
          const GridPoint.viewport(10, 0),
        );

        final frame = viewport.update();
        expect(frame.viewportRows[0].selectionStart, 6);
        expect(frame.viewportRows[0].selectionEnd, 10);
        expect(frame.viewportRows[1].selectionStart, isNull);
        expect(frame.viewportRows[1].selectionEnd, isNull);

        final recorder = PictureRecorder();
        final canvas = _RecordingCanvas(Canvas(recorder));
        painter.paint(canvas, frame, paintAll: true);

        final selRects = canvas.drawnRects
            .where((entry) => entry.$2.toARGB32() == selectionColor.toARGB32())
            .toList();
        expect(selRects.length, 1);
        expect(selRects.single.$1.left, closeTo(6 * painter.cellSize.width, 0.01));
        expect(selRects.single.$1.width, closeTo(5 * painter.cellSize.width, 0.01));

        final picture = recorder.endRecording();
        picture.dispose();
      } finally {
        painter.dispose();
        viewport.dispose();
        terminal.dispose();
      }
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

    test(
      'cell with own background and unreadable ink is painted adjusted',
      () async {
        const boxBg = Color(0xFF282C34);
        const darkInk = Color(0xFF1F1F1F);
        final expectedInk = readable(darkInk, boxBg)!;
        expect(contrastRatio(expectedInk, boxBg), greaterThanOrEqualTo(4.5));

        final painter = TerminalPainter(theme: darkTheme, textStyle: _kStyle);
        final recorder = PictureRecorder();
        final canvas = _RecordingCanvas(Canvas(recorder));
        try {
          final row = _makeRow(
            viewportY: 0,
            cells: const ['A'],
            widths: const [CellWidth.narrow],
            foregrounds: const [darkInk],
            backgrounds: const [boxBg],
          );
          final frame = VtFrame(
            cols: 1,
            rows: 1,
            widthPx: painter.cellSize.width,
            heightPx: painter.cellSize.height,
            viewportRows: [row],
            cursor: null,
            defaultForeground: darkTheme.foreground,
            defaultBackground: darkTheme.background,
            dirty: RenderDirtyState.full,
            dirtyRowIndices: const [0],
          );

          painter.paint(canvas, frame);
          expect(canvas.drawnRects.single.$2.toARGB32(), boxBg.toARGB32());

          final adjustedPara = _buildParagraph(
            'A',
            _rawTextStyle(color: expectedInk),
          );
          final rawPara = _buildParagraph('A', _rawTextStyle(color: darkInk));
          try {
            final actual = await _rasterizeParagraph(
              canvas.drawnParagraphs.single.$1,
            );
            final expected = await _rasterizeParagraph(adjustedPara);
            final unadjusted = await _rasterizeParagraph(rawPara);
            expect(actual, expected);
            expect(actual, isNot(unadjusted));
          } finally {
            adjustedPara.dispose();
            rawPara.dispose();
          }

          final picture = recorder.endRecording();
          picture.dispose();
        } finally {
          painter.dispose();
        }
      },
    );

    test('cell on default background is untouched', () async {
      const lowContrastInk = Color(0xFF222222);
      final painter = TerminalPainter(theme: darkTheme, textStyle: _kStyle);
      final recorder = PictureRecorder();
      final canvas = _RecordingCanvas(Canvas(recorder));
      try {
        final row = _makeRow(
          viewportY: 0,
          cells: const ['A'],
          widths: const [CellWidth.narrow],
          foregrounds: const [lowContrastInk],
          backgrounds: const [null],
        );
        final frame = VtFrame(
          cols: 1,
          rows: 1,
          widthPx: painter.cellSize.width,
          heightPx: painter.cellSize.height,
          viewportRows: [row],
          cursor: null,
          defaultForeground: darkTheme.foreground,
          defaultBackground: darkTheme.background,
          dirty: RenderDirtyState.full,
          dirtyRowIndices: const [0],
        );

        painter.paint(canvas, frame);
        expect(
          canvas.drawnRects.single.$2.toARGB32(),
          darkTheme.background.toARGB32(),
        );

        final rawPara = _buildParagraph(
          'A',
          _rawTextStyle(color: lowContrastInk),
        );
        try {
          final actual = await _rasterizeParagraph(
            canvas.drawnParagraphs.single.$1,
          );
          final expected = await _rasterizeParagraph(rawPara);
          expect(actual, expected);
        } finally {
          rawPara.dispose();
        }

        final picture = recorder.endRecording();
        picture.dispose();
      } finally {
        painter.dispose();
      }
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
        final recorder = PictureRecorder();
        final canvas = _RecordingCanvas(Canvas(recorder));
        try {
          final row = _makeRow(
            viewportY: 0,
            cells: const ['R'],
            widths: const [CellWidth.narrow],
            foregrounds: const [cellFg],
            backgrounds: const [cellBg],
            attributes: const [VtCellAttributes(inverse: true)],
          );
          final frame = VtFrame(
            cols: 1,
            rows: 1,
            widthPx: painter.cellSize.width,
            heightPx: painter.cellSize.height,
            viewportRows: [row],
            cursor: null,
            defaultForeground: lightTheme.foreground,
            defaultBackground: lightTheme.background,
            dirty: RenderDirtyState.full,
            dirtyRowIndices: const [0],
          );

          painter.paint(canvas, frame);
          // Highlight rect stays cellFg (never panel-flipped under reverse).
          expect(canvas.drawnRects.single.$2.toARGB32(), cellFg.toARGB32());

          final expectedPara = _buildParagraph(
            'R',
            _rawTextStyle(color: expectedGlyphColor),
          );
          final unadjustedPara = _buildParagraph(
            'R',
            _rawTextStyle(color: cellBg),
          );
          try {
            final actual = await _rasterizeParagraph(
              canvas.drawnParagraphs.single.$1,
            );
            final expected = await _rasterizeParagraph(expectedPara);
            final unadjusted = await _rasterizeParagraph(unadjustedPara);
            expect(actual, expected);
            expect(actual, isNot(unadjusted));
          } finally {
            expectedPara.dispose();
            unadjustedPara.dispose();
          }

          final picture = recorder.endRecording();
          picture.dispose();
        } finally {
          painter.dispose();
        }
      },
    );

    test(
      'box-drawing cell in a fixed neutral gray is flipped on default background',
      () async {
        const darkLineGray = Color(0xFF3A3E46);
        const blueInk = Color(0xFF89B4FA);
        final flippedGray = flipPanel(darkLineGray, lightTheme.background)!;

        final painter = TerminalPainter(theme: lightTheme, textStyle: _kStyle);
        final recorder = PictureRecorder();
        final canvas = _RecordingCanvas(Canvas(recorder));
        try {
          // Col 0: fixed neutral gray box-drawing -> flipped.
          // Col 1: default (null) ink box-drawing -> untouched.
          // Col 2: coloured (blue) box-drawing -> untouched.
          final row = _makeRow(
            viewportY: 0,
            cells: const ['\u2500', '\u2500', '\u2500'],
            widths: const [
              CellWidth.narrow,
              CellWidth.narrow,
              CellWidth.narrow,
            ],
            foregrounds: const [darkLineGray, null, blueInk],
            backgrounds: const [null, null, null],
          );
          final frame = VtFrame(
            cols: 3,
            rows: 1,
            widthPx: painter.cellSize.width * 3,
            heightPx: painter.cellSize.height,
            viewportRows: [row],
            cursor: null,
            defaultForeground: lightTheme.foreground,
            defaultBackground: lightTheme.background,
            dirty: RenderDirtyState.full,
            dirtyRowIndices: const [0],
          );

          painter.paint(canvas, frame);

          final expectedFlipped = _buildParagraph(
            '\u2500',
            _rawTextStyle(color: flippedGray),
          );
          final unflipped = _buildParagraph(
            '\u2500',
            _rawTextStyle(color: darkLineGray),
          );
          final expectedDefault = _buildParagraph(
            '\u2500',
            _rawTextStyle(color: lightTheme.foreground),
          );
          final expectedBlue = _buildParagraph(
            '\u2500',
            _rawTextStyle(color: blueInk),
          );
          try {
            final actual0 = await _rasterizeParagraph(
              canvas.drawnParagraphs[0].$1,
            );
            final actual1 = await _rasterizeParagraph(
              canvas.drawnParagraphs[1].$1,
            );
            final actual2 = await _rasterizeParagraph(
              canvas.drawnParagraphs[2].$1,
            );

            expect(actual0, await _rasterizeParagraph(expectedFlipped));
            expect(actual0, isNot(await _rasterizeParagraph(unflipped)));
            expect(actual1, await _rasterizeParagraph(expectedDefault));
            expect(actual2, await _rasterizeParagraph(expectedBlue));
          } finally {
            expectedFlipped.dispose();
            unflipped.dispose();
            expectedDefault.dispose();
            expectedBlue.dispose();
          }

          final picture = recorder.endRecording();
          picture.dispose();
        } finally {
          painter.dispose();
        }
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
        final viewport = VtViewport(terminal: terminal);
        final painter = TerminalPainter(theme: darkTheme, textStyle: _kStyle);
        try {
          terminal.write(
            Uint8List.fromList(
              '\x1b[48;2;40;44;52m\x1b[38;2;31;31;31mX\x1b[0m'.codeUnits,
            ),
          );
          final frame = viewport.update();

          final recorder = PictureRecorder();
          final canvas = _RecordingCanvas(Canvas(recorder));
          painter.paint(canvas, frame, paintAll: true);

          expect(canvas.drawnRects.first.$2.toARGB32(), boxBg.toARGB32());

          final expectedPara = _buildParagraph(
            'X',
            _rawTextStyle(color: adjustedFg),
          );
          final unadjustedPara = _buildParagraph(
            'X',
            _rawTextStyle(color: rawFg),
          );
          try {
            final actual = await _rasterizeParagraph(
              canvas.drawnParagraphs.first.$1,
            );
            expect(actual, await _rasterizeParagraph(expectedPara));
            expect(actual, isNot(await _rasterizeParagraph(unadjustedPara)));
          } finally {
            expectedPara.dispose();
            unadjustedPara.dispose();
          }

          final picture = recorder.endRecording();
          picture.dispose();
        } finally {
          painter.dispose();
          viewport.dispose();
          terminal.dispose();
        }
      },
    );

    test('minimumContrastRatio: 1 disables contrast adjustment and panel flip', () async {
      const boxBg = Color(0xFF282C34);
      const darkInk = Color(0xFF1F1F1F);

      final painter = TerminalPainter(
        theme: lightTheme,
        textStyle: _kStyle,
        minimumContrastRatio: 1.0,
      );
      final recorder = PictureRecorder();
      final canvas = _RecordingCanvas(Canvas(recorder));
      try {
        final row = _makeRow(
          viewportY: 0,
          cells: const ['A'],
          widths: const [CellWidth.narrow],
          foregrounds: const [darkInk],
          backgrounds: const [boxBg],
        );
        final frame = VtFrame(
          cols: 1,
          rows: 1,
          widthPx: painter.cellSize.width,
          heightPx: painter.cellSize.height,
          viewportRows: [row],
          cursor: null,
          defaultForeground: lightTheme.foreground,
          defaultBackground: lightTheme.background,
          dirty: RenderDirtyState.full,
          dirtyRowIndices: const [0],
        );

        painter.paint(canvas, frame);
        // Neither panel flip nor contrast push occurred.
        expect(canvas.drawnRects.single.$2.toARGB32(), boxBg.toARGB32());

        final rawPara = _buildParagraph('A', _rawTextStyle(color: darkInk));
        try {
          final actual = await _rasterizeParagraph(
            canvas.drawnParagraphs.single.$1,
          );
          expect(actual, await _rasterizeParagraph(rawPara));
        } finally {
          rawPara.dispose();
        }

        // Raising minimumContrastRatio via setter clears caches and enables
        // panel flip + contrast adjustment.
        painter.minimumContrastRatio = kDefaultMinimumContrastRatio;
        final recorder2 = PictureRecorder();
        final canvas2 = _RecordingCanvas(Canvas(recorder2));
        painter.paint(canvas2, frame);
        final expectedFlippedBg = flipPanel(boxBg, lightTheme.background)!;
        expect(
          canvas2.drawnRects.single.$2.toARGB32(),
          expectedFlippedBg.toARGB32(),
        );
        recorder2.endRecording().dispose();

        final picture = recorder.endRecording();
        picture.dispose();
      } finally {
        painter.dispose();
      }
    });
  });
}
