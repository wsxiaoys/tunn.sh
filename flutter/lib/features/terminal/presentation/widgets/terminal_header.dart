import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:flutter/material.dart';

class TerminalHeader extends StatelessWidget {
  const TerminalHeader({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.onBack,
    required this.onReconnect,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onBack;
  final VoidCallback onReconnect;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final route = session.tunnelRoute;
    return Container(
      padding: const EdgeInsets.fromLTRB(8, 8, 8, 8),
      decoration: BoxDecoration(
        color: palette.canvasFor(brightness),
        border: Border(
          bottom: BorderSide(color: palette.hairlineFor(brightness)),
        ),
      ),
      child: Row(
        children: [
          IconButton(
            tooltip: 'Machines',
            color: foreground,
            icon: const Icon(Icons.arrow_back_rounded),
            onPressed: onBack,
          ),
          Expanded(
            child: Column(
              mainAxisAlignment: MainAxisAlignment.center,
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Text(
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
                Row(
                  children: [
                    Flexible(
                      child: Text(
                        session.host.endpoint,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(
                          fontFamily: 'monospace',
                          color: muted,
                          fontSize: 11.5,
                        ),
                      ),
                    ),
                    if (route != null) ...[
                      const SizedBox(width: 6),
                      TunnelRouteChip(
                        route: route,
                        palette: palette,
                        brightness: brightness,
                      ),
                    ],
                  ],
                ),
              ],
            ),
          ),
          IconButton(
            tooltip: 'Reconnect',
            color: foreground,
            icon: const Icon(Icons.refresh_rounded),
            onPressed: onReconnect,
          ),
        ],
      ),
    );
  }
}

/// The live-path label for a [TunnelRoute]: the route-kind vocabulary mapped to
/// the compact Chinese labels the header shows, with the measured RTT appended
/// when the path carries one (the central relay does not).
String tunnelRouteLabel(TunnelRoute route) {
  final base = switch (route.kind) {
    TunnelRouteKind.direct => '直连',
    TunnelRouteKind.directWan => '打洞',
    TunnelRouteKind.peerRelay => '房间中继',
    TunnelRouteKind.relay => '中继',
    // An unknown kind is a vocabulary the client does not know yet; show it
    // verbatim rather than hiding a real route.
    _ => route.kind,
  };
  return route.rtt > Duration.zero
      ? '$base · ${route.rtt.inMilliseconds}ms'
      : base;
}

/// A compact pill showing which route the live session is on. It rebuilds in
/// place when the controller's route changes (a background upgrade), so the
/// label moves from 中继 to 直连 without the header remounting.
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
