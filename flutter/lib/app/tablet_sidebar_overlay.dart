import 'package:flutter/material.dart';

/// Left-side slide-over sidebar used by the tablet compact-width workspace
/// (`tabletOverlay`) while a terminal is visible. It floats above the embedded
/// terminal without changing the terminal's size.
class TabletSidebarOverlay extends StatelessWidget {
  const TabletSidebarOverlay({
    required this.open,
    required this.width,
    required this.onClose,
    required this.child,
    super.key,
  });

  final bool open;
  final double width;
  final VoidCallback onClose;
  final Widget child;

  @override
  Widget build(BuildContext context) {
    if (!open) {
      return const SizedBox.shrink();
    }
    return Stack(
      fit: StackFit.expand,
      children: [
        Positioned.fill(
          child: Semantics(
            label: 'Close sidebar',
            button: true,
            child: GestureDetector(
              key: const ValueKey('tablet-sidebar-scrim'),
              behavior: HitTestBehavior.opaque,
              onTap: onClose,
              child: ColoredBox(color: Colors.black.withValues(alpha: 0.28)),
            ),
          ),
        ),
        Align(
          alignment: Alignment.centerLeft,
          child: BlockSemantics(
            child: TweenAnimationBuilder<double>(
              tween: Tween<double>(begin: 0, end: 1),
              duration: const Duration(milliseconds: 220),
              curve: Curves.easeOutCubic,
              builder: (context, value, panel) {
                return Transform.translate(
                  offset: Offset(-width * (1 - value), 0),
                  child: panel,
                );
              },
              child: SizedBox(
                key: const ValueKey('tablet-sidebar-overlay'),
                width: width,
                height: double.infinity,
                child: DecoratedBox(
                  decoration: BoxDecoration(
                    boxShadow: [
                      BoxShadow(
                        color: Colors.black.withValues(alpha: 0.24),
                        blurRadius: 24,
                        offset: const Offset(4, 0),
                      ),
                    ],
                  ),
                  child: child,
                ),
              ),
            ),
          ),
        ),
      ],
    );
  }
}


/// Thin left-edge swipe zone that reveals the tablet sidebar overlay when the
/// terminal is embedded in `tabletOverlay`. Uses a horizontal drag threshold so
/// stray taps still reach the terminal underneath.
class TabletSidebarEdgeSwipe extends StatefulWidget {
  const TabletSidebarEdgeSwipe({required this.onOpen, super.key});

  final VoidCallback onOpen;

  @override
  State<TabletSidebarEdgeSwipe> createState() => _TabletSidebarEdgeSwipeState();
}

class _TabletSidebarEdgeSwipeState extends State<TabletSidebarEdgeSwipe> {
  double? _startX;

  void _handleDown(PointerDownEvent event) {
    _startX = event.position.dx;
  }

  void _handleMove(PointerMoveEvent event) {
    final startX = _startX;
    if (startX == null) return;
    if (event.position.dx - startX > 24) {
      _startX = null;
      widget.onOpen();
    }
  }

  void _handleEnd(PointerEvent event) {
    _startX = null;
  }

  @override
  Widget build(BuildContext context) {
    return Listener(
      key: const ValueKey('tablet-sidebar-edge-swipe'),
      behavior: HitTestBehavior.translucent,
      onPointerDown: _handleDown,
      onPointerMove: _handleMove,
      onPointerUp: _handleEnd,
      onPointerCancel: _handleEnd,
      child: const SizedBox.expand(),
    );
  }
}
