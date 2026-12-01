import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/material.dart';

/// A terminal multiplexer a node may run as its `--shell`. The terminal offers
/// one context-aware key for whichever a node advertises and nothing on a plain
/// shell. `rex` is deliberately absent: its CLI attach only prints output (keys
/// are not sent), so it is not a terminal a key bar can drive.
enum TerminalMuxer { herdr, tmux, zellij, screen }

/// The muxer a node's advertised `--shell` runs, or null for a plain shell.
///
/// Mirrors `web/app/src/shell.ts`: the program is the first whitespace-delimited
/// token's basename, so `tmux new -A -s tunn`, `tmux`, and `/usr/bin/tmux` all
/// name tmux. A command line with no recognized program (`rex`, `/bin/zsh`, an
/// empty string) yields null.
TerminalMuxer? parseTerminalMuxer(String shell) {
  final trimmed = shell.trim();
  if (trimmed.isEmpty) {
    return null;
  }
  final first = trimmed.split(RegExp(r'\s+')).first.split('/').last;
  return switch (first) {
    'herdr' => TerminalMuxer.herdr,
    'tmux' => TerminalMuxer.tmux,
    'zellij' => TerminalMuxer.zellij,
    'screen' => TerminalMuxer.screen,
    _ => null,
  };
}

/// One step of a muxer key sequence. A sequence is modelled as steps rather
/// than a hardcoded "prefix + char" so a prefix-based muxer (tmux/herdr/screen)
/// and the modal, prefix-less zellij share one execution engine.
sealed class MuxerKeyStep {
  const MuxerKeyStep();
}

/// A Control+letter chord (Ctrl+B, Ctrl+T, Ctrl+P, …).
class MuxerControlShot extends MuxerKeyStep {
  const MuxerControlShot(this.key);

  final TerminalKey key;

  @override
  bool operator ==(Object other) =>
      other is MuxerControlShot && other.key == key;

  @override
  int get hashCode => Object.hash(MuxerControlShot, key);
}

/// A named [TerminalKey] pressed on its own (an arrow, Tab, Escape, …).
class MuxerKeyStroke extends MuxerKeyStep {
  const MuxerKeyStroke(this.key);

  final TerminalKey key;

  @override
  bool operator ==(Object other) => other is MuxerKeyStroke && other.key == key;

  @override
  int get hashCode => Object.hash(MuxerKeyStroke, key);
}

/// Literal text typed into the terminal (a muxer command character like `c`).
class MuxerTextStep extends MuxerKeyStep {
  const MuxerTextStep(this.text);

  final String text;

  @override
  bool operator ==(Object other) => other is MuxerTextStep && other.text == text;

  @override
  int get hashCode => Object.hash(MuxerTextStep, text);
}

/// One entry in a muxer's action menu: its label, icon, and the key sequence
/// that triggers it. For a prefix-based muxer [steps] is what follows the
/// prefix (the engine prepends the configured prefix chord); for zellij [steps]
/// is the full modal chord sequence. [entersScrollMode] marks the action that
/// drops the muxer into its scrollback mode, so the bar can highlight the key.
class MuxerAction {
  const MuxerAction({
    required this.label,
    required this.icon,
    required this.steps,
    this.entersScrollMode = false,
  });

  final String label;
  final IconData icon;
  final List<MuxerKeyStep> steps;
  final bool entersScrollMode;
}

/// Sends the muxer's prefix key without following it with an action.
const _sendPrefixAction = MuxerAction(
  label: 'Send prefix',
  icon: Icons.keyboard_command_key_rounded,
  steps: <MuxerKeyStep>[],
);

const _tmuxActions = <MuxerAction>[
  _sendPrefixAction,
  MuxerAction(
    label: 'New window',
    icon: Icons.add_box_rounded,
    steps: [MuxerTextStep('c')],
  ),
  MuxerAction(
    label: 'Previous window',
    icon: Icons.skip_previous_rounded,
    steps: [MuxerTextStep('p')],
  ),
  MuxerAction(
    label: 'Next window',
    icon: Icons.skip_next_rounded,
    steps: [MuxerTextStep('n')],
  ),
  MuxerAction(
    label: 'Window list',
    icon: Icons.view_list_rounded,
    steps: [MuxerTextStep('w')],
  ),
  MuxerAction(
    label: 'Last window',
    icon: Icons.history_rounded,
    steps: [MuxerTextStep('l')],
  ),
  MuxerAction(
    label: 'Rename window',
    icon: Icons.drive_file_rename_outline_rounded,
    steps: [MuxerTextStep(',')],
  ),
  MuxerAction(
    label: 'Split horizontal',
    icon: Icons.splitscreen_rounded,
    steps: [MuxerTextStep('"')],
  ),
  MuxerAction(
    label: 'Split vertical',
    icon: Icons.vertical_split_rounded,
    steps: [MuxerTextStep('%')],
  ),
  MuxerAction(
    label: 'Pane left',
    icon: Icons.keyboard_arrow_left_rounded,
    steps: [MuxerKeyStroke(TerminalKey.arrowLeft)],
  ),
  MuxerAction(
    label: 'Pane right',
    icon: Icons.keyboard_arrow_right_rounded,
    steps: [MuxerKeyStroke(TerminalKey.arrowRight)],
  ),
  MuxerAction(
    label: 'Pane up',
    icon: Icons.keyboard_arrow_up_rounded,
    steps: [MuxerKeyStroke(TerminalKey.arrowUp)],
  ),
  MuxerAction(
    label: 'Pane down',
    icon: Icons.keyboard_arrow_down_rounded,
    steps: [MuxerKeyStroke(TerminalKey.arrowDown)],
  ),
  MuxerAction(
    label: 'Zoom pane',
    icon: Icons.zoom_out_map_rounded,
    steps: [MuxerTextStep('z')],
  ),
  MuxerAction(
    label: 'Command prompt',
    icon: Icons.keyboard_command_key_rounded,
    steps: [MuxerTextStep(':')],
  ),
  MuxerAction(
    label: 'Scrollback',
    icon: Icons.swap_vert_rounded,
    steps: [MuxerTextStep('[')],
    entersScrollMode: true,
  ),
  MuxerAction(
    label: 'Close pane',
    icon: Icons.close_fullscreen_rounded,
    steps: [MuxerTextStep('x')],
  ),
  MuxerAction(
    label: 'Close window',
    icon: Icons.disabled_by_default_rounded,
    steps: [MuxerTextStep('&')],
  ),
  MuxerAction(
    label: 'Detach',
    icon: Icons.logout_rounded,
    steps: [MuxerTextStep('d')],
  ),
];

const _herdrActions = <MuxerAction>[
  _sendPrefixAction,
  MuxerAction(
    label: 'New tab',
    icon: Icons.add_box_rounded,
    steps: [MuxerTextStep('c')],
  ),
  MuxerAction(
    label: 'Next tab',
    icon: Icons.skip_next_rounded,
    steps: [MuxerTextStep('n')],
  ),
  MuxerAction(
    label: 'Previous tab',
    icon: Icons.skip_previous_rounded,
    steps: [MuxerTextStep('p')],
  ),
  MuxerAction(
    label: 'Workspaces',
    icon: Icons.view_list_rounded,
    steps: [MuxerTextStep('w')],
  ),
  MuxerAction(
    label: 'Goto picker',
    icon: Icons.arrow_forward_rounded,
    steps: [MuxerTextStep('g')],
  ),
  MuxerAction(
    label: 'Toggle sidebar',
    icon: Icons.view_sidebar_rounded,
    steps: [MuxerTextStep('b')],
  ),
  MuxerAction(
    label: 'Split right',
    icon: Icons.vertical_split_rounded,
    steps: [MuxerTextStep('v')],
  ),
  MuxerAction(
    label: 'Split down',
    icon: Icons.splitscreen_rounded,
    steps: [MuxerTextStep('-')],
  ),
  MuxerAction(
    label: 'Pane left',
    icon: Icons.keyboard_arrow_left_rounded,
    steps: [MuxerTextStep('h')],
  ),
  MuxerAction(
    label: 'Pane down',
    icon: Icons.keyboard_arrow_down_rounded,
    steps: [MuxerTextStep('j')],
  ),
  MuxerAction(
    label: 'Pane up',
    icon: Icons.keyboard_arrow_up_rounded,
    steps: [MuxerTextStep('k')],
  ),
  MuxerAction(
    label: 'Pane right',
    icon: Icons.keyboard_arrow_right_rounded,
    steps: [MuxerTextStep('l')],
  ),
  MuxerAction(
    label: 'Zoom pane',
    icon: Icons.zoom_out_map_rounded,
    steps: [MuxerTextStep('z')],
  ),
  MuxerAction(
    label: 'Scrollback',
    icon: Icons.swap_vert_rounded,
    steps: [MuxerTextStep('[')],
    entersScrollMode: true,
  ),
  MuxerAction(
    label: 'Close pane',
    icon: Icons.close_fullscreen_rounded,
    steps: [MuxerTextStep('x')],
  ),
  MuxerAction(
    label: 'Detach',
    icon: Icons.logout_rounded,
    steps: [MuxerTextStep('q')],
  ),
];

const _screenActions = <MuxerAction>[
  _sendPrefixAction,
  MuxerAction(
    label: 'New window',
    icon: Icons.add_box_rounded,
    steps: [MuxerTextStep('c')],
  ),
  MuxerAction(
    label: 'Next window',
    icon: Icons.skip_next_rounded,
    steps: [MuxerTextStep('n')],
  ),
  MuxerAction(
    label: 'Previous window',
    icon: Icons.skip_previous_rounded,
    steps: [MuxerTextStep('p')],
  ),
  MuxerAction(
    label: 'Window list',
    icon: Icons.view_list_rounded,
    steps: [MuxerTextStep('"')],
  ),
  MuxerAction(
    label: 'Split horizontal',
    icon: Icons.splitscreen_rounded,
    steps: [MuxerTextStep('S')],
  ),
  MuxerAction(
    label: 'Split vertical',
    icon: Icons.vertical_split_rounded,
    steps: [MuxerTextStep('|')],
  ),
  MuxerAction(
    label: 'Next region',
    icon: Icons.keyboard_tab_rounded,
    steps: [MuxerKeyStroke(TerminalKey.tab)],
  ),
  MuxerAction(
    label: 'Scrollback',
    icon: Icons.swap_vert_rounded,
    steps: [MuxerTextStep('[')],
    entersScrollMode: true,
  ),
  MuxerAction(
    label: 'Kill window',
    icon: Icons.close_fullscreen_rounded,
    steps: [MuxerTextStep('k')],
  ),
  MuxerAction(
    label: 'Detach',
    icon: Icons.logout_rounded,
    steps: [MuxerTextStep('d')],
  ),
];

const _zellijActions = <MuxerAction>[
  MuxerAction(
    label: 'New tab',
    icon: Icons.add_box_rounded,
    steps: [MuxerControlShot(TerminalKey.keyT), MuxerTextStep('n')],
  ),
  MuxerAction(
    label: 'Next tab',
    icon: Icons.skip_next_rounded,
    steps: [MuxerControlShot(TerminalKey.keyT), MuxerTextStep('l')],
  ),
  MuxerAction(
    label: 'Previous tab',
    icon: Icons.skip_previous_rounded,
    steps: [MuxerControlShot(TerminalKey.keyT), MuxerTextStep('h')],
  ),
  MuxerAction(
    label: 'New pane',
    icon: Icons.add_box_rounded,
    steps: [MuxerControlShot(TerminalKey.keyP), MuxerTextStep('n')],
  ),
  MuxerAction(
    label: 'Split down',
    icon: Icons.splitscreen_rounded,
    steps: [MuxerControlShot(TerminalKey.keyP), MuxerTextStep('d')],
  ),
  MuxerAction(
    label: 'Split right',
    icon: Icons.vertical_split_rounded,
    steps: [MuxerControlShot(TerminalKey.keyP), MuxerTextStep('r')],
  ),
  MuxerAction(
    label: 'Pane left',
    icon: Icons.keyboard_arrow_left_rounded,
    steps: [MuxerControlShot(TerminalKey.keyP), MuxerTextStep('h')],
  ),
  MuxerAction(
    label: 'Pane down',
    icon: Icons.keyboard_arrow_down_rounded,
    steps: [MuxerControlShot(TerminalKey.keyP), MuxerTextStep('j')],
  ),
  MuxerAction(
    label: 'Pane up',
    icon: Icons.keyboard_arrow_up_rounded,
    steps: [MuxerControlShot(TerminalKey.keyP), MuxerTextStep('k')],
  ),
  MuxerAction(
    label: 'Pane right',
    icon: Icons.keyboard_arrow_right_rounded,
    steps: [MuxerControlShot(TerminalKey.keyP), MuxerTextStep('l')],
  ),
  MuxerAction(
    label: 'Toggle fullscreen',
    icon: Icons.fullscreen_rounded,
    steps: [MuxerControlShot(TerminalKey.keyP), MuxerTextStep('f')],
  ),
  MuxerAction(
    label: 'Scrollback',
    icon: Icons.swap_vert_rounded,
    steps: [MuxerControlShot(TerminalKey.keyS)],
    entersScrollMode: true,
  ),
  MuxerAction(
    label: 'Close pane',
    icon: Icons.close_fullscreen_rounded,
    steps: [MuxerControlShot(TerminalKey.keyP), MuxerTextStep('x')],
  ),
  MuxerAction(
    label: 'Detach',
    icon: Icons.logout_rounded,
    steps: [MuxerControlShot(TerminalKey.keyO), MuxerTextStep('d')],
  ),
];

extension TerminalMuxerDetails on TerminalMuxer {
  /// The label shown on the key and at the top of the action menu.
  String get label => switch (this) {
    TerminalMuxer.herdr => 'Herdr',
    TerminalMuxer.tmux => 'Tmux',
    TerminalMuxer.zellij => 'Zellij',
    TerminalMuxer.screen => 'Screen',
  };

  /// Whether the muxer listens for a single prefix chord the actions follow.
  /// zellij is modal (no single prefix), so it has no prefix key to send.
  bool get isPrefixBased => switch (this) {
    TerminalMuxer.herdr || TerminalMuxer.tmux || TerminalMuxer.screen => true,
    TerminalMuxer.zellij => false,
  };

  /// The prefix key the muxer uses by default, when the target pins none. The
  /// live key honours a room-configured [MuxerPrefixKey] over this.
  MuxerPrefixKey? get defaultPrefixKey => switch (this) {
    TerminalMuxer.tmux || TerminalMuxer.herdr => MuxerPrefixKey.controlB,
    TerminalMuxer.screen => MuxerPrefixKey.controlA,
    TerminalMuxer.zellij => null,
  };

  /// The action menu, in display order.
  List<MuxerAction> get actions => switch (this) {
    TerminalMuxer.herdr => _herdrActions,
    TerminalMuxer.tmux => _tmuxActions,
    TerminalMuxer.zellij => _zellijActions,
    TerminalMuxer.screen => _screenActions,
  };

  /// The sequence that leaves the muxer's scrollback mode: `q` for the
  /// prefix-based tiled muxers, Escape for screen and zellij.
  List<MuxerKeyStep> get scrollExitSteps => switch (this) {
    TerminalMuxer.tmux || TerminalMuxer.herdr => const [
      MuxerTextStep('q'),
    ],
    TerminalMuxer.screen || TerminalMuxer.zellij => const [
      MuxerKeyStroke(TerminalKey.escape),
    ],
  };

  /// The full key sequence an [action] sends, given the configured [prefixKey].
  /// A prefix-based muxer prepends its prefix chord; zellij's modal steps are
  /// already complete.
  List<MuxerKeyStep> actionSequence(
    MuxerAction action,
    MuxerPrefixKey prefixKey,
  ) {
    if (!isPrefixBased) {
      return action.steps;
    }
    return [MuxerControlShot(prefixKeyKey(prefixKey)), ...action.steps];
  }
}

/// The [TerminalKey] a [MuxerPrefixKey] sends as a control chord.
TerminalKey prefixKeyKey(MuxerPrefixKey prefixKey) {
  return switch (prefixKey) {
    MuxerPrefixKey.controlB => TerminalKey.keyB,
    MuxerPrefixKey.controlA => TerminalKey.keyA,
  };
}
