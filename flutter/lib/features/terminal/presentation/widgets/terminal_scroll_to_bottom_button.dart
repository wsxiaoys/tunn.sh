import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// Compact floating button shown in the bottom-right corner of the terminal
/// viewport while scrolled up into scrollback. Tapping jumps back to the bottom
/// and re-arms follow-bottom without stealing keyboard focus.
class TerminalScrollToBottomButton extends StatelessWidget {
  const TerminalScrollToBottomButton({
    required this.visible,
    required this.palette,
    required this.brightness,
    required this.onPressed,
    super.key,
  });

  static const Key buttonKey = Key('terminal_scroll_to_bottom_button');
  static const double size = 40;
  static const Duration _transitionDuration = Duration(milliseconds: 150);

  final bool visible;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    final surface = palette.panelElevatedFor(brightness);
    final border = palette.hairlineFor(brightness);
    final iconColor = palette.foregroundFor(brightness);
    final shadowColor = Colors.black.withValues(
      alpha: brightness == Brightness.dark ? 0.36 : 0.14,
    );

    return IgnorePointer(
      ignoring: !visible,
      child: ExcludeSemantics(
        excluding: !visible,
        child: AnimatedOpacity(
          opacity: visible ? 1 : 0,
          duration: _transitionDuration,
          curve: Curves.easeOut,
          child: AnimatedScale(
            scale: visible ? 1 : 0.85,
            duration: _transitionDuration,
            curve: Curves.easeOut,
            child: Semantics(
              button: true,
              label: 'Scroll to bottom',
              child: Tooltip(
                message: 'Scroll to bottom',
                excludeFromSemantics: true,
                child: DecoratedBox(
                  decoration: BoxDecoration(
                    color: surface,
                    shape: BoxShape.circle,
                    border: Border.all(color: border),
                    boxShadow: [
                      BoxShadow(
                        color: shadowColor,
                        blurRadius: 10,
                        offset: const Offset(0, 3),
                      ),
                    ],
                  ),
                  child: Material(
                    type: MaterialType.transparency,
                    shape: const CircleBorder(),
                    clipBehavior: Clip.antiAlias,
                    child: InkWell(
                      key: buttonKey,
                      customBorder: const CircleBorder(),
                      canRequestFocus: false,
                      onTap: onPressed,
                      child: SizedBox(
                        width: size,
                        height: size,
                        child: Center(
                          child: Icon(
                            Icons.keyboard_arrow_down_rounded,
                            size: 22,
                            color: iconColor,
                          ),
                        ),
                      ),
                    ),
                  ),
                ),
              ),
            ),
          ),
        ),
      ),
    );
  }
}
