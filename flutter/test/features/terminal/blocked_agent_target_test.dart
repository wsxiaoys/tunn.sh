import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

void main() {
  group('resolveBlockedAgentTargets', () {
    test('orders blocked agents across tabs and nodes matching Inbox order', () {
      const room = RoomInfo(
        room: 'ab12',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'node-b',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-new',
                title: 'newer-tab',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.question,
                  since: '2026-12-10T10:05:00Z',
                ),
              ),
              RoomAgent(
                tab: 't-work',
                title: 'working-tab',
                status: AgentStatus(
                  state: AgentState.working,
                  since: '2026-12-10T09:00:00Z',
                ),
              ),
              RoomAgent(
                tab: 't-err',
                title: 'error-tab',
                status: AgentStatus(
                  state: AgentState.error,
                  since: '2026-12-10T09:01:00Z',
                ),
              ),
            ],
          ),
          RoomNode(
            name: 'node-a',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-old',
                title: 'oldest-tab',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-10T10:00:00Z',
                ),
              ),
              RoomAgent(
                tab: 't-nosince',
                title: 'no-since',
                status: AgentStatus(state: AgentState.blocked),
              ),
              RoomAgent(
                tab: 't-tie-b',
                title: 'tie-b',
                status: AgentStatus(
                  state: AgentState.blocked,
                  since: '2026-12-10T10:02:00Z',
                ),
              ),
              RoomAgent(
                tab: 't-tie-a',
                title: 'tie-a',
                status: AgentStatus(
                  state: AgentState.blocked,
                  since: '2026-12-10T10:02:00Z',
                ),
              ),
            ],
          ),
          RoomNode(
            name: 'node-offline',
            status: NodeStatus.offline,
            agents: [
              RoomAgent(
                tab: 't-off',
                title: 'offline-blocked',
                status: AgentStatus(
                  state: AgentState.blocked,
                  since: '2026-12-10T08:00:00Z',
                ),
              ),
            ],
          ),
        ],
      );

      final entries = reconcileInboxWithRoom(
        const <InboxEntry>[],
        room,
        now: DateTime.utc(2026, 12, 10, 10, 10),
      );
      final projection = projectInbox(room, entries);

      final inboxBlockedOrder = [
        for (final item in projection.needsAttentionItems)
          if (item.isLiveBlocked) '${item.entry.nodeName}:${item.entry.tab}',
      ];

      final targets = resolveBlockedAgentTargets(
        room: room,
        inboxProjection: projection,
      );
      final resolvedOrder = [
        for (final target in targets) '${target.nodeName}:${target.tab}',
      ];

      expect(resolvedOrder, inboxBlockedOrder);
      expect(resolvedOrder, const [
        'node-a:t-old',
        'node-a:t-tie-a',
        'node-a:t-tie-b',
        'node-b:t-new',
        'node-a:t-nosince',
      ]);
    });

    test('excludes the currently viewed (node, tab) only', () {
      const room = RoomInfo(
        room: 'ab12',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't1',
                title: 'tab-1',
                status: AgentStatus(
                  state: AgentState.blocked,
                  since: '2026-12-10T10:00:00Z',
                ),
              ),
              RoomAgent(
                tab: 't2',
                title: 'tab-2',
                status: AgentStatus(
                  state: AgentState.blocked,
                  since: '2026-12-10T10:01:00Z',
                ),
              ),
            ],
          ),
          RoomNode(
            name: 'server',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't1',
                title: 'server-t1',
                status: AgentStatus(
                  state: AgentState.blocked,
                  since: '2026-12-10T10:02:00Z',
                ),
              ),
            ],
          ),
        ],
      );

      final targets = resolveBlockedAgentTargets(
        room: room,
        currentNodeName: 'laptop',
        currentTabId: 't1',
      );

      expect(targets.map((t) => '${t.nodeName}:${t.tab}').toList(), const [
        'laptop:t2',
        'server:t1',
      ]);
    });

    test('reconciles with live connected TermState: drops unblocked/closed '
        'and adds newly blocked background tabs', () {
      const room = RoomInfo(
        room: 'ab12',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-stale',
                title: 'was-blocked',
                status: AgentStatus(
                  state: AgentState.blocked,
                  since: '2026-12-10T10:00:00Z',
                ),
              ),
              RoomAgent(
                tab: 't-closed',
                title: 'closed-tab',
                status: AgentStatus(
                  state: AgentState.blocked,
                  since: '2026-12-10T10:01:00Z',
                ),
              ),
              RoomAgent(
                tab: 't-still',
                title: 'still-blocked',
                status: AgentStatus(
                  state: AgentState.blocked,
                  since: '2026-12-10T10:02:00Z',
                ),
              ),
            ],
          ),
        ],
      );

      final targets = resolveBlockedAgentTargets(
        room: room,
        liveSessions: const [
          LiveSessionTabsSnapshot(
            nodeName: 'laptop',
            tabs: [
              TerminalTab(
                id: 't-stale',
                title: 'was-blocked',
                status: AgentStatus(state: AgentState.working),
              ),
              TerminalTab(
                id: 't-still',
                title: 'still-blocked-live',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-10T10:02:00Z',
                ),
              ),
              TerminalTab(
                id: 't-live-new',
                title: 'just-blocked',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.question,
                  since: '2026-12-10T10:03:00Z',
                ),
              ),
            ],
          ),
        ],
      );

      expect(targets.map((t) => '${t.nodeName}:${t.tab}').toList(), const [
        'laptop:t-still',
        'laptop:t-live-new',
      ]);
      expect(targets.first.title, 'still-blocked-live');
      expect(targets.last.title, 'just-blocked');
      expect(targets.last.app, 'claude');
    });

    test('preserves previewSnippet and previewTimestamp from InboxProjection', () {
      const room = RoomInfo(
        room: 'ab12',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'server',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't1',
                title: 'deploy',
                status: AgentStatus(
                  state: AgentState.blocked,
                  since: '2026-12-10T10:00:00Z',
                ),
              ),
            ],
          ),
        ],
      );

      final entries = <InboxEntry>[
        InboxEntry(
          id: 'server:t1:blocked:2026-12-10T10:00:00Z',
          nodeName: 'server',
          tab: 't1',
          alertState: AgentState.blocked,
          title: 'deploy',
          snippet: 'Run terraform apply? [y/N]',
          since: '2026-12-10T10:00:00Z',
          receivedAt: DateTime.utc(2026, 12, 10, 10),
        ),
      ];
      final projection = projectInbox(room, entries);
      final targets = resolveBlockedAgentTargets(
        room: room,
        inboxProjection: projection,
      );

      expect(targets, hasLength(1));
      expect(targets.first.previewSnippet, 'Run terraform apply? [y/N]');
      expect(targets.first.previewTimestamp, '2026-12-10T10:00:00Z');
    });

    test('displayLabel shows tab on same node and node name across nodes', () {
      const explicit = BlockedAgentTarget(
        nodeName: 'server-2',
        tab: 'p-1',
        title: 'approve-pr',
        app: 'claude',
      );
      expect(explicit.displayLabel(currentNodeName: 'server-2'), 'approve-pr');
      expect(explicit.displayLabel(currentNodeName: 'laptop'), 'server-2');

      const genericTitleWithCwd = BlockedAgentTarget(
        nodeName: 'laptop',
        tab: 'p-2',
        title: 'Claude Code',
        app: 'claude',
        cwd: '~/Projects/api-service',
      );
      expect(
        genericTitleWithCwd.displayLabel(currentNodeName: 'laptop'),
        'api-service',
      );
      expect(
        genericTitleWithCwd.displayLabel(currentNodeName: 'server-2'),
        'laptop',
      );

      const fallbackTab = BlockedAgentTarget(
        nodeName: 'laptop',
        tab: 'pane-9',
      );
      expect(fallbackTab.displayLabel(currentNodeName: 'laptop'), 'pane-9');
    });

    test(
      'closing the last tab on a live connected session prunes stale blocked targets for that node',
      () {
        const room = RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              agents: [
                RoomAgent(
                  tab: 'p-1',
                  title: 'approve-pr',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                    since: '2026-12-10T10:00:00Z',
                  ),
                ),
              ],
            ),
            RoomNode(
              name: 'server',
              status: NodeStatus.online,
              agents: [
                RoomAgent(
                  tab: 'p-2',
                  title: 'deploy',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.question,
                    since: '2026-12-10T10:01:00Z',
                  ),
                ),
              ],
            ),
          ],
        );

        final targets = resolveBlockedAgentTargets(
          room: room,
          liveSessions: const [
            LiveSessionTabsSnapshot(
              nodeName: 'laptop',
              tabs: <TerminalTab>[],
            ),
          ],
        );

        expect(targets, hasLength(1));
        expect(targets.single.nodeName, 'server');
        expect(targets.single.tab, 'p-2');
      },
    );

    test('carries live RoomAgent.snippet into previewSnippet when seeded from room.nodes', () {
      const snippet = 'Bash: git push origin main\n❯ 1. Yes\n2. No';
      const room = RoomInfo(
        room: 'room-1',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 'p-1',
                title: 'approve-pr',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-10T10:00:00Z',
                ),
                since: '2026-12-10T10:00:00Z',
                snippet: snippet,
              ),
            ],
          ),
        ],
      );

      final targets = resolveBlockedAgentTargets(room: room);
      expect(targets, hasLength(1));
      expect(targets.single.previewSnippet, snippet);
    });
  });
}
