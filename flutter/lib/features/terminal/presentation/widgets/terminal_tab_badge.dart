import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';

/// The `[N]` tab button.
const terminalTabCountButtonKey = Key('terminalTabCountButton');

/// The `[N]` button's corner dot: a background tab's agent is blocked.
const terminalTabAlertDotKey = Key('terminalTabAlertDot');

/// The `[N]` badge itself: the muxer's tab count in a rounded square, plus the
/// coral corner dot when a background tab's agent is blocked. Drawn by the
/// key bar's `[N]` keycap.
class TerminalTabBadge extends StatelessWidget {
  const TerminalTabBadge({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.foreground,
    required this.ring,
    this.height = 20,
    this.minWidth = 20,
    this.radius = 5,
    this.fontSize = 11,
    this.padding = 4,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;

  /// The badge's border and count colour.
  final Color foreground;

  /// The surface the badge sits on, used to cut the alert dot out cleanly.
  final Color ring;

  /// The badge's box metrics. The key bar's `[N]` uses the small defaults; a
  /// larger badge scales them up so the count matches its row.
  final double height;
  final double minWidth;
  final double radius;
  final double fontSize;

  /// The horizontal padding inside the badge's border.
  final double padding;

  @override
  Widget build(BuildContext context) {
    final count = tabsInActiveWorkspace(session.tabs).length;
    final linkDown = session.tunnelRoute?.linkDown ?? false;
    final degraded =
        !linkDown && (session.isCtrlDegraded || session.isUsingSnapshotTabs);
    final tint = degraded ? palette.warningFor(brightness) : foreground;
    final badge = Container(
      constraints: BoxConstraints(minWidth: minWidth),
      height: height,
      padding: EdgeInsets.symmetric(horizontal: padding),
      alignment: Alignment.center,
      decoration: BoxDecoration(
        borderRadius: BorderRadius.circular(radius),
        border: Border.all(color: tint, width: 1.6),
      ),
      child: Text(
        count > 99 ? '99+' : '$count',
        style: TextStyle(
          color: tint,
          fontSize: fontSize,
          height: 1,
          fontWeight: FontWeight.w800,
          fontFeatures: const [FontFeature.tabularFigures()],
        ),
      ),
    );
    if (!session.hasBackgroundBlockedTab) {
      return badge;
    }
    return Stack(
      clipBehavior: Clip.none,
      children: [
        badge,
        Positioned(
          top: -3.5,
          right: -3.5,
          child: AgentStatusDot(
            key: terminalTabAlertDotKey,
            color: agentStatusColor(AgentState.blocked, palette, brightness)!,
            size: 9,
            // A ring in the surface's colour cuts the dot cleanly out of the
            // badge's border.
            ring: ring,
          ),
        ),
      ],
    );
  }
}

/// Wraps the terminal header so a horizontal swipe moves to the previous
/// (swipe right) or next (swipe left) muxer tab. Inert with fewer than two
/// tabs, so it never steals a drag on a plain shell.
class TerminalTabSwipeDetector extends StatelessWidget {
  const TerminalTabSwipeDetector({
    required this.session,
    required this.child,
    super.key,
  });

  final TerminalSessionController session;
  final Widget child;

  /// The fling speed (logical px/s) a swipe needs to switch tabs.
  static const double minVelocity = 250;

  Future<void> _handleSwipe(BuildContext context, int offset) async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    session.clearTabActionFailure();
    final ok = await session.selectAdjacentTab(offset);
    if (!ok && session.tabActionFailure != null) {
      showTunnToastForMessenger(messenger, session.tabActionFailure!);
    }
  }

  @override
  Widget build(BuildContext context) {
    if (tabsInActiveWorkspace(session.tabs).length < 2 || !session.hasTabs) {
      return child;
    }
    return GestureDetector(
      behavior: HitTestBehavior.translucent,
      onHorizontalDragEnd: (details) {
        final velocity = details.primaryVelocity ?? 0;
        if (velocity.abs() < minVelocity) {
          return;
        }
        unawaited(HapticFeedback.selectionClick());
        unawaited(_handleSwipe(context, velocity < 0 ? 1 : -1));
      },
      child: child,
    );
  }
}
