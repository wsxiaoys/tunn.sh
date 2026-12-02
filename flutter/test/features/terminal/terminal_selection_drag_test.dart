import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

/// Pumps a scrollback-filled [TerminalView] at a compact/mobile width so the
/// selection handles can be driven with synthetic pointer gestures.
Future<({Terminal terminal, TerminalController controller})> pumpTerminal(
  WidgetTester tester, {
  int lines = 120,
}) async {
  final terminal = Terminal();
  final controller = TerminalController();
  addTearDown(controller.dispose);
  await tester.pumpWidget(
    MaterialApp(
      home: Scaffold(
        body: Center(
          child: SizedBox(
            width: 360,
            height: 480,
            child: TerminalView(terminal, controller: controller),
          ),
        ),
      ),
    ),
  );
  await tester.pump();
  for (var i = 0; i < lines; i++) {
    terminal.write('alpha bravo charlie delta echo $i\r\n');
  }
  await tester.pump();
  await tester.pump();
  return (terminal: terminal, controller: controller);
}

/// The buffer row currently at the top of the viewport.
int topVisibleRow(Terminal terminal) =>
    terminal.buffer.absoluteCursorY - (terminal.viewHeight - 1);

/// Pumps a terminal whose lines are short enough to occupy one buffer row each,
/// with a single blank row at [blankIndex].
Future<({Terminal terminal, TerminalController controller})>
    pumpTerminalWithBlankRow(
  WidgetTester tester, {
  int lines = 140,
  int blankIndex = 115,
}) async {
  final terminal = Terminal();
  final controller = TerminalController();
  addTearDown(controller.dispose);
  await tester.pumpWidget(
    MaterialApp(
      home: Scaffold(
        body: Center(
          child: SizedBox(
            width: 360,
            height: 480,
            child: TerminalView(terminal, controller: controller),
          ),
        ),
      ),
    ),
  );
  await tester.pump();
  for (var i = 0; i < lines; i++) {
    terminal.write(i == blankIndex ? '\r\n' : 'word$i\r\n');
  }
  await tester.pump();
  await tester.pump();
  return (terminal: terminal, controller: controller);
}

/// Drags from [from] to [to] in [steps] moves, then releases.
Future<void> dragHandle(
  WidgetTester tester,
  Offset from,
  Offset to, {
  int steps = 12,
}) async {
  final gesture = await tester.startGesture(from);
  await tester.pump();
  for (var i = 1; i <= steps; i++) {
    await gesture.moveTo(Offset.lerp(from, to, i / steps)!);
    await tester.pump();
  }
  await gesture.up();
  await tester.pump();
}

void main() {
  testWidgets(
    'dragging the start handle to the top edge selects the top visible cell',
    (tester) async {
      final env = await pumpTerminal(tester);
      final render =
          tester.state<TerminalViewState>(find.byType(TerminalView)).renderTerminal;
      final cell = render.cellSize;
      final topRow = topVisibleRow(env.terminal);

      render.selectWord(render.cursorOffset.translate(0.0, -cell.height * 3.0));
      await tester.pump();
      expect(env.controller.selection!.begin.y, greaterThan(topRow));

      final handle = render.selectionStartHandleOffset!;
      await dragHandle(
        tester,
        handle.translate(0.0, 11.0),
        render.localToGlobal(Offset(cell.width * 4.0, 1.0)),
      );

      expect(env.controller.selection!.begin.y, topRow);
    },
  );

  testWidgets(
    'dragging the end handle past the start extends the range to the finger',
    (tester) async {
      final env = await pumpTerminal(tester);
      final render =
          tester.state<TerminalViewState>(find.byType(TerminalView)).renderTerminal;
      final cell = render.cellSize;
      final topRow = topVisibleRow(env.terminal);

      render.selectWord(render.cursorOffset.translate(0.0, -cell.height * 3.0));
      await tester.pump();
      final wordRow = env.controller.selection!.end.y;
      expect(wordRow, greaterThan(topRow));

      final handle = render.selectionEndHandleOffset!;
      await dragHandle(
        tester,
        handle.translate(0.0, 11.0),
        render.localToGlobal(Offset(cell.width * 20.0, 1.0)),
      );

      final selection = env.controller.selection!;
      // The extent endpoint followed the finger while the base stayed put.
      expect(selection.end.y, topRow);
      expect(selection.begin.y, wordRow);
      expect(selection.normalized.begin.y, topRow);
    },
  );

  testWidgets(
    'holding a handle at the top edge auto-scrolls and keeps extending',
    (tester) async {
      final env = await pumpTerminal(tester);
      final render =
          tester.state<TerminalViewState>(find.byType(TerminalView)).renderTerminal;
      final cell = render.cellSize;
      final topRow = topVisibleRow(env.terminal);

      render.selectWord(render.cursorOffset.translate(0.0, -cell.height * 3.0));
      await tester.pump();
      expect(env.controller.selection!.begin.y, greaterThan(topRow));

      final handle = render.selectionStartHandleOffset!;
      final gesture = await tester.startGesture(handle.translate(0.0, 11.0));
      await tester.pump();
      await gesture.moveTo(render.localToGlobal(Offset(cell.width * 4.0, 1.0)));
      await tester.pump();

      // Park the finger at the top edge: the viewport scrolls and the selection
      // start crosses past the row that was visible when the drag began.
      await tester.pump(const Duration(milliseconds: 400));
      final parked = env.controller.selection!.begin.y;
      expect(parked, lessThan(topRow));

      // Still held at the edge, the selection keeps growing.
      await tester.pump(const Duration(milliseconds: 200));
      expect(env.controller.selection!.begin.y, lessThan(parked));

      await gesture.up();
      await tester.pump();
    },
  );

  testWidgets(
    'long-press drag follows the finger onto a blank line and past words',
    (tester) async {
      final env = await pumpTerminalWithBlankRow(tester);
      final render =
          tester.state<TerminalViewState>(find.byType(TerminalView)).renderTerminal;
      final cell = render.cellSize;
      final buffer = env.terminal.buffer;
      final topRow = topVisibleRow(env.terminal);
      final lastRow = buffer.absoluteCursorY;

      Offset pointAt(int col, int row) => render.localToGlobal(
            render.getOffset(CellOffset(col, row)) +
                Offset(cell.width / 2, cell.height / 2),
          );

      // Locate the blank line inside the visible window.
      var blankRow = -1;
      for (var row = topRow + 2; row < lastRow - 4; row++) {
        if (buffer.getWordBoundary(CellOffset(0, row)) == null) {
          blankRow = row;
          break;
        }
      }
      expect(blankRow, greaterThan(topRow));
      final wordRow = blankRow + 3;
      final targetRow = blankRow - 3;

      // A long press selects the word under the finger.
      final gesture = await tester.startGesture(pointAt(1, wordRow));
      await tester.pump(const Duration(milliseconds: 600));
      final pressed = env.controller.selection;
      expect(pressed, isNotNull);
      expect(pressed!.begin.y, wordRow);

      // Dragging the finger onto the blank line must still move the range.
      await gesture.moveTo(pointAt(7, blankRow));
      await tester.pump();
      expect(env.controller.selection!.normalized.begin.y, blankRow);

      // The moving endpoint tracks the finger's own cell, not a word boundary.
      await gesture.moveTo(pointAt(7, targetRow));
      await tester.pump();
      expect(
        env.controller.selection!.normalized.begin,
        CellOffset(7, targetRow),
      );

      await gesture.up();
      await tester.pump();
    },
  );
}
