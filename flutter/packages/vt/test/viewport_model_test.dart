// ignore_for_file: avoid_print

import 'dart:convert';
import 'dart:typed_data';
import 'dart:ui';

import 'package:flutter_test/flutter_test.dart';
import 'package:ghostty_dart/ghostty_dart.dart';
import 'package:vt/vt.dart';

Uint8List _bytes(String s) => Uint8List.fromList(utf8.encode(s));

void main() {
  test('reads plain text, SGR colours, and CJK wide + spacerTail cells', () {
    final terminal = VtTerminal(cols: 40, rows: 6);
    final viewport = VtViewport(terminal: terminal);
    try {
      terminal.write(_bytes('hello \x1b[38;2;12;180;44mgreen\x1b[0m\r\n'));
      terminal.write(_bytes('CJK:\u4e2d\u6587 mixed\r\n'));
      final frame = viewport.update();

      final row0 = frame.viewportRows[0];
      final row1 = frame.viewportRows[1];
      final row0Text = row0.cells.join().trimRight();
      final row1Text = row1.cells.join().trimRight();

      print(
        'row0="$row0Text" fg[0]=${row0.foregrounds[0]} '
        'fg[6]=${row0.foregrounds[6]} defaultFg=${frame.defaultForeground}',
      );
      print(
        'row1="$row1Text" widths[0..9]=${row1.widths.take(10).toList()}',
      );

      expect(frame.cols, 40);
      expect(frame.rows, 6);
      expect(frame.viewportRows.length, 6);
      expect(row0Text, 'hello green');
      expect(row1Text, 'CJK:\u4e2d\u6587 mixed');

      // Plain cell has null fg/bg -> falls back to frame defaults.
      expect(row0.foregrounds[0], isNull);
      expect(row0.backgrounds[0], isNull);
      expect(
        row0.foregrounds[0] ?? frame.defaultForeground,
        frame.defaultForeground,
      );
      expect(
        row0.backgrounds[0] ?? frame.defaultBackground,
        frame.defaultBackground,
      );

      // TrueColor SGR cell resolves to exact RGB.
      expect(
        row0.foregrounds[6],
        const Color.fromARGB(0xFF, 12, 180, 44),
      );
      expect(row0.backgrounds[6], isNull);

      // CJK wide characters occupy (wide, spacerTail) pairs.
      expect(row1.cells[4], '\u4e2d');
      expect(row1.widths[4], CellWidth.wide);
      expect(row1.cells[5], '');
      expect(row1.widths[5], CellWidth.spacerTail);

      expect(row1.cells[6], '\u6587');
      expect(row1.widths[6], CellWidth.wide);
      expect(row1.cells[7], '');
      expect(row1.widths[7], CellWidth.spacerTail);

      expect(row1.cells[8], ' ');
      expect(row1.widths[8], CellWidth.narrow);
    } finally {
      viewport.dispose();
      terminal.dispose();
    }
  });

  test('reads real RenderCursor position, style, and visibility', () {
    final terminal = VtTerminal(cols: 40, rows: 10);
    final viewport = VtViewport(terminal: terminal);
    try {
      terminal.write(_bytes('abcde'));
      final frame1 = viewport.update();
      print('cursor1=${frame1.cursor}');

      expect(frame1.cursor, isNotNull);
      expect(frame1.cursor!.isVisible, isTrue);
      expect(frame1.cursor!.position, const GridPoint.viewport(5, 0));

      // Change cursor style to underline (DECSCUSR 4) and hide cursor (DECTCEM).
      terminal.write(_bytes('\x1b[4 q\x1b[?25l'));
      final frame2 = viewport.update();
      print('cursor2=${frame2.cursor}');

      expect(frame2.cursor, isNotNull);
      expect(frame2.cursor!.style, VtCursorStyle.underline);
      expect(frame2.cursor!.isVisible, isFalse);
      expect(frame2.cursor!.position, const GridPoint.viewport(5, 0));
    } finally {
      viewport.dispose();
      terminal.dispose();
    }
  });

  test('resize updates cols, rows, widthPx, and heightPx', () {
    final terminal = VtTerminal(cols: 80, rows: 24);
    final viewport = VtViewport(terminal: terminal);
    try {
      terminal.resize(120, 40, cellWidthPx: 9, cellHeightPx: 18);
      final frame = viewport.update();

      print(
        'resized: viewport=${viewport.cols}x${viewport.rows} '
        '(${viewport.widthPx}x${viewport.heightPx}px) '
        'frame=${frame.cols}x${frame.rows} '
        '(${frame.widthPx}x${frame.heightPx}px)',
      );

      expect(viewport.cols, 120);
      expect(viewport.rows, 40);
      expect(viewport.widthPx, 1080.0);
      expect(viewport.heightPx, 720.0);

      expect(frame.cols, 120);
      expect(frame.rows, 40);
      expect(frame.widthPx, 1080.0);
      expect(frame.heightPx, 720.0);
      expect(frame.viewportRows.length, 40);
    } finally {
      viewport.dispose();
      terminal.dispose();
    }
  });

  test('dirty transitions full -> clean -> partial with exact row indices', () {
    final terminal = VtTerminal(cols: 40, rows: 8);
    final viewport = VtViewport(terminal: terminal);
    try {
      terminal.write(_bytes('line 0\r\nline 1\r\n'));
      final fullFrame = viewport.update();
      print(
        'full: dirty=${fullFrame.dirty} '
        'dirtyRowIndices=${fullFrame.dirtyRowIndices}',
      );
      expect(fullFrame.dirty, RenderDirtyState.full);
      expect(fullFrame.dirtyRowIndices, [0, 1, 2, 3, 4, 5, 6, 7]);

      viewport.clearDirty();
      final cleanFrame = viewport.update();
      print(
        'clean: dirty=${cleanFrame.dirty} '
        'dirtyRowIndices=${cleanFrame.dirtyRowIndices}',
      );
      expect(cleanFrame.dirty, RenderDirtyState.clean);
      expect(cleanFrame.dirtyRowIndices, isEmpty);

      terminal.write(_bytes('one line\r\n'));
      final partialFrame = viewport.update();
      print(
        'partial: dirty=${partialFrame.dirty} '
        'dirtyRowIndices=${partialFrame.dirtyRowIndices}',
      );
      expect(partialFrame.dirty, RenderDirtyState.partial);
      expect(partialFrame.dirtyRowIndices, [2, 3]);
    } finally {
      viewport.dispose();
      terminal.dispose();
    }
  });

  test('previous VtFrame snapshot survives subsequent update calls', () {
    final terminal = VtTerminal(cols: 30, rows: 4);
    final viewport = VtViewport(terminal: terminal);
    try {
      terminal.write(_bytes('first frame\r\n'));
      final frame1 = viewport.update();

      // Overwrite row 0 and run another update(), which invalidates every
      // RenderRow from frame1's iteration inside libghostty-vt.
      terminal.write(_bytes('\x1b[Hsecond frame\r\n'));
      final frame2 = viewport.update();

      final snap1 = frame1.viewportRows[0].cells.join().trimRight();
      final snap2 = frame2.viewportRows[0].cells.join().trimRight();
      print('snapshot survival: frame1="$snap1" frame2="$snap2"');

      expect(snap1, 'first frame');
      expect(snap2, 'second frame');
    } finally {
      viewport.dispose();
      terminal.dispose();
    }
  });
}
