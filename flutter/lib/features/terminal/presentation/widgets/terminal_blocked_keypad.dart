import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar_layout.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_keyboard_bar_keys.dart';
import 'package:vt/vt.dart';

/// Callback that dispatches a special [VtKey] (with optional [shift] modifier)
/// from [TerminalBlockedKeypad].
typedef TerminalBlockedKeySender = void Function(VtKey key, {bool shift});

/// Compact 2-row quick-reply keypad shown while an agent is blocked waiting
/// for user input. Key taps dispatch via callbacks without summoning the soft
/// keyboard.
class TerminalBlockedKeypad extends StatelessWidget {
  const TerminalBlockedKeypad({
    required this.palette,
    required this.brightness,
    required this.safePadding,
    required this.onSendText,
    required this.onSendKey,
    required this.onDismiss,
    this.onSecondaryAction,
    this.secondaryTooltip = 'Show keyboard',
    this.secondaryIcon = Icons.keyboard_rounded,
    this.secondaryKey = keyboardBarShowKeyboardKey,
    this.dismissTooltip = 'Standard keys',
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final EdgeInsets safePadding;
  final ValueChanged<String> onSendText;
  final TerminalBlockedKeySender onSendKey;
  final VoidCallback onDismiss;
  final VoidCallback? onSecondaryAction;
  final String secondaryTooltip;
  final IconData secondaryIcon;
  final Key? secondaryKey;
  final String dismissTooltip;

  @override
  Widget build(BuildContext context) {
    final mutedColor = palette.mutedForegroundFor(brightness);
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
                      onPressed: () => onSendText(ch),
                    ),
                  ),
                const SizedBox(width: terminalKeyboardDockGap),
                TerminalKeyboardChromeButton(
                  key: secondaryKey,
                  tooltip: secondaryTooltip,
                  icon: secondaryIcon,
                  color: onSecondaryAction == null
                      ? mutedColor.withValues(alpha: 0.35)
                      : mutedColor,
                  onPressed: onSecondaryAction,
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
                    onPressed: () => onSendKey(VtKey.escape),
                  ),
                ),
                Expanded(
                  child: TerminalKeyboardKey(
                    label: 'Tab',
                    palette: palette,
                    brightness: brightness,
                    minWidth: 0,
                    horizontalPadding: 4,
                    onPressed: () => onSendKey(VtKey.tab),
                    onLongPress: () => onSendKey(VtKey.tab, shift: true),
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
                    onPressed: () => onSendText(' '),
                  ),
                ),
                Expanded(
                  child: TerminalKeyboardKey(
                    icon: Icons.keyboard_arrow_up_rounded,
                    repeat: true,
                    palette: palette,
                    brightness: brightness,
                    minWidth: 0,
                    onPressed: () => onSendKey(VtKey.arrowUp),
                  ),
                ),
                Expanded(
                  child: TerminalKeyboardKey(
                    icon: Icons.keyboard_arrow_down_rounded,
                    repeat: true,
                    palette: palette,
                    brightness: brightness,
                    minWidth: 0,
                    onPressed: () => onSendKey(VtKey.arrowDown),
                  ),
                ),
                Expanded(
                  child: TerminalKeyboardKey(
                    key: keyboardBarBlockedEnterKey,
                    icon: Icons.keyboard_return_rounded,
                    palette: palette,
                    brightness: brightness,
                    minWidth: 0,
                    onPressed: () => onSendKey(VtKey.enter),
                  ),
                ),
                const SizedBox(width: terminalKeyboardDockGap),
                TerminalKeyboardChromeButton(
                  key: keyboardBarExitBlockedKey,
                  tooltip: dismissTooltip,
                  icon: Icons.expand_more_rounded,
                  iconSize: terminalKeyboardToggleIconSize,
                  color: mutedColor,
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
