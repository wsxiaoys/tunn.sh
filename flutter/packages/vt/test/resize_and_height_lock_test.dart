import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/rendering.dart';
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
  required double devicePixelRatio,
  required void Function(int cols, int rows, int pxW, int pxH) onResize,
  Size size = const Size(400, 300),
  bool autoResize = true,
  bool lockMainBufferHeight = false,
  double keyboardInset = 0.0,
  double? stableViewportHeight,
  EdgeInsets? padding,
  EdgeInsets mediaQueryPadding = EdgeInsets.zero,
  TerminalStyle? textStyle,
  GlobalKey<VtTerminalViewState>? viewKey,
  GlobalKey? repaintBoundaryKey,
  Size? repaintBoundarySize,
  ScrollController? scrollController,
  Listenable? repaint,
}) {
  Widget child = SizedBox(
    width: size.width,
    height: size.height,
    child: VtTerminalView(
      terminal,
      key: viewKey,
      scrollController: scrollController,
      readOnly: true,
      autoResize: autoResize,
      lockMainBufferHeight: lockMainBufferHeight,
      keyboardInset: keyboardInset,
      stableViewportHeight: stableViewportHeight,
      padding: padding,
      textStyle: textStyle ?? const TerminalStyle(),
      repaint: repaint,
      onResize: onResize,
    ),
  );
  if (repaintBoundarySize != null) {
    child = SizedBox(
      width: repaintBoundarySize.width,
      height: repaintBoundarySize.height,
      child: ColoredBox(
        color: const Color(0xFF000000),
        child: Align(alignment: Alignment.topLeft, child: child),
      ),
    );
  }
  if (repaintBoundaryKey != null) {
    child = RepaintBoundary(key: repaintBoundaryKey, child: child);
  }
  return WidgetsApp(
    color: const Color(0xFF000000),
    builder: (context, _) => MediaQuery(
      data: MediaQuery.of(context).copyWith(
        devicePixelRatio: devicePixelRatio,
        padding: mediaQueryPadding,
      ),
      child: Align(alignment: Alignment.topLeft, child: child),
    ),
  );
}

Future<({int width, int height, Uint8List rgba})> _captureBoundaryRgba(
  WidgetTester tester,
  GlobalKey boundaryKey,
) async {
  final boundary =
      boundaryKey.currentContext!.findRenderObject()! as RenderRepaintBoundary;
  final result = await tester.runAsync(() async {
    final image = await boundary.toImage();
    try {
      final byteData = await image.toByteData();
      return (
        width: image.width,
        height: image.height,
        rgba: byteData!.buffer.asUint8List(),
      );
    } finally {
      image.dispose();
    }
  });
  return result!;
}

({int litCells, int maxLitCol}) _measureLitCellsInBand({
  required ({int width, int height, Uint8List rgba}) image,
  required Size cellSize,
  required int cols,
  required int yStart,
  required int yEnd,
}) {
  var litCells = 0;
  var maxLitCol = -1;
  final clampedYStart = yStart.clamp(0, image.height);
  final clampedYEnd = yEnd.clamp(0, image.height);

  for (var col = 0; col < cols; col++) {
    final xStart = (col * cellSize.width).floor().clamp(0, image.width);
    final xEnd = ((col + 1) * cellSize.width).ceil().clamp(0, image.width);
    var cellLit = false;
    for (var y = clampedYStart; y < clampedYEnd && !cellLit; y++) {
      for (var x = xStart; x < xEnd; x++) {
        final i = (y * image.width + x) * 4;
        final r = image.rgba[i];
        final g = image.rgba[i + 1];
        final b = image.rgba[i + 2];
        if (r > 0x80 || g > 0x80 || b > 0x80) {
          cellLit = true;
          break;
        }
      }
    }
    if (cellLit) {
      litCells++;
      maxLitCol = col;
    }
  }
  return (litCells: litCells, maxLitCol: maxLitCol);
}

String _viewportRowText(VtTerminal terminal, int row) {
  final buffer = StringBuffer();
  for (var col = 0; col < terminal.cols; col++) {
    final ref = terminal.gridRef(GridPoint.viewport(col, row));
    if (ref == null) break;
    final text = ref.text;
    buffer.write(text.isEmpty ? ' ' : text);
  }
  return buffer.toString().trimRight();
}

void main() {
  testWidgets(
    'onResize reports whole-window physical pixels at DPR 2.0 and 3.0 and re-emits on live DPR change',
    (tester) async {
      final resizes2 = <_ResizeEvent>[];
      final term2 = VtTerminal(cols: 80, rows: 24);
      final key2 = GlobalKey<VtTerminalViewState>();
      addTearDown(term2.dispose);

      await tester.pumpWidget(
        _buildApp(
          terminal: term2,
          devicePixelRatio: 2.0,
          viewKey: key2,
          onResize: (c, r, pw, ph) => resizes2.add((
            columns: c,
            rows: r,
            pixelWidth: pw,
            pixelHeight: ph,
          )),
        ),
      );
      await tester.pump();

      expect(resizes2.length, 1);
      final at2 = resizes2.single;
      final cell2 = key2.currentState!.cellSize;
      expect(at2.pixelWidth, (at2.columns * cell2.width * 2.0).round());
      expect(at2.pixelHeight, (at2.rows * cell2.height * 2.0).round());
      expect(at2.pixelWidth, greaterThan(at2.columns));
      expect(at2.pixelHeight, greaterThan(at2.rows));

      final resizes3 = <_ResizeEvent>[];
      final term3 = VtTerminal(cols: 80, rows: 24);
      final key3 = GlobalKey<VtTerminalViewState>();
      addTearDown(term3.dispose);

      await tester.pumpWidget(
        _buildApp(
          terminal: term3,
          devicePixelRatio: 3.0,
          viewKey: key3,
          onResize: (c, r, pw, ph) => resizes3.add((
            columns: c,
            rows: r,
            pixelWidth: pw,
            pixelHeight: ph,
          )),
        ),
      );
      await tester.pump();

      expect(resizes3.length, 1);
      final at3 = resizes3.single;
      final cell3 = key3.currentState!.cellSize;
      expect(cell3, cell2);
      expect(at3.columns, at2.columns);
      expect(at3.rows, at2.rows);
      expect(at3.pixelWidth, (at3.columns * cell3.width * 3.0).round());
      expect(at3.pixelHeight, (at3.rows * cell3.height * 3.0).round());
      expect(at3.pixelWidth, greaterThan(at2.pixelWidth));
      expect(at3.pixelHeight, greaterThan(at2.pixelHeight));

      // Live DPR-only change with an unchanged grid must re-emit once, and
      // repeated identical layouts must not re-emit.
      final liveResizes = <_ResizeEvent>[];
      final liveTerm = VtTerminal(cols: 80, rows: 24);
      final liveKey = GlobalKey<VtTerminalViewState>();
      final dprNotifier = ValueNotifier<double>(2.0);
      addTearDown(() {
        dprNotifier.dispose();
        liveTerm.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<double>(
          valueListenable: dprNotifier,
          builder: (_, dpr, _) => _buildApp(
            terminal: liveTerm,
            devicePixelRatio: dpr,
            viewKey: liveKey,
            onResize: (c, r, pw, ph) => liveResizes.add((
              columns: c,
              rows: r,
              pixelWidth: pw,
              pixelHeight: ph,
            )),
          ),
        ),
      );
      await tester.pump();
      expect(liveResizes.length, 1);

      // Re-pump with nothing changed: must not re-emit.
      await tester.pump();
      expect(liveResizes.length, 1);

      // Pure DPR change (2.0 -> 3.0): must re-emit once with unchanged grid.
      dprNotifier.value = 3.0;
      await tester.pump();
      expect(liveResizes.length, 2);
      final first = liveResizes[0];
      final second = liveResizes[1];
      final liveCell = liveKey.currentState!.cellSize;
      expect(second.columns, first.columns);
      expect(second.rows, first.rows);
      expect(second.pixelWidth, (first.columns * liveCell.width * 3.0).round());
      expect(second.pixelHeight, (first.rows * liveCell.height * 3.0).round());

      // Subsequent pump with nothing changed: must not re-emit.
      await tester.pump();
      expect(liveResizes.length, 2);
    },
  );

  testWidgets(
    'lockMainBufferHeight holds rows on main-buffer inset-present height shrink, syncs on width/growth/alt-screen',
    (tester) async {
      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: 80, rows: 24);
      final layoutNotifier = ValueNotifier<({Size size, double keyboardInset})>(
        (size: const Size(400, 300), keyboardInset: 0.0),
      );
      final repaint = ValueNotifier<int>(0);
      addTearDown(() {
        layoutNotifier.dispose();
        repaint.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<({Size size, double keyboardInset})>(
          valueListenable: layoutNotifier,
          builder: (_, layout, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: 2.0,
            size: layout.size,
            lockMainBufferHeight: true,
            keyboardInset: layout.keyboardInset,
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

      expect(resizes.length, 1);
      final initial = resizes.single;
      expect(terminal.rows, initial.rows);

      // Height-only shrink on main buffer with an inset present (smaller than
      // the full shrink so the row latch itself is exercised): rows stay
      // locked, no onResize emitted.
      layoutNotifier.value = (size: const Size(400, 180), keyboardInset: 60.0);
      await tester.pump();
      expect(resizes.length, 1, reason: 'resizes=$resizes');
      expect(terminal.rows, initial.rows);

      // Height growth beyond locked height: syncs and emits onResize.
      layoutNotifier.value = (size: const Size(400, 420), keyboardInset: 0.0);
      await tester.pump();
      expect(resizes.length, 2);
      expect(resizes.last.rows, greaterThan(initial.rows));
      final grownRows = resizes.last.rows;

      // Width change: syncs both width and actual height immediately.
      layoutNotifier.value = (size: const Size(300, 220), keyboardInset: 0.0);
      await tester.pump();
      expect(resizes.length, 3);
      expect(resizes.last.columns, lessThan(initial.columns));
      expect(resizes.last.rows, lessThan(grownRows));

      // Switch to alternate screen (DEC 1049): height-only shrink syncs immediately.
      _write(terminal, '\x1b[?1049h');
      expect(terminal.activeScreen, TerminalScreen.alternate);
      repaint.value++;
      await tester.pump();

      final altBeforeRows = terminal.rows;
      layoutNotifier.value = (size: const Size(300, 120), keyboardInset: 100.0);
      await tester.pump();
      expect(resizes.length, 4);
      expect(resizes.last.rows, lessThan(altBeforeRows));
      expect(terminal.rows, resizes.last.rows);
    },
  );

  testWidgets(
    'lockMainBufferHeight intra-viewport scroll brings bottom prompt row into shrunk viewport',
    (tester) async {
      const initialSize = Size(400, 300);
      const shrunkSize = Size(400, 120);
      const bottomPrompt = 'PROMPT> ready-at-bottom';

      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: 80, rows: 24);
      final viewKey = GlobalKey<VtTerminalViewState>();
      final boundaryKey = GlobalKey();
      final scrollController = ScrollController();
      final layoutNotifier = ValueNotifier<({Size size, double keyboardInset})>(
        (size: initialSize, keyboardInset: 0.0),
      );
      final repaint = ValueNotifier<int>(0);
      addTearDown(() {
        scrollController.dispose();
        layoutNotifier.dispose();
        repaint.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<({Size size, double keyboardInset})>(
          valueListenable: layoutNotifier,
          builder: (_, layout, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: 2.0,
            size: layout.size,
            lockMainBufferHeight: true,
            keyboardInset: layout.keyboardInset,
            viewKey: viewKey,
            repaintBoundaryKey: boundaryKey,
            scrollController: scrollController,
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

      expect(resizes.length, 1);
      final lockedRows = terminal.rows;
      expect(lockedRows, greaterThan(10));

      // Write enough lines to create scrollback and fill the locked viewport
      // down to a distinct bottom prompt line.
      for (var i = 0; i < lockedRows + 12; i++) {
        _write(terminal, 'line-${i.toString().padLeft(2, '0')}\r\n');
      }
      _write(terminal, bottomPrompt);
      repaint.value++;
      await tester.pump();

      final promptRow = terminal.cursorY;
      expect(_viewportRowText(terminal, promptRow), bottomPrompt);

      // Height-only shrink on main buffer with soft keyboard inset present:
      // rows stay locked, scroll extent grows.
      layoutNotifier.value = (
        size: shrunkSize,
        keyboardInset: initialSize.height - shrunkSize.height,
      );
      await tester.pump();
      expect(resizes.length, 1);
      expect(terminal.rows, lockedRows);

      final maxExtent = scrollController.position.maxScrollExtent;
      expect(maxExtent, greaterThan(0));

      final cellSize = viewKey.currentState!.cellSize;
      final bottomBandStart = (shrunkSize.height - cellSize.height).floor();
      final bottomBandEnd = shrunkSize.height.floor();

      // Scroll to the top of the scrollback / viewport first (offset 0) so we
      // verify that pre-scroll tapping the bottom strip maps to an upper row
      // and the rendered bottom band shows only a short `line-NN` row.
      scrollController.jumpTo(0);
      await tester.pump();
      final preScrollCell = viewKey.currentState!.localPositionToCell(
        Offset(1, shrunkSize.height - 1),
      );
      final preScrollText = _viewportRowText(terminal, preScrollCell.y);
      final preScrollImg = await _captureBoundaryRgba(tester, boundaryKey);
      final preScrollBand = _measureLitCellsInBand(
        image: preScrollImg,
        cellSize: cellSize,
        cols: terminal.cols,
        yStart: bottomBandStart,
        yEnd: bottomBandEnd,
      );
      expect(preScrollCell.y, lessThan(promptRow));
      expect(preScrollText, isNot(bottomPrompt));
      expect(preScrollBand.litCells, lessThanOrEqualTo(10));
      expect(preScrollBand.maxLitCol, lessThan(15));

      // Now jump to maxScrollExtent: the intra-viewport scroll must shift the
      // locked frame so the bottom prompt row is reachable in the bottom strip
      // AND painted into the bottom band of the shrunk box.
      scrollController.jumpTo(maxExtent);
      await tester.pump();
      final postScrollCell = viewKey.currentState!.localPositionToCell(
        Offset(1, shrunkSize.height - 1),
      );
      final postScrollText = _viewportRowText(terminal, postScrollCell.y);
      final postScrollImg = await _captureBoundaryRgba(tester, boundaryKey);
      final postScrollBand = _measureLitCellsInBand(
        image: postScrollImg,
        cellSize: cellSize,
        cols: terminal.cols,
        yStart: bottomBandStart,
        yEnd: bottomBandEnd,
      );
      expect(postScrollCell.y, promptRow);
      expect(postScrollText, bottomPrompt);
      expect(postScrollBand.litCells, greaterThanOrEqualTo(20));
      expect(postScrollBand.maxLitCol, greaterThanOrEqualTo(22));

      // Control case: with lockMainBufferHeight: false, height-only shrink
      // still resizes terminal.rows as before.
      final unlockedResizes = <_ResizeEvent>[];
      final unlockedTerm = VtTerminal(cols: 80, rows: 24);
      final unlockedSize = ValueNotifier<Size>(initialSize);
      addTearDown(() {
        unlockedSize.dispose();
        unlockedTerm.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<Size>(
          valueListenable: unlockedSize,
          builder: (_, size, _) => _buildApp(
            terminal: unlockedTerm,
            devicePixelRatio: 2.0,
            size: size,
            onResize: (c, r, pw, ph) => unlockedResizes.add((
              columns: c,
              rows: r,
              pixelWidth: pw,
              pixelHeight: ph,
            )),
          ),
        ),
      );
      await tester.pump();
      final unlockedInitialRows = unlockedTerm.rows;

      unlockedSize.value = shrunkSize;
      await tester.pump();
      expect(unlockedResizes.length, 2);
      expect(unlockedTerm.rows, lessThan(unlockedInitialRows));
    },
  );

  testWidgets(
    'lockMainBufferHeight clips overflow below shrunk viewport when intraScrollY is zero',
    (tester) async {
      const parentSize = Size(400, 300);
      const shrunkSize = Size(400, 120);

      final terminal = VtTerminal(cols: 80, rows: 24);
      final boundaryKey = GlobalKey();
      final scrollController = ScrollController();
      final layoutNotifier = ValueNotifier<({Size size, double keyboardInset})>(
        (size: parentSize, keyboardInset: 0.0),
      );
      final repaint = ValueNotifier<int>(0);
      addTearDown(() {
        scrollController.dispose();
        layoutNotifier.dispose();
        repaint.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<({Size size, double keyboardInset})>(
          valueListenable: layoutNotifier,
          builder: (_, layout, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: 2.0,
            size: layout.size,
            lockMainBufferHeight: true,
            keyboardInset: layout.keyboardInset,
            repaintBoundaryKey: boundaryKey,
            repaintBoundarySize: parentSize,
            scrollController: scrollController,
            repaint: repaint,
            onResize: (_, _, _, _) {},
          ),
        ),
      );
      await tester.pump();

      final lockedRows = terminal.rows;
      for (var i = 0; i < lockedRows + 12; i++) {
        _write(terminal, 'line-${i.toString().padLeft(2, '0')}\r\n');
      }
      _write(terminal, 'PROMPT> ready-at-bottom');
      repaint.value++;
      await tester.pump();

      // Shrink the locked child to 120px inside the 300px parent with an inset
      // present and jump to offset 0 so intraScrollY == 0 while the locked
      // frame overflows.
      layoutNotifier.value = (
        size: shrunkSize,
        keyboardInset: parentSize.height - shrunkSize.height,
      );
      await tester.pump();
      expect(terminal.rows, lockedRows);

      scrollController.jumpTo(0);
      await tester.pump();

      final img = await _captureBoundaryRgba(tester, boundaryKey);
      expect(img.width, parentSize.width.toInt());
      expect(img.height, parentSize.height.toInt());

      var inkInside = 0;
      for (var y = 0; y < shrunkSize.height.toInt(); y++) {
        for (var x = 0; x < img.width; x++) {
          final i = (y * img.width + x) * 4;
          if (img.rgba[i] > 0x80 ||
              img.rgba[i + 1] > 0x80 ||
              img.rgba[i + 2] > 0x80) {
            inkInside++;
          }
        }
      }
      expect(inkInside, greaterThan(0));

      var nonBlackBelow = 0;
      for (var y = shrunkSize.height.toInt(); y < img.height; y++) {
        for (var x = 0; x < img.width; x++) {
          final i = (y * img.width + x) * 4;
          if (img.rgba[i] != 0 ||
              img.rgba[i + 1] != 0 ||
              img.rgba[i + 2] != 0) {
            nonBlackBelow++;
          }
        }
      }
      expect(nonBlackBelow, 0);
    },
  );

  test(
    'onWritePty round-trip via vt.dart re-exports delivers VtKeyboard.paste and DA query reply',
    () {
      final ptyWrites = <Uint8List>[];
      final terminal = VtTerminal(cols: 80, rows: 24)
        ..onWritePty = (bytes) => ptyWrites.add(Uint8List.fromList(bytes));
      final keyboard = VtKeyboard(terminal);

      addTearDown(() {
        keyboard.dispose();
        terminal.dispose();
      });

      // Verify other required re-exported symbols compile through package:vt/vt.dart.
      const sampleColor = RgbColor(10, 20, 30);
      expect(sampleColor.r, 10);
      expect(terminal.activeScreen, TerminalScreen.primary);
      expect(terminal.isModeEnabled(TerminalMode.cursorVisible), isTrue);
      expect(terminal.gridRef(const GridPoint.viewport(0, 0)), isNotNull);

      // 1. Plain paste via VtKeyboard.paste -> arrives via onWritePty.
      final plainResult = keyboard.paste('hello vt');
      expect(plainResult, PasteResult.pasted);
      expect(ptyWrites.length, 1);
      final plainDecoded = utf8.decode(ptyWrites.last);
      expect(plainDecoded, 'hello vt');

      // 2. Bracketed paste (DEC 2004) -> framed bytes arrive via onWritePty.
      _write(terminal, '\x1b[?2004h');
      expect(terminal.isModeEnabled(TerminalMode.bracketedPaste), isTrue);
      final bracketedResult = keyboard.paste('line1\nline2');
      expect(bracketedResult, PasteResult.pasted);
      expect(ptyWrites.length, 2);
      final bracketedDecoded = utf8.decode(ptyWrites.last);
      expect(bracketedDecoded, '\x1b[200~line1\nline2\x1b[201~');

      // 3. DA1 query (\x1b[c) -> device-attributes reply arrives via onWritePty.
      _write(terminal, '\x1b[c');
      expect(ptyWrites.length, 3);
      final daReply = utf8.decode(ptyWrites.last);
      expect(daReply, startsWith('\x1b[?'));
      expect(daReply, endsWith('c'));
    },
  );

  for (final autoResize in const [false, true]) {
    testWidgets(
      'non-keyboard pane height shrink reflows rows with autoResize $autoResize '
      'while keeping ${autoResize ? 'columns unchanged' : 'locked columns'}',
      (tester) async {
        const initialSize = Size(858, 650);
        const shrunkSize = Size(858, 215);
        final initialTerminalCols = autoResize ? 80 : 120;

        final resizes = <_ResizeEvent>[];
        final terminal = VtTerminal(cols: initialTerminalCols, rows: 24);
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
              devicePixelRatio: 2.0,
              size: size,
              autoResize: autoResize,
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
        if (autoResize) {
          expect(resizes.length, 1);
        }
        final initialCols = terminal.cols;
        final initialRows = terminal.rows;
        if (!autoResize) {
          expect(initialCols, initialTerminalCols);
        }
        expect(initialRows * cellSize.height, greaterThan(shrunkSize.height));
        resizes.clear();

        // Non-keyboard height shrink (keyboardInset == 0, e.g. rotation to landscape).
        sizeNotifier.value = shrunkSize;
        await tester.pump();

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
          devicePixelRatio: 2.0,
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
            devicePixelRatio: 2.0,
            size: Size(paneWidth, layout.height),
            keyboardInset: layout.inset,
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

      // Clear the expected initial-mount resize before asserting post-mount
      // invariance.
      resizes.clear();

      expect(terminal.rows, rRef);
      expect(resizes, isEmpty);

      // 3. Dismiss the keyboard (H = 300, keyboardInset = 0): rows must stay
      //    at R_ref and no onResize event may be emitted.
      layoutNotifier.value = (height: fullHeight, inset: 0.0);
      await tester.pump();

      expect(terminal.rows, rRef);
      expect(resizes, isEmpty);
    },
  );

  for (final autoResize in const [false, true]) {
    testWidgets(
      'stableViewportHeight locks primary-screen rows across transient bottom chrome '
      'shrinks and keeps intraScrollY/stickToBottom working (autoResize: $autoResize)',
      (tester) async {
        const restingHeight = 360.0;
        const padding = EdgeInsets.fromLTRB(0, 6, 0, 4);
        const bottomPrompt = 'PROMPT> stable-height-bottom';

        final resizes = <_ResizeEvent>[];
        final terminal = VtTerminal(cols: autoResize ? 80 : 120, rows: 24);
        final viewKey = GlobalKey<VtTerminalViewState>();
        final scrollController = ScrollController();
        final heightNotifier = ValueNotifier<double>(restingHeight);
        final repaint = ValueNotifier<int>(0);
        addTearDown(() {
          scrollController.dispose();
          heightNotifier.dispose();
          repaint.dispose();
          terminal.dispose();
        });

        await tester.pumpWidget(
          ValueListenableBuilder<double>(
            valueListenable: heightNotifier,
            builder: (_, height, _) => _buildApp(
              terminal: terminal,
              devicePixelRatio: 2.0,
              size: Size(400, height),
              autoResize: autoResize,
              lockMainBufferHeight: true,
              stableViewportHeight: restingHeight,
              padding: padding,
              viewKey: viewKey,
              scrollController: scrollController,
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

        final lockedRows = terminal.rows;
        final lockedCols = terminal.cols;
        expect(lockedRows, greaterThan(12));
        resizes.clear();

        // Populate scrollback and a recognizable prompt at the bottom row.
        for (var i = 0; i < lockedRows + 10; i++) {
          _write(terminal, 'row-${i.toString().padLeft(2, '0')}\r\n');
        }
        _write(terminal, bottomPrompt);
        repaint.value++;
        await tester.pump();

        final promptRow = terminal.cursorY;
        expect(_viewportRowText(terminal, promptRow), bottomPrompt);
        expect(viewKey.currentState!.isStickingToBottom, isTrue);

        // Simulate compose bar ON (1 line), multi-line compose growth (2..4 lines),
        // 2-row key drawer expansion, and collapsing back to resting height.
        for (final h in const [
          300.0,
          260.0,
          220.0,
          174.0,
          260.0,
          300.0,
          restingHeight,
        ]) {
          heightNotifier.value = h;
          await tester.pump();

          expect(resizes, isEmpty, reason: 'unexpected resize at height=$h');
          expect(terminal.rows, lockedRows);
          expect(terminal.cols, lockedCols);
          expect(viewKey.currentState!.isStickingToBottom, isTrue);
          expect(
            scrollController.offset,
            closeTo(scrollController.position.maxScrollExtent, 0.5),
          );

          final innerHeight = h - padding.vertical;
          final bottomCell = viewKey.currentState!.localPositionToCell(
            Offset(1, innerHeight - 1),
          );
          expect(bottomCell.y, promptRow);
          expect(_viewportRowText(terminal, bottomCell.y), bottomPrompt);
        }
      },
    );
  }

  testWidgets(
    'stableViewportHeight keeps rows invariant when mounted with transient chrome open and then closed',
    (tester) async {
      const restingHeight = 360.0;
      const shrunkHeight = 250.0;
      const padding = EdgeInsets.fromLTRB(0, 6, 0, 4);

      final refTerminal = VtTerminal(cols: 80, rows: 24);
      addTearDown(refTerminal.dispose);
      await tester.pumpWidget(
        _buildApp(
          terminal: refTerminal,
          devicePixelRatio: 2.0,
          size: const Size(400, restingHeight),
          lockMainBufferHeight: true,
          stableViewportHeight: restingHeight,
          padding: padding,
          onResize: (_, _, _, _) {},
        ),
      );
      await tester.pump();
      final rRef = refTerminal.rows;
      await tester.pumpWidget(const SizedBox.shrink());
      await tester.pump();

      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: 80, rows: 24);
      final heightNotifier = ValueNotifier<double>(shrunkHeight);
      addTearDown(() {
        heightNotifier.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<double>(
          valueListenable: heightNotifier,
          builder: (_, height, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: 2.0,
            size: Size(400, height),
            lockMainBufferHeight: true,
            stableViewportHeight: restingHeight,
            padding: padding,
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
      resizes.clear();
      expect(terminal.rows, rRef);

      heightNotifier.value = restingHeight;
      await tester.pump();
      expect(terminal.rows, rRef);
      expect(resizes, isEmpty);
    },
  );

  for (final autoResize in const [false, true]) {
    testWidgets(
      'changing stableViewportHeight alongside widget height reflows rows '
      '(including while transient chrome is open, autoResize: $autoResize)',
      (tester) async {
        const padding = EdgeInsets.fromLTRB(0, 6, 0, 4);
        final resizes = <_ResizeEvent>[];
        final terminal = VtTerminal(cols: autoResize ? 80 : 120, rows: 24);
        final layoutNotifier =
            ValueNotifier<({double height, double stableHeight})>((
              height: 650.0,
              stableHeight: 650.0,
            ));
        addTearDown(() {
          layoutNotifier.dispose();
          terminal.dispose();
        });

        await tester.pumpWidget(
          ValueListenableBuilder<({double height, double stableHeight})>(
            valueListenable: layoutNotifier,
            builder: (_, layout, _) => _buildApp(
              terminal: terminal,
              devicePixelRatio: 2.0,
              size: Size(858, layout.height),
              autoResize: autoResize,
              lockMainBufferHeight: true,
              stableViewportHeight: layout.stableHeight,
              padding: padding,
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

        final portraitRows = terminal.rows;
        final initialCols = terminal.cols;
        resizes.clear();

        // Landscape rotation with no transient chrome open: rows reflow.
        layoutNotifier.value = (height: 260.0, stableHeight: 260.0);
        await tester.pump();
        expect(resizes.length, 1);
        expect(resizes.single.columns, initialCols);
        expect(terminal.rows, lessThan(portraitRows));
        final landscapeRows = terminal.rows;

        // Open compose bar in landscape: rows stay locked at landscapeRows.
        layoutNotifier.value = (height: 190.0, stableHeight: 260.0);
        await tester.pump();
        expect(resizes.length, 1);
        expect(terminal.rows, landscapeRows);

        // Rotate back to portrait while compose bar remains open: rows grow to portraitRows.
        layoutNotifier.value = (height: 580.0, stableHeight: 650.0);
        await tester.pump();
        expect(resizes.length, 2);
        expect(terminal.rows, portraitRows);

        // Rotate to landscape while compose bar remains open: rows shrink to landscapeRows.
        layoutNotifier.value = (height: 190.0, stableHeight: 260.0);
        await tester.pump();
        expect(resizes.length, 3);
        expect(terminal.rows, landscapeRows);
      },
    );

    testWidgets(
      'alternate screen reflows rows across transient chrome shrink even with stableViewportHeight '
      '(autoResize: $autoResize)',
      (tester) async {
        final resizes = <_ResizeEvent>[];
        final terminal = VtTerminal(cols: autoResize ? 80 : 120, rows: 24);
        final heightNotifier = ValueNotifier<double>(360.0);
        final repaint = ValueNotifier<int>(0);
        addTearDown(() {
          heightNotifier.dispose();
          repaint.dispose();
          terminal.dispose();
        });

        await tester.pumpWidget(
          ValueListenableBuilder<double>(
            valueListenable: heightNotifier,
            builder: (_, height, _) => _buildApp(
              terminal: terminal,
              devicePixelRatio: 2.0,
              size: Size(400, height),
              autoResize: autoResize,
              lockMainBufferHeight: true,
              stableViewportHeight: 360.0,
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

        _write(terminal, '\x1b[?1049h');
        expect(terminal.activeScreen, TerminalScreen.alternate);
        repaint.value++;
        await tester.pump();

        final altInitialRows = terminal.rows;
        final initialCols = terminal.cols;
        resizes.clear();

        // Compose bar shrinks visible height while stableViewportHeight stays at 360.
        heightNotifier.value = 240.0;
        await tester.pump();

        expect(resizes.length, 1);
        expect(resizes.single.columns, initialCols);
        expect(terminal.rows, lessThan(altInitialRows));
        expect(resizes.single.rows, terminal.rows);
      },
    );
  }

  testWidgets(
    'vertical MediaQuery padding does not skew pixelHeight relative to rows',
    (tester) async {
      const boxSize = Size(400, 300);
      const verticalPadding = EdgeInsets.only(top: 59, bottom: 34);
      const dpr = 3.0;

      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: 80, rows: 24);
      final viewKey = GlobalKey<VtTerminalViewState>();
      addTearDown(terminal.dispose);

      await tester.pumpWidget(
        _buildApp(
          terminal: terminal,
          devicePixelRatio: dpr,
          mediaQueryPadding: verticalPadding,
          viewKey: viewKey,
          onResize: (c, r, pw, ph) => resizes.add((
            columns: c,
            rows: r,
            pixelWidth: pw,
            pixelHeight: ph,
          )),
        ),
      );
      await tester.pump();

      expect(resizes, isNotEmpty);
      final event = resizes.first;
      final cellSize = viewKey.currentState!.cellSize;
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
    'updating MediaQuery devicePixelRatio re-emits scaled physical pixels while preserving lockMainBufferHeight',
    (tester) async {
      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: 80, rows: 24);
      final viewKey = GlobalKey<VtTerminalViewState>();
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
          builder: (_, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: dprNotifier.value,
            size: sizeNotifier.value,
            lockMainBufferHeight: true,
            keyboardInset: keyboardInsetNotifier.value,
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
      final first = resizes.single;
      expect(first.rows, greaterThanOrEqualTo(12));
      expect(first.pixelWidth, (first.columns * cellSize.width * 2.0).round());
      expect(first.pixelHeight, (first.rows * cellSize.height * 2.0).round());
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

  testWidgets(
    'lockMainBufferHeight: sparse main buffer does not scroll past content into trailing blank rows on keyboard shrink',
    (tester) async {
      final terminal = VtTerminal(cols: 80, rows: 24);
      final scrollController = ScrollController();
      final repaint = ValueNotifier<int>(0);
      final layoutNotifier = ValueNotifier<({Size size, double keyboardInset})>(
        (size: const Size(390, 600), keyboardInset: 0.0),
      );
      addTearDown(() {
        scrollController.dispose();
        repaint.dispose();
        layoutNotifier.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<({Size size, double keyboardInset})>(
          valueListenable: layoutNotifier,
          builder: (_, layout, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: 2.0,
            size: layout.size,
            lockMainBufferHeight: true,
            keyboardInset: layout.keyboardInset,
            scrollController: scrollController,
            repaint: repaint,
            onResize: (_, _, _, _) {},
          ),
        ),
      );
      await tester.pump();

      for (var i = 0; i < 4; i++) {
        _write(terminal, 'prompt $i\r\n');
      }
      repaint.value++;
      await tester.pump();
      final fullRows = terminal.rows;
      expect(fullRows, greaterThan(15));

      layoutNotifier.value = (size: const Size(390, 260), keyboardInset: 340.0);
      await tester.pump();
      expect(terminal.rows, fullRows);
      expect(scrollController.offset, 0.0);
      expect(scrollController.position.maxScrollExtent, 0.0);
    },
  );

  testWidgets(
    'lockMainBufferHeight: increasing textStyle line height with unchanged cols still shrinks rows',
    (tester) async {
      final terminal = VtTerminal(cols: 80, rows: 24);
      final lineHeightNotifier = ValueNotifier<double>(1.0);
      addTearDown(() {
        lineHeightNotifier.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<double>(
          valueListenable: lineHeightNotifier,
          builder: (_, lineHeight, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: 2.0,
            size: const Size(390, 600),
            lockMainBufferHeight: true,
            textStyle: TerminalStyle(fontSize: 13, height: lineHeight),
            onResize: (_, _, _, _) {},
          ),
        ),
      );
      await tester.pump();

      final initialCols = terminal.cols;
      final initialRows = terminal.rows;

      lineHeightNotifier.value = 2.0;
      await tester.pump();
      expect(terminal.cols, initialCols);
      expect(terminal.rows, lessThan(initialRows));
    },
  );

  testWidgets(
    'lockMainBufferHeight: scrollback with cleared viewport stays reachable without scrolling into blank trailing rows',
    (tester) async {
      final terminal = VtTerminal(cols: 80, rows: 24)
        ..scrollbackMaxBytes = null
        ..scrollbackMaxLines = 10000;
      final scrollController = ScrollController();
      final viewKey = GlobalKey<VtTerminalViewState>();
      final repaint = ValueNotifier<int>(0);
      final layoutNotifier = ValueNotifier<({Size size, double keyboardInset})>(
        (size: const Size(390, 600), keyboardInset: 0.0),
      );
      addTearDown(() {
        scrollController.dispose();
        repaint.dispose();
        layoutNotifier.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<({Size size, double keyboardInset})>(
          valueListenable: layoutNotifier,
          builder: (_, layout, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: 2.0,
            size: layout.size,
            lockMainBufferHeight: true,
            keyboardInset: layout.keyboardInset,
            viewKey: viewKey,
            scrollController: scrollController,
            repaint: repaint,
            onResize: (_, _, _, _) {},
          ),
        ),
      );
      await tester.pump();

      final buf = StringBuffer();
      for (var i = 0; i < 100; i++) {
        buf.write('hist $i\r\n');
      }
      buf.write('\x1b[2J\x1b[Hprompt> ');
      _write(terminal, buf.toString());
      repaint.value++;
      await tester.pump();

      final fullRows = terminal.rows;
      expect(terminal.scrollbackRows, greaterThan(0));

      layoutNotifier.value = (size: const Size(390, 300), keyboardInset: 300.0);
      await tester.pump();
      expect(terminal.rows, fullRows);
      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
      final cellHeight = viewKey.currentState!.cellSize.height;
      final fullTerminalExtent = terminal.totalRows * cellHeight - 300;
      expect(
        scrollController.position.maxScrollExtent,
        lessThan(fullTerminalExtent - cellHeight),
      );
    },
  );

  testWidgets(
    'lockMainBufferHeight: fresh non-const TerminalStyle on keyboard rebuild keeps rows locked while fontSize change resizes',
    (tester) async {
      final resizes = <(int, int)>[];
      final terminal = VtTerminal(cols: 80, rows: 24)
        ..scrollbackMaxBytes = null
        ..scrollbackMaxLines = 10000;
      final scrollController = ScrollController();
      final repaint = ValueNotifier<int>(0);
      final heightNotifier = ValueNotifier<double>(600.0);
      final insetNotifier = ValueNotifier<double>(0.0);
      final fontSizeNotifier = ValueNotifier<double>(13.0);
      addTearDown(() {
        scrollController.dispose();
        repaint.dispose();
        heightNotifier.dispose();
        insetNotifier.dispose();
        fontSizeNotifier.dispose();
        terminal.dispose();
      });

      final buf = StringBuffer();
      for (var i = 0; i < 120; i++) {
        buf.write('line $i\r\n');
      }
      _write(terminal, buf.toString());

      await tester.pumpWidget(
        ListenableBuilder(
          listenable: Listenable.merge([
            heightNotifier,
            insetNotifier,
            fontSizeNotifier,
          ]),
          builder: (_, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: 2.0,
            size: Size(390, heightNotifier.value),
            lockMainBufferHeight: true,
            keyboardInset: insetNotifier.value,
            scrollController: scrollController,
            repaint: repaint,
            // Intentionally non-const to mirror TerminalSurface.build().
            textStyle: TerminalStyle(fontSize: fontSizeNotifier.value),
            onResize: (w, h, _, _) => resizes.add((w, h)),
          ),
        ),
      );
      await tester.pump();

      expect(resizes.length, 1);
      final (initialCols, initialRows) = resizes.single;

      for (final h in [520.0, 420.0, 320.0, 260.0, 320.0, 420.0, 520.0, 600.0]) {
        heightNotifier.value = h;
        insetNotifier.value = 600.0 - h;
        await tester.pump();
        expect(resizes, [(initialCols, initialRows)]);
        expect(terminal.rows, initialRows);
        expect(
          scrollController.offset,
          closeTo(scrollController.position.maxScrollExtent, 0.5),
        );
      }

      fontSizeNotifier.value = 16.0;
      await tester.pump();
      expect(resizes.length, 2);
      expect(terminal.cols, lessThan(initialCols));
      expect(terminal.rows, lessThan(initialRows));
    },
  );

  testWidgets(
    'lockMainBufferHeight: entering alt buffer while keyboard is up resizes immediately, exiting stays shrunk, and width change syncs',
    (tester) async {
      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: 80, rows: 24);
      final scrollController = ScrollController();
      final layoutNotifier = ValueNotifier<({Size size, double keyboardInset})>(
        (size: const Size(390, 600), keyboardInset: 0.0),
      );
      final repaint = ValueNotifier<int>(0);
      addTearDown(() {
        scrollController.dispose();
        layoutNotifier.dispose();
        repaint.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<({Size size, double keyboardInset})>(
          valueListenable: layoutNotifier,
          builder: (_, layout, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: 2.0,
            size: layout.size,
            lockMainBufferHeight: true,
            keyboardInset: layout.keyboardInset,
            scrollController: scrollController,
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

      expect(resizes.length, 1);
      final initial = resizes.single;

      // Shrink height in main buffer -> locked, no resize.
      layoutNotifier.value = (size: const Size(390, 300), keyboardInset: 100.0);
      await tester.pump();
      expect(resizes.length, 1);

      // Entering alt buffer while keyboard is up (with no subsequent layout
      // change) -> immediately syncs to shrunk rows.
      _write(terminal, '\x1b[?1049h');
      repaint.value++;
      await tester.pump();
      expect(resizes.length, 2);
      expect(resizes.last.columns, initial.columns);
      expect(resizes.last.rows, lessThan(initial.rows));

      // Exiting alt buffer while keyboard is still up stays at shrunk rows;
      // dismissing keyboard afterwards restores full rows.
      _write(terminal, '\x1b[?1049l');
      repaint.value++;
      await tester.pump();
      expect(terminal.rows, lessThan(initial.rows));

      layoutNotifier.value = (size: const Size(390, 600), keyboardInset: 0.0);
      await tester.pump();
      expect(terminal.rows, initial.rows);

      // Width change (e.g. rotation) while shrunk -> syncs both width and height.
      layoutNotifier.value = (size: const Size(520, 300), keyboardInset: 0.0);
      await tester.pump();
      expect(terminal.cols, greaterThan(initial.columns));
      expect(terminal.rows, lessThan(initial.rows));
    },
  );
}
