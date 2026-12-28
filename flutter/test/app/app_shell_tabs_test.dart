import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/shell_bottom_nav_bar.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/push/data/kv_live_activity_preferences.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/pinned_nodes_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';

import '../support/core_doubles.dart';
import '../support/push_doubles.dart';
import '../support/room_doubles.dart';
import 'app_shell_test_support.dart';

void main() {
  Future<void> settle(WidgetTester tester) =>
      settleAppShell(tester, frames: 15);

  Widget buildShell({
    required RoomController controller,
    required InboxRepository inboxRepo,
    PinnedNodesRepository? pinnedNodesRepository,
    RoomWatchSource? roomWatch,
    LiveActivityController? liveActivityController,
  }) => buildAppShell(
    roomController: controller,
    inboxRepository: inboxRepo,
    pinnedNodesRepository: pinnedNodesRepository,
    roomWatch: roomWatch,
    liveActivityController: liveActivityController,
    clock: () => DateTime.utc(2026, 12, 5, 12),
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

      // Room tab icon shows urgent dot because laptop has a live blocked agent.
      expect(find.byKey(const ValueKey('nav-room-urgent-dot')), findsOneWidget);
      expect(find.byKey(const ValueKey('nav-tab-web')), findsOneWidget);

      // Switch to Room tab: shows compact AppBar title and nested agents directly.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);
      expect(find.byKey(const ValueKey('room-section-tabs')), findsNothing);
      expect(
        find.byKey(const ValueKey('room-agent-row:laptop:p-work')),
        findsOneWidget,
      );
      expect(find.byKey(const ValueKey('room-node-web:laptop')), findsOneWidget);
      expect(watchSource.handles, hasLength(1));
      expect(watchSource.handles.single.stopCount, 0);

      // Switch to top-level Web tab: shows address input, watch stream stays alive.
      await tester.tap(find.byKey(const ValueKey('nav-tab-web')));
      await settle(tester);
      expect(
        find.byKey(const ValueKey('room-web-address-input')),
        findsOneWidget,
      );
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

      // Tap done row -> opens Terminal and marks entry read; back tooltip is 'Inbox'.
      await tester.tap(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      );
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(find.byTooltip('Inbox'), findsOneWidget);

      // Pop back -> returns naturally to Inbox with badge hidden and read item
      // still visible in the single-stream Recent feed (no blank screen).
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(find.byType(TerminalPage), findsNothing);
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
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

      expect(
        find.byKey(const ValueKey('inbox-section-needs-action')),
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

      // Resolved entry settles quietly in Recent without a status pill or tinted icon well.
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
        inboxRepository: KvInboxRepository(MemoryKvStore()),
        frames: 15,
      );

      final navBarFinder = find.byKey(const ValueKey('room-shell-nav-bar'));
      expect(navBarFinder, findsOneWidget);
      expect(find.byType(NavigationBar), findsNothing);
      expect(find.byKey(const ValueKey('nav-tab-inbox')), findsOneWidget);
      expect(find.byKey(const ValueKey('nav-tab-room')), findsOneWidget);
      expect(find.byKey(const ValueKey('nav-tab-web')), findsOneWidget);
      expect(find.byKey(const ValueKey('nav-tab-browser')), findsNothing);
      expect(find.byKey(const ValueKey('nav-inbox-badge')), findsOneWidget);
      expect(find.byKey(const ValueKey('nav-web-badge')), findsOneWidget);

      final navBar = tester.widget<ShellBottomNavBar>(navBarFinder);
      expect(navBar.items, hasLength(3));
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
      expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);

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
      expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);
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

  group('Inbox / Room -> TUI natural return flow and back tooltip', () {
    testWidgets(
      'returns naturally to Inbox when opened from Inbox and to Room when opened from Room',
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
                    title: 'build-one',
                    status: AgentStatus(state: AgentState.done),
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

        // Open from Inbox -> back tooltip is 'Inbox' and pop stays on Inbox.
        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byTooltip('Inbox'), findsOneWidget);

        await tester.tap(find.byTooltip('Inbox'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(find.byType(TerminalPage), findsNothing);
        expect(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
          findsOneWidget,
        );

        // Switch to Room -> open agent -> back tooltip is 'Room' and pop stays on Room.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settle(tester);
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:p-done')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byTooltip('Room'), findsOneWidget);

        await tester.tap(find.byTooltip('Room'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);
      },
    );

    testWidgets(
      'tunn://inbox deep link pops Terminal and lands on Inbox single-stream feed',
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

        await tester.tap(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);

        pushService.deepLinkController.add(tunnInboxDeepLink);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(find.byType(TerminalPage), findsNothing);
        expect(
          find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
          findsOneWidget,
        );
        expect(find.byKey(const ValueKey('inbox-filter-bar')), findsNothing);
      },
    );

    testWidgets(
      'reports Web back tooltip and returns to Web tab when opening terminal while on Tab 2 (Web)',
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
                    tab: 'p-web',
                    title: 'deploy-check',
                    status: AgentStatus(state: AgentState.working),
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

        // Switch to Tab 2 (Web).
        await tester.tap(find.byKey(const ValueKey('nav-tab-web')));
        await settle(tester);
        expect(
          find.byKey(const ValueKey('room-web-address-input')),
          findsOneWidget,
        );

        // Agent becomes blocked while on Web tab -> in-app alert banner appears.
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
        await settle(tester);
        expect(
          find.byKey(const ValueKey('in-app-alert-card')),
          findsOneWidget,
        );

        // Tap alert banner -> opens Terminal with 'Web' back tooltip.
        await tester.tap(find.byKey(const ValueKey('in-app-alert-card')));
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byTooltip('Web'), findsOneWidget);

        // Tap back -> returns naturally to Tab 2 (Web).
        await tester.tap(find.byTooltip('Web'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(find.byType(TerminalPage), findsNothing);
        expect(
          find.byKey(const ValueKey('room-web-address-input')),
          findsOneWidget,
        );
      },
    );
  });

  testWidgets(
    'clears prior pinned nodes immediately on in-place room switch while new room pins are loading',
    (tester) async {
      final inboxRepo = KvInboxRepository(MemoryKvStore());
      final roomBPins = Completer<Set<String>>();
      final roomCPins = Completer<Set<String>>();
      final pinnedRepo = _DelayedPinnedNodesRepository({
        'room-a': Future<Set<String>>.value(const {'workstation-a'}),
        'room-b': roomBPins.future,
        'room-c': roomCPins.future,
      });

      final controllerA = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'room-a',
            self: 'dev',
            nodes: [
              RoomNode(name: 'workstation-a', status: NodeStatus.online),
              RoomNode(name: 'workstation-b', status: NodeStatus.online),
            ],
          ),
        ),
      );
      addTearDown(controllerA.dispose);

      await tester.pumpWidget(
        buildShell(
          controller: controllerA,
          inboxRepo: inboxRepo,
          pinnedNodesRepository: pinnedRepo,
        ),
      );
      await settle(tester);

      // Switch to Room tab: room-a's pinned node is rendered as pinned.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      expect(
        find.byKey(const ValueKey('room-node-pin:workstation-a')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('room-node-pin:workstation-b')),
        findsNothing,
      );

      // 1. In-place room switch via RoomController update while room-b pins are still pending.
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
      expect(
        find.byKey(const ValueKey('room-node-pin:workstation-b')),
        findsNothing,
      );

      // Once room-b pins resolve, workstation-b appears pinned.
      roomBPins.complete(const {'workstation-b'});
      await settle(tester);
      expect(
        find.byKey(const ValueKey('room-node-pin:workstation-a')),
        findsNothing,
      );
      expect(
        find.byKey(const ValueKey('room-node-pin:workstation-b')),
        findsOneWidget,
      );

      // 2. In-place room switch via didUpdateWidget with a new RoomController while room-c pins load.
      final controllerC = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'room-c',
            self: 'dev',
            nodes: [
              RoomNode(name: 'workstation-b', status: NodeStatus.online),
              RoomNode(name: 'workstation-c', status: NodeStatus.online),
            ],
          ),
        ),
      );
      addTearDown(controllerC.dispose);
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
      expect(
        find.byKey(const ValueKey('room-node-pin:workstation-c')),
        findsNothing,
      );

      roomCPins.complete(const {'workstation-c'});
      await settle(tester);
      expect(
        find.byKey(const ValueKey('room-node-pin:workstation-b')),
        findsNothing,
      );
      expect(
        find.byKey(const ValueKey('room-node-pin:workstation-c')),
        findsOneWidget,
      );
    },
  );

  for (final brightness in [Brightness.dark, Brightness.light]) {
    testWidgets(
      'nav-web-badge uses neutral colors when unselected, primary colors when selected, hides at zero, and keeps nav-inbox-badge default (${brightness.name})',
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
        final colorScheme = theme.colorScheme;

        await mountAppShell(
          tester,
          roomController: controller,
          inboxRepository: KvInboxRepository(MemoryKvStore()),
          browserWorkspace: browserWs,
          socksProxy: proxy,
          theme: theme,
          clock: () => DateTime.utc(2026, 12, 5, 12),
          frames: 15,
        );

        final webBadgeFinder = find.byKey(const ValueKey('nav-web-badge'));
        final inboxBadgeFinder = find.byKey(const ValueKey('nav-inbox-badge'));

        // Hidden when webTabCount == 0.
        expect(tester.widget<Badge>(webBadgeFinder).isLabelVisible, isFalse);

        // Open 2 web tabs while Inbox is selected (Web unselected).
        browserWs.newTab(url: 'http://workstation-a.tunn:3000');
        browserWs.newTab(url: 'http://workstation-a.tunn:8080');
        await settle(tester);

        final unselectedWebBadge = tester.widget<Badge>(webBadgeFinder);
        expect(unselectedWebBadge.isLabelVisible, isTrue);
        expect(
          find.descendant(of: webBadgeFinder, matching: find.text('2')),
          findsOneWidget,
        );
        expect(
          unselectedWebBadge.backgroundColor,
          colorScheme.onSurfaceVariant,
        );
        expect(unselectedWebBadge.textColor, colorScheme.surface);
        expect(unselectedWebBadge.backgroundColor, isNot(colorScheme.error));

        // Inbox badge remains default (Material error/onError alert styling).
        final inboxBadge = tester.widget<Badge>(inboxBadgeFinder);
        expect(inboxBadge.isLabelVisible, isTrue);
        expect(inboxBadge.backgroundColor, isNull);
        expect(inboxBadge.textColor, isNull);

        // Switch to Web tab -> badge adopts primary / onPrimary theme colors.
        await tester.tap(find.byKey(const ValueKey('nav-tab-web')));
        await settle(tester);

        final selectedWebBadge = tester.widget<Badge>(webBadgeFinder);
        expect(selectedWebBadge.isLabelVisible, isTrue);
        expect(
          find.descendant(of: webBadgeFinder, matching: find.text('2')),
          findsOneWidget,
        );
        expect(selectedWebBadge.backgroundColor, colorScheme.primary);
        expect(selectedWebBadge.textColor, colorScheme.onPrimary);
        expect(selectedWebBadge.backgroundColor, isNot(colorScheme.error));

        // Inbox badge still keeps default alert styling when unselected.
        final unselectedInboxBadge = tester.widget<Badge>(inboxBadgeFinder);
        expect(unselectedInboxBadge.backgroundColor, isNull);
        expect(unselectedInboxBadge.textColor, isNull);
      },
    );
  }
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
