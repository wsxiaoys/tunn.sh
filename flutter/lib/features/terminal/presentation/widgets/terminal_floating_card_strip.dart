import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_pip_previews.dart';

const double terminalFloatingCardWidth = 104.0;
const double terminalFloatingCardHeight = 142.0;
const double terminalFloatingCardGap = 8.0;

const Key terminalFloatingCardKey = Key('terminal_floating_card');
const Key terminalFloatingCardCloseKey = Key('terminal_floating_card_close');

Key terminalFloatingCardKeyFor(String itemId) =>
    ValueKey('terminal_floating_card_$itemId');

Key terminalFloatingCardCloseKeyFor(String itemId) =>
    ValueKey('terminal_floating_card_close_$itemId');

Key terminalFloatingCardCommentBadgeKeyFor(String itemId) =>
    ValueKey('terminal_floating_card_comment_badge_$itemId');

class FloatingCardStrip extends StatefulWidget {
  const FloatingCardStrip({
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
    super.key,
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
  State<FloatingCardStrip> createState() => _FloatingCardStripState();
}

class _FloatingCardStripState extends State<FloatingCardStrip> {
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
          if (i > 0) const SizedBox(width: terminalFloatingCardGap),
          KeyedSubtree(
            key: terminalFloatingCardKeyFor(widget.items[i].id),
            child: SizedBox(
              width: terminalFloatingCardWidth,
              height: widget.cardHeight,
              child: FloatingPipCard(
                key: i == 0 ? terminalFloatingCardKey : null,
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

class FloatingPipCard extends StatelessWidget {
  const FloatingPipCard({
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
                  terminalFloatingCardWidth - 2,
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
                      PipPreviewBody(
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
                              key: terminalFloatingCardCloseKeyFor(item.id),
                              behavior: HitTestBehavior.opaque,
                              onTap: onClose,
                              child: Container(
                                key: isPrimary
                                    ? terminalFloatingCardCloseKey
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
                          child: DiffKindBadge(
                            staged: item.diffStaged,
                            palette: palette,
                            brightness: brightness,
                          ),
                        ),
                      if (item.commentCount > 0)
                        Positioned(
                          bottom: 24,
                          right: 5,
                          child: FloatingCommentCountBadge(
                            key: terminalFloatingCardCommentBadgeKeyFor(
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
