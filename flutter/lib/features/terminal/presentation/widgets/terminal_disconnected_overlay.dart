import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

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
    final muted = palette.mutedForegroundFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    return GestureDetector(
      behavior: HitTestBehavior.opaque,
      onTap: isReconnecting ? null : onReconnect,
      child: TunnSurfaceOverlay(
        key: const ValueKey('terminal-disconnected-overlay'),
        backgroundColor: palette
            .terminalBackgroundFor(brightness)
            .withValues(alpha: 0.88),
        loading: isReconnecting,
        spinnerColor: palette.accentFor(brightness),
        indicator: isReconnecting
            ? null
            : Icon(
                failed ? Icons.error_outline_rounded : Icons.link_off_rounded,
                size: 28,
                color: muted,
              ),
        title: title,
        titleStyle: TextStyle(
          color: foreground,
          fontSize: 15,
          fontWeight: FontWeight.w600,
        ),
        subtitle: body,
        subtitleStyle: TextStyle(
          color: muted,
          fontSize: 12.5,
          height: 1.35,
        ),
        actions: [
          if (!isReconnecting)
            FilledButton(
              onPressed: onReconnect,
              child: const Text('Reconnect'),
            ),
        ],
      ),
    );
  }
}
