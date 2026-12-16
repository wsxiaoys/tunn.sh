import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/agent_widgets.dart';
import 'package:tunn_app/features/room/presentation/relay_host_key_dialog.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

/// Callback to open a node's terminal, optionally jumping straight to a
/// specific muxer tab (e.g. from a cross-node agent row).
typedef OpenTerminalCallback =
    void Function(RoomNode node, {String? initialTabId});

/// Callback to close an agent tab on a node from the Room page.
///
/// Returns true if the close succeeded, false otherwise.
typedef CloseAgentTabCallback =
    Future<bool> Function(RoomNode node, RoomAgent agent);

/// The room home: the room's name, your identity in it, and the live list of
/// nodes you can reach — the same shape `tunn.sh` renders. Tapping an
/// online node opens a two-hop terminal; tapping the room header card opens
/// the Room info page (the NAT/edge check and per-node route ping).
class RoomPage extends StatefulWidget {
  const RoomPage({
    required this.controller,
    required this.hasOpenWork,
    required this.palette,
    required this.onOpenTerminal,
    required this.onOpenAppearance,
    required this.onOpenRoomInfo,
    required this.onDisconnect,
    this.onCloseAgentTab,
    this.onSendFeedback,
    this.activeWebTabCount = 0,
    this.onOpenWebHub,
    this.onOpenNodeWeb,
    this.clock = DateTime.now,
    super.key,
  });

  final RoomController controller;

  /// Returns true when any terminal session or browser tab is open, so the
  /// Disconnect menu action asks for confirmation first.
  final bool Function() hasOpenWork;

  final AppPalette palette;
  final OpenTerminalCallback onOpenTerminal;

  /// Closes an agent tab on a node when swiped left in the Agents section.
  /// When null, swipe-to-close is disabled.
  final CloseAgentTabCallback? onCloseAgentTab;

  final VoidCallback onOpenAppearance;

  /// Opens the Room info page (netcheck + per-node ping). The room header
  /// card is its only entry.
  final VoidCallback onOpenRoomInfo;
  final VoidCallback? onSendFeedback;

  /// Number of open web/browser tabs surfaced as a badge on the AppBar 🌐
  /// button when greater than zero.
  final int activeWebTabCount;

  /// Opens the modal Web & Browser hub sheet from the Room AppBar.
  final VoidCallback? onOpenWebHub;

  /// Opens the node's HTTP port picker directly without entering Terminal.
  final ValueChanged<RoomNode>? onOpenNodeWeb;

  /// Disconnects from the room, returning to the pre-connection onboarding
  /// screen. The shell tears down live sessions and browser tabs first.
  final VoidCallback onDisconnect;

  /// Injectable clock for deterministic relative time formatting in tests.
  final DateTime Function() clock;

  @override
  State<RoomPage> createState() => _RoomPageState();
}

class _RoomPageState extends State<RoomPage> {
  final Set<String> _inFlightCloseKeys = <String>{};
  final Set<String> _closedKeys = <String>{};
  String? _revealedKey;
  String? _roomName;
  int _roomEpoch = 0;

  static String _agentKey(RoomNode node, RoomAgent agent) =>
      '${node.name}:${agent.tab}';

  static bool _roomContainsKey(RoomInfo? room, String key) {
    if (room == null) return false;
    for (final node in room.nodes) {
      for (final agent in node.agents) {
        if (_agentKey(node, agent) == key) {
          return true;
        }
      }
    }
    return false;
  }

  @override
  void initState() {
    super.initState();
    _roomName = widget.controller.room?.room;
    widget.controller.addListener(_onControllerChanged);
  }

  @override
  void didUpdateWidget(covariant RoomPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.controller != widget.controller) {
      oldWidget.controller.removeListener(_onControllerChanged);
      widget.controller.addListener(_onControllerChanged);
      _resetRoomState(widget.controller.room?.room);
    }
  }

  @override
  void dispose() {
    widget.controller.removeListener(_onControllerChanged);
    super.dispose();
  }

  void _resetRoomState(String? nextRoomName) {
    _roomEpoch++;
    _roomName = nextRoomName;
    _inFlightCloseKeys.clear();
    _closedKeys.clear();
    _revealedKey = null;
  }

  void _clearRevealed() {
    if (_revealedKey != null) {
      setState(() {
        _revealedKey = null;
      });
    }
  }

  void _setRevealed(String key, bool revealed) {
    final next = revealed ? key : (_revealedKey == key ? null : _revealedKey);
    if (next != _revealedKey) {
      setState(() {
        _revealedKey = next;
      });
    }
  }

  void _onControllerChanged() {
    final room = widget.controller.room;
    if (room == null || room.room != _roomName) {
      _resetRoomState(room?.room);
      return;
    }
    if (_closedKeys.isEmpty && _revealedKey == null) return;
    final liveKeys = <String>{
      for (final node in room.nodes)
        for (final agent in node.agents) _agentKey(node, agent),
    };
    final onlineKeys = <String>{
      for (final node in room.nodes)
        if (node.online)
          for (final agent in node.agents) _agentKey(node, agent),
    };
    _closedKeys.removeWhere((key) => !liveKeys.contains(key));
    if (_revealedKey != null && !onlineKeys.contains(_revealedKey)) {
      _revealedKey = null;
    }
  }

  Future<void> _closeAgent(RoomNode node, RoomAgent agent) async {
    final callback = widget.onCloseAgentTab;
    if (!node.online || callback == null) return;
    final key = _agentKey(node, agent);
    if (_inFlightCloseKeys.contains(key)) {
      if (_revealedKey == key) {
        setState(() {
          _revealedKey = null;
        });
      }
      return;
    }
    final epoch = _roomEpoch;

    setState(() {
      if (_revealedKey == key) {
        _revealedKey = null;
      }
      _closedKeys.add(key);
      _inFlightCloseKeys.add(key);
    });

    bool ok;
    try {
      ok = await callback(node, agent);
    } catch (_) {
      ok = false;
    }

    if (!mounted || epoch != _roomEpoch) return;

    setState(() {
      _inFlightCloseKeys.remove(key);
      if (ok) {
        if (!_roomContainsKey(widget.controller.room, key)) {
          _closedKeys.remove(key);
        }
      } else {
        _closedKeys.remove(key);
      }
    });

    if (!ok) {
      ScaffoldMessenger.maybeOf(context)?.showSnackBar(
        SnackBar(content: Text('Could not close tab on ${node.name}.')),
      );
    }
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(
        title: const Text('Room'),
        actions: buildRoomAppBarActions(
          context: context,
          controller: widget.controller,
          hasOpenWork: widget.hasOpenWork,
          onOpenAppearance: widget.onOpenAppearance,
          onSendFeedback: widget.onSendFeedback,
          onDisconnect: widget.onDisconnect,
          activeWebTabCount: widget.activeWebTabCount,
          onOpenWebHub: widget.onOpenWebHub,
          bodyOwnsInitialLoading: true,
        ),
      ),
      body: TunnBackdrop(
        palette: widget.palette,
        child: SafeArea(
          child: ListenableBuilder(
            listenable: widget.controller,
            builder: (context, _) => _buildBody(context),
          ),
        ),
      ),
    );
  }

  Widget _nodeCard(RoomNode node) {
    return _NodeCard(
      node: node,
      onOpenTerminal: () {
        _clearRevealed();
        widget.onOpenTerminal(node);
      },
      onOpenNodeWeb: widget.onOpenNodeWeb == null
          ? null
          : () {
              _clearRevealed();
              widget.onOpenNodeWeb!(node);
            },
    );
  }

  Widget _agentRow(
    BuildContext context, {
    required _AgentEntry entry,
    required DateTime now,
  }) {
    final theme = Theme.of(context);
    final key = _agentKey(entry.node, entry.agent);
    final canClose = entry.node.online && widget.onCloseAgentTab != null;
    final danger = widget.palette.dangerFor(theme.brightness);
    final onDanger =
        ThemeData.estimateBrightnessForColor(danger) == Brightness.dark
        ? Colors.white
        : Colors.black;
    final cardMargin = theme.cardTheme.margin ?? const EdgeInsets.all(4);
    final cardShape = theme.cardTheme.shape;
    final cardRadius = cardShape is RoundedRectangleBorder
        ? cardShape.borderRadius
        : BorderRadius.circular(10);

    return _SwipeRevealCloseRow(
      key: ValueKey('room-agent-swipe:$key'),
      enabled: canClose,
      revealed: canClose && _revealedKey == key,
      onRevealChanged: (revealed) => _setRevealed(key, revealed),
      onClose: () => unawaited(_closeAgent(entry.node, entry.agent)),
      dangerColor: danger,
      onDangerColor: onDanger,
      cardMargin: cardMargin,
      cardBorderRadius: cardRadius,
      closeButtonKey: ValueKey('room-agent-close:$key'),
      child: AgentListRow(
        rowKey: ValueKey('room-agent-row:$key'),
        nodeName: entry.node.name,
        agent: entry.agent,
        palette: widget.palette,
        relativeTime: formatCompactRelativeTime(
          entry.agent.effectiveSince,
          now: now,
        ),
        onTap: entry.node.online
            ? () {
                _clearRevealed();
                widget.onOpenTerminal(
                  entry.node,
                  initialTabId: entry.agent.tab,
                );
              }
            : null,
      ),
    );
  }

  Widget _buildBody(BuildContext context) {
    final room = widget.controller.room;
    if (room == null) {
      if (widget.controller.status == RoomStatus.error) {
        return _ErrorState(
          message: widget.controller.errorMessage ?? 'Could not load the room.',
          isHostKeyMismatch: widget.controller.isHostKeyMismatch,
          onRetry: widget.controller.refresh,
          onReenroll: widget.controller.showOnboarding,
          onResetHostKey: () =>
              unawaited(confirmResetRelayHostKey(context, widget.controller)),
        );
      }
      return const TunnSurfaceOverlay(
        loading: true,
        title: 'Connecting to your room…',
      );
    }

    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final allAgents = _allAgents(room);
    final visibleAgents = [
      for (final entry in allAgents)
        if (!_closedKeys.contains(_agentKey(entry.node, entry.agent))) entry,
    ];
    final now = widget.clock();
    return RefreshIndicator(
      color: colorScheme.primary,
      onRefresh: widget.controller.pullRefresh,
      child: ListView(
        padding: const EdgeInsets.fromLTRB(
          TunnSpace.lg,
          TunnSpace.md,
          TunnSpace.lg,
          TunnSpace.xxl,
        ),
        children: [
          _RoomHeader(
            room: room,
            onTap: () {
              _clearRevealed();
              widget.onOpenRoomInfo();
            },
          ),
          const SizedBox(height: TunnSpace.xl),
          const TunnSectionLabel('Nodes'),
          const SizedBox(height: TunnSpace.md),
          if (room.nodes.isEmpty)
            const _EmptyNodes()
          else
            for (final node in room.nodes) ...[
              _nodeCard(node),
              const SizedBox(height: 8),
            ],
          if (visibleAgents.isNotEmpty) ...[
            const SizedBox(height: TunnSpace.lg),
            const TunnSectionLabel('Agents'),
            const SizedBox(height: TunnSpace.md),
            for (final entry in visibleAgents) ...[
              _agentRow(context, entry: entry, now: now),
              const SizedBox(height: 8),
            ],
          ],
          if (widget.controller.errorMessage != null) ...[
            const SizedBox(height: 12),
            Text(
              widget.controller.errorMessage!,
              style: TextStyle(color: colorScheme.error),
            ),
            if (widget.controller.isHostKeyMismatch) ...[
              const SizedBox(height: TunnSpace.sm),
              RelayHostKeyMismatchNotice(
                onResetHostKey: () => unawaited(
                  confirmResetRelayHostKey(context, widget.controller),
                ),
              ),
            ],
          ],
        ],
      ),
    );
  }
}

/// Swipe-left-to-reveal row exposing a right-aligned destructive `Close`
/// action tray. Tapping the foreground card while revealed closes the tray
/// instead of triggering the card's own tap handler.
class _SwipeRevealCloseRow extends StatefulWidget {
  const _SwipeRevealCloseRow({
    required this.enabled,
    required this.revealed,
    required this.onRevealChanged,
    required this.onClose,
    required this.dangerColor,
    required this.onDangerColor,
    required this.cardMargin,
    required this.cardBorderRadius,
    required this.closeButtonKey,
    required this.child,
    super.key,
  });

  final bool enabled;
  final bool revealed;
  final ValueChanged<bool> onRevealChanged;
  final VoidCallback onClose;
  final Color dangerColor;
  final Color onDangerColor;
  final EdgeInsetsGeometry cardMargin;
  final BorderRadiusGeometry cardBorderRadius;
  final Key closeButtonKey;
  final Widget child;

  @override
  State<_SwipeRevealCloseRow> createState() => _SwipeRevealCloseRowState();
}

class _SwipeRevealCloseRowState extends State<_SwipeRevealCloseRow>
    with SingleTickerProviderStateMixin {
  static const double _actionWidth = 84;
  static const Duration _animationDuration = Duration(milliseconds: 180);

  late final AnimationController _controller;
  bool _dragging = false;

  @override
  void initState() {
    super.initState();
    _controller = AnimationController(
      vsync: this,
      duration: _animationDuration,
      value: widget.enabled && widget.revealed ? 1.0 : 0.0,
    );
  }

  @override
  void didUpdateWidget(covariant _SwipeRevealCloseRow oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (!widget.enabled) {
      _dragging = false;
      if (_controller.value > 0) {
        unawaited(_controller.animateTo(0.0, curve: Curves.easeOutCubic));
      }
      return;
    }
    if (widget.revealed != oldWidget.revealed && !_dragging) {
      unawaited(
        _controller.animateTo(
          widget.revealed ? 1.0 : 0.0,
          curve: Curves.easeOutCubic,
        ),
      );
    }
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  void _closeTray() {
    _dragging = false;
    unawaited(_controller.animateTo(0.0, curve: Curves.easeOutCubic));
    widget.onRevealChanged(false);
  }

  void _handleDragStart(DragStartDetails details) {
    if (!widget.enabled) return;
    _dragging = true;
    _controller.stop();
  }

  void _handleDragUpdate(DragUpdateDetails details) {
    if (!widget.enabled) return;
    final next = (_controller.value - details.delta.dx / _actionWidth).clamp(
      0.0,
      1.0,
    );
    _controller.value = next;
    if (next > 0 && !widget.revealed) {
      widget.onRevealChanged(true);
    }
  }

  void _handleDragEnd(DragEndDetails details) {
    if (!widget.enabled) return;
    _dragging = false;
    final velocity = details.primaryVelocity ?? 0;
    final shouldReveal =
        velocity < -300 || (velocity <= 300 && _controller.value >= 0.45);
    unawaited(
      _controller.animateTo(
        shouldReveal ? 1.0 : 0.0,
        curve: Curves.easeOutCubic,
      ),
    );
    widget.onRevealChanged(shouldReveal);
  }

  void _handleDragCancel() {
    if (!widget.enabled) return;
    _dragging = false;
    final shouldReveal = _controller.value >= 0.45;
    unawaited(
      _controller.animateTo(
        shouldReveal ? 1.0 : 0.0,
        curve: Curves.easeOutCubic,
      ),
    );
    widget.onRevealChanged(shouldReveal);
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final zeroMarginTheme = theme.copyWith(
      cardTheme: theme.cardTheme.copyWith(margin: EdgeInsets.zero),
    );

    return Padding(
      padding: widget.cardMargin,
      child: ClipRRect(
        borderRadius: widget.cardBorderRadius,
        child: GestureDetector(
          behavior: HitTestBehavior.translucent,
          onHorizontalDragStart: widget.enabled ? _handleDragStart : null,
          onHorizontalDragUpdate: widget.enabled ? _handleDragUpdate : null,
          onHorizontalDragEnd: widget.enabled ? _handleDragEnd : null,
          onHorizontalDragCancel: widget.enabled ? _handleDragCancel : null,
          child: AnimatedBuilder(
            animation: _controller,
            builder: (context, child) {
              final value = _controller.value;
              final isOpen = widget.revealed || value > 0.01;
              return Stack(
                children: [
                  if (value > 0)
                    Positioned.fill(
                      child: IgnorePointer(
                        ignoring: value < 0.5,
                        child: ColoredBox(
                          color: widget.dangerColor,
                          child: Align(
                            alignment: Alignment.centerRight,
                            child: SizedBox(
                              width: _actionWidth,
                              height: double.infinity,
                              child: Material(
                                color: widget.dangerColor,
                                child: InkWell(
                                  key: widget.closeButtonKey,
                                  onTap: widget.onClose,
                                  child: Center(
                                    child: Column(
                                      mainAxisSize: MainAxisSize.min,
                                      children: [
                                        Icon(
                                          Icons.close_rounded,
                                          color: widget.onDangerColor,
                                          size: 18,
                                        ),
                                        const SizedBox(height: 2),
                                        Text(
                                          'Close',
                                          style: theme.textTheme.labelMedium
                                              ?.copyWith(
                                                color: widget.onDangerColor,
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
                      ),
                    ),
                  Transform.translate(
                    offset: Offset(-value * _actionWidth, 0),
                    child: GestureDetector(
                      behavior: HitTestBehavior.opaque,
                      onTap: isOpen ? _closeTray : null,
                      child: AbsorbPointer(absorbing: isOpen, child: child),
                    ),
                  ),
                ],
              );
            },
            child: Theme(data: zeroMarginTheme, child: widget.child),
          ),
        ),
      ),
    );
  }
}

/// The room's identity card: the room name, your identity in it, and a node
/// count summary. Tapping it opens the Room info page, which holds the
/// device-global NAT/edge reading — so mounting the room never runs a
/// background STUN/relay probe, and the summary carries only the node counts
/// the room page already holds (no NAT / relay / RTT text). The card is
/// deliberately icon-less on the right: the summary line is the tap hint.
class _RoomHeader extends StatelessWidget {
  const _RoomHeader({required this.room, required this.onTap});

  final RoomInfo room;
  final VoidCallback onTap;

  /// `3 nodes · 2 online` (singular for one node).
  static String _summary(RoomInfo room) {
    final total = room.nodes.length;
    final online = room.nodes.where((node) => node.online).length;
    return '$total ${total == 1 ? 'node' : 'nodes'} · $online online';
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Card(
      key: const ValueKey('room-header'),
      elevation: 0,
      color: colorScheme.surfaceContainerHighest,
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onTap,
        child: Padding(
          padding: const EdgeInsets.all(16),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Row(
                children: [
                  Icon(Icons.groups_rounded, color: colorScheme.primary),
                  const SizedBox(width: 10),
                  Expanded(
                    child: Text(
                      room.room,
                      style: theme.textTheme.titleLarge?.copyWith(
                        fontWeight: FontWeight.w800,
                      ),
                    ),
                  ),
                ],
              ),
              const SizedBox(height: 6),
              Text(
                'you are ${room.self.isEmpty ? 'unknown' : room.self}',
                style: theme.textTheme.bodyMedium?.copyWith(
                  color: colorScheme.onSurfaceVariant,
                ),
              ),
              const SizedBox(height: 2),
              Text(
                _summary(room),
                key: const ValueKey('room-header-summary'),
                style: theme.textTheme.bodySmall?.copyWith(
                  color: colorScheme.onSurfaceVariant,
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

class _NodeCard extends StatelessWidget {
  const _NodeCard({
    required this.node,
    required this.onOpenTerminal,
    this.onOpenNodeWeb,
  });

  final RoomNode node;
  final VoidCallback onOpenTerminal;
  final VoidCallback? onOpenNodeWeb;

  @override
  Widget build(BuildContext context) {
    final online = node.online;
    return Opacity(
      opacity: online ? 1.0 : 0.55,
      child: TunnListRow(
        onTap: online ? onOpenTerminal : null,
        leading: _NodeStatusIndicator(online: online),
        title: node.name,
        subtitle: [
          online
              ? (node.platform.isEmpty ? 'online' : node.platform)
              : 'offline',
          if (node.note.isNotEmpty) node.note,
        ].join(' · '),
        subtitleMaxLines: 2,
        // A tappable node reads as a disclosure row; online nodes also expose a
        // direct 🌐 port launcher so HTTP services are 1 tap away without
        // opening a terminal first.
        trailing: [
          if (online && onOpenNodeWeb != null)
            TunnRowAction(
              key: ValueKey('room-node-web:${node.name}'),
              tooltip: 'Open web service on ${node.name}',
              icon: Icons.public_rounded,
              onPressed: onOpenNodeWeb!,
            ),
          if (online)
            Icon(
              Icons.chevron_right_rounded,
              color: Theme.of(context).colorScheme.onSurfaceVariant,
            ),
        ],
      ),
    );
  }
}

typedef _AgentEntry = ({RoomNode node, RoomAgent agent});

int _agentStateOrder(AgentState state) => switch (state) {
  AgentState.blocked => 0,
  AgentState.error => 1,
  AgentState.done => 2,
  AgentState.working => 3,
  AgentState.idle => 4,
};

/// All agents across all nodes (including `idle`), ordered by urgency
/// (`blocked` -> `error` -> `done` -> `working` -> `idle`) with deterministic
/// tie-breakers.
List<_AgentEntry> _allAgents(RoomInfo room) {
  final entries = <_AgentEntry>[
    for (final node in room.nodes)
      for (final agent in node.agents) (node: node, agent: agent),
  ];
  entries.sort((a, b) {
    final byState = _agentStateOrder(
      a.agent.state,
    ).compareTo(_agentStateOrder(b.agent.state));
    if (byState != 0) return byState;
    final byNode = a.node.name.compareTo(b.node.name);
    if (byNode != 0) return byNode;
    final byTab = a.agent.tab.compareTo(b.agent.tab);
    if (byTab != 0) return byTab;
    return a.agent.since.compareTo(b.agent.since);
  });
  return entries;
}

/// The node card's leading well: the same machine glyph as Browser Home's
/// node rows, with a status dot at its corner — gray offline, green online.
class _NodeStatusIndicator extends StatelessWidget {
  const _NodeStatusIndicator({required this.online});

  final bool online;

  static const Color _online = Color(0xFF22C55E);

  @override
  Widget build(BuildContext context) {
    final colorScheme = Theme.of(context).colorScheme;
    return SizedBox.square(
      dimension: 36,
      child: Stack(
        clipBehavior: Clip.none,
        children: [
          TunnIconWell.icon(Icons.computer_rounded),
          Positioned(
            right: -3,
            bottom: -3,
            child: Container(
              key: const ValueKey('node-status-dot'),
              width: 12,
              height: 12,
              decoration: BoxDecoration(
                shape: BoxShape.circle,
                color: online ? _online : colorScheme.outline,
                border: Border.all(
                  color: colorScheme.surfaceContainerHighest,
                  width: 2,
                ),
              ),
            ),
          ),
        ],
      ),
    );
  }
}

class _EmptyNodes extends StatelessWidget {
  const _EmptyNodes();

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      elevation: 0,
      color: theme.colorScheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(16),
        child: Text(
          'No nodes yet. On the machine you want to reach, run '
          '`ssh tunn.sh connect | sh`.',
          style: theme.textTheme.bodyMedium?.copyWith(height: 1.35),
        ),
      ),
    );
  }
}

class _ErrorState extends StatelessWidget {
  const _ErrorState({
    required this.message,
    required this.isHostKeyMismatch,
    required this.onRetry,
    required this.onReenroll,
    required this.onResetHostKey,
  });

  final String message;
  final bool isHostKeyMismatch;
  final VoidCallback onRetry;
  final VoidCallback onReenroll;
  final VoidCallback onResetHostKey;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.cloud_off_rounded, size: 40, color: colorScheme.error),
            const SizedBox(height: 12),
            Text(message, textAlign: TextAlign.center),
            if (isHostKeyMismatch) ...[
              const SizedBox(height: 8),
              Text(
                relayHostKeyMismatchHint,
                key: const ValueKey('room-error-host-key-hint'),
                textAlign: TextAlign.center,
                style: theme.textTheme.bodySmall?.copyWith(
                  color: colorScheme.onSurfaceVariant,
                  height: 1.35,
                ),
              ),
            ],
            const SizedBox(height: 16),
            Wrap(
              alignment: WrapAlignment.center,
              spacing: 8,
              runSpacing: 8,
              children: [
                TextButton(
                  onPressed: onReenroll,
                  child: const Text('Re-enroll'),
                ),
                if (isHostKeyMismatch)
                  OutlinedButton(
                    key: const ValueKey('room-error-reset-host-key'),
                    onPressed: onResetHostKey,
                    child: const Text('Reset host key'),
                  ),
                FilledButton(onPressed: onRetry, child: const Text('Retry')),
              ],
            ),
          ],
        ),
      ),
    );
  }
}
