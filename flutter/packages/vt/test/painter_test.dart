import 'dart:ui';

import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

/// Records draw calls while forwarding them to a real [PictureRecorder] canvas
/// so tests verify both real Skia recording (no exceptions) and exact draw
/// counts / geometry.
class _RecordingCanvas implements Canvas {
  _RecordingCanvas(this._inner);

  final Canvas _inner;

  final List<(Rect, Color)> drawnRects = [];
  final List<Offset> drawnParagraphOffsets = [];
  final List<(Offset, Offset, Color)> drawnLines = [];

  @override
  void drawRect(Rect rect, Paint paint) {
    drawnRects.add((rect, paint.color));
    _inner.drawRect(rect, paint);
  }

  @override
  void drawParagraph(Paragraph paragraph, Offset offset) {
    drawnParagraphOffsets.add(offset);
    _inner.drawParagraph(paragraph, offset);
  }

  @override
  void drawLine(Offset p1, Offset p2, Paint paint) {
    drawnLines.add((p1, p2, paint.color));
    _inner.drawLine(p1, p2, paint);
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

VtFrameRow _makeRow({
  required int viewportY,
  required List<String> cells,
  required List<CellWidth> widths,
  List<Color?>? foregrounds,
  List<Color?>? backgrounds,
  bool isDirty = true,
}) {
  return VtFrameRow(
    viewportY: viewportY,
    cells: cells,
    widths: widths,
    foregrounds: foregrounds ?? List<Color?>.filled(cells.length, null),
    backgrounds: backgrounds ?? List<Color?>.filled(cells.length, null),
    isDirty: isDirty,
  );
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
}
