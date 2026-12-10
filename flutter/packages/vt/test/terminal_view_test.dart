// ignore_for_file: avoid_print

import 'dart:convert';
import 'dart:io';
import 'dart:ui' as ui;

import 'package:flutter/rendering.dart';
import 'package:flutter/services.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

String _hex(Uint8List bytes) =>
    bytes.map((b) => b.toRadixString(16).padLeft(2, '0')).join(' ');

void _write(VtTerminal terminal, String text) {
  terminal.write(Uint8List.fromList(utf8.encode(text)));
}

Widget _wrap(Widget child, {Size size = const Size(640, 320)}) {
  return Directionality(
    textDirection: TextDirection.ltr,
    child: Center(
      child: SizedBox(
        width: size.width,
        height: size.height,
        child: child,
      ),
    ),
  );
}

const _candidateMonospaceFonts = <String>[
  '/usr/share/fonts/truetype/dejavu/DejaVuSansMono.ttf',
  '/usr/share/fonts/TTF/DejaVuSansMono.ttf',
  '/usr/share/fonts/dejavu-sans-mono-fonts/DejaVuSansMono.ttf',
  '/usr/share/fonts/truetype/liberation/LiberationMono-Regular.ttf',
  '/System/Library/Fonts/SFNSMono.ttf',
  '/System/Library/Fonts/Monaco.ttf',
  '/System/Library/Fonts/Supplemental/Courier New.ttf',
  '/Library/Fonts/DejaVuSansMono.ttf',
  r'C:\Windows\Fonts\consola.ttf',
];

File? _findMonospaceFont() {
  for (final path in _candidateMonospaceFonts) {
    final file = File(path);
    if (file.existsSync()) {
      return file;
    }
  }
  return null;
}

void main() {
  testWidgets(
    'encodes key events through VtKeyboard/VtKeyEventMapper and routes paste',
    (tester) async {
      final ptyWrites = <Uint8List>[];
      final terminal = VtTerminal(cols: 40, rows: 10)
        ..onWritePty = (bytes) => ptyWrites.add(Uint8List.fromList(bytes));
      final focusNode = FocusNode();
      final viewKey = GlobalKey<VtTerminalViewState>();
      final emitted = <Uint8List>[];

      addTearDown(() {
        focusNode.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        _wrap(
          VtTerminalView(
            terminal,
            key: viewKey,
            focusNode: focusNode,
            autofocus: true,
            autoResize: false,
            onInput: emitted.add,
          ),
        ),
      );
      await tester.pump();

      expect(focusNode.hasFocus, isTrue);

      // Plain character 'a'.
      await tester.sendKeyDownEvent(LogicalKeyboardKey.keyA);
      await tester.sendKeyUpEvent(LogicalKeyboardKey.keyA);
      // Enter key.
      await tester.sendKeyDownEvent(LogicalKeyboardKey.enter);
      await tester.sendKeyUpEvent(LogicalKeyboardKey.enter);
      // Ctrl+C.
      await tester.sendKeyDownEvent(LogicalKeyboardKey.controlLeft);
      await tester.sendKeyDownEvent(LogicalKeyboardKey.keyC);
      await tester.sendKeyUpEvent(LogicalKeyboardKey.keyC);
      await tester.sendKeyUpEvent(LogicalKeyboardKey.controlLeft);

      expect(emitted.length, 3);
      expect(emitted[0], Uint8List.fromList([0x61])); // 'a'
      expect(emitted[1], Uint8List.fromList([0x0d])); // '\r'
      expect(emitted[2], Uint8List.fromList([0x03])); // Ctrl+C
      print(
        'encoded key bytes: '
        'a=[${_hex(emitted[0])}] '
        'Enter=[${_hex(emitted[1])}] '
        'Ctrl+C=[${_hex(emitted[2])}]',
      );

      // Enable bracketed paste (DEC mode 2004) and verify paste framing.
      _write(terminal, '\x1b[?2004h');
      final result = viewKey.currentState!.paste('hello paste');
      expect(result, PasteResult.pasted);
      expect(ptyWrites, isNotEmpty);
      final pastedText = utf8.decode(ptyWrites.last);
      expect(pastedText, '\x1b[200~hello paste\x1b[201~');
    },
  );

  testWidgets(
    'long-press + drag and double-tap word select drive engine selection and clipboard copy',
    (tester) async {
      final clipboardCalls = <MethodCall>[];
      String? clipboardText;
      tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
        SystemChannels.platform,
        (call) async {
          clipboardCalls.add(call);
          if (call.method == 'Clipboard.setData') {
            final args = call.arguments as Map<Object?, Object?>;
            clipboardText = args['text'] as String?;
            return null;
          }
          if (call.method == 'Clipboard.getData') {
            return <String, Object?>{'text': clipboardText};
          }
          return null;
        },
      );
      addTearDown(() {
        tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
          SystemChannels.platform,
          null,
        );
      });

      final terminal = VtTerminal(cols: 40, rows: 10);
      _write(terminal, 'alpha bravo charlie\r\ndelta echo foxtrot');
      final viewKey = GlobalKey<VtTerminalViewState>();
      final repaint = ValueNotifier<int>(0);

      addTearDown(() {
        repaint.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        _wrap(
          VtTerminalView(
            terminal,
            key: viewKey,
            autoResize: false,
            repaint: repaint,
          ),
        ),
      );
      await tester.pump();

      final state = viewKey.currentState!;
      final cell = state.cellSize;
      final topLeft = tester.getTopLeft(find.byType(VtTerminalView));

      Offset centerOf(int col, int row) => topLeft.translate(
        (col + 0.5) * cell.width,
        (row + 0.5) * cell.height,
      );

      // 1. Long-press at (0, 0) and drag past the midpoint of (10, 0) -> "alpha bravo".
      final gesture = await tester.startGesture(centerOf(0, 0));
      await tester.pump(const Duration(milliseconds: 600));
      await gesture.moveTo(
        topLeft.translate(10.8 * cell.width, 0.5 * cell.height),
      );
      await tester.pump();
      await gesture.up();
      await tester.pump();

      final dragSel = state.selection;
      expect(dragSel, isNotNull);
      final dragOrdered = dragSel!.ordered();
      final dragStart = dragOrdered.start.pointIn(PointSpace.viewport);
      final dragEnd = dragOrdered.end.pointIn(PointSpace.viewport);
      expect(dragStart, const GridPoint.viewport(0, 0));
      expect(dragEnd, const GridPoint.viewport(10, 0));
      print('long-press+drag selection: start=$dragStart end=$dragEnd');

      final copiedDrag = await state.copySelection();
      expect(copiedDrag, 'alpha bravo');
      expect(clipboardText, 'alpha bravo');
      expect(state.hasSelection, isFalse);

      // 2. Double-tap on "bravo" at col 7, row 0 -> selects "bravo" (6..10).
      final wordCenter = centerOf(7, 0);
      await tester.tapAt(wordCenter);
      await tester.pump(const Duration(milliseconds: 50));
      await tester.tapAt(wordCenter);
      await tester.pumpAndSettle();

      final wordSel = state.selection;
      expect(wordSel, isNotNull);
      final wordOrdered = wordSel!.ordered();
      final wordStart = wordOrdered.start.pointIn(PointSpace.viewport);
      final wordEnd = wordOrdered.end.pointIn(PointSpace.viewport);
      expect(wordStart, const GridPoint.viewport(6, 0));
      expect(wordEnd, const GridPoint.viewport(10, 0));
      print('double-tap word selection: start=$wordStart end=$wordEnd');

      final copiedWord = await state.copySelection();
      expect(copiedWord, 'bravo');
      expect(state.hasSelection, isFalse);

      // 3. Block selection mode via setSelection + selectAll + clearSelection.
      state.setSelection(
        const GridPoint.viewport(0, 0),
        const GridPoint.viewport(4, 1),
        mode: VtSelectionMode.block,
      );
      expect(state.selection?.isRectangle, isTrue);
      final blockText = await state.copySelection();
      expect(blockText, 'alpha\ndelta');

      state.selectAll();
      expect(state.hasSelection, isTrue);
      state.clearSelection();
      expect(state.hasSelection, isFalse);
    },
  );

  testWidgets(
    'vertical fling scrolls viewport without focusing keyboard, and scrollToBottom/signal snaps back',
    (tester) async {
      final terminal = VtTerminal(cols: 40, rows: 10);
      for (var i = 0; i < 40; i++) {
        _write(terminal, 'history line ${i.toString().padLeft(2, '0')}\r\n');
      }

      final focusNode = FocusNode();
      final scrollController = ScrollController();
      final scrollToBottomSignal = ValueNotifier<int>(0);
      final repaint = ValueNotifier<int>(0);
      final viewKey = GlobalKey<VtTerminalViewState>();

      addTearDown(() {
        focusNode.dispose();
        scrollController.dispose();
        scrollToBottomSignal.dispose();
        repaint.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        _wrap(
          VtTerminalView(
            terminal,
            key: viewKey,
            focusNode: focusNode,
            autoResize: false,
            scrollController: scrollController,
            scrollToBottomSignal: scrollToBottomSignal,
            repaint: repaint,
          ),
          size: const Size(400, 200),
        ),
      );
      await tester.pump();

      final state = viewKey.currentState!;
      final beforeFling = state.scrollbar;
      expect(beforeFling.isAtBottom, isTrue);
      expect(beforeFling.total, greaterThan(beforeFling.length));
      expect(focusNode.hasFocus, isFalse);

      // Fling downward (pulls older scrollback lines down into view).
      await tester.fling(
        find.byType(VtTerminalView),
        const Offset(0, 300),
        1200,
      );
      await tester.pumpAndSettle();

      final afterFling = state.scrollbar;
      expect(afterFling.isAtBottom, isFalse);
      expect(afterFling.offset, lessThan(beforeFling.offset));
      expect(state.isStickingToBottom, isFalse);
      // A scroll must never pop the keyboard / claim focus.
      expect(focusNode.hasFocus, isFalse);

      // Call scrollToBottom() directly.
      state.scrollToBottom();
      await tester.pump();

      final afterScrollToBottom = state.scrollbar;
      expect(afterScrollToBottom.isAtBottom, isTrue);
      expect(
        afterScrollToBottom.offset,
        afterScrollToBottom.total - afterScrollToBottom.length,
      );
      expect(state.isStickingToBottom, isTrue);

      print(
        'scrollbar triples: '
        'before=(${beforeFling.total}, ${beforeFling.offset}, ${beforeFling.length}) '
        'afterFling=(${afterFling.total}, ${afterFling.offset}, ${afterFling.length}) '
        'afterScrollToBottom=(${afterScrollToBottom.total}, ${afterScrollToBottom.offset}, ${afterScrollToBottom.length})',
      );

      // Scroll up again and test scrollToBottomSignal re-pinning.
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 120));
      await tester.pumpAndSettle();
      expect(state.scrollbar.isAtBottom, isFalse);

      scrollToBottomSignal.value++;
      await tester.pump();
      expect(state.scrollbar.isAtBottom, isTrue);
      expect(state.isStickingToBottom, isTrue);

      // New output while pinned keeps the viewport at the bottom.
      _write(terminal, 'new trailing line\r\n');
      repaint.value++;
      await tester.pump();
      expect(state.scrollbar.isAtBottom, isTrue);
    },
  );

  testWidgets(
    'app-facing surface exposes tap callbacks (onTapTerminal, onTapUrl, onTapFilePath, onTapUp) and readOnly',
    (tester) async {
      final terminal = VtTerminal(cols: 60, rows: 8);
      // Row 0: OSC 8 https link at cols 0..3 ("docs")
      // Row 1: OSC 8 file link at cols 0..3 ("main")
      _write(
        terminal,
        '\x1b]8;;https://tunn.sh/docs\x1b\\docs\x1b]8;;\x1b\\\r\n'
        '\x1b]8;;file:///opt/work/main.dart\x1b\\main\x1b]8;;\x1b\\',
      );

      final focusNode = FocusNode();
      final scrollController = ScrollController();
      final scrollToBottomSignal = ValueNotifier<int>(0);
      final viewKey = GlobalKey<VtTerminalViewState>();

      var terminalTaps = 0;
      final tappedUrls = <String>[];
      final tappedFiles = <VtFilePathTapTarget>[];
      final tappedCells = <VtCellOffset>[];

      addTearDown(() {
        focusNode.dispose();
        scrollController.dispose();
        scrollToBottomSignal.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        _wrap(
          VtTerminalView(
            terminal,
            key: viewKey,
            focusNode: focusNode,
            scrollController: scrollController,
            scrollToBottomSignal: scrollToBottomSignal,
            readOnly: true,
            autoResize: false,
            alwaysShowCursor: true,
            padding: const EdgeInsets.fromLTRB(0, 6, 0, 4),
            theme: const TerminalTheme(
              cursor: Color(0xFF00FF88),
              foreground: Color(0xFFE6EDF3),
              background: Color(0xFF0D1117),
              selection: Color(0x66388BFD),
            ),
            textStyle: const TerminalStyle(fontSize: 14),
            onTapTerminal: () => terminalTaps++,
            onTapUrl: tappedUrls.add,
            onTapFilePath: tappedFiles.add,
            onTapUp: (_, cell) => tappedCells.add(cell),
          ),
        ),
      );
      await tester.pump();

      final state = viewKey.currentState!;
      final cell = state.cellSize;
      // Account for top padding of 6px when tapping viewport cells.
      final topLeft = tester
          .getTopLeft(find.byType(VtTerminalView))
          .translate(0, 6);

      // Tap row 0, col 1 -> OSC 8 URL.
      await tester.tapAt(
        topLeft.translate(1.5 * cell.width, 0.5 * cell.height),
      );
      await tester.pump(const Duration(milliseconds: 600));

      // Tap row 1, col 1 -> OSC 8 file:// path.
      await tester.tapAt(
        topLeft.translate(1.5 * cell.width, 1.5 * cell.height),
      );
      await tester.pump(const Duration(milliseconds: 600));

      expect(terminalTaps, 2);
      expect(tappedUrls, ['https://tunn.sh/docs']);
      expect(tappedFiles, const [
        VtFilePathTapTarget(rawPath: '/opt/work/main.dart', fromOsc8: true),
      ]);
      expect(tappedCells, const [VtCellOffset(1, 0), VtCellOffset(1, 1)]);
      // readOnly suppresses focus on tap.
      expect(focusNode.hasFocus, isFalse);
      // State surface methods exist and are callable.
      state.scrollToBottom();
      expect(state.paste('blocked'), PasteResult.rejected);
    },
  );

  testWidgets(
    'autoResize reflows terminal grid when textStyle.fontSize or textScaler changes',
    (tester) async {
      final terminal = VtTerminal(cols: 40, rows: 10);
      final viewKey = GlobalKey<VtTerminalViewState>();
      const viewportSize = Size(400, 200);

      addTearDown(terminal.dispose);

      Widget buildView({
        required double fontSize,
        required TextScaler textScaler,
      }) {
        return _wrap(
          VtTerminalView(
            terminal,
            key: viewKey,
            textStyle: TerminalStyle(fontSize: fontSize),
            textScaler: textScaler,
          ),
          size: viewportSize,
        );
      }

      await tester.pumpWidget(
        buildView(fontSize: 14, textScaler: TextScaler.noScaling),
      );
      await tester.pump();

      final initialCols = terminal.cols;
      final initialRows = terminal.rows;
      final initialCell = viewKey.currentState!.cellSize;
      expect(initialCols, (viewportSize.width / initialCell.width).floor());
      expect(initialRows, (viewportSize.height / initialCell.height).floor());

      // Doubling fontSize must trigger relayout and shrink cols x rows.
      await tester.pumpWidget(
        buildView(fontSize: 28, textScaler: TextScaler.noScaling),
      );
      await tester.pump();

      final largerFontCell = viewKey.currentState!.cellSize;
      expect(largerFontCell.width, greaterThan(initialCell.width));
      expect(largerFontCell.height, greaterThan(initialCell.height));
      expect(terminal.cols, lessThan(initialCols));
      expect(terminal.rows, lessThan(initialRows));
      expect(
        terminal.cols,
        (viewportSize.width / largerFontCell.width).floor(),
      );
      expect(
        terminal.rows,
        (viewportSize.height / largerFontCell.height).floor(),
      );

      // Restoring fontSize restores the original grid.
      await tester.pumpWidget(
        buildView(fontSize: 14, textScaler: TextScaler.noScaling),
      );
      await tester.pump();

      expect(terminal.cols, initialCols);
      expect(terminal.rows, initialRows);

      // Changing TextScaler alone must also trigger relayout and shrink cols x rows.
      await tester.pumpWidget(
        buildView(fontSize: 14, textScaler: const TextScaler.linear(2.0)),
      );
      await tester.pump();

      final scaledCell = viewKey.currentState!.cellSize;
      expect(scaledCell.width, greaterThan(initialCell.width));
      expect(scaledCell.height, greaterThan(initialCell.height));
      expect(terminal.cols, lessThan(initialCols));
      expect(terminal.rows, lessThan(initialRows));
      expect(terminal.cols, (viewportSize.width / scaledCell.width).floor());
      expect(terminal.rows, (viewportSize.height / scaledCell.height).floor());
    },
  );

  testWidgets(
    'renders scripted VtTerminal frame with a system monospace font and captures PNG',
    (tester) async {
      final fontFile = _findMonospaceFont();
      if (fontFile == null) {
        markTestSkipped('No system monospace font available on this host');
        return;
      }

      await tester.runAsync(() async {
        final bytes = await fontFile.readAsBytes();
        final loader = FontLoader('DejaVuSansMono')
          ..addFont(Future.value(ByteData.sublistView(bytes)));
        await loader.load();
      });

      final terminal = VtTerminal(cols: 64, rows: 14);
      _write(
        terminal,
        '\x1b[1;32muser@tunn-box\x1b[0m:\x1b[1;34m~/tunn.sh\x1b[0m\$ git status -sb\r\n'
        '## vt...origin/vt\r\n'
        ' \x1b[32mM\x1b[0m flutter/packages/vt/lib/src/terminal_painter.dart\r\n'
        ' \x1b[32mM\x1b[0m flutter/packages/vt/lib/src/viewport_model.dart\r\n'
        ' \x1b[33mA\x1b[0m flutter/packages/vt/lib/src/terminal_view.dart\r\n'
        '\r\n'
        '\x1b[1;36mSelection:\x1b[0m drag or double-tap to select \x1b[4mhighlighted\x1b[0m text\r\n'
        '\x1b[3mAttributes:\x1b[0m \x1b[1mbold\x1b[0m \x1b[2mfaint\x1b[0m '
        '\x1b[7minverse\x1b[0m \x1b[9mstrikethrough\x1b[0m\r\n'
        'Link: \x1b]8;;https://tunn.sh\x1b\\\x1b[4;34mhttps://tunn.sh\x1b[0m\x1b]8;;\x1b\\\r\n'
        '\r\n'
        '\x1b[1;32muser@tunn-box\x1b[0m:\x1b[1;34m~/tunn.sh\x1b[0m\$ flutter test ',
      );

      final boundaryKey = GlobalKey();
      final viewKey = GlobalKey<VtTerminalViewState>();
      addTearDown(terminal.dispose);

      await tester.pumpWidget(
        _wrap(
          RepaintBoundary(
            key: boundaryKey,
            child: VtTerminalView(
              terminal,
              key: viewKey,
              autoResize: false,
              alwaysShowCursor: true,
              padding: const EdgeInsets.all(12),
              theme: const TerminalTheme(
                cursor: Color(0xFF58A6FF),
                foreground: Color(0xFFE6EDF3),
                background: Color(0xFF0D1117),
                selection: Color(0x66388BFD),
              ),
              textStyle: const TerminalStyle(
                fontFamily: 'DejaVuSansMono',
                fontFamilyFallback: ['DejaVuSansMono'],
                fontSize: 14,
              ),
            ),
          ),
          size: const Size(560, 270),
        ),
      );
      await tester.pump();

      // Highlight the word "highlighted" on row 6 (cols 40..50).
      viewKey.currentState!.setSelection(
        const GridPoint.viewport(40, 6),
        const GridPoint.viewport(50, 6),
      );
      await tester.pump();

      final pngBytes = await tester.runAsync(() async {
        final boundary =
            boundaryKey.currentContext!.findRenderObject()!
                as RenderRepaintBoundary;
        final image = await boundary.toImage(pixelRatio: 2.0);
        try {
          final byteData = await image.toByteData(
            format: ui.ImageByteFormat.png,
          );
          return byteData!.buffer.asUint8List();
        } finally {
          image.dispose();
        }
      });

      expect(pngBytes, isNotNull);
      expect(pngBytes!.length, greaterThan(1000));
      // Valid PNG magic header.
      expect(pngBytes.sublist(0, 8), [137, 80, 78, 71, 13, 10, 26, 10]);

      if (Platform.environment['VT_WRITE_BASELINE'] == '1') {
        final outFile = File('doc/vt_terminal_view_frame.png');
        outFile.parent.createSync(recursive: true);
        outFile.writeAsBytesSync(pngBytes);
        print('captured PNG: ${outFile.path} (${pngBytes.length} bytes)');
      }
    },
  );

  testWidgets(
    're-emits onResize when autoResize toggles true -> false -> true at same viewport size',
    (tester) async {
      final terminal = VtTerminal(cols: 80, rows: 24);
      addTearDown(terminal.dispose);

      final resizes = <(int, int, int, int)>[];

      Widget buildView(bool autoResize) {
        return _wrap(
          VtTerminalView(
            terminal,
            autoResize: autoResize,
            onResize: (cols, rows, pw, ph) {
              resizes.add((cols, rows, pw, ph));
            },
          ),
          size: const Size(390, 320),
        );
      }

      await tester.pumpWidget(buildView(true));
      await tester.pump();
      expect(resizes, hasLength(1));
      final first = resizes.single;

      // Toggle autoResize OFF: no new resize emitted.
      await tester.pumpWidget(buildView(false));
      await tester.pump();
      expect(resizes, hasLength(1));

      // Toggle autoResize back ON at the exact same viewport size: onResize
      // must re-emit so the controller can re-sync the remote PTY.
      await tester.pumpWidget(buildView(true));
      await tester.pump();
      expect(resizes, hasLength(2));
      expect(resizes.last, first);
    },
  );

  group('soft keyboard (TextInputClient)', () {
    testWidgets('tapping readOnly: false opens TextInput and re-shows after closeKeyboard', (
      tester,
    ) async {
      final terminal = VtTerminal(cols: 40, rows: 10);
      final focusNode = FocusNode();
      final viewKey = GlobalKey<VtTerminalViewState>();
      addTearDown(() {
        focusNode.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        _wrap(
          VtTerminalView(
            terminal,
            key: viewKey,
            focusNode: focusNode,
            autoResize: false,
            deleteDetection: true,
          ),
        ),
      );
      await tester.pump();

      expect(tester.testTextInput.isVisible, isFalse);
      expect(viewKey.currentState!.hasInputConnection, isFalse);

      await tester.tap(find.byType(VtTerminalView));
      await tester.pump(const Duration(milliseconds: 400));
      await tester.pump();

      expect(focusNode.hasFocus, isTrue);
      expect(viewKey.currentState!.hasInputConnection, isTrue);
      expect(tester.testTextInput.isVisible, isTrue);

      // Closing keyboard keeps focus; tapping again while focused re-shows it.
      viewKey.currentState!.closeKeyboard();
      await tester.pump();
      expect(focusNode.hasFocus, isTrue);
      expect(viewKey.currentState!.hasInputConnection, isFalse);
      expect(tester.testTextInput.isVisible, isFalse);

      await tester.tap(find.byType(VtTerminalView));
      await tester.pump(const Duration(milliseconds: 400));
      await tester.pump();

      expect(focusNode.hasFocus, isTrue);
      expect(viewKey.currentState!.hasInputConnection, isTrue);
      expect(tester.testTextInput.isVisible, isTrue);
    });

    testWidgets('tapping readOnly: true does not open TextInput', (
      tester,
    ) async {
      final terminal = VtTerminal(cols: 40, rows: 10);
      final focusNode = FocusNode();
      final viewKey = GlobalKey<VtTerminalViewState>();
      addTearDown(() {
        focusNode.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        _wrap(
          VtTerminalView(
            terminal,
            key: viewKey,
            focusNode: focusNode,
            readOnly: true,
            autoResize: false,
          ),
        ),
      );
      await tester.pump();

      await tester.tap(find.byType(VtTerminalView));
      await tester.pump(const Duration(milliseconds: 400));
      await tester.pump();

      expect(focusNode.hasFocus, isFalse);
      expect(viewKey.currentState!.hasInputConnection, isFalse);
      expect(tester.testTextInput.isVisible, isFalse);
    });

    testWidgets(
      'soft keyboard text entry, backspace, and actions emit expected terminal bytes',
      (tester) async {
        final terminal = VtTerminal(cols: 40, rows: 10);
        final focusNode = FocusNode();
        final emitted = <Uint8List>[];
        addTearDown(() {
          focusNode.dispose();
          terminal.dispose();
        });

        await tester.pumpWidget(
          _wrap(
            VtTerminalView(
              terminal,
              focusNode: focusNode,
              autoResize: false,
              deleteDetection: true,
              onInput: emitted.add,
            ),
          ),
        );
        await tester.pump();

        await tester.tap(find.byType(VtTerminalView));
        await tester.pump(const Duration(milliseconds: 400));
        await tester.pump();
        expect(tester.testTextInput.isVisible, isTrue);

        // Text entry with deleteDetection sentinel ('  ' + 'hi').
        tester.testTextInput.enterText('  hi');
        await tester.pump();
        expect(emitted.length, 1);
        expect(utf8.decode(emitted[0]), 'hi');
        expect(tester.testTextInput.editingState?['text'], '  ');

        // Backspace deletes one sentinel space ('  ' -> ' ').
        tester.testTextInput.enterText(' ');
        await tester.pump();
        expect(emitted.length, 2);
        expect(emitted[1], Uint8List.fromList([0x7f]));
        expect(tester.testTextInput.editingState?['text'], '  ');

        // TextInputAction.newline and TextInputAction.done emit CR ('\r').
        await tester.testTextInput.receiveAction(TextInputAction.newline);
        await tester.pump();
        await tester.testTextInput.receiveAction(TextInputAction.done);
        await tester.pump();
        expect(emitted.length, 4);
        expect(emitted[2], Uint8List.fromList([0x0d]));
        expect(emitted[3], Uint8List.fromList([0x0d]));
      },
    );

    testWidgets('switching readOnly from false to true closes TextInput', (
      tester,
    ) async {
      final terminal = VtTerminal(cols: 40, rows: 10);
      final focusNode = FocusNode();
      final viewKey = GlobalKey<VtTerminalViewState>();
      addTearDown(() {
        focusNode.dispose();
        terminal.dispose();
      });

      Widget buildView({required bool readOnly}) => _wrap(
        VtTerminalView(
          terminal,
          key: viewKey,
          focusNode: focusNode,
          readOnly: readOnly,
          autoResize: false,
        ),
      );

      await tester.pumpWidget(buildView(readOnly: false));
      await tester.pump();

      await tester.tap(find.byType(VtTerminalView));
      await tester.pump(const Duration(milliseconds: 400));
      await tester.pump();
      expect(viewKey.currentState!.hasInputConnection, isTrue);
      expect(tester.testTextInput.isVisible, isTrue);

      await tester.pumpWidget(buildView(readOnly: true));
      await tester.pump();
      expect(viewKey.currentState!.hasInputConnection, isFalse);
      expect(tester.testTextInput.isVisible, isFalse);
    });

    testWidgets('hardwareKeyboardOnly: true does not open TextInput on tap', (
      tester,
    ) async {
      final terminal = VtTerminal(cols: 40, rows: 10);
      final focusNode = FocusNode();
      final viewKey = GlobalKey<VtTerminalViewState>();
      addTearDown(() {
        focusNode.dispose();
        terminal.dispose();
      });

      await tester.pumpWidget(
        _wrap(
          VtTerminalView(
            terminal,
            key: viewKey,
            focusNode: focusNode,
            hardwareKeyboardOnly: true,
            autoResize: false,
          ),
        ),
      );
      await tester.pump();

      await tester.tap(find.byType(VtTerminalView));
      await tester.pump(const Duration(milliseconds: 400));
      await tester.pump();

      expect(focusNode.hasFocus, isTrue);
      expect(viewKey.currentState!.hasInputConnection, isFalse);
      expect(tester.testTextInput.isVisible, isFalse);
    });

    testWidgets(
      'deleteDetection handles sentinel replacement, prefix insert, composing, and cursor drift',
      (tester) async {
        final terminal = VtTerminal(cols: 40, rows: 10);
        final focusNode = FocusNode();
        final emitted = <Uint8List>[];
        addTearDown(() {
          focusNode.dispose();
          terminal.dispose();
        });

        await tester.pumpWidget(
          _wrap(
            VtTerminalView(
              terminal,
              focusNode: focusNode,
              autoResize: false,
              deleteDetection: true,
              onInput: emitted.add,
            ),
          ),
        );
        await tester.pump();

        await tester.tap(find.byType(VtTerminalView));
        await tester.pump(const Duration(milliseconds: 400));
        await tester.pump();

        // Full sentinel replacement with 2-code-unit CJK, 1-char, and >2-char text.
        tester.testTextInput.enterText('你好');
        await tester.pump();
        tester.testTextInput.enterText('a');
        await tester.pump();
        tester.testTextInput.enterText('hello');
        await tester.pump();
        // Text inserted before sentinel spaces.
        tester.testTextInput.enterText('z  ');
        await tester.pump();

        expect(emitted.map(utf8.decode).toList(), ['你好', 'a', 'hello', 'z']);

        // IME composing does not emit until committed.
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: '  ni',
            selection: TextSelection.collapsed(offset: 4),
            composing: TextRange(start: 2, end: 4),
          ),
        );
        await tester.pump();
        expect(emitted.length, 4);

        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: '  你',
            selection: TextSelection.collapsed(offset: 3),
          ),
        );
        await tester.pump();
        expect(emitted.length, 5);
        expect(utf8.decode(emitted.last), '你');

        // Cursor-only selection drift inside '  ' is reset back to offset 2.
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: '  ',
            selection: TextSelection.collapsed(offset: 0),
          ),
        );
        await tester.pump();
        expect(emitted.length, 5);
        expect(tester.testTextInput.editingState?['text'], '  ');
        expect(tester.testTextInput.editingState?['selectionBase'], 2);
        expect(tester.testTextInput.editingState?['selectionExtent'], 2);
      },
    );

    testWidgets(
      'syncs TextInputConnection on focusNode swap and hardwareKeyboardOnly toggle',
      (tester) async {
        final terminal = VtTerminal(cols: 40, rows: 10);
        final focusA = FocusNode();
        final focusB = FocusNode();
        final viewKey = GlobalKey<VtTerminalViewState>();
        addTearDown(() {
          focusA.dispose();
          focusB.dispose();
          terminal.dispose();
        });

        Widget buildView({
          required FocusNode focusNode,
          bool hardwareKeyboardOnly = false,
        }) => _wrap(
          VtTerminalView(
            terminal,
            key: viewKey,
            focusNode: focusNode,
            hardwareKeyboardOnly: hardwareKeyboardOnly,
            autoResize: false,
          ),
        );

        // Start focused in hardwareKeyboardOnly mode, then enable soft keyboard.
        await tester.pumpWidget(
          buildView(focusNode: focusA, hardwareKeyboardOnly: true),
        );
        await tester.pump();
        focusA.requestFocus();
        await tester.pump();
        expect(focusA.hasFocus, isTrue);
        expect(tester.testTextInput.isVisible, isFalse);

        await tester.pumpWidget(buildView(focusNode: focusA));
        await tester.pump();
        expect(viewKey.currentState!.hasInputConnection, isTrue);
        expect(tester.testTextInput.isVisible, isTrue);

        // Swap from focused focusA to unfocused focusB -> closes TextInput.
        await tester.pumpWidget(buildView(focusNode: focusB));
        await tester.pump();
        expect(viewKey.currentState!.hasInputConnection, isFalse);
        expect(tester.testTextInput.isVisible, isFalse);
      },
    );

    testWidgets(
      'closing keyboard during active IME composition resets composing so hardware keys still work',
      (tester) async {
        final terminal = VtTerminal(cols: 40, rows: 10);
        final focusNode = FocusNode();
        final viewKey = GlobalKey<VtTerminalViewState>();
        final emitted = <Uint8List>[];
        addTearDown(() {
          focusNode.dispose();
          terminal.dispose();
        });

        await tester.pumpWidget(
          _wrap(
            VtTerminalView(
              terminal,
              key: viewKey,
              focusNode: focusNode,
              autoResize: false,
              deleteDetection: true,
              onInput: emitted.add,
            ),
          ),
        );
        await tester.pump();

        await tester.tap(find.byType(VtTerminalView));
        await tester.pump(const Duration(milliseconds: 400));
        await tester.pump();

        // Enter active IME composition, then close the soft keyboard while focused.
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: '  ni',
            selection: TextSelection.collapsed(offset: 4),
            composing: TextRange(start: 2, end: 4),
          ),
        );
        await tester.pump();
        viewKey.currentState!.closeKeyboard();
        await tester.pump();
        expect(focusNode.hasFocus, isTrue);

        // Hardware key must not be stuck blocked by stale composing state.
        await tester.sendKeyEvent(LogicalKeyboardKey.keyA);
        await tester.pump();
        expect(emitted.map(utf8.decode).toList(), ['a']);
      },
    );
  });
}
