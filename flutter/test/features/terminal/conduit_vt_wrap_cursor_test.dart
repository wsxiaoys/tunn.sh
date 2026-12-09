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
    test('buffers input across chunks without mutating buffer until ?2026l', () {
      final t = createTerminal(cols: 20, rows: 4);
      t.write('previous frame');
      var notifications = 0;
      t.addListener(() => notifications++);

      // Chunk 1 starts a synchronized clear + redraw from the top.
      t.write('\x1b[?2026h\x1b[3J\x1b[2J\x1b[Hhello ');
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);
      // Previous complete frame stays intact so mid-sync paints never flicker.
      expect(lineText(t, 0), 'previous frame');

      t.write('world');
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);
      expect(lineText(t, 0), 'previous frame');

      t.write('!\x1b[?2026l');
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, 1);
      expect(lineText(t, 0), 'hello world!');
    });

    test('flushes when ?2026l is split across chunk boundaries', () {
      final t = createTerminal(cols: 20, rows: 4);
      t.write('old');
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[?2026h\x1b[2J\x1b[Hnew\x1b[?202');
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);
      expect(lineText(t, 0), 'old');

      t.write('6l');
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, 1);
      expect(lineText(t, 0), 'new');
    });

    test('commits complete prefix and buffers trailing unclosed ?2026h', () {
      final t = createTerminal(cols: 20, rows: 4);
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[?2026hfirst\x1b[?2026l\x1b[?2026h\x1b[2J\x1b[Hsecond');
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 1);
      expect(lineText(t, 0), 'first');

      t.write('\x1b[?2026l');
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, 2);
      expect(lineText(t, 0), 'second');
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

    test('resize preserves synchronized buffer until ?2026l arrives', () {
      final t = createTerminal(cols: 20, rows: 4);
      t.write('stable');
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[?2026h\x1b[2J\x1b[Hpending');
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);
      expect(lineText(t, 0), 'stable');

      // Keyboard/viewport resize during an in-flight sync frame must not abort
      // sync mode or expose the half-cleared frame.
      t.resize(30, 5);
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);
      expect(lineText(t, 0), 'stable');

      t.write(' done\x1b[?2026l');
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, 1);
      expect(lineText(t, 0), 'pending done');
    });

    test('safety timeout flushes unclosed ?2026h block', () async {
      final t = Terminal(
        maxLines: 100,
        syncOutputTimeout: const Duration(milliseconds: 25),
      )..resize(20, 4);
      t.write('before');
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[?2026h\x1b[2J\x1b[Hstuck');
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);
      expect(lineText(t, 0), 'before');

      await Future<void>.delayed(const Duration(milliseconds: 60));
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, 1);
      expect(lineText(t, 0), 'stuck');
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

    test('flushes when ESC c (RIS) arrives inside a buffered sync block', () {
      final t = createTerminal(cols: 20, rows: 4);
      t.write('old');
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[?2026hpartial');
      expect(t.synchronizedOutputMode, isTrue);
      expect(notifications, 0);
      expect(lineText(t, 0), 'old');

      t.write('\x1bcreset');
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, 1);
      expect(lineText(t, 0), 'reset');
    });

    test('handles ?2026h opener split across chunk boundaries', () {
      final t = createTerminal(cols: 20, rows: 4);
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[?202');
      expect(t.synchronizedOutputMode, isFalse);
      t.write('6hfirst ');
      expect(t.synchronizedOutputMode, isTrue);
      final beforeClose = notifications;

      t.write('second\x1b[?2026l');
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, beforeClose + 1);
      expect(lineText(t, 0), 'first second');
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

  group('DECRQM mode reports (CSI ? Ps \$ p / CSI Ps \$ p)', () {
    test('reports DEC mode 2026 as recognized (reset) via DECRPM', () {
      final outputs = <String>[];
      final t = createTerminal(cols: 20, rows: 4)..onOutput = outputs.add;

      t.write('\x1b[?2026\$p');
      expect(outputs, ['\x1b[?2026;2\$y']);
    });

    test('reports recognized DEC private modes and unknown modes accurately', () {
      final outputs = <String>[];
      final t = createTerminal(cols: 20, rows: 4)..onOutput = outputs.add;

      t.write('\x1b[?2004h\x1b[?1004h\x1b[?1049h');
      t.write('\x1b[?2004\$p\x1b[?1004\$p\x1b[?1049\$p\x1b[?25\$p\x1b[?9999\$p');

      expect(outputs, [
        '\x1b[?2004;1\$y',
        '\x1b[?1004;1\$y',
        '\x1b[?1049;1\$y',
        '\x1b[?25;1\$y',
        '\x1b[?9999;0\$y',
      ]);
    });

    test('reports ANSI modes (IRM 4, LNM 20) and unknown ANSI modes', () {
      final outputs = <String>[];
      final t = createTerminal(cols: 20, rows: 4)..onOutput = outputs.add;

      t.write('\x1b[4h\x1b[4\$p\x1b[20\$p\x1b[99\$p');
      expect(outputs, ['\x1b[4;1\$y', '\x1b[20;2\$y', '\x1b[99;0\$y']);
    });

    test('TerminalDebugger records DECRQM without error', () {
      final debugger = TerminalDebugger();
      debugger.write('\x1b[?2026\$p\x1b[4\$p');

      expect(debugger.commands.length, 2);
      expect(debugger.commands[0].explanation, ['requestDecMode(2026)']);
      expect(debugger.commands[0].error, isFalse);
      expect(debugger.commands[1].explanation, ['requestMode(4)']);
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

  group('bare screen-clear coalescing', () {
    test(
      'bare CSI 2J 3J H followed by chunked ?2026h ... ?2026l applies atomically without blank frame',
      () {
        final t = createTerminal(cols: 20, rows: 4);
        addTearDown(t.resetParser);
        t.write('old scrollback\r\nold row 1\r\nold row 2\r\nold row 3\r\nold row 4');
        expect(t.buffer.scrollBack, greaterThan(0));

        var notifications = 0;
        t.addListener(() => notifications++);

        // Packet 1 (e.g. agy #03): bare clear + home 1ms before sync block.
        t.write('\x1b[2J\x1b[3J\x1b[H');
        expect(notifications, 0);
        expect(t.synchronizedOutputMode, isFalse);
        expect(t.buffer.scrollBack, greaterThan(0));
        expect(lineText(t, 0), 'old row 1');

        // Packet 2 (e.g. agy #04 first chunk): unclosed ?2026h redraw.
        // The pending clear must be folded into the sync buffer, not parsed
        // before entering sync mode.
        t.write('\x1b[?2026hnew row 0\r\n');
        expect(t.synchronizedOutputMode, isTrue);
        expect(notifications, 0);
        expect(t.buffer.scrollBack, greaterThan(0));
        expect(lineText(t, 0), 'old row 1');

        // Packet 3: closing chunk with ?2026l commits clear + redraw in 1 frame.
        t.write('new row 1\x1b[?2026l');
        expect(t.synchronizedOutputMode, isFalse);
        expect(notifications, 1);
        expect(t.buffer.scrollBack, 0);
        expect(lineText(t, 0), 'new row 0');
        expect(lineText(t, 1), 'new row 1');
        expect(lineText(t, 2), '');
      },
    );

    test(
      'single-chunk bare CSI 2J 3J H + unclosed ?2026h buffers both until ?2026l',
      () {
        final t = createTerminal(cols: 20, rows: 4);
        addTearDown(t.resetParser);
        t.write('previous frame');
        var notifications = 0;
        t.addListener(() => notifications++);

        t.write('\x1b[2J\x1b[3J\x1b[H\x1b[?2026hpart1 ');
        expect(t.synchronizedOutputMode, isTrue);
        expect(notifications, 0);
        expect(lineText(t, 0), 'previous frame');

        t.write('part2\x1b[?2026l');
        expect(t.synchronizedOutputMode, isFalse);
        expect(notifications, 1);
        expect(lineText(t, 0), 'part1 part2');
      },
    );

    test('bare clear followed by plain redraw notifies once with new content', () {
      final t = createTerminal(cols: 20, rows: 4);
      addTearDown(t.resetParser);
      t.write('stale');
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[2J\x1b[3J\x1b[H');
      expect(notifications, 0);
      expect(lineText(t, 0), 'stale');

      t.write('fresh');
      expect(notifications, 1);
      expect(lineText(t, 0), 'fresh');
    });

    test('standalone bare clear flushes after clearCoalesceTimeout', () async {
      final t = Terminal(
        maxLines: 100,
        clearCoalesceTimeout: const Duration(milliseconds: 25),
      )..resize(20, 4);
      addTearDown(t.resetParser);
      t.write('before clear');
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[2J\x1b[3J\x1b[H');
      expect(notifications, 0);
      expect(lineText(t, 0), 'before clear');

      await Future<void>.delayed(const Duration(milliseconds: 60));
      expect(notifications, 1);
      expect(lineText(t, 0), '');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 0);
    });

    test('resetParser cancels pending clear timer cleanly', () async {
      final t = Terminal(
        maxLines: 100,
        clearCoalesceTimeout: const Duration(milliseconds: 25),
      )..resize(20, 4);
      t.write('keep me');
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[2J\x1b[3J\x1b[H');
      expect(notifications, 0);

      t.resetParser();
      await Future<void>.delayed(const Duration(milliseconds: 60));
      expect(notifications, 0);
      expect(lineText(t, 0), 'keep me');
    });

    test('clearCoalesceTimeout Duration.zero disables coalescing', () {
      final t = Terminal(
        maxLines: 100,
        clearCoalesceTimeout: Duration.zero,
      )..resize(20, 4);
      t.write('immediate');
      var notifications = 0;
      t.addListener(() => notifications++);

      t.write('\x1b[2J\x1b[3J\x1b[H');
      expect(notifications, 1);
      expect(lineText(t, 0), '');
    });
  });
}
