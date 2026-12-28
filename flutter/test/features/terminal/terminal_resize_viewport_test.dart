import 'dart:async';
import 'dart:io';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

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

TermState _muxerState({required bool blocked}) => TermState(
  muxer: 'rex',
  tabs: [
    TerminalTab(
      id: 'tab-1',
      title: 'shell',
      active: true,
      status: blocked
          ? const AgentStatus(
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
            )
          : const AgentStatus(state: AgentState.working),
    ),
  ],
);

void main() {
  group('resize presentation hold', () {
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
  });

  group('stable viewport height', () {
setUp(() {
    addTearDown(installNoopWakelock());
  });

  testWidgets(
    'TerminalKeyboardBar.collapsedHeight matches rendered height across row heights and bottom safe padding',
    (tester) async {
      final session = FakeTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('workstation-a'),
        repository: FakeTerminalRepository.immediate(session),
      );
      final focusNode = FocusNode();
      addTearDown(() {
        controller.dispose();
        focusNode.dispose();
      });

      final customRows = [
        TerminalKeyboardRow(
          height: 60.0,
          items: defaultTerminalKeyboardRows.first.items,
        ),
      ];

      for (final (rows, bottomPadding) in [
        (defaultTerminalKeyboardRows, 0.0),
        (defaultTerminalKeyboardRows, 34.0),
        (customRows, 0.0),
        (customRows, 20.0),
        (const <TerminalKeyboardRow>[], 0.0),
      ]) {
        await tester.pumpWidget(
          MaterialApp(
            home: MediaQuery(
              data: MediaQueryData(
                size: const Size(390, 844),
                padding: EdgeInsets.only(bottom: bottomPadding),
              ),
              child: Scaffold(
                body: Align(
                  alignment: Alignment.bottomCenter,
                  child: TerminalKeyboardBar(
                    controller: controller,
                    focusNode: focusNode,
                    palette: AppPalette.catppuccin,
                    brightness: Brightness.dark,
                    rows: rows,
                  ),
                ),
              ),
            ),
          ),
        );
        await tester.pumpAndSettle();

        final renderedHeight = tester
            .getSize(find.byType(TerminalKeyboardBar))
            .height;
        final expectedHeight = TerminalKeyboardBar.collapsedHeight(
          rows: rows,
          bottomSafePadding: bottomPadding,
        );
        expect(
          renderedHeight,
          expectedHeight,
          reason:
              'Mismatch for rows=${rows.length}, bottomPadding=$bottomPadding',
        );
      }
    },
  );

  for (final autoResize in const [false, true]) {
    testWidgets(
      'primary-screen TerminalPage emits zero SSH resizes across compose toggle, '
      'multi-line compose growth, keybar drawer, and blocked keypad (autoResize: $autoResize)',
      (tester) async {
        final wire = ControllableAuxSession(state: _muxerState(blocked: false));
        final repo = FakeTerminalRepository.immediate(wire);
        final workspace = TerminalWorkspaceController(repo);
        workspace.setAutoResize(autoResize);
        addTearDown(workspace.dispose);

        final harness = await pumpTerminalPage(
          tester,
          workspace: workspace,
          host: buildHost('workstation-a'),
          themePreferences: InMemoryThemePreferences(
            ThemePreferences(
              themeMode: ThemeMode.dark,
              palette: ThemeController(InMemoryThemePreferences()).palette,
              terminalAutoResize: autoResize,
            ),
          ),
          wrapApp: (page) => MaterialApp(
            theme: ThemeData(platform: TargetPlatform.iOS),
            home: SizedBox(width: 390, height: 760, child: page),
          ),
        );

        final session = harness.controller;
        for (var i = 0; i < 40; i++) {
          session.writeTerminal('primary line $i\r\n');
        }
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        wire.resizes.clear();
        final initialRows = session.terminal.rows;
        final initialCols = session.terminal.cols;

        // 1. Toggle Compose mode ON.
        await tester.tap(find.byTooltip('Input line'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));
        expect(find.byType(TextField), findsOneWidget);
        expect(wire.resizes, isEmpty);
        expect(session.terminal.rows, initialRows);
        expect(session.terminal.cols, initialCols);

        // 2. Grow compose text across multiple lines (1 -> 4 lines) and clear back.
        final singleLineHeight = tester.getSize(find.byType(TextField)).height;
        await tester.enterText(
          find.byType(TextField),
          'first line of draft\nsecond line of draft\nthird line of draft\nfourth line of draft',
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));
        final multiLineHeight = tester.getSize(find.byType(TextField)).height;
        expect(multiLineHeight, greaterThan(singleLineHeight));
        expect(wire.resizes, isEmpty);
        expect(session.terminal.rows, initialRows);

        await tester.enterText(find.byType(TextField), '');
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));
        expect(wire.resizes, isEmpty);
        expect(session.terminal.rows, initialRows);

        // 3. Toggle Compose mode OFF.
        await tester.tap(find.byTooltip('Hide input line'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));
        expect(find.byType(TextField), findsNothing);
        expect(wire.resizes, isEmpty);
        expect(session.terminal.rows, initialRows);

        // 4. Expand and collapse the 2-row keybar drawer (step through the 140ms AnimatedSize).
        await tester.tap(find.byKey(keyboardBarToggleKey));
        for (var i = 0; i < 4; i++) {
          await tester.pump(const Duration(milliseconds: 50));
        }
        await tester.pump(const Duration(milliseconds: 300));
        expect(find.byKey(keyboardBarArrowsKey), findsOneWidget);
        expect(wire.resizes, isEmpty);
        expect(session.terminal.rows, initialRows);

        await tester.tap(find.byKey(keyboardBarToggleKey));
        for (var i = 0; i < 4; i++) {
          await tester.pump(const Duration(milliseconds: 50));
        }
        await tester.pump(const Duration(milliseconds: 300));
        expect(find.byKey(keyboardBarArrowsKey), findsNothing);
        expect(wire.resizes, isEmpty);
        expect(session.terminal.rows, initialRows);

        // 5. Transition into and out of 2-row TerminalBlockedKeypad.
        wire.state = _muxerState(blocked: true);
        session.refreshState();
        for (var i = 0; i < 4; i++) {
          await tester.pump(const Duration(milliseconds: 50));
        }
        await tester.pump(const Duration(milliseconds: 300));
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(wire.resizes, isEmpty);
        expect(session.terminal.rows, initialRows);

        await tester.tap(find.byKey(keyboardBarExitBlockedKey));
        for (var i = 0; i < 4; i++) {
          await tester.pump(const Duration(milliseconds: 50));
        }
        await tester.pump(const Duration(milliseconds: 300));
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(wire.resizes, isEmpty);
        expect(session.terminal.rows, initialRows);
      },
    );

    testWidgets(
      'landscape height change in TerminalPage still emits SSH resize and reflows rows (autoResize: $autoResize)',
      (tester) async {
        final wire = ControllableAuxSession();
        final repo = FakeTerminalRepository.immediate(wire);
        final workspace = TerminalWorkspaceController(repo);
        workspace.setAutoResize(autoResize);
        addTearDown(workspace.dispose);

        final viewportSize = ValueNotifier<Size>(const Size(390, 760));
        addTearDown(viewportSize.dispose);

        final harness = await pumpTerminalPage(
          tester,
          workspace: workspace,
          host: buildHost('workstation-a'),
          themePreferences: InMemoryThemePreferences(
            ThemePreferences(
              themeMode: ThemeMode.dark,
              palette: ThemeController(InMemoryThemePreferences()).palette,
              terminalAutoResize: autoResize,
            ),
          ),
          wrapApp: (page) => MaterialApp(
            theme: ThemeData(platform: TargetPlatform.iOS),
            home: ValueListenableBuilder<Size>(
              valueListenable: viewportSize,
              builder: (_, size, _) => Align(
                alignment: Alignment.topLeft,
                child: SizedBox(
                  width: size.width,
                  height: size.height,
                  child: page,
                ),
              ),
            ),
          ),
        );

        final session = harness.controller;
        await tester.pump(const Duration(milliseconds: 300));
        wire.resizes.clear();
        final portraitRows = session.terminal.rows;

        // Rotate to landscape (shorter height).
        viewportSize.value = const Size(760, 340);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        expect(wire.resizes, hasLength(1));
        expect(wire.resizes.single.$2, lessThan(portraitRows));
        expect(session.terminal.rows, wire.resizes.single.$2);
        if (!autoResize) {
          expect(wire.resizes.single.$1, defaultLockedTerminalColumns);
        }
      },
    );

    testWidgets(
      'alt-screen TerminalPage compose toggle reflows rows and engages resizeHold without wedging (autoResize: $autoResize)',
      (tester) async {
        final wire = ControllableAuxSession();
        final repo = FakeTerminalRepository.immediate(wire);
        final workspace = TerminalWorkspaceController(repo);
        workspace.setAutoResize(autoResize);
        addTearDown(workspace.dispose);

        final harness = await pumpTerminalPage(
          tester,
          workspace: workspace,
          host: buildHost('workstation-a'),
          themePreferences: InMemoryThemePreferences(
            ThemePreferences(
              themeMode: ThemeMode.dark,
              palette: ThemeController(InMemoryThemePreferences()).palette,
              terminalAutoResize: autoResize,
            ),
          ),
          wrapApp: (page) => MaterialApp(
            theme: ThemeData(platform: TargetPlatform.iOS),
            home: SizedBox(width: 390, height: 760, child: page),
          ),
        );

        final session = harness.controller;
        final initialAltScreen = StringBuffer('\x1b[?1049h');
        for (var i = 0; i < 20; i++) {
          initialAltScreen.write('TUI line $i ================\r\n');
        }
        wire.emitStdout(initialAltScreen.toString());
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));
        expect(session.terminal.activeScreen, TerminalScreen.alternate);

        wire.resizes.clear();
        final altRowsBefore = session.terminal.rows;
        final viewState = tester.state<VtTerminalViewState>(
          find.byType(VtTerminalView),
        );
        expect(viewState.isHoldingResizeFrame, isFalse);

        // Toggle Compose mode ON on alt-screen: rows reflow and resizeHold engages.
        await tester.tap(find.byTooltip('Input line'));
        await tester.pump();
        expect(viewState.isHoldingResizeFrame, isTrue);

        // Advance past 250ms debounce so SSH resize dispatches and notifies hold.
        await tester.pump(const Duration(milliseconds: 260));
        expect(wire.resizes, hasLength(1));
        expect(wire.resizes.single.$2, lessThan(altRowsBefore));
        if (!autoResize) {
          expect(wire.resizes.single.$1, defaultLockedTerminalColumns);
        }

        // Simulate remote TUI clear + redraw: stays held across clear, releases after settle.
        wire.emitStdout('\x1b[2J\x1b[H');
        await tester.pump(const Duration(milliseconds: 20));
        expect(viewState.isHoldingResizeFrame, isTrue);

        final repaint = StringBuffer();
        for (var i = 0; i < 16; i++) {
          repaint.write('TUI redrawn $i ================\r\n');
        }
        repaint.write('\x1b[?25h');
        wire.emitStdout(repaint.toString());
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 80));

        expect(viewState.isHoldingResizeFrame, isFalse);
      },
    );
  }
  });

  group('resize toggle', () {
setUp(() {
    addTearDown(installNoopWakelock());
  });

  group('TerminalSessionController autoResize lock', () {
    test(
      'connects with 120-col pty-req, suppresses remote window-change while autoResize is false, and immediately fits when toggled true',
      () {
        fakeAsync((async) {
          final wire = ControllableAuxSession();
          final repo = FakeTerminalRepository.immediate(wire);
          final controller = TerminalSessionController(
            host: buildHost('wide-node'),
            repository: repo,
            autoResize: false,
          );
          addTearDown(controller.dispose);

          expect(controller.autoResize, isFalse);
          expect(controller.lockedColumns, defaultLockedTerminalColumns);
          expect(controller.terminal.cols, defaultLockedTerminalColumns);

          unawaited(controller.connect());
          async.flushMicrotasks();

          expect(repo.connectCalls, hasLength(1));
          expect(repo.connectCalls.single.columns, defaultLockedTerminalColumns);
          expect(repo.connectCalls.single.keepSize, isTrue);
          expect(wire.resizes, isEmpty);

          // Suppresses remote window-change across viewport resize, flush,
          // forceResize, and app resume while autoResize is false.
          controller.handleViewportResize(44, 28, 780, 1200);
          async.elapse(const Duration(milliseconds: 300));
          expect(wire.resizes, isEmpty);
          expect(controller.terminal.cols, defaultLockedTerminalColumns);

          controller.forceResize();
          expect(wire.resizes, isEmpty);

          unawaited(controller.handleAppResumed());
          async.flushMicrotasks();
          expect(wire.resizes, isEmpty);

          // Record latest phone viewport while locked, then toggle back ON:
          // must resize locally and dispatch immediately (no 250ms wait).
          controller.handleViewportResize(45, 30, 780, 1200);
          expect(wire.resizes, isEmpty);
          expect(controller.terminal.cols, defaultLockedTerminalColumns);

          controller.autoResize = true;
          expect(controller.terminal.cols, 45);
          expect(controller.terminal.rows, 30);
          expect(wire.resizes, hasLength(1));
          expect(wire.resizes.single, (45, 30, 780, 1200));
        });
      },
    );

    test(
      'applies remote TermState cols/rows in non-fit mode without SSH resize, sends release_size on Fit ON -> OFF, and re-focuses on OFF -> ON',
      () async {
        final wire = ControllableAuxSession()
          ..state = const TermState(muxer: 'hc', cols: 180, rows: 48);
        final repo = FakeTerminalRepository.immediate(wire);
        final controller = TerminalSessionController(
          host: buildHost('wide-node'),
          repository: repo,
          autoResize: false,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await pumpEventQueue();

        // Remote geometry from TermState aligns local VT + lockedColumns with zero SSH resize.
        expect(repo.connectCalls.single.keepSize, isTrue);
        expect(controller.lockedColumns, 180);
        expect(controller.terminal.cols, 180);
        expect(controller.terminal.rows, 48);
        expect(wire.resizes, isEmpty);

        // Focus the session, record phone viewport, then toggle Fit OFF -> ON.
        controller.notifyFocus();
        await pumpEventQueue();
        final focusBefore = wire.focusCalls;
        controller.handleViewportResize(45, 30, 780, 1200);
        controller.autoResize = true;
        await pumpEventQueue();

        expect(wire.resizes, [(45, 30, 780, 1200)]);
        expect(wire.focusCalls, greaterThan(focusBefore));

        // Toggle Fit ON -> OFF: sends release_size and no SSH resize.
        wire.resizes.clear();
        controller.autoResize = false;
        await pumpEventQueue();
        expect(wire.releaseSizeCount, 1);
        expect(wire.resizes, isEmpty);
      },
    );
  });

  group('TerminalPage header resize toggle & horizontal pan', () {
    Future<({
      ThemeController themeController,
      TerminalWorkspaceController workspace,
      TerminalSessionController session,
      ControllableAuxSession wire,
      FakeTerminalRepository repo,
      ScrollController verticalScrollController,
    })> pumpPhoneTerminal(
      WidgetTester tester, {
      bool initialAutoResize = false,
    }) async {
      final wire = ControllableAuxSession();
      final repo = FakeTerminalRepository.immediate(wire);
      final workspace = TerminalWorkspaceController(repo);
      workspace.setAutoResize(initialAutoResize);
      addTearDown(workspace.dispose);

      final harness = await pumpTerminalPage(
        tester,
        workspace: workspace,
        host: buildHost('phone-node'),
        themePreferences: InMemoryThemePreferences(
          ThemePreferences(
            themeMode: ThemeMode.dark,
            palette: ThemeController(InMemoryThemePreferences()).palette,
            terminalAutoResize: initialAutoResize,
            terminalInputLineMode: true,
          ),
        ),
        wrapApp: (page) => MaterialApp(
          theme: ThemeData(platform: TargetPlatform.iOS),
          home: SizedBox(width: 390, height: 600, child: page),
        ),
      );

      final verticalScrollController = tester
          .widget<VtTerminalView>(find.byType(VtTerminalView))
          .scrollController!;
      return (
        themeController: harness.themeController,
        workspace: harness.workspace,
        session: harness.controller,
        wire: wire,
        repo: repo,
        verticalScrollController: verticalScrollController,
      );
    }

    testWidgets(
      'defaults to locked width (inactive icon), enables horizontal pan, preserves scroll-to-bottom and input, and toggles Fit width ON (accent active) and back OFF',
      (tester) async {
        final env = await pumpPhoneTerminal(tester);
        final toggleFinder = find.byKey(
          const Key('terminal_header_resize_toggle'),
        );
        final palette = env.themeController.palette;
        final brightness = Theme.of(
          tester.element(toggleFinder),
        ).brightness;

        // Default is OFF (locked 120 cols, non-accent foreground icon,
        // horizontal SingleChildScrollView around VtTerminalView).
        expect(toggleFinder, findsOneWidget);
        expect(env.themeController.terminalAutoResize, isFalse);
        expect(env.session.autoResize, isFalse);
        expect(env.session.terminal.cols, defaultLockedTerminalColumns);
        expect(find.byTooltip('Fit width: OFF (pan)'), findsOneWidget);
        expect(
          tester
              .widget<IconButton>(
                find.descendant(
                  of: toggleFinder,
                  matching: find.byType(IconButton),
                ),
              )
              .color,
          palette.foregroundFor(brightness),
        );
        expect(env.wire.resizes, isEmpty);

        // VtTerminalView is wrapped in a horizontal SingleChildScrollView
        // wider than the 390px phone viewport.
        final horizontalScrollFinder = find.ancestor(
          of: find.byType(VtTerminalView),
          matching: find.byType(SingleChildScrollView),
        );
        expect(horizontalScrollFinder, findsOneWidget);
        final horizontalScrollView = tester.widget<SingleChildScrollView>(
          horizontalScrollFinder,
        );
        expect(horizontalScrollView.scrollDirection, Axis.horizontal);
        final horizontalController = horizontalScrollView.controller!;
        expect(horizontalController.position.maxScrollExtent, greaterThan(0));
        expect(
          tester.getSize(find.byType(VtTerminalView)).width,
          greaterThan(390),
        );

        // Horizontal drag pans smoothly.
        await tester.drag(horizontalScrollFinder, const Offset(-120, 0));
        await tester.pump();
        expect(horizontalController.offset, greaterThan(0));

        // Vertical scroll-to-bottom button still responds when wrapped in the
        // horizontal SingleChildScrollView.
        final buf = StringBuffer();
        for (var i = 0; i < 160; i++) {
          buf.write('wide line $i\r\n');
        }
        env.session.writeTerminal(buf.toString());
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));

        expect(
          env.verticalScrollController.position.maxScrollExtent,
          greaterThan(200),
        );
        env.verticalScrollController.jumpTo(0);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));
        expect(
          tester
              .widget<TerminalScrollToBottomButton>(
                find.byType(TerminalScrollToBottomButton),
              )
              .visible,
          isTrue,
        );

        // Input remains enabled while autoResize is OFF.
        await tester.enterText(find.byType(TextField), 'echo wide');
        await tester.pump();
        await tester.tap(find.byTooltip('Insert without Enter'));
        await tester.pump();
        expect(env.wire.sent.map(String.fromCharCodes), ['echo wide']);

        // Tap header toggle -> ON (Fit mobile active = accent color):
        // removes horizontal SingleChildScrollView and resizes remote PTY
        // immediately to fit the phone viewport.
        await tester.tap(toggleFinder);
        await tester.pump();

        expect(env.themeController.terminalAutoResize, isTrue);
        expect(env.session.autoResize, isTrue);
        expect(find.byTooltip('Fit width: ON'), findsOneWidget);
        expect(find.byType(SnackBar), findsNothing);
        expect(
          tester
              .widget<IconButton>(
                find.descendant(
                  of: toggleFinder,
                  matching: find.byType(IconButton),
                ),
              )
              .color,
          palette.accentFor(brightness),
        );
        expect(
          find.ancestor(
            of: find.byType(VtTerminalView),
            matching: find.byType(SingleChildScrollView),
          ),
          findsNothing,
        );
        final phoneCols = env.session.terminal.cols;
        expect(phoneCols, lessThan(defaultLockedTerminalColumns));
        expect(env.wire.resizes, isNotEmpty);
        expect(env.wire.resizes.last.$1, phoneCols);

        // Tap header toggle -> back OFF without sending another remote resize.
        env.wire.resizes.clear();
        await tester.tap(toggleFinder);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        expect(env.themeController.terminalAutoResize, isFalse);
        expect(env.session.autoResize, isFalse);
        expect(env.session.terminal.cols, defaultLockedTerminalColumns);
        expect(find.byTooltip('Fit width: OFF (pan)'), findsOneWidget);
        expect(find.byType(SnackBar), findsNothing);
        expect(env.wire.resizes, isEmpty);
      },
    );
  });
  });
}
