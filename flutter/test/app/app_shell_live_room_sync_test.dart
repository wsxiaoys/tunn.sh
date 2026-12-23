import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/room_doubles.dart';
import '../support/terminal_doubles.dart';
import 'app_shell_test_support.dart';

void main() {
  Future<void> settle(WidgetTester tester) =>
      settleAppShell(tester, frames: 15);

  test(
    'buildLiveNodeAgentsMap maps connected muxer sessions, skips pending/plain tabs, and keeps empty list when last tab closed',
    () async {
      final muxedSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 'p-1',
              title: 'approve-pr',
              app: 'claude',
              workspace: 'w1',
              workspaceLabel: 'web',
              cwd: '~/Projects/tunn.sh',
              cwdLabel: 'tunn.sh',
              active: true,
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                since: '2026-12-11T10:00:00Z',
              ),
            ),
            TerminalTab(id: 'p-shell', title: 'zsh'),
          ],
        ),
      );
      final emptyMuxedSession = ControllableAuxSession(
        state: const TermState(muxer: 'zellij'),
      );
      final plainSession = ControllableAuxSession(state: const TermState());

      final s1 = TerminalSessionController(
        host: const RoomTarget(
          id: 'tunn.room.node.laptop',
          name: 'laptop',
          host: 'laptop.tunn',
          port: 22,
        ),
        repository: FakeTerminalRepository.immediate(muxedSession),
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(hours: 1),
          cpuWarmupDelay: Duration(hours: 1),
        ),
      );
      final s2 = TerminalSessionController(
        host: const RoomTarget(
          id: 'tunn.room.node.gpu',
          name: 'gpu',
          host: 'gpu.tunn',
          port: 22,
        ),
        repository: FakeTerminalRepository.immediate(emptyMuxedSession),
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(hours: 1),
          cpuWarmupDelay: Duration(hours: 1),
        ),
      );
      final s3 = TerminalSessionController(
        host: const RoomTarget(
          id: 'tunn.room.node.plain',
          name: 'plain',
          host: 'plain.tunn',
          port: 22,
        ),
        repository: FakeTerminalRepository.immediate(plainSession),
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(hours: 1),
          cpuWarmupDelay: Duration(hours: 1),
        ),
      );
      final disconnected = TerminalSessionController(
        host: const RoomTarget(
          id: 'tunn.room.node.offline',
          name: 'offline',
          host: 'offline.tunn',
          port: 22,
        ),
        repository: FakeTerminalRepository.noNetwork(),
      );
      addTearDown(() {
        s1.dispose();
        s2.dispose();
        s3.dispose();
        disconnected.dispose();
      });

      await Future.wait([s1.connect(), s2.connect(), s3.connect()]);
      await pumpEventQueue();

      final map = buildLiveNodeAgentsMap([s1, s2, s3, disconnected]);
      expect(map.keys, unorderedEquals(['laptop', 'gpu']));
      expect(map['gpu'], isEmpty);
      expect(map['laptop'], hasLength(1));
      final agent = map['laptop']!.single;
      expect(agent.tab, 'p-1');
      expect(agent.title, 'approve-pr');
      expect(agent.app, 'claude');
      expect(agent.workspace, 'w1');
      expect(agent.workspaceLabel, 'web');
      expect(agent.cwd, '~/Projects/tunn.sh');
      expect(agent.cwdLabel, 'tunn.sh');
      expect(agent.status.state, AgentState.blocked);
      expect(agent.status.kind, AgentBlockedKind.permission);
      expect(agent.effectiveSince, '2026-12-11T10:00:00Z');
    },
  );

  Future<
    ({
      ControllableAuxSession auxSession,
      TerminalWorkspaceController workspace,
      RoomController roomController,
      TerminalSessionController session,
    })
  >
  pumpSyncShell(
    WidgetTester tester, {
    required RoomInfo initialRoom,
    required List<TerminalTab> tabs,
    bool tallViewport = false,
    VoidCallback? beforeRoomTab,
    VoidCallback? beforeOpenAgent,
  }) async {
    if (tallViewport) {
      tester.view.physicalSize = const Size(800, 1400);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);
    }

    final auxSession = ControllableAuxSession(
      state: TermState(muxer: 'herdr', tabs: tabs),
    );
    final terminalRepo = FakeTerminalRepository.immediate(auxSession);
    final workspace = TerminalWorkspaceController(terminalRepo);
    addTearDown(workspace.dispose);

    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(info: initialRoom),
    );
    addTearDown(roomController.dispose);

    await mountAppShell(
      tester,
      roomController: roomController,
      terminalRepository: terminalRepo,
      workspaceController: workspace,
      deps: AppShellDeps(
        inboxRepository: KvInboxRepository(MemoryKvStore()),
        clock: () => DateTime.utc(2026, 12, 11, 12),
      ),
      frames: 15,
    );
    beforeRoomTab?.call();

    await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
    await settle(tester);
    await tester.tap(find.text('Agents'));
    await settle(tester);
    beforeOpenAgent?.call();

    await tester.tap(find.text('approve-pr'));
    await settle(tester);

    return (
      auxSession: auxSession,
      workspace: workspace,
      roomController: roomController,
      session: workspace.activeSession!,
    );
  }

  testWidgets(
    'closing a tab in Terminal immediately removes the agent from RoomPage and Inbox badge, resists stale room_watch, and rolls back on failure',
    (tester) async {
      const initialRoom = RoomInfo(
        room: 'ab12',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 'p-blk',
                title: 'approve-pr',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-11T11:50:00Z',
                ),
                since: '2026-12-11T11:50:00Z',
              ),
            ],
          ),
        ],
      );

      final shell = await pumpSyncShell(
        tester,
        initialRoom: initialRoom,
        tallViewport: true,
        tabs: const [
          TerminalTab(
            id: 'p-blk',
            title: 'approve-pr',
            app: 'claude',
            active: true,
            status: AgentStatus(
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
              since: '2026-12-11T11:50:00Z',
            ),
          ),
        ],
        beforeRoomTab: () {
          // Initially Inbox badge shows 1 unread blocked agent.
          expect(find.byKey(const ValueKey('nav-inbox-badge')), findsOneWidget);
          expect(
            find.descendant(
              of: find.byKey(const ValueKey('nav-inbox-badge')),
              matching: find.text('1'),
            ),
            findsOneWidget,
          );
        },
        beforeOpenAgent: () {
          expect(find.text('approve-pr'), findsOneWidget);
        },
      );
      expect(find.byType(TerminalPage), findsOneWidget);
      final session = shell.session;
      expect(session.isConnected, isTrue);
      expect(session.tabs.map((t) => t.id), ['p-blk']);

      // Hold the closeTab RPC in flight and close the tab optimistically.
      shell.auxSession.holdTabActions = true;
      final closeFuture = session.closeTab('p-blk');
      await settle(tester);

      // Immediately: RoomController has no agents on laptop.
      expect(shell.roomController.room!.nodes.single.agents, isEmpty);

      // The optimistic last-tab close already returned to RoomPage while the
      // closeTab RPC is still in flight.
      await tester.pumpAndSettle();
      expect(find.byType(TerminalPage), findsNothing);
      expect(session.lastTabClosed, isTrue);
      expect(session.isConnected, isTrue);

      // approve-pr is already gone from RoomPage and Inbox badge is hidden (0).
      expect(find.text('approve-pr'), findsNothing);
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isFalse,
      );

      // A stale room_watch snapshot still listing p-blk must NOT flicker it back.
      shell.roomController.applyWatchedRoom(initialRoom);
      await settle(tester);
      expect(find.text('approve-pr'), findsNothing);
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isFalse,
      );

      // Now refuse the closeTab RPC so it rolls back. The user lands back in
      // the terminal with the restored tab and the failure toast.
      shell.auxSession.releaseNextTabAction(refuse: true);
      expect(await closeFuture, isFalse);
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(session.lastTabClosed, isFalse);
      expect(session.isConnected, isTrue);
      expect(session.isReconnecting, isFalse);
      expect(find.text('approve-pr'), findsOneWidget);

      // Returning to RoomPage again shows the restored agent and Inbox badge.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pumpAndSettle();
      expect(find.byType(TerminalPage), findsNothing);
      expect(find.text('approve-pr'), findsOneWidget);
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isTrue,
      );
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('nav-inbox-badge')),
          matching: find.text('1'),
        ),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'AppShell keeps closed tab suppressed via tombstone even if terminal session closes immediately',
    (tester) async {
      const initialRoom = RoomInfo(
        room: 'room-1',
        self: 'user',
        nodes: [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            hostKey: 'ssh-ed25519 AAAA',
            agents: [
              RoomAgent(
                tab: 'p-blk',
                title: 'approve-pr',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  msg: 'Approve?',
                  since: '2026-12-11T10:00:00Z',
                ),
                since: '2026-12-11T10:00:00Z',
              ),
            ],
            hasVerifiedAgentsSnapshot: true,
          ),
        ],
      );

      final shell = await pumpSyncShell(
        tester,
        initialRoom: initialRoom,
        tabs: const [
          TerminalTab(
            id: 'p-blk',
            title: 'approve-pr',
            app: 'claude',
            active: true,
            status: AgentStatus(
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
              msg: 'Approve?',
              since: '2026-12-11T10:00:00Z',
            ),
          ),
        ],
      );

      final closeFuture = shell.session.closeTab('p-blk');
      await settle(tester);
      expect(await closeFuture, isTrue);

      // Immediately close the terminal session and pop back to RoomPage.
      unawaited(shell.workspace.close(shell.session));
      await settle(tester);
      expect(shell.workspace.sessions, isEmpty);
      if (find.byType(TerminalPage).evaluate().isNotEmpty) {
        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      }
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));

      // Even with no live session open, tombstone suppresses approve-pr and
      // stale room_watch snapshots do not flicker it back.
      expect(find.text('approve-pr'), findsNothing);
      shell.roomController.applyWatchedRoom(initialRoom);
      await settle(tester);
      expect(find.text('approve-pr'), findsNothing);
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isFalse,
      );
    },
  );

  testWidgets(
    'swiping left on RoomPage Agents wires through AppShell -> closeAgentTab -> RoomController tombstone, rolls back on failure, and reuses the warm session when tapping another tab on the same node',
    (tester) async {
      tester.view.physicalSize = const Size(800, 1400);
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
                tab: 'p-blk',
                title: 'approve-pr',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-11T11:50:00Z',
                ),
                since: '2026-12-11T11:50:00Z',
              ),
              RoomAgent(
                tab: 'p-work',
                title: 'build-api',
                app: 'codex',
                status: AgentStatus(
                  state: AgentState.working,
                  since: '2026-12-11T11:55:00Z',
                ),
                since: '2026-12-11T11:55:00Z',
              ),
            ],
          ),
        ],
      );

      final auxSessions = <ControllableAuxSession>[];
      final terminalRepo = FakeTerminalRepository.callback((_, _, _) {
        final session = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'p-blk',
                title: 'approve-pr',
                app: 'claude',
                active: true,
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-11T11:50:00Z',
                ),
              ),
              TerminalTab(
                id: 'p-work',
                title: 'build-api',
                app: 'codex',
                status: AgentStatus(
                  state: AgentState.working,
                  since: '2026-12-11T11:55:00Z',
                ),
              ),
            ],
          ),
          holdTabActions: true,
          applyTabActionOnRelease: true,
        );
        auxSessions.add(session);
        return session;
      });
      final workspace = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspace.dispose);

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: initialRoom),
      );
      addTearDown(roomController.dispose);

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: terminalRepo,
        workspaceController: workspace,
        deps: AppShellDeps(
          inboxRepository: KvInboxRepository(MemoryKvStore()),
          clock: () => DateTime.utc(2026, 12, 11, 12),
        ),
        frames: 15,
      );

      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.text('Agents'));
      await settle(tester);

      final rowFinder = find.byKey(
        const ValueKey('room-agent-row:laptop:p-blk'),
      );
      final workRowFinder = find.byKey(
        const ValueKey('room-agent-row:laptop:p-work'),
      );
      expect(rowFinder, findsOneWidget);
      expect(workRowFinder, findsOneWidget);
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isTrue,
      );

      // Swipe left to close p-blk (cold start).
      await tester.drag(rowFinder, const Offset(-500, 0));
      await tester.pumpAndSettle();
      await settle(tester);

      // Optimistically hidden from RoomPage and Inbox badge while RPC is in
      // flight; stale room_watch does not bring it back.
      expect(rowFinder, findsNothing);
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isFalse,
      );
      roomController.applyWatchedRoom(initialRoom);
      await settle(tester);
      expect(rowFinder, findsNothing);

      // Refuse the close RPC: tombstone rolls back, agent & badge return,
      // error SnackBar appears, and TerminalPage is NOT pushed.
      expect(auxSessions, hasLength(1));
      auxSessions.single.releaseNextTabAction(refuse: true);
      await settle(tester);

      expect(find.byType(TerminalPage), findsNothing);
      expect(rowFinder, findsOneWidget);
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isTrue,
      );
      expect(find.text('Could not close tab on laptop.'), findsOneWidget);

      // Swipe left again and succeed: reuses the same warm session (still only
      // 1 SSH connect!), keeps p-blk hidden, and leaves p-work visible.
      await tester.drag(rowFinder, const Offset(-500, 0));
      await tester.pumpAndSettle();
      await settle(tester);

      expect(terminalRepo.connects, hasLength(1));
      expect(auxSessions, hasLength(1));
      auxSessions.single.releaseNextTabAction();
      await settle(tester);

      expect(workspace.sessions, hasLength(1));
      expect(workspace.sessions.single.isConnected, isTrue);
      expect(rowFinder, findsNothing);
      expect(workRowFinder, findsOneWidget);
      roomController.applyWatchedRoom(initialRoom);
      await settle(tester);
      expect(rowFinder, findsNothing);

      // Tapping into tab B (p-work) on the same node reuses the warm SSH
      // connection without a second cold handshake.
      auxSessions.single.holdTabActions = false;
      await tester.tap(workRowFinder);
      await settle(tester);

      expect(find.byType(TerminalPage), findsOneWidget);
      expect(terminalRepo.connects, hasLength(1));
      expect(auxSessions, hasLength(1));
      expect(workspace.activeSession!.isConnected, isTrue);
    },
  );
}
