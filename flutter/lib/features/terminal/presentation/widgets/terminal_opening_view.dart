import 'package:conduit/core/theme/app_palette.dart';
import 'package:flutter/material.dart';

/// The loading state the terminal shows while its opening view is undecided:
/// a spinner, the host, and what is happening. It covers the terminal's
/// surface until the first state poll says whether the focused tab runs a
/// coding agent (so the Chat view can be shown first), or a short timeout
/// gives up on it — the user never sees a blank terminal, and never sees the
/// terminal flash before the Chat view.
const terminalOpeningViewKey = Key('terminalOpeningView');

class TerminalOpeningView extends StatelessWidget {
  const TerminalOpeningView({
    required this.hostName,
    required this.palette,
    required this.brightness,
    super.key,
  });

  /// The host being opened, so the pane says where it is connecting to.
  final String hostName;

  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    return ColoredBox(
      color: palette.terminalBackgroundFor(brightness),
      child: Center(
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            SizedBox(
              width: 26,
              height: 26,
              child: CircularProgressIndicator(
                strokeWidth: 2.4,
                color: palette.accentFor(brightness),
              ),
            ),
            const SizedBox(height: 16),
            Text(
              hostName,
              textAlign: TextAlign.center,
              style: TextStyle(
                color: palette.foregroundFor(brightness),
                fontSize: 15,
                fontWeight: FontWeight.w700,
              ),
            ),
            const SizedBox(height: 4),
            Text(
              'Connecting…',
              textAlign: TextAlign.center,
              style: TextStyle(
                color: palette.mutedForegroundFor(brightness),
                fontSize: 12.5,
              ),
            ),
          ],
        ),
      ),
    );
  }
}
