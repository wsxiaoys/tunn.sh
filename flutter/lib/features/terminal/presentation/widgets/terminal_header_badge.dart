import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// The visual pill shared by the terminal header's badges (the route badge and
/// the iPad current-tab badge), so they sit on the title row with one height,
/// radius, label style, padding and fill/border rule instead of each drawing
/// its own differently-sized box.
///
/// A [tint] draws the tinted variant (route kinds, Resuming, a blocked tab);
/// null draws the neutral variant (a plain current tab).
class TerminalHeaderBadge extends StatelessWidget {
  const TerminalHeaderBadge({
    required this.palette,
    required this.brightness,
    required this.child,
    this.tint,
    this.padding = const EdgeInsets.symmetric(horizontal: horizontalPadding),
    super.key,
  });

  /// The pill's visual height; centered in the 48px title row.
  static const double height = 28;

  /// The tap target height for a tappable badge; the pill is centered in it.
  static const double minTapHeight = 44;

  static const double radius = 8;
  static const double horizontalPadding = 9;

  /// Space between the header title and the first badge.
  static const double titleGap = 10;

  /// Space between two adjacent badges.
  static const double gap = 8;

  /// The label style both badges use; the title (15px, w800) stays primary.
  static TextStyle labelStyle(Color color) => TextStyle(
    color: color,
    fontSize: 12,
    fontWeight: FontWeight.w600,
    letterSpacing: -0.1,
    height: 1.2,
    fontFeatures: const [FontFeature.tabularFigures()],
  );

  final AppPalette palette;
  final Brightness brightness;
  final Color? tint;
  final EdgeInsetsGeometry padding;
  final Widget child;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final tint = this.tint;
    final fill = tint != null
        ? tint.withValues(alpha: dark ? 0.14 : 0.10)
        : palette
              .foregroundFor(brightness)
              .withValues(alpha: dark ? 0.07 : 0.05);
    final border = tint != null
        ? tint.withValues(alpha: 0.35)
        : palette.hairlineFor(brightness);
    return SizedBox(
      height: height,
      child: DecoratedBox(
        decoration: BoxDecoration(
          color: fill,
          borderRadius: BorderRadius.circular(radius),
          border: Border.all(color: border),
        ),
        child: Padding(
          padding: padding,
          child: Center(widthFactor: 1, child: child),
        ),
      ),
    );
  }
}
