import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';

class EdgeTuckedHandle extends StatelessWidget {
  const EdgeTuckedHandle({
    required this.item,
    required this.count,
    required this.hasComments,
    required this.edge,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final TerminalFloatingItem item;
  final int count;
  final bool hasComments;
  final TerminalFloatingDockEdge edge;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surface = palette
        .panelElevatedFor(brightness)
        .withValues(alpha: 0.92);
    final hairline = palette.hairlineFor(brightness);
    final dotColor = palette.foregroundFor(brightness).withValues(alpha: 0.72);
    final middleDotColor = (count > 1 || hasComments)
        ? palette.accentFor(brightness)
        : dotColor;
    final radius = edge == TerminalFloatingDockEdge.right
        ? const BorderRadius.horizontal(left: Radius.circular(10))
        : const BorderRadius.horizontal(right: Radius.circular(10));

    return Semantics(
      button: true,
      label: 'Expand floating window: ${item.title}',
      child: Tooltip(
        message: item.title,
        triggerMode: TooltipTriggerMode.manual,
        child: Container(
          decoration: BoxDecoration(
            color: surface,
            borderRadius: radius,
            border: Border.all(color: hairline),
            boxShadow: [
              BoxShadow(
                color: Colors.black.withValues(alpha: dark ? 0.36 : 0.14),
                blurRadius: 10,
                offset: const Offset(0, 3),
              ),
            ],
          ),
          alignment: Alignment.center,
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              _HandleDot(color: dotColor),
              const SizedBox(height: 4),
              _HandleDot(color: middleDotColor),
              const SizedBox(height: 4),
              _HandleDot(color: dotColor),
            ],
          ),
        ),
      ),
    );
  }
}

class _HandleDot extends StatelessWidget {
  const _HandleDot({required this.color});

  final Color color;

  @override
  Widget build(BuildContext context) {
    return Container(
      width: 3.5,
      height: 3.5,
      decoration: BoxDecoration(color: color, shape: BoxShape.circle),
    );
  }
}

class DismissZone extends StatelessWidget {
  const DismissZone({
    required this.active,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final bool active;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surface = palette.panelElevatedFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final bg = active
        ? Color.alphaBlend(
            foreground.withValues(alpha: dark ? 0.14 : 0.10),
            surface,
          )
        : surface.withValues(alpha: 0.94);
    final borderColor = active
        ? foreground.withValues(alpha: dark ? 0.34 : 0.28)
        : palette.hairlineFor(brightness);
    final iconColor = active ? foreground : muted;

    return Semantics(
      label: 'Remove floating windows',
      child: AnimatedScale(
        scale: active ? 1.08 : 1.0,
        duration: const Duration(milliseconds: 120),
        curve: Curves.easeOut,
        child: Container(
          width: 48,
          height: 48,
          alignment: Alignment.center,
          decoration: BoxDecoration(
            color: bg,
            shape: BoxShape.circle,
            border: Border.all(color: borderColor),
            boxShadow: [
              BoxShadow(
                color: Colors.black.withValues(alpha: dark ? 0.36 : 0.14),
                blurRadius: 12,
                offset: const Offset(0, 3),
              ),
            ],
          ),
          child: Icon(
            active ? Icons.delete_rounded : Icons.delete_outline_rounded,
            size: 22,
            color: iconColor,
          ),
        ),
      ),
    );
  }
}
