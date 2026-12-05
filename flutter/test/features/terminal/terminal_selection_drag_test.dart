import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

/// Pumps a scrollback-filled [TerminalView] at a compact/mobile width so the
/// selection handles can be driven with synthetic pointer gestures.
Future<({Terminal terminal, TerminalController controller})> pumpTerminal(
  WidgetTester tester, {
  int lines = 120,
  String Function(int i)? line,
  AlignmentGeometry alignment = Alignment.center,
  Widget Function(Widget app)? wrap,
}) async {
  final terminal = Terminal();
  final controller = TerminalController();
  addTearDown(controller.dispose);
  final app = MaterialApp(
    home: Scaffold(
      body: Align(
        alignment: alignment,
        child: SizedBox(
          width: 360,
          height: 480,
          child: TerminalView(terminal, controller: controller),
        ),
      ),
    ),
  );
  await tester.pumpWidget(wrap?.call(app) ?? app);
  await tester.pump();
  for (var i = 0; i < lines; i++) {
    terminal.write(
      '${line?.call(i) ?? 'alpha bravo charlie delta echo $i'}\r\n',
    );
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

final startHandle = find.byKey(const ValueKey('selection-handle-start'));
final endHandle = find.byKey(const ValueKey('selection-handle-end'));
final magnifier = find.byKey(const ValueKey('selection-magnifier'));
final toolbar = find.byType(AdaptiveTextSelectionToolbar);

/// The center of the visible handle circle drawn for a handle [anchor].
Offset handleCircle(Offset anchor) => anchor.translate(0.0, 11.0);

ScrollPosition terminalScroll(WidgetTester tester) => tester
    .state<ScrollableState>(
      find.descendant(
        of: find.byType(TerminalView),
        matching: find.byType(Scrollable),
      ),
    )
    .position;

void main() {
  testWidgets(
    'dragging the start handle to the top edge selects the top visible cell',
    (tester) async {
      final env = await pumpTerminal(tester);
      final render = tester
          .state<TerminalViewState>(find.byType(TerminalView))
          .renderTerminal;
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
      final render = tester
          .state<TerminalViewState>(find.byType(TerminalView))
          .renderTerminal;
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
      final render = tester
          .state<TerminalViewState>(find.byType(TerminalView))
          .renderTerminal;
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
      final render = tester
          .state<TerminalViewState>(find.byType(TerminalView))
          .renderTerminal;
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

  group('mobile selection handles', () {
    testWidgets(
      'handles follow the text on scroll and hide once scrolled out of view',
      (tester) async {
        final env = await pumpTerminal(tester);
        final render = tester
            .state<TerminalViewState>(find.byType(TerminalView))
            .renderTerminal;
        final cell = render.cellSize;

        render.selectWord(
          render.cursorOffset.translate(cell.width * 14, -cell.height * 3.0),
        );
        await tester.pump(const Duration(milliseconds: 200));
        expect(toolbar, findsOneWidget);

        Offset circleOf(Finder handle) => tester.getCenter(
          find.descendant(of: handle, matching: find.byType(DecoratedBox)),
        );
        final startBefore = circleOf(startHandle);
        final endBefore = circleOf(endHandle);

        // Scroll the content down by two lines: the handles move with it and
        // stay glued to the highlight; the toolbar hides until scroll settles.
        final position = terminalScroll(tester);
        position.jumpTo(position.pixels - cell.height * 2);
        await tester.pump();
        expect(toolbar, findsNothing);
        final highlight = render.globalSelectionRect!;
        expect(
          circleOf(startHandle),
          startBefore.translate(0, cell.height * 2),
        );
        expect(circleOf(endHandle), endBefore.translate(0, cell.height * 2));
        expect(circleOf(startHandle), highlight.bottomLeft.translate(0, 11));
        expect(circleOf(endHandle), highlight.bottomRight.translate(0, 11));

        await tester.pump(const Duration(milliseconds: 200));
        expect(toolbar, findsOneWidget);

        // Scroll the selection off the bottom: neither handle nor the toolbar
        // floats over whatever sits below the terminal.
        position.jumpTo(position.pixels - cell.height * 20);
        await tester.pump();
        expect(startHandle, findsNothing);
        expect(endHandle, findsNothing);
        await tester.pump(const Duration(milliseconds: 200));
        expect(toolbar, findsNothing);
        expect(env.controller.selection, isNotNull);

        // Back into view, the handles return at the text.
        position.jumpTo(position.pixels + cell.height * 20);
        await tester.pump();
        expect(
          circleOf(startHandle),
          render.globalSelectionRect!.bottomLeft.translate(0, 11),
        );
      },
    );

    testWidgets('on a short word each handle circle drags its own endpoint', (
      tester,
    ) async {
      final env = await pumpTerminal(tester, line: (i) => 'ab cd efgh ijkl $i');
      final render = tester
          .state<TerminalViewState>(find.byType(TerminalView))
          .renderTerminal;
      final cell = render.cellSize;
      final row = env.terminal.buffer.absoluteCursorY - 4;
      Offset pointAt(int col, int r) => render.localToGlobal(
        render.getOffset(CellOffset(col, r)) +
            Offset(cell.width / 2, cell.height / 2),
      );

      // "cd" occupies cells 3..4; its handles are two cells apart, well
      // inside one 72pt touch target.
      render.selectWord(render.globalToLocal(pointAt(3, row)));
      await tester.pump();
      expect(env.controller.selection!.normalized.begin, CellOffset(3, row));
      expect(env.controller.selection!.normalized.end, CellOffset(5, row));
      final startCircle = handleCircle(render.selectionStartHandleOffset!);
      final endCircle = handleCircle(render.selectionEndHandleOffset!);
      expect((endCircle - startCircle).distance, lessThan(36));

      // Grabbing the left circle and dragging left moves the start only.
      await dragHandle(
        tester,
        startCircle,
        startCircle.translate(-cell.width * 3, 0),
      );
      expect(env.controller.selection!.normalized.begin, CellOffset(0, row));
      expect(env.controller.selection!.normalized.end, CellOffset(5, row));

      // Grabbing the right circle and dragging right moves the end only.
      final endNow = handleCircle(render.selectionEndHandleOffset!);
      await dragHandle(tester, endNow, endNow.translate(cell.width * 5, 0));
      expect(env.controller.selection!.normalized.begin, CellOffset(0, row));
      expect(env.controller.selection!.normalized.end, CellOffset(10, row));
    });

    testWidgets('nudging a handle circle keeps the endpoint on its own row', (
      tester,
    ) async {
      final env = await pumpTerminal(tester);
      final render = tester
          .state<TerminalViewState>(find.byType(TerminalView))
          .renderTerminal;
      final cell = render.cellSize;

      render.selectWord(
        render.cursorOffset.translate(cell.width * 7, -cell.height * 6.0),
      );
      await tester.pump();
      final before = env.controller.selection!;

      for (final dx in [1.0, 2.0, -2.0]) {
        final end = handleCircle(render.selectionEndHandleOffset!);
        await dragHandle(tester, end, end.translate(dx, 0), steps: 2);
        expect(env.controller.selection!.end, before.end, reason: 'end dx=$dx');
        expect(env.controller.selection!.begin, before.begin);

        final start = handleCircle(render.selectionStartHandleOffset!);
        await dragHandle(tester, start, start.translate(dx, 0), steps: 2);
        expect(
          env.controller.selection!.begin,
          before.begin,
          reason: 'start dx=$dx',
        );
        expect(env.controller.selection!.end, before.end);
      }
    });

    testWidgets('the magnifier stays on screen near the top and side edges', (
      tester,
    ) async {
      final env = await pumpTerminal(tester, alignment: Alignment.topLeft);
      final render = tester
          .state<TerminalViewState>(find.byType(TerminalView))
          .renderTerminal;
      final cell = render.cellSize;
      final screen = tester.view.physicalSize / tester.view.devicePixelRatio;

      render.selectWord(
        render.cursorOffset.translate(cell.width * 7, -cell.height * 6.0),
      );
      await tester.pump();
      final selectedRow = env.controller.selection!.begin.y;

      final start = handleCircle(render.selectionStartHandleOffset!);
      final gesture = await tester.startGesture(start);
      await tester.pump();
      expect(magnifier, findsOneWidget);
      // The loupe magnifies the selected line, not the handle row below it.
      final loupe = tester.widget<RawMagnifier>(
        find.descendant(of: magnifier, matching: find.byType(RawMagnifier)),
      );
      final loupeRect = tester.getRect(magnifier);
      final focal = loupeRect.center + loupe.focalPointOffset;
      expect(render.getCellOffset(render.globalToLocal(focal)).y, selectedRow);

      // Top-left corner of the screen (and of the terminal).
      await gesture.moveTo(start.translate(-start.dx + 2, -start.dy + 2));
      await tester.pump();
      var rect = tester.getRect(magnifier);
      expect(rect.left, greaterThanOrEqualTo(0));
      expect(rect.top, greaterThanOrEqualTo(0));

      // Right edge of the terminal.
      await gesture.moveTo(Offset(render.size.width - 2, start.dy));
      await tester.pump();
      rect = tester.getRect(magnifier);
      expect(rect.right, lessThanOrEqualTo(screen.width));
      expect(rect.top, greaterThanOrEqualTo(0));

      await gesture.up();
      await tester.pump();
      expect(magnifier, findsNothing);
    });

    testWidgets(
      'long-press on whitespace selects a cell and the drag extends from it',
      (tester) async {
        final env = await pumpTerminalWithBlankRow(tester);
        final render = tester
            .state<TerminalViewState>(find.byType(TerminalView))
            .renderTerminal;
        final cell = render.cellSize;
        final buffer = env.terminal.buffer;
        final topRow = topVisibleRow(env.terminal);
        final lastRow = buffer.absoluteCursorY;
        Offset pointAt(int col, int row) => render.localToGlobal(
          render.getOffset(CellOffset(col, row)) +
              Offset(cell.width / 2, cell.height / 2),
        );

        var blankRow = -1;
        for (var row = topRow + 2; row < lastRow - 4; row++) {
          if (buffer.getWordBoundary(CellOffset(0, row)) == null) {
            blankRow = row;
            break;
          }
        }
        expect(blankRow, greaterThan(topRow));

        // A long press on the blank line selects the cell under the finger.
        final gesture = await tester.startGesture(pointAt(4, blankRow));
        await tester.pump(const Duration(milliseconds: 600));
        final pressed = env.controller.selection;
        expect(pressed, isNotNull);
        expect(pressed!.normalized.begin, CellOffset(4, blankRow));
        expect(pressed.normalized.end, CellOffset(5, blankRow));

        // Dragging down across lines extends from that cell to the finger.
        await gesture.moveTo(pointAt(2, blankRow + 2));
        await tester.pump();
        expect(
          env.controller.selection!.normalized.begin,
          CellOffset(4, blankRow),
        );
        expect(
          env.controller.selection!.normalized.end,
          CellOffset(3, blankRow + 2),
        );

        await gesture.up();
        await tester.pump();

        // Past the end of a line's text counts as whitespace too.
        render.selectWord(render.globalToLocal(pointAt(20, blankRow + 1)));
        await tester.pump();
        expect(
          env.controller.selection!.normalized.begin,
          CellOffset(20, blankRow + 1),
        );
      },
    );

    testWidgets(
      'a cancelled handle drag clears the drag state and stops auto-scroll',
      (tester) async {
        var swipeWon = false;
        final env = await pumpTerminal(
          tester,
          wrap: (app) => GestureDetector(
            onHorizontalDragStart: (_) => swipeWon = true,
            child: app,
          ),
        );
        final render = tester
            .state<TerminalViewState>(find.byType(TerminalView))
            .renderTerminal;
        final cell = render.cellSize;

        render.selectWord(
          render.cursorOffset.translate(0.0, -cell.height * 3.0),
        );
        await tester.pump();

        final start = handleCircle(render.selectionStartHandleOffset!);
        final gesture = await tester.startGesture(start);
        await tester.pump();
        await gesture.moveTo(
          render.localToGlobal(Offset(cell.width * 4.0, 1.0)),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));
        expect(magnifier, findsOneWidget);
        final position = terminalScroll(tester);
        final scrolling = position.pixels;
        await tester.pump(const Duration(milliseconds: 100));
        expect(
          position.pixels,
          lessThan(scrolling),
          reason: 'auto-scroll runs',
        );

        await gesture.cancel();
        await tester.pump();
        expect(magnifier, findsNothing);
        final stopped = position.pixels;
        await tester.pump(const Duration(milliseconds: 400));
        expect(position.pixels, stopped, reason: 'auto-scroll stopped');
        expect(env.controller.selection, isNotNull);
        expect(toolbar, findsOneWidget);

        // A competing gesture (here an ancestor horizontal swipe, like the iOS
        // back gesture) can win the arena from a handle touch; the handle
        // then sees onPanCancel and must drop the loupe and drag state.
        render.selectWord(Offset(cell.width * 7, render.size.height / 2));
        await tester.pump(const Duration(milliseconds: 200));
        expect(endHandle, findsOneWidget);
        final end = handleCircle(render.selectionEndHandleOffset!);
        final swipe = await tester.startGesture(end);
        await tester.pump();
        expect(magnifier, findsOneWidget);
        expect(toolbar, findsNothing);
        await swipe.moveBy(const Offset(24, 0));
        await tester.pump();
        expect(swipeWon, isTrue);
        expect(magnifier, findsNothing);
        await swipe.up();
        await tester.pump(const Duration(milliseconds: 200));
        expect(magnifier, findsNothing);
        expect(toolbar, findsOneWidget);
      },
    );

    testWidgets(
      'selection and handles stay aligned with the touch point after CSI 3 J (clearScrollback)',
      (tester) async {
        final env = await pumpTerminal(
          tester,
          lines: 60,
          line: (i) => 'row$i target$i',
        );
        final render = tester
            .state<TerminalViewState>(find.byType(TerminalView))
            .renderTerminal;
        final cell = render.cellSize;

        // Clear scrollback via CSI 3 J (ED 3), as clear / tmux / TUIs do.
        expect(env.terminal.buffer.scrollBack, greaterThan(0));
        env.terminal.write('\x1b[3J');
        await tester.pump();
        await tester.pump();
        expect(env.terminal.buffer.scrollBack, 0);

        // Select a word on visible row 5 and verify both the selected row and
        // handle position match row 5 (not shifted down by the trimmed count).
        const targetRow = 5;
        final touchLocal = Offset(
          cell.width * 2.0,
          cell.height * targetRow + cell.height / 2,
        );
        render.selectWord(touchLocal);
        await tester.pump();

        final selection = env.controller.selection!;
        expect(selection.begin.y, targetRow);
        expect(selection.end.y, targetRow);

        final expectedAnchorY =
            render.localToGlobal(Offset(0, cell.height * (targetRow + 1))).dy;
        expect(
          render.selectionStartHandleOffset!.dy,
          closeTo(expectedAnchorY, 1.0),
        );

        // Dragging the end handle down to row 8 lands on row 8.
        const dragRow = 8;
        final endCenter = handleCircle(render.selectionEndHandleOffset!);
        await dragHandle(
          tester,
          endCenter,
          render
              .localToGlobal(
                Offset(
                  cell.width * 8.0,
                  cell.height * dragRow + cell.height / 2,
                ),
              )
              .translate(0.0, 11.0),
        );
        expect(env.controller.selection!.end.y, dragRow);
      },
    );

    testWidgets(
      'reflow after clearScrollback keeps buffer lines and selection indices intact',
      (tester) async {
        final env = await pumpTerminal(
          tester,
          lines: 60,
          line: (i) => 'row$i alpha bravo',
        );
        env.terminal.write('\x1b[3J');
        await tester.pump();

        // Trigger reflow (replaceWith) while _startIndex != 0.
        env.terminal.resize(
          env.terminal.viewWidth + 4,
          env.terminal.viewHeight,
        );
        await tester.pump();

        final render = tester
            .state<TerminalViewState>(find.byType(TerminalView))
            .renderTerminal;
        final cell = render.cellSize;
        const targetRow = 4;
        render.selectWord(
          Offset(cell.width * 1.0, cell.height * targetRow + cell.height / 2),
        );
        await tester.pump();

        expect(env.controller.selection, isNotNull);
        expect(env.controller.selection!.begin.y, targetRow);
        expect(env.controller.selection!.end.y, targetRow);
      },
    );
  });
}
