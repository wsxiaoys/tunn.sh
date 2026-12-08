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

void main() {
  final baseNow = DateTime.utc(2026, 12, 5, 12, 0, 0);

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
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'blocked-agent',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
                since: '2026-12-05T10:00:00Z',
              ),
              RoomAgent(
                tab: 't-err',
                title: 'error-agent',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-05T10:05:00Z',
              ),
              RoomAgent(
                tab: 't-done',
                title: 'done-agent',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T10:10:00Z',
              ),
              RoomAgent(
                tab: 't-work-1',
                title: 'working-1',
                status: AgentStatus(state: AgentState.working),
              ),
              RoomAgent(
                tab: 't-idle-1',
                title: 'idle-1',
                status: AgentStatus(state: AgentState.idle),
              ),
              RoomAgent(
                tab: 't-idle-2',
                title: 'idle-2',
                status: AgentStatus(state: AgentState.idle),
              ),
            ],
          ),
          RoomNode(
            name: 'offline-box',
            online: false,
            agents: [
              RoomAgent(
                tab: 't-off',
                title: 'offline-blocked',
                status: AgentStatus(state: AgentState.blocked),
                since: '2026-12-05T09:00:00Z',
              ),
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
        projection.allItems
            .map((e) => '${e.entry.nodeName}:${e.entry.tab}')
            .toList(),
        ['workstation-a:t-done', 'workstation-a:t-err', 'workstation-a:t-blk'],
      );
      expect(projection.unreadCount, 3);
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
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'zebra',
            online: true,
            agents: [
              RoomAgent(
                tab: 'b-new',
                status: AgentStatus(state: AgentState.blocked),
                since: '2026-12-05T11:00:00Z',
              ),
              RoomAgent(
                tab: 'b-tie',
                status: AgentStatus(state: AgentState.blocked),
                since: '2026-12-05T10:00:00Z',
              ),
              RoomAgent(
                tab: 'e-old',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-05T09:00:00Z',
              ),
              RoomAgent(
                tab: 'e-new',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-05T12:00:00Z',
              ),
              RoomAgent(
                tab: 'd-old',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T08:00:00Z',
              ),
              RoomAgent(
                tab: 'd-new',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T11:30:00Z',
              ),
            ],
          ),
          RoomNode(
            name: 'alpha',
            online: true,
            agents: [
              RoomAgent(
                tab: 'b-tie',
                status: AgentStatus(state: AgentState.blocked),
                since: '2026-12-05T10:00:00Z',
              ),
              RoomAgent(
                tab: 'b-oldest',
                status: AgentStatus(state: AgentState.blocked),
                since: '2026-12-05T09:30:00Z',
              ),
              RoomAgent(
                tab: 'd-empty-since',
                status: AgentStatus(state: AgentState.done),
              ),
            ],
          ),
        ],
      );

      final resolvedOlder = InboxEntry(
        id: 'devbox:r-old:done:2026-12-05T07:00:00Z',
        nodeName: 'devbox',
        tab: 'r-old',
        alertState: AgentState.done,
        since: '2026-12-05T07:00:00Z',
        receivedAt: DateTime.utc(2026, 12, 5, 11, 10),
        resolvedAt: DateTime.utc(2026, 12, 5, 11, 15),
      );
      final resolvedNewer = InboxEntry(
        id: 'devbox:r-new:blocked:2026-12-05T07:30:00Z',
        nodeName: 'devbox',
        tab: 'r-new',
        alertState: AgentState.blocked,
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
      // All tab is sorted chronologically newest-first (by parsed `since` when
      // non-empty else `receivedAt`).
      expect(
        projection.allItems
            .map((e) => '${e.entry.nodeName}:${e.entry.tab}')
            .toList(),
        [
          'alpha:d-empty-since', // receivedAt 12:00:00Z
          'zebra:e-new', // since 12:00:00Z
          'zebra:d-new', // since 11:30:00Z
          'zebra:b-new', // since 11:00:00Z
          'alpha:b-tie', // since 10:00:00Z
          'zebra:b-tie', // since 10:00:00Z
          'alpha:b-oldest', // since 09:30:00Z
          'zebra:e-old', // since 09:00:00Z
          'zebra:d-old', // since 08:00:00Z
          'devbox:r-new', // since 07:30:00Z
          'devbox:r-old', // since 07:00:00Z
        ],
      );
    });

    test('preserves read status across room updates, keeps live read blocked in Unread & badge until resolved, then auto-clears', () {
      const initialRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'Original title',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  msg: 'Allow?',
                ),
                since: '2026-12-05T11:50:00Z',
              ),
              RoomAgent(
                tab: 't-done',
                title: 'Build',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T11:55:00Z',
              ),
            ],
          ),
        ],
      );

      var entries = reconcileInboxWithRoom(const [], initialRoom, now: baseNow);
      entries = markAllInboxRead(entries, now: baseNow);

      // Live read blocked STILL stays in Unread & counts toward badge;
      // live read done leaves Unread and does not count toward badge.
      final projRead = projectInbox(initialRoom, entries);
      expect(projRead.unreadItems.map((i) => i.entry.tab), ['t-blk']);
      expect(projRead.unreadCount, 1);
      expect(projRead.badgeCount, 1);
      expect(projRead.hasMarkableUnreadItems, isFalse);
      expect(projRead.allItems, hasLength(2));

      // Update metadata on blocked; move done to working.
      const updatedRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'Updated title',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  msg: 'Allow updated?',
                ),
                since: '2026-12-05T11:50:00Z',
              ),
              RoomAgent(
                tab: 't-done',
                title: 'Build',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-05T12:01:00Z',
              ),
            ],
          ),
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
      const resolvedRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'Updated title',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-05T12:02:00Z',
              ),
              RoomAgent(
                tab: 't-done',
                title: 'Build',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-05T12:01:00Z',
              ),
            ],
          ),
        ],
      );
      final t2 = baseNow.add(const Duration(minutes: 2));
      entries = reconcileInboxWithRoom(entries, resolvedRoom, now: t2);
      final projResolved = projectInbox(resolvedRoom, entries);
      expect(projResolved.unreadItems, isEmpty);
      expect(projResolved.badgeCount, 0);
      expect(projResolved.allItems, hasLength(2));
    });

    test('online alert resolution auto-marks unread blocked/error/done entries read on working, idle, or closed tab', () {
      const initialRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'Approve deploy',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
                since: '2026-12-05T11:50:00Z',
              ),
              RoomAgent(
                tab: 't-err',
                title: 'Tests failed',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-05T11:52:00Z',
              ),
              RoomAgent(
                tab: 't-done',
                title: 'Build finished',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T11:54:00Z',
              ),
            ],
          ),
        ],
      );

      var entries = reconcileInboxWithRoom(const [], initialRoom, now: baseNow);
      expect(projectInbox(initialRoom, entries).unreadCount, 3);
      expect(projectInbox(initialRoom, entries).badgeCount, 3);

      // Node remains online: t-blk -> working, t-err -> idle, t-done -> closed.
      const resolvedRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'Approve deploy',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-05T12:01:00Z',
              ),
              RoomAgent(
                tab: 't-err',
                title: 'Tests failed',
                status: AgentStatus(state: AgentState.idle),
                since: '2026-12-05T12:01:00Z',
              ),
            ],
          ),
        ],
      );

      final t1 = baseNow.add(const Duration(minutes: 1));
      entries = reconcileInboxWithRoom(entries, resolvedRoom, now: t1);
      final proj = projectInbox(resolvedRoom, entries);

      expect(proj.unreadItems, isEmpty);
      expect(proj.badgeCount, 0);
      expect(proj.allItems, hasLength(3));
      for (final entry in entries) {
        expect(entry.status, InboxItemStatus.read);
        expect(entry.readAt, t1);
        expect(entry.resolvedAt, t1);
      }
    });

    test('offline node preserves unread and resolvedAt == null, then reconciles on reconnect or manual read', () {
      const liveRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'Approve deploy',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
                since: '2026-12-05T11:50:00Z',
              ),
              RoomAgent(
                tab: 't-err',
                title: 'Tests failed',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-05T11:52:00Z',
              ),
              RoomAgent(
                tab: 't-done',
                title: 'Build finished',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T11:54:00Z',
              ),
            ],
          ),
        ],
      );

      var entries = reconcileInboxWithRoom(const [], liveRoom, now: baseNow);

      // Node goes offline: all 3 stay unread with resolvedAt == null and
      // remain in Unread with canMarkRead == true.
      const offlineRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [RoomNode(name: 'workstation-a', online: false)],
      );
      final tOffline = baseNow.add(const Duration(minutes: 1));
      entries = reconcileInboxWithRoom(entries, offlineRoom, now: tOffline);
      final offlineProj = projectInbox(offlineRoom, entries);
      expect(offlineProj.unreadCount, 3);
      expect(offlineProj.badgeCount, 3);
      for (final item in offlineProj.unreadItems) {
        expect(item.entry.status, InboxItemStatus.unread);
        expect(item.entry.resolvedAt, isNull);
        expect(item.canMarkRead, isTrue);
      }

      // Node absent from room.nodes behaves identically to offline.
      const absentRoom = RoomInfo(room: 'room-1', self: 'dev', nodes: []);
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
      const reconnectRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'Approve deploy',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-05T12:05:00Z',
              ),
              RoomAgent(
                tab: 't-err',
                title: 'Tests failed',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-05T11:52:00Z',
              ),
            ],
          ),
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
      expect(reconnectProj.allItems, hasLength(3));
    });

    test('manually marking an already-resolved entry unread is preserved across online updates until superseded by a brand-new live alert on the same tab', () {
      const initialRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'Deploy',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T11:50:00Z',
              ),
            ],
          ),
        ],
      );
      var entries = reconcileInboxWithRoom(const [], initialRoom, now: baseNow);

      // Agent moves to working -> auto-marks read + resolvedAt stamped.
      const workingRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'Deploy',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-05T12:01:00Z',
              ),
            ],
          ),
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

      const closedRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [RoomNode(name: 'workstation-a', online: true)],
      );
      final t3 = baseNow.add(const Duration(minutes: 3));
      entries = reconcileInboxWithRoom(entries, closedRoom, now: t3);
      expect(entries.single.status, InboxItemStatus.unread);
      expect(entries.single.readAt, isNull);

      // Brand-new live alert on the same (node, tab) supersedes it to read.
      const newAlertRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'Deploy',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-05T12:04:00Z',
              ),
            ],
          ),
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
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'online-box',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'Build',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-05T12:00:00Z',
              ),
            ],
          ),
          RoomNode(name: 'offline-box', online: false),
        ],
      );

      final alerts = [
        DeliveredPushAlert(
          id: 'env-online-recovered',
          room: 'room-1',
          node: 'online-box',
          tab: 't-1',
          state: 'error',
          title: 'Build',
          since: '2026-12-05T11:50:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 50, 2),
        ),
        DeliveredPushAlert(
          id: 'env-offline',
          room: 'room-1',
          node: 'offline-box',
          tab: 't-2',
          state: 'blocked',
          kind: 'permission',
          title: 'Deploy',
          since: '2026-12-05T11:55:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 55, 2),
        ),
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
      expect(proj.allItems, hasLength(2));
    });
  });

  group('ingestDeliveredPushAlerts', () {
    test('filters by room/state and deduplicates against existing live entries', () {
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'Live blocker',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
                since: '2026-12-05T11:50:00Z',
              ),
              RoomAgent(
                tab: 't-empty',
                title: 'Live empty since',
                status: AgentStatus(state: AgentState.done),
              ),
            ],
          ),
        ],
      );

      var entries = reconcileInboxWithRoom(const [], room, now: baseNow);
      entries = markAllInboxRead(entries, now: baseNow);

      final alerts = [
        // Duplicate of live t-1 (same canonical id) -> ignored
        DeliveredPushAlert(
          id: 'env-dup',
          room: 'room-1',
          node: 'workstation-a',
          tab: 't-1',
          state: 'blocked',
          kind: 'permission',
          since: '2026-12-05T11:50:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 50, 5),
        ),
        // Duplicate of live empty-since t-empty -> ignored
        DeliveredPushAlert(
          id: 'env-empty-dup',
          room: 'room-1',
          node: 'workstation-a',
          tab: 't-empty',
          state: 'done',
          since: '',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 51),
        ),
        // Wrong room -> ignored
        DeliveredPushAlert(
          id: 'env-other-room',
          room: 'room-other',
          node: 'workstation-a',
          tab: 't-9',
          state: 'error',
          since: '2026-12-05T11:52:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 52),
        ),
        // Non-alert state -> ignored
        DeliveredPushAlert(
          id: 'env-working',
          room: 'room-1',
          node: 'workstation-a',
          tab: 't-8',
          state: 'working',
          since: '2026-12-05T11:53:00Z',
        ),
        // New background alert whose agent already recovered -> inserted as unread!
        DeliveredPushAlert(
          id: 'env-bg',
          room: 'room-1',
          node: 'devbox',
          tab: 't-bg',
          state: 'error',
          title: 'Migration failed',
          app: 'codex',
          msg: 'Exit code 1',
          since: '2026-12-05T11:40:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 40, 2),
        ),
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
      final e1 = InboxEntry(
        id: 'n1:t1:done:2026-12-05T10:00:00Z',
        nodeName: 'n1',
        tab: 't1',
        alertState: AgentState.done,
        since: '2026-12-05T10:00:00Z',
        receivedAt: DateTime.utc(2026, 12, 5, 10, 0),
        resolvedAt: DateTime.utc(2026, 12, 5, 10, 5),
      );
      final e2 = InboxEntry(
        id: 'n1:t2:error:2026-12-05T10:01:00Z',
        nodeName: 'n1',
        tab: 't2',
        alertState: AgentState.error,
        since: '2026-12-05T10:01:00Z',
        receivedAt: DateTime.utc(2026, 12, 5, 10, 1),
      );
      final e3 = InboxEntry(
        id: 'n1:t3:blocked:2026-12-05T10:02:00Z',
        nodeName: 'n1',
        tab: 't3',
        alertState: AgentState.blocked,
        since: '2026-12-05T10:02:00Z',
        receivedAt: DateTime.utc(2026, 12, 5, 10, 2),
      );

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
      final unreadOldResolved = InboxEntry(
        id: 'n1:t-unread:done:1',
        nodeName: 'n1',
        tab: 't-unread',
        alertState: AgentState.done,
        receivedAt: baseNow.subtract(const Duration(days: 10)),
        resolvedAt: baseNow.subtract(const Duration(days: 10)),
      );
      final stillLiveReadOld = InboxEntry(
        id: 'n1:t-live-read:done:2',
        nodeName: 'n1',
        tab: 't-live-read',
        alertState: AgentState.done,
        receivedAt: baseNow.subtract(const Duration(days: 10)),
        status: InboxItemStatus.read,
        readAt: baseNow.subtract(const Duration(days: 9)),
      );
      final resolvedReadExpired = InboxEntry(
        id: 'n1:t-expired:done:3',
        nodeName: 'n1',
        tab: 't-expired',
        alertState: AgentState.done,
        receivedAt: baseNow.subtract(const Duration(days: 8)),
        status: InboxItemStatus.read,
        readAt: oldAnchor,
        resolvedAt: baseNow.subtract(const Duration(days: 8)),
      );
      final resolvedReadKeptByRecentReadAt = InboxEntry(
        id: 'n1:t-recent-read:done:4',
        nodeName: 'n1',
        tab: 't-recent-read',
        alertState: AgentState.done,
        receivedAt: baseNow.subtract(const Duration(days: 10)),
        status: InboxItemStatus.read,
        readAt: baseNow.subtract(const Duration(days: 6, hours: 23)),
        resolvedAt: baseNow.subtract(const Duration(days: 9)),
      );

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
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'New live alert',
                status: AgentStatus(state: AgentState.blocked),
              ),
            ],
          ),
        ],
      );

      final oldResolved = InboxEntry(
        id: 'workstation-a:t-1:blocked:push:env-old',
        nodeName: 'workstation-a',
        tab: 't-1',
        alertState: AgentState.blocked,
        title: 'Old resolved alert',
        receivedAt: DateTime.utc(2026, 12, 5, 11),
        resolvedAt: DateTime.utc(2026, 12, 5, 11, 10),
      );
      final newLive = InboxEntry(
        id: 'workstation-a:t-1:blocked:live',
        nodeName: 'workstation-a',
        tab: 't-1',
        alertState: AgentState.blocked,
        title: 'New live alert',
        receivedAt: baseNow,
      );

      final projection = projectInbox(room, [oldResolved, newLive]);
      final oldItem = projection.allItems.firstWhere(
        (i) => i.entry.id == oldResolved.id,
      );
      final liveItem = projection.allItems.firstWhere(
        (i) => i.entry.id == newLive.id,
      );

      expect(oldItem.isLiveAlert, isFalse);
      expect(oldItem.canMarkRead, isTrue);
      expect(liveItem.isLiveAlert, isTrue);
      expect(liveItem.canMarkRead, isFalse);
    });

    test('per-tab auto-superseding marks older unread resolved reminders read when a new alert arrives on the same tab', () {
      const blockedRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'Deploy',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
                since: '2026-12-05T11:50:00Z',
              ),
            ],
          ),
        ],
      );
      const doneRoom = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'Deploy',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T11:58:00Z',
              ),
            ],
          ),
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
      expect(proj.allItems, hasLength(2));
      final superseded = proj.allItems.firstWhere(
        (i) => i.entry.alertState == AgentState.blocked,
      );
      expect(superseded.entry.status, InboxItemStatus.read);
      expect(superseded.entry.readAt, t1);
    });

    test('ingestDeliveredPushAlerts marks older unread resolved entries for the same tab read', () {
      final oldResolved = InboxEntry(
        id: 'workstation-a:t-1:blocked:2026-12-05T11:30:00Z',
        nodeName: 'workstation-a',
        tab: 't-1',
        alertState: AgentState.blocked,
        since: '2026-12-05T11:30:00Z',
        receivedAt: DateTime.utc(2026, 12, 5, 11, 30),
        resolvedAt: DateTime.utc(2026, 12, 5, 11, 35),
      );
      final newerPush = DeliveredPushAlert(
        id: 'env-2',
        room: 'room-1',
        node: 'workstation-a',
        tab: 't-1',
        state: 'done',
        since: '2026-12-05T11:50:00Z',
        receivedAt: DateTime.utc(2026, 12, 5, 11, 50),
      );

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
      final expired = InboxEntry(
        id: 'n1:old:done:0',
        nodeName: 'n1',
        tab: 'old',
        alertState: AgentState.done,
        receivedAt: baseNow.subtract(const Duration(days: 8)),
        status: InboxItemStatus.read,
        readAt: baseNow.subtract(const Duration(days: 7)),
        resolvedAt: baseNow.subtract(const Duration(days: 7)),
      );
      final recentResolvedRead = List<InboxEntry>.generate(
        210,
        (i) => InboxEntry(
          id: 'n1:tab-$i:done:$i',
          nodeName: 'n1',
          tab: 'tab-$i',
          alertState: AgentState.done,
          receivedAt: baseNow.subtract(Duration(minutes: 210 - i)),
          status: InboxItemStatus.read,
          readAt: baseNow.subtract(Duration(minutes: 210 - i)),
          resolvedAt: baseNow.subtract(Duration(minutes: 210 - i)),
        ),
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
        const room = RoomInfo(
          room: 'room-1',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'workstation-a',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'p1',
                  title: 'deploy',
                  status: AgentStatus(state: AgentState.done),
                  since: '2026-12-05T11:30:00Z',
                ),
              ],
            ),
          ],
        );
        final initial = [
          InboxEntry(
            id: 'workstation-a:p1:blocked:2026-12-05T11:00:00Z',
            nodeName: 'workstation-a',
            tab: 'p1',
            alertState: AgentState.blocked,
            since: '2026-12-05T11:00:00Z',
            receivedAt: DateTime.utc(2026, 12, 5, 11, 0),
            status: InboxItemStatus.read,
            readAt: DateTime.utc(2026, 12, 5, 11, 5),
            resolvedAt: DateTime.utc(2026, 12, 5, 11, 10),
          ),
          InboxEntry(
            id: 'workstation-a:p1:done:2026-12-05T11:30:00Z',
            nodeName: 'workstation-a',
            tab: 'p1',
            alertState: AgentState.done,
            since: '2026-12-05T11:30:00Z',
            receivedAt: DateTime.utc(2026, 12, 5, 11, 30),
            status: InboxItemStatus.unread,
          ),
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

      final entryA = InboxEntry(
        id: 'workstation-a:p1:blocked:2026-12-05T10:00:00Z',
        nodeName: 'workstation-a',
        tab: 'p1',
        alertState: AgentState.blocked,
        blockedKind: AgentBlockedKind.permission,
        title: 'Approve PR',
        app: 'claude',
        workspace: 'ws-1',
        workspaceLabel: 'api',
        cwd: '~/Projects/api/server',
        cwdLabel: 'server',
        msg: 'Run tests?',
        since: '2026-12-05T10:00:00Z',
        receivedAt: baseNow,
        status: InboxItemStatus.read,
        readAt: baseNow,
      );
      final entryB = InboxEntry(
        id: 'devbox:p2:done:2026-12-05T11:00:00Z',
        nodeName: 'devbox',
        tab: 'p2',
        alertState: AgentState.done,
        since: '2026-12-05T11:00:00Z',
        receivedAt: baseNow,
      );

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
      final withSnippet = InboxEntry(
        id: 'workstation-a:p1:blocked:2026-12-05T11:50:00Z',
        nodeName: 'workstation-a',
        tab: 'p1',
        alertState: AgentState.blocked,
        blockedKind: AgentBlockedKind.permission,
        snippet: sampleSnippet,
        since: '2026-12-05T11:50:00Z',
        receivedAt: baseNow,
      );
      final encoded = withSnippet.toJson();
      expect(encoded['snippet'], sampleSnippet);
      expect(InboxEntry.fromJson(encoded), withSnippet);

      final withoutSnippet = withSnippet.copyWith(snippet: '');
      expect(withoutSnippet.toJson().containsKey('snippet'), isFalse);
      expect(InboxEntry.fromJson(withoutSnippet.toJson())?.snippet, isEmpty);
    });

    test('reconcileInboxWithRoom preserves existing snippet across live refreshes', () {
      final existing = [
        InboxEntry(
          id: 'workstation-a:p1:blocked:2026-12-05T11:50:00Z',
          nodeName: 'workstation-a',
          tab: 'p1',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          title: 'old-title',
          snippet: sampleSnippet,
          since: '2026-12-05T11:50:00Z',
          receivedAt: baseNow,
        ),
      ];
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'p1',
                title: 'updated-title',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  msg: 'Allow push?',
                ),
                since: '2026-12-05T11:50:00Z',
              ),
            ],
          ),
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
        InboxEntry(
          id: 'workstation-a:p1:blocked:2026-12-05T11:50:00Z',
          nodeName: 'workstation-a',
          tab: 'p1',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          title: 'fix auth',
          since: '2026-12-05T11:50:00Z',
          receivedAt: baseNow,
          status: InboxItemStatus.read,
          readAt: baseNow,
        ),
        InboxEntry(
          id: 'workstation-a:p2:error:live',
          nodeName: 'workstation-a',
          tab: 'p2',
          alertState: AgentState.error,
          title: 'build',
          receivedAt: baseNow,
        ),
      ];

      final alerts = [
        DeliveredPushAlert(
          id: 'env-1',
          room: 'room-1',
          node: 'workstation-a',
          tab: 'p1',
          state: 'blocked',
          kind: 'permission',
          snippet: sampleSnippet,
          since: '2026-12-05T11:50:00Z',
          receivedAt: baseNow,
        ),
        DeliveredPushAlert(
          id: 'env-2',
          room: 'room-1',
          node: 'workstation-a',
          tab: 'p2',
          state: 'error',
          snippet: 'exit status 1\nFAIL internal/node',
          receivedAt: baseNow,
        ),
        DeliveredPushAlert(
          id: 'env-3',
          room: 'room-1',
          node: 'build-box',
          tab: 'p3',
          state: 'blocked',
          kind: 'question',
          snippet: '1. Option A\n2. Option B',
          since: '2026-12-05T11:55:00Z',
          receivedAt: baseNow,
        ),
      ];

      final next = ingestDeliveredPushAlerts(
        liveFirst,
        alerts,
        roomId: 'room-1',
        now: baseNow,
      );
      expect(next, hasLength(3));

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
    });
  });

  group('dismissInboxAlerts and inboxEntryMatchesAlertId', () {
    test('matches entries by computed envelope ID or push-id fallback', () {
      const roomId = 'hazy-gecko-59';
      final withSince = InboxEntry(
        id: 'workstation-a:pane-1:blocked:2026-12-04T12:00:00Z',
        nodeName: 'workstation-a',
        tab: 'pane-1',
        alertState: AgentState.blocked,
        blockedKind: AgentBlockedKind.permission,
        since: '2026-12-04T12:00:00Z',
        receivedAt: baseNow,
      );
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
      final pushOnly = InboxEntry(
        id: 'workstation-a:pane-2:error:push:opaque-alert-id',
        nodeName: 'workstation-a',
        tab: 'pane-2',
        alertState: AgentState.error,
        receivedAt: baseNow,
      );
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
        InboxEntry(
          id: 'workstation-a:tab-1:blocked:$oldSince',
          nodeName: 'workstation-a',
          tab: 'tab-1',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          since: oldSince,
          receivedAt: baseNow,
        ),
        InboxEntry(
          id: 'workstation-a:tab-1:blocked:$newSince',
          nodeName: 'workstation-a',
          tab: 'tab-1',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.question,
          since: newSince,
          receivedAt: baseNow,
        ),
        InboxEntry(
          id: 'workstation-a:tab-2:error:push:env-push-2',
          nodeName: 'workstation-a',
          tab: 'tab-2',
          alertState: AgentState.error,
          receivedAt: baseNow,
          status: InboxItemStatus.read,
          readAt: existingReadTime,
        ),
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
  });
}
