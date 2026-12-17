import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_card_strip.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock_chrome.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';

export 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_pip_previews.dart'
    show terminalFloatingItemIcon;
export 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_switcher_sheet.dart'
    show showTerminalFloatingSwitcher;

/// WeChat-style 2-state floating window ("浮窗") overlay mounted inside the
/// live terminal viewport `Stack`:
///
/// 1. **Expanded PiP mini-preview card strip** (`!tucked`): renders each
///    floated file as its own side-by-side miniature preview card with a
///    1-tap `×` close button, 1-tap direct restore, drag-to-tuck into the
///    screen edge, and drag-to-dismiss-all at bottom-center.
/// 2. **Slim edge-tucked handle** (`tucked`): a flush `⋮` pill parked on the
///    left or right edge that stays out of the way until tapped or pulled
///    inward to expand back to the PiP card strip.
class TerminalFloatingDock extends StatefulWidget {
  const TerminalFloatingDock({
    required this.items,
    required this.edge,
    required this.verticalFraction,
    required this.tucked,
    required this.avoidBottomRightButton,
    required this.palette,
    required this.brightness,
    required this.onDockPositionChanged,
    required this.onTuckedChanged,
    required this.onRestoreItem,
    required this.onOpenSwitcher,
    required this.onDismissItem,
    required this.onDismissAll,
    super.key,
  });

  static const Key bubbleKey = Key('terminal_floating_bubble');
  static const Key cardKey = terminalFloatingCardKey;
  static const Key cardCloseKey = terminalFloatingCardCloseKey;
  static const Key edgeHandleKey = Key('terminal_floating_edge_handle');
  static const Key dismissZoneKey = Key('terminal_floating_dismiss_zone');

  static Key cardKeyFor(String itemId) => terminalFloatingCardKeyFor(itemId);

  static Key cardCloseKeyFor(String itemId) =>
      terminalFloatingCardCloseKeyFor(itemId);

  static Key cardCommentBadgeKeyFor(String itemId) =>
      terminalFloatingCardCommentBadgeKeyFor(itemId);

  static const double cardWidth = terminalFloatingCardWidth;
  static const double cardHeight = terminalFloatingCardHeight;
  static const double cardGap = terminalFloatingCardGap;
  static const double cardEdgeInset = 10.0;
  static const double handleWidth = 20.0;
  static const double handleHeight = 60.0;
  static const double topMargin = 12;
  static const double defaultBottomMargin = 12;
  static const double scrollButtonBottomClearance =
      12 + TerminalScrollToBottomButton.size + 12;

  static const Duration _snapDuration = Duration(milliseconds: 220);

  final List<TerminalFloatingItem> items;
  final TerminalFloatingDockEdge edge;
  final double verticalFraction;
  final bool tucked;
  final bool avoidBottomRightButton;
  final AppPalette palette;
  final Brightness brightness;
  final void Function(TerminalFloatingDockEdge edge, double verticalFraction)
  onDockPositionChanged;
  final ValueChanged<bool> onTuckedChanged;
  final ValueChanged<TerminalFloatingItem> onRestoreItem;
  final VoidCallback onOpenSwitcher;
  final ValueChanged<TerminalFloatingItem> onDismissItem;
  final VoidCallback onDismissAll;

  @override
  State<TerminalFloatingDock> createState() => _TerminalFloatingDockState();
}

class _TerminalFloatingDockState extends State<TerminalFloatingDock> {
  bool _dragging = false;
  Offset? _dragOffset;
  bool _overDismiss = false;

  double _bottomMarginFor(TerminalFloatingDockEdge edge) {
    if (edge == TerminalFloatingDockEdge.right &&
        widget.avoidBottomRightButton) {
      return TerminalFloatingDock.scrollButtonBottomClearance;
    }
    return TerminalFloatingDock.defaultBottomMargin;
  }

  Rect _dismissHitRect(Size viewport) {
    const width = 156.0;
    const height = 72.0;
    final left = (viewport.width - width) / 2;
    final top = math.max(0.0, viewport.height - height - 8);
    return Rect.fromLTWH(left, top, width, height);
  }

  bool _isOverDismissZone(
    Offset itemTopLeft,
    Size viewport,
    double width,
    double height,
  ) {
    final center = Offset(
      itemTopLeft.dx + width / 2,
      itemTopLeft.dy + height / 2,
    );
    return _dismissHitRect(viewport).contains(center);
  }

  double _baseTrackSpan(Size viewport, double itemHeight) {
    return math.max(
      0.0,
      viewport.height -
          TerminalFloatingDock.topMargin -
          TerminalFloatingDock.defaultBottomMargin -
          itemHeight,
    );
  }

  double _fractionForTop({
    required double top,
    required Size viewport,
    required double itemHeight,
  }) {
    final trackSpan = _baseTrackSpan(viewport, itemHeight);
    if (trackSpan <= 0) {
      return 0.0;
    }
    return ((top - TerminalFloatingDock.topMargin) / trackSpan).clamp(0.0, 1.0);
  }

  void _handlePanStart(Offset initialOffset) {
    setState(() {
      _dragging = true;
      _dragOffset = initialOffset;
      _overDismiss = false;
    });
  }

  void _handlePanUpdate(
    DragUpdateDetails details,
    Size viewport,
    double activeWidth,
    double activeHeight,
  ) {
    final current = _dragOffset;
    if (current == null) {
      return;
    }
    final maxTop = math.max(0.0, viewport.height - activeHeight);
    if (widget.tucked) {
      final maxLeft = math.max(0.0, viewport.width - activeWidth);
      final next = Offset(
        (current.dx + details.delta.dx).clamp(0.0, maxLeft),
        (current.dy + details.delta.dy).clamp(0.0, maxTop),
      );
      setState(() {
        _dragOffset = next;
        _overDismiss = false;
      });
      return;
    }

    const overscroll = TerminalFloatingDock.cardWidth * 0.45;
    const minLeft = -overscroll;
    final maxLeft = math.max(0.0, viewport.width - activeWidth) + overscroll;
    final next = Offset(
      (current.dx + details.delta.dx).clamp(minLeft, maxLeft),
      (current.dy + details.delta.dy).clamp(0.0, maxTop),
    );
    final overDismiss = _isOverDismissZone(
      next,
      viewport,
      activeWidth,
      activeHeight,
    );
    setState(() {
      _dragOffset = next;
      _overDismiss = overDismiss;
    });
  }

  void _handlePanEnd(
    DragEndDetails details,
    Size viewport,
    double activeWidth,
    double activeHeight,
  ) {
    final current = _dragOffset;
    final overDismiss = _overDismiss;
    final wasTucked = widget.tucked;
    setState(() {
      _dragging = false;
      _dragOffset = null;
      _overDismiss = false;
    });
    if (current == null) {
      return;
    }

    final vx = details.velocity.pixelsPerSecond.dx;
    final centerX = current.dx + activeWidth / 2;

    if (wasTucked) {
      final crossedMidpoint = widget.edge == TerminalFloatingDockEdge.right
          ? centerX < viewport.width / 2
          : centerX >= viewport.width / 2;
      final inwardDistance = widget.edge == TerminalFloatingDockEdge.right
          ? (viewport.width - activeWidth) - current.dx
          : current.dx;
      final inwardVelocity = widget.edge == TerminalFloatingDockEdge.right
          ? -vx
          : vx;

      if (!crossedMidpoint && (inwardDistance > 36.0 || inwardVelocity > 300)) {
        final nextFraction = _fractionForTop(
          top: current.dy,
          viewport: viewport,
          itemHeight: activeHeight,
        );
        widget.onDockPositionChanged(widget.edge, nextFraction);
        unawaited(HapticFeedback.selectionClick());
        widget.onTuckedChanged(false);
        return;
      }

      final nextEdge = centerX < viewport.width / 2
          ? TerminalFloatingDockEdge.left
          : TerminalFloatingDockEdge.right;
      final nextFraction = _fractionForTop(
        top: current.dy,
        viewport: viewport,
        itemHeight: activeHeight,
      );
      widget.onDockPositionChanged(nextEdge, nextFraction);
      return;
    }

    if (overDismiss) {
      unawaited(HapticFeedback.mediumImpact());
      widget.onDismissAll();
      return;
    }

    final onRightHalf = centerX >= viewport.width / 2;
    final flickRight = onRightHalf && vx > 350;
    final flickLeft = !onRightHalf && vx < -350;
    final pastRightEdge =
        current.dx >
        viewport.width - activeWidth + TerminalFloatingDock.cardWidth * 0.28;
    final pastLeftEdge = current.dx < -TerminalFloatingDock.cardWidth * 0.28;

    if (flickRight || pastRightEdge || flickLeft || pastLeftEdge) {
      final nextEdge = (flickRight || pastRightEdge)
          ? TerminalFloatingDockEdge.right
          : TerminalFloatingDockEdge.left;
      final nextFraction = _fractionForTop(
        top: current.dy,
        viewport: viewport,
        itemHeight: activeHeight,
      );
      widget.onDockPositionChanged(nextEdge, nextFraction);
      unawaited(HapticFeedback.selectionClick());
      widget.onTuckedChanged(true);
      return;
    }

    final nextEdge = centerX < viewport.width / 2
        ? TerminalFloatingDockEdge.left
        : TerminalFloatingDockEdge.right;
    final nextFraction = _fractionForTop(
      top: current.dy,
      viewport: viewport,
      itemHeight: activeHeight,
    );
    widget.onDockPositionChanged(nextEdge, nextFraction);
  }

  void _handlePanCancel() {
    if (!_dragging && _dragOffset == null && !_overDismiss) {
      return;
    }
    setState(() {
      _dragging = false;
      _dragOffset = null;
      _overDismiss = false;
    });
  }

  @override
  void didUpdateWidget(covariant TerminalFloatingDock oldWidget) {
    super.didUpdateWidget(oldWidget);
    if ((widget.items.isEmpty || oldWidget.tucked != widget.tucked) &&
        (_dragging || _dragOffset != null || _overDismiss)) {
      _dragging = false;
      _dragOffset = null;
      _overDismiss = false;
    }
  }

  @override
  Widget build(BuildContext context) {
    if (widget.items.isEmpty) {
      return const SizedBox.shrink();
    }
    final palette = widget.palette;
    final brightness = widget.brightness;
    final primary = widget.items.first;
    final count = widget.items.length;

    return LayoutBuilder(
      builder: (context, constraints) {
        final viewport = Size(constraints.maxWidth, constraints.maxHeight);
        final bottomMargin = _bottomMarginFor(widget.edge);
        final naturalWidth =
            count * TerminalFloatingDock.cardWidth +
            (count - 1) * TerminalFloatingDock.cardGap;
        final maxRowWidth = math.max(
          TerminalFloatingDock.cardWidth,
          viewport.width - TerminalFloatingDock.cardEdgeInset * 2,
        );
        final rowWidth = math.min(naturalWidth, maxRowWidth);
        final scrollable = naturalWidth > maxRowWidth;
        final effectiveCardHeight = math.min(
          TerminalFloatingDock.cardHeight,
          math.max(
            72.0,
            viewport.height - TerminalFloatingDock.topMargin - bottomMargin,
          ),
        );
        final activeWidth = widget.tucked
            ? TerminalFloatingDock.handleWidth
            : rowWidth;
        final activeHeight = widget.tucked
            ? TerminalFloatingDock.handleHeight
            : effectiveCardHeight;

        final baseTrackSpan = _baseTrackSpan(viewport, activeHeight);
        final maxDockedTop = math.max(
          TerminalFloatingDock.topMargin,
          viewport.height - bottomMargin - activeHeight,
        );
        final double dockedLeft;
        if (widget.tucked) {
          dockedLeft = widget.edge == TerminalFloatingDockEdge.left
              ? 0.0
              : math.max(0.0, viewport.width - activeWidth);
        } else {
          dockedLeft = widget.edge == TerminalFloatingDockEdge.left
              ? TerminalFloatingDock.cardEdgeInset
              : math.max(
                  TerminalFloatingDock.cardEdgeInset,
                  viewport.width -
                      TerminalFloatingDock.cardEdgeInset -
                      rowWidth,
                );
        }
        final desiredTop =
            TerminalFloatingDock.topMargin +
            widget.verticalFraction.clamp(0.0, 1.0) * baseTrackSpan;
        final dockedTop = math.min(desiredTop, maxDockedTop);

        final effectiveLeft = _dragging && _dragOffset != null
            ? _dragOffset!.dx
            : dockedLeft;
        final effectiveTop = _dragging && _dragOffset != null
            ? _dragOffset!.dy
            : dockedTop;
        final showDismissZone = _dragging && !widget.tucked;

        return Stack(
          children: [
            Positioned(
              left: 0,
              right: 0,
              bottom: 16,
              child: IgnorePointer(
                ignoring: !showDismissZone,
                child: AnimatedOpacity(
                  opacity: showDismissZone ? 1 : 0,
                  duration: const Duration(milliseconds: 140),
                  curve: Curves.easeOut,
                  child: Center(
                    child: DismissZone(
                      key: TerminalFloatingDock.dismissZoneKey,
                      active: _overDismiss,
                      palette: palette,
                      brightness: brightness,
                    ),
                  ),
                ),
              ),
            ),
            AnimatedPositioned(
              duration: _dragging
                  ? Duration.zero
                  : TerminalFloatingDock._snapDuration,
              curve: Curves.easeOutCubic,
              left: effectiveLeft,
              top: effectiveTop,
              width: activeWidth,
              height: activeHeight,
              child: TapRegion(
                enabled: !widget.tucked,
                onTapOutside: (_) {
                  if (!_dragging) {
                    widget.onTuckedChanged(true);
                  }
                },
                child: GestureDetector(
                  key: TerminalFloatingDock.bubbleKey,
                  behavior: HitTestBehavior.opaque,
                  onTap: widget.tucked
                      ? () => widget.onTuckedChanged(false)
                      : null,
                  onLongPress: widget.onOpenSwitcher,
                  onPanStart: (_) =>
                      _handlePanStart(Offset(dockedLeft, dockedTop)),
                  onPanUpdate: (details) => _handlePanUpdate(
                    details,
                    viewport,
                    activeWidth,
                    activeHeight,
                  ),
                  onPanEnd: (details) => _handlePanEnd(
                    details,
                    viewport,
                    activeWidth,
                    activeHeight,
                  ),
                  onPanCancel: _handlePanCancel,
                  child: widget.tucked
                      ? EdgeTuckedHandle(
                          key: TerminalFloatingDock.edgeHandleKey,
                          item: primary,
                          count: count,
                          hasComments: widget.items.any(
                            (item) => item.commentCount > 0,
                          ),
                          edge: widget.edge,
                          palette: palette,
                          brightness: brightness,
                        )
                      : FloatingCardStrip(
                          items: widget.items,
                          rowWidth: rowWidth,
                          cardHeight: effectiveCardHeight,
                          scrollable: scrollable,
                          edge: widget.edge,
                          palette: palette,
                          brightness: brightness,
                          onRestoreItem: widget.onRestoreItem,
                          onDismissItem: widget.onDismissItem,
                          onTuckByOverscroll: () {
                            unawaited(HapticFeedback.selectionClick());
                            widget.onTuckedChanged(true);
                          },
                        ),
                ),
              ),
            ),
          ],
        );
      },
    );
  }
}
