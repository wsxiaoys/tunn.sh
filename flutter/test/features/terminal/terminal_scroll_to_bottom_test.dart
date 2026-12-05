import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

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
}
