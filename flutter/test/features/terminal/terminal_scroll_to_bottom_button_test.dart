import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
import 'package:vt/vt.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}

void main() {
  late WakelockPlusPlatformInterface prevWakelock;

  setUp(() {
    prevWakelock = WakelockPlusPlatformInterface.instance;
    WakelockPlusPlatformInterface.instance = _NoopWakelock();
  });

  tearDown(() {
    WakelockPlusPlatformInterface.instance = prevWakelock;
  });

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

  Future<({
    TerminalWorkspaceController workspace,
    TerminalSessionController session,
    ScrollController scrollController,
  })> pumpTerminalPage(WidgetTester tester) async {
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
    return (
      workspace: workspace,
      session: session,
      scrollController: scrollController,
    );
  }

  bool isButtonVisible(WidgetTester tester) {
    final finder = find.byType(TerminalScrollToBottomButton);
    if (finder.evaluate().isEmpty) {
      return false;
    }
    return tester.widget<TerminalScrollToBottomButton>(finder).visible;
  }

  testWidgets('hidden when at bottom even with long scrollback', (
    tester,
  ) async {
    final env = await pumpTerminalPage(tester);

    writeSessionLines(env.session, 160, prefix: 'history');
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 200));

    expect(env.scrollController.position.maxScrollExtent, greaterThan(200));
    expect(
      env.scrollController.offset,
      closeTo(env.scrollController.position.maxScrollExtent, 0.5),
    );
    expect(isButtonVisible(tester), isFalse);
  });

  testWidgets('hidden on tiny scroll nudge below threshold (< 80px)', (
    tester,
  ) async {
    final env = await pumpTerminalPage(tester);

    writeSessionLines(env.session, 160, prefix: 'history');
    await tester.pump();

    final maxExtent = env.scrollController.position.maxScrollExtent;
    expect(maxExtent, greaterThan(200));

    env.scrollController.jumpTo(maxExtent - 40);
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 200));

    expect(isButtonVisible(tester), isFalse);
  });

  testWidgets('visible when scrolled up past threshold (>= 80px)', (
    tester,
  ) async {
    final env = await pumpTerminalPage(tester);

    writeSessionLines(env.session, 160, prefix: 'history');
    await tester.pump();

    await tester.drag(find.byType(TerminalSurface), const Offset(0, 220));
    await tester.pumpAndSettle();

    final distanceFromBottom =
        env.scrollController.position.maxScrollExtent -
        env.scrollController.offset;
    expect(distanceFromBottom, greaterThanOrEqualTo(80));
    expect(isButtonVisible(tester), isTrue);
    expect(
      find.byKey(TerminalScrollToBottomButton.buttonKey),
      findsOneWidget,
    );
  });

  testWidgets(
    'tapping button snaps to bottom, re-arms follow-bottom, and hides button',
    (tester) async {
      final env = await pumpTerminalPage(tester);

      writeSessionLines(env.session, 160, prefix: 'history');
      await tester.pump();

      await tester.drag(find.byType(TerminalSurface), const Offset(0, 240));
      await tester.pumpAndSettle();
      expect(isButtonVisible(tester), isTrue);

      await tester.tap(find.byKey(TerminalScrollToBottomButton.buttonKey));
      await tester.pump();
      await tester.pumpAndSettle();

      expect(
        env.scrollController.offset,
        closeTo(env.scrollController.position.maxScrollExtent, 0.5),
      );
      expect(isButtonVisible(tester), isFalse);

      // Follow-bottom is re-armed: new output keeps viewport pinned at bottom.
      writeSessionLines(env.session, 30, prefix: 'after-tap');
      await tester.pump();
      await tester.pump();

      expect(
        env.scrollController.offset,
        closeTo(env.scrollController.position.maxScrollExtent, 0.5),
      );
      expect(isButtonVisible(tester), isFalse);
    },
  );

  testWidgets('manually scrolling back to bottom hides the button', (
    tester,
  ) async {
    final env = await pumpTerminalPage(tester);

    writeSessionLines(env.session, 160, prefix: 'history');
    await tester.pump();

    await tester.drag(find.byType(TerminalSurface), const Offset(0, 220));
    await tester.pumpAndSettle();
    expect(isButtonVisible(tester), isTrue);

    env.scrollController.jumpTo(env.scrollController.position.maxScrollExtent);
    await tester.pump();
    await tester.pumpAndSettle();

    expect(isButtonVisible(tester), isFalse);
  });

  testWidgets(
    'clearing scrollback or entering alternate screen hides the button',
    (tester) async {
      final env = await pumpTerminalPage(tester);

      writeSessionLines(env.session, 160, prefix: 'history');
      await tester.pump();

      // Scroll up and verify button is visible, then clear scrollback.
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 220));
      await tester.pumpAndSettle();
      expect(isButtonVisible(tester), isTrue);

      env.session.writeTerminal('\x1b[2J\x1b[3J\x1b[H');
      await tester.pump();
      await tester.pumpAndSettle();
      expect(isButtonVisible(tester), isFalse);

      // Repopulate scrollback, scroll up again, then enter alternate screen.
      writeSessionLines(env.session, 160, prefix: 'main');
      await tester.pump();

      await tester.drag(find.byType(TerminalSurface), const Offset(0, 220));
      await tester.pumpAndSettle();
      expect(isButtonVisible(tester), isTrue);

      env.session.writeTerminal('\x1b[?1049halt screen\r\n');
      await tester.pump();
      await tester.pumpAndSettle();
      expect(env.scrollController.position.maxScrollExtent, 0.0);
      expect(isButtonVisible(tester), isFalse);
    },
  );

  testWidgets(
    'new output arriving while scrolled up pushes distance past threshold and reveals button',
    (tester) async {
      final env = await pumpTerminalPage(tester);

      writeSessionLines(env.session, 160, prefix: 'history');
      await tester.pump();

      // Nudge slightly up (disengages follow-bottom, still below 80px show
      // threshold).
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 40));
      await tester.pumpAndSettle();

      final initialDistance =
          env.scrollController.position.maxScrollExtent -
          env.scrollController.offset;
      expect(initialDistance, greaterThan(0));
      expect(initialDistance, lessThan(80));
      expect(isButtonVisible(tester), isFalse);

      // Streaming new output grows maxScrollExtent while pixels stays put,
      // pushing distance past 80px and revealing the button.
      writeSessionLines(env.session, 20, prefix: 'incoming');
      await tester.pump();
      await tester.pumpAndSettle();

      final updatedDistance =
          env.scrollController.position.maxScrollExtent -
          env.scrollController.offset;
      expect(updatedDistance, greaterThanOrEqualTo(80));
      expect(isButtonVisible(tester), isTrue);
    },
  );

  testWidgets('hidden while switching or disconnected overlay is shown', (
    tester,
  ) async {
    final env = await pumpTerminalPage(tester);

    writeSessionLines(env.session, 160, prefix: 'history');
    await tester.pump();

    await tester.drag(find.byType(TerminalSurface), const Offset(0, 220));
    await tester.pumpAndSettle();
    expect(isButtonVisible(tester), isTrue);

    // Switching overlay hides the button.
    env.session.beginTabSwitch('tab-2', title: 'Tab 2');
    await tester.pump();
    expect(find.byType(TerminalSwitchingOverlay), findsOneWidget);
    expect(find.byType(TerminalScrollToBottomButton), findsNothing);
    expect(isButtonVisible(tester), isFalse);

    // Cancelling tab switch restores live terminal (and button since still
    // scrolled up).
    env.session.cancelTabSwitch();
    await tester.pump();
    await tester.pumpAndSettle();
    expect(find.byType(TerminalSwitchingOverlay), findsNothing);
    expect(isButtonVisible(tester), isTrue);

    // Disconnected overlay hides the button.
    await tester.runAsync(env.session.disconnect);
    await tester.pump();
    expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);
    expect(find.byType(TerminalScrollToBottomButton), findsNothing);
    expect(isButtonVisible(tester), isFalse);
  });

  testWidgets(
    'iOS top overscroll with short scrollback does not flash button',
    (tester) async {
      final env = await pumpTerminalPage(tester);

      // Write just enough lines to create a small scrollback (< 80px).
      writeSessionLines(env.session, 26, prefix: 'short');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 200));

      final maxExtent = env.scrollController.position.maxScrollExtent;
      expect(maxExtent, greaterThan(0));
      expect(maxExtent, lessThan(80));

      // Simulate iOS BouncingScrollPhysics rubber-banding past the top
      // (pixels < 0) so raw `maxScrollExtent - pixels` exceeds 80px.
      env.scrollController.jumpTo(-120);
      await tester.pump();
      expect(env.scrollController.offset, lessThan(0));
      expect(maxExtent - env.scrollController.offset, greaterThanOrEqualTo(80));
      expect(isButtonVisible(tester), isFalse);
    },
  );

  testWidgets(
    'hysteresis band keeps button visible between 16px and 80px until within 16px',
    (tester) async {
      final env = await pumpTerminalPage(tester);

      writeSessionLines(env.session, 160, prefix: 'history');
      await tester.pump();

      final maxExtent = env.scrollController.position.maxScrollExtent;
      // Scroll above the 80px show threshold.
      env.scrollController.jumpTo(maxExtent - 150);
      await tester.pumpAndSettle();
      expect(isButtonVisible(tester), isTrue);

      // Scroll back down into the (16, 80) hysteresis band: button stays visible.
      env.scrollController.jumpTo(maxExtent - 40);
      await tester.pumpAndSettle();
      expect(isButtonVisible(tester), isTrue);

      // Scroll within 16px of bottom: button hides.
      env.scrollController.jumpTo(maxExtent - 10);
      await tester.pumpAndSettle();
      expect(isButtonVisible(tester), isFalse);
    },
  );

  testWidgets(
    'tapping button preserves compose field focus and does not focus terminal',
    (tester) async {
      final env = await pumpTerminalPage(tester);

      writeSessionLines(env.session, 160, prefix: 'history');
      await tester.pump();

      // Focus the compose TextField.
      final composeField = find.byType(TextField);
      expect(composeField, findsOneWidget);
      await tester.tap(composeField);
      await tester.pump();
      final composeFocus = tester.widget<TextField>(composeField).focusNode!;
      final terminalFocus = tester
          .widget<VtTerminalView>(find.byType(VtTerminalView))
          .focusNode!;
      expect(composeFocus.hasFocus, isTrue);
      expect(terminalFocus.hasFocus, isFalse);

      // Scroll up far enough to reveal the button.
      env.scrollController.jumpTo(
        env.scrollController.position.maxScrollExtent - 220,
      );
      await tester.pumpAndSettle();
      expect(isButtonVisible(tester), isTrue);

      // Tap the button: jumps to bottom while keeping compose focus intact.
      await tester.tap(find.byKey(TerminalScrollToBottomButton.buttonKey));
      await tester.pumpAndSettle();

      expect(
        env.scrollController.offset,
        closeTo(env.scrollController.position.maxScrollExtent, 0.5),
      );
      expect(isButtonVisible(tester), isFalse);
      expect(composeFocus.hasFocus, isTrue);
      expect(terminalFocus.hasFocus, isFalse);
    },
  );

  testWidgets('switching active session resets button visibility', (
    tester,
  ) async {
    final env = await pumpTerminalPage(tester);

    writeSessionLines(env.session, 160, prefix: 'history');
    await tester.pump();

    env.scrollController.jumpTo(
      env.scrollController.position.maxScrollExtent - 220,
    );
    await tester.pumpAndSettle();
    expect(isButtonVisible(tester), isTrue);

    // Open and switch to a second session (at bottom).
    final second = env.workspace.open(buildHost('second-node'));
    writeSessionLines(second, 120, prefix: 'second');
    await tester.pump();
    await tester.pumpAndSettle();

    expect(isButtonVisible(tester), isFalse);
  });
}
