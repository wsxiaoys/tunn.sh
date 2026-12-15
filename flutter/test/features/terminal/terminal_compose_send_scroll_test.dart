import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';

void main() {
  void writeLines(
    TerminalSessionController session,
    int count, {
    String prefix = 'line',
  }) {
    for (var i = 0; i < count; i++) {
      session.writeTerminal('$prefix $i\r\n');
    }
  }

  List<String> sentStrings(FakeTerminalSession wireSession) {
    return wireSession.sent.map(utf8.decode).toList();
  }

  Future<({
    FakeTerminalSession wireSession,
    ScrollController scrollController,
    VtTerminalViewState viewState,
    TerminalSessionController session,
  })> pumpTerminalPage(WidgetTester tester) async {
    addTearDown(installNoopWakelock());

    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();
    final wireSession = FakeTerminalSession();
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.immediate(wireSession),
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

    writeLines(session, 140, prefix: 'history');
    await tester.pump();

    final scrollController = tester
        .widget<VtTerminalView>(find.byType(VtTerminalView))
        .scrollController!;
    final viewState = tester.state<VtTerminalViewState>(
      find.byType(VtTerminalView),
    );

    expect(scrollController.position.maxScrollExtent, greaterThan(0));
    expect(
      scrollController.offset,
      closeTo(scrollController.position.maxScrollExtent, 0.5),
    );
    expect(viewState.isStickingToBottom, isTrue);

    return (
      wireSession: wireSession,
      scrollController: scrollController,
      viewState: viewState,
      session: session,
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
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 200));
      await tester.pumpAndSettle();
      expect(scrollController.offset, lessThan(initialMax - 50));
      expect(viewState.isStickingToBottom, isFalse);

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
      expect(viewState.isStickingToBottom, isTrue);

      // Flush the 120 ms delayed Enter and verify both writes were recorded.
      await tester.pump(const Duration(milliseconds: 150));
      final writes = sentStrings(harness.wireSession);
      expect(writes, contains('hello from compose'));
      expect(writes, contains('\r'));

      // Follow-bottom remains armed for the agent's reply arriving right after.
      writeLines(harness.session, 30, prefix: 'reply');
      await tester.pump();
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
      expect(viewState.isStickingToBottom, isTrue);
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
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 200));
      await tester.pumpAndSettle();
      expect(scrollController.offset, lessThan(initialMax - 50));
      expect(viewState.isStickingToBottom, isFalse);

      // Enter text in the compose input line and tap Insert without Enter.
      await tester.enterText(find.byType(TextField), 'partial command');
      await tester.pump();
      await tester.tap(find.byTooltip('Insert without Enter'));
      await tester.pump();

      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
      expect(viewState.isStickingToBottom, isTrue);

      final writes = sentStrings(harness.wireSession);
      expect(writes, contains('partial command'));
      expect(writes, isNot(contains('\r')));

      // Follow-bottom remains armed for subsequent output.
      writeLines(harness.session, 30, prefix: 'echo');
      await tester.pump();
      expect(
        scrollController.offset,
        closeTo(scrollController.position.maxScrollExtent, 0.5),
      );
      expect(viewState.isStickingToBottom, isTrue);
    },
  );

  testWidgets(
    'compose Send cancels pending delayed Enter when TerminalPage is disposed',
    (tester) async {
      final harness = await pumpTerminalPage(tester);

      await tester.enterText(find.byType(TextField), 'before dispose');
      await tester.pump();
      await tester.tap(find.byTooltip('Send'));
      await tester.pump();

      // Dispose TerminalPage before the 120 ms Enter timer fires.
      await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
      await tester.pump(const Duration(milliseconds: 200));

      final writes = sentStrings(harness.wireSession);
      expect(writes, contains('before dispose'));
      expect(writes, isNot(contains('\r')));
    },
  );

  testWidgets(
    'rapid consecutive compose Sends flush pending Enter before the second line',
    (tester) async {
      final harness = await pumpTerminalPage(tester);

      await tester.enterText(find.byType(TextField), 'first line');
      await tester.pump();
      await tester.tap(find.byTooltip('Send'));
      await tester.pump(const Duration(milliseconds: 30));

      await tester.enterText(find.byType(TextField), 'second line');
      await tester.pump();
      await tester.tap(find.byTooltip('Send'));
      await tester.pump(const Duration(milliseconds: 150));

      final writes = sentStrings(harness.wireSession);
      expect(writes, equals(['first line', '\r', 'second line', '\r']));
    },
  );
}
