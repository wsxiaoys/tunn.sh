import 'dart:async';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// The `[N]` tab button.
const terminalTabCountButtonKey = Key('terminalTabCountButton');

/// The Chat composer's `[N]` button: a pill sized like the capsule beside it
/// (34pt inside a 48pt slot, a 7pt inset all round so it shares the capsule's
/// centre line), holding a stacked-tabs glyph and the count. One fixed width
/// for every count, so the field beside it never moves.
const double _composerTabChipHeight = 34;
const double _composerTabChipWidth = 56;
const double _composerTabChipInset = 7;

/// The button's hit slot: the capsule's full height, the chip plus the same
/// 7pt inset all round so the chip centres in its own 48pt tap target.
const double _composerTabSlotHeight = 48;
const double _composerTabSlotWidth =
    2 * _composerTabChipInset + _composerTabChipWidth;

/// The tab selector bottom sheet.
const terminalTabSelectorKey = Key('terminalTabSelector');

/// The sheet's `+ New tab` footer action.
const terminalTabSelectorNewTabKey = Key('terminalTabSelectorNewTab');

/// One workspace group's `+` in the sheet: opens a tab in that workspace.
Key terminalTabSelectorGroupNewTabKey(String workspace) =>
    Key('terminalTabSelectorGroupNew:$workspace');

/// One row of the new-tab picker: `''` is the Plain shell row, any other value
/// one entry of the Agent dropdown.
Key terminalNewTabHarnessKey(String harness) =>
    Key('terminalNewTabHarness:$harness');

/// The Agent row of the new-tab picker: opens a tab with the default agent.
const terminalNewTabAgentKey = Key('terminalNewTabAgent');

/// The Agent row's dropdown toggle: reveals the agent list.
const terminalNewTabAgentMenuKey = Key('terminalNewTabAgentMenu');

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
/// coral corner dot when a background tab's agent is blocked. The key bar's
/// `[N]` keycap; the Chat composer draws its own chip
/// ([TerminalTabCountButton]).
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

  /// The badge's box metrics. The key bar's `[N]` keeps the small defaults; the
  /// Chat composer scales them up so the count matches its row.
  final double height;
  final double minWidth;
  final double radius;
  final double fontSize;

  /// The horizontal padding inside the badge's border.
  final double padding;

  @override
  Widget build(BuildContext context) {
    final count = session.tabs.length;
    final badge = Container(
      constraints: BoxConstraints(minWidth: minWidth),
      height: height,
      padding: EdgeInsets.symmetric(horizontal: padding),
      alignment: Alignment.center,
      decoration: BoxDecoration(
        borderRadius: BorderRadius.circular(radius),
        border: Border.all(color: foreground, width: 1.6),
      ),
      child: Text(
        count > 99 ? '99+' : '$count',
        style: TextStyle(
          color: foreground,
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

/// The Chat composer's `[N]`: an independent tinted pill beside the input
/// capsule — a stacked-tabs glyph and the tab count — so it reads as its own
/// button and says what it opens.
/// Renders nothing for a plain shell or a muxer with no tabs, so it never costs
/// a pixel when there is nothing to switch to.
class TerminalTabCountButton extends StatelessWidget {
  const TerminalTabCountButton({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.onPressed,
    required this.surface,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onPressed;

  /// The surface the button sits on (the composer panel's fill, since the
  /// button is beside the capsule rather than inside it). The chip's own tint
  /// is drawn over it, and the alert dot's ring matches it so the dot cuts
  /// cleanly out of the chip's corner.
  final Color surface;

  @override
  Widget build(BuildContext context) {
    if (!session.hasTabs) {
      return const SizedBox.shrink();
    }
    final foreground = palette.foregroundFor(brightness);
    final alert = session.hasBackgroundBlockedTab;
    final count = session.tabs.length;
    final tabsLabel = '$count ${count == 1 ? 'tab' : 'tabs'}';
    final chip = Container(
      width: _composerTabChipWidth,
      height: _composerTabChipHeight,
      padding: const EdgeInsets.symmetric(horizontal: 9),
      decoration: BoxDecoration(
        color: Color.alphaBlend(foreground.withValues(alpha: 0.09), surface),
        borderRadius: BorderRadius.circular(_composerTabChipHeight / 2),
      ),
      child: Row(
        // Centred in the fixed-width chip, so one digit sits balanced and
        // `99+` still fits.
        mainAxisAlignment: MainAxisAlignment.center,
        children: [
          // Stacked windows: the chip is a tab switcher, not a stepper.
          Icon(
            Icons.filter_none_rounded,
            size: 13,
            color: foreground.withValues(alpha: 0.7),
          ),
          const SizedBox(width: 6),
          Flexible(
            child: FittedBox(
              // `99+` is the widest count; it shrinks rather than widening
              // the chip, so every count leaves the field where it is.
              fit: BoxFit.scaleDown,
              alignment: Alignment.centerLeft,
              child: Text(
                count > 99 ? '99+' : '$count',
                maxLines: 1,
                style: TextStyle(
                  color: foreground,
                  fontSize: 14,
                  height: 1,
                  fontWeight: FontWeight.w600,
                  fontFeatures: const [FontFeature.tabularFigures()],
                ),
              ),
            ),
          ),
        ],
      ),
    );
    return Tooltip(
      message: alert ? '$tabsLabel · a tab needs input' : tabsLabel,
      child: Semantics(
        button: true,
        label: alert
            ? 'Tabs, $count open, a tab needs input'
            : 'Tabs, $count open',
        child: Material(
          type: MaterialType.transparency,
          child: InkWell(
            key: terminalTabCountButtonKey,
            onTap: onPressed,
            customBorder: const StadiumBorder(),
            // The whole capsule-height slot is the hit target; the chip sits
            // in it concentric with the capsule's rounded end.
            child: SizedBox(
              width: _composerTabSlotWidth,
              height: _composerTabSlotHeight,
              child: Padding(
                // Centred in its own 48pt slot: the slot is 48pt tall and the
                // chip 34pt, so a 7pt inset on all sides.
                padding: const EdgeInsets.symmetric(
                  horizontal: _composerTabChipInset,
                ),
                child: Align(
                  // Centred vertically and left-aligned at the 7pt inset, so
                  // the chip sits concentric in its 48pt tap target.
                  alignment: Alignment.centerLeft,
                  child: Stack(
                    clipBehavior: Clip.none,
                    children: [
                      chip,
                      if (alert)
                        Positioned(
                          // Centred on the chip's rounded end at 45°, so the
                          // dot bites the chip it annotates.
                          top: -1,
                          right: -1,
                          child: AgentStatusDot(
                            key: terminalTabAlertDotKey,
                            color: agentStatusColor(
                              AgentState.blocked,
                              palette,
                              brightness,
                            )!,
                            size: 10,
                            ring: surface,
                          ),
                        ),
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

/// One choice of the new-tab picker's Agent dropdown: the wire [harness] value
/// (`claude` / `codex` / `opencode` / `pi` / `antigravity`) and its menu
/// [label].
class TerminalHarnessChoice {
  const TerminalHarnessChoice(this.harness, this.label);

  final String harness;
  final String label;
}

/// The coding agents a new tab can start. Claude leads the list so it is the
/// default when the node reports no agent in any tab; the rest follow
/// alphabetical by label, the order the Agent dropdown falls back to. The wire
/// values are the node's fixed launch list.
const terminalNewTabHarnesses = <TerminalHarnessChoice>[
  TerminalHarnessChoice('claude', 'Claude Code'),
  TerminalHarnessChoice('antigravity', 'Antigravity'),
  TerminalHarnessChoice('codex', 'Codex'),
  TerminalHarnessChoice('opencode', 'OpenCode'),
  TerminalHarnessChoice('pi', 'Pi'),
];

/// The launchable harnesses for [session]: the node's advertised installed list
/// when present, or the static 5-item fallback for older nodes that omit
/// `harnesses`.
List<TerminalHarnessChoice> _harnessChoices(TerminalSessionController session) {
  final reported = session.availableHarnesses;
  if (reported.isEmpty) {
    return terminalNewTabHarnesses;
  }
  return [for (final h in reported) TerminalHarnessChoice(h.id, h.label)];
}

/// The agent a new tab starts by default: the coding agent detected across the
/// node's tabs — the focused tab first, then the rest in order — or the first
/// available agent when none is detected.
TerminalHarnessChoice defaultNewTabHarness(TerminalSessionController session) {
  final choices = _harnessChoices(session);
  final focused = session.activeTab?.harness ?? '';
  if (focused.isNotEmpty) {
    return _agentChoice(focused, choices);
  }
  for (final tab in session.tabs) {
    if (tab.harness.isNotEmpty) {
      return _agentChoice(tab.harness, choices);
    }
  }
  return choices.first;
}

/// The dropdown entry for [harness], or the first agent when the node reports
/// an agent the client cannot launch.
TerminalHarnessChoice _agentChoice(
  String harness,
  List<TerminalHarnessChoice> choices,
) => choices.firstWhere(
  (choice) => choice.harness == harness,
  orElse: () => choices.first,
);

/// Asks which harness to start in the new tab, returning its wire value (`''`
/// for a plain shell, else an agent) or null when the picker is dismissed.
Future<String?> showTerminalNewTabHarnessPicker({
  required BuildContext context,
  required TerminalSessionController session,
  required AppPalette palette,
  required Brightness brightness,
}) {
  return showModalBottomSheet<String>(
    context: context,
    useSafeArea: true,
    isScrollControlled: true,
    showDragHandle: true,
    backgroundColor: palette.panelFor(brightness),
    builder: (context) => _HarnessPickerSheet(
      session: session,
      palette: palette,
      brightness: brightness,
    ),
  );
}

/// The new-tab menu: a Plain shell row, then an Agent row that starts
/// [defaultNewTabHarness] with a dropdown for the remaining agents.
class _HarnessPickerSheet extends StatefulWidget {
  const _HarnessPickerSheet({
    required this.session,
    required this.palette,
    required this.brightness,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;

  @override
  State<_HarnessPickerSheet> createState() => _HarnessPickerSheetState();
}

class _HarnessPickerSheetState extends State<_HarnessPickerSheet> {
  bool _agentMenuOpen = false;

  @override
  Widget build(BuildContext context) {
    final foreground = widget.palette.foregroundFor(widget.brightness);
    final muted = widget.palette.mutedForegroundFor(widget.brightness);
    final choices = _harnessChoices(widget.session);
    final defaultAgent = defaultNewTabHarness(widget.session);
    // The default leads the dropdown; the rest keep the node's order.
    final agents = <TerminalHarnessChoice>[
      defaultAgent,
      for (final choice in choices)
        if (choice.harness != defaultAgent.harness) choice,
    ];
    final rowStyle = TextStyle(
      color: foreground,
      fontSize: 14,
      fontWeight: FontWeight.w600,
    );
    // The modal sheet's surface bleeds behind the home indicator, so the
    // content insets its own bottom to keep the last row clear of it.
    return SafeArea(
      top: false,
      child: SingleChildScrollView(
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Padding(
              padding: const EdgeInsets.fromLTRB(20, 0, 20, 4),
              child: Text(
                'New tab',
                style: TextStyle(
                  color: foreground,
                  fontSize: 15,
                  fontWeight: FontWeight.w800,
                ),
              ),
            ),
            ListTile(
              key: terminalNewTabHarnessKey(''),
              leading: Icon(Icons.terminal_rounded, size: 20, color: muted),
              title: Text('Plain shell', style: rowStyle),
              onTap: () => Navigator.of(context).pop(''),
            ),
            ListTile(
              key: terminalNewTabAgentKey,
              leading: Icon(
                Icons.smart_toy_outlined,
                size: 20,
                color: foreground,
              ),
              title: Text('Agent', style: rowStyle),
              trailing: Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  Text(
                    defaultAgent.label,
                    style: TextStyle(color: muted, fontSize: 13),
                  ),
                  IconButton(
                    key: terminalNewTabAgentMenuKey,
                    icon: Icon(
                      _agentMenuOpen
                          ? Icons.expand_less_rounded
                          : Icons.expand_more_rounded,
                      size: 20,
                      color: muted,
                    ),
                    tooltip: 'Choose agent',
                    onPressed: () =>
                        setState(() => _agentMenuOpen = !_agentMenuOpen),
                  ),
                ],
              ),
              onTap: () => Navigator.of(context).pop(defaultAgent.harness),
            ),
            if (_agentMenuOpen)
              for (final choice in agents)
                ListTile(
                  key: terminalNewTabHarnessKey(choice.harness),
                  contentPadding: const EdgeInsets.only(left: 56, right: 20),
                  title: Text(choice.label, style: rowStyle),
                  trailing: choice.harness == defaultAgent.harness
                      ? Icon(Icons.check_rounded, size: 18, color: muted)
                      : null,
                  onTap: () => Navigator.of(context).pop(choice.harness),
                ),
            const SizedBox(height: 12),
          ],
        ),
      ),
    );
  }
}

/// The tab selector's content: tabs only (no panes), grouped under compact
/// workspace headers when the muxer has workspaces (herdr), otherwise a flat
/// list. Tapping a tab selects it and closes the sheet; a tab closes from its
/// trailing button or a swipe. The footer opens a new tab in the flat list;
/// against workspaces each group header carries the `+` that opens one in
/// that workspace. Both ask for a harness first.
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

  /// Asks which harness to start, then opens the tab and closes the sheet.
  /// Dismissing the picker leaves the sheet open and creates nothing.
  Future<void> _newTab(BuildContext context, {String? workspace}) async {
    final harness = await showTerminalNewTabHarnessPicker(
      context: context,
      session: session,
      palette: palette,
      brightness: brightness,
    );
    if (harness == null || !context.mounted) {
      return;
    }
    Navigator.of(context).pop();
    unawaited(session.newTab(workspace: workspace, harness: harness));
  }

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
                        // A grouped list has no footer, so its last row must
                        // clear the home indicator itself; the flat list's
                        // footer already carries that inset. An explicit
                        // padding disables ListView's automatic
                        // MediaQuery.padding bottom, so add it back here.
                        padding: EdgeInsets.fromLTRB(
                          12,
                          0,
                          12,
                          grouped
                              ? 12 + MediaQuery.paddingOf(context).bottom
                              : 0,
                        ),
                        children: [
                          for (final group in groups) ...[
                            if (grouped)
                              _WorkspaceHeader(
                                workspace: group.workspace,
                                label: group.label,
                                palette: palette,
                                brightness: brightness,
                                onNewTab: () => unawaited(
                                  _newTab(context, workspace: group.workspace),
                                ),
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
              // A grouped list opens tabs from each group's `+`; only the flat
              // list (a muxer without workspaces) needs the footer.
              if (!grouped) ...[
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
                        onPressed: () => unawaited(
                          _newTab(
                            context,
                            workspace: session.activeTab?.workspace,
                          ),
                        ),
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
  const TerminalTabGroup(this.workspace, this.tabs, {this.label = ''});

  /// The opaque herdr workspace id; empty in a flat list.
  final String workspace;

  /// The workspace's human label, taken from the first tab that carries one;
  /// empty when herdr reports none for the workspace.
  final String label;

  final List<TerminalTab> tabs;
}

/// Groups [tabs] by workspace, keeping the muxer's order inside each group and
/// the groups in the order their first tab appears. With no workspaces at all
/// the result is one group with an empty workspace — a flat list.
List<TerminalTabGroup> groupTerminalTabs(List<TerminalTab> tabs) {
  final order = <String>[];
  final byWorkspace = <String, List<TerminalTab>>{};
  final labels = <String, String>{};
  for (final tab in tabs) {
    final list = byWorkspace.putIfAbsent(tab.workspace, () {
      order.add(tab.workspace);
      return [];
    });
    if ((labels[tab.workspace] ?? '').isEmpty &&
        tab.workspaceLabel.isNotEmpty) {
      labels[tab.workspace] = tab.workspaceLabel;
    }
    list.add(tab);
  }
  if (order.isEmpty) {
    return const [TerminalTabGroup('', [])];
  }
  return [
    for (final workspace in order)
      TerminalTabGroup(
        workspace,
        byWorkspace[workspace]!,
        label: labels[workspace] ?? '',
      ),
  ];
}

class _WorkspaceHeader extends StatelessWidget {
  const _WorkspaceHeader({
    required this.workspace,
    required this.label,
    required this.palette,
    required this.brightness,
    required this.onNewTab,
  });

  final String workspace;

  /// The workspace's human label; the opaque [workspace] id is the fallback,
  /// and `Other` the last resort for a tab in no workspace at all.
  final String label;

  final AppPalette palette;
  final Brightness brightness;

  /// Opens a new tab in this workspace.
  final VoidCallback onNewTab;

  @override
  Widget build(BuildContext context) {
    final text = label.isNotEmpty
        ? label
        : (workspace.isEmpty ? 'Other' : workspace);
    return Padding(
      padding: const EdgeInsets.fromLTRB(8, 10, 4, 4),
      child: Row(
        children: [
          Expanded(
            child: Text(
              text,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: palette.mutedForegroundFor(brightness),
                fontSize: 11,
                fontWeight: FontWeight.w700,
                letterSpacing: 0.4,
              ),
            ),
          ),
          IconButton(
            key: terminalTabSelectorGroupNewTabKey(workspace),
            tooltip: 'New tab in $text',
            onPressed: onNewTab,
            iconSize: 18,
            visualDensity: VisualDensity.compact,
            padding: EdgeInsets.zero,
            constraints: const BoxConstraints(minWidth: 32, minHeight: 32),
            icon: Icon(Icons.add_rounded, color: palette.accentFor(brightness)),
          ),
        ],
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
    // A placeholder for a tab the node has not created yet has no muxer id to
    // close: it can be neither swiped away nor closed until the reply lands.
    final pending = TerminalSessionController.isPendingTabId(tab.id);
    return Dismissible(
      key: ValueKey('dismiss:${tab.id}'),
      direction: pending ? DismissDirection.none : DismissDirection.endToStart,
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
                    onPressed: pending ? null : onClose,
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
