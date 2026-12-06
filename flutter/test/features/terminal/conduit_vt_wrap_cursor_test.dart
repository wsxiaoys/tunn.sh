import 'package:conduit_vt/conduit_vt.dart';
import 'package:conduit_vt/utils.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  Terminal createTerminal({required int cols, required int rows}) {
    final terminal = Terminal(maxLines: 200);
    terminal.resize(cols, rows);
    return terminal;
  }

  String lineText(Terminal terminal, int row) {
    return terminal.buffer.lines[row + terminal.buffer.scrollBack].getText();
  }

  group('pendingWrap and cursor invariant', () {
    test('last-column write enters pendingWrap without wrapping yet', () {
      final t = createTerminal(cols: 5, rows: 4);
      t.write('abcde');

      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 4);
      expect(t.buffer.pendingWrap, isTrue);
      expect(lineText(t, 0), 'abcde');
      expect(lineText(t, 1), '');
      expect(t.buffer.lines[1].isWrapped, isFalse);

      t.write('f');

      expect(t.cursorRow, 1);
      expect(t.cursorColumn, 1);
      expect(t.buffer.pendingWrap, isFalse);
      expect(lineText(t, 0), 'abcde');
      expect(lineText(t, 1), 'f');
      expect(t.buffer.lines[1].isWrapped, isTrue);
    });

    test('BS from pendingWrap moves from viewWidth - 1 to viewWidth - 2', () {
      final t = createTerminal(cols: 5, rows: 4);
      t.write('abcde');
      expect(t.cursorColumn, 4);
      expect(t.buffer.pendingWrap, isTrue);

      t.write('\x08');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 3);
      expect(t.buffer.pendingWrap, isFalse);

      t.write('XY');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 4);
      expect(t.buffer.pendingWrap, isTrue);
      expect(lineText(t, 0), 'abcXY');
      expect(lineText(t, 1), '');
    });

    test('CUB from pendingWrap moves relative to viewWidth - 1', () {
      final t = createTerminal(cols: 10, rows: 4);
      t.write('0123456789');
      expect(t.cursorColumn, 9);
      expect(t.buffer.pendingWrap, isTrue);

      t.write('\x1b[3D');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 6);
      expect(t.buffer.pendingWrap, isFalse);

      t.write('ABCD');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 9);
      expect(t.buffer.pendingWrap, isTrue);
      expect(lineText(t, 0), '012345ABCD');
      expect(lineText(t, 1), '');
    });

    test('LF from pendingWrap clears pendingWrap without double newline', () {
      final t = createTerminal(cols: 5, rows: 4);
      t.write('abcde\nZ');

      expect(t.cursorRow, 1);
      expect(t.cursorColumn, 4);
      expect(t.buffer.pendingWrap, isTrue);
      expect(lineText(t, 0), 'abcde');
      expect(lineText(t, 1), '    Z');
      expect(lineText(t, 2), '');
    });

    test('LF + BS BS from last column lands at viewWidth - 3 on next row', () {
      final t = createTerminal(cols: 10, rows: 4);
      t.write('0123456789\n\x08\x08XYZ');

      expect(t.cursorRow, 1);
      expect(t.cursorColumn, 9);
      expect(t.buffer.pendingWrap, isTrue);
      expect(lineText(t, 0), '0123456789');
      expect(lineText(t, 1), '       XYZ');
      expect(lineText(t, 2), '');
    });

    test('cursor movements and editing operations all clear pendingWrap', () {
      final sequences = <String>[
        '\r',
        '\x1b[A',
        '\x1b[B',
        '\x1b[C',
        '\x1b[D',
        '\x1b[1G',
        '\x1b[1d',
        '\x1b[1;5H',
        '\x1bD',
        '\x1bM',
        '\x1b[J',
        '\x1b[1J',
        '\x1b[2J',
        '\x1b[K',
        '\x1b[1K',
        '\x1b[2K',
        '\x1b[1X',
        '\x1b[1P',
        '\x1b[1@',
        '\x1b[1L',
        '\x1b[1M',
      ];

      for (final seq in sequences) {
        final t = createTerminal(cols: 5, rows: 4);
        t.write('\x1b[2;1Habcde');
        expect(t.buffer.pendingWrap, isTrue, reason: 'setup for $seq');

        t.write(seq);
        expect(
          t.buffer.pendingWrap,
          isFalse,
          reason: 'pendingWrap should be cleared by $seq',
        );
      }

      final tClear = createTerminal(cols: 5, rows: 4);
      tClear.write('abcde');
      expect(tClear.buffer.pendingWrap, isTrue);
      tClear.buffer.clear();
      expect(tClear.buffer.pendingWrap, isFalse);

      final tResize = createTerminal(cols: 5, rows: 4);
      tResize.write('abcde');
      expect(tResize.buffer.pendingWrap, isTrue);
      tResize.resize(6, 4);
      expect(tResize.buffer.pendingWrap, isFalse);
    });

    test('saveCursor and restoreCursor preserve pendingWrap', () {
      final t = createTerminal(cols: 5, rows: 4);
      t.write('abcde\x1b7\r\nhello\x1b8Z');

      // Restored cursor was at row 0 col 4 with pendingWrap = true, so writing
      // 'Z' wraps onto row 1 col 0.
      expect(t.cursorRow, 1);
      expect(t.cursorColumn, 1);
      expect(lineText(t, 0), 'abcde');
      expect(lineText(t, 1), 'Zello');
      expect(t.buffer.lines[1].isWrapped, isTrue);
    });

    test('tab stops at viewWidth - 1 without entering pendingWrap', () {
      final t = createTerminal(cols: 10, rows: 4);
      t.write('\t\t');

      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 9);
      expect(t.buffer.pendingWrap, isFalse);

      // Writing a char after hitting the right margin with tab writes at col 9
      // rather than wrapping onto row 1.
      t.write('X');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 9);
      expect(t.buffer.pendingWrap, isTrue);
      expect(lineText(t, 0), '         X');
      expect(lineText(t, 1), '');
    });

    test('EL 1 (eraseLineToCursor) erases through cursor inclusive', () {
      final t = createTerminal(cols: 6, rows: 2);
      t.write('abcdef');
      t.write('\x1b[1;3H'); // row 0, col 2 ('c')
      t.write('\x1b[1K');

      // Columns 0, 1, 2 ('a', 'b', 'c') erased; columns 3, 4, 5 ('d', 'e', 'f') kept.
      expect(lineText(t, 0), '   def');
    });

    test('buffer.backspace handles pendingWrap cleanly', () {
      final t = createTerminal(cols: 5, rows: 3);
      t.write('abcde');
      expect(t.buffer.pendingWrap, isTrue);

      t.buffer.backspace();
      expect(t.cursorColumn, 3);
      expect(t.buffer.pendingWrap, isFalse);
    });
  });

  group('DECAWM (autoWrapMode ?7l / ?7h)', () {
    test('DECAWM off overwrites last column in place without wrapping', () {
      final t = createTerminal(cols: 5, rows: 4);
      t.write('\x1b[?7l');
      expect(t.autoWrapMode, isFalse);

      t.write('abcdefgh');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 4);
      expect(t.buffer.pendingWrap, isFalse);
      expect(lineText(t, 0), 'abcdh');
      expect(lineText(t, 1), '');
    });

    test('disabling DECAWM while pendingWrap prevents wrap on next write', () {
      final t = createTerminal(cols: 5, rows: 4);
      t.write('abcde');
      expect(t.buffer.pendingWrap, isTrue);

      t.write('\x1b[?7lZ');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 4);
      expect(t.buffer.pendingWrap, isFalse);
      expect(lineText(t, 0), 'abcdZ');
      expect(lineText(t, 1), '');
    });

    test('re-enabling DECAWM restores wrapping', () {
      final t = createTerminal(cols: 5, rows: 4);
      t.write('\x1b[?7labcdef\x1b[?7h\r\n123456');

      expect(lineText(t, 0), 'abcdf');
      expect(lineText(t, 1), '12345');
      expect(lineText(t, 2), '6');
      expect(t.buffer.lines[2].isWrapped, isTrue);
    });
  });

  group('zero-width and wide characters', () {
    test('zero-width chars do not overwrite next cell or advance cursor', () {
      final t = createTerminal(cols: 10, rows: 3);
      t.write('abcd');
      t.write('\x1b[1;2H'); // col 1 ('b')
      // Variation selector U+FE0F and combining acute U+0301 and NUL.
      t.write('\uFE0F\u0301\x00');

      expect(t.cursorColumn, 1);
      expect(lineText(t, 0), 'abcd');
    });

    test('wide char fitting exact last two columns enters pendingWrap', () {
      final t = createTerminal(cols: 6, rows: 3);
      t.write('abcd中');

      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 5);
      expect(t.buffer.pendingWrap, isTrue);
      expect(lineText(t, 0), 'abcd中');
      expect(lineText(t, 1), '');

      t.write('X');
      expect(t.cursorRow, 1);
      expect(t.cursorColumn, 1);
      expect(t.buffer.pendingWrap, isFalse);
      expect(lineText(t, 1), 'X');
      expect(t.buffer.lines[1].isWrapped, isTrue);
    });

    test('wide char at last column wraps cleanly when autoWrapMode is on', () {
      final t = createTerminal(cols: 5, rows: 3);
      t.write('abcd!'); // fills col 4 with '!'
      t.write('\x1b[1;5H'); // move to col 4 (1 cell left)
      t.write('中');

      expect(t.cursorRow, 1);
      expect(t.cursorColumn, 2);
      expect(t.buffer.pendingWrap, isFalse);
      // Unused last cell on row 0 was erased.
      expect(lineText(t, 0), 'abcd');
      expect(lineText(t, 1), '中');
      expect(t.buffer.lines[1].isWrapped, isTrue);
      expect(t.buffer.lines[1].getWidth(0), 2);
      expect(t.buffer.lines[1].getCodePoint(1), 0);
      expect(t.buffer.lines[1].getWidth(1), 0);
    });

    test('wide char at last column does not wrap when autoWrapMode is off', () {
      final t = createTerminal(cols: 5, rows: 3);
      t.write('\x1b[?7labcd中');

      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 4);
      expect(t.buffer.pendingWrap, isFalse);
      expect(lineText(t, 0), 'abcd');
      expect(lineText(t, 1), '');
    });

    test('wide char in 1-column viewport does not throw', () {
      final t = createTerminal(cols: 1, rows: 3);
      t.write('中A');

      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 0);
      expect(lineText(t, 0), 'A');
    });

    test('overwriting either half of a wide char clears the other half', () {
      final t = createTerminal(cols: 6, rows: 2);
      t.write('a中文b');
      // Overwrite second half of '中' (col 2) with 'X'.
      t.write('\x1b[1;3HX');
      expect(t.buffer.lines[0].getCodePoint(1), 0);
      expect(lineText(t, 0), 'a X文b');
    });
  });

  group('synchronized output (?2026h / ?2026l)', () {
    test('defers notifications across chunks until ?2026l', () {
      final t = createTerminal(cols: 20, rows: 4);
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[?2026hhello ');
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);
      expect(lineText(t, 0), 'hello ');

      t.write('world');
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);

      t.write('!\x1b[?2026l');
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, 1);
      expect(lineText(t, 0), 'hello world!');
    });

    test('single-chunk synchronized frame notifies once', () {
      final t = createTerminal(cols: 20, rows: 4);
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[?2026hframe\x1b[?2026l');
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, 1);
      expect(lineText(t, 0), 'frame');
    });

    test('resize resets synchronizedOutputMode and flushes dirty state', () {
      final t = createTerminal(cols: 20, rows: 4);
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[?2026hpending');
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);

      t.resize(30, 5);
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, 1);
    });

    test('auto-flushes when synchronized payload exceeds 256 KiB', () {
      final t = createTerminal(cols: 80, rows: 4);
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[?2026h');
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);

      final bigChunk = 'a' * (150 * 1024);
      t.write(bigChunk);
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);

      t.write(bigChunk);
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, 1);
    });

    test('TerminalDebugger records synchronized output mode without error', () {
      final debugger = TerminalDebugger();
      debugger.write('\x1b[?2026h\x1b[?2026l');

      expect(debugger.commands.length, 2);
      expect(
        debugger.commands[0].explanation,
        ['setSynchronizedOutputMode(true)'],
      );
      expect(debugger.commands[0].error, isFalse);
      expect(
        debugger.commands[1].explanation,
        ['setSynchronizedOutputMode(false)'],
      );
      expect(debugger.commands[1].error, isFalse);
    });
  });

  group('CSI cursor position (CUP / HVP) and empty params', () {
    test('single-parameter CSI H sets row and defaults col to 1', () {
      final t = createTerminal(cols: 20, rows: 10);
      t.write('\x1b[2;8H');
      expect(t.cursorRow, 1);
      expect(t.cursorColumn, 7);

      t.write('\x1b[5H');
      expect(t.cursorRow, 4);
      expect(t.cursorColumn, 0);
    });

    test('omitted row or col in CSI H/f defaults to 1', () {
      final t = createTerminal(cols: 20, rows: 10);

      t.write('\x1b[;10H');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 9);

      t.write('\x1b[4;H');
      expect(t.cursorRow, 3);
      expect(t.cursorColumn, 0);

      t.write('\x1b[3;7f');
      expect(t.cursorRow, 2);
      expect(t.cursorColumn, 6);

      t.write('\x1b[H');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 0);
    });

    test('leading empty SGR parameter resets style before setting bold', () {
      final t = createTerminal(cols: 10, rows: 2);
      t.write('\x1b[3;4mA\x1b[;1mB');

      final line = t.buffer.lines[0];
      expect(line.getAttributes(0) & CellAttr.italic, isNonZero);
      expect(line.getAttributes(0) & CellAttr.underline, isNonZero);
      expect(line.getAttributes(1) & CellAttr.italic, 0);
      expect(line.getAttributes(1) & CellAttr.underline, 0);
      expect(line.getAttributes(1) & CellAttr.bold, isNonZero);
    });
  });

  group('multi-frame relative redraw regression', () {
    test('10 dynamic right-aligned frames do not wrap, drift, or duplicate', () {
      const cols = 63;
      const rows = 20;
      final t = createTerminal(cols: cols, rows: rows);

      String rightAlign(String left, String right) {
        final gap = cols - left.length - right.length;
        expect(gap, greaterThanOrEqualTo(0));
        return '$left${' ' * gap}$right';
      }

      // Initial layout: 3 summary lines, blank line, 2 right-aligned worker
      // lines touching col 62, divider, prompt, bottom status bar.
      final init = StringBuffer()
        ..write('Summary header\r\n')
        ..write('  - Checked wrap rules\r\n')
        ..write('  - Running background workers\r\n')
        ..write('\r\n')
        ..write(rightAlign('  * worker-alpha  Running unit suite', ' 9s'))
        ..write('\r\n')
        ..write(rightAlign('  * worker-beta   Checking lint rules', ' 9s'))
        ..write('\r\n')
        ..write('${'-' * cols}\r\n')
        ..write('> Type a command...\r\n')
        ..write(rightAlign('  ready . 2 active', '  workers .   9s'))
        ..write('\r\x1b[1A\x1b[2C');

      t.write(init.toString());
      expect(t.cursorRow, 7);
      expect(t.cursorColumn, 2);

      var notifications = 0;
      t.addListener(() => notifications++);

      const spinners = ['|', '/', '-', r'\'];
      const returnLeft = cols - 1 - 2; // 60

      for (var i = 0; i < 10; i++) {
        final sec = (10 + i).toString().padLeft(2);
        final spin = spinners[i % spinners.length];

        // Split each synchronized frame across 3 writes to verify ?2026
        // batching and relative cursor math together.
        t.write(
          '\x1b[?2026h\x1b[?7l\r\x1b[3A'
          '${rightAlign('  $spin worker-alpha  Running unit suite', '${sec}s')}',
        );
        t.write('\n\x08\x08${sec}s\n\n\n\x1b[15D  workers .  ${sec}s');
        t.write('\x1b[1A\x1b[${returnLeft}D\x1b[?7h\x1b[?2026l');

        expect(notifications, i + 1, reason: 'frame $i should notify once');
        expect(t.cursorRow, 7, reason: 'frame $i drifted vertically');
        expect(t.cursorColumn, 2, reason: 'frame $i drifted horizontally');
        expect(t.buffer.pendingWrap, isFalse);
        expect(
          lineText(t, 4),
          rightAlign('  $spin worker-alpha  Running unit suite', '${sec}s'),
        );
        expect(
          lineText(t, 5),
          rightAlign('  * worker-beta   Checking lint rules', '${sec}s'),
        );
        expect(lineText(t, 6), '-' * cols);
        expect(lineText(t, 7), '> Type a command...');
        expect(
          lineText(t, 8),
          rightAlign('  ready . 2 active', '  workers .  ${sec}s'),
        );
        expect(lineText(t, 9), '', reason: 'no spurious overflow on row 9');
      }
    });
  });
}
