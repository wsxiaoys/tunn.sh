import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

/// Synthetic fixture shaped like the captured Ink-style SIGWINCH redraw:
/// 1) old-grid partial erase with hidden cursor leaving only the footer row,
/// 2) bare screen+scrollback clear,
/// 3) full repaint restoring body rows and visible cursor.
const _damageChunk =
    '\x1b[?25l\r\x1b[20A\x1b[J'
    '  43\n\x08\x0844\n\x08\x0845\n\x08\x0846\n'
    '\x1b[?25l\x1b[0 q\r\x1b[19A\x1b[J\x1b[A'
    '\x1b[90m? for shortcuts\x1b[m';

const _bareClearChunk = '\x1b[2J\x1b[3J\x1b[H';

String _buildFullRepaint(int lineCount, {String prefix = 'REPAINTED'}) {
  final buf = StringBuffer();
  for (var i = 0; i < lineCount; i++) {
    buf.write('$prefix row ${i.toString().padLeft(2, '0')} '
        '========================================\r\n');
  }
  buf.write('\x1b[?25h');
  return buf.toString();
}

String _buildInitialScreen(int lineCount, {String prefix = 'INITIAL'}) {
  final buf = StringBuffer();
  for (var i = 0; i < lineCount; i++) {
    buf.write('$prefix line ${i.toString().padLeft(2, '0')} '
        '########################################\r\n');
  }
  return buf.toString();
}

class _StreamingFakeSession implements SshTerminalSession {
  final _stdout = StreamController<List<int>>.broadcast();
  final _done = Completer<void>();
  final resizes = <(int, int, int, int)>[];
  final sent = <String>[];
  bool alive = true;

  void emit(String text) {
    _stdout.add(utf8.encode(text));
  }

  void emitBytes(List<int> bytes) {
    _stdout.add(bytes);
  }

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Stream<List<int>> get stdout => _stdout.stream;

  @override
  Future<void> close() async {
    alive = false;
    if (!_done.isCompleted) {
      _done.complete();
    }
    await _stdout.close();
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {
    resizes.add((columns, rows, pixelWidth, pixelHeight));
  }

  @override
  Future<void> send(List<int> data) async {
    sent.add(utf8.decode(data, allowMalformed: true));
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
  final boundary =
      tester.renderObject<RenderRepaintBoundary>(find.byKey(boundaryKey));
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

/// Counts pixels in the top [yEndFraction] of [frame] that differ from the
/// top-right background pixel (robust to palette choice).
int _bodyInkPixels(
  _CapturedFrame frame, {
  double yStartFraction = 0.05,
  double yEndFraction = 0.72,
  Color? background,
}) {
  final bgR = background != null
      ? (background.r * 255).round()
      : frame.rgba[(frame.width - 1) * 4];
  final bgG = background != null
      ? (background.g * 255).round()
      : frame.rgba[(frame.width - 1) * 4 + 1];
  final bgB = background != null
      ? (background.b * 255).round()
      : frame.rgba[(frame.width - 1) * 4 + 2];

  final y0 = (frame.height * yStartFraction).floor();
  final y1 = (frame.height * yEndFraction).floor();
  var count = 0;
  for (var y = y0; y < y1; y++) {
    final rowOff = y * frame.width * 4;
    for (var x = 0; x < frame.width; x++) {
      final off = rowOff + x * 4;
      if ((frame.rgba[off] - bgR).abs() > 8 ||
          (frame.rgba[off + 1] - bgG).abs() > 8 ||
          (frame.rgba[off + 2] - bgB).abs() > 8) {
        count++;
      }
    }
  }
  return count;
}

/// Fraction of pixels in the shared top-left crop `(minW x minH)` that match
/// identically between [a] and [b].
double _sharedCropMatchRatio(_CapturedFrame a, _CapturedFrame b) {
  final w = a.width < b.width ? a.width : b.width;
  final h = a.height < b.height ? a.height : b.height;
  var matching = 0;
  final total = w * h;
  if (total == 0) {
    return 1.0;
  }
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

void main() {
  Future<
      ({
        TerminalSessionController controller,
        _StreamingFakeSession session,
        ValueNotifier<Size> sizeNotifier,
        ValueNotifier<double> fontSizeNotifier,
        ScrollController scrollController,
        GlobalKey boundaryKey,
      })> mountConnectedSurface(
    WidgetTester tester, {
    Size initialSize = const Size(440, 380),
    double initialFontSize = 14,
    bool readOnly = true,
    bool connect = true,
  }) async {
    final session = _StreamingFakeSession();
    final controller = TerminalSessionController(
      host: buildHost('resize-hold-node'),
      repository: connect
          ? FakeTerminalRepository.immediate(session)
          : FakeTerminalRepository.pending(),
    );
    final sizeNotifier = ValueNotifier<Size>(initialSize);
    final fontSizeNotifier = ValueNotifier<double>(initialFontSize);
    final scrollController = ScrollController();
    final focusNode = FocusNode();
    final boundaryKey = GlobalKey();

    addTearDown(() async {
      // Clear pending timers before widget teardown.
      await tester.pumpWidget(const SizedBox.shrink());
      controller.dispose();
      await session.close();
      sizeNotifier.dispose();
      fontSizeNotifier.dispose();
      scrollController.dispose();
      focusNode.dispose();
    });

    await tester.pumpWidget(
      WidgetsApp(
        color: const Color(0xFF000000),
        builder: (_, _) => ValueListenableBuilder<Size>(
          valueListenable: sizeNotifier,
          builder: (_, boxSize, _) => ValueListenableBuilder<double>(
            valueListenable: fontSizeNotifier,
            builder: (_, fontSize, _) => Align(
              alignment: Alignment.topLeft,
              child: RepaintBoundary(
                key: boundaryKey,
                child: SizedBox(
                  width: boxSize.width,
                  height: boxSize.height,
                  child: TerminalSurface(
                    session: controller,
                    palette: AppPalette.catppuccin,
                    brightness: Brightness.dark,
                    fontFamily: 'monospace',
                    fontSize: fontSize,
                    onFontSizeChanged: (_) {},
                    terminalMouseInput: false,
                    focusNode: focusNode,
                    scrollController: scrollController,
                    readOnly: readOnly,
                  ),
                ),
              ),
            ),
          ),
        ),
      ),
    );

    if (connect) {
      await tester.pump();
      await tester.pump();
      expect(controller.isConnected, isTrue);
    } else {
      await tester.pump();
    }

    return (
      controller: controller,
      session: session,
      sizeNotifier: sizeNotifier,
      fontSizeNotifier: fontSizeNotifier,
      scrollController: scrollController,
      boundaryKey: boundaryKey,
    );
  }

  testWidgets(
    'synthetic Ink-style resize: holds pre-resize frame across erase + bare clear, releases 60ms after repaint',
    (tester) async {
      final env = await mountConnectedSurface(tester);
      final bg = AppPalette.catppuccin.terminalBackgroundFor(Brightness.dark);

      env.session.emit(_buildInitialScreen(24));
      await tester.pump();
      await tester.pump();

      final before = await _captureBoundary(tester, env.boundaryKey);
      final beforeInk = _bodyInkPixels(before, background: bg);
      expect(beforeInk, greaterThan(500));

      // Client-initiated resize (e.g. orientation / desktop <-> phone).
      final resizesBefore = env.session.resizes.length;
      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();

      // Still inside the 250ms bridge debounce: pre-resize frame must remain.
      final duringDebounce = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, duringDebounce), greaterThan(0.99));

      // Advance past the 250ms debounce so _sendResize dispatches SIGWINCH.
      await tester.pump(const Duration(milliseconds: 260));
      expect(env.session.resizes.length, greaterThan(resizesBefore));

      // Remote app emits destructive old-grid partial erase and goes quiet 150ms.
      env.session.emit(_damageChunk);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 150));

      final duringErase = await _captureBoundary(tester, env.boundaryKey);
      expect(
        _bodyInkPixels(duringErase, background: bg),
        greaterThan(500),
        reason: 'viewport must not flash blank during the 150ms erase pause',
      );
      expect(_sharedCropMatchRatio(before, duringErase), greaterThan(0.99));

      // Remote app emits bare clear (\x1b[2J\x1b[3J\x1b[H), then 2ms later full repaint.
      env.session.emit(_bareClearChunk);
      await tester.pump(const Duration(milliseconds: 2));

      final duringBareClear = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, duringBareClear), greaterThan(0.99));

      env.session.emit(_buildFullRepaint(30));
      await tester.pump();

      // Still within the 60ms healthy settle gap.
      await tester.pump(const Duration(milliseconds: 30));
      final beforeSettle = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, beforeSettle), greaterThan(0.99));

      // Cross the 60ms healthy settle gap -> hold releases and paints the new frame.
      await tester.pump(const Duration(milliseconds: 40));
      final afterRepaint = await _captureBoundary(tester, env.boundaryKey);
      expect(_bodyInkPixels(afterRepaint, background: bg), greaterThan(500));
      expect(
        _sharedCropMatchRatio(before, afterRepaint),
        lessThan(0.95),
        reason: 'released frame must paint the repainted live buffer',
      );
    },
  );

  testWidgets(
    'degraded 240ms settle gap: stays held past 60ms while erased, releases after 240ms',
    (tester) async {
      final env = await mountConnectedSurface(tester);
      final bg = AppPalette.catppuccin.terminalBackgroundFor(Brightness.dark);

      env.session.emit(_buildInitialScreen(24));
      await tester.pump();
      await tester.pump();

      final before = await _captureBoundary(tester, env.boundaryKey);
      expect(_bodyInkPixels(before, background: bg), greaterThan(500));

      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));

      env.session.emit(_damageChunk);
      await tester.pump();

      // At 120ms (past healthy 60ms, before degraded 240ms): must still hold.
      await tester.pump(const Duration(milliseconds: 120));
      final at120 = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, at120), greaterThan(0.99));

      // At 200ms (still < 240ms): must still hold.
      await tester.pump(const Duration(milliseconds: 80));
      final at200 = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, at200), greaterThan(0.99));

      // Cross 240ms -> degraded settle releases and shows the live buffer.
      await tester.pump(const Duration(milliseconds: 60));
      final afterDegraded = await _captureBoundary(tester, env.boundaryKey);
      expect(_bodyInkPixels(afterDegraded, background: bg), lessThan(200));
    },
  );

  testWidgets(
    '1000ms hard cap: releases even when degraded chunks keep resetting the settle timer',
    (tester) async {
      final env = await mountConnectedSurface(tester);
      final bg = AppPalette.catppuccin.terminalBackgroundFor(Brightness.dark);

      env.session.emit(_buildInitialScreen(24));
      await tester.pump();
      await tester.pump();

      final before = await _captureBoundary(tester, env.boundaryKey);
      expect(_bodyInkPixels(before, background: bg), greaterThan(500));

      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));

      // Keep feeding degraded chunks every 150ms so the 240ms gap never expires.
      for (var elapsed = 0; elapsed < 900; elapsed += 150) {
        env.session.emit(_damageChunk);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 150));
      }

      // At 900ms after send: still held.
      final at900 = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, at900), greaterThan(0.99));

      // Push past the 1000ms hard cap.
      await tester.pump(const Duration(milliseconds: 150));
      final afterCap = await _captureBoundary(tester, env.boundaryKey);
      expect(_bodyInkPixels(afterCap, background: bg), lessThan(200));
    },
  );

  testWidgets(
    'user input via app bridge (readOnly TerminalView) releases hold immediately, while DA query reply does not',
    (tester) async {
      final env = await mountConnectedSurface(tester);
      final bg = AppPalette.catppuccin.terminalBackgroundFor(Brightness.dark);

      env.session.emit(_buildInitialScreen(24));
      await tester.pump();
      await tester.pump();

      final before = await _captureBoundary(tester, env.boundaryKey);

      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));

      // Damage + DA query (\x1b[c) which causes Terminal to emit on onOutput.
      env.session.emit('$_damageChunk\x1b[c');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 20));

      // Protocol reply on onOutput must NOT release the hold.
      final afterDaReply = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, afterDaReply), greaterThan(0.99));

      // Real user input via the app-layer bridge releases immediately.
      env.controller.sendText('x');
      await tester.pump();

      final afterInput = await _captureBoundary(tester, env.boundaryKey);
      expect(_bodyInkPixels(afterInput, background: bg), lessThan(200));
    },
  );

  testWidgets(
    'user scroll releases hold immediately',
    (tester) async {
      final env = await mountConnectedSurface(tester);

      env.session.emit(_buildInitialScreen(80));
      await tester.pump();
      await tester.pump();

      final before = await _captureBoundary(tester, env.boundaryKey);

      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));

      env.session.emit(_damageChunk);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 20));

      final whileHeld = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, whileHeld), greaterThan(0.99));

      // User drags to scroll up -> releases immediately and shows scrolled live buffer.
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 120));
      await tester.pump();

      final afterScroll = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, afterScroll), lessThan(0.95));
      // Drain VtTerminalView's gesture recognizer timer before teardown.
      await tester.pump(const Duration(milliseconds: 500));
    },
  );

  testWidgets(
    'scrolled-up user is NOT yanked to the bottom when hold releases after transient clear + repaint',
    (tester) async {
      final env = await mountConnectedSurface(tester);

      env.session.emit(_buildInitialScreen(120));
      await tester.pump();
      await tester.pump();

      final initialMax = env.scrollController.position.maxScrollExtent;
      expect(initialMax, greaterThan(500));

      // User scrolls up near the top of scrollback (well below post-resize max).
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 260));
      await tester.pumpAndSettle();
      env.scrollController.jumpTo(120);
      await tester.pump();
      expect(env.scrollController.offset, closeTo(120, 1.0));

      final viewState = tester.state<VtTerminalViewState>(
        find.byType(VtTerminalView),
      );
      expect(viewState.isStickingToBottom, isFalse, reason: 'step 0: stickToBottom');

      // Trigger resize hold.
      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      expect(viewState.isStickingToBottom, isFalse, reason: 'step 1: stickToBottom');
      expect(
        env.scrollController.offset,
        closeTo(120, 1.0),
        reason: 'step 1: after resize layout',
      );
      await tester.pump(const Duration(milliseconds: 260));
      expect(viewState.isStickingToBottom, isFalse, reason: 'step 2: stickToBottom');
      expect(
        env.scrollController.offset,
        closeTo(120, 1.0),
        reason: 'step 2: after 260ms debounce',
      );

      // Transient erase + bare clear + full repaint with scrollback.
      env.session.emit(_damageChunk);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));
      expect(viewState.isStickingToBottom, isFalse, reason: 'step 3: stickToBottom');
      expect(
        env.scrollController.offset,
        closeTo(120, 1.0),
        reason: 'step 3: after damage',
      );

      env.session.emit(_bareClearChunk);
      await tester.pump(const Duration(milliseconds: 2));
      env.session.emit(_buildFullRepaint(90));
      await tester.pump();
      expect(viewState.isStickingToBottom, isFalse, reason: 'step 4: stickToBottom');
      expect(
        env.scrollController.offset,
        closeTo(120, 1.0),
        reason: 'step 4: after bare clear + repaint before release',
      );

      // Wait for healthy 60ms release.
      await tester.pump(const Duration(milliseconds: 80));
      expect(viewState.isStickingToBottom, isFalse, reason: 'step 5: stickToBottom');

      final newMax = env.scrollController.position.maxScrollExtent;
      expect(newMax, greaterThan(200));
      expect(
        env.scrollController.offset,
        lessThan(newMax - 100),
        reason: 'scrolled-up user must not be yanked to bottom on hold release',
      );

      // Subsequent output must still not yank the user to the bottom.
      env.session.emit(_buildFullRepaint(10, prefix: 'LATER'));
      await tester.pump();
      expect(
        env.scrollController.offset,
        lessThan(env.scrollController.position.maxScrollExtent - 100),
      );
    },
  );

  testWidgets(
    'benign resize with no live session does not hold past the next frame',
    (tester) async {
      final env = await mountConnectedSurface(tester, connect: false);
      final bg = AppPalette.catppuccin.terminalBackgroundFor(Brightness.dark);
      // No live session: write directly to terminal buffer.
      env.controller.writeTerminal(_buildInitialScreen(24));
      await tester.pump();

      final before = await _captureBoundary(tester, env.boundaryKey);
      final beforeInk = _bodyInkPixels(before, background: bg);
      expect(beforeInk, greaterThan(500));

      // Resize while no live session is attached -> must release immediately.
      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();

      // Mutate buffer right away and pump 1 frame: live buffer must paint immediately.
      env.controller.writeTerminal('\x1b[2J\x1b[Hdone\r\n');
      await tester.pump();

      final after = await _captureBoundary(tester, env.boundaryKey);
      expect(_bodyInkPixels(after, background: bg), lessThan(beforeInk ~/ 10));
    },
  );

  testWidgets(
    'font-size change captures pre-resize frame before cellSize mutates and holds across erase until repaint',
    (tester) async {
      final env = await mountConnectedSurface(tester);
      final bg = AppPalette.catppuccin.terminalBackgroundFor(Brightness.dark);

      env.session.emit(_buildInitialScreen(24));
      await tester.pump();
      await tester.pump();

      final before = await _captureBoundary(tester, env.boundaryKey);
      expect(_bodyInkPixels(before, background: bg), greaterThan(500));

      // Change font size (triggers set textStyle before performLayout).
      env.fontSizeNotifier.value = 11;
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));

      env.session.emit(_damageChunk);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 150));

      final duringErase = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, duringErase), greaterThan(0.99));

      env.session.emit('$_bareClearChunk${_buildFullRepaint(32)}');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 70));

      final afterRepaint = await _captureBoundary(tester, env.boundaryKey);
      expect(_bodyInkPixels(afterRepaint, background: bg), greaterThan(500));
      expect(_sharedCropMatchRatio(before, afterRepaint), lessThan(0.95));
    },
  );

  testWidgets(
    'DEC Mode 2026 cooperation: never releases while a synchronized-output block is open',
    (tester) async {
      final env = await mountConnectedSurface(tester);

      env.session.emit(_buildInitialScreen(24));
      await tester.pump();
      await tester.pump();

      final before = await _captureBoundary(tester, env.boundaryKey);

      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));

      // Healthy chunk arms the 60ms settle timer.
      env.session.emit(_buildFullRepaint(24, prefix: 'FIRST'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 40));

      // Before the 60ms timer fires, open an unclosed DEC 2026 block.
      env.session.emit('\x1b[?2026h\x1b[2J\x1b[H');
      await tester.pump();

      // Advance past the original 60ms settle timer while 2026 is still open.
      await tester.pump(const Duration(milliseconds: 40));
      final duringSync = await _captureBoundary(tester, env.boundaryKey);
      expect(
        _sharedCropMatchRatio(before, duringSync),
        greaterThan(0.99),
        reason: 'must not release mid-2026 batch',
      );

      // Close 2026 with full repaint -> releases after 60ms settle gap.
      env.session.emit('${_buildFullRepaint(28, prefix: 'SECOND')}\x1b[?2026l');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 70));

      final afterSync = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, afterSync), lessThan(0.95));
    },
  );

  final capturePath = Platform.environment['RESIZE_CAPTURE_PATH'];
  if (capturePath != null && File(capturePath).existsSync()) {
    testWidgets(
      'real capture replay never blanks the body across SIGWINCH',
      (tester) async {
        final env = await mountConnectedSurface(
          tester,
          initialSize: const Size(660, 420),
          initialFontSize: 13,
        );
        final bg = AppPalette.catppuccin.terminalBackgroundFor(Brightness.dark);

        final raw = File(capturePath).readAsBytesSync();
        final bd = ByteData.sublistView(raw);
        final chunks = <(double, Uint8List)>[];
        var off = 0;
        while (off + 12 <= raw.length) {
          final t = bd.getFloat64(off, Endian.little);
          final len = bd.getUint32(off + 8, Endian.little);
          off += 12;
          chunks.add((t, raw.sublist(off, off + len)));
          off += len;
        }

        // Feed pre-resize chunks (first 9s), resize, then replay post-resize chunks.
        var resized = false;
        var prevT = 0.0;
        var minBodyInkAfterResize = 1 << 30;
        for (final (t, bytes) in chunks) {
          if (!resized && t >= 9.0) {
            await tester.pump();
            env.sizeNotifier.value = const Size(980, 580);
            await tester.pump();
            await tester.pump(const Duration(milliseconds: 260));
            resized = true;
            prevT = t;
          }
          if (resized) {
            final dtMs = ((t - prevT) * 1000).round().clamp(1, 500);
            await tester.pump(Duration(milliseconds: dtMs));
            prevT = t;
          }
          env.session.emitBytes(bytes);
          await tester.pump();
          if (resized) {
            final frame = await _captureBoundary(tester, env.boundaryKey);
            final ink = _bodyInkPixels(frame, background: bg);
            if (ink < minBodyInkAfterResize) {
              minBodyInkAfterResize = ink;
            }
          }
        }
        await tester.pump(const Duration(milliseconds: 300));
        expect(minBodyInkAfterResize, greaterThan(500));
      },
    );
  }
}
