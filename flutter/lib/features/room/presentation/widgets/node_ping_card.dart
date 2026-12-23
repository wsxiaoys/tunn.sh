import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// [idle] is a card the user has not asked to ping yet; [queued] is a ping the
/// user started that is waiting for a free slot under the concurrency cap.
enum NodePingPhase { idle, queued, running, done, failed }

/// One node's ping state. [token] identifies the attempt that owns the card:
/// a probe that settles with a stale token (an attempt superseded by a
/// per-node retry) is dropped instead of overwriting newer state.
class NodePingState {
  NodePingState(this.node, this.token);

  final RoomNode node;
  int token;
  NodePingPhase phase = NodePingPhase.idle;
  PingResult? result;
  Object? error;
  bool expanded = false;
}

/// One node's ping: before the user asks, an idle card with a Ping icon action;
/// then a compact summary (best route + average RTT, or the failure) with the
/// verdict beneath, expanding into the four-route breakdown.
class NodePingCard extends StatelessWidget {
  const NodePingCard({
    required this.palette,
    required this.ping,
    required this.onPing,
    required this.onToggle,
    super.key,
  });

  final AppPalette palette;
  final NodePingState ping;

  /// Starts (or re-runs) this node's ping — the card's only ping trigger.
  final VoidCallback onPing;
  final VoidCallback onToggle;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final brightness = theme.brightness;
    final muted = theme.textTheme.bodySmall?.copyWith(
      color: scheme.onSurfaceVariant,
    );
    final result = ping.result;
    final idle = ping.phase == NodePingPhase.idle;
    final queued = ping.phase == NodePingPhase.queued;
    final running = ping.phase == NodePingPhase.running;
    final busy = queued || running;
    final canExpand = result != null && !busy && !idle;

    final String summary;
    Color? summaryColor;
    switch (ping.phase) {
      case NodePingPhase.idle:
        summary = 'Not pinged yet';
      case NodePingPhase.queued:
        summary = 'Queued…';
      case NodePingPhase.running:
        summary = 'Pinging…';
      case NodePingPhase.failed:
        summary = 'Ping failed: ${ping.error}';
        summaryColor = palette.dangerFor(brightness);
      case NodePingPhase.done:
        final best = result!.best;
        if (best != null) {
          summary = '${best.displayRoute} · ${_formatPingMs(best.avgMs)} avg';
          summaryColor = palette.accentFor(brightness);
        } else if (_unsupported(result)) {
          summary = 'unsupported (old node)';
          summaryColor = palette.warningFor(brightness);
        } else {
          summary = 'no route';
          summaryColor = palette.dangerFor(brightness);
        }
    }

    return Card(
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: canExpand ? onToggle : null,
        child: Padding(
          padding: const EdgeInsets.fromLTRB(
            TunnSpace.md,
            TunnSpace.sm,
            TunnSpace.xs,
            TunnSpace.sm,
          ),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Row(
                children: [
                  TunnIconWell.icon(Icons.computer_rounded),
                  const SizedBox(width: TunnSpace.md),
                  Expanded(
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        Text(
                          ping.node.name,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TunnListRow.titleStyleOf(context),
                        ),
                        const SizedBox(height: 2),
                        Text(
                          summary,
                          maxLines: 2,
                          overflow: TextOverflow.ellipsis,
                          style: theme.textTheme.bodySmall?.copyWith(
                            color: summaryColor ?? scheme.onSurfaceVariant,
                            fontFamily: ping.phase == NodePingPhase.done
                                ? kMonospaceFontFamily
                                : null,
                            fontFamilyFallback: ping.phase == NodePingPhase.done
                                ? kMonospaceFontFallback
                                : null,
                          ),
                        ),
                      ],
                    ),
                  ),
                  SizedBox.square(
                    dimension: tunnRowActionExtent,
                    child: Center(
                      child: running
                          ? const SizedBox.square(
                              dimension: 16,
                              child: CircularProgressIndicator(strokeWidth: 2),
                            )
                          : queued
                          ? Icon(
                              Icons.schedule_rounded,
                              key: ValueKey(
                                'room-info-ping-queued-${ping.node.name}',
                              ),
                              size: 18,
                              color: scheme.onSurfaceVariant,
                            )
                          : IconButton(
                              key: ValueKey('room-info-ping-${ping.node.name}'),
                              tooltip: idle
                                  ? 'Ping ${ping.node.name}'
                                  : 'Ping ${ping.node.name} again',
                              onPressed: onPing,
                              icon: const Icon(Icons.refresh_rounded, size: 20),
                            ),
                    ),
                  ),
                  if (canExpand)
                    SizedBox.square(
                      dimension: tunnRowActionExtent,
                      child: Icon(
                        ping.expanded
                            ? Icons.expand_less_rounded
                            : Icons.expand_more_rounded,
                        color: scheme.onSurfaceVariant,
                      ),
                    ),
                ],
              ),
              if (result != null && ping.phase == NodePingPhase.done) ...[
                if (result.verdict.isNotEmpty) ...[
                  const SizedBox(height: TunnSpace.xs),
                  Padding(
                    padding: const EdgeInsets.only(right: TunnSpace.md),
                    child: Text(
                      result.verdict,
                      maxLines: 2,
                      overflow: TextOverflow.ellipsis,
                      style: muted,
                    ),
                  ),
                ],
                if (ping.expanded) ...[
                  const SizedBox(height: TunnSpace.sm),
                  if (result.callerNat.isNotEmpty || result.nodeNat.isNotEmpty)
                    Padding(
                      padding: const EdgeInsets.only(
                        right: TunnSpace.md,
                        bottom: TunnSpace.xs,
                      ),
                      child: Text(
                        [
                          if (result.callerNat.isNotEmpty)
                            'you ${result.callerNat}',
                          if (result.nodeNat.isNotEmpty)
                            'node ${result.nodeNat}',
                        ].join(' · '),
                        style: muted,
                      ),
                    ),
                  for (final route in pingRoutes)
                    NodePingRouteRow(
                      palette: palette,
                      route: route,
                      result: result.routeNamed(route),
                    ),
                ],
              ],
            ],
          ),
        ),
      ),
    );
  }

  static bool _unsupported(PingResult result) =>
      result.routes.isNotEmpty &&
      result.routes.every((r) => r.detail.contains('unsupported'));
}

/// One route in the breakdown: name and status, the detail (endpoint,
/// `via <R>`, or the skip/failure reason), and for an answering route its RTT
/// spread, loss, and connect time.
class NodePingRouteRow extends StatelessWidget {
  const NodePingRouteRow({
    required this.palette,
    required this.route,
    required this.result,
    super.key,
  });

  final AppPalette palette;
  final String route;
  final PingRouteResult? result;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final brightness = theme.brightness;
    final muted = theme.textTheme.bodySmall?.copyWith(
      color: theme.colorScheme.onSurfaceVariant,
    );
    final mono = theme.textTheme.bodySmall?.copyWith(
      fontFamily: kMonospaceFontFamily,
      fontFamilyFallback: kMonospaceFontFallback,
    );
    final result = this.result;
    final status = result?.status ?? 'missing';
    final statusColor = switch (status) {
      PingRouteStatus.ok => palette.accentFor(brightness),
      PingRouteStatus.failed => palette.dangerFor(brightness),
      _ => palette.mutedForegroundFor(brightness),
    };
    final metrics = <String>[
      if (result != null && result.isOk) ...[
        'rtt ${result.minMs.toStringAsFixed(1)} / '
            '${result.avgMs.toStringAsFixed(1)} / '
            '${result.p95Ms.toStringAsFixed(1)} ms',
        'loss ${result.lost}/${result.sent}',
      ],
      if (result != null && result.connectMs > 0)
        'connect ${_formatPingMs(result.connectMs)}',
    ];

    return Padding(
      key: ValueKey('room-info-route-$route'),
      padding: const EdgeInsets.only(top: TunnSpace.sm, right: TunnSpace.md),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Row(
            children: [
              Expanded(
                child: Text(
                  result?.displayRoute ?? route,
                  style: mono?.copyWith(fontWeight: FontWeight.w600),
                ),
              ),
              TunnStatusPill(label: status, color: statusColor),
            ],
          ),
          if (result != null && result.detail.isNotEmpty) ...[
            const SizedBox(height: 2),
            Text(
              result.detail,
              maxLines: 2,
              overflow: TextOverflow.ellipsis,
              style: muted,
            ),
          ],
          if (metrics.isNotEmpty) ...[
            const SizedBox(height: 2),
            Wrap(
              spacing: TunnSpace.md,
              runSpacing: 2,
              children: [for (final m in metrics) Text(m, style: mono)],
            ),
          ],
        ],
      ),
    );
  }
}

/// Placeholder card shown when the room has no online nodes to ping.
class EmptyOnlineNodesCard extends StatelessWidget {
  const EmptyOnlineNodesCard({super.key});

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      key: const ValueKey('room-info-no-online-nodes'),
      elevation: 0,
      color: theme.colorScheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.lg),
        child: Text(
          'No online nodes to ping. Nodes appear here once they connect to '
          'the room.',
          style: theme.textTheme.bodyMedium?.copyWith(height: 1.35),
        ),
      ),
    );
  }
}

String _formatPingMs(double ms) =>
    ms >= 100 ? '${ms.round()}ms' : '${ms.toStringAsFixed(1)}ms';
