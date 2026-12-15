import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';

/// The netcheck card's own row and trailing-action height. Deliberately NOT the
/// shared [tunnRowActionExtent] (40, which sizes [TunnListRow] and the browser
/// rows): all three of the card's rows are this tall, so the NAT row's trailing
/// action slot no longer makes that row taller than the two below it and the
/// [TunnSpace.xs] gaps between the rows read evenly.
const double _netcheckRowHeight = 32;

/// The netcheck reading: NAT class, relay round-trip and region, and the
/// mapped external endpoint, plus any per-leg STUN notes.
///
/// The three labelled rows are always present, so the card holds one height
/// from "checking" through to the reading and the node list below it never
/// moves as the first result lands. The NAT row's trailing slot is a fixed
/// action area: a reload control in every state (the in-flight spinner stands
/// in for the ↻ glyph while the check runs) and at most one footer toggle — a
/// warning triangle when the check failed or reported an unusable NAT class, or
/// a neutral expand chevron when an otherwise healthy reading carries notes.
class NetcheckCard extends StatefulWidget {
  const NetcheckCard({
    required this.palette,
    required this.loading,
    required this.result,
    required this.error,
    required this.onReload,
    super.key,
  });

  final AppPalette palette;
  final bool loading;
  final NetcheckResult? result;
  final Object? error;

  /// Re-runs the netcheck. The action area holds this at all times, so it is
  /// also the retry after a failure — there is no separate Retry button.
  final VoidCallback onReload;

  @override
  State<NetcheckCard> createState() => _NetcheckCardState();
}

class _NetcheckCardState extends State<NetcheckCard> {
  /// Whether the details footer is open. Shown for failures and for any reading
  /// that carries notes (including healthy checks with per-leg STUN lines).
  bool _notesExpanded = false;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final brightness = theme.brightness;
    final muted = theme.textTheme.bodySmall?.copyWith(
      color: scheme.onSurfaceVariant,
    );
    final result = widget.result;
    final error = widget.error;
    final failed = !widget.loading && error != null;
    final notes = result?.notes ?? const <String>[];
    final hasNotes = notes.isNotEmpty;
    // Warn only on a real problem (a failed check or an unusable/unknown NAT
    // class); informational per-leg STUN notes get a neutral expand toggle.
    final warn = failed || (result != null && _isWarningNat(result.nat));

    final relayParts = <String>[
      if (result != null && result.relayRtt != null)
        '${result.relayRtt!.inMilliseconds}ms',
      if (result != null && result.relayRegion.isNotEmpty) result.relayRegion,
    ];

    return Card(
      key: const ValueKey('room-info-netcheck'),
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.lg),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            _LabeledValue(
              key: const ValueKey('room-info-netcheck-row-nat'),
              label: 'NAT',
              value: result == null
                  ? '—'
                  : (result.nat.isEmpty ? 'unknown' : result.nat),
              valueColor: result == null
                  ? null
                  : _natColor(brightness, result.nat),
              // A fixed action area: at most one footer toggle (warning on a
              // failure/problematic NAT class, or a neutral chevron when a
              // healthy reading carries notes), then the reload control,
              // present in every state — its slot shows the in-flight spinner
              // instead of the ↻ glyph while the check runs. Both slots are the
              // same size, so the row's height never depends on the state.
              trailing: Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  if (warn)
                    _buildNotesToggle(
                      key: const ValueKey('room-info-netcheck-warning'),
                      icon: Icons.warning_amber_rounded,
                      color: widget.palette.warningFor(brightness),
                    )
                  else if (hasNotes)
                    _buildNotesToggle(
                      key: const ValueKey('room-info-netcheck-notes-toggle'),
                      icon: _notesExpanded
                          ? Icons.expand_less
                          : Icons.expand_more,
                      color: widget.palette.mutedForegroundFor(brightness),
                    ),
                  SizedBox.square(
                    dimension: _netcheckRowHeight,
                    child: Center(
                      child: TunnRefreshButton(
                        key: const ValueKey('room-info-netcheck-reload'),
                        tooltip: 'Reload network check',
                        busy: widget.loading,
                        onPressed: widget.onReload,
                        style: IconButton.styleFrom(
                          fixedSize: const Size.square(_netcheckRowHeight),
                          minimumSize: const Size.square(_netcheckRowHeight),
                          padding: EdgeInsets.zero,
                          tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                        ),
                      ),
                    ),
                  ),
                ],
              ),
            ),
            const SizedBox(height: TunnSpace.xs),
            _LabeledValue(
              key: const ValueKey('room-info-netcheck-row-relay'),
              label: 'Relay',
              value: result == null
                  ? '—'
                  : (relayParts.isEmpty ? 'unknown' : relayParts.join(' · ')),
            ),
            const SizedBox(height: TunnSpace.xs),
            _LabeledValue(
              key: const ValueKey('room-info-netcheck-row-external'),
              label: 'External',
              value: result == null
                  ? '—'
                  : (result.external.isEmpty ? 'unknown' : result.external),
            ),
            // The footer does not exist while collapsed, so a settled card and
            // a loading card are the same three rows.
            if ((failed || hasNotes) && _notesExpanded) ...[
              const SizedBox(height: TunnSpace.md),
              Column(
                key: const ValueKey('room-info-netcheck-notes'),
                crossAxisAlignment: CrossAxisAlignment.start,
                spacing: TunnSpace.xs,
                children: [
                  if (failed)
                    Text('Network check failed: $error', style: muted),
                  for (final note in notes)
                    Row(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Text('· ', style: muted),
                        Expanded(child: Text(note, style: muted)),
                      ],
                    ),
                ],
              ),
            ],
          ],
        ),
      ),
    );
  }

  static bool _isWarningNat(String nat) => switch (nat) {
    '' || 'unknown' || 'udp-blocked' || 'stun-timeout' => true,
    _ => false,
  };

  Widget _buildNotesToggle({
    required Key key,
    required IconData icon,
    required Color color,
  }) {
    return SizedBox.square(
      dimension: _netcheckRowHeight,
      child: Center(
        child: IconButton(
          key: key,
          tooltip: _notesExpanded ? 'Hide network notes' : 'Show network notes',
          onPressed: () => setState(() => _notesExpanded = !_notesExpanded),
          icon: Icon(icon, size: 20, color: color),
          style: IconButton.styleFrom(
            fixedSize: const Size.square(_netcheckRowHeight),
            minimumSize: const Size.square(_netcheckRowHeight),
            padding: EdgeInsets.zero,
            tapTargetSize: MaterialTapTargetSize.shrinkWrap,
          ),
        ),
      ),
    );
  }

  /// The web app's NAT-class colouring: a full cone is the good case, a
  /// symmetric mapping is the hole-punch caveat, and a blocked/timed-out UDP
  /// path is the failure.
  Color _natColor(Brightness brightness, String nat) => switch (nat) {
    'cone' => widget.palette.accentFor(brightness),
    'symmetric' => widget.palette.warningFor(brightness),
    'udp-blocked' || 'stun-timeout' => widget.palette.dangerFor(brightness),
    _ => widget.palette.mutedForegroundFor(brightness),
  };
}

/// A fixed-width label column and a monospace value that ellipsizes, so a long
/// IPv6 endpoint never pushes the row past a phone's width.
class _LabeledValue extends StatelessWidget {
  const _LabeledValue({
    required this.label,
    required this.value,
    this.valueColor,
    this.trailing,
    super.key,
  });

  final String label;
  final String value;
  final Color? valueColor;
  final Widget? trailing;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final base = theme.textTheme.bodyMedium;
    // Every row is _netcheckRowHeight tall, so a row carrying a trailing action
    // slot is exactly as tall as its trailing-less neighbours and the
    // [TunnSpace.xs] gaps between rows render evenly. The Row's default centre
    // alignment keeps the label and value vertically centred in the box.
    return SizedBox(
      height: _netcheckRowHeight,
      child: Row(
        children: [
          SizedBox(
            width: 72,
            child: Text(
              label,
              style: base?.copyWith(color: theme.colorScheme.onSurfaceVariant),
            ),
          ),
          Expanded(
            child: Text(
              value,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: base?.copyWith(
                fontFamily: kMonospaceFontFamily,
                fontFamilyFallback: kMonospaceFontFallback,
                color: valueColor,
              ),
            ),
          ),
          ?trailing,
        ],
      ),
    );
  }
}
