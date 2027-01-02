import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/push/data/kv_live_activity_preferences.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_page.dart';
import 'package:tunn_app/features/room/presentation/inbox_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_next_blocked_pill.dart';
import 'package:vt/vt.dart';

import '../support/core_doubles.dart';
import '../support/push_doubles.dart';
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
  status: AgentStatus(state: state, kind: kind, msg: msg, since: since),
  since: since,
);

RoomInfo _buildRoom({
  List<RoomAgent> workstationAgents = const [],
  List<RoomAgent> buildBoxAgents = const [],
  NodeStatus workstationStatus = NodeStatus.online,
  NodeStatus buildBoxStatus = NodeStatus.online,
}) => RoomInfo(
  room: 'room-a',
  self: 'dev-user',
  nodes: [
    RoomNode(
      name: 'workstation-a',
      status: workstationStatus,
      agents: workstationAgents,
    ),
    RoomNode(name: 'build-box', status: buildBoxStatus, agents: buildBoxAgents),
  ],
);

void main() {
  Finder alertCard() => find.byKey(const ValueKey('in-app-alert-card'));

  Future<ThemeController> inboxEnabledThemeController() async {
    final controller = ThemeController(
      InMemoryThemePreferences(
        const ThemePreferences(
          themeMode: ThemeMode.system,
          palette: AppPalette.tunn,
          showInboxTab: true,
        ),
      ),
    );
    addTearDown(controller.dispose);
    await controller.load();
    return controller;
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
    ThemeController? themeController,
    RoomWatchSource? roomWatch,
    PushController? pushController,
    LiveActivityController? liveActivityController,
    Duration autoDismissAfter = InAppAlertController.defaultAutoDismissAfter,
    void Function(TerminalOpenCall call)? onTerminalOpenObserved,
    DateTime Function()? clock,
  }) async {
    final inboxRepo = KvInboxRepository(MemoryKvStore());
    final client = FakeRoomClient(info: initialRoom ?? _buildRoom());
    final controller = RoomController(
      InMemoryRoomRepository(paired: true),
      client,
    );
    addTearDown(controller.dispose);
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
    await mountAppShell(
      tester,
      roomController: controller,
      terminalRepository: repo,
      workspaceController: workspace,
      themeController: themeController,
      inboxRepository: withInboxRepo ? inboxRepo : null,
      roomWatch: roomWatch,
      pushController: pushController,
      liveActivityController: liveActivityController,
      alertAutoDismissAfter: autoDismissAfter,
      onTerminalOpenObserved: onTerminalOpenObserved,
      clock: clock ?? () => DateTime.utc(2026, 12, 6, 9, 10),
      frames: 10,
    );
    return (
      client: client,
      controller: controller,
      workspace: workspace,
      inboxRepo: inboxRepo,
    );
  }

  Future<void> openRoomNode(
    WidgetTester tester, {
    String nodeName = 'workstation-a',
  }) async {
    await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
    await settleAppShell(tester);
    await tester.tap(find.text(nodeName));
    await settleAppShell(tester, frames: 10);
  }

  group('in-app alert banners & suppression', () {
    testWidgets(
      'suppresses on Inbox without retroactive firing, shows & coalesces on RoomPage, and +1 opens Inbox',
      (tester) async {
        final shell = await bootShell(
          tester,
          themeController: await inboxEnabledThemeController(),
        );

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
        await settleAppShell(tester);
        expect(alertCard(), findsNothing);

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        expect(alertCard(), findsNothing);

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
        await settleAppShell(tester);
        expect(alertCard(), findsOneWidget);
        expect(
          find.descendant(
            of: alertCard(),
            matching: find.text('Pick migration strategy'),
          ),
          findsOneWidget,
        );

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
        await settleAppShell(tester);
        expect(find.text('+1'), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('in-app-alert-overflow')));
        await settleAppShell(tester);
        expect(alertCard(), findsNothing);
        expect(
          find.byKey(const ValueKey('inbox-item:build-box:p-err')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'in-app alert banners show on Room when Inbox is hidden and +1 overflow tap lands on Room',
      (tester) async {
        final themeController = ThemeController(
          InMemoryThemePreferences(
            const ThemePreferences(
              themeMode: ThemeMode.system,
              palette: AppPalette.tunn,
              showInboxTab: false,
            ),
          ),
        );
        addTearDown(themeController.dispose);
        await themeController.load();

        final shell = await bootShell(tester, themeController: themeController);

        expect(find.byKey(const ValueKey('nav-tab-inbox')), findsNothing);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);

        // New blocked alert on Room is NOT suppressed when Inbox is hidden.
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
          ),
        );
        await settleAppShell(tester);
        expect(alertCard(), findsOneWidget);

        // Switch to Web and emit a second alert so +1 overflow appears.
        await tester.tap(find.byKey(const ValueKey('nav-tab-web')));
        await settleAppShell(tester);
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
        await settleAppShell(tester);
        expect(find.text('+1'), findsOneWidget);

        // Tapping +1 overflow dismisses banner and lands on Room (not Inbox).
        await tester.tap(find.byKey(const ValueKey('in-app-alert-overflow')));
        await settleAppShell(tester);
        expect(alertCard(), findsNothing);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);
        expect(find.byKey(const ValueKey('nav-tab-inbox')), findsNothing);
      },
    );

    testWidgets(
      'hiding Inbox live while on Inbox immediately stops suppressing new alerts on Room',
      (tester) async {
        final themeController = await inboxEnabledThemeController();

        final shell = await bootShell(tester, themeController: themeController);

        // While on Inbox, alerts are suppressed.
        shell.controller.applyWatchedRoom(
          _buildRoom(
            workstationAgents: [
              _agent(
                'p-suppressed',
                'suppressed-task',
                app: 'claude',
                kind: AgentBlockedKind.permission,
                msg: 'Suppressed on Inbox',
              ),
            ],
          ),
        );
        await settleAppShell(tester);
        expect(alertCard(), findsNothing);

        // Hide Inbox live -> switches to Room and clears suppression.
        await themeController.setShowInboxTab(false);
        await settleAppShell(tester);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);

        // Subsequent alert shows on Room immediately.
        shell.controller.applyWatchedRoom(
          _buildRoom(
            workstationAgents: [
              _agent(
                'p-suppressed',
                'suppressed-task',
                app: 'claude',
                kind: AgentBlockedKind.permission,
                msg: 'Suppressed on Inbox',
              ),
              _agent(
                'p-live',
                'new-alert',
                app: 'claude',
                kind: AgentBlockedKind.question,
                msg: 'Visible on Room',
                since: '2026-12-06T09:02:00Z',
              ),
            ],
          ),
        );
        await settleAppShell(tester);
        expect(alertCard(), findsOneWidget);
        expect(
          find.descendant(
            of: alertCard(),
            matching: find.text('Visible on Room'),
          ),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'suppresses watched tab in TerminalPage, switches in place on tap across tab/node, and unfocuses Direct mode for blocked keypad',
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
                status: AgentStatus(state: AgentState.working),
              ),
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

        await openRoomNode(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(watchSource.handles.single.stopCount, 0);

        // Focus terminal in Direct mode to verify blocked banner unfocuses it.
        final terminalFocusNode = tester
            .widget<VtTerminalView>(find.byType(VtTerminalView))
            .focusNode!;
        void syncInsets() {
          tester.view.viewInsets = terminalFocusNode.hasFocus
              ? const FakeViewPadding(bottom: 300)
              : FakeViewPadding.zero;
        }

        terminalFocusNode.addListener(syncInsets);
        addTearDown(() {
          terminalFocusNode.removeListener(syncInsets);
          tester.view.resetViewInsets();
        });
        terminalFocusNode.requestFocus();
        await settleAppShell(tester);
        expect(terminalFocusNode.hasFocus, isTrue);

        // Watched pane-1 alert is suppressed.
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
        await settleAppShell(tester);
        expect(alertCard(), findsNothing);

        // Same-node pane-2 alert shows, tapping switches in place & shows blocked keypad.
        wsSession.state = const TermState(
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
                msg: 'Approve edit on pane-2',
              ),
            ),
          ],
        );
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
        await settleAppShell(tester);
        expect(alertCard(), findsOneWidget);

        await tester.tap(alertCard());
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(wsSession.selectedTabs, contains('pane-2'));
        expect(terminalFocusNode.hasFocus, isFalse);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(alertCard(), findsNothing);

        // Resolve pane-2 in TermState before switching away to build-box.
        wsSession.state = const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 'pane-1',
              title: 'main',
              status: AgentStatus(state: AgentState.working),
            ),
            TerminalTab(
              id: 'pane-2',
              title: 'refactor',
              active: true,
              status: AgentStatus(state: AgentState.working),
            ),
          ],
        );
        shell.workspace.activeSession?.refreshState();
        await settleAppShell(tester);

        // Cross-node build-box:bb-2 alert switches node and selects bb-2 in place.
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
        await settleAppShell(tester);
        await tester.tap(alertCard());
        await settleAppShell(
          tester,
          frames: 12,
          step: const Duration(milliseconds: 25),
        );
        expect(shell.workspace.activeSession?.host.name, 'build-box');
        expect(bbSession.selectedTabs, contains('bb-2'));
        expect(alertCard(), findsNothing);
      },
    );

    testWidgets(
      'swipe-up dismiss keeps Inbox item unread and default autoDismissAfter dismisses at 10s',
      (tester) async {
        final shell = await bootShell(tester, withInboxRepo: true);
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);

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
        await settleAppShell(tester);
        expect(alertCard(), findsOneWidget);

        await tester.fling(alertCard(), const Offset(0, -300), 1000);
        await settleAppShell(tester);
        expect(alertCard(), findsNothing);
        expect(
          (await shell.inboxRepo.load('room-a')).single.status,
          InboxItemStatus.unread,
        );

        // Default 10-second auto-dismiss timer.
        shell.controller.applyWatchedRoom(
          _buildRoom(
            workstationAgents: [
              _agent(
                'p-timeout',
                'approve-default',
                app: 'claude',
                kind: AgentBlockedKind.permission,
                msg: 'Allow timeout?',
                since: '2026-12-06T09:02:00Z',
              ),
            ],
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));
        expect(alertCard(), findsOneWidget);

        await tester.pump(const Duration(seconds: 9));
        await tester.pump();
        expect(alertCard(), findsOneWidget);

        await tester.pump(const Duration(seconds: 2));
        await settleAppShell(tester);
        expect(alertCard(), findsNothing);
      },
    );

    testWidgets(
      'background to resume suppresses banner for away events while Inbox shows them, then live alert fires',
      (tester) async {
        final shell = await bootShell(
          tester,
          themeController: await inboxEnabledThemeController(),
        );
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);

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
        tester.binding.handleAppLifecycleStateChanged(
          AppLifecycleState.resumed,
        );
        await settleAppShell(tester);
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
        await settleAppShell(tester);
        expect(alertCard(), findsOneWidget);
        expect(
          find.descendant(
            of: alertCard(),
            matching: find.text('Live question after resume'),
          ),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'DialRecorderPage is not treated as Inbox/Room/Terminal for alert suppression',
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

        await mountAppShell(
          tester,
          roomController: controller,
          terminalRepository: FakeTerminalRepository.completing(),
          liveActivityController: liveActivity,
        );

        pushService.deepLinkController.add('tunn://network-diagnostic');
        await settleAppShell(tester);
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
        await settleAppShell(tester);
        expect(alertCard(), findsOneWidget);
      },
    );

    testWidgets(
      'done agent shows banner when Inbox is hidden, taps into Terminal with expectBlocked: false, suppresses watched tab, and yields to blocked',
      (tester) async {
        final themeController = ThemeController(
          InMemoryThemePreferences(
            const ThemePreferences(
              themeMode: ThemeMode.system,
              palette: AppPalette.tunn,
              showInboxTab: false,
            ),
          ),
        );
        addTearDown(themeController.dispose);
        await themeController.load();

        final wsSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'pane-done',
                title: 'finish-build',
                active: true,
                status: AgentStatus(
                  state: AgentState.done,
                  since: '2026-12-06T09:02:00Z',
                ),
              ),
              TerminalTab(
                id: 'pane-2',
                title: 'second-task',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
        );
        final bbSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'bb-1', title: 'shell', active: true),
              TerminalTab(
                id: 'bb-done',
                title: 'release-check',
                status: AgentStatus(
                  state: AgentState.done,
                  since: '2026-12-06T09:04:00Z',
                ),
              ),
            ],
          ),
        );
        final openCalls = <TerminalOpenCall>[];
        final shell = await bootShell(
          tester,
          themeController: themeController,
          sessions: {'workstation-a': wsSession, 'build-box': bbSession},
          onTerminalOpenObserved: openCalls.add,
        );

        // Newly done agent shows banner on Room when Inbox is hidden.
        shell.controller.applyWatchedRoom(
          _buildRoom(
            workstationAgents: [
              _agent(
                'pane-done',
                'finish-build',
                app: 'claude',
                state: AgentState.done,
                msg: 'Build finished cleanly',
                since: '2026-12-06T09:02:00Z',
              ),
            ],
          ),
        );
        await settleAppShell(tester);
        expect(alertCard(), findsOneWidget);
        expect(
          find.descendant(
            of: alertCard(),
            matching: find.text('Build finished cleanly'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(of: alertCard(), matching: find.text('Done')),
          findsOneWidget,
        );

        // Tapping the done banner opens Terminal with expectBlocked: false.
        await tester.tap(alertCard());
        await settleAppShell(tester, frames: 12);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(openCalls.single.initialTabId, 'pane-done');
        expect(openCalls.single.expectBlocked, isFalse);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(alertCard(), findsNothing);

        // Watching workstation-a:pane-done suppresses a newer done alert for it.
        shell.controller.applyWatchedRoom(
          _buildRoom(
            workstationAgents: [
              _agent(
                'pane-done',
                'finish-build',
                app: 'claude',
                state: AgentState.done,
                msg: 'Second pass done',
                since: '2026-12-06T09:03:00Z',
              ),
            ],
          ),
        );
        await settleAppShell(tester);
        expect(alertCard(), findsNothing);

        // A blocked alert and a done alert coexist with blocked > done priority:
        // done arrives first, then blocked displaces it with +1 overflow, then
        // blocked recovers and done promotes back.
        shell.controller.applyWatchedRoom(
          _buildRoom(
            buildBoxAgents: [
              _agent(
                'bb-done',
                'release-check',
                app: 'codex',
                state: AgentState.done,
                msg: 'Release checks passed',
                since: '2026-12-06T09:04:00Z',
              ),
            ],
          ),
        );
        await settleAppShell(tester);
        expect(alertCard(), findsOneWidget);
        expect(
          find.descendant(
            of: alertCard(),
            matching: find.text('Release checks passed'),
          ),
          findsOneWidget,
        );

        shell.controller.applyWatchedRoom(
          _buildRoom(
            workstationAgents: [
              _agent(
                'pane-2',
                'second-task',
                app: 'claude',
                kind: AgentBlockedKind.permission,
                msg: 'Approve deploy?',
                since: '2026-12-06T09:05:00Z',
              ),
            ],
            buildBoxAgents: [
              _agent(
                'bb-done',
                'release-check',
                app: 'codex',
                state: AgentState.done,
                msg: 'Release checks passed',
                since: '2026-12-06T09:04:00Z',
              ),
            ],
          ),
        );
        await settleAppShell(tester);
        expect(
          find.descendant(
            of: alertCard(),
            matching: find.text('Approve deploy?'),
          ),
          findsOneWidget,
        );
        expect(find.text('+1'), findsOneWidget);

        // Blocked recovers -> done promotes cleanly without overflow.
        shell.controller.applyWatchedRoom(
          _buildRoom(
            workstationAgents: [
              _agent(
                'pane-2',
                'second-task',
                app: 'claude',
                state: AgentState.working,
                since: '2026-12-06T09:06:00Z',
              ),
            ],
            buildBoxAgents: [
              _agent(
                'bb-done',
                'release-check',
                app: 'codex',
                state: AgentState.done,
                msg: 'Release checks passed',
                since: '2026-12-06T09:04:00Z',
              ),
            ],
          ),
        );
        await settleAppShell(tester);
        expect(
          find.descendant(
            of: alertCard(),
            matching: find.text('Release checks passed'),
          ),
          findsOneWidget,
        );
        expect(find.text('+1'), findsNothing);

        // Tapping promoted done banner switches across nodes with no blocked keypad.
        await tester.tap(alertCard());
        await settleAppShell(
          tester,
          frames: 12,
          step: const Duration(milliseconds: 25),
        );
        expect(shell.workspace.activeSession?.host.name, 'build-box');
        expect(bbSession.selectedTabs, contains('bb-done'));
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(alertCard(), findsNothing);
      },
    );
  });

  group('auto-read guards, banner back-out, and multi-node jump cleanup', () {
    testWidgets(
      'viewing a tab auto-marks matching unread Inbox entries read, while backgrounded snapshot does not',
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

        await openRoomNode(tester);
        final afterFirst = await shell.inboxRepo.load('room-a');
        expect(
          afterFirst.firstWhere((e) => e.tab == 'pane-done').status,
          InboxItemStatus.read,
        );
        expect(
          afterFirst.firstWhere((e) => e.tab == 'pane-err').status,
          InboxItemStatus.unread,
        );

        // Backgrounding before a new done snapshot arrives must NOT auto-read.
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
        tester.binding.handleAppLifecycleStateChanged(
          AppLifecycleState.inactive,
        );
        tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.hidden);
        tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
        await tester.pump();
        shell.controller.applyWatchedRoom(
          _buildRoom(
            workstationAgents: [
              _agent(
                'pane-done',
                'build-green',
                state: AgentState.done,
                since: '2026-12-06T09:05:00Z',
              ),
            ],
          ),
        );
        await settleAppShell(tester);
        expect(
          (await shell.inboxRepo.load(
            'room-a',
          )).firstWhere((e) => e.since == '2026-12-06T09:05:00Z').status,
          InboxItemStatus.unread,
        );
        tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.hidden);
        tester.binding.handleAppLifecycleStateChanged(
          AppLifecycleState.inactive,
        );
        tester.binding.handleAppLifecycleStateChanged(
          AppLifecycleState.resumed,
        );
        backgrounded = false;
        await settleAppShell(tester);

        // Switching to pane-err marks it read.
        await shell.workspace.activeSession!.selectTab('pane-err');
        await tester.pump(const Duration(milliseconds: 600));
        await settleAppShell(tester);
        expect(
          (await shell.inboxRepo.load(
            'room-a',
          )).firstWhere((e) => e.tab == 'pane-err').status,
          InboxItemStatus.read,
        );
      },
    );

    testWidgets(
      'jumping to another tab or popping mid-tab-switch does not falsely auto-read unviewed done tab',
      (tester) async {
        final session = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'pane-done', title: 'finished', active: true),
              TerminalTab(id: 'pane-2', title: 'second'),
            ],
          ),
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
                msg: 'Allow step?',
              ),
            ],
          ),
          sessions: {'workstation-a': session},
          withInboxRepo: true,
          themeController: await inboxEnabledThemeController(),
        );

        // Connect on pane-done while working, then exit.
        await openRoomNode(tester);
        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await settleAppShell(tester);

        // pane-done finishes while user is outside TerminalPage; also add pending pane-new.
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
        await settleAppShell(tester);

        // 1. Tap pane-new (not yet in tabs) and pop mid-switch -> pane-done stays unread.
        await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:pane-new')),
        );
        await settleAppShell(tester, frames: 10);
        expect(shell.workspace.activeSession?.isSwitchingTab, isTrue);
        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await settleAppShell(tester);
        expect(
          (await shell.inboxRepo.load(
            'room-a',
          )).firstWhere((e) => e.tab == 'pane-done').status,
          InboxItemStatus.unread,
        );

        // 2. Tap pane-2 directly -> switches straight to pane-2, pane-done stays unread.
        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:pane-2')),
        );
        await settleAppShell(tester);
        expect(shell.workspace.activeSession?.activeTab?.id, 'pane-2');
        expect(
          (await shell.inboxRepo.load(
            'room-a',
          )).firstWhere((e) => e.tab == 'pane-done').status,
          InboxItemStatus.unread,
        );
      },
    );

    testWidgets(
      'tapping banner and backing out before SSH connects still marks tapped alert read',
      (tester) async {
        final shell = await bootShell(
          tester,
          terminalRepository: FakeTerminalRepository.pending(),
          withInboxRepo: true,
        );
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);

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
        await settleAppShell(tester);
        await tester.tap(alertCard());
        await settleAppShell(tester);
        expect(shell.workspace.activeSession?.isSwitchingTab, isTrue);

        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await settleAppShell(tester);
        final persisted = await shell.inboxRepo.load('room-a');
        expect(persisted.single.tab, 'pane-banner');
        expect(persisted.single.status, InboxItemStatus.read);
      },
    );

    testWidgets(
      'popping TerminalPage after multi-node banner jumps clears expectedBlockedTab on intermediate sessions',
      (tester) async {
        final buildBoxSelectGate = Completer<void>();
        addTearDown(() {
          if (!buildBoxSelectGate.isCompleted) buildBoxSelectGate.complete();
        });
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
            'workstation-a': ControllableAuxSession(
              state: const TermState(
                muxer: 'herdr',
                tabs: [TerminalTab(id: 'p1', title: 's1', active: true)],
              ),
            ),
            'build-box': ControllableAuxSession(
              state: const TermState(
                muxer: 'herdr',
                tabs: [
                  TerminalTab(id: 'p0', title: 's0', active: true),
                  TerminalTab(id: 'p2', title: 's2'),
                ],
              ),
              selectGate: buildBoxSelectGate,
            ),
            'dev-node': ControllableAuxSession(
              state: const TermState(
                muxer: 'herdr',
                tabs: [TerminalTab(id: 'p3', title: 's3', active: true)],
              ),
            ),
          },
        );

        await openRoomNode(tester);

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
        await settleAppShell(tester);
        await tester.tap(alertCard());
        await settleAppShell(tester);
        final buildBoxCtrl = shell.workspace.sessions.firstWhere(
          (s) => s.host.name == 'build-box',
        );
        expect(buildBoxCtrl.isActiveTabBlocked, isTrue);
        expect(buildBoxCtrl.isSwitchingTab, isTrue);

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
        await settleAppShell(tester);
        await tester.tap(alertCard());
        await settleAppShell(tester);
        expect(shell.workspace.activeSession?.host.name, 'dev-node');
        expect(buildBoxCtrl.isSwitchingTab, isTrue);

        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await settleAppShell(tester);
        for (final s in shell.workspace.sessions) {
          expect(s.isSwitchingTab, isFalse, reason: s.host.name);
          expect(s.isActiveTabBlocked, isFalse, reason: s.host.name);
        }
      },
    );
  });

  group('RoomWatch backoff & push taps', () {
    testWidgets(
      'RoomWatch backs off 1s -> 2s, resists navigation/failed refresh, restarts immediately on successful refresh, and cancels on background',
      (tester) async {
        final watchSource = FakeRoomWatchSource();
        final shell = await bootShell(
          tester,
          sessions: {
            'workstation-a': ControllableAuxSession(
              state: const TermState(
                muxer: 'herdr',
                tabs: [TerminalTab(id: 'pane-1', title: 'shell', active: true)],
              ),
            ),
          },
          roomWatch: watchSource,
        );
        expect(watchSource.handles, hasLength(1));

        // Stream drop -> 1s backoff timer armed; push/pop TerminalPage & failed
        // refresh must NOT defeat backoff.
        await watchSource.handles[0].controller.close();
        await tester.pump();
        await openRoomNode(tester);
        expect(watchSource.handles, hasLength(1));

        shell.client.error = const AppFailure('relay unreachable');
        await shell.controller.refresh();
        await tester.pump();
        expect(watchSource.handles, hasLength(1));

        // 1s elapses -> reconnect #2; immediate drop -> 2s backoff.
        shell.client.error = null;
        await tester.pump(const Duration(seconds: 1));
        expect(watchSource.handles, hasLength(2));

        await watchSource.handles[1].controller.close();
        await tester.pump();
        await tester.pump(const Duration(seconds: 1));
        expect(watchSource.handles, hasLength(2));
        await tester.pump(const Duration(seconds: 1));
        expect(watchSource.handles, hasLength(3));

        // Successful manual refresh bypasses backoff immediately.
        await watchSource.handles[2].controller.close();
        await tester.pump();
        await shell.controller.refresh();
        await tester.pump();
        expect(watchSource.handles, hasLength(4));

        // Backgrounding cancels pending reconnect timers.
        await watchSource.handles[3].controller.close();
        await tester.pump();
        addTearDown(() {
          tester.binding.handleAppLifecycleStateChanged(
            AppLifecycleState.hidden,
          );
          tester.binding.handleAppLifecycleStateChanged(
            AppLifecycleState.inactive,
          );
          tester.binding.handleAppLifecycleStateChanged(
            AppLifecycleState.resumed,
          );
        });
        tester.binding.handleAppLifecycleStateChanged(
          AppLifecycleState.inactive,
        );
        tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.hidden);
        tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
        await tester.pump(const Duration(seconds: 10));
        expect(watchSource.handles, hasLength(4));
      },
    );

    testWidgets(
      'push tap wakes sleeping node into TerminalPage and falls back to Inbox with SnackBar for offline node',
      (tester) async {
        final pushService = FakePushService();
        addTearDown(pushService.dispose);
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: _buildRoom(
              workstationStatus: NodeStatus.sleeping,
              buildBoxStatus: NodeStatus.offline,
              workstationAgents: [
                _agent(
                  'pane-sleep',
                  'sleep-task',
                  app: 'claude',
                  kind: AgentBlockedKind.permission,
                  msg: 'Wake?',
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
        final repo = FakeTerminalRepository.completing();
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        await mountAppShell(
          tester,
          roomController: controller,
          terminalRepository: repo,
          workspaceController: workspace,
          themeController: await inboxEnabledThemeController(),
          pushController: pushController,
        );
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);

        // Offline node -> falls back to Inbox + SnackBar.
        pushService.tapController.add(
          const PushTapPayload(
            node: 'build-box',
            tab: 'pane-off',
            state: 'blocked',
          ),
        );
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.byType(InboxPage), findsOneWidget);
        expect(find.text('build-box is offline'), findsOneWidget);

        // Sleeping node -> opens TerminalPage directly.
        pushService.tapController.add(
          const PushTapPayload(
            node: 'workstation-a',
            tab: 'pane-sleep',
            state: 'blocked',
          ),
        );
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(workspace.activeSession?.host.name, 'workstation-a');
      },
    );
  });

  group('next-blocked pill, expectBlocked, and agent tab-jump wiring', () {
    testWidgets(
      'next-blocked pill jumps across tabs and across nodes while Inbox 1-tap opens directly',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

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

        final shell = await bootShell(
          tester,
          initialRoom: RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'laptop',
                status: NodeStatus.online,
                agents: [
                  _agent(
                    't1',
                    'approve-pr',
                    app: 'claude',
                    kind: AgentBlockedKind.permission,
                    since: '2026-12-10T10:00:00Z',
                  ),
                  _agent(
                    't2',
                    'fix-build',
                    app: 'codex',
                    kind: AgentBlockedKind.question,
                    since: '2026-12-10T10:01:00Z',
                  ),
                ],
              ),
              RoomNode(
                name: 'server',
                status: NodeStatus.online,
                agents: [
                  _agent(
                    's1',
                    'deploy-prod',
                    app: 'claude',
                    kind: AgentBlockedKind.auth,
                    since: '2026-12-10T10:02:00Z',
                  ),
                ],
              ),
            ],
          ),
          sessions: {'laptop': laptopAux, 'server': serverAux},
          withInboxRepo: true,
          clock: () => DateTime.utc(2026, 12, 10, 10, 5),
        );

        await tester.tap(find.text('approve-pr'));
        await settleAppShell(tester);
        laptopAux.emitStdout('approve-pr prompt> ');
        await settleAppShell(tester);

        expect(shell.workspace.activeSession?.activeTab?.id, 't1');
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
        expect(find.text('fix-build'), findsOneWidget);

        // Same-node jump to t2.
        await tester.tap(find.byKey(terminalNextBlockedPillTapKey));
        await settleAppShell(tester);
        laptopAux.emitStdout('fix-build prompt> ');
        await settleAppShell(tester);
        expect(shell.workspace.activeSession?.activeTab?.id, 't2');

        // Unblock both laptop tabs -> pill surfaces cross-node server:s1.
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
        shell.workspace.activeSession!.refreshState();
        await settleAppShell(tester);
        expect(find.text('server'), findsOneWidget);

        await tester.tap(find.byKey(terminalNextBlockedPillTapKey));
        await settleAppShell(tester);
        expect(shell.workspace.activeSession?.host.name, 'server');
        expect(shell.workspace.activeSession?.activeTab?.id, 's1');
        expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      },
    );

    testWidgets(
      'Inbox item tap propagates expectBlocked before TermState arrives',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final openCalls = <TerminalOpenCall>[];
        final shell = await bootShell(
          tester,
          initialRoom: _buildRoom(
            workstationAgents: [
              _agent(
                't1',
                'need-approval',
                app: 'claude',
                kind: AgentBlockedKind.permission,
              ),
              _agent(
                't2',
                'build-finished',
                app: 'codex',
                state: AgentState.done,
                since: '2026-12-06T09:02:00Z',
              ),
            ],
          ),
          terminalRepository: FakeTerminalRepository.pending(),
          withInboxRepo: true,
          themeController: await inboxEnabledThemeController(),
          onTerminalOpenObserved: openCalls.add,
        );

        await tester.tap(find.text('need-approval'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));
        expect(openCalls.single.initialTabId, 't1');
        expect(openCalls.single.expectBlocked, isTrue);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await settleAppShell(tester);

        await tester.tap(find.text('build-finished'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));
        expect(openCalls.last.initialTabId, 't2');
        expect(openCalls.last.expectBlocked, isFalse);
        expect(shell.workspace.activeSession?.effectiveActiveTabId, isNull);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
      },
    );

    testWidgets(
      'tapping blocked RoomPage agent shows blocked keypad before TermState and updates/reuses session once TermState arrives',
      (tester) async {
        final fetchGate = Completer<void>();
        final fakeSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'pane-1', title: 'main', active: true),
              TerminalTab(
                id: 'pane-2',
                title: 'fix-bug',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
          fetchStateGate: fetchGate,
        );
        final shell = await bootShell(
          tester,
          initialRoom: _buildRoom(
            workstationAgents: [
              _agent('pane-2', 'fix-bug', kind: AgentBlockedKind.permission),
            ],
          ),
          sessions: {'workstation-a': fakeSession},
        );

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-2')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 350));

        // Optimistic blocked keypad shown before TermState arrives.
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byKey(keyboardBarToggleKey), findsNothing);

        // Live TermState reports pane-2 working -> keypad clears cleanly.
        fetchGate.complete();
        await settleAppShell(tester);
        expect(fakeSession.selectedTabs, contains('pane-2'));
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);

        // Pop back and re-tap agent row -> reuses existing session.
        final existingSession = shell.workspace.activeSession!;
        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-2')),
        );
        await settleAppShell(tester);
        expect(
          identical(shell.workspace.activeSession, existingSession),
          isTrue,
        );
      },
    );

    testWidgets(
      'popping TerminalPage before target tab appears cancels pending tab-jump listener and timer',
      (tester) async {
        final fakeSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [TerminalTab(id: 'pane-1', title: 'main', active: true)],
          ),
        );
        final shell = await bootShell(
          tester,
          initialRoom: _buildRoom(
            workstationAgents: [
              _agent('pane-2', 'fix-bug', state: AgentState.working),
            ],
          ),
          sessions: {'workstation-a': fakeSession},
        );

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-2')),
        );
        await settleAppShell(tester);
        final session = shell.workspace.activeSession!;
        expect(fakeSession.selectedTabs, isEmpty);

        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await settleAppShell(tester);

        fakeSession.state = const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-1', title: 'main', active: true),
            TerminalTab(id: 'pane-2', title: 'fix-bug'),
          ],
        );
        await tester.pump(const Duration(seconds: 4));
        expect(session.tabs.any((tab) => tab.id == 'pane-2'), isTrue);
        expect(fakeSession.selectedTabs, isEmpty);
        await tester.pumpWidget(const SizedBox.shrink());
      },
    );
  });
}
