import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

class TerminalHeader extends StatelessWidget {
  const TerminalHeader({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.onBack,
    this.backTooltip = 'Room',
    this.onOpenFiles,
    this.onOpenTabs,
    this.onTapResuming,
    this.autoResize = false,
    this.onToggleAutoResize,
    this.inputLineActive = false,
    this.onToggleKeyboardCompose,
    this.agentWebActive = false,
    this.onToggleAgentWeb,
    this.onReloadAgentWeb,
    super.key,
  });

  /// Key for the 1-tap Terminal <-> Standalone Chat WebView toggle button.
  static const Key agentWebToggleKey = Key('terminal_header_agent_web_toggle');

  /// Key for the Chat WebView reload button shown while [agentWebActive] is
  /// true.
  static const Key agentWebReloadKey = Key('terminal_header_agent_web_reload');

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onBack;

  /// Tooltip for the header back button (e.g. `'Inbox'` or `'Room'`).
  final String backTooltip;

  /// Opens the in-terminal files panel; null hides the button (an older node
  /// without the files capability).
  final VoidCallback? onOpenFiles;

  /// Opens the tab selector. The `[N]` button lives in the bottom key bar;
  /// while a muxer reports tabs, a horizontal swipe on the header switches to
  /// the previous / next tab. Null disables the swipe.
  final VoidCallback? onOpenTabs;

  /// Opens the recovery sheet when the user taps the header's yellow `Resuming`
  /// chip while the transport link is detached.
  final VoidCallback? onTapResuming;

  /// Whether the terminal auto-resizes to fit the mobile viewport width. When
  /// true, the button is tinted with the accent; when false (the default), the
  /// terminal keeps a locked wide width with horizontal panning.
  final bool autoResize;

  /// Toggles terminal auto-resize (fit width vs. locked wide pan). Null hides
  /// the button.
  final VoidCallback? onToggleAutoResize;

  /// Whether the Input line (soft-keyboard-free compose field) is active; the
  /// button is tinted with the accent while it is.
  final bool inputLineActive;

  /// The input-line toggle: shows or hides the Input line. Null hides the
  /// button.
  final VoidCallback? onToggleKeyboardCompose;

  /// Whether Standalone Chat WebView mode is active; tints the toggle button
  /// with the accent while active.
  final bool agentWebActive;

  /// Toggles between the native terminal and the active tab's Standalone Chat
  /// WebView. Null hides the button completely (plain shells, no-muxer
  /// sessions, or nodes not running `tunn-sh-chat`).
  final VoidCallback? onToggleAgentWeb;

  /// Reloads the active Standalone Chat WebView. Rendered only while
  /// [agentWebActive] is true.
  final VoidCallback? onReloadAgentWeb;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final route = session.tunnelRoute;
    final onOpenTabs = this.onOpenTabs;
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
                  tooltip: backTooltip,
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
                          onTap: route.linkDown ? onTapResuming : null,
                        ),
                      ],
                    ],
                  ),
                ),
                if (agentWebActive) ...[
                  if (onReloadAgentWeb != null)
                    _HeaderButton(
                      key: TerminalHeader.agentWebReloadKey,
                      tooltip: 'Reload chat',
                      icon: Icons.refresh_rounded,
                      color: foreground,
                      onPressed: onReloadAgentWeb,
                    ),
                ] else ...[
                  if (onToggleAutoResize != null)
                    _HeaderButton(
                      key: const Key('terminal_header_resize_toggle'),
                      tooltip: autoResize
                          ? 'Fit width: ON'
                          : 'Fit width: OFF (pan)',
                      icon: Icons.fit_screen_rounded,
                      color: autoResize
                          ? palette.accentFor(brightness)
                          : foreground,
                      onPressed: onToggleAutoResize,
                    ),
                  if (onToggleKeyboardCompose != null)
                    _HeaderButton(
                      tooltip: inputLineActive
                          ? 'Hide input line'
                          : 'Input line',
                      icon: Icons.edit_note_rounded,
                      color: inputLineActive
                          ? palette.accentFor(brightness)
                          : foreground,
                      onPressed: onToggleKeyboardCompose,
                    ),
                ],
                // Anchor the Chat toggle immediately before Files so switching
                // between Terminal ([Fit] [Input]) and Chat ([Reload]) causes
                // 0px horizontal shift under the user's thumb.
                if (onToggleAgentWeb != null)
                  _HeaderButton(
                    key: TerminalHeader.agentWebToggleKey,
                    tooltip: agentWebActive ? 'Terminal view' : 'Chat view',
                    icon: agentWebActive
                        ? Icons.forum_rounded
                        : Icons.forum_outlined,
                    color: agentWebActive
                        ? palette.accentFor(brightness)
                        : foreground,
                    onPressed: onToggleAgentWeb,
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
    TunnelRouteKind.peerRelay => route.amp ? 'amp' : 'Peer relay',
    TunnelRouteKind.relay => 'Relay',
    // An unknown kind is a vocabulary the client does not know yet; show it
    // verbatim rather than hiding a real route.
    _ => route.kind,
  };
  return route.rtt > Duration.zero
      ? '$base · ${route.rtt.inMilliseconds}ms'
      : base;
}

/// The slim second row of [TerminalHeader]: the shell's folder and git branch on
/// the left, the node's cpu/mem/disk sample on the right (web's `termmeta`). Its
/// 18px slot (13px content + 5px resting space) is reserved in EVERY state, so
/// the header is a constant height; while the session is not connected the slot
/// carries the stat labels (with unknown values) plus any known target tab
/// directory.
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
    // One muted style shared by both states, so the connecting labels and the
    // live ones can never drift apart.
    final muted = palette.mutedForegroundFor(brightness);
    final textStyle = TextStyle(
      color: muted,
      fontSize: 11,
      height: 1.1,
      fontFeatures: const [FontFeature.tabularFigures()],
    );
    final connected = session.isConnected;
    final fullCwd = session.cwd;
    final copyCwd = fullCwd == null
        ? null
        : formatRemotePathForDisplayOrCopy(
            fullCwd,
            isWindows: isWindowsPlatform(session.host.platform),
          );
    final cwdLabel = fullCwd != null
        ? baseName(fullCwd)
        : session.cwdPlaceholder;
    final branch = connected ? session.gitBranch : null;
    // While the resume link is detached the cwd/stats polls time out and are
    // swallowed by design, so the last sample is frozen, not live: dim the row
    // and show the stats as unknown ("—") rather than presenting stale numbers
    // as current.
    final stale = connected && session.linkReconnecting;
    final stats = connected && !stale ? session.nodeStats : null;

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
                    if (cwdLabel != null)
                      _CwdLabel(
                        label: cwdLabel,
                        copyPath: copyCwd,
                        color: muted,
                        textStyle: textStyle,
                      ),
                    if (cwdLabel != null && branch != null)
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

class _CwdLabel extends StatelessWidget {
  const _CwdLabel({
    required this.label,
    required this.copyPath,
    required this.color,
    required this.textStyle,
  });

  final String label;
  final String? copyPath;
  final Color color;
  final TextStyle textStyle;

  Future<void> _copy(BuildContext context, String path) async {
    await Clipboard.setData(ClipboardData(text: path));
    if (!context.mounted) {
      return;
    }
    showTunnToast(context, 'Copied path');
  }

  @override
  Widget build(BuildContext context) {
    final content = Padding(
      padding: const EdgeInsets.symmetric(horizontal: 2),
      child: _StatusItem(
        icon: Icons.folder_outlined,
        label: label,
        color: color,
        textStyle: textStyle,
      ),
    );
    final path = copyPath;
    if (path == null) {
      return Flexible(child: content);
    }
    return Flexible(
      child: Tooltip(
        message: path,
        child: InkWell(
          onTap: () => _copy(context, path),
          borderRadius: BorderRadius.circular(4),
          child: content,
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
/// 48px tap target so the header row stays compact (matching `tunn.sh`).
class _HeaderButton extends StatelessWidget {
  const _HeaderButton({
    super.key,
    required this.tooltip,
    required this.icon,
    required this.color,
    required this.onPressed,
  });

  final String tooltip;
  final IconData icon;
  final Color color;
  final VoidCallback? onPressed;

  @override
  Widget build(BuildContext context) {
    return IconButton(
      tooltip: tooltip,
      color: color,
      iconSize: 22,
      icon: Icon(icon),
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
    this.onTap,
    super.key,
  });

  final TunnelRoute route;
  final AppPalette palette;
  final Brightness brightness;

  /// Tap handler invoked only while [route.linkDown] is true. Healthy route
  /// chips (`Direct`, `Relay`, `Peer relay`) are never tappable.
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final resuming = route.linkDown;
    final color = resuming
        ? palette.warningFor(brightness)
        : switch (route.kind) {
            TunnelRouteKind.direct ||
            TunnelRouteKind.directWan => palette.accentFor(brightness),
            TunnelRouteKind.peerRelay => palette.warningFor(brightness),
            _ => palette.mutedForegroundFor(brightness),
          };
    final label = resuming ? 'Resuming' : tunnelRouteLabel(route);
    final pill = Container(
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 1.5),
      decoration: BoxDecoration(
        color: color.withValues(alpha: 0.14),
        borderRadius: BorderRadius.circular(6),
        border: Border.all(color: color.withValues(alpha: 0.35)),
      ),
      child: Text(
        label,
        style: TextStyle(
          color: color,
          fontSize: 10.5,
          fontWeight: FontWeight.w600,
          height: 1.1,
        ),
      ),
    );
    if (!resuming || onTap == null) {
      return pill;
    }
    return Material(
      type: MaterialType.transparency,
      child: InkWell(
        onTap: onTap,
        borderRadius: BorderRadius.circular(8),
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 2, vertical: 8),
          child: pill,
        ),
      ),
    );
  }
}
