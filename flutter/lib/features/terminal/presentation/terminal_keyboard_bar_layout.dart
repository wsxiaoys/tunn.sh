import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_keycap.dart';

/// Identifies the collapsible drawer's toggle.
const keyboardBarToggleKey = Key('keyboardBarToggle');

/// Identifies the dock's inverted-T arrow pad shown while the drawer is open.
const keyboardBarArrowsKey = Key('keyboardBarArrows');

/// Identifies the soft-keyboard dismiss button (shown only while it is up).
const keyboardBarDismissKey = Key('keyboardBarDismiss');

/// Identifies the shell-symbol group on the drawer's top row.
const keyboardBarSymbolsKey = Key('keyboardBarSymbols');

/// Identifies the scrim that softens each scrolling row into the dock.
const keyboardBarEdgeFadeKey = Key('keyboardBarEdgeFade');

/// The Tab key (tap Tab, long-press Shift+Tab).
const keyboardBarTabKey = Key('keyboardBarTab');

/// The Enter key in the standard keyboard bar.
const keyboardBarEnterKey = Key('keyboardBarEnter');

/// Identifies the 2-row quick-reply keypad shown while an agent is blocked.
const keyboardBarBlockedKeypadKey = Key('keyboardBarBlockedKeypad');

/// Identifies the "Show keyboard" chrome button on the blocked keypad.
const keyboardBarShowKeyboardKey = Key('keyboardBarShowKeyboard');

/// Identifies the Enter confirm key on the blocked keypad.
const keyboardBarBlockedEnterKey = Key('keyboardBarBlockedEnter');

/// Identifies the "Standard keys" chrome button that dismisses the blocked keypad.
const keyboardBarExitBlockedKey = Key('keyboardBarExitBlocked');

const terminalKeyboardKeyHeight = terminalKeyHeight;
const terminalKeyboardKeyRadius = terminalKeyRadius;
const terminalKeyboardIconKeyMinWidth = terminalKeyMinWidth;
const terminalKeyboardTextKeyMinWidth = terminalKeyMinWidth;

/// A single-glyph key (`|`, `~`, `/`) is narrower than a word key, so the
/// drawer's top row shows Esc, Tab and the symbols up to `-` beside the arrow
/// pad on a 390pt phone, with `:` at its scroll edge.
const terminalKeyboardGlyphKeyMinWidth = 36.0;
const terminalKeyboardTextKeyHorizontalPadding = 10.0;

/// The gap between the drawer's two rows of keys.
const terminalKeyboardRowGap = 6.0;

/// The gap between a scrolling row's right edge and the dock beside it.
const terminalKeyboardDockGap = 4.0;

/// The width of the scrim that softens a scrolling row into the dock. Kept
/// short and backed by an equal trailing gutter so it never washes over a key
/// that has been scrolled fully into view.
const terminalKeyboardEdgeFadeWidth = 14.0;

/// The drawer toggle's chevron, a step smaller than an arrow key's glyph.
const terminalKeyboardToggleIconSize = 22.0;

/// An arrow keycap's width, and its column in the pad (the keycap plus the
/// two-point gap `TerminalKeyboardKeySurface` adds on each side), so Up lands
/// exactly above Down and the toggle shares the column grid.
const terminalKeyboardArrowKeyWidth = 42.0;
const terminalKeyboardArrowSlotWidth = terminalKeyboardArrowKeyWidth + 4;

const terminalKeyboardRepeatInitialDelay = Duration(milliseconds: 250);
const terminalKeyboardRepeatInterval = Duration(milliseconds: 60);

const terminalKeyboardFunctionKeys = [
  (label: 'F1', key: TerminalKey.f1),
  (label: 'F2', key: TerminalKey.f2),
  (label: 'F3', key: TerminalKey.f3),
  (label: 'F4', key: TerminalKey.f4),
  (label: 'F5', key: TerminalKey.f5),
  (label: 'F6', key: TerminalKey.f6),
  (label: 'F7', key: TerminalKey.f7),
  (label: 'F8', key: TerminalKey.f8),
  (label: 'F9', key: TerminalKey.f9),
  (label: 'F10', key: TerminalKey.f10),
  (label: 'F11', key: TerminalKey.f11),
  (label: 'F12', key: TerminalKey.f12),
];

const terminalKeyboardRepeatableActions = {
  TerminalKeyboardAction.home,
  TerminalKeyboardAction.end,
  TerminalKeyboardAction.pageUp,
  TerminalKeyboardAction.pageDown,
};

/// Navigation and function keys: reachable in the open drawer only, so the
/// collapsed strip stays one phone-width row.
const terminalKeyboardDrawerOnlyActions = {
  TerminalKeyboardAction.home,
  TerminalKeyboardAction.end,
  TerminalKeyboardAction.pageUp,
  TerminalKeyboardAction.pageDown,
  TerminalKeyboardAction.functionKeys,
};

/// The arrows the collapsed strip keeps (history and menus); Left / Right
/// live in the drawer's pad.
const terminalKeyboardCollapsedArrowActions = [
  TerminalKeyboardAction.arrowUp,
  TerminalKeyboardAction.arrowDown,
];

/// The primary keys the open drawer lifts from the bottom row onto the top
/// row, ahead of the shell symbols, so its two rows carry a balanced load.
const terminalKeyboardUpperRowActions = {
  TerminalKeyboardAction.escape,
  TerminalKeyboardAction.tab,
};

/// The shell symbols that live on the drawer's top row instead of the
/// collapsed row.
const terminalKeyboardSymbolActions = {
  TerminalKeyboardAction.colon,
  TerminalKeyboardAction.slash,
  TerminalKeyboardAction.pipe,
  TerminalKeyboardAction.dash,
};

/// The order the symbols read in on the drawer's top row.
const terminalKeyboardSymbolRowOrder = [
  TerminalKeyboardAction.pipe,
  TerminalKeyboardAction.slash,
  TerminalKeyboardAction.dash,
  TerminalKeyboardAction.colon,
];

/// `~` has no built-in action of its own, so it rides the custom-text path.
const terminalKeyboardTildeItem = TerminalKeyboardItem(
  id: 'symbols:tilde',
  kind: TerminalKeyboardItemKind.customText,
  label: '~',
  text: '~',
);

/// The arrows pulled out of the strip into the pinned inverted-T pad.
const terminalKeyboardArrowActions = {
  TerminalKeyboardAction.arrowUp,
  TerminalKeyboardAction.arrowDown,
  TerminalKeyboardAction.arrowLeft,
  TerminalKeyboardAction.arrowRight,
};

/// Partitioned keyboard bar items for both collapsed and expanded layouts.
class TerminalKeyboardBarLayout {
  const TerminalKeyboardBarLayout({
    required this.arrows,
    required this.primary,
    required this.upper,
    required this.lower,
    required this.symbols,
    required this.collapsedArrows,
  });

  final List<TerminalKeyboardItem> arrows;
  final List<TerminalKeyboardItem> primary;
  final List<TerminalKeyboardItem> upper;
  final List<TerminalKeyboardItem> lower;
  final List<TerminalKeyboardItem> symbols;
  final List<TerminalKeyboardItem> collapsedArrows;
}

/// Merges configured [rows] into one deduplicated key set and partitions them
/// into the collapsed strip, expanded drawer rows, symbol group, and arrow pad.
TerminalKeyboardBarLayout partitionTerminalKeyboardItems(
  List<TerminalKeyboardRow> rows, {
  required bool includeUpload,
}) {
  final seen = <TerminalKeyboardAction>{};
  final items = <TerminalKeyboardItem>[];
  for (final row in rows) {
    for (final item in row.items) {
      final action = item.action;
      if (item.kind == TerminalKeyboardItemKind.builtIn && action != null) {
        // The Upload key drives an app-level action rather than a terminal
        // key, so it renders only while the page supplies the callback.
        if (action == TerminalKeyboardAction.upload && !includeUpload) {
          continue;
        }
        if (!seen.add(action)) {
          continue;
        }
      }
      items.add(item);
    }
  }

  final arrows = [
    for (final item in items)
      if (_hasAction(item, terminalKeyboardArrowActions)) item,
  ];
  final main = [
    for (final item in items)
      if (!_hasAction(item, terminalKeyboardArrowActions) &&
          !_hasAction(item, terminalKeyboardSymbolActions))
        item,
  ];
  final primary = [
    for (final item in main)
      if (!_hasAction(item, terminalKeyboardDrawerOnlyActions)) item,
  ];
  final upper = [
    for (final item in main)
      if (_hasAction(item, terminalKeyboardUpperRowActions)) item,
  ];
  final lower = [
    for (final item in main)
      if (!_hasAction(item, terminalKeyboardUpperRowActions)) item,
  ];
  final bySymbolAction = <TerminalKeyboardAction, TerminalKeyboardItem>{
    for (final item in items)
      if (item.action != null &&
          terminalKeyboardSymbolActions.contains(item.action))
        item.action!: item,
  };
  final symbols = <TerminalKeyboardItem>[
    for (final action in terminalKeyboardSymbolRowOrder)
      if (bySymbolAction.containsKey(action)) bySymbolAction[action]!,
  ];
  symbols.insert(symbols.isEmpty ? 0 : 1, terminalKeyboardTildeItem);

  final collapsedArrows = [
    for (final action in terminalKeyboardCollapsedArrowActions)
      for (final item in arrows)
        if (item.action == action) item,
  ];

  return TerminalKeyboardBarLayout(
    arrows: arrows,
    primary: primary,
    upper: upper,
    lower: lower,
    symbols: symbols,
    collapsedArrows: collapsedArrows,
  );
}

bool _hasAction(
  TerminalKeyboardItem item,
  Set<TerminalKeyboardAction> actions,
) {
  final action = item.action;
  return item.kind == TerminalKeyboardItemKind.builtIn &&
      action != null &&
      actions.contains(action);
}

/// Maps an uppercase ASCII letter (`'A'`..`'Z'`) to its [TerminalKey], or null
/// when unrecognized.
TerminalKey? controlKeyFor(String? key) {
  return switch (key) {
    'A' => TerminalKey.keyA,
    'B' => TerminalKey.keyB,
    'C' => TerminalKey.keyC,
    'D' => TerminalKey.keyD,
    'E' => TerminalKey.keyE,
    'F' => TerminalKey.keyF,
    'G' => TerminalKey.keyG,
    'H' => TerminalKey.keyH,
    'I' => TerminalKey.keyI,
    'J' => TerminalKey.keyJ,
    'K' => TerminalKey.keyK,
    'L' => TerminalKey.keyL,
    'M' => TerminalKey.keyM,
    'N' => TerminalKey.keyN,
    'O' => TerminalKey.keyO,
    'P' => TerminalKey.keyP,
    'Q' => TerminalKey.keyQ,
    'R' => TerminalKey.keyR,
    'S' => TerminalKey.keyS,
    'T' => TerminalKey.keyT,
    'U' => TerminalKey.keyU,
    'V' => TerminalKey.keyV,
    'W' => TerminalKey.keyW,
    'X' => TerminalKey.keyX,
    'Y' => TerminalKey.keyY,
    'Z' => TerminalKey.keyZ,
    _ => null,
  };
}

/// Icon and [TerminalKey] pair for an arrow [TerminalKeyboardAction].
(IconData, TerminalKey) terminalKeyboardArrowGlyph(
  TerminalKeyboardAction action,
) {
  return switch (action) {
    TerminalKeyboardAction.arrowUp => (
      Icons.keyboard_arrow_up_rounded,
      TerminalKey.arrowUp,
    ),
    TerminalKeyboardAction.arrowDown => (
      Icons.keyboard_arrow_down_rounded,
      TerminalKey.arrowDown,
    ),
    TerminalKeyboardAction.arrowLeft => (
      Icons.keyboard_arrow_left_rounded,
      TerminalKey.arrowLeft,
    ),
    _ => (Icons.keyboard_arrow_right_rounded, TerminalKey.arrowRight),
  };
}

/// Maps a built-in action that sends a plain [TerminalKey], or null otherwise.
TerminalKey? terminalKeyForBuiltInAction(TerminalKeyboardAction action) {
  return switch (action) {
    TerminalKeyboardAction.escape => TerminalKey.escape,
    TerminalKeyboardAction.tab => TerminalKey.tab,
    TerminalKeyboardAction.enter => TerminalKey.enter,
    TerminalKeyboardAction.home => TerminalKey.home,
    TerminalKeyboardAction.end => TerminalKey.end,
    TerminalKeyboardAction.pageUp => TerminalKey.pageUp,
    TerminalKeyboardAction.pageDown => TerminalKey.pageDown,
    _ => null,
  };
}

/// Maps a built-in Ctrl+key action to its [TerminalKey], or null otherwise.
TerminalKey? controlKeyForBuiltInAction(TerminalKeyboardAction action) {
  return switch (action) {
    TerminalKeyboardAction.controlC => TerminalKey.keyC,
    TerminalKeyboardAction.controlD => TerminalKey.keyD,
    TerminalKeyboardAction.controlZ => TerminalKey.keyZ,
    TerminalKeyboardAction.controlL => TerminalKey.keyL,
    _ => null,
  };
}

/// Maps a built-in symbol action to its literal text, or null otherwise.
String? textForBuiltInAction(TerminalKeyboardAction action) {
  return switch (action) {
    TerminalKeyboardAction.colon => ':',
    TerminalKeyboardAction.slash => '/',
    TerminalKeyboardAction.pipe => '|',
    TerminalKeyboardAction.dash => '-',
    _ => null,
  };
}
