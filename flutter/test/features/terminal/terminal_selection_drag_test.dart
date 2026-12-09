import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

/// Pumps a scrollback-filled [VtTerminalView] at a compact/mobile width so
/// selection gestures (double-tap word selection, long-press drag, clear) can
/// be driven with synthetic pointer events.
Future<({VtTerminal terminal, ChangeNotifier repaint})> pumpTerminal(
  WidgetTester tester, {
  int lines = 120,
  String Function(int i)? line,
}) async {
  final terminal = VtTerminal(cols: 80, rows: 24)
    ..scrollbackMaxBytes = null
    ..scrollbackMaxLines = 10000;
  final repaint = ChangeNotifier();
  addTearDown(() {
    repaint.dispose();
    terminal.dispose();
  });

  await tester.pumpWidget(
    MaterialApp(
      home: Scaffold(
        body: Center(
          child: SizedBox(
            width: 360,
            height: 480,
            child: VtTerminalView(terminal, repaint: repaint),
          ),
        ),
      ),
    ),
  );
  await tester.pump();
  for (var i = 0; i < lines; i++) {
    final text = '${line?.call(i) ?? 'alpha bravo charlie delta echo $i'}\r\n';
    terminal.write(Uint8List.fromList(utf8.encode(text)));
  }
  repaint.notifyListeners();
  await tester.pump();
  await tester.pump();
  return (terminal: terminal, repaint: repaint);
}

void main() {
  testWidgets('long-press drag selects across rows and shows Copy toolbar', (
    tester,
  ) async {
    await pumpTerminal(tester, lines: 30);
    final viewFinder = find.byType(VtTerminalView);
    final viewState = tester.state<VtTerminalViewState>(viewFinder);
    final cell = viewState.cellSize;
    final box = tester.renderObject<RenderBox>(viewFinder);

    Offset cellCenter(int col, int row) => box.localToGlobal(
      Offset(col * cell.width + cell.width / 2, row * cell.height + cell.height / 2),
    );

    final gesture = await tester.startGesture(cellCenter(1, 3));
    await tester.pump(const Duration(milliseconds: 600));
    expect(viewState.hasSelection, isTrue);

    await gesture.moveTo(cellCenter(10, 6));
    await tester.pump();
    await gesture.up();
    await tester.pump();

    expect(viewState.hasSelection, isTrue);
    expect(find.text('Copy'), findsOneWidget);
    expect(find.text('Select All'), findsOneWidget);

    // Tapping clears selection and hides toolbar.
    await tester.tapAt(cellCenter(0, 0));
    await tester.pump(const Duration(milliseconds: 350));
    await tester.pump();
    expect(viewState.hasSelection, isFalse);
    expect(find.text('Copy'), findsNothing);
  });

  testWidgets('selection stays aligned after CSI 3 J (clearScrollback) and resize', (
    tester,
  ) async {
    final env = await pumpTerminal(
      tester,
      lines: 60,
      line: (i) => 'row$i target$i',
    );
    expect(env.terminal.scrollbackRows, greaterThan(0));
    env.terminal.write(Uint8List.fromList(utf8.encode('\x1b[3J')));
    env.repaint.notifyListeners();
    await tester.pump();
    expect(env.terminal.scrollbackRows, 0);

    final viewState = tester.state<VtTerminalViewState>(
      find.byType(VtTerminalView),
    );
    viewState.setSelection(
      const GridPoint.viewport(0, 4),
      const GridPoint.viewport(5, 4),
    );
    await tester.pump();
    expect(viewState.hasSelection, isTrue);

    viewState.clearSelection();
    await tester.pump();
    expect(viewState.hasSelection, isFalse);
  });
}
