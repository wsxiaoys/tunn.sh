import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/core/domain/delivered_push_alert.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/features/push/domain/push_models.dart';
import 'package:conduit/features/room/data/inbox_repository.dart';
import 'package:conduit/features/room/domain/inbox.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter_test/flutter_test.dart';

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
        projection.inboxItems
            .map((e) => '${e.entry.nodeName}:${e.entry.tab}')
            .toList(),
        ['workstation-a:t-blk', 'workstation-a:t-err', 'workstation-a:t-done'],
      );
      expect(projection.unreadCount, 3);
      expect(projection.badgeCount, 3);
      expect(projection.workingCount, 1);
      expect(projection.idleCount, 2);
      expect(projection.inboxItems.first.canArchive, isFalse);
      expect(projection.inboxItems[1].canArchive, isTrue);
      expect(projection.inboxItems[2].canArchive, isTrue);
    });

    test('orders live blocked oldest-first, error newest-first, done newest-first, resolved newest-receivedAt-first', () {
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
        projection.inboxItems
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
    });

    test('preserves read status across room updates, stamps resolvedAt on recovery, and counts live read blocked in badge', () {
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

      // Live read blocked STILL counts toward badge; live read done does not.
      final projRead = projectInbox(initialRoom, entries);
      expect(projRead.unreadCount, 0);
      expect(projRead.badgeCount, 1);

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
    test('mark read/unread, archive/unarchive, markTabInboxEntriesRead, archiveReadResolved', () {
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

      var list = markTabInboxEntriesRead(
        [e1, e2],
        nodeName: 'n1',
        tab: 't1',
        now: baseNow,
      );
      expect(list[0].status, InboxItemStatus.read);
      expect(list[0].readAt, baseNow);
      expect(list[1].status, InboxItemStatus.unread);

      // Archive read+resolved only archives e1 (not unread/unresolved e2).
      list = archiveReadResolvedInboxEntries(list, now: baseNow);
      expect(list[0].status, InboxItemStatus.archived);
      expect(list[0].archivedAt, baseNow);
      expect(list[1].status, InboxItemStatus.unread);

      // Unarchive as unread clears readAt and archivedAt.
      list = unarchiveInboxEntry(list, e1.id, asUnread: true, now: baseNow);
      expect(list[0].status, InboxItemStatus.unread);
      expect(list[0].readAt, isNull);
      expect(list[0].archivedAt, isNull);

      // Mark read, archive, then unarchive as read.
      list = markInboxEntryRead(list, e1.id, now: baseNow);
      list = archiveInboxEntry(list, e1.id, now: baseNow);
      list = unarchiveInboxEntry(list, e1.id, now: baseNow);
      expect(list[0].status, InboxItemStatus.read);
      expect(list[0].archivedAt, isNull);

      // Mark unread restores unread.
      list = markInboxEntryUnread(list, e1.id);
      expect(list[0].status, InboxItemStatus.unread);
      expect(list[0].readAt, isNull);
    });

    test('auto-archives read+resolved entries after 1h since max(readAt, resolvedAt)', () {
      final readAt = DateTime.utc(2026, 12, 5, 10, 30);
      final resolvedAt = DateTime.utc(2026, 12, 5, 10, 0);
      final readAndResolved = InboxEntry(
        id: 'n1:t1:done:1',
        nodeName: 'n1',
        tab: 't1',
        alertState: AgentState.done,
        receivedAt: DateTime.utc(2026, 12, 5, 9, 55),
        status: InboxItemStatus.read,
        readAt: readAt,
        resolvedAt: resolvedAt,
      );
      final unreadResolved = InboxEntry(
        id: 'n1:t2:done:2',
        nodeName: 'n1',
        tab: 't2',
        alertState: AgentState.done,
        receivedAt: DateTime.utc(2026, 12, 5, 9, 0),
        resolvedAt: DateTime.utc(2026, 12, 5, 9, 5),
      );
      final readUnresolved = InboxEntry(
        id: 'n1:t3:error:3',
        nodeName: 'n1',
        tab: 't3',
        alertState: AgentState.error,
        receivedAt: DateTime.utc(2026, 12, 5, 9, 0),
        status: InboxItemStatus.read,
        readAt: DateTime.utc(2026, 12, 5, 9, 5),
      );

      // 59m after max(readAt, resolvedAt) -> NOT yet auto-archived.
      final before = applyInboxHousekeeping(
        [readAndResolved, unreadResolved, readUnresolved],
        now: DateTime.utc(2026, 12, 5, 11, 29),
      );
      expect(
        before.firstWhere((e) => e.id == readAndResolved.id).status,
        InboxItemStatus.read,
      );

      // 60m after max(readAt, resolvedAt) -> auto-archived; others untouched.
      final atOneHour = DateTime.utc(2026, 12, 5, 11, 30);
      final after = applyInboxHousekeeping(
        [readAndResolved, unreadResolved, readUnresolved],
        now: atOneHour,
      );
      expect(
        after.firstWhere((e) => e.id == readAndResolved.id).status,
        InboxItemStatus.archived,
      );
      expect(
        after.firstWhere((e) => e.id == readAndResolved.id).archivedAt,
        atOneHour,
      );
      expect(
        after.firstWhere((e) => e.id == unreadResolved.id).status,
        InboxItemStatus.unread,
      );
      expect(
        after.firstWhere((e) => e.id == readUnresolved.id).status,
        InboxItemStatus.read,
      );
    });

    test('unarchiving an auto-archived entry resets readAt for a fresh 1h grace window', () {
      final resolvedAt = DateTime.utc(2026, 12, 5, 10);
      final autoArchived = InboxEntry(
        id: 'n1:t1:done:1',
        nodeName: 'n1',
        tab: 't1',
        alertState: AgentState.done,
        receivedAt: DateTime.utc(2026, 12, 5, 9, 50),
        status: InboxItemStatus.archived,
        readAt: DateTime.utc(2026, 12, 5, 10, 5),
        resolvedAt: resolvedAt,
        archivedAt: DateTime.utc(2026, 12, 5, 11, 5),
      );

      final unarchiveTime = DateTime.utc(2026, 12, 5, 12);
      final restored = unarchiveInboxEntry(
        [autoArchived],
        autoArchived.id,
        now: unarchiveTime,
      );
      expect(restored.single.status, InboxItemStatus.read);
      expect(restored.single.readAt, unarchiveTime);
      expect(restored.single.archivedAt, isNull);

      // Immediately after unarchiving and 59m later -> stays read!
      final immediate = applyInboxHousekeeping(restored, now: unarchiveTime);
      expect(immediate.single.status, InboxItemStatus.read);
      final beforeHour = applyInboxHousekeeping(
        restored,
        now: unarchiveTime.add(const Duration(minutes: 59)),
      );
      expect(beforeHour.single.status, InboxItemStatus.read);

      // After another full hour -> auto-archives again.
      final afterHour = applyInboxHousekeeping(
        restored,
        now: unarchiveTime.add(kInboxAutoArchiveAfter),
      );
      expect(afterHour.single.status, InboxItemStatus.archived);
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
      final oldItem = projection.inboxItems.firstWhere(
        (i) => i.entry.id == oldResolved.id,
      );
      final liveItem = projection.inboxItems.firstWhere(
        (i) => i.entry.id == newLive.id,
      );

      expect(oldItem.isLiveAlert, isFalse);
      expect(oldItem.canArchive, isTrue);
      expect(liveItem.isLiveAlert, isTrue);
      expect(liveItem.canArchive, isFalse);
    });

    test('per-tab auto-superseding archives older resolved reminders when a new alert arrives on the same tab', () {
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
      // auto-archives into Archived while new `done` is the single Inbox item.
      entries = reconcileInboxWithRoom(entries, doneRoom, now: t1);
      final proj = projectInbox(doneRoom, entries);
      expect(proj.inboxItems, hasLength(1));
      expect(proj.inboxItems.single.entry.alertState, AgentState.done);
      expect(proj.archivedItems, hasLength(1));
      expect(proj.archivedItems.single.entry.alertState, AgentState.blocked);
      expect(proj.archivedItems.single.entry.archivedAt, t1);
    });

    test('ingestDeliveredPushAlerts supersedes older resolved entries for the same tab', () {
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
      expect(superseded.status, InboxItemStatus.archived);
      expect(superseded.archivedAt, baseNow);
      expect(inserted.status, InboxItemStatus.unread);
    });

    test('auto-purges archived entries older than 7 days and caps archived count at 200', () {
      final expired = InboxEntry(
        id: 'n1:old:done:0',
        nodeName: 'n1',
        tab: 'old',
        alertState: AgentState.done,
        receivedAt: baseNow.subtract(const Duration(days: 8)),
        status: InboxItemStatus.archived,
        archivedAt: baseNow.subtract(const Duration(days: 7)),
      );
      final recentArchived = List<InboxEntry>.generate(
        210,
        (i) => InboxEntry(
          id: 'n1:tab-$i:done:$i',
          nodeName: 'n1',
          tab: 'tab-$i',
          alertState: AgentState.done,
          receivedAt: baseNow.subtract(Duration(minutes: 210 - i)),
          status: InboxItemStatus.archived,
          archivedAt: baseNow.subtract(Duration(minutes: 210 - i)),
        ),
      );

      final result = applyInboxHousekeeping(
        [expired, ...recentArchived],
        now: baseNow,
      );

      expect(result.any((e) => e.id == expired.id), isFalse);
      expect(result, hasLength(kInboxArchivedMaxCount));
      // Newest entry (tab-209) kept; oldest overflow (tab-0..tab-9) dropped.
      expect(result.any((e) => e.tab == 'tab-209'), isTrue);
      expect(result.any((e) => e.tab == 'tab-0'), isFalse);
      expect(result.any((e) => e.tab == 'tab-10'), isTrue);
    });

    test(
      'reconcileInboxWithRoom preserves manually unarchived older entry while a live alert remains active on the same tab',
      () {
        final room = RoomInfo(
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
                  status: const AgentStatus(state: AgentState.done),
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
            status: InboxItemStatus.archived,
            readAt: DateTime.utc(2026, 12, 5, 11, 5),
            resolvedAt: DateTime.utc(2026, 12, 5, 11, 10),
            archivedAt: DateTime.utc(2026, 12, 5, 11, 30),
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

        final restored = unarchiveInboxEntry(
          initial,
          'workstation-a:p1:blocked:2026-12-05T11:00:00Z',
          now: baseNow,
        );
        final afterPoll = reconcileInboxWithRoom(
          restored,
          room,
          now: baseNow.add(const Duration(seconds: 10)),
        );
        final older = afterPoll.firstWhere(
          (e) => e.id == 'workstation-a:p1:blocked:2026-12-05T11:00:00Z',
        );
        expect(older.status, InboxItemStatus.read);
        expect(older.archivedAt, isNull);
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

    test('DeliveredPushAlert.fromWire preserves multiline snippet and trims outer whitespace', () {
      final alert = DeliveredPushAlert.fromWire(<String, Object?>{
        'id': 'env-snip-1',
        'room': 'room-1',
        'node': 'workstation-a',
        'tab': 'p1',
        'state': 'blocked',
        'kind': 'permission',
        'title': 'fix auth',
        'app': 'claude',
        'msg': 'Allow push?',
        'snippet': '  $sampleSnippet\n  ',
        'since': '2026-12-05T11:50:00Z',
        'received_at': '2026-12-05T11:50:01Z',
      });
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
          since: '',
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
          since: '',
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
}
