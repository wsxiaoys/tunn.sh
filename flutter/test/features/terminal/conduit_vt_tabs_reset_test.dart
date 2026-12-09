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

  String lineText(VtTerminal terminal, int row) {
    final vp = VtViewport(terminal: terminal);
    try {
      return vp.update().viewportRows[row].text;
    } finally {
      vp.dispose();
    }
  }

  group('HTS (ESC H), TBC (CSI g), and DECST8C (CSI ? 5 W)', () {
    test('TBC 3 + HTS sets custom tab stops so HT lands on exact columns', () {
      final t = createTerminal(cols: 63, rows: 10);

      final setup = StringBuffer('\x1b[3g');
      for (var col = 9; col <= 57; col += 8) {
        setup.write('\x1b[${col}G\x1bH');
      }
      setup.write('\x1b[1G');
      writeStr(t, setup.toString());

      writeStr(t, 'A\tB\tC');
      expect(t.cursorY, 0);
      expect(t.cursorX, 17);
      expect(lineText(t, 0), 'A       B       C');

      writeStr(t, '\x1b[2;1H\x1b[3g\x1b[5G\x1bH\x1b[12G\x1bH\x1b[1G');
      writeStr(t, 'x\ty\tz');
      expect(t.cursorY, 1);
      expect(t.cursorX, 12);
      expect(lineText(t, 1), 'x   y      z');

      writeStr(t, '\x1b[3;5H\x1b[0g\x1b[1G');
      writeStr(t, 'a\tb');
      expect(t.cursorX, 12);
      expect(lineText(t, 2), 'a          b');
    });

    test('DECST8C (CSI ? 5 W) restores 8-column tab stops after TBC 3', () {
      final t = createTerminal(cols: 40, rows: 4);

      writeStr(t, '\x1b[3g\x1b[1;1H\t');
      expect(t.cursorX, 39);

      writeStr(t, '\x1b[?5W\x1b[2;1H1\t2\t3');
      expect(t.cursorY, 1);
      expect(t.cursorX, 17);
      expect(lineText(t, 1), '1       2       3');
    });
  });

  group('CBT (CSI Ps Z) and CHT (CSI Ps I)', () {
    test('CBT moves backward across tab stops and clamps at 0', () {
      final t = createTerminal(cols: 63, rows: 4);

      writeStr(t, '\x1b[1;61H\x1b[4Z');
      expect(t.cursorX, 32);

      writeStr(t, '\x1b[Z');
      expect(t.cursorX, 24);

      writeStr(t, '\x1b[10Z');
      expect(t.cursorX, 0);
    });

    test('CHT moves forward across tab stops and clamps at edge', () {
      final t = createTerminal(cols: 30, rows: 4);

      writeStr(t, '\x1b[1;1H\x1b[3I');
      expect(t.cursorX, 24);

      writeStr(t, '\x1b[I');
      expect(t.cursorX, 29);
      expect(t.hasCursorPendingWrap, isFalse);

      writeStr(t, '\x1b[1;2H\x1b[I');
      expect(t.cursorX, 8);
    });
  });

  group('standard CSI cursor aliases and SCOSC/SCORC', () {
    test('HPR (a), VPR (e), and HPA (`) move cursor', () {
      final t = createTerminal(cols: 30, rows: 10);

      writeStr(t, '\x1b[5a');
      expect(t.cursorX, 5);
      writeStr(t, '\x1b[a');
      expect(t.cursorX, 6);

      writeStr(t, '\x1b[3e');
      expect(t.cursorY, 3);
      writeStr(t, '\x1b[e');
      expect(t.cursorY, 4);

      writeStr(t, '\x1b[12`');
      expect(t.cursorX, 11);
      writeStr(t, '\x1b[`');
      expect(t.cursorX, 0);
    });

    test('SCOSC (CSI s) and SCORC (CSI u) ignore Kitty keyboard sequences', () {
      final t = createTerminal(cols: 30, rows: 10);

      writeStr(t, '\x1b[3;8H\x1b[s\x1b[6;15H');
      expect(t.cursorY, 5);
      expect(t.cursorX, 14);

      writeStr(t, '\x1b[>5u\x1b[=0;1u\x1b[?u\x1b[<u');
      expect(t.cursorY, 5);
      expect(t.cursorX, 14);

      writeStr(t, '\x1b[u');
      expect(t.cursorY, 2);
      expect(t.cursorX, 7);
    });
  });

  group('DECSTR (CSI ! p) and RIS (ESC c)', () {
    test('DECSTR resets modes and style without clearing screen or moving cursor', () {
      final t = createTerminal(cols: 30, rows: 10);

      writeStr(t, 'keep this text\x1b[4;13H\x1b[1;31m\x1b[?7l\x1b[?25l');
      expect(t.isModeEnabled(TerminalMode.wraparound), isFalse);
      expect(t.isModeEnabled(TerminalMode.cursorVisible), isFalse);

      writeStr(t, '\x1b[!p');

      expect(t.isModeEnabled(TerminalMode.wraparound), isTrue);
      expect(t.isModeEnabled(TerminalMode.cursorVisible), isTrue);
      expect(lineText(t, 0), 'keep this text');
      expect(t.cursorY, 3);
      expect(t.cursorX, 12);
    });

    test('RIS (ESC c) performs full terminal reset', () {
      final t = createTerminal(cols: 30, rows: 10);

      writeStr(t, 'main line\r\nsecond line\x1b[?1049halt buffer text');
      writeStr(t, '\x1b[?1000h\x1b[?1006h\x1b[?2004h\x1b[?2026h\x1b[?7l\x1b[?25l');
      expect(t.activeScreen, TerminalScreen.alternate);

      writeStr(t, '\x1bc');

      expect(t.activeScreen, TerminalScreen.primary);
      expect(t.cursorY, 0);
      expect(t.cursorX, 0);
      expect(lineText(t, 0), '');
      expect(t.isModeEnabled(TerminalMode.wraparound), isTrue);
      expect(t.isModeEnabled(TerminalMode.cursorVisible), isTrue);
      expect(t.isMouseTracking, isFalse);
      expect(t.isModeEnabled(TerminalMode.synchronizedOutput), isFalse);

      writeStr(t, '\t');
      expect(t.cursorX, 8);
    });
  });

  group('CAN (0x18) and SUB (0x1A) sequence cancellation', () {
    test('CAN/SUB aborts incomplete CSI and OSC without corrupting next tokens', () {
      final t = createTerminal(cols: 30, rows: 5);
      String? lastTitle;
      t.onTitleChanged = (title) => lastTitle = title;

      writeStr(t, '\x1b[?7l\x18\x1b[!pOK');
      expect(t.isModeEnabled(TerminalMode.wraparound), isTrue);
      expect(lineText(t, 0), 'OK');

      writeStr(t, '\x1b[99');
      writeStr(t, '\x18\x1b[2;1Hafter-can');
      expect(t.cursorY, 1);
      expect(lineText(t, 1), 'after-can');

      writeStr(t, '\x1b[12;\x1a!');
      expect(lineText(t, 1), 'after-can!');

      writeStr(t, '\x1b]2;aborted-title\x18\x1b[3;1Hclean');
      expect(lastTitle, isNull);
      expect(lineText(t, 2), 'clean');
    });
  });

  group('DECSET/DECRST 1049 and CSI 0 parameter defaults', () {
    test('CSI ? 1049 h/l saves and restores cursor across alt buffer switch', () {
      final t = createTerminal(cols: 20, rows: 6);
      writeStr(t, '\x1b[3;6H\x1b[1mmain');
      expect(t.cursorY, 2);
      expect(t.cursorX, 9);

      writeStr(t, '\x1b[?1049h\x1b[0m\x1b[1;1Halt');
      expect(t.activeScreen, TerminalScreen.alternate);
      expect(t.cursorY, 0);
      expect(t.cursorX, 3);

      writeStr(t, '\x1b[?1049l');
      expect(t.activeScreen, TerminalScreen.primary);
      expect(t.cursorY, 2);
      expect(t.cursorX, 9);
      expect(lineText(t, 2), '     main');
    });

    test('CSI omitted param L/M/P/S/T/X/@ each default to 1', () {
      final tL = createTerminal(cols: 10, rows: 4);
      writeStr(tL, 'row0\r\nrow1\r\nrow2\x1b[2;1H\x1b[L');
      expect(lineText(tL, 0), 'row0');
      expect(lineText(tL, 1), '');
      expect(lineText(tL, 2), 'row1');
      expect(lineText(tL, 3), 'row2');

      final tM = createTerminal(cols: 10, rows: 4);
      writeStr(tM, 'row0\r\nrow1\r\nrow2\x1b[2;1H\x1b[M');
      expect(lineText(tM, 0), 'row0');
      expect(lineText(tM, 1), 'row2');
      expect(lineText(tM, 2), '');

      final tP = createTerminal(cols: 10, rows: 2);
      writeStr(tP, 'abcdef\x1b[1;2H\x1b[P');
      expect(lineText(tP, 0), 'acdef');

      final tS = createTerminal(cols: 10, rows: 3);
      writeStr(tS, 'r0\r\nr1\r\nr2\x1b[S');
      expect(lineText(tS, 0), 'r1');
      expect(lineText(tS, 1), 'r2');
      expect(lineText(tS, 2), '');

      final tT = createTerminal(cols: 10, rows: 3);
      writeStr(tT, 'r0\r\nr1\r\nr2\x1b[T');
      expect(lineText(tT, 0), '');
      expect(lineText(tT, 1), 'r0');
      expect(lineText(tT, 2), 'r1');

      final tX = createTerminal(cols: 10, rows: 2);
      writeStr(tX, 'abcdef\x1b[1;3H\x1b[X');
      expect(lineText(tX, 0), 'ab def');

      final tAt = createTerminal(cols: 10, rows: 2);
      writeStr(tAt, 'abcdef\x1b[1;3H\x1b[@');
      expect(lineText(tAt, 0), 'ab cdef');
    });
  });

  group('synthetic streaming TUI regression (attach + CJK + HT + CBT)', () {
    test('zero ghost lines and exact cursor across attach and CBT redraws', () {
      const cols = 63;
      const rows = 24;
      final t = createTerminal(cols: cols, rows: rows);

      final attach = StringBuffer('\x18\x1b[!p\x1b[?25l\x1b[2J\x1b[H\x1b[3g');
      for (var col = 9; col <= 57; col += 8) {
        attach.write('\x1b[${col}G\x1bH');
      }
      attach.write('\x1b[1;1H');
      writeStr(t, attach.toString());

      writeStr(t, '\x1b[?5W\x1b[>1u\x1b[?2026\$p');

      writeStr(
        t,
        '\x1b[?2026h'
        '标题：终端标签停靠与光标回退测试\r\n'
        '第一段内容包含中英文混合排版 alpha beta gamma delta epsilon。\r\n'
        '\r\n'
        '\x1b[4;1H${'-' * cols}\r\n'
        '> \r\n'
        '  mode\tstatus: ready\t\t\t\ttokens: 120\r\n'
        '\x1b[5;3H\x1b[?25h\x1b[?2026l',
      );

      expect(t.cursorY, 4);
      expect(t.cursorX, 2);
      expect(lineText(t, 0), '标题：终端标签停靠与光标回退测试');
      expect(lineText(t, 3), '-' * cols);
      expect(lineText(t, 4), '> ');
      expect(
        lineText(t, 5),
        '  mode  status: ready                           tokens: 120',
      );
      expect(lineText(t, 6), '');

      for (var step = 1; step <= 8; step++) {
        final tok = (120 + step * 15).toString().padLeft(3);
        final elapsed = '${step.toString().padLeft(2)}s';
        writeStr(
          t,
          '\x1b[?2026h\x1b[?25l'
          '\x1b[6;1H  mode\tstatus: stream\t\t\t\ttokens: $tok'
          '\x1b[6;61H\x1b[4Zstep:$step ($elapsed)   '
          '\x1b[5;3H\x1b[?25h\x1b[?2026l',
        );

        expect(t.cursorY, 4, reason: 'step $step vertical drift');
        expect(t.cursorX, 2, reason: 'step $step horizontal drift');
        expect(t.hasCursorPendingWrap, isFalse);
        expect(lineText(t, 3), '-' * cols);
        expect(lineText(t, 4), '> ');
        expect(
          lineText(t, 5),
          '  mode  status: stream          step:$step ($elapsed)    tokens: $tok',
        );
        expect(lineText(t, 6), '', reason: 'step $step created ghost line');
      }
    });
  });

  group('in-stream RIS and direct reset', () {
    test('in-stream RIS (ESC c) preserves trailing bytes in the same write', () {
      final t = createTerminal(cols: 20, rows: 4);
      writeStr(t, 'OLD-CONTENT\r\n');

      writeStr(t, '\x1bcHello');

      expect(lineText(t, 0), 'Hello');
      expect(t.cursorY, 0);
      expect(t.cursorX, 5);
    });

    test('CAN + direct reset clears incomplete parser state', () {
      final t = createTerminal(cols: 20, rows: 4);
      writeStr(t, 'old\r\n\x1b]0;unterminated');

      writeStr(t, '\x18');
      t.reset();
      writeStr(t, 'FRESH');

      expect(lineText(t, 0), 'FRESH');
    });
  });
}
