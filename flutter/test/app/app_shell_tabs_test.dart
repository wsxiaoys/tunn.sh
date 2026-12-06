import 'dart:async';

import 'package:conduit/app/app_shell.dart';
import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/room/data/inbox_repository.dart';
import 'package:conduit/features/room/domain/inbox.dart';
import 'package:conduit/features/room/domain/inbox_repository.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/domain/room_watch_source.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../support/test_doubles.dart';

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

void main() {
  Future<void> settle(WidgetTester tester) async {
    for (var i = 0; i < 15; i++) {
      await tester.pump(const Duration(milliseconds: 20));
    }
  }

  Future<Widget> buildShell({
    required RoomController controller,
    required InboxRepository inboxRepo,
    RoomWatchSource? roomWatch,
  }) async {
    final workspace = TerminalWorkspaceController(
      NoNetworkTerminalRepository(),
    );
    addTearDown(workspace.dispose);
    final lockController = AppLockController(AlwaysAuthenticates());
    await lockController.unlock();
    return MaterialApp(
      home: AppShell(
        roomController: controller,
        terminalRepository: NoNetworkTerminalRepository(),
        workspaceController: workspace,
        themeController: ThemeController(InMemoryThemePreferences()),
        lockController: lockController,
        sftpRepository: NoNetworkSftpRepository(),
        browserStorage: BrowserStorageRepository(MemoryKvStore()),
        inboxRepository: inboxRepo,
        roomWatch: roomWatch,
        clock: () => DateTime.utc(2026, 12, 5, 12),
      ),
    );
  }

  testWidgets(
    'switches between Inbox, Room, and Browser tabs, shows exact badge count, and keeps a single watch stream alive',
    (tester) async {
      tester.view.physicalSize = const Size(800, 1400);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final inboxRepo = KvInboxRepository(MemoryKvStore());
      final watchSource = _FakeRoomWatchSource();
      final client = FakeRoomClient(
        info: const RoomInfo(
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
        await buildShell(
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
      expect(find.byKey(const ValueKey('inbox-item:laptop:p-blk')), findsOneWidget);
      expect(find.byKey(const ValueKey('inbox-item:laptop:p-done')), findsOneWidget);
      expect(watchSource.handles, hasLength(1));
      expect(watchSource.handles.single.stopCount, 0);

      // Switch to Room tab: watch stream is NOT restarted or stopped.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settle(tester);
      expect(find.byKey(const ValueKey('room-header')), findsOneWidget);
      expect(find.byKey(const ValueKey('room-agent-row:laptop:p-work')), findsOneWidget);
      expect(watchSource.handles, hasLength(1));
      expect(watchSource.handles.single.stopCount, 0);

      // Switch to Browser tab: BrowserHubPage shows address input + live nodes,
      // and the watch stream is still NOT restarted or stopped.
      await tester.tap(find.byKey(const ValueKey('nav-tab-browser')));
      await settle(tester);
      expect(
        find.byKey(const ValueKey('browser-hub-address-input')),
        findsOneWidget,
      );
      expect(find.byKey(const ValueKey('node-trailing-laptop')), findsOneWidget);
      expect(watchSource.handles, hasLength(1));
      expect(watchSource.handles.single.stopCount, 0);

      // Switch back to Inbox tab.
      await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
      await settle(tester);
      expect(find.byKey(const ValueKey('inbox-item:laptop:p-done')), findsOneWidget);
      expect(watchSource.handles, hasLength(1));
    },
  );

  testWidgets(
    'tapping done marks read, hides badge at zero, persists read status, keeps resolved reminder in Inbox, and Unread empty hint switches to Room',
    (tester) async {
      final store = MemoryKvStore();
      final inboxRepo = KvInboxRepository(store);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'laptop',
              online: true,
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
        await buildShell(controller: controller, inboxRepo: inboxRepo),
      );
      await settle(tester);

      // Badge starts at 1.
      final badgeFinder = find.byKey(const ValueKey('nav-inbox-badge'));
      expect(
        find.descendant(of: badgeFinder, matching: find.text('1')),
        findsOneWidget,
      );

      // Tap done row -> opens Terminal and marks entry read.
      await tester.tap(find.byKey(const ValueKey('inbox-item:laptop:p-done')));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);

      // Pop back to Inbox -> item remains in Inbox as read, badge hidden.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(find.byType(TerminalPage), findsNothing);
      expect(
        find.byKey(const ValueKey('inbox-item:laptop:p-done')),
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

      // Switching to Unread filter shows empty state with Room hint.
      await tester.tap(find.byKey(const ValueKey('inbox-filter-unread')));
      await settle(tester);
      expect(find.text('All caught up'), findsOneWidget);

      // Tapping empty state hint switches to Room tab.
      await tester.tap(find.byKey(const ValueKey('inbox-zero-room-hint')));
      await settle(tester);
      expect(find.byKey(const ValueKey('room-header')), findsOneWidget);

      // When agent moves back to working, entry stays persisted with resolvedAt stamped.
      controller.applyWatchedRoom(
        const RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'laptop',
              online: true,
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
                online: true,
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
                online: true,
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

      final appA = await buildShell(
        controller: controllerA,
        inboxRepo: inboxRepo,
      );
      await tester.pumpWidget(appA);
      await settle(tester);
      expect(find.text('alpha-task'), findsOneWidget);

      final appB = await buildShell(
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
}
