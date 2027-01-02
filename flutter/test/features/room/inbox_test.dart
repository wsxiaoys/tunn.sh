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
      [
        RoomNode(
          name: node,
          status: online ? NodeStatus.online : NodeStatus.offline,
          agents: agents ?? const [],
        ),
      ],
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

  group('inboxEntryId & formatCompactRelativeTime', () {
    test(
      'uses since, pushEnvelopeId, or live fallback, and formats relative times',
      () {
        expect(
          inboxEntryId(
            nodeName: 'ws',
            tab: 't-1',
            state: AgentState.blocked,
            since: '2026-12-05T10:00:00Z',
            pushEnvelopeId: 'env-1',
          ),
          'ws:t-1:blocked:2026-12-05T10:00:00Z',
        );
        expect(
          inboxEntryId(
            nodeName: 'ws',
            tab: 't-1',
            state: AgentState.error,
            since: '  ',
            pushEnvelopeId: 'env-9',
          ),
          'ws:t-1:error:push:env-9',
        );
        expect(
          inboxEntryId(
            nodeName: 'ws',
            tab: 't-1',
            state: AgentState.done,
            since: '',
          ),
          'ws:t-1:done:live',
        );

        expect(formatCompactRelativeTime('', now: baseNow), '');
        expect(formatCompactRelativeTime('bad', now: baseNow), '');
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
      },
    );
  });

  group('reconcileInboxWithRoom & projectInbox', () {
    test(
      'adds online alerts, ignores offline/working/idle, orders Needs attention by urgency and Recent newest-first',
      () {
        final room = _room(
          nodes: [
            RoomNode(
              name: 'zebra',
              status: NodeStatus.online,
              agents: [
                _agent(
                  'b-new',
                  AgentState.blocked,
                  since: '2026-12-05T11:00:00Z',
                ),
                _agent(
                  'b-tie',
                  AgentState.blocked,
                  since: '2026-12-05T10:00:00Z',
                ),
                _agent(
                  'e-old',
                  AgentState.error,
                  since: '2026-12-05T09:00:00Z',
                ),
                _agent(
                  'e-new',
                  AgentState.error,
                  since: '2026-12-05T12:00:00Z',
                ),
                _agent('d-old', AgentState.done, since: '2026-12-05T08:00:00Z'),
                _agent('d-new', AgentState.done, since: '2026-12-05T11:30:00Z'),
                _agent('w-1', AgentState.working),
                _agent('i-1', AgentState.idle),
                _agent('i-2', AgentState.idle),
              ],
            ),
            RoomNode(
              name: 'alpha',
              status: NodeStatus.online,
              agents: [
                _agent(
                  'b-tie',
                  AgentState.blocked,
                  since: '2026-12-05T10:00:00Z',
                ),
                _agent(
                  'b-oldest',
                  AgentState.blocked,
                  since: '2026-12-05T09:30:00Z',
                ),
                _agent('d-empty', AgentState.done),
              ],
            ),
            RoomNode(
              name: 'offline-box',
              status: NodeStatus.offline,
              agents: [
                _agent(
                  't-off',
                  AgentState.blocked,
                  since: '2026-12-05T09:00:00Z',
                ),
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
        final proj = projectInbox(room, entries);

        expect(proj.workingCount, 1);
        expect(proj.idleCount, 2);
        expect(proj.badgeCount, proj.needsAttentionItems.length);
        expect(proj.needsAttentionItems.first.canMarkRead, isFalse);
        expect(proj.needsAttentionItems.first.isLiveBlocked, isTrue);
        expect(
          proj.needsAttentionItems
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
            'alpha:d-empty',
            'devbox:r-new',
            'devbox:r-old',
          ],
        );
        expect(proj.recentItems, isEmpty);

        // Marking non-blocked items read moves them into Recent sorted
        // chronologically newest-first, while live blocked stays in Needs attention.
        final liveBlockedIds = {
          for (final item in proj.needsAttentionItems)
            if (item.isLiveBlocked) item.entry.id,
        };
        final afterMarkAll = markAllInboxRead(
          entries,
          now: baseNow,
          skipIds: liveBlockedIds,
        );
        final projAfter = projectInbox(room, afterMarkAll);
        expect(projAfter.badgeCount, projAfter.needsAttentionItems.length);
        expect(
          projAfter.needsAttentionItems
              .map((e) => '${e.entry.nodeName}:${e.entry.tab}')
              .toList(),
          ['alpha:b-oldest', 'alpha:b-tie', 'zebra:b-tie', 'zebra:b-new'],
        );
        expect(
          projAfter.recentItems
              .map((e) => '${e.entry.nodeName}:${e.entry.tab}')
              .toList(),
          [
            'alpha:d-empty',
            'zebra:e-new',
            'zebra:d-new',
            'zebra:e-old',
            'zebra:d-old',
            'devbox:r-new',
            'devbox:r-old',
          ],
        );
      },
    );

    test(
      'preserves read status across updates, keeps live read blocked in badge until resolved, and auto-marks online resolutions read',
      () {
        final initialRoom = _room(
          agents: [
            _agent(
              't-blk',
              AgentState.blocked,
              kind: AgentBlockedKind.permission,
              title: 'Orig',
              since: '2026-12-05T11:50:00Z',
            ),
            _agent('t-err', AgentState.error, since: '2026-12-05T11:52:00Z'),
            _agent('t-done', AgentState.done, since: '2026-12-05T11:55:00Z'),
          ],
        );

        var entries = reconcileInboxWithRoom(
          const [],
          initialRoom,
          now: baseNow,
        );
        entries = markInboxEntryRead(
          entries,
          entries.firstWhere((e) => e.tab == 't-blk').id,
          now: baseNow,
        );
        entries = markInboxEntryRead(
          entries,
          entries.firstWhere((e) => e.tab == 't-done').id,
          now: baseNow,
        );

        final projRead = projectInbox(initialRoom, entries);
        expect(projRead.needsAttentionItems.map((i) => i.entry.tab), [
          't-blk',
          't-err',
        ]);
        expect(projRead.recentItems.map((i) => i.entry.tab), ['t-done']);
        expect(projRead.badgeCount, 2);

        // Marking live error read moves it to Recent; marking done unread moves
        // it back to Needs attention.
        final errId = entries.firstWhere((e) => e.tab == 't-err').id;
        final doneId = entries.firstWhere((e) => e.tab == 't-done').id;
        final entriesErrRead = markInboxEntryRead(entries, errId, now: baseNow);
        final projErrRead = projectInbox(initialRoom, entriesErrRead);
        expect(projErrRead.needsAttentionItems.map((i) => i.entry.tab), [
          't-blk',
        ]);
        expect(projErrRead.recentItems.map((i) => i.entry.tab), [
          't-done',
          't-err',
        ]);
        expect(projErrRead.badgeCount, 1);

        final entriesDoneUnread = markInboxEntryUnread(entriesErrRead, doneId);
        final projDoneUnread = projectInbox(initialRoom, entriesDoneUnread);
        expect(projDoneUnread.needsAttentionItems.map((i) => i.entry.tab), [
          't-blk',
          't-done',
        ]);
        expect(projDoneUnread.recentItems.map((i) => i.entry.tab), ['t-err']);
        expect(projDoneUnread.badgeCount, 2);

        // Online resolution: t-blk -> working, t-err -> idle, t-done -> closed.
        final t1 = baseNow.add(const Duration(minutes: 1));
        final resolvedRoom = _room(
          agents: [
            _agent(
              't-blk',
              AgentState.working,
              title: 'Updated',
              since: '2026-12-05T12:01:00Z',
            ),
            _agent('t-err', AgentState.idle, since: '2026-12-05T12:01:00Z'),
          ],
        );
        entries = reconcileInboxWithRoom(entries, resolvedRoom, now: t1);
        final proj = projectInbox(resolvedRoom, entries);
        expect(proj.needsAttentionItems, isEmpty);
        expect(proj.recentItems, hasLength(3));
        expect(proj.badgeCount, 0);
        expect(
          entries.every(
            (e) => e.status == InboxItemStatus.read && e.resolvedAt == t1,
          ),
          isTrue,
        );
      },
    );

    test(
      'offline or absent node preserves unread and resolvedAt == null, then reconciles on reconnect or manual read',
      () {
        final liveRoom = _room(
          agents: [
            _agent(
              't-blk',
              AgentState.blocked,
              kind: AgentBlockedKind.permission,
              since: '2026-12-05T11:50:00Z',
            ),
            _agent('t-err', AgentState.error, since: '2026-12-05T11:52:00Z'),
            _agent('t-done', AgentState.done, since: '2026-12-05T11:54:00Z'),
          ],
        );
        var entries = reconcileInboxWithRoom(const [], liveRoom, now: baseNow);

        // Offline and absent node keep entries unread & unresolved with canMarkRead = true.
        final offlineRoom = _room(online: false);
        entries = reconcileInboxWithRoom(
          entries,
          offlineRoom,
          now: baseNow.add(const Duration(minutes: 1)),
        );
        expect(
          projectInbox(
            offlineRoom,
            entries,
          ).needsAttentionItems.every((i) => i.canMarkRead),
          isTrue,
        );
        entries = reconcileInboxWithRoom(
          entries,
          _room(nodes: const []),
          now: baseNow.add(const Duration(minutes: 2)),
        );
        expect(
          entries.every(
            (e) => e.status == InboxItemStatus.unread && e.resolvedAt == null,
          ),
          isTrue,
        );

        // Manual read while offline stamps resolvedAt on next offline reconcile.
        final tManual = baseNow.add(const Duration(minutes: 3));
        final doneId = entries.firstWhere((e) => e.tab == 't-done').id;
        entries = markInboxEntryRead(entries, doneId, now: tManual);
        final tOffRec = baseNow.add(const Duration(minutes: 4));
        entries = reconcileInboxWithRoom(entries, offlineRoom, now: tOffRec);
        expect(entries.firstWhere((e) => e.id == doneId).resolvedAt, tOffRec);

        // Reconnect: t-blk working -> auto-read; t-err still live -> unread; t-done closed -> keeps timestamps.
        final tReconnect = baseNow.add(const Duration(minutes: 5));
        final reconnectRoom = _room(
          agents: [
            _agent('t-blk', AgentState.working, since: '2026-12-05T12:05:00Z'),
            _agent('t-err', AgentState.error, since: '2026-12-05T11:52:00Z'),
          ],
        );
        entries = reconcileInboxWithRoom(
          entries,
          reconnectRoom,
          now: tReconnect,
        );
        expect(
          entries.firstWhere((e) => e.tab == 't-blk').status,
          InboxItemStatus.read,
        );
        expect(
          entries.firstWhere((e) => e.tab == 't-err').status,
          InboxItemStatus.unread,
        );
        expect(entries.firstWhere((e) => e.tab == 't-done').readAt, tManual);
        expect(projectInbox(reconnectRoom, entries).badgeCount, 1);
      },
    );

    test(
      'manual markUnread on resolved entry survives online polls and active same-tab alerts, until superseded by a brand-new alert',
      () {
        var entries = reconcileInboxWithRoom(
          const [],
          _room(
            agents: [
              _agent('t-1', AgentState.done, since: '2026-12-05T11:50:00Z'),
            ],
          ),
          now: baseNow,
        );
        final t1 = baseNow.add(const Duration(minutes: 1));
        final workingRoom = _room(
          agents: [
            _agent('t-1', AgentState.working, since: '2026-12-05T12:01:00Z'),
          ],
        );
        entries = reconcileInboxWithRoom(entries, workingRoom, now: t1);
        final oldId = entries.single.id;
        entries = markInboxEntryUnread(entries, oldId);

        // Survives working and closed polls.
        entries = reconcileInboxWithRoom(
          entries,
          workingRoom,
          now: baseNow.add(const Duration(minutes: 2)),
        );
        entries = reconcileInboxWithRoom(
          entries,
          _room(),
          now: baseNow.add(const Duration(minutes: 3)),
        );
        expect(entries.single.status, InboxItemStatus.unread);

        // Brand-new live alert on same tab supersedes older entry to read.
        final t4 = baseNow.add(const Duration(minutes: 4));
        final newAlertRoom = _room(
          agents: [
            _agent('t-1', AgentState.error, since: '2026-12-05T12:04:00Z'),
          ],
        );
        entries = reconcileInboxWithRoom(entries, newAlertRoom, now: t4);
        expect(
          entries.firstWhere((e) => e.id == oldId).status,
          InboxItemStatus.read,
        );
        expect(
          entries.firstWhere((e) => e.id != oldId).status,
          InboxItemStatus.unread,
        );

        // Restoring older entry to unread while the same live alert stays active preserves unread.
        entries = markInboxEntryUnread(entries, oldId);
        entries = reconcileInboxWithRoom(
          entries,
          newAlertRoom,
          now: t4.add(const Duration(seconds: 10)),
        );
        expect(
          entries.firstWhere((e) => e.id == oldId).status,
          InboxItemStatus.unread,
        );
      },
    );
  });

  group('ingestDeliveredPushAlerts & lifecycle housekeeping', () {
    test(
      'filters by room/state, deduplicates live entries, supersedes older same-tab entries, and reconciles online vs offline',
      () {
        final room = _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(
                  't-1',
                  AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-05T11:50:00Z',
                ),
                _agent('t-empty', AgentState.done),
                _agent(
                  't-rec',
                  AgentState.working,
                  since: '2026-12-05T12:00:00Z',
                ),
              ],
            ),
            const RoomNode(name: 'offline-box', status: NodeStatus.offline),
          ],
        );

        var entries = reconcileInboxWithRoom(const [], room, now: baseNow);
        entries = markAllInboxRead(entries, now: baseNow);
        final oldResolved = _entry(
          't-sup',
          node: 'offline-box',
          state: AgentState.blocked,
          since: '2026-12-05T11:30:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 30),
          resolvedAt: DateTime.utc(2026, 12, 5, 11, 35),
        );
        entries = [...entries, oldResolved];

        final alerts = [
          _push(
            'env-dup',
            't-1',
            'blocked',
            kind: 'permission',
            since: '2026-12-05T11:50:00Z',
          ),
          _push('env-empty-dup', 't-empty', 'done'),
          _push(
            'env-other-room',
            't-9',
            'error',
            room: 'room-other',
            since: '2026-12-05T11:52:00Z',
          ),
          _push('env-working', 't-8', 'working', since: '2026-12-05T11:53:00Z'),
          _push(
            'env-rec',
            't-rec',
            'error',
            since: '2026-12-05T11:40:00Z',
            receivedAt: DateTime.utc(2026, 12, 5, 11, 40),
          ),
          _push(
            'env-off',
            't-sup',
            'done',
            node: 'offline-box',
            since: '2026-12-05T11:55:00Z',
            receivedAt: DateTime.utc(2026, 12, 5, 11, 55),
          ),
        ];

        entries = ingestDeliveredPushAlerts(
          entries,
          alerts,
          roomId: 'room-1',
          now: baseNow,
        );
        entries = reconcileInboxWithRoom(entries, room, now: baseNow);

        expect(
          entries.firstWhere((e) => e.tab == 't-1').status,
          InboxItemStatus.read,
        );
        expect(
          entries.firstWhere((e) => e.tab == 't-rec').status,
          InboxItemStatus.read,
        );
        expect(
          entries.firstWhere((e) => e.id == oldResolved.id).status,
          InboxItemStatus.read,
        );
        expect(
          entries
              .firstWhere(
                (e) => e.tab == 't-sup' && e.alertState == AgentState.done,
              )
              .status,
          InboxItemStatus.unread,
        );
        expect(entries.any((e) => e.tab == 't-9' || e.tab == 't-8'), isFalse);
      },
    );

    test(
      'mark helpers, skipIds, 7-day housekeeping retention, 200-item cap, and empty-since resolved projection',
      () {
        final e1 = _entry(
          't1',
          node: 'n1',
          since: '2026-12-05T10:00:00Z',
          resolvedAt: DateTime.utc(2026, 12, 5, 10, 5),
        );
        final e2 = _entry(
          't2',
          node: 'n1',
          state: AgentState.error,
          since: '2026-12-05T10:01:00Z',
        );
        final e3 = _entry(
          't3',
          node: 'n1',
          state: AgentState.blocked,
          since: '2026-12-05T10:02:00Z',
        );

        var list = markTabInboxEntriesRead(
          [e1, e2, e3],
          nodeName: 'n1',
          tab: 't1',
          now: baseNow,
        );
        list = markAllInboxRead(list, now: baseNow, skipIds: {e3.id});
        expect(list[0].status, InboxItemStatus.read);
        expect(list[1].status, InboxItemStatus.read);
        expect(list[2].status, InboxItemStatus.unread);
        list = markInboxEntryUnread(list, e1.id);
        expect(list[0].readAt, isNull);

        // Housekeeping: keeps unread & live-read >7d & recent readAt; purges expired; caps at 200.
        final unreadOld = _entry(
          'u',
          id: 'n1:u:done:1',
          node: 'n1',
          receivedAt: baseNow.subtract(const Duration(days: 10)),
          resolvedAt: baseNow.subtract(const Duration(days: 10)),
        );
        final liveReadOld = _entry(
          'l',
          id: 'n1:l:done:2',
          node: 'n1',
          receivedAt: baseNow.subtract(const Duration(days: 10)),
          status: InboxItemStatus.read,
          readAt: baseNow.subtract(const Duration(days: 9)),
        );
        final expired = _entry(
          'x',
          id: 'n1:x:done:3',
          node: 'n1',
          receivedAt: baseNow.subtract(const Duration(days: 8)),
          status: InboxItemStatus.read,
          readAt: baseNow.subtract(const Duration(days: 7)),
          resolvedAt: baseNow.subtract(const Duration(days: 8)),
        );
        final recent = List.generate(210, (i) {
          final ts = baseNow.subtract(Duration(minutes: 210 - i));
          return _entry(
            'tab-$i',
            id: 'n1:tab-$i:done:$i',
            node: 'n1',
            receivedAt: ts,
            status: InboxItemStatus.read,
            readAt: ts,
            resolvedAt: ts,
          );
        });
        final kept = applyInboxHousekeeping([
          unreadOld,
          liveReadOld,
          expired,
          ...recent,
        ], now: baseNow);
        expect(kept.any((e) => e.id == unreadOld.id), isTrue);
        expect(kept.any((e) => e.id == liveReadOld.id), isTrue);
        expect(kept.any((e) => e.id == expired.id), isFalse);
        expect(kept.any((e) => e.tab == 'tab-209'), isTrue);
        expect(kept.any((e) => e.tab == 'tab-0'), isFalse);
        expect(
          kept.where(
            (e) => e.status == InboxItemStatus.read && e.resolvedAt != null,
          ),
          hasLength(kInboxHistoryMaxCount),
        );

        // Resolved empty-since entry is not falsely projected as live.
        final room = _room(agents: [_agent('t-1', AgentState.blocked)]);
        final oldRes = _entry(
          't-1',
          id: 'workstation-a:t-1:blocked:push:old',
          state: AgentState.blocked,
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11),
          resolvedAt: DateTime.utc(2026, 12, 5, 11),
        );
        final live = _entry('t-1', state: AgentState.blocked);
        final proj = projectInbox(room, [oldRes, live]);
        expect(proj.recentItems.single.isLiveAlert, isFalse);
        expect(proj.needsAttentionItems.single.isLiveAlert, isTrue);
      },
    );
  });

  group('KvInboxRepository & alert snippet handling', () {
    const sampleSnippet = 'Bash: git push\n❯ 1. Yes\n2. Allow\n3. No';

    test(
      'persists and isolates per room, and degrades cleanly on malformed JSON',
      () async {
        final store = MemoryKvStore();
        final repo = KvInboxRepository(store);
        final entryA = _entry(
          'p1',
          state: AgentState.blocked,
          kind: AgentBlockedKind.permission,
          cwd: '~/Projects/api/server',
          cwdLabel: 'server',
          snippet: sampleSnippet,
          since: '2026-12-05T10:00:00Z',
          status: InboxItemStatus.read,
          readAt: baseNow,
        );
        final entryB = _entry(
          'p2',
          node: 'devbox',
          since: '2026-12-05T11:00:00Z',
        );

        await repo.save('room-a', [entryA]);
        await repo.save('room-b', [entryB]);
        expect(await repo.load('room-a'), [entryA]);
        expect(entryA.toSnapshotAgent().cwd, '~/Projects/api/server');
        expect(
          entryA.copyWith(snippet: '').toJson().containsKey('snippet'),
          isFalse,
        );

        await repo.save('room-a', const []);
        await repo.save('room-b', const []);
        expect(await store.read(KvInboxRepository.storageKey), isNull);

        await store.write(KvInboxRepository.storageKey, '{bad json');
        expect(await repo.load('room-a'), isEmpty);
      },
    );

    test(
      'maps Pigeon snippet, seeds/backfills/preserves snippets on reconcile & push, and drops snippets for done',
      () {
        final mapped = PigeonPushService.mapDeliveredPushAlert(
          BridgeDeliveredPushAlert(
            id: 'env-1',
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
            msg: 'Allow?',
            snippet: '  $sampleSnippet\n  ',
            since: '2026-12-05T11:50:00Z',
            receivedAt: '2026-12-05T11:50:01Z',
          ),
        );
        expect(mapped!.snippet, sampleSnippet);

        var entries = reconcileInboxWithRoom(
          [_entry('p-done', snippet: 'stale', since: '2026-12-05T11:52:00Z')],
          _room(
            agents: [
              _agent(
                'p1',
                AgentState.blocked,
                kind: AgentBlockedKind.permission,
                since: '2026-12-05T11:50:00Z',
                snippet: sampleSnippet,
              ),
              _agent('p2', AgentState.error, since: '2026-12-05T11:51:00Z'),
              _agent(
                'p-done',
                AgentState.done,
                since: '2026-12-05T11:52:00Z',
                snippet: 'ignored',
              ),
            ],
          ),
          now: baseNow,
        );
        expect(entries.firstWhere((e) => e.tab == 'p1').snippet, sampleSnippet);
        expect(entries.firstWhere((e) => e.tab == 'p-done').snippet, isEmpty);

        // Subsequent refresh with empty snippet preserves p1's snippet and backfills p2.
        entries = reconcileInboxWithRoom(
          entries,
          _room(
            agents: [
              _agent(
                'p1',
                AgentState.blocked,
                kind: AgentBlockedKind.permission,
                title: 'upd',
                since: '2026-12-05T11:50:00Z',
              ),
              _agent(
                'p2',
                AgentState.error,
                since: '2026-12-05T11:51:00Z',
                snippet: 'FAIL\nexit 1',
              ),
            ],
          ),
          now: baseNow,
        );
        expect(entries.firstWhere((e) => e.tab == 'p1').snippet, sampleSnippet);
        expect(
          entries.firstWhere((e) => e.tab == 'p2').snippet,
          'FAIL\nexit 1',
        );

        // Push backfill works on both canonical-since and empty-since entries, drops done.
        final pushResult = ingestDeliveredPushAlerts(
          [
            _entry(
              'p1',
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
              since: '2026-12-05T11:50:00Z',
              status: InboxItemStatus.read,
              readAt: baseNow,
            ),
            _entry('p2', state: AgentState.error),
          ],
          [
            _push(
              'e1',
              'p1',
              'blocked',
              kind: 'permission',
              snippet: sampleSnippet,
              since: '2026-12-05T11:50:00Z',
              receivedAt: baseNow,
            ),
            _push('e2', 'p2', 'error', snippet: 'exit 1', receivedAt: baseNow),
            _push(
              'e3',
              'p3',
              'done',
              node: 'b',
              snippet: 'ignored',
              since: '2026-12-05T11:56:00Z',
              receivedAt: baseNow,
            ),
          ],
          roomId: 'room-1',
          now: baseNow,
        );
        expect(
          pushResult.firstWhere((e) => e.tab == 'p1').snippet,
          sampleSnippet,
        );
        expect(
          pushResult.firstWhere((e) => e.tab == 'p1').status,
          InboxItemStatus.read,
        );
        expect(pushResult.firstWhere((e) => e.tab == 'p2').snippet, 'exit 1');
        expect(pushResult.firstWhere((e) => e.tab == 'p3').snippet, isEmpty);
      },
    );
  });

  group('dismissInboxAlerts, matching, and projection equality', () {
    test(
      'matches envelope IDs & push fallbacks, enforces node isolation, and distinguishes offline vs sleeping equality',
      () {
        const roomId = 'room-1';
        const oldSince = '2026-12-05T11:00:00Z';
        const newSince = '2026-12-05T11:05:00Z';
        final oldId = computePushId(
          roomId: roomId,
          nodeName: 'workstation-a',
          tab: 'tab-1',
          state: 'blocked',
          since: oldSince,
        );

        final eOld = _entry(
          'tab-1',
          state: AgentState.blocked,
          kind: AgentBlockedKind.permission,
          since: oldSince,
        );
        final eNew = _entry(
          'tab-1',
          state: AgentState.blocked,
          kind: AgentBlockedKind.question,
          since: newSince,
        );
        final ePush = _entry(
          'tab-2',
          id: 'workstation-a:tab-2:error:push:env-2',
          state: AgentState.error,
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 1),
        );

        expect(
          inboxEntryMatchesAlertId(eOld, roomId: roomId, alertId: oldId),
          isTrue,
        );
        expect(
          inboxEntryMatchesAlertId(eOld, roomId: 'other', alertId: oldId),
          isFalse,
        );
        expect(
          inboxEntryMatchesAlertId(
            ePush,
            roomId: roomId,
            alertId: 'env-2',
            nodeName: 'workstation-a',
          ),
          isTrue,
        );
        expect(
          inboxEntryMatchesAlertId(
            ePush,
            roomId: roomId,
            alertId: 'env-2',
            nodeName: 'workstation-b',
          ),
          isFalse,
        );

        final dismissAt = DateTime.utc(2026, 12, 5, 11, 10);
        final entries = [eOld, eNew, ePush];

        // Cross-node dismiss is a no-op returning identical list.
        expect(
          identical(
            dismissInboxAlerts(
              entries,
              roomId: roomId,
              dismissed: [
                (id: oldId, node: 'workstation-b'),
                (id: 'env-2', node: 'workstation-b'),
              ],
              now: dismissAt,
            ),
            entries,
          ),
          isTrue,
        );

        final next = dismissInboxAlerts(
          entries,
          roomId: roomId,
          dismissed: [
            (id: oldId, node: 'workstation-a'),
            (id: 'env-2', node: 'workstation-a'),
          ],
          now: dismissAt,
        );
        final byId = {for (final e in next) e.id: e};
        expect(byId[eOld.id]!.status, InboxItemStatus.read);
        expect(byId[eOld.id]!.resolvedAt, dismissAt);
        expect(byId[eNew.id]!.status, InboxItemStatus.unread);
        expect(byId[ePush.id]!.readAt, DateTime.utc(2026, 12, 5, 11, 1));
        expect(byId[ePush.id]!.resolvedAt, dismissAt);
        expect(
          identical(
            dismissInboxAlerts(
              next,
              roomId: roomId,
              dismissed: [
                (id: oldId, node: 'workstation-a'),
                (id: 'env-2', node: 'workstation-a'),
              ],
              now: dismissAt.add(const Duration(seconds: 5)),
            ),
            next,
          ),
          isTrue,
        );

        final itemOff = InboxProjectionItem(
          entry: eOld,
          liveNode: const RoomNode(name: 'sandbox', status: NodeStatus.offline),
          liveAgent: null,
          isLiveAlert: false,
        );
        final itemSleep = InboxProjectionItem(
          entry: eOld,
          liveNode: const RoomNode(
            name: 'sandbox',
            status: NodeStatus.sleeping,
          ),
          liveAgent: null,
          isLiveAlert: false,
        );
        expect(itemOff, isNot(equals(itemSleep)));
        expect(
          itemSleep.hashCode,
          equals(
            InboxProjectionItem(
              entry: eOld,
              liveNode: const RoomNode(
                name: 'sandbox',
                status: NodeStatus.sleeping,
              ),
              liveAgent: null,
              isLiveAlert: false,
            ).hashCode,
          ),
        );
      },
    );
  });
}
