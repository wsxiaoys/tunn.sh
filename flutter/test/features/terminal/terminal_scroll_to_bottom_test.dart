import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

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

  void writeLines(Terminal terminal, int count, {String prefix = 'line'}) {
    for (var i = 0; i < count; i++) {
      terminal.write('$prefix $i\r\n');
    }
  }

  testWidgets(
    'iOS: stays stuck to bottom when buffer clears and new output streams in',
    (tester) async {
      final terminal = Terminal(maxLines: 10000);
      writeLines(terminal, 100, prefix: 'old');
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          TerminalView(
            terminal,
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
      terminal.write('\x1b[2J\x1b[3J\x1b[H');
      await tester.pump();

      writeLines(terminal, 80, prefix: 'agent');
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
      final terminal = Terminal(maxLines: 10000);
      writeLines(terminal, 100, prefix: 'old');
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      final heightNotifier = ValueNotifier<double>(500);
      addTearDown(heightNotifier.dispose);

      await tester.pumpWidget(
        ValueListenableBuilder<double>(
          valueListenable: heightNotifier,
          builder: (_, height, _) => wrapIos(
            TerminalView(
              terminal,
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
      writeLines(terminal, 25, prefix: 'prompt');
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
      final terminal = Terminal(maxLines: 10000);
      writeLines(terminal, 100, prefix: 'old');
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      final heightNotifier = ValueNotifier<double>(540);
      addTearDown(heightNotifier.dispose);

      await tester.pumpWidget(
        ValueListenableBuilder<double>(
          valueListenable: heightNotifier,
          builder: (_, height, _) => wrapIos(
            TerminalView(
              terminal,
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

      writeLines(terminal, 20, prefix: 'blocked');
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
      final terminal = Terminal(maxLines: 10000);
      writeLines(terminal, 100);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          TerminalView(
            terminal,
            scrollController: scrollController,
            readOnly: true,
          ),
        ),
      );
      await tester.pump();

      final initialMax = scrollController.position.maxScrollExtent;
      expect(scrollController.offset, closeTo(initialMax, 0.5));

      // User scrolls up.
      await tester.drag(find.byType(TerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();

      final scrolledUpOffset = scrollController.offset;
      expect(scrolledUpOffset, lessThan(initialMax - 50));

      // New output arrives — should NOT jump back to bottom.
      writeLines(terminal, 10, prefix: 'more');
      await tester.pump();
      expect(scrollController.offset, closeTo(scrolledUpOffset, 0.5));

      // User scrolls back to the bottom.
      scrollController.jumpTo(scrollController.position.maxScrollExtent);
      await tester.pump();

      // New output arrives — should stick to bottom again.
      writeLines(terminal, 10, prefix: 'tail');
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
      final terminal = Terminal(maxLines: 10000);
      writeLines(terminal, 100);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          TerminalView(
            terminal,
            scrollController: scrollController,
            readOnly: true,
          ),
        ),
      );
      await tester.pump();

      // Scroll up, then write new output BEFORE layout runs, then jump to the
      // ScrollPosition's (not-yet-updated) maxScrollExtent — the exact sequence
      // TerminalView._scrollToBottom() and tab-switch snapping perform.
      await tester.drag(find.byType(TerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();

      writeLines(terminal, 20, prefix: 'pending');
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

      writeLines(session.terminal, 155, prefix: 'agent');
      await tester.pump();

      final scrollController = tester
          .widget<TerminalView>(find.byType(TerminalView))
          .scrollController!;
      final initialMax = scrollController.position.maxScrollExtent;
      expect(initialMax, greaterThan(0));
      expect(scrollController.offset, closeTo(initialMax, 0.5));

      // User scrolls up into scrollback and leaves the terminal page open.
      await tester.drag(find.byType(TerminalView), const Offset(0, 200));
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
      writeLines(session.terminal, 40, prefix: 'after-entry');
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
      final terminal = Terminal(maxLines: 10000);
      writeLines(terminal, 155);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          TerminalView(
            terminal,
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
        find.byType(TerminalView),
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

      writeLines(terminal, 40, prefix: 'tail');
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
      final terminal = Terminal(maxLines: 10000);
      writeLines(terminal, 155);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          TerminalView(
            terminal,
            scrollController: scrollController,
            readOnly: true,
          ),
        ),
      );
      await tester.pump();

      final max = scrollController.position.maxScrollExtent;
      expect(scrollController.offset, closeTo(max, 0.5));

      await tester.fling(
        find.byType(TerminalView),
        const Offset(0, 200),
        800,
      );
      for (var i = 0; i < 60; i++) {
        await tester.pump(const Duration(milliseconds: 16));
      }

      final scrolledUp = scrollController.offset;
      expect(scrolledUp, lessThan(max - 50));

      // New output must NOT drag the user back to the bottom.
      writeLines(terminal, 40, prefix: 'up-tail');
      await tester.pump();
      await tester.pump();
      expect(scrollController.offset, closeTo(scrolledUp, 0.5));
    },
  );

  testWidgets(
    'iOS: in-flight ballistic without user scroll cannot clear follow or drag off bottom',
    (tester) async {
      final terminal = Terminal(maxLines: 10000);
      writeLines(terminal, 155);
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      await tester.pumpWidget(
        wrapIos(
          TerminalView(
            terminal,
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

      writeLines(terminal, 40, prefix: 'ballistic-tail');
      await tester.pump();
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
    },
  );
}
