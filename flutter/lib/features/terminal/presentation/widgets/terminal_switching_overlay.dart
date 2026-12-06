import 'package:conduit/core/presentation/tunn_loading.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:flutter/material.dart';

/// Full-bleed opaque scrim shown over the terminal surface while switching to
/// another muxer tab, so the previous tab's terminal buffer is never mistaken
/// for the target tab while the node retargets and streams the new screen.
///
/// When the switch is blocked by an initial connection or a detached resume
/// link, the cause is merged directly into this overlay so the user sees a
/// single spinner with accurate copy instead of stacking a second banner.
class TerminalSwitchingOverlay extends StatelessWidget {
  const TerminalSwitchingOverlay({
    required this.palette,
    required this.brightness,
    this.tabTitle,
    this.blocker = TerminalSwitchBlocker.none,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;

  /// Optional display title of the target tab (from the Room agent row or
  /// cached muxer tab list).
  final String? tabTitle;

  /// Underlying blocker preventing the switch from completing immediately.
  final TerminalSwitchBlocker blocker;

  @override
  Widget build(BuildContext context) {
    final title = tabTitle?.trim() ?? '';
    final (String headline, String? subtitle) = switch (blocker) {
      TerminalSwitchBlocker.linkReconnecting => (
        'Reconnecting…',
        title.isEmpty
            ? 'Will switch tabs once the link returns.'
            : 'Will switch to $title once the link returns.',
      ),
      TerminalSwitchBlocker.connecting => (
        title.isEmpty ? 'Connecting…' : 'Connecting to $title…',
        null,
      ),
      TerminalSwitchBlocker.none => (
        title.isEmpty ? 'Switching tab…' : 'Switching to $title…',
        null,
      ),
    };

    final muted = palette.mutedForegroundFor(brightness);
    final foreground = palette.foregroundFor(brightness);

    return TunnSurfaceOverlay(
      key: const ValueKey('terminal-switching-overlay'),
      backgroundColor: palette.terminalBackgroundFor(brightness),
      loading: true,
      spinnerColor: palette.accentFor(brightness),
      title: headline,
      titleStyle: TextStyle(
        color: subtitle != null ? foreground : muted,
        fontSize: subtitle != null ? 14 : 13,
        fontWeight: subtitle != null ? FontWeight.w600 : FontWeight.w500,
      ),
      subtitle: subtitle,
      subtitleStyle: TextStyle(
        color: muted,
        fontSize: 12.5,
        height: 1.35,
      ),
    );
  }
}
