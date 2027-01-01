import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';

/// The small capsule shown at the top of the page while the chrome is
/// collapsed. Tapping it brings the top bar and the bottom toolbar back, so the
/// chrome is always restorable — even on a page that cannot scroll.
class BrowserChromeRevealStrip extends StatelessWidget {
  const BrowserChromeRevealStrip({required this.onTap, super.key});

  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final scheme = Theme.of(context).colorScheme;
    return Padding(
      padding: const EdgeInsets.only(top: TunnSpace.sm),
      child: Tooltip(
        message: 'Show browser controls',
        child: Material(
          color: scheme.surfaceContainerHighest.withValues(alpha: 0.9),
          shape: StadiumBorder(side: BorderSide(color: scheme.outlineVariant)),
          clipBehavior: Clip.antiAlias,
          child: InkWell(
            key: const ValueKey('chrome-reveal-strip'),
            onTap: onTap,
            child: SizedBox(
              width: 48,
              height: 24,
              child: Icon(
                Icons.keyboard_arrow_down_rounded,
                size: 18,
                color: scheme.onSurfaceVariant,
              ),
            ),
          ),
        ),
      ),
    );
  }
}

/// The browser's bottom toolbar: one row of equal slots, each centring a
/// [_toolbarTarget]-square control, on the canvas under a hairline (the same
/// surface as the top bar), above the home-indicator inset.
class BrowserToolbar extends StatelessWidget {
  const BrowserToolbar({required this.slots, super.key});

  final List<Widget> slots;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return DecoratedBox(
      decoration: BoxDecoration(
        color: theme.scaffoldBackgroundColor,
        border: Border(top: BorderSide(color: theme.colorScheme.outlineVariant)),
      ),
      child: SafeArea(
        top: false,
        child: SizedBox(
          height: 52,
          child: Row(
            children: [
              for (final slot in slots) Expanded(child: Center(child: slot)),
            ],
          ),
        ),
      ),
    );
  }
}

/// The square tap target every bottom-toolbar control uses.
const double _toolbarTarget = 44;

/// The glyph size every bottom-toolbar control uses.
const double _toolbarGlyph = 22;

/// A plain bottom-toolbar icon control.
class BrowserToolbarIconButton extends StatelessWidget {
  const BrowserToolbarIconButton({
    required this.tooltip,
    required this.icon,
    required this.onPressed,
    this.color,
    super.key,
  });

  final String tooltip;
  final IconData icon;
  final VoidCallback? onPressed;
  final Color? color;

  @override
  Widget build(BuildContext context) {
    final scheme = Theme.of(context).colorScheme;
    return IconButton(
      tooltip: tooltip,
      icon: Icon(icon, size: _toolbarGlyph),
      onPressed: onPressed,
      style: IconButton.styleFrom(
        fixedSize: const Size.square(_toolbarTarget),
        foregroundColor: color ?? scheme.onSurface,
        disabledForegroundColor: scheme.onSurface.withValues(alpha: 0.28),
      ),
    );
  }
}

/// The bottom-bar tab count: a small rounded square outlining the number of
/// open tabs, drawn at the toolbar's glyph size so it sits level with the icon
/// controls. Tapping it opens the tab switcher sheet.
class BrowserTabCountButton extends StatelessWidget {
  const BrowserTabCountButton({
    required this.count,
    required this.onPressed,
    super.key,
  });

  final int count;
  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final foreground = theme.colorScheme.onSurface;
    return Tooltip(
      message: 'Tabs',
      child: InkResponse(
        onTap: onPressed,
        radius: _toolbarTarget / 2,
        child: SizedBox.square(
          dimension: _toolbarTarget,
          child: Center(
            child: Container(
              width: _toolbarGlyph,
              height: _toolbarGlyph,
              alignment: Alignment.center,
              decoration: BoxDecoration(
                border: Border.all(color: foreground, width: 1.6),
                borderRadius: BorderRadius.circular(6),
              ),
              child: Text(
                count > 99 ? '∞' : '$count',
                style: theme.textTheme.labelSmall?.copyWith(
                  color: foreground,
                  fontWeight: FontWeight.w700,
                  letterSpacing: 0,
                  height: 1,
                ),
              ),
            ),
          ),
        ),
      ),
    );
  }
}
