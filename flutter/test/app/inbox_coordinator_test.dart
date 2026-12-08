import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/inbox_coordinator.dart';
import 'package:tunn_app/core/domain/alert_id.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/domain/push_service.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../features/push/push_controller_test.dart';
import '../support/test_doubles.dart';

class _AuxTerminalSession extends FakeTerminalSession implements SshSessionAux {
  _AuxTerminalSession(this.state);

  TermState state;

  @override
  Future<TermState?> fetchState() async => state;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async => state;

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

class _SingleSessionTerminalRepo implements SshTerminalRepository {
  _SingleSessionTerminalRepo(this.session);

  final FakeTerminalSession session;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) async => session;
}

class _DelayedInboxRepository implements InboxRepository {
  final Completer<List<InboxEntry>> loadCompleter =
      Completer<List<InboxEntry>>();
  final List<List<InboxEntry>> saved = [];
  final List<Completer<void>> saveGates = [];
  int activeSaves = 0;
  int maxConcurrentSaves = 0;

  @override
  Future<List<InboxEntry>> load(String roomId) => loadCompleter.future;

  @override
  Future<void> save(String roomId, List<InboxEntry> entries) async {
    activeSaves += 1;
    if (activeSaves > maxConcurrentSaves) {
      maxConcurrentSaves = activeSaves;
    }
    try {
      if (saveGates.isNotEmpty) {
        await saveGates.removeAt(0).future;
      }
      saved.add(List<InboxEntry>.from(entries));
    } finally {
      activeSaves -= 1;
    }
  }
}

class _GatedPushService extends FakePushService {
  _GatedPushService({super.deliveredAlerts});

  Completer<void>? drainGate;
  final List<List<DeliveredPushAlert>> drainBatches = [];

  @override
  Future<List<DeliveredPushAlert>> drainDeliveredAlerts() async {
    final gate = drainGate;
    if (gate != null) {
      drainGate = null;
      await gate.future;
    }
    if (drainBatches.isNotEmpty) {
      drainDeliveredAlertsCalls += 1;
      return drainBatches.removeAt(0);
    }
    return super.drainDeliveredAlerts();
  }
}

class _NoopPushRelayClient implements PushRelayClient {
  @override
  Future<void> registerToken({
    required RelayConfig relay,
    required RoomIdentity identity,
    String platform = 'ios',
    required String env,
    required String token,
  }) async {}

  @override
  Future<void> unregister({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {}

  @override
  Future<void> registerLiveActivity({
    required RoomIdentity identity,
    required RelayConfig relay,
    required bool enabled,
    String? platform,
    String? env,
    String? startToken,
    String? updateToken,
    bool clearUpdateToken = false,
  }) async {}
}

void main() {
  final baseNow = DateTime.utc(2026, 12, 6, 12);

  group('InboxCoordinator', () {
    test('loads persisted entries, reconciles with room, supports manual actions, and clears on needsSetup', () async {
      final kv = MemoryKvStore();
      final repo = KvInboxRepository(kv);
      final persistedDone = InboxEntry(
        id: 'workstation-a:tab-old:done:2026-12-06T11:30:00Z',
        nodeName: 'workstation-a',
        tab: 'tab-old',
        alertState: AgentState.done,
        title: 'Old build',
        since: '2026-12-06T11:30:00Z',
        receivedAt: DateTime.utc(2026, 12, 6, 11, 30),
        status: InboxItemStatus.read,
        readAt: DateTime.utc(2026, 12, 6, 11, 35),
      );
      await repo.save('room-1', [persistedDone]);

      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-blk',
                title: 'Approve tool',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
                since: '2026-12-06T11:55:00Z',
              ),
              RoomAgent(
                tab: 'tab-err',
                title: 'Tests failed',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-06T11:58:00Z',
              ),
            ],
          ),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final now = baseNow;
      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: repo,
        clock: () => now,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      expect(coordinator.entries, hasLength(3));
      expect(coordinator.badgeCount, 2);

      // tab-old was no longer live -> resolvedAt stamped.
      final oldEntry = coordinator.entries.firstWhere(
        (e) => e.tab == 'tab-old',
      );
      expect(oldEntry.resolvedAt, baseNow);

      // Manual markRead / markUnread / markAllRead / markOpened / markTabRead.
      final proj = coordinator.project(room);
      final blkItem = proj.allItems.firstWhere((i) => i.entry.tab == 'tab-blk');
      final errItem = proj.allItems.firstWhere((i) => i.entry.tab == 'tab-err');
      final oldItem = proj.allItems.firstWhere((i) => i.entry.tab == 'tab-old');

      // markRead refuses live blocked (!item.canMarkRead).
      coordinator.markRead(blkItem);
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-blk').status,
        InboxItemStatus.unread,
      );

      // markAllRead skips live blocked and marks tab-err read.
      coordinator.markAllRead();
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-blk').status,
        InboxItemStatus.unread,
      );
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-err').status,
        InboxItemStatus.read,
      );
      expect(coordinator.badgeCount, 1);

      // markUnread restores tab-old and tab-err to unread.
      coordinator.markUnread(oldItem);
      coordinator.markUnread(errItem);
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-old').status,
        InboxItemStatus.unread,
      );
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-err').status,
        InboxItemStatus.unread,
      );
      expect(coordinator.badgeCount, 3);

      // markTabRead marks only the specified (nodeName, tab).
      coordinator.markTabRead(nodeName: 'workstation-a', tab: 'tab-err');
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-err').status,
        InboxItemStatus.read,
      );
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-old').status,
        InboxItemStatus.unread,
      );

      // markOpened marks live blocked as read, yet it stays in Unread & badge
      // until resolved.
      coordinator.markOpened(blkItem);
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-blk').status,
        InboxItemStatus.read,
      );
      expect(
        coordinator.project(room).unreadItems.any((i) => i.entry.tab == 'tab-blk'),
        isTrue,
      );

      // When watcher moves tab-blk to working, it auto-clears from Unread.
      roomController.applyWatchedRoom(
        const RoomInfo(
          room: 'room-1',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'workstation-a',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'tab-blk',
                  title: 'Approve tool',
                  status: AgentStatus(state: AgentState.working),
                  since: '2026-12-06T12:01:00Z',
                ),
                RoomAgent(
                  tab: 'tab-err',
                  title: 'Tests failed',
                  status: AgentStatus(state: AgentState.error),
                  since: '2026-12-06T11:58:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      coordinator.sync();
      expect(
        coordinator
            .project(roomController.room!)
            .unreadItems
            .map((i) => i.entry.tab)
            .toList(),
        ['tab-old'],
      );
      expect(coordinator.badgeCount, 1);

      // Disconnect -> needsSetup clears in-memory entries.
      await roomController.disconnect();
      coordinator.sync();
      expect(coordinator.entries, isEmpty);
      expect(coordinator.badgeCount, 0);
    });

    test('drains delivered push alerts and deduplicates against live entries', () async {
      final kv = MemoryKvStore();
      final repo = KvInboxRepository(kv);
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-live',
                title: 'Live blocker',
                status: AgentStatus(state: AgentState.blocked),
                since: '2026-12-06T11:50:00Z',
              ),
              RoomAgent(
                tab: 'tab-bg',
                title: 'Recovered worker',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-06T11:59:00Z',
              ),
            ],
          ),
          RoomNode(name: 'workstation-b', online: false),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final pushService = FakePushService(
        deliveredAlerts: [
          // Duplicate of live tab-live
          DeliveredPushAlert(
            id: 'env-dup',
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-live',
            state: 'blocked',
            since: '2026-12-06T11:50:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11, 50, 2),
          ),
          // Background alert whose agent already recovered to working on online node
          DeliveredPushAlert(
            id: 'env-bg',
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-bg',
            state: 'error',
            title: 'Recovered worker',
            msg: 'Build failed',
            since: '2026-12-06T11:45:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11, 45, 2),
          ),
          // Background alert on an offline node stays unread
          DeliveredPushAlert(
            id: 'env-offline',
            room: 'room-1',
            node: 'workstation-b',
            tab: 'tab-off',
            state: 'error',
            title: 'Offline worker',
            msg: 'Timed out',
            since: '2026-12-06T11:46:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11, 46, 2),
          ),
        ],
      );
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: repo,
        pushController: pushController,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);
      await Future<void>.delayed(Duration.zero);

      expect(pushService.drainDeliveredAlertsCalls, 1);
      expect(coordinator.entries, hasLength(3));
      final bg = coordinator.entries.firstWhere((e) => e.tab == 'tab-bg');
      expect(bg.status, InboxItemStatus.read);
      expect(bg.readAt, baseNow);
      expect(bg.resolvedAt, baseNow);
      final off = coordinator.entries.firstWhere((e) => e.tab == 'tab-off');
      expect(off.status, InboxItemStatus.unread);
      expect(off.resolvedAt, isNull);
      expect(coordinator.badgeCount, 2);
      expect(await repo.load('room-1'), hasLength(3));
    });

    test('drainDeliveredAlerts auto-marks drained alerts read when terminal is actively viewing that tab', () async {
      final kv = MemoryKvStore();
      final repo = KvInboxRepository(kv);
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: false,
          ),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();

      final auxSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'tab-viewed', title: 'Viewed tab', active: true),
            TerminalTab(id: 'tab-other', title: 'Other tab'),
          ],
        ),
      );
      final workspace = TerminalWorkspaceController(
        _SingleSessionTerminalRepo(auxSession),
      );
      addTearDown(workspace.dispose);
      final session = workspace.open(roomController.hostFor(room.nodes.single));
      await session.connect();
      await Future<void>.delayed(Duration.zero);

      final pushService = FakePushService(
        deliveredAlerts: [
          DeliveredPushAlert(
            id: 'env-viewed',
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-viewed',
            state: 'done',
            title: 'Viewed tab',
            since: '2026-12-06T11:50:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11, 50, 2),
          ),
          DeliveredPushAlert(
            id: 'env-other',
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-other',
            state: 'error',
            title: 'Other tab',
            since: '2026-12-06T11:51:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11, 51, 2),
          ),
        ],
      );
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => true,
        repository: repo,
        pushController: pushController,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);
      await Future<void>.delayed(Duration.zero);

      expect(coordinator.entries, hasLength(2));
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-viewed').status,
        InboxItemStatus.read,
      );
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-other').status,
        InboxItemStatus.unread,
      );
      expect(coordinator.badgeCount, 1);
    });

    test('drainDeliveredAlerts while actively viewing a tab notifies once (no transient unread flash) and saves once', () async {
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: false,
          ),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();

      final auxSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'tab-viewed', title: 'Viewed tab', active: true),
          ],
        ),
      );
      final workspace = TerminalWorkspaceController(
        _SingleSessionTerminalRepo(auxSession),
      );
      addTearDown(workspace.dispose);
      final session = workspace.open(roomController.hostFor(room.nodes.single));
      await session.connect();
      await Future<void>.delayed(Duration.zero);

      final delayedRepo = _DelayedInboxRepository();
      final drainGate = Completer<void>();
      final pushService = _GatedPushService(
        deliveredAlerts: [
          DeliveredPushAlert(
            id: 'env-viewed',
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-viewed',
            state: 'done',
            title: 'Viewed tab',
            since: '2026-12-06T11:50:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11, 50, 2),
          ),
        ],
      )..drainGate = drainGate;
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => true,
        repository: delayedRepo,
        pushController: pushController,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      delayedRepo.loadCompleter.complete(const <InboxEntry>[]);
      await Future<void>.delayed(Duration.zero);

      var notificationsDuringDrain = 0;
      var observedBadgeDuringDrain = 0;
      coordinator.addListener(() {
        notificationsDuringDrain += 1;
        if (coordinator.badgeCount > observedBadgeDuringDrain) {
          observedBadgeDuringDrain = coordinator.badgeCount;
        }
      });
      final savesBeforeDrain = delayedRepo.saved.length;

      // Release drain while viewing tab-viewed.
      drainGate.complete();
      await Future<void>.delayed(Duration.zero);
      await Future<void>.delayed(Duration.zero);
      await Future<void>.delayed(Duration.zero);

      expect(notificationsDuringDrain, 1);
      expect(observedBadgeDuringDrain, 0);
      expect(delayedRepo.saved.length - savesBeforeDrain, 1);
      expect(coordinator.entries.single.status, InboxItemStatus.read);
    });

    test('markTabRead before _load completes (cold-launch push tap) marks persisted, live, and drained alerts read without transient unread flash', () async {
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-tapped',
                title: 'Live tapped',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-06T11:55:00Z',
              ),
            ],
          ),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final delayedRepo = _DelayedInboxRepository();
      final drainGate = Completer<void>();
      final pushService = _GatedPushService(
        deliveredAlerts: [
          DeliveredPushAlert(
            id: 'env-tapped-older',
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-tapped',
            state: 'error',
            title: 'Recovered error',
            since: '2026-12-06T11:40:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11, 40, 2),
          ),
        ],
      )..drainGate = drainGate;
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      var clockNow = baseNow;
      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: delayedRepo,
        pushController: pushController,
        clock: () => clockNow,
      );
      addTearDown(coordinator.dispose);

      var maxObservedBadge = 0;
      var loadNotifications = 0;
      coordinator.addListener(() {
        loadNotifications += 1;
        if (coordinator.badgeCount > maxObservedBadge) {
          maxObservedBadge = coordinator.badgeCount;
        }
      });

      // Start load, then fire cold-launch push tap BEFORE _load completes.
      coordinator.sync();
      coordinator.markTabRead(nodeName: 'workstation-a', tab: 'tab-tapped');

      // Advance clock slightly to mirror real-world load latency.
      clockNow = baseNow.add(const Duration(milliseconds: 50));
      final persistedUnread = InboxEntry(
        id: 'workstation-a:tab-tapped:error:2026-12-06T11:30:00Z',
        nodeName: 'workstation-a',
        tab: 'tab-tapped',
        alertState: AgentState.error,
        since: '2026-12-06T11:30:00Z',
        receivedAt: DateTime.utc(2026, 12, 6, 11, 30),
        resolvedAt: DateTime.utc(2026, 12, 6, 11, 35),
      );
      delayedRepo.loadCompleter.complete([persistedUnread]);
      await Future<void>.delayed(Duration.zero);
      await Future<void>.delayed(Duration.zero);

      // Load notified once, saved once, and never flashed a non-zero badge.
      expect(loadNotifications, 1);
      expect(delayedRepo.saved, hasLength(1));
      expect(maxObservedBadge, 0);
      expect(
        coordinator.entries.every((e) => e.status == InboxItemStatus.read),
        isTrue,
      );

      // Now push drain finishes -> drained alert for tab-tapped is also marked
      // read atomically without flashing unread.
      drainGate.complete();
      await Future<void>.delayed(Duration.zero);
      await Future<void>.delayed(Duration.zero);
      await Future<void>.delayed(Duration.zero);

      expect(loadNotifications, 2);
      expect(delayedRepo.saved, hasLength(2));
      expect(maxObservedBadge, 0);
      expect(coordinator.entries, hasLength(3));
      expect(
        coordinator.entries.every((e) => e.status == InboxItemStatus.read),
        isTrue,
      );
    });

    test('markTabRead while drainDeliveredAlerts is in flight (warm-resume push tap) marks drained alert read in a single notification and save', () async {
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: false,
          ),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final delayedRepo = _DelayedInboxRepository();
      final pushService = _GatedPushService();
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: delayedRepo,
        pushController: pushController,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      // Initial load finishes with empty inbox and empty initial drain.
      coordinator.sync();
      delayedRepo.loadCompleter.complete(const <InboxEntry>[]);
      await Future<void>.delayed(Duration.zero);
      await Future<void>.delayed(Duration.zero);

      // Warm resume: enqueue a new background alert, start drain (gated), and
      // call markTabRead while drain is in flight.
      final warmDrainGate = Completer<void>();
      pushService.drainGate = warmDrainGate;
      pushService.queuedDeliveredAlerts = [
        DeliveredPushAlert(
          id: 'env-warm',
          room: 'room-1',
          node: 'workstation-a',
          tab: 'tab-warm',
          state: 'error',
          title: 'Recovered worker',
          since: '2026-12-06T11:55:00Z',
          receivedAt: DateTime.utc(2026, 12, 6, 11, 55, 2),
        ),
      ];

      var notifications = 0;
      var maxBadge = 0;
      coordinator.addListener(() {
        notifications += 1;
        if (coordinator.badgeCount > maxBadge) {
          maxBadge = coordinator.badgeCount;
        }
      });
      final savesBefore = delayedRepo.saved.length;

      final drainFuture = coordinator.drainDeliveredAlerts();
      coordinator.markTabRead(nodeName: 'workstation-a', tab: 'tab-warm');
      warmDrainGate.complete();
      await drainFuture;
      await Future<void>.delayed(Duration.zero);

      expect(notifications, 1);
      expect(maxBadge, 0);
      expect(delayedRepo.saved.length - savesBefore, 1);
      expect(coordinator.entries, hasLength(1));
      expect(coordinator.entries.single.status, InboxItemStatus.read);
    });

    test('serializes overlapping repository save calls in order', () async {
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-1',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-06T11:50:00Z',
              ),
              RoomAgent(
                tab: 'tab-2',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-06T11:51:00Z',
              ),
            ],
          ),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final delayedRepo = _DelayedInboxRepository();
      final firstSaveGate = Completer<void>();
      final secondSaveGate = Completer<void>();
      delayedRepo.saveGates.addAll([firstSaveGate, secondSaveGate]);

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: delayedRepo,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      delayedRepo.loadCompleter.complete(const <InboxEntry>[]);
      await Future<void>.delayed(Duration.zero);

      // Trigger a second write while the first save is still in flight.
      coordinator.markTabRead(nodeName: 'workstation-a', tab: 'tab-1');
      await Future<void>.delayed(Duration.zero);
      expect(delayedRepo.maxConcurrentSaves, 1);

      firstSaveGate.complete();
      await Future<void>.delayed(Duration.zero);
      expect(delayedRepo.maxConcurrentSaves, 1);
      expect(delayedRepo.saved, hasLength(1));

      secondSaveGate.complete();
      await Future<void>.delayed(Duration.zero);
      expect(delayedRepo.maxConcurrentSaves, 1);
      expect(delayedRepo.saved, hasLength(2));
      expect(
        delayedRepo.saved.last.firstWhere((e) => e.tab == 'tab-1').status,
        InboxItemStatus.read,
      );
    });

    test('markUnread after foreground markTabRead is NOT flipped back to read by a later push drain', () async {
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-1',
                title: 'Build done',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-06T11:50:00Z',
              ),
            ],
          ),
          RoomNode(name: 'workstation-b', online: false),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final pushService = _GatedPushService();
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        pushController: pushController,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      // Foreground markTabRead records pending read (since pushController != null)
      // and marks tab-1 read.
      coordinator.markTabRead(nodeName: 'workstation-a', tab: 'tab-1');
      expect(coordinator.entries.single.status, InboxItemStatus.read);

      // User manually marks tab-1 unread again.
      final item = coordinator.project(room).allItems.single;
      coordinator.markUnread(item);
      expect(coordinator.entries.single.status, InboxItemStatus.unread);

      // A later push drain with an unrelated alert must NOT flip tab-1 back to read.
      pushService.queuedDeliveredAlerts = [
        DeliveredPushAlert(
          id: 'env-other',
          room: 'room-1',
          node: 'workstation-b',
          tab: 'tab-2',
          state: 'error',
          title: 'Other error',
          since: '2026-12-06T11:55:00Z',
          receivedAt: baseNow.add(const Duration(seconds: 10)),
        ),
      ];
      await coordinator.drainDeliveredAlerts();

      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-1').status,
        InboxItemStatus.unread,
      );
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-2').status,
        InboxItemStatus.unread,
      );
    });

    test('foreground markTabRead at T1 does NOT swallow a brand-new push alert at device-local T1+5s even when remote host since lags at T1-1s', () async {
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: false,
          ),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final pushService = _GatedPushService();
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final t1 = baseNow;
      var clockNow = t1;
      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        pushController: pushController,
        clock: () => clockNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      // Foreground markTabRead at T1.
      coordinator.markTabRead(nodeName: 'workstation-a', tab: 'tab-skew');

      // Brand-new push alert arrives later at device-local T1 + 5s, while the
      // remote host clock lags so `since` is T1 - 1s.
      clockNow = t1.add(const Duration(seconds: 6));
      pushService.queuedDeliveredAlerts = [
        DeliveredPushAlert(
          id: 'env-new-skew',
          room: 'room-1',
          node: 'workstation-a',
          tab: 'tab-skew',
          state: 'error',
          title: 'Skew test',
          since: t1.subtract(const Duration(seconds: 1)).toIso8601String(),
          receivedAt: t1.add(const Duration(seconds: 5)),
        ),
      ];
      await coordinator.drainDeliveredAlerts();

      expect(coordinator.entries, hasLength(1));
      expect(coordinator.entries.single.status, InboxItemStatus.unread);
      expect(coordinator.badgeCount, 1);
    });

    test('concurrent drainDeliveredAlerts queues follow-up drain and preserves pending tab-read for alert2', () async {
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: false,
          ),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final pushService = _GatedPushService();
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        pushController: pushController,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      // Initial sync + empty drain.
      coordinator.sync();
      await Future<void>.delayed(Duration.zero);
      final callsBefore = pushService.drainDeliveredAlertsCalls;

      // Start Drain #1 (gated), returning alert1 for tab-1.
      final drain1Gate = Completer<void>();
      pushService.drainGate = drain1Gate;
      pushService.drainBatches.addAll([
        [
          DeliveredPushAlert(
            id: 'env-1',
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-1',
            state: 'done',
            title: 'Worker 1',
            since: '2026-12-06T11:55:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11, 55, 2),
          ),
        ],
        [
          DeliveredPushAlert(
            id: 'env-2',
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-2',
            state: 'error',
            title: 'Worker 2',
            since: '2026-12-06T11:56:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11, 56, 2),
          ),
        ],
      ]);

      final drain1Future = coordinator.drainDeliveredAlerts();

      // While Drain #1 is in flight, Drain #2 is requested alongside markTabRead
      // for tab-2 (which belongs to alert2 in Drain #2).
      unawaited(coordinator.drainDeliveredAlerts());
      coordinator.markTabRead(nodeName: 'workstation-a', tab: 'tab-2');

      // Release Drain #1 -> must run Drain #2 immediately and mark alert2 read.
      drain1Gate.complete();
      await drain1Future;

      expect(pushService.drainDeliveredAlertsCalls - callsBefore, 2);
      expect(coordinator.entries, hasLength(2));
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-1').status,
        InboxItemStatus.unread,
      );
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-2').status,
        InboxItemStatus.read,
      );
      expect(coordinator.badgeCount, 1);
    });

    test('maybeAutoReadViewedTab marks unread entries for active tab read only when terminal is actively viewed', () async {
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-done',
                title: 'Finished',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-06T11:50:00Z',
              ),
              RoomAgent(
                tab: 'tab-other',
                title: 'Other',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-06T11:51:00Z',
              ),
            ],
          ),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();

      final auxSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'tab-done', title: 'Finished', active: true),
            TerminalTab(id: 'tab-other', title: 'Other'),
          ],
        ),
      );
      final workspace = TerminalWorkspaceController(
        _SingleSessionTerminalRepo(auxSession),
      );
      addTearDown(workspace.dispose);
      final session = workspace.open(roomController.hostFor(room.nodes.single));
      await session.connect();
      await Future<void>.delayed(Duration.zero);

      var viewing = false;
      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => viewing,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      expect(coordinator.badgeCount, 2);

      // Not viewing -> stays unread.
      coordinator.maybeAutoReadViewedTab();
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-done').status,
        InboxItemStatus.unread,
      );

      // Actively viewing -> tab-done becomes read, tab-other stays unread.
      viewing = true;
      coordinator.maybeAutoReadViewedTab();
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-done').status,
        InboxItemStatus.read,
      );
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-other').status,
        InboxItemStatus.unread,
      );
    });

    test('in-flight load merges entries without losing earlier persisted items', () async {
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-1',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-06T11:50:00Z',
              ),
            ],
          ),
        ],
      );

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final delayedRepo = _DelayedInboxRepository();
      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: delayedRepo,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      final historical = InboxEntry(
        id: 'workstation-a:tab-0:error:2026-12-06T11:00:00Z',
        nodeName: 'workstation-a',
        tab: 'tab-0',
        alertState: AgentState.error,
        since: '2026-12-06T11:00:00Z',
        receivedAt: DateTime.utc(2026, 12, 6, 11),
      );
      delayedRepo.loadCompleter.complete([historical]);
      await Future<void>.delayed(Duration.zero);

      expect(coordinator.entries, hasLength(2));
      expect(coordinator.entries.any((e) => e.tab == 'tab-0'), isTrue);
      expect(coordinator.entries.any((e) => e.tab == 'tab-1'), isTrue);
      expect(delayedRepo.saved, isNotEmpty);
    });

    test('direct room switch clears previous room entries without leaking into the new room', () async {
      final kv = MemoryKvStore();
      final repo = KvInboxRepository(kv);

      const roomA = RoomInfo(
        room: 'room-a',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-a',
                title: 'Room A alert',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-06T11:50:00Z',
              ),
            ],
          ),
        ],
      );
      const roomB = RoomInfo(
        room: 'room-b',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-b',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-b',
                title: 'Room B alert',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-06T11:55:00Z',
              ),
            ],
          ),
        ],
      );

      final roomControllerA = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: roomA),
      );
      await roomControllerA.init();
      final roomControllerB = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: roomB),
      );
      await roomControllerB.init();

      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final coordinator = InboxCoordinator(
        roomController: roomControllerA,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: repo,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);
      expect(coordinator.entries.map((e) => e.tab), ['tab-a']);

      // Direct switch from room-a to room-b without going through needsSetup.
      coordinator.update(
        roomController: roomControllerB,
        workspaceController: workspace,
        repository: repo,
      );
      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      expect(coordinator.entries.map((e) => e.tab), ['tab-b']);
      expect(
        (await repo.load('room-b')).map((e) => e.tab),
        ['tab-b'],
      );
      expect(
        (await repo.load('room-a')).map((e) => e.tab),
        ['tab-a'],
      );
    });

    test('live onAlertDismiss marks matching unread entry read+resolved and persists', () async {
      final kv = MemoryKvStore();
      final repo = KvInboxRepository(kv);
      const sinceOld = '2026-12-06T11:50:00Z';
      const sinceNew = '2026-12-06T11:55:00Z';
      final oldAlertId = computeAlertEnvelopeId(
        roomId: 'room-1',
        nodeName: 'workstation-a',
        tab: 'tab-1',
        state: 'blocked',
        since: sinceOld,
      );

      await repo.save('room-1', [
        InboxEntry(
          id: 'workstation-a:tab-1:blocked:$sinceOld',
          nodeName: 'workstation-a',
          tab: 'tab-1',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          since: sinceOld,
          receivedAt: baseNow,
        ),
        InboxEntry(
          id: 'workstation-a:tab-1:blocked:$sinceNew',
          nodeName: 'workstation-a',
          tab: 'tab-1',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.question,
          since: sinceNew,
          receivedAt: baseNow,
        ),
      ]);

      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [RoomNode(name: 'workstation-a', online: false)],
      );
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final pushService = FakePushService();
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: repo,
        pushController: pushController,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);
      expect(coordinator.badgeCount, 2);

      // Unrelated room dismissal is ignored.
      pushService.dismissController.add(
        PushAlertDismissEvent(
          id: oldAlertId,
          room: 'other-room',
          node: 'workstation-a',
          dismissedAt: baseNow,
        ),
      );
      await Future<void>.delayed(Duration.zero);
      expect(coordinator.badgeCount, 2);

      // Matching room dismissal marks old entry read+resolved without touching newer alert.
      pushService.dismissController.add(
        PushAlertDismissEvent(
          id: oldAlertId,
          room: 'room-1',
          node: 'workstation-a',
          dismissedAt: baseNow,
        ),
      );
      await Future<void>.delayed(Duration.zero);

      final byId = {for (final e in coordinator.entries) e.id: e};
      expect(
        byId['workstation-a:tab-1:blocked:$sinceOld']!.status,
        InboxItemStatus.read,
      );
      expect(
        byId['workstation-a:tab-1:blocked:$sinceOld']!.resolvedAt,
        baseNow.toUtc(),
      );
      expect(
        byId['workstation-a:tab-1:blocked:$sinceNew']!.status,
        InboxItemStatus.unread,
      );
      expect(coordinator.badgeCount, 1);

      final persisted = await repo.load('room-1');
      expect(
        persisted
            .firstWhere((e) => e.id == 'workstation-a:tab-1:blocked:$sinceOld')
            .status,
        InboxItemStatus.read,
      );
    });

    test('drainDismissedAlerts suppresses raced DeliveredPushAlert and marks persisted entry read when alerts empty', () async {
      const since1 = '2026-12-06T11:50:00Z';
      const since2 = '2026-12-06T11:51:00Z';
      const since3 = '2026-12-06T11:52:00Z';
      final id1 = computeAlertEnvelopeId(
        roomId: 'room-1',
        nodeName: 'workstation-a',
        tab: 'tab-1',
        state: 'blocked',
        since: since1,
      );
      final id2 = computeAlertEnvelopeId(
        roomId: 'room-1',
        nodeName: 'workstation-a',
        tab: 'tab-2',
        state: 'error',
        since: since2,
      );
      final id3 = computeAlertEnvelopeId(
        roomId: 'room-1',
        nodeName: 'workstation-a',
        tab: 'tab-3',
        state: 'blocked',
        since: since3,
      );

      final kv = MemoryKvStore();
      final repo = KvInboxRepository(kv);
      await repo.save('room-1', [
        InboxEntry(
          id: 'workstation-a:tab-3:blocked:$since3',
          nodeName: 'workstation-a',
          tab: 'tab-3',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          since: since3,
          receivedAt: baseNow,
        ),
      ]);

      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [RoomNode(name: 'workstation-a', online: false)],
      );
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      // Raced alert1 + non-dismissed alert2 in delivered queue; alert1 dismissed in dismissed queue.
      final pushService = FakePushService(
        deliveredAlerts: [
          DeliveredPushAlert(
            id: id1,
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-1',
            state: 'blocked',
            kind: 'permission',
            since: since1,
            receivedAt: baseNow,
          ),
          DeliveredPushAlert(
            id: id2,
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-2',
            state: 'error',
            since: since2,
            receivedAt: baseNow,
          ),
        ],
        dismissedAlerts: [
          PushAlertDismissEvent(
            id: id1,
            room: 'room-1',
            node: 'workstation-a',
            dismissedAt: baseNow,
          ),
        ],
      );
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: repo,
        pushController: pushController,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      // alert1 was suppressed before ingest; alert2 ingested; persisted tab-3 still unread.
      expect(coordinator.entries.any((e) => e.tab == 'tab-1'), isFalse);
      expect(coordinator.entries.any((e) => e.tab == 'tab-2'), isTrue);
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-3').status,
        InboxItemStatus.unread,
      );

      // Next drain has NO delivered alerts, only a dismissal for persisted tab-3.
      pushService.queuedDismissedAlerts.add(
        PushAlertDismissEvent(
          id: id3,
          room: 'room-1',
          node: 'workstation-a',
          dismissedAt: baseNow,
        ),
      );
      await coordinator.drainDeliveredAlerts();

      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-3').status,
        InboxItemStatus.read,
      );
      expect(
        coordinator.entries.firstWhere((e) => e.tab == 'tab-2').status,
        InboxItemStatus.unread,
      );
    });

    test('pre-load onAlertDismiss applies atomically when storage load finishes', () async {
      const since = '2026-12-06T11:50:00Z';
      final alertId = computeAlertEnvelopeId(
        roomId: 'room-1',
        nodeName: 'workstation-a',
        tab: 'tab-0',
        state: 'blocked',
        since: since,
      );

      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [RoomNode(name: 'workstation-a', online: false)],
      );
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final pushService = FakePushService();
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final delayedRepo = _DelayedInboxRepository();
      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: delayedRepo,
        pushController: pushController,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();

      // Dismiss arrives BEFORE repo.load completes.
      pushService.dismissController.add(
        PushAlertDismissEvent(
          id: alertId,
          room: 'room-1',
          node: 'workstation-a',
          dismissedAt: baseNow,
        ),
      );
      await Future<void>.delayed(Duration.zero);

      delayedRepo.loadCompleter.complete([
        InboxEntry(
          id: 'workstation-a:tab-0:blocked:$since',
          nodeName: 'workstation-a',
          tab: 'tab-0',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          since: since,
          receivedAt: baseNow,
        ),
      ]);
      await Future<void>.delayed(Duration.zero);

      expect(coordinator.entries, hasLength(1));
      expect(coordinator.entries.single.status, InboxItemStatus.read);
      expect(coordinator.entries.single.resolvedAt, baseNow.toUtc());
      expect(coordinator.badgeCount, 0);
      expect(delayedRepo.saved, isNotEmpty);
    });

    test('markUnread after live onAlertDismiss is not flipped back to read by a subsequent push drain', () async {
      final kv = MemoryKvStore();
      final repo = KvInboxRepository(kv);
      const since = '2026-12-06T11:50:00Z';
      final alertId = computeAlertEnvelopeId(
        roomId: 'room-1',
        nodeName: 'workstation-a',
        tab: 'tab-1',
        state: 'blocked',
        since: since,
      );
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [RoomNode(name: 'workstation-a', online: false)],
      );

      await repo.save('room-1', [
        InboxEntry(
          id: 'workstation-a:tab-1:blocked:$since',
          nodeName: 'workstation-a',
          tab: 'tab-1',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          since: since,
          receivedAt: baseNow,
        ),
      ]);

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final pushService = FakePushService();
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: repo,
        pushController: pushController,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);
      await Future<void>.delayed(Duration.zero);

      // Live dismiss marks the entry read and records it in pending dismissed IDs.
      pushService.dismissController.add(
        PushAlertDismissEvent(
          id: alertId,
          room: 'room-1',
          node: 'workstation-a',
          dismissedAt: baseNow,
        ),
      );
      await Future<void>.delayed(Duration.zero);
      expect(coordinator.entries.single.status, InboxItemStatus.read);

      // User manually marks the resolved entry unread again.
      final item = coordinator.project(room).allItems.single;
      coordinator.markUnread(item);
      expect(coordinator.entries.single.status, InboxItemStatus.unread);

      // A later push drain must NOT flip the manually unread entry back to read.
      await coordinator.drainDeliveredAlerts();
      expect(coordinator.entries.single.status, InboxItemStatus.unread);
    });

    test('enforces per-node isolation on live dismiss and drain suppression', () async {
      const since = '2026-12-06T11:50:00Z';
      final sharedId = computeAlertEnvelopeId(
        roomId: 'room-1',
        nodeName: 'workstation-a',
        tab: 'tab-1',
        state: 'blocked',
        since: since,
      );

      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(name: 'workstation-a', online: false),
          RoomNode(name: 'workstation-b', online: false),
        ],
      );
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: room),
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      // Drain has a delivered alert for workstation-a and a dismiss claiming workstation-b.
      final pushService = FakePushService(
        deliveredAlerts: [
          DeliveredPushAlert(
            id: sharedId,
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-1',
            state: 'blocked',
            kind: 'permission',
            since: since,
            receivedAt: baseNow,
          ),
        ],
        dismissedAlerts: [
          PushAlertDismissEvent(
            id: sharedId,
            room: 'room-1',
            node: 'workstation-b',
            dismissedAt: baseNow,
          ),
        ],
      );
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        pushController: pushController,
        clock: () => baseNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      // workstation-b's dismiss must NOT suppress or mark read workstation-a's alert.
      expect(coordinator.entries, hasLength(1));
      expect(coordinator.entries.single.nodeName, 'workstation-a');
      expect(coordinator.entries.single.status, InboxItemStatus.unread);

      // Live dismiss from workstation-b also must NOT dismiss workstation-a's entry.
      pushService.dismissController.add(
        PushAlertDismissEvent(
          id: sharedId,
          room: 'room-1',
          node: 'workstation-b',
          dismissedAt: baseNow,
        ),
      );
      await Future<void>.delayed(Duration.zero);
      expect(coordinator.entries.single.status, InboxItemStatus.unread);

      // Live dismiss from workstation-a DOES mark it read + resolved.
      pushService.dismissController.add(
        PushAlertDismissEvent(
          id: sharedId,
          room: 'room-1',
          node: 'workstation-a',
          dismissedAt: baseNow,
        ),
      );
      await Future<void>.delayed(Duration.zero);
      expect(coordinator.entries.single.status, InboxItemStatus.read);
    });

    test('markRoomSnapshotStale defers online-resolution auto-read on drained push alerts until fresh live RoomInfo arrives', () async {
      final kv = MemoryKvStore();
      final repo = KvInboxRepository(kv);

      const preBackgroundRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'node-live',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-done',
                title: 'Deploy',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-06T11:50:00Z',
              ),
              RoomAgent(
                tab: 'tab-err',
                title: 'Tests',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-06T11:50:00Z',
              ),
              RoomAgent(
                tab: 'tab-recovered',
                title: 'Linter',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-06T11:50:00Z',
              ),
            ],
          ),
          RoomNode(
            name: 'node-off',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-off',
                title: 'Migration',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-06T11:50:00Z',
              ),
            ],
          ),
        ],
      );

      final roomClient = FakeRoomClient(info: preBackgroundRoom);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final pushService = FakePushService();
      final pushController = PushController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: roomController,
      );
      addTearDown(() {
        pushController.dispose();
        pushService.dispose();
      });

      var clockNow = baseNow;
      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: repo,
        pushController: pushController,
        clock: () => clockNow,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);
      expect(coordinator.entries, isEmpty);

      // App goes to background / locks -> current RoomInfo is marked stale.
      coordinator.markRoomSnapshotStale();

      // While backgrounded, 4 push alerts arrive in NSE queue.
      pushService.queuedDeliveredAlerts = [
        DeliveredPushAlert(
          id: 'env-done',
          room: 'room-1',
          node: 'node-live',
          tab: 'tab-done',
          state: 'done',
          title: 'Deploy',
          since: '2026-12-06T12:01:00Z',
          receivedAt: DateTime.utc(2026, 12, 6, 12, 1, 1),
        ),
        DeliveredPushAlert(
          id: 'env-err',
          room: 'room-1',
          node: 'node-live',
          tab: 'tab-err',
          state: 'error',
          title: 'Tests',
          since: '2026-12-06T12:02:00Z',
          receivedAt: DateTime.utc(2026, 12, 6, 12, 2, 1),
        ),
        DeliveredPushAlert(
          id: 'env-recovered',
          room: 'room-1',
          node: 'node-live',
          tab: 'tab-recovered',
          state: 'error',
          title: 'Linter',
          since: '2026-12-06T12:00:30Z',
          receivedAt: DateTime.utc(2026, 12, 6, 12, 0, 31),
        ),
        DeliveredPushAlert(
          id: 'env-off',
          room: 'room-1',
          node: 'node-off',
          tab: 'tab-off',
          state: 'done',
          title: 'Migration',
          since: '2026-12-06T12:03:00Z',
          receivedAt: DateTime.utc(2026, 12, 6, 12, 3, 1),
        ),
      ];

      // Warm resume drains Keychain BEFORE fresh RoomInfo arrives.
      clockNow = baseNow.add(const Duration(minutes: 4));
      await coordinator.drainDeliveredAlerts();

      // All 4 drained alerts MUST stay unread with resolvedAt == null despite
      // RoomController still holding the stale pre-background room.
      expect(coordinator.entries, hasLength(4));
      expect(
        coordinator.entries.every(
          (e) => e.status == InboxItemStatus.unread && e.resolvedAt == null,
        ),
        isTrue,
      );
      expect(coordinator.badgeCount, 4);

      // Even an extra sync() or a failed refreshSilently() must NOT reconcile
      // against the stale snapshot.
      coordinator.sync();
      roomClient.error = Exception('transient failure');
      await roomController.refreshSilently();
      coordinator.sync();
      expect(
        coordinator.entries.every(
          (e) => e.status == InboxItemStatus.unread && e.resolvedAt == null,
        ),
        isTrue,
      );

      // Fresh RoomInfo finally arrives via refreshSilently():
      // - tab-done & tab-err are still live alerts -> stay unread + live
      // - node-off is now offline -> tab-off stays unread + resolvedAt == null
      // - tab-recovered is working on online node-live -> auto-marks read
      const freshRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'node-live',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-done',
                title: 'Deploy',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-06T12:01:00Z',
              ),
              RoomAgent(
                tab: 'tab-err',
                title: 'Tests',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-06T12:02:00Z',
              ),
              RoomAgent(
                tab: 'tab-recovered',
                title: 'Linter',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-06T12:03:30Z',
              ),
            ],
          ),
          RoomNode(name: 'node-off', online: false),
        ],
      );
      clockNow = baseNow.add(const Duration(minutes: 5));
      roomClient.error = null;
      roomClient.info = freshRoom;
      await roomController.refreshSilently();
      coordinator.sync();

      final byTab = {for (final e in coordinator.entries) e.tab: e};
      expect(byTab['tab-done']!.status, InboxItemStatus.unread);
      expect(byTab['tab-done']!.resolvedAt, isNull);
      expect(byTab['tab-err']!.status, InboxItemStatus.unread);
      expect(byTab['tab-err']!.resolvedAt, isNull);
      expect(byTab['tab-off']!.status, InboxItemStatus.unread);
      expect(byTab['tab-off']!.resolvedAt, isNull);
      expect(byTab['tab-recovered']!.status, InboxItemStatus.read);
      expect(byTab['tab-recovered']!.readAt, clockNow);
      expect(byTab['tab-recovered']!.resolvedAt, clockNow);

      final proj = coordinator.project(freshRoom);
      expect(proj.badgeCount, 3);
      expect(
        proj.unreadItems.firstWhere((i) => i.entry.tab == 'tab-done').isLiveAlert,
        isTrue,
      );
      expect(
        proj.unreadItems.firstWhere((i) => i.entry.tab == 'tab-err').isLiveAlert,
        isTrue,
      );
    });
  });
}
