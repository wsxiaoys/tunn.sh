import 'package:conduit/core/domain/agent_display.dart';
import 'package:conduit/core/domain/agent_status.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  group('resolveAgentRowDisplay', () {
    test('replaces generic harness title with cwd basename when no status line', () {
      final idleWithCwd = resolveAgentRowDisplay(
        title: 'Antigravity',
        app: 'antigravity',
        status: const AgentStatus(state: AgentState.idle),
        fallbackId: 'tab-1',
        cwd: '~/Projects/tunn.sh',
      );
      expect(idleWithCwd.primaryText, 'tunn.sh');
      expect(idleWithCwd.secondaryMsg, isNull);

      final workingNoMsg = resolveAgentRowDisplay(
        title: 'Claude Code',
        app: 'claude',
        status: const AgentStatus(state: AgentState.working),
        fallbackId: 'tab-2',
        cwd: '~/Projects/tunn.sh.worktrees/agent-cwd-fallback',
      );
      expect(workingNoMsg.primaryText, 'agent-cwd-fallback');
      expect(workingNoMsg.secondaryMsg, isNull);
    });

    test('handles home (~) cwd and falls back to cwdLabel then non-numeric workspaceLabel', () {
      final homeCwd = resolveAgentRowDisplay(
        title: 'Claude Code',
        app: 'claude',
        status: const AgentStatus(state: AgentState.idle),
        fallbackId: 'tab-1',
        cwd: '~',
      );
      expect(homeCwd.primaryText, '~');

      final fromCwdLabel = resolveAgentRowDisplay(
        title: 'Antigravity',
        app: 'antigravity',
        status: const AgentStatus(state: AgentState.idle),
        fallbackId: 'tab-2',
        cwdLabel: 'api-server',
        workspaceLabel: '1',
      );
      expect(fromCwdLabel.primaryText, 'api-server');

      final fromWorkspaceLabel = resolveAgentRowDisplay(
        title: 'Codex',
        app: 'codex',
        status: const AgentStatus(state: AgentState.idle),
        fallbackId: 'tab-3',
        workspaceLabel: 'backend',
      );
      expect(fromWorkspaceLabel.primaryText, 'backend');

      // Numeric workspaceLabel is ignored -> keeps rawTitle.
      final numericWsOnly = resolveAgentRowDisplay(
        title: 'Claude Code',
        app: 'claude',
        status: const AgentStatus(state: AgentState.idle),
        fallbackId: 'tab-4',
        workspaceLabel: '2',
      );
      expect(numericWsOnly.primaryText, 'Claude Code');
    });

    test('still promotes status line over cwd basename for generic title', () {
      final promoted = resolveAgentRowDisplay(
        title: 'Claude Code',
        app: 'claude',
        status: const AgentStatus(
          state: AgentState.working,
          msg: 'Running unit tests',
        ),
        fallbackId: 'tab-1',
        cwd: '~/Projects/tunn.sh',
      );
      expect(promoted.primaryText, 'Running unit tests');
      expect(promoted.secondaryMsg, isNull);
    });

    test('preserves explicit title even when cwd is provided', () {
      final explicit = resolveAgentRowDisplay(
        title: 'Fix auth race',
        app: 'claude',
        status: const AgentStatus(state: AgentState.idle),
        fallbackId: 'tab-1',
        cwd: '~/Projects/tunn.sh',
      );
      expect(explicit.primaryText, 'Fix auth race');
    });
  });

  group('resolveAgentLocationLabel', () {
    test('uses Fish-shortened cwd and keeps full path when primaryText is basename', () {
      expect(
        resolveAgentLocationLabel(
          workspaceLabel: 'tunn.sh',
          cwdLabel: '',
          cwd: '~/Projects/tunn.sh',
          primaryText: 'tunn.sh',
        ),
        '~/Projects/tunn.sh',
      );

      expect(
        resolveAgentLocationLabel(
          workspaceLabel: 'agent-cwd-fallback',
          cwdLabel: '',
          cwd: '~/Projects/tunn.sh.worktrees/agent-cwd-fallback',
          primaryText: 'agent-cwd-fallback',
        ),
        '~/P/t/agent-cwd-fallback',
      );
    });

    test('combines distinct non-numeric workspaceLabel with Fish-shortened cwd', () {
      expect(
        resolveAgentLocationLabel(
          workspaceLabel: 'backend',
          cwdLabel: 'worker',
          cwd: '~/Projects/services/worker',
          primaryText: 'Review PR',
        ),
        'backend · ~/P/s/worker',
      );

      // Numeric workspaceLabel is omitted.
      expect(
        resolveAgentLocationLabel(
          workspaceLabel: '2',
          cwdLabel: 'worker',
          cwd: '~/Projects/worker',
          primaryText: 'worker',
        ),
        '~/Projects/worker',
      );
    });

    test('omits location when cwd exactly equals primaryText (e.g. ~ or /)', () {
      expect(
        resolveAgentLocationLabel(
          workspaceLabel: '~',
          cwdLabel: '',
          cwd: '~',
          primaryText: '~',
        ),
        '',
      );
      expect(
        resolveAgentLocationLabel(
          workspaceLabel: '/',
          cwdLabel: '',
          cwd: '/',
          primaryText: '/',
        ),
        '',
      );
    });

    test('preserves legacy workspaceLabel / cwdLabel behavior when cwd is empty', () {
      expect(
        resolveAgentLocationLabel(
          workspaceLabel: 'main',
          cwdLabel: 'auth-svc',
          primaryText: 'Deploy',
        ),
        'main / auth-svc',
      );
      expect(
        resolveAgentLocationLabel(
          workspaceLabel: '1',
          cwdLabel: 'app',
          primaryText: 'Deploy',
        ),
        'app',
      );
      expect(
        resolveAgentLocationLabel(
          workspaceLabel: 'app',
          cwdLabel: '',
          primaryText: 'app',
        ),
        '',
      );
    });
  });
}
