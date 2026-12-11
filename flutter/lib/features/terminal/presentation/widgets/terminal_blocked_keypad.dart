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
    super.key,
  });

  final TerminalSessionController controller;
  final FocusNode focusNode;
  final AppPalette palette;
  final Brightness brightness;
  final EdgeInsets safePadding;
  final VoidCallback onDismiss;

  @override
  Widget build(BuildContext context) {
    return Padding(
      key: keyboardBarBlockedKeypadKey,
      padding: EdgeInsets.only(left: safePadding.left + 6),
      child: Column(
        children: [
          SizedBox(
            height: terminalKeyboardKeyHeight,
            child: Row(
              children: [
                for (final ch in const ['1', '2', '3', '4', '5', 'y', 'n'])
                  Expanded(
                    child: TerminalKeyboardKey(
                      label: ch,
                      palette: palette,
                      brightness: brightness,
                      minWidth: 0,
                      horizontalPadding: 4,
                      onPressed: () {
                        controller.sendText(ch);
                        controller.markActiveTabOptimisticallyUnblocked();
                      },
                    ),
                  ),
                const SizedBox(width: terminalKeyboardDockGap),
                TerminalKeyboardChromeButton(
                  key: keyboardBarShowKeyboardKey,
                  tooltip: 'Show keyboard',
                  icon: Icons.keyboard_rounded,
                  color: palette.mutedForegroundFor(brightness),
                  onPressed: () {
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
                  child: TerminalKeyboardKey(
                    label: 'Esc',
                    palette: palette,
                    brightness: brightness,
                    minWidth: 0,
                    horizontalPadding: 4,
                    onPressed: () {
                      controller.sendKey(VtKey.escape);
                      controller.markActiveTabOptimisticallyUnblocked();
                    },
                  ),
                ),
                Expanded(
                  child: TerminalKeyboardKey(
                    label: 'Tab',
                    palette: palette,
                    brightness: brightness,
                    minWidth: 0,
                    horizontalPadding: 4,
                    onPressed: () => controller.sendKey(VtKey.tab),
                    onLongPress: () =>
                        controller.sendKey(VtKey.tab, shift: true),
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
                    onPressed: () => controller.sendText(' '),
                  ),
                ),
                Expanded(
                  child: TerminalKeyboardKey(
                    icon: Icons.keyboard_arrow_up_rounded,
                    repeat: true,
                    palette: palette,
                    brightness: brightness,
                    minWidth: 0,
                    onPressed: () => controller.sendKey(VtKey.arrowUp),
                  ),
                ),
                Expanded(
                  child: TerminalKeyboardKey(
                    icon: Icons.keyboard_arrow_down_rounded,
                    repeat: true,
                    palette: palette,
                    brightness: brightness,
                    minWidth: 0,
                    onPressed: () => controller.sendKey(VtKey.arrowDown),
                  ),
                ),
                Expanded(
                  child: TerminalKeyboardKey(
                    key: keyboardBarBlockedEnterKey,
                    icon: Icons.keyboard_return_rounded,
                    palette: palette,
                    brightness: brightness,
                    minWidth: 0,
                    onPressed: () {
                      controller.sendKey(VtKey.enter);
                      controller.markActiveTabOptimisticallyUnblocked();
                    },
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
