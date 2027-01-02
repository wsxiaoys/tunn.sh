import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/app/shell_bottom_nav_bar.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/push/data/kv_live_activity_preferences.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/pinned_nodes_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/agent_widgets.dart';
import 'package:tunn_app/features/room/presentation/network_diagnostics_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_info_page.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/core_doubles.dart';
import '../support/push_doubles.dart';
import '../support/room_doubles.dart';
import '../support/terminal_doubles.dart';
import 'app_shell_test_support.dart';

const _networkRoomNodes = <RoomNode>[
  RoomNode(
    name: 'tokyo-vps',
    status: NodeStatus.online,
    relay: true,
    nat: 'full-cone',
    hostKey: 'ssh-ed25519 TOKYO',
  ),
  RoomNode(
    name: 'frankfurt-01',
    status: NodeStatus.online,
    relay: true,
    nat: 'cone',
    hostKey: 'ssh-ed25519 FRANKFURT',
  ),
];

void main() {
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

  Widget buildShell({
    required RoomController controller,
    ThemeController? themeController,
    InboxRepository? inboxRepo,
    PinnedNodesRepository? pinnedNodesRepository,
    RoomWatchSource? roomWatch,
    LiveActivityController? liveActivityController,
    BrowserStorageRepository? browserStorage,
    BrowserWorkspaceController? browserWorkspace,
    TunnSocksProxy? socksProxy,
    ThemeData? theme,
    DateTime Function()? clock,
  }) => buildAppShell(
    roomController: controller,
    themeController: themeController,
    inboxRepository: inboxRepo ?? KvInboxRepository(MemoryKvStore()),
    pinnedNodesRepository: pinnedNodesRepository,
    roomWatch: roomWatch,
    liveActivityController: liveActivityController,
    browserStorage: browserStorage,
    browserWorkspace: browserWorkspace,
    socksProxy: socksProxy,
    theme: theme,
    clock: clock ?? () => DateTime.utc(2026, 12, 5, 12),
  );

  RoomController makeController(RoomInfo info) {
    final c = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(info: info),
    );
    addTearDown(c.dispose);
    return c;
  }

  Future<void> openRoomTab(WidgetTester tester) async {
    await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
    await settleAppShell(tester);
  }

  Future<void> openTopRightMenu(WidgetTester tester) async {
    await tester.tap(find.byType(PopupMenuButton<RoomMenuAction>));
    await settleAppShell(tester);
  }

  group('tabs, badges, and Inbox/Room navigation', () {
    testWidgets(
      'switches between Inbox, Room, and Web tabs with exact badge count, urgent dot, and single live watch stream',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final watchSource = FakeRoomWatchSource();
        final controller = makeController(
          const RoomInfo(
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
                    status: AgentStatus(
                      state: AgentState.blocked,
                      kind: AgentBlockedKind.permission,
                    ),
                    since: '2026-12-05T11:50:00Z',
                  ),
                  RoomAgent(
                    tab: 'p-done',
                    title: 'build-green',
                    status: AgentStatus(state: AgentState.done),
                    since: '2026-12-05T11:55:00Z',
                  ),
                  RoomAgent(
                    tab: 'p-work',
                    title: 'running-tests',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );

        await tester.pumpWidget(
          buildShell(
            controller: controller,
            themeController: await inboxEnabledThemeController(),
            roomWatch: watchSource,
          ),
        );
        await settleAppShell(tester);

        final badgeFinder = find.byKey(const ValueKey('nav-inbox-badge'));
        expect(
          find.byKey(const ValueKey('room-shell-nav-bar')),
          findsOneWidget,
        );
        expect(tester.widget<Badge>(badgeFinder).isLabelVisible, isTrue);
        expect(
          find.descendant(of: badgeFinder, matching: find.text('2')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('inbox-item:laptop:p-blk')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('inbox-item:laptop:p-done')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('nav-room-urgent-dot')),
          findsOneWidget,
        );
        expect(watchSource.handles, hasLength(1));
        expect(watchSource.handles.single.stopCount, 0);

        await openRoomTab(tester);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);
        expect(find.byKey(const ValueKey('room-section-tabs')), findsNothing);
        expect(
          find.byKey(const ValueKey('room-agent-row:laptop:p-work')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('room-node-web:laptop')),
          findsOneWidget,
        );
        expect(watchSource.handles.single.stopCount, 0);

        await tester.tap(find.byKey(const ValueKey('nav-tab-web')));
        await settleAppShell(tester);
        expect(
          find.byKey(const ValueKey('room-web-address-input')),
          findsOneWidget,
        );
        expect(watchSource.handles.single.stopCount, 0);

        await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
        await settleAppShell(tester);
        expect(
          find.byKey(const ValueKey('inbox-item:laptop:p-done')),
          findsOneWidget,
        );
        expect(watchSource.handles, hasLength(1));
      },
    );

    testWidgets(
      'tapping done marks read and returns naturally to Inbox; live blocked stays in badge until watcher delivers working',
      (tester) async {
        final inboxRepo = KvInboxRepository(MemoryKvStore());
        final controller = makeController(
          const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 'p-done',
                    title: 'build-green',
                    status: AgentStatus(state: AgentState.done),
                    since: '2026-12-05T11:55:00Z',
                  ),
                  RoomAgent(
                    tab: 'p-blk',
                    title: 'approve-deploy',
                    status: AgentStatus(
                      state: AgentState.blocked,
                      kind: AgentBlockedKind.permission,
                    ),
                    since: '2026-12-05T11:50:00Z',
                  ),
                ],
              ),
            ],
          ),
        );

        await tester.pumpWidget(
          buildShell(
            controller: controller,
            themeController: await inboxEnabledThemeController(),
            inboxRepo: inboxRepo,
          ),
        );
        await settleAppShell(tester);

        // Open done -> marks read, back tooltip is 'Inbox', pop returns to Inbox.
        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        );
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byTooltip('Inbox'), findsOneWidget);
        await tester.tap(find.byTooltip('Inbox'));
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsNothing);
        expect(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
          findsOneWidget,
        );
        expect(
          (await inboxRepo.load(
            'ab12',
          )).firstWhere((e) => e.tab == 'p-done').status,
          InboxItemStatus.read,
        );

        // Open live blocked -> marks read, yet stays in badge (=1) until working.
        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-blk')),
        );
        await settleAppShell(tester);
        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await settleAppShell(tester);
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('nav-inbox-badge')),
            matching: find.text('1'),
          ),
          findsOneWidget,
        );
        expect(
          (await inboxRepo.load(
            'ab12',
          )).firstWhere((e) => e.tab == 'p-blk').status,
          InboxItemStatus.read,
        );

        // Watcher moves both to working -> badge drops to 0, resolved items settle
        // in Recent without status pill or tinted icon well, resolvedAt stamped.
        controller.applyWatchedRoom(
          const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 'p-done',
                    title: 'build-green',
                    status: AgentStatus(state: AgentState.working),
                    since: '2026-12-05T11:58:00Z',
                  ),
                  RoomAgent(
                    tab: 'p-blk',
                    title: 'approve-deploy',
                    status: AgentStatus(state: AgentState.working),
                    since: '2026-12-05T11:56:00Z',
                  ),
                ],
              ),
            ],
          ),
        );
        await settleAppShell(tester);

        expect(
          find.byKey(const ValueKey('inbox-section-needs-attention')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('inbox-section-recent')),
          findsOneWidget,
        );
        expect(
          tester
              .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
              .isLabelVisible,
          isFalse,
        );
        final blkRow = find.byKey(
          const ValueKey('inbox-item:workstation-a:p-blk'),
        );
        expect(
          find.descendant(of: blkRow, matching: find.byType(TunnStatusPill)),
          findsNothing,
        );
        expect(
          tester
              .widget<TunnIconWell>(
                find.descendant(
                  of: blkRow,
                  matching: find.byType(TunnIconWell),
                ),
              )
              .tint,
          isNull,
        );
        expect(
          (await inboxRepo.load('ab12')).every((e) => e.resolvedAt != null),
          isTrue,
        );
      },
    );

    testWidgets(
      'offline inbox item shows SnackBar and stays unread while sleeping item opens TerminalPage',
      (tester) async {
        final inboxRepo = KvInboxRepository(MemoryKvStore());
        await inboxRepo.save('ab12', [
          InboxEntry(
            id: 'workstation-b:p-off:error:2026-12-05T11:40:00Z',
            nodeName: 'workstation-b',
            tab: 'p-off',
            alertState: AgentState.error,
            title: 'offline-error',
            since: '2026-12-05T11:40:00Z',
            receivedAt: DateTime.utc(2026, 12, 5, 11, 40),
          ),
          InboxEntry(
            id: 'now-sandbox:p-sleep:done:2026-12-05T11:41:00Z',
            nodeName: 'now-sandbox',
            tab: 'p-sleep',
            alertState: AgentState.done,
            title: 'sleeping-done',
            since: '2026-12-05T11:41:00Z',
            receivedAt: DateTime.utc(2026, 12, 5, 11, 41),
          ),
        ]);
        final controller = makeController(
          const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(name: 'workstation-b', status: NodeStatus.offline),
              RoomNode(name: 'now-sandbox', status: NodeStatus.sleeping),
            ],
          ),
        );

        await tester.pumpWidget(
          buildShell(
            controller: controller,
            themeController: await inboxEnabledThemeController(),
            inboxRepo: inboxRepo,
          ),
        );
        await settleAppShell(tester);

        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-b:p-off')),
        );
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('workstation-b is offline'), findsOneWidget);
        expect(
          (await inboxRepo.load(
            'ab12',
          )).firstWhere((e) => e.tab == 'p-off').status,
          InboxItemStatus.unread,
        );

        await tester.tap(
          find.byKey(const ValueKey('inbox-item:now-sandbox:p-sleep')),
        );
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
      },
    );

    testWidgets(
      'Room & Web back tooltips return to originating tab and tunn://inbox deep link pops Terminal',
      (tester) async {
        final controller = makeController(
          const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 'p-done',
                    title: 'build-one',
                    status: AgentStatus(state: AgentState.done),
                    since: '2026-12-05T11:50:00Z',
                  ),
                ],
              ),
            ],
          ),
        );
        final pushService = FakePushService();
        addTearDown(pushService.dispose);
        final liveActivity = LiveActivityController(
          pushService: pushService,
          relayClient: NoopPushRelayClient(),
          roomController: controller,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(liveActivity.dispose);

        await tester.pumpWidget(
          buildShell(
            controller: controller,
            themeController: await inboxEnabledThemeController(),
            liveActivityController: liveActivity,
          ),
        );
        await settleAppShell(tester);

        // From Room tab -> tooltip 'Room', back returns to Room.
        await openRoomTab(tester);
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:p-done')),
        );
        await settleAppShell(tester);
        expect(find.byTooltip('Room'), findsOneWidget);
        await tester.tap(find.byTooltip('Room'));
        await settleAppShell(tester);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);

        // From Web tab via alert banner -> tooltip 'Web', back returns to Web.
        await tester.tap(find.byKey(const ValueKey('nav-tab-web')));
        await settleAppShell(tester);
        controller.applyWatchedRoom(
          const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 'p-web',
                    title: 'deploy-check',
                    status: AgentStatus(
                      state: AgentState.blocked,
                      kind: AgentBlockedKind.permission,
                    ),
                    since: '2026-12-05T11:56:00Z',
                  ),
                ],
              ),
            ],
          ),
        );
        await settleAppShell(tester);
        await tester.tap(find.byKey(const ValueKey('in-app-alert-card')));
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byTooltip('Web'), findsOneWidget);

        // tunn://inbox deep link pops Terminal and lands on Inbox.
        pushService.deepLinkController.add(tunnInboxDeepLink);
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsNothing);
        expect(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-web')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'rebuilding with a new roomController isolates inbox entries and clears prior pinned nodes while loading',
      (tester) async {
        final inboxRepo = KvInboxRepository(MemoryKvStore());
        final roomBPins = Completer<Set<String>>();
        final roomCPins = Completer<Set<String>>();
        final pinnedRepo = _DelayedPinnedNodesRepository({
          'room-a': Future<Set<String>>.value(const {'workstation-a'}),
          'room-b': roomBPins.future,
          'room-c': roomCPins.future,
        });

        final controllerA = makeController(
          const RoomInfo(
            room: 'room-a',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 't-a',
                    title: 'alpha-task',
                    status: AgentStatus(state: AgentState.done),
                    since: '2026-12-05T11:00:00Z',
                  ),
                ],
              ),
              RoomNode(name: 'workstation-b', status: NodeStatus.online),
            ],
          ),
        );
        await controllerA.init();

        await tester.pumpWidget(
          buildShell(
            controller: controllerA,
            inboxRepo: inboxRepo,
            pinnedNodesRepository: pinnedRepo,
          ),
        );
        await settleAppShell(tester);
        expect(find.text('alpha-task'), findsOneWidget);

        await openRoomTab(tester);
        expect(
          find.byKey(const ValueKey('room-node-pin:workstation-a')),
          findsOneWidget,
        );

        // In-place room switch clears room-a pins immediately while room-b loads.
        controllerA.applyWatchedRoom(
          const RoomInfo(
            room: 'room-b',
            self: 'dev',
            nodes: [
              RoomNode(name: 'workstation-a', status: NodeStatus.online),
              RoomNode(name: 'workstation-b', status: NodeStatus.online),
            ],
          ),
        );
        await tester.pump();
        expect(tester.takeException(), isNull);
        expect(
          find.byKey(const ValueKey('room-node-pin:workstation-a')),
          findsNothing,
        );

        roomBPins.complete(const {'workstation-b'});
        await settleAppShell(tester);
        expect(
          find.byKey(const ValueKey('room-node-pin:workstation-b')),
          findsOneWidget,
        );

        // Rebuilding with a new RoomController isolates inbox & pins.
        final controllerC = makeController(
          const RoomInfo(
            room: 'room-c',
            self: 'dev',
            nodes: [
              RoomNode(name: 'workstation-b', status: NodeStatus.online),
              RoomNode(
                name: 'workstation-c',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 't-c',
                    title: 'gamma-task',
                    status: AgentStatus(state: AgentState.error),
                    since: '2026-12-05T11:05:00Z',
                  ),
                ],
              ),
            ],
          ),
        );
        await controllerC.init();

        await tester.pumpWidget(
          buildShell(
            controller: controllerC,
            inboxRepo: inboxRepo,
            pinnedNodesRepository: pinnedRepo,
          ),
        );
        await tester.pump();
        expect(tester.takeException(), isNull);
        expect(
          find.byKey(const ValueKey('room-node-pin:workstation-b')),
          findsNothing,
        );

        roomCPins.complete(const {'workstation-c'});
        await settleAppShell(tester);
        expect(
          find.byKey(const ValueKey('room-node-pin:workstation-c')),
          findsOneWidget,
        );
        expect(await inboxRepo.load('room-c'), hasLength(1));
        expect(find.text('alpha-task'), findsNothing);
      },
    );

    testWidgets(
      'omitting clock uses DateTime.now for Inbox relative timestamps',
      (tester) async {
        final threeHoursAgo = DateTime.now()
            .toUtc()
            .subtract(const Duration(hours: 3, minutes: 30))
            .toIso8601String();
        final controller = makeController(
          RoomInfo(
            room: 'ab12',
            self: 'iphone',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 'pane-clock',
                    status: AgentStatus(
                      state: AgentState.blocked,
                      kind: AgentBlockedKind.permission,
                      since: threeHoursAgo,
                    ),
                    title: 'clock-check',
                    app: 'claude',
                    since: threeHoursAgo,
                  ),
                ],
              ),
            ],
          ),
        );
        await mountAppShell(tester, roomController: controller);
        expect(find.text('clock-check'), findsOneWidget);
        expect(find.text('3h'), findsOneWidget);
      },
    );

    testWidgets(
      'toggling Show Inbox tab in Appearance switches 3-tab <-> 2-tab, preserves RoomPage state, and updates terminal back tooltip',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();

        final controller = makeController(
          const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'laptop',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 'p-done',
                    title: 'build-green',
                    status: AgentStatus(state: AgentState.done),
                    since: '2026-12-05T11:55:00Z',
                  ),
                ],
              ),
              RoomNode(name: 'offline-box', status: NodeStatus.offline),
            ],
          ),
        );

        await mountAppShell(
          tester,
          roomController: controller,
          themeController: themeController,
          inboxRepository: KvInboxRepository(MemoryKvStore()),
          clock: () => DateTime.utc(2026, 12, 5, 12),
        );

        // Starts on Room with 2 tabs (Inbox hidden by default).
        expect(find.byKey(const ValueKey('nav-tab-inbox')), findsNothing);
        expect(find.byKey(const ValueKey('nav-tab-room')), findsOneWidget);
        expect(find.byKey(const ValueKey('nav-tab-web')), findsOneWidget);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);

        // Expand the Offline section so RoomPage has local state.
        expect(
          find.byKey(const ValueKey('room-node-row:offline-box')),
          findsNothing,
        );
        await tester.tap(
          find.byKey(const ValueKey('room-section-offline-toggle')),
        );
        await settleAppShell(tester);
        expect(
          find.byKey(const ValueKey('room-node-row:offline-box')),
          findsOneWidget,
        );

        // Opening Terminal from default Room has back tooltip 'Room'.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:laptop:p-done')),
        );
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byTooltip('Room'), findsOneWidget);
        await tester.tap(find.byTooltip('Room'));
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsNothing);

        // Open Appearance -> Show Inbox tab toggle starts OFF; turn ON to reveal 3 tabs.
        await openTopRightMenu(tester);
        await tester.tap(find.byKey(const ValueKey('room-menu-appearance')));
        await settleAppShell(tester);

        final toggleFinder = find.byKey(
          const ValueKey('appearance-show-inbox-tab-toggle'),
        );
        await tester.scrollUntilVisible(
          toggleFinder,
          120,
          scrollable: find.byType(Scrollable).last,
        );
        await settleAppShell(tester);
        expect(tester.widget<SwitchListTile>(toggleFinder).value, isFalse);

        await tester.tap(toggleFinder);
        await settleAppShell(tester);
        expect(themeController.showInboxTab, isTrue);

        Navigator.of(tester.element(toggleFinder)).pop();
        await settleAppShell(tester);

        // Bottom bar now has 3 tabs while staying on Room and preserving RoomPage state.
        expect(find.byKey(const ValueKey('nav-tab-inbox')), findsOneWidget);
        expect(find.byKey(const ValueKey('nav-tab-room')), findsOneWidget);
        expect(find.byKey(const ValueKey('nav-tab-web')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-node-row:offline-box')),
          findsOneWidget,
        );

        // Switch to Inbox and verify history is present.
        await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
        await settleAppShell(tester);
        expect(
          find.byKey(const ValueKey('inbox-item:laptop:p-done')),
          findsOneWidget,
        );

        // Turn Show Inbox tab OFF while on Inbox -> switches back to 2-tab Room
        // and preserves RoomPage local state.
        await openTopRightMenu(tester);
        await tester.tap(find.byKey(const ValueKey('room-menu-appearance')));
        await settleAppShell(tester);
        await tester.scrollUntilVisible(
          toggleFinder,
          120,
          scrollable: find.byType(Scrollable).last,
        );
        await settleAppShell(tester);
        expect(tester.widget<SwitchListTile>(toggleFinder).value, isTrue);
        await tester.tap(toggleFinder);
        await settleAppShell(tester);
        expect(themeController.showInboxTab, isFalse);
        Navigator.of(tester.element(toggleFinder)).pop();
        await settleAppShell(tester);

        expect(find.byKey(const ValueKey('nav-tab-inbox')), findsNothing);
        expect(find.byKey(const ValueKey('nav-tab-room')), findsOneWidget);
        expect(find.byKey(const ValueKey('nav-tab-web')), findsOneWidget);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-node-row:offline-box')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'cold-start async themeController.load() with persisted showInboxTab: true reveals Inbox tab cleanly',
      (tester) async {
        final loadCompleter = Completer<ThemePreferences>();
        final themeController = ThemeController(
          _DelayedThemePreferencesRepository(loadCompleter.future),
        );
        addTearDown(themeController.dispose);
        unawaited(themeController.load());

        final controller = makeController(
          const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
          ),
        );

        await mountAppShell(
          tester,
          roomController: controller,
          themeController: themeController,
          inboxRepository: KvInboxRepository(MemoryKvStore()),
        );

        // Before load() finishes, default is 2 tabs starting on Room.
        expect(find.byKey(const ValueKey('nav-tab-inbox')), findsNothing);
        expect(find.byKey(const ValueKey('nav-tab-room')), findsOneWidget);
        expect(find.byKey(const ValueKey('nav-tab-web')), findsOneWidget);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);

        // Async load completes with existing persisted showInboxTab: true -> reveals Inbox.
        loadCompleter.complete(
          const ThemePreferences(
            themeMode: ThemeMode.system,
            palette: AppPalette.tunn,
            showInboxTab: true,
          ),
        );
        await settleAppShell(tester);

        expect(find.byKey(const ValueKey('nav-tab-inbox')), findsOneWidget);
        expect(find.byKey(const ValueKey('nav-tab-room')), findsOneWidget);
        expect(find.byKey(const ValueKey('nav-tab-web')), findsOneWidget);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);
      },
    );

    testWidgets(
      'tunn://inbox deep link pops Terminal and lands on Room when Inbox is hidden',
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

        final controller = makeController(
          const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 'p-done',
                    title: 'build-one',
                    status: AgentStatus(state: AgentState.done),
                    since: '2026-12-05T11:50:00Z',
                  ),
                ],
              ),
            ],
          ),
        );
        final pushService = FakePushService();
        addTearDown(pushService.dispose);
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
          themeController: themeController,
          liveActivityController: liveActivity,
        );

        expect(find.byKey(const ValueKey('nav-tab-inbox')), findsNothing);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);

        // Open Terminal from Room, then trigger tunn://inbox deep link.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:p-done')),
        );
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byTooltip('Room'), findsOneWidget);

        pushService.deepLinkController.add(tunnInboxDeepLink);
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);
        expect(find.byKey(const ValueKey('nav-tab-inbox')), findsNothing);
      },
    );
  });

  group('ShellBottomNavBar styling, feedback, and badges', () {
    testWidgets(
      'renders hairline border, 60pt height, icons, press opacity/scale feedback on tap up and cancel',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final controller = makeController(
          const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
          ),
        );
        final theme = AppTheme.build(
          brightness: Brightness.dark,
          palette: AppPalette.tunn,
        );

        await mountAppShell(
          tester,
          roomController: controller,
          themeController: await inboxEnabledThemeController(),
          theme: theme,
        );

        final navBarFinder = find.byKey(const ValueKey('room-shell-nav-bar'));
        expect(navBarFinder, findsOneWidget);
        expect(find.byType(NavigationBar), findsNothing);
        expect(tester.getSize(navBarFinder).height, 60);
        final navBar = tester.widget<ShellBottomNavBar>(navBarFinder);
        expect(navBar.items, hasLength(3));
        expect((navBar.items[1].icon as Icon).icon, Icons.dns_outlined);
        expect((navBar.items[1].selectedIcon as Icon).icon, Icons.dns_rounded);
        final borderBox = tester.widget<DecoratedBox>(
          find
              .descendant(of: navBarFinder, matching: find.byType(DecoratedBox))
              .first,
        );
        expect(borderBox.position, DecorationPosition.foreground);
        expect(
          (borderBox.decoration as BoxDecoration).border,
          Border(top: BorderSide(color: theme.colorScheme.outlineVariant)),
        );

        // Press down -> dimmed + scaled; tap up -> resets and switches tab.
        final roomTab = find.byKey(const ValueKey('nav-tab-room'));
        final roomOpacity = find.descendant(
          of: roomTab,
          matching: find.byType(AnimatedOpacity),
        );
        final roomScale = find.descendant(
          of: roomTab,
          matching: find.byType(AnimatedScale),
        );
        final g1 = await tester.startGesture(tester.getCenter(roomTab));
        await tester.pump();
        expect(tester.widget<AnimatedOpacity>(roomOpacity).opacity, 0.55);
        expect(tester.widget<AnimatedScale>(roomScale).scale, 0.95);
        await g1.up();
        await settleAppShell(tester);
        expect(tester.widget<AnimatedOpacity>(roomOpacity).opacity, 1.0);
        expect(tester.widget<AnimatedScale>(roomScale).scale, 1.0);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);

        // Press down then cancel -> resets without switching tabs.
        final inboxTab = find.byKey(const ValueKey('nav-tab-inbox'));
        final g2 = await tester.startGesture(tester.getCenter(inboxTab));
        await tester.pump();
        expect(
          tester
              .widget<AnimatedOpacity>(
                find.descendant(
                  of: inboxTab,
                  matching: find.byType(AnimatedOpacity),
                ),
              )
              .opacity,
          0.55,
        );
        await g2.cancel();
        await tester.pump();
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);
      },
    );

    testWidgets(
      'clamps 3x text scaling without overflow, avoids duplicate semantics, and supports Enter activation',
      (tester) async {
        final semanticsHandle = tester.ensureSemantics();
        try {
          var selectedIndex = 0;

          await tester.pumpWidget(
            MaterialApp(
              theme: AppTheme.build(
                brightness: Brightness.dark,
                palette: AppPalette.tunn,
              ),
              home: MediaQuery(
                data: const MediaQueryData(textScaler: TextScaler.linear(3.0)),
                child: StatefulBuilder(
                  builder: (context, setState) => Scaffold(
                    bottomNavigationBar: ShellBottomNavBar(
                      key: const ValueKey('room-shell-nav-bar'),
                      selectedIndex: selectedIndex,
                      onSelected: (i) => setState(() => selectedIndex = i),
                      items: const [
                        ShellBottomNavItem(
                          key: ValueKey('nav-tab-inbox'),
                          icon: Icon(Icons.inbox_outlined),
                          selectedIcon: Icon(Icons.inbox_rounded),
                          label: 'Inbox',
                        ),
                        ShellBottomNavItem(
                          key: ValueKey('nav-tab-room'),
                          icon: Icon(Icons.dns_outlined),
                          selectedIcon: Icon(Icons.dns_rounded),
                          label: 'Room',
                        ),
                        ShellBottomNavItem(
                          key: ValueKey('nav-tab-web'),
                          icon: Icon(Icons.explore_outlined),
                          selectedIcon: Icon(Icons.explore_rounded),
                          label: 'Web',
                        ),
                      ],
                    ),
                  ),
                ),
              ),
            ),
          );
          await tester.pump();

          expect(tester.takeException(), isNull);
          expect(
            tester
                .getSize(find.byKey(const ValueKey('room-shell-nav-bar')))
                .height,
            60,
          );
          final roomTab = find.byKey(const ValueKey('nav-tab-room'));
          expect(tester.getSemantics(roomTab).label, 'Room');

          Focus.of(
            tester.element(
              find.descendant(
                of: roomTab,
                matching: find.byType(GestureDetector),
              ),
            ),
          ).requestFocus();
          await tester.pump();
          await tester.sendKeyEvent(LogicalKeyboardKey.enter);
          await tester.pump();
          expect(selectedIndex, 1);
        } finally {
          semanticsHandle.dispose();
        }
      },
    );

    for (final brightness in [Brightness.dark, Brightness.light]) {
      testWidgets(
        'nav-web-badge uses neutral unselected and primary selected colors (${brightness.name})',
        (tester) async {
          tester.view.physicalSize = const Size(390, 844);
          tester.view.devicePixelRatio = 1.0;
          addTearDown(tester.view.reset);

          final controller = makeController(
            const RoomInfo(
              room: 'ab12',
              self: 'dev',
              nodes: [
                RoomNode(
                  name: 'workstation-a',
                  status: NodeStatus.online,
                  agents: [
                    RoomAgent(
                      tab: 'p-done',
                      title: 'build-green',
                      status: AgentStatus(state: AgentState.done),
                      since: '2026-12-05T11:55:00Z',
                    ),
                  ],
                ),
              ],
            ),
          );
          final proxy = TunnSocksProxy(FakeSocksBackend());
          final browserWs = BrowserWorkspaceController(
            roomController: controller,
            socksProxy: proxy,
            storage: BrowserStorageRepository(MemoryKvStore()),
          );
          addTearDown(browserWs.dispose);
          final theme = AppTheme.build(
            brightness: brightness,
            palette: AppPalette.tunn,
          );

          await mountAppShell(
            tester,
            roomController: controller,
            themeController: await inboxEnabledThemeController(),
            inboxRepository: KvInboxRepository(MemoryKvStore()),
            browserWorkspace: browserWs,
            socksProxy: proxy,
            theme: theme,
            clock: () => DateTime.utc(2026, 12, 5, 12),
          );

          final webBadge = find.byKey(const ValueKey('nav-web-badge'));
          final inboxBadge = find.byKey(const ValueKey('nav-inbox-badge'));
          expect(tester.widget<Badge>(webBadge).isLabelVisible, isFalse);

          browserWs.newTab(url: 'http://workstation-a.tunn:3000');
          browserWs.newTab(url: 'http://workstation-a.tunn:8080');
          await settleAppShell(tester);

          final unselected = tester.widget<Badge>(webBadge);
          expect(unselected.isLabelVisible, isTrue);
          expect(
            unselected.backgroundColor,
            theme.colorScheme.onSurfaceVariant,
          );
          expect(unselected.textColor, theme.colorScheme.surface);
          expect(tester.widget<Badge>(inboxBadge).backgroundColor, isNull);

          await tester.tap(find.byKey(const ValueKey('nav-tab-web')));
          await settleAppShell(tester);
          final selected = tester.widget<Badge>(webBadge);
          expect(selected.backgroundColor, theme.colorScheme.primary);
          expect(selected.textColor, theme.colorScheme.onPrimary);
        },
      );
    }
  });

  group('NetworkSheet & RoomInfo wiring', () {
    testWidgets(
      'NetworkSheet opens from Inbox/Room menus and WebHub pill without diagnostics, updates exit subtitle, and Members opens NetworkDiagnosticsPage',
      (tester) async {
        final controller = await readyRoomController(
          info: const RoomInfo(
            room: 'ab12',
            self: 'test-user',
            nodes: _networkRoomNodes,
          ),
        );
        addTearDown(controller.dispose);

        await mountAppShell(
          tester,
          roomController: controller,
          netcheckProbe: FakeNetcheckProbe(),
          pingProbe: FakePingProbe(),
        );

        // 1. Inbox overflow -> Network sheet has no Network diagnostics row.
        await tester.tap(find.byIcon(Icons.more_vert));
        await settleAppShell(tester);
        await tester.tap(find.byKey(const ValueKey('room-menu-network')));
        await settleAppShell(tester);
        expect(
          find.byKey(const ValueKey('browser-exit-sheet')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('network-sheet-diagnostics')),
          findsNothing,
        );
        await tester.tapAt(const Offset(10, 10));
        await settleAppShell(tester);

        // 2. Room top-right menu -> Network parallel to Appearance, selects exit without BrowserPage.
        await openRoomTab(tester);
        await openTopRightMenu(tester);
        expect(find.byKey(const ValueKey('room-menu-network')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-menu-appearance')),
          findsOneWidget,
        );
        expect(find.text('Direct'), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('room-menu-network')));
        await settleAppShell(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(
          find.byKey(const ValueKey('network-sheet-diagnostics')),
          findsNothing,
        );

        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await settleAppShell(tester);
        await tester.tap(find.byKey(const ValueKey('exit-option-tokyo-vps')));
        await settleAppShell(tester);
        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsOneWidget,
        );
        await tester.tapAt(const Offset(10, 10));
        await settleAppShell(tester);

        await openTopRightMenu(tester);
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('room-menu-network')),
            matching: find.text('tokyo-vps'),
          ),
          findsOneWidget,
        );
        await tester.tapAt(const Offset(10, 10));
        await settleAppShell(tester);

        // 3. Room header opens Members -> overflow opens NetworkDiagnosticsPage -> back unwinds.
        await tester.tap(find.byKey(const ValueKey('room-appbar-title')));
        await settleAppShell(tester);
        expect(find.byType(RoomInfoPage), findsOneWidget);
        await tester.tap(find.byKey(const ValueKey('members-overflow-menu')));
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(const ValueKey('members-overflow-network-diagnostics')),
        );
        await settleAppShell(tester);
        expect(find.byType(NetworkDiagnosticsPage), findsOneWidget);
        await tester.pageBack();
        await settleAppShell(tester);
        expect(find.byType(RoomInfoPage), findsOneWidget);
        await tester.pageBack();
        await settleAppShell(tester);
        expect(find.byType(RoomPage), findsOneWidget);

        // 4. WebHub URL bar exit pill opens NetworkSheet without diagnostics and updates tooltip.
        await tester.tap(find.byKey(const ValueKey('nav-tab-web')));
        await settleAppShell(tester);
        await tester.tap(find.byKey(const ValueKey('hub-exit-badge')));
        await settleAppShell(tester);
        expect(
          find.byKey(const ValueKey('browser-exit-sheet')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('network-sheet-diagnostics')),
          findsNothing,
        );
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(const ValueKey('exit-option-frankfurt-01')),
        );
        await settleAppShell(tester);
        await tester.tapAt(const Offset(10, 10));
        await settleAppShell(tester);
        expect(
          tester
              .widget<Tooltip>(
                find.descendant(
                  of: find.byKey(const ValueKey('hub-exit-badge')),
                  matching: find.byType(Tooltip),
                ),
              )
              .message,
          'Exit: frankfurt-01',
        );
      },
    );

    testWidgets(
      'Room menu hydrates persisted System VPN and Host rewrite state before Browser opens',
      (tester) async {
        final storage = BrowserStorageRepository(MemoryKvStore());
        await storage.saveVpnModeEnabled(true);
        await storage.saveRewriteHosts(const {'mac-studio.tunn:3000': true});
        final controller = await readyRoomController(
          info: const RoomInfo(
            room: 'ab12',
            self: 'test-user',
            nodes: _networkRoomNodes,
          ),
        );
        addTearDown(controller.dispose);

        await mountAppShell(
          tester,
          roomController: controller,
          browserStorage: storage,
        );
        await openRoomTab(tester);
        await openTopRightMenu(tester);
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('room-menu-network')),
            matching: find.text('System VPN'),
          ),
          findsOneWidget,
        );

        await tester.tap(find.byKey(const ValueKey('room-menu-network')));
        await settleAppShell(tester);
        final rewriteRow = find.byKey(
          const ValueKey('network-host-rewrite-row'),
        );
        expect(find.text('1 origin'), findsOneWidget);
        await tester.ensureVisible(rewriteRow);
        await tester.tap(rewriteRow);
        await settleAppShell(tester);

        final originSwitch = find.byKey(
          const ValueKey('network-rewrite-switch-mac-studio.tunn:3000'),
        );
        expect(tester.widget<Switch>(originSwitch).value, isTrue);
        await tester.tap(originSwitch);
        await settleAppShell(tester);
        expect(tester.widget<Switch>(originSwitch).value, isFalse);

        await tester.tap(
          find.byKey(const ValueKey('network-host-rewrite-back')),
        );
        await settleAppShell(tester);
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await settleAppShell(tester);
        await tester.tap(find.byKey(const ValueKey('exit-option-tokyo-vps')));
        await settleAppShell(tester);
        await tester.tapAt(const Offset(10, 10));
        await settleAppShell(tester);

        await openTopRightMenu(tester);
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('room-menu-network')),
            matching: find.text('VPN · tokyo-vps'),
          ),
          findsOneWidget,
        );
      },
    );
  });

  group('live room sync & close-tab tombstones', () {
    test(
      'buildLiveNodeAgentsMap maps connected muxer sessions, skips plain/disconnected, and keeps empty list',
      () async {
        TerminalSessionController makeSession(
          String name,
          ControllableAuxSession? aux,
        ) {
          final s = TerminalSessionController(
            host: RoomTarget(
              id: 'tunn.room.node.$name',
              name: name,
              host: '$name.tunn',
              port: 22,
            ),
            repository: aux != null
                ? FakeTerminalRepository.immediate(aux)
                : FakeTerminalRepository.noNetwork(),
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(hours: 1),
              cpuWarmupDelay: Duration(hours: 1),
            ),
          );
          addTearDown(s.dispose);
          return s;
        }

        final s1 = makeSession(
          'laptop',
          ControllableAuxSession(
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
          ),
        );
        final s2 = makeSession(
          'gpu',
          ControllableAuxSession(state: const TermState(muxer: 'zellij')),
        );
        final s3 = makeSession(
          'plain',
          ControllableAuxSession(state: const TermState()),
        );
        final disconnected = makeSession('offline', null);

        await Future.wait([s1.connect(), s2.connect(), s3.connect()]);
        await pumpEventQueue();

        final map = buildLiveNodeAgentsMap([s1, s2, s3, disconnected]);
        expect(map.keys, unorderedEquals(['laptop', 'gpu']));
        expect(map['gpu'], isEmpty);
        final agent = map['laptop']!.single;
        expect(agent.tab, 'p-1');
        expect(agent.title, 'approve-pr');
        expect(agent.app, 'claude');
        expect(agent.workspaceLabel, 'web');
        expect(agent.cwdLabel, 'tunn.sh');
        expect(agent.status.kind, AgentBlockedKind.permission);
        expect(agent.effectiveSince, '2026-12-11T10:00:00Z');
      },
    );

    testWidgets(
      'closing tab in Terminal removes agent & badge, resists stale watch, rolls back on refusal, and persists tombstone after session close',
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
              ],
            ),
          ],
        );
        final auxSession = ControllableAuxSession(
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
            ],
          ),
        );
        final terminalRepo = FakeTerminalRepository.immediate(auxSession);
        final workspace = TerminalWorkspaceController(terminalRepo);
        addTearDown(workspace.dispose);
        final roomController = makeController(initialRoom);

        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspace,
          themeController: await inboxEnabledThemeController(),
          inboxRepository: KvInboxRepository(MemoryKvStore()),
          clock: () => DateTime.utc(2026, 12, 11, 12),
        );
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('nav-inbox-badge')),
            matching: find.text('1'),
          ),
          findsOneWidget,
        );

        await openRoomTab(tester);
        await tester.tap(find.text('approve-pr'));
        await settleAppShell(tester);
        final session = workspace.activeSession!;

        // Hold RPC and close optimistically -> returns to RoomPage, hides agent & badge.
        auxSession.holdTabActions = true;
        final closeFuture = session.closeTab('p-blk');
        await settleAppShell(tester);
        await tester.pumpAndSettle();

        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('approve-pr'), findsNothing);
        expect(
          tester
              .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
              .isLabelVisible,
          isFalse,
        );

        // Stale room_watch does not flicker it back.
        roomController.applyWatchedRoom(initialRoom);
        await settleAppShell(tester);
        expect(find.text('approve-pr'), findsNothing);

        // Refuse RPC -> rolls back to TerminalPage with restored tab.
        auxSession.releaseNextTabAction(refuse: true);
        expect(await closeFuture, isFalse);
        await settleAppShell(tester, frames: 12);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.text('approve-pr'), findsOneWidget);

        // Now succeed and immediately close session -> tombstone still suppresses stale watch.
        auxSession.holdTabActions = false;
        expect(await session.closeTab('p-blk'), isTrue);
        unawaited(workspace.close(session));
        await settleAppShell(tester);
        if (find.byType(TerminalPage).evaluate().isNotEmpty) {
          Navigator.of(tester.element(find.byType(TerminalPage))).pop();
          await settleAppShell(tester);
        }
        expect(workspace.sessions, isEmpty);
        roomController.applyWatchedRoom(initialRoom);
        await settleAppShell(tester);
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
      'swiping left on RoomPage Agents wires through AppShell tombstone, rolls back on failure, and reuses warm session',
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
        final roomController = makeController(initialRoom);

        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspace,
          themeController: await inboxEnabledThemeController(),
          inboxRepository: KvInboxRepository(MemoryKvStore()),
          clock: () => DateTime.utc(2026, 12, 11, 12),
        );
        await openRoomTab(tester);

        final rowFinder = find.byKey(
          const ValueKey('room-agent-row:laptop:p-blk'),
        );
        final workRowFinder = find.byKey(
          const ValueKey('room-agent-row:laptop:p-work'),
        );

        // Swipe left -> optimistically hidden; stale watch suppressed.
        await tester.drag(rowFinder, const Offset(-500, 0));
        await tester.pumpAndSettle();
        expect(rowFinder, findsNothing);
        roomController.applyWatchedRoom(initialRoom);
        await settleAppShell(tester);
        expect(rowFinder, findsNothing);

        // Refuse -> rolls back with SnackBar, does not push TerminalPage.
        auxSessions.single.releaseNextTabAction(refuse: true);
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsNothing);
        expect(rowFinder, findsOneWidget);
        expect(find.text('Could not close tab on laptop.'), findsOneWidget);

        // Retry & succeed -> reuses warm SSH session (1 connect total).
        await tester.drag(rowFinder, const Offset(-500, 0));
        await tester.pumpAndSettle();
        auxSessions.single.releaseNextTabAction();
        await settleAppShell(tester);
        expect(terminalRepo.connects, hasLength(1));
        expect(rowFinder, findsNothing);
        expect(workRowFinder, findsOneWidget);

        // Tapping p-work reuses the warm session without reconnecting.
        auxSessions.single.holdTabActions = false;
        await tester.tap(workRowFinder);
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(terminalRepo.connects, hasLength(1));
      },
    );
  });
}

class _DelayedThemePreferencesRepository extends ThemePreferencesRepository {
  _DelayedThemePreferencesRepository(this._future) : super(MemoryKvStore());

  final Future<ThemePreferences> _future;

  @override
  Future<ThemePreferences> load() => _future;
}

class _DelayedPinnedNodesRepository implements PinnedNodesRepository {
  _DelayedPinnedNodesRepository(this._loads);

  final Map<String, Future<Set<String>>> _loads;

  @override
  Future<Set<String>> load(String roomId) =>
      _loads[roomId] ?? Future<Set<String>>.value(const <String>{});

  @override
  Future<void> save(String roomId, Set<String> nodeNames) async {}
}
