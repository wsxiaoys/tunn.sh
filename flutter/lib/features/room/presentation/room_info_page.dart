import 'dart:async';
import 'dart:collection';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/dial_probe.dart';
import 'package:tunn_app/features/room/domain/dial_recorder.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/debug_log_page.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_page.dart';
import 'package:tunn_app/features/room/presentation/relay_host_key_dialog.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';
import 'package:tunn_app/features/room/presentation/widgets/debug_log_card.dart';
import 'package:tunn_app/features/room/presentation/widgets/netcheck_card.dart';
import 'package:tunn_app/features/room/presentation/widgets/node_ping_card.dart';
import 'package:tunn_app/features/room/presentation/widgets/relay_host_key_card.dart';
import 'package:tunn_app/features/room/presentation/widgets/room_members_view.dart';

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
    this.dialProbe,
    this.onSubmitDialRecorderFeedback,
    this.managementController,
    this.onRoomClosed,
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

  /// Optional embedded dial probe used by the Dial recorder mode.
  final DialProbe? dialProbe;

  /// Optional feedback submitter used by the Dial recorder mode.
  final DialRecorderFeedbackSubmitter? onSubmitDialRecorderFeedback;

  /// Optional room management controller. When provided, Room info exposes
  /// a top SegmentedButton switching between Members and Diagnostics.
  final RoomManagementController? managementController;

  /// Invoked when the user closes the room from the Members tab.
  final VoidCallback? onRoomClosed;

  /// The relay's pinned `authorized_keys` line, or `""` to accept any —
  /// matching the trust every other embedded-engine call makes.
  final String relayHostKey;

  /// How many node pings may be in flight at once.
  final int maxConcurrentPings;

  @override
  State<RoomInfoPage> createState() => _RoomInfoPageState();
}

enum _RoomInfoTab { members, diagnostics }

class _RoomInfoPageState extends State<RoomInfoPage> {
  _RoomInfoTab _tab = _RoomInfoTab.members;

  // Netcheck.
  int _netcheckGeneration = 0;
  bool _netcheckLoading = false;
  NetcheckResult? _netcheck;
  Object? _netcheckError;

  // Pings. [_tokens] is monotonic across every attempt of every node, so a
  // token alone tells whether a settling probe is still the card's current one.
  int _tokens = 0;
  List<NodePingState> _pings = const [];
  final Queue<NodePingState> _queue = Queue<NodePingState>();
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
          dialProbe: widget.dialProbe,
          debugLogStore: _debugLogStore,
          onSubmitFeedback: widget.onSubmitDialRecorderFeedback,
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
    _pings = [for (final node in online) NodePingState(node, ++_tokens)];
  }

  /// Pings one node (first run or a retry) without touching any other card.
  void _ping(NodePingState ping) {
    if (_disposed) return;
    _queue.remove(ping);
    _setState(() {
      ping
        ..token = ++_tokens
        ..phase = NodePingPhase.queued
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

  Future<void> _start(NodePingState ping) async {
    final token = ping.token;
    _inFlight += 1;
    _setState(() => ping.phase = NodePingPhase.running);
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
            ..phase = NodePingPhase.done;
        });
      }
    } catch (error) {
      if (ping.token == token && _isCurrent(ping)) {
        _setState(() {
          ping
            ..error = error
            ..phase = NodePingPhase.failed;
        });
      }
    } finally {
      _inFlight -= 1;
      _pump();
    }
  }

  /// Whether [ping] still belongs to the active node cards.
  bool _isCurrent(NodePingState ping) => _pings.contains(ping);

  /// `setState` that is a no-op once the page is gone, so a probe that settles
  /// after the user navigated back never touches a disposed element.
  void _setState(VoidCallback fn) {
    if (_disposed || !mounted) return;
    setState(fn);
  }

  @override
  Widget build(BuildContext context) {
    final mgmt = widget.managementController;
    return Scaffold(
      appBar: AppBar(title: const Text('Room info')),
      body: TunnBackdrop(
        palette: widget.palette,
        child: SafeArea(
          child: ListenableBuilder(
            listenable: _controller,
            builder: (context, _) {
              final pinnedHostKey = _controller.relay.hostKey.trim();
              final showMembers = mgmt != null && _tab == _RoomInfoTab.members;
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
                    if (mgmt != null) ...[
                      SegmentedButton<_RoomInfoTab>(
                        key: const ValueKey('room-info-tabs'),
                        segments: const <ButtonSegment<_RoomInfoTab>>[
                          ButtonSegment<_RoomInfoTab>(
                            value: _RoomInfoTab.members,
                            icon: Icon(Icons.groups_rounded, size: 18),
                            label: Text('Members'),
                          ),
                          ButtonSegment<_RoomInfoTab>(
                            value: _RoomInfoTab.diagnostics,
                            icon: Icon(Icons.network_check_rounded, size: 18),
                            label: Text('Diagnostics'),
                          ),
                        ],
                        selected: <_RoomInfoTab>{_tab},
                        onSelectionChanged: (selection) =>
                            setState(() => _tab = selection.first),
                      ),
                      const SizedBox(height: TunnSpace.xl),
                    ],
                    if (showMembers)
                      RoomMembersView(
                        controller: mgmt,
                        roomId: _controller.room?.room,
                        onRoomClosed: widget.onRoomClosed,
                      )
                    else ...[
                      const TunnSectionLabel('Local network'),
                      const SizedBox(height: TunnSpace.md),
                      NetcheckCard(
                        palette: widget.palette,
                        loading: _netcheckLoading,
                        result: _netcheck,
                        error: _netcheckError,
                        onReload: () => unawaited(_runNetcheck()),
                      ),
                      if (pinnedHostKey.isNotEmpty) ...[
                        const SizedBox(height: TunnSpace.sm),
                        RelayHostKeyCard(
                          endpoint: _controller.relay.endpoint,
                          fingerprint: formatSshHostKeyFingerprint(
                            pinnedHostKey,
                          ),
                          onReset: () => unawaited(
                            confirmResetRelayHostKey(context, _controller),
                          ),
                        ),
                      ],
                      const SizedBox(height: TunnSpace.xl),
                      const TunnSectionLabel('Nodes'),
                      const SizedBox(height: TunnSpace.md),
                      if (_pings.isEmpty)
                        const EmptyOnlineNodesCard()
                      else
                        for (final ping in _pings) ...[
                          NodePingCard(
                            key: ValueKey('room-info-node-${ping.node.name}'),
                            palette: widget.palette,
                            ping: ping,
                            onPing: () => _ping(ping),
                            onToggle: () => _setState(
                              () => ping.expanded = !ping.expanded,
                            ),
                          ),
                          const SizedBox(height: TunnSpace.sm),
                        ],
                      const SizedBox(height: TunnSpace.xl),
                      const TunnSectionLabel('Debug log'),
                      const SizedBox(height: TunnSpace.md),
                      DebugLogCard(
                        store: _debugLogStore,
                        palette: widget.palette,
                        onViewLogs: () => unawaited(_openDebugLogs()),
                        onOpenDialRecorder: () =>
                            unawaited(_openDialRecorder()),
                      ),
                    ],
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
