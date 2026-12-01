import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/terminal/domain/terminal_muxer.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter_test/flutter_test.dart';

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
      final newWindow = TerminalMuxer.tmux.actions.firstWhere(
        (action) => action.label == 'New window',
      );
      expect(
        TerminalMuxer.tmux.actionSequence(newWindow, MuxerPrefixKey.controlB),
        const [MuxerControlShot(TerminalKey.keyB), MuxerTextStep('c')],
      );
      expect(
        TerminalMuxer.tmux.actionSequence(newWindow, MuxerPrefixKey.controlA),
        const [MuxerControlShot(TerminalKey.keyA), MuxerTextStep('c')],
      );
    });

    test('a modal zellij action is its own complete chord sequence', () {
      final splitRight = TerminalMuxer.zellij.actions.firstWhere(
        (action) => action.label == 'Split right',
      );
      expect(
        TerminalMuxer.zellij.actionSequence(splitRight, MuxerPrefixKey.controlB),
        const [MuxerControlShot(TerminalKey.keyP), MuxerTextStep('r')],
      );
    });

    test('every prefix-based muxer leads its menu with Send prefix', () {
      for (final muxer in [
        TerminalMuxer.herdr,
        TerminalMuxer.tmux,
        TerminalMuxer.screen,
      ]) {
        expect(
          muxer.actions.first.label,
          'Send prefix',
          reason: '${muxer.name} menu order',
        );
      }
      expect(
        TerminalMuxer.zellij.actions.any(
          (action) => action.label == 'Send prefix',
        ),
        isFalse,
      );
    });

    test('the scrollback action is the one that enters scroll mode', () {
      for (final muxer in TerminalMuxer.values) {
        final scrollback = muxer.actions.firstWhere(
          (action) => action.label == 'Scrollback',
        );
        expect(scrollback.entersScrollMode, isTrue, reason: muxer.name);
      }
    });
  });
}
