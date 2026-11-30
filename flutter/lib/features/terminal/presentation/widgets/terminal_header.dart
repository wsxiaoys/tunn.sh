import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

class TerminalHeader extends StatelessWidget {
  const TerminalHeader({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.onBack,
    required this.onReconnect,
    this.onOpenFiles,
    this.inputLineActive = false,
    this.onToggleInputLine,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onBack;
  final VoidCallback onReconnect;

  /// Opens the in-terminal files panel; null hides the button (an older node
  /// without the files capability).
  final VoidCallback? onOpenFiles;

  /// Whether the Input line (soft-keyboard-free compose field) is active; the
  /// toggle icon is tinted with the accent while it is.
  final bool inputLineActive;

  /// Toggles the Input line mode; null hides the button.
  final VoidCallback? onToggleInputLine;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final route = session.tunnelRoute;
    return Container(
      padding: const EdgeInsets.fromLTRB(8, 8, 8, 8),
      decoration: BoxDecoration(
        color: palette.canvasFor(brightness),
        border: Border(
          bottom: BorderSide(color: palette.hairlineFor(brightness)),
        ),
      ),
      child: Column(
        mainAxisSize: MainAxisSize.min,
        children: [
          Row(
            children: [
              IconButton(
                tooltip: 'Room',
                color: foreground,
                icon: const Icon(Icons.arrow_back_rounded),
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
              if (onToggleInputLine != null)
                IconButton(
                  tooltip: 'Input line',
                  color: inputLineActive
                      ? palette.accentFor(brightness)
                      : foreground,
                  icon: const Icon(Icons.edit_note_rounded),
                  onPressed: onToggleInputLine,
                ),
              if (onOpenFiles != null)
                IconButton(
                  tooltip: 'Files',
                  color: foreground,
                  icon: const Icon(Icons.folder_open_rounded),
                  onPressed: onOpenFiles,
                ),
              IconButton(
                tooltip: 'Reconnect',
                color: foreground,
                icon: const Icon(Icons.refresh_rounded),
                onPressed: onReconnect,
              ),
            ],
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

/// The slim second row of [TerminalHeader]: the shell's folder and git branch on
/// the left, the node's cpu/mem/disk sample on the right (web's `termmeta`). It
/// renders nothing at all while the session is not connected, so a connecting or
/// dropped session adds no height.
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
      return const SizedBox.shrink();
    }
    final cwd = session.cwd;
    final branch = session.gitBranch;
    final stats = session.nodeStats;

    final muted = palette.mutedForegroundFor(brightness);
    final textStyle = TextStyle(
      color: muted,
      fontSize: 11,
      height: 1.1,
      fontFeatures: const [FontFeature.tabularFigures()],
    );

    return SizedBox(
      height: 24,
      child: Row(
        // The stats are pushed to the right edge and may scale down when the
        // row is tight; the left side ellipsizes, so the row never overflows.
        mainAxisAlignment: MainAxisAlignment.spaceBetween,
        children: [
          Expanded(
            child: Row(
              children: [
                if (cwd != null)
                  _CwdLabel(
                    cwd: cwd,
                    color: muted,
                    textStyle: textStyle,
                  ),
                if (cwd != null && branch != null) const SizedBox(width: 10),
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
            padding: const EdgeInsets.symmetric(horizontal: 2, vertical: 2),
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
