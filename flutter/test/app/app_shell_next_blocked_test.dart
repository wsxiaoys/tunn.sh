import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_next_blocked_pill.dart';

import '../support/test_doubles.dart';

class _NamedHostTerminalRepository implements SshTerminalRepository {
  _NamedHostTerminalRepository(this.sessionsByNode);

  final Map<String, ControllableAuxSession> sessionsByNode;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  }) async {
    return sessionsByNode[host.name] ?? FakeTerminalSession();
  }
}

void main() {
  Future<void> settle(WidgetTester tester) async {
    for (var i = 0; i < 15; i++) {
      await tester.pump(const Duration(milliseconds: 25));
    }
  }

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
            online: true,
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
            online: true,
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

      final terminalRepo = _NamedHostTerminalRepository({
        'laptop': laptopAux,
        'server': serverAux,
      });
      final workspace = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspace.dispose);

      final lockController = AppLockController(AlwaysAuthenticates());
      addTearDown(lockController.dispose);
      await lockController.unlock();

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();
      addTearDown(themeController.dispose);

      final inboxRepo = KvInboxRepository(MemoryKvStore());

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: roomController,
            terminalRepository: terminalRepo,
            workspaceController: workspace,
            themeController: themeController,
            lockController: lockController,
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
            inboxRepository: inboxRepo,
            clock: () => DateTime.utc(2026, 12, 10, 10, 5),
          ),
        ),
      );
      await settle(tester);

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
}
