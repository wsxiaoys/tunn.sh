import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_floating_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';

/// Returns the icon representing [item]'s kind (Dev Preview, git diff, image,
/// markdown document, or code/text).
IconData terminalFloatingItemIcon(TerminalFloatingItem item) {
  if (item.isDevPreview) {
    return Icons.language_rounded;
  }
  if (item.isDiff) {
    return Icons.difference_rounded;
  }
  return switch (terminalFileKind(item.title)) {
    TerminalFileKind.image => Icons.image_outlined,
    TerminalFileKind.video => Icons.movie_outlined,
    TerminalFileKind.markdown => Icons.description_outlined,
    TerminalFileKind.text => Icons.code_rounded,
  };
}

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
  static const Key cardKey = Key('terminal_floating_card');
  static const Key cardCloseKey = Key('terminal_floating_card_close');
  static const Key edgeHandleKey = Key('terminal_floating_edge_handle');
  static const Key dismissZoneKey = Key('terminal_floating_dismiss_zone');

  static Key cardKeyFor(String itemId) =>
      ValueKey('terminal_floating_card_$itemId');

  static Key cardCloseKeyFor(String itemId) =>
      ValueKey('terminal_floating_card_close_$itemId');

  static Key cardCommentBadgeKeyFor(String itemId) =>
      ValueKey('terminal_floating_card_comment_badge_$itemId');

  static const double cardWidth = 104.0;
  static const double cardHeight = 142.0;
  static const double cardGap = 8.0;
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
        HapticFeedback.selectionClick();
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
      HapticFeedback.mediumImpact();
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
      HapticFeedback.selectionClick();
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
                    child: _DismissZone(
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
                      ? _EdgeTuckedHandle(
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
                      : _FloatingCardStrip(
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
                            HapticFeedback.selectionClick();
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

class _FloatingCardStrip extends StatefulWidget {
  const _FloatingCardStrip({
    required this.items,
    required this.rowWidth,
    required this.cardHeight,
    required this.scrollable,
    required this.edge,
    required this.palette,
    required this.brightness,
    required this.onRestoreItem,
    required this.onDismissItem,
    required this.onTuckByOverscroll,
  });

  final List<TerminalFloatingItem> items;
  final double rowWidth;
  final double cardHeight;
  final bool scrollable;
  final TerminalFloatingDockEdge edge;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<TerminalFloatingItem> onRestoreItem;
  final ValueChanged<TerminalFloatingItem> onDismissItem;
  final VoidCallback onTuckByOverscroll;

  @override
  State<_FloatingCardStrip> createState() => _FloatingCardStripState();
}

class _FloatingCardStripState extends State<_FloatingCardStrip> {
  static const double _overscrollTuckThreshold = 28.0;

  double _overscrollAccumulator = 0;
  bool _tuckedThisGesture = false;

  bool _handleScrollNotification(ScrollNotification notification) {
    if (notification is ScrollStartNotification ||
        notification is ScrollEndNotification) {
      _overscrollAccumulator = 0;
      _tuckedThisGesture = false;
      return false;
    }
    if (_tuckedThisGesture) {
      return false;
    }
    if (notification is OverscrollNotification &&
        notification.dragDetails != null) {
      final outwardPull = widget.edge == TerminalFloatingDockEdge.right
          ? -notification.overscroll
          : notification.overscroll;
      if (outwardPull > 0) {
        _overscrollAccumulator += outwardPull;
        if (_overscrollAccumulator >= _overscrollTuckThreshold) {
          _tuckedThisGesture = true;
          widget.onTuckByOverscroll();
        }
      } else {
        _overscrollAccumulator = 0;
      }
      return false;
    }
    if (notification is ScrollUpdateNotification &&
        notification.dragDetails != null) {
      final metrics = notification.metrics;
      final bouncedOutward = widget.edge == TerminalFloatingDockEdge.right
          ? metrics.pixels <= metrics.minScrollExtent - _overscrollTuckThreshold
          : metrics.pixels >=
                metrics.maxScrollExtent + _overscrollTuckThreshold;
      if (bouncedOutward) {
        _tuckedThisGesture = true;
        widget.onTuckByOverscroll();
      }
    }
    return false;
  }

  @override
  Widget build(BuildContext context) {
    final row = Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        for (var i = 0; i < widget.items.length; i++) ...[
          if (i > 0) const SizedBox(width: TerminalFloatingDock.cardGap),
          KeyedSubtree(
            key: TerminalFloatingDock.cardKeyFor(widget.items[i].id),
            child: SizedBox(
              width: TerminalFloatingDock.cardWidth,
              height: widget.cardHeight,
              child: _FloatingPipCard(
                key: i == 0 ? TerminalFloatingDock.cardKey : null,
                item: widget.items[i],
                isPrimary: i == 0,
                palette: widget.palette,
                brightness: widget.brightness,
                onTap: () => widget.onRestoreItem(widget.items[i]),
                onClose: () => widget.onDismissItem(widget.items[i]),
              ),
            ),
          ),
        ],
      ],
    );

    final strip = widget.scrollable
        ? NotificationListener<ScrollNotification>(
            onNotification: _handleScrollNotification,
            child: SingleChildScrollView(
              scrollDirection: Axis.horizontal,
              child: row,
            ),
          )
        : row;

    return ClipRRect(
      borderRadius: BorderRadius.circular(14),
      child: OverflowBox(
        alignment: widget.edge == TerminalFloatingDockEdge.right
            ? Alignment.topRight
            : Alignment.topLeft,
        minWidth: widget.rowWidth,
        maxWidth: widget.rowWidth,
        minHeight: widget.cardHeight,
        maxHeight: widget.cardHeight,
        child: strip,
      ),
    );
  }
}

class _FloatingPipCard extends StatelessWidget {
  const _FloatingPipCard({
    required this.item,
    required this.isPrimary,
    required this.palette,
    required this.brightness,
    required this.onTap,
    required this.onClose,
    super.key,
  });

  final TerminalFloatingItem item;
  final bool isPrimary;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onTap;
  final VoidCallback onClose;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surface = palette.panelElevatedFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final foreground = palette.foregroundFor(brightness);

    return Semantics(
      button: true,
      label: 'Restore ${item.title}',
      child: GestureDetector(
        behavior: HitTestBehavior.opaque,
        onTap: onTap,
        child: Container(
          decoration: BoxDecoration(
            color: surface,
            borderRadius: BorderRadius.circular(14),
            border: Border.all(color: hairline),
            boxShadow: [
              BoxShadow(
                color: Colors.black.withValues(alpha: dark ? 0.42 : 0.18),
                blurRadius: 14,
                offset: const Offset(0, 4),
              ),
            ],
          ),
          child: ClipRRect(
            borderRadius: BorderRadius.circular(13),
            child: LayoutBuilder(
              builder: (context, constraints) {
                // Keep the card's interior laid out at full card width during
                // AnimatedPositioned expand/collapse transitions from the 20px
                // slim edge handle so intermediate frames never overflow.
                final innerWidth = math.max(
                  constraints.maxWidth,
                  TerminalFloatingDock.cardWidth - 2,
                );
                final innerHeight = math.max(constraints.maxHeight, 70.0);
                return OverflowBox(
                  alignment: Alignment.topLeft,
                  minWidth: innerWidth,
                  maxWidth: innerWidth,
                  minHeight: innerHeight,
                  maxHeight: innerHeight,
                  child: Stack(
                    fit: StackFit.expand,
                    children: [
                      _PipPreviewBody(
                        item: item,
                        palette: palette,
                        brightness: brightness,
                      ),
                      Positioned(
                        left: 0,
                        right: 0,
                        bottom: 0,
                        child: Container(
                          padding: const EdgeInsets.fromLTRB(6, 10, 6, 5),
                          decoration: BoxDecoration(
                            gradient: LinearGradient(
                              begin: Alignment.topCenter,
                              end: Alignment.bottomCenter,
                              colors: [
                                surface.withValues(alpha: 0.0),
                                surface.withValues(alpha: 0.92),
                                surface,
                              ],
                              stops: const [0.0, 0.35, 1.0],
                            ),
                          ),
                          child: Text(
                            item.title,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TextStyle(
                              color: foreground,
                              fontSize: 10,
                              fontWeight: FontWeight.w600,
                              height: 1.15,
                            ),
                          ),
                        ),
                      ),
                      Positioned(
                        top: 5,
                        left: 5,
                        child: Semantics(
                          button: true,
                          label: 'Close floating window',
                          child: Tooltip(
                            message: 'Close',
                            child: GestureDetector(
                              key: TerminalFloatingDock.cardCloseKeyFor(
                                item.id,
                              ),
                              behavior: HitTestBehavior.opaque,
                              onTap: onClose,
                              child: Container(
                                key: isPrimary
                                    ? TerminalFloatingDock.cardCloseKey
                                    : null,
                                width: 22,
                                height: 22,
                                decoration: BoxDecoration(
                                  color: Colors.black.withValues(alpha: 0.52),
                                  shape: BoxShape.circle,
                                ),
                                alignment: Alignment.center,
                                child: const Icon(
                                  Icons.close_rounded,
                                  size: 13,
                                  color: Colors.white,
                                ),
                              ),
                            ),
                          ),
                        ),
                      ),
                      if (item.isDevPreview && item.hmrConnected)
                        Positioned(
                          top: 7,
                          right: 7,
                          child: Container(
                            width: 8,
                            height: 8,
                            decoration: BoxDecoration(
                              color: palette.success,
                              shape: BoxShape.circle,
                              border: Border.all(color: surface, width: 1.5),
                            ),
                          ),
                        ),
                      if (item.isDiff)
                        Positioned(
                          top: 6,
                          right: 6,
                          child: _DiffKindBadge(
                            staged: item.diffStaged,
                            palette: palette,
                            brightness: brightness,
                          ),
                        ),
                      if (item.commentCount > 0)
                        Positioned(
                          bottom: 24,
                          right: 5,
                          child: _FloatingCommentCountBadge(
                            key: TerminalFloatingDock.cardCommentBadgeKeyFor(
                              item.id,
                            ),
                            count: item.commentCount,
                            palette: palette,
                            brightness: brightness,
                          ),
                        ),
                    ],
                  ),
                );
              },
            ),
          ),
        ),
      ),
    );
  }
}

class _PipPreviewBody extends StatelessWidget {
  const _PipPreviewBody({
    required this.item,
    required this.palette,
    required this.brightness,
  });

  final TerminalFloatingItem item;
  final AppPalette palette;
  final Brightness brightness;

  Widget _placeholder(IconData icon) {
    return Center(
      child: Icon(
        icon,
        size: 28,
        color: palette.accentFor(brightness).withValues(alpha: 0.55),
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);

    final imageBytes = item.cachedImageBytes;
    if (imageBytes != null) {
      return Image.memory(
        imageBytes,
        fit: BoxFit.cover,
        width: double.infinity,
        height: double.infinity,
        errorBuilder: (_, _, _) => _placeholder(Icons.image_outlined),
      );
    }

    if (item.isDevPreview) {
      return _DevPreviewPipThumbnail(
        item: item,
        palette: palette,
        brightness: brightness,
      );
    }

    if (item.isDiff) {
      return _DiffPipThumbnail(
        item: item,
        palette: palette,
        brightness: brightness,
      );
    }

    if (item.cachedVideoPath != null ||
        terminalFileKind(item.title) == TerminalFileKind.video) {
      return _VideoPipThumbnail(
        palette: palette,
        brightness: brightness,
      );
    }

    final text = item.cachedText;
    if (text == null || text.trim().isEmpty) {
      return _placeholder(terminalFloatingItemIcon(item));
    }
    final isMarkdown =
        terminalFileKind(item.title) == TerminalFileKind.markdown;
    final lines = text.split('\n').take(9).toList(growable: false);
    return ClipRect(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(6, 28, 6, 24),
        child: SingleChildScrollView(
          physics: const NeverScrollableScrollPhysics(),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            mainAxisSize: MainAxisSize.min,
            children: [
              for (final line in lines)
                Text(
                  line.isEmpty ? ' ' : line,
                  maxLines: 1,
                  softWrap: false,
                  overflow: TextOverflow.clip,
                  style: TextStyle(
                    fontFamily: isMarkdown ? null : kMonospaceFontFamily,
                    fontFamilyFallback: isMarkdown
                        ? null
                        : kMonospaceFontFallback,
                    fontSize: 7.5,
                    height: 1.35,
                    fontWeight: isMarkdown && line.trimLeft().startsWith('#')
                        ? FontWeight.w700
                        : FontWeight.w400,
                    color: isMarkdown && line.trimLeft().startsWith('#')
                        ? foreground
                        : muted,
                  ),
                ),
            ],
          ),
        ),
      ),
    );
  }
}

class _VideoPipThumbnail extends StatelessWidget {
  const _VideoPipThumbnail({
    required this.palette,
    required this.brightness,
  });

  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final accent = palette.accentFor(brightness);
    return ColoredBox(
      color: palette.canvasFor(brightness),
      child: Stack(
        fit: StackFit.expand,
        children: [
          Center(
            child: Container(
              width: 38,
              height: 38,
              decoration: BoxDecoration(
                color: accent.withValues(alpha: dark ? 0.24 : 0.16),
                shape: BoxShape.circle,
                border: Border.all(
                  color: accent.withValues(alpha: 0.55),
                  width: 1.2,
                ),
              ),
              alignment: Alignment.center,
              child: Icon(
                Icons.play_arrow_rounded,
                size: 22,
                color: accent,
              ),
            ),
          ),
          Positioned(
            top: 6,
            right: 6,
            child: Container(
              padding: const EdgeInsets.symmetric(horizontal: 4, vertical: 1.5),
              decoration: BoxDecoration(
                color: accent.withValues(alpha: dark ? 0.28 : 0.16),
                borderRadius: BorderRadius.circular(4),
                border: Border.all(
                  color: accent.withValues(alpha: 0.55),
                  width: 0.75,
                ),
              ),
              child: Text(
                'VIDEO',
                style: TextStyle(
                  color: accent,
                  fontSize: 6.5,
                  fontWeight: FontWeight.w700,
                  height: 1.0,
                  letterSpacing: 0.3,
                  decoration: TextDecoration.none,
                ),
              ),
            ),
          ),
        ],
      ),
    );
  }
}

class _DiffKindBadge extends StatelessWidget {
  const _DiffKindBadge({
    required this.staged,
    required this.palette,
    required this.brightness,
  });

  final bool staged;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final tint = staged ? palette.success : palette.accentFor(brightness);
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 4, vertical: 1.5),
      decoration: BoxDecoration(
        color: tint.withValues(alpha: dark ? 0.28 : 0.16),
        borderRadius: BorderRadius.circular(4),
        border: Border.all(color: tint.withValues(alpha: 0.55), width: 0.75),
      ),
      child: Text(
        staged ? 'STAGED' : 'DIFF',
        style: TextStyle(
          color: tint,
          fontSize: 6.5,
          fontWeight: FontWeight.w700,
          height: 1.0,
          letterSpacing: 0.3,
          decoration: TextDecoration.none,
        ),
      ),
    );
  }
}

class _DiffPipThumbnail extends StatelessWidget {
  const _DiffPipThumbnail({
    required this.item,
    required this.palette,
    required this.brightness,
  });

  final TerminalFloatingItem item;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final text = item.cachedText;
    if (text == null || text.trim().isEmpty) {
      final tint = item.diffStaged
          ? palette.success
          : palette.accentFor(brightness);
      return Center(
        child: Icon(
          terminalFloatingItemIcon(item),
          size: 28,
          color: tint.withValues(alpha: 0.6),
        ),
      );
    }
    final muted = palette.mutedForegroundFor(brightness);
    final danger = palette.dangerFor(brightness);
    final accent = palette.accentFor(brightness);
    final lines = text.split('\n').take(9).toList(growable: false);
    return ClipRect(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(5, 28, 5, 24),
        child: SingleChildScrollView(
          physics: const NeverScrollableScrollPhysics(),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            mainAxisSize: MainAxisSize.min,
            children: [
              for (final line in lines)
                Container(
                  padding: const EdgeInsets.symmetric(horizontal: 2),
                  color: _lineBackground(line, danger, accent),
                  child: Text(
                    line.isEmpty ? ' ' : line,
                    maxLines: 1,
                    softWrap: false,
                    overflow: TextOverflow.clip,
                    style: TextStyle(
                      fontFamily: kMonospaceFontFamily,
                      fontFamilyFallback: kMonospaceFontFallback,
                      fontSize: 7.0,
                      height: 1.35,
                      color: _lineForeground(line, muted, danger, accent),
                    ),
                  ),
                ),
            ],
          ),
        ),
      ),
    );
  }

  Color? _lineBackground(String line, Color danger, Color accent) {
    if (line.startsWith('+') && !line.startsWith('+++')) {
      return palette.success.withValues(alpha: 0.18);
    }
    if (line.startsWith('-') && !line.startsWith('---')) {
      return danger.withValues(alpha: 0.18);
    }
    if (line.startsWith('@@')) {
      return accent.withValues(alpha: 0.14);
    }
    return null;
  }

  Color _lineForeground(String line, Color muted, Color danger, Color accent) {
    if (line.startsWith('+') && !line.startsWith('+++')) {
      return palette.success;
    }
    if (line.startsWith('-') && !line.startsWith('---')) {
      return danger;
    }
    if (line.startsWith('@@')) {
      return accent;
    }
    return muted;
  }
}

class _DevPreviewPipThumbnail extends StatelessWidget {
  const _DevPreviewPipThumbnail({
    required this.item,
    required this.palette,
    required this.brightness,
  });

  final TerminalFloatingItem item;
  final AppPalette palette;
  final Brightness brightness;

  static const List<double> _barFractions = <double>[
    0.35,
    0.55,
    0.45,
    0.78,
    0.62,
    0.92,
  ];

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final canvas = palette.canvasFor(brightness);
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    final accent = palette.accentFor(brightness);

    return ColoredBox(
      color: canvas,
      child: ClipRect(
        child: Padding(
          padding: const EdgeInsets.fromLTRB(6, 30, 6, 22),
          child: SingleChildScrollView(
            physics: const NeverScrollableScrollPhysics(),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.stretch,
              mainAxisSize: MainAxisSize.min,
              children: [
                // Tiny browser header bar with live HMR indicator.
                Container(
                  height: 14,
                  padding: const EdgeInsets.symmetric(horizontal: 4),
                  decoration: BoxDecoration(
                    color: panel,
                    borderRadius: BorderRadius.circular(4),
                    border: Border.all(color: hairline, width: 0.75),
                  ),
                  child: Row(
                    children: [
                      Container(
                        width: 5,
                        height: 5,
                        decoration: BoxDecoration(
                          color: item.hmrConnected ? palette.success : muted,
                          shape: BoxShape.circle,
                        ),
                      ),
                      const SizedBox(width: 3),
                      Text(
                        'HMR',
                        style: TextStyle(
                          color: item.hmrConnected ? palette.success : muted,
                          fontSize: 6.5,
                          fontWeight: FontWeight.w700,
                          height: 1.0,
                          decoration: TextDecoration.none,
                        ),
                      ),
                      const Spacer(),
                      Container(
                        width: 22,
                        height: 3,
                        decoration: BoxDecoration(
                          color: muted.withValues(alpha: 0.35),
                          borderRadius: BorderRadius.circular(2),
                        ),
                      ),
                    ],
                  ),
                ),
                const SizedBox(height: 5),
                // Two miniature KPI blocks.
                Row(
                  children: [
                    Expanded(
                      child: _MiniKpiBlock(
                        panel: panel,
                        hairline: hairline,
                        labelColor: muted.withValues(alpha: 0.45),
                        valueColor: accent.withValues(alpha: 0.85),
                      ),
                    ),
                    const SizedBox(width: 4),
                    Expanded(
                      child: _MiniKpiBlock(
                        panel: panel,
                        hairline: hairline,
                        labelColor: muted.withValues(alpha: 0.45),
                        valueColor: foreground.withValues(alpha: 0.72),
                      ),
                    ),
                  ],
                ),
                const SizedBox(height: 5),
                // Miniature accent-colored chart block.
                Container(
                  height: 36,
                  padding: const EdgeInsets.fromLTRB(5, 6, 5, 4),
                  decoration: BoxDecoration(
                    color: accent.withValues(alpha: dark ? 0.16 : 0.10),
                    borderRadius: BorderRadius.circular(5),
                    border: Border.all(
                      color: accent.withValues(alpha: 0.45),
                      width: 0.75,
                    ),
                  ),
                  child: Row(
                    crossAxisAlignment: CrossAxisAlignment.end,
                    children: [
                      for (var i = 0; i < _barFractions.length; i++) ...[
                        if (i > 0) const SizedBox(width: 3),
                        Expanded(
                          child: FractionallySizedBox(
                            heightFactor: _barFractions[i],
                            alignment: Alignment.bottomCenter,
                            child: Container(
                              decoration: BoxDecoration(
                                color: accent.withValues(
                                  alpha: i == _barFractions.length - 1
                                      ? 0.92
                                      : 0.55,
                                ),
                                borderRadius: BorderRadius.circular(2),
                              ),
                            ),
                          ),
                        ),
                      ],
                    ],
                  ),
                ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

class _MiniKpiBlock extends StatelessWidget {
  const _MiniKpiBlock({
    required this.panel,
    required this.hairline,
    required this.labelColor,
    required this.valueColor,
  });

  final Color panel;
  final Color hairline;
  final Color labelColor;
  final Color valueColor;

  @override
  Widget build(BuildContext context) {
    return Container(
      height: 22,
      padding: const EdgeInsets.all(3.5),
      decoration: BoxDecoration(
        color: panel,
        borderRadius: BorderRadius.circular(4),
        border: Border.all(color: hairline, width: 0.75),
      ),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        mainAxisAlignment: MainAxisAlignment.spaceBetween,
        children: [
          Container(
            width: 18,
            height: 3,
            decoration: BoxDecoration(
              color: labelColor,
              borderRadius: BorderRadius.circular(1.5),
            ),
          ),
          Container(
            width: 26,
            height: 5,
            decoration: BoxDecoration(
              color: valueColor,
              borderRadius: BorderRadius.circular(2),
            ),
          ),
        ],
      ),
    );
  }
}

class _FloatingCommentCountBadge extends StatelessWidget {
  const _FloatingCommentCountBadge({
    required this.count,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final int count;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);
    final surface = palette.panelElevatedFor(brightness);
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 4.5, vertical: 1.5),
      decoration: BoxDecoration(
        color: accent,
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: surface, width: 1),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          Icon(Icons.chat_bubble_outline_rounded, size: 8.5, color: onAccent),
          const SizedBox(width: 2.5),
          Text(
            '$count',
            style: TextStyle(
              color: onAccent,
              fontSize: 8.5,
              fontWeight: FontWeight.w800,
              height: 1.0,
              decoration: TextDecoration.none,
            ),
          ),
        ],
      ),
    );
  }
}

class _EdgeTuckedHandle extends StatelessWidget {
  const _EdgeTuckedHandle({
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

class _DismissZone extends StatelessWidget {
  const _DismissZone({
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

/// Opens the compact Floating Windows switcher sheet for [nodeId] and returns
/// the selected [TerminalFloatingItem] when the user taps a row to restore it.
Future<TerminalFloatingItem?> showTerminalFloatingSwitcher({
  required BuildContext context,
  required TerminalFloatingController controller,
  required String nodeId,
  required AppPalette palette,
  required Brightness brightness,
}) {
  return showModalBottomSheet<TerminalFloatingItem>(
    context: context,
    backgroundColor: Colors.transparent,
    isScrollControlled: true,
    useSafeArea: true,
    builder: (sheetContext) => _TerminalFloatingSwitcherSheet(
      controller: controller,
      nodeId: nodeId,
      palette: palette,
      brightness: brightness,
      onRestoreItem: (item) => Navigator.of(sheetContext).pop(item),
    ),
  );
}

class _TerminalFloatingSwitcherSheet extends StatelessWidget {
  const _TerminalFloatingSwitcherSheet({
    required this.controller,
    required this.nodeId,
    required this.palette,
    required this.brightness,
    required this.onRestoreItem,
  });

  final TerminalFloatingController controller;
  final String nodeId;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<TerminalFloatingItem> onRestoreItem;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final hairline = palette.hairlineFor(brightness);

    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        final items = controller.itemsForNode(nodeId);
        return Material(
          color: palette.panelFor(brightness),
          shape: RoundedRectangleBorder(
            borderRadius: const BorderRadius.vertical(top: Radius.circular(18)),
            side: BorderSide(color: hairline),
          ),
          clipBehavior: Clip.antiAlias,
          child: SafeArea(
            top: false,
            child: Column(
              mainAxisSize: MainAxisSize.min,
              children: [
                Padding(
                  padding: const EdgeInsets.fromLTRB(16, 12, 8, 8),
                  child: Row(
                    children: [
                      Expanded(
                        child: Row(
                          children: [
                            Flexible(
                              child: Text(
                                'Floating windows',
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: TextStyle(
                                  color: foreground,
                                  fontSize: 15,
                                  fontWeight: FontWeight.w700,
                                ),
                              ),
                            ),
                            const SizedBox(width: 8),
                            Container(
                              padding: const EdgeInsets.symmetric(
                                horizontal: 7,
                                vertical: 2,
                              ),
                              decoration: BoxDecoration(
                                color: accent.withValues(alpha: 0.14),
                                borderRadius: BorderRadius.circular(10),
                              ),
                              child: Text(
                                '${items.length}',
                                style: TextStyle(
                                  color: accent,
                                  fontSize: 11,
                                  fontWeight: FontWeight.w700,
                                ),
                              ),
                            ),
                          ],
                        ),
                      ),
                      const SizedBox(width: 8),
                      TextButton(
                        onPressed: () {
                          controller.clearNode(nodeId);
                          Navigator.maybeOf(context)?.maybePop();
                        },
                        child: Text(
                          'Clear all',
                          style: TextStyle(
                            color: palette.dangerFor(brightness),
                            fontSize: 13,
                            fontWeight: FontWeight.w600,
                          ),
                        ),
                      ),
                    ],
                  ),
                ),
                Divider(height: 1, thickness: 1, color: hairline),
                Flexible(
                  child: ListView.separated(
                    shrinkWrap: true,
                    padding: const EdgeInsets.symmetric(vertical: 4),
                    itemCount: items.length,
                    separatorBuilder: (_, _) =>
                        Divider(height: 1, thickness: 1, color: hairline),
                    itemBuilder: (context, index) {
                      final item = items[index];
                      final iconColor = item.isDiff && item.diffStaged
                          ? palette.success
                          : accent;
                      return ListTile(
                        dense: true,
                        leading: Icon(
                          terminalFloatingItemIcon(item),
                          size: 20,
                          color: iconColor,
                        ),
                        title: Text(
                          item.title,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            color: foreground,
                            fontSize: 14,
                            fontWeight: FontWeight.w600,
                          ),
                        ),
                        subtitle: Text(
                          item.subtitle,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(color: muted, fontSize: 11),
                        ),
                        trailing: IconButton(
                          tooltip: 'Remove',
                          visualDensity: VisualDensity.compact,
                          color: muted,
                          icon: const Icon(Icons.close_rounded, size: 18),
                          onPressed: () {
                            controller.removeItem(nodeId, item.id);
                            if (!controller.hasItemsForNode(nodeId)) {
                              Navigator.maybeOf(context)?.maybePop();
                            }
                          },
                        ),
                        onTap: () => onRestoreItem(item),
                      );
                    },
                  ),
                ),
              ],
            ),
          ),
        );
      },
    );
  }
}
