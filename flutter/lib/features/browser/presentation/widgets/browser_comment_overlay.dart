import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_inline_comments.dart';

/// Thumb-reachable bottom-right floating action bar inside `BrowserPage` when
/// Comment mode is active: screenshot markup, DOM element picker, add inline
/// comment, and queued comments review tray trigger.
class BrowserCommentFloatingBar extends StatelessWidget {
  const BrowserCommentFloatingBar({
    required this.commentCount,
    required this.elementPickerActive,
    required this.palette,
    required this.brightness,
    required this.onCaptureScreenshot,
    required this.onToggleElementPicker,
    required this.onAddComment,
    required this.onOpenCommentsTray,
    this.screenshotButtonKey,
    this.elementPickerButtonKey,
    this.commentButtonKey,
    this.commentsTrayTriggerKey,
    super.key,
  });

  final int commentCount;
  final bool elementPickerActive;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onCaptureScreenshot;
  final VoidCallback onToggleElementPicker;
  final VoidCallback onAddComment;
  final VoidCallback onOpenCommentsTray;
  final Key? screenshotButtonKey;
  final Key? elementPickerButtonKey;
  final Key? commentButtonKey;
  final Key? commentsTrayTriggerKey;

  @override
  Widget build(BuildContext context) {
    final hasComments = commentCount > 0;
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        _BrowserCommentIconButton(
          buttonKey: screenshotButtonKey,
          icon: Icons.crop_free_rounded,
          tooltip: 'Capture & markup screenshot',
          active: false,
          palette: palette,
          brightness: brightness,
          onPressed: onCaptureScreenshot,
        ),
        const SizedBox(width: 8),
        _BrowserCommentIconButton(
          buttonKey: elementPickerButtonKey,
          icon: Icons.ads_click_rounded,
          tooltip: 'Select element to comment',
          active: elementPickerActive,
          palette: palette,
          brightness: brightness,
          onPressed: onToggleElementPicker,
        ),
        const SizedBox(width: 8),
        if (hasComments) ...[
          _BrowserCommentIconButton(
            buttonKey: commentButtonKey,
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
            buttonKey: commentsTrayTriggerKey,
          ),
        ] else
          TerminalInlineCommentPill(
            palette: palette,
            brightness: brightness,
            onPressed: onAddComment,
            buttonKey: commentButtonKey,
          ),
      ],
    );
  }
}

/// Top-center hint pill shown while interactive DOM element picking is active.
class BrowserElementPickerHintPill extends StatelessWidget {
  const BrowserElementPickerHintPill({
    required this.palette,
    required this.brightness,
    required this.onDone,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onDone;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surface = palette.panelElevatedFor(brightness);
    final accent = palette.accentFor(brightness);
    final foreground = palette.foregroundFor(brightness);

    return DecoratedBox(
      decoration: BoxDecoration(
        color: surface,
        borderRadius: BorderRadius.circular(20),
        border: Border.all(color: accent.withValues(alpha: 0.65)),
        boxShadow: [
          BoxShadow(
            color: Colors.black.withValues(alpha: dark ? 0.42 : 0.16),
            blurRadius: 14,
            offset: const Offset(0, 4),
          ),
        ],
      ),
      child: Padding(
        padding: const EdgeInsets.fromLTRB(12, 6, 6, 6),
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.ads_click_rounded, size: 15, color: accent),
            const SizedBox(width: 6),
            Text(
              'Select an element to comment',
              style: TextStyle(
                color: foreground,
                fontSize: 12,
                fontWeight: FontWeight.w600,
              ),
            ),
            const SizedBox(width: 8),
            TextButton(
              onPressed: onDone,
              style: TextButton.styleFrom(
                foregroundColor: accent,
                padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 4),
                minimumSize: Size.zero,
                tapTargetSize: MaterialTapTargetSize.shrinkWrap,
              ),
              child: const Text(
                'Done',
                style: TextStyle(fontSize: 12, fontWeight: FontWeight.w700),
              ),
            ),
          ],
        ),
      ),
    );
  }
}

class _BrowserCommentIconButton extends StatelessWidget {
  const _BrowserCommentIconButton({
    required this.icon,
    required this.tooltip,
    required this.active,
    required this.palette,
    required this.brightness,
    required this.onPressed,
    this.buttonKey,
  });

  final Key? buttonKey;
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
