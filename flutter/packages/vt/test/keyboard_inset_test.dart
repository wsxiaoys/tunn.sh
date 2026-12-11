// ignore_for_file: avoid_print

import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

typedef _ResizeEvent = ({
  int columns,
  int rows,
  int pixelWidth,
  int pixelHeight,
});

void _write(VtTerminal terminal, String text) {
  terminal.write(Uint8List.fromList(utf8.encode(text)));
}

Widget _buildApp({
  required VtTerminal terminal,
  required void Function(int cols, int rows, int pxW, int pxH) onResize,
  required Size size,
  required double keyboardInset,
  required bool autoResize,
  required bool lockMainBufferHeight,
  GlobalKey<VtTerminalViewState>? viewKey,
  Listenable? repaint,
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
            repaint: repaint,
            onResize: onResize,
          ),
        ),
      ),
    ),
  );
}

void main() {
  testWidgets(
    'keyboardInset keeps PTY rows invariant when mounted with keyboard up and then dismissed',
    (tester) async {
      const paneWidth = 400.0;
      const fullHeight = 300.0;
      const keyboardHeight = 120.0;
      const shrunkHeight = fullHeight - keyboardHeight;

      // 1. Reference mount, keyboard down (H = 300, keyboardInset = 0).
      //    Record R_ref (18 rows at 13x16 test cell metrics; floor(300/16)=18,
      //    whereas uncompensated H'=180 yields floor(180/16)=11) and the
      //    measured cell size, then dispose the widget.
      final refTerminal = VtTerminal(cols: 80, rows: 24);
      final refViewKey = GlobalKey<VtTerminalViewState>();
      addTearDown(refTerminal.dispose);

      await tester.pumpWidget(
        _buildApp(
          terminal: refTerminal,
          size: const Size(paneWidth, fullHeight),
          keyboardInset: 0.0,
          autoResize: true,
          lockMainBufferHeight: true,
          viewKey: refViewKey,
          onResize: (_, _, _, _) {},
        ),
      );
      await tester.pump();

      final rRef = refTerminal.rows;
      final cellSize = refViewKey.currentState!.cellSize;
      expect((shrunkHeight / cellSize.height).floor(), lessThan(rRef));

      // Dispose the reference mount before mounting the test instance.
      await tester.pumpWidget(const SizedBox.shrink());
      await tester.pump();

      // 2. Mount with the keyboard already UP (H' = H - K = 180,
      //    keyboardInset = K = 120). _viewportSize starts null, so without
      //    inset compensation the view would latch the short row count.
      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: 80, rows: 24);
      final layoutNotifier = ValueNotifier<({double height, double inset})>((
        height: shrunkHeight,
        inset: keyboardHeight,
      ));
      addTearDown(() {
        layoutNotifier.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<({double height, double inset})>(
          valueListenable: layoutNotifier,
          builder: (_, layout, _) => _buildApp(
            terminal: terminal,
            size: Size(paneWidth, layout.height),
            keyboardInset: layout.inset,
            autoResize: true,
            lockMainBufferHeight: true,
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

      final initialResizeRows = resizes.map((e) => e.rows).toList();
      // Clear the expected initial-mount resize before asserting post-mount
      // invariance.
      resizes.clear();

      expect(terminal.rows, rRef);
      expect(resizes, isEmpty);

      // 3. Dismiss the keyboard (H = 300, keyboardInset = 0): rows must stay
      //    at R_ref and no onResize event may be emitted.
      layoutNotifier.value = (height: fullHeight, inset: 0.0);
      await tester.pump();

      final postDismissResizeRows = resizes.map((e) => e.rows).toList();
      print(
        'keyboardInset test: R_ref=$rRef '
        'cell=${cellSize.width}x${cellSize.height} '
        'H=$fullHeight H\'=$shrunkHeight K=$keyboardHeight '
        'initialResizeRows=$initialResizeRows '
        'postDismissResizeRows=$postDismissResizeRows '
        'finalRows=${terminal.rows}',
      );

      expect(terminal.rows, rRef);
      expect(resizes, isEmpty);
    },
  );

  testWidgets(
    'keyboardInset is not compensated on the alternate screen so shrink resizes immediately',
    (tester) async {
      const paneWidth = 400.0;
      const fullHeight = 300.0;
      const keyboardHeight = 120.0;
      const shrunkHeight = fullHeight - keyboardHeight;

      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: 80, rows: 24);
      final layoutNotifier = ValueNotifier<({double height, double inset})>((
        height: fullHeight,
        inset: 0.0,
      ));
      final repaint = ValueNotifier<int>(0);
      addTearDown(() {
        layoutNotifier.dispose();
        repaint.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<({double height, double inset})>(
          valueListenable: layoutNotifier,
          builder: (_, layout, _) => _buildApp(
            terminal: terminal,
            size: Size(paneWidth, layout.height),
            keyboardInset: layout.inset,
            autoResize: true,
            lockMainBufferHeight: true,
            repaint: repaint,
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

      final initialRows = terminal.rows;
      expect(resizes.length, 1);
      resizes.clear();

      // Switch to the alternate screen (e.g. vim/htop/tmux).
      _write(terminal, '\x1b[?1049h');
      repaint.value++;
      await tester.pump();
      expect(terminal.activeScreen, TerminalScreen.alternate);

      // Apply the shrunk pane height together with a non-zero keyboardInset.
      // Because the alt buffer does not lock height, the inset must NOT be
      // added back and the PTY must resize immediately to fewer rows.
      layoutNotifier.value = (height: shrunkHeight, inset: keyboardHeight);
      await tester.pump();

      final altResizeRows = resizes.map((e) => e.rows).toList();
      print(
        'keyboardInset alt-buffer test: initialRows=$initialRows '
        'H=$fullHeight H\'=$shrunkHeight K=$keyboardHeight '
        'altResizeRows=$altResizeRows '
        'finalRows=${terminal.rows}',
      );

      expect(resizes, isNotEmpty);
      expect(resizes.last.rows, lessThan(initialRows));
      expect(terminal.rows, resizes.last.rows);
      expect(terminal.rows, lessThan(initialRows));
    },
  );
}
