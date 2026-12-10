import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_next_blocked_pill.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';
import 'package:vt/vt.dart';

import '../../support/test_doubles.dart';

class _PerHostTerminalRepository implements SshTerminalRepository {
  _PerHostTerminalRepository(this.sessionsByHostName);

  final Map<String, SshTerminalSession> sessionsByHostName;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) async {
    return sessionsByHostName[host.name] ?? FakeTerminalSession();
  }
}

RoomTarget _namedHost(String name) => RoomTarget(
  id: 'room-node-$name',
  name: name,
  host: '192.168.1.1',
  port: 22,
  username: 'user',
  privateKey: 'test-key',
);

const _blockedStatus = AgentStatus(
  state: AgentState.blocked,
  kind: AgentBlockedKind.permission,
  since: '2026-12-10T10:00:00Z',
);

const _workingStatus = AgentStatus(
  state: AgentState.working,
  since: '2026-12-10T10:01:00Z',
);

void main() {
  void useCompactPhoneViewport(WidgetTester tester, {double width = 360}) {
    tester.view.physicalSize = Size(width, 800);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);
  }

  Future<
    ({
      TerminalWorkspaceController workspace,
      ControllableAuxSession laptopAux,
      ControllableAuxSession serverAux,
      ValueNotifier<List<BlockedAgentTarget>> blockedTargets,
      List<BlockedAgentTarget> selected,
    })
  >
  pumpBlockedTerminalPage(
    WidgetTester tester, {
    Duration pillDuration = const Duration(seconds: 7),
    Brightness brightness = Brightness.dark,
    double viewInsetsBottom = 0,
    List<BlockedAgentTarget> initialTargets = const [
      BlockedAgentTarget(
        nodeName: 'laptop',
        tab: 't2',
        title: 'run-migrations',
        since: '2026-12-10T10:01:00Z',
      ),
      BlockedAgentTarget(
        nodeName: 'server',
        tab: 's1',
        title: 'deploy-prod',
        since: '2026-12-10T10:02:00Z',
      ),
    ],
  }) async {
    useCompactPhoneViewport(tester);
    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();

    final laptopAux = ControllableAuxSession(
      state: const TermState(
        muxer: 'herdr',
        tabs: [
          TerminalTab(
            id: 't1',
            title: 'approve-pr',
            active: true,
            status: _blockedStatus,
          ),
          TerminalTab(
            id: 't2',
            title: 'run-migrations',
            status: _blockedStatus,
          ),
        ],
      ),
    );
    final serverAux = ControllableAuxSession(
      state: const TermState(
        muxer: 'herdr',
        tabs: [
          TerminalTab(
            id: 's1',
            title: 'deploy-prod',
            active: true,
            status: _blockedStatus,
          ),
        ],
      ),
    );

    final repo = _PerHostTerminalRepository({
      'laptop': laptopAux,
      'server': serverAux,
    });
    final workspace = TerminalWorkspaceController(repo);
    addTearDown(workspace.dispose);
    workspace.open(_namedHost('laptop'));

    final blockedTargets = ValueNotifier<List<BlockedAgentTarget>>(
      initialTargets,
    );
    addTearDown(blockedTargets.dispose);
    final selected = <BlockedAgentTarget>[];

    await tester.pumpWidget(
      MaterialApp(
        theme: ThemeData(brightness: brightness),
        home: MediaQuery(
          data: MediaQueryData(
            size: const Size(360, 800),
            viewInsets: EdgeInsets.only(bottom: viewInsetsBottom),
          ),
          child: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            blockedTargets: blockedTargets,
            onSelectBlockedTarget: selected.add,
            nextBlockedPillDuration: pillDuration,
          ),
        ),
      ),
    );
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 300));

    return (
      workspace: workspace,
      laptopAux: laptopAux,
      serverAux: serverAux,
      blockedTargets: blockedTargets,
      selected: selected,
    );
  }

  Future<void> setActiveTabState(
    WidgetTester tester,
    TerminalWorkspaceController workspace,
    ControllableAuxSession aux, {
    AgentState nextState = AgentState.working,
  }) async {
    aux.state = TermState(
      muxer: 'herdr',
      tabs: [
        TerminalTab(
          id: 't1',
          title: 'approve-pr',
          active: true,
          status: AgentStatus(state: nextState),
        ),
        const TerminalTab(
          id: 't2',
          title: 'run-migrations',
          status: _blockedStatus,
        ),
      ],
    );
    workspace.activeSession!.refreshState();
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 50));
  }

  group('Unified floating Next blocked pill while active tab is blocked', () {
    testWidgets(
      'hidden when blockedTargets is empty; floats above fixed-height '
      'TerminalBlockedKeypad without changing keypad height when non-empty',
      (tester) async {
        final env = await pumpBlockedTerminalPage(
          tester,
          initialTargets: const <BlockedAgentTarget>[],
        );

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
        final keypadHeightWithoutPill = tester
            .getSize(find.byType(TerminalKeyboardBar))
            .height;

        // Populate blockedTargets: floating pill appears above the keypad,
        // and TerminalKeyboardBar height stays 100% identical (no PTY resize).
        const nextTarget = BlockedAgentTarget(
          nodeName: 'laptop',
          tab: 't2',
          title: 'run-migrations',
        );
        env.blockedTargets.value = const [nextTarget];
        await tester.pump();

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
        expect(find.text('run-migrations'), findsOneWidget);

        final keypadHeightWithPill = tester
            .getSize(find.byType(TerminalKeyboardBar))
            .height;
        expect(keypadHeightWithPill, keypadHeightWithoutPill);

        final pillRect = tester.getRect(
          find.byKey(terminalNextBlockedPillKey),
        );
        final keypadRect = tester.getRect(find.byType(TerminalKeyboardBar));
        expect(pillRect.bottom, lessThanOrEqualTo(keypadRect.top));

        // Tapping jumps to next blocked target.
        await tester.tap(find.byKey(terminalNextBlockedPillTapKey));
        await tester.pump();
        expect(env.selected, const [nextTarget]);
      },
    );

    testWidgets('stays visible past 7s (no auto-dismiss while blocked)', (
      tester,
    ) async {
      await pumpBlockedTerminalPage(
        tester,
        pillDuration: const Duration(seconds: 3),
      );

      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

      await tester.pump(const Duration(seconds: 10));
      expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
    });

    testWidgets(
      'dismissing with × hides pill for current blocked tab only and resets '
      'on tab switch or unblock',
      (tester) async {
        final env = await pumpBlockedTerminalPage(tester);
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

        // Dismiss while blocked on t1.
        await tester.tap(find.byKey(terminalNextBlockedPillDismissKey));
        await tester.pump();
        expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
        expect(env.selected, isEmpty);

        // Switching to another blocked tab (t2) resets dismissal -> pill shows.
        env.laptopAux.state = const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 't1',
              title: 'approve-pr',
              status: _blockedStatus,
            ),
            TerminalTab(
              id: 't2',
              title: 'run-migrations',
              active: true,
              status: _blockedStatus,
            ),
          ],
        );
        env.workspace.activeSession!.refreshState();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

        // Dismiss on t2, then unblock t2 -> post-unblock pill surfaces cleanly.
        await tester.tap(find.byKey(terminalNextBlockedPillDismissKey));
        await tester.pump();
        expect(find.byKey(terminalNextBlockedPillKey), findsNothing);

        env.laptopAux.state = const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 't1',
              title: 'approve-pr',
              status: _blockedStatus,
            ),
            TerminalTab(
              id: 't2',
              title: 'run-migrations',
              active: true,
              status: _workingStatus,
            ),
          ],
        );
        env.workspace.activeSession!.refreshState();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
      },
    );

    testWidgets(
      'renders cleanly on 360px narrow screen with long cross-node labels in '
      'dark and light themes',
      (tester) async {
        const longTargets = [
          BlockedAgentTarget(
            nodeName: 'production-gpu-cluster-east-01',
            tab: 't-long',
            title: 'refactor-authentication-middleware-and-migrations',
          ),
          BlockedAgentTarget(
            nodeName: 'laptop',
            tab: 't-other',
            title: 'fix-tests',
          ),
        ];

        for (final brightness in Brightness.values) {
          await pumpBlockedTerminalPage(
            tester,
            brightness: brightness,
            initialTargets: longTargets,
          );
          expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
          expect(
            find.descendant(
              of: find.byKey(terminalNextBlockedPillKey),
              matching: find.text('2'),
            ),
            findsOneWidget,
          );
          expect(tester.takeException(), isNull);
        }
      },
    );
  });

  group('Post-unblock Next blocked pill in TerminalPage', () {
    testWidgets(
      'remains visible in same spot when active blocked tab unblocks, updates '
      'dynamically, and tapping jumps and dismisses',
      (tester) async {
        final env = await pumpBlockedTerminalPage(tester);

        // While blocked, both blocked keypad and floating pill are visible.
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

        // User taps 'y' on blocked keypad and the same tab transitions to working.
        await tester.tap(find.text('y'));
        await tester.pump();
        await setActiveTabState(tester, env.workspace, env.laptopAux);

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
        expect(find.text('run-migrations'), findsOneWidget);
        expect(
          find.descendant(
            of: find.byKey(terminalNextBlockedPillKey),
            matching: find.text('2'),
          ),
          findsOneWidget,
        );

        // First target unblocks on its own while pill is visible -> updates
        // dynamically to the remaining cross-node target.
        env.blockedTargets.value = const [
          BlockedAgentTarget(
            nodeName: 'server',
            tab: 's1',
            title: 'deploy-prod',
          ),
        ];
        await tester.pump();

        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
        expect(find.text('server'), findsOneWidget);
        expect(
          find.descendant(
            of: find.byKey(terminalNextBlockedPillKey),
            matching: find.text('2'),
          ),
          findsNothing,
        );

        // Tapping jumps to target and dismisses pill immediately.
        await tester.tap(find.byKey(terminalNextBlockedPillTapKey));
        await tester.pump();

        expect(env.selected, hasLength(1));
        expect(env.selected.single.nodeName, 'server');
        expect(env.selected.single.tab, 's1');
        expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
      },
    );

    testWidgets('auto-dismisses after configured timeout', (tester) async {
      final env = await pumpBlockedTerminalPage(
        tester,
        pillDuration: const Duration(seconds: 3),
      );

      await setActiveTabState(tester, env.workspace, env.laptopAux);
      expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

      await tester.pump(const Duration(seconds: 2));
      expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

      await tester.pump(const Duration(seconds: 1));
      await tester.pump();
      expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
    });

    testWidgets('dismisses on dismiss button tap', (tester) async {
      final env = await pumpBlockedTerminalPage(tester);

      await setActiveTabState(tester, env.workspace, env.laptopAux);
      expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

      await tester.tap(find.byKey(terminalNextBlockedPillDismissKey));
      await tester.pump();

      expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
      expect(env.selected, isEmpty);
    });

    testWidgets('dismisses when compose bar typing starts', (tester) async {
      final env = await pumpBlockedTerminalPage(tester);

      await setActiveTabState(tester, env.workspace, env.laptopAux);
      expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

      await tester.enterText(find.byType(TextField), 'git status');
      await tester.pump();

      expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
    });

    testWidgets('dismisses when soft keyboard opens', (tester) async {
      useCompactPhoneViewport(tester);
      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();
      final laptopAux = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 't1',
              title: 'approve-pr',
              active: true,
              status: _blockedStatus,
            ),
          ],
        ),
      );
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(laptopAux),
      );
      addTearDown(workspace.dispose);
      workspace.open(_namedHost('laptop'));
      final blockedTargets = ValueNotifier<List<BlockedAgentTarget>>(const [
        BlockedAgentTarget(nodeName: 'server', tab: 's1', title: 'deploy'),
      ]);
      addTearDown(blockedTargets.dispose);
      final insets = ValueNotifier<double>(0);
      addTearDown(insets.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: ValueListenableBuilder<double>(
            valueListenable: insets,
            builder: (context, bottom, _) => MediaQuery(
              data: MediaQueryData(
                size: const Size(360, 800),
                viewInsets: EdgeInsets.only(bottom: bottom),
              ),
              child: TerminalPage(
                workspace: workspace,
                themeController: themeController,
                sftpRepository: NoNetworkSftpRepository(),
                blockedTargets: blockedTargets,
                onSelectBlockedTarget: (_) {},
              ),
            ),
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));

      await setActiveTabState(tester, workspace, laptopAux);
      expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

      insets.value = 300;
      await tester.pump();
      expect(find.byKey(terminalNextBlockedPillKey), findsNothing);

      // Closing keyboard does not resurrect the dismissed post-unblock pill.
      insets.value = 0;
      await tester.pump();
      expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
    });

    testWidgets(
      'dismisses when blocked queue empties and transitions cleanly back to '
      'while-blocked pill when tab re-blocks',
      (tester) async {
        final env = await pumpBlockedTerminalPage(
          tester,
          pillDuration: const Duration(seconds: 3),
        );

        await setActiveTabState(tester, env.workspace, env.laptopAux);
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

        // Emptying queue dismisses immediately.
        env.blockedTargets.value = const <BlockedAgentTarget>[];
        await tester.pump();
        expect(find.byKey(terminalNextBlockedPillKey), findsNothing);

        // Re-block with another target -> while-blocked pill appears with no
        // auto-dismiss timer.
        env.blockedTargets.value = const [
          BlockedAgentTarget(nodeName: 'server', tab: 's1', title: 'deploy'),
        ];
        await setActiveTabState(
          tester,
          env.workspace,
          env.laptopAux,
          nextState: AgentState.blocked,
        );
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

        await tester.pump(const Duration(seconds: 5));
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
      },
    );

    testWidgets(
      'does NOT appear when switching away from a blocked tab or session '
      'to a non-blocked tab without unblocking it',
      (tester) async {
        final env = await pumpBlockedTerminalPage(tester);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        // Switch to a non-blocked tab on the same node.
        env.laptopAux.state = const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 't1',
              title: 'approve-pr',
              status: _blockedStatus,
            ),
            TerminalTab(
              id: 't3',
              title: 'other-working-tab',
              active: true,
              status: _workingStatus,
            ),
          ],
        );
        env.workspace.activeSession!.refreshState();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        expect(find.byKey(terminalNextBlockedPillKey), findsNothing);

        // Switch back to blocked t1, then switch to another node's working tab.
        env.laptopAux.state = const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 't1',
              title: 'approve-pr',
              active: true,
              status: _blockedStatus,
            ),
          ],
        );
        env.workspace.activeSession!.refreshState();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        env.serverAux.state = const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 's-work',
              title: 'working-on-server',
              active: true,
              status: _workingStatus,
            ),
          ],
        );
        env.workspace.open(_namedHost('server'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
      },
    );

    testWidgets('renders cleanly in light theme without overflow', (
      tester,
    ) async {
      final env = await pumpBlockedTerminalPage(
        tester,
        brightness: Brightness.light,
      );
      await setActiveTabState(tester, env.workspace, env.laptopAux);

      expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
      expect(tester.takeException(), isNull);
    });

    testWidgets(
      'co-visible with TerminalScrollToBottomButton on 360px viewport '
      'without overflow or overlap',
      (tester) async {
        final env = await pumpBlockedTerminalPage(tester);

        // Populate scrollback so the terminal viewport is scrollable.
        final lines = StringBuffer();
        for (var i = 0; i < 120; i++) {
          lines.write('output line $i\r\n');
        }
        env.laptopAux.emitStdout(lines.toString());
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        // Scroll up past the scroll-to-bottom visibility threshold (80px).
        final scrollable = find.descendant(
          of: find.byType(VtTerminalView),
          matching: find.byType(Scrollable),
        );
        expect(scrollable, findsOneWidget);
        final position = tester.state<ScrollableState>(scrollable).position;
        expect(position.maxScrollExtent, greaterThan(120));
        position.jumpTo(position.maxScrollExtent - 200);
        await tester.pumpAndSettle();

        // Unblock the active tab with a long cross-node target label so both
        // the pill and the scroll-to-bottom button are visible simultaneously.
        env.blockedTargets.value = const [
          BlockedAgentTarget(
            nodeName: 'production-gpu-cluster-east-01',
            tab: 's1',
            title: 'refactor-authentication-middleware-and-migrations',
          ),
        ];
        await setActiveTabState(tester, env.workspace, env.laptopAux);
        await tester.pumpAndSettle();

        final pillFinder = find.byKey(terminalNextBlockedPillKey);
        final scrollButtonFinder = find.byKey(
          TerminalScrollToBottomButton.buttonKey,
        );
        expect(pillFinder, findsOneWidget);
        expect(scrollButtonFinder, findsOneWidget);

        final scrollButton = tester.widget<TerminalScrollToBottomButton>(
          find.byType(TerminalScrollToBottomButton),
        );
        expect(scrollButton.visible, isTrue);

        final pillRect = tester.getRect(pillFinder);
        final scrollRect = tester.getRect(scrollButtonFinder);
        expect(pillRect.overlaps(scrollRect), isFalse);
        expect(pillRect.right, lessThanOrEqualTo(scrollRect.left));
        expect(tester.takeException(), isNull);
      },
    );
  });
}
