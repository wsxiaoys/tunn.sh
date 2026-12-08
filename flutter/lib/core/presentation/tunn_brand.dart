import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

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
    this.compact = false,
  });

  final String label;
  final Color color;
  final IconData? icon;

  /// Tighter padding, dot, and font size for inline agent rows and banners.
  final bool compact;

  @override
  Widget build(BuildContext context) {
    final dotSize = compact ? 5.5 : 6.0;
    final horizontalPadding = compact
        ? (icon == null ? 8.0 : 6.0)
        : (icon == null ? 9.0 : 7.0);
    final verticalPadding = compact ? 2.5 : 4.0;
    return Container(
      padding: EdgeInsets.symmetric(
        horizontal: horizontalPadding,
        vertical: verticalPadding,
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
            Icon(icon, size: compact ? 11 : 12, color: color),
            const SizedBox(width: 5),
          ] else ...[
            Container(
              width: dotSize,
              height: dotSize,
              decoration: BoxDecoration(color: color, shape: BoxShape.circle),
            ),
            SizedBox(width: compact ? 5 : 6),
          ],
          Text(
            label,
            style: TextStyle(
              color: color,
              fontSize: compact ? 11 : 11.5,
              fontWeight: FontWeight.w600,
              letterSpacing: compact ? 0.2 : 0.3,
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

/// The spacing steps the mobile surfaces share. Layouts pick from these
/// instead of ad-hoc values, so rows, sheets and states keep one rhythm.
abstract final class TunnSpace {
  static const double xs = 4;
  static const double sm = 8;
  static const double md = 12;
  static const double lg = 16;
  static const double xl = 24;
  static const double xxl = 32;
}

/// The corner radii the mobile surfaces share: controls and cards, the small
/// leading-icon wells, launcher icons, and fully rounded pills.
abstract final class TunnRadius {
  static const double well = 8;
  static const double control = 10;
  static const double tile = 14;
  static const double pill = 999;
}

/// The fixed square a [TunnListRow]'s trailing actions each occupy, so every
/// row's trailing column lines up regardless of which actions it carries.
const double tunnRowActionExtent = 40;

/// The minimum height every [TunnListRow] keeps, with or without a subtitle,
/// so stacked rows of different kinds still read as one list.
const double tunnRowMinHeight = 60;

/// The 36pt rounded well that holds a row's leading icon (or a small app
/// icon). Tonal by default; [tint] switches it to the accent's soft fill for a
/// selected row.
class TunnIconWell extends StatelessWidget {
  const TunnIconWell({
    required this.child,
    this.tint,
    this.size = 36,
    super.key,
  });

  /// Convenience for the common case of a single glyph.
  TunnIconWell.icon(
    IconData icon, {
    Color? tint,
    double size = 36,
    Key? key,
  }) : this(
         key: key,
         tint: tint,
         size: size,
         child: _WellGlyph(icon: icon, tint: tint),
       );

  final Widget child;

  /// The accent the well is tinted with, or null for the neutral tonal well.
  final Color? tint;
  final double size;

  @override
  Widget build(BuildContext context) {
    final scheme = Theme.of(context).colorScheme;
    final tint = this.tint;
    return Container(
      width: size,
      height: size,
      alignment: Alignment.center,
      decoration: BoxDecoration(
        color: tint != null
            ? tint.withValues(alpha: 0.14)
            : scheme.onSurface.withValues(alpha: 0.06),
        borderRadius: BorderRadius.circular(TunnRadius.well),
      ),
      child: child,
    );
  }
}

class _WellGlyph extends StatelessWidget {
  const _WellGlyph({required this.icon, this.tint});

  final IconData icon;
  final Color? tint;

  @override
  Widget build(BuildContext context) {
    return Icon(
      icon,
      size: 20,
      color: tint ?? Theme.of(context).colorScheme.onSurfaceVariant,
    );
  }
}

/// The one list-row component the mobile surfaces share (Browser Home's
/// Bookmarks / Nodes / Recent, the Room's Browser entry and node cards): a
/// hairline card holding a leading [TunnIconWell], a title over an optional
/// muted subtitle, and a trailing slot of [tunnRowActionExtent]-square
/// actions. Same height, same paddings, same type everywhere.
class TunnListRow extends StatelessWidget {
  const TunnListRow({
    required this.leading,
    required this.title,
    this.subtitle,
    this.subtitleWidget,
    this.subtitleMaxLines = 1,
    this.trailing = const <Widget>[],
    this.accessory,
    this.onTap,
    this.onLongPress,
    this.titleStyle,
    super.key,
  });

  final Widget leading;
  final String title;
  final String? subtitle;

  /// Rich subtitle widget rendered in place of [subtitle] when provided.
  final Widget? subtitleWidget;
  final int subtitleMaxLines;

  /// The trailing actions, each laid out in its own
  /// [tunnRowActionExtent]-square slot, right-aligned.
  final List<Widget> trailing;

  /// A compact status widget (e.g. a count pill) shown between the text and
  /// the trailing actions, or null.
  final Widget? accessory;

  final VoidCallback? onTap;
  final VoidCallback? onLongPress;

  /// Overrides the title style (e.g. a monospace URL); defaults to the shared
  /// row title.
  final TextStyle? titleStyle;

  /// The shared row title style, so callers that measure or compare titles
  /// stay in step with the row.
  static TextStyle? titleStyleOf(BuildContext context) => Theme.of(
    context,
  ).textTheme.titleSmall?.copyWith(fontSize: 15, fontWeight: FontWeight.w600);

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final subtitle = this.subtitle;
    final subtitleWidget = this.subtitleWidget;
    return Card(
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onTap,
        onLongPress: onLongPress,
        child: ConstrainedBox(
          constraints: const BoxConstraints(minHeight: tunnRowMinHeight),
          child: Padding(
            padding: EdgeInsets.fromLTRB(
              TunnSpace.md,
              TunnSpace.sm,
              trailing.isEmpty ? TunnSpace.lg : TunnSpace.xs,
              TunnSpace.sm,
            ),
            child: Row(
              children: [
                leading,
                const SizedBox(width: TunnSpace.md),
                Expanded(
                  child: Column(
                    mainAxisSize: MainAxisSize.min,
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Text(
                        title,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: titleStyle ?? titleStyleOf(context),
                      ),
                      if (subtitleWidget != null) ...[
                        const SizedBox(height: 3),
                        subtitleWidget,
                      ] else if (subtitle != null && subtitle.isNotEmpty) ...[
                        const SizedBox(height: 2),
                        Text(
                          subtitle,
                          maxLines: subtitleMaxLines,
                          overflow: TextOverflow.ellipsis,
                          style: theme.textTheme.bodySmall?.copyWith(
                            color: scheme.onSurfaceVariant,
                          ),
                        ),
                      ],
                    ],
                  ),
                ),
                if (accessory != null) ...[
                  const SizedBox(width: TunnSpace.sm),
                  accessory!,
                ],
                if (trailing.isNotEmpty) ...[
                  const SizedBox(width: TunnSpace.xs),
                  for (final action in trailing)
                    SizedBox.square(
                      dimension: tunnRowActionExtent,
                      child: Center(child: action),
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

/// A trailing row action: a muted icon button that fills its
/// [tunnRowActionExtent] slot exactly, so its tap target and glyph land in the
/// shared trailing column.
class TunnRowAction extends StatelessWidget {
  const TunnRowAction({
    required this.icon,
    required this.tooltip,
    required this.onPressed,
    this.color,
    super.key,
  });

  final IconData icon;
  final String tooltip;
  final VoidCallback? onPressed;

  /// The glyph colour; defaults to the muted foreground.
  final Color? color;

  @override
  Widget build(BuildContext context) {
    return IconButton(
      tooltip: tooltip,
      icon: Icon(
        icon,
        size: 20,
        color: color ?? Theme.of(context).colorScheme.onSurfaceVariant,
      ),
      onPressed: onPressed,
      style: IconButton.styleFrom(
        fixedSize: const Size.square(tunnRowActionExtent),
        minimumSize: const Size.square(tunnRowActionExtent),
        padding: EdgeInsets.zero,
        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
      ),
    );
  }
}

/// The section header pattern: the shared [TunnSectionLabel]-style caption on
/// the left and an optional compact, muted action on the right, at one fixed
/// height so sections with and without an action space identically.
class TunnSectionHeader extends StatelessWidget {
  const TunnSectionHeader({
    required this.label,
    this.action,
    super.key,
  });

  final Widget label;

  /// A compact trailing action (e.g. `Clear`), or null.
  final Widget? action;

  @override
  Widget build(BuildContext context) {
    return SizedBox(
      height: 24,
      child: Row(
        children: [
          Expanded(child: label),
          ?action,
        ],
      ),
    );
  }
}
