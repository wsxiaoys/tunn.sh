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

  group('HTS (ESC H), TBC (CSI g), and DECST8C (CSI ? 5 W)', () {
    test('TBC 3 + HTS sets custom tab stops so HT lands on exact columns', () {
      final t = createTerminal(cols: 63, rows: 10);

      // Simulate multiplexer attach clearing all stops and re-setting every 8 cols.
      final setup = StringBuffer('\x1b[3g');
      for (var col = 9; col <= 57; col += 8) {
        setup.write('\x1b[${col}G\x1bH');
      }
      setup.write('\x1b[1G');
      t.write(setup.toString());

      t.write('A\tB\tC');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 17);
      expect(lineText(t, 0), 'A       B       C');

      // Custom irregular tab stops: clear all, set at 1-based cols 5 and 12 (0-based 4 and 11).
      t.write('\x1b[2;1H\x1b[3g\x1b[5G\x1bH\x1b[12G\x1bH\x1b[1G');
      t.write('x\ty\tz');
      expect(t.cursorRow, 1);
      expect(t.cursorColumn, 12);
      expect(lineText(t, 1), 'x   y      z');

      // TBC 0 clears only the stop at the current column.
      t.write('\x1b[3;5H\x1b[0g\x1b[1G');
      t.write('a\tb');
      expect(t.cursorColumn, 12);
      expect(lineText(t, 2), 'a          b');

      // Unsupported TBC parameter (CSI 2 g) leaves existing tab stops untouched.
      t.write('\x1b[4;1H\x1b[2g');
      t.write('p\tq');
      expect(t.cursorColumn, 12);
      expect(lineText(t, 3), 'p          q');
    });

    test('DECST8C (CSI ? 5 W) restores 8-column tab stops after TBC 3', () {
      final t = createTerminal(cols: 40, rows: 4);

      t.write('\x1b[3g');
      // With all stops cleared, HT jumps to viewWidth - 1.
      t.write('\x1b[1;1H\t');
      expect(t.cursorColumn, 39);

      // Non-5 or unprefixed W must not reset tab stops.
      t.write('\x1b[5W\x1b[?4W\x1b[?5;1W\x1b[1;1H\t');
      expect(t.cursorColumn, 39);

      // CSI ? 5 W restores default 8-column stops.
      t.write('\x1b[?5W\x1b[2;1H');
      t.write('1\t2\t3');
      expect(t.cursorRow, 1);
      expect(t.cursorColumn, 17);
      expect(lineText(t, 1), '1       2       3');
    });

    test('TabStops guards out-of-range indices safely', () {
      final stops = TabStops();
      expect(() => stops.setAt(-1), returnsNormally);
      expect(() => stops.setAt(2000), returnsNormally);
      expect(() => stops.clearAt(-1), returnsNormally);
      expect(() => stops.clearAt(2000), returnsNormally);
      expect(stops.isSetAt(-1), isFalse);
      expect(stops.isSetAt(2000), isFalse);
      expect(stops.findBackward(-1), isNull);
      expect(stops.findBackward(2000), isNotNull);
    });
  });

  group('CBT (CSI Ps Z) and CHT (CSI Ps I)', () {
    test('CBT moves backward across tab stops, handles 0/default, clamps at 0',
        () {
      final t = createTerminal(cols: 63, rows: 4);

      // Default stops: 0, 8, 16, 24, 32, 40, 48, 56.
      t.write('\x1b[1;61H'); // col 60
      t.write('\x1b[4Z'); // 60 -> 56 -> 48 -> 40 -> 32
      expect(t.cursorColumn, 32);

      t.write('\x1b[Z'); // default 1 -> 24
      expect(t.cursorColumn, 24);

      t.write('\x1b[0Z'); // 0 -> 1 -> 16
      expect(t.cursorColumn, 16);

      t.write('\x1b[10Z'); // clamps to 0
      expect(t.cursorColumn, 0);

      // Custom stops only at col 5 and col 15: from col 10, CBT 1 -> 5, CBT 1 -> 0.
      t.write('\x1b[3g\x1b[6G\x1bH\x1b[16G\x1bH\x1b[11G');
      expect(t.cursorColumn, 10);
      t.write('\x1b[Z');
      expect(t.cursorColumn, 5);
      t.write('\x1b[Z');
      expect(t.cursorColumn, 0);
    });

    test('CBT clears pendingWrap even when clamping to column 0', () {
      final t = createTerminal(cols: 5, rows: 3);
      t.write('abcde');
      expect(t.cursorColumn, 4);
      expect(t.buffer.pendingWrap, isTrue);

      t.write('\x1b[Z');
      expect(t.cursorColumn, 0);
      expect(t.buffer.pendingWrap, isFalse);

      // Even on a 1-column terminal already at col 0 with pendingWrap, CBT clears it.
      final narrow = createTerminal(cols: 1, rows: 3);
      narrow.write('a');
      expect(narrow.cursorColumn, 0);
      expect(narrow.buffer.pendingWrap, isTrue);

      narrow.write('\x1b[Z');
      expect(narrow.cursorColumn, 0);
      expect(narrow.buffer.pendingWrap, isFalse);
    });

    test('CHT moves forward across tab stops, handles 0/default, clamps at edge',
        () {
      final t = createTerminal(cols: 30, rows: 4);

      t.write('\x1b[1;1H');
      t.write('\x1b[3I'); // 0 -> 8 -> 16 -> 24
      expect(t.cursorColumn, 24);

      t.write('\x1b[I'); // no stop in (24, 30) -> clamps to 29
      expect(t.cursorColumn, 29);
      expect(t.buffer.pendingWrap, isFalse);

      t.write('\x1b[1;2H\x1b[0I'); // 0 -> 1 -> col 8
      expect(t.cursorColumn, 8);

      // CHT clears pendingWrap at last column.
      final small = createTerminal(cols: 5, rows: 2);
      small.write('abcde');
      expect(small.buffer.pendingWrap, isTrue);
      small.write('\x1b[I');
      expect(small.cursorColumn, 4);
      expect(small.buffer.pendingWrap, isFalse);
    });

    test('prefixed or intermediate CBT/CHT sequences are ignored', () {
      final t = createTerminal(cols: 40, rows: 3);
      t.write('\x1b[1;21H');
      expect(t.cursorColumn, 20);

      t.write('\x1b[?2Z\x1b[ 2Z\x1b[?2I\x1b[ 2I');
      expect(t.cursorColumn, 20);
    });
  });

  group('standard CSI cursor aliases, SCOSC/SCORC, and modifier hygiene', () {
    test('HPR (a), VPR (e), and HPA (`) move cursor with 0/default -> 1', () {
      final t = createTerminal(cols: 30, rows: 10);

      t.write('\x1b[5a'); // col 0 -> 5
      expect(t.cursorColumn, 5);
      t.write('\x1b[0a'); // -> 6
      expect(t.cursorColumn, 6);
      t.write('\x1b[a'); // -> 7
      expect(t.cursorColumn, 7);

      t.write('\x1b[3e'); // row 0 -> 3
      expect(t.cursorRow, 3);
      t.write('\x1b[0e'); // -> 4
      expect(t.cursorRow, 4);
      t.write('\x1b[e'); // -> 5
      expect(t.cursorRow, 5);

      t.write('\x1b[12`'); // col -> 11
      expect(t.cursorColumn, 11);
      t.write('\x1b[0`'); // col -> 0
      expect(t.cursorColumn, 0);
      t.write('\x1b[`'); // col -> 0
      expect(t.cursorColumn, 0);
    });

    test('SCOSC (CSI s) and SCORC (CSI u) ignore Kitty keyboard and DECSLRM',
        () {
      final t = createTerminal(cols: 30, rows: 10);

      // Save cursor at (row 2, col 7).
      t.write('\x1b[3;8H\x1b[s');
      t.write('\x1b[6;15H');
      expect(t.cursorRow, 5);
      expect(t.cursorColumn, 14);

      // Kitty keyboard protocol sequences must NOT trigger SCORC.
      t.write('\x1b[>5u\x1b[=0;1u\x1b[?u\x1b[<u\x1b[1u');
      expect(t.cursorRow, 5);
      expect(t.cursorColumn, 14);

      // DECSLRM / XTSAVE must NOT overwrite saved cursor.
      t.write('\x1b[1;20s\x1b[?1s');

      // Plain CSI u restores to (row 2, col 7).
      t.write('\x1b[u');
      expect(t.cursorRow, 2);
      expect(t.cursorColumn, 7);
    });

    test('CSI sequences with unexpected intermediate bytes do not misdispatch',
        () {
      final t = createTerminal(cols: 20, rows: 10);
      t.write('\x1b[5;10H');
      expect(t.cursorRow, 4);
      expect(t.cursorColumn, 9);

      // CSI Ps SP A (SR) and similar intermediate sequences must not move cursor.
      t.write('\x1b[2 A\x1b[2 B\x1b[2 C\x1b[2 D\x1b[1 G\x1b[1;1 H');
      expect(t.cursorRow, 4);
      expect(t.cursorColumn, 9);
    });

    test('malformed CSI sequences are safely ignored', () {
      final t = createTerminal(cols: 20, rows: 10);
      t.write('\x1b[5;10H\x1b[?7l');
      expect(t.cursorRow, 4);
      expect(t.cursorColumn, 9);
      expect(t.autoWrapMode, isFalse);
      expect(t.cursorVisibleMode, isTrue);

      // Params after intermediate, prefix after params, and duplicate prefix.
      t.write('\x1b[!1p\x1b[ 1A\x1b[1?H\x1b[??25l');
      expect(t.cursorRow, 4);
      expect(t.cursorColumn, 9);
      expect(t.autoWrapMode, isFalse);
      expect(t.cursorVisibleMode, isTrue);
    });

    test('multi-param SD (CSI Ps ; Ps T) is ignored without scrolling', () {
      final t = createTerminal(cols: 10, rows: 3);
      t.write('r0\r\nr1\r\nr2');
      t.write('\x1b[1;2T');
      expect(lineText(t, 0), 'r0');
      expect(lineText(t, 1), 'r1');
      expect(lineText(t, 2), 'r2');
    });
  });

  group('DECSTR (CSI ! p) and RIS (ESC c)', () {
    test('DECSTR resets modes, style, hyperlink, margins, charset, saved cursor'
        ' without clearing screen, moving cursor, or clearing tab stops', () {
      final t = createTerminal(cols: 30, rows: 10);

      // Put content on screen, set custom tab stop at col 5, move cursor to (3, 12).
      t.write('keep this text');
      t.write('\x1b[3g\x1b[6G\x1bH');
      t.write('\x1b[4;13H');
      // Save cursor at (3, 12), enable bold + OSC 8 link, flip modes, set margins & charset.
      t.write('\x1b[1;31m');
      t.write('\x1b]8;;https://example.com\x07');
      t.write('\x1b7');
      t.write('\x1b[?7l\x1b[?6h\x1b[4h\x1b[?1h\x1b=\x1b[?25l\x1b[?5h');
      t.write('\x1b[2;6r');
      t.write('\x1b(0');

      // DECRQM and malformed !p variants must NOT trigger DECSTR.
      t.write('\x1b[?2026\$p\x1b[20\$p\x1b[1!p\x1b[!!p');
      expect(t.autoWrapMode, isFalse);
      expect(t.originMode, isTrue);
      expect(t.insertMode, isTrue);
      expect(t.cursorKeysMode, isTrue);
      expect(t.appKeypadMode, isTrue);
      expect(t.cursorVisibleMode, isFalse);
      expect(t.reverseDisplayMode, isTrue);
      expect(t.cursor.isBold, isTrue);
      expect(t.cursor.link, isNonZero);

      // Trigger DECSTR.
      t.write('\x1b[!p');

      // Modes, style, hyperlink, margins reset.
      expect(t.autoWrapMode, isTrue);
      expect(t.originMode, isFalse);
      expect(t.insertMode, isFalse);
      expect(t.cursorKeysMode, isFalse);
      expect(t.appKeypadMode, isFalse);
      expect(t.cursorVisibleMode, isTrue);
      expect(t.reverseDisplayMode, isFalse);
      expect(t.cursor.isBold, isFalse);
      expect(t.cursor.foreground, 0);
      expect(t.cursor.link, 0);
      expect(t.buffer.marginTop, 0);
      expect(t.buffer.marginBottom, 9);

      // Screen, cursor position, and custom tab stop preserved.
      expect(lineText(t, 0), 'keep this text');
      expect(t.cursorRow, 3);
      expect(t.cursorColumn, 12);

      // Active charset reset back to ASCII ('q' renders as 'q', not box line).
      t.write('q');
      expect(lineText(t, 3), '            q');

      // Custom tab stop at col 5 still active.
      t.write('\x1b[5;1H\t');
      expect(t.cursorColumn, 5);

      // Saved cursor was reset to (0, 0) with default style/charset.
      t.write('\x1b8');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 0);
      expect(t.buffer.pendingWrap, isFalse);
      expect(t.cursor.isBold, isFalse);
      expect(t.cursor.link, 0);
    });

    test('RIS (ESC c) performs full terminal reset', () {
      final t = createTerminal(cols: 30, rows: 10);

      // Populate main buffer, set modes, hyperlinks, custom tab stops, margins.
      t.write('main line\r\nsecond line');
      t.write('\x1b]8;;https://example.com\x07link\x1b]8;;\x07');
      t.write('\x1b[3g\x1b[4G\x1bH');
      t.write('\x1b[2;5r');
      t.write('\x1b[?1049h');
      t.write('alt buffer text');
      t.write('\x1b[3;8r');
      t.write('\x1b[?1000h\x1b[?1006h\x1b[?1004h\x1b[?2004h\x1b[?2026h');
      t.write('\x1b[?7l\x1b[?25l\x1b[20h');
      expect(t.isUsingAltBuffer, isTrue);
      expect(t.hyperlinks.count, 1);

      var notifications = 0;
      t.addListener(() => notifications++);

      // Full reset.
      t.write('\x1bc');

      expect(t.isUsingAltBuffer, isFalse);
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 0);
      expect(t.buffer.pendingWrap, isFalse);
      expect(lineText(t, 0), '');
      expect(t.altBuffer.lines[0].getText(), '');
      expect(t.mainBuffer.marginTop, 0);
      expect(t.mainBuffer.marginBottom, 9);
      expect(t.altBuffer.marginTop, 0);
      expect(t.altBuffer.marginBottom, 9);
      expect(t.hyperlinks.count, 0);
      expect(t.autoWrapMode, isTrue);
      expect(t.cursorVisibleMode, isTrue);
      expect(t.lineFeedMode, isFalse);
      expect(t.mouseMode, MouseMode.none);
      expect(t.mouseReportMode, MouseReportMode.normal);
      expect(t.reportFocusMode, isFalse);
      expect(t.bracketedPasteMode, isFalse);
      expect(t.synchronizedOutputMode, isFalse);
      expect(notifications, 1);

      // Tab stops reset to default 8-column intervals.
      t.write('\t');
      expect(t.cursorColumn, 8);
    });
  });

  group('CAN (0x18) and SUB (0x1A) sequence cancellation', () {
    test('CAN/SUB aborts incomplete CSI and OSC without corrupting next tokens',
        () {
      final t = createTerminal(cols: 30, rows: 5);
      String? lastTitle;
      t.onTitleChange = (title) => lastTitle = title;

      // Ground-state CAN/SUB before DECSTR (as emitted by multiplexers on attach).
      t.write('\x1b[?7l');
      t.write('\x18\x1b[!pOK');
      expect(t.autoWrapMode, isTrue);
      expect(lineText(t, 0), 'OK');

      // Incomplete CSI cancelled by CAN across chunk boundary.
      t.write('\x1b[99');
      t.write('\x18\x1b[2;1Hafter-can');
      expect(t.cursorRow, 1);
      expect(lineText(t, 1), 'after-can');

      // Incomplete CSI cancelled by SUB.
      t.write('\x1b[12;\x1a!');
      expect(lineText(t, 1), 'after-can!');

      // Incomplete OSC cancelled by CAN does not fire title callback.
      t.write('\x1b]2;aborted-title\x18\x1b[3;1Hclean');
      expect(lastTitle, isNull);
      expect(lineText(t, 2), 'clean');

      // Incomplete ESC / ESC ( cancelled by CAN/SUB.
      t.write('\x1b\x18\x1b(\x1aZ');
      expect(lineText(t, 2), 'cleanZ');

      // Ground-state CAN/SUB does not clobber preceding codepoint for REP.
      t.write('\x1b[4;1HA\x18\x1a\x1b[2b');
      expect(lineText(t, 3), 'AAA');
    });

    test('ESC interruption and multi-chunk rollback in CSI, OSC, and ESC', () {
      final t = createTerminal(cols: 20, rows: 6);
      String? lastTitle;
      t.onTitleChange = (title) => lastTitle = title;

      // Move away from home first.
      t.write('\x1b[4;10H');
      expect(t.cursorRow, 3);
      expect(t.cursorColumn, 9);

      // OSC interrupted by ESC [ H split right after ESC across chunks.
      t.write('\x1b]0;interrupted-title\x1b');
      t.write('[H');
      expect(lastTitle, isNull);
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 0);

      // CSI interrupted by a new ESC [ 3 ; 5 H sequence across chunks.
      t.write('\x1b[99');
      t.write('\x1b[3;5H');
      expect(t.cursorRow, 2);
      expect(t.cursorColumn, 4);

      // Double ESC followed by [H returns to (0, 0).
      t.write('\x1b\x1b[H');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 0);
    });
  });

  group('DECSET/DECRST 1049, charset restore, and CSI 0 parameter defaults', () {
    test('CSI ? 1049 h/l saves and restores cursor across alt buffer switch',
        () {
      final t = createTerminal(cols: 20, rows: 6);
      t.write('\x1b[3;6H\x1b[1mmain');
      expect(t.cursorRow, 2);
      expect(t.cursorColumn, 9);
      expect(t.cursor.isBold, isTrue);

      t.write('\x1b[?1049h\x1b[0m\x1b[1;1Halt');
      expect(t.isUsingAltBuffer, isTrue);
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 3);
      expect(t.cursor.isBold, isFalse);

      t.write('\x1b[?1049l');
      expect(t.isUsingAltBuffer, isFalse);
      expect(t.cursorRow, 2);
      expect(t.cursorColumn, 9);
      expect(t.cursor.isBold, isTrue);
      expect(lineText(t, 2), '     main');
    });

    test('CSI ? 1049 l on main buffer is a no-op (fresh and after save/cycle)',
        () {
      // Fresh terminal with no prior cursor save: defensive ?1049l must not
      // teleport cursor or clobber SGR, hyperlink, or active charset.
      final fresh = createTerminal(cols: 20, rows: 6);
      fresh.write('\x1b[4;7H\x1b[1;31m\x1b]8;;https://example.com\x07\x1b(0');
      final linkBefore = fresh.cursor.link;
      expect(linkBefore, isNonZero);

      fresh.write('\x1b[?1049l');
      expect(fresh.isUsingAltBuffer, isFalse);
      expect(fresh.cursorRow, 3);
      expect(fresh.cursorColumn, 6);
      expect(fresh.cursor.isBold, isTrue);
      expect(fresh.cursor.foreground, isNonZero);
      expect(fresh.cursor.link, linkBefore);
      // DEC Special Graphics charset still active ('q' -> '─').
      fresh.write('q');
      expect(lineText(fresh, 3), '      \u2500');

      // After an earlier ESC 7 and a completed 1049 h/l cycle, moving cursor
      // and sending another defensive ?1049l must still be a no-op.
      final cycled = createTerminal(cols: 20, rows: 6);
      cycled.write('\x1b[2;3H\x1b7');
      cycled.write('\x1b[?1049h\x1b[1;1Halt\x1b[?1049l');
      cycled.write('\x1b[5;11H\x1b[1m\x1b]8;;https://example.com\x07\x1b(0');
      final cycledLink = cycled.cursor.link;

      cycled.write('\x1b[?1049l');
      expect(cycled.isUsingAltBuffer, isFalse);
      expect(cycled.cursorRow, 4);
      expect(cycled.cursorColumn, 10);
      expect(cycled.cursor.isBold, isTrue);
      expect(cycled.cursor.link, cycledLink);
      cycled.write('q');
      expect(lineText(cycled, 4), '          \u2500');
    });

    test('duplicate CSI ? 1049 h on alt buffer preserves alt content and save',
        () {
      final t = createTerminal(cols: 20, rows: 6);
      t.write('\x1b[4;8H\x1b[1m');
      t.write('\x1b[?1049h\x1b[0m\x1b[2;3Halt-content');
      expect(t.isUsingAltBuffer, isTrue);
      expect(lineText(t, 1), '  alt-content');

      // Second ?1049h while already on alt buffer must be a no-op.
      t.write('\x1b[?1049h');
      expect(t.isUsingAltBuffer, isTrue);
      expect(lineText(t, 1), '  alt-content');
      expect(t.cursorRow, 1);
      expect(t.cursorColumn, 13);

      // Leaving alt buffer still restores the original main-buffer cursor/style.
      t.write('\x1b[?1049l');
      expect(t.isUsingAltBuffer, isFalse);
      expect(t.cursorRow, 3);
      expect(t.cursorColumn, 7);
      expect(t.cursor.isBold, isTrue);
    });

    test('Charset.restore does not alias saved charset map across restores',
        () {
      final t = createTerminal(cols: 20, rows: 4);
      // Save cursor with G0 = ASCII (default).
      t.write('\x1b[1;1H\x1b7');
      // Switch G0 to DEC Special Graphics, then restore.
      t.write('\x1b(0q');
      expect(lineText(t, 0), '\u2500');

      t.write('\x1b8\x1b[2;1H');
      // Now mutate G0 to DEC Special Graphics after restore.
      t.write('\x1b(0q');
      expect(lineText(t, 1), '\u2500');

      // A second restore must still restore ASCII (saved map was not mutated).
      t.write('\x1b8\x1b[3;1Hq');
      expect(lineText(t, 2), 'q');
    });

    test('CSI 0 L/M/P/S/T/X/@ each default 0 to 1', () {
      // IL (CSI 0 L)
      final tL = createTerminal(cols: 10, rows: 4);
      tL.write('row0\r\nrow1\r\nrow2\x1b[2;1H\x1b[0L');
      expect(lineText(tL, 0), 'row0');
      expect(lineText(tL, 1), '');
      expect(lineText(tL, 2), 'row1');
      expect(lineText(tL, 3), 'row2');

      // DL (CSI 0 M)
      final tM = createTerminal(cols: 10, rows: 4);
      tM.write('row0\r\nrow1\r\nrow2\x1b[2;1H\x1b[0M');
      expect(lineText(tM, 0), 'row0');
      expect(lineText(tM, 1), 'row2');
      expect(lineText(tM, 2), '');

      // DCH (CSI 0 P)
      final tP = createTerminal(cols: 10, rows: 2);
      tP.write('abcdef\x1b[1;2H\x1b[0P');
      expect(lineText(tP, 0), 'acdef');

      // SU (CSI 0 S)
      final tS = createTerminal(cols: 10, rows: 3);
      tS.write('r0\r\nr1\r\nr2\x1b[0S');
      expect(lineText(tS, 0), 'r1');
      expect(lineText(tS, 1), 'r2');
      expect(lineText(tS, 2), '');

      // SD (CSI 0 T)
      final tT = createTerminal(cols: 10, rows: 3);
      tT.write('r0\r\nr1\r\nr2\x1b[0T');
      expect(lineText(tT, 0), '');
      expect(lineText(tT, 1), 'r0');
      expect(lineText(tT, 2), 'r1');

      // ECH (CSI 0 X)
      final tX = createTerminal(cols: 10, rows: 2);
      tX.write('abcdef\x1b[1;3H\x1b[0X');
      expect(lineText(tX, 0), 'ab def');

      // ICH (CSI 0 @)
      final tAt = createTerminal(cols: 10, rows: 2);
      tAt.write('abcdef\x1b[1;3H\x1b[0@');
      expect(lineText(tAt, 0), 'ab cdef');
    });
  });

  group('TerminalDebugger support for new commands', () {
    test('records HTS, DECST8C, CHT, CBT, DECSTR, RIS, and 1049 without error',
        () {
      final debugger = TerminalDebugger();
      debugger.write('\x1bH\x1b[?5W\x1b[2I\x1b[3Z\x1b[!p\x1bc\x1b[?1049h\x1b[?1049l');

      expect(
        debugger.commands.map((c) => c.explanation.single).toList(),
        [
          'setTapStop',
          'resetTabStops',
          'cursorForwardTab(2)',
          'cursorBackwardTab(3)',
          'softReset',
          'fullReset',
          'enterAltBufferAndSaveCursor',
          'exitAltBufferAndRestoreCursor',
        ],
      );
      expect(debugger.commands.every((c) => !c.error), isTrue);
    });
  });

  group('synthetic streaming TUI regression (attach + CJK + HT + CBT)', () {
    test('zero ghost lines and exact cursor across attach and CBT redraws', () {
      const cols = 63;
      const rows = 24;
      final t = createTerminal(cols: cols, rows: rows);

      // 1. Multiplexer attach preamble: CAN, DECSTR, TBC 3 + HTS every 8 cols.
      final attach = StringBuffer('\x18\x1b[!p\x1b[?25l\x1b[2J\x1b[H\x1b[3g');
      for (var col = 9; col <= 57; col += 8) {
        attach.write('\x1b[${col}G\x1bH');
      }
      attach.write('\x1b[1;1H');
      t.write(attach.toString());

      // 2. Application startup resets tab stops via DECST8C and sends Kitty query.
      t.write('\x1b[?5W\x1b[>1u\x1b[?2026\$p');

      // 3. Draw a CJK paragraph + prompt + status footer using HT and CBT.
      t.write(
        '\x1b[?2026h'
        '标题：终端标签停靠与光标回退测试\r\n'
        '第一段内容包含中英文混合排版 alpha beta gamma delta epsilon。\r\n'
        '\r\n'
        '\x1b[4;1H${'-' * cols}\r\n'
        '> \r\n'
        '  mode\tstatus: ready\t\t\t\ttokens: 120\r\n'
        '\x1b[5;3H\x1b[?25h\x1b[?2026l',
      );

      expect(t.cursorRow, 4);
      expect(t.cursorColumn, 2);
      expect(lineText(t, 0), '标题：终端标签停靠与光标回退测试');
      expect(lineText(t, 3), '-' * cols);
      expect(lineText(t, 4), '> ');
      expect(
        lineText(t, 5),
        '  mode  status: ready                           tokens: 120',
      );
      expect(lineText(t, 6), '');

      // 4. Perform 8 streaming updates: update status right-side via HT and jump
      //    back 4 tab stops via CBT 4 (from col 60 to col 32) to patch counter.
      for (var step = 1; step <= 8; step++) {
        final tok = (120 + step * 15).toString().padLeft(3);
        final elapsed = '${step.toString().padLeft(2)}s';
        t.write(
          '\x1b[?2026h\x1b[?25l'
          '\x1b[6;1H  mode\tstatus: stream\t\t\t\ttokens: $tok'
          '\x1b[6;61H\x1b[4Zstep:$step ($elapsed)   '
          '\x1b[5;3H\x1b[?25h\x1b[?2026l',
        );

        expect(t.cursorRow, 4, reason: 'step $step vertical drift');
        expect(t.cursorColumn, 2, reason: 'step $step horizontal drift');
        expect(t.buffer.pendingWrap, isFalse);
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

  group('parser reset and in-stream RIS', () {
    test('in-stream RIS (ESC c) preserves trailing bytes in the same write', () {
      final t = createTerminal(cols: 20, rows: 4);
      t.write('OLD-CONTENT\r\n');

      t.write('\x1bcHello');

      expect(lineText(t, 0), 'Hello');
      expect(t.cursorRow, 0);
      expect(t.cursorColumn, 5);
    });

    test('resetParser clears incomplete OSC and CSI state', () {
      final oscTerm = createTerminal(cols: 20, rows: 4);
      oscTerm.write('before\r\n\x1b]0;partial');
      oscTerm.resetParser();
      oscTerm.write('after');
      expect(lineText(oscTerm, 0), 'before');
      expect(lineText(oscTerm, 1), 'after');

      final csiTerm = createTerminal(cols: 20, rows: 4);
      csiTerm.write('row0\r\n\x1b[1');
      csiTerm.resetParser();
      csiTerm.write('mPLAIN');
      expect(lineText(csiTerm, 0), 'row0');
      expect(lineText(csiTerm, 1), 'mPLAIN');
    });

    test('direct fullReset clears incomplete parser state outside write()', () {
      final t = createTerminal(cols: 20, rows: 4);
      t.write('old\r\n\x1b]0;unterminated');

      t.fullReset();
      t.write('FRESH');

      expect(lineText(t, 0), 'FRESH');
    });
  });
}
