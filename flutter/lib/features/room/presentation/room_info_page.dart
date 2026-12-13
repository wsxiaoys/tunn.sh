import 'dart:async';
import 'dart:collection';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/debug_log_page.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_page.dart';
import 'package:tunn_app/features/room/presentation/relay_host_key_dialog.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

/// The relay's SSH username for the ping, matching the one the room refresh
/// and terminal opens use so the ping rides the same pooled relay connection.
const _relayUsername = 'tunn.sh';

/// The default cap on concurrent node pings. Each ping holds a relay session
/// and sprays UDP for its hole punch for up to ~25s; three in flight lets a
/// small room run fully in parallel while a large one does not saturate a
/// phone's Wi-Fi or NAT table (which would distort the very RTTs it measures).
const defaultMaxConcurrentPings = 3;

/// The Room info page, opened from the room header card: the device-global
/// `netcheck` reading (this device's NAT class, mapped endpoint, and relay
/// round-trip) and a `tunn ping` four-route comparison per online node.
///
/// Only the netcheck runs when the page opens. Each online node gets a card
/// that waits for an explicit Ping: a ping holds a relay session and sprays
/// UDP for up to ~25s, so opening the page must not fan one out to every node.
/// Both the local network card and each node card provide their own reload/ping
/// controls.
class RoomInfoPage extends StatefulWidget {
  const RoomInfoPage({
    required this.roomController,
    required this.palette,
    required this.netcheckProbe,
    required this.pingProbe,
    this.debugLogStore,
    this.tunnDial,
    this.feedbackService,
    this.screenshotSignal,
    this.relayHostKey = '',
    this.maxConcurrentPings = defaultMaxConcurrentPings,
    super.key,
  }) : assert(maxConcurrentPings > 0, 'at least one ping must run');

  final RoomController roomController;
  final AppPalette palette;

  /// The blocking local NAT/edge probe. Injectable so a test does not spawn
  /// the isolate/FFI path.
  final NetcheckProbe netcheckProbe;

  /// The blocking per-node four-route probe. Injectable for tests.
  final PingProbe pingProbe;

  /// Shared debug-log store for the toggle and viewer; defaults to a local mock
  /// store when omitted so standalone callers and tests stay self-contained.
  final DebugLogStore? debugLogStore;

  /// Optional embedded dial engine used by the Dial recorder mode.
  final TunnDial? tunnDial;

  /// Optional feedback upload service used by the Dial recorder mode.
  final FeedbackService? feedbackService;

  /// Optional platform signal used to attach redacted device metadata on
  /// Dial recorder feedback uploads.
  final ScreenshotSignal? screenshotSignal;

  /// The relay's pinned `authorized_keys` line, or `""` to accept any —
  /// matching the trust every other embedded-engine call makes.
  final String relayHostKey;

  /// How many node pings may be in flight at once.
  final int maxConcurrentPings;

  @override
  State<RoomInfoPage> createState() => _RoomInfoPageState();
}

/// [idle] is a card the user has not asked to ping yet; [queued] is a ping the
/// user started that is waiting for a free slot under the concurrency cap.
enum _PingPhase { idle, queued, running, done, failed }

/// One node's ping state. [token] identifies the attempt that owns the card:
/// a probe that settles with a stale token (an attempt superseded by a
/// per-node retry) is dropped instead of overwriting newer state.
class _NodePing {
  _NodePing(this.node, this.token);

  final RoomNode node;
  int token;
  _PingPhase phase = _PingPhase.idle;
  PingResult? result;
  Object? error;
  bool expanded = false;
}

class _RoomInfoPageState extends State<RoomInfoPage> {
  // Netcheck.
  int _netcheckGeneration = 0;
  bool _netcheckLoading = false;
  NetcheckResult? _netcheck;
  Object? _netcheckError;

  // Pings. [_tokens] is monotonic across every attempt of every node, so a
  // token alone tells whether a settling probe is still the card's current one.
  int _tokens = 0;
  List<_NodePing> _pings = const [];
  final Queue<_NodePing> _queue = Queue<_NodePing>();
  int _inFlight = 0;
  bool _disposed = false;
  DebugLogStore? _ownedDebugLogStore;

  DebugLogStore get _debugLogStore =>
      widget.debugLogStore ?? (_ownedDebugLogStore ??= DebugLogStore.mock());

  @override
  void initState() {
    super.initState();
    unawaited(_runNetcheck());
    unawaited(_debugLogStore.refresh());
    _initNodes();
  }

  @override
  void dispose() {
    // In-flight isolates cannot be cancelled; they settle into a disposed
    // state and are dropped. Nothing still queued may start.
    _disposed = true;
    _queue.clear();
    _ownedDebugLogStore?.dispose();
    super.dispose();
  }

  Future<void> _openDebugLogs() async {
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) =>
            DebugLogPage(store: _debugLogStore, palette: widget.palette),
      ),
    );
  }

  Future<void> _openDialRecorder() async {
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => DialRecorderPage(
          roomController: _controller,
          palette: widget.palette,
          netcheckProbe: widget.netcheckProbe,
          pingProbe: widget.pingProbe,
          tunnDial: widget.tunnDial,
          debugLogStore: _debugLogStore,
          feedbackService: widget.feedbackService,
          screenshotSignal: widget.screenshotSignal,
          relayHostKey: widget.relayHostKey,
        ),
      ),
    );
  }

  RoomController get _controller => widget.roomController;

  Future<void> _runNetcheck() async {
    final generation = ++_netcheckGeneration;
    _setState(() {
      _netcheckLoading = true;
      _netcheckError = null;
    });
    try {
      final result = await widget.netcheckProbe.run(_controller.relayHost.host);
      if (generation != _netcheckGeneration) return;
      _setState(() {
        _netcheck = result;
        _netcheckLoading = false;
      });
    } catch (error) {
      if (generation != _netcheckGeneration) return;
      _setState(() {
        _netcheckError = error;
        _netcheckLoading = false;
      });
    }
  }

  void _initNodes() {
    final online = (_controller.room?.nodes ?? const <RoomNode>[])
        .where((node) => node.online)
        .toList(growable: false);
    _pings = [for (final node in online) _NodePing(node, ++_tokens)];
  }

  /// Pings one node (first run or a retry) without touching any other card.
  void _ping(_NodePing ping) {
    if (_disposed) return;
    _queue.remove(ping);
    _setState(() {
      ping
        ..token = ++_tokens
        ..phase = _PingPhase.queued
        ..error = null;
    });
    _queue.add(ping);
    _pump();
  }

  /// Starts queued pings while fewer than the cap are in flight.
  void _pump() {
    while (!_disposed &&
        _inFlight < widget.maxConcurrentPings &&
        _queue.isNotEmpty) {
      unawaited(_start(_queue.removeFirst()));
    }
  }

  Future<void> _start(_NodePing ping) async {
    final token = ping.token;
    _inFlight += 1;
    _setState(() => ping.phase = _PingPhase.running);
    final identity = _controller.identity;
    final relayHostKey = widget.relayHostKey.isNotEmpty
        ? widget.relayHostKey
        : _controller.relay.hostKey;
    try {
      final result = await widget.pingProbe.run(
        relay: _controller.relay.endpoint,
        target: ping.node.name,
        user: _relayUsername,
        keyPem: identity?.privateKeyPem ?? '',
        relayHostKey: relayHostKey,
      );
      if (ping.token == token && _isCurrent(ping)) {
        _setState(() {
          ping
            ..result = result
            ..error = null
            ..phase = _PingPhase.done;
        });
      }
    } catch (error) {
      if (ping.token == token && _isCurrent(ping)) {
        _setState(() {
          ping
            ..error = error
            ..phase = _PingPhase.failed;
        });
      }
    } finally {
      _inFlight -= 1;
      _pump();
    }
  }

  /// Whether [ping] still belongs to the active node cards.
  bool _isCurrent(_NodePing ping) => _pings.contains(ping);

  /// `setState` that is a no-op once the page is gone, so a probe that settles
  /// after the user navigated back never touches a disposed element.
  void _setState(VoidCallback fn) {
    if (_disposed || !mounted) return;
    setState(fn);
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('Room info')),
      body: TunnBackdrop(
        palette: widget.palette,
        child: SafeArea(
          child: ListenableBuilder(
            listenable: _controller,
            builder: (context, _) {
              final pinnedHostKey = _controller.relay.hostKey.trim();
              return SingleChildScrollView(
                padding: const EdgeInsets.fromLTRB(
                  TunnSpace.lg,
                  TunnSpace.md,
                  TunnSpace.lg,
                  TunnSpace.xxl,
                ),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.stretch,
                  children: [
                    const TunnSectionLabel('Local network'),
                    const SizedBox(height: TunnSpace.md),
                    _NetcheckCard(
                      palette: widget.palette,
                      loading: _netcheckLoading,
                      result: _netcheck,
                      error: _netcheckError,
                      onReload: () => unawaited(_runNetcheck()),
                    ),
                    if (pinnedHostKey.isNotEmpty) ...[
                      const SizedBox(height: TunnSpace.sm),
                      _RelayHostKeyCard(
                        endpoint: _controller.relay.endpoint,
                        fingerprint: formatSshHostKeyFingerprint(pinnedHostKey),
                        onReset: () => unawaited(
                          confirmResetRelayHostKey(context, _controller),
                        ),
                      ),
                    ],
                    const SizedBox(height: TunnSpace.xl),
                    const TunnSectionLabel('Nodes'),
                    const SizedBox(height: TunnSpace.md),
                    if (_pings.isEmpty)
                      const _EmptyOnlineNodes()
                    else
                      for (final ping in _pings) ...[
                        _NodePingCard(
                          key: ValueKey('room-info-node-${ping.node.name}'),
                          palette: widget.palette,
                          ping: ping,
                          onPing: () => _ping(ping),
                          onToggle: () =>
                              _setState(() => ping.expanded = !ping.expanded),
                        ),
                        const SizedBox(height: TunnSpace.sm),
                      ],
                    const SizedBox(height: TunnSpace.xl),
                    const TunnSectionLabel('Debug log'),
                    const SizedBox(height: TunnSpace.md),
                    _DebugLogCard(
                      store: _debugLogStore,
                      palette: widget.palette,
                      onViewLogs: () => unawaited(_openDebugLogs()),
                      onOpenDialRecorder: () => unawaited(_openDialRecorder()),
                    ),
                  ],
                ),
              );
            },
          ),
        ),
      ),
    );
  }
}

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
class _NetcheckCard extends StatefulWidget {
  const _NetcheckCard({
    required this.palette,
    required this.loading,
    required this.result,
    required this.error,
    required this.onReload,
  });

  final AppPalette palette;
  final bool loading;
  final NetcheckResult? result;
  final Object? error;

  /// Re-runs the netcheck. The action area holds this at all times, so it is
  /// also the retry after a failure — there is no separate Retry button.
  final VoidCallback onReload;

  @override
  State<_NetcheckCard> createState() => _NetcheckCardState();
}

class _NetcheckCardState extends State<_NetcheckCard> {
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

/// One node's ping: before the user asks, an idle card with a Ping icon action;
/// then a compact summary (best route + average RTT, or the failure) with the
/// verdict beneath, expanding into the four-route breakdown.
class _NodePingCard extends StatelessWidget {
  const _NodePingCard({
    required this.palette,
    required this.ping,
    required this.onPing,
    required this.onToggle,
    super.key,
  });

  final AppPalette palette;
  final _NodePing ping;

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
    final idle = ping.phase == _PingPhase.idle;
    final queued = ping.phase == _PingPhase.queued;
    final running = ping.phase == _PingPhase.running;
    final busy = queued || running;
    final canExpand = result != null && !busy && !idle;

    final String summary;
    Color? summaryColor;
    switch (ping.phase) {
      case _PingPhase.idle:
        summary = 'Not pinged yet';
      case _PingPhase.queued:
        summary = 'Queued…';
      case _PingPhase.running:
        summary = 'Pinging…';
      case _PingPhase.failed:
        summary = 'Ping failed: ${ping.error}';
        summaryColor = palette.dangerFor(brightness);
      case _PingPhase.done:
        final best = result!.best;
        if (best != null) {
          summary = '${best.route} · ${_ms(best.avgMs)} avg';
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
                            fontFamily: ping.phase == _PingPhase.done
                                ? kMonospaceFontFamily
                                : null,
                            fontFamilyFallback: ping.phase == _PingPhase.done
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
              if (result != null && ping.phase == _PingPhase.done) ...[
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
                    _RouteRow(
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
class _RouteRow extends StatelessWidget {
  const _RouteRow({
    required this.palette,
    required this.route,
    required this.result,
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
        'connect ${_ms(result.connectMs)}',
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
                  route,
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

class _RelayHostKeyCard extends StatelessWidget {
  const _RelayHostKeyCard({
    required this.endpoint,
    required this.fingerprint,
    required this.onReset,
  });

  final String endpoint;
  final String fingerprint;
  final VoidCallback onReset;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Card(
      key: const ValueKey('room-info-relay-host-key'),
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.fromLTRB(
          TunnSpace.lg,
          TunnSpace.sm,
          TunnSpace.sm,
          TunnSpace.sm,
        ),
        child: Row(
          children: [
            Expanded(
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                mainAxisSize: MainAxisSize.min,
                children: [
                  Text(
                    'Relay host key · $endpoint',
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: scheme.onSurfaceVariant,
                    ),
                  ),
                  const SizedBox(height: 2),
                  Text(
                    fingerprint,
                    key: const ValueKey('room-info-relay-host-key-fingerprint'),
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: theme.textTheme.bodySmall?.copyWith(
                      fontFamily: kMonospaceFontFamily,
                      fontFamilyFallback: kMonospaceFontFallback,
                    ),
                  ),
                ],
              ),
            ),
            const SizedBox(width: TunnSpace.sm),
            TextButton(
              key: const ValueKey('room-info-relay-host-key-reset'),
              onPressed: onReset,
              child: const Text('Reset'),
            ),
          ],
        ),
      ),
    );
  }
}

class _EmptyOnlineNodes extends StatelessWidget {
  const _EmptyOnlineNodes();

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

/// Debug log controls card: opt-in switch and entry points into [DebugLogPage]
/// and [DialRecorderPage].
class _DebugLogCard extends StatelessWidget {
  const _DebugLogCard({
    required this.store,
    required this.palette,
    required this.onViewLogs,
    required this.onOpenDialRecorder,
  });

  final DebugLogStore store;
  final AppPalette palette;
  final VoidCallback onViewLogs;
  final VoidCallback onOpenDialRecorder;

  String _summaryLabel(List<DebugLogFile> files, int totalBytes) {
    if (files.isEmpty) {
      return 'No logs yet';
    }
    final count = files.length == 1 ? '1 file' : '${files.length} files';
    return '$count · ${formatDebugLogSize(totalBytes)}';
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final b = theme.brightness;
    final accent = palette.accentFor(b);
    final muted = theme.textTheme.bodySmall?.copyWith(
      color: scheme.onSurfaceVariant,
    );

    return ListenableBuilder(
      listenable: store,
      builder: (context, _) {
        final files = store.files;
        final summary = _summaryLabel(files, store.totalSizeBytes);
        return Card(
          key: const ValueKey('room-info-debug-log-card'),
          elevation: 0,
          color: scheme.surfaceContainerHighest,
          clipBehavior: Clip.antiAlias,
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              InkWell(
                onTap: () => store.setEnabled(!store.enabled),
                child: Padding(
                  padding: const EdgeInsets.fromLTRB(
                    TunnSpace.md,
                    TunnSpace.md,
                    TunnSpace.md,
                    TunnSpace.md,
                  ),
                  child: Row(
                    children: [
                      TunnIconWell.icon(
                        Icons.bug_report_outlined,
                        tint: store.enabled ? accent : null,
                      ),
                      const SizedBox(width: TunnSpace.md),
                      Expanded(
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            Text(
                              'Enable debug log',
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TunnListRow.titleStyleOf(context),
                            ),
                            const SizedBox(height: 2),
                            Text(
                              'Capture tunnel diagnostics · auto-rotates 3 × 512 KB',
                              maxLines: 2,
                              overflow: TextOverflow.ellipsis,
                              style: muted,
                            ),
                          ],
                        ),
                      ),
                      const SizedBox(width: TunnSpace.sm),
                      Switch.adaptive(
                        key: const ValueKey('room-info-debug-log-switch'),
                        value: store.enabled,
                        activeThumbColor: accent,
                        activeTrackColor: accent.withValues(alpha: 0.45),
                        materialTapTargetSize: MaterialTapTargetSize.shrinkWrap,
                        onChanged: store.setEnabled,
                      ),
                    ],
                  ),
                ),
              ),
              Divider(height: 1, thickness: 1, color: scheme.outlineVariant),
              InkWell(
                key: const ValueKey('room-info-view-logs'),
                onTap: onViewLogs,
                child: Padding(
                  padding: const EdgeInsets.fromLTRB(
                    TunnSpace.md,
                    TunnSpace.md,
                    TunnSpace.xs,
                    TunnSpace.md,
                  ),
                  child: Row(
                    children: [
                      TunnIconWell.icon(Icons.article_outlined),
                      const SizedBox(width: TunnSpace.md),
                      Expanded(
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            Text(
                              'View logs',
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TunnListRow.titleStyleOf(context),
                            ),
                            const SizedBox(height: 2),
                            Text(
                              summary,
                              key: const ValueKey(
                                'room-info-debug-log-summary',
                              ),
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: muted,
                            ),
                          ],
                        ),
                      ),
                      SizedBox.square(
                        dimension: tunnRowActionExtent,
                        child: Icon(
                          Icons.chevron_right_rounded,
                          size: 20,
                          color: scheme.onSurfaceVariant,
                        ),
                      ),
                    ],
                  ),
                ),
              ),
              Divider(height: 1, thickness: 1, color: scheme.outlineVariant),
              InkWell(
                key: const ValueKey('room-info-dial-recorder'),
                onTap: onOpenDialRecorder,
                child: Padding(
                  padding: const EdgeInsets.fromLTRB(
                    TunnSpace.md,
                    TunnSpace.md,
                    TunnSpace.xs,
                    TunnSpace.md,
                  ),
                  child: Row(
                    children: [
                      TunnIconWell.icon(Icons.radar_outlined),
                      const SizedBox(width: TunnSpace.md),
                      Expanded(
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            Text(
                              'Network diagnostic',
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TunnListRow.titleStyleOf(context),
                            ),
                            const SizedBox(height: 2),
                            Text(
                              'Run full network check & share logs',
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: muted,
                            ),
                          ],
                        ),
                      ),
                      SizedBox.square(
                        dimension: tunnRowActionExtent,
                        child: Icon(
                          Icons.chevron_right_rounded,
                          size: 20,
                          color: scheme.onSurfaceVariant,
                        ),
                      ),
                    ],
                  ),
                ),
              ),
            ],
          ),
        );
      },
    );
  }
}

String _ms(double ms) =>
    ms >= 100 ? '${ms.round()}ms' : '${ms.toStringAsFixed(1)}ms';
