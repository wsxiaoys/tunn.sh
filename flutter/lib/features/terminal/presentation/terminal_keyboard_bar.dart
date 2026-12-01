import 'dart:async';
import 'dart:math' as math;

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/snippets/domain/terminal_snippet.dart';
import 'package:conduit/features/terminal/domain/terminal_muxer.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

class TerminalKeyboardBar extends StatefulWidget {
  const TerminalKeyboardBar({
    required this.controller,
    required this.focusNode,
    required this.palette,
    required this.brightness,
    required this.rows,
    required this.globalSnippets,
    required this.fullscreen,
    required this.onToggleFullscreen,
    this.inputLineActive = false,
    this.keyboardUp = false,
    this.onToggleKeyboardCompose,
    this.onUpload,
    required this.onEnterMuxerScrollMode,
    required this.onExitMuxerScrollMode,
    required this.muxer,
    required this.muxerPrefixKey,
    required this.muxerScrollMode,
    super.key,
  });

  final TerminalSessionController controller;
  final FocusNode focusNode;
  final AppPalette palette;
  final Brightness brightness;
  final List<TerminalKeyboardRow> rows;
  final List<TerminalSnippet> globalSnippets;
  final bool fullscreen;
  final VoidCallback onToggleFullscreen;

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

  /// Starts the phone-file upload flow for the active session.
  final VoidCallback? onUpload;
  final VoidCallback onEnterMuxerScrollMode;
  final VoidCallback onExitMuxerScrollMode;

  /// The multiplexer the active node advertises, or null for a plain shell.
  /// When null the muxer key is not rendered at all, so it takes no space.
  final TerminalMuxer? muxer;
  final MuxerPrefixKey? muxerPrefixKey;
  final bool muxerScrollMode;

  @override
  State<TerminalKeyboardBar> createState() => _TerminalKeyboardBarState();
}

class _TerminalKeyboardBarState extends State<TerminalKeyboardBar> {
  /// The Ovis-style drawer opens collapsed: one row of keys keeps the terminal
  /// viewport tall, and the chevron reveals the symbol row and arrow pad.
  bool _expanded = false;

  TerminalSessionController get controller => widget.controller;
  FocusNode get focusNode => widget.focusNode;
  AppPalette get palette => widget.palette;
  Brightness get brightness => widget.brightness;
  List<TerminalKeyboardRow> get rows => widget.rows;
  List<TerminalSnippet> get globalSnippets => widget.globalSnippets;
  bool get fullscreen => widget.fullscreen;
  VoidCallback get onToggleFullscreen => widget.onToggleFullscreen;
  bool get inputLineActive => widget.inputLineActive;
  bool get keyboardUp => widget.keyboardUp;
  VoidCallback? get onToggleKeyboardCompose => widget.onToggleKeyboardCompose;
  VoidCallback? get onUpload => widget.onUpload;
  VoidCallback get onEnterMuxerScrollMode => widget.onEnterMuxerScrollMode;
  VoidCallback get onExitMuxerScrollMode => widget.onExitMuxerScrollMode;
  TerminalMuxer? get muxer => widget.muxer;
  MuxerPrefixKey? get muxerPrefixKey => widget.muxerPrefixKey;
  bool get muxerScrollMode => widget.muxerScrollMode;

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
    // layout. Collapsed, one row holds every non-arrow, non-symbol key in the
    // configured order. Expanded, the drawer splits that set across two rows:
    // the primary keys (Esc, Tab) lift onto the top row beside the shell
    // symbols, the rest stay on the bottom row, and the arrows form one
    // inverted-T pad in the right-hand dock.
    final items = _mergedItems();
    final arrows = [
      for (final item in items)
        if (_isArrow(item)) item,
    ];
    final main = [
      for (final item in items)
        if (!_isArrow(item) && !_isSymbol(item)) item,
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
                      // the same contextual keyboard/input-line control in its
                      // leading, non-scrolling slot.
                      if (fullscreen)
                        Padding(
                          padding: EdgeInsets.only(left: safePadding.left),
                          child: _buildKeyboardComposeButton(),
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
                                    child: _buildStrip(
                                      context,
                                      children: [
                                        for (final item in main)
                                          _buildItem(context, item),
                                      ],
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
    final (icon, key) = switch (action) {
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

  Widget _buildItem(BuildContext context, TerminalKeyboardItem item) {
    final action = item.action;
    if (item.kind == TerminalKeyboardItemKind.builtIn && action != null) {
      return _buildAction(context, action);
    }
    return _Key(
      label: item.displayLabel,
      palette: palette,
      brightness: brightness,
      onPressed: () => _triggerCustomItem(item),
    );
  }

  Widget _buildAction(BuildContext context, TerminalKeyboardAction action) {
    return switch (action) {
      TerminalKeyboardAction.control => _ToggleKey(
        label: action.label,
        palette: palette,
        brightness: brightness,
        selected: controller.keyboard.ctrl,
        onPressed: () {
          controller.keyboard.ctrl = !controller.keyboard.ctrl;
          _focusTerminal();
        },
      ),
      TerminalKeyboardAction.alt => _ToggleKey(
        label: action.label,
        palette: palette,
        brightness: brightness,
        selected: controller.keyboard.alt,
        onPressed: () {
          controller.keyboard.alt = !controller.keyboard.alt;
          _focusTerminal();
        },
      ),
      TerminalKeyboardAction.fullscreen => _Key(
        icon: fullscreen
            ? Icons.fullscreen_exit_rounded
            : Icons.fullscreen_rounded,
        palette: palette,
        brightness: brightness,
        onPressed: () {
          onToggleFullscreen();
          _focusTerminal();
        },
      ),
      TerminalKeyboardAction.arrowUp => _Key(
        icon: Icons.keyboard_arrow_up_rounded,
        palette: palette,
        brightness: brightness,
        repeat: true,
        onPressed: () => _sendKey(TerminalKey.arrowUp),
      ),
      TerminalKeyboardAction.arrowDown => _Key(
        icon: Icons.keyboard_arrow_down_rounded,
        palette: palette,
        brightness: brightness,
        repeat: true,
        onPressed: () => _sendKey(TerminalKey.arrowDown),
      ),
      TerminalKeyboardAction.arrowLeft => _Key(
        icon: Icons.keyboard_arrow_left_rounded,
        palette: palette,
        brightness: brightness,
        repeat: true,
        onPressed: () => _sendKey(TerminalKey.arrowLeft),
      ),
      TerminalKeyboardAction.arrowRight => _Key(
        icon: Icons.keyboard_arrow_right_rounded,
        palette: palette,
        brightness: brightness,
        repeat: true,
        onPressed: () => _sendKey(TerminalKey.arrowRight),
      ),
      TerminalKeyboardAction.paste => _Key(
        icon: Icons.content_paste_rounded,
        palette: palette,
        brightness: brightness,
        onPressed: _paste,
      ),
      TerminalKeyboardAction.functionKeys => _MenuKey<TerminalKey>(
        label: 'Fn',
        tooltip: 'Function keys',
        palette: palette,
        brightness: brightness,
        onSelected: _sendKey,
        items: [
          for (final item in _functionKeys)
            PopupMenuItem(value: item.key, child: Text(item.label)),
        ],
      ),
      TerminalKeyboardAction.muxer => _buildMuxerKey(context),
      TerminalKeyboardAction.snippets => _MenuKey<_SnippetMenuItem>(
        label: action.label,
        tooltip: 'Snippets',
        palette: palette,
        brightness: brightness,
        onSelected: _triggerSnippetMenuItem,
        items: _snippetMenuItems(),
      ),
      TerminalKeyboardAction.upload => _Key(
        icon: Icons.upload_file_rounded,
        palette: palette,
        brightness: brightness,
        onPressed: onUpload == null ? null : () => onUpload!(),
      ),
      _ => _Key(
        label: action.label,
        palette: palette,
        brightness: brightness,
        repeat: _repeatableActions.contains(action),
        onPressed: () => _triggerAction(action),
      ),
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
      case TerminalKeyboardAction.fullscreen:
      case TerminalKeyboardAction.arrowUp:
      case TerminalKeyboardAction.arrowDown:
      case TerminalKeyboardAction.arrowLeft:
      case TerminalKeyboardAction.arrowRight:
      case TerminalKeyboardAction.paste:
      case TerminalKeyboardAction.functionKeys:
      case TerminalKeyboardAction.muxer:
      case TerminalKeyboardAction.snippets:
      case TerminalKeyboardAction.upload:
        break;
    }
  }

  List<PopupMenuEntry<_SnippetMenuItem>> _snippetMenuItems() {
    final valid = globalSnippets
        .where((snippet) => snippet.isValid)
        .toList(growable: false);
    if (valid.isEmpty) {
      return const [
        PopupMenuItem(enabled: false, child: Text('No snippets saved')),
      ];
    }
    return [
      for (final snippet in valid)
        PopupMenuItem(
          value: _SnippetMenuItem(snippet),
          child: _SnippetMenuRow(snippet: snippet),
        ),
    ];
  }

  void _triggerSnippetMenuItem(_SnippetMenuItem item) {
    _sendSnippet(item.snippet);
  }

  void _sendSnippet(TerminalSnippet snippet) {
    final text = snippet.submit ? '${snippet.text}\r' : snippet.text;
    if (text.isNotEmpty) {
      _sendText(text);
    } else {
      _focusTerminal();
    }
  }

  /// Renders the context-aware muxer key, or nothing at all when the node
  /// advertises no multiplexer, so a plain shell wastes no space on it.
  Widget _buildMuxerKey(BuildContext context) {
    final muxer = this.muxer;
    if (muxer == null) {
      return const SizedBox.shrink();
    }
    if (muxerScrollMode) {
      return _Key(
        label: muxer.label,
        palette: palette,
        brightness: brightness,
        selected: true,
        onPressed: () {
          _sendMuxerSequence(muxer.scrollExitSteps);
          onExitMuxerScrollMode();
        },
      );
    }
    return _MuxerMenuKey(
      label: muxer.label,
      tooltip: '${muxer.label} actions',
      actions: muxer.actions,
      anchorContext: context,
      palette: palette,
      brightness: brightness,
      onSelected: _triggerMuxerAction,
      // A prefix-based muxer offers its chord as a header pill and sends it on
      // a long press; zellij is modal and has no single prefix, so both are
      // absent there.
      prefixLabel: muxer.isPrefixBased
          ? _prefixChordLabel(_prefixFor(muxer))
          : null,
      onSendPrefix: muxer.isPrefixBased ? _sendMuxerPrefix : null,
      onLongPress: muxer.isPrefixBased ? _sendMuxerPrefix : null,
    );
  }

  void _triggerMuxerAction(MuxerAction action) {
    final muxer = this.muxer;
    if (muxer == null) {
      return;
    }
    _sendMuxerSequence(muxer.actionSequence(action, _prefixFor(muxer)));
    if (action.entersScrollMode) {
      onEnterMuxerScrollMode();
    }
  }

  void _sendMuxerPrefix() {
    final muxer = this.muxer;
    if (muxer == null || !muxer.isPrefixBased) {
      _focusTerminal();
      return;
    }
    _sendMuxerSequence([MuxerControlShot(prefixKeyKey(_prefixFor(muxer)))]);
  }

  /// The prefix chord a prefix-based muxer listens for: the target's pinned key
  /// when set, else the muxer's own default (Ctrl+B for tmux/herdr, Ctrl+A for
  /// screen).
  MuxerPrefixKey _prefixFor(TerminalMuxer muxer) =>
      muxerPrefixKey ?? muxer.defaultPrefixKey ?? defaultMuxerPrefixKey;

  /// Runs one action's key sequence: a control chord goes through
  /// [TerminalSessionController.sendControl], a named key through `sendKey`,
  /// and literal text through `sendText`.
  void _sendMuxerSequence(List<MuxerKeyStep> steps) {
    for (final step in steps) {
      switch (step) {
        case MuxerControlShot(:final key):
          controller.sendControl(key);
        case MuxerKeyStroke(:final key):
          controller.sendKey(key);
        case MuxerTextStep(:final text):
          controller.sendText(text);
      }
    }
    _focusTerminal();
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

  void _sendKey(TerminalKey key) {
    controller.sendKey(key);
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

class _SnippetMenuItem {
  const _SnippetMenuItem(this.snippet);

  final TerminalSnippet snippet;
}

class _SnippetMenuRow extends StatelessWidget {
  const _SnippetMenuRow({required this.snippet});

  final TerminalSnippet snippet;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Row(
      children: [
        Icon(
          snippet.hidden ? Icons.visibility_off_rounded : Icons.code_rounded,
          size: 18,
        ),
        const SizedBox(width: 10),
        Expanded(
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            mainAxisSize: MainAxisSize.min,
            children: [
              Text(snippet.label, maxLines: 1, overflow: TextOverflow.ellipsis),
              if (!snippet.hidden && snippet.text.isNotEmpty)
                Text(
                  snippet.submit ? '${snippet.text} + Enter' : snippet.text,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: theme.textTheme.bodySmall,
                ),
            ],
          ),
        ),
      ],
    );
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
    this.label,
    this.icon,
    this.repeat = false,
    this.selected = false,
    this.minWidth,
  });

  final AppPalette palette;
  final Brightness brightness;
  final String? label;
  final IconData? icon;
  final VoidCallback? onPressed;
  final bool repeat;
  final bool selected;

  /// Overrides the keycap's minimum width (the arrow pad's fixed columns).
  final double? minWidth;

  @override
  Widget build(BuildContext context) {
    final isIconKey = icon != null;
    final enabled = onPressed != null;
    final label = this.label ?? '';
    final labelStyle = _keycapLabelStyle(
      palette,
      brightness,
      selected: selected,
      enabled: enabled,
    );
    return _KeySurface(
      color: _keycapColor(palette, brightness, selected: selected),
      onPressed: onPressed,
      repeat: repeat,
      child: Container(
        height: _keyHeight,
        constraints: BoxConstraints(
          minWidth:
              minWidth ??
              (isIconKey
                  ? _iconKeyMinWidth
                  : label.characters.length == 1
                  ? _glyphKeyMinWidth
                  : _textKeyMinWidth),
        ),
        padding: EdgeInsets.symmetric(
          horizontal: isIconKey ? 0 : _textKeyHorizontalPadding,
        ),
        alignment: Alignment.center,
        decoration: _keycapDecoration(palette, brightness, selected: selected),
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
    this.repeat = false,
  });

  final Color color;
  final Widget child;
  final VoidCallback? onPressed;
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
        widget.onPressed != null && !_dragCanceled && !_repeatStarted;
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
  });

  final String label;
  final AppPalette palette;
  final Brightness brightness;
  final bool selected;
  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    return _KeySurface(
      color: _keycapColor(palette, brightness, selected: selected),
      onPressed: onPressed,
      child: AnimatedContainer(
        duration: const Duration(milliseconds: 120),
        height: _keyHeight,
        constraints: const BoxConstraints(minWidth: _textKeyMinWidth),
        padding: const EdgeInsets.symmetric(
          horizontal: _textKeyHorizontalPadding,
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

/// The compact label for a muxer prefix chord: Ctrl+B renders as `^B`.
String _prefixChordLabel(MuxerPrefixKey prefixKey) => switch (prefixKey) {
  MuxerPrefixKey.controlB => '^B',
  MuxerPrefixKey.controlA => '^A',
};

/// Identifies the muxer action popover panel (used by widget tests to measure
/// its position above the keyboard bar).
const muxerPopoverKey = Key('muxerPopover');

const _muxerPopoverWidth = 300.0;
const _muxerPopoverMargin = 12.0;
const _muxerPopoverGap = 8.0;
const _muxerTileHeight = 34.0;
const _muxerScrim = Color(0x40000000);

/// The muxer key. A tap opens a compact, two-column action popover anchored
/// strictly above the keyboard bar; a long press sends the muxer's prefix
/// directly without opening it. A prefix-based muxer passes [onSendPrefix] and
/// [prefixLabel] so the popover header can offer the chord as a tappable pill;
/// a modal muxer (zellij) leaves both null and the header shows only the label.
class _MuxerMenuKey extends StatefulWidget {
  const _MuxerMenuKey({
    required this.label,
    required this.tooltip,
    required this.actions,
    required this.anchorContext,
    required this.palette,
    required this.brightness,
    required this.onSelected,
    this.prefixLabel,
    this.onSendPrefix,
    this.onLongPress,
  });

  final String label;
  final String tooltip;
  final List<MuxerAction> actions;

  /// The keyboard bar's build context, used to anchor the popover strictly
  /// above the bar rather than over it.
  final BuildContext anchorContext;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<MuxerAction> onSelected;
  final String? prefixLabel;
  final VoidCallback? onSendPrefix;
  final VoidCallback? onLongPress;

  @override
  State<_MuxerMenuKey> createState() => _MuxerMenuKeyState();
}

class _MuxerMenuKeyState extends State<_MuxerMenuKey> {
  final OverlayPortalController _portal = OverlayPortalController();
  final GlobalKey _anchorKey = GlobalKey();

  @override
  void dispose() {
    if (_portal.isShowing) {
      _portal.hide();
    }
    super.dispose();
  }

  void _dismiss() {
    if (_portal.isShowing) {
      _portal.hide();
    }
  }

  void _select(MuxerAction action) {
    _dismiss();
    widget.onSelected(action);
  }

  void _tapPrefix() {
    final onSendPrefix = widget.onSendPrefix;
    if (onSendPrefix == null) {
      return;
    }
    _dismiss();
    onSendPrefix();
  }

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.symmetric(horizontal: 2),
      child: OverlayPortal(
        controller: _portal,
        overlayChildBuilder: _buildOverlay,
        child: GestureDetector(
          key: _anchorKey,
          behavior: HitTestBehavior.opaque,
          onTap: _portal.toggle,
          onLongPress: widget.onLongPress,
          child: Semantics(
            button: true,
            label: widget.tooltip,
            child: Container(
              height: _keyHeight,
              constraints: const BoxConstraints(minWidth: _textKeyMinWidth),
              padding: const EdgeInsets.symmetric(
                horizontal: _textKeyHorizontalPadding,
              ),
              alignment: Alignment.center,
              decoration: _keycapDecoration(widget.palette, widget.brightness),
              child: Text(
                widget.label,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                softWrap: false,
                style: _keycapLabelStyle(widget.palette, widget.brightness),
              ),
            ),
          ),
        ),
      ),
    );
  }

  /// The overlay: a full-screen scrim that dismisses on tap, plus the popover
  /// itself, positioned above the keyboard bar and clamped inside the screen.
  Widget _buildOverlay(BuildContext context) {
    final overlayBox =
        Overlay.of(context).context.findRenderObject() as RenderBox?;
    final size = overlayBox?.size ?? MediaQuery.sizeOf(context);
    final barBox = widget.anchorContext.findRenderObject() as RenderBox?;
    final keyBox = _anchorKey.currentContext?.findRenderObject() as RenderBox?;

    final barTop = barBox == null || overlayBox == null
        ? size.height
        : barBox.localToGlobal(Offset.zero, ancestor: overlayBox).dy;
    final keyCenterX = keyBox == null || overlayBox == null
        ? size.width / 2
        : keyBox
              .localToGlobal(
                keyBox.size.center(Offset.zero),
                ancestor: overlayBox,
              )
              .dx;

    final width = math.min(
      _muxerPopoverWidth,
      size.width - _muxerPopoverMargin * 2,
    );
    final maxLeft = math.max(
      _muxerPopoverMargin,
      size.width - width - _muxerPopoverMargin,
    );
    final left = (keyCenterX - width / 2).clamp(_muxerPopoverMargin, maxLeft);
    final bottom = math.max(
      _muxerPopoverMargin,
      size.height - barTop + _muxerPopoverGap,
    );

    return Positioned.fill(
      child: Stack(
        children: [
          Positioned.fill(
            child: GestureDetector(
              behavior: HitTestBehavior.opaque,
              onTap: _dismiss,
              child: const ColoredBox(color: _muxerScrim),
            ),
          ),
          Positioned(
            left: left,
            bottom: bottom,
            width: width,
            child: Focus(
              autofocus: true,
              onKeyEvent: (node, event) {
                if (event is KeyDownEvent &&
                    event.logicalKey == LogicalKeyboardKey.escape) {
                  _dismiss();
                  return KeyEventResult.handled;
                }
                return KeyEventResult.ignored;
              },
              child: _MuxerPopover(
                label: widget.label,
                actions: widget.actions,
                prefixLabel: widget.prefixLabel,
                onSendPrefix: widget.onSendPrefix == null ? null : _tapPrefix,
                onSelected: _select,
                palette: widget.palette,
                brightness: widget.brightness,
              ),
            ),
          ),
        ],
      ),
    );
  }
}

/// The compact, thumb-friendly muxer action popover: a header row (muxer label
/// plus, for a prefix-based muxer, the tappable prefix pill) over a two-column
/// grid of rounded action tiles.
class _MuxerPopover extends StatelessWidget {
  const _MuxerPopover({
    required this.label,
    required this.actions,
    required this.palette,
    required this.brightness,
    required this.onSelected,
    this.prefixLabel,
    this.onSendPrefix,
  });

  final String label;
  final List<MuxerAction> actions;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<MuxerAction> onSelected;
  final String? prefixLabel;
  final VoidCallback? onSendPrefix;

  @override
  Widget build(BuildContext context) {
    return Material(
      key: muxerPopoverKey,
      color: Colors.transparent,
      child: Container(
        padding: const EdgeInsets.all(9),
        decoration: BoxDecoration(
          color: palette.canvasFor(brightness),
          borderRadius: BorderRadius.circular(14),
          border: Border.all(color: palette.hairlineFor(brightness)),
          boxShadow: [
            BoxShadow(
              color: Colors.black.withValues(alpha: 0.32),
              offset: const Offset(0, 6),
              blurRadius: 18,
            ),
          ],
        ),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            _buildHeader(),
            const SizedBox(height: _muxerPopoverGap),
            ..._buildRows(),
          ],
        ),
      ),
    );
  }

  Widget _buildHeader() {
    final prefixLabel = this.prefixLabel;
    final onSendPrefix = this.onSendPrefix;
    return Row(
      children: [
        Expanded(
          child: Text(
            label,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            softWrap: false,
            style: TextStyle(
              color: palette.foregroundFor(brightness),
              fontSize: 12.5,
              fontWeight: FontWeight.w600,
              letterSpacing: 0.3,
            ),
          ),
        ),
        if (prefixLabel != null && onSendPrefix != null)
          Tooltip(
            message: 'Send $prefixLabel · hold the key to send it directly',
            child: InkWell(
              borderRadius: BorderRadius.circular(8),
              onTap: onSendPrefix,
              child: Container(
                padding: const EdgeInsets.symmetric(horizontal: 9, vertical: 4),
                decoration: BoxDecoration(
                  color: palette.keyBackgroundFor(brightness),
                  borderRadius: BorderRadius.circular(8),
                  border: Border.all(color: palette.hairlineFor(brightness)),
                ),
                child: Text(
                  prefixLabel,
                  style: TextStyle(
                    color: palette.accentFor(brightness),
                    fontSize: 12,
                    fontWeight: FontWeight.w600,
                  ),
                ),
              ),
            ),
          ),
      ],
    );
  }

  List<Widget> _buildRows() {
    final rows = <Widget>[];
    for (var i = 0; i < actions.length; i += 2) {
      final right = i + 1 < actions.length ? actions[i + 1] : null;
      rows.add(
        Row(
          children: [
            Expanded(child: _buildTile(actions[i])),
            const SizedBox(width: _muxerPopoverGap),
            Expanded(
              child: right == null
                  ? const SizedBox.shrink()
                  : _buildTile(right),
            ),
          ],
        ),
      );
      if (i + 2 < actions.length) {
        rows.add(const SizedBox(height: _muxerPopoverGap));
      }
    }
    return rows;
  }

  Widget _buildTile(MuxerAction action) {
    final foreground = palette.foregroundFor(brightness);
    return InkWell(
      borderRadius: BorderRadius.circular(10),
      onTap: () => onSelected(action),
      child: Container(
        height: _muxerTileHeight,
        padding: const EdgeInsets.symmetric(horizontal: 9),
        decoration: BoxDecoration(
          color: palette.keyBackgroundFor(brightness),
          borderRadius: BorderRadius.circular(10),
          border: Border.all(color: palette.hairlineFor(brightness)),
        ),
        child: Row(
          children: [
            Icon(action.icon, size: 16, color: foreground),
            const SizedBox(width: 7),
            Expanded(
              child: Text(
                action.label,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                softWrap: false,
                style: TextStyle(
                  color: foreground,
                  fontSize: 11.5,
                  fontWeight: FontWeight.w600,
                ),
              ),
            ),
          ],
        ),
      ),
    );
  }
}
