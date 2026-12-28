import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/push/data/kv_live_activity_preferences.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_page.dart';
import 'package:tunn_app/features/room/presentation/inbox_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import '../support/push_doubles.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:vt/vt.dart';

import '../support/room_doubles.dart';
import '../support/terminal_doubles.dart';
import 'app_shell_test_support.dart';

RoomAgent _agent(
  String tab,
  String title, {
  String app = '',
  AgentState state = AgentState.blocked,
  AgentBlockedKind? kind,
  String msg = '',
  String since = '2026-12-06T09:01:00Z',
}) => RoomAgent(
  tab: tab,
  title: title,
  app: app,
  status: AgentStatus(state: state, kind: kind, msg: msg),
  since: since,
);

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
      status: workstationOnline ? NodeStatus.online : NodeStatus.offline,
      agents: workstationAgents,
    ),
    RoomNode(
      name: 'build-box',
      status: buildBoxOnline ? NodeStatus.online : NodeStatus.offline,
      agents: buildBoxAgents,
    ),
  ],
);

void main() {
  Future<void> settle(WidgetTester tester) => settleAppShell(
    tester,
    frames: 12,
    step: const Duration(milliseconds: 25),
  );

  Future<void> mountShell(
    WidgetTester tester, {
    required RoomController roomController,
    required TerminalWorkspaceController workspaceController,
    required SshTerminalRepository terminalRepository,
    InboxRepository? inboxRepository,
    RoomWatchSource? roomWatch,
    PushController? pushController,
    LiveActivityController? liveActivityController,
    Duration autoDismissAfter = InAppAlertController.defaultAutoDismissAfter,
  }) => mountAppShell(
    tester,
    roomController: roomController,
    terminalRepository: terminalRepository,
    workspaceController: workspaceController,
    inboxRepository: inboxRepository,
    roomWatch: roomWatch,
    pushController: pushController,
    liveActivityController: liveActivityController,
    alertAutoDismissAfter: autoDismissAfter,
    clock: () => DateTime.utc(2026, 12, 6, 9, 10),
    frames: 12,
    step: const Duration(milliseconds: 25),
  );

  Finder alertCard() => find.byKey(const ValueKey('in-app-alert-card'));

  void expectAlertText(String text) {
    expect(
      find.descendant(of: alertCard(), matching: find.text(text)),
      findsOneWidget,
    );
  }

  Future<
    ({
      FakeRoomClient client,
      RoomController controller,
      TerminalWorkspaceController workspace,
      KvInboxRepository inboxRepo,
    })
  >
  bootShell(
    WidgetTester tester, {
    RoomInfo? initialRoom,
    Map<String, ControllableAuxSession>? sessions,
    SshTerminalRepository? terminalRepository,
    bool withInboxRepo = false,
    RoomWatchSource? roomWatch,
    LiveActivityController? liveActivityController,
    Duration autoDismissAfter = InAppAlertController.defaultAutoDismissAfter,
  }) async {
    final inboxRepo = KvInboxRepository(MemoryKvStore());
    final client = FakeRoomClient(info: initialRoom ?? _buildRoom());
    final controller = RoomController(
      InMemoryRoomRepository(paired: true),
      client,
    );
    final SshTerminalRepository repo =
        terminalRepository ??
        (sessions != null
            ? FakeTerminalRepository.mapped(
                sessions,
                byName: true,
                fallback: (_) => ControllableAuxSession(
                  state: const TermState(muxer: 'herdr'),
                ),
              )
            : FakeTerminalRepository.noNetwork());
    final workspace = TerminalWorkspaceController(repo);
    addTearDown(workspace.dispose);
    await mountShell(
      tester,
      roomController: controller,
      workspaceController: workspace,
      terminalRepository: repo,
      inboxRepository: withInboxRepo ? inboxRepo : null,
      roomWatch: roomWatch,
      liveActivityController: liveActivityController,
      autoDismissAfter: autoDismissAfter,
    );
    return (
      client: client,
      controller: controller,
      workspace: workspace,
      inboxRepo: inboxRepo,
    );
  }

  testWidgets(
    'shows floating banner over RoomPage, suppresses on InboxPage without retroactive firing',
    (tester) async {
      final shell = await bootShell(tester);

      // Starts on Inbox tab -> alert is suppressed (but recorded as seen).
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'p-inbox',
              'inbox-blocked',
              app: 'claude',
              kind: AgentBlockedKind.permission,
              msg: 'Allow command?',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsNothing);

      // Switch to Room tab -> previously seen p-inbox does NOT retroactively alert.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      expect(alertCard(), findsNothing);

      // New blocked alert arrives on Room tab -> banner appears!
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'p-inbox',
              'inbox-blocked',
              app: 'claude',
              kind: AgentBlockedKind.permission,
            ),
            _agent(
              'p-room',
              'fix-api',
              app: 'claude',
              kind: AgentBlockedKind.question,
              msg: 'Pick migration strategy',
              since: '2026-12-06T09:02:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsOneWidget);
      expectAlertText('Pick migration strategy');

      // Banner remains visible on RoomPage, and another alert coalesces with +1 pill.
      expect(alertCard(), findsOneWidget);

      // Another alert arrives on RoomPage -> coalesces with +1 pill.
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'p-room',
              'fix-api',
              app: 'claude',
              kind: AgentBlockedKind.question,
              msg: 'Pick migration strategy',
              since: '2026-12-06T09:02:00Z',
            ),
          ],
          buildBoxAgents: [
            _agent(
              'p-err',
              'ci-runner',
              app: 'codex',
              state: AgentState.error,
              msg: 'Unit test failure',
              since: '2026-12-06T09:03:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expectAlertText('Unit test failure');
      expect(
        find.byKey(const ValueKey('in-app-alert-overflow')),
        findsOneWidget,
      );
      expect(find.text('+1'), findsOneWidget);

      // Tapping +1 navigates to Inbox tab and clears the banner.
      await tester.tap(find.byKey(const ValueKey('in-app-alert-overflow')));
      await settle(tester);
      expect(alertCard(), findsNothing);
      expect(
        find.byKey(const ValueKey('inbox-item:build-box:p-err')),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'wide iPad workspace and embedded terminal show in-app alerts while the Inbox drawer suppresses them',
    (tester) async {
      debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
      addTearDown(() => debugDefaultTargetPlatformOverride = null);
      tester.view.physicalSize = const Size(1194, 834);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final wsSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'p-wide', title: 'main', active: true)],
        ),
      );
      final shell = await bootShell(
        tester,
        sessions: {'workstation-a': wsSession},
      );

      // Wide workspace (no bottom-tab Inbox page) still surfaces banners.
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'p-wide',
              'wide-blocked',
              app: 'claude',
              kind: AgentBlockedKind.permission,
              msg: 'Allow wide command?',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsOneWidget);
      expectAlertText('Allow wide command?');

      // Opening the Inbox right drawer dismisses the banner and suppresses new
      // ones while the drawer is in front of the workspace.
      await tester.tap(find.byKey(const ValueKey('wide-sidebar-inbox-entry')));
      await settle(tester);
      expect(find.byKey(const ValueKey('wide-inbox-drawer')), findsOneWidget);
      expect(alertCard(), findsNothing);

      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'p-wide',
              'wide-blocked',
              app: 'claude',
              kind: AgentBlockedKind.permission,
              msg: 'Allow wide command?',
            ),
          ],
          buildBoxAgents: [
            _agent(
              'p-drawer',
              'drawer-blocked',
              app: 'codex',
              kind: AgentBlockedKind.question,
              msg: 'Drawer-time alert',
              since: '2026-12-06T09:04:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsNothing);

      // Closing the drawer does not retroactively fire the suppressed alert.
      await tester.tap(find.byKey(const ValueKey('wide-inbox-drawer-close')));
      await settle(tester);
      expect(alertCard(), findsNothing);

      // Embedded iPad terminal counts as viewing the terminal: non-watched
      // alerts still show their banner.
      await tester.tap(
        find.byKey(const ValueKey('wide-node-row-workstation-a')),
      );
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);

      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'p-wide',
              'wide-blocked',
              app: 'claude',
              kind: AgentBlockedKind.permission,
              msg: 'Allow wide command?',
            ),
          ],
          buildBoxAgents: [
            _agent(
              'p-drawer',
              'drawer-blocked',
              app: 'codex',
              kind: AgentBlockedKind.question,
              msg: 'Drawer-time alert',
              since: '2026-12-06T09:04:00Z',
            ),
            _agent(
              'p-term',
              'term-blocked',
              app: 'codex',
              kind: AgentBlockedKind.question,
              msg: 'Embedded terminal alert',
              since: '2026-12-06T09:05:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsOneWidget);
      expectAlertText('Embedded terminal alert');
    },
  );

  testWidgets(
    'portrait iPad alert tap closes the open sidebar overlay before focusing the target',
    (tester) async {
      debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
      addTearDown(() => debugDefaultTargetPlatformOverride = null);
      tester.view.physicalSize = const Size(834, 1194);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final wsSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'p-wide', title: 'main', active: true)],
        ),
      );
      final boxSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'p-target', title: 'build', active: true)],
        ),
      );
      final shell = await bootShell(
        tester,
        sessions: {'workstation-a': wsSession, 'build-box': boxSession},
      );
      await tester.tap(
        find.byKey(const ValueKey('wide-node-row-workstation-a')),
      );
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);

      // Open the portrait overlay sidebar; an alert on another node still
      // surfaces above the workspace.
      await tester.tap(find.byKey(const ValueKey('wide-sidebar-toggle')));
      await settle(tester);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsOneWidget,
      );
      shell.controller.applyWatchedRoom(
        _buildRoom(
          buildBoxAgents: [
            _agent(
              'p-target',
              'build-blocked',
              app: 'codex',
              kind: AgentBlockedKind.question,
              msg: 'Overlay alert target',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsOneWidget);

      await tester.tap(alertCard());
      await settle(tester);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsNothing,
      );
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(shell.workspace.activeSession?.host.name, 'build-box');
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'suppresses watched (node, tab) in TerminalPage, shows banners for other tab/node, and switches in place on tap',
    (tester) async {
      final wsSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-1', title: 'main', active: true),
            TerminalTab(id: 'pane-2', title: 'refactor'),
          ],
        ),
      );
      final bbSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'bb-1', title: 'shell', active: true),
            TerminalTab(id: 'bb-2', title: 'build-job'),
          ],
        ),
      );
      final watchSource = FakeRoomWatchSource();
      final shell = await bootShell(
        tester,
        sessions: {'workstation-a': wsSession, 'build-box': bbSession},
        roomWatch: watchSource,
      );

      // Open workstation-a from Room tab -> TerminalPage opens on pane-1.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.text('workstation-a'));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(shell.workspace.activeSession?.host.name, 'workstation-a');
      expect(shell.workspace.activeSession?.activeTab?.id, 'pane-1');
      // Room watch stays alive while TerminalPage is open.
      expect(watchSource.handles.single.stopCount, 0);

      // Alert on currently viewed (workstation-a, pane-1) is suppressed.
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'pane-1',
              'main',
              app: 'claude',
              kind: AgentBlockedKind.permission,
              msg: 'Watched pane blocked',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsNothing);

      // Alert on ANOTHER tab (pane-2) of the same node shows over TerminalPage.
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'pane-2',
              'refactor',
              app: 'claude',
              kind: AgentBlockedKind.permission,
              msg: 'Approve edit on pane-2',
              since: '2026-12-06T09:02:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsOneWidget);
      expect(find.text('Approve edit on pane-2'), findsOneWidget);

      // Tapping banner switches to pane-2 in place (still single TerminalPage).
      await tester.tap(alertCard());
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(wsSession.selectedTabs, contains('pane-2'));
      expect(shell.workspace.activeSession?.activeTab?.id, 'pane-2');
      expect(alertCard(), findsNothing);

      // Alert on a DIFFERENT node (build-box, bb-2) shows over TerminalPage.
      shell.controller.applyWatchedRoom(
        _buildRoom(
          buildBoxAgents: [
            _agent(
              'bb-2',
              'build-job',
              app: 'codex',
              state: AgentState.error,
              msg: 'Linker error',
              since: '2026-12-06T09:03:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsOneWidget);
      expect(find.text('Linker error'), findsOneWidget);

      // Tapping banner switches active node to build-box and selects bb-2 in place!
      await tester.tap(alertCard());
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(shell.workspace.activeSession?.host.name, 'build-box');
      expect(bbSession.selectedTabs, contains('bb-2'));
      expect(alertCard(), findsNothing);
    },
  );

  testWidgets(
    'dismissing banner via swipe-up hides banner without marking Inbox items read',
    (tester) async {
      final shell = await bootShell(tester, withInboxRepo: true);

      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);

      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'p-err-1',
              'lint-check',
              state: AgentState.error,
              msg: 'Lint failed',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsOneWidget);

      await tester.fling(alertCard(), const Offset(0, -300), 1000);
      await settle(tester);
      expect(alertCard(), findsNothing);

      final persisted = await shell.inboxRepo.load('room-a');
      expect(persisted, hasLength(1));
      expect(persisted.single.status, InboxItemStatus.unread);
    },
  );

  testWidgets(
    'background to resume suppresses banner for events that occurred while backgrounded while Inbox shows them',
    (tester) async {
      final shell = await bootShell(tester);

      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();

      shell.client.info = _buildRoom(
        workstationAgents: [
          _agent(
            'p-bg',
            'bg-blocked',
            app: 'claude',
            kind: AgentBlockedKind.permission,
            msg: 'Blocked while away',
            since: '2026-12-06T09:05:00Z',
          ),
        ],
      );

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);
      expect(alertCard(), findsNothing);
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('nav-inbox-badge')),
          matching: find.text('1'),
        ),
        findsOneWidget,
      );

      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'p-bg',
              'bg-blocked',
              app: 'claude',
              kind: AgentBlockedKind.permission,
              since: '2026-12-06T09:05:00Z',
            ),
            _agent(
              'p-live',
              'live-blocked',
              app: 'claude',
              kind: AgentBlockedKind.question,
              msg: 'Live question after resume',
              since: '2026-12-06T09:06:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsOneWidget);
      expectAlertText('Live question after resume');
    },
  );

  testWidgets(
    'viewing a tab in TerminalPage auto-marks matching unread Inbox entries read',
    (tester) async {
      final wsSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 'pane-done',
              title: 'build-green',
              app: 'claude',
              status: AgentStatus(
                state: AgentState.done,
                since: '2026-12-06T09:01:00Z',
              ),
              active: true,
            ),
            TerminalTab(
              id: 'pane-err',
              title: 'broken-step',
              app: 'codex',
              status: AgentStatus(
                state: AgentState.error,
                msg: 'Failed',
                since: '2026-12-06T09:02:00Z',
              ),
            ),
          ],
        ),
      );
      final shell = await bootShell(
        tester,
        initialRoom: _buildRoom(
          workstationAgents: [
            _agent(
              'pane-done',
              'build-green',
              app: 'claude',
              state: AgentState.done,
            ),
            _agent(
              'pane-err',
              'broken-step',
              app: 'codex',
              state: AgentState.error,
              msg: 'Failed',
              since: '2026-12-06T09:02:00Z',
            ),
          ],
        ),
        sessions: {'workstation-a': wsSession},
        withInboxRepo: true,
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
      expect(shell.workspace.activeSession?.activeTab?.id, 'pane-done');

      final afterFirst = await shell.inboxRepo.load('room-a');
      expect(
        afterFirst.firstWhere((e) => e.tab == 'pane-done').status,
        InboxItemStatus.read,
      );
      expect(
        afterFirst.firstWhere((e) => e.tab == 'pane-err').status,
        InboxItemStatus.unread,
      );

      // Switching to `pane-err` marks `pane-err` read once the tab switch finishes.
      await shell.workspace.activeSession!.selectTab('pane-err');
      await tester.pump(const Duration(milliseconds: 600));
      await settle(tester);
      expect(shell.workspace.activeSession?.activeTab?.id, 'pane-err');
      final afterSecond = await shell.inboxRepo.load('room-a');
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
    'jumping straight to another tab on an existing session does not falsely auto-read an unviewed done tab',
    (tester) async {
      final session = ControllableAuxSession(
        state: const TermState(
          muxer: 'rex',
          tabs: [
            TerminalTab(id: 'pane-done', title: 'finished', active: true),
            TerminalTab(id: 'pane-2', title: 'second'),
          ],
        ),
      );
      // Pre-open workstation-a while its active tab is `pane-done` BEFORE
      // `pane-done` is done (simulating a previously opened session).
      final shell = await bootShell(
        tester,
        initialRoom: _buildRoom(
          workstationAgents: [
            _agent(
              'pane-done',
              'finished',
              state: AgentState.working,
              since: '2026-12-06T09:00:00Z',
            ),
            _agent(
              'pane-2',
              'second',
              kind: AgentBlockedKind.permission,
              msg: 'Allow step?',
            ),
          ],
        ),
        sessions: {'workstation-a': session},
        withInboxRepo: true,
      );

      // Open workstation-a (connects session on pane-done), then go back home.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('node-status-dot')).first);
      await settle(tester);
      expect(shell.workspace.activeSession?.activeTab?.id, 'pane-done');
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await settle(tester);

      // Now pane-done finishes while user is back on Room/Inbox!
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'pane-done',
              'finished',
              state: AgentState.done,
              since: '2026-12-06T09:02:00Z',
            ),
            _agent(
              'pane-2',
              'second',
              kind: AgentBlockedKind.permission,
              msg: 'Allow step?',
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
      expect(shell.workspace.activeSession?.activeTab?.id, 'pane-2');

      // `pane-done` must NOT have been falsely auto-read!
      final persisted = await shell.inboxRepo.load('room-a');
      expect(
        persisted.firstWhere((e) => e.tab == 'pane-done').status,
        InboxItemStatus.unread,
      );
    },
  );

  testWidgets(
    'RoomWatch automatically reconnects with backoff after stream drop while on TerminalPage',
    (tester) async {
      final wsSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'pane-1', title: 'shell', active: true)],
        ),
      );
      final watchSource = FakeRoomWatchSource();
      await bootShell(
        tester,
        sessions: {'workstation-a': wsSession},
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
      final wsSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'pane-1', title: 'build-job', active: true)],
        ),
      );
      final shell = await bootShell(
        tester,
        initialRoom: _buildRoom(
          workstationAgents: [
            _agent(
              'pane-1',
              'build-job',
              state: AgentState.working,
              since: '2026-12-06T09:00:00Z',
            ),
          ],
        ),
        sessions: {'workstation-a': wsSession},
        withInboxRepo: true,
      );

      // Open workstation-a:pane-1 in TerminalPage.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('node-status-dot')).first);
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(shell.workspace.activeSession?.activeTab?.id, 'pane-1');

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
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'pane-1',
              'build-job',
              state: AgentState.done,
              since: '2026-12-06T09:05:00Z',
            ),
          ],
        ),
      );
      await settle(tester);

      // Must NOT have auto-read while backgrounded!
      expect(
        (await shell.inboxRepo.load(
          'room-a',
        )).every((e) => e.status == InboxItemStatus.unread),
        isTrue,
      );
    },
  );

  testWidgets(
    'popping TerminalPage after multi-node banner jumps clears expectedBlockedTab on intermediate sessions too',
    (tester) async {
      // Gate build-box's selectTab (NOT fetchState) so build-box connects,
      // dispatches selectTab('p2'), and LEAVES `_pendingJumpSession` while
      // `expectedBlockedTab` and `switchingTabId` remain armed on build-box.
      final buildBoxSelectGate = Completer<void>();
      final wsSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'p1', title: 's1', active: true)],
        ),
      );
      final buildBoxSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'p0', title: 's0', active: true),
            TerminalTab(id: 'p2', title: 's2'),
          ],
        ),
        selectGate: buildBoxSelectGate,
      );
      final devNodeSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'p3', title: 's3', active: true)],
        ),
      );
      final shell = await bootShell(
        tester,
        initialRoom: const RoomInfo(
          room: 'room-a',
          self: 'dev-user',
          nodes: [
            RoomNode(name: 'workstation-a', status: NodeStatus.online),
            RoomNode(name: 'build-box', status: NodeStatus.online),
            RoomNode(name: 'dev-node', status: NodeStatus.online),
          ],
        ),
        sessions: {
          'workstation-a': wsSession,
          'build-box': buildBoxSession,
          'dev-node': devNodeSession,
        },
      );
      addTearDown(() {
        if (!buildBoxSelectGate.isCompleted) buildBoxSelectGate.complete();
      });

      // 1. Open TerminalPage on workstation-a.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('node-status-dot')).first);
      await settle(tester);

      // 2. Alert on build-box:p2 -> tap banner (connects, dispatches selectTab,
      // leaves _pendingJumpSession, keeps expectedBlockedTab + switchingTabId).
      shell.controller.applyWatchedRoom(
        RoomInfo(
          room: 'room-a',
          self: 'dev-user',
          nodes: [
            const RoomNode(name: 'workstation-a', status: NodeStatus.online),
            RoomNode(
              name: 'build-box',
              status: NodeStatus.online,
              agents: [
                _agent(
                  'p2',
                  'ci',
                  kind: AgentBlockedKind.permission,
                  msg: 'Allow?',
                ),
              ],
            ),
            const RoomNode(name: 'dev-node', status: NodeStatus.online),
          ],
        ),
      );
      await settle(tester);
      await tester.tap(alertCard());
      await settle(tester);
      final buildBoxCtrl = shell.workspace.sessions.firstWhere(
        (s) => s.host.name == 'build-box',
      );
      expect(buildBoxSession.selectedTabs, ['p2']);
      expect(buildBoxCtrl.isActiveTabBlocked, isTrue);
      expect(buildBoxCtrl.isSwitchingTab, isTrue);

      // 3. Alert on dev-node:p3 -> tap banner while build-box's selectTab is
      // still in flight (outside _pendingJumpSession).
      shell.controller.applyWatchedRoom(
        RoomInfo(
          room: 'room-a',
          self: 'dev-user',
          nodes: [
            const RoomNode(name: 'workstation-a', status: NodeStatus.online),
            const RoomNode(name: 'build-box', status: NodeStatus.online),
            RoomNode(
              name: 'dev-node',
              status: NodeStatus.online,
              agents: [
                _agent(
                  'p3',
                  'deploy',
                  kind: AgentBlockedKind.permission,
                  msg: 'Deploy?',
                  since: '2026-12-06T09:02:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      await settle(tester);
      await tester.tap(alertCard());
      await settle(tester);
      expect(shell.workspace.activeSession?.host.name, 'dev-node');
      // Intermediate build-box STILL has expectedBlockedTab/isSwitchingTab armed
      // right before Navigator.pop(), proving the exit loop is what clears it.
      expect(buildBoxCtrl.isActiveTabBlocked, isTrue);
      expect(buildBoxCtrl.isSwitchingTab, isTrue);

      // 4. Pop TerminalPage -> EVERY session (including intermediate build-box)
      // must have expectedBlockedTab and switchingTabId cleared!
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await settle(tester);

      for (final s in shell.workspace.sessions) {
        expect(s.isSwitchingTab, isFalse, reason: 'session ${s.host.name}');
        expect(s.isActiveTabBlocked, isFalse, reason: 'session ${s.host.name}');
      }
    },
  );

  testWidgets(
    'page navigation and failed refresh do NOT defeat pending RoomWatch backoff, while a successful refresh restarts watch immediately',
    (tester) async {
      final wsSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'pane-1', title: 'shell', active: true)],
        ),
      );
      final watchSource = FakeRoomWatchSource();
      final shell = await bootShell(
        tester,
        sessions: {'workstation-a': wsSession},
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
      shell.client.error = const AppFailure('relay unreachable');
      await shell.controller.refresh();
      await tester.pump();
      expect(shell.controller.status, RoomStatus.error);
      expect(watchSource.handles, hasLength(1));

      // Once the relay recovers and refresh succeeds (RoomStatus.ready), watch
      // restarts immediately without waiting out the backoff timer.
      shell.client.error = null;
      await shell.controller.refresh();
      await tester.pump();
      expect(shell.controller.status, RoomStatus.ready);
      expect(watchSource.handles, hasLength(2));
    },
  );

  testWidgets(
    'popping TerminalPage while a tab switch is in progress over a done tab does NOT falsely auto-read the done tab',
    (tester) async {
      final selectGate = Completer<void>();
      final session = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-done', title: 'finished', active: true),
            TerminalTab(id: 'pane-2', title: 'second'),
          ],
        ),
        selectGate: selectGate,
      );
      final shell = await bootShell(
        tester,
        initialRoom: _buildRoom(
          workstationAgents: [
            _agent(
              'pane-done',
              'finished',
              state: AgentState.working,
              since: '2026-12-06T09:00:00Z',
            ),
            _agent(
              'pane-2',
              'second',
              kind: AgentBlockedKind.permission,
              msg: 'Allow?',
            ),
          ],
        ),
        sessions: {'workstation-a': session},
        withInboxRepo: true,
      );
      addTearDown(() {
        if (!selectGate.isCompleted) selectGate.complete();
      });

      // Connect session on pane-done while still working, then exit.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('node-status-dot')).first);
      await settle(tester);
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await settle(tester);

      // pane-done finishes while user is outside TerminalPage.
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'pane-done',
              'finished',
              state: AgentState.done,
              since: '2026-12-06T09:02:00Z',
            ),
            _agent(
              'pane-2',
              'second',
              kind: AgentBlockedKind.permission,
              msg: 'Allow?',
            ),
          ],
        ),
      );
      await settle(tester);

      // Tap a blocked tab (`pane-new`) not yet present in `session.tabs`:
      // `_scheduleTabJump` arms `beginTabSwitch('pane-new')` while `activeTab`
      // still points at `pane-done` underneath the tab-switch scrim.
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'pane-done',
              'finished',
              state: AgentState.done,
              since: '2026-12-06T09:02:00Z',
            ),
            _agent(
              'pane-new',
              'pending-tab',
              kind: AgentBlockedKind.permission,
              msg: 'Allow?',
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
      expect(shell.workspace.activeSession?.isSwitchingTab, isTrue);
      expect(shell.workspace.activeSession?.activeTab?.id, 'pane-done');

      // Pop TerminalPage BEFORE the target tab arrives: cancelTabSwitch() must
      // NOT trigger _maybeAutoReadViewedTab() while exiting!
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await settle(tester);

      final persisted = await shell.inboxRepo.load('room-a');
      expect(
        persisted.firstWhere((e) => e.tab == 'pane-done').status,
        InboxItemStatus.unread,
      );
    },
  );

  testWidgets(
    'tapping in-app alert banner and backing out before SSH finishes connecting still marks the tapped alert read via onAgentTargetOpened',
    (tester) async {
      // Terminal repository keeps connect() in flight so SSH is still
      // connecting (activeTab == null, isSwitchingTab == true) on back-out.
      final shell = await bootShell(
        tester,
        terminalRepository: FakeTerminalRepository.pending(),
        withInboxRepo: true,
      );

      // Navigate to Room tab so in-app alert banners are enabled.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);

      // Deliver a new `error` alert on workstation-a:pane-banner.
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'pane-banner',
              'build-step',
              state: AgentState.error,
              msg: 'Compilation failed',
              since: '2026-12-06T09:10:00Z',
            ),
          ],
        ),
      );
      await settle(tester);

      expect(alertCard(), findsOneWidget);

      // Tap banner -> opens TerminalPage while SSH has not connected yet.
      await tester.tap(alertCard());
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(shell.workspace.activeSession?.activeTab, isNull);
      expect(shell.workspace.activeSession?.isSwitchingTab, isTrue);

      // Back out immediately before SSH finishes connecting.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      await settle(tester);
      expect(find.byType(TerminalPage), findsNothing);

      // Alert was marked read immediately via onAgentTargetOpened -> markTabRead.
      final persisted = await shell.inboxRepo.load('room-a');
      expect(persisted, hasLength(1));
      expect(persisted.single.tab, 'pane-banner');
      expect(persisted.single.status, InboxItemStatus.read);
    },
  );

  testWidgets(
    'tapping a blocked in-app alert banner while TerminalPage is focused in Direct mode unfocuses the terminal and shows the blocked keypad',
    (tester) async {
      final wsSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 'pane-1',
              title: 'main',
              active: true,
              status: AgentStatus(state: AgentState.working),
            ),
            TerminalTab(
              id: 'pane-2',
              title: 'refactor',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Allow edit?',
              ),
            ),
          ],
        ),
      );
      final shell = await bootShell(
        tester,
        sessions: {'workstation-a': wsSession},
      );

      // Open workstation-a from Room tab -> TerminalPage opens on pane-1.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      await tester.tap(find.text('workstation-a'));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);

      // TerminalPage opens in Direct keyboard mode by default; focus the
      // terminal (keyboard up).
      final terminalFocusNode = tester
          .widget<VtTerminalView>(find.byType(VtTerminalView))
          .focusNode!;
      void syncKeyboardInsets() {
        tester.view.viewInsets = terminalFocusNode.hasFocus
            ? const FakeViewPadding(bottom: 300)
            : FakeViewPadding.zero;
      }

      terminalFocusNode.addListener(syncKeyboardInsets);
      addTearDown(() {
        terminalFocusNode.removeListener(syncKeyboardInsets);
        tester.view.resetViewInsets();
      });

      terminalFocusNode.requestFocus();
      await settle(tester);
      expect(terminalFocusNode.hasFocus, isTrue);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);

      // Deliver a blocked/permission alert for pane-2 and tap the banner.
      shell.controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'pane-2',
              'refactor',
              app: 'claude',
              kind: AgentBlockedKind.permission,
              msg: 'Allow edit?',
              since: '2026-12-06T09:02:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsOneWidget);

      await tester.tap(alertCard());
      await settle(tester);

      expect(shell.workspace.activeSession?.activeTab?.id, 'pane-2');
      expect(terminalFocusNode.hasFocus, isFalse);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
    },
  );

  testWidgets(
    'omitting alertAutoDismissAfter auto-dismisses the alert banner after 10 seconds',
    (tester) async {
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: _buildRoom()),
      );
      addTearDown(controller.dispose);
      await mountAppShell(
        tester,
        roomController: controller,
        inboxRepository: KvInboxRepository(MemoryKvStore()),
        frames: 12,
        step: const Duration(milliseconds: 25),
      );

      // Move off Inbox so the floating in-app alert banner is eligible to show.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);

      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'pane-default-dismiss',
              'approve-default',
              app: 'claude',
              kind: AgentBlockedKind.permission,
              msg: 'Allow default timeout?',
              since: '2026-12-06T09:02:00Z',
            ),
          ],
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
      expect(alertCard(), findsOneWidget);

      // Still visible past the old 5s default (~5.35s) and at ~9.65s.
      await tester.pump(const Duration(seconds: 5));
      await settle(tester);
      expect(alertCard(), findsOneWidget);

      await tester.pump(const Duration(seconds: 4));
      await settle(tester);
      expect(alertCard(), findsOneWidget);

      // Auto-dismisses once the 10-second default elapses.
      await tester.pump(const Duration(seconds: 1));
      await settle(tester);
      expect(alertCard(), findsNothing);
    },
  );

  testWidgets(
    'push tap targeting a sleeping node opens TerminalPage without falling back to Inbox',
    (tester) async {
      final pushService = FakePushService();
      addTearDown(pushService.dispose);
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: RoomInfo(
            room: 'room-a',
            self: 'dev-user',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.sleeping,
                agents: [
                  _agent(
                    'pane-sleep',
                    'sleep-task',
                    app: 'claude',
                    kind: AgentBlockedKind.permission,
                    msg: 'Wake and approve?',
                  ),
                ],
              ),
            ],
          ),
        ),
      );
      addTearDown(controller.dispose);
      final pushController = PushController(
        pushService: pushService,
        relayClient: NoopPushRelayClient(),
        roomController: controller,
      );
      addTearDown(pushController.dispose);
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.completing(),
      );
      addTearDown(workspace.dispose);

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: FakeTerminalRepository.completing(),
        pushController: pushController,
      );

      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);

      pushService.tapController.add(
        const PushTapPayload(
          node: 'workstation-a',
          tab: 'pane-sleep',
          state: 'blocked',
        ),
      );
      await settle(tester);

      expect(find.byType(TerminalPage), findsOneWidget);
      expect(workspace.activeSession?.host.name, 'workstation-a');
      expect(find.text('workstation-a is offline'), findsNothing);
    },
  );

  testWidgets(
    'push tap targeting an offline node falls back to Inbox and shows offline SnackBar',
    (tester) async {
      final pushService = FakePushService();
      addTearDown(pushService.dispose);
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: _buildRoom(workstationOnline: false)),
      );
      addTearDown(controller.dispose);
      final pushController = PushController(
        pushService: pushService,
        relayClient: NoopPushRelayClient(),
        roomController: controller,
      );
      addTearDown(pushController.dispose);
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.completing(),
      );
      addTearDown(workspace.dispose);

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: FakeTerminalRepository.completing(),
        pushController: pushController,
      );

      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);

      pushService.tapController.add(
        const PushTapPayload(
          node: 'workstation-a',
          tab: 'pane-off',
          state: 'blocked',
        ),
      );
      await settle(tester);

      expect(find.byType(TerminalPage), findsNothing);
      expect(find.byType(InboxPage), findsOneWidget);
      expect(find.text('workstation-a is offline'), findsOneWidget);
    },
  );

  testWidgets(
    'DialRecorderPage is not treated as RoomPage or actively watched TerminalPage for alert suppression',
    (tester) async {
      final pushService = FakePushService();
      addTearDown(pushService.dispose);
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: _buildRoom()),
      );
      addTearDown(controller.dispose);
      final liveActivity = LiveActivityController(
        pushService: pushService,
        relayClient: NoopPushRelayClient(),
        roomController: controller,
        preferences: KvLiveActivityPreferences(MemoryKvStore()),
      );
      addTearDown(liveActivity.dispose);

      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.completing(),
      );
      addTearDown(workspace.dispose);

      await mountShell(
        tester,
        roomController: controller,
        workspaceController: workspace,
        terminalRepository: FakeTerminalRepository.completing(),
        liveActivityController: liveActivity,
      );

      // Currently on Inbox tab (selectedTab == 0), where alerts are normally suppressed.
      // Open DialRecorderPage via deep link -> _isRoomPageVisible must be false so
      // in-app alerts are NOT suppressed while viewing DialRecorderPage.
      pushService.deepLinkController.add('tunn://network-diagnostic');
      await settle(tester);
      expect(find.byType(DialRecorderPage), findsOneWidget);

      controller.applyWatchedRoom(
        _buildRoom(
          workstationAgents: [
            _agent(
              'pane-dial',
              'diag-alert',
              app: 'claude',
              kind: AgentBlockedKind.permission,
              msg: 'Needs approval',
              since: '2026-12-06T09:11:00Z',
            ),
          ],
        ),
      );
      await settle(tester);
      expect(alertCard(), findsOneWidget);
    },
  );
}
