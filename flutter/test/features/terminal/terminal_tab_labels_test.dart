import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_tab_labels.dart';

void main() {
  group('terminalTabBaseLabel', () {
    test('prefers title, then harness, then folder, then Tab N', () {
      expect(
        terminalTabBaseLabel(
          const TerminalTab(id: 'a', title: ' build ', app: 'claude'),
          0,
        ),
        'build',
      );
      expect(
        terminalTabBaseLabel(
          const TerminalTab(id: 'a', title: '', app: 'codex', cwdLabel: 'x'),
          0,
        ),
        'codex',
      );
      expect(
        terminalTabBaseLabel(
          const TerminalTab(id: 'a', title: '', cwdLabel: 'api'),
          0,
        ),
        'api',
      );
      expect(
        terminalTabBaseLabel(const TerminalTab(id: 'a', title: ''), 2),
        'Tab 3',
      );
    });

  });

  group('terminalTabLabels', () {
    test('keeps unique names untouched', () {
      final labels = terminalTabLabels(const [
        TerminalTab(id: '1', title: 'editor', cwdLabel: 'api'),
        TerminalTab(id: '2', title: 'claude', app: 'claude'),
      ]);
      expect(labels.map((label) => label.text), ['editor', 'claude']);
      expect(labels.every((label) => !label.isDisambiguated), isTrue);
    });

    test(
      'tells same-named tabs apart by cwdLabel, then workspaceLabel, then the last cwd segment',
      () {
        final labels = terminalTabLabels(const [
          TerminalTab(id: '1', title: 'zsh', cwdLabel: 'api'),
          TerminalTab(id: '2', title: 'zsh', workspaceLabel: 'infra'),
          TerminalTab(id: '3', title: 'zsh', cwd: '~/code/web/'),
        ]);
        expect(labels.map((label) => label.text), [
          'zsh · api',
          'zsh · infra',
          'zsh · web',
        ]);
        expect(labels.first.qualifier, 'api');
        expect(labels.first.base, 'zsh');
      },
    );

    test(
      'falls back to #N (the ⌘N position) when the location is missing, equal to the name, or still shared',
      () {
        final labels = terminalTabLabels(const [
          TerminalTab(id: '0', title: 'other'),
          TerminalTab(id: '1', title: 'claude', cwdLabel: 'api'),
          TerminalTab(id: '2', title: 'claude', cwdLabel: 'api'),
          TerminalTab(id: '3', title: 'claude', cwdLabel: 'claude'),
          TerminalTab(id: '4', title: 'claude', cwdLabel: 'web'),
        ]);
        expect(labels.map((label) => label.text), [
          'other',
          'claude #2',
          'claude #3',
          'claude #4',
          'claude · web',
        ]);
        expect(labels[1].ordinal, 2);
      },
    );

    test('decorate appends the disambiguator to another name', () {
      const byLocation = TerminalTabLabel('zsh', qualifier: 'api');
      const byOrdinal = TerminalTabLabel('zsh', ordinal: 3);
      const unique = TerminalTabLabel('zsh');
      expect(byLocation.decorate('zsh · fix'), 'zsh · fix · api');
      expect(byOrdinal.decorate('zsh · fix'), 'zsh · fix #3');
      expect(unique.decorate('zsh · fix'), 'zsh · fix');
    });
  });
}
