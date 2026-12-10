import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/domain/agent_status.dart';

void main() {
  group('agentStatusPillLabel and human-readable status labels', () {
    test('returns compact blocked pill labels while keeping subtitle/label human-readable', () {
      const permission = AgentStatus(
        state: AgentState.blocked,
        kind: AgentBlockedKind.permission,
      );
      const question = AgentStatus(
        state: AgentState.blocked,
        kind: AgentBlockedKind.question,
      );
      const auth = AgentStatus(
        state: AgentState.blocked,
        kind: AgentBlockedKind.auth,
      );
      const genericBlocked = AgentStatus(state: AgentState.blocked);

      expect(agentStatusPillLabel(permission), 'Permission');
      expect(agentStatusSubtitle(permission), 'Needs permission');
      expect(agentStatusLabel(permission), 'Needs permission');

      expect(agentStatusPillLabel(question), 'Answer');
      expect(agentStatusSubtitle(question), 'Needs answer');
      expect(agentStatusLabel(question), 'Needs answer');

      expect(agentStatusPillLabel(auth), 'Sign in');
      expect(agentStatusSubtitle(auth), 'Needs sign-in');
      expect(agentStatusLabel(auth), 'Needs sign-in');

      expect(agentStatusPillLabel(genericBlocked), 'Blocked');
      expect(agentStatusSubtitle(genericBlocked), 'Needs input');
      expect(agentStatusLabel(genericBlocked), 'Needs input');

      expect(
        agentStatusPillLabel(const AgentStatus(state: AgentState.error)),
        'Error',
      );
      expect(
        agentStatusPillLabel(const AgentStatus(state: AgentState.done)),
        'Done',
      );
      expect(
        agentStatusPillLabel(
          const AgentStatus(state: AgentState.working, progress: 45),
        ),
        'Working 45%',
      );
      expect(
        agentStatusPillLabel(const AgentStatus(state: AgentState.idle)),
        'Idle',
      );
    });
  });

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

    test(
      'keeps cwd/workspace identity as primaryText and blocked fallback as secondaryMsg when blocked without msg',
      () {
        final fromCwd = resolveAgentRowDisplay(
          title: 'Claude Code',
          app: 'claude',
          status: const AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.permission,
          ),
          fallbackId: 'tab-1',
          cwd: '~/Projects/api-server',
        );
        expect(fromCwd.primaryText, 'api-server');
        expect(fromCwd.primaryIsBlockedFallback, isFalse);
        expect(fromCwd.secondaryMsg, 'Needs permission');
        expect(fromCwd.secondaryIsBlockedFallback, isTrue);

        final fromCwdLabel = resolveAgentRowDisplay(
          title: '1',
          app: 'codex',
          status: const AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.question,
          ),
          fallbackId: 'tab-2',
          cwdLabel: 'worker-svc',
          workspaceLabel: '2',
        );
        expect(fromCwdLabel.primaryText, 'worker-svc');
        expect(fromCwdLabel.primaryIsBlockedFallback, isFalse);
        expect(fromCwdLabel.secondaryMsg, 'Needs answer');
        expect(fromCwdLabel.secondaryIsBlockedFallback, isTrue);

        final fromWorkspace = resolveAgentRowDisplay(
          title: 'Antigravity',
          app: 'antigravity',
          status: const AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.auth,
          ),
          fallbackId: 'tab-3',
          workspaceLabel: 'backend',
        );
        expect(fromWorkspace.primaryText, 'backend');
        expect(fromWorkspace.primaryIsBlockedFallback, isFalse);
        expect(fromWorkspace.secondaryMsg, 'Needs sign-in');
        expect(fromWorkspace.secondaryIsBlockedFallback, isTrue);

        // When no cwd/workspace identity exists, falls back to blocked reason.
        final noIdentity = resolveAgentRowDisplay(
          title: 'Claude Code',
          app: 'claude',
          status: const AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.permission,
          ),
          fallbackId: 'tab-4',
          workspaceLabel: '1',
        );
        expect(noIdentity.primaryText, 'Needs permission');
        expect(noIdentity.primaryIsBlockedFallback, isTrue);
        expect(noIdentity.secondaryMsg, isNull);
        expect(noIdentity.secondaryIsBlockedFallback, isFalse);
      },
    );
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
        '~/P/tunn.sh',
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
        '~/P/s/worker · backend',
      );

      // Numeric workspaceLabel is omitted.
      expect(
        resolveAgentLocationLabel(
          workspaceLabel: '2',
          cwdLabel: 'worker',
          cwd: '~/Projects/worker',
          primaryText: 'worker',
        ),
        '~/P/worker',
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
