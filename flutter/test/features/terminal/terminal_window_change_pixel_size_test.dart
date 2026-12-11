import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

typedef _ResizeEvent = ({
  int columns,
  int rows,
  int pixelWidth,
  int pixelHeight,
});

void main() {
  Widget buildTerminalApp({
    required VtTerminal terminal,
    required double devicePixelRatio,
    required void Function(int, int, int, int) onResize,
    Size size = const Size(400, 300),
    EdgeInsets padding = EdgeInsets.zero,
    bool lockMainBufferHeight = false,
    double keyboardInset = 0.0,
  }) {
    return WidgetsApp(
      color: const Color(0xFF000000),
      builder: (context, _) => MediaQuery(
        data: MediaQuery.of(context).copyWith(
          devicePixelRatio: devicePixelRatio,
          padding: padding,
        ),
        child: Align(
          alignment: Alignment.topLeft,
          child: SizedBox(
            width: size.width,
            height: size.height,
            child: VtTerminalView(
              terminal,
              readOnly: true,
              lockMainBufferHeight: lockMainBufferHeight,
              keyboardInset: keyboardInset,
              onResize: onResize,
            ),
          ),
        ),
      ),
    );
  }

  Future<(_ResizeEvent, Size)> pumpAtDpr(
    WidgetTester tester,
    double devicePixelRatio, {
    EdgeInsets padding = EdgeInsets.zero,
  }) async {
    final resizes = <_ResizeEvent>[];
    final terminal = VtTerminal(cols: 80, rows: 24);
    addTearDown(terminal.dispose);

    await tester.pumpWidget(
      buildTerminalApp(
        terminal: terminal,
        devicePixelRatio: devicePixelRatio,
        padding: padding,
        onResize: (columns, rows, pixelWidth, pixelHeight) {
          resizes.add((
            columns: columns,
            rows: rows,
            pixelWidth: pixelWidth,
            pixelHeight: pixelHeight,
          ));
        },
      ),
    );
    await tester.pump();

    expect(resizes, isNotEmpty);
    final cellSize = tester
        .state<VtTerminalViewState>(find.byType(VtTerminalView))
        .cellSize;
    return (resizes.first, cellSize);
  }

  testWidgets(
    'onResize reports whole-window physical pixels scaled by devicePixelRatio',
    (tester) async {
      final (at2, cell2) = await pumpAtDpr(tester, 2.0);

      expect(at2.pixelWidth, (at2.columns * cell2.width * 2.0).round());
      expect(at2.pixelHeight, (at2.rows * cell2.height * 2.0).round());
      expect(at2.pixelWidth, greaterThan(at2.columns));
      expect(at2.pixelHeight, greaterThan(at2.rows));

      final (at3, cell3) = await pumpAtDpr(tester, 3.0);

      expect(cell3, cell2);
      expect(at3.pixelWidth, (at3.columns * cell3.width * 3.0).round());
      expect(at3.pixelHeight, (at3.rows * cell3.height * 3.0).round());
      expect(at3.pixelWidth, greaterThan(at3.columns));
      expect(at3.pixelHeight, greaterThan(at3.rows));

      expect(at3.columns, at2.columns);
      expect(at3.rows, at2.rows);
      expect(at3.pixelWidth, greaterThan(at2.pixelWidth));
      expect(at3.pixelHeight, greaterThan(at2.pixelHeight));
    },
  );

  testWidgets(
    'vertical MediaQuery padding does not skew pixelHeight relative to rows',
    (tester) async {
      const boxSize = Size(400, 300);
      const verticalPadding = EdgeInsets.only(top: 59, bottom: 34);
      const dpr = 3.0;

      final (event, cellSize) = await pumpAtDpr(
        tester,
        dpr,
        padding: verticalPadding,
      );

      expect(event.pixelWidth, (event.columns * cellSize.width * dpr).round());
      expect(event.pixelHeight, (event.rows * cellSize.height * dpr).round());
      expect(event.pixelHeight, lessThan((boxSize.height * dpr).round()));
      expect(
        event.pixelWidth ~/ event.columns,
        (cellSize.width * dpr).round(),
      );
      expect(
        event.pixelHeight ~/ event.rows,
        (cellSize.height * dpr).round(),
      );
    },
  );

  testWidgets(
    'updating MediaQuery devicePixelRatio re-emits scaled physical pixels without destructive grid side effects',
    (tester) async {
      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: 80, rows: 24);
      addTearDown(terminal.dispose);

      final dprNotifier = ValueNotifier<double>(2.0);
      addTearDown(dprNotifier.dispose);
      final sizeNotifier = ValueNotifier<Size>(const Size(400, 300));
      addTearDown(sizeNotifier.dispose);
      final keyboardInsetNotifier = ValueNotifier<double>(0.0);
      addTearDown(keyboardInsetNotifier.dispose);

      await tester.pumpWidget(
        ListenableBuilder(
          listenable: Listenable.merge([
            dprNotifier,
            sizeNotifier,
            keyboardInsetNotifier,
          ]),
          builder: (_, _) => buildTerminalApp(
            terminal: terminal,
            devicePixelRatio: dprNotifier.value,
            size: sizeNotifier.value,
            lockMainBufferHeight: true,
            keyboardInset: keyboardInsetNotifier.value,
            onResize: (columns, rows, pixelWidth, pixelHeight) {
              resizes.add((
                columns: columns,
                rows: rows,
                pixelWidth: pixelWidth,
                pixelHeight: pixelHeight,
              ));
            },
          ),
        ),
      );
      await tester.pump();

      final cellSize = tester
          .state<VtTerminalViewState>(find.byType(VtTerminalView))
          .cellSize;

      expect(resizes.length, 1);
      final first = resizes.single;
      expect(first.rows, greaterThanOrEqualTo(12));
      expect(first.pixelWidth, (first.columns * cellSize.width * 2.0).round());
      expect(first.pixelHeight, (first.rows * cellSize.height * 2.0).round());
      // Engine received non-zero pixel geometry.
      expect(terminal.widthPx, greaterThan(0));
      expect(terminal.heightPx, greaterThan(0));

      // Shrink visible height while lockMainBufferHeight is active: grid rows
      // must stay locked to the taller height.
      sizeNotifier.value = const Size(400, 180);
      keyboardInsetNotifier.value = 300.0 - 180.0;
      await tester.pump();
      expect(resizes.length, 1);

      // Pure DPR change must re-emit updated physical pixels while preserving
      // the locked grid height.
      dprNotifier.value = 3.0;
      await tester.pump();

      expect(resizes.length, 2);
      final second = resizes.last;
      expect(second.columns, first.columns);
      expect(second.rows, first.rows);
      expect(second.pixelWidth, (first.columns * cellSize.width * 3.0).round());
      expect(second.pixelHeight, (first.rows * cellSize.height * 3.0).round());
      expect(terminal.cols, first.columns);
      expect(terminal.rows, first.rows);
    },
  );
}
