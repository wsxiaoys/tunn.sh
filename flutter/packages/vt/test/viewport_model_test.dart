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

  test('scrolls history into viewport, exposes scrollbar, and marks dirty full', () {
    final terminal = VtTerminal(cols: 40, rows: 4);
    final viewport = VtViewport(terminal: terminal);
    try {
      for (var i = 0; i < 20; i++) {
        terminal.write(_bytes('scroll line $i\r\n'));
      }

      final bar0 = viewport.scrollbar;
      final f0 = viewport.update();
      final f0First = f0.viewportRows.first.cells.join().trimRight();
      print(
        'bar0=$bar0 isAtBottom=${bar0.isAtBottom} '
        'dirty=${f0.dirty} rows=${f0.viewportRows.length} first="$f0First"',
      );

      expect(bar0.total, 21);
      expect(bar0.offset, 17);
      expect(bar0.length, 4);
      expect(bar0.length, f0.viewportRows.length);
      expect(bar0.isAtBottom, isTrue);
      expect(bar0.total, greaterThan(bar0.length));
      expect(f0.dirty, RenderDirtyState.full);
      expect(f0First, 'scroll line 17');
      expect(f0.viewportRows.first.viewportY, 0);

      // Clear dirty and confirm a clean update before scrolling so the
      // subsequent RenderDirtyState.full is caused by the scroll itself.
      viewport.clearDirty();
      final beforeScroll = viewport.update();
      final beforeFirst = beforeScroll.viewportRows.first.cells
          .join()
          .trimRight();
      print(
        'before scroll: dirty=${beforeScroll.dirty} first="$beforeFirst"',
      );
      expect(beforeScroll.dirty, RenderDirtyState.clean);
      expect(beforeFirst, 'scroll line 17');

      viewport.scrollViewport(const ViewportScroll.delta(-6));
      final afterScroll = viewport.update();
      final afterFirst = afterScroll.viewportRows.first.cells
          .join()
          .trimRight();
      final barAfterScroll = viewport.scrollbar;
      print(
        'after scroll -6: dirty=${afterScroll.dirty} '
        'first="$afterFirst" '
        'viewportY0=${afterScroll.viewportRows.first.viewportY} '
        'bar=$barAfterScroll isAtBottom=${barAfterScroll.isAtBottom}',
      );

      expect(afterScroll.dirty, RenderDirtyState.full);
      expect(afterFirst, 'scroll line 11');
      expect(afterScroll.viewportRows.first.viewportY, 0);
      expect(barAfterScroll.total, 21);
      expect(barAfterScroll.offset, 11);
      expect(barAfterScroll.length, 4);
      expect(barAfterScroll.isAtBottom, isFalse);

      // Frame from before the scroll is not reused and remains a valid
      // immutable snapshot of the pre-scroll viewport.
      final beforeSnapshotAfter = beforeScroll.viewportRows.first.cells
          .join()
          .trimRight();
      print(
        'frame isolation: identical=${identical(beforeScroll, afterScroll)} '
        'before="$beforeSnapshotAfter" after="$afterFirst"',
      );
      expect(identical(beforeScroll, afterScroll), isFalse);
      expect(beforeSnapshotAfter, 'scroll line 17');
      expect(afterFirst, 'scroll line 11');

      // scrollToBottom returns to the tail and marks dirty full.
      viewport.clearDirty();
      expect(viewport.update().dirty, RenderDirtyState.clean);

      viewport.scrollToBottom();
      final bottomFrame = viewport.update();
      final bottomFirst = bottomFrame.viewportRows.first.cells
          .join()
          .trimRight();
      final barBottom = viewport.scrollbar;
      print(
        'after bottom: dirty=${bottomFrame.dirty} '
        'first="$bottomFirst" bar=$barBottom isAtBottom=${barBottom.isAtBottom}',
      );
      expect(bottomFrame.dirty, RenderDirtyState.full);
      expect(bottomFirst, 'scroll line 17');
      expect(barBottom.offset, 17);
      expect(barBottom.isAtBottom, isTrue);

      // ScrollToTop moves to the very first scrollback row.
      viewport.scrollViewport(const ViewportScroll.top());
      final topFrame = viewport.update();
      final topFirst = topFrame.viewportRows.first.cells.join().trimRight();
      final barTop = viewport.scrollbar;
      print(
        'after top: dirty=${topFrame.dirty} '
        'first="$topFirst" bar=$barTop isAtBottom=${barTop.isAtBottom}',
      );
      expect(topFrame.dirty, RenderDirtyState.full);
      expect(topFirst, 'scroll line 0');
      expect(topFrame.viewportRows.first.viewportY, 0);
      expect(barTop.total, 21);
      expect(barTop.offset, 0);
      expect(barTop.length, 4);
      expect(barTop.isAtBottom, isFalse);
    } finally {
      viewport.dispose();
      terminal.dispose();
    }
  });

  test('copies SGR text attributes per cell matching engine styleAt(x)', () {
    final terminal = VtTerminal(cols: 40, rows: 4);
    final state = RenderState();
    final viewport = VtViewport(terminal: terminal, state: state);
    try {
      // Plain + SGR 1 (bold), 3 (italic), 4 (underline), 7 (inverse),
      // 2 (faint), 9 (strikethrough), 8 (invisible), 53 (overline), and
      // combined bold+underline with TrueColor underline colour
      // (SGR 58:2::255:80:40).
      terminal.write(
        _bytes(
          'P'
          '\x1b[1mB\x1b[0m'
          '\x1b[3mI\x1b[0m'
          '\x1b[4mU\x1b[0m'
          '\x1b[7mV\x1b[0m'
          '\x1b[2mF\x1b[0m'
          '\x1b[9mS\x1b[0m'
          '\x1b[8mH\x1b[0m'
          '\x1b[53mO\x1b[0m'
          '\x1b[1;4;58:2::255:80:40mC\x1b[0m',
        ),
      );
      final frame = viewport.update();
      final row0 = frame.viewportRows[0];

      // Compare every column in row 0 against the engine's RenderRow.styleAt(x).
      final engineStyles = <CellStyle>[];
      final colors = state.colors;
      for (final r in state.allRows) {
        if (r.viewportY == 0) {
          for (var x = 0; x < 10; x++) {
            engineStyles.add(r.styleAt(x));
          }
          break;
        }
      }

      const labels = [
        'plain',
        'SGR 1 (bold)',
        'SGR 3 (italic)',
        'SGR 4 (underline)',
        'SGR 7 (inverse)',
        'SGR 2 (faint)',
        'SGR 9 (strikethrough)',
        'SGR 8 (invisible)',
        'SGR 53 (overline)',
        'SGR 1;4;58:2::255:80:40 (combined)',
      ];
      for (var x = 0; x < labels.length; x++) {
        final attr = row0.attributes[x];
        final eng = engineStyles[x];
        print(
          'col $x "${row0.cells[x]}" ${labels[x]} -> $attr (engine: $eng)',
        );
        expect(attr.bold, eng.bold);
        expect(attr.italic, eng.italic);
        expect(attr.faint, eng.faint);
        expect(attr.inverse, eng.inverse);
        expect(attr.invisible, eng.invisible);
        expect(attr.strikethrough, eng.strikethrough);
        expect(attr.overline, eng.overline);
        expect(attr.underline, eng.underline);
        final expectedUl = colors.resolve(eng.underlineColor);
        expect(
          attr.underlineColor,
          expectedUl != null
              ? Color.fromARGB(0xFF, expectedUl.r, expectedUl.g, expectedUl.b)
              : null,
        );
      }

      expect(row0.attributes[0], VtCellAttributes.none);
      expect(row0.attributes[1], const VtCellAttributes(bold: true));
      expect(row0.attributes[2], const VtCellAttributes(italic: true));
      expect(
        row0.attributes[3],
        const VtCellAttributes(underline: UnderlineStyle.single),
      );
      expect(row0.attributes[4], const VtCellAttributes(inverse: true));
      expect(row0.attributes[5], const VtCellAttributes(faint: true));
      expect(row0.attributes[6], const VtCellAttributes(strikethrough: true));
      expect(row0.attributes[7], const VtCellAttributes(invisible: true));
      expect(engineStyles[8].overline, isTrue);
      expect(row0.attributes[8].overline, engineStyles[8].overline);
      expect(
        row0.attributes[9],
        const VtCellAttributes(
          bold: true,
          underline: UnderlineStyle.single,
          underlineColor: Color.fromARGB(0xFF, 255, 80, 40),
        ),
      );
    } finally {
      viewport.dispose();
      state.dispose();
      terminal.dispose();
    }
  });

  test('reads Kitty graphics 2x2 f=32 placement and imagePixels after resize', () {
    final terminal = VtTerminal(cols: 80, rows: 24);
    final state = RenderState();
    final viewport = VtViewport(terminal: terminal, state: state);
    try {
      const cellWidthPx = 8;
      const cellHeightPx = 16;
      terminal.resize(
        80,
        24,
        cellWidthPx: cellWidthPx,
        cellHeightPx: cellHeightPx,
      );

      // 2x2 RGBA pixels (16 bytes): red, green, blue, white.
      final rgba = Uint8List.fromList([
        0xFF, 0x00, 0x00, 0xFF, // (0,0) red
        0x00, 0xFF, 0x00, 0xFF, // (1,0) green
        0x00, 0x00, 0xFF, 0xFF, // (0,1) blue
        0xFF, 0xFF, 0xFF, 0xFF, // (1,1) white
      ]);
      final payload = base64Encode(rgba);
      terminal.write(_bytes('\x1b_Ga=T,f=32,s=2,v=2,i=1;$payload\x1b\\'));

      final frame = viewport.update();
      final enginePlacements = state.imagePlacements();

      expect(enginePlacements.length, 1);
      expect(frame.imagePlacements.length, 1);
      expect(frame.imagePlacementsGeneration, greaterThan(0));

      final enginePlacement = enginePlacements.single;
      final placement = frame.imagePlacements.single;
      print(
        'kitty placement: $enginePlacement '
        '(cellSize=${cellWidthPx}x${cellHeightPx}px, '
        'viewport=${frame.widthPx.toInt()}x${frame.heightPx.toInt()}px, '
        'gen=${frame.imagePlacementsGeneration})',
      );

      expect(placement.protocol, ImageProtocol.kitty);
      expect(placement.imageId, 1);
      expect(placement.layer, ImageLayer.aboveText);
      expect(placement.z, 0);
      expect(placement.viewportCol, 0);
      expect(placement.viewportRow, 0);
      expect(placement.gridCols, 1);
      expect(placement.gridRows, 1);
      expect(placement.pixelWidth, 2);
      expect(placement.pixelHeight, 2);
      expect(placement.sourceX, 0);
      expect(placement.sourceY, 0);
      expect(placement.sourceWidth, 2);
      expect(placement.sourceHeight, 2);
      expect(placement, VtImagePlacement.fromRender(enginePlacement));

      final pixels = viewport.imagePixels(1);
      expect(pixels, isNotNull);
      expect(pixels!.width, 2);
      expect(pixels.height, 2);
      expect(pixels.format, KittyImageFormat.rgba);
      expect(pixels.bytes, rgba);
      expect(viewport.imagePixels(999), isNull);
    } finally {
      viewport.dispose();
      state.dispose();
      terminal.dispose();
    }
  });

  test(
    'reads wide-char row text, per-cell codePointAt/widthAt, and CJK wrap',
    () {
      final terminal = VtTerminal(cols: 40, rows: 10);
      final viewport = VtViewport(terminal: terminal);
      try {
        terminal.write(_bytes('打开这个链接https://example.com/long/pat'));
        terminal.write(_bytes('h/after-cjk\r\n'));
        final frame = viewport.update();

        final row0 = frame.viewportRows[0];
        final row1 = frame.viewportRows[1];
        print(
          'wide row0="${row0.text}" isWrapped=${row0.isWrapped} '
          'isWrapContinuation=${row0.isWrapContinuation}',
        );
        print(
          'wide row1="${row1.text}" isWrapped=${row1.isWrapped} '
          'isWrapContinuation=${row1.isWrapContinuation}',
        );

        expect(row0.text, '打开这个链接https://example.com/long/pat');
        expect(row1.text, 'h/after-cjk');

        expect(row0.widths[0], CellWidth.wide);
        expect(row0.widths[1], CellWidth.spacerTail);
        expect(row0.widthAt(0), CellWidth.wide);
        expect(row0.widthAt(1), CellWidth.spacerTail);
        expect(row0.widthAt(12), CellWidth.narrow);

        expect(row0.codePointAt(0), 0x6253); // 打
        expect(row0.codePointAt(1), 0); // spacerTail
        expect(row0.codePointAt(12), 0x68); // h of https
        expect(row1.codePointAt(11), 0); // trailing empty cell

        expect(row0.isWrapped, isFalse);
        expect(row0.isWrapContinuation, isFalse);
        expect(row1.isWrapped, isTrue);
        expect(row1.isWrapContinuation, isTrue);

        // Out-of-range column accessors throw RangeError.
        expect(() => row0.codePointAt(-1), throwsRangeError);
        expect(() => row0.codePointAt(40), throwsRangeError);
        expect(() => row0.widthAt(-1), throwsRangeError);
        expect(() => row0.widthAt(40), throwsRangeError);
        expect(() => row0.hasHyperlinkAt(-1), throwsRangeError);
        expect(() => row0.hasHyperlinkAt(40), throwsRangeError);

        // Interior erased/unwritten gaps become U+0020 spaces, trailing blanks trimmed.
        terminal.write(_bytes('\x1b[4;1Hab\x1b[4;6Hc'));
        final gapFrame = viewport.update();
        expect(gapFrame.viewportRows[3].text, 'ab   c');
      } finally {
        viewport.dispose();
        terminal.dispose();
      }
    },
  );

  test(
    'sets isWrapped only on soft-wrap continuation rows and pins GridRow source',
    () {
      final terminal = VtTerminal(cols: 10, rows: 6);
      final viewport = VtViewport(terminal: terminal);
      try {
        // 25 chars across 10-col rows => 3-row soft wrap (rows 0, 1, 2),
        // followed by a hard-broken line on row 3.
        terminal.write(_bytes('0123456789abcdefghijABCDE\r\nshort\r\n'));
        final frame = viewport.update();

        for (var y = 0; y < frame.rows; y++) {
          final row = frame.viewportRows[y];
          final gridRow = terminal.gridRef(GridPoint.viewport(0, y))!.row;
          print(
            'wrap row $y: text="${row.text}" isWrapped=${row.isWrapped} '
            'isWrapContinuation=${row.isWrapContinuation} '
            '(engine GridRow: isWrapped=${gridRow.isWrapped}, '
            'isWrapContinuation=${gridRow.isWrapContinuation})',
          );
          // Pin the exact engine source: VtFrameRow.isWrapped and
          // isWrapContinuation both mirror GridRow.isWrapContinuation.
          expect(row.isWrapped, gridRow.isWrapContinuation);
          expect(row.isWrapContinuation, gridRow.isWrapContinuation);
        }

        expect(frame.viewportRows[0].text, '0123456789');
        expect(frame.viewportRows[1].text, 'abcdefghij');
        expect(frame.viewportRows[2].text, 'ABCDE');
        expect(frame.viewportRows[3].text, 'short');

        expect(frame.viewportRows[0].isWrapped, isFalse);
        expect(frame.viewportRows[0].isWrapContinuation, isFalse);
        expect(frame.viewportRows[1].isWrapped, isTrue);
        expect(frame.viewportRows[1].isWrapContinuation, isTrue);
        expect(frame.viewportRows[2].isWrapped, isTrue);
        expect(frame.viewportRows[2].isWrapContinuation, isTrue);
        expect(frame.viewportRows[3].isWrapped, isFalse);
        expect(frame.viewportRows[3].isWrapContinuation, isFalse);

        // Confirm engine's GridRow.isWrapped is the *other* side (row 0 wraps
        // onto row 1; row 2 does not wrap onto row 3).
        expect(
          terminal.gridRef(const GridPoint.viewport(0, 0))!.row.isWrapped,
          isTrue,
        );
        expect(
          terminal.gridRef(const GridPoint.viewport(0, 2))!.row.isWrapped,
          isFalse,
        );
      } finally {
        viewport.dispose();
        terminal.dispose();
      }
    },
  );

  test('reports OSC 8 hyperlink presence via hasHyperlinkAt(x)', () {
    final terminal = VtTerminal(cols: 40, rows: 4);
    final viewport = VtViewport(terminal: terminal);
    try {
      terminal.write(
        _bytes(
          'pre \x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\ post\r\n',
        ),
      );
      final frame = viewport.update();
      final row0 = frame.viewportRows[0];

      final flags = [for (var x = 0; x < 13; x++) row0.hasHyperlinkAt(x)];
      print('osc8 text="${row0.text}" hyperlinks[0..12]=$flags');

      expect(row0.text, 'pre link post');
      for (var x = 0; x < 4; x++) {
        expect(row0.hasHyperlinkAt(x), isFalse, reason: 'col $x before link');
      }
      for (var x = 4; x < 8; x++) {
        expect(row0.hasHyperlinkAt(x), isTrue, reason: 'col $x inside link');
      }
      for (var x = 8; x < 13; x++) {
        expect(row0.hasHyperlinkAt(x), isFalse, reason: 'col $x after link');
      }
    } finally {
      viewport.dispose();
      terminal.dispose();
    }
  });
}
