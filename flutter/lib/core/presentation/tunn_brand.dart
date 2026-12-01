import 'package:conduit/core/theme/app_palette.dart';
import 'package:flutter/material.dart';

/// Flat tunn.sh brand mark: a `#161616` rounded square carrying the `>_`
/// terminal glyph in `#7dd3a8`, matching `web/app/public/icon.svg`.
class TunnBrandMark {
  const TunnBrandMark._();

  static const Color square = Color(0xFF161616);
  static const Color glyph = Color(0xFF7DD3A8);
}

/// The tunn.sh wordmark: the product name as text alone, no glyph. `size` is
/// the rendered point size of the text, shared with the iOS launch label
/// (`<fontDescription ... pointSize="34"/>` in `LaunchScreen.storyboard`), so
/// both surfaces read the same on a cold start and on the lock page.
class TunnWordmark extends StatelessWidget {
  const TunnWordmark({
    super.key,
    this.size = 28,
    this.showSubtitle = false,
    this.subtitle = 'SSH workspaces',
  });

  final double size;
  final bool showSubtitle;
  final String subtitle;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.start,
      children: [
        Text(
          'tunn.sh',
          style: theme.textTheme.headlineSmall?.copyWith(
            fontSize: size,
            height: 1,
            fontWeight: FontWeight.w700,
            // 0 matches the launch label: a plain UILabel carries no added
            // tracking, so the two surfaces agree instead of silently
            // diverging (the old -0.4 was tuned for the glyph lockup).
            letterSpacing: 0,
          ),
        ),
        if (showSubtitle) ...[
          SizedBox(height: size * 0.22),
          Text(
            subtitle,
            style: theme.textTheme.labelMedium?.copyWith(
              fontSize: size * 0.5,
              color: theme.colorScheme.onSurfaceVariant,
              letterSpacing: 0.6,
              fontWeight: FontWeight.w600,
            ),
          ),
        ],
      ],
    );
  }
}

class TunnGlyph extends StatelessWidget {
  const TunnGlyph({super.key, this.size = 28, this.color});

  final double size;
  final Color? color;

  @override
  Widget build(BuildContext context) {
    final tint = color ?? TunnBrandMark.glyph;
    return SizedBox(
      width: size,
      height: size,
      child: CustomPaint(painter: _GlyphPainter(tint)),
    );
  }
}

class _GlyphPainter extends CustomPainter {
  _GlyphPainter(this.color);

  final Color color;

  @override
  void paint(Canvas canvas, Size size) {
    final w = size.width;
    final h = size.height;

    // Rounded-square plate (#161616, rx 12 on a 64-unit grid).
    final plate = Paint()..color = TunnBrandMark.square;
    canvas.drawRRect(
      RRect.fromRectAndRadius(
        Rect.fromLTWH(0, 0, w, h),
        Radius.circular(w * (12 / 64)),
      ),
      plate,
    );

    // `>` chevron and `_` cursor, stroke 5 on a 64-unit grid.
    final stroke = w * (5 / 64);
    final pen = Paint()
      ..color = color
      ..style = PaintingStyle.stroke
      ..strokeWidth = stroke
      ..strokeCap = StrokeCap.round
      ..strokeJoin = StrokeJoin.round;

    final chevron = Path()
      ..moveTo(w * (16 / 64), h * (22 / 64))
      ..lineTo(w * (28 / 64), h * (32 / 64))
      ..lineTo(w * (16 / 64), h * (42 / 64));
    canvas.drawPath(chevron, pen);

    final cursor = Path()
      ..moveTo(w * (32 / 64), h * (44 / 64))
      ..lineTo(w * (48 / 64), h * (44 / 64));
    canvas.drawPath(cursor, pen);
  }

  @override
  bool shouldRepaint(_GlyphPainter oldDelegate) => oldDelegate.color != color;
}

/// Flat canvas backdrop — no gradient glow blobs, matching the web app's
/// `--bg` surface.
class TunnBackdrop extends StatelessWidget {
  const TunnBackdrop({
    required this.palette,
    required this.child,
    super.key,
  });

  final AppPalette palette;
  final Widget child;

  @override
  Widget build(BuildContext context) {
    final brightness = Theme.of(context).brightness;
    return DecoratedBox(
      decoration: BoxDecoration(color: palette.canvasFor(brightness)),
      child: child,
    );
  }
}

class TunnStatusPill extends StatelessWidget {
  const TunnStatusPill({
    required this.label,
    required this.color,
    super.key,
    this.icon,
  });

  final String label;
  final Color color;
  final IconData? icon;

  @override
  Widget build(BuildContext context) {
    return Container(
      padding: EdgeInsets.symmetric(
        horizontal: icon == null ? 9 : 7,
        vertical: 4,
      ),
      decoration: BoxDecoration(
        color: color.withValues(alpha: 0.14),
        borderRadius: BorderRadius.circular(999),
        border: Border.all(color: color.withValues(alpha: 0.35)),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          if (icon != null) ...[
            Icon(icon, size: 12, color: color),
            const SizedBox(width: 5),
          ] else ...[
            Container(
              width: 6,
              height: 6,
              decoration: BoxDecoration(color: color, shape: BoxShape.circle),
            ),
            const SizedBox(width: 6),
          ],
          Text(
            label,
            style: TextStyle(
              color: color,
              fontSize: 11.5,
              fontWeight: FontWeight.w600,
              letterSpacing: 0.3,
            ),
          ),
        ],
      ),
    );
  }
}

class TunnSectionLabel extends StatelessWidget {
  const TunnSectionLabel(this.label, {super.key});

  final String label;

  @override
  Widget build(BuildContext context) {
    final colorScheme = Theme.of(context).colorScheme;
    return Text(
      label.toUpperCase(),
      style: TextStyle(
        color: colorScheme.onSurfaceVariant,
        fontSize: 11,
        fontWeight: FontWeight.w600,
        letterSpacing: 1.2,
      ),
    );
  }
}
