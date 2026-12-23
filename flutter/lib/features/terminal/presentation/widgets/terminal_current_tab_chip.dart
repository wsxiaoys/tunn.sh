import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_tab_labels.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header_badge.dart';

/// The iPad header's current-tab chip, shown while the sidebar is hidden or
/// floating: harness / terminal icon, the tab's shared label, its status dot
/// and the tab count. Tapping it reveals the sidebar focused on this tab; it
/// never closes the tab and never opens the All tabs panel.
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

  /// The tab count badge's height (and minimum width).
  static const double _countSize = 18;

  /// The pill's trailing inset when the count badge ends it: the same as the
  /// badge's vertical inset inside the [TerminalHeaderBadge.height] pill.
  static const double _countInset =
      (TerminalHeaderBadge.height - _countSize) / 2;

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
    final label = terminalTabLabels(tabs)[index].text;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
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
    final countColor = otherBlocked > 0 ? blockedColor : muted;
    final iconColor = blocked
        ? blockedColor
        : foreground.withValues(alpha: 0.78);
    final showCount = tabs.length > 1;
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
                  // The count badge sits as far from the trailing edge as
                  // from the top and bottom, so its corners nest in the pill.
                  padding: EdgeInsets.only(
                    left: TerminalHeaderBadge.horizontalPadding,
                    right: showCount
                        ? _countInset
                        : TerminalHeaderBadge.horizontalPadding,
                  ),
                  child: Row(
                    mainAxisSize: MainAxisSize.min,
                    children: [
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
                      Flexible(
                        child: Text(
                          label,
                          key: const Key('terminal_header_tab_chip_label'),
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TerminalHeaderBadge.labelStyle(foreground),
                        ),
                      ),
                      if (dotColor != null) ...[
                        const SizedBox(width: 6),
                        AgentStatusDot(
                          key: const Key('terminal_header_tab_chip_status'),
                          color: dotColor,
                          size: 7,
                          outlined: agentStatusDotIsRing(state!),
                        ),
                      ],
                      if (showCount) ...[
                        const SizedBox(width: 7),
                        Container(
                          key: const Key('terminal_header_tab_chip_count'),
                          height: _countSize,
                          constraints: const BoxConstraints(
                            minWidth: _countSize,
                          ),
                          padding: const EdgeInsets.symmetric(horizontal: 5),
                          alignment: Alignment.center,
                          decoration: BoxDecoration(
                            color: countColor.withValues(
                              alpha: otherBlocked > 0 ? 0.16 : 0.12,
                            ),
                            borderRadius: BorderRadius.circular(5),
                          ),
                          child: Text(
                            '${tabs.length}',
                            textAlign: TextAlign.center,
                            style: TextStyle(
                              color: countColor,
                              fontSize: 11,
                              fontWeight: FontWeight.w700,
                              height: 1.2,
                              fontFeatures: const [
                                FontFeature.tabularFigures(),
                              ],
                            ),
                          ),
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
  }
}
