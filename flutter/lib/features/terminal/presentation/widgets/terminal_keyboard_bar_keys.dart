import 'dart:async';

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar_layout.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_keycap.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:vt/vt.dart';

/// The one keycap label style: 13pt semibold, accent when [selected].
TextStyle terminalKeycapLabelStyle(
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

/// A bar control that is chrome rather than a key (the drawer toggle, keyboard
/// show/hide buttons): borderless, a muted glyph in an arrow-column-wide slot.
class TerminalKeyboardChromeButton extends StatelessWidget {
  const TerminalKeyboardChromeButton({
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
        borderRadius: BorderRadius.circular(terminalKeyboardKeyRadius),
        onTap: onPressed,
        child: SizedBox(
          width: terminalKeyboardArrowSlotWidth,
          height: terminalKeyboardKeyHeight,
          child: Icon(icon, size: iconSize, color: color),
        ),
      ),
    );
  }
}

/// Standard keycap button in the terminal keyboard bar.
class TerminalKeyboardKey extends StatelessWidget {
  const TerminalKeyboardKey({
    required this.palette,
    required this.brightness,
    this.onPressed,
    this.onLongPress,
    this.label,
    this.icon,
    this.repeat = false,
    this.minWidth,
    this.horizontalPadding,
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

  /// Overrides the keycap's minimum width (the arrow pad's fixed columns).
  final double? minWidth;

  /// Overrides the keycap's horizontal label padding (compact keypad keys).
  final double? horizontalPadding;

  @override
  Widget build(BuildContext context) {
    final isIconKey = icon != null;
    final enabled = onPressed != null;
    final label = this.label ?? '';
    final labelStyle = terminalKeycapLabelStyle(
      palette,
      brightness,
      enabled: enabled,
    );
    return TerminalKeyboardKeySurface(
      color: terminalKeycapColor(palette, brightness),
      onPressed: onPressed,
      onLongPress: onLongPress,
      repeat: repeat,
      child: Container(
        height: terminalKeyboardKeyHeight,
        constraints: BoxConstraints(
          minWidth:
              minWidth ??
              (isIconKey
                  ? terminalKeyboardIconKeyMinWidth
                  : label.characters.length == 1
                  ? terminalKeyboardGlyphKeyMinWidth
                  : terminalKeyboardTextKeyMinWidth),
        ),
        padding: EdgeInsets.symmetric(
          horizontal:
              horizontalPadding ??
              (isIconKey ? 0 : terminalKeyboardTextKeyHorizontalPadding),
        ),
        alignment: Alignment.center,
        decoration: terminalKeycapDecoration(palette, brightness),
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

/// Touch surface for a terminal keycap with press-and-hold repeat or long-press
/// dispatch and touch-slop drag cancellation for horizontal scrolling strips.
class TerminalKeyboardKeySurface extends StatefulWidget {
  const TerminalKeyboardKeySurface({
    required this.color,
    required this.child,
    this.onPressed,
    this.onLongPress,
    this.repeat = false,
    super.key,
  });

  final Color color;
  final Widget child;
  final VoidCallback? onPressed;

  /// Fired once when a non-repeating key is held past [kLongPressTimeout];
  /// the release then sends nothing.
  final VoidCallback? onLongPress;
  final bool repeat;

  @override
  State<TerminalKeyboardKeySurface> createState() =>
      _TerminalKeyboardKeySurfaceState();
}

class _TerminalKeyboardKeySurfaceState
    extends State<TerminalKeyboardKeySurface> {
  Timer? _delayTimer;
  Timer? _repeatTimer;
  bool _holding = false;
  bool _dragCanceled = false;
  bool _repeatStarted = false;
  bool _longPressed = false;
  Offset? _pointerStart;

  @override
  void didUpdateWidget(covariant TerminalKeyboardKeySurface oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (widget.onPressed == null ||
        (oldWidget.repeat != widget.repeat && _holding) ||
        (!widget.repeat && widget.onLongPress == null && _holding)) {
      _cancelPress();
    }
  }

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
    if (widget.onPressed == null) {
      return;
    }
    _pointerStart = position;
    _dragCanceled = false;
    _repeatStarted = false;
    _longPressed = false;
    if (!widget.repeat && widget.onLongPress != null) {
      _holding = true;
      _delayTimer?.cancel();
      _delayTimer = Timer(kLongPressTimeout, () {
        final onLongPress = widget.onLongPress;
        if (!_holding ||
            _dragCanceled ||
            widget.onPressed == null ||
            onLongPress == null) {
          _stopRepeat();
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
    _delayTimer = Timer(terminalKeyboardRepeatInitialDelay, () {
      final onPressed = widget.onPressed;
      if (!_holding || _dragCanceled || onPressed == null) {
        _stopRepeat();
        return;
      }
      _repeatStarted = true;
      onPressed();
      _repeatTimer = Timer.periodic(terminalKeyboardRepeatInterval, (_) {
        final currentOnPressed = widget.onPressed;
        if (!_holding || _dragCanceled || currentOnPressed == null) {
          _stopRepeat();
          return;
        }
        currentOnPressed();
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
        borderRadius: BorderRadius.circular(terminalKeyboardKeyRadius),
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
            borderRadius: BorderRadius.circular(terminalKeyboardKeyRadius),
            onTap: enabled ? () {} : null,
            child: widget.child,
          ),
        ),
      ),
    );
  }
}

/// Latching modifier keycap (Ctrl / Alt) in the terminal keyboard bar.
class TerminalKeyboardToggleKey extends StatelessWidget {
  const TerminalKeyboardToggleKey({
    required this.label,
    required this.palette,
    required this.brightness,
    required this.selected,
    required this.onPressed,
    super.key,
  });

  final String label;
  final AppPalette palette;
  final Brightness brightness;
  final bool selected;
  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    return TerminalKeyboardKeySurface(
      color: terminalKeycapColor(palette, brightness, selected: selected),
      onPressed: onPressed,
      child: AnimatedContainer(
        duration: const Duration(milliseconds: 120),
        height: terminalKeyboardKeyHeight,
        constraints: const BoxConstraints(
          minWidth: terminalKeyboardTextKeyMinWidth,
        ),
        padding: const EdgeInsets.symmetric(
          horizontal: terminalKeyboardTextKeyHorizontalPadding,
        ),
        alignment: Alignment.center,
        decoration: terminalKeycapDecoration(palette, brightness),
        child: Text(
          label,
          maxLines: 1,
          overflow: TextOverflow.ellipsis,
          softWrap: false,
          style: terminalKeycapLabelStyle(
            palette,
            brightness,
            selected: selected,
          ),
        ),
      ),
    );
  }
}

/// Popup-menu keycap (e.g. Fn -> F1..F12) in the terminal keyboard bar.
class TerminalKeyboardMenuKey<T> extends StatelessWidget {
  const TerminalKeyboardMenuKey({
    required this.label,
    required this.tooltip,
    required this.items,
    required this.onSelected,
    required this.palette,
    required this.brightness,
    super.key,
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
          height: terminalKeyboardKeyHeight,
          constraints: const BoxConstraints(
            minWidth: terminalKeyboardTextKeyMinWidth,
          ),
          padding: const EdgeInsets.symmetric(
            horizontal: terminalKeyboardTextKeyHorizontalPadding,
          ),
          alignment: Alignment.center,
          decoration: terminalKeycapDecoration(palette, brightness),
          child: Text(
            label,
            style: terminalKeycapLabelStyle(palette, brightness),
          ),
        ),
      ),
    );
  }
}

/// One horizontally scrolling row of keys with a subtle right-edge fade scrim
/// confined to a key-free trailing gutter.
class TerminalKeyboardScrollStrip extends StatelessWidget {
  const TerminalKeyboardScrollStrip({
    required this.children,
    required this.palette,
    required this.brightness,
    required this.safePadding,
    super.key,
  });

  final List<Widget> children;
  final AppPalette palette;
  final Brightness brightness;
  final EdgeInsets safePadding;

  @override
  Widget build(BuildContext context) {
    final canvas = palette.canvasFor(brightness);
    return SizedBox(
      height: terminalKeyboardKeyHeight,
      child: Stack(
        children: [
          ListView(
            scrollDirection: Axis.horizontal,
            padding: EdgeInsets.only(
              left: safePadding.left + 6,
              right: terminalKeyboardEdgeFadeWidth,
            ),
            children: children,
          ),
          Positioned(
            top: 0,
            right: 0,
            bottom: 0,
            width: terminalKeyboardEdgeFadeWidth,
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
}

/// The `[N]` muxer tab selector keycap that leads every scrolling strip.
class TerminalKeyboardTabButton extends StatelessWidget {
  const TerminalKeyboardTabButton({
    required this.controller,
    required this.palette,
    required this.brightness,
    required this.onOpenTabs,
    super.key,
  });

  final TerminalSessionController controller;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onOpenTabs;

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        // Nothing to open on a plain shell: the button itself collapses, so the
        // strip keeps its natural key widths. A muxer with zero tabs (e.g. hc
        // attach) still shows the chip so the user can reach "New tab".
        if (!controller.hasMuxer) {
          return const SizedBox.shrink();
        }
        final count = controller.tabs.length;
        final empty = count == 0;
        final alert = controller.hasBackgroundBlockedTab;
        final linkDown = controller.tunnelRoute?.linkDown ?? false;
        final degraded =
            !linkDown &&
            (controller.isUsingSnapshotTabs || controller.isCtrlDegraded);
        final tabsLabel = '$count ${count == 1 ? 'tab' : 'tabs'}';
        final tooltipMessage = empty
            ? degraded
                  ? 'Tabs · control channel unavailable'
                  : 'Tabs'
            : alert
            ? '$tabsLabel · a tab needs input'
            : degraded
            ? controller.isUsingSnapshotTabs
                  ? '$tabsLabel · snapshot (control channel unavailable)'
                  : '$tabsLabel · control channel unavailable'
            : tabsLabel;
        final semanticsLabel = empty
            ? degraded
                  ? 'Tabs, control channel unavailable'
                  : 'Tabs'
            : alert
            ? 'Tabs, $count open, a tab needs input'
            : degraded
            ? 'Tabs, $count open, control channel unavailable'
            : 'Tabs, $count open';
        final foreground = palette.foregroundFor(brightness);
        return TerminalKeyboardKeySurface(
          color: terminalKeycapColor(palette, brightness),
          onPressed: onOpenTabs,
          child: Tooltip(
            message: tooltipMessage,
            child: Semantics(
              button: true,
              label: semanticsLabel,
              child: Container(
                key: terminalTabCountButtonKey,
                height: terminalKeyboardKeyHeight,
                constraints: const BoxConstraints(
                  minWidth: terminalKeyboardIconKeyMinWidth,
                ),
                padding: empty
                    ? const EdgeInsets.symmetric(
                        horizontal: terminalKeyboardTextKeyHorizontalPadding,
                      )
                    : null,
                alignment: Alignment.center,
                decoration: terminalKeycapDecoration(palette, brightness),
                child: empty
                    ? Text(
                        'Tabs',
                        style: TextStyle(
                          color: degraded
                              ? palette.warningFor(brightness)
                              : foreground,
                          fontSize: 11,
                          height: 1,
                          fontWeight: FontWeight.w800,
                        ),
                      )
                    : TerminalTabBadge(
                        session: controller,
                        palette: palette,
                        brightness: brightness,
                        foreground: foreground,
                        // The ring matches the keycap, not the bar canvas, so
                        // the dot cuts cleanly out of the keycap it sits on.
                        ring: terminalKeycapColor(palette, brightness),
                      ),
              ),
            ),
          ),
        );
      },
    );
  }
}

/// Fixed right-hand 3×2 dock of the open drawer: optional keyboard dismiss in
/// top-left, collapse chevron in top-right, and inverted-T arrow pad.
class TerminalKeyboardDock extends StatelessWidget {
  const TerminalKeyboardDock({
    required this.arrows,
    required this.palette,
    required this.brightness,
    required this.onSendKey,
    required this.onToggleDrawer,
    this.onDismissKeyboard,
    super.key,
  });

  final List<TerminalKeyboardItem> arrows;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<VtKey> onSendKey;
  final VoidCallback onToggleDrawer;
  final VoidCallback? onDismissKeyboard;

  @override
  Widget build(BuildContext context) {
    const emptySlot = SizedBox(
      width: terminalKeyboardArrowSlotWidth,
      height: terminalKeyboardKeyHeight,
    );
    return Column(
      key: arrows.isNotEmpty ? keyboardBarArrowsKey : null,
      mainAxisSize: MainAxisSize.min,
      children: [
        Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            if (onDismissKeyboard != null)
              KeyedSubtree(
                key: keyboardBarDismissKey,
                child: TerminalKeyboardChromeButton(
                  tooltip: 'Hide keyboard',
                  icon: Icons.keyboard_hide_rounded,
                  color: palette.mutedForegroundFor(brightness),
                  onPressed: onDismissKeyboard!,
                ),
              )
            else
              emptySlot,
            if (arrows.isNotEmpty)
              _buildArrow(TerminalKeyboardAction.arrowUp)
            else
              emptySlot,
            KeyedSubtree(
              key: keyboardBarToggleKey,
              child: TerminalKeyboardChromeButton(
                tooltip: 'Collapse keys',
                icon: Icons.expand_more_rounded,
                iconSize: terminalKeyboardToggleIconSize,
                color: palette.mutedForegroundFor(brightness),
                onPressed: onToggleDrawer,
              ),
            ),
          ],
        ),
        const SizedBox(height: terminalKeyboardRowGap),
        Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            if (arrows.isNotEmpty) ...[
              _buildArrow(TerminalKeyboardAction.arrowLeft),
              _buildArrow(TerminalKeyboardAction.arrowDown),
              _buildArrow(TerminalKeyboardAction.arrowRight),
            ] else
              const SizedBox(
                width: terminalKeyboardArrowSlotWidth * 3,
                height: terminalKeyboardKeyHeight,
              ),
          ],
        ),
      ],
    );
  }

  Widget _buildArrow(TerminalKeyboardAction action) {
    if (!arrows.any((item) => item.action == action)) {
      return const SizedBox(
        width: terminalKeyboardArrowSlotWidth,
        height: terminalKeyboardKeyHeight,
      );
    }
    final (icon, key) = terminalKeyboardArrowGlyph(action);
    return SizedBox(
      width: terminalKeyboardArrowSlotWidth,
      child: TerminalKeyboardKey(
        icon: icon,
        repeat: true,
        palette: palette,
        brightness: brightness,
        minWidth: terminalKeyboardArrowKeyWidth,
        onPressed: () => onSendKey(key),
      ),
    );
  }
}
