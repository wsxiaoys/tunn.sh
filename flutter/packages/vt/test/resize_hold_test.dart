import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:math' as math;

import 'package:flutter/rendering.dart';
import 'package:flutter/services.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

const _damageChunk =
    '\x1b[?25l\r\x1b[20A\x1b[J'
    '  43\n\x08\x0844\n\x08\x0845\n\x08\x0846\n'
    '\x1b[?25l\x1b[0 q\r\x1b[19A\x1b[J\x1b[A'
    '\x1b[90m? for shortcuts\x1b[m';

const _bareClearChunk = '\x1b[2J\x1b[3J\x1b[H';

String _buildFullRepaint(int lineCount, {String prefix = 'REPAINTED'}) {
  final buf = StringBuffer();
  for (var i = 0; i < lineCount; i++) {
    buf.write(
      '$prefix row ${i.toString().padLeft(2, '0')} '
      '========================================\r\n',
    );
  }
  buf.write('\x1b[?25h');
  return buf.toString();
}

String _buildInitialScreen(int lineCount, {String prefix = 'INITIAL'}) {
  final buf = StringBuffer();
  for (var i = 0; i < lineCount; i++) {
    buf.write(
      '$prefix line ${i.toString().padLeft(2, '0')} '
      '########################################\r\n',
    );
  }
  return buf.toString();
}

const _candidateMonospaceFonts = <String>[
  '/usr/share/fonts/truetype/dejavu/DejaVuSansMono.ttf',
  '/usr/share/fonts/TTF/DejaVuSansMono.ttf',
  '/usr/share/fonts/dejavu-sans-mono-fonts/DejaVuSansMono.ttf',
  '/usr/share/fonts/truetype/liberation/LiberationMono-Regular.ttf',
  '/System/Library/Fonts/SFNSMono.ttf',
  '/System/Library/Fonts/Monaco.ttf',
];

bool _fontLoaded = false;

Future<void> _ensureMonospaceFontLoaded() async {
  if (_fontLoaded) return;
  for (final path in _candidateMonospaceFonts) {
    final file = File(path);
    if (file.existsSync()) {
      final loader = FontLoader('VtHoldMono')
        ..addFont(
          Future<ByteData>.value(
            ByteData.sublistView(Uint8List.fromList(file.readAsBytesSync())),
          ),
        );
      await loader.load();
      _fontLoaded = true;
      return;
    }
  }
}

class _CapturedFrame {
  const _CapturedFrame({
    required this.width,
    required this.height,
    required this.rgba,
  });

  final int width;
  final int height;
  final Uint8List rgba;
}

Future<_CapturedFrame> _captureBoundary(
  WidgetTester tester,
  GlobalKey boundaryKey,
) async {
  final boundary = tester.renderObject<RenderRepaintBoundary>(
    find.byKey(boundaryKey),
  );
  final captured = await tester.runAsync(() async {
    final image = boundary.toImageSync();
    try {
      final data = await image.toByteData();
      return _CapturedFrame(
        width: image.width,
        height: image.height,
        rgba: data!.buffer.asUint8List(),
      );
    } finally {
      image.dispose();
    }
  });
  return captured!;
}

int _bodyInkPixels(
  _CapturedFrame frame, {
  required Color background,
  double yEndFraction = 0.85,
}) {
  final bgR = (background.r * 255).round();
  final bgG = (background.g * 255).round();
  final bgB = (background.b * 255).round();
  final yEnd = (frame.height * yEndFraction).floor().clamp(0, frame.height);
  var count = 0;
  for (var y = 0; y < yEnd; y++) {
    final rowOff = y * frame.width * 4;
    for (var x = 0; x < frame.width; x++) {
      final off = rowOff + x * 4;
      final dr = (frame.rgba[off] - bgR).abs();
      final dg = (frame.rgba[off + 1] - bgG).abs();
      final db = (frame.rgba[off + 2] - bgB).abs();
      if (dr + dg + db > 15) {
        count++;
      }
    }
  }
  return count;
}

double _sharedCropMatchRatio(_CapturedFrame a, _CapturedFrame b) {
  final w = math.min(a.width, b.width);
  final h = math.min(a.height, b.height);
  final total = w * h;
  if (total == 0) return 1.0;
  var matching = 0;
  for (var y = 0; y < h; y++) {
    final aRow = y * a.width * 4;
    final bRow = y * b.width * 4;
    for (var x = 0; x < w; x++) {
      final ao = aRow + x * 4;
      final bo = bRow + x * 4;
      if (a.rgba[ao] == b.rgba[bo] &&
          a.rgba[ao + 1] == b.rgba[bo + 1] &&
          a.rgba[ao + 2] == b.rgba[bo + 2]) {
        matching++;
      }
    }
  }
  return matching / total;
}

const _theme = TerminalTheme(
  cursor: Color(0xFFFFFFFF),
  foreground: Color(0xFFE0E0E0),
  background: Color(0xFF000000),
);

class _HoldHarness {
  _HoldHarness({
    required this.terminal,
    required this.repaint,
    required this.holdController,
    required this.sizeNotifier,
    required this.stableViewportHeightNotifier,
    required this.fontSizeNotifier,
    required this.scrollController,
    required this.focusNode,
    required this.boundaryKey,
    required this.viewKey,
    required this.ptyWrites,
    required this.resizes,
    required this.inputs,
    required this.debounceResizes,
  });

  final VtTerminal terminal;
  final ValueNotifier<int> repaint;
  final TerminalResizeHoldController holdController;
  final ValueNotifier<Size> sizeNotifier;
  final ValueNotifier<double?> stableViewportHeightNotifier;
  final ValueNotifier<double> fontSizeNotifier;
  final ScrollController scrollController;
  final FocusNode focusNode;
  final GlobalKey boundaryKey;
  final GlobalKey<VtTerminalViewState> viewKey;
  final List<Uint8List> ptyWrites;
  final List<(int, int, int, int)> resizes;
  final List<Uint8List> inputs;
  final bool debounceResizes;

  Timer? _debounceTimer;

  void emit(String text) {
    terminal.write(Uint8List.fromList(utf8.encode(text)));
    repaint.value++;
  }

  void handleWidgetResize(int cols, int rows, int pxW, int pxH) {
    if (!debounceResizes) {
      return;
    }
    _debounceTimer?.cancel();
    _debounceTimer = Timer(const Duration(milliseconds: 250), () {
      resizes.add((cols, rows, pxW, pxH));
      holdController.notifyRemoteResizeSent();
    });
  }

  void dispose() {
    _debounceTimer?.cancel();
    repaint.dispose();
    sizeNotifier.dispose();
    stableViewportHeightNotifier.dispose();
    fontSizeNotifier.dispose();
    scrollController.dispose();
    focusNode.dispose();
    terminal.dispose();
  }
}

Future<_HoldHarness> _mountHarness(
  WidgetTester tester, {
  Size initialSize = const Size(440, 380),
  double initialFontSize = 14,
  bool readOnly = true,
  bool debounceResizes = true,
  bool autoResize = true,
  bool lockMainBufferHeight = false,
  double? initialStableViewportHeight,
  int initialCols = 80,
}) async {
  await _ensureMonospaceFontLoaded();

  final ptyWrites = <Uint8List>[];
  final terminal = VtTerminal(cols: initialCols, rows: 24)
    ..onWritePty = (bytes) => ptyWrites.add(Uint8List.fromList(bytes));
  final repaint = ValueNotifier<int>(0);
  final holdController = TerminalResizeHoldController();
  final sizeNotifier = ValueNotifier<Size>(initialSize);
  final stableViewportHeightNotifier = ValueNotifier<double?>(
    initialStableViewportHeight,
  );
  final fontSizeNotifier = ValueNotifier<double>(initialFontSize);
  final scrollController = ScrollController();
  final focusNode = FocusNode();
  final boundaryKey = GlobalKey();
  final viewKey = GlobalKey<VtTerminalViewState>();
  final resizes = <(int, int, int, int)>[];
  final inputs = <Uint8List>[];

  final harness = _HoldHarness(
    terminal: terminal,
    repaint: repaint,
    holdController: holdController,
    sizeNotifier: sizeNotifier,
    stableViewportHeightNotifier: stableViewportHeightNotifier,
    fontSizeNotifier: fontSizeNotifier,
    scrollController: scrollController,
    focusNode: focusNode,
    boundaryKey: boundaryKey,
    viewKey: viewKey,
    ptyWrites: ptyWrites,
    resizes: resizes,
    inputs: inputs,
    debounceResizes: debounceResizes,
  );

  addTearDown(() async {
    await tester.pumpWidget(const SizedBox.shrink());
    await tester.pump(const Duration(milliseconds: 50));
    harness.dispose();
  });

  await tester.pumpWidget(
    WidgetsApp(
      color: const Color(0xFF000000),
      builder: (_, _) => ValueListenableBuilder<Size>(
        valueListenable: sizeNotifier,
        builder: (_, boxSize, _) => ValueListenableBuilder<double?>(
          valueListenable: stableViewportHeightNotifier,
          builder: (_, stableHeight, _) => ValueListenableBuilder<double>(
            valueListenable: fontSizeNotifier,
            builder: (_, fontSize, _) => Align(
              alignment: Alignment.topLeft,
              child: RepaintBoundary(
                key: boundaryKey,
                child: SizedBox(
                  width: boxSize.width,
                  height: boxSize.height,
                  child: VtTerminalView(
                    terminal,
                    key: viewKey,
                    theme: _theme,
                    textStyle: TerminalStyle(
                      fontFamily: _fontLoaded ? 'VtHoldMono' : 'monospace',
                      fontSize: fontSize,
                    ),
                    focusNode: focusNode,
                    autofocus: !readOnly,
                    scrollController: scrollController,
                    readOnly: readOnly,
                    autoResize: autoResize,
                    lockMainBufferHeight: lockMainBufferHeight,
                    stableViewportHeight: stableHeight,
                    repaint: repaint,
                    resizeHoldController: holdController,
                    onResize: harness.handleWidgetResize,
                    onInput: inputs.add,
                  ),
                ),
              ),
            ),
          ),
        ),
      ),
    ),
  );
  await tester.pump();
  // Drain the initial mount debounce so initial screen starts clean.
  await tester.pump(const Duration(milliseconds: 260));
  return harness;
}

void main() {
  testWidgets(
    'holds pre-resize frame across erase + bare clear and releases 60ms after healthy repaint',
    (tester) async {
      final env = await _mountHarness(tester);

      env.emit(_buildInitialScreen(24));
      await tester.pump();

      final before = await _captureBoundary(tester, env.boundaryKey);
      final beforeInk = _bodyInkPixels(before, background: _theme.background);
      expect(beforeInk, greaterThan(500));

      final resizesBefore = env.resizes.length;
      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();

      // During 250ms debounce: pre-resize frame must remain held.
      final duringDebounce = await _captureBoundary(tester, env.boundaryKey);
      final debounceRatio = _sharedCropMatchRatio(before, duringDebounce);
      expect(debounceRatio, greaterThan(0.99));

      // Advance past debounce -> notifyRemoteResizeSent() fires.
      await tester.pump(const Duration(milliseconds: 260));
      expect(env.resizes.length, greaterThan(resizesBefore));

      // Destructive erase + hidden cursor + 150ms pause: must stay held.
      env.emit(_damageChunk);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 150));

      final duringErase = await _captureBoundary(tester, env.boundaryKey);
      final eraseRatio = _sharedCropMatchRatio(before, duringErase);
      expect(
        _bodyInkPixels(duringErase, background: _theme.background),
        greaterThan(500),
      );
      expect(eraseRatio, greaterThan(0.99));

      // Bare clear (\x1b[2J\x1b[3J\x1b[H) + 2ms -> must stay held.
      env.emit(_bareClearChunk);
      await tester.pump(const Duration(milliseconds: 2));
      final duringBareClear = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, duringBareClear), greaterThan(0.99));

      // Full repaint -> still held at 30ms, releases after 60ms settle gap.
      env.emit(_buildFullRepaint(30));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 30));
      final beforeSettle = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, beforeSettle), greaterThan(0.99));

      await tester.pump(const Duration(milliseconds: 40));
      final afterRepaint = await _captureBoundary(tester, env.boundaryKey);
      final afterRatio = _sharedCropMatchRatio(before, afterRepaint);
      expect(
        _bodyInkPixels(afterRepaint, background: _theme.background),
        greaterThan(500),
      );
      expect(afterRatio, lessThan(0.95));
    },
  );

  testWidgets(
    'degraded 240ms settle gap: stays held past 60ms while erased, releases after 240ms',
    (tester) async {
      final env = await _mountHarness(tester);

      env.emit(_buildInitialScreen(24));
      await tester.pump();
      final before = await _captureBoundary(tester, env.boundaryKey);

      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));

      env.emit(_damageChunk);
      await tester.pump();

      await tester.pump(const Duration(milliseconds: 120));
      expect(
        _sharedCropMatchRatio(
          before,
          await _captureBoundary(tester, env.boundaryKey),
        ),
        greaterThan(0.99),
      );

      await tester.pump(const Duration(milliseconds: 80));
      expect(
        _sharedCropMatchRatio(
          before,
          await _captureBoundary(tester, env.boundaryKey),
        ),
        greaterThan(0.99),
      );

      // Cross 240ms -> releases and paints degraded live buffer.
      await tester.pump(const Duration(milliseconds: 60));
      final afterDegraded = await _captureBoundary(tester, env.boundaryKey);
      final degradedInk = _bodyInkPixels(
        afterDegraded,
        background: _theme.background,
      );
      expect(env.viewKey.currentState!.isHoldingResizeFrame, isFalse);
      expect(degradedInk, lessThan(1000));
    },
  );

  testWidgets(
    '1000ms hard cap: releases even when degraded chunks keep resetting quiet timer',
    (tester) async {
      final env = await _mountHarness(tester);

      env.emit(_buildInitialScreen(24));
      await tester.pump();
      final before = await _captureBoundary(tester, env.boundaryKey);

      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));

      for (var elapsed = 0; elapsed < 900; elapsed += 150) {
        env.emit(_damageChunk);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 150));
      }

      // At 900ms after send: still held.
      expect(
        _sharedCropMatchRatio(
          before,
          await _captureBoundary(tester, env.boundaryKey),
        ),
        greaterThan(0.99),
      );

      // Push past 1000ms hard cap -> releases.
      await tester.pump(const Duration(milliseconds: 150));
      final afterCap = await _captureBoundary(tester, env.boundaryKey);
      final capInk = _bodyInkPixels(afterCap, background: _theme.background);
      expect(env.viewKey.currentState!.isHoldingResizeFrame, isFalse);
      expect(capInk, lessThan(1000));
    },
  );

  testWidgets(
    '500ms awaitingSend fallback cap releases when notifyRemoteResizeSent is never called',
    (tester) async {
      final env = await _mountHarness(tester, debounceResizes: false);

      env.emit(_buildInitialScreen(24));
      await tester.pump();
      final before = await _captureBoundary(tester, env.boundaryKey);

      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      env.emit(_damageChunk);
      await tester.pump();

      // At 400ms (< 500ms fallback cap): still held.
      await tester.pump(const Duration(milliseconds: 400));
      expect(
        _sharedCropMatchRatio(
          before,
          await _captureBoundary(tester, env.boundaryKey),
        ),
        greaterThan(0.99),
      );

      // Cross 500ms fallback cap -> releases.
      await tester.pump(const Duration(milliseconds: 120));
      final afterCap = await _captureBoundary(tester, env.boundaryKey);
      expect(env.viewKey.currentState!.isHoldingResizeFrame, isFalse);
      expect(
        _bodyInkPixels(afterCap, background: _theme.background),
        lessThan(1000),
      );
    },
  );

  testWidgets(
    'user key input releases hold immediately while DA query reply does not',
    (tester) async {
      final env = await _mountHarness(tester, readOnly: false);

      env.emit(_buildInitialScreen(24));
      await tester.pump();
      final before = await _captureBoundary(tester, env.boundaryKey);

      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));

      // Damage + DA query (\x1b[c): emits reply on onWritePty, must NOT release hold.
      final ptyBefore = env.ptyWrites.length;
      env.emit('$_damageChunk\x1b[c');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 20));

      expect(env.ptyWrites.length, greaterThan(ptyBefore));
      final afterDa = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, afterDa), greaterThan(0.99));

      // Real user key input releases immediately.
      await tester.sendKeyDownEvent(LogicalKeyboardKey.keyX);
      await tester.sendKeyUpEvent(LogicalKeyboardKey.keyX);
      await tester.pump();

      expect(env.inputs, isNotEmpty);
      final afterInput = await _captureBoundary(tester, env.boundaryKey);
      expect(env.viewKey.currentState!.isHoldingResizeFrame, isFalse);
      expect(
        _bodyInkPixels(afterInput, background: _theme.background),
        lessThan(1000),
      );
    },
  );

  testWidgets('user scroll releases hold immediately', (tester) async {
    final env = await _mountHarness(tester);

    env.emit(_buildInitialScreen(80));
    await tester.pump();
    final before = await _captureBoundary(tester, env.boundaryKey);

    env.sizeNotifier.value = const Size(620, 520);
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 260));

    env.emit(_damageChunk);
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 20));

    expect(
      _sharedCropMatchRatio(
        before,
        await _captureBoundary(tester, env.boundaryKey),
      ),
      greaterThan(0.99),
    );

    await tester.drag(find.byType(VtTerminalView), const Offset(0, 120));
    await tester.pump();

    final afterScroll = await _captureBoundary(tester, env.boundaryKey);
    expect(_sharedCropMatchRatio(before, afterScroll), lessThan(0.95));
  });

  testWidgets(
    'scrolled-up user is NOT yanked to bottom when hold releases after bare clear + repaint',
    (tester) async {
      final env = await _mountHarness(tester);

      env.emit(_buildInitialScreen(120));
      await tester.pump();

      final initialMax = env.scrollController.position.maxScrollExtent;
      expect(initialMax, greaterThan(500));

      await tester.drag(find.byType(VtTerminalView), const Offset(0, 260));
      await tester.pumpAndSettle();
      env.scrollController.jumpTo(120);
      await tester.pump();
      expect(env.scrollController.offset, closeTo(120, 1.0));
      expect(env.viewKey.currentState!.isStickingToBottom, isFalse);

      // Resize + debounce.
      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      expect(env.scrollController.offset, closeTo(120, 1.0));
      await tester.pump(const Duration(milliseconds: 260));
      expect(env.scrollController.offset, closeTo(120, 1.0));

      // Damage + bare clear + full repaint.
      env.emit(_damageChunk);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));
      expect(env.scrollController.offset, closeTo(120, 1.0));

      env.emit(_bareClearChunk);
      await tester.pump(const Duration(milliseconds: 2));
      env.emit(_buildFullRepaint(90));
      await tester.pump();
      expect(env.scrollController.offset, closeTo(120, 1.0));

      // Healthy 60ms release.
      await tester.pump(const Duration(milliseconds: 80));
      expect(env.viewKey.currentState!.isStickingToBottom, isFalse);

      final newMax = env.scrollController.position.maxScrollExtent;
      expect(newMax, greaterThan(200));
      expect(env.scrollController.offset, lessThan(newMax - 100));

      // Subsequent output still does not yank to bottom.
      env.emit(_buildFullRepaint(10, prefix: 'LATER'));
      await tester.pump();
      expect(
        env.scrollController.offset,
        lessThan(env.scrollController.position.maxScrollExtent - 100),
      );
    },
  );

  testWidgets(
    'font-size change captures pre-resize frame before cellSize mutates and holds across erase',
    (tester) async {
      final env = await _mountHarness(tester);

      env.emit(_buildInitialScreen(24));
      await tester.pump();
      final before = await _captureBoundary(tester, env.boundaryKey);

      env.fontSizeNotifier.value = 11;
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));

      env.emit(_damageChunk);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 150));
      expect(
        _sharedCropMatchRatio(
          before,
          await _captureBoundary(tester, env.boundaryKey),
        ),
        greaterThan(0.99),
      );

      env.emit('$_bareClearChunk${_buildFullRepaint(32)}');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 70));

      final afterRepaint = await _captureBoundary(tester, env.boundaryKey);
      expect(
        _bodyInkPixels(afterRepaint, background: _theme.background),
        greaterThan(500),
      );
      expect(_sharedCropMatchRatio(before, afterRepaint), lessThan(0.95));
    },
  );

  testWidgets(
    'DEC Mode 2026 cooperation: never releases while synchronized-output block is open',
    (tester) async {
      final env = await _mountHarness(tester);

      env.emit(_buildInitialScreen(24));
      await tester.pump();
      final before = await _captureBoundary(tester, env.boundaryKey);

      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));

      // Healthy repaint arms 60ms quiet timer.
      env.emit(_buildFullRepaint(24, prefix: 'FIRST'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 40));

      // Open DEC 2026 synchronized output block + clear before 60ms fires.
      env.emit('\x1b[?2026h\x1b[2J\x1b[H');
      await tester.pump();

      // Advance past original 60ms settle timer while 2026 is still open.
      await tester.pump(const Duration(milliseconds: 40));
      final duringSync = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, duringSync), greaterThan(0.99));

      // Close 2026 with full repaint -> releases after 60ms settle gap.
      env.emit('${_buildFullRepaint(28, prefix: 'SECOND')}\x1b[?2026l');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 70));

      final afterSync = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, afterSync), lessThan(0.95));
    },
  );

  testWidgets(
    'non-fit mode (autoResize: false) row-only height shrink engages resizeHold and masks clear/redraw until settled',
    (tester) async {
      final env = await _mountHarness(
        tester,
        autoResize: false,
        lockMainBufferHeight: true,
        initialStableViewportHeight: 380,
        initialCols: 120,
      );

      env.emit(_buildInitialScreen(24));
      await tester.pump();
      final before = await _captureBoundary(tester, env.boundaryKey);
      expect(
        _bodyInkPixels(before, background: _theme.background),
        greaterThan(500),
      );

      final resizesBefore = env.resizes.length;
      // Non-chrome height shrink (e.g. landscape rotation) in Pan mode.
      env.stableViewportHeightNotifier.value = 220;
      env.sizeNotifier.value = const Size(440, 220);
      await tester.pump();

      expect(env.viewKey.currentState!.isHoldingResizeFrame, isTrue);
      final duringDebounce = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, duringDebounce), greaterThan(0.99));

      // Advance past debounce -> remote resize dispatched with locked 120 cols.
      await tester.pump(const Duration(milliseconds: 260));
      expect(env.resizes.length, greaterThan(resizesBefore));
      expect(env.resizes.last.$1, 120);

      // Bare clear + damage must remain masked by held pre-resize frame.
      env.emit(_bareClearChunk);
      await tester.pump(const Duration(milliseconds: 2));
      expect(
        _sharedCropMatchRatio(
          before,
          await _captureBoundary(tester, env.boundaryKey),
        ),
        greaterThan(0.99),
      );

      env.emit(_damageChunk);
      await tester.pump(const Duration(milliseconds: 100));
      expect(
        _sharedCropMatchRatio(
          before,
          await _captureBoundary(tester, env.boundaryKey),
        ),
        greaterThan(0.99),
      );

      // Full repaint -> releases after 60ms healthy settle gap.
      env.emit(_buildFullRepaint(14));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 70));

      expect(env.viewKey.currentState!.isHoldingResizeFrame, isFalse);
      final afterRepaint = await _captureBoundary(tester, env.boundaryKey);
      expect(
        _bodyInkPixels(afterRepaint, background: _theme.background),
        greaterThan(300),
      );
      expect(_sharedCropMatchRatio(before, afterRepaint), lessThan(0.95));
    },
  );

  for (final autoResize in const [false, true]) {
    testWidgets(
      'alt-screen transient chrome shrink with stableViewportHeight engages resizeHold (autoResize: $autoResize)',
      (tester) async {
        final env = await _mountHarness(
          tester,
          autoResize: autoResize,
          lockMainBufferHeight: true,
          initialStableViewportHeight: 380,
          initialCols: autoResize ? 80 : 120,
        );

        env.emit('\x1b[?1049h${_buildInitialScreen(20, prefix: 'ALT_INIT')}');
        await tester.pump();
        expect(env.terminal.activeScreen, TerminalScreen.alternate);

        final before = await _captureBoundary(tester, env.boundaryKey);
        expect(
          _bodyInkPixels(before, background: _theme.background),
          greaterThan(500),
        );

        final resizesBefore = env.resizes.length;
        // Shrink widget height while stableViewportHeight stays at 380 (compose bar toggle).
        env.sizeNotifier.value = const Size(440, 260);
        await tester.pump();

        expect(env.viewKey.currentState!.isHoldingResizeFrame, isTrue);
        await tester.pump(const Duration(milliseconds: 260));
        expect(env.resizes.length, greaterThan(resizesBefore));
        if (!autoResize) {
          expect(env.resizes.last.$1, 120);
        }

        // Bare clear must stay masked.
        env.emit(_bareClearChunk);
        await tester.pump(const Duration(milliseconds: 20));
        expect(env.viewKey.currentState!.isHoldingResizeFrame, isTrue);
        expect(
          _sharedCropMatchRatio(
            before,
            await _captureBoundary(tester, env.boundaryKey),
          ),
          greaterThan(0.99),
        );

        // Full repaint releases cleanly after 60ms settle gap.
        env.emit(_buildFullRepaint(14, prefix: 'ALT_NEW'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 70));

        expect(env.viewKey.currentState!.isHoldingResizeFrame, isFalse);
        final afterRepaint = await _captureBoundary(tester, env.boundaryKey);
        expect(
          _bodyInkPixels(afterRepaint, background: _theme.background),
          greaterThan(300),
        );
        expect(_sharedCropMatchRatio(before, afterRepaint), lessThan(0.95));
      },
    );
  }

  testWidgets(
    'non-fit mode (autoResize: false) font-size change engages resizeHold across erase',
    (tester) async {
      final env = await _mountHarness(
        tester,
        autoResize: false,
        initialCols: 120,
      );

      env.emit(_buildInitialScreen(24));
      await tester.pump();
      final before = await _captureBoundary(tester, env.boundaryKey);

      env.fontSizeNotifier.value = 11;
      await tester.pump();
      expect(env.viewKey.currentState!.isHoldingResizeFrame, isTrue);

      await tester.pump(const Duration(milliseconds: 260));
      env.emit(_bareClearChunk);
      await tester.pump(const Duration(milliseconds: 40));
      expect(
        _sharedCropMatchRatio(
          before,
          await _captureBoundary(tester, env.boundaryKey),
        ),
        greaterThan(0.99),
      );

      env.emit(_buildFullRepaint(30));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 70));

      expect(env.viewKey.currentState!.isHoldingResizeFrame, isFalse);
      final afterRepaint = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, afterRepaint), lessThan(0.95));
    },
  );
}
