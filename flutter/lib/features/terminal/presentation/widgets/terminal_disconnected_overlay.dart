import 'package:conduit/core/theme/app_palette.dart';
import 'package:flutter/material.dart';

/// A centered overlay shown over the terminal when the session is not
/// connected — a drop or a failed connect. Replaces the old header Reconnect
/// button: automatic reconnect runs in the background, and while it is in
/// flight the overlay reports progress; once it gives up (or the very first
/// connect fails) it offers a manual Reconnect, like the web client's
/// disconnect overlay.
class TerminalDisconnectedOverlay extends StatelessWidget {
  const TerminalDisconnectedOverlay({
    required this.isReconnecting,
    required this.failed,
    required this.palette,
    required this.brightness,
    required this.onReconnect,
    super.key,
  });

  /// An automatic reconnect is in flight or pending.
  final bool isReconnecting;

  /// The last connect attempt failed, as opposed to a dropped live session.
  final bool failed;

  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onReconnect;

  @override
  Widget build(BuildContext context) {
    final title = isReconnecting
        ? 'Reconnecting…'
        : failed
        ? "Couldn't connect"
        : 'Connection lost';
    final body = isReconnecting
        ? 'The session ended with the connection. tunn.sh keeps no terminal '
              'state, so a reconnect starts a fresh shell.'
        : failed
        ? 'The node could not be reached. A reconnect starts a fresh shell.'
        : 'The shell ended with the connection. A reconnect starts a fresh '
              'shell.';
    return ColoredBox(
      color: palette.terminalBackgroundFor(brightness).withValues(alpha: 0.82),
      child: SingleChildScrollView(
        padding: const EdgeInsets.all(24),
        child: Center(
          child: Container(
            padding: const EdgeInsets.fromLTRB(20, 18, 20, 18),
            constraints: const BoxConstraints(maxWidth: 340),
            decoration: BoxDecoration(
              color: palette.panelFor(brightness),
              borderRadius: BorderRadius.circular(14),
              border: Border.all(color: palette.hairlineFor(brightness)),
            ),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              children: [
                if (isReconnecting)
                  SizedBox(
                    width: 26,
                    height: 26,
                    child: CircularProgressIndicator(
                      strokeWidth: 2.4,
                      color: palette.accentFor(brightness),
                    ),
                  )
                else
                  Icon(
                    failed
                        ? Icons.error_outline_rounded
                        : Icons.link_off_rounded,
                    size: 30,
                    color: palette.mutedForegroundFor(brightness),
                  ),
                const SizedBox(height: 14),
                Text(
                  title,
                  textAlign: TextAlign.center,
                  style: TextStyle(
                    color: palette.foregroundFor(brightness),
                    fontSize: 16,
                    fontWeight: FontWeight.w700,
                  ),
                ),
                const SizedBox(height: 6),
                Text(
                  body,
                  textAlign: TextAlign.center,
                  style: TextStyle(
                    color: palette.mutedForegroundFor(brightness),
                    fontSize: 12.5,
                    height: 1.3,
                  ),
                ),
                if (!isReconnecting) ...[
                  const SizedBox(height: 16),
                  FilledButton(
                    onPressed: onReconnect,
                    child: const Text('Reconnect'),
                  ),
                ],
              ],
            ),
          ),
        ),
      ),
    );
  }
}
