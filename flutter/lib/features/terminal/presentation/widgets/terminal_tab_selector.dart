import 'dart:async';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_keycap.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// The `[N]` tab button.
const terminalTabCountButtonKey = Key('terminalTabCountButton');

/// The tab selector bottom sheet.
const terminalTabSelectorKey = Key('terminalTabSelector');

/// The sheet's `+ New tab` footer action.
const terminalTabSelectorNewTabKey = Key('terminalTabSelectorNewTab');

/// One tab's row in the sheet.
Key terminalTabRowKey(String id) => Key('terminalTabRow:$id');

/// One tab's close button in the sheet.
Key terminalTabCloseKey(String id) => Key('terminalTabClose:$id');

/// The `[N]` button's corner dot: a background tab's agent is blocked.
const terminalTabAlertDotKey = Key('terminalTabAlertDot');

/// One tab's agent status dot in the sheet.
Key terminalTabStatusDotKey(String id) => Key('terminalTabStatusDot:$id');

/// The dot colour for an agent [state], or null for [AgentState.idle]: a
/// resting agent draws nothing, so only states worth a glance carry colour.
Color? agentStatusColor(
  AgentState state,
  AppPalette palette,
  Brightness brightness,
) => switch (state) {
  AgentState.idle => null,
  AgentState.working => palette.terminalThemeFor(brightness).cyan,
  // Warm coral: urgent, but distinct from a hard error's red.
  AgentState.blocked => Color.lerp(
    palette.dangerFor(brightness),
    palette.warningFor(brightness),
    0.35,
  )!,
  AgentState.done => palette.success,
  AgentState.error => palette.dangerFor(brightness),
};

/// The compact status line for [status]: its own message, or for a blocked
/// agent without one a short reason from its kind. Null when there is nothing
/// worth a line (no status, idle, or a non-blocked state with no message).
String? agentStatusSubtitle(AgentStatus? status) {
  if (status == null || status.state == AgentState.idle) {
    return null;
  }
  if (status.msg.isNotEmpty) {
    return status.msg;
  }
  if (!status.isBlocked) {
    return null;
  }
  return switch (status.kind) {
    AgentBlockedKind.permission => 'Needs permission',
    AgentBlockedKind.question => 'Needs answer',
    AgentBlockedKind.auth => 'Needs sign-in',
    null => 'Needs input',
  };
}

/// A short label for [status] that is never empty: [agentStatusSubtitle], or
/// the state's own name.
String agentStatusLabel(AgentStatus status) =>
    agentStatusSubtitle(status) ??
    switch (status.state) {
      AgentState.idle => 'Idle',
      AgentState.working => 'Working',
      AgentState.blocked => 'Needs input',
      AgentState.done => 'Done',
      AgentState.error => 'Error',
    };

/// A small solid status dot.
class AgentStatusDot extends StatelessWidget {
  const AgentStatusDot({
    required this.color,
    this.size = 8,
    this.ring,
    super.key,
  });

  final Color color;
  final double size;

  /// An optional outline that separates the dot from what it overlaps.
  final Color? ring;

  @override
  Widget build(BuildContext context) {
    final ring = this.ring;
    return Container(
      width: size,
      height: size,
      decoration: BoxDecoration(
        color: color,
        shape: BoxShape.circle,
        border: ring == null ? null : Border.all(color: ring, width: 1.5),
      ),
    );
  }
}

/// The `[N]` badge itself: the muxer's tab count in a rounded square, plus the
/// coral corner dot when a background tab's agent is blocked. Shared by the
/// key bar's `[N]` keycap and the Chat composer's [TerminalTabCountButton].
class TerminalTabBadge extends StatelessWidget {
  const TerminalTabBadge({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.foreground,
    required this.ring,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;

  /// The badge's border and count colour.
  final Color foreground;

  /// The surface the badge sits on, used to cut the alert dot out cleanly.
  final Color ring;

  @override
  Widget build(BuildContext context) {
    final count = session.tabs.length;
    final badge = Container(
      constraints: const BoxConstraints(minWidth: 20),
      height: 20,
      padding: const EdgeInsets.symmetric(horizontal: 4),
      alignment: Alignment.center,
      decoration: BoxDecoration(
        borderRadius: BorderRadius.circular(5),
        border: Border.all(color: foreground, width: 1.6),
      ),
      child: Text(
        count > 99 ? '99+' : '$count',
        style: TextStyle(
          color: foreground,
          fontSize: 11,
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

/// A mobile-browser-style tab counter: the muxer's tab count in a rounded
/// square, on the same keycap surface as the key bar's `[N]` (fill, hairline
/// border, bottom lip, 36pt high, 44pt min width), so the control looks the
/// same in Chat view as in Terminal view. Renders nothing for a plain shell or
/// a muxer with no tabs, so it never costs a pixel when there is nothing to
/// switch to.
class TerminalTabCountButton extends StatelessWidget {
  const TerminalTabCountButton({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.onPressed,
    this.color,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onPressed;

  /// The glyph colour; defaults to the palette foreground.
  final Color? color;

  @override
  Widget build(BuildContext context) {
    if (!session.hasTabs) {
      return const SizedBox.shrink();
    }
    final count = session.tabs.length;
    final foreground = color ?? palette.foregroundFor(brightness);
    final alert = session.hasBackgroundBlockedTab;
    final tabsLabel = '$count ${count == 1 ? 'tab' : 'tabs'}';
    final radius = BorderRadius.circular(terminalKeyRadius);
    return Tooltip(
      message: alert ? '$tabsLabel · a tab needs input' : tabsLabel,
      child: Semantics(
        button: true,
        label: alert
            ? 'Tabs, $count open, a tab needs input'
            : 'Tabs, $count open',
        child: ConstrainedBox(
          key: terminalTabCountButtonKey,
          constraints: const BoxConstraints(
            minWidth: terminalKeyMinWidth,
            minHeight: terminalKeyHeight,
            maxHeight: terminalKeyHeight,
          ),
          child: Material(
            type: MaterialType.transparency,
            // The keycap is painted as ink so the tap splash shows over it.
            child: Ink(
              decoration: terminalKeycapDecoration(palette, brightness),
              child: InkWell(
                onTap: onPressed,
                borderRadius: radius,
                child: Center(
                  widthFactor: 1,
                  child: TerminalTabBadge(
                    session: session,
                    palette: palette,
                    brightness: brightness,
                    foreground: foreground,
                    // The ring matches the keycap fill, so the dot cuts
                    // cleanly out of the keycap it sits on.
                    ring: terminalKeycapColor(palette, brightness),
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

  @override
  Widget build(BuildContext context) {
    if (session.tabs.length < 2 || !session.hasTabs) {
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
        unawaited(session.selectAdjacentTab(velocity < 0 ? 1 : -1));
      },
      child: child,
    );
  }
}

/// Opens the tab selector: the attached muxer's tabs as a bottom sheet.
Future<void> showTerminalTabSelector({
  required BuildContext context,
  required TerminalSessionController session,
  required AppPalette palette,
  required Brightness brightness,
}) {
  return showModalBottomSheet<void>(
    context: context,
    useSafeArea: true,
    isScrollControlled: true,
    showDragHandle: true,
    backgroundColor: palette.panelFor(brightness),
    builder: (context) => TerminalTabSelectorSheet(
      session: session,
      palette: palette,
      brightness: brightness,
    ),
  );
}

/// The tab selector's content: tabs only (no panes), grouped under compact
/// workspace headers when the muxer has workspaces (herdr), otherwise a flat
/// list. Tapping a tab selects it and closes the sheet; a tab closes from its
/// trailing button or a swipe; the footer opens a new tab.
class TerminalTabSelectorSheet extends StatelessWidget {
  const TerminalTabSelectorSheet({
    required this.session,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: session,
      builder: (context, _) {
        final tabs = session.tabs;
        final groups = groupTerminalTabs(tabs);
        final grouped = groups.length > 1 || groups.first.workspace.isNotEmpty;
        final maxHeight = MediaQuery.sizeOf(context).height * 0.7;
        return ConstrainedBox(
          key: terminalTabSelectorKey,
          constraints: BoxConstraints(maxHeight: maxHeight),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Padding(
                padding: const EdgeInsets.fromLTRB(20, 0, 20, 8),
                child: Text(
                  _title(session.muxer, tabs.length),
                  style: TextStyle(
                    color: palette.foregroundFor(brightness),
                    fontSize: 15,
                    fontWeight: FontWeight.w800,
                  ),
                ),
              ),
              Flexible(
                child: tabs.isEmpty
                    ? Padding(
                        padding: const EdgeInsets.all(20),
                        child: Text(
                          'No tabs',
                          style: TextStyle(
                            color: palette.mutedForegroundFor(brightness),
                          ),
                        ),
                      )
                    : ListView(
                        shrinkWrap: true,
                        padding: const EdgeInsets.symmetric(horizontal: 12),
                        children: [
                          for (final group in groups) ...[
                            if (grouped)
                              _WorkspaceHeader(
                                workspace: group.workspace,
                                palette: palette,
                                brightness: brightness,
                              ),
                            for (final tab in group.tabs)
                              _TabRow(
                                tab: tab,
                                palette: palette,
                                brightness: brightness,
                                onSelect: () {
                                  Navigator.of(context).pop();
                                  if (!tab.active) {
                                    unawaited(session.selectTab(tab.id));
                                  }
                                },
                                onClose: () =>
                                    unawaited(session.closeTab(tab.id)),
                              ),
                          ],
                        ],
                      ),
              ),
              Divider(height: 1, color: palette.hairlineFor(brightness)),
              SafeArea(
                top: false,
                child: Padding(
                  padding: const EdgeInsets.symmetric(
                    horizontal: 12,
                    vertical: 6,
                  ),
                  child: Align(
                    alignment: Alignment.centerLeft,
                    child: TextButton.icon(
                      key: terminalTabSelectorNewTabKey,
                      onPressed: () {
                        Navigator.of(context).pop();
                        // A herdr tab is opened in the active tab's workspace.
                        unawaited(
                          session.newTab(
                            workspace: session.activeTab?.workspace,
                          ),
                        );
                      },
                      icon: const Icon(Icons.add_rounded, size: 20),
                      label: const Text('New tab'),
                      style: TextButton.styleFrom(
                        foregroundColor: palette.accentFor(brightness),
                      ),
                    ),
                  ),
                ),
              ),
            ],
          ),
        );
      },
    );
  }

  static String _title(String muxer, int count) {
    final noun = count == 1 ? 'tab' : 'tabs';
    return muxer.isEmpty ? '$count $noun' : '$count $noun · $muxer';
  }
}

/// Tabs sharing one workspace, in first-seen order.
class TerminalTabGroup {
  const TerminalTabGroup(this.workspace, this.tabs);

  final String workspace;
  final List<TerminalTab> tabs;
}

/// Groups [tabs] by workspace, keeping the muxer's order inside each group and
/// the groups in the order their first tab appears. With no workspaces at all
/// the result is one group with an empty workspace — a flat list.
List<TerminalTabGroup> groupTerminalTabs(List<TerminalTab> tabs) {
  final order = <String>[];
  final byWorkspace = <String, List<TerminalTab>>{};
  for (final tab in tabs) {
    final list = byWorkspace.putIfAbsent(tab.workspace, () {
      order.add(tab.workspace);
      return [];
    });
    list.add(tab);
  }
  if (order.isEmpty) {
    return const [TerminalTabGroup('', [])];
  }
  return [
    for (final workspace in order)
      TerminalTabGroup(workspace, byWorkspace[workspace]!),
  ];
}

class _WorkspaceHeader extends StatelessWidget {
  const _WorkspaceHeader({
    required this.workspace,
    required this.palette,
    required this.brightness,
  });

  final String workspace;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.fromLTRB(8, 10, 8, 4),
      child: Text(
        workspace.isEmpty ? 'Other' : workspace,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: TextStyle(
          color: palette.mutedForegroundFor(brightness),
          fontSize: 11,
          fontWeight: FontWeight.w700,
          letterSpacing: 0.4,
        ),
      ),
    );
  }
}

class _TabRow extends StatelessWidget {
  const _TabRow({
    required this.tab,
    required this.palette,
    required this.brightness,
    required this.onSelect,
    required this.onClose,
  });

  final TerminalTab tab;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onSelect;
  final VoidCallback onClose;

  @override
  Widget build(BuildContext context) {
    final accent = palette.accentFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final title = tab.title.isEmpty ? tab.id : tab.title;
    final status = tab.status;
    final dotColor = status == null
        ? null
        : agentStatusColor(status.state, palette, brightness);
    final subtitle = agentStatusSubtitle(status);
    return Dismissible(
      key: ValueKey('dismiss:${tab.id}'),
      direction: DismissDirection.endToStart,
      onDismissed: (_) => onClose(),
      background: Container(
        alignment: Alignment.centerRight,
        padding: const EdgeInsets.only(right: 20),
        decoration: BoxDecoration(
          color: palette.dangerFor(brightness).withValues(alpha: 0.16),
          borderRadius: BorderRadius.circular(10),
        ),
        child: Icon(Icons.close_rounded, color: palette.dangerFor(brightness)),
      ),
      child: Padding(
        padding: const EdgeInsets.symmetric(vertical: 2),
        child: Material(
          color: tab.active
              ? accent.withValues(alpha: 0.14)
              : Colors.transparent,
          shape: RoundedRectangleBorder(
            borderRadius: BorderRadius.circular(10),
            side: tab.active
                ? BorderSide(color: accent.withValues(alpha: 0.55))
                : BorderSide.none,
          ),
          clipBehavior: Clip.antiAlias,
          child: InkWell(
            key: terminalTabRowKey(tab.id),
            onTap: onSelect,
            child: ConstrainedBox(
              constraints: const BoxConstraints(minHeight: 48),
              child: Row(
                children: [
                  const SizedBox(width: 12),
                  Icon(
                    tab.active
                        ? Icons.radio_button_checked_rounded
                        : Icons.tab_rounded,
                    size: 18,
                    color: tab.active ? accent : muted,
                  ),
                  const SizedBox(width: 12),
                  Expanded(
                    child: Padding(
                      padding: EdgeInsets.symmetric(
                        vertical: subtitle == null ? 0 : 6,
                      ),
                      child: Column(
                        mainAxisSize: MainAxisSize.min,
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Text(
                            title,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TextStyle(
                              color: foreground,
                              fontSize: 14,
                              fontWeight: tab.active
                                  ? FontWeight.w700
                                  : FontWeight.w500,
                            ),
                          ),
                          if (subtitle != null) ...[
                            const SizedBox(height: 2),
                            Text(
                              subtitle,
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TextStyle(
                                color: status!.isBlocked ? dotColor : muted,
                                fontSize: 12,
                                height: 1.2,
                              ),
                            ),
                          ],
                        ],
                      ),
                    ),
                  ),
                  if (dotColor != null) ...[
                    const SizedBox(width: 8),
                    Tooltip(
                      message: agentStatusLabel(status!),
                      child: AgentStatusDot(
                        key: terminalTabStatusDotKey(tab.id),
                        color: dotColor,
                      ),
                    ),
                  ],
                  IconButton(
                    key: terminalTabCloseKey(tab.id),
                    tooltip: 'Close tab',
                    onPressed: onClose,
                    icon: Icon(Icons.close_rounded, size: 18, color: muted),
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
