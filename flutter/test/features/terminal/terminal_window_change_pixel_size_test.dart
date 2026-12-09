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
  }) {
    return WidgetsApp(
      color: const Color(0xFF000000),
      builder: (context, _) => MediaQuery(
        data: MediaQuery.of(context).copyWith(
          devicePixelRatio: devicePixelRatio,
        ),
        child: Align(
          alignment: Alignment.topLeft,
          child: SizedBox(
            width: size.width,
            height: size.height,
            child: TerminalView(
              terminal,
              readOnly: true,
            ),
          ),
        ),
      ),
    );
  }

  Future<(_ResizeEvent, Size)> pumpAtDpr(
    WidgetTester tester,
    double devicePixelRatio,
  ) async {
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
      ),
    );
    await tester.pump();

    expect(resizes, isNotEmpty);
    final grid = tester.getSize(find.byType(TerminalView));
    return (resizes.first, grid);
  }

  testWidgets(
    'onResize reports whole-window physical pixels scaled by devicePixelRatio',
    (tester) async {
      final (at2, grid2) = await pumpAtDpr(tester, 2.0);

      expect(at2.pixelWidth, (grid2.width * 2.0).round());
      expect(at2.pixelHeight, (grid2.height * 2.0).round());
      expect(at2.pixelWidth, greaterThan(at2.columns));
      expect(at2.pixelHeight, greaterThan(at2.rows));

      final (at3, grid3) = await pumpAtDpr(tester, 3.0);

      expect(grid3, grid2);
      expect(at3.pixelWidth, (grid3.width * 3.0).round());
      expect(at3.pixelHeight, (grid3.height * 3.0).round());
      expect(at3.pixelWidth, greaterThan(at3.columns));
      expect(at3.pixelHeight, greaterThan(at3.rows));

      expect(at3.columns, at2.columns);
      expect(at3.rows, at2.rows);
      expect(at3.pixelWidth, greaterThan(at2.pixelWidth));
      expect(at3.pixelHeight, greaterThan(at2.pixelHeight));
    },
  );

  testWidgets(
    'updating MediaQuery devicePixelRatio re-emits scaled physical pixels with unchanged grid',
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

      await tester.pumpWidget(
        ValueListenableBuilder<double>(
          valueListenable: dprNotifier,
          builder: (_, dpr, _) => buildTerminalApp(
            terminal: terminal,
            devicePixelRatio: dpr,
          ),
        ),
      );
      await tester.pump();

      final grid = tester.getSize(find.byType(TerminalView));
      expect(resizes.length, 1);
      final first = resizes.single;
      expect(first.pixelWidth, (grid.width * 2.0).round());
      expect(first.pixelHeight, (grid.height * 2.0).round());

      dprNotifier.value = 3.0;
      await tester.pump();

      expect(resizes.length, 2);
      final second = resizes.last;
      expect(second.columns, first.columns);
      expect(second.rows, first.rows);
      expect(second.pixelWidth, (grid.width * 3.0).round());
      expect(second.pixelHeight, (grid.height * 3.0).round());
    },
  );
}
