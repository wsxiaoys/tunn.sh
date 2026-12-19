import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_next_blocked_pill.dart';

import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/terminal_doubles.dart';
import 'app_shell_test_support.dart';

void main() {
  Future<void> settle(WidgetTester tester) =>
      settleAppShell(tester, frames: 15, step: const Duration(milliseconds: 25));

  testWidgets(
    'AppShell wires RoomController + InboxCoordinator into TerminalPage '
    'across tabs and across nodes while keeping Inbox 1-tap unchanged',
    (tester) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      const initialRoom = RoomInfo(
        room: 'ab12',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't1',
                title: 'approve-pr',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-10T10:00:00Z',
                ),
              ),
              RoomAgent(
                tab: 't2',
                title: 'fix-build',
                app: 'codex',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.question,
                  since: '2026-12-10T10:01:00Z',
                ),
              ),
            ],
          ),
          RoomNode(
            name: 'server',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 's1',
                title: 'deploy-prod',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.auth,
                  since: '2026-12-10T10:02:00Z',
                ),
              ),
            ],
          ),
        ],
      );

      final laptopAux = ControllableAuxSession(
        initialTabAccepted: true,
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 't1',
              title: 'approve-pr',
              app: 'claude',
              active: true,
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                since: '2026-12-10T10:00:00Z',
              ),
            ),
            TerminalTab(
              id: 't2',
              title: 'fix-build',
              app: 'codex',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.question,
                since: '2026-12-10T10:01:00Z',
              ),
            ),
          ],
        ),
      );

      final serverAux = ControllableAuxSession(
        initialTabAccepted: true,
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 's1',
              title: 'deploy-prod',
              app: 'claude',
              active: true,
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.auth,
                since: '2026-12-10T10:02:00Z',
              ),
            ),
          ],
        ),
      );

      final roomClient = FakeRoomClient(info: initialRoom);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );
      addTearDown(roomController.dispose);

      final terminalRepo = FakeTerminalRepository.mapped(
        {'laptop': laptopAux, 'server': serverAux},
        byName: true,
      );
      final workspace = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspace.dispose);

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();
      addTearDown(themeController.dispose);

      final inboxRepo = KvInboxRepository(MemoryKvStore());

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: terminalRepo,
        workspaceController: workspace,
        themeController: themeController,
        deps: AppShellDeps(
          inboxRepository: inboxRepo,
          clock: () => DateTime.utc(2026, 12, 10, 10, 5),
        ),
        frames: 15,
        step: const Duration(milliseconds: 25),
      );

      // Inbox shows all 3 blocked agents and 1-tap opens the first one directly.
      expect(find.text('approve-pr'), findsOneWidget);
      expect(find.text('fix-build'), findsOneWidget);
      expect(find.text('deploy-prod'), findsOneWidget);

      await tester.tap(find.text('approve-pr'));
      await settle(tester);
      laptopAux.emitStdout('approve-pr prompt> ');
      await settle(tester);

      expect(find.byType(TerminalPage), findsOneWidget);
      expect(workspace.activeSession?.host.name, 'laptop');
      expect(workspace.activeSession?.activeTab?.id, 't1');
      expect(workspace.activeSession?.isSwitchingTab, isFalse);

      // While blocked, the unified floating pill floats above the fixed-height
      // blocked keypad pointing to the next oldest blocked tab (`fix-build` on
      // the same node, with 1 additional blocked agent remaining).
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
      expect(find.text('fix-build'), findsOneWidget);
      expect(
        find.descendant(
          of: find.byKey(terminalNextBlockedPillKey),
          matching: find.text('2'),
        ),
        findsOneWidget,
      );

      // Tapping the floating pill jumps to `fix-build` (same node) in 1 tap.
      await tester.tap(find.byKey(terminalNextBlockedPillTapKey));
      await settle(tester);
      laptopAux.emitStdout('fix-build prompt> ');
      await settle(tester);

      expect(workspace.activeSession?.host.name, 'laptop');
      expect(workspace.activeSession?.activeTab?.id, 't2');
      expect(workspace.activeSession?.isSwitchingTab, isFalse);

      // Now `approve-pr` (older, still blocked) and `deploy-prod` remain.
      // Mark both `t1` and `t2` as working via live TermState to simulate
      // unblocking `t2` while `t1` is already unblocked -> post-unblock pill
      // surfaces for the cross-node `deploy-prod · server` target!
      laptopAux.state = const TermState(
        muxer: 'herdr',
        tabs: [
          TerminalTab(
            id: 't1',
            title: 'approve-pr',
            app: 'claude',
            status: AgentStatus(state: AgentState.working),
          ),
          TerminalTab(
            id: 't2',
            title: 'fix-build',
            app: 'codex',
            active: true,
            status: AgentStatus(state: AgentState.working),
          ),
        ],
      );
      workspace.activeSession!.refreshState();
      await settle(tester);

      expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
      expect(find.text('server'), findsOneWidget);

      // Tapping the post-unblock pill jumps across nodes to `server:s1`.
      await tester.tap(find.byKey(terminalNextBlockedPillTapKey));
      await settle(tester);

      expect(workspace.activeSession?.host.name, 'server');
      expect(workspace.activeSession?.activeTab?.id, 's1');
      // No other blocked agents remain: floating pill is hidden while the
      // blocked keypad remains visible for `server:s1`.
      expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
    },
  );

  testWidgets(
    'Inbox item tap propagates expectBlocked from item.isLiveBlocked before TermState arrives',
    (tester) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      const initialRoom = RoomInfo(
        room: 'ab12',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't1',
                title: 'need-approval',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-10T10:00:00Z',
                ),
              ),
              RoomAgent(
                tab: 't2',
                title: 'build-finished',
                app: 'codex',
                status: AgentStatus(
                  state: AgentState.done,
                  since: '2026-12-10T10:01:00Z',
                ),
              ),
            ],
          ),
        ],
      );

      final roomClient = FakeRoomClient(info: initialRoom);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );
      addTearDown(roomController.dispose);

      // Keep SSH connect pending (no TermState delivered yet) so the end-to-end
      // assertion observes frame-1 blocked keypad readiness. That assertion
      // alone does not pin the explicit expectBlocked argument (the coordinator
      // also derives it from node.agents), so record the argument reaching
      // _openTerminal directly via onTerminalOpenObserved.
      final terminalRepo = FakeTerminalRepository.pending();
      final workspace = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspace.dispose);

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();
      addTearDown(themeController.dispose);

      final inboxRepo = KvInboxRepository(MemoryKvStore());
      final openCalls = <TerminalOpenCall>[];

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: terminalRepo,
        workspaceController: workspace,
        themeController: themeController,
        deps: AppShellDeps(
          inboxRepository: inboxRepo,
          clock: () => DateTime.utc(2026, 12, 10, 10, 5),
          onTerminalOpenObserved: openCalls.add,
        ),
        frames: 15,
        step: const Duration(milliseconds: 25),
      );

      // 1. Tapping a live-blocked Inbox item passes expectBlocked: true
      // (item.isLiveBlocked) into _openTerminal and sets expectBlockedTab('t1').
      expect(find.text('need-approval'), findsOneWidget);
      await tester.tap(find.text('need-approval'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));

      expect(openCalls, hasLength(1));
      expect(openCalls.single.initialTabId, 't1');
      expect(openCalls.single.expectBlocked, isTrue);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(workspace.activeSession?.effectiveActiveTabId, 't1');
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

      // Return to Inbox.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await settle(tester);

      // 2. Tapping a non-blocked (`done`) Inbox item passes expectBlocked: false
      // and clears expectBlockedTab.
      expect(find.text('build-finished'), findsOneWidget);
      await tester.tap(find.text('build-finished'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));

      expect(openCalls, hasLength(2));
      expect(openCalls.last.initialTabId, 't2');
      expect(openCalls.last.expectBlocked, isFalse);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(workspace.activeSession?.effectiveActiveTabId, isNull);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
    },
  );
}
