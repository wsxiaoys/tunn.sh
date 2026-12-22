import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// Custom-painted `sidebar.left` glyph matching the iPadOS SF
/// Symbol: a rounded rectangle with a 1.5px stroke and a vertical divider a
/// third of the way in from the left edge.
class SidebarLeftIcon extends StatelessWidget {
  const SidebarLeftIcon({required this.color, this.size = 18, super.key});

  final Color color;
  final double size;

  @override
  Widget build(BuildContext context) {
    return SizedBox.square(
      dimension: size,
      child: CustomPaint(painter: _SidebarLeftPainter(color)),
    );
  }
}

class _SidebarLeftPainter extends CustomPainter {
  _SidebarLeftPainter(this.color);

  final Color color;

  static const double _stroke = 1.5;

  @override
  void paint(Canvas canvas, Size size) {
    // The SF Symbol is wider than tall (~20x16), centered in a square box.
    final width = size.width * 0.92;
    final height = size.height * 0.76;
    final outer = Rect.fromCenter(
      center: size.center(Offset.zero),
      width: width - _stroke,
      height: height - _stroke,
    );
    final pen = Paint()
      ..color = color
      ..style = PaintingStyle.stroke
      ..strokeWidth = _stroke
      ..strokeCap = StrokeCap.round
      ..isAntiAlias = true;
    canvas.drawRRect(
      RRect.fromRectAndRadius(outer, Radius.circular(size.width * 0.2)),
      pen,
    );
    final dividerX = outer.left + outer.width / 3;
    canvas.drawLine(
      Offset(dividerX, outer.top),
      Offset(dividerX, outer.bottom),
      pen,
    );
  }

  @override
  bool shouldRepaint(_SidebarLeftPainter oldDelegate) =>
      oldDelegate.color != color;
}

/// The wide-layout sidebar show/hide button drawn with [SidebarLeftIcon].
///
/// Rendered on the right of the sidebar's brand row while the sidebar is
/// expanded, and at the leading edge of the main pane while it is collapsed.
/// The unread Inbox count is shown by the sibling Inbox toolbar button.
class WideSidebarToggleButton extends StatelessWidget {
  const WideSidebarToggleButton({
    required this.sidebarVisible,
    required this.palette,
    required this.brightness,
    required this.onPressed,
    this.dimension = 36,
    super.key,
  });

  final bool sidebarVisible;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onPressed;

  /// Square button size; the glyph stays 18px.
  final double dimension;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    return IconButton(
      tooltip: sidebarVisible ? 'Hide sidebar' : 'Show sidebar',
      onPressed: onPressed,
      style: IconButton.styleFrom(
        minimumSize: Size.square(dimension),
        fixedSize: Size.square(dimension),
        padding: EdgeInsets.zero,
        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
        shape: RoundedRectangleBorder(borderRadius: BorderRadius.circular(8)),
        hoverColor: foreground.withValues(alpha: 0.07),
      ),
      icon: SidebarLeftIcon(color: sidebarVisible ? muted : foreground),
    );
  }
}
