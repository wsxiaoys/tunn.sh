part of 'terminal_dev_preview_overlay.dart';

/// Thumb-reachable bottom-right floating action bar for screenshot markup,
/// explicit element picking, inline text commenting, and opening the queued
/// comments review tray.
class _FloatingActionBar extends StatelessWidget {
  const _FloatingActionBar({
    required this.commentCount,
    required this.elementPickerActive,
    required this.palette,
    required this.brightness,
    required this.onCaptureScreenshot,
    required this.onToggleElementPicker,
    required this.onAddComment,
    required this.onOpenCommentsTray,
  });

  final int commentCount;
  final bool elementPickerActive;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onCaptureScreenshot;
  final VoidCallback onToggleElementPicker;
  final VoidCallback onAddComment;
  final VoidCallback onOpenCommentsTray;

  @override
  Widget build(BuildContext context) {
    final hasComments = commentCount > 0;
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        _FloatingIconButton(
          buttonKey: TerminalDevPreviewOverlay.screenshotButtonKey,
          icon: Icons.crop_free_rounded,
          tooltip: 'Capture & markup screenshot (#759)',
          active: false,
          palette: palette,
          brightness: brightness,
          onPressed: onCaptureScreenshot,
        ),
        const SizedBox(width: 8),
        _FloatingIconButton(
          buttonKey: TerminalDevPreviewOverlay.elementPickerButtonKey,
          icon: Icons.ads_click_rounded,
          tooltip: 'Select element to comment',
          active: elementPickerActive,
          palette: palette,
          brightness: brightness,
          onPressed: onToggleElementPicker,
        ),
        const SizedBox(width: 8),
        if (hasComments) ...[
          _FloatingIconButton(
            buttonKey: TerminalDevPreviewOverlay.commentButtonKey,
            icon: Icons.add_comment_outlined,
            tooltip: 'Add inline comment for agent',
            active: false,
            palette: palette,
            brightness: brightness,
            onPressed: onAddComment,
          ),
          const SizedBox(width: 8),
          TerminalInlineCommentsTrayTrigger(
            count: commentCount,
            palette: palette,
            brightness: brightness,
            onPressed: onOpenCommentsTray,
            buttonKey: TerminalDevPreviewOverlay.commentsTrayTriggerKey,
          ),
        ] else
          TerminalInlineCommentPill(
            palette: palette,
            brightness: brightness,
            onPressed: onAddComment,
            buttonKey: TerminalDevPreviewOverlay.commentButtonKey,
          ),
      ],
    );
  }
}

class _FloatingIconButton extends StatelessWidget {
  const _FloatingIconButton({
    required this.buttonKey,
    required this.icon,
    required this.tooltip,
    required this.active,
    required this.palette,
    required this.brightness,
    required this.onPressed,
  });

  final Key buttonKey;
  final IconData icon;
  final String tooltip;
  final bool active;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onPressed;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surface = palette.panelElevatedFor(brightness);
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);
    final border = palette.borderFor(brightness);
    final foreground = palette.foregroundFor(brightness);

    return Tooltip(
      message: tooltip,
      child: DecoratedBox(
        decoration: BoxDecoration(
          shape: BoxShape.circle,
          boxShadow: [
            BoxShadow(
              color: (active ? accent : Colors.black).withValues(
                alpha: active ? (dark ? 0.42 : 0.28) : (dark ? 0.42 : 0.14),
              ),
              blurRadius: 14,
              offset: const Offset(0, 5),
            ),
          ],
        ),
        child: Material(
          color: active ? accent : surface,
          shape: const CircleBorder(),
          child: InkWell(
            key: buttonKey,
            onTap: onPressed,
            customBorder: const CircleBorder(),
            child: Container(
              width: 38,
              height: 38,
              decoration: BoxDecoration(
                shape: BoxShape.circle,
                border: Border.all(color: active ? accent : border),
              ),
              child: Icon(
                icon,
                size: 18,
                color: active ? onAccent : foreground,
              ),
            ),
          ),
        ),
      ),
    );
  }
}
