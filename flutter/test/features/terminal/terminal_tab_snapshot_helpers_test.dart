import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tap_action_handler.dart';

void main() {
  group('terminal_tab_snapshot_helpers', () {
    test('isPendingTerminalTabId detects local pending tab ids', () {
      expect(isPendingTerminalTabId('${pendingTabIdPrefix}1'), isTrue);
      expect(isPendingTerminalTabId('tab-1'), isFalse);
      expect(isPendingTerminalTabId(''), isFalse);
    });

    test('snapshotTabsFromRoomAgents deduplicates and backfills since', () {
      final tabs = snapshotTabsFromRoomAgents(const [
        RoomAgent(
          tab: '',
          title: 'ignored',
          status: AgentStatus(state: AgentState.working),
        ),
        RoomAgent(
          tab: 'tab-1',
          title: 'Claude',
          app: 'claude',
          workspace: '/repo',
          workspaceLabel: 'repo',
          cwd: '/repo',
          cwdLabel: 'repo',
          since: '2026-01-01T00:00:00Z',
          status: AgentStatus(state: AgentState.blocked),
        ),
        RoomAgent(
          tab: 'tab-1',
          title: 'Duplicate',
          status: AgentStatus(state: AgentState.idle),
        ),
      ]);

      expect(tabs, hasLength(1));
      expect(tabs.single.id, 'tab-1');
      expect(tabs.single.title, 'Claude');
      expect(tabs.single.status?.since, '2026-01-01T00:00:00Z');
    });

    test('buildOptimisticNewTabList inserts after matching workspace', () {
      const existing = [
        TerminalTab(
          id: 't1',
          title: 'a',
          workspace: '/repo',
          workspaceLabel: 'repo',
          active: true,
        ),
        TerminalTab(
          id: 't2',
          title: 'b',
          workspace: '/other',
          workspaceLabel: 'other',
        ),
      ];

      final next = buildOptimisticNewTabList(
        existing,
        pendingTabSeq: 3,
        cwd: '/repo',
        harness: 'codex',
      );

      expect(next.map((t) => t.id).toList(), [
        't1',
        '${pendingTabIdPrefix}3',
        't2',
      ]);
      expect(next[0].active, isFalse);
      expect(next[1].active, isTrue);
      expect(next[1].title, 'codex');
      expect(next[1].workspaceLabel, 'repo');
    });

    test('buildOptimisticCloseTabList shifts active focus cleanly', () {
      const existing = [
        TerminalTab(id: 't1', title: 'one'),
        TerminalTab(id: 't2', title: 'two', active: true),
        TerminalTab(id: 't3', title: 'three'),
      ];

      final result = buildOptimisticCloseTabList(existing, 1);

      expect(result.closedWasActive, isTrue);
      expect(result.nextActive?.id, 't3');
      expect(result.remaining.map((t) => t.id).toList(), ['t1', 't3']);
      expect(activeTabIn(result.remaining)?.id, 't3');
    });

    test('formatTabActionFailure formats ctrl unavailable and generic', () {
      expect(
        formatTabActionFailure(TerminalTabAction.select, ctrlUnavailable: true),
        'Could not switch tab: control channel unavailable',
      );
      expect(
        formatTabActionFailure(TerminalTabAction.newTab, ctrlUnavailable: false),
        'Could not create tab.',
      );
      expect(
        formatTabActionFailure(TerminalTabAction.close, ctrlUnavailable: false),
        'Could not close tab.',
      );
    });
  });

  group('bestEffortInitialTerminalPath', () {
    test('expands tilde, normalizes absolute, and joins relative paths', () {
      expect(
        bestEffortInitialTerminalPath(
          '~/src/app.dart',
          cwd: '/work',
          home: '/Users/dev',
        ),
        '/Users/dev/src/app.dart',
      );
      expect(
        bestEffortInitialTerminalPath(
          '/a/b/../c.txt',
          cwd: '/work',
          home: '/Users/dev',
        ),
        '/a/c.txt',
      );
      expect(
        bestEffortInitialTerminalPath(
          'lib/main.dart',
          cwd: '/work/proj',
          home: '/Users/dev',
        ),
        '/work/proj/lib/main.dart',
      );
      expect(
        bestEffortInitialTerminalPath(
          'relative.txt',
          cwd: null,
          home: null,
        ),
        'relative.txt',
      );
    });
  });
}
