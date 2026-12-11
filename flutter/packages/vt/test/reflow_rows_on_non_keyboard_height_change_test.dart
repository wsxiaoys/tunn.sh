// ignore_for_file: avoid_print

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

typedef _ResizeEvent = ({
  int columns,
  int rows,
  int pixelWidth,
  int pixelHeight,
});

Widget _buildApp({
  required VtTerminal terminal,
  required void Function(int cols, int rows, int pxW, int pxH) onResize,
  required Size size,
  required bool autoResize,
  required bool lockMainBufferHeight,
  double keyboardInset = 0.0,
  GlobalKey<VtTerminalViewState>? viewKey,
}) {
  return WidgetsApp(
    color: const Color(0xFF000000),
    builder: (context, _) => MediaQuery(
      data: MediaQuery.of(context).copyWith(devicePixelRatio: 2.0),
      child: Align(
        alignment: Alignment.topLeft,
        child: SizedBox(
          width: size.width,
          height: size.height,
          child: VtTerminalView(
            terminal,
            key: viewKey,
            readOnly: true,
            autoResize: autoResize,
            lockMainBufferHeight: lockMainBufferHeight,
            keyboardInset: keyboardInset,
            onResize: onResize,
          ),
        ),
      ),
    ),
  );
}

void main() {
  testWidgets(
    'non-keyboard pane height shrink reflows rows with autoResize false while keeping locked columns',
    (tester) async {
      const initialSize = Size(858, 650);
      const shrunkSize = Size(858, 215);
      const lockedCols = 120;

      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: lockedCols, rows: 24);
      final viewKey = GlobalKey<VtTerminalViewState>();
      final sizeNotifier = ValueNotifier<Size>(initialSize);
      addTearDown(() {
        sizeNotifier.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<Size>(
          valueListenable: sizeNotifier,
          builder: (_, size, _) => _buildApp(
            terminal: terminal,
            size: size,
            autoResize: false,
            lockMainBufferHeight: true,
            viewKey: viewKey,
            onResize: (c, r, pw, ph) => resizes.add((
              columns: c,
              rows: r,
              pixelWidth: pw,
              pixelHeight: ph,
            )),
          ),
        ),
      );
      await tester.pump();

      final cellSize = viewKey.currentState!.cellSize;
      final initialCols = terminal.cols;
      final initialRows = terminal.rows;
      expect(initialCols, lockedCols);
      expect(initialRows * cellSize.height, greaterThan(shrunkSize.height));
      resizes.clear();

      // Non-keyboard height shrink (e.g. phone rotated to landscape).
      sizeNotifier.value = shrunkSize;
      await tester.pump();

      print(
        'autoResize=false 858x650->858x215: '
        'cell=${cellSize.width}x${cellSize.height} '
        'before=${initialCols}x$initialRows '
        'after=${terminal.cols}x${terminal.rows} '
        'resizes=$resizes',
      );

      expect(resizes.length, 1);
      expect(resizes.single.columns, initialCols);
      expect(terminal.cols, initialCols);
      expect(resizes.single.rows, terminal.rows);
      expect(
        resizes.single.rows * cellSize.height,
        lessThanOrEqualTo(shrunkSize.height),
      );
      expect(
        terminal.rows * cellSize.height,
        lessThanOrEqualTo(shrunkSize.height),
      );
      expect(terminal.rows, lessThan(initialRows));

      // Re-pumping with no further geometry change must not re-emit.
      await tester.pump();
      expect(resizes.length, 1);
    },
  );

  testWidgets(
    'non-keyboard pane height shrink reflows rows with autoResize true while keeping columns unchanged',
    (tester) async {
      const initialSize = Size(858, 650);
      const shrunkSize = Size(858, 215);

      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: 80, rows: 24);
      final viewKey = GlobalKey<VtTerminalViewState>();
      final sizeNotifier = ValueNotifier<Size>(initialSize);
      addTearDown(() {
        sizeNotifier.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<Size>(
          valueListenable: sizeNotifier,
          builder: (_, size, _) => _buildApp(
            terminal: terminal,
            size: size,
            autoResize: true,
            lockMainBufferHeight: true,
            viewKey: viewKey,
            onResize: (c, r, pw, ph) => resizes.add((
              columns: c,
              rows: r,
              pixelWidth: pw,
              pixelHeight: ph,
            )),
          ),
        ),
      );
      await tester.pump();

      final cellSize = viewKey.currentState!.cellSize;
      expect(resizes.length, 1);
      final initialCols = terminal.cols;
      final initialRows = terminal.rows;
      expect(initialRows * cellSize.height, greaterThan(shrunkSize.height));
      resizes.clear();

      // Non-keyboard height shrink (keyboardInset == 0).
      sizeNotifier.value = shrunkSize;
      await tester.pump();

      print(
        'autoResize=true 858x650->858x215: '
        'cell=${cellSize.width}x${cellSize.height} '
        'before=${initialCols}x$initialRows '
        'after=${terminal.cols}x${terminal.rows} '
        'resizes=$resizes',
      );

      expect(resizes.length, 1);
      expect(resizes.single.columns, initialCols);
      expect(terminal.cols, initialCols);
      expect(resizes.single.rows, terminal.rows);
      expect(
        resizes.single.rows * cellSize.height,
        lessThanOrEqualTo(shrunkSize.height),
      );
      expect(
        terminal.rows * cellSize.height,
        lessThanOrEqualTo(shrunkSize.height),
      );
      expect(terminal.rows, lessThan(initialRows));

      // Re-pumping with no further geometry change must not re-emit.
      await tester.pump();
      expect(resizes.length, 1);
    },
  );
}
