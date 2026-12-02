import 'dart:async';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// The terminal's key bar: pure terminal keys. App-level tools (upload,
/// snippets, fullscreen) live in the header's tools menu, and the muxer's tabs
/// in the `[N]` tab selector, so nothing here blind-fires muxer chords.
class TerminalKeyboardBar extends StatefulWidget {
  const TerminalKeyboardBar({
    required this.controller,
    required this.focusNode,
    required this.palette,
    required this.brightness,
    required this.rows,
    required this.fullscreen,
    this.inputLineActive = false,
    this.keyboardUp = false,
    this.onToggleKeyboardCompose,
    this.leadingActions = const [],
    super.key,
  });

  final TerminalSessionController controller;
  final FocusNode focusNode;
  final AppPalette palette;
  final Brightness brightness;
  final List<TerminalKeyboardRow> rows;
  final bool fullscreen;

  /// Input line mode: key taps must NOT pull up the soft keyboard (the user is
  /// reading/scrolling and typing goes through the separate input field).
  final bool inputLineActive;

  /// Whether the soft keyboard is currently up, so the fullscreen bar's
  /// contextual keyboard/input-line control shows the right glyph.
  final bool keyboardUp;

  /// The contextual keyboard/input-line control: hide the soft keyboard when it
  /// is up, otherwise hide or show the input line. Shown in the bar's leading
  /// slot only in fullscreen (the header is hidden then).
  final VoidCallback? onToggleKeyboardCompose;

  /// Extra chrome shown in the leading slot in fullscreen, after the
  /// keyboard/input-line control — the `[N]` tab button and the tools menu,
  /// which the hidden header would otherwise carry.
  final List<Widget> leadingActions;

  @override
  State<TerminalKeyboardBar> createState() => _TerminalKeyboardBarState();
}

class _TerminalKeyboardBarState extends State<TerminalKeyboardBar> {
  /// The drawer opens collapsed: one row of keys keeps the terminal viewport
  /// tall, and the chevron reveals the symbols, navigation keys and arrow pad.
  bool _expanded = false;

  TerminalSessionController get controller => widget.controller;
  FocusNode get focusNode => widget.focusNode;
  AppPalette get palette => widget.palette;
  Brightness get brightness => widget.brightness;
  List<TerminalKeyboardRow> get rows => widget.rows;
  bool get fullscreen => widget.fullscreen;
  bool get inputLineActive => widget.inputLineActive;
  bool get keyboardUp => widget.keyboardUp;
  VoidCallback? get onToggleKeyboardCompose => widget.onToggleKeyboardCompose;

  @override
  Widget build(BuildContext context) {
    final safePadding = MediaQuery.paddingOf(context);
    final rowHeight = rows.isEmpty
        ? terminalKeyboardRowHeightDefault
        : rows.first.height;
    // The configured row height sets the bar's vertical rhythm: the keycaps
    // are a fixed height, centred with this inset above and below.
    final inset = ((rowHeight - _keyHeight) / 2).clamp(4.0, 16.0);
    // The configured rows stay the source of the key set, but the bar owns the
    // layout. Collapsed, one row holds the primary keys (everything but the
    // shell symbols and the drawer-only navigation keys) followed by Up and
    // Down. Expanded, the drawer splits the keys across two rows — Esc / Tab
    // and the shell symbols on top, the rest below — beside the inverted-T
    // arrow pad.
    final items = _mergedItems();
    final arrows = [
      for (final item in items)
        if (_isArrow(item)) item,
    ];
    final main = [
      for (final item in items)
        if (!_isArrow(item) && !_isSymbol(item)) item,
    ];
    final primary = [
      for (final item in main)
        if (!_isDrawerOnly(item)) item,
    ];
    final upper = [
      for (final item in main)
        if (_isUpperRowKey(item)) item,
    ];
    final lower = [
      for (final item in main)
        if (!_isUpperRowKey(item)) item,
    ];
    final symbols = _symbolItems(items);
    final collapsedArrows = [
      for (final action in _collapsedArrowActions)
        for (final item in arrows)
          if (item.action == action) item,
    ];

    return ListenableBuilder(
      listenable: controller.keyboard,
      builder: (context, _) {
        return DecoratedBox(
          decoration: BoxDecoration(
            color: palette.canvasFor(brightness),
            border: Border(
              top: BorderSide(color: palette.hairlineFor(brightness)),
            ),
          ),
          child: SafeArea(
            top: false,
            left: false,
            right: false,
            child: AnimatedSize(
              duration: const Duration(milliseconds: 140),
              curve: Curves.easeOutCubic,
              alignment: Alignment.bottomCenter,
              child: Padding(
                padding: EdgeInsets.only(
                  top: inset,
                  bottom: inset,
                  right: safePadding.right + 4,
                ),
                child: SizedBox(
                  height: _expanded ? _keyHeight * 2 + _rowGap : _keyHeight,
                  child: Row(
                    crossAxisAlignment: CrossAxisAlignment.stretch,
                    children: [
                      // In fullscreen the header is hidden, so the bar carries
                      // the same contextual keyboard/input-line control, the
                      // `[N]` tab button and the tools menu in its leading,
                      // non-scrolling slot.
                      if (fullscreen)
                        Padding(
                          padding: EdgeInsets.only(left: safePadding.left),
                          child: Row(
                            mainAxisSize: MainAxisSize.min,
                            children: [
                              _buildKeyboardComposeButton(),
                              ...widget.leadingActions,
                            ],
                          ),
                        ),
                      Expanded(
                        child: _expanded
                            ? _buildDrawer(
                                context,
                                upper: upper,
                                symbols: symbols,
                                lower: lower,
                                arrows: arrows,
                                safePadding: safePadding,
                              )
                            : Row(
                                children: [
                                  Expanded(
                                    child: _buildCollapsedStrip(
                                      context,
                                      items: [...primary, ...collapsedArrows],
                                      safePadding: safePadding,
                                    ),
                                  ),
                                  const SizedBox(width: _dockGap),
                                  _buildDrawerToggle(expanded: false),
                                ],
                              ),
                      ),
                    ],
                  ),
                ),
              ),
            ),
          ),
        );
      },
    );
  }

  /// The collapsed row. When every key fits at a comfortable width it lays
  /// them out edge to edge with no scrolling — the shipped default on a phone;
  /// a longer custom layout falls back to the scrolling strip.
  Widget _buildCollapsedStrip(
    BuildContext context, {
    required List<TerminalKeyboardItem> items,
    required EdgeInsets safePadding,
  }) {
    return LayoutBuilder(
      builder: (context, constraints) {
        final leftPad = fullscreen ? 2.0 : safePadding.left + 6;
        final available = constraints.maxWidth - leftPad;
        final slot = items.isEmpty ? 0.0 : available / items.length;
        // Edge to edge only where keys must share a tight (phone) width; a
        // roomier bar keeps natural key widths, and a longer custom layout
        // scrolls.
        final fits =
            slot >= _compactKeyMinSlotWidth && slot <= _compactKeyMaxSlotWidth;
        if (!fits) {
          return _buildStrip(
            context,
            children: [for (final item in items) _buildItem(context, item)],
            safePadding: safePadding,
          );
        }
        return Padding(
          key: keyboardBarPrimaryRowKey,
          padding: EdgeInsets.only(left: leftPad),
          child: Row(
            children: [
              for (final item in items)
                Expanded(child: _buildItem(context, item, compact: true)),
            ],
          ),
        );
      },
    );
  }

  /// The open drawer: two scrolling rows with the dock pinned over their right
  /// end. The top row reaches in under the dock's empty top-left slot, so it
  /// ends beside Up; the bottom row ends beside Left.
  Widget _buildDrawer(
    BuildContext context, {
    required List<TerminalKeyboardItem> upper,
    required List<TerminalKeyboardItem> symbols,
    required List<TerminalKeyboardItem> lower,
    required List<TerminalKeyboardItem> arrows,
    required EdgeInsets safePadding,
  }) {
    return Stack(
      children: [
        Column(
          children: [
            Padding(
              padding: const EdgeInsets.only(
                right: _arrowSlotWidth * 2 + _dockGap,
              ),
              child: _buildStrip(
                context,
                children: [
                  for (final item in upper) _buildItem(context, item),
                  KeyedSubtree(
                    key: keyboardBarSymbolsKey,
                    child: Row(
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        for (final item in symbols) _buildItem(context, item),
                      ],
                    ),
                  ),
                ],
                safePadding: safePadding,
              ),
            ),
            const SizedBox(height: _rowGap),
            Padding(
              padding: const EdgeInsets.only(
                right: _arrowSlotWidth * 3 + _dockGap,
              ),
              child: _buildStrip(
                context,
                children: [for (final item in lower) _buildItem(context, item)],
                safePadding: safePadding,
              ),
            ),
          ],
        ),
        Positioned(top: 0, right: 0, bottom: 0, child: _buildDock(arrows)),
      ],
    );
  }

  /// One horizontally scrolling row of keys. Its right end softens into the
  /// dock through a short scrim confined to a key-free gutter: the strip's
  /// trailing padding equals the scrim's width, so the last key, once scrolled
  /// to, sits fully clear of it, and only a key still sliding past the edge
  /// (inviting a swipe) is faded.
  Widget _buildStrip(
    BuildContext context, {
    required List<Widget> children,
    required EdgeInsets safePadding,
  }) {
    final canvas = palette.canvasFor(brightness);
    return SizedBox(
      height: _keyHeight,
      child: Stack(
        children: [
          ListView(
            scrollDirection: Axis.horizontal,
            padding: EdgeInsets.only(
              left: safePadding.left + 6,
              right: _edgeFadeWidth,
            ),
            children: children,
          ),
          Positioned(
            top: 0,
            right: 0,
            bottom: 0,
            width: _edgeFadeWidth,
            child: IgnorePointer(
              child: DecoratedBox(
                key: keyboardBarEdgeFadeKey,
                decoration: BoxDecoration(
                  gradient: LinearGradient(
                    colors: [canvas.withValues(alpha: 0), canvas],
                  ),
                ),
              ),
            ),
          ),
        ],
      ),
    );
  }

  /// The fixed right-hand dock of the open drawer: a 3×2 grid with the toggle
  /// in the top-right corner (the same column it holds while collapsed) and
  /// the arrows as an inverted-T beneath and beside it — Up directly above
  /// Down. Its top-left slot is empty and lets the top row pass under it.
  Widget _buildDock(List<TerminalKeyboardItem> arrows) {
    return Column(
      key: arrows.isNotEmpty ? keyboardBarArrowsKey : null,
      mainAxisSize: MainAxisSize.min,
      children: [
        Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            const SizedBox(width: _arrowSlotWidth, height: _keyHeight),
            if (arrows.isNotEmpty)
              _buildArrow(arrows, TerminalKeyboardAction.arrowUp)
            else
              const SizedBox(width: _arrowSlotWidth, height: _keyHeight),
            _buildDrawerToggle(expanded: true),
          ],
        ),
        const SizedBox(height: _rowGap),
        Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            if (arrows.isNotEmpty) ...[
              _buildArrow(arrows, TerminalKeyboardAction.arrowLeft),
              _buildArrow(arrows, TerminalKeyboardAction.arrowDown),
              _buildArrow(arrows, TerminalKeyboardAction.arrowRight),
            ] else
              const SizedBox(width: _arrowSlotWidth * 3, height: _keyHeight),
          ],
        ),
      ],
    );
  }

  /// The fullscreen bar's leading contextual control, the same action as the
  /// header button: tap hides the soft keyboard when it is up, otherwise it
  /// hides or shows the input line. Chrome, not a keycap, pinned outside the
  /// scrolling strip.
  Widget _buildKeyboardComposeButton() {
    return _ChromeButton(
      key: keyboardBarKeyboardComposeKey,
      tooltip: keyboardUp
          ? 'Hide keyboard'
          : (inputLineActive ? 'Hide input line' : 'Input line'),
      icon: keyboardUp ? Icons.keyboard_hide_rounded : Icons.edit_note_rounded,
      iconSize: _toggleIconSize,
      color: !keyboardUp && inputLineActive
          ? palette.accentFor(brightness)
          : palette.mutedForegroundFor(brightness),
      onPressed: onToggleKeyboardCompose ?? () {},
    );
  }

  /// The drawer toggle: chrome, not a keycap — a borderless, muted disclosure
  /// chevron, smaller than the arrow keys' glyphs and with no keycap behind
  /// it, so it never reads as a cursor key beside the pad.
  Widget _buildDrawerToggle({required bool expanded}) {
    return KeyedSubtree(
      key: keyboardBarToggleKey,
      child: _ChromeButton(
        tooltip: expanded ? 'Collapse keys' : 'Expand keys',
        icon: expanded ? Icons.expand_more_rounded : Icons.expand_less_rounded,
        iconSize: _toggleIconSize,
        color: palette.mutedForegroundFor(brightness),
        onPressed: () => setState(() => _expanded = !_expanded),
      ),
    );
  }

  /// One arrow of the pad. A configured-out arrow renders an empty slot so the
  /// inverted-T alignment (Up directly above Down) never shifts.
  Widget _buildArrow(
    List<TerminalKeyboardItem> arrows,
    TerminalKeyboardAction action,
  ) {
    if (!arrows.any((item) => item.action == action)) {
      return const SizedBox(width: _arrowSlotWidth, height: _keyHeight);
    }
    final (icon, key) = _arrowGlyph(action);
    return SizedBox(
      width: _arrowSlotWidth,
      child: _Key(
        icon: icon,
        repeat: true,
        palette: palette,
        brightness: brightness,
        minWidth: _arrowKeyWidth,
        onPressed: () => _sendKey(key),
      ),
    );
  }

  /// Merges the configured rows into one ordered key set. A built-in action
  /// that appears more than once collapses to its first occurrence now that the
  /// bar owns the whole layout — the same key in two rows is one key on screen.
  List<TerminalKeyboardItem> _mergedItems() {
    final seen = <TerminalKeyboardAction>{};
    final items = <TerminalKeyboardItem>[];
    for (final row in rows) {
      for (final item in row.items) {
        final action = item.action;
        if (item.kind == TerminalKeyboardItemKind.builtIn &&
            action != null &&
            !seen.add(action)) {
          continue;
        }
        items.add(item);
      }
    }
    return items;
  }

  /// The shell symbols for the drawer's top row, in a fixed reading order, plus
  /// `~` (which has no built-in action and rides the custom-text path).
  List<TerminalKeyboardItem> _symbolItems(List<TerminalKeyboardItem> items) {
    final byAction = <TerminalKeyboardAction, TerminalKeyboardItem>{
      for (final item in items)
        if (item.action != null && _symbolActions.contains(item.action))
          item.action!: item,
    };
    final symbols = <TerminalKeyboardItem>[
      for (final action in _symbolRowOrder)
        if (byAction.containsKey(action)) byAction[action]!,
    ];
    symbols.insert(symbols.isEmpty ? 0 : 1, _tildeItem);
    return symbols;
  }

  bool _isArrow(TerminalKeyboardItem item) => _hasAction(item, _arrowActions);

  bool _isSymbol(TerminalKeyboardItem item) => _hasAction(item, _symbolActions);

  bool _isDrawerOnly(TerminalKeyboardItem item) =>
      _hasAction(item, _drawerOnlyActions);

  bool _isUpperRowKey(TerminalKeyboardItem item) =>
      _hasAction(item, _upperRowActions);

  bool _hasAction(
    TerminalKeyboardItem item,
    Set<TerminalKeyboardAction> actions,
  ) {
    final action = item.action;
    return item.kind == TerminalKeyboardItemKind.builtIn &&
        action != null &&
        actions.contains(action);
  }

  Widget _buildItem(
    BuildContext context,
    TerminalKeyboardItem item, {
    bool compact = false,
  }) {
    final action = item.action;
    if (item.kind == TerminalKeyboardItemKind.builtIn && action != null) {
      return _buildAction(context, action, compact: compact);
    }
    return _Key(
      label: item.displayLabel,
      palette: palette,
      brightness: brightness,
      compact: compact,
      onPressed: () => _triggerCustomItem(item),
    );
  }

  Widget _buildAction(
    BuildContext context,
    TerminalKeyboardAction action, {
    bool compact = false,
  }) {
    switch (action) {
      case TerminalKeyboardAction.control:
        return _ToggleKey(
          label: action.label,
          palette: palette,
          brightness: brightness,
          compact: compact,
          selected: controller.keyboard.ctrl,
          onPressed: () {
            controller.keyboard.ctrl = !controller.keyboard.ctrl;
            _focusTerminal();
          },
        );
      case TerminalKeyboardAction.alt:
        return _ToggleKey(
          label: action.label,
          palette: palette,
          brightness: brightness,
          compact: compact,
          selected: controller.keyboard.alt,
          onPressed: () {
            controller.keyboard.alt = !controller.keyboard.alt;
            _focusTerminal();
          },
        );
      case TerminalKeyboardAction.tab:
        // A tap sends Tab; a long press sends Shift+Tab (back-tab), which
        // phones otherwise cannot type at all.
        return _Key(
          key: keyboardBarTabKey,
          label: action.label,
          palette: palette,
          brightness: brightness,
          compact: compact,
          onPressed: () => _sendKey(TerminalKey.tab),
          onLongPress: () => _sendKey(TerminalKey.tab, shift: true),
        );
      case TerminalKeyboardAction.arrowUp:
      case TerminalKeyboardAction.arrowDown:
      case TerminalKeyboardAction.arrowLeft:
      case TerminalKeyboardAction.arrowRight:
        final (icon, key) = _arrowGlyph(action);
        return _Key(
          icon: icon,
          palette: palette,
          brightness: brightness,
          compact: compact,
          repeat: true,
          onPressed: () => _sendKey(key),
        );
      case TerminalKeyboardAction.paste:
        return _Key(
          icon: Icons.content_paste_rounded,
          palette: palette,
          brightness: brightness,
          compact: compact,
          onPressed: _paste,
        );
      case TerminalKeyboardAction.functionKeys:
        return _MenuKey<TerminalKey>(
          label: 'Fn',
          tooltip: 'Function keys',
          palette: palette,
          brightness: brightness,
          onSelected: _sendKey,
          items: [
            for (final item in _functionKeys)
              PopupMenuItem(value: item.key, child: Text(item.label)),
          ],
        );
      case TerminalKeyboardAction.escape:
      case TerminalKeyboardAction.home:
      case TerminalKeyboardAction.end:
      case TerminalKeyboardAction.pageUp:
      case TerminalKeyboardAction.pageDown:
      case TerminalKeyboardAction.controlC:
      case TerminalKeyboardAction.controlD:
      case TerminalKeyboardAction.controlZ:
      case TerminalKeyboardAction.controlL:
      case TerminalKeyboardAction.colon:
      case TerminalKeyboardAction.slash:
      case TerminalKeyboardAction.pipe:
      case TerminalKeyboardAction.dash:
        return _Key(
          label: action.label,
          palette: palette,
          brightness: brightness,
          compact: compact,
          repeat: _repeatableActions.contains(action),
          onPressed: () => _triggerAction(action),
        );
    }
  }

  (IconData, TerminalKey) _arrowGlyph(TerminalKeyboardAction action) {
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

  void _triggerAction(TerminalKeyboardAction action) {
    switch (action) {
      case TerminalKeyboardAction.escape:
        _sendKey(TerminalKey.escape);
      case TerminalKeyboardAction.tab:
        _sendKey(TerminalKey.tab);
      case TerminalKeyboardAction.home:
        _sendKey(TerminalKey.home);
      case TerminalKeyboardAction.end:
        _sendKey(TerminalKey.end);
      case TerminalKeyboardAction.pageUp:
        _sendKey(TerminalKey.pageUp);
      case TerminalKeyboardAction.pageDown:
        _sendKey(TerminalKey.pageDown);
      case TerminalKeyboardAction.controlC:
        _sendControl(TerminalKey.keyC);
      case TerminalKeyboardAction.controlD:
        _sendControl(TerminalKey.keyD);
      case TerminalKeyboardAction.controlZ:
        _sendControl(TerminalKey.keyZ);
      case TerminalKeyboardAction.controlL:
        _sendControl(TerminalKey.keyL);
      case TerminalKeyboardAction.colon:
        _sendText(':');
      case TerminalKeyboardAction.slash:
        _sendText('/');
      case TerminalKeyboardAction.pipe:
        _sendText('|');
      case TerminalKeyboardAction.dash:
        _sendText('-');
      case TerminalKeyboardAction.control:
      case TerminalKeyboardAction.alt:
      case TerminalKeyboardAction.arrowUp:
      case TerminalKeyboardAction.arrowDown:
      case TerminalKeyboardAction.arrowLeft:
      case TerminalKeyboardAction.arrowRight:
      case TerminalKeyboardAction.paste:
      case TerminalKeyboardAction.functionKeys:
        break;
    }
  }

  void _triggerCustomItem(TerminalKeyboardItem item) {
    switch (item.kind) {
      case TerminalKeyboardItemKind.customText:
        final text = item.submit ? '${item.text ?? ''}\r' : item.text;
        if (text != null && text.isNotEmpty) {
          _sendText(text);
        } else {
          _focusTerminal();
        }
      case TerminalKeyboardItemKind.customControl:
        final key = _controlKeyFor(item.controlKey);
        if (key != null) {
          _sendControl(key);
        } else {
          _focusTerminal();
        }
      case TerminalKeyboardItemKind.builtIn:
        final action = item.action;
        if (action != null) {
          _triggerAction(action);
        }
    }
  }

  void _sendKey(TerminalKey key, {bool shift = false}) {
    controller.sendKey(key, shift: shift);
    _focusTerminal();
  }

  void _sendControl(TerminalKey key) {
    controller.sendControl(key);
    _focusTerminal();
  }

  void _sendText(String text) {
    controller.sendText(text);
    _focusTerminal();
  }

  Future<void> _paste() async {
    final data = await Clipboard.getData(Clipboard.kTextPlain);
    final text = data?.text;
    if (text != null && text.isNotEmpty) {
      controller.paste(text);
    }
    _focusTerminal();
  }

  void _focusTerminal() {
    // In Input line mode a key tap is a read/scroll aid: send the key but keep
    // the soft keyboard hidden.
    if (inputLineActive) {
      return;
    }
    if (focusNode.canRequestFocus) {
      focusNode.requestFocus();
    }
  }
}

const _functionKeys = [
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

const _repeatInitialDelay = Duration(milliseconds: 250);
const _repeatInterval = Duration(milliseconds: 60);
const _repeatableActions = {
  TerminalKeyboardAction.home,
  TerminalKeyboardAction.end,
  TerminalKeyboardAction.pageUp,
  TerminalKeyboardAction.pageDown,
};
const _keyHeight = 36.0;
const _keyRadius = 8.0;
const _iconKeyMinWidth = 44.0;
const _textKeyMinWidth = 44.0;

/// A single-glyph key (`|`, `~`, `/`) is narrower than a word key, so the
/// drawer's top row shows Esc, Tab and the symbols up to `-` beside the arrow
/// pad on a 390pt phone, with `:` at its scroll edge.
const _glyphKeyMinWidth = 36.0;
const _textKeyHorizontalPadding = 10.0;

/// The gap between the drawer's two rows of keys.
const _rowGap = 6.0;

/// The gap between a scrolling row's right edge and the dock beside it.
const _dockGap = 4.0;

/// The width of the scrim that softens a scrolling row into the dock. Kept
/// short and backed by an equal trailing gutter so it never washes over a key
/// that has been scrolled fully into view.
const _edgeFadeWidth = 14.0;

/// The drawer toggle's chevron, a step smaller than an arrow key's glyph.
const _toggleIconSize = 22.0;

/// An arrow keycap's width, and its column in the pad (the keycap plus the
/// two-point gap [_KeySurface] adds on each side), so Up lands exactly above
/// Down and the toggle shares the column grid.
const _arrowKeyWidth = 42.0;
const _arrowSlotWidth = _arrowKeyWidth + 4;

/// Identifies the collapsible drawer's toggle.
const keyboardBarToggleKey = Key('keyboardBarToggle');

/// Identifies the dock's inverted-T arrow pad shown while the drawer is open.
const keyboardBarArrowsKey = Key('keyboardBarArrows');

/// Identifies the shell-symbol group on the drawer's top row.
const keyboardBarSymbolsKey = Key('keyboardBarSymbols');

/// Identifies the scrim that softens each scrolling row into the dock.
const keyboardBarEdgeFadeKey = Key('keyboardBarEdgeFade');

/// Identifies the fullscreen bar's leading keyboard/input-line button.
const keyboardBarKeyboardComposeKey = Key('keyboardBarKeyboardCompose');

/// The collapsed strip when it lays out edge to edge (no scrolling).
const keyboardBarPrimaryRowKey = Key('keyboardBarPrimaryRow');

/// The Tab key (tap Tab, long-press Shift+Tab).
const keyboardBarTabKey = Key('keyboardBarTab');

/// The narrowest slot a key may get before the collapsed strip gives up on
/// fitting edge to edge and scrolls instead.
const _compactKeyMinSlotWidth = 34.0;

/// The widest slot the edge-to-edge strip hands out; above it every key fits
/// at its natural width, so the bar lays them out that way instead.
const _compactKeyMaxSlotWidth = 56.0;

/// Navigation and function keys: reachable in the open drawer only, so the
/// collapsed strip stays one phone-width row.
const _drawerOnlyActions = {
  TerminalKeyboardAction.home,
  TerminalKeyboardAction.end,
  TerminalKeyboardAction.pageUp,
  TerminalKeyboardAction.pageDown,
  TerminalKeyboardAction.functionKeys,
};

/// The arrows the collapsed strip keeps (history and menus); Left / Right
/// live in the drawer's pad.
const _collapsedArrowActions = [
  TerminalKeyboardAction.arrowUp,
  TerminalKeyboardAction.arrowDown,
];

/// The primary keys the open drawer lifts from the bottom row onto the top
/// row, ahead of the shell symbols, so its two rows carry a balanced load.
const _upperRowActions = {
  TerminalKeyboardAction.escape,
  TerminalKeyboardAction.tab,
};

/// The shell symbols that live on the drawer's top row instead of the
/// collapsed row.
const _symbolActions = {
  TerminalKeyboardAction.colon,
  TerminalKeyboardAction.slash,
  TerminalKeyboardAction.pipe,
  TerminalKeyboardAction.dash,
};

/// The order the symbols read in on the drawer's top row.
const _symbolRowOrder = [
  TerminalKeyboardAction.pipe,
  TerminalKeyboardAction.slash,
  TerminalKeyboardAction.dash,
  TerminalKeyboardAction.colon,
];

/// `~` has no built-in action of its own, so it rides the custom-text path.
const _tildeItem = TerminalKeyboardItem(
  id: 'symbols:tilde',
  kind: TerminalKeyboardItemKind.customText,
  label: '~',
  text: '~',
);

/// The arrows pulled out of the strip into the pinned inverted-T pad.
const _arrowActions = {
  TerminalKeyboardAction.arrowUp,
  TerminalKeyboardAction.arrowDown,
  TerminalKeyboardAction.arrowLeft,
  TerminalKeyboardAction.arrowRight,
};

TerminalKey? _controlKeyFor(String? key) {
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

/// The one keycap look every key shares: the key surface with a hairline edge
/// and a one-point bottom lip. An armed modifier (or the muxer key in scroll
/// mode) swaps to an accent edge, lip and label over a soft accent wash.
BoxDecoration _keycapDecoration(
  AppPalette palette,
  Brightness brightness, {
  bool selected = false,
}) {
  final accent = palette.accentFor(brightness);
  return BoxDecoration(
    color: _keycapColor(palette, brightness, selected: selected),
    borderRadius: BorderRadius.circular(_keyRadius),
    border: Border.all(
      color: selected ? accent : palette.hairlineFor(brightness),
    ),
    boxShadow: [
      BoxShadow(
        color: selected ? accent : palette.keyEdgeFor(brightness),
        offset: const Offset(0, 1),
      ),
    ],
  );
}

Color _keycapColor(
  AppPalette palette,
  Brightness brightness, {
  bool selected = false,
}) => selected
    ? Color.alphaBlend(
        palette.accentFor(brightness).withValues(alpha: 0.12),
        palette.keyActiveFor(brightness),
      )
    : palette.keyBackgroundFor(brightness);

/// The one keycap label style: 13pt semibold, accent when [selected].
TextStyle _keycapLabelStyle(
  AppPalette palette,
  Brightness brightness, {
  bool selected = false,
  bool enabled = true,
}) => TextStyle(
  color: !enabled
      ? palette.mutedForegroundFor(brightness)
      : selected
      ? palette.accentFor(brightness)
      : palette.foregroundFor(brightness),
  fontSize: 13,
  fontWeight: FontWeight.w600,
  letterSpacing: 0.2,
);

/// A bar control that is chrome rather than a key (the drawer toggle, hide
/// keyboard): borderless, a muted glyph in an arrow-column-wide slot.
class _ChromeButton extends StatelessWidget {
  const _ChromeButton({
    required this.tooltip,
    required this.icon,
    required this.color,
    required this.onPressed,
    this.iconSize = 20,
    super.key,
  });

  final String tooltip;
  final IconData icon;
  final Color color;
  final VoidCallback onPressed;
  final double iconSize;

  @override
  Widget build(BuildContext context) {
    return Tooltip(
      message: tooltip,
      child: InkWell(
        borderRadius: BorderRadius.circular(_keyRadius),
        onTap: onPressed,
        child: SizedBox(
          width: _arrowSlotWidth,
          height: _keyHeight,
          child: Icon(icon, size: iconSize, color: color),
        ),
      ),
    );
  }
}

class _Key extends StatelessWidget {
  const _Key({
    required this.palette,
    required this.brightness,
    this.onPressed,
    this.onLongPress,
    this.label,
    this.icon,
    this.repeat = false,
    this.compact = false,
    this.minWidth,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final String? label;
  final IconData? icon;
  final VoidCallback? onPressed;

  /// A non-repeating key's long-press action (Tab → Shift+Tab).
  final VoidCallback? onLongPress;
  final bool repeat;

  /// Fill the slot the edge-to-edge collapsed strip hands it, instead of
  /// keeping a comfortable minimum width.
  final bool compact;

  /// Overrides the keycap's minimum width (the arrow pad's fixed columns).
  final double? minWidth;

  @override
  Widget build(BuildContext context) {
    final isIconKey = icon != null;
    final enabled = onPressed != null;
    final label = this.label ?? '';
    final labelStyle = _keycapLabelStyle(palette, brightness, enabled: enabled);
    return _KeySurface(
      color: _keycapColor(palette, brightness),
      onPressed: onPressed,
      onLongPress: onLongPress,
      repeat: repeat,
      child: Container(
        height: _keyHeight,
        constraints: BoxConstraints(
          minWidth: compact
              ? 0
              : minWidth ??
                    (isIconKey
                        ? _iconKeyMinWidth
                        : label.characters.length == 1
                        ? _glyphKeyMinWidth
                        : _textKeyMinWidth),
        ),
        padding: EdgeInsets.symmetric(
          horizontal: isIconKey || compact ? 0 : _textKeyHorizontalPadding,
        ),
        alignment: Alignment.center,
        decoration: _keycapDecoration(palette, brightness),
        child: icon == null
            ? Text(
                label,
                style: labelStyle,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                softWrap: false,
              )
            : Icon(icon, color: labelStyle.color, size: 20),
      ),
    );
  }
}

class _KeySurface extends StatefulWidget {
  const _KeySurface({
    required this.color,
    required this.child,
    this.onPressed,
    this.onLongPress,
    this.repeat = false,
  });

  final Color color;
  final Widget child;
  final VoidCallback? onPressed;

  /// Fired once when a non-repeating key is held past [kLongPressTimeout];
  /// the release then sends nothing.
  final VoidCallback? onLongPress;
  final bool repeat;

  @override
  State<_KeySurface> createState() => _KeySurfaceState();
}

class _KeySurfaceState extends State<_KeySurface> {
  Timer? _delayTimer;
  Timer? _repeatTimer;
  bool _holding = false;
  bool _dragCanceled = false;
  bool _repeatStarted = false;
  bool _longPressed = false;
  Offset? _pointerStart;

  @override
  void dispose() {
    _stopRepeat();
    super.dispose();
  }

  void _pressOnce() {
    final onPressed = widget.onPressed;
    if (onPressed == null) {
      return;
    }
    onPressed();
  }

  void _startPress(Offset position) {
    final onPressed = widget.onPressed;
    if (onPressed == null) {
      return;
    }
    _pointerStart = position;
    _dragCanceled = false;
    _repeatStarted = false;
    _longPressed = false;
    final onLongPress = widget.onLongPress;
    if (!widget.repeat && onLongPress != null) {
      _holding = true;
      _delayTimer?.cancel();
      _delayTimer = Timer(kLongPressTimeout, () {
        if (!_holding || _dragCanceled) {
          return;
        }
        _longPressed = true;
        unawaited(HapticFeedback.selectionClick());
        onLongPress();
      });
      return;
    }
    if (!widget.repeat) {
      return;
    }
    _holding = true;
    _delayTimer?.cancel();
    _repeatTimer?.cancel();
    _delayTimer = Timer(_repeatInitialDelay, () {
      if (!_holding || _dragCanceled) {
        return;
      }
      _repeatStarted = true;
      onPressed();
      _repeatTimer = Timer.periodic(_repeatInterval, (_) {
        if (_holding && !_dragCanceled) {
          onPressed();
        }
      });
    });
  }

  void _trackMove(Offset position) {
    final pointerStart = _pointerStart;
    if (pointerStart == null || _dragCanceled) {
      return;
    }
    if ((position - pointerStart).distance <= kTouchSlop) {
      return;
    }
    _dragCanceled = true;
    _stopRepeat();
  }

  void _endPress() {
    final shouldPress =
        widget.onPressed != null &&
        !_dragCanceled &&
        !_repeatStarted &&
        !_longPressed;
    _stopRepeat();
    _pointerStart = null;
    if (shouldPress) {
      _pressOnce();
    }
  }

  void _cancelPress() {
    _dragCanceled = true;
    _pointerStart = null;
    _stopRepeat();
  }

  void _stopRepeat() {
    _holding = false;
    _delayTimer?.cancel();
    _delayTimer = null;
    _repeatTimer?.cancel();
    _repeatTimer = null;
  }

  @override
  Widget build(BuildContext context) {
    final enabled = widget.onPressed != null;
    return Padding(
      padding: const EdgeInsets.symmetric(horizontal: 2),
      child: Material(
        color: widget.color,
        borderRadius: BorderRadius.circular(_keyRadius),
        child: Listener(
          onPointerDown: enabled
              ? (event) => _startPress(event.localPosition)
              : null,
          onPointerMove: enabled
              ? (event) => _trackMove(event.localPosition)
              : null,
          onPointerUp: enabled ? (_) => _endPress() : null,
          onPointerCancel: enabled ? (_) => _cancelPress() : null,
          child: InkWell(
            borderRadius: BorderRadius.circular(_keyRadius),
            onTap: enabled ? () {} : null,
            child: widget.child,
          ),
        ),
      ),
    );
  }
}

class _ToggleKey extends StatelessWidget {
  const _ToggleKey({
    required this.label,
    required this.palette,
    required this.brightness,
    required this.selected,
    required this.onPressed,
    this.compact = false,
  });

  final String label;
  final AppPalette palette;
  final Brightness brightness;
  final bool selected;
  final VoidCallback onPressed;
  final bool compact;

  @override
  Widget build(BuildContext context) {
    return _KeySurface(
      color: _keycapColor(palette, brightness, selected: selected),
      onPressed: onPressed,
      child: AnimatedContainer(
        duration: const Duration(milliseconds: 120),
        height: _keyHeight,
        constraints: BoxConstraints(minWidth: compact ? 0 : _textKeyMinWidth),
        padding: EdgeInsets.symmetric(
          horizontal: compact ? 0 : _textKeyHorizontalPadding,
        ),
        alignment: Alignment.center,
        decoration: _keycapDecoration(palette, brightness, selected: selected),
        child: Text(
          label,
          maxLines: 1,
          overflow: TextOverflow.ellipsis,
          softWrap: false,
          style: _keycapLabelStyle(palette, brightness, selected: selected),
        ),
      ),
    );
  }
}

class _MenuKey<T> extends StatelessWidget {
  const _MenuKey({
    required this.label,
    required this.tooltip,
    required this.items,
    required this.onSelected,
    required this.palette,
    required this.brightness,
  });

  final String label;
  final String tooltip;
  final List<PopupMenuEntry<T>> items;
  final ValueChanged<T> onSelected;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.symmetric(horizontal: 2),
      child: PopupMenuButton<T>(
        tooltip: tooltip,
        onSelected: onSelected,
        itemBuilder: (context) => items,
        child: Container(
          height: _keyHeight,
          constraints: const BoxConstraints(minWidth: _textKeyMinWidth),
          padding: const EdgeInsets.symmetric(
            horizontal: _textKeyHorizontalPadding,
          ),
          alignment: Alignment.center,
          decoration: _keycapDecoration(palette, brightness),
          child: Text(label, style: _keycapLabelStyle(palette, brightness)),
        ),
      ),
    );
  }
}
