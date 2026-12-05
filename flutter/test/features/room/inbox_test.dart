import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/features/room/data/inbox_ack_repository.dart';
import 'package:conduit/features/room/domain/inbox.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  group('projectInbox', () {
    test('includes only blocked, error, done from online nodes and counts working/idle', () {
      const room = RoomInfo(
        room: 'ab12',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'laptop',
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
              RoomAgent(
                tab: 't-off-work',
                title: 'offline-working',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
        ],
      );

      final projection = projectInbox(room, const <String, String>{});

      expect(
        projection.items.map((e) => '${e.node.name}:${e.agent.tab}').toList(),
        ['laptop:t-blk', 'laptop:t-err', 'laptop:t-done'],
      );
      expect(projection.workingCount, 1);
      expect(projection.idleCount, 2);
    });

    test('orders blocked oldest-first, error newest-first, done newest-first, with deterministic tie-breakers', () {
      const room = RoomInfo(
        room: 'ab12',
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

      final projection = projectInbox(room, const <String, String>{});

      expect(
        projection.items.map((e) => '${e.node.name}:${e.agent.tab}').toList(),
        [
          // blocked: oldest first, tie-broken by node name then tab
          'alpha:b-oldest',
          'alpha:b-tie',
          'zebra:b-tie',
          'zebra:b-new',
          // error: newest first
          'zebra:e-new',
          'zebra:e-old',
          // done: newest first, empty since after valid timestamps
          'zebra:d-new',
          'zebra:d-old',
          'alpha:d-empty-since',
        ],
      );
    });

    test('filters acked done/error by exact since, invalidates on new since, and never filters blocked', () {
      const room = RoomInfo(
        room: 'ab12',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'laptop',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk',
                status: AgentStatus(state: AgentState.blocked),
                since: '2026-12-05T10:00:00Z',
              ),
              RoomAgent(
                tab: 't-done-acked',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T10:01:00Z',
              ),
              RoomAgent(
                tab: 't-done-new-since',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T10:09:00Z',
              ),
              RoomAgent(
                tab: 't-err-acked',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-05T10:02:00Z',
              ),
              RoomAgent(
                tab: 't-err-new-since',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-05T10:08:00Z',
              ),
            ],
          ),
        ],
      );

      final ackedSince = {
        inboxAckKey('laptop', 't-blk'): '2026-12-05T10:00:00Z',
        inboxAckKey('laptop', 't-done-acked'): '2026-12-05T10:01:00Z',
        inboxAckKey('laptop', 't-done-new-since'): '2026-12-05T10:00:00Z',
        inboxAckKey('laptop', 't-err-acked'): '2026-12-05T10:02:00Z',
        inboxAckKey('laptop', 't-err-new-since'): '2026-12-05T10:00:00Z',
      };

      final projection = projectInbox(room, ackedSince);

      expect(
        projection.items.map((e) => e.agent.tab).toList(),
        ['t-blk', 't-err-new-since', 't-done-new-since'],
      );
    });
  });

  group('pruneAckedSince', () {
    test('retains only live online done/error entries matching exact since', () {
      const room = RoomInfo(
        room: 'ab12',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'laptop',
            online: true,
            agents: [
              RoomAgent(
                tab: 'done-same',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T10:00:00Z',
              ),
              RoomAgent(
                tab: 'err-same',
                status: AgentStatus(state: AgentState.error),
                since: '2026-12-05T10:01:00Z',
              ),
              RoomAgent(
                tab: 'done-changed',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T10:05:00Z',
              ),
              RoomAgent(
                tab: 'now-working',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-05T10:00:00Z',
              ),
              RoomAgent(
                tab: 'now-blocked',
                status: AgentStatus(state: AgentState.blocked),
                since: '2026-12-05T10:00:00Z',
              ),
            ],
          ),
          RoomNode(
            name: 'offline-node',
            online: false,
            agents: [
              RoomAgent(
                tab: 'done-offline',
                status: AgentStatus(state: AgentState.done),
                since: '2026-12-05T10:00:00Z',
              ),
            ],
          ),
        ],
      );

      final acked = {
        'laptop:done-same': '2026-12-05T10:00:00Z',
        'laptop:err-same': '2026-12-05T10:01:00Z',
        'laptop:done-changed': '2026-12-05T10:00:00Z',
        'laptop:now-working': '2026-12-05T10:00:00Z',
        'laptop:now-blocked': '2026-12-05T10:00:00Z',
        'laptop:gone-tab': '2026-12-05T10:00:00Z',
        'offline-node:done-offline': '2026-12-05T10:00:00Z',
      };

      expect(pruneAckedSince(room, acked), {
        'laptop:done-same': '2026-12-05T10:00:00Z',
        'laptop:err-same': '2026-12-05T10:01:00Z',
      });
    });
  });

  group('formatCompactRelativeTime', () {
    final now = DateTime.utc(2026, 12, 5, 12, 0, 0);

    test('returns empty string for empty or invalid input', () {
      expect(formatCompactRelativeTime('', now: now), '');
      expect(formatCompactRelativeTime('not-a-timestamp', now: now), '');
    });

    test('formats sub-minute, minutes, hours, and days', () {
      expect(
        formatCompactRelativeTime('2026-12-05T12:00:30Z', now: now),
        'now',
      );
      expect(
        formatCompactRelativeTime('2026-12-05T11:59:20Z', now: now),
        'now',
      );
      expect(
        formatCompactRelativeTime('2026-12-05T11:48:00Z', now: now),
        '12m',
      );
      expect(
        formatCompactRelativeTime('2026-12-05T10:00:00Z', now: now),
        '2h',
      );
      expect(
        formatCompactRelativeTime('2026-12-02T12:00:00Z', now: now),
        '3d',
      );
    });
  });

  group('InboxAckRepository', () {
    test('persists and isolates ack maps per room', () async {
      final store = MemoryKvStore();
      final repo = InboxAckRepository(store);

      expect(await repo.load('room-a'), isEmpty);

      await repo.save('room-a', {'laptop:p1': '2026-12-05T10:00:00Z'});
      await repo.save('room-b', {'gpu:p2': '2026-12-05T11:00:00Z'});

      expect(await repo.load('room-a'), {'laptop:p1': '2026-12-05T10:00:00Z'});
      expect(await repo.load('room-b'), {'gpu:p2': '2026-12-05T11:00:00Z'});

      await repo.save('room-a', const <String, String>{});
      expect(await repo.load('room-a'), isEmpty);
      expect(await repo.load('room-b'), {'gpu:p2': '2026-12-05T11:00:00Z'});

      await repo.save('room-b', const <String, String>{});
      expect(await store.read(InboxAckRepository.acksKey), isNull);
    });

    test('degrades cleanly on malformed JSON', () async {
      final store = MemoryKvStore();
      await store.write(InboxAckRepository.acksKey, '{not valid json');
      final repo = InboxAckRepository(store);

      expect(await repo.load('room-a'), isEmpty);
    });
  });
}
