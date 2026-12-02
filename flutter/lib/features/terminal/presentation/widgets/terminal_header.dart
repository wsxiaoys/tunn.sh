import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// The header's Chat / Terminal view toggle.
const terminalChatToggleKey = Key('terminalChatToggle');

class TerminalHeader extends StatelessWidget {
  const TerminalHeader({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.onBack,
    this.onOpenFiles,
    this.onOpenTabs,
    this.inputLineActive = false,
    this.onToggleKeyboardCompose,
    this.onToggleChat,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onBack;

  /// Opens the in-terminal files panel; null hides the button (an older node
  /// without the files capability).
  final VoidCallback? onOpenFiles;

  /// Opens the tab selector. The `[N]` button lives in the bottom key bar;
  /// while a muxer reports tabs, a horizontal swipe on the header switches to
  /// the previous / next tab. Null disables the swipe.
  final VoidCallback? onOpenTabs;

  /// Whether the Input line (soft-keyboard-free compose field) is active; the
  /// button is tinted with the accent while it is.
  final bool inputLineActive;

  /// The input-line toggle: shows or hides the Input line. Null hides the
  /// button.
  final VoidCallback? onToggleKeyboardCompose;

  /// Switches between the terminal and the Chat view. The button shows only
  /// while the focused tab (or the plain shell) runs a coding agent, or while
  /// the Chat view is open; null hides it.
  final VoidCallback? onToggleChat;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final route = session.tunnelRoute;
    final onOpenTabs = this.onOpenTabs;
    final onToggleChat = this.onToggleChat;
    final chatView = session.isChatView;
    final showChatToggle =
        onToggleChat != null &&
        (chatView || session.activeHarness.isNotEmpty);
    final header = Container(
      // Web parity: no vertical padding — the 48px primary row and the 24px
      // meta row carry their own breathing room, so the header stays 72px tall.
      padding: const EdgeInsets.fromLTRB(4, 0, 6, 0),
      decoration: BoxDecoration(
        color: palette.canvasFor(brightness),
        border: Border(
          bottom: BorderSide(color: palette.hairlineFor(brightness)),
        ),
      ),
      child: Column(
        mainAxisSize: MainAxisSize.min,
        children: [
          // The 40x40 actions set the floor, so the row is exactly 40px; with the
          // 16px meta row this puts the gap between the title and the info text
          // at ~11px (operator's 8–12 target), tighter than web's 48+24.
          SizedBox(
            height: 40,
            child: Row(
              children: [
                _HeaderButton(
                  tooltip: 'Room',
                  icon: Icons.arrow_back_rounded,
                  color: foreground,
                  onPressed: onBack,
                ),
                Expanded(
                  child: Row(
                    children: [
                      Flexible(
                        child: Text(
                          session.title,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            color: foreground,
                            fontWeight: FontWeight.w800,
                            fontSize: 15,
                            letterSpacing: -0.1,
                          ),
                        ),
                      ),
                      if (route != null) ...[
                        const SizedBox(width: 8),
                        TunnelRouteChip(
                          route: route,
                          palette: palette,
                          brightness: brightness,
                        ),
                      ],
                    ],
                  ),
                ),
                if (onToggleKeyboardCompose != null)
                  _HeaderButton(
                    tooltip: inputLineActive ? 'Hide input line' : 'Input line',
                    icon: Icons.edit_note_rounded,
                    color: inputLineActive
                        ? palette.accentFor(brightness)
                        : foreground,
                    onPressed: onToggleKeyboardCompose,
                  ),
                if (showChatToggle)
                  _HeaderButton(
                    key: terminalChatToggleKey,
                    tooltip: chatView ? 'Terminal' : 'Chat',
                    icon: chatView
                        ? Icons.terminal_rounded
                        : Icons.chat_bubble_outline_rounded,
                    // The bubble glyph's ink sits high in its em box, so beside
                    // the box-shaped actions it reads as floating. Nudge the
                    // chat-state icon down to line its mass up with them; the
                    // terminal-state glyph is already centred and stays put.
                    iconOffsetY: chatView ? 0 : 2,
                    color: foreground,
                    onPressed: onToggleChat,
                  ),
                if (onOpenFiles != null)
                  _HeaderButton(
                    tooltip: 'Files',
                    icon: Icons.folder_open_rounded,
                    color: foreground,
                    onPressed: onOpenFiles,
                  ),
              ],
            ),
          ),
          // The slim second row (web's `termmeta`): where the shell is and what
          // the machine is doing. It shares this header's single bottom hairline
          // instead of drawing its own bordered strip.
          TerminalMetaRow(
            session: session,
            palette: palette,
            brightness: brightness,
          ),
        ],
      ),
    );
    if (onOpenTabs == null) {
      return header;
    }
    return TerminalTabSwipeDetector(session: session, child: header);
  }
}

/// The live-path label for a [TunnelRoute]: the route-kind vocabulary mapped to
/// the compact English labels the header shows, with the measured RTT appended
/// when the path carries one (the central relay does not).
String tunnelRouteLabel(TunnelRoute route) {
  final base = switch (route.kind) {
    TunnelRouteKind.direct => 'Direct',
    // A WAN hole-punched link is still a direct link to the user, so it folds
    // into the same label; only the transport underneath differs.
    TunnelRouteKind.directWan => 'Direct',
    TunnelRouteKind.peerRelay => 'Peer relay',
    TunnelRouteKind.relay => 'Relay',
    // An unknown kind is a vocabulary the client does not know yet; show it
    // verbatim rather than hiding a real route.
    _ => route.kind,
  };
  return route.rtt > Duration.zero
      ? '$base · ${route.rtt.inMilliseconds}ms'
      : base;
}

/// The plain shell's agent status item in [TerminalMetaRow].
const terminalAgentStatusKey = Key('terminalAgentStatus');

/// The skeleton shown in [TerminalMetaRow]'s reserved slot while the session
/// is connecting or dropped; it is replaced by the live row on connect.
const terminalMetaSkeletonKey = Key('terminalMetaSkeleton');

/// The slim second row of [TerminalHeader]: the shell's folder and git branch on
/// the left, the node's cpu/mem/disk sample on the right (web's `termmeta`). Its
/// 18px slot (13px content + 5px resting space) is reserved in EVERY state, so
/// the header is a constant height; while the session is not connected the slot
/// carries a [terminalMetaSkeletonKey] skeleton instead of live values.
class TerminalMetaRow extends StatelessWidget {
  const TerminalMetaRow({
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
    if (!session.isConnected) {
      return _MetaSkeleton(palette: palette, brightness: brightness);
    }
    final cwd = session.cwd;
    // A plain shell's agent status (OSC 7501) rides in this row, so it never
    // costs a new one; an idle or absent status draws nothing. With a muxer
    // the per-tab statuses live on the `[N]` button and tab selector instead.
    final agent = session.hasTabs ? null : session.agentStatus;
    final agentColor = agent == null
        ? null
        : agentStatusColor(agent.state, palette, brightness);
    // A phone-width row cannot fit the agent's line, the folder and the branch
    // legibly, so the branch steps aside while the agent has something to say.
    final branch = agentColor != null ? null : session.gitBranch;
    // While the resume link is detached the cwd/stats polls time out and are
    // swallowed by design, so the last sample is frozen, not live: dim the row
    // and show the stats as unknown ("—") rather than presenting stale numbers
    // as current.
    final stale = session.linkReconnecting;
    final stats = stale ? null : session.nodeStats;

    final muted = palette.mutedForegroundFor(brightness);
    final textStyle = TextStyle(
      color: muted,
      fontSize: 11,
      height: 1.1,
      fontFeatures: const [FontFeature.tabularFigures()],
    );

    return Opacity(
      // A detached link leaves the last sample frozen; dimming the row marks it
      // as stale without hiding where the shell was.
      opacity: stale ? 0.45 : 1,
      child: Padding(
        // Web's `.termmeta` indents the meta text past the primary row's
        // actions; the bottom padding is the resting space beneath the info text.
        padding: const EdgeInsets.only(left: 8, right: 8, bottom: 5),
        child: SizedBox(
          // The info row's box is exactly its content height, so it rides at the
          // top of the row and the Padding's bottom is the space below it.
          height: 13,
          child: Row(
            // The stats are pushed to the right edge and may scale down when the
            // row is tight; the left side ellipsizes, so the row never overflows.
            mainAxisAlignment: MainAxisAlignment.spaceBetween,
            children: [
              Expanded(
                child: Row(
                  children: [
                    if (agent != null && agentColor != null) ...[
                      // The agent's line is the actionable part of the row,
                      // so it takes the larger share before the folder.
                      Flexible(
                        flex: 2,
                        child: _AgentStatusItem(
                          key: terminalAgentStatusKey,
                          status: agent,
                          color: agentColor,
                          textStyle: textStyle,
                        ),
                      ),
                      if (cwd != null || branch != null)
                        const SizedBox(width: 10),
                    ],
                    if (cwd != null)
                      _CwdLabel(cwd: cwd, color: muted, textStyle: textStyle),
                    if (cwd != null && branch != null)
                      const SizedBox(width: 10),
                    if (branch != null)
                      Flexible(
                        child: _StatusItem(
                          icon: Icons.call_split_rounded,
                          label: branch,
                          color: muted,
                          textStyle: textStyle,
                        ),
                      ),
                  ],
                ),
              ),
              Flexible(
                child: FittedBox(
                  fit: BoxFit.scaleDown,
                  child: _StatsRow(
                    stats: stats,
                    palette: palette,
                    brightness: brightness,
                    textStyle: textStyle,
                  ),
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

/// The reserved-slot placeholder for a connecting (or dropped) session. It
/// occupies exactly the live row's 18px box (13px content + 5px bottom padding)
/// so the header never resizes, and hints the live layout with two muted bars on
/// the left (cwd, branch) and three on the right (cpu, mem, disk). Static and
/// dependency-free; it carries no text.
class _MetaSkeleton extends StatelessWidget {
  const _MetaSkeleton({required this.palette, required this.brightness});

  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final color = palette.hairlineFor(brightness);
    return Padding(
      padding: const EdgeInsets.only(left: 8, right: 8, bottom: 5),
      child: SizedBox(
        height: 13,
        child: Row(
          key: terminalMetaSkeletonKey,
          mainAxisAlignment: MainAxisAlignment.spaceBetween,
          children: [
            Row(
              mainAxisSize: MainAxisSize.min,
              children: [
                _SkeletonBar(width: 52, color: color),
                const SizedBox(width: 6),
                _SkeletonBar(width: 34, color: color),
              ],
            ),
            Row(
              mainAxisSize: MainAxisSize.min,
              children: [
                _SkeletonBar(width: 18, color: color),
                const SizedBox(width: 10),
                _SkeletonBar(width: 18, color: color),
                const SizedBox(width: 10),
                _SkeletonBar(width: 18, color: color),
              ],
            ),
          ],
        ),
      ),
    );
  }
}

/// One rounded bar of a [_MetaSkeleton].
class _SkeletonBar extends StatelessWidget {
  const _SkeletonBar({required this.width, required this.color});

  final double width;
  final Color color;

  @override
  Widget build(BuildContext context) {
    return Container(
      width: width,
      height: 8,
      decoration: BoxDecoration(
        color: color,
        borderRadius: BorderRadius.circular(4),
      ),
    );
  }
}

/// The basename of a shell path: `~` and `/` stay as-is, a trailing slash is
/// dropped.
String statusBarBaseName(String path) {
  if (path.isEmpty) {
    return path;
  }
  var trimmed = path;
  while (trimmed.length > 1 && trimmed.endsWith('/')) {
    trimmed = trimmed.substring(0, trimmed.length - 1);
  }
  if (trimmed == '/') {
    return '/';
  }
  final slash = trimmed.lastIndexOf('/');
  return slash == -1 ? trimmed : trimmed.substring(slash + 1);
}

class _CwdLabel extends StatelessWidget {
  const _CwdLabel({
    required this.cwd,
    required this.color,
    required this.textStyle,
  });

  final String cwd;
  final Color color;
  final TextStyle textStyle;

  Future<void> _copy(BuildContext context) async {
    await Clipboard.setData(ClipboardData(text: cwd));
    if (!context.mounted) {
      return;
    }
    ScaffoldMessenger.of(context).showSnackBar(
      const SnackBar(
        content: Text('Copied path'),
        duration: Duration(seconds: 1),
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    return Flexible(
      child: Tooltip(
        message: cwd,
        child: InkWell(
          onTap: () => _copy(context),
          borderRadius: BorderRadius.circular(4),
          child: Padding(
            padding: const EdgeInsets.symmetric(horizontal: 2),
            child: _StatusItem(
              icon: Icons.folder_outlined,
              label: statusBarBaseName(cwd),
              color: color,
              textStyle: textStyle,
            ),
          ),
        ),
      ),
    );
  }
}

class _StatusItem extends StatelessWidget {
  const _StatusItem({
    required this.icon,
    required this.label,
    required this.color,
    required this.textStyle,
  });

  final IconData icon;
  final String label;
  final Color color;
  final TextStyle textStyle;

  @override
  Widget build(BuildContext context) {
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        Icon(icon, size: 13, color: color),
        const SizedBox(width: 4),
        Flexible(
          child: Text(
            label,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: textStyle,
          ),
        ),
      ],
    );
  }
}

/// A dot in the agent's state colour and its short label, e.g. `● Allow git
/// push?`. The label takes the state colour only while blocked, so a working
/// or finished agent stays as quiet as the rest of the row.
class _AgentStatusItem extends StatelessWidget {
  const _AgentStatusItem({
    required this.status,
    required this.color,
    required this.textStyle,
    super.key,
  });

  final AgentStatus status;
  final Color color;
  final TextStyle textStyle;

  @override
  Widget build(BuildContext context) {
    final label = agentStatusLabel(status);
    return Tooltip(
      message: label,
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          AgentStatusDot(color: color, size: 7),
          const SizedBox(width: 5),
          Flexible(
            child: Text(
              label,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: status.isBlocked
                  ? textStyle.copyWith(
                      color: color,
                      fontWeight: FontWeight.w600,
                    )
                  : textStyle,
            ),
          ),
        ],
      ),
    );
  }
}

class _StatsRow extends StatelessWidget {
  const _StatsRow({
    required this.stats,
    required this.palette,
    required this.brightness,
    required this.textStyle,
  });

  final NodeStats? stats;
  final AppPalette palette;
  final Brightness brightness;
  final TextStyle textStyle;

  @override
  Widget build(BuildContext context) {
    final entries = <(String, int?)>[
      ('cpu', stats?.cpu),
      ('mem', stats?.mem),
      ('disk', stats?.disk),
    ];
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        for (var i = 0; i < entries.length; i++) ...[
          if (i > 0) const SizedBox(width: 10),
          _StatChip(
            label: entries[i].$1,
            value: entries[i].$2,
            palette: palette,
            brightness: brightness,
            textStyle: textStyle,
          ),
        ],
      ],
    );
  }
}

class _StatChip extends StatelessWidget {
  const _StatChip({
    required this.label,
    required this.value,
    required this.palette,
    required this.brightness,
    required this.textStyle,
  });

  final String label;
  final int? value;
  final AppPalette palette;
  final Brightness brightness;
  final TextStyle textStyle;

  @override
  Widget build(BuildContext context) {
    final known = value != null && value! >= 0;
    // Near-saturation draws the eye without shouting; a low/unknown value stays muted.
    final valueColor = known && value! >= 90
        ? palette.warningFor(brightness)
        : textStyle.color;
    return Text.rich(
      TextSpan(
        children: [
          TextSpan(text: '$label '),
          TextSpan(
            text: known ? '$value%' : '—',
            style: TextStyle(
              color: valueColor,
              fontWeight: known ? FontWeight.w600 : FontWeight.w400,
            ),
          ),
        ],
      ),
      style: textStyle,
    );
  }
}

/// A slim header action: web's 40x40 `.tb` button, sized down from Material's
/// 48px tap target so the header row stays compact (matching `app.tunn.sh`).
class _HeaderButton extends StatelessWidget {
  const _HeaderButton({
    required this.tooltip,
    required this.icon,
    required this.color,
    required this.onPressed,
    this.iconOffsetY = 0,
    super.key,
  });

  final String tooltip;
  final IconData icon;
  final Color color;
  final VoidCallback? onPressed;

  /// Pushes the glyph down by this many pixels; for an icon whose optical mass
  /// sits above its box centre (the chat bubble), so it can be nudged onto the
  /// same line as the box-shaped header actions beside it.
  final double iconOffsetY;

  @override
  Widget build(BuildContext context) {
    return IconButton(
      tooltip: tooltip,
      color: color,
      iconSize: 22,
      icon: Transform.translate(
        offset: Offset(0, iconOffsetY),
        child: Icon(icon),
      ),
      onPressed: onPressed,
      style: IconButton.styleFrom(
        minimumSize: const Size(40, 40),
        padding: EdgeInsets.zero,
        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
      ),
    );
  }
}

/// A compact pill showing which route the live session is on. It rebuilds in
/// place when the controller's route changes (a background upgrade), so the
/// label moves from Relay to Direct without the header remounting.
class TunnelRouteChip extends StatelessWidget {
  const TunnelRouteChip({
    required this.route,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final TunnelRoute route;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final color = switch (route.kind) {
      TunnelRouteKind.direct ||
      TunnelRouteKind.directWan => palette.accentFor(brightness),
      TunnelRouteKind.peerRelay => palette.warningFor(brightness),
      _ => palette.mutedForegroundFor(brightness),
    };
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 1.5),
      decoration: BoxDecoration(
        color: color.withValues(alpha: 0.14),
        borderRadius: BorderRadius.circular(6),
        border: Border.all(color: color.withValues(alpha: 0.35)),
      ),
      child: Text(
        tunnelRouteLabel(route),
        style: TextStyle(
          color: color,
          fontSize: 10.5,
          fontWeight: FontWeight.w600,
          height: 1.1,
        ),
      ),
    );
  }
}
