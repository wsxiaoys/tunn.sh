import 'dart:async';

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
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/test_doubles.dart';

void main() {
  Future<void> settle(WidgetTester tester) async {
    for (var i = 0; i < 15; i++) {
      await tester.pump(const Duration(milliseconds: 20));
    }
  }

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
      final plainSession = ControllableAuxSession(
        state: const TermState(),
      );

      final s1 = TerminalSessionController(
        host: const RoomTarget(
          id: 'tunn.room.node.laptop',
          name: 'laptop',
          host: 'laptop.tunn',
          port: 22,
        ),
        repository: ImmediateTerminalRepository(muxedSession),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
      );
      final s2 = TerminalSessionController(
        host: const RoomTarget(
          id: 'tunn.room.node.gpu',
          name: 'gpu',
          host: 'gpu.tunn',
          port: 22,
        ),
        repository: ImmediateTerminalRepository(emptyMuxedSession),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
      );
      final s3 = TerminalSessionController(
        host: const RoomTarget(
          id: 'tunn.room.node.plain',
          name: 'plain',
          host: 'plain.tunn',
          port: 22,
        ),
        repository: ImmediateTerminalRepository(plainSession),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
      );
      final disconnected = TerminalSessionController(
        host: const RoomTarget(
          id: 'tunn.room.node.offline',
          name: 'offline',
          host: 'offline.tunn',
          port: 22,
        ),
        repository: NoNetworkTerminalRepository(),
      );
      addTearDown(() {
        s1.dispose();
        s2.dispose();
        s3.dispose();
        disconnected.dispose();
      });

      await Future.wait([s1.connect(), s2.connect(), s3.connect()]);
      await Future<void>.delayed(const Duration(milliseconds: 20));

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
    final terminalRepo = ImmediateTerminalRepository(auxSession);
    final workspace = TerminalWorkspaceController(terminalRepo);
    addTearDown(workspace.dispose);

    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(info: initialRoom),
    );
    addTearDown(roomController.dispose);

    final lockController = AppLockController(AlwaysAuthenticates());
    addTearDown(lockController.dispose);
    await lockController.unlock();

    await tester.pumpWidget(
      MaterialApp(
        home: AppShell(
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspace,
          themeController: ThemeController(InMemoryThemePreferences()),
          lockController: lockController,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          inboxRepository: KvInboxRepository(MemoryKvStore()),
          clock: () => DateTime.utc(2026, 12, 11, 12),
        ),
      ),
    );
    await settle(tester);
    beforeRoomTab?.call();

    await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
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
            online: true,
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

      // Navigate back to RoomPage while closeTab is still in flight.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(find.byType(TerminalPage), findsNothing);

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

      // Now refuse the closeTab RPC so it rolls back.
      shell.auxSession.releaseNextTabAction(refuse: true);
      expect(await closeFuture, isFalse);
      await settle(tester);

      // Agent is restored on RoomPage and Inbox badge returns to 1.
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
            online: true,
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
}
