import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/app/inbox_coordinator.dart';
import 'package:tunn_app/core/domain/alert_id.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/push_doubles.dart';
import '../support/room_doubles.dart';
import '../support/terminal_doubles.dart';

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

class _FlakyInboxRepository implements InboxRepository {
  int loadCalls = 0;
  bool shouldThrow = true;
  List<InboxEntry> entriesToReturn = const <InboxEntry>[];

  @override
  Future<List<InboxEntry>> load(String roomId) async {
    loadCalls += 1;
    if (shouldThrow) {
      throw StateError('transient storage error');
    }
    return entriesToReturn;
  }

  @override
  Future<void> save(String roomId, List<InboxEntry> entries) async {}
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

final _baseNow = DateTime.utc(2026, 12, 6, 12);

RoomAgent _agent({
  required String tab,
  AgentState state = AgentState.done,
  AgentBlockedKind? kind,
  String title = '',
  String since = '2026-12-06T11:50:00Z',
}) => RoomAgent(
  tab: tab,
  title: title,
  status: AgentStatus(state: state, kind: kind),
  since: since,
);

RoomInfo _room({
  String room = 'room-1',
  String node = 'workstation-a',
  bool online = true,
  List<RoomAgent> agents = const [],
  List<RoomNode>? nodes,
}) => RoomInfo(
  room: room,
  self: 'dev',
  nodes: nodes ?? [RoomNode(name: node, status: online ? NodeStatus.online : NodeStatus.offline, agents: agents)],
);

DeliveredPushAlert _push({
  required String id,
  required String tab,
  String room = 'room-1',
  String node = 'workstation-a',
  String state = 'error',
  String? kind,
  String title = '',
  String msg = '',
  String snippet = '',
  String? since,
  DateTime? receivedAt,
}) => DeliveredPushAlert(
  id: id,
  room: room,
  node: node,
  tab: tab,
  state: state,
  kind: kind,
  title: title,
  msg: msg,
  snippet: snippet,
  since: since ?? '2026-12-06T11:50:00Z',
  receivedAt: receivedAt ?? _baseNow,
);

InboxEntry _entry({
  required String tab,
  String nodeName = 'workstation-a',
  AgentState state = AgentState.blocked,
  AgentBlockedKind? blockedKind,
  String title = '',
  String? since,
  DateTime? receivedAt,
  InboxItemStatus status = InboxItemStatus.unread,
  DateTime? readAt,
  DateTime? resolvedAt,
}) {
  final effectiveSince = since ?? '2026-12-06T11:50:00Z';
  return InboxEntry(
    id: '$nodeName:$tab:${state.name}:$effectiveSince',
    nodeName: nodeName,
    tab: tab,
    alertState: state,
    blockedKind: blockedKind,
    title: title,
    since: effectiveSince,
    receivedAt: receivedAt ?? _baseNow,
    status: status,
    readAt: readAt,
    resolvedAt: resolvedAt,
  );
}

void main() {
  final baseNow = _baseNow;

  group('InboxCoordinator', () {
    Future<
      ({
        FakeRoomClient roomClient,
        RoomController roomController,
        TerminalWorkspaceController workspace,
        InboxCoordinator coordinator,
        KvInboxRepository? kvRepo,
      })
    >
    createInboxHarness({
      required RoomInfo room,
      InboxRepository? repository,
      bool createKvRepo = false,
      List<InboxEntry>? seededEntries,
      FakePushService? pushService,
      TermState? activeTerminalState,
      bool Function()? isTerminalActivelyViewed,
      DateTime Function()? clock,
    }) async {
      KvInboxRepository? kvRepo;
      var effectiveRepo = repository;
      if (effectiveRepo == null && (createKvRepo || seededEntries != null)) {
        kvRepo = KvInboxRepository(MemoryKvStore());
        effectiveRepo = kvRepo;
      }
      if (seededEntries != null) {
        await effectiveRepo!.save(room.room, seededEntries);
      }

      final roomClient = FakeRoomClient(info: room);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );
      await roomController.init();

      final TerminalWorkspaceController workspace;
      if (activeTerminalState != null) {
        final auxSession = ControllableAuxSession(state: activeTerminalState);
        workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(auxSession),
        );
        final session = workspace.open(roomController.hostFor(room.nodes.first));
        await session.connect();
        await pumpEventQueue();
      } else {
        workspace = TerminalWorkspaceController(FakeTerminalRepository.noNetwork());
      }
      addTearDown(workspace.dispose);

      PushController? pushController;
      if (pushService != null) {
        pushController = PushController(
          pushService: pushService,
          relayClient: NoopPushRelayClient(),
          roomController: roomController,
        );
        addTearDown(() {
          pushController!.dispose();
          pushService.dispose();
        });
      }

      final coordinator = InboxCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: isTerminalActivelyViewed ?? () => false,
        repository: effectiveRepo,
        pushController: pushController,
        clock: clock ?? () => baseNow,
      );
      addTearDown(coordinator.dispose);

      return (
        roomClient: roomClient,
        roomController: roomController,
        workspace: workspace,
        coordinator: coordinator,
        kvRepo: kvRepo,
      );
    }

    test('loads persisted entries, reconciles with room, supports manual actions, and clears on needsSetup', () async {
      final persistedDone = _entry(
        tab: 'tab-old',
        state: AgentState.done,
        title: 'Old build',
        since: '2026-12-06T11:30:00Z',
        receivedAt: DateTime.utc(2026, 12, 6, 11, 30),
        status: InboxItemStatus.read,
        readAt: DateTime.utc(2026, 12, 6, 11, 35),
      );

      final room = _room(
        agents: [
          _agent(tab: 'tab-blk', state: AgentState.blocked, kind: AgentBlockedKind.permission, title: 'Approve tool', since: '2026-12-06T11:55:00Z'),
          _agent(tab: 'tab-err', state: AgentState.error, title: 'Tests failed', since: '2026-12-06T11:58:00Z'),
        ],
      );

      final h = await createInboxHarness(
        room: room,
        seededEntries: [persistedDone],
      );
      final coordinator = h.coordinator;
      final roomController = h.roomController;

      coordinator.sync();
      await pumpEventQueue();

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
        _room(
          agents: [
            _agent(tab: 'tab-blk', state: AgentState.working, title: 'Approve tool', since: '2026-12-06T12:01:00Z'),
            _agent(tab: 'tab-err', state: AgentState.error, title: 'Tests failed', since: '2026-12-06T11:58:00Z'),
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
      final room = _room(
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              _agent(tab: 'tab-live', state: AgentState.blocked, title: 'Live blocker'),
              _agent(tab: 'tab-bg', state: AgentState.working, title: 'Recovered worker', since: '2026-12-06T11:59:00Z'),
            ],
          ),
          const RoomNode(name: 'workstation-b', status: NodeStatus.offline),
        ],
      );

      final pushService = FakePushService(
        deliveredAlerts: [
          // Duplicate of live tab-live
          _push(id: 'env-dup', tab: 'tab-live', state: 'blocked', receivedAt: DateTime.utc(2026, 12, 6, 11, 50, 2)),
          // Background alert whose agent already recovered to working on online node
          _push(id: 'env-bg', tab: 'tab-bg', title: 'Recovered worker', msg: 'Build failed', since: '2026-12-06T11:45:00Z', receivedAt: DateTime.utc(2026, 12, 6, 11, 45, 2)),
          // Background alert on an offline node stays unread
          _push(id: 'env-offline', node: 'workstation-b', tab: 'tab-off', title: 'Offline worker', msg: 'Timed out', since: '2026-12-06T11:46:00Z', receivedAt: DateTime.utc(2026, 12, 6, 11, 46, 2)),
        ],
      );

      final h = await createInboxHarness(
        room: room,
        createKvRepo: true,
        pushService: pushService,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      await pumpEventQueue();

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
      expect(await h.kvRepo!.load('room-1'), hasLength(3));
    });

    test('drainDeliveredAlerts auto-marks drained alerts read when terminal is actively viewing that tab', () async {
      final pushService = FakePushService(
        deliveredAlerts: [
          _push(id: 'env-viewed', tab: 'tab-viewed', state: 'done', title: 'Viewed tab', receivedAt: DateTime.utc(2026, 12, 6, 11, 50, 2)),
          _push(id: 'env-other', tab: 'tab-other', title: 'Other tab', since: '2026-12-06T11:51:00Z', receivedAt: DateTime.utc(2026, 12, 6, 11, 51, 2)),
        ],
      );
      final h = await createInboxHarness(
        room: _room(online: false),
        createKvRepo: true,
        pushService: pushService,
        activeTerminalState: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'tab-viewed', title: 'Viewed tab', active: true),
            TerminalTab(id: 'tab-other', title: 'Other tab'),
          ],
        ),
        isTerminalActivelyViewed: () => true,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      await pumpEventQueue();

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
      final delayedRepo = _DelayedInboxRepository();
      final drainGate = Completer<void>();
      final pushService = _GatedPushService(
        deliveredAlerts: [
          _push(id: 'env-viewed', tab: 'tab-viewed', state: 'done', title: 'Viewed tab', receivedAt: DateTime.utc(2026, 12, 6, 11, 50, 2)),
        ],
      )..drainGate = drainGate;
      final h = await createInboxHarness(
        room: _room(online: false),
        repository: delayedRepo,
        pushService: pushService,
        activeTerminalState: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'tab-viewed', title: 'Viewed tab', active: true),
          ],
        ),
        isTerminalActivelyViewed: () => true,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      delayedRepo.loadCompleter.complete(const <InboxEntry>[]);
      await pumpEventQueue();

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
      await pumpEventQueue();

      expect(notificationsDuringDrain, 1);
      expect(observedBadgeDuringDrain, 0);
      expect(delayedRepo.saved.length - savesBeforeDrain, 1);
      expect(coordinator.entries.single.status, InboxItemStatus.read);
    });

    test('markTabRead before _load completes (cold-launch push tap) marks persisted, live, and drained alerts read without transient unread flash', () async {
      final delayedRepo = _DelayedInboxRepository();
      final drainGate = Completer<void>();
      final pushService = _GatedPushService(
        deliveredAlerts: [
          _push(id: 'env-tapped-older', tab: 'tab-tapped', title: 'Recovered error', since: '2026-12-06T11:40:00Z', receivedAt: DateTime.utc(2026, 12, 6, 11, 40, 2)),
        ],
      )..drainGate = drainGate;
      var clockNow = baseNow;
      final h = await createInboxHarness(
        room: _room(
          agents: [_agent(tab: 'tab-tapped', title: 'Live tapped', since: '2026-12-06T11:55:00Z')],
        ),
        repository: delayedRepo,
        pushService: pushService,
        clock: () => clockNow,
      );
      final coordinator = h.coordinator;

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
      final persistedUnread = _entry(
        tab: 'tab-tapped',
        state: AgentState.error,
        since: '2026-12-06T11:30:00Z',
        receivedAt: DateTime.utc(2026, 12, 6, 11, 30),
        resolvedAt: DateTime.utc(2026, 12, 6, 11, 35),
      );
      delayedRepo.loadCompleter.complete([persistedUnread]);
      await pumpEventQueue();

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
      await pumpEventQueue();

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
      final delayedRepo = _DelayedInboxRepository();
      final pushService = _GatedPushService();
      final h = await createInboxHarness(
        room: _room(online: false),
        repository: delayedRepo,
        pushService: pushService,
      );
      final coordinator = h.coordinator;

      // Initial load finishes with empty inbox and empty initial drain.
      coordinator.sync();
      delayedRepo.loadCompleter.complete(const <InboxEntry>[]);
      await pumpEventQueue();

      // Warm resume: enqueue a new background alert, start drain (gated), and
      // call markTabRead while drain is in flight.
      final warmDrainGate = Completer<void>();
      pushService.drainGate = warmDrainGate;
      pushService.queuedDeliveredAlerts = [
        _push(id: 'env-warm', tab: 'tab-warm', title: 'Recovered worker', since: '2026-12-06T11:55:00Z', receivedAt: DateTime.utc(2026, 12, 6, 11, 55, 2)),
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
      await pumpEventQueue();

      expect(notifications, 1);
      expect(maxBadge, 0);
      expect(delayedRepo.saved.length - savesBefore, 1);
      expect(coordinator.entries, hasLength(1));
      expect(coordinator.entries.single.status, InboxItemStatus.read);
    });

    test('serializes overlapping repository save calls in order', () async {
      final delayedRepo = _DelayedInboxRepository();
      final firstSaveGate = Completer<void>();
      final secondSaveGate = Completer<void>();
      delayedRepo.saveGates.addAll([firstSaveGate, secondSaveGate]);

      final h = await createInboxHarness(
        room: _room(
          agents: [
            _agent(tab: 'tab-1'),
            _agent(tab: 'tab-2', state: AgentState.error, since: '2026-12-06T11:51:00Z'),
          ],
        ),
        repository: delayedRepo,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      delayedRepo.loadCompleter.complete(const <InboxEntry>[]);
      await pumpEventQueue();

      // Trigger a second write while the first save is still in flight.
      coordinator.markTabRead(nodeName: 'workstation-a', tab: 'tab-1');
      await pumpEventQueue();
      expect(delayedRepo.maxConcurrentSaves, 1);

      firstSaveGate.complete();
      await pumpEventQueue();
      expect(delayedRepo.maxConcurrentSaves, 1);
      expect(delayedRepo.saved, hasLength(1));

      secondSaveGate.complete();
      await pumpEventQueue();
      expect(delayedRepo.maxConcurrentSaves, 1);
      expect(delayedRepo.saved, hasLength(2));
      expect(
        delayedRepo.saved.last.firstWhere((e) => e.tab == 'tab-1').status,
        InboxItemStatus.read,
      );
    });

    test('markUnread after foreground markTabRead is NOT flipped back to read by a later push drain', () async {
      final room = _room(
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [_agent(tab: 'tab-1', title: 'Build done')],
          ),
          const RoomNode(name: 'workstation-b', status: NodeStatus.offline),
        ],
      );
      final pushService = _GatedPushService();
      final h = await createInboxHarness(room: room, pushService: pushService);
      final coordinator = h.coordinator;

      coordinator.sync();
      await pumpEventQueue();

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
        _push(id: 'env-other', node: 'workstation-b', tab: 'tab-2', title: 'Other error', since: '2026-12-06T11:55:00Z', receivedAt: baseNow.add(const Duration(seconds: 10))),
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
      final pushService = _GatedPushService();
      final t1 = baseNow;
      var clockNow = t1;
      final h = await createInboxHarness(
        room: _room(online: false),
        pushService: pushService,
        clock: () => clockNow,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      await pumpEventQueue();

      // Foreground markTabRead at T1.
      coordinator.markTabRead(nodeName: 'workstation-a', tab: 'tab-skew');

      // Brand-new push alert arrives later at device-local T1 + 5s, while the
      // remote host clock lags so `since` is T1 - 1s.
      clockNow = t1.add(const Duration(seconds: 6));
      pushService.queuedDeliveredAlerts = [
        _push(
          id: 'env-new-skew',
          tab: 'tab-skew',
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
      final pushService = _GatedPushService();
      final h = await createInboxHarness(
        room: _room(online: false),
        pushService: pushService,
      );
      final coordinator = h.coordinator;

      // Initial sync + empty drain.
      coordinator.sync();
      await pumpEventQueue();
      final callsBefore = pushService.drainDeliveredAlertsCalls;

      // Start Drain #1 (gated), returning alert1 for tab-1.
      final drain1Gate = Completer<void>();
      pushService.drainGate = drain1Gate;
      pushService.drainBatches.addAll([
        [_push(id: 'env-1', tab: 'tab-1', state: 'done', title: 'Worker 1', since: '2026-12-06T11:55:00Z', receivedAt: DateTime.utc(2026, 12, 6, 11, 55, 2))],
        [_push(id: 'env-2', tab: 'tab-2', title: 'Worker 2', since: '2026-12-06T11:56:00Z', receivedAt: DateTime.utc(2026, 12, 6, 11, 56, 2))],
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
      var viewing = false;
      final h = await createInboxHarness(
        room: _room(
          agents: [
            _agent(tab: 'tab-done', title: 'Finished'),
            _agent(tab: 'tab-other', state: AgentState.error, title: 'Other', since: '2026-12-06T11:51:00Z'),
          ],
        ),
        activeTerminalState: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'tab-done', title: 'Finished', active: true),
            TerminalTab(id: 'tab-other', title: 'Other'),
          ],
        ),
        isTerminalActivelyViewed: () => viewing,
      );
      final coordinator = h.coordinator;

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
      final delayedRepo = _DelayedInboxRepository();
      final h = await createInboxHarness(
        room: _room(agents: [_agent(tab: 'tab-1')]),
        repository: delayedRepo,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      final historical = _entry(
        tab: 'tab-0',
        state: AgentState.error,
        since: '2026-12-06T11:00:00Z',
        receivedAt: DateTime.utc(2026, 12, 6, 11),
      );
      delayedRepo.loadCompleter.complete([historical]);
      await pumpEventQueue();

      expect(coordinator.entries, hasLength(2));
      expect(coordinator.entries.any((e) => e.tab == 'tab-0'), isTrue);
      expect(coordinator.entries.any((e) => e.tab == 'tab-1'), isTrue);
      expect(delayedRepo.saved, isNotEmpty);
    });

    test('direct room switch clears previous room entries without leaking into the new room', () async {
      final repo = KvInboxRepository(MemoryKvStore());
      final roomB = _room(
        room: 'room-b',
        node: 'workstation-b',
        agents: [_agent(tab: 'tab-b', title: 'Room B alert', since: '2026-12-06T11:55:00Z')],
      );
      final roomControllerB = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: roomB),
      );
      await roomControllerB.init();

      final h = await createInboxHarness(
        room: _room(
          room: 'room-a',
          agents: [_agent(tab: 'tab-a', state: AgentState.error, title: 'Room A alert')],
        ),
        repository: repo,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      await pumpEventQueue();
      expect(coordinator.entries.map((e) => e.tab), ['tab-a']);

      // Direct switch from room-a to room-b without going through needsSetup.
      coordinator.update(
        roomController: roomControllerB,
        workspaceController: h.workspace,
        repository: repo,
      );
      coordinator.sync();
      await pumpEventQueue();

      expect(coordinator.entries.map((e) => e.tab), ['tab-b']);
      expect((await repo.load('room-b')).map((e) => e.tab), ['tab-b']);
      expect((await repo.load('room-a')).map((e) => e.tab), ['tab-a']);
    });

    test('live onAlertDismiss marks matching unread entry read+resolved and persists', () async {
      const sinceOld = '2026-12-06T11:50:00Z';
      const sinceNew = '2026-12-06T11:55:00Z';
      final oldAlertId = computeAlertEnvelopeId(
        roomId: 'room-1',
        nodeName: 'workstation-a',
        tab: 'tab-1',
        state: 'blocked',
        since: sinceOld,
      );
      final pushService = FakePushService();
      final h = await createInboxHarness(
        room: _room(online: false),
        seededEntries: [
          _entry(tab: 'tab-1', blockedKind: AgentBlockedKind.permission, since: sinceOld),
          _entry(tab: 'tab-1', blockedKind: AgentBlockedKind.question, since: sinceNew),
        ],
        pushService: pushService,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      await pumpEventQueue();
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
      await pumpEventQueue();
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
      await pumpEventQueue();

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

      final persisted = await h.kvRepo!.load('room-1');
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

      // Raced alert1 + non-dismissed alert2 in delivered queue; alert1 dismissed in dismissed queue.
      final pushService = FakePushService(
        deliveredAlerts: [
          _push(id: id1, tab: 'tab-1', state: 'blocked', kind: 'permission', since: since1),
          _push(id: id2, tab: 'tab-2', since: since2),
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
      final h = await createInboxHarness(
        room: _room(online: false),
        seededEntries: [
          _entry(tab: 'tab-3', blockedKind: AgentBlockedKind.permission, since: since3),
        ],
        pushService: pushService,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      await pumpEventQueue();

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
      final pushService = FakePushService();
      final delayedRepo = _DelayedInboxRepository();
      final h = await createInboxHarness(
        room: _room(online: false),
        repository: delayedRepo,
        pushService: pushService,
      );
      final coordinator = h.coordinator;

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
      await pumpEventQueue();

      delayedRepo.loadCompleter.complete([
        _entry(tab: 'tab-0', blockedKind: AgentBlockedKind.permission, since: since),
      ]);
      await pumpEventQueue();

      expect(coordinator.entries, hasLength(1));
      expect(coordinator.entries.single.status, InboxItemStatus.read);
      expect(coordinator.entries.single.resolvedAt, baseNow.toUtc());
      expect(coordinator.badgeCount, 0);
      expect(delayedRepo.saved, isNotEmpty);
    });

    test('markUnread after live onAlertDismiss is not flipped back to read by a subsequent push drain', () async {
      const since = '2026-12-06T11:50:00Z';
      final alertId = computeAlertEnvelopeId(
        roomId: 'room-1',
        nodeName: 'workstation-a',
        tab: 'tab-1',
        state: 'blocked',
        since: since,
      );
      final room = _room(online: false);
      final pushService = FakePushService();
      final h = await createInboxHarness(
        room: room,
        seededEntries: [
          _entry(tab: 'tab-1', blockedKind: AgentBlockedKind.permission, since: since),
        ],
        pushService: pushService,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      await pumpEventQueue();

      // Live dismiss marks the entry read and records it in pending dismissed IDs.
      pushService.dismissController.add(
        PushAlertDismissEvent(
          id: alertId,
          room: 'room-1',
          node: 'workstation-a',
          dismissedAt: baseNow,
        ),
      );
      await pumpEventQueue();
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
      // Drain has a delivered alert for workstation-a and a dismiss claiming workstation-b.
      final pushService = FakePushService(
        deliveredAlerts: [
          _push(id: sharedId, tab: 'tab-1', state: 'blocked', kind: 'permission', since: since),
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
      final h = await createInboxHarness(
        room: _room(
          nodes: const [
            RoomNode(name: 'workstation-a', status: NodeStatus.offline),
            RoomNode(name: 'workstation-b', status: NodeStatus.offline),
          ],
        ),
        pushService: pushService,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      await pumpEventQueue();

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
      await pumpEventQueue();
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
      await pumpEventQueue();
      expect(coordinator.entries.single.status, InboxItemStatus.read);
    });

    test('markRoomSnapshotStale defers online-resolution auto-read on drained push alerts until fresh live RoomInfo arrives', () async {
      final preBackgroundRoom = _room(
        nodes: [
          RoomNode(
            name: 'node-live',
            status: NodeStatus.online,
            agents: [
              _agent(tab: 'tab-done', state: AgentState.working, title: 'Deploy'),
              _agent(tab: 'tab-err', state: AgentState.working, title: 'Tests'),
              _agent(tab: 'tab-recovered', state: AgentState.working, title: 'Linter'),
            ],
          ),
          RoomNode(
            name: 'node-off',
            status: NodeStatus.online,
            agents: [_agent(tab: 'tab-off', state: AgentState.working, title: 'Migration')],
          ),
        ],
      );

      final pushService = FakePushService();
      var clockNow = baseNow;
      final h = await createInboxHarness(
        room: preBackgroundRoom,
        createKvRepo: true,
        pushService: pushService,
        clock: () => clockNow,
      );
      final roomClient = h.roomClient;
      final roomController = h.roomController;
      final coordinator = h.coordinator;

      coordinator.sync();
      await pumpEventQueue();
      expect(coordinator.entries, isEmpty);

      // App goes to background / locks -> current RoomInfo is marked stale.
      coordinator.markRoomSnapshotStale();

      // While backgrounded, 4 push alerts arrive in NSE queue.
      pushService.queuedDeliveredAlerts = [
        _push(id: 'env-done', node: 'node-live', tab: 'tab-done', state: 'done', title: 'Deploy', since: '2026-12-06T12:01:00Z', receivedAt: DateTime.utc(2026, 12, 6, 12, 1, 1)),
        _push(id: 'env-err', node: 'node-live', tab: 'tab-err', title: 'Tests', since: '2026-12-06T12:02:00Z', receivedAt: DateTime.utc(2026, 12, 6, 12, 2, 1)),
        _push(id: 'env-recovered', node: 'node-live', tab: 'tab-recovered', title: 'Linter', since: '2026-12-06T12:00:30Z', receivedAt: DateTime.utc(2026, 12, 6, 12, 0, 31)),
        _push(id: 'env-off', node: 'node-off', tab: 'tab-off', state: 'done', title: 'Migration', since: '2026-12-06T12:03:00Z', receivedAt: DateTime.utc(2026, 12, 6, 12, 3, 1)),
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
      final freshRoom = _room(
        nodes: [
          RoomNode(
            name: 'node-live',
            status: NodeStatus.online,
            agents: [
              _agent(tab: 'tab-done', title: 'Deploy', since: '2026-12-06T12:01:00Z'),
              _agent(tab: 'tab-err', state: AgentState.error, title: 'Tests', since: '2026-12-06T12:02:00Z'),
              _agent(tab: 'tab-recovered', state: AgentState.working, title: 'Linter', since: '2026-12-06T12:03:30Z'),
            ],
          ),
          const RoomNode(name: 'node-off', status: NodeStatus.offline),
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

    test('memoizes project() across repeated reads and invalidates when entries or room change', () async {
      final roomA = _room(
        room: 'room-memo',
        agents: [_agent(tab: 'tab-done', title: 'Build finished', since: '2026-12-06T11:55:00Z')],
      );

      final h = await createInboxHarness(room: roomA);
      final coordinator = h.coordinator;
      coordinator.sync();

      final activeRoom = h.roomController.room!;
      final first = coordinator.project(activeRoom);
      expect(coordinator.badgeCount, 1);
      final second = coordinator.project(activeRoom);
      expect(identical(first, second), isTrue);

      // Mutating entries invalidates the cached projection.
      coordinator.markRead(first.unreadItems.single);
      final afterMarkRead = coordinator.project(activeRoom);
      expect(identical(first, afterMarkRead), isFalse);
      expect(afterMarkRead.badgeCount, 0);

      // A new room snapshot instance also invalidates the cache.
      final roomB = _room(
        room: roomA.room,
        agents: [_agent(tab: 'tab-done', state: AgentState.working, title: 'Build finished', since: '2026-12-06T11:56:00Z')],
      );
      final forRoomB = coordinator.project(roomB);
      expect(identical(afterMarkRead, forRoomB), isFalse);
      expect(forRoomB.workingCount, 1);
      expect(identical(forRoomB, coordinator.project(roomB)), isTrue);
    });

    test('foreground onDeliveredAlert triggers immediate drainDeliveredAlerts and backfills snippet', () async {
      const since = '2026-12-06T11:52:00Z';
      const snippet = 'Bash: git push\n❯ 1. Yes\n2. No';
      final pushService = FakePushService();
      final h = await createInboxHarness(
        room: _room(
          agents: [
            _agent(
              tab: 'tab-1',
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
              title: 'Deploy',
              since: since,
            ),
          ],
        ),
        pushService: pushService,
      );
      final coordinator = h.coordinator;

      coordinator.sync();
      await pumpEventQueue();
      expect(coordinator.entries, hasLength(1));
      expect(coordinator.entries.single.snippet, isEmpty);

      // Foreground push arrives: NotificationService queued the decrypted alert
      // with its snippet and iOS willPresent fires onDeliveredAlert().
      pushService.queuedDeliveredAlerts = [
        _push(
          id: 'env-fg-1',
          tab: 'tab-1',
          state: 'blocked',
          kind: 'permission',
          title: 'Deploy',
          snippet: snippet,
          since: since,
          receivedAt: baseNow,
        ),
      ];
      final drainsBefore = pushService.drainDeliveredAlertsCalls;
      pushService.deliveredAlertController.add(null);
      await pumpEventQueue();

      expect(pushService.drainDeliveredAlertsCalls, drainsBefore + 1);
      expect(coordinator.entries, hasLength(1));
      expect(coordinator.entries.single.snippet, snippet);
    });

    test('sync retries load after repository.load throws instead of wedging', () async {
      final flakyRepo = _FlakyInboxRepository()
        ..entriesToReturn = [
          _entry(
            tab: 'tab-persisted',
            state: AgentState.done,
            title: 'Recovered load',
          ),
        ];
      final h = await createInboxHarness(
        room: _room(
          agents: [_agent(tab: 'tab-live', title: 'Live done')],
        ),
        repository: flakyRepo,
      );
      final coordinator = h.coordinator;

      // First sync throws inside repo.load; _loadingForRoom must be cleared.
      coordinator.sync();
      await pumpEventQueue();
      expect(flakyRepo.loadCalls, 1);
      expect(coordinator.entries, isEmpty);

      // Next sync retries and hydrates cleanly.
      flakyRepo.shouldThrow = false;
      coordinator.sync();
      await pumpEventQueue();
      expect(flakyRepo.loadCalls, 2);
      expect(coordinator.entries, hasLength(2));
    });
  });
}
