import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/terminal/domain/terminal_muxer.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter_test/flutter_test.dart';

/// The curated, mobile-first action list per muxer: each entry is the tile label
/// and the exact steps that follow the muxer's prefix (the whole modal chord
/// sequence for zellij). Desktop-only split/pane-navigation/sidebar/kill/
/// rename/command-prompt actions and `Detach` are deliberately absent.
const _curatedActions = <TerminalMuxer, List<(String, List<MuxerKeyStep>)>>{
  TerminalMuxer.herdr: [
    ('Prev tab', [MuxerTextStep('p')]),
    ('Next tab', [MuxerTextStep('n')]),
    ('New tab', [MuxerTextStep('c')]),
    ('Workspaces', [MuxerTextStep('w')]),
    ('Goto', [MuxerTextStep('g')]),
    ('Zoom', [MuxerTextStep('z')]),
    ('Scrollback', [MuxerTextStep('[')]),
  ],
  TerminalMuxer.tmux: [
    ('Prev', [MuxerTextStep('p')]),
    ('Next', [MuxerTextStep('n')]),
    ('New', [MuxerTextStep('c')]),
    ('Windows', [MuxerTextStep('w')]),
    ('Zoom', [MuxerTextStep('z')]),
    ('Scrollback', [MuxerTextStep('[')]),
  ],
  TerminalMuxer.zellij: [
    ('Prev tab', [MuxerControlShot(TerminalKey.keyT), MuxerTextStep('h')]),
    ('Next tab', [MuxerControlShot(TerminalKey.keyT), MuxerTextStep('l')]),
    ('New tab', [MuxerControlShot(TerminalKey.keyT), MuxerTextStep('n')]),
    ('Fullscreen', [MuxerControlShot(TerminalKey.keyP), MuxerTextStep('f')]),
    ('Scrollback', [MuxerControlShot(TerminalKey.keyS)]),
  ],
  TerminalMuxer.screen: [
    ('Prev', [MuxerTextStep('p')]),
    ('Next', [MuxerTextStep('n')]),
    ('New', [MuxerTextStep('c')]),
    ('Windows', [MuxerTextStep('"')]),
    ('Scrollback', [MuxerTextStep('[')]),
  ],
};

/// Labels no longer offered anywhere: desktop pane/split/sidebar management and
/// `Detach`, plus the old `Send prefix` grid entry (it is now the header pill).
const _droppedActions = <String>{
  'Detach',
  'New window',
  'Previous window',
  'Next window',
  'Window list',
  'Last window',
  'Rename window',
  'Split horizontal',
  'Split vertical',
  'Split right',
  'Split down',
  'Pane left',
  'Pane right',
  'Pane up',
  'Pane down',
  'Next region',
  'Zoom pane',
  'Command prompt',
  'Toggle sidebar',
  'Toggle fullscreen',
  'Close pane',
  'Close window',
  'Kill window',
  'New pane',
  'Send prefix',
};

void main() {
  group('parseTerminalMuxer', () {
    test('recognises each supported muxer from a bare name', () {
      expect(parseTerminalMuxer('herdr'), TerminalMuxer.herdr);
      expect(parseTerminalMuxer('tmux'), TerminalMuxer.tmux);
      expect(parseTerminalMuxer('zellij'), TerminalMuxer.zellij);
      expect(parseTerminalMuxer('screen'), TerminalMuxer.screen);
    });

    test('reads the first token so a full command line still matches', () {
      expect(parseTerminalMuxer('tmux new -A -s tunn'), TerminalMuxer.tmux);
      expect(parseTerminalMuxer('/usr/bin/tmux'), TerminalMuxer.tmux);
      expect(parseTerminalMuxer('zellij attach -c tunn'), TerminalMuxer.zellij);
      expect(parseTerminalMuxer('screen -xRR -S tunn'), TerminalMuxer.screen);
    });

    test('returns null for anything that is not a supported muxer', () {
      expect(parseTerminalMuxer('rex'), isNull);
      expect(parseTerminalMuxer('/bin/zsh'), isNull);
      expect(parseTerminalMuxer(''), isNull);
      expect(parseTerminalMuxer('   '), isNull);
    });
  });

  group('TerminalMuxer metadata', () {
    test('labels and prefix behaviour', () {
      expect(TerminalMuxer.tmux.label, 'Tmux');
      expect(TerminalMuxer.herdr.label, 'Herdr');
      expect(TerminalMuxer.zellij.label, 'Zellij');
      expect(TerminalMuxer.screen.label, 'Screen');

      expect(TerminalMuxer.tmux.isPrefixBased, isTrue);
      expect(TerminalMuxer.herdr.isPrefixBased, isTrue);
      expect(TerminalMuxer.screen.isPrefixBased, isTrue);
      expect(TerminalMuxer.zellij.isPrefixBased, isFalse);

      expect(TerminalMuxer.tmux.defaultPrefixKey, MuxerPrefixKey.controlB);
      expect(TerminalMuxer.herdr.defaultPrefixKey, MuxerPrefixKey.controlB);
      expect(TerminalMuxer.screen.defaultPrefixKey, MuxerPrefixKey.controlA);
      expect(TerminalMuxer.zellij.defaultPrefixKey, isNull);
    });

    test('scroll exit sequence is q for tmux/herdr and Escape for screen/zellij',
        () {
      expect(TerminalMuxer.tmux.scrollExitSteps, const [
        MuxerTextStep('q'),
      ]);
      expect(TerminalMuxer.herdr.scrollExitSteps, const [
        MuxerTextStep('q'),
      ]);
      expect(TerminalMuxer.screen.scrollExitSteps, const [
        MuxerKeyStroke(TerminalKey.escape),
      ]);
      expect(TerminalMuxer.zellij.scrollExitSteps, const [
        MuxerKeyStroke(TerminalKey.escape),
      ]);
    });

    test('a prefix-based action prepends the configured prefix chord', () {
      final newTab = TerminalMuxer.tmux.actions.firstWhere(
        (action) => action.label == 'New',
      );
      expect(
        TerminalMuxer.tmux.actionSequence(newTab, MuxerPrefixKey.controlB),
        const [MuxerControlShot(TerminalKey.keyB), MuxerTextStep('c')],
      );
      expect(
        TerminalMuxer.tmux.actionSequence(newTab, MuxerPrefixKey.controlA),
        const [MuxerControlShot(TerminalKey.keyA), MuxerTextStep('c')],
      );
    });

    test('a modal zellij action is its own complete chord sequence', () {
      final nextTab = TerminalMuxer.zellij.actions.firstWhere(
        (action) => action.label == 'Next tab',
      );
      expect(
        TerminalMuxer.zellij.actionSequence(nextTab, MuxerPrefixKey.controlB),
        const [MuxerControlShot(TerminalKey.keyT), MuxerTextStep('l')],
      );
    });

    test('each muxer exposes exactly its curated actions, in order', () {
      for (final entry in _curatedActions.entries) {
        final muxer = entry.key;
        expect(
          muxer.actions.map((action) => action.label).toList(),
          entry.value.map((curated) => curated.$1).toList(),
          reason: '${muxer.name} action list',
        );
        expect(
          muxer.actions.map((action) => action.steps).toList(),
          entry.value.map((curated) => curated.$2).toList(),
          reason: '${muxer.name} action sequences',
        );
      }
    });

    test('the curated lists have the expected sizes', () {
      expect(TerminalMuxer.herdr.actions, hasLength(7));
      expect(TerminalMuxer.tmux.actions, hasLength(6));
      expect(TerminalMuxer.zellij.actions, hasLength(5));
      expect(TerminalMuxer.screen.actions, hasLength(5));
    });

    test('no muxer offers Detach or a desktop-only pane action', () {
      for (final muxer in TerminalMuxer.values) {
        for (final action in muxer.actions) {
          expect(
            _droppedActions,
            isNot(contains(action.label)),
            reason: '${muxer.name} still offers ${action.label}',
          );
        }
      }
    });

    test('the scrollback action is the one that enters scroll mode', () {
      for (final muxer in TerminalMuxer.values) {
        final scrollback = muxer.actions.firstWhere(
          (action) => action.label == 'Scrollback',
        );
        expect(scrollback.entersScrollMode, isTrue, reason: muxer.name);
        for (final action in muxer.actions) {
          if (action.label != 'Scrollback') {
            expect(action.entersScrollMode, isFalse, reason: muxer.name);
          }
        }
      }
    });
  });
}
