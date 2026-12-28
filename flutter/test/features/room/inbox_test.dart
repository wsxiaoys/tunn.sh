import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/alert_id.dart';
import 'package:tunn_app/core/domain/delivered_push_alert.dart';
import 'package:tunn_app/core/platform/push_bridge.g.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/push/data/pigeon_push_service.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

final _baseNow = DateTime.utc(2026, 12, 5, 12);

RoomAgent _agent(
  String tab,
  AgentState state, {
  AgentBlockedKind? kind,
  String title = '',
  String app = '',
  String msg = '',
  String since = '',
  String snippet = '',
}) => RoomAgent(
  tab: tab,
  title: title,
  app: app,
  status: AgentStatus(state: state, kind: kind, msg: msg),
  since: since,
  snippet: snippet,
);

RoomInfo _room({
  List<RoomAgent>? agents,
  List<RoomNode>? nodes,
  String node = 'workstation-a',
  bool online = true,
  String room = 'room-1',
  String self = 'dev',
}) => RoomInfo(
  room: room,
  self: self,
  nodes:
      nodes ??
      [RoomNode(name: node, status: online ? NodeStatus.online : NodeStatus.offline, agents: agents ?? const [])],
);

InboxEntry _entry(
  String tab, {
  String? id,
  String node = 'workstation-a',
  AgentState state = AgentState.done,
  AgentBlockedKind? kind,
  String title = '',
  String app = '',
  String workspace = '',
  String workspaceLabel = '',
  String cwd = '',
  String cwdLabel = '',
  String msg = '',
  String snippet = '',
  String since = '',
  DateTime? receivedAt,
  InboxItemStatus status = InboxItemStatus.unread,
  DateTime? readAt,
  DateTime? resolvedAt,
}) => InboxEntry(
  id: id ?? inboxEntryId(nodeName: node, tab: tab, state: state, since: since),
  nodeName: node,
  tab: tab,
  alertState: state,
  blockedKind: kind,
  title: title,
  app: app,
  workspace: workspace,
  workspaceLabel: workspaceLabel,
  cwd: cwd,
  cwdLabel: cwdLabel,
  msg: msg,
  snippet: snippet,
  since: since,
  receivedAt: receivedAt ?? _baseNow,
  status: status,
  readAt: readAt,
  resolvedAt: resolvedAt,
);

DeliveredPushAlert _push(
  String id,
  String tab,
  String state, {
  String room = 'room-1',
  String node = 'workstation-a',
  String? kind,
  String title = '',
  String app = '',
  String msg = '',
  String snippet = '',
  String since = '',
  DateTime? receivedAt,
}) => DeliveredPushAlert(
  id: id,
  room: room,
  node: node,
  tab: tab,
  state: state,
  kind: kind,
  title: title,
  app: app,
  msg: msg,
  snippet: snippet,
  since: since,
  receivedAt: receivedAt,
);

void main() {
  final baseNow = _baseNow;

  group('inboxEntryId', () {
    test('uses since when non-empty, pushEnvelopeId when since is empty, else live', () {
      expect(
        inboxEntryId(
          nodeName: 'workstation-a',
          tab: 't-1',
          state: AgentState.blocked,
          since: '2026-12-05T10:00:00Z',
          pushEnvelopeId: 'env-1',
        ),
        'workstation-a:t-1:blocked:2026-12-05T10:00:00Z',
      );
      expect(
        inboxEntryId(
          nodeName: 'workstation-a',
          tab: 't-1',
          state: AgentState.error,
          since: '  ',
          pushEnvelopeId: 'env-9',
        ),
        'workstation-a:t-1:error:push:env-9',
      );
      expect(
        inboxEntryId(
          nodeName: 'workstation-a',
          tab: 't-1',
          state: AgentState.done,
          since: '',
        ),
        'workstation-a:t-1:done:live',
      );
    });
  });

  group('reconcileInboxWithRoom & projectInbox', () {
    test('adds online blocked/error/done as unread, ignores offline/working/idle, and counts working/idle', () {
      final room = _room(
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              _agent('t-blk', AgentState.blocked, kind: AgentBlockedKind.permission, title: 'blocked-agent', since: '2026-12-05T10:00:00Z'),
              _agent('t-err', AgentState.error, title: 'error-agent', since: '2026-12-05T10:05:00Z'),
              _agent('t-done', AgentState.done, title: 'done-agent', since: '2026-12-05T10:10:00Z'),
              _agent('t-work-1', AgentState.working, title: 'working-1'),
              _agent('t-idle-1', AgentState.idle, title: 'idle-1'),
              _agent('t-idle-2', AgentState.idle, title: 'idle-2'),
            ],
          ),
          RoomNode(
            name: 'offline-box',
            status: NodeStatus.offline,
            agents: [
              _agent('t-off', AgentState.blocked, title: 'offline-blocked', since: '2026-12-05T09:00:00Z'),
            ],
          ),
        ],
      );

      final entries = reconcileInboxWithRoom(
        const <InboxEntry>[],
        room,
        now: baseNow,
      );
      final projection = projectInbox(room, entries);

      expect(
        projection.unreadItems
            .map((e) => '${e.entry.nodeName}:${e.entry.tab}')
            .toList(),
        ['workstation-a:t-blk', 'workstation-a:t-err', 'workstation-a:t-done'],
      );
      expect(
        projection.needsActionItems
            .map((e) => '${e.entry.nodeName}:${e.entry.tab}')
            .toList(),
        ['workstation-a:t-blk', 'workstation-a:t-err'],
      );
      expect(
        projection.recentItems
            .map((e) => '${e.entry.nodeName}:${e.entry.tab}')
            .toList(),
        ['workstation-a:t-done'],
      );
      expect(projection.unreadItems, hasLength(3));
      expect(projection.badgeCount, 3);
      expect(projection.hasMarkableUnreadItems, isTrue);
      expect(projection.workingCount, 1);
      expect(projection.idleCount, 2);
      expect(projection.unreadItems.first.canMarkRead, isFalse);
      expect(projection.unreadItems.first.isLiveBlocked, isTrue);
      expect(projection.unreadItems[1].canMarkRead, isTrue);
      expect(projection.unreadItems[2].canMarkRead, isTrue);
    });

    test('orders Unread by urgency and All chronologically newest-first', () {
      final room = _room(
        nodes: [
          RoomNode(
            name: 'zebra',
            status: NodeStatus.online,
            agents: [
              _agent('b-new', AgentState.blocked, since: '2026-12-05T11:00:00Z'),
              _agent('b-tie', AgentState.blocked, since: '2026-12-05T10:00:00Z'),
              _agent('e-old', AgentState.error, since: '2026-12-05T09:00:00Z'),
              _agent('e-new', AgentState.error, since: '2026-12-05T12:00:00Z'),
              _agent('d-old', AgentState.done, since: '2026-12-05T08:00:00Z'),
              _agent('d-new', AgentState.done, since: '2026-12-05T11:30:00Z'),
            ],
          ),
          RoomNode(
            name: 'alpha',
            status: NodeStatus.online,
            agents: [
              _agent('b-tie', AgentState.blocked, since: '2026-12-05T10:00:00Z'),
              _agent('b-oldest', AgentState.blocked, since: '2026-12-05T09:30:00Z'),
              _agent('d-empty-since', AgentState.done),
            ],
          ),
        ],
      );

      final resolvedOlder = _entry(
        'r-old',
        node: 'devbox',
        since: '2026-12-05T07:00:00Z',
        receivedAt: DateTime.utc(2026, 12, 5, 11, 10),
        resolvedAt: DateTime.utc(2026, 12, 5, 11, 15),
      );
      final resolvedNewer = _entry(
        'r-new',
        node: 'devbox',
        state: AgentState.blocked,
        since: '2026-12-05T07:30:00Z',
        receivedAt: DateTime.utc(2026, 12, 5, 11, 50),
        resolvedAt: DateTime.utc(2026, 12, 5, 11, 55),
      );

      final entries = reconcileInboxWithRoom(
        [resolvedOlder, resolvedNewer],
        room,
        now: baseNow,
      );
      final projection = projectInbox(room, entries);

      expect(
        projection.unreadItems
            .map((e) => '${e.entry.nodeName}:${e.entry.tab}')
            .toList(),
        [
          'alpha:b-oldest',
          'alpha:b-tie',
          'zebra:b-tie',
          'zebra:b-new',
          'zebra:e-new',
          'zebra:e-old',
          'zebra:d-new',
          'zebra:d-old',
          'alpha:d-empty-since',
          'devbox:r-new',
          'devbox:r-old',
        ],
      );
      // Needs Action holds live blocked/error alerts ordered by urgency.
      expect(
        projection.needsActionItems
            .map((e) => '${e.entry.nodeName}:${e.entry.tab}')
            .toList(),
        [
          'alpha:b-oldest',
          'alpha:b-tie',
          'zebra:b-tie',
          'zebra:b-new',
          'zebra:e-new',
          'zebra:e-old',
        ],
      );
      // Recent holds remaining entries sorted chronologically newest-first
      // (by parsed `since` when non-empty else `receivedAt`).
      expect(
        projection.recentItems
            .map((e) => '${e.entry.nodeName}:${e.entry.tab}')
            .toList(),
        [
          'alpha:d-empty-since', // receivedAt 12:00:00Z
          'zebra:d-new', // since 11:30:00Z
          'zebra:d-old', // since 08:00:00Z
          'devbox:r-new', // since 07:30:00Z
          'devbox:r-old', // since 07:00:00Z
        ],
      );
    });

    test('preserves read status across room updates, keeps live read blocked in Unread & badge until resolved, then auto-clears', () {
      final initialRoom = _room(
        agents: [
          _agent('t-blk', AgentState.blocked, kind: AgentBlockedKind.permission, title: 'Original title', msg: 'Allow?', since: '2026-12-05T11:50:00Z'),
          _agent('t-done', AgentState.done, title: 'Build', since: '2026-12-05T11:55:00Z'),
        ],
      );

      var entries = reconcileInboxWithRoom(const [], initialRoom, now: baseNow);
      entries = markAllInboxRead(entries, now: baseNow);

      // Live read blocked STILL stays in Unread & counts toward badge;
      // live read done leaves Unread and does not count toward badge.
      final projRead = projectInbox(initialRoom, entries);
      expect(projRead.unreadItems.map((i) => i.entry.tab), ['t-blk']);
      expect(projRead.badgeCount, 1);
      expect(projRead.hasMarkableUnreadItems, isFalse);
      expect(projRead.needsActionItems, hasLength(1));
      expect(projRead.recentItems, hasLength(1));

      // Update metadata on blocked; move done to working.
      final updatedRoom = _room(
        agents: [
          _agent('t-blk', AgentState.blocked, kind: AgentBlockedKind.permission, title: 'Updated title', msg: 'Allow updated?', since: '2026-12-05T11:50:00Z'),
          _agent('t-done', AgentState.working, title: 'Build', since: '2026-12-05T12:01:00Z'),
        ],
      );

      final t1 = baseNow.add(const Duration(minutes: 1));
      entries = reconcileInboxWithRoom(entries, updatedRoom, now: t1);
      final blk = entries.firstWhere((e) => e.tab == 't-blk');
      final done = entries.firstWhere((e) => e.tab == 't-done');
      expect(blk.status, InboxItemStatus.read);
      expect(blk.title, 'Updated title');
      expect(blk.resolvedAt, isNull);
      expect(done.status, InboxItemStatus.read);
      expect(done.resolvedAt, t1);

      // Once the live read blocked transitions to working, it auto-leaves Unread
      // and drops badgeCount to 0 while remaining in All.
      final resolvedRoom = _room(
        agents: [
          _agent('t-blk', AgentState.working, title: 'Updated title', since: '2026-12-05T12:02:00Z'),
          _agent('t-done', AgentState.working, title: 'Build', since: '2026-12-05T12:01:00Z'),
        ],
      );
      final t2 = baseNow.add(const Duration(minutes: 2));
      entries = reconcileInboxWithRoom(entries, resolvedRoom, now: t2);
      final projResolved = projectInbox(resolvedRoom, entries);
      expect(projResolved.unreadItems, isEmpty);
      expect(projResolved.badgeCount, 0);
      expect(projResolved.needsActionItems, isEmpty);
      expect(projResolved.recentItems, hasLength(2));
    });

    test('online alert resolution auto-marks unread blocked/error/done entries read on working, idle, or closed tab', () {
      final initialRoom = _room(
        agents: [
          _agent('t-blk', AgentState.blocked, kind: AgentBlockedKind.permission, title: 'Approve deploy', since: '2026-12-05T11:50:00Z'),
          _agent('t-err', AgentState.error, title: 'Tests failed', since: '2026-12-05T11:52:00Z'),
          _agent('t-done', AgentState.done, title: 'Build finished', since: '2026-12-05T11:54:00Z'),
        ],
      );

      var entries = reconcileInboxWithRoom(const [], initialRoom, now: baseNow);
      expect(projectInbox(initialRoom, entries).unreadItems, hasLength(3));
      expect(projectInbox(initialRoom, entries).badgeCount, 3);

      // Node remains online: t-blk -> working, t-err -> idle, t-done -> closed.
      final resolvedRoom = _room(
        agents: [
          _agent('t-blk', AgentState.working, title: 'Approve deploy', since: '2026-12-05T12:01:00Z'),
          _agent('t-err', AgentState.idle, title: 'Tests failed', since: '2026-12-05T12:01:00Z'),
        ],
      );

      final t1 = baseNow.add(const Duration(minutes: 1));
      entries = reconcileInboxWithRoom(entries, resolvedRoom, now: t1);
      final proj = projectInbox(resolvedRoom, entries);

      expect(proj.unreadItems, isEmpty);
      expect(proj.badgeCount, 0);
      expect(proj.needsActionItems, isEmpty);
      expect(proj.recentItems, hasLength(3));
      for (final entry in entries) {
        expect(entry.status, InboxItemStatus.read);
        expect(entry.readAt, t1);
        expect(entry.resolvedAt, t1);
      }
    });

    test('offline node preserves unread and resolvedAt == null, then reconciles on reconnect or manual read', () {
      final liveRoom = _room(
        agents: [
          _agent('t-blk', AgentState.blocked, kind: AgentBlockedKind.permission, title: 'Approve deploy', since: '2026-12-05T11:50:00Z'),
          _agent('t-err', AgentState.error, title: 'Tests failed', since: '2026-12-05T11:52:00Z'),
          _agent('t-done', AgentState.done, title: 'Build finished', since: '2026-12-05T11:54:00Z'),
        ],
      );

      var entries = reconcileInboxWithRoom(const [], liveRoom, now: baseNow);

      // Node goes offline: all 3 stay unread with resolvedAt == null and
      // remain in Unread with canMarkRead == true.
      final offlineRoom = _room(online: false);
      final tOffline = baseNow.add(const Duration(minutes: 1));
      entries = reconcileInboxWithRoom(entries, offlineRoom, now: tOffline);
      final offlineProj = projectInbox(offlineRoom, entries);
      expect(offlineProj.unreadItems, hasLength(3));
      expect(offlineProj.badgeCount, 3);
      for (final item in offlineProj.unreadItems) {
        expect(item.entry.status, InboxItemStatus.unread);
        expect(item.entry.resolvedAt, isNull);
        expect(item.canMarkRead, isTrue);
      }

      // Node absent from room.nodes behaves identically to offline.
      final absentRoom = _room(nodes: const []);
      entries = reconcileInboxWithRoom(
        entries,
        absentRoom,
        now: baseNow.add(const Duration(minutes: 2)),
      );
      expect(
        entries.every(
          (e) => e.status == InboxItemStatus.unread && e.resolvedAt == null,
        ),
        isTrue,
      );

      // User manually marks t-done read while offline -> next offline reconcile
      // stamps resolvedAt so 7-day housekeeping purges it cleanly.
      final tManualRead = baseNow.add(const Duration(minutes: 3));
      final doneId = entries.firstWhere((e) => e.tab == 't-done').id;
      final afterManualRead = markInboxEntryRead(
        entries,
        doneId,
        now: tManualRead,
      );
      final tOfflineReconcile = baseNow.add(const Duration(minutes: 4));
      final afterOfflineReconcile = reconcileInboxWithRoom(
        afterManualRead,
        offlineRoom,
        now: tOfflineReconcile,
      );
      final readOfflineDone = afterOfflineReconcile.firstWhere(
        (e) => e.id == doneId,
      );
      expect(readOfflineDone.status, InboxItemStatus.read);
      expect(readOfflineDone.readAt, tManualRead);
      expect(readOfflineDone.resolvedAt, tOfflineReconcile);

      // Node reconnects: t-blk is now working (auto-marks read + stamps
      // resolvedAt), t-err is still the same live error (stays live + unread),
      // and t-done is closed (keeps its earlier readAt and resolvedAt).
      final reconnectRoom = _room(
        agents: [
          _agent('t-blk', AgentState.working, title: 'Approve deploy', since: '2026-12-05T12:05:00Z'),
          _agent('t-err', AgentState.error, title: 'Tests failed', since: '2026-12-05T11:52:00Z'),
        ],
      );
      final tReconnect = baseNow.add(const Duration(minutes: 5));
      final afterReconnect = reconcileInboxWithRoom(
        afterOfflineReconcile,
        reconnectRoom,
        now: tReconnect,
      );
      final blk = afterReconnect.firstWhere((e) => e.tab == 't-blk');
      final err = afterReconnect.firstWhere((e) => e.tab == 't-err');
      final done = afterReconnect.firstWhere((e) => e.tab == 't-done');
      expect(blk.status, InboxItemStatus.read);
      expect(blk.readAt, tReconnect);
      expect(blk.resolvedAt, tReconnect);
      expect(err.status, InboxItemStatus.unread);
      expect(err.resolvedAt, isNull);
      expect(done.status, InboxItemStatus.read);
      expect(done.readAt, tManualRead);
      expect(done.resolvedAt, tOfflineReconcile);

      final reconnectProj = projectInbox(reconnectRoom, afterReconnect);
      expect(reconnectProj.unreadItems.map((i) => i.entry.tab), ['t-err']);
      expect(reconnectProj.unreadItems.single.isLiveAlert, isTrue);
      expect(reconnectProj.badgeCount, 1);
      expect(reconnectProj.needsActionItems, hasLength(1));
      expect(reconnectProj.recentItems, hasLength(2));
    });

    test('manually marking an already-resolved entry unread is preserved across online updates until superseded by a brand-new live alert on the same tab', () {
      final initialRoom = _room(
        agents: [
          _agent('t-1', AgentState.done, title: 'Deploy', since: '2026-12-05T11:50:00Z'),
        ],
      );
      var entries = reconcileInboxWithRoom(const [], initialRoom, now: baseNow);

      // Agent moves to working -> auto-marks read + resolvedAt stamped.
      final workingRoom = _room(
        agents: [
          _agent('t-1', AgentState.working, title: 'Deploy', since: '2026-12-05T12:01:00Z'),
        ],
      );
      final t1 = baseNow.add(const Duration(minutes: 1));
      entries = reconcileInboxWithRoom(entries, workingRoom, now: t1);
      expect(entries.single.status, InboxItemStatus.read);
      expect(entries.single.resolvedAt, t1);

      // User manually swipes the resolved entry back to Unread in All.
      final entryId = entries.single.id;
      entries = markInboxEntryUnread(entries, entryId);
      expect(entries.single.status, InboxItemStatus.unread);
      expect(entries.single.resolvedAt, t1);

      // Subsequent online polls (working, then closed) must preserve manual unread.
      final t2 = baseNow.add(const Duration(minutes: 2));
      entries = reconcileInboxWithRoom(entries, workingRoom, now: t2);
      expect(entries.single.status, InboxItemStatus.unread);
      expect(entries.single.readAt, isNull);

      final closedRoom = _room();
      final t3 = baseNow.add(const Duration(minutes: 3));
      entries = reconcileInboxWithRoom(entries, closedRoom, now: t3);
      expect(entries.single.status, InboxItemStatus.unread);
      expect(entries.single.readAt, isNull);

      // Brand-new live alert on the same (node, tab) supersedes it to read.
      final newAlertRoom = _room(
        agents: [
          _agent('t-1', AgentState.error, title: 'Deploy', since: '2026-12-05T12:04:00Z'),
        ],
      );
      final t4 = baseNow.add(const Duration(minutes: 4));
      entries = reconcileInboxWithRoom(entries, newAlertRoom, now: t4);
      final oldEntry = entries.firstWhere((e) => e.id == entryId);
      final newEntry = entries.firstWhere((e) => e.id != entryId);
      expect(oldEntry.status, InboxItemStatus.read);
      expect(oldEntry.readAt, t4);
      expect(newEntry.status, InboxItemStatus.unread);
    });

    test('drained background push alert auto-marks read when online node moved on, but stays unread when node is offline', () {
      final room = _room(
        nodes: [
          RoomNode(
            name: 'online-box',
            status: NodeStatus.online,
            agents: [
              _agent('t-1', AgentState.working, title: 'Build', since: '2026-12-05T12:00:00Z'),
            ],
          ),
          const RoomNode(name: 'offline-box', status: NodeStatus.offline),
        ],
      );

      final alerts = [
        _push('env-online-recovered', 't-1', 'error', node: 'online-box', title: 'Build', since: '2026-12-05T11:50:00Z', receivedAt: DateTime.utc(2026, 12, 5, 11, 50, 2)),
        _push('env-offline', 't-2', 'blocked', node: 'offline-box', kind: 'permission', title: 'Deploy', since: '2026-12-05T11:55:00Z', receivedAt: DateTime.utc(2026, 12, 5, 11, 55, 2)),
      ];

      var entries = ingestDeliveredPushAlerts(
        const [],
        alerts,
        roomId: 'room-1',
        now: baseNow,
      );
      entries = reconcileInboxWithRoom(entries, room, now: baseNow);
      final proj = projectInbox(room, entries);

      final onlineEntry = entries.firstWhere((e) => e.nodeName == 'online-box');
      final offlineEntry = entries.firstWhere(
        (e) => e.nodeName == 'offline-box',
      );
      expect(onlineEntry.status, InboxItemStatus.read);
      expect(onlineEntry.readAt, baseNow);
      expect(onlineEntry.resolvedAt, baseNow);
      expect(offlineEntry.status, InboxItemStatus.unread);
      expect(offlineEntry.resolvedAt, isNull);

      expect(proj.unreadItems.map((i) => i.entry.nodeName), ['offline-box']);
      expect(proj.badgeCount, 1);
      expect(proj.needsActionItems, isEmpty);
      expect(proj.recentItems, hasLength(2));
    });
  });

  group('ingestDeliveredPushAlerts', () {
    test('filters by room/state and deduplicates against existing live entries', () {
      final room = _room(
        agents: [
          _agent('t-1', AgentState.blocked, kind: AgentBlockedKind.permission, title: 'Live blocker', since: '2026-12-05T11:50:00Z'),
          _agent('t-empty', AgentState.done, title: 'Live empty since'),
        ],
      );

      var entries = reconcileInboxWithRoom(const [], room, now: baseNow);
      entries = markAllInboxRead(entries, now: baseNow);

      final alerts = [
        // Duplicate of live t-1 (same canonical id) -> ignored
        _push('env-dup', 't-1', 'blocked', kind: 'permission', since: '2026-12-05T11:50:00Z', receivedAt: DateTime.utc(2026, 12, 5, 11, 50, 5)),
        // Duplicate of live empty-since t-empty -> ignored
        _push('env-empty-dup', 't-empty', 'done', receivedAt: DateTime.utc(2026, 12, 5, 11, 51)),
        // Wrong room -> ignored
        _push('env-other-room', 't-9', 'error', room: 'room-other', since: '2026-12-05T11:52:00Z', receivedAt: DateTime.utc(2026, 12, 5, 11, 52)),
        // Non-alert state -> ignored
        _push('env-working', 't-8', 'working', since: '2026-12-05T11:53:00Z'),
        // New background alert whose agent already recovered -> inserted as unread!
        _push('env-bg', 't-bg', 'error', node: 'devbox', title: 'Migration failed', app: 'codex', msg: 'Exit code 1', since: '2026-12-05T11:40:00Z', receivedAt: DateTime.utc(2026, 12, 5, 11, 40, 2)),
      ];

      entries = ingestDeliveredPushAlerts(
        entries,
        alerts,
        roomId: 'room-1',
        now: baseNow,
      );

      expect(entries, hasLength(3));
      final bg = entries.firstWhere((e) => e.tab == 't-bg');
      expect(bg.status, InboxItemStatus.unread);
      expect(bg.nodeName, 'devbox');
      expect(bg.msg, 'Exit code 1');
      expect(bg.receivedAt, DateTime.utc(2026, 12, 5, 11, 40, 2));
      // Existing live entry preserved its read status.
      expect(
        entries.firstWhere((e) => e.tab == 't-1').status,
        InboxItemStatus.read,
      );
    });
  });

  group('lifecycle actions & housekeeping', () {
    test('mark read/unread, markTabInboxEntriesRead, and markAllInboxRead with skipIds', () {
      final e1 = _entry('t1', node: 'n1', since: '2026-12-05T10:00:00Z', receivedAt: DateTime.utc(2026, 12, 5, 10), resolvedAt: DateTime.utc(2026, 12, 5, 10, 5));
      final e2 = _entry('t2', node: 'n1', state: AgentState.error, since: '2026-12-05T10:01:00Z', receivedAt: DateTime.utc(2026, 12, 5, 10, 1));
      final e3 = _entry('t3', node: 'n1', state: AgentState.blocked, since: '2026-12-05T10:02:00Z', receivedAt: DateTime.utc(2026, 12, 5, 10, 2));

      var list = markTabInboxEntriesRead(
        [e1, e2, e3],
        nodeName: 'n1',
        tab: 't1',
        now: baseNow,
      );
      expect(list[0].status, InboxItemStatus.read);
      expect(list[0].readAt, baseNow);
      expect(list[1].status, InboxItemStatus.unread);
      expect(list[2].status, InboxItemStatus.unread);

      // markAllInboxRead skips IDs in skipIds (e.g. live blocked).
      list = markAllInboxRead(list, now: baseNow, skipIds: {e3.id});
      expect(list[0].status, InboxItemStatus.read);
      expect(list[1].status, InboxItemStatus.read);
      expect(list[2].status, InboxItemStatus.unread);

      // Mark unread clears readAt; markInboxEntryRead sets readAt again.
      list = markInboxEntryUnread(list, e1.id);
      expect(list[0].status, InboxItemStatus.unread);
      expect(list[0].readAt, isNull);

      list = markInboxEntryRead(list, e1.id, now: baseNow);
      expect(list[0].status, InboxItemStatus.read);
      expect(list[0].readAt, baseNow);
    });

    test('housekeeping preserves unread and still-live read entries past 7 days, purges resolved read entries past 7 days', () {
      final oldAnchor = baseNow.subtract(const Duration(days: 7));
      final unreadOldResolved = _entry('t-unread', id: 'n1:t-unread:done:1', node: 'n1', receivedAt: baseNow.subtract(const Duration(days: 10)), resolvedAt: baseNow.subtract(const Duration(days: 10)));
      final stillLiveReadOld = _entry('t-live-read', id: 'n1:t-live-read:done:2', node: 'n1', receivedAt: baseNow.subtract(const Duration(days: 10)), status: InboxItemStatus.read, readAt: baseNow.subtract(const Duration(days: 9)));
      final resolvedReadExpired = _entry('t-expired', id: 'n1:t-expired:done:3', node: 'n1', receivedAt: baseNow.subtract(const Duration(days: 8)), status: InboxItemStatus.read, readAt: oldAnchor, resolvedAt: baseNow.subtract(const Duration(days: 8)));
      final resolvedReadKeptByRecentReadAt = _entry('t-recent-read', id: 'n1:t-recent-read:done:4', node: 'n1', receivedAt: baseNow.subtract(const Duration(days: 10)), status: InboxItemStatus.read, readAt: baseNow.subtract(const Duration(days: 6, hours: 23)), resolvedAt: baseNow.subtract(const Duration(days: 9)));

      final result = applyInboxHousekeeping(
        [
          unreadOldResolved,
          stillLiveReadOld,
          resolvedReadExpired,
          resolvedReadKeptByRecentReadAt,
        ],
        now: baseNow,
      );

      expect(result.any((e) => e.id == unreadOldResolved.id), isTrue);
      expect(result.any((e) => e.id == stillLiveReadOld.id), isTrue);
      expect(result.any((e) => e.id == resolvedReadExpired.id), isFalse);
      expect(
        result.any((e) => e.id == resolvedReadKeptByRecentReadAt.id),
        isTrue,
      );
    });

    test('resolved empty-since entry is not falsely projected as live when a new empty-since alert appears', () {
      final room = _room(
        agents: [_agent('t-1', AgentState.blocked, title: 'New live alert')],
      );

      final oldResolved = _entry('t-1', id: 'workstation-a:t-1:blocked:push:env-old', state: AgentState.blocked, title: 'Old resolved alert', receivedAt: DateTime.utc(2026, 12, 5, 11), resolvedAt: DateTime.utc(2026, 12, 5, 11, 10));
      final newLive = _entry('t-1', state: AgentState.blocked, title: 'New live alert');

      final projection = projectInbox(room, [oldResolved, newLive]);
      final oldItem = projection.recentItems.firstWhere(
        (i) => i.entry.id == oldResolved.id,
      );
      final liveItem = projection.needsActionItems.firstWhere(
        (i) => i.entry.id == newLive.id,
      );

      expect(oldItem.isLiveAlert, isFalse);
      expect(oldItem.canMarkRead, isTrue);
      expect(liveItem.isLiveAlert, isTrue);
      expect(liveItem.canMarkRead, isFalse);
    });

    test('per-tab auto-superseding marks older unread resolved reminders read when a new alert arrives on the same tab', () {
      final blockedRoom = _room(
        agents: [
          _agent('t-1', AgentState.blocked, kind: AgentBlockedKind.permission, title: 'Deploy', since: '2026-12-05T11:50:00Z'),
        ],
      );
      final doneRoom = _room(
        agents: [
          _agent('t-1', AgentState.done, title: 'Deploy', since: '2026-12-05T11:58:00Z'),
        ],
      );

      final t0 = DateTime.utc(2026, 12, 5, 11, 50);
      final t1 = DateTime.utc(2026, 12, 5, 11, 58);

      var entries = reconcileInboxWithRoom(const [], blockedRoom, now: t0);
      expect(entries, hasLength(1));

      // New `done` arrives on the same tab -> prior `blocked` resolves and
      // is marked `read` while new `done` is the single Unread item; All keeps both.
      entries = reconcileInboxWithRoom(entries, doneRoom, now: t1);
      final proj = projectInbox(doneRoom, entries);
      expect(proj.unreadItems, hasLength(1));
      expect(proj.unreadItems.single.entry.alertState, AgentState.done);
      expect(proj.needsActionItems, isEmpty);
      expect(proj.recentItems, hasLength(2));
      final superseded = proj.recentItems.firstWhere(
        (i) => i.entry.alertState == AgentState.blocked,
      );
      expect(superseded.entry.status, InboxItemStatus.read);
      expect(superseded.entry.readAt, t1);
    });

    test('ingestDeliveredPushAlerts marks older unread resolved entries for the same tab read', () {
      final oldResolved = _entry('t-1', state: AgentState.blocked, since: '2026-12-05T11:30:00Z', receivedAt: DateTime.utc(2026, 12, 5, 11, 30), resolvedAt: DateTime.utc(2026, 12, 5, 11, 35));
      final newerPush = _push('env-2', 't-1', 'done', since: '2026-12-05T11:50:00Z', receivedAt: DateTime.utc(2026, 12, 5, 11, 50));

      final result = ingestDeliveredPushAlerts(
        [oldResolved],
        [newerPush],
        roomId: 'room-1',
        now: baseNow,
      );
      final superseded = result.firstWhere((e) => e.id == oldResolved.id);
      final inserted = result.firstWhere(
        (e) => e.alertState == AgentState.done,
      );
      expect(superseded.status, InboxItemStatus.read);
      expect(superseded.readAt, baseNow);
      expect(inserted.status, InboxItemStatus.unread);
    });

    test('auto-purges resolved read entries older than 7 days and caps resolved read count at 200', () {
      final expired = _entry('old', id: 'n1:old:done:0', node: 'n1', receivedAt: baseNow.subtract(const Duration(days: 8)), status: InboxItemStatus.read, readAt: baseNow.subtract(const Duration(days: 7)), resolvedAt: baseNow.subtract(const Duration(days: 7)));
      final recentResolvedRead = List<InboxEntry>.generate(
        210,
        (i) {
          final ts = baseNow.subtract(Duration(minutes: 210 - i));
          return _entry('tab-$i', id: 'n1:tab-$i:done:$i', node: 'n1', receivedAt: ts, status: InboxItemStatus.read, readAt: ts, resolvedAt: ts);
        },
      );

      final result = applyInboxHousekeeping(
        [expired, ...recentResolvedRead],
        now: baseNow,
      );

      expect(result.any((e) => e.id == expired.id), isFalse);
      expect(result, hasLength(kInboxHistoryMaxCount));
      // Newest entry (tab-209) kept; oldest overflow (tab-0..tab-9) dropped.
      expect(result.any((e) => e.tab == 'tab-209'), isTrue);
      expect(result.any((e) => e.tab == 'tab-0'), isFalse);
      expect(result.any((e) => e.tab == 'tab-10'), isTrue);
    });

    test(
      'reconcileInboxWithRoom preserves manually marked-unread older entry while a live alert remains active on the same tab',
      () {
        final room = _room(
          agents: [_agent('p1', AgentState.done, title: 'deploy', since: '2026-12-05T11:30:00Z')],
        );
        final initial = [
          _entry('p1', state: AgentState.blocked, since: '2026-12-05T11:00:00Z', receivedAt: DateTime.utc(2026, 12, 5, 11), status: InboxItemStatus.read, readAt: DateTime.utc(2026, 12, 5, 11, 5), resolvedAt: DateTime.utc(2026, 12, 5, 11, 10)),
          _entry('p1', since: '2026-12-05T11:30:00Z', receivedAt: DateTime.utc(2026, 12, 5, 11, 30)),
        ];

        final restored = markInboxEntryUnread(
          initial,
          'workstation-a:p1:blocked:2026-12-05T11:00:00Z',
        );
        final afterPoll = reconcileInboxWithRoom(
          restored,
          room,
          now: baseNow.add(const Duration(seconds: 10)),
        );
        final older = afterPoll.firstWhere(
          (e) => e.id == 'workstation-a:p1:blocked:2026-12-05T11:00:00Z',
        );
        expect(older.status, InboxItemStatus.unread);
        expect(older.readAt, isNull);
      },
    );
  });

  group('formatCompactRelativeTime', () {
    test('returns empty string for empty or invalid input', () {
      expect(formatCompactRelativeTime('', now: baseNow), '');
      expect(formatCompactRelativeTime('not-a-timestamp', now: baseNow), '');
    });

    test('formats sub-minute, minutes, hours, and days', () {
      expect(
        formatCompactRelativeTime('2026-12-05T12:00:30Z', now: baseNow),
        'now',
      );
      expect(
        formatCompactRelativeTime('2026-12-05T11:59:20Z', now: baseNow),
        'now',
      );
      expect(
        formatCompactRelativeTime('2026-12-05T11:48:00Z', now: baseNow),
        '12m',
      );
      expect(
        formatCompactRelativeTime('2026-12-05T10:00:00Z', now: baseNow),
        '2h',
      );
      expect(
        formatCompactRelativeTime('2026-12-02T12:00:00Z', now: baseNow),
        '3d',
      );
    });
  });

  group('KvInboxRepository', () {
    test('persists and isolates InboxEntry lists per room', () async {
      final store = MemoryKvStore();
      final repo = KvInboxRepository(store);

      expect(await repo.load('room-a'), isEmpty);

      final entryA = _entry(
        'p1',
        state: AgentState.blocked,
        kind: AgentBlockedKind.permission,
        title: 'Approve PR',
        app: 'claude',
        workspace: 'ws-1',
        workspaceLabel: 'api',
        cwd: '~/Projects/api/server',
        cwdLabel: 'server',
        msg: 'Run tests?',
        since: '2026-12-05T10:00:00Z',
        status: InboxItemStatus.read,
        readAt: baseNow,
      );
      final entryB = _entry('p2', node: 'devbox', since: '2026-12-05T11:00:00Z');

      await repo.save('room-a', [entryA]);
      await repo.save('room-b', [entryB]);

      expect(await repo.load('room-a'), [entryA]);
      expect((await repo.load('room-a')).single.cwd, '~/Projects/api/server');
      expect(entryA.toSnapshotAgent().cwd, '~/Projects/api/server');
      expect(await repo.load('room-b'), [entryB]);

      await repo.save('room-a', const <InboxEntry>[]);
      expect(await repo.load('room-a'), isEmpty);
      expect(await repo.load('room-b'), [entryB]);

      await repo.save('room-b', const <InboxEntry>[]);
      expect(await store.read(KvInboxRepository.storageKey), isNull);
    });

    test('degrades cleanly on malformed JSON', () async {
      final store = MemoryKvStore();
      await store.write(KvInboxRepository.storageKey, '{not valid json');
      final repo = KvInboxRepository(store);

      expect(await repo.load('room-a'), isEmpty);
    });
  });

  group('alert snippet handling', () {
    const sampleSnippet =
        'Bash: git push --force origin feat/auth\n❯ 1. Yes\n2. Yes, allow during this session\n3. No';

    test('PigeonPushService.mapDeliveredPushAlert preserves multiline snippet and trims outer whitespace', () {
      final alert = PigeonPushService.mapDeliveredPushAlert(
        BridgeDeliveredPushAlert(
          id: 'env-snip-1',
          room: 'room-1',
          node: 'workstation-a',
          tab: 'p1',
          state: 'blocked',
          kind: 'permission',
          title: 'fix auth',
          app: 'claude',
          workspace: '',
          workspaceLabel: '',
          cwd: '',
          cwdLabel: '',
          msg: 'Allow push?',
          snippet: '  $sampleSnippet\n  ',
          since: '2026-12-05T11:50:00Z',
          receivedAt: '2026-12-05T11:50:01Z',
        ),
      );
      expect(alert, isNotNull);
      expect(alert!.snippet, sampleSnippet);
    });

    test('InboxEntry JSON round-trips snippet and omits when empty', () {
      final withSnippet = _entry('p1', state: AgentState.blocked, kind: AgentBlockedKind.permission, snippet: sampleSnippet, since: '2026-12-05T11:50:00Z');
      final encoded = withSnippet.toJson();
      expect(encoded['snippet'], sampleSnippet);
      expect(InboxEntry.fromJson(encoded), withSnippet);

      final withoutSnippet = withSnippet.copyWith(snippet: '');
      expect(withoutSnippet.toJson().containsKey('snippet'), isFalse);
      expect(InboxEntry.fromJson(withoutSnippet.toJson())?.snippet, isEmpty);
    });

    test('reconcileInboxWithRoom seeds live snippet on new entry, backfills existing, preserves existing when live snippet is empty, and drops snippets for done', () {
      // 1. New blocked/error entry created from live RoomAgent carries
      // agent.snippet; done entries never store snippets.
      final initialRoom = _room(
        agents: [
          _agent(
            'p1',
            AgentState.blocked,
            kind: AgentBlockedKind.permission,
            title: 'fix auth',
            app: 'claude',
            msg: 'Allow push?',
            since: '2026-12-05T11:50:00Z',
            snippet: sampleSnippet,
          ),
          _agent(
            'p2',
            AgentState.error,
            title: 'run tests',
            since: '2026-12-05T11:51:00Z',
          ),
          _agent(
            'p3',
            AgentState.done,
            title: 'build release',
            since: '2026-12-05T11:52:00Z',
            snippet: 'All 42 tests passed',
          ),
        ],
      );
      var entries = reconcileInboxWithRoom(const [], initialRoom, now: baseNow);
      expect(entries, hasLength(3));
      final p1Initial = entries.firstWhere((e) => e.tab == 'p1');
      expect(p1Initial.snippet, sampleSnippet);
      expect(p1Initial.toSnapshotAgent().snippet, sampleSnippet);
      expect(entries.firstWhere((e) => e.tab == 'p2').snippet, isEmpty);
      expect(entries.firstWhere((e) => e.tab == 'p3').snippet, isEmpty);

      // 2. Subsequent live refresh with empty snippet on p1 (e.g. stripped
      // under 8KB cap) preserves existing snippet; non-empty snippet on error
      // p2 backfills it; done p3 still gets no snippet even if present.
      final secondRoom = _room(
        agents: [
          _agent(
            'p1',
            AgentState.blocked,
            kind: AgentBlockedKind.permission,
            title: 'updated-title',
            app: 'claude',
            msg: 'Allow push?',
            since: '2026-12-05T11:50:00Z',
          ),
          _agent(
            'p2',
            AgentState.error,
            title: 'run tests',
            since: '2026-12-05T11:51:00Z',
            snippet: 'FAIL internal/node\nexit status 1',
          ),
          _agent(
            'p3',
            AgentState.done,
            title: 'build release',
            since: '2026-12-05T11:52:00Z',
            snippet: 'Still ignored for done',
          ),
        ],
      );
      entries = reconcileInboxWithRoom(entries, secondRoom, now: baseNow);
      final p1After = entries.firstWhere((e) => e.tab == 'p1');
      final p2After = entries.firstWhere((e) => e.tab == 'p2');
      final p3After = entries.firstWhere((e) => e.tab == 'p3');
      expect(p1After.title, 'updated-title');
      expect(p1After.snippet, sampleSnippet);
      expect(p2After.snippet, 'FAIL internal/node\nexit status 1');
      expect(p3After.snippet, isEmpty);
    });

    test('reconcileInboxWithRoom clears stale snippet on existing done entry', () {
      final existing = [
        _entry(
          'p-done',
          state: AgentState.done,
          title: 'old-done',
          snippet: 'stale terminal tail',
          since: '2026-12-05T11:50:00Z',
        ),
      ];
      final room = _room(
        agents: [
          _agent(
            'p-done',
            AgentState.done,
            title: 'old-done',
            since: '2026-12-05T11:50:00Z',
            snippet: 'even if node still sent one',
          ),
        ],
      );

      final reconciled = reconcileInboxWithRoom(existing, room, now: baseNow);
      expect(reconciled, hasLength(1));
      expect(reconciled.single.snippet, isEmpty);
    });

    test('reconcileInboxWithRoom preserves existing snippet across live refreshes', () {
      final existing = [
        _entry('p1', state: AgentState.blocked, kind: AgentBlockedKind.permission, title: 'old-title', snippet: sampleSnippet, since: '2026-12-05T11:50:00Z'),
      ];
      final room = _room(
        agents: [
          _agent('p1', AgentState.blocked, kind: AgentBlockedKind.permission, title: 'updated-title', app: 'claude', msg: 'Allow push?', since: '2026-12-05T11:50:00Z'),
        ],
      );

      final reconciled = reconcileInboxWithRoom(existing, room, now: baseNow);
      expect(reconciled, hasLength(1));
      expect(reconciled.single.title, 'updated-title');
      expect(reconciled.single.snippet, sampleSnippet);
    });

    test('ingestDeliveredPushAlerts sets snippet on new entry and backfills live-first entry', () {
      // 1. Live RoomInfo creates entry first without a snippet.
      final liveFirst = [
        _entry('p1', state: AgentState.blocked, kind: AgentBlockedKind.permission, title: 'fix auth', since: '2026-12-05T11:50:00Z', status: InboxItemStatus.read, readAt: baseNow),
        _entry('p2', state: AgentState.error, title: 'build'),
      ];

      final alerts = [
        _push('env-1', 'p1', 'blocked', kind: 'permission', snippet: sampleSnippet, since: '2026-12-05T11:50:00Z', receivedAt: baseNow),
        _push('env-2', 'p2', 'error', snippet: 'exit status 1\nFAIL internal/node', receivedAt: baseNow),
        _push('env-3', 'p3', 'blocked', node: 'build-box', kind: 'question', snippet: '1. Option A\n2. Option B', since: '2026-12-05T11:55:00Z', receivedAt: baseNow),
        _push('env-4', 'p4', 'done', node: 'build-box', snippet: 'Done snippet ignored', since: '2026-12-05T11:56:00Z', receivedAt: baseNow),
      ];

      final next = ingestDeliveredPushAlerts(
        liveFirst,
        alerts,
        roomId: 'room-1',
        now: baseNow,
      );
      expect(next, hasLength(4));

      final byId = {for (final e in next) e.id: e};
      // Live-first entry gets snippet backfilled while preserving read status.
      final p1 = byId['workstation-a:p1:blocked:2026-12-05T11:50:00Z']!;
      expect(p1.snippet, sampleSnippet);
      expect(p1.status, InboxItemStatus.read);

      // Empty-since live match also gets snippet backfilled without duplicating.
      final p2 = byId['workstation-a:p2:error:live']!;
      expect(p2.snippet, 'exit status 1\nFAIL internal/node');

      // Brand new push-only alert carries its snippet.
      final p3 = byId['build-box:p3:blocked:2026-12-05T11:55:00Z']!;
      expect(p3.snippet, '1. Option A\n2. Option B');

      // Done push alert drops snippet.
      final p4 = byId['build-box:p4:done:2026-12-05T11:56:00Z']!;
      expect(p4.snippet, isEmpty);
    });
  });

  group('dismissInboxAlerts and inboxEntryMatchesAlertId', () {
    test('matches entries by computed envelope ID or push-id fallback', () {
      const roomId = 'hazy-gecko-59';
      final withSince = _entry('pane-1', state: AgentState.blocked, kind: AgentBlockedKind.permission, since: '2026-12-04T12:00:00Z');
      final expectedId = computeAlertEnvelopeId(
        roomId: roomId,
        nodeName: 'workstation-a',
        tab: 'pane-1',
        state: 'blocked',
        since: '2026-12-04T12:00:00Z',
      );
      expect(
        inboxEntryMatchesAlertId(withSince, roomId: roomId, alertId: expectedId),
        isTrue,
      );
      expect(
        inboxEntryMatchesAlertId(
          withSince,
          roomId: 'other-room',
          alertId: expectedId,
        ),
        isFalse,
      );
      expect(
        inboxEntryMatchesAlertId(withSince, roomId: roomId, alertId: 'wrong'),
        isFalse,
      );

      // Push-only fallback without `since`.
      final pushOnly = _entry('pane-2', id: 'workstation-a:pane-2:error:push:opaque-alert-id', state: AgentState.error);
      expect(
        inboxEntryMatchesAlertId(
          pushOnly,
          roomId: roomId,
          alertId: 'opaque-alert-id',
          nodeName: 'workstation-a',
        ),
        isTrue,
      );
      expect(
        inboxEntryMatchesAlertId(
          pushOnly,
          roomId: roomId,
          alertId: 'opaque-alert-id',
          nodeName: 'workstation-b',
        ),
        isFalse,
      );
      expect(
        inboxEntryMatchesAlertId(
          pushOnly,
          roomId: roomId,
          alertId: 'other-alert-id',
        ),
        isFalse,
      );
    });

    test('marks matching entries read and resolved without touching unrelated, cross-node, or newer alerts', () {
      const roomId = 'room-1';
      const oldSince = '2026-12-05T11:00:00Z';
      const newSince = '2026-12-05T11:05:00Z';
      final oldAlertId = computeAlertEnvelopeId(
        roomId: roomId,
        nodeName: 'workstation-a',
        tab: 'tab-1',
        state: 'blocked',
        since: oldSince,
      );

      final existingReadTime = DateTime.utc(2026, 12, 5, 11, 1);
      final entries = [
        _entry('tab-1', state: AgentState.blocked, kind: AgentBlockedKind.permission, since: oldSince),
        _entry('tab-1', state: AgentState.blocked, kind: AgentBlockedKind.question, since: newSince),
        _entry('tab-2', id: 'workstation-a:tab-2:error:push:env-push-2', state: AgentState.error, status: InboxItemStatus.read, readAt: existingReadTime),
      ];

      final dismissAt = DateTime.utc(2026, 12, 5, 11, 10);

      // Cross-node dismissal with matching alert ID must NOT touch workstation-a.
      final wrongNode = dismissInboxAlerts(
        entries,
        roomId: roomId,
        dismissed: [
          (id: oldAlertId, node: 'workstation-b'),
          (id: 'env-push-2', node: 'workstation-b'),
        ],
        now: dismissAt,
      );
      expect(identical(wrongNode, entries), isTrue);

      final next = dismissInboxAlerts(
        entries,
        roomId: roomId,
        dismissed: [
          (id: oldAlertId, node: 'workstation-a'),
          (id: 'env-push-2', node: 'workstation-a'),
        ],
        now: dismissAt,
      );

      final byId = {for (final e in next) e.id: e};
      final dismissedOld = byId['workstation-a:tab-1:blocked:$oldSince']!;
      expect(dismissedOld.status, InboxItemStatus.read);
      expect(dismissedOld.readAt, dismissAt);
      expect(dismissedOld.resolvedAt, dismissAt);

      // Newer alert on the same tab stays untouched.
      final keptNew = byId['workstation-a:tab-1:blocked:$newSince']!;
      expect(keptNew.status, InboxItemStatus.unread);
      expect(keptNew.resolvedAt, isNull);

      // Already-read unresolved entry preserves readAt and gets resolvedAt stamped.
      final pushEntry = byId['workstation-a:tab-2:error:push:env-push-2']!;
      expect(pushEntry.status, InboxItemStatus.read);
      expect(pushEntry.readAt, existingReadTime);
      expect(pushEntry.resolvedAt, dismissAt);

      // Second call with same targets is a no-op returning the same list reference.
      final again = dismissInboxAlerts(
        next,
        roomId: roomId,
        dismissed: [
          (id: oldAlertId, node: 'workstation-a'),
          (id: 'env-push-2', node: 'workstation-a'),
        ],
        now: dismissAt.add(const Duration(seconds: 5)),
      );
      expect(identical(again, next), isTrue);
    });

    test('InboxProjectionItem equality distinguishes offline from sleeping', () {
      final entry = _entry('p1', node: 'sandbox', since: '2026-12-05T11:00:00Z');
      final offlineItem = InboxProjectionItem(
        entry: entry,
        liveNode: const RoomNode(name: 'sandbox', status: NodeStatus.offline),
        liveAgent: null,
        isLiveAlert: false,
      );
      final sleepingItem = InboxProjectionItem(
        entry: entry,
        liveNode: const RoomNode(name: 'sandbox', status: NodeStatus.sleeping),
        liveAgent: null,
        isLiveAlert: false,
      );
      final sleepingItemCopy = InboxProjectionItem(
        entry: entry,
        liveNode: const RoomNode(name: 'sandbox', status: NodeStatus.sleeping),
        liveAgent: null,
        isLiveAlert: false,
      );

      expect(offlineItem, isNot(equals(sleepingItem)));
      expect(sleepingItem, equals(sleepingItemCopy));
      expect(sleepingItem.hashCode, equals(sleepingItemCopy.hashCode));
    });
  });

  test('projectInbox partitions live blocked/error into needsActionItems and remaining into recentItems newest-first', () {
    final now = DateTime.utc(2026, 12, 28, 12, 0);
    const room = RoomInfo(
      room: 'calm-otter-42',
      self: 'dev',
      nodes: [
        RoomNode(
          name: 'workstation-a',
          status: NodeStatus.online,
          agents: [
            RoomAgent(
              tab: 't-blk',
              title: 'Approve push',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                since: '2026-12-28T11:55:00Z',
              ),
              since: '2026-12-28T11:55:00Z',
            ),
            RoomAgent(
              tab: 't-err',
              title: 'Build failed',
              status: AgentStatus(
                state: AgentState.error,
                since: '2026-12-28T11:56:00Z',
              ),
              since: '2026-12-28T11:56:00Z',
            ),
            RoomAgent(
              tab: 't-done',
              title: 'Tests green',
              status: AgentStatus(
                state: AgentState.done,
                since: '2026-12-28T11:57:00Z',
              ),
              since: '2026-12-28T11:57:00Z',
            ),
          ],
        ),
      ],
    );
    final entries = [
      ...reconcileInboxWithRoom(const [], room, now: now),
      InboxEntry(
        id: 'workstation-a:t-old:done:2026-12-28T11:00:00Z',
        nodeName: 'workstation-a',
        tab: 't-old',
        alertState: AgentState.done,
        title: 'Earlier completion',
        since: '2026-12-28T11:00:00Z',
        receivedAt: DateTime.utc(2026, 12, 28, 11, 0),
        status: InboxItemStatus.read,
        readAt: DateTime.utc(2026, 12, 28, 11, 5),
        resolvedAt: DateTime.utc(2026, 12, 28, 11, 5),
      ),
    ];

    final projection = projectInbox(room, entries);
    expect(projection.needsActionItems.map((e) => e.entry.tab), ['t-blk', 't-err']);
    expect(projection.recentItems.map((e) => e.entry.tab), ['t-done', 't-old']);
    expect(projection.badgeCount, 3);
    expect(projection.isEmpty, isFalse);
  });
}
