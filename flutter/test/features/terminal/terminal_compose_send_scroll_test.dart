import 'dart:convert';

import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}

void main() {
  void writeLines(Terminal terminal, int count, {String prefix = 'line'}) {
    for (var i = 0; i < count; i++) {
      terminal.write('$prefix $i\r\n');
    }
  }

  List<String> sentStrings(TrackableTerminalSession wireSession) {
    return wireSession.sent.map(utf8.decode).toList();
  }

  Future<({
    TrackableTerminalSession wireSession,
    ScrollController scrollController,
    TerminalViewState viewState,
    Terminal terminal,
  })> pumpTerminalPage(WidgetTester tester) async {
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

    writeLines(session.terminal, 140, prefix: 'history');
    await tester.pump();

    final scrollController = tester
        .widget<TerminalView>(find.byType(TerminalView))
        .scrollController!;
    final viewState = tester.state<TerminalViewState>(
      find.byType(TerminalView),
    );

    expect(scrollController.position.maxScrollExtent, greaterThan(0));
    expect(
      scrollController.offset,
      closeTo(scrollController.position.maxScrollExtent, 0.5),
    );
    expect(viewState.renderTerminal.stickToBottom, isTrue);

    return (
      wireSession: wireSession,
      scrollController: scrollController,
      viewState: viewState,
      terminal: session.terminal,
    );
  }

  testWidgets(
    'compose Send snaps viewport to bottom, re-arms follow-bottom, and sends text + Enter',
    (tester) async {
      final harness = await pumpTerminalPage(tester);
      final scrollController = harness.scrollController;
      final viewState = harness.viewState;
      final initialMax = scrollController.position.maxScrollExtent;

      // Scroll up into history.
      await tester.drag(find.byType(TerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();
      expect(scrollController.offset, lessThan(initialMax - 50));
      expect(viewState.renderTerminal.stickToBottom, isFalse);

      // Enter text in the compose input line and tap Send.
      await tester.enterText(find.byType(TextField), 'hello from compose');
      await tester.pump();
      await tester.tap(find.byTooltip('Send'));
      await tester.pump();

      // Viewport snaps immediately (before the 120 ms delayed Enter) and
      // re-arms follow-bottom.
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
      expect(viewState.renderTerminal.stickToBottom, isTrue);

      // Flush the 120 ms delayed Enter and verify both writes were recorded.
      await tester.pump(const Duration(milliseconds: 150));
      final writes = sentStrings(harness.wireSession);
      expect(writes, contains('hello from compose'));
      expect(writes, contains('\r'));

      // Follow-bottom remains armed for the agent's reply arriving right after.
      writeLines(harness.terminal, 30, prefix: 'reply');
      await tester.pump();
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
      expect(viewState.renderTerminal.stickToBottom, isTrue);
    },
  );

  testWidgets(
    'compose Insert without Enter snaps viewport to bottom, re-arms follow-bottom, and sends text',
    (tester) async {
      final harness = await pumpTerminalPage(tester);
      final scrollController = harness.scrollController;
      final viewState = harness.viewState;
      final initialMax = scrollController.position.maxScrollExtent;

      // Scroll up into history.
      await tester.drag(find.byType(TerminalView), const Offset(0, 200));
      await tester.pumpAndSettle();
      expect(scrollController.offset, lessThan(initialMax - 50));
      expect(viewState.renderTerminal.stickToBottom, isFalse);

      // Enter text in the compose input line and tap Insert without Enter.
      await tester.enterText(find.byType(TextField), 'partial command');
      await tester.pump();
      await tester.tap(find.byTooltip('Insert without Enter'));
      await tester.pump();

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
      expect(viewState.renderTerminal.stickToBottom, isTrue);

      final writes = sentStrings(harness.wireSession);
      expect(writes, contains('partial command'));
      expect(writes, isNot(contains('\r')));

      // Follow-bottom remains armed for subsequent output.
      writeLines(harness.terminal, 30, prefix: 'echo');
      await tester.pump();
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
      expect(viewState.renderTerminal.stickToBottom, isTrue);
    },
  );
}
