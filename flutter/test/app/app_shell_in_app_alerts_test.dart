import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/test_doubles.dart';

class _HangingTerminalRepo implements SshTerminalRepository {
  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) => Completer<SshTerminalSession>().future;
}

class _MutableRoomClient implements RoomClient {
  _MutableRoomClient(this.nextRoom);

  RoomInfo nextRoom;
  Object? nextError;
  int fetchCount = 0;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {
    fetchCount += 1;
    final err = nextError;
    if (err != null) {
      throw err;
    }
    return nextRoom;
  }
}

class _FakeWatchHandle implements RoomWatchHandle {
  final StreamController<String> controller = StreamController<String>();
  int stopCount = 0;

  @override
  Stream<String> get lines => controller.stream;

  @override
  void stop() {
    stopCount += 1;
    if (!controller.isClosed) {
      unawaited(controller.close());
    }
  }
}

class _FakeRoomWatchSource implements RoomWatchSource {
  final List<_FakeWatchHandle> handles = [];

  @override
  RoomWatchHandle start({
    required RelayConfig relay,
    required RoomIdentity identity,
    String relayHostKey = '',
  }) {
    final handle = _FakeWatchHandle();
    handles.add(handle);
    return handle;
  }
}

class _AuxTerminalSession extends FakeTerminalSession implements SshSessionAux {
  _AuxTerminalSession(this.state, {this.selectGate});

  TermState state;
  final Completer<void>? selectGate;
  final List<String> selectedTabs = [];

  @override
  Future<TermState?> fetchState() async => state;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async {
    if (action == TerminalTabAction.select && id != null) {
      selectedTabs.add(id);
      final gate = selectGate;
      if (gate != null && !gate.isCompleted) {
        await gate.future;
      }
      state = TermState(
        muxer: state.muxer,
        tabs: [
          for (final tab in state.tabs) tab.copyWith(active: tab.id == id),
        ],
      );
      return state;
    }
    return state;
  }

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(exitCode: 0, stdout: '', stderr: '');

  @override
  Future<SftpSession> openSftp() async => throw UnimplementedError();

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  void resetCtrlBackoff() {}
}

class _PerNodeTerminalRepo implements SshTerminalRepository {
  _PerNodeTerminalRepo(this.sessionsByNode);

  final Map<String, _AuxTerminalSession> sessionsByNode;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) async {
    return sessionsByNode[host.name] ??
        _AuxTerminalSession(const TermState(muxer: 'herdr'));
  }
}

RoomInfo _buildRoom({
  List<RoomAgent> workstationAgents = const [],
  List<RoomAgent> buildBoxAgents = const [],
  bool workstationOnline = true,
  bool buildBoxOnline = true,
}) => RoomInfo(
  room: 'room-a',
  self: 'dev-user',
  nodes: [
    RoomNode(
      name: 'workstation-a',
      online: workstationOnline,
      agents: workstationAgents,
    ),
    RoomNode(
      name: 'build-box',
      online: buildBoxOnline,
      agents: buildBoxAgents,
    ),
  ],
);

void main() {
  Future<void> settle(WidgetTester tester) async {
    for (var i = 0; i < 12; i++) {
      await tester.pump(const Duration(milliseconds: 25));
    }
  }

  Future<AppLockController> unlockedLock() async {
    final lock = AppLockController(AlwaysAuthenticates());
    await lock.unlock();
    return lock;
  }

  Future<void> mountShell(
    WidgetTester tester, {
    required RoomController roomController,
    required TerminalWorkspaceController workspaceController,
    required SshTerminalRepository terminalRepository,
    required AppLockController lockController,
    InboxRepository? inboxRepository,
    RoomWatchSource? roomWatch,
    Duration autoDismissAfter = const Duration(seconds: 5),
  }) async {
    await tester.pumpWidget(
      MaterialApp(
        home: AppShell(
          roomController: roomController,
          terminalRepository: terminalRepository,
          workspaceController: workspaceController,
          themeController: ThemeController(InMemoryThemePreferences()),
          lockController: lockController,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          inboxRepository: inboxRepository,
          roomWatch: roomWatch,
          alertAutoDismissAfter: autoDismissAfter,
          clock: () => DateTime.utc(2026, 12, 6, 9, 10),
        ),
      ),
    );
    await settle(tester);
  }

  testWidgets(
    'shows floating banner over RoomPage and BrowserHubPage, suppresses on InboxPage without retroactive firing',
    (tester) async {
      final client = _MutableRoomClient(_buildRoom());
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: NoNetworkTerminalRepository(),
        lockController: lock,
      );

      // Starts on Inbox tab -> alert is suppressed (but recorded as seen).
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'p-inbox',
              title: 'inbox-blocked',
              app: 'claude',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Allow command?',
              ),
              since: '2026-12-06T09:01:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);

      // Switch to Room tab -> previously seen p-inbox does NOT retroactively alert.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);

      // New blocked alert arrives on Room tab -> banner appears!
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'p-inbox',
              title: 'inbox-blocked',
              app: 'claude',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
              ),
              since: '2026-12-06T09:01:00Z',
            ),
            RoomAgent(
              tab: 'p-room',
              title: 'fix-api',
              app: 'claude',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.question,
                msg: 'Pick migration strategy',
              ),
              since: '2026-12-06T09:02:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('in-app-alert-card')),
          matching: find.text('Pick migration strategy'),
        ),
        findsOneWidget,
      );

      // Switch to Browser tab -> banner stays/shows on BrowserHubPage too.
      await tester.tap(find.byKey(const ValueKey('nav-tab-browser')));
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);

      // Another alert arrives on BrowserHubPage -> coalesces with +1 pill.
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'p-room',
              title: 'fix-api',
              app: 'claude',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.question,
                msg: 'Pick migration strategy',
              ),
              since: '2026-12-06T09:02:00Z',
            ),
          ],
          buildBoxAgents: const [
            RoomAgent(
              tab: 'p-err',
              title: 'ci-runner',
              app: 'codex',
              status: AgentStatus(
                state: AgentState.error,
                msg: 'Unit test failure',
              ),
              since: '2026-12-06T09:03:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.text('Unit test failure'), findsOneWidget);
      expect(find.byKey(const ValueKey('in-app-alert-overflow')), findsOneWidget);
      expect(find.text('+1'), findsOneWidget);

      // Tapping +1 navigates to Inbox tab and clears the banner.
      await tester.tap(find.byKey(const ValueKey('in-app-alert-overflow')));
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);
      expect(
        find.byKey(const ValueKey('inbox-item:build-box:p-err')),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'suppresses watched (node, tab) in TerminalPage, shows banners for other tab/node, and switches in place on tap',
    (tester) async {
      final client = _MutableRoomClient(_buildRoom());
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      final wsSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-1', title: 'main', active: true),
            TerminalTab(id: 'pane-2', title: 'refactor'),
          ],
        ),
      );
      final bbSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'bb-1', title: 'shell', active: true),
            TerminalTab(id: 'bb-2', title: 'build-job'),
          ],
        ),
      );
      final repo = _PerNodeTerminalRepo({
        'workstation-a': wsSession,
        'build-box': bbSession,
      });
      final workspace = TerminalWorkspaceController(repo);
      addTearDown(workspace.dispose);
      final lock = await unlockedLock();
      final watchSource = _FakeRoomWatchSource();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: repo,
        lockController: lock,
        roomWatch: watchSource,
      );

      // Open workstation-a from Room tab -> TerminalPage opens on pane-1.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.text('workstation-a'));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(workspace.activeSession?.host.name, 'workstation-a');
      expect(workspace.activeSession?.activeTab?.id, 'pane-1');
      // Room watch stays alive while TerminalPage is open.
      expect(watchSource.handles.single.stopCount, 0);

      // Alert on currently viewed (workstation-a, pane-1) is suppressed.
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'pane-1',
              title: 'main',
              app: 'claude',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Watched pane blocked',
              ),
              since: '2026-12-06T09:01:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);

      // Alert on ANOTHER tab (pane-2) of the same node shows over TerminalPage.
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'pane-2',
              title: 'refactor',
              app: 'claude',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Approve edit on pane-2',
              ),
              since: '2026-12-06T09:02:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);
      expect(find.text('Approve edit on pane-2'), findsOneWidget);

      // Tapping banner switches to pane-2 in place (still single TerminalPage).
      await tester.tap(find.byKey(const ValueKey('in-app-alert-card')));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(wsSession.selectedTabs, contains('pane-2'));
      expect(workspace.activeSession?.activeTab?.id, 'pane-2');
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);

      // Alert on a DIFFERENT node (build-box, bb-2) shows over TerminalPage.
      controller.applyWatchedRoom(
        _buildRoom(
          buildBoxAgents: const [
            RoomAgent(
              tab: 'bb-2',
              title: 'build-job',
              app: 'codex',
              status: AgentStatus(
                state: AgentState.error,
                msg: 'Linker error',
              ),
              since: '2026-12-06T09:03:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);
      expect(find.text('Linker error'), findsOneWidget);

      // Tapping banner switches active node to build-box and selects bb-2 in place!
      await tester.tap(find.byKey(const ValueKey('in-app-alert-card')));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(workspace.activeSession?.host.name, 'build-box');
      expect(bbSession.selectedTabs, contains('bb-2'));
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);
    },
  );

  testWidgets(
    'swipe-up and auto-dismiss hide banner without marking Inbox items read',
    (tester) async {
      final inboxRepo = KvInboxRepository(MemoryKvStore());
      final client = _MutableRoomClient(_buildRoom());
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: NoNetworkTerminalRepository(),
        lockController: lock,
        inboxRepository: inboxRepo,
      );

      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);

      // First error alert -> swipe up to dismiss.
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'p-err-1',
              title: 'lint-check',
              status: AgentStatus(
                state: AgentState.error,
                msg: 'Lint failed',
              ),
              since: '2026-12-06T09:01:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);

      await tester.fling(
        find.byKey(const ValueKey('in-app-alert-card')),
        const Offset(0, -300),
        1000,
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);

      // Second error alert -> let 5s auto-dismiss fire.
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'p-err-1',
              title: 'lint-check',
              status: AgentStatus(
                state: AgentState.error,
                msg: 'Lint failed',
              ),
              since: '2026-12-06T09:01:00Z',
            ),
            RoomAgent(
              tab: 'p-err-2',
              title: 'type-check',
              status: AgentStatus(
                state: AgentState.error,
                msg: 'Type error',
              ),
              since: '2026-12-06T09:02:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);

      await tester.pump(const Duration(seconds: 5));
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);

      // Neither swipe-up nor auto-dismiss marked the Inbox items read!
      final persisted = await inboxRepo.load('room-a');
      expect(persisted, hasLength(2));
      expect(
        persisted.every((entry) => entry.status == InboxItemStatus.unread),
        isTrue,
      );
      await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
      await settle(tester);
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-err-1')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-err-2')),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'background to resume suppresses banner for events that occurred while backgrounded while Inbox shows them',
    (tester) async {
      final client = _MutableRoomClient(_buildRoom());
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: NoNetworkTerminalRepository(),
        lockController: lock,
      );

      // Navigate to Room tab (banners enabled).
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);

      // Background the app.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();

      // While backgrounded, a new blocked agent appears on the server.
      client.nextRoom = _buildRoom(
        workstationAgents: const [
          RoomAgent(
            tab: 'p-bg',
            title: 'bg-blocked',
            app: 'claude',
            status: AgentStatus(
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
              msg: 'Blocked while away',
            ),
            since: '2026-12-06T09:05:00Z',
          ),
        ],
      );

      // Resume the app -> silent refresh delivers p-bg without showing a banner.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);

      // Inbox badge reflects the background event!
      final badgeFinder = find.byKey(const ValueKey('nav-inbox-badge'));
      expect(
        find.descendant(of: badgeFinder, matching: find.text('1')),
        findsOneWidget,
      );

      // Subsequent live event after resume DOES show a banner.
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'p-bg',
              title: 'bg-blocked',
              app: 'claude',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
              ),
              since: '2026-12-06T09:05:00Z',
            ),
            RoomAgent(
              tab: 'p-live',
              title: 'live-blocked',
              app: 'claude',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.question,
                msg: 'Live question after resume',
              ),
              since: '2026-12-06T09:06:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('in-app-alert-card')),
          matching: find.text('Live question after resume'),
        ),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'viewing a tab in TerminalPage auto-marks matching unread Inbox entries read',
    (tester) async {
      final inboxRepo = KvInboxRepository(MemoryKvStore());
      final client = _MutableRoomClient(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'pane-done',
              title: 'build-green',
              app: 'claude',
              status: AgentStatus(state: AgentState.done),
              since: '2026-12-06T09:01:00Z',
            ),
            RoomAgent(
              tab: 'pane-err',
              title: 'broken-step',
              app: 'codex',
              status: AgentStatus(
                state: AgentState.error,
                msg: 'Failed',
              ),
              since: '2026-12-06T09:02:00Z',
            ),
          ],
        ),
      );
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      final wsSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-done', title: 'build-green', active: true),
            TerminalTab(id: 'pane-err', title: 'broken-step'),
          ],
        ),
      );
      final repo = _PerNodeTerminalRepo({'workstation-a': wsSession});
      final workspace = TerminalWorkspaceController(repo);
      addTearDown(workspace.dispose);
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: repo,
        lockController: lock,
        inboxRepository: inboxRepo,
      );

      // Initially Inbox has both done and error (badge = 2).
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:pane-done')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:pane-err')),
        findsOneWidget,
      );

      // Open workstation-a from Room tab -> TerminalPage lands on `pane-done`
      // and auto-marks `pane-done` as read while `pane-err` stays unread.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('node-status-dot')).first);
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(workspace.activeSession?.activeTab?.id, 'pane-done');

      final afterFirst = await inboxRepo.load('room-a');
      expect(
        afterFirst.firstWhere((e) => e.tab == 'pane-done').status,
        InboxItemStatus.read,
      );
      expect(
        afterFirst.firstWhere((e) => e.tab == 'pane-err').status,
        InboxItemStatus.unread,
      );

      // Switching to `pane-err` marks `pane-err` read once the tab switch finishes.
      await workspace.activeSession!.selectTab('pane-err');
      await tester.pump(const Duration(milliseconds: 600));
      await settle(tester);
      expect(workspace.activeSession?.activeTab?.id, 'pane-err');
      final afterSecond = await inboxRepo.load('room-a');
      expect(
        afterSecond.firstWhere((e) => e.tab == 'pane-err').status,
        InboxItemStatus.read,
      );

      // Pop back to Inbox -> Unread filter is empty while All filter shows both
      // read reminders.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
      await settle(tester);
      expect(find.text('All caught up'), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
      await settle(tester);
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:pane-done')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:pane-err')),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'locking immediately hides active banner and suppresses new alerts while locked',
    (tester) async {
      final client = _MutableRoomClient(_buildRoom());
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: NoNetworkTerminalRepository(),
        lockController: lock,
      );

      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);

      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'p-lock-1',
              title: 'task-1',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Allow step?',
              ),
              since: '2026-12-06T09:01:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);

      // Lock immediately clears and hides the floating banner.
      lock.lock();
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);

      // New alert while locked does not show banner.
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'p-lock-2',
              title: 'task-2',
              status: AgentStatus(
                state: AgentState.error,
                msg: 'Crashed while locked',
              ),
              since: '2026-12-06T09:02:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);

      // Unlocking then receiving a fresh snapshot with alerts that occurred
      // while locked does NOT replay banners (re-baselines for Inbox).
      await lock.unlock();
      await settle(tester);
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'p-lock-2',
              title: 'task-2',
              status: AgentStatus(
                state: AgentState.error,
                msg: 'Crashed while locked',
              ),
              since: '2026-12-06T09:02:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);

      // Subsequent live transition after unlock DOES fire.
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'p-lock-3',
              title: 'task-3',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Approve post-unlock',
              ),
              since: '2026-12-06T09:03:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);
    },
  );

  testWidgets(
    'swapping roomController, lockController, and themeController in didUpdateWidget does not throw during build',
    (tester) async {
      final clientA = _MutableRoomClient(_buildRoom());
      final controllerA = RoomController(
        InMemoryRoomRepository(paired: true),
        clientA,
      );
      final clientB = _MutableRoomClient(
        const RoomInfo(
          room: 'room-b',
          self: 'dev-user',
          nodes: [RoomNode(name: 'workstation-a', online: true)],
        ),
      );
      final controllerB = RoomController(
        InMemoryRoomRepository(paired: true),
        clientB,
      );
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);
      final lockA = await unlockedLock();
      final lockB = await unlockedLock();
      final themeA = ThemeController(InMemoryThemePreferences());
      final themeB = ThemeController(InMemoryThemePreferences());

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: controllerA,
            terminalRepository: NoNetworkTerminalRepository(),
            workspaceController: workspace,
            themeController: themeA,
            lockController: lockA,
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
          ),
        ),
      );
      await settle(tester);

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: controllerB,
            terminalRepository: NoNetworkTerminalRepository(),
            workspaceController: workspace,
            themeController: themeB,
            lockController: lockB,
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
          ),
        ),
      );
      await settle(tester);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'jumping straight to another tab on an existing session does not falsely auto-read an unviewed done tab',
    (tester) async {
      final inboxRepo = KvInboxRepository(MemoryKvStore());
      final session = _AuxTerminalSession(
        const TermState(
          muxer: 'rex',
          tabs: [
            TerminalTab(id: 'pane-done', title: 'finished', active: true),
            TerminalTab(id: 'pane-2', title: 'second'),
          ],
        ),
      );
      final termRepo = _PerNodeTerminalRepo({'workstation-a': session});
      final workspace = TerminalWorkspaceController(termRepo);
      addTearDown(workspace.dispose);

      // Pre-open workstation-a while its active tab is `pane-done` BEFORE
      // `pane-done` is done (simulating a previously opened session).
      final initialRoom = _buildRoom(
        workstationAgents: const [
          RoomAgent(
            tab: 'pane-done',
            title: 'finished',
            status: AgentStatus(state: AgentState.working),
            since: '2026-12-06T09:00:00Z',
          ),
          RoomAgent(
            tab: 'pane-2',
            title: 'second',
            status: AgentStatus(
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
              msg: 'Allow step?',
            ),
            since: '2026-12-06T09:01:00Z',
          ),
        ],
      );
      final client = _MutableRoomClient(initialRoom);
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: termRepo,
        lockController: lock,
        inboxRepository: inboxRepo,
      );

      // Open workstation-a (connects session on pane-done), then go back home.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('node-status-dot')).first);
      await settle(tester);
      expect(workspace.activeSession?.activeTab?.id, 'pane-done');
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await settle(tester);

      // Now pane-done finishes while user is back on Room/Inbox!
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'pane-done',
              title: 'finished',
              status: AgentStatus(state: AgentState.done),
              since: '2026-12-06T09:02:00Z',
            ),
            RoomAgent(
              tab: 'pane-2',
              title: 'second',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Allow step?',
              ),
              since: '2026-12-06T09:01:00Z',
            ),
          ],
        ),
      );
      await settle(tester);

      // Go to Inbox and tap ONLY `pane-2` (blocked), never viewing `pane-done`.
      await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
      await settle(tester);
      await tester.tap(
        find.byKey(const ValueKey('inbox-item:workstation-a:pane-2')),
      );
      await settle(tester);
      expect(workspace.activeSession?.activeTab?.id, 'pane-2');

      // `pane-done` must NOT have been falsely auto-read!
      final persisted = await inboxRepo.load('room-a');
      expect(
        persisted.firstWhere((e) => e.tab == 'pane-done').status,
        InboxItemStatus.unread,
      );
    },
  );

  testWidgets(
    'RoomWatch automatically reconnects with backoff after stream drop while on TerminalPage',
    (tester) async {
      final client = _MutableRoomClient(_buildRoom());
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      final wsSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'pane-1', title: 'shell', active: true)],
        ),
      );
      final termRepo = _PerNodeTerminalRepo({'workstation-a': wsSession});
      final workspace = TerminalWorkspaceController(termRepo);
      addTearDown(workspace.dispose);
      final watchSource = _FakeRoomWatchSource();
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: termRepo,
        lockController: lock,
        roomWatch: watchSource,
      );

      // Push TerminalPage for workstation-a.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('node-status-dot')).first);
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(watchSource.handles, hasLength(1));

      // Unexpected stream drop while staying on TerminalPage.
      await watchSource.handles[0].controller.close();
      await tester.pump();
      expect(watchSource.handles, hasLength(1));

      // After 1s initial backoff, AppShell automatically reconnects.
      await tester.pump(const Duration(seconds: 1));
      expect(watchSource.handles, hasLength(2));

      // Second immediate drop backs off to 2s (not 1s).
      await watchSource.handles[1].controller.close();
      await tester.pump();
      await tester.pump(const Duration(seconds: 1));
      expect(watchSource.handles, hasLength(2));
      await tester.pump(const Duration(seconds: 1));
      expect(watchSource.handles, hasLength(3));

      // Backgrounding cancels pending reconnect timers cleanly.
      await watchSource.handles[2].controller.close();
      await tester.pump();
      addTearDown(() {
        tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.hidden);
        tester.binding.handleAppLifecycleStateChanged(
          AppLifecycleState.inactive,
        );
        tester.binding.handleAppLifecycleStateChanged(
          AppLifecycleState.resumed,
        );
      });
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.hidden);
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump(const Duration(seconds: 10));
      expect(watchSource.handles, hasLength(3));
    },
  );

  testWidgets(
    'in-flight done snapshot arriving while backgrounded or locked does NOT auto-read active TerminalPage tab',
    (tester) async {
      final inboxRepo = KvInboxRepository(MemoryKvStore());
      final initialRoom = _buildRoom(
        workstationAgents: const [
          RoomAgent(
            tab: 'pane-1',
            title: 'build-job',
            status: AgentStatus(state: AgentState.working),
            since: '2026-12-06T09:00:00Z',
          ),
        ],
      );
      final client = _MutableRoomClient(initialRoom);
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      final wsSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'pane-1', title: 'build-job', active: true)],
        ),
      );
      final termRepo = _PerNodeTerminalRepo({'workstation-a': wsSession});
      final workspace = TerminalWorkspaceController(termRepo);
      addTearDown(workspace.dispose);
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: termRepo,
        lockController: lock,
        inboxRepository: inboxRepo,
      );

      // Open workstation-a:pane-1 in TerminalPage.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('node-status-dot')).first);
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(workspace.activeSession?.activeTab?.id, 'pane-1');

      // Background the app (resumed -> inactive -> hidden -> paused), then an
      // in-flight snapshot reports pane-1 = done.
      var backgrounded = false;
      addTearDown(() {
        if (backgrounded) {
          tester.binding.handleAppLifecycleStateChanged(
            AppLifecycleState.hidden,
          );
          tester.binding.handleAppLifecycleStateChanged(
            AppLifecycleState.inactive,
          );
          tester.binding.handleAppLifecycleStateChanged(
            AppLifecycleState.resumed,
          );
        }
      });
      backgrounded = true;
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.hidden);
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'pane-1',
              title: 'build-job',
              status: AgentStatus(state: AgentState.done),
              since: '2026-12-06T09:05:00Z',
            ),
          ],
        ),
      );
      await settle(tester);

      // Must NOT have auto-read while backgrounded!
      expect(
        (await inboxRepo.load('room-a'))
            .every((e) => e.status == InboxItemStatus.unread),
        isTrue,
      );

      // Resume to a working state (paused -> hidden -> inactive -> resumed),
      // then lock and deliver done while locked.
      backgrounded = false;
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.hidden);
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);
      lock.lock();
      await tester.pump();
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'pane-1',
              title: 'build-job',
              status: AgentStatus(state: AgentState.done),
              since: '2026-12-06T09:06:00Z',
            ),
          ],
        ),
      );
      await settle(tester);

      // Must NOT have auto-read the new done entry while locked either!
      final afterLock = await inboxRepo.load('room-a');
      expect(
        afterLock
            .firstWhere((e) => e.since == '2026-12-06T09:06:00Z')
            .status,
        InboxItemStatus.unread,
      );
    },
  );

  testWidgets(
    'popping TerminalPage after multi-node banner jumps clears expectedBlockedTab on intermediate sessions too',
    (tester) async {
      const room = RoomInfo(
        room: 'room-a',
        self: 'dev-user',
        nodes: [
          RoomNode(name: 'workstation-a', online: true),
          RoomNode(name: 'build-box', online: true),
          RoomNode(name: 'dev-node', online: true),
        ],
      );
      final client = _MutableRoomClient(room);
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      // Gate build-box's selectTab (NOT fetchState) so build-box connects,
      // dispatches selectTab('p2'), and LEAVES `_pendingJumpSession` while
      // `expectedBlockedTab` and `switchingTabId` remain armed on build-box.
      final buildBoxSelectGate = Completer<void>();
      final wsSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'p1', title: 's1', active: true)],
        ),
      );
      final buildBoxSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'p0', title: 's0', active: true),
            TerminalTab(id: 'p2', title: 's2'),
          ],
        ),
        selectGate: buildBoxSelectGate,
      );
      final devNodeSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'p3', title: 's3', active: true)],
        ),
      );
      final termRepo = _PerNodeTerminalRepo({
        'workstation-a': wsSession,
        'build-box': buildBoxSession,
        'dev-node': devNodeSession,
      });
      final workspace = TerminalWorkspaceController(termRepo);
      addTearDown(() {
        if (!buildBoxSelectGate.isCompleted) buildBoxSelectGate.complete();
        workspace.dispose();
      });
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: termRepo,
        lockController: lock,
      );

      // 1. Open TerminalPage on workstation-a.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('node-status-dot')).first);
      await settle(tester);

      // 2. Alert on build-box:p2 -> tap banner (connects, dispatches selectTab,
      // leaves _pendingJumpSession, keeps expectedBlockedTab + switchingTabId).
      controller.applyWatchedRoom(
        const RoomInfo(
          room: 'room-a',
          self: 'dev-user',
          nodes: [
            RoomNode(name: 'workstation-a', online: true),
            RoomNode(
              name: 'build-box',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'p2',
                  title: 'ci',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                    msg: 'Allow?',
                  ),
                  since: '2026-12-06T09:01:00Z',
                ),
              ],
            ),
            RoomNode(name: 'dev-node', online: true),
          ],
        ),
      );
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('in-app-alert-card')));
      await settle(tester);
      final buildBoxCtrl = workspace.sessions.firstWhere(
        (s) => s.host.name == 'build-box',
      );
      expect(buildBoxSession.selectedTabs, ['p2']);
      expect(buildBoxCtrl.isActiveTabBlocked, isTrue);
      expect(buildBoxCtrl.isSwitchingTab, isTrue);

      // 3. Alert on dev-node:p3 -> tap banner while build-box's selectTab is
      // still in flight (outside _pendingJumpSession).
      controller.applyWatchedRoom(
        const RoomInfo(
          room: 'room-a',
          self: 'dev-user',
          nodes: [
            RoomNode(name: 'workstation-a', online: true),
            RoomNode(name: 'build-box', online: true),
            RoomNode(
              name: 'dev-node',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'p3',
                  title: 'deploy',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                    msg: 'Deploy?',
                  ),
                  since: '2026-12-06T09:02:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('in-app-alert-card')));
      await settle(tester);
      expect(workspace.activeSession?.host.name, 'dev-node');
      // Intermediate build-box STILL has expectedBlockedTab/isSwitchingTab armed
      // right before Navigator.pop(), proving the exit loop is what clears it.
      expect(buildBoxCtrl.isActiveTabBlocked, isTrue);
      expect(buildBoxCtrl.isSwitchingTab, isTrue);

      // 4. Pop TerminalPage -> EVERY session (including intermediate build-box)
      // must have expectedBlockedTab and switchingTabId cleared!
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await settle(tester);

      for (final s in workspace.sessions) {
        expect(s.isSwitchingTab, isFalse, reason: 'session ${s.host.name}');
        expect(s.isActiveTabBlocked, isFalse, reason: 'session ${s.host.name}');
      }
    },
  );

  testWidgets(
    'page navigation and failed refresh do NOT defeat pending RoomWatch backoff, while a successful refresh restarts watch immediately',
    (tester) async {
      final client = _MutableRoomClient(_buildRoom());
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      final wsSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'pane-1', title: 'shell', active: true)],
        ),
      );
      final termRepo = _PerNodeTerminalRepo({'workstation-a': wsSession});
      final workspace = TerminalWorkspaceController(termRepo);
      addTearDown(workspace.dispose);
      final watchSource = _FakeRoomWatchSource();
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: termRepo,
        lockController: lock,
        roomWatch: watchSource,
      );
      expect(watchSource.handles, hasLength(1));

      // Drop watch stream -> 1s backoff timer is now pending.
      await watchSource.handles[0].controller.close();
      await tester.pump();
      expect(watchSource.handles, hasLength(1));

      // Pushing and popping TerminalPage must NOT cancel backoff or redial.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
      await tester.tap(find.byKey(const ValueKey('node-status-dot')).first);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 200));
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(watchSource.handles, hasLength(1));

      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));
      expect(find.byType(TerminalPage), findsNothing);
      expect(watchSource.handles, hasLength(1));

      // A failed manual refresh (connecting -> error) must NOT cancel backoff
      // or double-dial the watch.
      client.nextError = const AppFailure('relay unreachable');
      await controller.refresh();
      await tester.pump();
      expect(controller.status, RoomStatus.error);
      expect(watchSource.handles, hasLength(1));

      // Once the relay recovers and refresh succeeds (RoomStatus.ready), watch
      // restarts immediately without waiting out the backoff timer.
      client.nextError = null;
      await controller.refresh();
      await tester.pump();
      expect(controller.status, RoomStatus.ready);
      expect(watchSource.handles, hasLength(2));
    },
  );

  testWidgets(
    'popping TerminalPage while a tab switch is in progress over a done tab does NOT falsely auto-read the done tab',
    (tester) async {
      final inboxRepo = KvInboxRepository(MemoryKvStore());
      final selectGate = Completer<void>();
      final session = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-done', title: 'finished', active: true),
            TerminalTab(id: 'pane-2', title: 'second'),
          ],
        ),
        selectGate: selectGate,
      );
      final termRepo = _PerNodeTerminalRepo({'workstation-a': session});
      final workspace = TerminalWorkspaceController(termRepo);
      addTearDown(() {
        if (!selectGate.isCompleted) selectGate.complete();
        workspace.dispose();
      });

      final client = _MutableRoomClient(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'pane-done',
              title: 'finished',
              status: AgentStatus(state: AgentState.working),
              since: '2026-12-06T09:00:00Z',
            ),
            RoomAgent(
              tab: 'pane-2',
              title: 'second',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Allow?',
              ),
              since: '2026-12-06T09:01:00Z',
            ),
          ],
        ),
      );
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: termRepo,
        lockController: lock,
        inboxRepository: inboxRepo,
      );

      // Connect session on pane-done while still working, then exit.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('node-status-dot')).first);
      await settle(tester);
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await settle(tester);

      // pane-done finishes while user is outside TerminalPage.
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'pane-done',
              title: 'finished',
              status: AgentStatus(state: AgentState.done),
              since: '2026-12-06T09:02:00Z',
            ),
            RoomAgent(
              tab: 'pane-2',
              title: 'second',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Allow?',
              ),
              since: '2026-12-06T09:01:00Z',
            ),
          ],
        ),
      );
      await settle(tester);

      // Tap a blocked tab (`pane-new`) not yet present in `session.tabs`:
      // `_scheduleTabJump` arms `beginTabSwitch('pane-new')` while `activeTab`
      // still points at `pane-done` underneath the tab-switch scrim.
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'pane-done',
              title: 'finished',
              status: AgentStatus(state: AgentState.done),
              since: '2026-12-06T09:02:00Z',
            ),
            RoomAgent(
              tab: 'pane-new',
              title: 'pending-tab',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Allow?',
              ),
              since: '2026-12-06T09:03:00Z',
            ),
          ],
        ),
      );
      await settle(tester);

      await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
      await settle(tester);
      await tester.tap(
        find.byKey(const ValueKey('inbox-item:workstation-a:pane-new')),
      );
      await settle(tester);
      expect(workspace.activeSession?.isSwitchingTab, isTrue);
      expect(workspace.activeSession?.activeTab?.id, 'pane-done');

      // Pop TerminalPage BEFORE the target tab arrives: cancelTabSwitch() must
      // NOT trigger _maybeAutoReadViewedTab() while exiting!
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await settle(tester);

      final persisted = await inboxRepo.load('room-a');
      expect(
        persisted.firstWhere((e) => e.tab == 'pane-done').status,
        InboxItemStatus.unread,
      );
    },
  );

  testWidgets(
    'tapping in-app alert banner and backing out before SSH finishes connecting still marks the tapped alert read via onAgentTargetOpened',
    (tester) async {
      final inboxRepo = KvInboxRepository(MemoryKvStore());
      final client = _MutableRoomClient(_buildRoom());
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      // Terminal repository keeps connect() in flight so SSH is still
      // connecting (activeTab == null, isSwitchingTab == true) on back-out.
      final hangingRepo = _HangingTerminalRepo();
      final workspace = TerminalWorkspaceController(hangingRepo);
      addTearDown(workspace.dispose);
      final lock = await unlockedLock();

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: hangingRepo,
        lockController: lock,
        inboxRepository: inboxRepo,
      );

      // Navigate to Room tab so in-app alert banners are enabled.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);

      // Deliver a new `error` alert on workstation-a:pane-banner.
      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: const [
            RoomAgent(
              tab: 'pane-banner',
              title: 'build-step',
              status: AgentStatus(
                state: AgentState.error,
                msg: 'Compilation failed',
              ),
              since: '2026-12-06T09:10:00Z',
            ),
          ],
        ),
      );
      await settle(tester);

      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);

      // Tap banner -> opens TerminalPage while SSH has not connected yet.
      await tester.tap(find.byKey(const ValueKey('in-app-alert-card')));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(workspace.activeSession?.activeTab, isNull);
      expect(workspace.activeSession?.isSwitchingTab, isTrue);

      // Back out immediately before SSH finishes connecting.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      await settle(tester);
      expect(find.byType(TerminalPage), findsNothing);

      // Alert was marked read immediately via onAgentTargetOpened -> markTabRead.
      final persisted = await inboxRepo.load('room-a');
      expect(persisted, hasLength(1));
      expect(persisted.single.tab, 'pane-banner');
      expect(persisted.single.status, InboxItemStatus.read);
    },
  );
}
