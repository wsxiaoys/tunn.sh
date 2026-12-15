import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar_layout.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_keyboard_bar_keys.dart';
import 'package:vt/vt.dart';

/// Compact 2-row quick-reply keypad shown while an agent is blocked waiting
/// for user input and the soft keyboard is down. Key taps send directly
/// without summoning the soft keyboard.
class TerminalBlockedKeypad extends StatelessWidget {
  const TerminalBlockedKeypad({
    required this.controller,
    required this.focusNode,
    required this.palette,
    required this.brightness,
    required this.safePadding,
    required this.onDismiss,
    this.onShowKeyboard,
    this.enabled = true,
    super.key,
  });

  final TerminalSessionController controller;
  final FocusNode focusNode;
  final AppPalette palette;
  final Brightness brightness;
  final EdgeInsets safePadding;
  final VoidCallback onDismiss;
  final VoidCallback? onShowKeyboard;

  /// Whether the session and target tab are ready to accept quick-reply input.
  /// When false, terminal-input keys are disabled and dimmed while preserving
  /// layout and keeping chrome buttons interactive.
  final bool enabled;

  static const _disabledKeyOpacity = 0.42;
  static const _opacityDuration = Duration(milliseconds: 140);

  @override
  Widget build(BuildContext context) {
    final keyOpacity = enabled ? 1.0 : _disabledKeyOpacity;
    return Padding(
      key: keyboardBarBlockedKeypadKey,
      padding: EdgeInsets.only(left: safePadding.left + 6),
      child: Column(
        children: [
          SizedBox(
            height: terminalKeyboardKeyHeight,
            child: Row(
              children: [
                Expanded(
                  child: AnimatedOpacity(
                    opacity: keyOpacity,
                    duration: _opacityDuration,
                    curve: Curves.easeOutCubic,
                    child: Row(
                      children: [
                        for (final ch in const [
                          '1',
                          '2',
                          '3',
                          '4',
                          '5',
                          'y',
                          'n',
                        ])
                          Expanded(
                            child: TerminalKeyboardKey(
                              label: ch,
                              palette: palette,
                              brightness: brightness,
                              minWidth: 0,
                              horizontalPadding: 4,
                              onPressed: enabled
                                  ? () {
                                      controller.sendText(ch);
                                      controller
                                          .markActiveTabOptimisticallyUnblocked();
                                    }
                                  : null,
                            ),
                          ),
                      ],
                    ),
                  ),
                ),
                const SizedBox(width: terminalKeyboardDockGap),
                TerminalKeyboardChromeButton(
                  key: keyboardBarShowKeyboardKey,
                  tooltip: 'Show keyboard',
                  icon: Icons.keyboard_rounded,
                  color: palette.mutedForegroundFor(brightness),
                  onPressed: () {
                    final onShowKeyboard = this.onShowKeyboard;
                    if (onShowKeyboard != null) {
                      onShowKeyboard();
                      return;
                    }
                    if (focusNode.canRequestFocus) {
                      focusNode.requestFocus();
                    }
                  },
                ),
              ],
            ),
          ),
          const SizedBox(height: terminalKeyboardRowGap),
          SizedBox(
            height: terminalKeyboardKeyHeight,
            child: Row(
              children: [
                Expanded(
                  child: AnimatedOpacity(
                    opacity: keyOpacity,
                    duration: _opacityDuration,
                    curve: Curves.easeOutCubic,
                    child: Row(
                      children: [
                        Expanded(
                          child: TerminalKeyboardKey(
                            label: 'Esc',
                            palette: palette,
                            brightness: brightness,
                            minWidth: 0,
                            horizontalPadding: 4,
                            onPressed: enabled
                                ? () {
                                    controller.sendKey(VtKey.escape);
                                    controller
                                        .markActiveTabOptimisticallyUnblocked();
                                  }
                                : null,
                          ),
                        ),
                        Expanded(
                          child: TerminalKeyboardKey(
                            label: 'Tab',
                            palette: palette,
                            brightness: brightness,
                            minWidth: 0,
                            horizontalPadding: 4,
                            onPressed: enabled
                                ? () => controller.sendKey(VtKey.tab)
                                : null,
                            onLongPress: enabled
                                ? () =>
                                      controller.sendKey(VtKey.tab, shift: true)
                                : null,
                          ),
                        ),
                        Expanded(
                          flex: 2,
                          child: TerminalKeyboardKey(
                            label: 'Space',
                            palette: palette,
                            brightness: brightness,
                            minWidth: 0,
                            horizontalPadding: 4,
                            onPressed: enabled
                                ? () => controller.sendText(' ')
                                : null,
                          ),
                        ),
                        Expanded(
                          child: TerminalKeyboardKey(
                            icon: Icons.keyboard_arrow_up_rounded,
                            repeat: true,
                            palette: palette,
                            brightness: brightness,
                            minWidth: 0,
                            onPressed: enabled
                                ? () => controller.sendKey(VtKey.arrowUp)
                                : null,
                          ),
                        ),
                        Expanded(
                          child: TerminalKeyboardKey(
                            icon: Icons.keyboard_arrow_down_rounded,
                            repeat: true,
                            palette: palette,
                            brightness: brightness,
                            minWidth: 0,
                            onPressed: enabled
                                ? () => controller.sendKey(VtKey.arrowDown)
                                : null,
                          ),
                        ),
                        Expanded(
                          child: TerminalKeyboardKey(
                            key: keyboardBarBlockedEnterKey,
                            icon: Icons.keyboard_return_rounded,
                            palette: palette,
                            brightness: brightness,
                            minWidth: 0,
                            onPressed: enabled
                                ? () {
                                    controller.sendKey(VtKey.enter);
                                    controller
                                        .markActiveTabOptimisticallyUnblocked();
                                  }
                                : null,
                          ),
                        ),
                      ],
                    ),
                  ),
                ),
                const SizedBox(width: terminalKeyboardDockGap),
                TerminalKeyboardChromeButton(
                  key: keyboardBarExitBlockedKey,
                  tooltip: 'Standard keys',
                  icon: Icons.expand_more_rounded,
                  iconSize: terminalKeyboardToggleIconSize,
                  color: palette.mutedForegroundFor(brightness),
                  onPressed: onDismiss,
                ),
              ],
            ),
          ),
        ],
      ),
    );
  }
}
