import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// A non-destructive banner shown over the terminal while the `tunn.ctrl:0`
/// control channel is unavailable and retrying.
///
/// Rendering this as an overlay (instead of writing synthetic text into the VT
/// buffer) keeps full-screen TUIs intact underneath and disappears
/// automatically once control-channel polling recovers.
class TerminalCtrlDegradedNotice extends StatelessWidget {
  const TerminalCtrlDegradedNotice({
    required this.palette,
    required this.brightness,
    this.usingSnapshotTabs = false,
    this.onReconnect,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final bool usingSnapshotTabs;
  final VoidCallback? onReconnect;

  @override
  Widget build(BuildContext context) {
    final warning = palette.warningFor(brightness);
    return Container(
      margin: const EdgeInsets.fromLTRB(10, 10, 10, 0),
      padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 8),
      decoration: BoxDecoration(
        color: palette.panelElevatedFor(brightness),
        borderRadius: BorderRadius.circular(10),
        border: Border.all(color: warning.withValues(alpha: 0.45)),
        boxShadow: [
          BoxShadow(
            color: Colors.black.withValues(
              alpha: brightness == Brightness.dark ? 0.35 : 0.12,
            ),
            blurRadius: 10,
            offset: const Offset(0, 3),
          ),
        ],
      ),
      child: Material(
        type: MaterialType.transparency,
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.sync_problem_rounded, size: 16, color: warning),
            const SizedBox(width: 10),
            Expanded(
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                mainAxisSize: MainAxisSize.min,
                children: [
                  Text(
                    'Control channel unavailable',
                    style: TextStyle(
                      color: palette.foregroundFor(brightness),
                      fontSize: 12.5,
                      fontWeight: FontWeight.w700,
                    ),
                  ),
                  const SizedBox(height: 2),
                  Text(
                    usingSnapshotTabs
                        ? 'The shell keeps running; showing room snapshot for '
                            'tabs while retrying.'
                        : 'The shell keeps running; tab controls and status '
                            'are retrying.',
                    style: TextStyle(
                      color: palette.mutedForegroundFor(brightness),
                      fontSize: 11.5,
                      height: 1.25,
                    ),
                  ),
                ],
              ),
            ),
            if (onReconnect != null) ...[
              const SizedBox(width: 8),
              TextButton(
                key: const ValueKey('ctrl_degraded_notice_reconnect'),
                onPressed: onReconnect,
                style: TextButton.styleFrom(
                  foregroundColor: warning,
                  padding: const EdgeInsets.symmetric(
                    horizontal: 10,
                    vertical: 6,
                  ),
                  minimumSize: Size.zero,
                  tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                ),
                child: const Text(
                  'Reconnect',
                  style: TextStyle(fontSize: 12, fontWeight: FontWeight.w600),
                ),
              ),
            ],
          ],
        ),
      ),
    );
  }
}
