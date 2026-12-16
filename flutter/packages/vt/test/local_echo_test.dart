import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

LocalEchoTerminalState _state({
  int cursorX = 0,
  int cursorY = 0,
  int cols = 80,
  int rows = 24,
  bool isAltScreen = false,
  bool isCursorVisible = true,
  bool isVtGround = true,
}) {
  return LocalEchoTerminalState(
    cursorX: cursorX,
    cursorY: cursorY,
    cols: cols,
    rows: rows,
    isAltScreen: isAltScreen,
    isCursorVisible: isCursorVisible,
    isVtGround: isVtGround,
  );
}

void main() {
  group('LocalEchoOverlay value semantics', () {
    test('LocalEchoCell and LocalEchoOverlay support value equality', () {
      final a = LocalEchoOverlay(
        row: 2,
        cells: const [
          LocalEchoCell(col: 5, text: 'a'),
          LocalEchoCell(col: 6, text: ' ', isErase: true),
        ],
        cursorCol: 6,
        cursorRow: 2,
      );
      final b = LocalEchoOverlay(
        row: 2,
        cells: const [
          LocalEchoCell(col: 5, text: 'a'),
          LocalEchoCell(col: 6, text: ' ', isErase: true),
        ],
        cursorCol: 6,
        cursorRow: 2,
      );
      final c = LocalEchoOverlay(
        row: 2,
        cells: const [LocalEchoCell(col: 5, text: 'b')],
        cursorCol: 6,
        cursorRow: 2,
      );

      expect(a, equals(b));
      expect(a.hashCode, equals(b.hashCode));
      expect(a, isNot(equals(c)));
      expect(a.isNotEmpty, isTrue);
      expect(a.isEmpty, isFalse);
    });
  });

  group('LocalEchoEngine printable echo reconciliation', () {
    test('predicts and confirms single and multi-char printable input', () {
      fakeAsync((async) {
        var now = DateTime(2026, 12, 12, 10, 0, 0);
        var changes = 0;
        final engine = LocalEchoEngine(
          clock: () => now,
          onChanged: () => changes++,
        );
        addTearDown(engine.dispose);

        // High route RTT activates immediately from first keystroke.
        engine.updateRouteRtt(const Duration(milliseconds: 200));
        expect(engine.isActive, isTrue);

        engine.recordPrintable('l', _state(cursorX: 2, cursorY: 3));
        engine.recordPrintable('s', _state(cursorX: 2, cursorY: 3));

        expect(engine.pendingCount, 2);
        expect(
          engine.overlay,
          LocalEchoOverlay(
            row: 3,
            cells: const [
              LocalEchoCell(col: 2, text: 'l'),
              LocalEchoCell(col: 3, text: 's'),
            ],
            cursorCol: 4,
            cursorRow: 3,
          ),
        );
        expect(changes, 2);

        // Server echoes coalesced 'ls' after 180 ms.
        now = now.add(const Duration(milliseconds: 180));
        final rowCells = <int, String>{2: 'l', 3: 's'};
        engine.onServerOutput(
          before: _state(cursorX: 2, cursorY: 3),
          after: _state(cursorX: 4, cursorY: 3),
          filteredOutput: 'ls',
          readCellText: (col, row) => row == 3 ? rowCells[col] : null,
        );

        expect(engine.pendingCount, 0);
        expect(engine.overlay, isNull);
        expect(engine.srtt, const Duration(milliseconds: 180));
        expect(changes, 3);
      });
    });

    test('handles split-packet echo and SGR-styled echo cleanly', () {
      fakeAsync((async) {
        var now = DateTime(2026, 12, 12, 10, 0, 0);
        final engine = LocalEchoEngine(clock: () => now);
        addTearDown(engine.dispose);
        engine.updateRouteRtt(const Duration(milliseconds: 150));

        engine.recordPrintable('abc', _state(cursorX: 5, cursorY: 1));
        expect(engine.pendingCount, 3);

        // Chunk 1: SGR color prefix only (split packet before char).
        now = now.add(const Duration(milliseconds: 120));
        engine.onServerOutput(
          before: _state(cursorX: 5, cursorY: 1),
          after: _state(cursorX: 5, cursorY: 1),
          filteredOutput: '\x1b[32m',
        );
        expect(engine.pendingCount, 3);
        expect(engine.isMuted, isFalse);

        // Chunk 2: 'a' with SGR reset.
        now = now.add(const Duration(milliseconds: 20));
        engine.onServerOutput(
          before: _state(cursorX: 5, cursorY: 1),
          after: _state(cursorX: 6, cursorY: 1),
          filteredOutput: 'a\x1b[0m',
          readCellText: (col, row) => col == 5 ? 'a' : '',
        );
        expect(engine.pendingCount, 2);
        expect(
          engine.overlay,
          LocalEchoOverlay(
            row: 1,
            cells: const [
              LocalEchoCell(col: 6, text: 'b'),
              LocalEchoCell(col: 7, text: 'c'),
            ],
            cursorCol: 8,
            cursorRow: 1,
          ),
        );

        // Chunk 3: SGR-wrapped 'bc'.
        now = now.add(const Duration(milliseconds: 20));
        engine.onServerOutput(
          before: _state(cursorX: 6, cursorY: 1),
          after: _state(cursorX: 8, cursorY: 1),
          filteredOutput: '\x1b[1;34mbc\x1b[0m',
          readCellText: (col, row) => switch (col) {
            6 => 'b',
            7 => 'c',
            _ => '',
          },
        );
        expect(engine.pendingCount, 0);
        expect(engine.overlay, isNull);
        expect(engine.isMuted, isFalse);
      });
    });
  });

  group('LocalEchoEngine backspace handling', () {
    test(
      'backspace over pending predicted char produces zero flicker and reconciles cleanly',
      () {
        fakeAsync((async) {
          var now = DateTime(2026, 12, 12, 10, 0, 0);
          final engine = LocalEchoEngine(clock: () => now);
          addTearDown(engine.dispose);
          engine.updateRouteRtt(const Duration(milliseconds: 200));

          engine.recordPrintable('a', _state(cursorX: 4, cursorY: 0));
          expect(engine.overlay?.cells, const [LocalEchoCell(col: 4, text: 'a')]);

          engine.recordBackspace(_state(cursorX: 4, cursorY: 0));
          expect(engine.pendingCount, 2);
          // Net visual effect is empty -> overlay is null.
          expect(engine.overlay, isNull);

          // Server echoes 'a', then '\b \b'.
          now = now.add(const Duration(milliseconds: 150));
          engine.onServerOutput(
            before: _state(cursorX: 4, cursorY: 0),
            after: _state(cursorX: 5, cursorY: 0),
            filteredOutput: 'a',
            readCellText: (col, row) => col == 4 ? 'a' : '',
          );
          expect(engine.pendingCount, 1);
          // Now pending queue has only [backspace] anchored at col 5 -> erases col 4.
          expect(
            engine.overlay,
            LocalEchoOverlay(
              row: 0,
              cells: const [LocalEchoCell(col: 4, text: ' ', isErase: true)],
              cursorCol: 4,
              cursorRow: 0,
            ),
          );

          now = now.add(const Duration(milliseconds: 20));
          engine.onServerOutput(
            before: _state(cursorX: 5, cursorY: 0),
            after: _state(cursorX: 4, cursorY: 0),
            filteredOutput: '\b \b',
          );
          expect(engine.pendingCount, 0);
          expect(engine.overlay, isNull);
          expect(engine.isMuted, isFalse);
        });
      },
    );

    test(
      'backspace over confirmed char emits erase cell, clamps at col 0, and handles EL/DCH/split BS',
      () {
        fakeAsync((async) {
          var now = DateTime(2026, 12, 12, 10, 0, 0);
          final engine = LocalEchoEngine(clock: () => now);
          addTearDown(engine.dispose);
          engine.updateRouteRtt(const Duration(milliseconds: 200));

          // Clamped at col 0: does nothing.
          engine.recordBackspace(_state(cursorX: 0, cursorY: 0));
          expect(engine.pendingCount, 0);
          expect(engine.overlay, isNull);

          // Backspace at col 3 -> erases col 2 and shifts cursor to 2.
          engine.recordBackspace(_state(cursorX: 3, cursorY: 0));
          expect(
            engine.overlay,
            LocalEchoOverlay(
              row: 0,
              cells: const [LocalEchoCell(col: 2, text: ' ', isErase: true)],
              cursorCol: 2,
              cursorRow: 0,
            ),
          );

          // Reconcile with zsh-style '\b\x1b[K'.
          now = now.add(const Duration(milliseconds: 160));
          engine.onServerOutput(
            before: _state(cursorX: 3, cursorY: 0),
            after: _state(cursorX: 2, cursorY: 0),
            filteredOutput: '\b\x1b[K',
          );
          expect(engine.pendingCount, 0);
          expect(engine.overlay, isNull);

          // Backspace then retype 'x' -> replaces col 1 with 'x', cursor at 2.
          engine.recordBackspace(_state(cursorX: 2, cursorY: 0));
          engine.recordPrintable('x', _state(cursorX: 2, cursorY: 0));
          expect(
            engine.overlay,
            LocalEchoOverlay(
              row: 0,
              cells: const [LocalEchoCell(col: 1, text: 'x')],
              cursorCol: 2,
              cursorRow: 0,
            ),
          );

          // Split backspace echo: '\b' first, then ' \bx' in next chunk.
          now = now.add(const Duration(milliseconds: 160));
          engine.onServerOutput(
            before: _state(cursorX: 2, cursorY: 0),
            after: _state(cursorX: 1, cursorY: 0),
            filteredOutput: '\b',
          );
          expect(engine.pendingCount, 1);

          now = now.add(const Duration(milliseconds: 10));
          engine.onServerOutput(
            before: _state(cursorX: 1, cursorY: 0),
            after: _state(cursorX: 2, cursorY: 0),
            filteredOutput: ' \bx',
            readCellText: (col, row) => col == 1 ? 'x' : '',
          );
          expect(engine.pendingCount, 0);
          expect(engine.overlay, isNull);
          expect(engine.isMuted, isFalse);
        });
      },
    );
  });

  group('LocalEchoEngine RTT gating, hysteresis, and reveal timer', () {
    test(
      'suppresses immediate echo on low-RTT LAN, reveals after delay, and deactivates with hysteresis',
      () {
        fakeAsync((async) {
          var now = DateTime(2026, 12, 12, 10, 0, 0);
          final engine = LocalEchoEngine(
            activationRttThreshold: const Duration(milliseconds: 80),
            deactivationRttThreshold: const Duration(milliseconds: 50),
            pendingRevealDelay: const Duration(milliseconds: 100),
            clock: () => now,
          );
          addTearDown(engine.dispose);

          // Low LAN route RTT: inactive.
          engine.updateRouteRtt(const Duration(milliseconds: 15));
          expect(engine.isActive, isFalse);

          // Fast keystroke confirmed in 20 ms -> overlay never flickers on!
          engine.recordPrintable('a', _state(cursorX: 0));
          expect(engine.overlay, isNull);

          async.elapse(const Duration(milliseconds: 20));
          now = now.add(const Duration(milliseconds: 20));
          engine.onServerOutput(
            before: _state(cursorX: 0),
            after: _state(cursorX: 1),
            filteredOutput: 'a',
          );
          expect(engine.overlay, isNull);
          expect(engine.isActive, isFalse);

          // Suddenly network stalls: keystroke unconfirmed past pendingRevealDelay (100 ms).
          engine.recordPrintable('b', _state(cursorX: 1));
          expect(engine.overlay, isNull);

          async.elapse(const Duration(milliseconds: 100));
          now = now.add(const Duration(milliseconds: 100));
          expect(engine.overlay?.cells, const [LocalEchoCell(col: 1, text: 'b')]);

          // Confirm after 200 ms -> EWMA srtt rises above 80 ms after enough high samples.
          async.elapse(const Duration(milliseconds: 100));
          now = now.add(const Duration(milliseconds: 100));
          engine.onServerOutput(
            before: _state(cursorX: 1),
            after: _state(cursorX: 2),
            filteredOutput: 'b',
          );
          // srtt = (20 * 3 + 200) / 4 = 65 ms (still below 80 ms).
          expect(engine.isActive, isFalse);

          // Another 200 ms sample pushes srtt to (65 * 3 + 200) / 4 = 98.75 ms >= 80 ms.
          engine.recordPrintable('c', _state(cursorX: 2));
          async.elapse(const Duration(milliseconds: 200));
          now = now.add(const Duration(milliseconds: 200));
          engine.onServerOutput(
            before: _state(cursorX: 2),
            after: _state(cursorX: 3),
            filteredOutput: 'c',
          );
          expect(engine.isActive, isTrue);

          // Hysteresis: a 60 ms sample keeps srtt between 50..80 ms -> stays active!
          engine.recordPrintable('d', _state(cursorX: 3));
          expect(engine.overlay?.cells, const [LocalEchoCell(col: 3, text: 'd')]);
          async.elapse(const Duration(milliseconds: 10));
          now = now.add(const Duration(milliseconds: 10));
          engine.onServerOutput(
            before: _state(cursorX: 3),
            after: _state(cursorX: 4),
            filteredOutput: 'd',
          );
          // srtt ~ 76.5 ms -> still active.
          expect(engine.isActive, isTrue);

          // Several fast 10 ms samples drop srtt <= 50 ms -> deactivates.
          for (var i = 0; i < 4; i++) {
            engine.recordPrintable('e', _state(cursorX: 4 + i));
            async.elapse(const Duration(milliseconds: 10));
            now = now.add(const Duration(milliseconds: 10));
            engine.onServerOutput(
              before: _state(cursorX: 4 + i),
              after: _state(cursorX: 5 + i),
              filteredOutput: 'e',
            );
          }
          expect(engine.srtt!.inMilliseconds, lessThanOrEqualTo(50));
          expect(engine.isActive, isFalse);
        });
      },
    );
  });

  group('LocalEchoEngine safety fallbacks', () {
    test('no-echo timeout clears predictions, mutes, and Enter unmutes cleanly', () {
      fakeAsync((async) {
        var now = DateTime(2026, 12, 12, 10, 0, 0);
        final engine = LocalEchoEngine(
          noEchoTimeout: const Duration(milliseconds: 1000),
          clock: () => now,
        );
        addTearDown(engine.dispose);
        engine.updateRouteRtt(const Duration(milliseconds: 200));

        // User types password at no-echo prompt.
        engine.recordPrintable('s', _state(cursorX: 10));
        expect(engine.overlay, isNotNull);

        // No echo arrives past timeout (max(1000, 3*200) = 1000 ms).
        async.elapse(const Duration(milliseconds: 1000));
        now = now.add(const Duration(milliseconds: 1000));
        expect(engine.overlay, isNull);
        expect(engine.pendingCount, 0);
        expect(engine.isMuted, isTrue);

        // Subsequent password chars are silently suppressed while muted.
        engine.recordPrintable('ecret', _state(cursorX: 10));
        expect(engine.overlay, isNull);
        expect(engine.pendingCount, 0);

        // Pressing Enter unmutes for the next normal prompt.
        engine.recordNonEchoInput(isEnter: true);
        expect(engine.isMuted, isFalse);

        engine.recordPrintable('l', _state(cursorX: 2, cursorY: 1));
        expect(engine.overlay?.cells, const [LocalEchoCell(col: 2, text: 'l')]);
      });
    });

    test('alt-screen and hidden cursor immediately clear and disable predictions', () {
      fakeAsync((async) {
        final engine = LocalEchoEngine();
        addTearDown(engine.dispose);
        engine.updateRouteRtt(const Duration(milliseconds: 200));

        engine.recordPrintable('a', _state(cursorX: 0));
        expect(engine.overlay, isNotNull);

        // Server enters alt-screen -> immediate clear.
        engine.onServerOutput(
          before: _state(cursorX: 0),
          after: _state(cursorX: 0, isAltScreen: true),
          filteredOutput: '\x1b[?1049h',
        );
        expect(engine.overlay, isNull);
        expect(engine.pendingCount, 0);

        // Typing in alt-screen is ignored.
        engine.recordPrintable('j', _state(cursorX: 0, isAltScreen: true));
        expect(engine.overlay, isNull);
        expect(engine.pendingCount, 0);

        // Typing with hidden cursor is ignored.
        engine.recordPrintable('k', _state(cursorX: 0, isCursorVisible: false));
        expect(engine.overlay, isNull);
        expect(engine.pendingCount, 0);

        // Returning to primary screen with visible cursor allows prediction again.
        engine.recordPrintable('l', _state(cursorX: 0));
        expect(engine.overlay?.cells, const [LocalEchoCell(col: 0, text: 'l')]);
      });
    });

    test('mismatched echo, cell mismatch, and cursor jump roll back and mute', () {
      fakeAsync((async) {
        final engine = LocalEchoEngine();
        addTearDown(engine.dispose);
        engine.updateRouteRtt(const Duration(milliseconds: 200));

        // Password prompt echoing '*'.
        engine.recordPrintable('p', _state(cursorX: 10));
        engine.onServerOutput(
          before: _state(cursorX: 10),
          after: _state(cursorX: 11),
          filteredOutput: '*',
        );
        expect(engine.overlay, isNull);
        expect(engine.isMuted, isTrue);

        // Unmute via Enter.
        engine.recordNonEchoInput(isEnter: true);

        // Row jump -> rollback & mute.
        engine.recordPrintable('a', _state(cursorX: 2, cursorY: 1));
        engine.onServerOutput(
          before: _state(cursorX: 2, cursorY: 1),
          after: _state(cursorX: 0, cursorY: 2),
          filteredOutput: 'a',
        );
        expect(engine.overlay, isNull);
        expect(engine.isMuted, isTrue);

        // Unmute via Enter.
        engine.recordNonEchoInput(isEnter: true);

        // Unexpected CSI cursor move -> rollback & mute.
        engine.recordPrintable('a', _state(cursorX: 2, cursorY: 2));
        engine.onServerOutput(
          before: _state(cursorX: 2, cursorY: 2),
          after: _state(cursorX: 0, cursorY: 2),
          filteredOutput: '\x1b[H',
        );
        expect(engine.overlay, isNull);
        expect(engine.isMuted, isTrue);

        // Unmute via Enter.
        engine.recordNonEchoInput(isEnter: true);

        // Cell text verification mismatch -> rollback & mute.
        engine.recordPrintable('a', _state(cursorX: 2, cursorY: 2));
        engine.onServerOutput(
          before: _state(cursorX: 2, cursorY: 2),
          after: _state(cursorX: 3, cursorY: 2),
          filteredOutput: 'a',
          readCellText: (col, row) => 'Z',
        );
        expect(engine.overlay, isNull);
        expect(engine.isMuted, isTrue);
      });
    });

    test('never wraps past cols - 1 at line end', () {
      fakeAsync((async) {
        final engine = LocalEchoEngine();
        addTearDown(engine.dispose);
        engine.updateRouteRtt(const Duration(milliseconds: 200));

        // 10-column terminal, cursor at col 8: 'a' fits at col 8 -> cursor 9;
        // 'b' would overflow col 9 (cols - 1) and must not be predicted.
        engine.recordPrintable('ab', _state(cursorX: 8, cols: 10));
        expect(engine.pendingCount, 1);
        expect(
          engine.overlay,
          LocalEchoOverlay(
            row: 0,
            cells: const [LocalEchoCell(col: 8, text: 'a')],
            cursorCol: 9,
            cursorRow: 0,
          ),
        );

        // Further input while overflowed is not predicted.
        engine.recordPrintable('c', _state(cursorX: 8, cols: 10));
        expect(engine.pendingCount, 1);
      });
    });

    test('rolls back cleanly on BEL after speculative backspace at prompt', () {
      fakeAsync((async) {
        final engine = LocalEchoEngine();
        addTearDown(engine.dispose);
        engine.updateRouteRtt(const Duration(milliseconds: 200));

        // User presses backspace on a prompt at col 4; shell rejects with BEL
        // and leaves cursor unmoved at col 4.
        engine.recordBackspace(_state(cursorX: 4, cursorY: 1));
        expect(engine.overlay?.cells, const [
          LocalEchoCell(col: 3, text: ' ', isErase: true),
        ]);

        engine.onServerOutput(
          before: _state(cursorX: 4, cursorY: 1),
          after: _state(cursorX: 4, cursorY: 1),
          filteredOutput: '\x07',
        );
        expect(engine.overlay, isNull);
        expect(engine.pendingCount, 0);
        expect(engine.isMuted, isTrue);
      });
    });

    test('confirms batched multi-backspace sequence cleanly', () {
      fakeAsync((async) {
        final engine = LocalEchoEngine();
        addTearDown(engine.dispose);
        engine.updateRouteRtt(const Duration(milliseconds: 200));

        engine.recordBackspace(_state(cursorX: 8, cursorY: 0));
        engine.recordBackspace(_state(cursorX: 8, cursorY: 0));
        expect(engine.pendingCount, 2);
        expect(engine.overlay?.cursorCol, 6);

        // Server echoes two backspaces in one batch: BS BS SP SP BS BS.
        engine.onServerOutput(
          before: _state(cursorX: 8, cursorY: 0),
          after: _state(cursorX: 6, cursorY: 0),
          filteredOutput: '\b\b  \b\b',
        );
        expect(engine.pendingCount, 0);
        expect(engine.overlay, isNull);
        expect(engine.isMuted, isFalse);
      });
    });

    test(
      'updateRouteRtt dropping from high RTT to low RTT while pending arms reveal timer',
      () {
        fakeAsync((async) {
          var now = DateTime(2026, 12, 12, 10);
          final engine = LocalEchoEngine(clock: () => now);
          addTearDown(engine.dispose);

          // High relay RTT activates immediately.
          engine.updateRouteRtt(const Duration(milliseconds: 200));
          expect(engine.isActive, isTrue);

          engine.recordPrintable('a', _state(cursorX: 2));
          expect(engine.overlay?.cells, const [LocalEchoCell(col: 2, text: 'a')]);

          // Route upgrades to low-RTT direct before srtt is measured.
          engine.updateRouteRtt(const Duration(milliseconds: 20));
          expect(engine.isActive, isFalse);
          expect(engine.overlay, isNull);
          expect(engine.pendingCount, 1);

          // Reveal timer must be armed so unconfirmed op reveals after pendingRevealDelay.
          async.elapse(const Duration(milliseconds: 100));
          now = now.add(const Duration(milliseconds: 100));
          expect(engine.overlay?.cells, const [LocalEchoCell(col: 2, text: 'a')]);
          expect(engine.isActive, isTrue);
        });
      },
    );
  });

  group('LocalEchoEngine TUI redraw reconciliation', () {
    test(
      'confirms pending inserts across TUI redraw chunks with cursor positioning and ?25l/?25h',
      () {
        fakeAsync((async) {
          var now = DateTime(2026, 12, 12, 10);
          final engine = LocalEchoEngine(clock: () => now);
          addTearDown(engine.dispose);
          engine.updateRouteRtt(const Duration(milliseconds: 200));

          engine.recordPrintable('hi', _state(cursorX: 4, cursorY: 10));
          expect(engine.pendingCount, 2);

          // Status-bar-only TUI redraw before echo arrives (deltaX == 0):
          // keeps pending predictions alive without muting.
          now = now.add(const Duration(milliseconds: 50));
          engine.onServerOutput(
            before: _state(cursorX: 4, cursorY: 10),
            after: _state(cursorX: 4, cursorY: 10),
            filteredOutput: '\x1b[?25l\x1b[1;1Hstatus: ok\x1b[11;5H\x1b[?25h',
            readCellText: (col, row) => '',
          );
          expect(engine.pendingCount, 2);
          expect(engine.isMuted, isFalse);
          expect(engine.overlay?.cells, const [
            LocalEchoCell(col: 4, text: 'h'),
            LocalEchoCell(col: 5, text: 'i'),
          ]);

          // TUI redraw echoes 'h' alongside status bar repaint and cursor positioning.
          now = now.add(const Duration(milliseconds: 100));
          engine.onServerOutput(
            before: _state(cursorX: 4, cursorY: 10),
            after: _state(cursorX: 5, cursorY: 10),
            filteredOutput:
                '\x1b[?25l\x1b[1;1Hstatus: typing\x1b[11;5Hh\x1b[?25h',
            readCellText: (col, row) =>
                (row == 10 && col == 4) ? 'h' : '',
          );
          expect(engine.pendingCount, 1);
          expect(engine.isMuted, isFalse);
          expect(
            engine.overlay,
            LocalEchoOverlay(
              row: 10,
              cells: const [LocalEchoCell(col: 5, text: 'i')],
              cursorCol: 6,
              cursorRow: 10,
            ),
          );

          // Simple ?25l/?25h wrapped echo confirms via token path even without readCellText.
          now = now.add(const Duration(milliseconds: 50));
          engine.onServerOutput(
            before: _state(cursorX: 5, cursorY: 10),
            after: _state(cursorX: 6, cursorY: 10),
            filteredOutput: '\x1b[?25li\x1b[?25h',
          );
          expect(engine.pendingCount, 0);
          expect(engine.overlay, isNull);
          expect(engine.isMuted, isFalse);

          // Subsequent typing continues predicting without being muted.
          engine.recordPrintable('!', _state(cursorX: 6, cursorY: 10));
          expect(engine.overlay?.cells, const [LocalEchoCell(col: 6, text: '!')]);
        });
      },
    );

    test(
      'confirms pending backspaces across TUI redraw chunks via grid fallback',
      () {
        fakeAsync((async) {
          var now = DateTime(2026, 12, 12, 10);
          final engine = LocalEchoEngine(clock: () => now);
          addTearDown(engine.dispose);
          engine.updateRouteRtt(const Duration(milliseconds: 200));

          engine.recordBackspace(_state(cursorX: 8, cursorY: 10));
          engine.recordBackspace(_state(cursorX: 8, cursorY: 10));
          expect(engine.pendingCount, 2);

          // TUI repaints prompt line with cursor positioning and clears cols 6..7.
          now = now.add(const Duration(milliseconds: 150));
          engine.onServerOutput(
            before: _state(cursorX: 8, cursorY: 10),
            after: _state(cursorX: 6, cursorY: 10),
            filteredOutput: '\x1b[?25l\x1b[11;7H  \x1b[11;7H\x1b[?25h',
            readCellText: (col, row) => ' ',
          );
          expect(engine.pendingCount, 0);
          expect(engine.overlay, isNull);
          expect(engine.isMuted, isFalse);
        });
      },
    );

    test(
      'TUI redraw that masks input with * or echoes wrong char still rolls back and mutes',
      () {
        fakeAsync((async) {
          final engine = LocalEchoEngine();
          addTearDown(engine.dispose);
          engine.updateRouteRtt(const Duration(milliseconds: 200));

          // TUI password field masks 's' with '*'.
          engine.recordPrintable('s', _state(cursorX: 10, cursorY: 5));
          engine.onServerOutput(
            before: _state(cursorX: 10, cursorY: 5),
            after: _state(cursorX: 11, cursorY: 5),
            filteredOutput: '\x1b[?25l\x1b[6;11H*\x1b[?25h',
            readCellText: (col, row) => (row == 5 && col == 10) ? '*' : '',
          );
          expect(engine.overlay, isNull);
          expect(engine.pendingCount, 0);
          expect(engine.isMuted, isTrue);

          // Unmute via Enter.
          engine.recordNonEchoInput(isEnter: true);

          // TUI echoes wrong character 'x' instead of 'a'.
          engine.recordPrintable('a', _state(cursorX: 10, cursorY: 5));
          engine.onServerOutput(
            before: _state(cursorX: 10, cursorY: 5),
            after: _state(cursorX: 11, cursorY: 5),
            filteredOutput: '\x1b[?25l\x1b[6;11Hx\x1b[?25h',
            readCellText: (col, row) => (row == 5 && col == 10) ? 'x' : '',
          );
          expect(engine.overlay, isNull);
          expect(engine.pendingCount, 0);
          expect(engine.isMuted, isTrue);
        });
      },
    );

    test(
      'huge CSI D (CUB) repeat count falls back to grid reconciliation without unbounded allocation',
      () {
        fakeAsync((async) {
          final engine = LocalEchoEngine();
          addTearDown(engine.dispose);
          engine.updateRouteRtt(const Duration(milliseconds: 200));

          engine.recordBackspace(_state(cursorX: 8, cursorY: 2));
          expect(engine.pendingCount, 1);

          // Malformed huge CUB repeat count must return quickly and fall back
          // to grid reconciliation (confirming the backspace when cursor moved
          // left by 1 and cell was erased).
          engine.onServerOutput(
            before: _state(cursorX: 8, cursorY: 2),
            after: _state(cursorX: 7, cursorY: 2),
            filteredOutput: '\x1b[99999999D',
            readCellText: (col, row) => ' ',
          );
          expect(engine.pendingCount, 0);
          expect(engine.overlay, isNull);
          expect(engine.isMuted, isFalse);
        });
      },
    );
  });
}
