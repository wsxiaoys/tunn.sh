import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

void main() {
  VtTerminal createTerminal({required int cols, required int rows}) {
    final terminal = VtTerminal(cols: cols, rows: rows)
      ..scrollbackMaxBytes = null
      ..scrollbackMaxLines = 200;
    addTearDown(terminal.dispose);
    return terminal;
  }

  void writeStr(VtTerminal t, String s) =>
      t.write(Uint8List.fromList(utf8.encode(s)));

  VtFrame capture(VtTerminal t) {
    final vp = VtViewport(terminal: t);
    try {
      return vp.update();
    } finally {
      vp.dispose();
    }
  }

  String lineText(VtTerminal terminal, int row) =>
      capture(terminal).viewportRows[row].text;

  group('pendingWrap and cursor invariant', () {
    test('last-column write enters pendingWrap without wrapping yet', () {
      final t = createTerminal(cols: 5, rows: 4);
      writeStr(t, 'abcde');

      expect(t.cursorY, 0);
      expect(t.cursorX, 4);
      expect(t.hasCursorPendingWrap, isTrue);
      expect(lineText(t, 0), 'abcde');
      expect(lineText(t, 1), '');
      expect(capture(t).viewportRows[1].isWrapped, isFalse);

      writeStr(t, 'f');

      expect(t.cursorY, 1);
      expect(t.cursorX, 1);
      expect(t.hasCursorPendingWrap, isFalse);
      expect(lineText(t, 0), 'abcde');
      expect(lineText(t, 1), 'f');
      expect(capture(t).viewportRows[1].isWrapped, isTrue);
    });

    test('BS from pendingWrap moves from cols - 1 to cols - 2', () {
      final t = createTerminal(cols: 5, rows: 4);
      writeStr(t, 'abcde');
      expect(t.cursorX, 4);
      expect(t.hasCursorPendingWrap, isTrue);

      writeStr(t, '\x08');
      expect(t.cursorY, 0);
      expect(t.cursorX, 3);
      expect(t.hasCursorPendingWrap, isFalse);

      writeStr(t, 'XY');
      expect(t.cursorY, 0);
      expect(t.cursorX, 4);
      expect(t.hasCursorPendingWrap, isTrue);
      expect(lineText(t, 0), 'abcXY');
      expect(lineText(t, 1), '');
    });

    test('CUB from pendingWrap moves relative to cols - 1', () {
      final t = createTerminal(cols: 10, rows: 4);
      writeStr(t, '0123456789');
      expect(t.cursorX, 9);
      expect(t.hasCursorPendingWrap, isTrue);

      writeStr(t, '\x1b[3D');
      expect(t.cursorY, 0);
      expect(t.cursorX, 6);
      expect(t.hasCursorPendingWrap, isFalse);

      writeStr(t, 'ABCD');
      expect(t.cursorY, 0);
      expect(t.cursorX, 9);
      expect(t.hasCursorPendingWrap, isTrue);
      expect(lineText(t, 0), '012345ABCD');
      expect(lineText(t, 1), '');
    });

    test('LF from pendingWrap clears pendingWrap without double newline', () {
      final t = createTerminal(cols: 5, rows: 4);
      writeStr(t, 'abcde\nZ');

      expect(t.cursorY, 1);
      expect(t.cursorX, 4);
      expect(t.hasCursorPendingWrap, isTrue);
      expect(lineText(t, 0), 'abcde');
      expect(lineText(t, 1), '    Z');
      expect(lineText(t, 2), '');
    });

    test('LF + BS BS from last column lands at cols - 3 on next row', () {
      final t = createTerminal(cols: 10, rows: 4);
      writeStr(t, '0123456789\n\x08\x08XYZ');

      expect(t.cursorY, 1);
      expect(t.cursorX, 9);
      expect(t.hasCursorPendingWrap, isTrue);
      expect(lineText(t, 0), '0123456789');
      expect(lineText(t, 1), '       XYZ');
      expect(lineText(t, 2), '');
    });

    test('saveCursor and restoreCursor preserve pendingWrap', () {
      final t = createTerminal(cols: 5, rows: 4);
      writeStr(t, 'abcde\x1b7\r\nhello\x1b8Z');

      expect(t.cursorY, 1);
      expect(t.cursorX, 1);
      expect(lineText(t, 0), 'abcde');
      expect(lineText(t, 1), 'Zello');
      expect(capture(t).viewportRows[1].isWrapped, isTrue);
    });

    test('tab stops at cols - 1 without entering pendingWrap', () {
      final t = createTerminal(cols: 10, rows: 4);
      writeStr(t, '\t\t');

      expect(t.cursorY, 0);
      expect(t.cursorX, 9);
      expect(t.hasCursorPendingWrap, isFalse);

      writeStr(t, 'X');
      expect(t.cursorY, 0);
      expect(t.cursorX, 9);
      expect(t.hasCursorPendingWrap, isTrue);
      expect(lineText(t, 0), '         X');
      expect(lineText(t, 1), '');
    });

    test('EL 1 (eraseLineToCursor) erases through cursor inclusive', () {
      final t = createTerminal(cols: 6, rows: 2);
      writeStr(t, 'abcdef\x1b[1;3H\x1b[1K');

      expect(lineText(t, 0), '   def');
    });
  });

  group('DECAWM (autoWrapMode ?7l / ?7h)', () {
    test('DECAWM off overwrites last column in place without wrapping', () {
      final t = createTerminal(cols: 5, rows: 4);
      writeStr(t, '\x1b[?7l');
      expect(t.isModeEnabled(TerminalMode.wraparound), isFalse);

      writeStr(t, 'abcdefgh');
      expect(t.cursorY, 0);
      expect(t.cursorX, 4);
      expect(lineText(t, 0), 'abcdh');
      expect(lineText(t, 1), '');
    });

    test('disabling DECAWM while pendingWrap prevents wrap on next write', () {
      final t = createTerminal(cols: 5, rows: 4);
      writeStr(t, 'abcde');
      expect(t.hasCursorPendingWrap, isTrue);

      writeStr(t, '\x1b[?7lZ');
      expect(t.cursorY, 0);
      expect(t.cursorX, 4);
      expect(lineText(t, 0), 'abcdZ');
      expect(lineText(t, 1), '');
    });

    test('re-enabling DECAWM restores wrapping', () {
      final t = createTerminal(cols: 5, rows: 4);
      writeStr(t, '\x1b[?7labcdef\x1b[?7h\r\n123456');

      expect(lineText(t, 0), 'abcdf');
      expect(lineText(t, 1), '12345');
      expect(lineText(t, 2), '6');
      expect(capture(t).viewportRows[2].isWrapped, isTrue);
    });
  });

  group('zero-width and wide characters', () {
    test('wide char fitting exact last two columns enters pendingWrap', () {
      final t = createTerminal(cols: 6, rows: 3);
      writeStr(t, 'abcd中');

      expect(t.cursorY, 0);
      expect(t.cursorX, 5);
      expect(t.hasCursorPendingWrap, isTrue);
      expect(lineText(t, 0), 'abcd中');
      expect(lineText(t, 1), '');

      writeStr(t, 'X');
      expect(t.cursorY, 1);
      expect(t.cursorX, 1);
      expect(t.hasCursorPendingWrap, isFalse);
      expect(lineText(t, 1), 'X');
      expect(capture(t).viewportRows[1].isWrapped, isTrue);
    });

    test('wide char at last column wraps cleanly when autoWrapMode is on', () {
      final t = createTerminal(cols: 5, rows: 3);
      writeStr(t, 'abcd!\x1b[1;5H中');

      expect(t.cursorY, 1);
      expect(t.cursorX, 2);
      expect(t.hasCursorPendingWrap, isFalse);
      expect(lineText(t, 0), 'abcd');
      expect(lineText(t, 1), '中');
      final row1 = capture(t).viewportRows[1];
      expect(row1.isWrapped, isTrue);
      expect(row1.widthAt(0), CellWidth.wide);
      expect(row1.codePointAt(1), 0);
      expect(row1.widthAt(1), CellWidth.spacerTail);
    });

    test('overwriting either half of a wide char clears the other half', () {
      final t = createTerminal(cols: 6, rows: 2);
      writeStr(t, 'a中文b\x1b[1;3HX');
      expect(capture(t).viewportRows[0].codePointAt(1), 0);
      expect(lineText(t, 0), 'a X文b');
    });
  });

  group('DECRQM mode reports (CSI ? Ps \$ p / CSI Ps \$ p)', () {
    test('reports DEC mode 2026 as recognized (reset) via DECRPM', () {
      final outputs = <String>[];
      final t = createTerminal(cols: 20, rows: 4)
        ..onWritePty = (bytes) => outputs.add(utf8.decode(bytes));

      writeStr(t, '\x1b[?2026\$p');
      expect(outputs, ['\x1b[?2026;2\$y']);
    });

    test('reports recognized DEC private modes and unknown modes accurately', () {
      final outputs = <String>[];
      final t = createTerminal(cols: 20, rows: 4)
        ..onWritePty = (bytes) => outputs.add(utf8.decode(bytes));

      writeStr(t, '\x1b[?2004h\x1b[?1004h\x1b[?1049h');
      writeStr(t, '\x1b[?2004\$p\x1b[?1004\$p\x1b[?1049\$p\x1b[?25\$p\x1b[?9999\$p');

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
      final t = createTerminal(cols: 20, rows: 4)
        ..onWritePty = (bytes) => outputs.add(utf8.decode(bytes));

      writeStr(t, '\x1b[4h\x1b[4\$p\x1b[20\$p\x1b[99\$p');
      expect(outputs, ['\x1b[4;1\$y', '\x1b[20;2\$y', '\x1b[99;0\$y']);
    });
  });

  group('CSI cursor position (CUP / HVP) and empty params', () {
    test('single-parameter CSI H sets row and defaults col to 1', () {
      final t = createTerminal(cols: 20, rows: 10);
      writeStr(t, '\x1b[2;8H');
      expect(t.cursorY, 1);
      expect(t.cursorX, 7);

      writeStr(t, '\x1b[5H');
      expect(t.cursorY, 4);
      expect(t.cursorX, 0);
    });

    test('omitted row or col in CSI H/f defaults to 1', () {
      final t = createTerminal(cols: 20, rows: 10);

      writeStr(t, '\x1b[;10H');
      expect(t.cursorY, 0);
      expect(t.cursorX, 9);

      writeStr(t, '\x1b[4;H');
      expect(t.cursorY, 3);
      expect(t.cursorX, 0);

      writeStr(t, '\x1b[3;7f');
      expect(t.cursorY, 2);
      expect(t.cursorX, 6);

      writeStr(t, '\x1b[H');
      expect(t.cursorY, 0);
      expect(t.cursorX, 0);
    });

    test('leading empty SGR parameter resets style before setting bold', () {
      final t = createTerminal(cols: 10, rows: 2);
      writeStr(t, '\x1b[3;4mA\x1b[;1mB');

      final row = capture(t).viewportRows[0];
      expect(row.attributes[0].italic, isTrue);
      expect(row.attributes[0].hasUnderline, isTrue);
      expect(row.attributes[1].italic, isFalse);
      expect(row.attributes[1].hasUnderline, isFalse);
      expect(row.attributes[1].bold, isTrue);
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

      writeStr(t, init.toString());
      expect(t.cursorY, 7);
      expect(t.cursorX, 2);

      const spinners = ['|', '/', '-', r'\'];
      const returnLeft = cols - 1 - 2;

      for (var i = 0; i < 10; i++) {
        final sec = (10 + i).toString().padLeft(2);
        final spin = spinners[i % spinners.length];

        writeStr(
          t,
          '\x1b[?2026h\x1b[?7l\r\x1b[3A'
          '${rightAlign('  $spin worker-alpha  Running unit suite', '${sec}s')}',
        );
        writeStr(t, '\n\x08\x08${sec}s\n\n\n\x1b[15D  workers .  ${sec}s');
        writeStr(t, '\x1b[1A\x1b[${returnLeft}D\x1b[?7h\x1b[?2026l');

        expect(t.cursorY, 7, reason: 'frame $i drifted vertically');
        expect(t.cursorX, 2, reason: 'frame $i drifted horizontally');
        expect(t.hasCursorPendingWrap, isFalse);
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
