import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/app/shell_bottom_nav_bar.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/push/data/kv_live_activity_preferences.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';

import '../support/push_doubles.dart';
import '../support/room_doubles.dart';
import 'app_shell_test_support.dart';

void main() {
  Future<void> settle(WidgetTester tester) =>
      settleAppShell(tester, frames: 15);

  Widget buildShell({
    required RoomController controller,
    required InboxRepository inboxRepo,
    RoomWatchSource? roomWatch,
    LiveActivityController? liveActivityController,
  }) => buildAppShell(
    roomController: controller,
    deps: AppShellDeps(
      inboxRepository: inboxRepo,
      roomWatch: roomWatch,
      liveActivityController: liveActivityController,
      clock: () => DateTime.utc(2026, 12, 5, 12),
    ),
  );

  testWidgets(
    'switches between Inbox, Room, and Browser tabs, shows exact badge count, and keeps a single watch stream alive',
    (tester) async {
      tester.view.physicalSize = const Size(800, 1400);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final inboxRepo = KvInboxRepository(MemoryKvStore());
      final watchSource = FakeRoomWatchSource();
      final client = FakeRoomClient(
        info: const RoomInfo(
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
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );

      await tester.pumpWidget(
        buildShell(
          controller: controller,
          inboxRepo: inboxRepo,
          roomWatch: watchSource,
        ),
      );
      await settle(tester);

      // Starts on Inbox tab with badge count 2 (blocked + done).
      expect(find.byKey(const ValueKey('room-shell-nav-bar')), findsOneWidget);
      final badgeFinder = find.byKey(const ValueKey('nav-inbox-badge'));
      final badge = tester.widget<Badge>(badgeFinder);
      expect(badge.isLabelVisible, isTrue);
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
      expect(watchSource.handles, hasLength(1));
      expect(watchSource.handles.single.stopCount, 0);

      // Switch to Room tab: watch stream is NOT restarted or stopped.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      expect(find.byKey(const ValueKey('room-header')), findsOneWidget);
      await tester.tap(find.text('Agents'));
      await settle(tester);
      expect(
        find.byKey(const ValueKey('room-agent-row:laptop:p-work')),
        findsOneWidget,
      );
      await tester.tap(find.text('Nodes'));
      await settle(tester);
      expect(watchSource.handles, hasLength(1));
      expect(watchSource.handles.single.stopCount, 0);

      // Open the Web & Browser Hub sheet from Room AppBar: shows address input,
      // and the watch stream is still NOT restarted or stopped.
      await tester.tap(find.byKey(const ValueKey('room-appbar-web-hub')));
      await settle(tester);
      expect(
        find.byKey(const ValueKey('browser-hub-sheet-address-input')),
        findsOneWidget,
      );
      await tester.binding.handlePopRoute();
      await settle(tester);
      expect(find.byKey(const ValueKey('room-node-web:laptop')), findsOneWidget);
      expect(watchSource.handles, hasLength(1));
      expect(watchSource.handles.single.stopCount, 0);

      // Switch back to Inbox tab.
      await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
      await settle(tester);
      expect(
        find.byKey(const ValueKey('inbox-item:laptop:p-done')),
        findsOneWidget,
      );
      expect(watchSource.handles, hasLength(1));
    },
  );

  testWidgets(
    'tapping done marks read, redirects empty Unread pop to Room Agents, hides badge at zero, stays in All, and Unread empty hint switches to Room Agents',
    (tester) async {
      final store = MemoryKvStore();
      final inboxRepo = KvInboxRepository(store);
      final client = FakeRoomClient(
        info: const RoomInfo(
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
                  tab: 'p-work',
                  title: 'running-tests',
                  status: AgentStatus(state: AgentState.working),
                ),
              ],
            ),
          ],
        ),
      );
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );

      await tester.pumpWidget(
        buildShell(controller: controller, inboxRepo: inboxRepo),
      );
      await settle(tester);

      // Badge starts at 1.
      final badgeFinder = find.byKey(const ValueKey('nav-inbox-badge'));
      expect(
        find.descendant(of: badgeFinder, matching: find.text('1')),
        findsOneWidget,
      );

      // Tap done row -> opens Terminal and marks entry read (badge now 0, so
      // Terminal back button tooltip reflects 'Room').
      await tester.tap(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      );
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(find.byTooltip('Room'), findsOneWidget);

      // Pop back with 0 unread and active agents -> lands directly on Room > Agents,
      // and Inbox badge is hidden.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(find.byType(TerminalPage), findsNothing);
      expect(find.byKey(const ValueKey('room-header')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('room-agent-row:workstation-a:p-work')),
        findsOneWidget,
      );
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isFalse,
      );

      // Persisted as read to local storage.
      final persisted = await inboxRepo.load('ab12');
      expect(persisted, hasLength(1));
      expect(persisted.single.status, InboxItemStatus.read);

      // Switch Room back to Nodes so we can verify the Inbox empty hint
      // explicitly selects Room > Agents.
      await tester.tap(find.byKey(const ValueKey('room-section-nodes')));
      await settle(tester);
      expect(
        find.byKey(const ValueKey('room-agent-row:workstation-a:p-work')),
        findsNothing,
      );

      // Switch to Inbox -> default Unread filter is empty ('All caught up').
      await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
      await settle(tester);
      expect(find.text('All caught up'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        findsNothing,
      );

      // Switching to All filter still shows the read item.
      await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
      await settle(tester);
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        findsOneWidget,
      );

      // Switch back to Unread and tap empty state hint -> switches to Room > Agents.
      await tester.tap(find.byKey(const ValueKey('inbox-filter-unread')));
      await settle(tester);
      await tester.tap(find.byKey(const ValueKey('inbox-zero-room-hint')));
      await settle(tester);
      expect(find.byKey(const ValueKey('room-header')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('room-agent-row:workstation-a:p-work')),
        findsOneWidget,
      );

      // When agent moves back to working, entry stays persisted with resolvedAt stamped.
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
              ],
            ),
          ],
        ),
      );
      await settle(tester);
      final afterResolve = await inboxRepo.load('ab12');
      expect(afterResolve, hasLength(1));
      expect(afterResolve.single.resolvedAt, isNotNull);
    },
  );

  testWidgets(
    'live blocked opened stays in Unread until watcher delivers working, then auto-clears and appears dimmed in All with origin pill',
    (tester) async {
      final store = MemoryKvStore();
      final inboxRepo = KvInboxRepository(store);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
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
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );

      await tester.pumpWidget(
        buildShell(controller: controller, inboxRepo: inboxRepo),
      );
      await settle(tester);

      // Tap live blocked -> opens Terminal and marks entry read via markOpened.
      await tester.tap(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-blk')),
      );
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);

      // Pop back BEFORE watcher delivers working -> stays in Unread and badge = 1
      // because item.isLiveBlocked is still true!
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await settle(tester);
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-blk')),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('nav-inbox-badge')),
          matching: find.text('1'),
        ),
        findsOneWidget,
      );
      final afterOpen = await inboxRepo.load('ab12');
      expect(afterOpen.single.status, InboxItemStatus.read);

      // Watcher delivers working -> auto-clears from Unread, badge drops to 0.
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
      await settle(tester);

      expect(find.text('All caught up'), findsOneWidget);
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isFalse,
      );

      // Switch to All -> resolved historical entry renders quietly without a
      // status pill or tinted icon well.
      await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
      await settle(tester);
      final row = find.byKey(const ValueKey('inbox-item:workstation-a:p-blk'));
      expect(row, findsOneWidget);
      expect(
        find.descendant(of: row, matching: find.byType(TunnStatusPill)),
        findsNothing,
      );
      expect(
        tester
            .widget<TunnIconWell>(
              find.descendant(of: row, matching: find.byType(TunnIconWell)),
            )
            .tint,
        isNull,
      );
      expect(find.text('Blocked · Working'), findsNothing);
    },
  );

  testWidgets(
    'tapping an offline node inbox item shows SnackBar and leaves it unread in Unread',
    (tester) async {
      final store = MemoryKvStore();
      final inboxRepo = KvInboxRepository(store);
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
      ]);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [RoomNode(name: 'workstation-b', status: NodeStatus.offline)],
        ),
      );
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );

      await tester.pumpWidget(
        buildShell(controller: controller, inboxRepo: inboxRepo),
      );
      await settle(tester);

      final row = find.byKey(const ValueKey('inbox-item:workstation-b:p-off'));
      expect(row, findsOneWidget);

      await tester.tap(row);
      await settle(tester);

      expect(find.byType(TerminalPage), findsNothing);
      expect(find.text('workstation-b is offline'), findsOneWidget);
      expect(row, findsOneWidget);
      final persisted = await inboxRepo.load('ab12');
      expect(persisted.single.status, InboxItemStatus.unread);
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
    'tapping a sleeping inbox item opens TerminalPage instead of showing offline snackbar',
    (tester) async {
      final inboxRepo = KvInboxRepository(MemoryKvStore());
      await inboxRepo.save('ab12', [
        InboxEntry(
          id: 'now-sandbox:p-sleep:done:2026-12-05T11:40:00Z',
          nodeName: 'now-sandbox',
          tab: 'p-sleep',
          alertState: AgentState.done,
          title: 'sleeping-done',
          since: '2026-12-05T11:40:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 40),
        ),
      ]);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [RoomNode(name: 'now-sandbox', status: NodeStatus.sleeping)],
        ),
      );
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );

      await tester.pumpWidget(
        buildShell(controller: controller, inboxRepo: inboxRepo),
      );
      await settle(tester);

      final row = find.byKey(const ValueKey('inbox-item:now-sandbox:p-sleep'));
      expect(row, findsOneWidget);

      await tester.tap(row);
      await settle(tester);

      expect(find.text('now-sandbox is offline'), findsNothing);
      expect(find.byType(TerminalPage), findsOneWidget);
    },
  );

  testWidgets(
    'AppShell rebuilding with a new roomController does not throw during build and isolates inbox entries',
    (tester) async {
      final inboxRepo = KvInboxRepository(MemoryKvStore());
      final controllerA = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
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
            ],
          ),
        ),
      );
      await controllerA.init();

      final controllerB = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'room-b',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-b',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 't-b',
                    title: 'beta-task',
                    status: AgentStatus(state: AgentState.error),
                    since: '2026-12-05T11:05:00Z',
                  ),
                ],
              ),
            ],
          ),
        ),
      );
      await controllerB.init();

      final appA = buildShell(
        controller: controllerA,
        inboxRepo: inboxRepo,
      );
      await tester.pumpWidget(appA);
      await settle(tester);
      expect(find.text('alpha-task'), findsOneWidget);

      final appB = buildShell(
        controller: controllerB,
        inboxRepo: inboxRepo,
      );
      await tester.pumpWidget(appB);
      await settle(tester);

      expect(tester.takeException(), isNull);
      expect(find.text('beta-task'), findsOneWidget);
      expect(find.text('alpha-task'), findsNothing);
      expect(await inboxRepo.load('room-b'), hasLength(1));
    },
  );

  testWidgets(
    'renders custom ShellBottomNavBar with top hairline border, minimal theme, cohesive icons, and no Material NavigationBar',
    (tester) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
          ),
        ),
      );
      final theme = AppTheme.build(
        brightness: Brightness.dark,
        palette: AppPalette.tunn,
      );

      await mountAppShell(
        tester,
        roomController: controller,
        theme: theme,
        deps: AppShellDeps(
          inboxRepository: KvInboxRepository(MemoryKvStore()),
        ),
        frames: 15,
      );

      final navBarFinder = find.byKey(const ValueKey('room-shell-nav-bar'));
      expect(navBarFinder, findsOneWidget);
      expect(find.byType(NavigationBar), findsNothing);
      expect(find.byKey(const ValueKey('nav-tab-inbox')), findsOneWidget);
      expect(find.byKey(const ValueKey('nav-tab-room')), findsOneWidget);
      expect(find.byKey(const ValueKey('nav-tab-browser')), findsNothing);
      expect(find.byKey(const ValueKey('nav-inbox-badge')), findsOneWidget);

      final navBar = tester.widget<ShellBottomNavBar>(navBarFinder);
      expect(navBar.items, hasLength(2));
      final roomItem = navBar.items[1];
      expect((roomItem.icon as Icon).icon, Icons.dns_outlined);
      expect((roomItem.selectedIcon as Icon).icon, Icons.dns_rounded);

      final borderBox = tester.widget<DecoratedBox>(
        find
            .descendant(of: navBarFinder, matching: find.byType(DecoratedBox))
            .first,
      );
      expect(borderBox.position, DecorationPosition.foreground);
      final decoration = borderBox.decoration as BoxDecoration;
      expect(
        decoration.border,
        Border(top: BorderSide(color: theme.colorScheme.outlineVariant)),
      );
      expect(tester.getSize(navBarFinder).height, 60);
    },
  );

  testWidgets(
    'pressing a bottom tab applies unified opacity and scale feedback and resets on tap up and tap cancel',
    (tester) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
          ),
        ),
      );
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        buildShell(
          controller: controller,
          inboxRepo: KvInboxRepository(MemoryKvStore()),
        ),
      );
      await settle(tester);

      final roomTabFinder = find.byKey(const ValueKey('nav-tab-room'));
      final opacityFinder = find.descendant(
        of: roomTabFinder,
        matching: find.byType(AnimatedOpacity),
      );
      final scaleFinder = find.descendant(
        of: roomTabFinder,
        matching: find.byType(AnimatedScale),
      );

      // Idle state.
      expect(tester.widget<AnimatedOpacity>(opacityFinder).opacity, 1.0);
      expect(tester.widget<AnimatedScale>(scaleFinder).scale, 1.0);

      // Press down -> dimmed + subtly scaled together.
      final tapGesture = await tester.startGesture(
        tester.getCenter(roomTabFinder),
      );
      await tester.pump();
      expect(tester.widget<AnimatedOpacity>(opacityFinder).opacity, 0.55);
      expect(tester.widget<AnimatedScale>(scaleFinder).scale, 0.95);

      // Release (tap up) -> resets to 1.0 and switches tab.
      await tapGesture.up();
      await tester.pump();
      expect(tester.widget<AnimatedOpacity>(opacityFinder).opacity, 1.0);
      expect(tester.widget<AnimatedScale>(scaleFinder).scale, 1.0);
      await settle(tester);
      expect(find.byKey(const ValueKey('room-header')), findsOneWidget);

      // Press down then cancel -> resets to 1.0 without switching tabs.
      final inboxTabFinder = find.byKey(const ValueKey('nav-tab-inbox'));
      final inboxOpacityFinder = find.descendant(
        of: inboxTabFinder,
        matching: find.byType(AnimatedOpacity),
      );
      final inboxScaleFinder = find.descendant(
        of: inboxTabFinder,
        matching: find.byType(AnimatedScale),
      );

      final cancelGesture = await tester.startGesture(
        tester.getCenter(inboxTabFinder),
      );
      await tester.pump();
      expect(
        tester.widget<AnimatedOpacity>(inboxOpacityFinder).opacity,
        0.55,
      );
      expect(tester.widget<AnimatedScale>(inboxScaleFinder).scale, 0.95);

      await cancelGesture.cancel();
      await tester.pump();
      expect(tester.widget<AnimatedOpacity>(inboxOpacityFinder).opacity, 1.0);
      expect(tester.widget<AnimatedScale>(inboxScaleFinder).scale, 1.0);
      expect(find.byKey(const ValueKey('room-header')), findsOneWidget);
    },
  );

  testWidgets(
    'ShellBottomNavBar clamps extreme text scaling without overflow, avoids duplicate semantics labels, and supports keyboard activation',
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
                    onSelected: (index) =>
                        setState(() => selectedIndex = index),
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
                        key: ValueKey('nav-tab-browser'),
                        icon: Icon(Icons.explore_outlined),
                        selectedIcon: Icon(Icons.explore_rounded),
                        label: 'Browser',
                      ),
                    ],
                  ),
                ),
              ),
            ),
          ),
        );
        await tester.pumpAndSettle();

        // Clamped text scaling prevents RenderFlex overflow at 3.0x text scale.
        expect(tester.takeException(), isNull);
        expect(
          tester
              .getSize(find.byKey(const ValueKey('room-shell-nav-bar')))
              .height,
          60,
        );

        // Semantics merges descendant text cleanly without duplicating the label.
        final roomTabFinder = find.byKey(const ValueKey('nav-tab-room'));
        final roomSemantics = tester.getSemantics(roomTabFinder);
        expect(roomSemantics.label, 'Room');

        // Keyboard focus + Enter activates the tab.
        final roomFocusNode = Focus.of(
          tester.element(
            find.descendant(
              of: roomTabFinder,
              matching: find.byType(GestureDetector),
            ),
          ),
        );
        roomFocusNode.requestFocus();
        await tester.pump();
        await tester.sendKeyEvent(LogicalKeyboardKey.enter);
        await tester.pump();
        expect(selectedIndex, 1);
      } finally {
        semanticsHandle.dispose();
      }
    },
  );

  group('transient Inbox All filter', () {
    Future<({RoomController controller, InboxRepository inboxRepo})>
    seedReadInbox() async {
      final inboxRepo = KvInboxRepository(MemoryKvStore());
      await inboxRepo.save('ab12', [
        InboxEntry(
          id: 'workstation-a:p-done:done:2026-12-05T11:55:00Z',
          nodeName: 'workstation-a',
          tab: 'p-done',
          alertState: AgentState.done,
          title: 'build-green',
          since: '2026-12-05T11:55:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 55),
          status: InboxItemStatus.read,
        ),
      ]);
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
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
        ),
      );
      addTearDown(controller.dispose);
      return (controller: controller, inboxRepo: inboxRepo);
    }

    bool isFilterSelected(WidgetTester tester, String key) {
      final semantics = tester.widget<Semantics>(
        find
            .ancestor(
              of: find.byKey(ValueKey(key)),
              matching: find.byType(Semantics),
            )
            .first,
      );
      return semantics.properties.selected ?? false;
    }

    void expectOnUnread(WidgetTester tester) {
      expect(isFilterSelected(tester, 'inbox-filter-unread'), isTrue);
      expect(isFilterSelected(tester, 'inbox-filter-all'), isFalse);
      expect(find.text('All caught up'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        findsNothing,
      );
    }

    void expectOnAll(WidgetTester tester) {
      expect(isFilterSelected(tester, 'inbox-filter-unread'), isFalse);
      expect(isFilterSelected(tester, 'inbox-filter-all'), isTrue);
      expect(find.text('All caught up'), findsNothing);
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        findsOneWidget,
      );
    }

    testWidgets(
      'the transient Inbox All filter resets to Unread across tab switching, terminal, '
      'deep link and app-lock cycles',
      (tester) async {
        final seeded = await seedReadInbox();
        final pushService = FakePushService();
        addTearDown(pushService.dispose);
        final liveActivityController = LiveActivityController(
          pushService: pushService,
          relayClient: NoopPushRelayClient(),
          roomController: seeded.controller,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(liveActivityController.dispose);

        await tester.pumpWidget(
          buildShell(
            controller: seeded.controller,
            inboxRepo: seeded.inboxRepo,
            liveActivityController: liveActivityController,
          ),
        );
        await settle(tester);

        // Phase 1: switching Inbox All -> Room -> Inbox and re-tapping Inbox tab both reset to Unread.
        expectOnUnread(tester);

        // Switch to All, then Room, then back to Inbox -> resets to Unread.
        await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
        await settle(tester);
        expectOnAll(tester);

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settle(tester);
        expect(find.byKey(const ValueKey('room-header')), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
        await settle(tester);
        expectOnUnread(tester);

        // Switch to All, then re-tap active Inbox bottom nav tab -> resets to Unread.
        await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
        await settle(tester);
        expectOnAll(tester);

        await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
        await settle(tester);
        expectOnUnread(tester);

        // Phase 2: opening a terminal from an item in All and popping back preserves All.
        await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
        await settle(tester);
        expectOnAll(tester);

        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);

        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(find.byType(TerminalPage), findsNothing);
        expectOnAll(tester);

        // Phase 3: deep link tunn://inbox resets All to Unread both on Inbox and from Terminal opened from All.
        // 1. Deep link while on Inbox All resets to Unread.
        expectOnAll(tester);

        pushService.deepLinkController.add(tunnInboxDeepLink);
        await settle(tester);
        expectOnUnread(tester);

        // 2. Deep link while in Terminal opened from All pops Terminal and lands on Unread.
        await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
        await settle(tester);
        expectOnAll(tester);

        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);

        pushService.deepLinkController.add(tunnInboxDeepLink);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(find.byType(TerminalPage), findsNothing);
        expectOnUnread(tester);
      },
    );
  });

  testWidgets(
    'omitting clock uses DateTime.now for Inbox relative timestamps',
    (tester) async {
      final threeHoursAgo = DateTime.now()
          .toUtc()
          .subtract(const Duration(hours: 3, minutes: 30))
          .toIso8601String();
      final room = RoomInfo(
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
                  msg: 'Allow write?',
                  since: threeHoursAgo,
                ),
                title: 'clock-check',
                app: 'claude',
                since: threeHoursAgo,
              ),
            ],
          ),
        ],
      );
      final controller = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      addTearDown(controller.dispose);
      await mountAppShell(tester, roomController: controller, frames: 15);

      expect(find.text('clock-check'), findsOneWidget);
      expect(find.text('3h'), findsOneWidget);
    },
  );

  group('Inbox -> TUI return flow and back tooltip', () {
    testWidgets(
      'stays on Inbox Unread when unread remain, updates back tooltip live, and redirects to Room Nodes when no agents remain',
      (tester) async {
        final store = MemoryKvStore();
        final inboxRepo = KvInboxRepository(store);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 'p-done-1',
                    title: 'build-one',
                    status: AgentStatus(state: AgentState.done),
                    since: '2026-12-05T11:50:00Z',
                  ),
                  RoomAgent(
                    tab: 'p-done-2',
                    title: 'build-two',
                    status: AgentStatus(state: AgentState.done),
                    since: '2026-12-05T11:55:00Z',
                  ),
                ],
              ),
            ],
          ),
        );
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          client,
        );
        addTearDown(controller.dispose);

        await tester.pumpWidget(
          buildShell(controller: controller, inboxRepo: inboxRepo),
        );
        await settle(tester);

        // Tap first of two unread items -> 1 unread remains, so back tooltip is 'Inbox'.
        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done-1')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byTooltip('Inbox'), findsOneWidget);

        // Pop back -> stays on Inbox (Unread) with p-done-2 still visible.
        await tester.tap(find.byTooltip('Inbox'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(find.byType(TerminalPage), findsNothing);
        expect(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done-2')),
          findsOneWidget,
        );

        // Tap the second (final) unread item -> 0 unread remain, tooltip is 'Room'.
        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done-2')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byTooltip('Room'), findsOneWidget);

        // While in Terminal, all agents exit on the node.
        controller.applyWatchedRoom(
          const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(name: 'workstation-a', status: NodeStatus.online),
            ],
          ),
        );
        await settle(tester);

        // Pop back -> redirects to Room > Nodes (not Agents) since no agents exist.
        await tester.tap(find.byTooltip('Room'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.byKey(const ValueKey('room-header')), findsOneWidget);
        expect(find.text('workstation-a'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-empty-agents-card')),
          findsNothing,
        );
      },
    );

    testWidgets(
      'live blocked back tooltip updates from Inbox to Room when resolved in Terminal, and Room -> TUI -> pop preserves section',
      (tester) async {
        final store = MemoryKvStore();
        final inboxRepo = KvInboxRepository(store);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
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
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          client,
        );
        addTearDown(controller.dispose);

        await tester.pumpWidget(
          buildShell(controller: controller, inboxRepo: inboxRepo),
        );
        await settle(tester);

        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-blk')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        // Live blocked stays in Unread -> back tooltip is 'Inbox'.
        expect(find.byTooltip('Inbox'), findsOneWidget);

        // Watcher delivers working while still in Terminal -> badge drops to 0,
        // tooltip dynamically flips to 'Room'.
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
        await settle(tester);
        expect(find.byTooltip('Room'), findsOneWidget);

        // Pop back -> lands on Room > Agents.
        await tester.tap(find.byTooltip('Room'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.byKey(const ValueKey('room-header')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-agent-row:workstation-a:p-blk')),
          findsOneWidget,
        );

        // Opening Terminal from Room > Agents and popping preserves Room > Agents.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:p-blk')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byTooltip('Room'), findsOneWidget);
        await tester.tap(find.byTooltip('Room'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(
          find.byKey(const ValueKey('room-agent-row:workstation-a:p-blk')),
          findsOneWidget,
        );

        // Switching to a different room resets RoomSection back to Nodes.
        controller.applyWatchedRoom(
          const RoomInfo(
            room: 'cd34',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-b',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 'p-new',
                    title: 'fresh-agent',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        await settle(tester);
        expect(find.text('workstation-b'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-agent-row:workstation-b:p-new')),
          findsNothing,
        );
      },
    );

    testWidgets(
      'tunn://inbox deep link while in Terminal opened from empty Inbox Unread lands on Inbox Unread without redirecting to Room',
      (tester) async {
        final store = MemoryKvStore();
        final inboxRepo = KvInboxRepository(store);
        final client = FakeRoomClient(
          info: const RoomInfo(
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
                    tab: 'p-work',
                    title: 'running-tests',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          client,
        );
        addTearDown(controller.dispose);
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
            inboxRepo: inboxRepo,
            liveActivityController: liveActivity,
          ),
        );
        await settle(tester);

        // Open sole done item from Inbox (Unread) -> badgeCount is now 0.
        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);

        // Explicit tunn://inbox deep link pops Terminal and stays on Inbox (Unread).
        pushService.deepLinkController.add(tunnInboxDeepLink);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('All caught up'), findsOneWidget);
        expect(find.byKey(const ValueKey('inbox-filter-bar')), findsOneWidget);
      },
    );
  });
}
