import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';

typedef _ResizeEvent = ({
  int columns,
  int rows,
  int pixelWidth,
  int pixelHeight,
});

void main() {
  Widget buildTerminalApp({
    required Terminal terminal,
    required double devicePixelRatio,
    Size size = const Size(400, 300),
    EdgeInsets padding = EdgeInsets.zero,
    bool lockMainBufferHeight = false,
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
            child: TerminalView(
              terminal,
              readOnly: true,
              lockMainBufferHeight: lockMainBufferHeight,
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
    final terminal = Terminal()
      ..onResize = (columns, rows, pixelWidth, pixelHeight) {
        resizes.add((
          columns: columns,
          rows: rows,
          pixelWidth: pixelWidth,
          pixelHeight: pixelHeight,
        ));
      };
    addTearDown(terminal.resetParser);

    await tester.pumpWidget(
      buildTerminalApp(
        terminal: terminal,
        devicePixelRatio: devicePixelRatio,
        padding: padding,
      ),
    );
    await tester.pump();

    expect(resizes, isNotEmpty);
    final cellSize = tester
        .state<TerminalViewState>(find.byType(TerminalView))
        .renderTerminal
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
      final terminal = Terminal()
        ..onResize = (columns, rows, pixelWidth, pixelHeight) {
          resizes.add((
            columns: columns,
            rows: rows,
            pixelWidth: pixelWidth,
            pixelHeight: pixelHeight,
          ));
        };
      addTearDown(terminal.resetParser);

      final dprNotifier = ValueNotifier<double>(2.0);
      addTearDown(dprNotifier.dispose);
      final sizeNotifier = ValueNotifier<Size>(const Size(400, 300));
      addTearDown(sizeNotifier.dispose);

      await tester.pumpWidget(
        ValueListenableBuilder<double>(
          valueListenable: dprNotifier,
          builder: (_, dpr, _) => ValueListenableBuilder<Size>(
            valueListenable: sizeNotifier,
            builder: (_, size, _) => buildTerminalApp(
              terminal: terminal,
              devicePixelRatio: dpr,
              size: size,
              lockMainBufferHeight: true,
            ),
          ),
        ),
      );
      await tester.pump();

      final renderTerminal = tester
          .state<TerminalViewState>(find.byType(TerminalView))
          .renderTerminal;
      final cellSize = renderTerminal.cellSize;

      expect(resizes.length, 1);
      final first = resizes.single;
      expect(first.rows, greaterThanOrEqualTo(12));
      expect(first.pixelWidth, (first.columns * cellSize.width * 2.0).round());
      expect(first.pixelHeight, (first.rows * cellSize.height * 2.0).round());

      // Shrink visible height while lockMainBufferHeight is active: grid rows
      // must stay locked to the taller height.
      sizeNotifier.value = const Size(400, 180);
      await tester.pump();
      expect(resizes.length, 1);

      // Set a DECSTBM scroll region (1-based rows 3..10 -> 0-based 2..9).
      terminal.write('\x1b[3;10r');
      expect(terminal.buffer.marginTop, 2);
      expect(terminal.buffer.marginBottom, 9);

      // Repeated identical layout must not re-emit onResize.
      renderTerminal.markNeedsLayout();
      await tester.pump();
      expect(resizes.length, 1);

      // Pure DPR change must re-emit updated physical pixels while preserving
      // the locked grid height and the active DECSTBM scroll region.
      dprNotifier.value = 3.0;
      await tester.pump();

      expect(resizes.length, 2);
      final second = resizes.last;
      expect(second.columns, first.columns);
      expect(second.rows, first.rows);
      expect(second.pixelWidth, (first.columns * cellSize.width * 3.0).round());
      expect(second.pixelHeight, (first.rows * cellSize.height * 3.0).round());
      expect(terminal.buffer.marginTop, 2);
      expect(terminal.buffer.marginBottom, 9);

      // Repeat layout after DPR change with nothing changed must not re-emit.
      renderTerminal.markNeedsLayout();
      await tester.pump();
      expect(resizes.length, 2);
    },
  );
}
