import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar_layout.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_blocked_keypad.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_keyboard_bar_keys.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_keycap.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_paste_key.dart';
import 'package:vt/vt.dart';

export 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar_layout.dart'
    show
        keyboardBarArrowsKey,
        keyboardBarBlockedEnterKey,
        keyboardBarBlockedKeypadKey,
        keyboardBarDismissKey,
        keyboardBarEdgeFadeKey,
        keyboardBarEnterKey,
        keyboardBarExitBlockedKey,
        keyboardBarPasteKey,
        keyboardBarShowKeyboardKey,
        keyboardBarSymbolsKey,
        keyboardBarTabKey,
        keyboardBarToggleKey;

/// The terminal's key bar: the terminal's keys plus the app-level Upload key.
/// The muxer's tabs live in the `[N]` tab selector, so nothing here
/// blind-fires muxer chords.
class TerminalKeyboardBar extends StatefulWidget {
  const TerminalKeyboardBar({
    required this.controller,
    required this.focusNode,
    required this.palette,
    required this.brightness,
    required this.rows,
    this.inputLineActive = false,
    this.keyboardUp = false,
    this.onOpenTabs,
    this.onDismissKeyboard,
    this.onDismissBlockedKeypad,
    this.onShowBlockedKeyboard,
    this.onUpload,
    this.hasRecentScreenshot = false,
    this.onUploadLongPress,
    this.useNativePasteControl,
    super.key,
  });

  final TerminalSessionController controller;
  final FocusNode focusNode;
  final AppPalette palette;
  final Brightness brightness;
  final List<TerminalKeyboardRow> rows;

  /// Input line mode: key taps must NOT pull up the soft keyboard (the user is
  /// reading/scrolling and typing goes through the separate input field).
  final bool inputLineActive;

  /// Whether the soft keyboard is up: the dismiss button shows only then, so
  /// the drawer toggle stays anchored at the right edge while it is down.
  final bool keyboardUp;

  /// Opens the tab selector. The `[N]` button leads the scrolling strip while
  /// attached to a muxer (including with zero tabs); null or a plain shell
  /// renders nothing.
  final VoidCallback? onOpenTabs;

  /// Hides the soft keyboard; null hides the dismiss button.
  final VoidCallback? onDismissKeyboard;

  /// Called when the user dismisses the blocked quick-reply keypad via its
  /// "Standard keys" button.
  final VoidCallback? onDismissBlockedKeypad;

  /// Called when the user taps "Show keyboard" on the blocked quick-reply
  /// keypad. When null, the keypad focuses [focusNode] directly.
  final VoidCallback? onShowBlockedKeyboard;

  /// Starts the phone-file upload flow for the active session; null hides the
  /// Upload key.
  final VoidCallback? onUpload;

  /// Whether a fresh in-app screenshot is ready to mark up & upload on tap.
  final bool hasRecentScreenshot;

  /// Optional long-press action on the upload keycap (opens the local file
  /// picker).
  final VoidCallback? onUploadLongPress;

  /// Test-only override for whether the Paste key mounts iOS's native
  /// `UIPasteControl` platform view. Null defaults to `Platform.isIOS`.
  final bool? useNativePasteControl;

  /// Vertical padding applied above and below the keycap row(s) of
  /// [TerminalKeyboardBar].
  static double verticalInset(List<TerminalKeyboardRow> rows) {
    final rowHeight = rows.isEmpty
        ? terminalKeyboardRowHeightDefault
        : rows.first.height;
    return ((rowHeight - terminalKeyboardKeyHeight) / 2).clamp(4.0, 16.0);
  }

  /// Resting height of [TerminalKeyboardBar] in logical pixels when collapsed
  /// to a single key row (no expanded drawer or 2-row blocked keypad).
  static double collapsedHeight({
    required List<TerminalKeyboardRow> rows,
    required double bottomSafePadding,
  }) {
    return verticalInset(rows) * 2 +
        terminalKeyboardKeyHeight +
        math.max(0.0, bottomSafePadding);
  }

  @override
  State<TerminalKeyboardBar> createState() => _TerminalKeyboardBarState();
}

class _TerminalKeyboardBarState extends State<TerminalKeyboardBar> {
  /// The drawer opens collapsed: one row of keys keeps the terminal viewport
  /// tall, and the chevron reveals the symbols, navigation keys and arrow pad.
  bool _expanded = false;

  /// Set when the user taps "Standard keys" on the blocked quick-reply keypad;
  /// resets as soon as the agent leaves the blocked state, the active tab
  /// changes, or the controller changes so the next prompt auto-opens the
  /// keypad again.
  bool _dismissedBlockedKeypad = false;
  bool _wasBlocked = false;
  String? _lastTabId;
  int _lastSnapToBottomRevision = 0;
  String? _lastReportedBlockedKey;
  late Listenable _listenable;

  @override
  void initState() {
    super.initState();
    _wasBlocked = widget.controller.isActiveTabBlocked;
    _lastTabId = widget.controller.effectiveActiveTabId;
    _lastSnapToBottomRevision = widget.controller.snapToBottomRevision;
    widget.controller.addListener(_handleControllerChanged);
    _listenable = Listenable.merge([
      widget.controller,
      widget.controller.keyboard,
    ]);
  }

  @override
  void didUpdateWidget(covariant TerminalKeyboardBar oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.controller != widget.controller) {
      oldWidget.controller.removeListener(_handleControllerChanged);
      widget.controller.addListener(_handleControllerChanged);
      _dismissedBlockedKeypad = false;
      _wasBlocked = widget.controller.isActiveTabBlocked;
      _lastTabId = widget.controller.effectiveActiveTabId;
      _lastSnapToBottomRevision = widget.controller.snapToBottomRevision;
      _lastReportedBlockedKey = null;
      _listenable = Listenable.merge([
        widget.controller,
        widget.controller.keyboard,
      ]);
    }
  }

  @override
  void dispose() {
    widget.controller.removeListener(_handleControllerChanged);
    super.dispose();
  }

  void _handleControllerChanged() {
    final isBlocked = controller.isActiveTabBlocked;
    final tabId = controller.effectiveActiveTabId;
    final snapRevision = controller.snapToBottomRevision;
    if ((_wasBlocked && !isBlocked) ||
        tabId != _lastTabId ||
        (isBlocked && snapRevision != _lastSnapToBottomRevision)) {
      _dismissedBlockedKeypad = false;
    }
    _wasBlocked = isBlocked;
    _lastTabId = tabId;
    _lastSnapToBottomRevision = snapRevision;
  }

  TerminalSessionController get controller => widget.controller;
  FocusNode get focusNode => widget.focusNode;
  AppPalette get palette => widget.palette;
  Brightness get brightness => widget.brightness;
  List<TerminalKeyboardRow> get rows => widget.rows;
  bool get inputLineActive => widget.inputLineActive;
  bool get keyboardUp => widget.keyboardUp;
  VoidCallback? get onOpenTabs => widget.onOpenTabs;
  VoidCallback? get onDismissKeyboard => widget.onDismissKeyboard;
  VoidCallback? get onDismissBlockedKeypad => widget.onDismissBlockedKeypad;
  VoidCallback? get onShowBlockedKeyboard => widget.onShowBlockedKeyboard;
  VoidCallback? get onUpload => widget.onUpload;
  bool get hasRecentScreenshot => widget.hasRecentScreenshot;
  VoidCallback? get onUploadLongPress => widget.onUploadLongPress;

  /// The dismiss-soft-keyboard button shows only while the keyboard is up, so
  /// the collapsed drawer toggle keeps its right-edge anchor when it is down.
  bool get _showDismissKeyboard => keyboardUp && onDismissKeyboard != null;

  @override
  Widget build(BuildContext context) {
    final safePadding = MediaQuery.paddingOf(context);
    // The configured row height sets the bar's vertical rhythm: the keycaps
    // are a fixed height, centred with this inset above and below.
    final inset = TerminalKeyboardBar.verticalInset(rows);
    // The configured rows stay the source of the key set, but the bar owns the
    // layout. Collapsed, one row holds the primary keys (everything but the
    // shell symbols and the drawer-only navigation keys) followed by Up and
    // Down. Expanded, the drawer splits the keys across two rows — Esc / Tab
    // and the shell symbols on top, the rest below — beside the inverted-T
    // arrow pad.
    final layout = partitionTerminalKeyboardItems(
      rows,
      includeUpload: onUpload != null,
    );

    return ListenableBuilder(
      listenable: _listenable,
      builder: (context, _) {
        final isBlocked = controller.isActiveTabBlocked;
        final showBlockedKeypad =
            isBlocked &&
            !keyboardUp &&
            !inputLineActive &&
            !_dismissedBlockedKeypad;
        if (showBlockedKeypad) {
          final key =
              '${controller.latencyTracker?.activeTraceId ?? 0}:${controller.host.id}:${controller.effectiveActiveTabId ?? ''}';
          if (_lastReportedBlockedKey != key) {
            _lastReportedBlockedKey = key;
            controller.notifyBlockedKeypadReady(
              source: controller.isExpectedBlockedTab ? 'expected' : 'live',
            );
          }
        } else {
          _lastReportedBlockedKey = null;
        }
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
                  height: (showBlockedKeypad || _expanded)
                      ? terminalKeyboardKeyHeight * 2 + terminalKeyboardRowGap
                      : terminalKeyboardKeyHeight,
                  child: Row(
                    crossAxisAlignment: CrossAxisAlignment.stretch,
                    children: [
                      Expanded(
                        child: showBlockedKeypad
                            ? TerminalBlockedKeypad(
                                controller: controller,
                                focusNode: focusNode,
                                palette: palette,
                                brightness: brightness,
                                safePadding: safePadding,
                                enabled: controller.isBlockedKeypadReady,
                                onDismiss: () {
                                  setState(
                                    () => _dismissedBlockedKeypad = true,
                                  );
                                  onDismissBlockedKeypad?.call();
                                },
                                onShowKeyboard: onShowBlockedKeyboard,
                              )
                            : _expanded
                            ? _buildDrawer(
                                context,
                                layout: layout,
                                safePadding: safePadding,
                              )
                            : Row(
                                children: [
                                  Expanded(
                                    child: _buildCollapsedStrip(
                                      context,
                                      items: [
                                        ...layout.primary,
                                        ...layout.collapsedArrows,
                                      ],
                                      safePadding: safePadding,
                                    ),
                                  ),
                                  if (_showDismissKeyboard) ...[
                                    const SizedBox(
                                      width: terminalKeyboardDockGap,
                                    ),
                                    _buildDismissKeyboard(),
                                  ],
                                  const SizedBox(
                                    width: terminalKeyboardDockGap,
                                  ),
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

  /// The collapsed row: one horizontally scrolling strip of keys. Every key
  /// keeps its natural minimum width and the row scrolls when they overflow,
  /// rather than compressing the keycaps into a shared slot.
  Widget _buildCollapsedStrip(
    BuildContext context, {
    required List<TerminalKeyboardItem> items,
    required EdgeInsets safePadding,
  }) {
    return _buildStrip(
      context,
      children: [
        ?_buildTabButton(),
        for (final item in items) _buildItem(context, item),
      ],
      safePadding: safePadding,
    );
  }

  /// The open drawer: two scrolling rows with the dock pinned over their right
  /// end. The top row reaches in under the dock's empty top-left slot, so it
  /// ends beside Up; the bottom row ends beside Left.
  Widget _buildDrawer(
    BuildContext context, {
    required TerminalKeyboardBarLayout layout,
    required EdgeInsets safePadding,
  }) {
    return Stack(
      children: [
        Column(
          children: [
            Padding(
              padding: EdgeInsets.only(
                // The dock's top-left slot is empty while the keyboard is down
                // (two columns), and holds the dismiss button while it is up
                // (three columns), so the row ends clear of the dock either way.
                right:
                    terminalKeyboardArrowSlotWidth *
                        (_showDismissKeyboard ? 3 : 2) +
                    terminalKeyboardDockGap,
              ),
              child: _buildStrip(
                context,
                children: [
                  ?_buildTabButton(),
                  for (final item in layout.upper) _buildItem(context, item),
                  KeyedSubtree(
                    key: keyboardBarSymbolsKey,
                    child: Row(
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        for (final item in layout.symbols)
                          _buildItem(context, item),
                      ],
                    ),
                  ),
                ],
                safePadding: safePadding,
              ),
            ),
            const SizedBox(height: terminalKeyboardRowGap),
            Padding(
              padding: const EdgeInsets.only(
                right:
                    terminalKeyboardArrowSlotWidth * 3 +
                    terminalKeyboardDockGap,
              ),
              child: _buildStrip(
                context,
                children: [
                  for (final item in layout.lower) _buildItem(context, item),
                ],
                safePadding: safePadding,
              ),
            ),
          ],
        ),
        Positioned(
          top: 0,
          right: 0,
          bottom: 0,
          child: TerminalKeyboardDock(
            arrows: layout.arrows,
            palette: palette,
            brightness: brightness,
            onSendKey: _sendKey,
            onToggleDrawer: () => setState(() => _expanded = !_expanded),
            onDismissKeyboard: _showDismissKeyboard ? onDismissKeyboard : null,
          ),
        ),
      ],
    );
  }

  Widget _buildStrip(
    BuildContext context, {
    required List<Widget> children,
    required EdgeInsets safePadding,
  }) {
    return TerminalKeyboardScrollStrip(
      palette: palette,
      brightness: brightness,
      safePadding: safePadding,
      children: children,
    );
  }

  /// The drawer toggle: chrome, not a keycap — a borderless, muted disclosure
  /// chevron, smaller than the arrow keys' glyphs and with no keycap behind
  /// it, so it never reads as a cursor key beside the pad.
  Widget _buildDrawerToggle({required bool expanded}) {
    return KeyedSubtree(
      key: keyboardBarToggleKey,
      child: TerminalKeyboardChromeButton(
        tooltip: expanded ? 'Collapse keys' : 'Expand keys',
        icon: expanded ? Icons.expand_more_rounded : Icons.expand_less_rounded,
        iconSize: terminalKeyboardToggleIconSize,
        color: palette.mutedForegroundFor(brightness),
        onPressed: () => setState(() => _expanded = !_expanded),
      ),
    );
  }

  Widget? _buildTabButton() {
    final onOpenTabs = this.onOpenTabs;
    if (onOpenTabs == null) {
      return null;
    }
    return TerminalKeyboardTabButton(
      controller: controller,
      palette: palette,
      brightness: brightness,
      onOpenTabs: onOpenTabs,
    );
  }

  /// The soft-keyboard dismiss control: chrome, not a keycap. It sits beside
  /// the drawer toggle while collapsed, only while the keyboard is up.
  Widget _buildDismissKeyboard() {
    return KeyedSubtree(
      key: keyboardBarDismissKey,
      child: TerminalKeyboardChromeButton(
        tooltip: 'Hide keyboard',
        icon: Icons.keyboard_hide_rounded,
        color: palette.mutedForegroundFor(brightness),
        onPressed: onDismissKeyboard!,
      ),
    );
  }

  Widget _buildItem(BuildContext context, TerminalKeyboardItem item) {
    final action = item.action;
    if (item.kind == TerminalKeyboardItemKind.builtIn && action != null) {
      return _buildAction(context, action);
    }
    return TerminalKeyboardKey(
      label: item.displayLabel,
      palette: palette,
      brightness: brightness,
      onPressed: () => _triggerCustomItem(item),
    );
  }

  Widget _buildAction(BuildContext context, TerminalKeyboardAction action) {
    switch (action) {
      case TerminalKeyboardAction.control:
        return TerminalKeyboardToggleKey(
          label: action.label,
          palette: palette,
          brightness: brightness,
          selected: controller.keyboard.ctrl,
          onPressed: () {
            controller.keyboard.ctrl = !controller.keyboard.ctrl;
            _focusTerminal();
          },
        );
      case TerminalKeyboardAction.alt:
        return TerminalKeyboardToggleKey(
          label: action.label,
          palette: palette,
          brightness: brightness,
          selected: controller.keyboard.alt,
          onPressed: () {
            controller.keyboard.alt = !controller.keyboard.alt;
            _focusTerminal();
          },
        );
      case TerminalKeyboardAction.tab:
        // A tap sends Tab; a long press sends Shift+Tab (back-tab), which
        // phones otherwise cannot type at all.
        return TerminalKeyboardKey(
          key: keyboardBarTabKey,
          label: action.label,
          palette: palette,
          brightness: brightness,
          onPressed: () => _sendKey(VtKey.tab),
          onLongPress: () => _sendKey(VtKey.tab, shift: true),
        );
      case TerminalKeyboardAction.enter:
        return TerminalKeyboardKey(
          key: keyboardBarEnterKey,
          icon: Icons.keyboard_return_rounded,
          palette: palette,
          brightness: brightness,
          onPressed: () => _sendKey(VtKey.enter),
        );
      case TerminalKeyboardAction.arrowUp:
      case TerminalKeyboardAction.arrowDown:
      case TerminalKeyboardAction.arrowLeft:
      case TerminalKeyboardAction.arrowRight:
        final (icon, key) = terminalKeyboardArrowGlyph(action);
        return TerminalKeyboardKey(
          icon: icon,
          palette: palette,
          brightness: brightness,
          repeat: true,
          onPressed: () => _sendKey(key),
        );
      case TerminalKeyboardAction.paste:
        return TerminalPasteKey(
          key: keyboardBarPasteKey,
          palette: palette,
          brightness: brightness,
          useNativePasteControl: widget.useNativePasteControl,
          onPasteText: _deliverPastedText,
          onFallbackPaste: _paste,
        );
      case TerminalKeyboardAction.upload:
        return _buildUploadKey();
      case TerminalKeyboardAction.functionKeys:
        return TerminalKeyboardMenuKey<VtKey>(
          label: 'Fn',
          tooltip: 'Function keys',
          palette: palette,
          brightness: brightness,
          onSelected: _sendKey,
          items: [
            for (final item in terminalKeyboardFunctionKeys)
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
        return TerminalKeyboardKey(
          label: action.label,
          palette: palette,
          brightness: brightness,
          repeat: terminalKeyboardRepeatableActions.contains(action),
          onPressed: () => _triggerAction(action),
        );
    }
  }

  Widget _buildUploadKey() {
    final enabled = onUpload != null;
    final screenshotReady = enabled && hasRecentScreenshot;
    final canLongPress = enabled && onUploadLongPress != null;
    final keycapBg = terminalKeycapColor(palette, brightness);
    final accent = palette.accentFor(brightness);
    final iconColor = enabled
        ? palette.foregroundFor(brightness)
        : palette.mutedForegroundFor(brightness);
    final tooltip = screenshotReady
        ? (canLongPress
              ? 'Markup & upload recent screenshot · Hold for files'
              : 'Markup & upload recent screenshot')
        : (canLongPress ? 'Upload photo · Hold for files' : 'Upload photo');
    return Tooltip(
      message: tooltip,
      child: TerminalKeyboardKeySurface(
        key: screenshotReady
            ? const ValueKey('terminal-upload-screenshot-ready')
            : null,
        color: keycapBg,
        onPressed: enabled ? () => onUpload!() : null,
        onLongPress: canLongPress ? onUploadLongPress : null,
        child: Container(
          height: terminalKeyboardKeyHeight,
          constraints: const BoxConstraints(
            minWidth: terminalKeyboardIconKeyMinWidth,
          ),
          decoration: terminalKeycapDecoration(palette, brightness),
          child: Stack(
            clipBehavior: Clip.none,
            alignment: Alignment.center,
            children: [
              Icon(Icons.image_rounded, color: iconColor, size: 20),
              if (screenshotReady)
                Positioned(
                  top: 4,
                  right: 4,
                  child: Container(
                    width: 8,
                    height: 8,
                    decoration: BoxDecoration(
                      color: accent,
                      shape: BoxShape.circle,
                      border: Border.all(color: keycapBg, width: 1.5),
                    ),
                  ),
                ),
              if (canLongPress)
                Positioned(
                  bottom: 3,
                  right: 3,
                  child: CustomPaint(
                    key: const ValueKey('terminal-upload-long-press-indicator'),
                    size: const Size(5, 5),
                    painter: _CornerTrianglePainter(
                      color: palette
                          .mutedForegroundFor(brightness)
                          .withValues(alpha: 0.75),
                    ),
                  ),
                ),
            ],
          ),
        ),
      ),
    );
  }

  void _triggerAction(TerminalKeyboardAction action) {
    final key = terminalKeyForBuiltInAction(action);
    if (key != null) {
      _sendKey(key);
      return;
    }
    final controlKey = controlKeyForBuiltInAction(action);
    if (controlKey != null) {
      _sendControl(controlKey);
      return;
    }
    final text = textForBuiltInAction(action);
    if (text != null) {
      _sendText(text);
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
        final key = controlKeyFor(item.controlKey);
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

  void _sendKey(VtKey key, {bool shift = false}) {
    controller.sendKey(key, shift: shift);
    _focusTerminal();
  }

  void _sendControl(VtKey key) {
    controller.sendControl(key);
    _focusTerminal();
  }

  void _sendText(String text) {
    controller.sendText(text);
    _focusTerminal();
  }

  void _deliverPastedText(String? text) {
    if (text != null && text.isNotEmpty) {
      controller.paste(text);
    }
    _focusTerminal();
  }

  Future<void> _paste() async {
    final data = await Clipboard.getData(Clipboard.kTextPlain);
    if (!mounted) {
      return;
    }
    _deliverPastedText(data?.text);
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

class _CornerTrianglePainter extends CustomPainter {
  const _CornerTrianglePainter({required this.color});

  final Color color;

  @override
  void paint(Canvas canvas, Size size) {
    final path = Path()
      ..moveTo(size.width, 0)
      ..lineTo(size.width, size.height)
      ..lineTo(0, size.height)
      ..close();
    canvas.drawPath(path, Paint()..color = color);
  }

  @override
  bool shouldRepaint(_CornerTrianglePainter oldDelegate) =>
      oldDelegate.color != color;
}
