import 'package:conduit/core/theme/app_palette.dart';
import 'package:flutter/material.dart';

/// Full-bleed opaque scrim shown over the terminal surface while switching to
/// another muxer tab, so the previous tab's terminal buffer is never mistaken
/// for the target tab while the node retargets and streams the new screen.
class TerminalSwitchingOverlay extends StatelessWidget {
  const TerminalSwitchingOverlay({
    required this.palette,
    required this.brightness,
    this.tabTitle,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;

  /// Optional display title of the target tab (from the Room agent row or
  /// cached muxer tab list).
  final String? tabTitle;

  @override
  Widget build(BuildContext context) {
    final title = tabTitle?.trim() ?? '';
    final label = title.isEmpty ? 'Switching tab…' : 'Switching to $title…';
    return ColoredBox(
      key: const ValueKey('terminal-switching-overlay'),
      color: palette.terminalBackgroundFor(brightness),
      child: Center(
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 24),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              SizedBox(
                width: 22,
                height: 22,
                child: CircularProgressIndicator(
                  strokeWidth: 2.2,
                  color: palette.accentFor(brightness),
                ),
              ),
              const SizedBox(height: 12),
              Text(
                label,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                textAlign: TextAlign.center,
                style: TextStyle(
                  color: palette.mutedForegroundFor(brightness),
                  fontSize: 13,
                  fontWeight: FontWeight.w500,
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}
