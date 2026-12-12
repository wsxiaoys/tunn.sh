import 'dart:async';
import 'dart:ui' show lerpDouble;

import 'package:flutter/material.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';

/// Maps a floating dock edge and vertical fraction (`0.0` top .. `1.0` bottom)
/// to the [Alignment] anchor used by [TerminalFloatablePageRoute]'s shrink
/// transition when minimizing a full-screen viewer into the floating dock.
Alignment terminalFloatingTargetAlignment(
  TerminalFloatingDockEdge edge,
  double verticalFraction,
) {
  final x = edge == TerminalFloatingDockEdge.left ? -0.96 : 0.96;
  final y = lerpDouble(-0.72, 0.72, verticalFraction.clamp(0.0, 1.0))!;
  return Alignment(x, y);
}

/// A [MaterialPageRoute] that keeps the platform's standard push and back
/// transitions (including iOS edge swipe-back and Android system back), while
/// supporting an opt-in shrink-toward-dock pop transition when the user
/// minimizes the page to a floating window.
class TerminalFloatablePageRoute<T> extends MaterialPageRoute<T> {
  TerminalFloatablePageRoute({
    required super.builder,
    this.floatTargetAlignment,
    super.settings,
    super.maintainState,
    super.fullscreenDialog,
    super.allowSnapshotting,
    super.barrierDismissible,
  });

  /// Key applied to the [Transform] performing the shrink-to-float transition.
  static const Key shrinkTransitionKey = Key('terminal_float_shrink_transition');

  /// Default dock anchor when [floatTargetAlignment] is omitted.
  static final Alignment _defaultFloatAlignment =
      terminalFloatingTargetAlignment(TerminalFloatingDockEdge.right, 0.38);

  /// Resolves the target alignment on the viewport edge at pop time.
  final Alignment Function()? floatTargetAlignment;

  bool _popAsFloat = false;
  Alignment _resolvedFloatAlignment = _defaultFloatAlignment;

  /// Whether this route has been marked to pop with the shrink-to-float
  /// transition.
  bool get isPoppingAsFloat => _popAsFloat;

  /// Marks this route so the upcoming pop animates as a shrink toward the
  /// floating dock instead of the standard platform back transition.
  void markPopAsFloat({Alignment? targetAlignment}) {
    _popAsFloat = true;
    _resolvedFloatAlignment =
        targetAlignment ??
        floatTargetAlignment?.call() ??
        _defaultFloatAlignment;
  }

  /// Clears a previously set float-pop flag (e.g. if `maybePop` was vetoed).
  void resetPopAsFloat() {
    _popAsFloat = false;
  }

  /// Marks the enclosing [TerminalFloatablePageRoute] (if any) to pop as a
  /// floating window, then pops via [Navigator.maybePop].
  ///
  /// Returns `true` if a [NavigatorState] was found and popped.
  static bool popAsFloat<T>(
    BuildContext context, {
    T? result,
    Alignment? targetAlignment,
  }) {
    final route = ModalRoute.of(context);
    if (route != null &&
        (!route.isCurrent ||
            (route is TerminalFloatablePageRoute && route.isPoppingAsFloat))) {
      return false;
    }
    if (route is TerminalFloatablePageRoute) {
      route.markPopAsFloat(targetAlignment: targetAlignment);
    }
    final navigator = Navigator.maybeOf(context);
    if (navigator == null) {
      return false;
    }
    unawaited(
      navigator.maybePop(result).then((_) {
        if (route is TerminalFloatablePageRoute && route.isCurrent) {
          route.resetPopAsFloat();
        }
      }),
    );
    return true;
  }

  // Keep the underlying route stationary (no iOS -1/3 parallax shift) so the
  // shrink-to-float transition never exposes an empty margin on the right edge
  // and the destination floating dock stays anchored at its real screen edge.
  @override
  bool canTransitionFrom(TransitionRoute<dynamic> previousRoute) => false;

  @override
  Widget buildTransitions(
    BuildContext context,
    Animation<double> animation,
    Animation<double> secondaryAnimation,
    Widget child,
  ) {
    if (!_popAsFloat ||
        animation.status == AnimationStatus.forward ||
        animation.status == AnimationStatus.completed) {
      return super.buildTransitions(
        context,
        animation,
        secondaryAnimation,
        child,
      );
    }
    if (MediaQuery.disableAnimationsOf(context)) {
      return FadeTransition(opacity: animation, child: child);
    }
    return AnimatedBuilder(
      animation: animation,
      child: child,
      builder: (context, child) {
        final t = (1.0 - animation.value).clamp(0.0, 1.0);
        final curved = Curves.easeOutCubic.transform(t);
        final scale = lerpDouble(1.0, 0.14, curved)!;
        final radius = lerpDouble(0.0, 44.0, curved)!;
        final fadeProgress = ((t - 0.45) / 0.55).clamp(0.0, 1.0);
        final opacity = (1.0 - Curves.easeIn.transform(fadeProgress)).clamp(
          0.0,
          1.0,
        );
        final shadowAlpha = (0.24 * (1.0 - fadeProgress)).clamp(0.0, 1.0);
        final borderRadius = BorderRadius.circular(radius);

        Widget content = Transform.scale(
          key: shrinkTransitionKey,
          scale: scale,
          alignment: _resolvedFloatAlignment,
          child: DecoratedBox(
            decoration: BoxDecoration(
              borderRadius: borderRadius,
              boxShadow: shadowAlpha > 0
                  ? <BoxShadow>[
                      BoxShadow(
                        color: Colors.black.withValues(alpha: shadowAlpha),
                        blurRadius: lerpDouble(0.0, 28.0, curved)!,
                        offset: Offset(0, lerpDouble(0.0, 10.0, curved)!),
                      ),
                    ]
                  : const <BoxShadow>[],
            ),
            child: ClipRRect(borderRadius: borderRadius, child: child),
          ),
        );

        return IgnorePointer(
          child: Opacity(opacity: opacity, child: content),
        );
      },
    );
  }
}
