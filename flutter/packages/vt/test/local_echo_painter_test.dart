import 'dart:convert';
import 'dart:typed_data';
import 'dart:ui';

import 'package:flutter/material.dart' hide Image;
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

class _RecordingCanvas implements Canvas {
  _RecordingCanvas(this._inner);

  final Canvas _inner;
  final List<(Rect, Color)> drawnRects = [];
  final List<(Paragraph, Offset)> drawnParagraphs = [];
  final List<(Offset, Offset, Color, double)> drawnLines = [];

  @override
  void drawRect(Rect rect, Paint paint) {
    drawnRects.add((rect, paint.color));
    _inner.drawRect(rect, paint);
  }

  @override
  void drawParagraph(Paragraph paragraph, Offset offset) {
    drawnParagraphs.add((paragraph, offset));
    _inner.drawParagraph(paragraph, offset);
  }

  @override
  void drawLine(Offset p1, Offset p2, Paint paint) {
    drawnLines.add((p1, p2, paint.color, paint.strokeWidth));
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

void main() {
  group('TerminalPainter local echo rendering', () {
    test('paints predicted cells with background fill, dimmed glyph, underline, and shifted cursor', () {
      final terminal = VtTerminal(cols: 20, rows: 4);
      final viewport = VtViewport(terminal: terminal);
      final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
      addTearDown(() {
        painter.dispose();
        viewport.dispose();
        terminal.dispose();
      });

      terminal.write(Uint8List.fromList(utf8.encode(r'$ ')));
      final frame = viewport.update();
      final cell = painter.cellSize;

      final overlay = LocalEchoOverlay(
        row: 0,
        cells: const [
          LocalEchoCell(col: 2, text: 'l'),
          LocalEchoCell(col: 3, text: 's'),
        ],
        cursorCol: 4,
        cursorRow: 0,
      );

      final recorder = PictureRecorder();
      final recording = _RecordingCanvas(Canvas(recorder));
      final painted = painter.paint(
        recording,
        frame,
        paintAll: true,
        localEcho: overlay,
      );
      recorder.endRecording().dispose();

      expect(painted, isTrue);

      // Two predicted cells -> two crisp 1.0-width underlines at cols 2 and 3.
      expect(recording.drawnLines.length, 2);
      expect(recording.drawnLines[0].$1.dx, closeTo(2 * cell.width, 0.01));
      expect(recording.drawnLines[0].$2.dx, closeTo(3 * cell.width, 0.01));
      expect(recording.drawnLines[0].$4, 1.0);
      expect(recording.drawnLines[1].$1.dx, closeTo(3 * cell.width, 0.01));
      expect(recording.drawnLines[1].$2.dx, closeTo(4 * cell.width, 0.01));

      // Cursor is shifted to projected col 4 (not authoritative col 2).
      final cursorRects = recording.drawnRects
          .where((r) => r.$2 == _kTheme.cursor)
          .toList();
      expect(cursorRects.length, 1);
      expect(cursorRects.single.$1.left, closeTo(4 * cell.width, 0.01));
      expect(cursorRects.single.$1.top, closeTo(0, 0.01));
    });

    test('paints speculative backspace erase cell without glyph or underline and shifts cursor left', () {
      final terminal = VtTerminal(cols: 20, rows: 4);
      final viewport = VtViewport(terminal: terminal);
      final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
      addTearDown(() {
        painter.dispose();
        viewport.dispose();
        terminal.dispose();
      });

      terminal.write(Uint8List.fromList(utf8.encode('abc')));
      final frame = viewport.update();
      final cell = painter.cellSize;

      final overlay = LocalEchoOverlay(
        row: 0,
        cells: const [LocalEchoCell(col: 2, text: ' ', isErase: true)],
        cursorCol: 2,
        cursorRow: 0,
      );

      final recorder = PictureRecorder();
      final recording = _RecordingCanvas(Canvas(recorder));
      painter.paint(recording, frame, paintAll: true, localEcho: overlay);
      recorder.endRecording().dispose();

      // Erase cell draws no underline.
      expect(recording.drawnLines, isEmpty);
      // Cursor shifted left from col 3 to col 2.
      final cursorRects = recording.drawnRects
          .where((r) => r.$2 == _kTheme.cursor)
          .toList();
      expect(cursorRects.length, 1);
      expect(cursorRects.single.$1.left, closeTo(2 * cell.width, 0.01));
    });

    test('suppresses local echo when scrolled up (isAtBottom: false)', () {
      final terminal = VtTerminal(cols: 20, rows: 4);
      final viewport = VtViewport(terminal: terminal);
      final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
      addTearDown(() {
        painter.dispose();
        viewport.dispose();
        terminal.dispose();
      });

      terminal.write(Uint8List.fromList(utf8.encode(r'$ ')));
      final frame = viewport.update();
      final cell = painter.cellSize;

      final overlay = LocalEchoOverlay(
        row: 0,
        cells: const [LocalEchoCell(col: 2, text: 'x')],
        cursorCol: 3,
        cursorRow: 0,
      );

      final recorder = PictureRecorder();
      final recording = _RecordingCanvas(Canvas(recorder));
      painter.paint(
        recording,
        frame,
        paintAll: true,
        localEcho: overlay,
        isAtBottom: false,
      );
      recorder.endRecording().dispose();

      expect(recording.drawnLines, isEmpty);
      // Authoritative cursor stays at col 2.
      final cursorRects = recording.drawnRects
          .where((r) => r.$2 == _kTheme.cursor)
          .toList();
      expect(cursorRects.length, 1);
      expect(cursorRects.single.$1.left, closeTo(2 * cell.width, 0.01));
    });

    test('repaints cleanly when frame is clean and localEcho is active, then clears on null', () {
      final terminal = VtTerminal(cols: 20, rows: 4);
      final viewport = VtViewport(terminal: terminal);
      final painter = TerminalPainter(theme: _kTheme, textStyle: _kStyle);
      addTearDown(() {
        painter.dispose();
        viewport.dispose();
        terminal.dispose();
      });

      terminal.write(Uint8List.fromList(utf8.encode(r'$ ')));
      viewport.update();
      viewport.clearDirty();
      // Second update after clearDirty produces RenderDirtyState.clean.
      final cleanFrame = viewport.update();
      expect(cleanFrame.dirty, RenderDirtyState.clean);

      final overlay = LocalEchoOverlay(
        row: 0,
        cells: const [LocalEchoCell(col: 2, text: 'a')],
        cursorCol: 3,
        cursorRow: 0,
      );

      final r1 = PictureRecorder();
      final c1 = _RecordingCanvas(Canvas(r1));
      expect(
        painter.paint(c1, cleanFrame, localEcho: overlay),
        isTrue,
      );
      expect(c1.drawnLines.length, 1);
      r1.endRecording().dispose();

      final r2 = PictureRecorder();
      final c2 = _RecordingCanvas(Canvas(r2));
      expect(
        painter.paint(c2, cleanFrame),
        isFalse,
      );
      r2.endRecording().dispose();
    });
  });

  group('VtTerminalView local echo integration', () {
    testWidgets('renders local echo updates via repaint without widget rebuilds', (
      tester,
    ) async {
      final terminal = VtTerminal(cols: 40, rows: 8);
      final repaint = ChangeNotifier();
      final localEcho = LocalEchoEngine(onChanged: repaint.notifyListeners);
      localEcho.updateRouteRtt(const Duration(milliseconds: 200));

      addTearDown(() {
        localEcho.dispose();
        repaint.dispose();
        terminal.dispose();
      });

      terminal.write(Uint8List.fromList(utf8.encode(r'$ ')));

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: SizedBox(
              width: 400,
              height: 200,
              child: VtTerminalView(
                terminal,
                localEcho: localEcho,
                repaint: repaint,
                autoResize: false,
                alwaysShowCursor: true,
              ),
            ),
          ),
        ),
      );

      // Record printable keystroke -> triggers repaint listener -> paints cleanly.
      localEcho.recordPrintable(
        'ls',
        LocalEchoTerminalState(
          cursorX: terminal.cursorX,
          cursorY: terminal.cursorY,
          cols: terminal.cols,
          rows: terminal.rows,
          isAltScreen: false,
          isCursorVisible: true,
        ),
      );
      await tester.pump();
      expect(localEcho.overlay?.cells.length, 2);

      // Confirm from server -> clears overlay cleanly.
      final before = LocalEchoTerminalState(
        cursorX: terminal.cursorX,
        cursorY: terminal.cursorY,
        cols: terminal.cols,
        rows: terminal.rows,
        isAltScreen: false,
        isCursorVisible: true,
      );
      terminal.write(Uint8List.fromList(utf8.encode('ls')));
      final after = LocalEchoTerminalState(
        cursorX: terminal.cursorX,
        cursorY: terminal.cursorY,
        cols: terminal.cols,
        rows: terminal.rows,
        isAltScreen: false,
        isCursorVisible: true,
      );
      localEcho.onServerOutput(
        before: before,
        after: after,
        filteredOutput: 'ls',
      );
      await tester.pump();
      expect(localEcho.overlay, isNull);
    });
  });
}
