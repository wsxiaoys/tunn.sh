import 'dart:convert';
import 'dart:math' as math;
import 'dart:typed_data';

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

class _VtBox {
  _VtBox()
    : terminal = VtTerminal(cols: 80, rows: 24)
        ..scrollbackMaxBytes = null
        ..scrollbackMaxLines = 10000;

  final VtTerminal terminal;
  final ChangeNotifier repaint = ChangeNotifier();

  void write(String s) {
    terminal.write(Uint8List.fromList(utf8.encode(s)));
    repaint.notifyListeners();
  }

  void writeLines(int count, {String prefix = 'line'}) {
    final buf = StringBuffer();
    for (var i = 0; i < count; i++) {
      buf.write('$prefix $i\r\n');
    }
    write(buf.toString());
  }

  void fullReset() {
    terminal.reset();
    repaint.notifyListeners();
  }

  void dispose() {
    repaint.dispose();
    terminal.dispose();
  }
}

void _writeSessionLines(
  TerminalSessionController session,
  int count, {
  String prefix = 'line',
}) {
  final buf = StringBuffer();
  for (var i = 0; i < count; i++) {
    buf.write('$prefix $i\r\n');
  }
  session.writeTerminal(buf.toString());
}

void _expectAtBottom(ScrollController sc) =>
    expect(sc.offset, closeTo(sc.position.maxScrollExtent, 0.5));

Future<void> _pumpFlingFrames(WidgetTester tester) async {
  for (var i = 0; i < 60; i++) {
    await tester.pump(const Duration(milliseconds: 16));
  }
}

Future<
  ({
    TerminalWorkspaceController workspace,
    TerminalSessionController session,
    ScrollController scrollController,
    VtTerminalViewState viewState,
  })
>
_pumpIosTerminalPage(
  WidgetTester tester, {
  bool? inputLineMode,
  int lines = 0,
  String prefix = 'line',
}) async {
  addTearDown(installNoopWakelock());
  final harness = await pumpTerminalPage(
    tester,
    hostName: 'agent-node',
    inputLineMode: inputLineMode,
    theme: ThemeData(platform: TargetPlatform.iOS),
    viewportSize: const Size(390, 600),
  );
  if (lines > 0) {
    _writeSessionLines(harness.controller, lines, prefix: prefix);
    await tester.pump();
  }
  final sc = tester.widget<VtTerminalView>(find.byType(VtTerminalView)).scrollController!;
  final vs = tester.state<VtTerminalViewState>(find.byType(VtTerminalView));
  return (
    workspace: harness.workspace,
    session: harness.controller,
    scrollController: sc,
    viewState: vs,
  );
}

void main() {
  final iosTheme = ThemeData(platform: TargetPlatform.iOS);

  group('scroll-to-bottom stickiness', () {
    Future<
      ({
        _VtBox box,
        VtTerminal terminal,
        ScrollController scrollController,
        ValueNotifier<double> heightNotifier,
      })
    >
    pumpVtSurface(
      WidgetTester tester, {
      int lines = 0,
      String prefix = 'line',
      double height = 500,
      bool resizable = false,
    }) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      if (lines > 0) box.writeLines(lines, prefix: prefix);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);
      final heightNotifier = ValueNotifier<double>(height);
      addTearDown(heightNotifier.dispose);

      Widget buildView(double h) => SizedBox(
        width: 390,
        height: h,
        child: VtTerminalView(
          box.terminal,
          repaint: box.repaint,
          scrollController: scrollController,
          readOnly: true,
        ),
      );

      await pumpTerminalApp(
        tester,
        resizable
            ? ValueListenableBuilder<double>(
                valueListenable: heightNotifier,
                builder: (_, h, _) => buildView(h),
              )
            : buildView(height),
        theme: iosTheme,
      );
      return (
        box: box,
        terminal: box.terminal,
        scrollController: scrollController,
        heightNotifier: heightNotifier,
      );
    }

    testWidgets('iOS: stays stuck to bottom when buffer clears and new output streams in', (
      tester,
    ) async {
      final s = await pumpVtSurface(tester, lines: 100, prefix: 'old');
      _expectAtBottom(s.scrollController);
      expect(s.scrollController.position.maxScrollExtent, greaterThan(0));

      s.box.write('\x1b[2J\x1b[3J\x1b[H');
      await tester.pump();
      s.box.writeLines(80, prefix: 'agent');
      await pumpTransition(tester);

      expect(s.scrollController.position.maxScrollExtent, greaterThan(0));
      _expectAtBottom(s.scrollController);
    });

    testWidgets('iOS: stays stuck to bottom when viewport grows or steps via AnimatedSize and new output arrives', (
      tester,
    ) async {
      final s = await pumpVtSurface(tester, lines: 100, prefix: 'old', resizable: true);
      _expectAtBottom(s.scrollController);

      // Single viewport growth (e.g. compose bar hides as blocked keypad appears).
      s.heightNotifier.value = 560;
      await tester.pump();
      s.box.writeLines(25, prefix: 'prompt');
      await pumpTransition(tester);
      _expectAtBottom(s.scrollController);

      // AnimatedSize shrink-then-grow across frames.
      for (final h in const [525.0, 510.0, 520.0, 535.0, 550.0]) {
        s.heightNotifier.value = h;
        await tester.pump(const Duration(milliseconds: 16));
      }
      s.box.writeLines(20, prefix: 'blocked');
      await pumpTransition(tester, duration: const Duration(milliseconds: 200));
      _expectAtBottom(s.scrollController);
    });

    testWidgets('user scroll up disengages stick-to-bottom until scrolled back to bottom', (
      tester,
    ) async {
      final s = await pumpVtSurface(tester, lines: 100);
      final sc = s.scrollController;
      final initialMax = sc.position.maxScrollExtent;
      _expectAtBottom(sc);

      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await pumpTransition(tester);
      final scrolledUpOffset = sc.offset;
      expect(scrolledUpOffset, lessThan(initialMax - 50));

      s.box.writeLines(10, prefix: 'more');
      await tester.pump();
      expect(sc.offset, closeTo(scrolledUpOffset, 0.5));

      sc.jumpTo(sc.position.maxScrollExtent);
      await tester.pump();
      s.box.writeLines(10, prefix: 'tail');
      await tester.pump();
      _expectAtBottom(sc);
    });

    testWidgets('jumpTo stale maxScrollExtent after pending output preserves stick-to-bottom', (
      tester,
    ) async {
      final s = await pumpVtSurface(tester, lines: 100);
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await pumpTransition(tester);

      s.box.writeLines(20, prefix: 'pending');
      s.scrollController.jumpTo(s.scrollController.position.maxScrollExtent);
      await tester.pump();
      _expectAtBottom(s.scrollController);
    });

    testWidgets('iOS: external entry onto already-open tab snaps to bottom and re-arms follow without a tab change', (
      tester,
    ) async {
      final env = await _pumpIosTerminalPage(tester, inputLineMode: true, lines: 155, prefix: 'agent');
      final initialMax = env.scrollController.position.maxScrollExtent;
      expect(initialMax, greaterThan(0));
      _expectAtBottom(env.scrollController);

      await tester.drag(find.byType(TerminalSurface), const Offset(0, 200));
      await pumpTransition(tester);
      expect(env.scrollController.offset, lessThan(initialMax - 50));

      env.session.requestSnapToBottom();
      await tester.pump();
      await tester.pump();
      _expectAtBottom(env.scrollController);

      _writeSessionLines(env.session, 40, prefix: 'after-entry');
      await tester.pump();
      _expectAtBottom(env.scrollController);
    });

    testWidgets('iOS: bottom-edge fling outward settles at maxScrollExtent and keeps following new output', (
      tester,
    ) async {
      final s = await pumpVtSurface(tester, lines: 155);
      _expectAtBottom(s.scrollController);

      await tester.fling(find.byType(VtTerminalView), const Offset(0, -200), 800);
      await _pumpFlingFrames(tester);
      _expectAtBottom(s.scrollController);

      s.box.writeLines(40, prefix: 'tail');
      await tester.pump();
      _expectAtBottom(s.scrollController);
    });

    testWidgets('iOS: user fling up into scrollback disengages follow (gesture direction)', (
      tester,
    ) async {
      final s = await pumpVtSurface(tester, lines: 155);
      final sc = s.scrollController;
      final max = sc.position.maxScrollExtent;
      _expectAtBottom(sc);

      await tester.fling(find.byType(VtTerminalView), const Offset(0, 200), 800);
      await _pumpFlingFrames(tester);
      final scrolledUp = sc.offset;
      expect(scrolledUp, lessThan(max - 50));

      s.box.writeLines(40, prefix: 'up-tail');
      await tester.pump();
      await tester.pump();
      expect(sc.offset, closeTo(scrolledUp, 0.5));
    });

    testWidgets('iOS: in-flight ballistic without user scroll cannot clear follow or drag off bottom', (
      tester,
    ) async {
      final s = await pumpVtSurface(tester, lines: 155);
      _expectAtBottom(s.scrollController);

      (s.scrollController.position as ScrollPositionWithSingleContext).goBallistic(-800);
      await _pumpFlingFrames(tester);
      _expectAtBottom(s.scrollController);

      s.box.writeLines(40, prefix: 'ballistic-tail');
      await tester.pump();
      _expectAtBottom(s.scrollController);
    });

    testWidgets('iOS: compose open + keyboard resize + CSI 2J/3J/H redraw across frames while scrolled slightly up lands at bottom', (
      tester,
    ) async {
      addTearDown(tester.view.resetViewInsets);
      final env = await _pumpIosTerminalPage(tester, inputLineMode: true, lines: 120);
      final sc = env.scrollController;
      expect(sc.position.maxScrollExtent, greaterThan(0));
      _expectAtBottom(sc);

      // Case A: slightly scrolled up + keyboard resize + empty chunk 1 + chunk 2 redraw.
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 60));
      await pumpTransition(tester);
      expect(sc.offset, lessThan(sc.position.maxScrollExtent - 10));

      final composeField = find.byType(TextField);
      await tester.tap(composeField);
      await tester.pump();
      await tester.enterText(composeField, 'hello');
      tester.view.viewInsets = const FakeViewPadding(bottom: 260);
      await tester.pump();

      env.session.writeTerminal('\x1b[2J\x1b[3J\x1b[H');
      await tester.pump();
      _writeSessionLines(env.session, 120, prefix: 'redrawA');
      env.session.writeTerminal('prompt > ');
      await tester.pump();
      expect(sc.position.maxScrollExtent, greaterThan(0));
      _expectAtBottom(sc);

      // Case B: scrolled well up, CSI 2J/3J/H WITH partial lines in chunk 1 (isolates scrollbackResetRevision).
      sc.jumpTo(100);
      await tester.pump();
      expect(sc.offset, closeTo(100, 0.5));

      env.session.writeTerminal('\x1b[2J\x1b[3J\x1b[H');
      _writeSessionLines(env.session, 40, prefix: 'partial');
      await tester.pump();
      expect(sc.position.maxScrollExtent, greaterThan(100));
      _expectAtBottom(sc);

      _writeSessionLines(env.session, 80, prefix: 'redrawB');
      env.session.writeTerminal('prompt > ');
      await tester.pump();
      expect(sc.position.maxScrollExtent, greaterThan(0));
      _expectAtBottom(sc);
    });

    testWidgets('iOS: scrolled up + fullReset + replay, and alt-screen enter/exit land at bottom', (
      tester,
    ) async {
      final s = await pumpVtSurface(tester, lines: 120, prefix: 'old');
      final sc = s.scrollController;

      // 1) fullReset + replay.
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await pumpTransition(tester);
      expect(sc.offset, lessThan(sc.position.maxScrollExtent - 50));

      s.box.fullReset();
      await tester.pump();
      s.box.writeLines(120, prefix: 'replay');
      await tester.pump();
      expect(sc.position.maxScrollExtent, greaterThan(0));
      _expectAtBottom(sc);

      // 2) Alt-screen enter and exit.
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await pumpTransition(tester);
      expect(sc.offset, lessThan(sc.position.maxScrollExtent - 50));

      s.box.write('\x1b[?1049halt screen content\r\n');
      await tester.pump();
      expect(sc.position.maxScrollExtent, 0.0);
      expect(sc.offset, 0.0);

      s.box.write('\x1b[?1049l');
      await tester.pump();
      expect(sc.position.maxScrollExtent, greaterThan(0));
      _expectAtBottom(sc);

      s.box.writeLines(20, prefix: 'after-alt');
      await tester.pump();
      _expectAtBottom(sc);
    });

    testWidgets('iOS: viewport growth clamping to bottom re-arms follow; far-up scroll without clamping stays scrolled up', (
      tester,
    ) async {
      final s = await pumpVtSurface(tester, lines: 120, height: 400, resizable: true);
      final sc = s.scrollController;
      final viewState = tester.state<VtTerminalViewState>(find.byType(VtTerminalView));

      // Far up: small viewport growth does not clamp, preserves reading position.
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 300));
      await pumpTransition(tester);
      final farUpOffset = sc.offset;
      expect(farUpOffset, lessThan(sc.position.maxScrollExtent - 150));
      expect(viewState.isStickingToBottom, isFalse);

      s.heightNotifier.value = 460;
      await tester.pump();
      expect(viewState.isStickingToBottom, isFalse);
      expect(sc.offset, closeTo(farUpOffset, 0.5));

      s.box.writeLines(15, prefix: 'while-far-up');
      await tester.pump();
      expect(sc.offset, closeTo(farUpOffset, 0.5));

      // Slightly up: large growth clamps to bottom and re-arms follow.
      s.heightNotifier.value = 400;
      await tester.pump();
      viewState.scrollToBottom();
      await tester.pump();

      await tester.drag(find.byType(VtTerminalView), const Offset(0, 80));
      await pumpTransition(tester);
      expect(sc.offset, lessThan(sc.position.maxScrollExtent - 20));
      expect(viewState.isStickingToBottom, isFalse);

      s.heightNotifier.value = 540;
      await tester.pump();
      expect(viewState.isStickingToBottom, isTrue);
      _expectAtBottom(sc);

      s.box.writeLines(20, prefix: 'after-clamp');
      await tester.pump();
      _expectAtBottom(sc);
    });

    testWidgets('iOS: TerminalPage requestSnapToBottom when pixels == maxScrollExtent == 0 re-arms follow for replay', (
      tester,
    ) async {
      final env = await _pumpIosTerminalPage(tester, inputLineMode: true);
      expect(env.scrollController.offset, 0.0);
      expect(env.scrollController.position.maxScrollExtent, 0.0);

      env.session.requestSnapToBottom();
      await tester.pump();
      await tester.pump();
      expect(env.viewState.isStickingToBottom, isTrue);

      _writeSessionLines(env.session, 120, prefix: 'replay');
      await tester.pump();
      expect(env.scrollController.position.maxScrollExtent, greaterThan(0));
      _expectAtBottom(env.scrollController);
    });

    testWidgets('scrollToBottom() before content dimensions are laid out does not throw and arms follow-bottom', (
      tester,
    ) async {
      final box = _VtBox()..writeLines(120, prefix: 'prelayout');
      addTearDown(box.dispose);
      final sc = ScrollController();
      addTearDown(sc.dispose);
      final viewKey = GlobalKey<VtTerminalViewState>();
      var invokedPreLayout = false;
      bool? hadContentDimensions;

      await pumpTerminalApp(
        tester,
        SizedBox(
          width: 390,
          height: 500,
          child: Column(
            children: [
              Expanded(
                child: VtTerminalView(
                  box.terminal,
                  repaint: box.repaint,
                  key: viewKey,
                  scrollController: sc,
                  readOnly: true,
                ),
              ),
              Builder(
                builder: (_) {
                  if (!invokedPreLayout) {
                    invokedPreLayout = true;
                    hadContentDimensions = sc.position.hasContentDimensions;
                    viewKey.currentState!.scrollToBottom();
                    expect(viewKey.currentState!.isStickingToBottom, isTrue);
                  }
                  return const SizedBox.shrink();
                },
              ),
            ],
          ),
        ),
        theme: iosTheme,
      );

      expect(invokedPreLayout, isTrue);
      expect(hadContentDimensions, isFalse);
      expect(sc.position.hasContentDimensions, isTrue);
      expect(sc.position.maxScrollExtent, greaterThan(0));
      _expectAtBottom(sc);
    });

    testWidgets('iOS: chunked ?2026h CSI 3 J + 2 J redraw during keyboard resize never flashes top of buffer', (
      tester,
    ) async {
      final s = await pumpVtSurface(tester, lines: 120, prefix: 'before', height: 600, resizable: true);
      final sc = s.scrollController;
      final initialMax = sc.position.maxScrollExtent;
      expect(initialMax, greaterThan(0));
      _expectAtBottom(sc);

      final topChunk = StringBuffer('\x1b[?2026h\x1b[3J\x1b[2J\x1b[H');
      for (var i = 0; i < 15; i++) {
        topChunk.write('after-$i\r\n');
      }
      s.box.write(topChunk.toString());
      await tester.pump();

      s.heightNotifier.value = 320;
      await tester.pump();
      expect(sc.offset, greaterThan(initialMax));
      _expectAtBottom(sc);

      final bottomChunk = StringBuffer();
      for (var i = 15; i < 120; i++) {
        bottomChunk.write('after-$i\r\n');
      }
      bottomChunk.write('\x1b[?2026l');
      s.box.write(bottomChunk.toString());
      await tester.pump();

      expect(s.terminal.isModeEnabled(TerminalMode.synchronizedOutput), isFalse);
      expect(sc.position.maxScrollExtent, greaterThan(0));
      _expectAtBottom(sc);
      final vp = VtViewport(terminal: s.terminal);
      addTearDown(vp.dispose);
      expect(vp.update().viewportRows.map((r) => r.text.trim()), contains('after-119'));
    });
  });

  group('scroll-to-bottom button', () {
    bool isButtonVisible(WidgetTester tester) {
      final finder = find.byType(TerminalScrollToBottomButton);
      return finder.evaluate().isNotEmpty &&
          tester.widget<TerminalScrollToBottomButton>(finder).visible;
    }

    testWidgets('hidden at bottom and on tiny scroll nudge (< 80px), visible when scrolled up (>= 80px)', (
      tester,
    ) async {
      final env = await _pumpIosTerminalPage(tester, lines: 160, prefix: 'history');
      await tester.pump(const Duration(milliseconds: 200));
      final maxExtent = env.scrollController.position.maxScrollExtent;
      expect(maxExtent, greaterThan(200));
      _expectAtBottom(env.scrollController);
      expect(isButtonVisible(tester), isFalse);

      // Tiny nudge (< 80px) keeps button hidden.
      env.scrollController.jumpTo(maxExtent - 40);
      await pumpTransition(tester, duration: const Duration(milliseconds: 200));
      expect(isButtonVisible(tester), isFalse);

      // Drag past threshold (>= 80px) reveals button.
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 220));
      await pumpTransition(tester);
      expect(env.scrollController.position.maxScrollExtent - env.scrollController.offset, greaterThanOrEqualTo(80));
      expect(isButtonVisible(tester), isTrue);
      expect(find.byKey(TerminalScrollToBottomButton.buttonKey), findsOneWidget);
    });

    testWidgets('tapping button snaps to bottom, re-arms follow-bottom, and hides button; manual jumpTo bottom also hides it', (
      tester,
    ) async {
      final env = await _pumpIosTerminalPage(tester, lines: 160, prefix: 'history');

      await tester.drag(find.byType(TerminalSurface), const Offset(0, 240));
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isTrue);

      await tester.tap(find.byKey(TerminalScrollToBottomButton.buttonKey));
      await pumpTransition(tester);
      _expectAtBottom(env.scrollController);
      expect(isButtonVisible(tester), isFalse);

      _writeSessionLines(env.session, 30, prefix: 'after-tap');
      await tester.pump();
      await tester.pump();
      _expectAtBottom(env.scrollController);
      expect(isButtonVisible(tester), isFalse);

      // Manually scrolling back to bottom also hides button.
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 220));
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isTrue);

      env.scrollController.jumpTo(env.scrollController.position.maxScrollExtent);
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isFalse);
    });

    testWidgets('clearing scrollback or entering alternate screen hides the button', (
      tester,
    ) async {
      final env = await _pumpIosTerminalPage(tester, lines: 160, prefix: 'history');

      await tester.drag(find.byType(TerminalSurface), const Offset(0, 220));
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isTrue);

      env.session.writeTerminal('\x1b[2J\x1b[3J\x1b[H');
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isFalse);

      _writeSessionLines(env.session, 160, prefix: 'main');
      await tester.pump();
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 220));
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isTrue);

      env.session.writeTerminal('\x1b[?1049halt screen\r\n');
      await pumpTransition(tester);
      expect(env.scrollController.position.maxScrollExtent, 0.0);
      expect(isButtonVisible(tester), isFalse);
    });

    testWidgets('new output arriving while scrolled up pushes distance past threshold and reveals button', (
      tester,
    ) async {
      final env = await _pumpIosTerminalPage(tester, lines: 160, prefix: 'history');

      await tester.drag(find.byType(TerminalSurface), const Offset(0, 40));
      await pumpTransition(tester);
      final initialDistance = env.scrollController.position.maxScrollExtent - env.scrollController.offset;
      expect(initialDistance, inExclusiveRange(0, 80));
      expect(isButtonVisible(tester), isFalse);

      _writeSessionLines(env.session, 20, prefix: 'incoming');
      await pumpTransition(tester);
      expect(env.scrollController.position.maxScrollExtent - env.scrollController.offset, greaterThanOrEqualTo(80));
      expect(isButtonVisible(tester), isTrue);
    });

    testWidgets('hidden while switching or disconnected overlay is shown', (tester) async {
      final env = await _pumpIosTerminalPage(tester, lines: 160, prefix: 'history');

      await tester.drag(find.byType(TerminalSurface), const Offset(0, 220));
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isTrue);

      env.session.beginTabSwitch('tab-2', title: 'Tab 2');
      await tester.pump();
      expect(find.byType(TerminalSwitchingOverlay), findsOneWidget);
      expect(find.byType(TerminalScrollToBottomButton), findsNothing);
      expect(isButtonVisible(tester), isFalse);

      env.session.cancelTabSwitch();
      await pumpTransition(tester);
      expect(find.byType(TerminalSwitchingOverlay), findsNothing);
      expect(isButtonVisible(tester), isTrue);

      await tester.runAsync(env.session.disconnect);
      await tester.pump();
      expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);
      expect(find.byType(TerminalScrollToBottomButton), findsNothing);
      expect(isButtonVisible(tester), isFalse);
    });

    testWidgets('iOS top overscroll with short scrollback does not flash button', (tester) async {
      final env = await _pumpIosTerminalPage(tester, lines: 30, prefix: 'short');
      await tester.pump(const Duration(milliseconds: 200));
      final maxExtent = env.scrollController.position.maxScrollExtent;
      expect(maxExtent, inExclusiveRange(0, 80));

      env.scrollController.jumpTo(-120);
      await tester.pump();
      expect(env.scrollController.offset, lessThan(0));
      expect(maxExtent - env.scrollController.offset, greaterThanOrEqualTo(80));
      expect(isButtonVisible(tester), isFalse);
    });

    testWidgets('hysteresis band keeps button visible between 16px and 80px until within 16px', (
      tester,
    ) async {
      final env = await _pumpIosTerminalPage(tester, lines: 160, prefix: 'history');
      final maxExtent = env.scrollController.position.maxScrollExtent;

      env.scrollController.jumpTo(maxExtent - 150);
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isTrue);

      env.scrollController.jumpTo(maxExtent - 40);
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isTrue);

      env.scrollController.jumpTo(maxExtent - 10);
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isFalse);
    });

    testWidgets('tapping button preserves compose field focus and does not focus terminal', (
      tester,
    ) async {
      final env = await _pumpIosTerminalPage(tester, inputLineMode: true, lines: 160, prefix: 'history');

      final composeField = find.byType(TextField);
      await tester.tap(composeField);
      await tester.pump();
      final composeFocus = tester.widget<TextField>(composeField).focusNode!;
      final terminalFocus = tester.widget<VtTerminalView>(find.byType(VtTerminalView)).focusNode!;
      expect(composeFocus.hasFocus, isTrue);
      expect(terminalFocus.hasFocus, isFalse);

      env.scrollController.jumpTo(env.scrollController.position.maxScrollExtent - 220);
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isTrue);

      await tester.tap(find.byKey(TerminalScrollToBottomButton.buttonKey));
      await pumpTransition(tester);
      _expectAtBottom(env.scrollController);
      expect(isButtonVisible(tester), isFalse);
      expect(composeFocus.hasFocus, isTrue);
      expect(terminalFocus.hasFocus, isFalse);
    });

    testWidgets('switching active session resets button visibility', (tester) async {
      final env = await _pumpIosTerminalPage(tester, lines: 160, prefix: 'history');
      env.scrollController.jumpTo(env.scrollController.position.maxScrollExtent - 220);
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isTrue);

      final second = env.workspace.open(buildHost('second-node'));
      _writeSessionLines(second, 120, prefix: 'second');
      await pumpTransition(tester);
      expect(isButtonVisible(tester), isFalse);
    });
  });

  group('alternate-screen scroll', () {
    const enterAltScreen = '\x1b[?1049h';
    const enableMouseTracking = '\x1b[?1000h';
    const enableSgrMouse = '\x1b[?1006h';
    const enableAppCursorKeys = '\x1b[?1h';
    const disableAltScroll = '\x1b[?1007l';

    Future<
      ({
        FakeTerminalSession wire,
        TerminalSessionController controller,
        VtTerminalViewState viewState,
        Offset Function(int col0, int row0) cellCenter,
        double cellHeight,
      })
    >
    pumpSurface(
      WidgetTester tester, {
      required String hostId,
      String? initSeq,
      bool terminalMouseInput = true,
      ScrollController? scrollController,
    }) async {
      final wire = FakeTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost(hostId),
        repository: FakeTerminalRepository.immediate(wire),
      );
      addTearDown(controller.dispose);

      await pumpTerminalApp(
        tester,
        TerminalSurface(
          session: controller,
          palette: AppPalette.tunn,
          brightness: Brightness.dark,
          fontFamily: 'monospace',
          fontSize: 13,
          onFontSizeChanged: (_) {},
          terminalMouseInput: terminalMouseInput,
          focusNode: null,
          scrollController: scrollController,
          readOnly: true,
        ),
        scaffold: false,
        viewportSize: const Size(400, 600),
      );
      await tester.pump(const Duration(milliseconds: 300));
      if (initSeq != null) {
        controller.writeTerminal(initSeq);
        await tester.pump();
      }

      final viewFinder = find.byType(VtTerminalView);
      final viewState = tester.state<VtTerminalViewState>(viewFinder);
      final viewBox = tester.renderObject<RenderBox>(viewFinder);
      final padding = tester.widget<VtTerminalView>(viewFinder).padding ?? EdgeInsets.zero;
      final cellSize = viewState.cellSize;
      return (
        wire: wire,
        controller: controller,
        viewState: viewState,
        cellHeight: cellSize.height,
        cellCenter: (int col0, int row0) => viewBox.localToGlobal(
          Offset(
            padding.left + (col0 + 0.5) * cellSize.width,
            padding.top + (row0 + 0.5) * cellSize.height,
          ),
        ),
      );
    }

    List<String> sentStrings(FakeTerminalSession wire) => wire.sent.map(utf8.decode).toList();
    Uint8List legacyWheel(int button, int col1, int row1) =>
        Uint8List.fromList([0x1B, 0x5B, 0x4D, 32 + button, 32 + col1, 32 + row1]);

    Future<void> dragMoves(WidgetTester tester, Offset start, List<Offset> deltas) async {
      final g = await tester.startGesture(start);
      for (final d in deltas) {
        await g.moveBy(d);
        await tester.pump();
      }
      await g.up();
      await pumpTransition(tester, duration: const Duration(milliseconds: 50));
    }

    testWidgets('alternate screen + mouse tracking + SGR emits wheel up (64) and wheel down (65) per row of travel', (
      tester,
    ) async {
      final h = await pumpSurface(tester, hostId: 'alt-scroll-sgr', initSeq: '$enterAltScreen$enableMouseTracking$enableSgrMouse');

      final up = await tester.startGesture(h.cellCenter(4, 2));
      await up.moveBy(Offset(0, h.cellHeight));
      await tester.pump();
      expect(h.wire.sent, isEmpty); // inside touch slop

      await up.moveBy(Offset(0, h.cellHeight));
      await tester.pump();
      expect(sentStrings(h.wire), ['\x1b[<64;5;5M', '\x1b[<64;5;5M']);

      await up.moveBy(Offset(0, h.cellHeight));
      await tester.pump();
      expect(sentStrings(h.wire), ['\x1b[<64;5;5M', '\x1b[<64;5;5M', '\x1b[<64;5;6M']);
      await up.up();
      await tester.pump();

      h.wire.sent.clear();
      await dragMoves(tester, h.cellCenter(4, 8), [Offset(0, -h.cellHeight * 2)]);
      expect(sentStrings(h.wire), ['\x1b[<65;5;7M', '\x1b[<65;5;7M']);
    });

    testWidgets('alternate screen + mouse tracking without SGR emits legacy ESC [ M wheel reports', (
      tester,
    ) async {
      final h = await pumpSurface(tester, hostId: 'alt-scroll-legacy', initSeq: '$enterAltScreen$enableMouseTracking');

      await dragMoves(tester, h.cellCenter(4, 2), [Offset(0, h.cellHeight * 3)]);
      expect(h.wire.sent, List.filled(3, legacyWheel(64, 5, 6)));

      h.wire.sent.clear();
      await dragMoves(tester, h.cellCenter(4, 8), [Offset(0, -h.cellHeight * 3)]);
      expect(h.wire.sent, List.filled(3, legacyWheel(65, 5, 6)));
    });

    testWidgets('alternate screen without mouse tracking and DEC 1007 on emits DECCKM-selected arrows once per row', (
      tester,
    ) async {
      final h = await pumpSurface(tester, hostId: 'alt-scroll-arrows', initSeq: enterAltScreen);

      // 2.5 rows downward -> 2 arrows, 0.5 remainder carried; +0.6 rows -> 3rd arrow.
      final normalUp = await tester.startGesture(h.cellCenter(4, 2));
      await normalUp.moveBy(Offset(0, h.cellHeight * 2.5));
      await tester.pump();
      expect(sentStrings(h.wire), ['\x1b[A', '\x1b[A']);
      await normalUp.moveBy(Offset(0, h.cellHeight * 0.6));
      await tester.pump();
      expect(sentStrings(h.wire), ['\x1b[A', '\x1b[A', '\x1b[A']);
      await normalUp.up();
      await tester.pump();

      h.wire.sent.clear();
      await dragMoves(tester, h.cellCenter(4, 8), [Offset(0, -h.cellHeight * 2)]);
      expect(sentStrings(h.wire), ['\x1b[B', '\x1b[B']);

      // Enable DECCKM (application cursor keys): ESC O A / ESC O B.
      h.wire.sent.clear();
      h.controller.writeTerminal(enableAppCursorKeys);
      await tester.pump();
      await dragMoves(tester, h.cellCenter(4, 2), [Offset(0, h.cellHeight * 2)]);
      expect(sentStrings(h.wire), ['\x1bOA', '\x1bOA']);

      h.wire.sent.clear();
      await dragMoves(tester, h.cellCenter(4, 8), [Offset(0, -h.cellHeight * 3)]);
      expect(sentStrings(h.wire), ['\x1bOB', '\x1bOB', '\x1bOB']);

      // Disable DEC 1007 -> silent.
      h.wire.sent.clear();
      h.controller.writeTerminal(disableAltScroll);
      await tester.pump();
      await dragMoves(tester, h.cellCenter(4, 2), [Offset(0, h.cellHeight * 3)]);
      expect(h.wire.sent, isEmpty);
    });

    testWidgets('primary screen sends no input bytes on swipe and still scrolls the local viewport', (
      tester,
    ) async {
      final sc = ScrollController();
      addTearDown(sc.dispose);
      final h = await pumpSurface(tester, hostId: 'alt-scroll-primary', scrollController: sc);
      _writeSessionLines(h.controller, 80, prefix: 'primary line');
      await tester.pump();

      final before = h.viewState.scrollbar;
      expect(before.isAtBottom, isTrue);
      expect(before.total, greaterThan(before.length));

      await tester.drag(find.byType(VtTerminalView), const Offset(0, 180));
      await pumpTransition(tester);

      expect(h.wire.sent, isEmpty);
      expect(h.viewState.scrollbar.isAtBottom, isFalse);
      expect(h.viewState.scrollbar.offset, lessThan(before.offset));
    });

    testWidgets('terminalMouseInput off silences wheel reports while DEC 1007 arrow fallback still fires', (
      tester,
    ) async {
      final h = await pumpSurface(
        tester,
        hostId: 'alt-scroll-pref-boundary',
        terminalMouseInput: false,
        initSeq: '$enterAltScreen$enableMouseTracking$enableSgrMouse',
      );
      await dragMoves(tester, h.cellCenter(4, 2), [Offset(0, h.cellHeight * 3)]);
      final sent = sentStrings(h.wire);
      expect(sent.where((s) => s.contains('\x1b[<')), isEmpty);
      expect(sent, ['\x1b[A', '\x1b[A', '\x1b[A']);
    });

    testWidgets('pointer-scroll wheel signal and multi-touch pinch abort behave cleanly on alternate screen', (
      tester,
    ) async {
      final h = await pumpSurface(tester, hostId: 'alt-scroll-signal', initSeq: '$enterAltScreen$enableMouseTracking$enableSgrMouse');
      final target = h.cellCenter(3, 4);

      tester.binding.handlePointerEvent(
        PointerScrollEvent(position: target, scrollDelta: Offset(0, -h.cellHeight * 3)),
      );
      await tester.pump();
      expect(sentStrings(h.wire), List.filled(3, '\x1b[<64;4;5M'));

      h.wire.sent.clear();
      tester.binding.handlePointerEvent(
        PointerScrollEvent(position: target, scrollDelta: Offset(0, h.cellHeight * 3)),
      );
      await tester.pump();
      expect(sentStrings(h.wire), List.filled(3, '\x1b[<65;4;5M'));

      h.wire.sent.clear();
      final p1 = await tester.startGesture(target);
      final p2 = await tester.startGesture(target.translate(40, 0));
      await p1.moveBy(Offset(0, h.cellHeight * 6));
      await p2.moveBy(Offset(0, h.cellHeight * 6));
      await tester.pump();
      await p2.up();
      await p1.moveBy(Offset(0, h.cellHeight * 6));
      await tester.pump();
      await p1.up();
      await pumpTransition(tester, duration: const Duration(milliseconds: 50));
      expect(h.wire.sent, isEmpty);
    });

    testWidgets('a horizontal-dominant drag reports no wheel rows, and the next gesture still scrolls', (
      tester,
    ) async {
      final h = await pumpSurface(tester, hostId: 'alt-scroll-axis-lock', initSeq: '$enterAltScreen$enableMouseTracking$enableSgrMouse');
      final start = h.cellCenter(4, 2);

      await dragMoves(tester, start, [const Offset(40, 3), const Offset(40, 20), Offset(0, h.cellHeight * 6)]);
      expect(h.wire.sent, isEmpty);

      await dragMoves(tester, start, [Offset(0, h.cellHeight * 3)]);
      expect(sentStrings(h.wire), List.filled(3, '\x1b[<64;5;6M'));
    });

    testWidgets('sub-slop drag sends no arrow before axis lock and abandoned drag leaves no row behind', (
      tester,
    ) async {
      // 1) Undecided sub-slop drag sends no arrow before horizontal abandonment.
      final h1 = await pumpSurface(tester, hostId: 'alt-scroll-subslog-arrows', initSeq: enterAltScreen);
      expect(h1.cellHeight, lessThan(kTouchSlop));
      final g = await tester.startGesture(h1.cellCenter(4, 2));
      await g.moveBy(Offset(2, (h1.cellHeight + kTouchSlop) / 2));
      await tester.pump();
      expect(h1.wire.sent, isEmpty);
      await g.moveBy(const Offset(40, 0));
      await tester.pump();
      await g.moveBy(Offset(0, h1.cellHeight * 6));
      await tester.pump();
      await g.up();
      await tester.pump();
      expect(h1.wire.sent, isEmpty);

      // 2) Abandoned drag leaves no accumulated row behind for the next gesture.
      final h2 = await pumpSurface(tester, hostId: 'alt-scroll-subslog-mouse', initSeq: '$enterAltScreen$enableMouseTracking$enableSgrMouse');
      final start = h2.cellCenter(4, 2);
      await dragMoves(tester, start, [Offset(2, (h2.cellHeight + kTouchSlop) / 2), const Offset(40, 0)]);
      expect(h2.wire.sent, isEmpty);

      await dragMoves(tester, start, [Offset(0, h2.cellHeight * 2)]);
      expect(sentStrings(h2.wire), ['\x1b[<64;5;5M', '\x1b[<64;5;5M']);
    });

    testWidgets('a purely horizontal move that locks the axis still flushes the travel it accumulated', (
      tester,
    ) async {
      final h = await pumpSurface(tester, hostId: 'alt-scroll-lock-flush', initSeq: enterAltScreen);
      expect(h.cellHeight, lessThan(kTouchSlop));
      final subSlopDy = h.cellHeight * 1.05;
      expect(subSlopDy, lessThan(kTouchSlop));
      const crossDx = 8.0;
      expect(crossDx, lessThan(subSlopDy));
      expect(math.sqrt(crossDx * crossDx + subSlopDy * subSlopDy), greaterThanOrEqualTo(kTouchSlop));

      final g = await tester.startGesture(h.cellCenter(4, 2));
      await g.moveBy(Offset(0, subSlopDy));
      await tester.pump();
      expect(h.wire.sent, isEmpty);

      await g.moveBy(const Offset(crossDx, 0));
      await tester.pump();
      expect(sentStrings(h.wire), ['\x1b[A']);
      await g.up();
      await pumpTransition(tester, duration: const Duration(milliseconds: 50));
    });
  });
}
