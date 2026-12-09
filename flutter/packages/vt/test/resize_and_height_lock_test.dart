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
  required double devicePixelRatio,
  required void Function(int cols, int rows, int pxW, int pxH) onResize,
  Size size = const Size(400, 300),
  bool lockMainBufferHeight = false,
  GlobalKey<VtTerminalViewState>? viewKey,
  ScrollController? scrollController,
  Listenable? repaint,
}) {
  return WidgetsApp(
    color: const Color(0xFF000000),
    builder: (context, _) => MediaQuery(
      data: MediaQuery.of(context).copyWith(devicePixelRatio: devicePixelRatio),
      child: Align(
        alignment: Alignment.topLeft,
        child: SizedBox(
          width: size.width,
          height: size.height,
          child: VtTerminalView(
            terminal,
            key: viewKey,
            scrollController: scrollController,
            readOnly: true,
            lockMainBufferHeight: lockMainBufferHeight,
            repaint: repaint,
            onResize: onResize,
          ),
        ),
      ),
    ),
  );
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
      print(
        'onResize DPR=2.0: cols=${at2.columns} rows=${at2.rows} '
        'pixelWidth=${at2.pixelWidth} pixelHeight=${at2.pixelHeight} '
        'cell=${cell2.width}x${cell2.height}',
      );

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
      print(
        'onResize DPR=3.0: cols=${at3.columns} rows=${at3.rows} '
        'pixelWidth=${at3.pixelWidth} pixelHeight=${at3.pixelHeight} '
        'cell=${cell3.width}x${cell3.height}',
      );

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
      print(
        'onResize DPR-only change (2.0 -> 3.0): '
        'before=${first.columns}x${first.rows} (${first.pixelWidth}x${first.pixelHeight}) '
        'after=${second.columns}x${second.rows} (${second.pixelWidth}x${second.pixelHeight})',
      );

      // Subsequent pump with nothing changed: must not re-emit.
      await tester.pump();
      expect(liveResizes.length, 2);
    },
  );

  testWidgets(
    'lockMainBufferHeight holds rows on main-buffer height shrink, syncs on width/growth/alt-screen',
    (tester) async {
      final resizes = <_ResizeEvent>[];
      final terminal = VtTerminal(cols: 80, rows: 24);
      final sizeNotifier = ValueNotifier<Size>(const Size(400, 300));
      final repaint = ValueNotifier<int>(0);
      addTearDown(() {
        sizeNotifier.dispose();
        repaint.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<Size>(
          valueListenable: sizeNotifier,
          builder: (_, size, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: 2.0,
            size: size,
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

      expect(resizes.length, 1);
      final initial = resizes.single;
      expect(terminal.rows, initial.rows);

      // Height-only shrink on main buffer: rows stay locked, no onResize emitted.
      sizeNotifier.value = const Size(400, 180);
      await tester.pump();
      expect(resizes.length, 1, reason: 'resizes=$resizes');
      expect(terminal.rows, initial.rows);

      // Height growth beyond locked height: syncs and emits onResize.
      sizeNotifier.value = const Size(400, 420);
      await tester.pump();
      expect(resizes.length, 2);
      expect(resizes.last.rows, greaterThan(initial.rows));
      final grownRows = resizes.last.rows;

      // Width change: syncs both width and actual height immediately.
      sizeNotifier.value = const Size(300, 220);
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
      sizeNotifier.value = const Size(300, 120);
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
      final scrollController = ScrollController();
      final sizeNotifier = ValueNotifier<Size>(initialSize);
      final repaint = ValueNotifier<int>(0);
      addTearDown(() {
        scrollController.dispose();
        sizeNotifier.dispose();
        repaint.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        ValueListenableBuilder<Size>(
          valueListenable: sizeNotifier,
          builder: (_, size, _) => _buildApp(
            terminal: terminal,
            devicePixelRatio: 2.0,
            size: size,
            lockMainBufferHeight: true,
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

      // Height-only shrink on main buffer: rows stay locked, scroll extent grows.
      sizeNotifier.value = shrunkSize;
      await tester.pump();
      expect(resizes.length, 1);
      expect(terminal.rows, lockedRows);

      final maxExtent = scrollController.position.maxScrollExtent;
      expect(maxExtent, greaterThan(0));

      // Scroll to the top of the scrollback / viewport first (offset 0) so we
      // verify that pre-scroll tapping the bottom strip maps to an upper row.
      scrollController.jumpTo(0);
      await tester.pump();
      final preScrollCell = viewKey.currentState!.localPositionToCell(
        Offset(1, shrunkSize.height - 1),
      );
      final preScrollText = _viewportRowText(terminal, preScrollCell.y);
      print(
        'pre-scroll (pixels=${scrollController.position.pixels}): '
        'bottom-strip tap -> cell=(${preScrollCell.x}, ${preScrollCell.y}) '
        'rowText="$preScrollText"',
      );
      expect(preScrollCell.y, lessThan(promptRow));
      expect(preScrollText, isNot(bottomPrompt));

      // Now jump to maxScrollExtent: the intra-viewport scroll must shift the
      // locked frame so the bottom prompt row is reachable in the bottom strip.
      scrollController.jumpTo(maxExtent);
      await tester.pump();
      final postScrollCell = viewKey.currentState!.localPositionToCell(
        Offset(1, shrunkSize.height - 1),
      );
      final postScrollText = _viewportRowText(terminal, postScrollCell.y);
      print(
        'post-scroll (pixels=${scrollController.position.pixels}, '
        'maxScrollExtent=$maxExtent, promptRow=$promptRow): '
        'bottom-strip tap -> cell=(${postScrollCell.x}, ${postScrollCell.y}) '
        'rowText="$postScrollText"',
      );
      expect(postScrollCell.y, promptRow);
      expect(postScrollText, bottomPrompt);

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

      print(
        'onWritePty round-trip: plain="$plainDecoded" '
        'bracketed=${jsonEncode(bracketedDecoded)} '
        'daReply=${jsonEncode(daReply)}',
      );
    },
  );
}
