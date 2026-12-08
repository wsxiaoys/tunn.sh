import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// A non-destructive banner shown over the terminal while the embedded dial
/// bridge reports its resume link detached and redialing.
///
/// The bridge holds the SSH session inside its resume engine, so a dropped
/// transport does not end anything: the shell keeps running, the keystrokes
/// typed now are buffered and delivered when the link returns, and the engine
/// reattaches on its own. That is why this is deliberately NOT
/// [TerminalDisconnectedOverlay] — that one's copy promises a fresh shell, which
/// is false here, and its full-bleed scrim would cover the compose input the
/// user can still type into.
class TerminalReconnectingNotice extends StatelessWidget {
  const TerminalReconnectingNotice({
    required this.palette,
    required this.brightness,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final accent = palette.accentFor(brightness);
    return Container(
      margin: const EdgeInsets.fromLTRB(10, 10, 10, 0),
      padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 8),
      decoration: BoxDecoration(
        color: palette.panelFor(brightness).withValues(alpha: 0.94),
        borderRadius: BorderRadius.circular(10),
        border: Border.all(color: accent.withValues(alpha: 0.35)),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          SizedBox(
            width: 14,
            height: 14,
            child: CircularProgressIndicator(strokeWidth: 2, color: accent),
          ),
          const SizedBox(width: 10),
          Expanded(
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              mainAxisSize: MainAxisSize.min,
              children: [
                Text(
                  'Reconnecting…',
                  style: TextStyle(
                    color: palette.foregroundFor(brightness),
                    fontSize: 12.5,
                    fontWeight: FontWeight.w700,
                  ),
                ),
                const SizedBox(height: 2),
                Text(
                  'The shell keeps running; keystrokes are delivered when the '
                  'link returns.',
                  style: TextStyle(
                    color: palette.mutedForegroundFor(brightness),
                    fontSize: 11.5,
                    height: 1.25,
                  ),
                ),
              ],
            ),
          ),
        ],
      ),
    );
  }
}
