import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_tab_display.dart';

void main() {
  group('resolveTerminalTabDisplay', () {
    test('a generic harness title takes the agent status message', () {
      const tab = TerminalTab(
        id: '4',
        title: 'Pi',
        app: 'pi',
        cwd: '~/coding/tunn',
        cwdLabel: 'tunn',
        status: AgentStatus(state: AgentState.working, msg: 'pi title 扩展安装'),
      );
      expect(resolveTerminalTabDisplay(tab).primaryText, 'pi title 扩展安装');
    });

    test('same-named tabs get no prefix, qualifier or ordinal', () {
      const tabs = [
        TerminalTab(id: '1', title: 'Pi', app: 'pi', cwdLabel: 'api'),
        TerminalTab(id: '2', title: 'Pi', app: 'pi', cwdLabel: 'web'),
        TerminalTab(id: '3', title: 'zsh', cwdLabel: 'api'),
        TerminalTab(id: '4', title: 'zsh', cwdLabel: 'web'),
      ];
      expect(
        [for (final tab in tabs) resolveTerminalTabDisplay(tab).primaryText],
        ['api', 'web', 'zsh', 'zsh'],
      );
    });

    test('a generic harness title without a message falls back to the '
        'folder', () {
      const tab = TerminalTab(
        id: '1',
        title: 'Claude Code',
        app: 'claude',
        cwd: '~/work/api',
      );
      expect(resolveTerminalTabDisplay(tab).primaryText, 'api');
    });

    test('an explicit title wins and keeps the message secondary', () {
      const tab = TerminalTab(
        id: '1',
        title: 'Fix login',
        app: 'claude',
        status: AgentStatus(state: AgentState.blocked, msg: 'Allow edit?'),
      );
      final display = resolveTerminalTabDisplay(tab);
      expect(display.primaryText, 'Fix login');
      expect(display.secondaryMsg, 'Allow edit?');
    });

    test('a blocked generic tab without a message reads its blocked '
        'reason', () {
      const tab = TerminalTab(
        id: '1',
        title: 'codex',
        app: 'codex',
        status: AgentStatus(
          state: AgentState.blocked,
          kind: AgentBlockedKind.permission,
        ),
      );
      final display = resolveTerminalTabDisplay(tab);
      expect(display.primaryText, 'Needs permission');
      expect(display.primaryIsBlockedFallback, isTrue);
    });

    test('a plain shell tab keeps its title, else its id', () {
      expect(
        resolveTerminalTabDisplay(
          const TerminalTab(id: '1', title: 'zsh', cwdLabel: 'api'),
        ).primaryText,
        'zsh',
      );
      expect(
        resolveTerminalTabDisplay(
          const TerminalTab(id: 'tab-7', title: ''),
        ).primaryText,
        'tab-7',
      );
    });
  });
}
