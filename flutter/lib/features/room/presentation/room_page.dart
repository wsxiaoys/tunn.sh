import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/agent_widgets.dart';
import 'package:tunn_app/features/room/presentation/relay_host_key_dialog.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';
import 'package:tunn_app/features/room/presentation/widgets/invite_sheet.dart';

export 'package:tunn_app/features/room/domain/room_info.dart' show RoomSection;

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
/// nodes and agents in the room. Tapping an online node opens a two-hop
/// terminal; tapping the room header card opens the Members page.
class RoomPage extends StatefulWidget {
  const RoomPage({
    required this.controller,
    required this.hasOpenWork,
    required this.palette,
    required this.onOpenTerminal,
    required this.onOpenAppearance,
    required this.onOpenRoomInfo,
    required this.onDisconnect,
    this.onOpenNetwork,
    this.networkSubtitle,
    this.onCloseAgentTab,
    this.onSendFeedback,
    this.activeWebTabCount = 0,
    this.webSectionBuilder,
    this.onOpenNodeWeb,
    this.section,
    this.onSectionChanged,
    this.managementController,
    this.clock = DateTime.now,
    super.key,
  }) : assert(
         (section == null) == (onSectionChanged == null),
         'section and onSectionChanged must be provided together',
       );

  final RoomController controller;

  /// Returns true when any terminal session or browser tab is open, so the
  /// Disconnect menu action asks for confirmation first.
  final bool Function() hasOpenWork;

  final AppPalette palette;
  final OpenTerminalCallback onOpenTerminal;

  /// Closes an agent tab on a node when swiped left in the Agents section.
  /// When null, swipe-left close is disabled.
  final CloseAgentTabCallback? onCloseAgentTab;

  final VoidCallback onOpenAppearance;

  /// Opens the shared app-wide Network sheet (exit node, System VPN, routing,
  /// and Host rewrite overrides).
  final VoidCallback? onOpenNetwork;

  /// Concise live status subtitle shown under `Network` in the Room settings
  /// menu (e.g. `Direct`, `tokyo-vps`, `VPN · tokyo-vps`, or `System VPN`).
  final String? networkSubtitle;

  /// Opens the Members page (nodes & devices management). The room header
  /// card is its only entry.
  final VoidCallback onOpenRoomInfo;
  final VoidCallback? onSendFeedback;

  /// Number of open web/browser tabs surfaced as the count in the `Web`
  /// section segment.
  final int activeWebTabCount;

  /// Optional inline builder for the `Web` section content (provided by
  /// `AppShell` so `features/room` stays decoupled from `features/browser`).
  final WidgetBuilder? webSectionBuilder;

  /// Opens the node's HTTP port picker directly without entering Terminal.
  final ValueChanged<RoomNode>? onOpenNodeWeb;

  /// Disconnects from the room, returning to the pre-connection onboarding
  /// screen. The shell tears down live sessions and browser tabs first.
  final VoidCallback onDisconnect;

  /// Optional controlled Room section (`Nodes`, `Agents`, or `Web`) paired
  /// with [onSectionChanged]. Falls back to local state starting on
  /// [RoomSection.nodes] when omitted.
  final RoomSection? section;

  /// Called when the user switches the section bar in controlled mode.
  final ValueChanged<RoomSection>? onSectionChanged;

  /// Optional room management controller for active invite banners.
  final RoomManagementController? managementController;

  /// Injectable clock for deterministic relative time formatting in tests.
  final DateTime Function() clock;

  @override
  State<RoomPage> createState() => _RoomPageState();
}

class _RoomPageState extends State<RoomPage> {
  RoomSection _section = RoomSection.nodes;

  RoomSection get _effectiveSection => widget.section ?? _section;

  void _selectSection(RoomSection next) {
    if (_effectiveSection == next) return;
    if (_effectiveSection == RoomSection.web) {
      FocusManager.instance.primaryFocus?.unfocus();
    }
    if (widget.onSectionChanged != null) {
      widget.onSectionChanged!(next);
    } else {
      setState(() => _section = next);
    }
  }
  final Set<String> _inFlightCloseKeys = <String>{};
  final Set<String> _closedKeys = <String>{};
  final Map<String, int> _dismissGenerations = <String, int>{};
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
    widget.managementController?.registerInviteView();
  }

  @override
  void didUpdateWidget(covariant RoomPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if ((oldWidget.section ?? _section) == RoomSection.web &&
        _effectiveSection != RoomSection.web) {
      FocusManager.instance.primaryFocus?.unfocus();
    }
    if (oldWidget.controller != widget.controller) {
      oldWidget.controller.removeListener(_onControllerChanged);
      widget.controller.addListener(_onControllerChanged);
      _resetRoomState(widget.controller.room?.room);
    }
    if (oldWidget.managementController != widget.managementController) {
      oldWidget.managementController?.unregisterInviteView();
      widget.managementController?.registerInviteView();
    }
  }

  @override
  void dispose() {
    widget.managementController?.unregisterInviteView();
    widget.controller.removeListener(_onControllerChanged);
    super.dispose();
  }

  void _resetRoomState(String? nextRoomName) {
    _roomEpoch++;
    _roomName = nextRoomName;
    _inFlightCloseKeys.clear();
    _closedKeys.clear();
    _dismissGenerations.clear();
  }

  void _onControllerChanged() {
    final room = widget.controller.room;
    if (room == null || room.room != _roomName) {
      _resetRoomState(room?.room);
      return;
    }
    if (_closedKeys.isEmpty && _dismissGenerations.isEmpty) return;
    final liveKeys = <String>{
      for (final node in room.nodes)
        for (final agent in node.agents) _agentKey(node, agent),
    };
    _closedKeys.removeWhere((key) => !liveKeys.contains(key));
    _dismissGenerations.removeWhere((key, _) => !liveKeys.contains(key));
  }

  Future<void> _closeAgent(RoomNode node, RoomAgent agent) async {
    final key = _agentKey(node, agent);
    final callback = widget.onCloseAgentTab;
    if (!node.online || callback == null || _inFlightCloseKeys.contains(key)) {
      // A Dismissible whose resize animation already completed must unmount on
      // the next frame; bump its generation so it remounts cleanly.
      setState(() {
        _dismissGenerations[key] = (_dismissGenerations[key] ?? 0) + 1;
      });
      return;
    }
    final epoch = _roomEpoch;

    final unmountFrame = Completer<void>();
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!unmountFrame.isCompleted) {
        unmountFrame.complete();
      }
    });

    setState(() {
      _closedKeys.add(key);
      _inFlightCloseKeys.add(key);
    });

    bool ok;
    try {
      ok = await callback(node, agent);
    } catch (_) {
      ok = false;
    }

    if (!ok && !unmountFrame.isCompleted) {
      // Ensure the dismissed Dismissible has been unmounted on the frame
      // following onDismissed before rolling the row back into the tree.
      await unmountFrame.future;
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

  void _openActiveInvite(ActiveInvite invite) {
    final mgmt = widget.managementController;
    if (mgmt == null) return;
    switch (invite.kind) {
      case InviteKind.node:
        unawaited(showAddComputerSheet(context, controller: mgmt));
      case InviteKind.device:
        unawaited(showAddDeviceSheet(context, controller: mgmt));
    }
  }

  @override
  Widget build(BuildContext context) {
    final mgmt = widget.managementController;
    final listenable = mgmt == null
        ? widget.controller
        : Listenable.merge([widget.controller, mgmt]);
    return Scaffold(
      appBar: AppBar(
        title: const Text('Room'),
        actions: buildRoomAppBarActions(
          context: context,
          controller: widget.controller,
          hasOpenWork: widget.hasOpenWork,
          onOpenAppearance: widget.onOpenAppearance,
          onOpenNetwork: widget.onOpenNetwork,
          networkSubtitle: widget.networkSubtitle,
          onSendFeedback: widget.onSendFeedback,
          onDisconnect: widget.onDisconnect,
          bodyOwnsInitialLoading: true,
        ),
      ),
      body: TunnBackdrop(
        palette: widget.palette,
        child: SafeArea(
          child: ListenableBuilder(
            listenable: listenable,
            builder: (context, _) => _buildBody(context),
          ),
        ),
      ),
    );
  }

  Widget _nodeCard(RoomNode node) {
    return _NodeCard(
      node: node,
      onOpenTerminal: () => widget.onOpenTerminal(node),
      onOpenNodeWeb: widget.onOpenNodeWeb == null
          ? null
          : () => widget.onOpenNodeWeb!(node),
    );
  }

  Widget _agentRow({required _AgentEntry entry, required DateTime now}) {
    final key = _agentKey(entry.node, entry.agent);
    final canClose = entry.node.online && widget.onCloseAgentTab != null;
    final dismissGen = _dismissGenerations[key] ?? 0;

    return Dismissible(
      key: ValueKey('room-agent-dismiss:$_roomEpoch:$key:$dismissGen'),
      direction: canClose ? DismissDirection.endToStart : DismissDirection.none,
      confirmDismiss: (_) async =>
          canClose && !_inFlightCloseKeys.contains(key),
      onDismissed: (_) => unawaited(_closeAgent(entry.node, entry.agent)),
      background: const _AgentCloseBackground(),
      child: AgentListRow(
        rowKey: ValueKey('room-agent-row:$key'),
        nodeName: entry.node.name,
        agent: entry.agent,
        palette: widget.palette,
        relativeTime: formatCompactRelativeTime(
          entry.agent.effectiveSince,
          now: now,
        ),
        onTap: entry.node.online || entry.node.sleeping
            ? () => widget.onOpenTerminal(
                entry.node,
                initialTabId: entry.agent.tab,
              )
            : () {
                ScaffoldMessenger.maybeOf(context)
                  ?..hideCurrentSnackBar()
                  ..showSnackBar(
                    SnackBar(
                      content: Text('${entry.node.name} is offline'),
                      duration: const Duration(seconds: 2),
                    ),
                  );
              },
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
          onReenroll: widget.onDisconnect,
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
    final activeInvite = widget.managementController?.activeInvite;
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
          _RoomHeader(room: room, onTap: widget.onOpenRoomInfo),
          if (activeInvite != null) ...[
            const SizedBox(height: TunnSpace.md),
            _ActiveInviteBanner(
              invite: activeInvite,
              onTap: () => _openActiveInvite(activeInvite),
            ),
          ],
          const SizedBox(height: TunnSpace.lg),
          _RoomSectionBar(
            selected: _effectiveSection,
            nodeCount: room.nodes.length,
            agentCount: visibleAgents.length,
            webTabCount: widget.activeWebTabCount,
            urgentAgentDotColor: _urgentAgentDotColor(
              visibleAgents,
              widget.palette,
              theme.brightness,
            ),
            onSelected: _selectSection,
          ),
          const SizedBox(height: TunnSpace.lg),
          if (_effectiveSection == RoomSection.nodes) ...[
            if (room.nodes.isEmpty)
              const _EmptyNodes()
            else
              for (final node in room.nodes) ...[
                _nodeCard(node),
                const SizedBox(height: 8),
              ],
          ] else if (_effectiveSection == RoomSection.agents) ...[
            if (visibleAgents.isEmpty)
              const _EmptyAgents()
            else
              for (final entry in visibleAgents) ...[
                _agentRow(entry: entry, now: now),
                const SizedBox(height: 8),
              ],
          ] else if (widget.webSectionBuilder != null) ...[
            widget.webSectionBuilder!(context),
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

Color? _urgentAgentDotColor(
  List<_AgentEntry> agents,
  AppPalette palette,
  Brightness brightness,
) {
  AgentState? urgentState;
  for (final entry in agents) {
    final state = entry.agent.state;
    if (state == AgentState.blocked) {
      urgentState = AgentState.blocked;
      break;
    }
    if (state == AgentState.error) {
      urgentState = AgentState.error;
    }
  }
  if (urgentState == null) return null;
  return agentStatusColor(urgentState, palette, brightness);
}

class _RoomSectionBar extends StatelessWidget {
  const _RoomSectionBar({
    required this.selected,
    required this.nodeCount,
    required this.agentCount,
    required this.webTabCount,
    required this.urgentAgentDotColor,
    required this.onSelected,
  });

  final RoomSection selected;
  final int nodeCount;
  final int agentCount;
  final int webTabCount;
  final Color? urgentAgentDotColor;
  final ValueChanged<RoomSection> onSelected;

  @override
  Widget build(BuildContext context) {
    final scheme = Theme.of(context).colorScheme;
    return Container(
      key: const ValueKey('room-section-tabs'),
      padding: const EdgeInsets.all(3),
      decoration: BoxDecoration(
        color: scheme.surfaceContainerHigh,
        borderRadius: BorderRadius.circular(10),
        border: Border.all(
          color: scheme.outlineVariant.withValues(alpha: 0.5),
          width: 0.5,
        ),
      ),
      child: Row(
        children: [
          _buildSegment(
            context: context,
            section: RoomSection.nodes,
            label: 'Nodes',
            count: nodeCount,
            segmentKey: const ValueKey('room-section-nodes'),
          ),
          _buildSegment(
            context: context,
            section: RoomSection.agents,
            label: 'Agents',
            count: agentCount,
            urgentDotColor: urgentAgentDotColor,
            segmentKey: const ValueKey('room-section-agents'),
          ),
          _buildSegment(
            context: context,
            section: RoomSection.web,
            label: 'Web',
            count: webTabCount,
            segmentKey: const ValueKey('room-section-web'),
          ),
        ],
      ),
    );
  }

  Widget _buildSegment({
    required BuildContext context,
    required RoomSection section,
    required String label,
    required int count,
    required Key segmentKey,
    Color? urgentDotColor,
  }) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final isSelected = selected == section;
    final labelStyle = theme.textTheme.labelMedium?.copyWith(
      color: isSelected ? scheme.onSurface : scheme.onSurfaceVariant,
      fontWeight: isSelected ? FontWeight.w600 : FontWeight.w500,
    );
    final countStyle = theme.textTheme.labelSmall?.copyWith(
      color: scheme.onSurfaceVariant.withValues(alpha: isSelected ? 0.85 : 0.72),
      fontWeight: FontWeight.w500,
      fontFeatures: const [FontFeature.tabularFigures()],
    );
    return Expanded(
      child: Semantics(
        button: true,
        selected: isSelected,
        child: Material(
          color: isSelected ? scheme.surfaceContainerHighest : Colors.transparent,
          borderRadius: BorderRadius.circular(7),
          child: InkWell(
            key: segmentKey,
            borderRadius: BorderRadius.circular(7),
            onTap: () => onSelected(section),
            child: Padding(
              padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 7),
              child: Center(
                child: FittedBox(
                  fit: BoxFit.scaleDown,
                  child: Row(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      Text(
                        label,
                        maxLines: 1,
                        softWrap: false,
                        style: labelStyle,
                      ),
                      const SizedBox(width: 5),
                      Text(
                        '$count',
                        maxLines: 1,
                        softWrap: false,
                        style: countStyle,
                      ),
                      if (urgentDotColor != null) ...[
                        const SizedBox(width: 5),
                        AgentStatusDot(
                          key: const ValueKey(
                            'room-section-agents-urgent-dot',
                          ),
                          color: urgentDotColor,
                          size: 6,
                        ),
                      ],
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

/// The room's identity card: the room name, your identity in it, and a node
/// count summary. Tapping it opens the Members page. Mounting the room never
/// runs a background STUN/relay probe, and the summary carries only the node
/// counts the room page already holds (no NAT / relay / RTT text). The card is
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
    final status = node.status;
    final tappable =
        status == NodeStatus.online || status == NodeStatus.sleeping;
    final statusSubtitle = switch (status) {
      NodeStatus.online => node.platform.isEmpty ? 'online' : node.platform,
      NodeStatus.sleeping => 'sleeps · wakes on connect',
      NodeStatus.offline => 'offline',
    };
    return Opacity(
      opacity: tappable ? 1.0 : 0.55,
      child: TunnListRow(
        onTap: tappable ? onOpenTerminal : null,
        leading: _NodeStatusIndicator(status: status),
        title: node.name,
        subtitle: [
          statusSubtitle,
          if (node.note.isNotEmpty) node.note,
        ].join(' · '),
        subtitleMaxLines: 2,
        // A tappable node (online or sleeping) reads as a disclosure row;
        // online nodes also expose a direct 🌐 port launcher so HTTP services
        // are 1 tap away without opening a terminal first.
        trailing: [
          if (status == NodeStatus.online && onOpenNodeWeb != null)
            TunnRowAction(
              key: ValueKey('room-node-web:${node.name}'),
              tooltip: 'Open web service on ${node.name}',
              icon: Icons.public_rounded,
              onPressed: onOpenNodeWeb!,
            ),
          if (tappable)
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

/// The remove background a swipe-left reveals behind an agent row.
class _AgentCloseBackground extends StatelessWidget {
  const _AgentCloseBackground();

  @override
  Widget build(BuildContext context) {
    final danger = Theme.of(context).colorScheme.error;
    return Container(
      alignment: Alignment.centerRight,
      padding: const EdgeInsets.symmetric(horizontal: TunnSpace.xl),
      decoration: BoxDecoration(
        color: danger.withValues(alpha: 0.16),
        borderRadius: BorderRadius.circular(TunnRadius.control),
      ),
      child: Icon(Icons.delete_outline_rounded, color: danger),
    );
  }
}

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
/// node rows, with a status dot at its corner — green online, amber sleeping,
/// gray offline.
class _NodeStatusIndicator extends StatelessWidget {
  const _NodeStatusIndicator({required this.status});

  final NodeStatus status;

  static const Color _online = Color(0xFF22C55E);
  static const Color _sleeping = Color(0xFFF59E0B);

  @override
  Widget build(BuildContext context) {
    final colorScheme = Theme.of(context).colorScheme;
    final dotColor = switch (status) {
      NodeStatus.online => _online,
      NodeStatus.sleeping => _sleeping,
      NodeStatus.offline => colorScheme.outline,
    };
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
                color: dotColor,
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

class _ActiveInviteBanner extends StatelessWidget {
  const _ActiveInviteBanner({
    required this.invite,
    required this.onTap,
  });

  final ActiveInvite invite;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final claim = invite.pendingClaim;
    final needsApproval = claim != null;
    final title = needsApproval
        ? 'Approval needed: ${claim.suggestedName} · Tap to review'
        : invite.code.isEmpty
        ? 'Invite active · Tap to open'
        : 'Invite ${invite.code} active · Tap to open';
    return Card(
      key: const ValueKey('room-active-invite-banner'),
      elevation: 0,
      color: needsApproval
          ? scheme.primary.withValues(alpha: 0.14)
          : scheme.surfaceContainerHighest,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(TunnRadius.control),
        side: BorderSide(
          color: needsApproval
              ? scheme.primary.withValues(alpha: 0.45)
              : scheme.onSurface.withValues(alpha: 0.10),
        ),
      ),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onTap,
        child: Padding(
          padding: const EdgeInsets.symmetric(
            horizontal: TunnSpace.md,
            vertical: TunnSpace.md,
          ),
          child: Row(
            children: [
              if (needsApproval)
                Icon(
                  Icons.verified_user_outlined,
                  size: 18,
                  color: scheme.primary,
                )
              else
                const SizedBox.square(
                  dimension: 16,
                  child: CircularProgressIndicator(strokeWidth: 2),
                ),
              const SizedBox(width: TunnSpace.md),
              Expanded(
                child: Text(
                  title,
                  style: theme.textTheme.bodyMedium?.copyWith(
                    fontWeight: FontWeight.w600,
                    color: needsApproval ? scheme.primary : scheme.onSurface,
                  ),
                ),
              ),
              const SizedBox(width: TunnSpace.xs),
              Icon(
                Icons.chevron_right_rounded,
                color: needsApproval ? scheme.primary : scheme.onSurfaceVariant,
              ),
            ],
          ),
        ),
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
      key: const ValueKey('room-empty-nodes-card'),
      elevation: 0,
      color: theme.colorScheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.lg),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Text(
              'No computers yet',
              style: theme.textTheme.titleSmall?.copyWith(
                fontWeight: FontWeight.w700,
              ),
            ),
            const SizedBox(height: TunnSpace.xs),
            Text(
              'Add a computer from Members, or run `ssh tunn.sh connect | sh` '
              'on the machine you want to reach.',
              style: theme.textTheme.bodyMedium?.copyWith(
                color: theme.colorScheme.onSurfaceVariant,
                height: 1.35,
              ),
            ),
          ],
        ),
      ),
    );
  }
}

class _EmptyAgents extends StatelessWidget {
  const _EmptyAgents();

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      key: const ValueKey('room-empty-agents-card'),
      elevation: 0,
      color: theme.colorScheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.lg),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Text(
              'No active agents',
              style: theme.textTheme.titleSmall?.copyWith(
                fontWeight: FontWeight.w700,
              ),
            ),
            const SizedBox(height: TunnSpace.xs),
            Text(
              'Agents running in your node terminals will appear here.',
              style: theme.textTheme.bodyMedium?.copyWith(
                color: theme.colorScheme.onSurfaceVariant,
                height: 1.35,
              ),
            ),
          ],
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
