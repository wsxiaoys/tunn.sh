// ignore_for_file: avoid_print

import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

void _write(VtTerminal terminal, String text) {
  terminal.write(Uint8List.fromList(utf8.encode(text)));
}

Widget _wrap(Widget child, {Size size = const Size(400, 240)}) {
  return Directionality(
    textDirection: TextDirection.ltr,
    child: Center(
      child: SizedBox(width: size.width, height: size.height, child: child),
    ),
  );
}

ScrollPosition _terminalScroll(WidgetTester tester) {
  final scrollable = tester.state<ScrollableState>(
    find.descendant(
      of: find.byType(VtTerminalView),
      matching: find.byType(Scrollable),
    ),
  );
  return scrollable.position;
}

({int startRow, int endRow}) _selectionScreenRows(VtTerminalViewState state) {
  final sel = state.selection;
  expect(sel, isNotNull);
  final ordered = sel!.ordered();
  final start = ordered.start.pointIn(PointSpace.screen);
  final end = ordered.end.pointIn(PointSpace.screen);
  expect(start, isNotNull);
  expect(end, isNotNull);
  return (startRow: start!.y, endRow: end!.y);
}

Future<
  ({
    VtTerminal terminal,
    VtTerminalViewState state,
    ScrollPosition position,
    Rect rect,
    Size cell,
  })
>
_pumpScrollbackTerminal(WidgetTester tester, {int lines = 80}) async {
  final terminal = VtTerminal(cols: 40, rows: 12);
  for (var i = 0; i < lines; i++) {
    _write(terminal, 'line ${i.toString().padLeft(3, '0')} alpha bravo\r\n');
  }

  final viewKey = GlobalKey<VtTerminalViewState>();
  addTearDown(terminal.dispose);

  await tester.pumpWidget(
    _wrap(VtTerminalView(terminal, key: viewKey, autoResize: false)),
  );
  await tester.pump();
  await tester.pump();

  final state = viewKey.currentState!;
  final position = _terminalScroll(tester);
  final rect = tester.getRect(find.byType(VtTerminalView));
  final cell = state.cellSize;

  expect(position.maxScrollExtent, greaterThan(0));
  return (
    terminal: terminal,
    state: state,
    position: position,
    rect: rect,
    cell: cell,
  );
}

void main() {
  testWidgets(
    'long-press drag past top edge auto-scrolls, extends selection rows, and stops on release',
    (tester) async {
      final env = await _pumpScrollbackTerminal(tester);
      final position = env.position;
      final initialTopScreenRow = env.state.scrollbar.offset;

      // Start long-press inside the viewport (row 5, col 4).
      final startPoint = env.rect.topLeft.translate(
        4.5 * env.cell.width,
        5.5 * env.cell.height,
      );
      final gesture = await tester.startGesture(startPoint);
      await tester.pump(const Duration(milliseconds: 600));

      // Move past the top edge of the viewport.
      await gesture.moveTo(
        env.rect.topLeft.translate(4.5 * env.cell.width, -env.cell.height),
      );
      await tester.pump();

      final pixelsAtStart = position.pixels;
      final rowsAtStart = _selectionScreenRows(env.state);

      // Hold past the top edge for 100 ms: viewport must scroll up and the
      // selection's normalized row range must grow into newly revealed rows.
      await tester.pump(const Duration(milliseconds: 100));
      final pixelsAfter100ms = position.pixels;
      final rowsAfter100ms = _selectionScreenRows(env.state);
      print(
        'top-edge auto-scroll: before=$pixelsAtStart after100ms=$pixelsAfter100ms '
        'rowsBefore=${rowsAtStart.startRow}..${rowsAtStart.endRow} '
        'rowsAfter=${rowsAfter100ms.startRow}..${rowsAfter100ms.endRow}',
      );

      expect(
        pixelsAfter100ms,
        lessThan(pixelsAtStart),
        reason: 'auto-scroll runs',
      );
      expect(rowsAfter100ms.startRow, lessThan(rowsAtStart.startRow));
      expect(rowsAfter100ms.startRow, lessThan(initialTopScreenRow));
      expect(rowsAfter100ms.endRow, rowsAtStart.endRow);

      // Release the drag and verify auto-scroll stops.
      await gesture.up();
      await tester.pump();
      final stopped = position.pixels;
      await tester.pump(const Duration(milliseconds: 400));
      expect(position.pixels, stopped, reason: 'auto-scroll stopped');
    },
  );

  testWidgets(
    'a cancelled long-press drag stops auto-scroll and leaves no timer running',
    (tester) async {
      final env = await _pumpScrollbackTerminal(tester);
      final position = env.position;

      final startPoint = env.rect.topLeft.translate(
        4.5 * env.cell.width,
        5.5 * env.cell.height,
      );
      final gesture = await tester.startGesture(startPoint);
      await tester.pump(const Duration(milliseconds: 600));

      await gesture.moveTo(
        env.rect.topLeft.translate(4.5 * env.cell.width, -env.cell.height),
      );
      await tester.pump();

      final scrolling = position.pixels;
      await tester.pump(const Duration(milliseconds: 100));
      expect(
        position.pixels,
        lessThan(scrolling),
        reason: 'auto-scroll runs',
      );

      await gesture.cancel();
      await tester.pump();
      final stopped = position.pixels;
      await tester.pump(const Duration(milliseconds: 400));
      expect(position.pixels, stopped, reason: 'auto-scroll stopped');
    },
  );

  testWidgets(
    'long-press drag past bottom edge auto-scrolls down, extends selection rows, and stops on release',
    (tester) async {
      final env = await _pumpScrollbackTerminal(tester);
      final position = env.position;

      // Jump to the top of scrollback so there is room to scroll down.
      position.jumpTo(position.minScrollExtent);
      await tester.pump();
      expect(position.pixels, position.minScrollExtent);
      final initialBottomScreenRow =
          env.state.scrollbar.offset + env.state.scrollbar.length - 1;

      final startPoint = env.rect.topLeft.translate(
        4.5 * env.cell.width,
        5.5 * env.cell.height,
      );
      final gesture = await tester.startGesture(startPoint);
      await tester.pump(const Duration(milliseconds: 600));

      // Move past the bottom edge of the viewport.
      await gesture.moveTo(
        env.rect.bottomLeft.translate(4.5 * env.cell.width, env.cell.height),
      );
      await tester.pump();

      final pixelsAtStart = position.pixels;
      final rowsAtStart = _selectionScreenRows(env.state);

      await tester.pump(const Duration(milliseconds: 100));
      final pixelsAfter100ms = position.pixels;
      final rowsAfter100ms = _selectionScreenRows(env.state);

      expect(
        pixelsAfter100ms,
        greaterThan(pixelsAtStart),
        reason: 'auto-scroll runs',
      );
      expect(rowsAfter100ms.endRow, greaterThan(rowsAtStart.endRow));
      expect(rowsAfter100ms.endRow, greaterThan(initialBottomScreenRow));
      expect(rowsAfter100ms.startRow, rowsAtStart.startRow);

      await gesture.up();
      await tester.pump();
      final stopped = position.pixels;
      await tester.pump(const Duration(milliseconds: 400));
      expect(position.pixels, stopped, reason: 'auto-scroll stopped');
    },
  );

  testWidgets(
    'long-press drag inside the viewport away from edges does not auto-scroll',
    (tester) async {
      final env = await _pumpScrollbackTerminal(tester);
      final position = env.position;

      // Park in the middle of scrollback so either direction could scroll.
      position.jumpTo(position.maxScrollExtent / 2);
      await tester.pump();

      final centerY = env.rect.height / 2;
      final startPoint = env.rect.topLeft.translate(
        4.5 * env.cell.width,
        centerY,
      );
      final gesture = await tester.startGesture(startPoint);
      await tester.pump(const Duration(milliseconds: 600));

      // Drag horizontally while staying well inside the middle of the viewport.
      await gesture.moveTo(
        env.rect.topLeft.translate(10.5 * env.cell.width, centerY),
      );
      await tester.pump();

      final before = position.pixels;
      await tester.pump(const Duration(milliseconds: 300));
      expect(position.pixels, before);

      await gesture.up();
      await tester.pump();
    },
  );

  testWidgets(
    'edge auto-scroll stops cleanly when reaching the buffer end',
    (tester) async {
      final env = await _pumpScrollbackTerminal(tester);
      final position = env.position;

      // Position just 2 lines below the top of scrollback.
      position.jumpTo(env.cell.height * 2);
      await tester.pump();

      final startPoint = env.rect.topLeft.translate(
        4.5 * env.cell.width,
        5.5 * env.cell.height,
      );
      final gesture = await tester.startGesture(startPoint);
      await tester.pump(const Duration(milliseconds: 600));

      await gesture.moveTo(
        env.rect.topLeft.translate(4.5 * env.cell.width, -env.cell.height),
      );
      await tester.pump();

      // Pump enough time to hit minScrollExtent and verify it clamps and stops.
      await tester.pump(const Duration(milliseconds: 400));
      expect(position.pixels, position.minScrollExtent);
      final rowsAtTop = _selectionScreenRows(env.state);
      expect(rowsAtTop.startRow, 0);

      // Pumping further while still held past the edge keeps pixels steady.
      await tester.pump(const Duration(milliseconds: 400));
      expect(position.pixels, position.minScrollExtent);

      await gesture.up();
      await tester.pump();
    },
  );
}
