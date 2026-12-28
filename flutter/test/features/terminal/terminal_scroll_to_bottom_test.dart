import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';
import '../../support/core_doubles.dart';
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

void main() {
  Widget wrapIos(Widget child, {double height = 500}) {
    return MaterialApp(
      theme: ThemeData(platform: TargetPlatform.iOS),
      home: Scaffold(
        body: SizedBox(
          width: 390,
          height: height,
          child: child,
        ),
      ),
    );
  }

  void writeSessionLines(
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

  void expectAtBottom(ScrollController scrollController) {
    expect(
      scrollController.offset,
      closeTo(scrollController.position.maxScrollExtent, 0.5),
    );
  }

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
    if (lines > 0) {
      box.writeLines(lines, prefix: prefix);
    }
    final scrollController = ScrollController();
    addTearDown(scrollController.dispose);
    final heightNotifier = ValueNotifier<double>(height);
    addTearDown(heightNotifier.dispose);

    Widget buildView(double h) => wrapIos(
      VtTerminalView(
        box.terminal,
        repaint: box.repaint,
        scrollController: scrollController,
        readOnly: true,
      ),
      height: h,
    );

    await tester.pumpWidget(
      resizable
          ? ValueListenableBuilder<double>(
              valueListenable: heightNotifier,
              builder: (_, h, _) => buildView(h),
            )
          : buildView(height),
    );
    await tester.pump();
    return (
      box: box,
      terminal: box.terminal,
      scrollController: scrollController,
      heightNotifier: heightNotifier,
    );
  }

  testWidgets(
    'iOS: stays stuck to bottom when buffer clears and new output streams in',
    (tester) async {
      final surface = await pumpVtSurface(tester, lines: 100, prefix: 'old');

      expectAtBottom(surface.scrollController);
      expect(surface.scrollController.position.maxScrollExtent, greaterThan(0));

      // Simulate reconnect / tab switch clearing scrollback via VT sequences,
      // then new tab output streaming in across subsequent frames.
      surface.box.write('\x1b[2J\x1b[3J\x1b[H');
      await tester.pump();

      surface.box.writeLines(80, prefix: 'agent');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
      await tester.pump(const Duration(milliseconds: 100));
      await tester.pump(const Duration(milliseconds: 200));

      expect(surface.scrollController.position.maxScrollExtent, greaterThan(0));
      expectAtBottom(surface.scrollController);
    },
  );

  testWidgets(
    'iOS: stays stuck to bottom when viewport grows (e.g. bottom bar shrinks) and new output arrives',
    (tester) async {
      final surface = await pumpVtSurface(
        tester,
        lines: 100,
        prefix: 'old',
        resizable: true,
      );

      expectAtBottom(surface.scrollController);

      // Viewport grows (e.g. compose bar hides as blocked keypad appears).
      surface.heightNotifier.value = 560;
      await tester.pump();

      // Agent prints new output (e.g. permission prompt at the bottom).
      surface.box.writeLines(25, prefix: 'prompt');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
      await tester.pump(const Duration(milliseconds: 100));
      await tester.pump(const Duration(milliseconds: 200));

      expectAtBottom(surface.scrollController);
    },
  );

  testWidgets(
    'iOS: stays stuck to bottom when viewport shrinks then grows (AnimatedSize)',
    (tester) async {
      final surface = await pumpVtSurface(
        tester,
        lines: 100,
        prefix: 'old',
        height: 540,
        resizable: true,
      );

      // Simulate AnimatedSize stepping over several frames.
      for (final h in [525.0, 510.0, 520.0, 535.0, 550.0]) {
        surface.heightNotifier.value = h;
        await tester.pump(const Duration(milliseconds: 16));
      }

      surface.box.writeLines(20, prefix: 'blocked');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
      await tester.pump(const Duration(milliseconds: 150));

      expectAtBottom(surface.scrollController);
    },
  );

  testWidgets(
    'user scroll up disengages stick-to-bottom until scrolled back to bottom',
    (tester) async {
      final surface = await pumpVtSurface(tester, lines: 100);
      final scrollController = surface.scrollController;

      final initialMax = scrollController.position.maxScrollExtent;
      expect(scrollController.offset, closeTo(initialMax, 0.5));

      // User scrolls up.
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();

      final scrolledUpOffset = scrollController.offset;
      expect(scrolledUpOffset, lessThan(initialMax - 50));

      // New output arrives — should NOT jump back to bottom.
      surface.box.writeLines(10, prefix: 'more');
      await tester.pump();
      expect(scrollController.offset, closeTo(scrolledUpOffset, 0.5));

      // User scrolls back to the bottom.
      scrollController.jumpTo(scrollController.position.maxScrollExtent);
      await tester.pump();

      // New output arrives — should stick to bottom again.
      surface.box.writeLines(10, prefix: 'tail');
      await tester.pump();
      expectAtBottom(scrollController);
    },
  );

  testWidgets(
    'jumpTo stale maxScrollExtent after pending output preserves stick-to-bottom',
    (tester) async {
      final surface = await pumpVtSurface(tester, lines: 100);

      // Scroll up, then write new output BEFORE layout runs, then jump to the
      // ScrollPosition's (not-yet-updated) maxScrollExtent — the exact sequence
      // VtTerminalViewState.scrollToBottom() and tab-switch snapping perform.
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();

      surface.box.writeLines(20, prefix: 'pending');
      surface.scrollController.jumpTo(
        surface.scrollController.position.maxScrollExtent,
      );
      await tester.pump();

      expectAtBottom(surface.scrollController);
    },
  );

  testWidgets(
    'iOS: external entry onto already-open tab snaps to bottom and re-arms follow without a tab change',
    (tester) async {
      final harness = await pumpTerminalPage(
        tester,
        hostName: 'agent-node',
        inputLineMode: true,
        wrapApp: (page) => MaterialApp(
          theme: ThemeData(platform: TargetPlatform.iOS),
          home: SizedBox(width: 390, height: 600, child: page),
        ),
      );
      final session = harness.controller;

      writeSessionLines(session, 155, prefix: 'agent');
      await tester.pump();

      final scrollController = tester
          .widget<VtTerminalView>(find.byType(VtTerminalView))
          .scrollController!;
      final initialMax = scrollController.position.maxScrollExtent;
      expect(initialMax, greaterThan(0));
      expect(scrollController.offset, closeTo(initialMax, 0.5));

      // User scrolls up into scrollback and leaves the terminal page open.
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 200));
      await tester.pumpAndSettle();
      expect(scrollController.offset, lessThan(initialMax - 50));

      // Re-enter the SAME session/tab from outside (the exact signal
      // RoomShell._prepareTerminalSession emits, with no tab change).
      session.requestSnapToBottom();
      await tester.pump();
      await tester.pump();

      expectAtBottom(scrollController);

      // Follow-bottom is re-armed: subsequent output keeps tracking bottom.
      writeSessionLines(session, 40, prefix: 'after-entry');
      await tester.pump();
      expectAtBottom(scrollController);
    },
  );

  testWidgets(
    'iOS: bottom-edge fling outward settles at maxScrollExtent and keeps following new output',
    (tester) async {
      final surface = await pumpVtSurface(tester, lines: 155);

      expectAtBottom(surface.scrollController);

      // Fling outward past the bottom edge (pointer moves up = Offset(0, -200)).
      await tester.fling(
        find.byType(VtTerminalView),
        const Offset(0, -200),
        800,
      );
      for (var i = 0; i < 60; i++) {
        await tester.pump(const Duration(milliseconds: 16));
      }

      expectAtBottom(surface.scrollController);

      surface.box.writeLines(40, prefix: 'tail');
      await tester.pump();
      expectAtBottom(surface.scrollController);
    },
  );

  testWidgets(
    'iOS: user fling up into scrollback disengages follow (gesture direction)',
    (tester) async {
      // Direction note: in a vertical Scrollable a positive dy moves the
      // pointer DOWN, which scrolls toward OLDER content (scroll up). So
      // `Offset(0, 200)` is a user scroll-up and MUST clear stick-to-bottom,
      // while the bottom-edge outward fling is `Offset(0, -200)`. This test
      // pins the user-scroll-up direction so the pin can never silently
      // re-arm a deliberate scroll into scrollback.
      final surface = await pumpVtSurface(tester, lines: 155);
      final scrollController = surface.scrollController;

      final max = scrollController.position.maxScrollExtent;
      expect(scrollController.offset, closeTo(max, 0.5));

      await tester.fling(
        find.byType(VtTerminalView),
        const Offset(0, 200),
        800,
      );
      for (var i = 0; i < 60; i++) {
        await tester.pump(const Duration(milliseconds: 16));
      }

      final scrolledUp = scrollController.offset;
      expect(scrolledUp, lessThan(max - 50));

      // New output must NOT drag the user back to the bottom.
      surface.box.writeLines(40, prefix: 'up-tail');
      await tester.pump();
      await tester.pump();
      expect(scrollController.offset, closeTo(scrolledUp, 0.5));
    },
  );

  testWidgets(
    'iOS: in-flight ballistic without user scroll cannot clear follow or drag off bottom',
    (tester) async {
      final surface = await pumpVtSurface(tester, lines: 155);

      expectAtBottom(surface.scrollController);

      // Start a non-user ballistic simulation pulling away from the bottom edge
      // (as an iOS BouncingScrollPhysics ballistic does when it calls setPixels).
      (surface.scrollController.position as ScrollPositionWithSingleContext)
          .goBallistic(-800);
      for (var i = 0; i < 60; i++) {
        await tester.pump(const Duration(milliseconds: 16));
      }

      expectAtBottom(surface.scrollController);

      surface.box.writeLines(40, prefix: 'ballistic-tail');
      await tester.pump();
      expectAtBottom(surface.scrollController);
    },
  );

  testWidgets(
    'iOS: compose open + keyboard resize + CSI 2J/3J/H redraw across frames while scrolled slightly up lands at bottom',
    (tester) async {
      addTearDown(installNoopWakelock());

      final viewInsetsBottom = ValueNotifier<double>(0);
      addTearDown(viewInsetsBottom.dispose);

      final harness = await pumpTerminalPage(
        tester,
        hostName: 'agent-node',
        inputLineMode: true,
        wrapApp: (page) => MaterialApp(
          theme: ThemeData(platform: TargetPlatform.iOS),
          home: SizedBox(
            width: 390,
            height: 600,
            child: ValueListenableBuilder<double>(
              valueListenable: viewInsetsBottom,
              builder: (context, bottomInset, _) {
                return MediaQuery(
                  data: MediaQuery.of(context).copyWith(
                    viewInsets: EdgeInsets.only(bottom: bottomInset),
                  ),
                  child: page,
                );
              },
            ),
          ),
        ),
      );
      final session = harness.controller;

      writeSessionLines(session, 120);
      await tester.pump();

      final scrollController = tester
          .widget<VtTerminalView>(find.byType(VtTerminalView))
          .scrollController!;
      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expectAtBottom(scrollController);

      // Case A: scrolled slightly up, tap compose & open keyboard, TUI emits
      // empty chunk 1 (`CSI 2 J` + `CSI 3 J` + `CSI H`), then chunk 2 redraw.
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 60));
      await tester.pumpAndSettle();
      expect(
        scrollController.offset,
        lessThan(scrollController.position.maxScrollExtent - 10),
      );

      final composeField = find.byType(TextField);
      await tester.tap(composeField);
      await tester.pump();
      await tester.enterText(composeField, 'hello');
      viewInsetsBottom.value = 260;
      await tester.pump();

      session.writeTerminal('\x1b[2J\x1b[3J\x1b[H');
      await tester.pump();

      writeSessionLines(session, 120, prefix: 'redrawA');
      session.writeTerminal('prompt > ');
      await tester.pump();

      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expectAtBottom(scrollController);

      // Case B: scrolled well up into scrollback (`pixels < chunk1 maxScrollExtent`,
      // so neither `maxScrollExtent == 0` nor dimension clamping triggers), TUI
      // emits `CSI 2 J` + `CSI 3 J` + `CSI H` WITH partial lines in chunk 1,
      // followed by chunk 2 completing the redraw — isolating
      // `scrollbackResetRevision`.
      scrollController.jumpTo(100);
      await tester.pump();
      expect(scrollController.offset, closeTo(100, 0.5));

      session.writeTerminal('\x1b[2J\x1b[3J\x1b[H');
      writeSessionLines(session, 40, prefix: 'partial');
      await tester.pump();
      expect(scrollController.position.maxScrollExtent, greaterThan(100));
      expectAtBottom(scrollController);

      writeSessionLines(session, 80, prefix: 'redrawB');
      session.writeTerminal('prompt > ');
      await tester.pump();

      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expectAtBottom(scrollController);
    },
  );

  testWidgets(
    'iOS: scrolled up + terminal.fullReset() + replay lands at bottom',
    (tester) async {
      final surface = await pumpVtSurface(tester, lines: 120, prefix: 'old');

      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();
      expect(
        surface.scrollController.offset,
        lessThan(surface.scrollController.position.maxScrollExtent - 50),
      );

      surface.box.fullReset();
      await tester.pump();

      surface.box.writeLines(120, prefix: 'replay');
      await tester.pump();

      expect(surface.scrollController.position.maxScrollExtent, greaterThan(0));
      expectAtBottom(surface.scrollController);
    },
  );

  testWidgets(
    'iOS: scrolled up + alt-screen enter and exit lands at bottom of main buffer',
    (tester) async {
      final surface = await pumpVtSurface(tester, lines: 120, prefix: 'main');
      final scrollController = surface.scrollController;

      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();
      expect(
        scrollController.offset,
        lessThan(scrollController.position.maxScrollExtent - 50),
      );

      // Enter alternate screen buffer (CSI ? 1049 h).
      surface.box.write('\x1b[?1049h');
      surface.box.write('alt screen content\r\n');
      await tester.pump();

      expect(scrollController.position.maxScrollExtent, 0.0);
      expect(scrollController.offset, 0.0);

      // Exit alternate screen buffer back to main buffer (CSI ? 1049 l).
      surface.box.write('\x1b[?1049l');
      await tester.pump();

      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expectAtBottom(scrollController);

      // Subsequent main-buffer output continues tracking the bottom.
      surface.box.writeLines(20, prefix: 'after-alt');
      await tester.pump();
      expectAtBottom(scrollController);
    },
  );

  testWidgets(
    'iOS: viewport growth clamping to bottom re-arms follow; far-up scroll without clamping stays scrolled up',
    (tester) async {
      final surface = await pumpVtSurface(
        tester,
        lines: 120,
        height: 400,
        resizable: true,
      );
      final scrollController = surface.scrollController;

      final viewState = tester.state<VtTerminalViewState>(
        find.byType(VtTerminalView),
      );

      // Scrolled far up: small viewport growth does NOT clamp pixels, so the
      // user's scrollback reading position must be preserved.
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 300));
      await tester.pumpAndSettle();
      final farUpOffset = scrollController.offset;
      expect(
        farUpOffset,
        lessThan(scrollController.position.maxScrollExtent - 150),
      );
      expect(viewState.isStickingToBottom, isFalse);

      surface.heightNotifier.value = 460;
      await tester.pump();
      expect(viewState.isStickingToBottom, isFalse);
      expect(scrollController.offset, closeTo(farUpOffset, 0.5));

      surface.box.writeLines(15, prefix: 'while-far-up');
      await tester.pump();
      expect(scrollController.offset, closeTo(farUpOffset, 0.5));

      // Jump back to bottom, then scroll up only slightly (~40px). Growing the
      // viewport by 140px shrinks maxScrollExtent past pixels and clamps it to
      // the bottom edge, which must re-arm follow-bottom.
      surface.heightNotifier.value = 400;
      await tester.pump();
      viewState.scrollToBottom();
      await tester.pump();

      await tester.drag(find.byType(VtTerminalView), const Offset(0, 80));
      await tester.pumpAndSettle();
      expect(
        scrollController.offset,
        lessThan(scrollController.position.maxScrollExtent - 20),
      );
      expect(viewState.isStickingToBottom, isFalse);

      surface.heightNotifier.value = 540;
      await tester.pump();
      expect(viewState.isStickingToBottom, isTrue);
      expectAtBottom(scrollController);

      surface.box.writeLines(20, prefix: 'after-clamp');
      await tester.pump();
      expectAtBottom(scrollController);
    },
  );

  testWidgets(
    'iOS: TerminalPage requestSnapToBottom when pixels == maxScrollExtent == 0 re-arms follow for subsequent replay',
    (tester) async {
      addTearDown(installNoopWakelock());

      final harness = await pumpTerminalPage(
        tester,
        hostName: 'agent-node',
        inputLineMode: true,
        wrapApp: (page) => MaterialApp(
          theme: ThemeData(platform: TargetPlatform.iOS),
          home: SizedBox(width: 390, height: 600, child: page),
        ),
      );
      final session = harness.controller;

      final scrollController = tester
          .widget<VtTerminalView>(find.byType(VtTerminalView))
          .scrollController!;
      final viewState = tester.state<VtTerminalViewState>(
        find.byType(VtTerminalView),
      );

      // Buffer is empty right after reset / before replay: pixels == max == 0.
      expect(scrollController.offset, 0.0);
      expect(scrollController.position.maxScrollExtent, 0.0);

      session.requestSnapToBottom();
      await tester.pump();
      await tester.pump();

      expect(viewState.isStickingToBottom, isTrue);

      // Replay arrives — must track to the bottom instead of stranding at 0.0.
      writeSessionLines(session, 120, prefix: 'replay');
      await tester.pump();

      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expectAtBottom(scrollController);
    },
  );

  testWidgets(
    'scrollToBottom() before content dimensions are laid out does not throw and arms follow-bottom',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines(120, prefix: 'prelayout');
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);
      final viewKey = GlobalKey<VtTerminalViewState>();
      var invokedPreLayout = false;
      bool? hadContentDimensions;

      await tester.pumpWidget(
        wrapIos(
          Column(
            children: [
              Expanded(
                child: VtTerminalView(
                  terminal,
                  repaint: box.repaint,
                  key: viewKey,
                  scrollController: scrollController,
                  readOnly: true,
                ),
              ),
              Builder(
                builder: (_) {
                  if (!invokedPreLayout) {
                    invokedPreLayout = true;
                    // Build phase has created ScrollableState.position and
                    // RenderTerminal, but layout has not run yet.
                    hadContentDimensions =
                        scrollController.position.hasContentDimensions;
                    viewKey.currentState!.scrollToBottom();
                    expect(
                      viewKey.currentState!.isStickingToBottom,
                      isTrue,
                    );
                  }
                  return const SizedBox.shrink();
                },
              ),
            ],
          ),
        ),
      );
      await tester.pump();

      expect(invokedPreLayout, isTrue);
      expect(hadContentDimensions, isFalse);
      expect(scrollController.position.hasContentDimensions, isTrue);
      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expectAtBottom(scrollController);
    },
  );

  testWidgets(
    'iOS: chunked ?2026h CSI 3 J + 2 J redraw during keyboard resize never flashes top of buffer',
    (tester) async {
      final surface = await pumpVtSurface(
        tester,
        lines: 120,
        prefix: 'before',
        height: 600,
        resizable: true,
      );
      final scrollController = surface.scrollController;

      final initialMax = scrollController.position.maxScrollExtent;
      expect(initialMax, greaterThan(0));
      expect(scrollController.offset, closeTo(initialMax, 0.5));

      // Chunk 1: TUI begins a synchronized clear-scrollback + full redraw from
      // line 0, arriving before the remaining lines + ?2026l.
      final topChunk = StringBuffer('\x1b[?2026h\x1b[3J\x1b[2J\x1b[H');
      for (var i = 0; i < 15; i++) {
        topChunk.write('after-$i\r\n');
      }
      surface.box.write(topChunk.toString());
      await tester.pump();

      // Viewport shrinks mid-sync (soft keyboard animating up). Buffer must
      // stay on the previous complete frame, never dropping scroll to 0.0.
      surface.heightNotifier.value = 320;
      await tester.pump();
      expect(scrollController.offset, greaterThan(initialMax));
      expectAtBottom(scrollController);

      // Chunk 2: remaining lines + ?2026l close the synchronized frame.
      final bottomChunk = StringBuffer();
      for (var i = 15; i < 120; i++) {
        bottomChunk.write('after-$i\r\n');
      }
      bottomChunk.write('\x1b[?2026l');
      surface.box.write(bottomChunk.toString());
      await tester.pump();

      expect(
        surface.terminal.isModeEnabled(TerminalMode.synchronizedOutput),
        isFalse,
      );
      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expectAtBottom(scrollController);
      final vp = VtViewport(terminal: surface.terminal);
      addTearDown(vp.dispose);
      final visible = vp.update().viewportRows.map((r) => r.text.trim()).toList();
      expect(visible, contains('after-119'));
    },
  );

}
