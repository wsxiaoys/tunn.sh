import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';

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
    this.isCreating = false,
    this.previewSnippet,
    this.previewTimestamp,
    this.previewAlertState,
    this.clock = DateTime.now,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;

  /// Optional display title of the target tab (from the Room agent row or
  /// cached muxer tab list).
  final String? tabTitle;

  /// Underlying blocker preventing the switch from completing immediately.
  final TerminalSwitchBlocker blocker;

  /// Whether this overlay represents creating a new tab rather than switching
  /// to an existing tab.
  final bool isCreating;

  /// Optional last captured alert snippet shown in a dimmed preview card while
  /// connecting or switching to an alert target.
  final String? previewSnippet;

  /// Optional ISO-8601 timestamp for [previewSnippet].
  final String? previewTimestamp;

  /// Optional alert state dot color for [previewSnippet].
  final AgentState? previewAlertState;

  /// Injectable clock for deterministic relative time formatting in tests.
  final DateTime Function() clock;

  @override
  Widget build(BuildContext context) {
    final title = tabTitle?.trim() ?? '';
    final (String headline, String? subtitle) = switch (blocker) {
      TerminalSwitchBlocker.linkReconnecting => (
        'Reconnecting…',
        isCreating
            ? (title.isEmpty
                  ? 'Will open a new tab once the link returns.'
                  : 'Will open $title once the link returns.')
            : (title.isEmpty
                  ? 'Will switch tabs once the link returns.'
                  : 'Will switch to $title once the link returns.'),
      ),
      TerminalSwitchBlocker.connecting => (
        title.isEmpty ? 'Connecting…' : 'Connecting to $title…',
        null,
      ),
      TerminalSwitchBlocker.none => (
        isCreating
            ? (title.isEmpty ? 'Opening new tab…' : 'Opening $title…')
            : (title.isEmpty ? 'Switching tab…' : 'Switching to $title…'),
        null,
      ),
    };

    final muted = palette.mutedForegroundFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    final bg = palette.terminalBackgroundFor(brightness);
    final trimmedPreview = previewSnippet?.trim() ?? '';

    Widget? previewCard;
    if (trimmedPreview.isNotEmpty) {
      final relativeAge = (previewTimestamp != null &&
              previewTimestamp!.isNotEmpty)
          ? formatCompactRelativeTime(previewTimestamp!, now: clock())
          : '';
      final statusColor =
          previewAlertState != null && previewAlertState != AgentState.working
          ? agentStatusDotColor(previewAlertState!, palette, brightness)
          : null;
      final cardBg = brightness == Brightness.dark
          ? Color.alphaBlend(Colors.white.withValues(alpha: 0.045), bg)
          : Color.alphaBlend(Colors.black.withValues(alpha: 0.035), bg);

      previewCard = Container(
        key: const ValueKey('terminal-switching-preview'),
        width: double.infinity,
        padding: const EdgeInsets.fromLTRB(12, 9, 12, 10),
        decoration: BoxDecoration(
          color: cardBg,
          borderRadius: BorderRadius.circular(8),
          border: Border.all(
            color: muted.withValues(alpha: 0.24),
            width: 0.75,
          ),
        ),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Row(
              children: [
                if (statusColor != null) ...[
                  AgentStatusDot(color: statusColor, size: 7),
                  const SizedBox(width: 6),
                ],
                Expanded(
                  child: Text(
                    'Last snapshot',
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(
                      color: muted.withValues(alpha: 0.85),
                      fontSize: 11,
                      fontWeight: FontWeight.w600,
                      letterSpacing: 0.2,
                    ),
                  ),
                ),
                if (relativeAge.isNotEmpty) ...[
                  const SizedBox(width: 8),
                  Text(
                    relativeAge,
                    maxLines: 1,
                    style: TextStyle(
                      color: muted.withValues(alpha: 0.75),
                      fontSize: 10.5,
                      fontFeatures: const [FontFeature.tabularFigures()],
                    ),
                  ),
                ],
              ],
            ),
            const SizedBox(height: 6),
            Text(
              trimmedPreview,
              maxLines: 5,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                fontFamily: kMonospaceFontFamily,
                fontSize: 11.5,
                height: 1.45,
                color: foreground.withValues(alpha: 0.78),
              ),
            ),
          ],
        ),
      );
    }

    return TunnSurfaceOverlay(
      key: const ValueKey('terminal-switching-overlay'),
      backgroundColor: bg,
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
      body: previewCard,
    );
  }
}
