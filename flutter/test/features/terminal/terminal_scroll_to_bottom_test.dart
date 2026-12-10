import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}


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

  testWidgets(
    'iOS: stays stuck to bottom when buffer clears and new output streams in',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 100, prefix: 'old');
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          VtTerminalView(
            terminal,
            repaint: box.repaint,
            scrollController: scrollController,
            readOnly: true,
          ),
        ),
      );
      await tester.pump();

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
      expect(scrollController.position.maxScrollExtent, greaterThan(0));

      // Simulate reconnect / tab switch clearing scrollback via VT sequences,
      // then new tab output streaming in across subsequent frames.
      box.write('\x1b[2J\x1b[3J\x1b[H');
      await tester.pump();

      box.writeLines( 80, prefix: 'agent');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
      await tester.pump(const Duration(milliseconds: 100));
      await tester.pump(const Duration(milliseconds: 200));

      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'iOS: stays stuck to bottom when viewport grows (e.g. bottom bar shrinks) and new output arrives',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 100, prefix: 'old');
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      final heightNotifier = ValueNotifier<double>(500);
      addTearDown(heightNotifier.dispose);

      await tester.pumpWidget(
        ValueListenableBuilder<double>(
          valueListenable: heightNotifier,
          builder: (_, height, _) => wrapIos(
            VtTerminalView(
              terminal,
              repaint: box.repaint,
              scrollController: scrollController,
              readOnly: true,
            ),
            height: height,
          ),
        ),
      );
      await tester.pump();

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

      // Viewport grows (e.g. compose bar hides as blocked keypad appears).
      heightNotifier.value = 560;
      await tester.pump();

      // Agent prints new output (e.g. permission prompt at the bottom).
      box.writeLines( 25, prefix: 'prompt');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
      await tester.pump(const Duration(milliseconds: 100));
      await tester.pump(const Duration(milliseconds: 200));

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'iOS: stays stuck to bottom when viewport shrinks then grows (AnimatedSize)',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 100, prefix: 'old');
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      final heightNotifier = ValueNotifier<double>(540);
      addTearDown(heightNotifier.dispose);

      await tester.pumpWidget(
        ValueListenableBuilder<double>(
          valueListenable: heightNotifier,
          builder: (_, height, _) => wrapIos(
            VtTerminalView(
              terminal,
              repaint: box.repaint,
              scrollController: scrollController,
              readOnly: true,
            ),
            height: height,
          ),
        ),
      );
      await tester.pump();

      // Simulate AnimatedSize stepping over several frames.
      for (final h in [525.0, 510.0, 520.0, 535.0, 550.0]) {
        heightNotifier.value = h;
        await tester.pump(const Duration(milliseconds: 16));
      }

      box.writeLines( 20, prefix: 'blocked');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
      await tester.pump(const Duration(milliseconds: 150));

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'user scroll up disengages stick-to-bottom until scrolled back to bottom',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 100);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          VtTerminalView(
            terminal,
            repaint: box.repaint,
            scrollController: scrollController,
            readOnly: true,
          ),
        ),
      );
      await tester.pump();

      final initialMax = scrollController.position.maxScrollExtent;
      expect(scrollController.offset, closeTo(initialMax, 0.5));

      // User scrolls up.
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();

      final scrolledUpOffset = scrollController.offset;
      expect(scrolledUpOffset, lessThan(initialMax - 50));

      // New output arrives — should NOT jump back to bottom.
      box.writeLines( 10, prefix: 'more');
      await tester.pump();
      expect(scrollController.offset, closeTo(scrolledUpOffset, 0.5));

      // User scrolls back to the bottom.
      scrollController.jumpTo(scrollController.position.maxScrollExtent);
      await tester.pump();

      // New output arrives — should stick to bottom again.
      box.writeLines( 10, prefix: 'tail');
      await tester.pump();
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'jumpTo stale maxScrollExtent after pending output preserves stick-to-bottom',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 100);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          VtTerminalView(
            terminal,
            repaint: box.repaint,
            scrollController: scrollController,
            readOnly: true,
          ),
        ),
      );
      await tester.pump();

      // Scroll up, then write new output BEFORE layout runs, then jump to the
      // ScrollPosition's (not-yet-updated) maxScrollExtent — the exact sequence
      // VtTerminalViewState.scrollToBottom() and tab-switch snapping perform.
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();

      box.writeLines( 20, prefix: 'pending');
      scrollController.jumpTo(scrollController.position.maxScrollExtent);
      await tester.pump();

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'iOS: external entry onto already-open tab snaps to bottom and re-arms follow without a tab change',
    (tester) async {
      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();
      final wireSession = TrackableTerminalSession();
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(wireSession),
      );
      addTearDown(workspace.dispose);
      final session = workspace.open(buildHost('agent-node'));

      await tester.pumpWidget(
        MaterialApp(
          theme: ThemeData(platform: TargetPlatform.iOS),
          home: SizedBox(
            width: 390,
            height: 600,
            child: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));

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

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

      // Follow-bottom is re-armed: subsequent output keeps tracking bottom.
      writeSessionLines(session, 40, prefix: 'after-entry');
      await tester.pump();
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'iOS: bottom-edge fling outward settles at maxScrollExtent and keeps following new output',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 155);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          VtTerminalView(
            terminal,
            repaint: box.repaint,
            scrollController: scrollController,
            readOnly: true,
          ),
        ),
      );
      await tester.pump();

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

      // Fling outward past the bottom edge (pointer moves up = Offset(0, -200)).
      await tester.fling(
        find.byType(VtTerminalView),
        const Offset(0, -200),
        800,
      );
      for (var i = 0; i < 60; i++) {
        await tester.pump(const Duration(milliseconds: 16));
      }

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

      box.writeLines( 40, prefix: 'tail');
      await tester.pump();
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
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
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 155);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          VtTerminalView(
            terminal,
            repaint: box.repaint,
            scrollController: scrollController,
            readOnly: true,
          ),
        ),
      );
      await tester.pump();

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
      box.writeLines( 40, prefix: 'up-tail');
      await tester.pump();
      await tester.pump();
      expect(scrollController.offset, closeTo(scrolledUp, 0.5));
    },
  );

  testWidgets(
    'iOS: in-flight ballistic without user scroll cannot clear follow or drag off bottom',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 155);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          VtTerminalView(
            terminal,
            repaint: box.repaint,
            scrollController: scrollController,
            readOnly: true,
          ),
        ),
      );
      await tester.pump();

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

      // Start a non-user ballistic simulation pulling away from the bottom edge
      // (as an iOS BouncingScrollPhysics ballistic does when it calls setPixels).
      (scrollController.position as ScrollPositionWithSingleContext)
          .goBallistic(-800);
      for (var i = 0; i < 60; i++) {
        await tester.pump(const Duration(milliseconds: 16));
      }

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

      box.writeLines( 40, prefix: 'ballistic-tail');
      await tester.pump();
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'iOS: compose open + keyboard resize + CSI 2J/3J/H redraw across frames while scrolled slightly up lands at bottom',
    (tester) async {
      final prevWakelock = WakelockPlusPlatformInterface.instance;
      WakelockPlusPlatformInterface.instance = _NoopWakelock();
      addTearDown(() => WakelockPlusPlatformInterface.instance = prevWakelock);

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();
      final wireSession = TrackableTerminalSession();
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(wireSession),
      );
      addTearDown(workspace.dispose);
      final session = workspace.open(buildHost('agent-node'));

      final viewInsetsBottom = ValueNotifier<double>(0);
      addTearDown(viewInsetsBottom.dispose);

      await tester.pumpWidget(
        MaterialApp(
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
                  child: TerminalPage(
                    workspace: workspace,
                    themeController: themeController,
                    sftpRepository: NoNetworkSftpRepository(),
                  ),
                );
              },
            ),
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));

      writeSessionLines(session, 120);
      await tester.pump();

      final scrollController = tester
          .widget<VtTerminalView>(find.byType(VtTerminalView))
          .scrollController!;
      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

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
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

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
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

      writeSessionLines(session, 80, prefix: 'redrawB');
      session.writeTerminal('prompt > ');
      await tester.pump();

      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'iOS: scrolled up + terminal.fullReset() + replay lands at bottom',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 120, prefix: 'old');
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          VtTerminalView(
            terminal,
            repaint: box.repaint,
            scrollController: scrollController,
            readOnly: true,
          ),
        ),
      );
      await tester.pump();

      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();
      expect(
        scrollController.offset,
        lessThan(scrollController.position.maxScrollExtent - 50),
      );

      box.fullReset();
      await tester.pump();

      box.writeLines( 120, prefix: 'replay');
      await tester.pump();

      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'iOS: scrolled up + alt-screen enter and exit lands at bottom of main buffer',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 120, prefix: 'main');
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          VtTerminalView(
            terminal,
            repaint: box.repaint,
            scrollController: scrollController,
            readOnly: true,
          ),
        ),
      );
      await tester.pump();

      await tester.drag(find.byType(VtTerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();
      expect(
        scrollController.offset,
        lessThan(scrollController.position.maxScrollExtent - 50),
      );

      // Enter alternate screen buffer (CSI ? 1049 h).
      box.write('\x1b[?1049h');
      box.write('alt screen content\r\n');
      await tester.pump();

      expect(scrollController.position.maxScrollExtent, 0.0);
      expect(scrollController.offset, 0.0);

      // Exit alternate screen buffer back to main buffer (CSI ? 1049 l).
      box.write('\x1b[?1049l');
      await tester.pump();

      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

      // Subsequent main-buffer output continues tracking the bottom.
      box.writeLines( 20, prefix: 'after-alt');
      await tester.pump();
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'iOS: viewport growth clamping to bottom re-arms follow; far-up scroll without clamping stays scrolled up',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 120);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      final heightNotifier = ValueNotifier<double>(400);
      addTearDown(heightNotifier.dispose);

      await tester.pumpWidget(
        ValueListenableBuilder<double>(
          valueListenable: heightNotifier,
          builder: (_, height, _) => wrapIos(
            VtTerminalView(
              terminal,
              repaint: box.repaint,
              scrollController: scrollController,
              readOnly: true,
            ),
            height: height,
          ),
        ),
      );
      await tester.pump();

      final viewState = tester.state<VtTerminalViewState>(
        find.byType(VtTerminalView),
      );

      // Scrolled far up: small viewport growth does NOT clamp pixels, so the
      // user's scrollback reading position must be preserved.
      await tester.drag(find.byType(VtTerminalView), const Offset(0, 300));
      await tester.pumpAndSettle();
      final farUpOffset = scrollController.offset;
      expect(farUpOffset, lessThan(scrollController.position.maxScrollExtent - 150));
      expect(viewState.isStickingToBottom, isFalse);

      heightNotifier.value = 460;
      await tester.pump();
      expect(viewState.isStickingToBottom, isFalse);
      expect(scrollController.offset, closeTo(farUpOffset, 0.5));

      box.writeLines( 15, prefix: 'while-far-up');
      await tester.pump();
      expect(scrollController.offset, closeTo(farUpOffset, 0.5));

      // Jump back to bottom, then scroll up only slightly (~40px). Growing the
      // viewport by 140px shrinks maxScrollExtent past pixels and clamps it to
      // the bottom edge, which must re-arm follow-bottom.
      heightNotifier.value = 400;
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

      heightNotifier.value = 540;
      await tester.pump();
      expect(viewState.isStickingToBottom, isTrue);
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

      box.writeLines( 20, prefix: 'after-clamp');
      await tester.pump();
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'iOS: TerminalPage requestSnapToBottom when pixels == maxScrollExtent == 0 re-arms follow for subsequent replay',
    (tester) async {
      final prevWakelock = WakelockPlusPlatformInterface.instance;
      WakelockPlusPlatformInterface.instance = _NoopWakelock();
      addTearDown(() => WakelockPlusPlatformInterface.instance = prevWakelock);

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();
      final wireSession = TrackableTerminalSession();
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(wireSession),
      );
      addTearDown(workspace.dispose);
      final session = workspace.open(buildHost('agent-node'));

      await tester.pumpWidget(
        MaterialApp(
          theme: ThemeData(platform: TargetPlatform.iOS),
          home: SizedBox(
            width: 390,
            height: 600,
            child: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));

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
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'scrollToBottom() before content dimensions are laid out does not throw and arms follow-bottom',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      box.writeLines( 120, prefix: 'prelayout');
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
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );

  testWidgets(
    'iOS: chunked ?2026h CSI 3 J + 2 J redraw during keyboard resize never flashes top of buffer',
    (tester) async {
      final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
      
      box.writeLines( 120, prefix: 'before');
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);
      final heightNotifier = ValueNotifier<double>(600);
      addTearDown(heightNotifier.dispose);

      await tester.pumpWidget(
        ValueListenableBuilder<double>(
          valueListenable: heightNotifier,
          builder: (_, height, _) => wrapIos(
            VtTerminalView(
              terminal,
              repaint: box.repaint,
              scrollController: scrollController,
              readOnly: true,
            ),
            height: height,
          ),
        ),
      );
      await tester.pump();

      final initialMax = scrollController.position.maxScrollExtent;
      expect(initialMax, greaterThan(0));
      expect(scrollController.offset, closeTo(initialMax, 0.5));

      // Chunk 1: TUI begins a synchronized clear-scrollback + full redraw from
      // line 0, arriving before the remaining lines + ?2026l.
      final topChunk = StringBuffer('\x1b[?2026h\x1b[3J\x1b[2J\x1b[H');
      for (var i = 0; i < 15; i++) {
        topChunk.write('after-$i\r\n');
      }
      box.write(topChunk.toString());
      await tester.pump();

      // Viewport shrinks mid-sync (soft keyboard animating up). Buffer must
      // stay on the previous complete frame, never dropping scroll to 0.0.
      heightNotifier.value = 320;
      await tester.pump();
      expect(scrollController.offset, greaterThan(initialMax));
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );

      // Chunk 2: remaining lines + ?2026l close the synchronized frame.
      final bottomChunk = StringBuffer();
      for (var i = 15; i < 120; i++) {
        bottomChunk.write('after-$i\r\n');
      }
      bottomChunk.write('\x1b[?2026l');
      box.write(bottomChunk.toString());
      await tester.pump();

      expect(terminal.isModeEnabled(TerminalMode.synchronizedOutput), isFalse);
      expect(scrollController.position.maxScrollExtent, greaterThan(0));
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
      final vp = VtViewport(terminal: terminal);
      addTearDown(vp.dispose);
      final visible = vp.update().viewportRows.map((r) => r.text.trim()).toList();
      expect(visible, contains('after-119'));
    },
  );

  group('lockMainBufferHeight', () {
    testWidgets(
      'main buffer keeps rows locked across keyboard and compose height shrinks without firing onResize',
      (tester) async {
        final resizes = <(int, int)>[];
        final box = _VtBox();
        addTearDown(box.dispose);
        final terminal = box.terminal;
        box.writeLines( 120);
        final scrollController = ScrollController();
        addTearDown(scrollController.dispose);
        final heightNotifier = ValueNotifier<double>(600);
        addTearDown(heightNotifier.dispose);

        await tester.pumpWidget(
          ValueListenableBuilder<double>(
            valueListenable: heightNotifier,
            builder: (_, height, _) => wrapIos(
              VtTerminalView(
                terminal,
                repaint: box.repaint,
                scrollController: scrollController,
                lockMainBufferHeight: true,
                onResize: (w, h, _, _) => resizes.add((w, h)),
                readOnly: true,
              ),
              height: height,
            ),
          ),
        );
        await tester.pump();

        expect(resizes.length, 1);
        final (initialCols, initialRows) = resizes.single;
        expect(terminal.rows, initialRows);
        expect(
          scrollController.offset,
          closeTo(scrollController.position.maxScrollExtent, 0.5),
        );

        // Soft keyboard pops up, compose bar expands to 4 lines, clears on Send,
        // then soft keyboard dismisses — zero additional onResize callbacks.
        for (final h in [320.0, 260.0, 320.0, 600.0]) {
          heightNotifier.value = h;
          await tester.pump();
          expect(resizes, [(initialCols, initialRows)]);
          expect(terminal.rows, initialRows);
          expect(
            scrollController.offset,
            closeTo(scrollController.position.maxScrollExtent, 0.5),
          );
        }
      },
    );

    testWidgets(
      'sparse main buffer does not scroll past content into trailing blank rows when keyboard shrinks viewport',
      (tester) async {
        final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
        final scrollController = ScrollController();
        addTearDown(scrollController.dispose);
        final heightNotifier = ValueNotifier<double>(600);
        addTearDown(heightNotifier.dispose);

        await tester.pumpWidget(
          ValueListenableBuilder<double>(
            valueListenable: heightNotifier,
            builder: (_, height, _) => wrapIos(
              VtTerminalView(
                terminal,
                repaint: box.repaint,
                scrollController: scrollController,
                lockMainBufferHeight: true,
                readOnly: true,
              ),
              height: height,
            ),
          ),
        );
        await tester.pump();

        // Only 4 lines written at the top of a tall screen; rows below are blank.
        box.writeLines( 4, prefix: 'prompt');
        await tester.pump();
        final fullRows = terminal.rows;
        expect(fullRows, greaterThan(15));

        // Keyboard pops up (height shrinks to ~10 rows). Rows stay locked, and
        // scrollOffset stays at 0.0 so the prompt at the top remains visible.
        heightNotifier.value = 260;
        await tester.pump();
        expect(terminal.rows, fullRows);
        expect(scrollController.offset, 0.0);
        expect(scrollController.position.maxScrollExtent, 0.0);
      },
    );

    testWidgets(
      'alt buffer and width changes still resize immediately while lockMainBufferHeight is enabled',
      (tester) async {
        final resizes = <(int, int)>[];
        final box = _VtBox();
        addTearDown(box.dispose);
        final terminal = box.terminal;
        final scrollController = ScrollController();
        addTearDown(scrollController.dispose);
        final sizeNotifier = ValueNotifier<Size>(const Size(390, 600));
        addTearDown(sizeNotifier.dispose);

        await tester.pumpWidget(
          ValueListenableBuilder<Size>(
            valueListenable: sizeNotifier,
            builder: (_, size, _) => MaterialApp(
              theme: ThemeData(platform: TargetPlatform.iOS),
              home: Scaffold(
                body: SizedBox(
                  width: size.width,
                  height: size.height,
                  child: VtTerminalView(
                    terminal,
                    repaint: box.repaint,
                    scrollController: scrollController,
                    lockMainBufferHeight: true,
                    onResize: (w, h, _, _) => resizes.add((w, h)),
                    readOnly: true,
                  ),
                ),
              ),
            ),
          ),
        );
        await tester.pump();

        final (initialCols, initialRows) = resizes.single;

        // Shrink height in main buffer -> locked, no resize.
        sizeNotifier.value = const Size(390, 300);
        await tester.pump();
        expect(resizes.length, 1);

        // Entering alt buffer while keyboard is up -> immediately syncs to shrunk rows.
        box.write('\x1b[?1049h');
        await tester.pump();
        expect(resizes.length, 2);
        expect(resizes.last.$1, initialCols);
        expect(resizes.last.$2, lessThan(initialRows));

        // Exiting alt buffer while keyboard is still up stays at shrunk rows;
        // dismissing keyboard afterwards restores full rows.
        box.write('\x1b[?1049l');
        await tester.pump();
        final altRows = terminal.rows;
        expect(altRows, lessThan(initialRows));

        sizeNotifier.value = const Size(390, 600);
        await tester.pump();
        expect(terminal.rows, initialRows);

        // Width change (e.g. rotation) while shrunk -> syncs both width and height.
        sizeNotifier.value = const Size(520, 300);
        await tester.pump();
        expect(terminal.cols, greaterThan(initialCols));
        expect(terminal.rows, lessThan(initialRows));
      },
    );

    testWidgets(
      'increasing textStyle line height with unchanged cols still shrinks rows',
      (tester) async {
        final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
        final scrollController = ScrollController();
        addTearDown(scrollController.dispose);
        final lineHeightNotifier = ValueNotifier<double>(1.0);
        addTearDown(lineHeightNotifier.dispose);

        await tester.pumpWidget(
          ValueListenableBuilder<double>(
            valueListenable: lineHeightNotifier,
            builder: (_, lineHeight, _) => wrapIos(
              VtTerminalView(
                terminal,
                repaint: box.repaint,
                scrollController: scrollController,
                lockMainBufferHeight: true,
                textStyle: TerminalStyle(fontSize: 13, height: lineHeight),
                readOnly: true,
              ),
              height: 600,
            ),
          ),
        );
        await tester.pump();

        final initialCols = terminal.cols;
        final initialRows = terminal.rows;

        // Doubling line height leaves cols identical but halves visible rows.
        lineHeightNotifier.value = 2.0;
        await tester.pump();
        expect(terminal.cols, initialCols);
        expect(terminal.rows, lessThan(initialRows));
      },
    );

    testWidgets(
      'scrollback with cleared viewport stays reachable without scrolling into blank trailing rows',
      (tester) async {
        final box = _VtBox();
      addTearDown(box.dispose);
      final terminal = box.terminal;
        final scrollController = ScrollController();
        addTearDown(scrollController.dispose);
        final heightNotifier = ValueNotifier<double>(600);
        addTearDown(heightNotifier.dispose);

        await tester.pumpWidget(
          ValueListenableBuilder<double>(
            valueListenable: heightNotifier,
            builder: (_, height, _) => wrapIos(
              VtTerminalView(
                terminal,
                repaint: box.repaint,
                scrollController: scrollController,
                lockMainBufferHeight: true,
                readOnly: true,
              ),
              height: height,
            ),
          ),
        );
        await tester.pump();

        box.writeLines( 100, prefix: 'hist');
        // Clear visible viewport and home cursor while keeping scrollback intact.
        box.write('\x1b[2J\x1b[Hprompt> ');
        await tester.pump();

        final fullRows = terminal.rows;
        final scrollBackLines = terminal.scrollbackRows;
        expect(scrollBackLines, greaterThan(0));

        // Keyboard shrinks viewport: rows stay locked, scrollback stays
        // reachable, and maxScrollExtent stops at the prompt line instead of
        // including trailing blank viewport rows.
        heightNotifier.value = 300;
        await tester.pump();
        expect(terminal.rows, fullRows);
        expect(scrollController.position.maxScrollExtent, greaterThan(0));
        expect(
          scrollController.offset,
          closeTo(scrollController.position.maxScrollExtent, 0.5),
        );
        final viewState = tester.state<VtTerminalViewState>(
          find.byType(VtTerminalView),
        );
        final fullTerminalExtent =
            terminal.totalRows * viewState.cellSize.height -
            300;
        expect(
          scrollController.position.maxScrollExtent,
          lessThan(fullTerminalExtent - viewState.cellSize.height),
        );
      },
    );

    testWidgets(
      'fresh non-const TerminalStyle on every keyboard rebuild does not reset locked rows, while real fontSize change still resizes',
      (tester) async {
        final resizes = <(int, int)>[];
        final box = _VtBox();
        addTearDown(box.dispose);
        final terminal = box.terminal;
        
        box.writeLines( 120);
        final scrollController = ScrollController();
        addTearDown(scrollController.dispose);
        final heightNotifier = ValueNotifier<double>(600);
        addTearDown(heightNotifier.dispose);
        final fontSizeNotifier = ValueNotifier<double>(13.0);
        addTearDown(fontSizeNotifier.dispose);

        await tester.pumpWidget(
          ValueListenableBuilder<double>(
            valueListenable: heightNotifier,
            builder: (_, height, _) => ValueListenableBuilder<double>(
              valueListenable: fontSizeNotifier,
              builder: (_, fontSize, _) => wrapIos(
                VtTerminalView(
                  terminal,
                  repaint: box.repaint,
                  scrollController: scrollController,
                  lockMainBufferHeight: true,
                  onResize: (w, h, _, _) => resizes.add((w, h)),
                  // Intentionally non-const, matching TerminalSurface.build():
                  // each keyboard animation frame allocates a fresh instance.
                  textStyle: TerminalStyle(
                    fontSize: fontSize,
                  ),
                  readOnly: true,
                ),
                height: height,
              ),
            ),
          ),
        );
        await tester.pump();

        expect(resizes.length, 1);
        final (initialCols, initialRows) = resizes.single;

        // Simulate multi-frame iOS keyboard animation up and down.
        for (final h in [520.0, 420.0, 320.0, 420.0, 520.0, 600.0]) {
          heightNotifier.value = h;
          await tester.pump();
          expect(resizes, [(initialCols, initialRows)]);
          expect(terminal.rows, initialRows);
          expect(
            scrollController.offset,
            closeTo(scrollController.position.maxScrollExtent, 0.5),
          );
        }

        // A real fontSize change must still invalidate the lock and resize.
        fontSizeNotifier.value = 16.0;
        await tester.pump();
        expect(resizes.length, 2);
        expect(terminal.cols, lessThan(initialCols));
        expect(terminal.rows, lessThan(initialRows));
      },
    );
  });
}
