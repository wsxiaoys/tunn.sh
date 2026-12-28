import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/shell_layout_class.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_current_tab_chip.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header_badge.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

class TerminalHeader extends StatelessWidget {
  const TerminalHeader({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.onBack,
    this.backTooltip = 'Room',
    this.showBackButton = true,
    this.leadingWorkspaceNav,
    this.onOpenFiles,
    this.onOpenTabs,
    this.onRevealTabInSidebar,
    this.onNewTab,
    this.onTapResuming,
    this.autoResize = false,
    this.onToggleAutoResize,
    this.inputLineActive = false,
    this.onToggleKeyboardCompose,
    this.keyboardBarVisible = false,
    this.onToggleKeyboardBar,
    this.onOpenNodeWeb,
    this.attentionCount = 0,
    this.onTapAttention,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onBack;

  /// Tooltip for the header back button (e.g. `'Inbox'` or `'Room'`).
  final String backTooltip;

  /// Whether to show the leading back button (`true` on pushed mobile routes,
  /// `false` when embedded inline in the wide workspace layout).
  final bool showBackButton;

  /// Optional leading workspace nav cluster (sidebar toggle + Inbox button)
  /// shown while the sidebar is not inline. Null on pushed mobile routes.
  final Widget? leadingWorkspaceNav;

  /// Opens the in-terminal files panel; null hides the button (an older node
  /// without the files capability).
  final VoidCallback? onOpenFiles;

  /// Opens the tab selector. The `[N]` button lives in the bottom key bar (not
  /// on iPad, which has no All tabs entry); while a muxer reports tabs, a
  /// horizontal swipe on the header switches to the previous / next tab. Null
  /// disables the swipe.
  final VoidCallback? onOpenTabs;

  /// Reveals the sidebar focused on the current tab. Non-null only on iPad,
  /// where it shows the `node / tab` breadcrumb's current-tab chip (docked
  /// expanded or collapsed, and the overlay); the chip never closes the tab or
  /// opens All tabs.
  final VoidCallback? onRevealTabInSidebar;

  /// Opens the new-tab flow from a 44x44 `+` action (iPad only, where the
  /// wide tab bar and its `+` are omitted). Null hides the button.
  final VoidCallback? onNewTab;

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

  /// Whether the terminal shortcut keyboard bar is currently visible.
  final bool keyboardBarVisible;

  /// Temporarily shows/hides the shortcut keyboard bar (iPad quick toggle).
  /// Null hides the button.
  final VoidCallback? onToggleKeyboardBar;

  /// Opens the web-service port chooser for the session's node from the iPad
  /// header's globe action. Shown only on iPad; null (the node is offline)
  /// hides the button.
  final VoidCallback? onOpenNodeWeb;

  /// Numbers on the iPad header's attention pill: the blocked agents the user
  /// can jump to (`resolveBlockedAgentTargets`; errors are not counted). Zero
  /// hides the pill.
  final int attentionCount;

  /// Jumps to the next blocked agent. Null hides the attention pill.
  final VoidCallback? onTapAttention;

  /// Below this header width the iPad attention pill drops its `attention`
  /// label and shows only the icon and count.
  static const double _compactAttentionMaxWidth = 720;

  /// Below this title-row width (the header minus its 12dp iPad horizontal
  /// padding: Split View and 600 portrait beside the rail, not 744 / 768 /
  /// 820 / 834 portrait) the iPad header moves its secondary actions (Fit
  /// width, Input line, keyboard bar, Files) into the
  /// `terminal_header_overflow` menu, so the `node / tab` breadcrumb and the
  /// full route badge (with its latency) keep their room. New tab and web
  /// stay visible.
  static const double _overflowActionsMaxWidth = 640;

  /// The iPad header's trailing inset, so the last 44dp action does not run
  /// to the window edge.
  static const double _tabletTrailingPadding = 8;

  /// The minimum space between the iPad title cluster (breadcrumb and route
  /// badge) and the trailing group (attention pill or first action).
  static const double _tabletClusterGap = 12;

  /// The space between the iPad attention pill and the first action.
  static const double _tabletAttentionGap = 8;

  /// The space between adjacent 44dp iPad header actions.
  static const double _tabletActionGap = 4;

  /// The share of the breadcrumb room (the title region minus the route
  /// badge) the node title may take; the current-tab chip takes the rest.
  static const double _breadcrumbTitleMaxFraction = 0.5;

  /// The breadcrumb room the node title always leaves for the `/` separator
  /// and the current-tab chip, so a long node name never squeezes the chip
  /// away.
  static const double _breadcrumbTabChipReserve = 64;

  /// The breadcrumb's current-tab chip is capped to this width, so a long tab
  /// label ellipsizes instead of crowding the node title.
  static const double _breadcrumbTabChipMaxWidth = 200;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final isTablet = shellLayoutClassOf(context).isTablet;
    final touchDimension = isTablet ? 44.0 : 40.0;
    final route = session.tunnelRoute;
    final onOpenTabs = this.onOpenTabs;
    final hasBreadcrumb =
        isTablet && onRevealTabInSidebar != null && session.tabs.isNotEmpty;
    final title = Text(
      session.title,
      key: const Key('terminal_header_title'),
      maxLines: 1,
      overflow: TextOverflow.ellipsis,
      style: TextStyle(
        color: foreground,
        fontWeight: FontWeight.w800,
        fontSize: 15,
        letterSpacing: -0.1,
      ),
    );
    final header = Container(
      // Web parity: no vertical padding — the 48px primary row and the 24px
      // meta row carry their own breathing room, so the header stays 72px tall.
      padding: EdgeInsets.fromLTRB(
        4,
        0,
        isTablet ? _tabletTrailingPadding : 6,
        0,
      ),
      decoration: BoxDecoration(
        color: palette.canvasFor(brightness),
        border: Border(
          bottom: BorderSide(color: palette.hairlineFor(brightness)),
        ),
      ),
      child: Column(
        mainAxisSize: MainAxisSize.min,
        children: [
          // Phone/compact keeps the original 40px row (59px header with the
          // 18px meta row). iPad centers its 44x44 controls in a 48px row so
          // their hover backgrounds get vertical breathing room.
          LayoutBuilder(
            builder: (context, rowConstraints) {
              // Narrow iPad windows shrink the attention pill to its icon and
              // count so the title / breadcrumb keep their room.
              final compactAttention =
                  rowConstraints.maxWidth < _compactAttentionMaxWidth;
              // Narrow iPad windows (iPad mini portrait, Split View) fold the
              // secondary actions into an overflow menu instead of hiding the
              // breadcrumb or the route latency.
              final overflowActions =
                  isTablet &&
                  rowConstraints.maxWidth < _overflowActionsMaxWidth &&
                  (onToggleAutoResize != null ||
                      onToggleKeyboardCompose != null ||
                      onToggleKeyboardBar != null ||
                      onOpenFiles != null);
              final showAttention =
                  isTablet && onTapAttention != null && attentionCount > 0;
              final actions = <Widget>[
                if (onNewTab != null)
                  _HeaderButton(
                    key: const Key('terminal_header_new_tab'),
                    tooltip: 'New tab',
                    icon: Icons.add_rounded,
                    color: foreground,
                    dimension: touchDimension,
                    onPressed: onNewTab,
                  ),
                if (onToggleAutoResize != null && !overflowActions)
                  _HeaderButton(
                    key: const Key('terminal_header_resize_toggle'),
                    tooltip: autoResize
                        ? 'Fit width: ON'
                        : 'Fit width: OFF (pan)',
                    icon: Icons.fit_screen_rounded,
                    color: autoResize
                        ? palette.accentFor(brightness)
                        : foreground,
                    dimension: touchDimension,
                    onPressed: onToggleAutoResize,
                  ),
                if (onToggleKeyboardCompose != null && !overflowActions)
                  _HeaderButton(
                    tooltip: inputLineActive ? 'Hide input line' : 'Input line',
                    icon: Icons.edit_note_rounded,
                    color: inputLineActive
                        ? palette.accentFor(brightness)
                        : foreground,
                    dimension: touchDimension,
                    onPressed: onToggleKeyboardCompose,
                  ),
                if (onToggleKeyboardBar != null && !overflowActions)
                  _HeaderButton(
                    key: const Key('terminal_header_keyboard_bar_toggle'),
                    tooltip: keyboardBarVisible
                        ? 'Hide keyboard bar'
                        : 'Show keyboard bar',
                    icon: Icons.keyboard_alt_outlined,
                    color: keyboardBarVisible
                        ? palette.accentFor(brightness)
                        : foreground,
                    dimension: touchDimension,
                    onPressed: onToggleKeyboardBar,
                  ),
                if (onOpenFiles != null && !overflowActions)
                  _HeaderButton(
                    tooltip: 'Files',
                    icon: Icons.folder_open_rounded,
                    color: foreground,
                    dimension: touchDimension,
                    onPressed: onOpenFiles,
                  ),
                if (isTablet && onOpenNodeWeb != null)
                  _HeaderButton(
                    key: const Key('terminal_header_node_web'),
                    tooltip: 'Open web service on ${session.host.name}',
                    icon: Icons.public_rounded,
                    color: foreground,
                    dimension: touchDimension,
                    onPressed: onOpenNodeWeb,
                  ),
                if (overflowActions)
                  _HeaderOverflowMenu(
                    color: foreground,
                    accent: palette.accentFor(brightness),
                    dimension: touchDimension,
                    autoResize: autoResize,
                    onToggleAutoResize: onToggleAutoResize,
                    inputLineActive: inputLineActive,
                    onToggleKeyboardCompose: onToggleKeyboardCompose,
                    keyboardBarVisible: keyboardBarVisible,
                    onToggleKeyboardBar: onToggleKeyboardBar,
                    onOpenFiles: onOpenFiles,
                  ),
              ];
              return SizedBox(
                height: isTablet ? 48 : 40,
                child: Row(
                  children: [
                    if (showBackButton)
                      _HeaderButton(
                        tooltip: backTooltip,
                        icon: Icons.arrow_back_rounded,
                        color: foreground,
                        dimension: touchDimension,
                        onPressed: onBack,
                      )
                    else if (leadingWorkspaceNav != null) ...[
                      leadingWorkspaceNav!,
                      const SizedBox(width: 8),
                    ] else
                      const SizedBox(width: 8),
                    Expanded(
                      child: Row(
                        children: [
                          // The iPad breadcrumb (`node / tab`) shows whenever
                          // the terminal has tabs. It takes the title region
                          // left of the route badge, which keeps its natural
                          // width so its latency is never dropped; the node
                          // title and tab chip ellipsize instead.
                          if (hasBreadcrumb)
                            Flexible(
                              child: LayoutBuilder(
                                builder: (context, crumbConstraints) =>
                                    _breadcrumb(
                                      title: title,
                                      maxWidth: crumbConstraints.maxWidth,
                                      hasRoute: route != null,
                                    ),
                              ),
                            )
                          else
                            Flexible(child: title),
                          if (route != null) ...[
                            SizedBox(
                              width: !isTablet
                                  ? 8
                                  : hasBreadcrumb
                                  ? TerminalHeaderBadge.gap
                                  : TerminalHeaderBadge.titleGap,
                            ),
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
                    if (showAttention) ...[
                      if (isTablet) const SizedBox(width: _tabletClusterGap),
                      _HeaderAttentionPill(
                        count: attentionCount,
                        compact: compactAttention,
                        palette: palette,
                        brightness: brightness,
                        onTap: onTapAttention!,
                      ),
                    ],
                    if (actions.isNotEmpty && isTablet)
                      SizedBox(
                        width: showAttention
                            ? _tabletAttentionGap
                            : _tabletClusterGap,
                      ),
                    for (var i = 0; i < actions.length; i++) ...[
                      if (i > 0 && isTablet)
                        const SizedBox(width: _tabletActionGap),
                      actions[i],
                    ],
                  ],
                ),
              );
            },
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

  /// The iPad `node / tab` breadcrumb within [maxWidth]: the node title keeps
  /// its natural width up to [_breadcrumbTitleMaxFraction] of the room (and
  /// leaves [_breadcrumbTabChipReserve]) and the current-tab chip takes the
  /// rest (up to [_breadcrumbTabChipMaxWidth]), both ellipsizing rather than
  /// overflowing.
  Widget _breadcrumb({
    required Widget title,
    required double maxWidth,
    required bool hasRoute,
  }) {
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        ConstrainedBox(
          constraints: BoxConstraints(
            maxWidth: math.max(
              0,
              math.min(
                maxWidth * _breadcrumbTitleMaxFraction,
                maxWidth - _breadcrumbTabChipReserve,
              ),
            ),
          ),
          child: title,
        ),
        const SizedBox(width: 7),
        Text(
          '/',
          style: TextStyle(
            color: palette.mutedForegroundFor(brightness),
            fontSize: 14,
            fontWeight: FontWeight.w500,
            height: 1.1,
          ),
        ),
        SizedBox(
          width: hasRoute
              ? TerminalHeaderBadge.gap
              : TerminalHeaderBadge.titleGap - 3,
        ),
        Flexible(
          child: ConstrainedBox(
            constraints: const BoxConstraints(
              maxWidth: _breadcrumbTabChipMaxWidth,
            ),
            child: TerminalCurrentTabChip(
              session: session,
              palette: palette,
              brightness: brightness,
              onPressed: onRevealTabInSidebar!,
            ),
          ),
        ),
      ],
    );
  }
}

/// The secondary actions the iPad header folds into its overflow menu on
/// narrow windows.
enum _HeaderOverflowAction { fitWidth, inputLine, keyboardBar, files }

/// The narrow iPad header's 44dp `more` menu: Fit width, Input line, keyboard
/// bar and Files, each labelled with its current state and tinted with the
/// accent while active, so no action is lost when they leave the title row.
class _HeaderOverflowMenu extends StatelessWidget {
  const _HeaderOverflowMenu({
    required this.color,
    required this.accent,
    required this.dimension,
    required this.autoResize,
    required this.onToggleAutoResize,
    required this.inputLineActive,
    required this.onToggleKeyboardCompose,
    required this.keyboardBarVisible,
    required this.onToggleKeyboardBar,
    required this.onOpenFiles,
  });

  final Color color;
  final Color accent;
  final double dimension;
  final bool autoResize;
  final VoidCallback? onToggleAutoResize;
  final bool inputLineActive;
  final VoidCallback? onToggleKeyboardCompose;
  final bool keyboardBarVisible;
  final VoidCallback? onToggleKeyboardBar;
  final VoidCallback? onOpenFiles;

  PopupMenuItem<_HeaderOverflowAction> _item({
    required _HeaderOverflowAction value,
    required String key,
    required IconData icon,
    required String label,
    required bool active,
  }) {
    return PopupMenuItem<_HeaderOverflowAction>(
      key: Key(key),
      value: value,
      height: 44,
      child: Row(
        children: [
          Icon(icon, size: 20, color: active ? accent : color),
          const SizedBox(width: 12),
          Flexible(
            child: Text(label, style: TextStyle(color: active ? accent : null)),
          ),
        ],
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    return PopupMenuButton<_HeaderOverflowAction>(
      key: const Key('terminal_header_overflow'),
      tooltip: 'More actions',
      icon: Icon(Icons.more_horiz_rounded, color: color),
      iconSize: 22,
      padding: EdgeInsets.zero,
      style: IconButton.styleFrom(
        minimumSize: Size.square(dimension),
        padding: EdgeInsets.zero,
        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
      ),
      onSelected: (action) {
        final callback = switch (action) {
          _HeaderOverflowAction.fitWidth => onToggleAutoResize,
          _HeaderOverflowAction.inputLine => onToggleKeyboardCompose,
          _HeaderOverflowAction.keyboardBar => onToggleKeyboardBar,
          _HeaderOverflowAction.files => onOpenFiles,
        };
        callback?.call();
      },
      itemBuilder: (context) => [
        if (onToggleAutoResize != null)
          _item(
            value: _HeaderOverflowAction.fitWidth,
            key: 'terminal_header_overflow_fit_width',
            icon: Icons.fit_screen_rounded,
            label: autoResize ? 'Fit width: ON' : 'Fit width: OFF (pan)',
            active: autoResize,
          ),
        if (onToggleKeyboardCompose != null)
          _item(
            value: _HeaderOverflowAction.inputLine,
            key: 'terminal_header_overflow_input_line',
            icon: Icons.edit_note_rounded,
            label: inputLineActive ? 'Hide input line' : 'Input line',
            active: inputLineActive,
          ),
        if (onToggleKeyboardBar != null)
          _item(
            value: _HeaderOverflowAction.keyboardBar,
            key: 'terminal_header_overflow_keyboard_bar',
            icon: Icons.keyboard_alt_outlined,
            label: keyboardBarVisible
                ? 'Hide keyboard bar'
                : 'Show keyboard bar',
            active: keyboardBarVisible,
          ),
        if (onOpenFiles != null)
          _item(
            value: _HeaderOverflowAction.files,
            key: 'terminal_header_overflow_files',
            icon: Icons.folder_open_rounded,
            label: 'Files',
            active: false,
          ),
      ],
    );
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
    final cwdLabel = fullCwd != null
        ? statusBarBaseName(fullCwd)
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
                        copyPath: fullCwd,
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

/// The iPad header's warm attention pill counting the blocked agents the user
/// can jump to (not errors): one tap jumps to the next blocked tab, mirroring
/// the Inbox triage entry in the wide layout.
class _HeaderAttentionPill extends StatelessWidget {
  const _HeaderAttentionPill({
    required this.count,
    required this.compact,
    required this.palette,
    required this.brightness,
    required this.onTap,
  });

  final int count;

  /// Shows only the icon and count (narrow iPad windows).
  final bool compact;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final color =
        agentStatusColor(AgentState.blocked, palette, brightness) ??
        palette.warningFor(brightness);
    final label = compact ? '$count' : '$count attention';
    return Semantics(
      button: true,
      label:
          '$count blocked ${count == 1 ? 'agent needs' : 'agents need'} input',
      excludeSemantics: true,
      child: Tooltip(
        message: 'Jump to next blocked agent',
        child: Material(
          type: MaterialType.transparency,
          child: InkWell(
            key: const Key('terminal_header_attention'),
            onTap: onTap,
            borderRadius: BorderRadius.circular(8),
            child: ConstrainedBox(
              // Keeps a 44dp tap target even for the compact count-only pill.
              constraints: const BoxConstraints(
                minWidth: 44,
                minHeight: 44,
                maxHeight: 44,
              ),
              child: Center(
                child: TerminalHeaderBadge(
                  palette: palette,
                  brightness: brightness,
                  tint: color,
                  padding: const EdgeInsets.symmetric(horizontal: 8),
                  child: Row(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      Icon(Icons.north_east_rounded, size: 13, color: color),
                      const SizedBox(width: 4),
                      Text(
                        label,
                        maxLines: 1,
                        softWrap: false,
                        style: TerminalHeaderBadge.labelStyle(color),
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

/// A slim header action: web's 40x40 `.tb` button, sized down from Material's
/// 48px tap target so the header row stays compact (matching `tunn.sh`).
class _HeaderButton extends StatelessWidget {
  const _HeaderButton({
    super.key,
    required this.tooltip,
    required this.icon,
    required this.color,
    required this.onPressed,
    this.dimension = 40,
  });

  final String tooltip;
  final IconData icon;
  final Color color;
  final VoidCallback? onPressed;

  /// The square tap target; 44 for touch-first actions.
  final double dimension;

  @override
  Widget build(BuildContext context) {
    return IconButton(
      tooltip: tooltip,
      color: color,
      iconSize: 22,
      icon: Icon(icon),
      onPressed: onPressed,
      style: IconButton.styleFrom(
        minimumSize: Size.square(dimension),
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
    if (!shellLayoutClassOf(context).isTablet) {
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
    final pill = TerminalHeaderBadge(
      palette: palette,
      brightness: brightness,
      tint: color,
      child: Text(
        label,
        maxLines: 1,
        softWrap: false,
        style: TerminalHeaderBadge.labelStyle(color),
      ),
    );
    if (!resuming || onTap == null) {
      return pill;
    }
    return Material(
      type: MaterialType.transparency,
      child: InkWell(
        onTap: onTap,
        borderRadius: BorderRadius.circular(TerminalHeaderBadge.radius),
        child: SizedBox(
          height: TerminalHeaderBadge.minTapHeight,
          child: Center(widthFactor: 1, child: pill),
        ),
      ),
    );
  }
}
