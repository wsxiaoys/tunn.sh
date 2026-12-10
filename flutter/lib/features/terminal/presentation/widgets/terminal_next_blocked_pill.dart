import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';

/// Identifies the floating post-unblock "Next blocked" pill container.
const terminalNextBlockedPillKey = Key('terminal_next_blocked_pill');

/// Identifies the primary tappable jump action on the "Next blocked" pill.
const terminalNextBlockedPillTapKey = Key('terminal_next_blocked_pill_tap');

/// Identifies the compact dismiss button (`×`) on the "Next blocked" pill.
const terminalNextBlockedPillDismissKey = Key(
  'terminal_next_blocked_pill_dismiss',
);

/// Compact floating pill surfaced near the bottom thumb zone above the
/// keyboard/keypad while the active tab is blocked or right after it unblocks
/// when another blocked agent waits in the room.
class TerminalNextBlockedPill extends StatelessWidget {
  const TerminalNextBlockedPill({
    required this.target,
    required this.remainingCount,
    required this.currentNodeName,
    required this.palette,
    required this.brightness,
    required this.onTap,
    required this.onDismiss,
    super.key,
  });

  final BlockedAgentTarget target;
  final int remainingCount;
  final String currentNodeName;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<BlockedAgentTarget> onTap;
  final VoidCallback onDismiss;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final isDark = brightness == Brightness.dark;
    final coral =
        agentStatusColor(AgentState.blocked, palette, brightness) ??
        palette.warningFor(brightness);
    final surface = palette.panelElevatedFor(brightness);
    final border = isDark
        ? Color.alphaBlend(
            coral.withValues(alpha: 0.30),
            palette.borderFor(brightness),
          )
        : palette.hairlineFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final shadowColor = Colors.black.withValues(alpha: isDark ? 0.36 : 0.10);

    final targetLabel = target.displayLabel(currentNodeName: currentNodeName);
    final showCount = remainingCount > 1;
    final countFill = isDark
        ? Colors.white.withValues(alpha: 0.08)
        : Colors.black.withValues(alpha: 0.06);

    return ExcludeFocus(
      child: ConstrainedBox(
        constraints: const BoxConstraints(maxWidth: 360),
        child: DecoratedBox(
          key: terminalNextBlockedPillKey,
          decoration: BoxDecoration(
            color: surface,
            borderRadius: BorderRadius.circular(999),
            border: Border.all(color: border),
            boxShadow: [
              BoxShadow(
                color: shadowColor,
                blurRadius: isDark ? 12 : 10,
                offset: const Offset(0, 3),
              ),
            ],
          ),
          child: Material(
            type: MaterialType.transparency,
            borderRadius: BorderRadius.circular(999),
            clipBehavior: Clip.antiAlias,
            child: IntrinsicHeight(
              child: Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  Flexible(
                    child: Semantics(
                      button: true,
                      label: showCount
                          ? 'Next blocked, $targetLabel, $remainingCount remaining'
                          : 'Next blocked, $targetLabel',
                      child: InkWell(
                        key: terminalNextBlockedPillTapKey,
                        canRequestFocus: false,
                        onTap: () => onTap(target),
                        child: Padding(
                          padding: const EdgeInsets.fromLTRB(12, 8, 6, 8),
                          child: Row(
                            mainAxisSize: MainAxisSize.min,
                            children: [
                              AgentStatusDot(color: coral, size: 7),
                              const SizedBox(width: 8),
                              Flexible(
                                child: Text(
                                  targetLabel,
                                  maxLines: 1,
                                  overflow: TextOverflow.ellipsis,
                                  softWrap: false,
                                  style: theme.textTheme.labelLarge?.copyWith(
                                    fontSize: 13,
                                    fontWeight: FontWeight.w600,
                                    color: foreground,
                                    height: 1.15,
                                  ),
                                ),
                              ),
                              if (showCount) ...[
                                const SizedBox(width: 6),
                                Container(
                                  padding: const EdgeInsets.symmetric(
                                    horizontal: 6,
                                    vertical: 1.5,
                                  ),
                                  decoration: BoxDecoration(
                                    color: countFill,
                                    borderRadius: BorderRadius.circular(999),
                                  ),
                                  child: Text(
                                    '$remainingCount',
                                    maxLines: 1,
                                    softWrap: false,
                                    style: theme.textTheme.labelSmall?.copyWith(
                                      fontSize: 11,
                                      fontWeight: FontWeight.w600,
                                      color: muted,
                                      height: 1.15,
                                      fontFeatures: const [
                                        FontFeature.tabularFigures(),
                                      ],
                                    ),
                                  ),
                                ),
                              ],
                              const SizedBox(width: 6),
                              Icon(
                                Icons.arrow_forward_rounded,
                                size: 15,
                                color: coral,
                              ),
                            ],
                          ),
                        ),
                      ),
                    ),
                  ),
                  Semantics(
                    button: true,
                    label: 'Dismiss next blocked',
                    child: Tooltip(
                      message: 'Dismiss',
                      excludeFromSemantics: true,
                      child: InkWell(
                        key: terminalNextBlockedPillDismissKey,
                        canRequestFocus: false,
                        onTap: onDismiss,
                        child: Padding(
                          padding: const EdgeInsets.fromLTRB(6, 8, 10, 8),
                          child: Icon(
                            Icons.close_rounded,
                            size: 15,
                            color: muted,
                          ),
                        ),
                      ),
                    ),
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}
