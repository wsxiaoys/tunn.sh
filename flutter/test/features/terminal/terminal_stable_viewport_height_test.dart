import 'package:flutter/material.dart';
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
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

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
}
