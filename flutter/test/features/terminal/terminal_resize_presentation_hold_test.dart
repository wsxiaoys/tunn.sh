import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

/// Synthetic fixture shaped like the captured Ink-style SIGWINCH redraw:
/// old-grid partial erase with hidden cursor leaving only the footer row.
const _damageChunk =
    '\x1b[?25l\r\x1b[20A\x1b[J'
    '  43\n\x08\x0844\n\x08\x0845\n\x08\x0846\n'
    '\x1b[?25l\x1b[0 q\r\x1b[19A\x1b[J\x1b[A'
    '\x1b[90m? for shortcuts\x1b[m';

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
        FakeTerminalSession session,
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
    final session = FakeTerminalSession(streaming: true);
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
    'app bridge _sendResize notifies resizeHold so healthy repaint releases after 60ms settle (before 500ms awaitingSend cap)',
    (tester) async {
      final env = await mountConnectedSurface(tester);
      final bg = AppPalette.catppuccin.terminalBackgroundFor(Brightness.dark);

      env.session.emitStdout(_buildInitialScreen(24));
      await tester.pump();
      await tester.pump();

      final before = await _captureBoundary(tester, env.boundaryKey);
      expect(_bodyInkPixels(before, background: bg), greaterThan(500));

      final resizesBefore = env.session.resizes.length;

      // Resize enters awaitingSend hold during the 250ms app-bridge debounce.
      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));
      expect(env.session.resizes.length, resizesBefore);
      final duringDebounce = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, duringDebounce), greaterThan(0.99));

      // Cross the 250ms debounce so TerminalSessionIoBridge._sendResize runs
      // and calls resizeHold.notifyRemoteResizeSent().
      await tester.pump(const Duration(milliseconds: 160));
      expect(env.session.resizes.length, greaterThan(resizesBefore));

      // Damage holds the pre-resize frame; a healthy repaint then releases
      // after the 60ms settle gap (far before the 500ms awaitingSend cap,
      // proving notifyRemoteResizeSent() transitioned the hold state).
      env.session.emitStdout(_damageChunk);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 20));
      final duringErase = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, duringErase), greaterThan(0.99));

      env.session.emitStdout(_buildFullRepaint(30));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 30));
      final beforeSettle = await _captureBoundary(tester, env.boundaryKey);
      expect(_sharedCropMatchRatio(before, beforeSettle), greaterThan(0.99));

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
    'user input via app bridge (readOnly TerminalView) releases hold immediately, while DA query reply does not',
    (tester) async {
      final env = await mountConnectedSurface(tester);
      final bg = AppPalette.catppuccin.terminalBackgroundFor(Brightness.dark);

      env.session.emitStdout(_buildInitialScreen(24));
      await tester.pump();
      await tester.pump();

      final before = await _captureBoundary(tester, env.boundaryKey);
      final resizesBefore = env.session.resizes.length;

      env.sizeNotifier.value = const Size(620, 520);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 260));
      expect(env.session.resizes.length, greaterThan(resizesBefore));

      // Damage + DA query (\x1b[c) which causes Terminal to emit on onOutput.
      env.session.emitStdout('$_damageChunk\x1b[c');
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
          env.session.emitStdoutBytes(bytes);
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
