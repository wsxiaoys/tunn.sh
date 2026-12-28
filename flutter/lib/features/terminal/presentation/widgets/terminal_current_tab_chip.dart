import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_tab_display.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header_badge.dart';

/// The iPad header's current-tab chip, shown whenever the terminal has tabs
/// (docked sidebar expanded or collapsed, and the overlay): harness /
/// terminal icon, the tab's display title ([resolveTerminalTabDisplay], the
/// same title the tab selector and the sidebar leaf show) and its status dot.
/// The chip shows no tab number or count. Tapping it
/// reveals the sidebar focused on this tab; it never closes the
/// tab and never opens the All tabs panel.
class TerminalCurrentTabChip extends StatelessWidget {
  const TerminalCurrentTabChip({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.onPressed,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onPressed;

  /// The label width a squeezed chip keeps before it drops the status dot,
  /// then the harness / terminal icon, so the tab name stays readable.
  static const double _labelMinWidth = 48;

  /// The harness / terminal icon and its trailing gap.
  static const double _iconSlotWidth = 14 + 6;

  /// The status dot and its leading gap.
  static const double _dotSlotWidth = 6 + 7;

  /// Chip widths below which the status dot, then the icon, are dropped.
  static const double _iconMinWidth =
      TerminalHeaderBadge.horizontalPadding * 2 +
      _iconSlotWidth +
      _labelMinWidth;
  static const double _dotMinWidth = _iconMinWidth + _dotSlotWidth;

  /// The tab the chip names: the switch target while a switch is in flight,
  /// otherwise the active tab. Null when the session reports no tabs.
  static int? currentTabIndex(TerminalSessionController session) {
    final tabs = session.tabs;
    if (tabs.isEmpty) {
      return null;
    }
    final currentId = session.switchingTabId ?? session.effectiveActiveTabId;
    final index = tabs.indexWhere((tab) => tab.id == currentId);
    if (index >= 0) {
      return index;
    }
    final active = tabs.indexWhere((tab) => tab.active);
    return active >= 0 ? active : null;
  }

  @override
  Widget build(BuildContext context) {
    final index = currentTabIndex(session);
    if (index == null) {
      return const SizedBox.shrink();
    }
    final tabs = session.tabs;
    final tab = tabs[index];
    final label = resolveTerminalTabDisplay(tab).primaryText;
    final foreground = palette.foregroundFor(brightness);
    final state = tab.status?.state;
    final dotColor = state == null
        ? null
        : agentStatusDotColor(state, palette, brightness);
    final blockedColor = agentStatusColor(
      AgentState.blocked,
      palette,
      brightness,
    )!;
    final blocked = state == AgentState.blocked;
    final otherBlocked = [
      for (var i = 0; i < tabs.length; i++)
        if (i != index && tabs[i].status?.state == AgentState.blocked) i,
    ].length;
    final iconColor = blocked
        ? blockedColor
        : foreground.withValues(alpha: 0.78);
    final radius = BorderRadius.circular(TerminalHeaderBadge.radius);

    final semanticsLabel = StringBuffer('Current tab: $label');
    if (blocked) {
      semanticsLabel.write(', needs input');
    }
    semanticsLabel.write(
      '. ${tabs.length} ${tabs.length == 1 ? 'tab' : 'tabs'}',
    );
    if (otherBlocked > 0) {
      semanticsLabel.write(', $otherBlocked more need input');
    }

    return LayoutBuilder(
      builder: (context, constraints) {
        // A squeezed chip (narrow iPad portrait header) drops the status dot,
        // then the icon, before its label is crushed; the semantics label
        // still carries the state and the tab count.
        final showDot =
            dotColor != null && constraints.maxWidth >= _dotMinWidth;
        final showIcon = constraints.maxWidth >= _iconMinWidth;
        return Tooltip(
          message: 'Show tabs in sidebar',
          child: Semantics(
            button: true,
            label: semanticsLabel.toString(),
            excludeSemantics: true,
            child: Material(
              type: MaterialType.transparency,
              child: InkWell(
                key: const Key('terminal_header_tab_chip'),
                onTap: onPressed,
                borderRadius: radius,
                child: SizedBox(
                  height: TerminalHeaderBadge.minTapHeight,
                  child: Center(
                    widthFactor: 1,
                    child: TerminalHeaderBadge(
                      palette: palette,
                      brightness: brightness,
                      tint: blocked ? blockedColor : null,
                      child: Row(
                        mainAxisSize: MainAxisSize.min,
                        children: [
                          if (showIcon) ...[
                            if (tab.app.isNotEmpty)
                              AgentHarnessIcon(
                                harness: tab.app,
                                color: iconColor,
                                size: 14,
                              )
                            else
                              Icon(
                                Icons.terminal_rounded,
                                size: 14,
                                color: iconColor,
                              ),
                            const SizedBox(width: 6),
                          ],
                          Flexible(
                            child: Text(
                              label,
                              key: const Key('terminal_header_tab_chip_label'),
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TerminalHeaderBadge.labelStyle(foreground),
                            ),
                          ),
                          if (showDot) ...[
                            const SizedBox(width: 6),
                            AgentStatusDot(
                              key: const Key('terminal_header_tab_chip_status'),
                              color: dotColor,
                              size: 7,
                              outlined: agentStatusDotIsRing(state!),
                            ),
                          ],
                        ],
                      ),
                    ),
                  ),
                ),
              ),
            ),
          ),
        );
      },
    );
  }
}
