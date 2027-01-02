import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/inbox_coordinator.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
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
    if (activeSaves > maxConcurrentSaves) maxConcurrentSaves = activeSaves;
    try {
      if (saveGates.isNotEmpty) await saveGates.removeAt(0).future;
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
    if (shouldThrow) throw StateError('transient storage error');
    return entriesToReturn;
  }

  @override
  Future<void> save(String roomId, List<InboxEntry> entries) async {}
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
  nodes:
      nodes ??
      [
        RoomNode(
          name: node,
          status: online ? NodeStatus.online : NodeStatus.offline,
          agents: agents,
        ),
      ],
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
      addTearDown(roomController.dispose);
      await roomController.init();

      final TerminalWorkspaceController workspace;
      if (activeTerminalState != null) {
        workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(
            ControllableAuxSession(state: activeTerminalState),
          ),
        );
        await workspace
            .open(roomController.hostFor(room.nodes.first))
            .connect();
        await pumpEventQueue();
      } else {
        workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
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

    test(
      'loads persisted entries, supports manual read/unread/open actions, clears on needsSetup, and isolates room switches',
      () async {
        final repo = KvInboxRepository(MemoryKvStore());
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
            _agent(
              tab: 'tab-blk',
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
              since: '2026-12-06T11:55:00Z',
            ),
            _agent(
              tab: 'tab-err',
              state: AgentState.error,
              since: '2026-12-06T11:58:00Z',
            ),
          ],
        );

        final h = await createInboxHarness(
          room: room,
          repository: repo,
          seededEntries: [persistedDone],
        );
        final c = h.coordinator;

        c.sync();
        await pumpEventQueue();
        expect(c.entries, hasLength(3));
        expect(c.badgeCount, 2);
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-old').resolvedAt,
          baseNow,
        );

        final proj = c.project(room);
        expect(proj.needsAttentionItems.length, c.badgeCount);
        final blkItem = proj.needsAttentionItems.firstWhere(
          (i) => i.entry.tab == 'tab-blk',
        );
        final errItem = proj.needsAttentionItems.firstWhere(
          (i) => i.entry.tab == 'tab-err',
        );
        final oldItem = proj.recentItems.firstWhere(
          (i) => i.entry.tab == 'tab-old',
        );

        // markRead refuses live blocked; markAllRead skips live blocked and
        // moves non-blocked unread items down to Recent.
        c.markRead(blkItem);
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-blk').status,
          InboxItemStatus.unread,
        );
        c.markAllRead();
        expect(c.badgeCount, 1);
        expect(c.project(room).needsAttentionItems.map((i) => i.entry.tab), [
          'tab-blk',
        ]);
        expect(
          c.project(room).recentItems.map((i) => i.entry.tab),
          contains('tab-err'),
        );
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-err').status,
          InboxItemStatus.read,
        );

        // markUnread moves items back to Needs attention; markTabRead and
        // markOpened move non-blocked items back to Recent while live blocked
        // stays pinned in Needs attention.
        c.markUnread(oldItem);
        c.markUnread(errItem);
        expect(c.badgeCount, 3);
        expect(c.project(room).needsAttentionItems, hasLength(3));
        c.markTabRead(nodeName: 'workstation-a', tab: 'tab-err');
        expect(c.badgeCount, 2);
        expect(
          c.project(room).recentItems.any((i) => i.entry.tab == 'tab-err'),
          isTrue,
        );
        c.markOpened(oldItem);
        expect(c.badgeCount, 1);
        expect(
          c.project(room).recentItems.any((i) => i.entry.tab == 'tab-old'),
          isTrue,
        );
        c.markOpened(blkItem);
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-blk').status,
          InboxItemStatus.read,
        );
        expect(
          c
              .project(room)
              .needsAttentionItems
              .any((i) => i.entry.tab == 'tab-blk'),
          isTrue,
        );

        // Direct room switch isolates entries without leaking.
        final roomB = _room(
          room: 'room-b',
          node: 'workstation-b',
          agents: [_agent(tab: 'tab-b', since: '2026-12-06T11:55:00Z')],
        );
        final rcB = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(info: roomB),
        );
        addTearDown(rcB.dispose);
        await rcB.init();
        c.update(
          roomController: rcB,
          workspaceController: h.workspace,
          repository: repo,
        );
        c.sync();
        await pumpEventQueue();
        expect(c.entries.map((e) => e.tab), ['tab-b']);
        expect((await repo.load('room-b')).map((e) => e.tab), ['tab-b']);

        // Disconnect clears in-memory entries.
        await rcB.disconnect();
        c.sync();
        expect(c.entries, isEmpty);
        expect(c.badgeCount, 0);
      },
    );

    test(
      'drains delivered push alerts, deduplicates live entries, and foreground onDeliveredAlert backfills snippet',
      () async {
        const since = '2026-12-06T11:50:00Z';
        const snippet = 'Bash: git push\n❯ 1. Yes\n2. No';
        final room = _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(tab: 'tab-live', state: AgentState.blocked),
                _agent(
                  tab: 'tab-bg',
                  state: AgentState.working,
                  since: '2026-12-06T11:59:00Z',
                ),
              ],
            ),
            const RoomNode(name: 'workstation-b', status: NodeStatus.offline),
          ],
        );

        final pushService = FakePushService(
          deliveredAlerts: [
            _push(
              id: 'env-dup',
              tab: 'tab-live',
              state: 'blocked',
              since: since,
              receivedAt: DateTime.utc(2026, 12, 6, 11, 50, 2),
            ),
            _push(
              id: 'env-bg',
              tab: 'tab-bg',
              msg: 'Build failed',
              since: '2026-12-06T11:45:00Z',
              receivedAt: DateTime.utc(2026, 12, 6, 11, 45, 2),
            ),
            _push(
              id: 'env-offline',
              node: 'workstation-b',
              tab: 'tab-off',
              msg: 'Timed out',
              since: '2026-12-06T11:46:00Z',
              receivedAt: DateTime.utc(2026, 12, 6, 11, 46, 2),
            ),
          ],
        );

        final h = await createInboxHarness(
          room: room,
          createKvRepo: true,
          pushService: pushService,
        );
        final c = h.coordinator;

        c.sync();
        await pumpEventQueue();
        expect(pushService.drainDeliveredAlertsCalls, 1);
        expect(c.entries, hasLength(3));
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-bg').status,
          InboxItemStatus.read,
        );
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-off').status,
          InboxItemStatus.unread,
        );
        expect(c.badgeCount, 2);

        // Foreground onDeliveredAlert triggers immediate drain and backfills snippet.
        pushService.queuedDeliveredAlerts = [
          _push(
            id: 'env-fg-snip',
            tab: 'tab-live',
            state: 'blocked',
            snippet: snippet,
            since: since,
            receivedAt: baseNow,
          ),
        ];
        pushService.deliveredAlertController.add(null);
        await pumpEventQueue();
        expect(pushService.drainDeliveredAlertsCalls, 2);
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-live').snippet,
          snippet,
        );
      },
    );

    test(
      'drainDeliveredAlerts auto-marks viewed tab read atomically with 1 notification and 1 save, while keeping other tabs unread',
      () async {
        final delayedRepo = _DelayedInboxRepository();
        final drainGate = Completer<void>();
        final pushService = FakePushService(
          deliveredAlerts: [
            _push(
              id: 'env-viewed',
              tab: 'tab-viewed',
              state: 'done',
              receivedAt: DateTime.utc(2026, 12, 6, 11, 50, 2),
            ),
            _push(
              id: 'env-other',
              tab: 'tab-other',
              since: '2026-12-06T11:51:00Z',
              receivedAt: DateTime.utc(2026, 12, 6, 11, 51, 2),
            ),
          ],
        )..drainGate = drainGate;
        final h = await createInboxHarness(
          room: _room(online: false),
          repository: delayedRepo,
          pushService: pushService,
          activeTerminalState: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab-viewed', title: 'Viewed', active: true),
              TerminalTab(id: 'tab-other', title: 'Other'),
            ],
          ),
          isTerminalActivelyViewed: () => true,
        );
        final c = h.coordinator;

        c.sync();
        delayedRepo.loadCompleter.complete(const <InboxEntry>[]);
        await pumpEventQueue();

        var notifications = 0;
        var maxBadge = 0;
        c.addListener(() {
          notifications += 1;
          if (c.badgeCount > maxBadge) maxBadge = c.badgeCount;
        });
        final savesBefore = delayedRepo.saved.length;

        drainGate.complete();
        await pumpEventQueue();

        expect(notifications, 1);
        expect(maxBadge, 1);
        expect(delayedRepo.saved.length - savesBefore, 1);
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-viewed').status,
          InboxItemStatus.read,
        );
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-other').status,
          InboxItemStatus.unread,
        );
      },
    );

    test(
      'pre-load and in-flight-drain markTabRead apply atomically without transient unread flash',
      () async {
        final delayedRepo = _DelayedInboxRepository();
        final drainGate = Completer<void>();
        final pushService = FakePushService(
          deliveredAlerts: [
            _push(
              id: 'env-tapped-older',
              tab: 'tab-tapped',
              since: '2026-12-06T11:40:00Z',
              receivedAt: DateTime.utc(2026, 12, 6, 11, 40, 2),
            ),
          ],
        )..drainGate = drainGate;
        var clockNow = baseNow;
        final h = await createInboxHarness(
          room: _room(
            agents: [_agent(tab: 'tab-tapped', since: '2026-12-06T11:55:00Z')],
          ),
          repository: delayedRepo,
          pushService: pushService,
          clock: () => clockNow,
        );
        final c = h.coordinator;

        var maxBadge = 0;
        var notifications = 0;
        c.addListener(() {
          notifications += 1;
          if (c.badgeCount > maxBadge) maxBadge = c.badgeCount;
        });

        c.sync();
        c.markTabRead(nodeName: 'workstation-a', tab: 'tab-tapped');
        clockNow = baseNow.add(const Duration(milliseconds: 50));
        delayedRepo.loadCompleter.complete([
          _entry(
            tab: 'tab-tapped',
            state: AgentState.error,
            since: '2026-12-06T11:30:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11, 30),
            resolvedAt: DateTime.utc(2026, 12, 6, 11, 35),
          ),
        ]);
        await pumpEventQueue();

        expect(notifications, 1);
        expect(delayedRepo.saved, hasLength(1));
        expect(maxBadge, 0);

        drainGate.complete();
        await pumpEventQueue();
        expect(notifications, 2);
        expect(maxBadge, 0);
        expect(
          c.entries.every((e) => e.status == InboxItemStatus.read),
          isTrue,
        );

        // Warm-resume drain gated while markTabRead arrives for tab-warm.
        final warmGate = Completer<void>();
        pushService.drainGate = warmGate;
        pushService.queuedDeliveredAlerts = [
          _push(
            id: 'env-warm',
            tab: 'tab-warm',
            since: '2026-12-06T11:56:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11, 56, 2),
          ),
        ];
        final savesBefore = delayedRepo.saved.length;
        final drainFuture = c.drainDeliveredAlerts();
        c.markTabRead(nodeName: 'workstation-a', tab: 'tab-warm');
        warmGate.complete();
        await drainFuture;
        await pumpEventQueue();

        expect(maxBadge, 0);
        expect(delayedRepo.saved.length - savesBefore, 1);
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-warm').status,
          InboxItemStatus.read,
        );
      },
    );

    test(
      'serializes overlapping saves and merges in-flight load without losing persisted items',
      () async {
        final delayedRepo = _DelayedInboxRepository();
        final firstGate = Completer<void>();
        final secondGate = Completer<void>();
        delayedRepo.saveGates.addAll([firstGate, secondGate]);

        final h = await createInboxHarness(
          room: _room(agents: [_agent(tab: 'tab-1')]),
          repository: delayedRepo,
        );
        final c = h.coordinator;

        c.sync();
        delayedRepo.loadCompleter.complete([
          _entry(
            tab: 'tab-0',
            state: AgentState.error,
            since: '2026-12-06T11:00:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 11),
          ),
        ]);
        await pumpEventQueue();

        c.markTabRead(nodeName: 'workstation-a', tab: 'tab-1');
        await pumpEventQueue();
        expect(delayedRepo.maxConcurrentSaves, 1);

        firstGate.complete();
        await pumpEventQueue();
        expect(delayedRepo.saved, hasLength(1));

        secondGate.complete();
        await pumpEventQueue();
        expect(delayedRepo.maxConcurrentSaves, 1);
        expect(delayedRepo.saved, hasLength(2));
        expect(c.entries.map((e) => e.tab), containsAll(['tab-0', 'tab-1']));
        expect(
          delayedRepo.saved.last.firstWhere((e) => e.tab == 'tab-1').status,
          InboxItemStatus.read,
        );
      },
    );

    test(
      'pending markTabRead respects manual markUnread, clock skew on newer push alerts, and queued follow-up drains',
      () async {
        final pushService = FakePushService();
        var clockNow = baseNow;
        final room = _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [_agent(tab: 'tab-1')],
            ),
            const RoomNode(name: 'workstation-b', status: NodeStatus.offline),
          ],
        );
        final h = await createInboxHarness(
          room: room,
          pushService: pushService,
          clock: () => clockNow,
        );
        final c = h.coordinator;
        c.sync();
        await pumpEventQueue();

        // markTabRead then manual markUnread must NOT be undone by later drain.
        c.markTabRead(nodeName: 'workstation-a', tab: 'tab-1');
        c.markUnread(c.project(room).recentItems.single);
        pushService.queuedDeliveredAlerts = [
          _push(
            id: 'env-other',
            node: 'workstation-b',
            tab: 'tab-other',
            since: '2026-12-06T11:55:00Z',
            receivedAt: baseNow.add(const Duration(seconds: 10)),
          ),
        ];
        await c.drainDeliveredAlerts();
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-1').status,
          InboxItemStatus.unread,
        );

        // Foreground markTabRead at T1 does not swallow a brand-new push alert
        // at device-local T1+5s even when remote host `since` lags at T1-1s.
        c.markTabRead(nodeName: 'workstation-b', tab: 'tab-skew');
        clockNow = baseNow.add(const Duration(seconds: 6));
        pushService.queuedDeliveredAlerts = [
          _push(
            id: 'env-skew',
            node: 'workstation-b',
            tab: 'tab-skew',
            since: baseNow
                .subtract(const Duration(seconds: 1))
                .toIso8601String(),
            receivedAt: baseNow.add(const Duration(seconds: 5)),
          ),
        ];
        await c.drainDeliveredAlerts();
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-skew').status,
          InboxItemStatus.unread,
        );

        // Concurrent drainDeliveredAlerts queues follow-up drain and preserves pending read for alert2.
        final drain1Gate = Completer<void>();
        pushService.drainGate = drain1Gate;
        final callsBefore = pushService.drainDeliveredAlertsCalls;
        pushService.drainBatches.addAll([
          [
            _push(
              id: 'env-q1',
              node: 'workstation-b',
              tab: 'tab-q1',
              state: 'done',
              since: '2026-12-06T11:55:00Z',
              receivedAt: DateTime.utc(2026, 12, 6, 11, 55, 2),
            ),
          ],
          [
            _push(
              id: 'env-q2',
              node: 'workstation-b',
              tab: 'tab-q2',
              since: '2026-12-06T11:56:00Z',
              receivedAt: DateTime.utc(2026, 12, 6, 11, 56, 2),
            ),
          ],
        ]);
        final f = c.drainDeliveredAlerts();
        unawaited(c.drainDeliveredAlerts());
        c.markTabRead(nodeName: 'workstation-b', tab: 'tab-q2');
        drain1Gate.complete();
        await f;

        expect(pushService.drainDeliveredAlertsCalls - callsBefore, 2);
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-q1').status,
          InboxItemStatus.unread,
        );
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-q2').status,
          InboxItemStatus.read,
        );
      },
    );

    test(
      'maybeAutoReadViewedTab marks active tab read only when terminal is actively viewed',
      () async {
        var viewing = false;
        final h = await createInboxHarness(
          room: _room(
            agents: [
              _agent(tab: 'tab-done'),
              _agent(
                tab: 'tab-other',
                state: AgentState.error,
                since: '2026-12-06T11:51:00Z',
              ),
            ],
          ),
          activeTerminalState: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab-done', title: 'Done', active: true),
              TerminalTab(id: 'tab-other', title: 'Other'),
            ],
          ),
          isTerminalActivelyViewed: () => viewing,
        );
        h.coordinator.sync();
        h.coordinator.maybeAutoReadViewedTab();
        expect(
          h.coordinator.entries.firstWhere((e) => e.tab == 'tab-done').status,
          InboxItemStatus.unread,
        );

        viewing = true;
        h.coordinator.maybeAutoReadViewedTab();
        expect(
          h.coordinator.entries.firstWhere((e) => e.tab == 'tab-done').status,
          InboxItemStatus.read,
        );
        expect(
          h.coordinator.entries.firstWhere((e) => e.tab == 'tab-other').status,
          InboxItemStatus.unread,
        );
        final afterProj = h.coordinator.project(h.roomController.room!);
        expect(afterProj.needsAttentionItems.map((i) => i.entry.tab), [
          'tab-other',
        ]);
        expect(afterProj.recentItems.map((i) => i.entry.tab), ['tab-done']);
        expect(afterProj.badgeCount, 1);
      },
    );

    test(
      'live and drained dismissals enforce room/node isolation, suppress raced alerts, apply pre-load, and respect manual markUnread',
      () async {
        const s1 = '2026-12-06T11:50:00Z';
        const s2 = '2026-12-06T11:51:00Z';
        const s3 = '2026-12-06T11:52:00Z';
        final id1 = computePushId(
          roomId: 'room-1',
          nodeName: 'workstation-a',
          tab: 'tab-1',
          state: 'blocked',
          since: s1,
        );
        final id2 = computePushId(
          roomId: 'room-1',
          nodeName: 'workstation-a',
          tab: 'tab-2',
          state: 'error',
          since: s2,
        );
        final id3 = computePushId(
          roomId: 'room-1',
          nodeName: 'workstation-a',
          tab: 'tab-3',
          state: 'blocked',
          since: s3,
        );

        // Pre-load dismiss + cross-node dismiss in drain + raced alert suppression.
        final delayedRepo = _DelayedInboxRepository();
        final pushService = FakePushService(
          deliveredAlerts: [
            _push(
              id: id1,
              tab: 'tab-1',
              state: 'blocked',
              kind: 'permission',
              since: s1,
            ),
            _push(id: id2, tab: 'tab-2', since: s2),
          ],
          dismissedAlerts: [
            PushAlertDismissEvent(
              id: id1,
              room: 'room-1',
              node: 'workstation-a',
              dismissedAt: baseNow,
            ),
            // Wrong node for id2 must NOT suppress workstation-a's tab-2.
            PushAlertDismissEvent(
              id: id2,
              room: 'room-1',
              node: 'workstation-b',
              dismissedAt: baseNow,
            ),
          ],
        );
        final room = _room(online: false);
        final h = await createInboxHarness(
          room: room,
          repository: delayedRepo,
          pushService: pushService,
        );
        final c = h.coordinator;

        c.sync();
        // Pre-load live dismiss for persisted tab-3.
        pushService.dismissController.add(
          PushAlertDismissEvent(
            id: id3,
            room: 'room-1',
            node: 'workstation-a',
            dismissedAt: baseNow,
          ),
        );
        await pumpEventQueue();
        delayedRepo.loadCompleter.complete([
          _entry(
            tab: 'tab-3',
            blockedKind: AgentBlockedKind.permission,
            since: s3,
          ),
        ]);
        await pumpEventQueue();

        expect(c.entries.any((e) => e.tab == 'tab-1'), isFalse);
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-2').status,
          InboxItemStatus.unread,
        );
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-3').status,
          InboxItemStatus.read,
        );

        // Wrong room or wrong node live dismiss does not touch tab-2.
        pushService.dismissController.add(
          PushAlertDismissEvent(
            id: id2,
            room: 'other-room',
            node: 'workstation-a',
            dismissedAt: baseNow,
          ),
        );
        pushService.dismissController.add(
          PushAlertDismissEvent(
            id: id2,
            room: 'room-1',
            node: 'workstation-b',
            dismissedAt: baseNow,
          ),
        );
        await pumpEventQueue();
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-2').status,
          InboxItemStatus.unread,
        );

        // Matching dismiss marks tab-2 read+resolved; manual markUnread survives next drain.
        pushService.dismissController.add(
          PushAlertDismissEvent(
            id: id2,
            room: 'room-1',
            node: 'workstation-a',
            dismissedAt: baseNow,
          ),
        );
        await pumpEventQueue();
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-2').status,
          InboxItemStatus.read,
        );

        c.markUnread(
          c.project(room).recentItems.firstWhere((i) => i.entry.tab == 'tab-2'),
        );
        await c.drainDeliveredAlerts();
        expect(
          c.entries.firstWhere((e) => e.tab == 'tab-2').status,
          InboxItemStatus.unread,
        );
      },
    );

    test(
      'markRoomSnapshotStale defers online-resolution auto-read until fresh live RoomInfo arrives',
      () async {
        final preBgRoom = _room(
          nodes: [
            RoomNode(
              name: 'node-live',
              status: NodeStatus.online,
              agents: [
                _agent(tab: 'tab-done', state: AgentState.working),
                _agent(tab: 'tab-recovered', state: AgentState.working),
              ],
            ),
            RoomNode(
              name: 'node-off',
              status: NodeStatus.online,
              agents: [_agent(tab: 'tab-off', state: AgentState.working)],
            ),
          ],
        );
        final pushService = FakePushService();
        var clockNow = baseNow;
        final h = await createInboxHarness(
          room: preBgRoom,
          createKvRepo: true,
          pushService: pushService,
          clock: () => clockNow,
        );
        final c = h.coordinator;
        c.sync();
        await pumpEventQueue();

        c.markRoomSnapshotStale();
        pushService.queuedDeliveredAlerts = [
          _push(
            id: 'e1',
            node: 'node-live',
            tab: 'tab-done',
            state: 'done',
            since: '2026-12-06T12:01:00Z',
          ),
          _push(
            id: 'e2',
            node: 'node-live',
            tab: 'tab-recovered',
            since: '2026-12-06T12:00:30Z',
          ),
          _push(
            id: 'e3',
            node: 'node-off',
            tab: 'tab-off',
            state: 'done',
            since: '2026-12-06T12:03:00Z',
          ),
        ];

        clockNow = baseNow.add(const Duration(minutes: 4));
        await c.drainDeliveredAlerts();
        expect(
          c.entries.every(
            (e) => e.status == InboxItemStatus.unread && e.resolvedAt == null,
          ),
          isTrue,
        );

        // Failed refreshSilently does NOT reconcile against stale snapshot.
        h.roomClient.error = Exception('transient');
        await h.roomController.refreshSilently();
        c.sync();
        expect(c.badgeCount, 3);

        // Fresh RoomInfo reconciles: recovered -> read, live & offline -> unread.
        final freshRoom = _room(
          nodes: [
            RoomNode(
              name: 'node-live',
              status: NodeStatus.online,
              agents: [
                _agent(tab: 'tab-done', since: '2026-12-06T12:01:00Z'),
                _agent(
                  tab: 'tab-recovered',
                  state: AgentState.working,
                  since: '2026-12-06T12:03:30Z',
                ),
              ],
            ),
            const RoomNode(name: 'node-off', status: NodeStatus.offline),
          ],
        );
        clockNow = baseNow.add(const Duration(minutes: 5));
        h.roomClient
          ..error = null
          ..info = freshRoom;
        await h.roomController.refreshSilently();
        c.sync();

        final byTab = {for (final e in c.entries) e.tab: e};
        expect(byTab['tab-done']!.status, InboxItemStatus.unread);
        expect(byTab['tab-off']!.status, InboxItemStatus.unread);
        expect(byTab['tab-recovered']!.status, InboxItemStatus.read);
        expect(c.project(freshRoom).badgeCount, 2);
      },
    );

    test(
      'memoizes project() across repeated reads and retries load after repository.load throws',
      () async {
        final flakyRepo = _FlakyInboxRepository()
          ..entriesToReturn = [
            _entry(tab: 'tab-persisted', state: AgentState.done),
          ];
        final roomA = _room(
          room: 'room-memo',
          agents: [_agent(tab: 'tab-done', since: '2026-12-06T11:55:00Z')],
        );
        final h = await createInboxHarness(room: roomA, repository: flakyRepo);
        final c = h.coordinator;

        // First sync throws in load -> does not wedge; next sync succeeds.
        c.sync();
        await pumpEventQueue();
        expect(flakyRepo.loadCalls, 1);
        expect(c.entries, isEmpty);

        flakyRepo.shouldThrow = false;
        c.sync();
        await pumpEventQueue();
        expect(flakyRepo.loadCalls, 2);
        expect(c.entries, hasLength(2));

        final activeRoom = h.roomController.room!;
        final p1 = c.project(activeRoom);
        expect(identical(p1, c.project(activeRoom)), isTrue);

        c.markRead(p1.needsAttentionItems.first);
        final p2 = c.project(activeRoom);
        expect(identical(p1, p2), isFalse);

        final roomB = _room(
          room: roomA.room,
          agents: [_agent(tab: 'tab-done', state: AgentState.working)],
        );
        final p3 = c.project(roomB);
        expect(identical(p2, p3), isFalse);
        expect(p3.workingCount, 1);
        expect(identical(p3, c.project(roomB)), isTrue);
      },
    );
  });
}
