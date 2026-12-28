import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

void _write(VtTerminal terminal, String text) {
  terminal.write(Uint8List.fromList(utf8.encode(text)));
}

/// Pumps a scrollback-filled [VtTerminalView] at a compact/mobile width so the
/// selection handles can be driven with synthetic pointer gestures.
Future<({VtTerminal terminal, ChangeNotifier repaint})> pumpTerminal(
  WidgetTester tester, {
  int lines = 120,
  String Function(int i)? line,
  AlignmentGeometry alignment = Alignment.center,
  Widget Function(Widget app)? wrap,
}) async {
  final terminal = VtTerminal(cols: 80, rows: 24)
    ..scrollbackMaxBytes = null
    ..scrollbackMaxLines = 10000;
  final repaint = ChangeNotifier();
  addTearDown(() {
    repaint.dispose();
    terminal.dispose();
  });
  final app = MaterialApp(
    home: Scaffold(
      body: Align(
        alignment: alignment,
        child: SizedBox(
          width: 360,
          height: 480,
          child: VtTerminalView(terminal, repaint: repaint),
        ),
      ),
    ),
  );
  await tester.pumpWidget(wrap?.call(app) ?? app);
  await tester.pump();
  for (var i = 0; i < lines; i++) {
    _write(
      terminal,
      '${line?.call(i) ?? 'alpha bravo charlie delta echo $i'}\r\n',
    );
  }
  repaint.notifyListeners();
  await tester.pump();
  await tester.pump();
  return (terminal: terminal, repaint: repaint);
}

/// Pumps a terminal whose lines are short enough to occupy one buffer row each,
/// with a single blank row at [blankIndex].
Future<({VtTerminal terminal, ChangeNotifier repaint})>
pumpTerminalWithBlankRow(
  WidgetTester tester, {
  int lines = 140,
  int blankIndex = 115,
}) async {
  return pumpTerminal(
    tester,
    lines: lines,
    line: (i) => i == blankIndex ? '' : 'word$i',
  );
}

/// The screen-space row currently at the top of the viewport.
int topVisibleRow(VtTerminalViewState state) => state.scrollbar.offset;

/// Raw (non-ordered) screen-space endpoints of the active selection.
({GridPoint start, GridPoint end}) rawSelectionPoints(
  VtTerminalViewState state,
) {
  final sel = state.selection!;
  return (
    start: sel.start.pointIn(PointSpace.screen)!,
    end: sel.end.pointIn(PointSpace.screen)!,
  );
}

/// Ordered (top-left to bottom-right) screen-space endpoints of the active
/// selection.
({GridPoint start, GridPoint end}) orderedSelectionPoints(
  VtTerminalViewState state,
) {
  final ordered = state.selection!.ordered();
  return (
    start: ordered.start.pointIn(PointSpace.screen)!,
    end: ordered.end.pointIn(PointSpace.screen)!,
  );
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
        of: find.byType(VtTerminalView),
        matching: find.byType(Scrollable),
      ),
    )
    .position;

void main() {
  testWidgets(
    'dragging the start handle to the top edge selects the top visible cell',
    (tester) async {
      await pumpTerminal(tester);
      final viewFinder = find.byType(VtTerminalView);
      final state = tester.state<VtTerminalViewState>(viewFinder);
      final box = tester.renderObject<RenderBox>(viewFinder);
      final cell = state.cellSize;
      final topRow = topVisibleRow(state);
      final targetViewportRow = state.scrollbar.length - 4;

      state.selectWord(
        Offset(cell.width * 2.0, (targetViewportRow + 0.5) * cell.height),
      );
      await tester.pump();
      expect(rawSelectionPoints(state).start.y, greaterThan(topRow));

      final handle = state.selectionStartHandleOffset!;
      await dragHandle(
        tester,
        handleCircle(handle),
        box.localToGlobal(Offset(cell.width * 4.0, 1.0)),
      );

      expect(rawSelectionPoints(state).start.y, topRow);
    },
  );

  testWidgets(
    'dragging the end handle past the start extends the range to the finger',
    (tester) async {
      await pumpTerminal(tester);
      final viewFinder = find.byType(VtTerminalView);
      final state = tester.state<VtTerminalViewState>(viewFinder);
      final box = tester.renderObject<RenderBox>(viewFinder);
      final cell = state.cellSize;
      final topRow = topVisibleRow(state);
      final targetViewportRow = state.scrollbar.length - 4;

      state.selectWord(
        Offset(cell.width * 2.0, (targetViewportRow + 0.5) * cell.height),
      );
      await tester.pump();
      final wordStartRow = rawSelectionPoints(state).start.y;
      expect(rawSelectionPoints(state).end.y, greaterThan(topRow));

      final handle = state.selectionEndHandleOffset!;
      await dragHandle(
        tester,
        handleCircle(handle),
        box.localToGlobal(Offset(cell.width * 20.0, 1.0)),
      );

      final raw = rawSelectionPoints(state);
      final ordered = orderedSelectionPoints(state);
      // The extent endpoint followed the finger while the base stayed put.
      expect(raw.end.y, topRow);
      expect(raw.start.y, wordStartRow);
      expect(ordered.start.y, topRow);
    },
  );

  testWidgets(
    'holding a handle at the top edge auto-scrolls and keeps extending',
    (tester) async {
      await pumpTerminal(tester);
      final viewFinder = find.byType(VtTerminalView);
      final state = tester.state<VtTerminalViewState>(viewFinder);
      final box = tester.renderObject<RenderBox>(viewFinder);
      final cell = state.cellSize;
      final topRow = topVisibleRow(state);
      final targetViewportRow = state.scrollbar.length - 4;

      state.selectWord(
        Offset(cell.width * 2.0, (targetViewportRow + 0.5) * cell.height),
      );
      await tester.pump();
      expect(rawSelectionPoints(state).start.y, greaterThan(topRow));

      final handle = state.selectionStartHandleOffset!;
      final gesture = await tester.startGesture(handleCircle(handle));
      await tester.pump();
      await gesture.moveTo(box.localToGlobal(Offset(cell.width * 4.0, 1.0)));
      await tester.pump();

      // Park the finger at the top edge: the viewport scrolls and the selection
      // start crosses past the row that was visible when the drag began.
      await tester.pump(const Duration(milliseconds: 400));
      final parked = rawSelectionPoints(state).start.y;
      expect(parked, lessThan(topRow));

      // Still held at the edge, the selection keeps growing.
      await tester.pump(const Duration(milliseconds: 200));
      expect(rawSelectionPoints(state).start.y, lessThan(parked));

      await gesture.up();
      await tester.pump();
    },
  );

  testWidgets(
    'long-press drag follows the finger onto a blank line and past words',
    (tester) async {
      final env = await pumpTerminalWithBlankRow(tester);
      final viewFinder = find.byType(VtTerminalView);
      final state = tester.state<VtTerminalViewState>(viewFinder);
      final box = tester.renderObject<RenderBox>(viewFinder);
      final cell = state.cellSize;
      final topRow = topVisibleRow(state);
      final bottomRow = topRow + state.scrollbar.length - 1;

      Offset pointAt(int col, int screenRow) {
        final viewportRow = screenRow - state.scrollbar.offset;
        return box.localToGlobal(
          Offset(
            col * cell.width + cell.width / 2,
            viewportRow * cell.height + cell.height / 2,
          ),
        );
      }

      // Locate the blank line inside the visible window.
      var blankRow = -1;
      for (var row = topRow + 2; row < bottomRow - 4; row++) {
        if (env.terminal.selectWord(GridPoint.screen(0, row)) == null) {
          blankRow = row;
          break;
        }
      }
      expect(blankRow, greaterThan(topRow));
      final wordRow = blankRow + 3;
      final targetRow = blankRow - 3;

      // A long press starts a selection on the row under the finger.
      final gesture = await tester.startGesture(pointAt(1, wordRow));
      await tester.pump(const Duration(milliseconds: 600));
      expect(state.selection, isNotNull);
      expect(rawSelectionPoints(state).start.y, wordRow);

      // Dragging the finger onto the blank line must still move the range.
      await gesture.moveTo(pointAt(7, blankRow));
      await tester.pump();
      expect(orderedSelectionPoints(state).start.y, blankRow);

      // The moving endpoint tracks the finger's own cell, not a word boundary.
      await gesture.moveTo(pointAt(7, targetRow));
      await tester.pump();
      expect(
        orderedSelectionPoints(state).start,
        GridPoint.screen(7, targetRow),
      );

      await gesture.up();
      await tester.pump(const Duration(milliseconds: 200));
      expect(toolbar, findsOneWidget);
    },
  );

  group('mobile selection handles', () {
    testWidgets(
      'handles follow the text on scroll and hide once scrolled out of view',
      (tester) async {
        await pumpTerminal(tester);
        final viewFinder = find.byType(VtTerminalView);
        final state = tester.state<VtTerminalViewState>(viewFinder);
        final cell = state.cellSize;
        final targetViewportRow = state.scrollbar.length - 4;

        state.selectWord(
          Offset(cell.width * 14, (targetViewportRow + 0.5) * cell.height),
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
        final highlight = state.globalSelectionRect!;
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
        expect(state.selection, isNotNull);

        // Back into view, the handles return at the text.
        position.jumpTo(position.pixels + cell.height * 20);
        await tester.pump();
        expect(
          circleOf(startHandle),
          state.globalSelectionRect!.bottomLeft.translate(0, 11),
        );
      },
    );

    testWidgets('on a short word each handle circle drags its own endpoint', (
      tester,
    ) async {
      await pumpTerminal(tester, line: (i) => 'ab cd efgh ijkl $i');
      final viewFinder = find.byType(VtTerminalView);
      final state = tester.state<VtTerminalViewState>(viewFinder);
      final cell = state.cellSize;
      final viewportRow = state.scrollbar.length - 5;
      final screenRow = state.scrollbar.offset + viewportRow;

      // "cd" occupies cells 3..4; its handles are two cells apart, well
      // inside one 72pt touch target.
      state.selectWord(
        Offset(
          3 * cell.width + cell.width / 2,
          viewportRow * cell.height + cell.height / 2,
        ),
      );
      await tester.pump();
      expect(orderedSelectionPoints(state).start, GridPoint.screen(3, screenRow));
      expect(orderedSelectionPoints(state).end, GridPoint.screen(4, screenRow));
      final startCircle = handleCircle(state.selectionStartHandleOffset!);
      final endCircle = handleCircle(state.selectionEndHandleOffset!);
      expect((endCircle - startCircle).distance, lessThan(36));

      // Grabbing the left circle and dragging left moves the start only.
      await dragHandle(
        tester,
        startCircle,
        startCircle.translate(-cell.width * 3, 0),
      );
      expect(orderedSelectionPoints(state).start, GridPoint.screen(0, screenRow));
      expect(orderedSelectionPoints(state).end, GridPoint.screen(4, screenRow));

      // Grabbing the right circle and dragging right moves the end only.
      final endNow = handleCircle(state.selectionEndHandleOffset!);
      await dragHandle(tester, endNow, endNow.translate(cell.width * 5, 0));
      expect(orderedSelectionPoints(state).start, GridPoint.screen(0, screenRow));
      expect(orderedSelectionPoints(state).end, GridPoint.screen(9, screenRow));
    });

    testWidgets('nudging a handle circle keeps the endpoint on its own row', (
      tester,
    ) async {
      await pumpTerminal(tester);
      final viewFinder = find.byType(VtTerminalView);
      final state = tester.state<VtTerminalViewState>(viewFinder);
      final cell = state.cellSize;
      final viewportRow = state.scrollbar.length - 7;

      state.selectWord(
        Offset(cell.width * 7, (viewportRow + 0.5) * cell.height),
      );
      await tester.pump();
      final before = rawSelectionPoints(state);

      for (final dx in [1.0, 2.0, -2.0]) {
        final end = handleCircle(state.selectionEndHandleOffset!);
        await dragHandle(tester, end, end.translate(dx, 0), steps: 2);
        expect(
          rawSelectionPoints(state).end,
          before.end,
          reason: 'end dx=$dx',
        );
        expect(rawSelectionPoints(state).start, before.start);

        final start = handleCircle(state.selectionStartHandleOffset!);
        await dragHandle(tester, start, start.translate(dx, 0), steps: 2);
        expect(
          rawSelectionPoints(state).start,
          before.start,
          reason: 'start dx=$dx',
        );
        expect(rawSelectionPoints(state).end, before.end);
      }
    });

    testWidgets('the magnifier stays on screen near the top and side edges', (
      tester,
    ) async {
      await pumpTerminal(tester, alignment: Alignment.topLeft);
      final viewFinder = find.byType(VtTerminalView);
      final state = tester.state<VtTerminalViewState>(viewFinder);
      final box = tester.renderObject<RenderBox>(viewFinder);
      final cell = state.cellSize;
      final screen = tester.view.physicalSize / tester.view.devicePixelRatio;
      final viewportRow = state.scrollbar.length - 7;

      state.selectWord(
        Offset(cell.width * 7, (viewportRow + 0.5) * cell.height),
      );
      await tester.pump();
      final selectedViewportRow =
          rawSelectionPoints(state).start.y - state.scrollbar.offset;

      final start = handleCircle(state.selectionStartHandleOffset!);
      final gesture = await tester.startGesture(start);
      await tester.pump();
      expect(magnifier, findsOneWidget);
      // The loupe magnifies the selected line, not the handle row below it.
      final loupe = tester.widget<RawMagnifier>(
        find.descendant(of: magnifier, matching: find.byType(RawMagnifier)),
      );
      final loupeRect = tester.getRect(magnifier);
      final focal = loupeRect.center + loupe.focalPointOffset;
      expect(
        state.localPositionToCell(box.globalToLocal(focal)).y,
        selectedViewportRow,
      );

      // Top-left corner of the screen (and of the terminal).
      await gesture.moveTo(start.translate(-start.dx + 2, -start.dy + 2));
      await tester.pump();
      var rect = tester.getRect(magnifier);
      expect(rect.left, greaterThanOrEqualTo(0));
      expect(rect.top, greaterThanOrEqualTo(0));

      // Right edge of the terminal.
      await gesture.moveTo(Offset(box.size.width - 2, start.dy));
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
        final viewFinder = find.byType(VtTerminalView);
        final state = tester.state<VtTerminalViewState>(viewFinder);
        final box = tester.renderObject<RenderBox>(viewFinder);
        final cell = state.cellSize;
        final topRow = topVisibleRow(state);
        final bottomRow = topRow + state.scrollbar.length - 1;

        Offset pointAt(int col, int screenRow, {double colFraction = 0.5}) {
          final viewportRow = screenRow - state.scrollbar.offset;
          return box.localToGlobal(
            Offset(
              (col + colFraction) * cell.width,
              viewportRow * cell.height + cell.height / 2,
            ),
          );
        }

        var blankRow = -1;
        for (var row = topRow + 2; row < bottomRow - 4; row++) {
          if (env.terminal.selectWord(GridPoint.screen(0, row)) == null) {
            blankRow = row;
            break;
          }
        }
        expect(blankRow, greaterThan(topRow));

        // A long press on the blank line selects the cell under the finger.
        final gesture = await tester.startGesture(pointAt(4, blankRow));
        await tester.pump(const Duration(milliseconds: 600));
        expect(state.selection, isNotNull);
        expect(
          orderedSelectionPoints(state).start,
          GridPoint.screen(4, blankRow),
        );
        expect(
          orderedSelectionPoints(state).end,
          GridPoint.screen(4, blankRow),
        );

        // Dragging down across lines extends from that cell to the finger.
        await gesture.moveTo(pointAt(2, blankRow + 2, colFraction: 0.8));
        await tester.pump();
        expect(
          orderedSelectionPoints(state).start,
          GridPoint.screen(4, blankRow),
        );
        expect(
          orderedSelectionPoints(state).end,
          GridPoint.screen(2, blankRow + 2),
        );

        await gesture.up();
        await tester.pump();

        // Past the end of a line's text counts as whitespace too.
        state.selectWord(box.globalToLocal(pointAt(20, blankRow + 1)));
        await tester.pump();
        expect(
          orderedSelectionPoints(state).start,
          GridPoint.screen(20, blankRow + 1),
        );
      },
    );

    testWidgets(
      'a cancelled handle drag clears the drag state and stops auto-scroll',
      (tester) async {
        var swipeWon = false;
        await pumpTerminal(
          tester,
          wrap: (app) => GestureDetector(
            onHorizontalDragStart: (_) => swipeWon = true,
            child: app,
          ),
        );
        final viewFinder = find.byType(VtTerminalView);
        final state = tester.state<VtTerminalViewState>(viewFinder);
        final box = tester.renderObject<RenderBox>(viewFinder);
        final cell = state.cellSize;
        final targetViewportRow = state.scrollbar.length - 4;

        state.selectWord(
          Offset(cell.width * 2.0, (targetViewportRow + 0.5) * cell.height),
        );
        await tester.pump();

        final start = handleCircle(state.selectionStartHandleOffset!);
        final gesture = await tester.startGesture(start);
        await tester.pump();
        await gesture.moveTo(box.localToGlobal(Offset(cell.width * 4.0, 1.0)));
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
        expect(state.selection, isNotNull);
        expect(toolbar, findsOneWidget);

        // A competing gesture (here an ancestor horizontal swipe, like the iOS
        // back gesture) can win the arena from a handle touch; the handle
        // then sees onPanCancel and must drop the loupe and drag state.
        state.selectWord(Offset(cell.width * 7, box.size.height / 2));
        await tester.pump(const Duration(milliseconds: 200));
        expect(endHandle, findsOneWidget);
        final end = handleCircle(state.selectionEndHandleOffset!);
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
        final viewFinder = find.byType(VtTerminalView);
        final state = tester.state<VtTerminalViewState>(viewFinder);
        final box = tester.renderObject<RenderBox>(viewFinder);
        final cell = state.cellSize;

        // Clear scrollback via CSI 3 J (ED 3), as clear / tmux / TUIs do.
        expect(env.terminal.scrollbackRows, greaterThan(0));
        _write(env.terminal, '\x1b[3J');
        env.repaint.notifyListeners();
        await tester.pump();
        await tester.pump();
        expect(env.terminal.scrollbackRows, 0);

        // Select a word on visible row 5 and verify both the selected row and
        // handle position match row 5 (not shifted down by the trimmed count).
        const targetRow = 5;
        final touchLocal = Offset(
          cell.width * 2.0,
          cell.height * targetRow + cell.height / 2,
        );
        state.selectWord(touchLocal);
        await tester.pump();

        final raw = rawSelectionPoints(state);
        expect(raw.start.y, targetRow);
        expect(raw.end.y, targetRow);

        final expectedAnchorY =
            box.localToGlobal(Offset(0, cell.height * (targetRow + 1))).dy;
        expect(
          state.selectionStartHandleOffset!.dy,
          closeTo(expectedAnchorY, 1.0),
        );

        // Dragging the end handle down to row 8 lands on row 8.
        const dragRow = 8;
        final endCenter = handleCircle(state.selectionEndHandleOffset!);
        await dragHandle(
          tester,
          endCenter,
          box
              .localToGlobal(
                Offset(
                  cell.width * 8.0,
                  cell.height * dragRow + cell.height / 2,
                ),
              )
              .translate(0.0, 11.0),
        );
        expect(rawSelectionPoints(state).end.y, dragRow);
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
        _write(env.terminal, '\x1b[3J');
        env.repaint.notifyListeners();
        await tester.pump();

        // Trigger reflow while scrollback is empty.
        env.terminal.resize(env.terminal.cols + 4, env.terminal.rows);
        env.repaint.notifyListeners();
        await tester.pump();

        final state = tester.state<VtTerminalViewState>(
          find.byType(VtTerminalView),
        );
        final cell = state.cellSize;
        const targetRow = 4;
        state.selectWord(
          Offset(cell.width * 1.0, cell.height * targetRow + cell.height / 2),
        );
        await tester.pump();

        expect(state.selection, isNotNull);
        final raw = rawSelectionPoints(state);
        expect(raw.start.y, targetRow);
        expect(raw.end.y, targetRow);
      },
    );

    testWidgets(
      'swapping terminals while selection handles are showing does not throw',
      (tester) async {
        final env = await pumpTerminal(tester);
        final viewFinder = find.byType(VtTerminalView);
        final state = tester.state<VtTerminalViewState>(viewFinder);
        final cell = state.cellSize;
        final targetViewportRow = state.scrollbar.length - 4;

        state.selectWord(
          Offset(cell.width * 2.0, (targetViewportRow + 0.5) * cell.height),
        );
        await tester.pump(const Duration(milliseconds: 200));
        expect(startHandle, findsOneWidget);
        expect(toolbar, findsOneWidget);

        final replacement = VtTerminal(cols: 80, rows: 24)
          ..scrollbackMaxBytes = null
          ..scrollbackMaxLines = 10000;
        addTearDown(replacement.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Align(
                child: SizedBox(
                  width: 360,
                  height: 480,
                  child: VtTerminalView(replacement, repaint: env.repaint),
                ),
              ),
            ),
          ),
        );
        await tester.pump();

        expect(tester.takeException(), isNull);
        expect(startHandle, findsNothing);
        expect(endHandle, findsNothing);
        expect(toolbar, findsNothing);
      },
    );
  });
}
