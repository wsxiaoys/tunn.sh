import 'dart:async';

import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/room/data/inbox_ack_repository.dart';
import 'package:conduit/features/room/domain/inbox_ack_repository.dart';
import 'package:conduit/features/room/domain/room_watch_source.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/app/app_shell.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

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
    required InboxAckRepository ackRepo,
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
        inboxAckRepository: ackRepo,
        roomWatch: roomWatch,
        clock: () => DateTime.utc(2026, 12, 5, 12, 0, 0),
      ),
    );
  }

  testWidgets(
    'switches between Inbox, Room, and Browser tabs, shows exact badge count, and keeps a single watch stream alive',
    (tester) async {
      tester.view.physicalSize = const Size(800, 1400);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final ackRepo = KvInboxAckRepository(MemoryKvStore());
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
          ackRepo: ackRepo,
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
    'tapping done auto-acks, hides badge at zero, persists ack, and Inbox Zero hint switches to Room',
    (tester) async {
      final store = MemoryKvStore();
      final ackRepo = KvInboxAckRepository(store);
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
        await buildShell(controller: controller, ackRepo: ackRepo),
      );
      await settle(tester);

      // Badge starts at 1.
      final badgeFinder = find.byKey(const ValueKey('nav-inbox-badge'));
      expect(
        find.descendant(of: badgeFinder, matching: find.text('1')),
        findsOneWidget,
      );

      // Tap done row -> opens Terminal and auto-acks.
      await tester.tap(find.byKey(const ValueKey('inbox-item:laptop:p-done')));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);

      // Pop back to Inbox -> item is gone, badge hidden, Inbox Zero visible.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(find.byType(TerminalPage), findsNothing);
      expect(find.text('All clear'), findsOneWidget);
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isFalse,
      );

      // Persisted to local storage.
      expect(await ackRepo.load('ab12'), {
        'laptop:p-done': '2026-12-05T11:55:00Z',
      });

      // Tapping Inbox Zero hint switches to Room tab.
      await tester.tap(find.byKey(const ValueKey('inbox-zero-room-hint')));
      await settle(tester);
      expect(find.byKey(const ValueKey('room-header')), findsOneWidget);

      // When agent moves back to working, GC prunes the stale ack on ready update.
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
      expect(await ackRepo.load('ab12'), isEmpty);
    },
  );
}
