import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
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
import 'package:tunn_app/features/room/presentation/widgets/room_node_group_card.dart';

/// Callback to open a node's terminal, optionally jumping straight to a
/// specific muxer tab.
typedef OpenTerminalCallback =
    void Function(RoomNode node, {String? initialTabId});

/// Callback to close an agent tab on a node from the Room page.
///
/// Returns true if the close succeeded, false otherwise.
typedef CloseAgentTabCallback =
    Future<bool> Function(RoomNode node, RoomAgent agent);

/// Hierarchical Room view (`Node -> Agents/Tabs`):
/// - Compact tappable room header in the AppBar opening Members.
/// - Search + `All / Active` filter bar for large node fleets (> 5 nodes).
/// - Tier 1: Pinned & active nodes as grouped cards with nested child agents
///   and collapsible idle tabs.
/// - Tier 2: Compact online nodes with 0 agents.
/// - Tier 3: Collapsed-by-default `Sleeping` and `Offline` sections.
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
    this.onOpenNodeWeb,
    this.pinnedNodes,
    this.onTogglePinNode,
    this.managementController,
    this.clock = DateTime.now,
    super.key,
  });

  final RoomController controller;

  /// Returns true when any terminal session or browser tab is open, so the
  /// Disconnect menu action asks for confirmation first.
  final bool Function() hasOpenWork;

  final AppPalette palette;
  final OpenTerminalCallback onOpenTerminal;

  /// Closes an agent tab on a node when swiped left.
  /// When null, swipe-left close is disabled.
  final CloseAgentTabCallback? onCloseAgentTab;

  final VoidCallback onOpenAppearance;

  /// Opens the shared app-wide Network sheet (exit node, System VPN, routing,
  /// and Host rewrite overrides).
  final VoidCallback? onOpenNetwork;

  /// Concise live status subtitle shown under `Network` in the Room settings
  /// menu (e.g. `Direct`, `edge-west`, `VPN · edge-west`, or `System VPN`).
  final String? networkSubtitle;

  /// Opens the Members page (nodes & devices management) from the compact
  /// AppBar room title.
  final VoidCallback onOpenRoomInfo;
  final VoidCallback? onSendFeedback;

  /// Opens the node's HTTP port picker directly without entering Terminal.
  final ValueChanged<RoomNode>? onOpenNodeWeb;

  /// Disconnects from the room, returning to the pre-connection onboarding
  /// screen. The shell tears down live sessions and browser tabs first.
  final VoidCallback onDisconnect;

  /// Optional externally managed set of pinned node names. Falls back to local
  /// in-memory state when omitted.
  final Set<String>? pinnedNodes;

  /// Optional callback invoked when the user toggles a node's pinned state.
  final ValueChanged<String>? onTogglePinNode;

  /// Optional room management controller for active invite banners.
  final RoomManagementController? managementController;

  /// Injectable clock for deterministic relative time formatting in tests.
  final DateTime Function() clock;

  @override
  State<RoomPage> createState() => _RoomPageState();
}

class _RoomPageState extends State<RoomPage> {
  static const int _fleetSearchThreshold = 5;

  final TextEditingController _searchController = TextEditingController();
  final FocusNode _searchFocus = FocusNode();
  String _searchQuery = '';
  bool _activeOnly = false;
  bool _sleepingExpanded = false;
  bool _offlineExpanded = false;
  final Set<String> _expandedIdleNodes = <String>{};
  final Set<String> _localPinnedNodes = <String>{};

  final Set<String> _inFlightCloseKeys = <String>{};
  final Set<String> _closedKeys = <String>{};
  final Map<String, int> _dismissGenerations = <String, int>{};
  String? _roomName;
  int _roomEpoch = 0;

  Set<String> get _effectivePinnedNodes =>
      widget.pinnedNodes ?? _localPinnedNodes;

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
    _searchController.dispose();
    _searchFocus.dispose();
    super.dispose();
  }

  void _resetRoomState(String? nextRoomName) {
    _roomEpoch++;
    _roomName = nextRoomName;
    _inFlightCloseKeys.clear();
    _closedKeys.clear();
    _dismissGenerations.clear();
    _expandedIdleNodes.clear();
    _localPinnedNodes.clear();
    _sleepingExpanded = false;
    _offlineExpanded = false;
    _activeOnly = false;
    _searchQuery = '';
    _searchController.clear();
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

  void _togglePin(RoomNode node) {
    final wasPinned = _effectivePinnedNodes.contains(node.name);
    if (widget.onTogglePinNode != null) {
      widget.onTogglePinNode!(node.name);
    } else {
      setState(() {
        if (wasPinned) {
          _localPinnedNodes.remove(node.name);
        } else {
          _localPinnedNodes.add(node.name);
        }
      });
    }
    final messenger = ScaffoldMessenger.maybeOf(context);
    if (messenger != null) {
      messenger
        ..hideCurrentSnackBar()
        ..showSnackBar(
          SnackBar(
            content: Text(
              wasPinned ? 'Unpinned ${node.name}' : 'Pinned ${node.name}',
            ),
            duration: const Duration(seconds: 2),
          ),
        );
    }
  }

  Future<void> _closeAgent(RoomNode node, RoomAgent agent) async {
    final key = _agentKey(node, agent);
    final callback = widget.onCloseAgentTab;
    if (!node.online || callback == null || _inFlightCloseKeys.contains(key)) {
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
    return ListenableBuilder(
      listenable: listenable,
      builder: (context, _) {
        final room = widget.controller.room;
        return Scaffold(
          appBar: AppBar(
            titleSpacing: TunnSpace.md,
            title: room == null
                ? const Text('Room')
                : _RoomAppBarTitle(
                    room: room,
                    onTap: widget.onOpenRoomInfo,
                  ),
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
              child: _buildBody(context, room),
            ),
          ),
        );
      },
    );
  }

  Widget _nestedAgentRow({
    required RoomNode node,
    required RoomAgent agent,
    required DateTime now,
  }) {
    final key = _agentKey(node, agent);
    final canClose = node.online && widget.onCloseAgentTab != null;
    final dismissGen = _dismissGenerations[key] ?? 0;

    return Dismissible(
      key: ValueKey('room-agent-dismiss:$_roomEpoch:$key:$dismissGen'),
      direction: canClose ? DismissDirection.endToStart : DismissDirection.none,
      confirmDismiss: (_) async =>
          canClose && !_inFlightCloseKeys.contains(key),
      onDismissed: (_) => unawaited(_closeAgent(node, agent)),
      background: const _AgentCloseBackground(),
      child: RoomNestedAgentRow(
        rowKey: ValueKey('room-agent-row:$key'),
        agent: agent,
        palette: widget.palette,
        relativeTime: formatCompactRelativeTime(agent.effectiveSince, now: now),
        onTap: node.online || node.sleeping
            ? () => widget.onOpenTerminal(node, initialTabId: agent.tab)
            : () {
                ScaffoldMessenger.maybeOf(context)
                  ?..hideCurrentSnackBar()
                  ..showSnackBar(
                    SnackBar(
                      content: Text('${node.name} is offline'),
                      duration: const Duration(seconds: 2),
                    ),
                  );
              },
      ),
    );
  }

  List<RoomAgent> _visibleAgentsFor(RoomNode node) {
    final agents = <RoomAgent>[
      for (final agent in node.agents)
        if (!_closedKeys.contains(_agentKey(node, agent))) agent,
    ];
    agents.sort(_compareAgents);
    return agents;
  }

  static bool _matchesNodeQuery(RoomNode node, String lowerQuery) {
    return node.name.toLowerCase().contains(lowerQuery) ||
        node.note.toLowerCase().contains(lowerQuery) ||
        node.platform.toLowerCase().contains(lowerQuery);
  }

  static bool _matchesAgentQuery(RoomAgent agent, String lowerQuery) {
    return agent.title.toLowerCase().contains(lowerQuery) ||
        agent.app.toLowerCase().contains(lowerQuery) ||
        agent.cwd.toLowerCase().contains(lowerQuery) ||
        agent.cwdLabel.toLowerCase().contains(lowerQuery) ||
        agent.workspaceLabel.toLowerCase().contains(lowerQuery) ||
        agent.status.msg.toLowerCase().contains(lowerQuery);
  }

  Widget _buildBody(BuildContext context, RoomInfo? room) {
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
    final now = widget.clock();
    final activeInvite = widget.managementController?.activeInvite;
    final showFleetControls = room.nodes.length > _fleetSearchThreshold;
    final lowerQuery = showFleetControls ? _searchQuery.trim().toLowerCase() : '';
    final isSearching = lowerQuery.isNotEmpty;
    final effectiveActiveOnly = showFleetControls && _activeOnly;
    final pinnedNodes = _effectivePinnedNodes;

    // Partition nodes into tiers after applying search & Active filter.
    final tier1 = <_NodeGroupEntry>[];
    final tier2Online = <RoomNode>[];
    final tier3Sleeping = <RoomNode>[];
    final tier3Offline = <RoomNode>[];

    for (final node in room.nodes) {
      final isPinned = pinnedNodes.contains(node.name);
      final allNodeAgents = _visibleAgentsFor(node);
      final hasNonIdleAgent = allNodeAgents.any(
        (agent) => agent.state != AgentState.idle,
      );

      if (effectiveActiveOnly && !isPinned && !hasNonIdleAgent) {
        continue;
      }

      List<RoomAgent> agentsForDisplay = allNodeAgents;
      bool forceExpandIdle = false;
      if (isSearching) {
        final nodeMatched = _matchesNodeQuery(node, lowerQuery);
        final matchingAgents = <RoomAgent>[
          for (final agent in allNodeAgents)
            if (_matchesAgentQuery(agent, lowerQuery)) agent,
        ];
        if (!nodeMatched && matchingAgents.isEmpty) {
          continue;
        }
        if (!nodeMatched) {
          agentsForDisplay = matchingAgents;
        }
        forceExpandIdle = matchingAgents.any(
          (agent) => agent.state == AgentState.idle,
        );
      }

      final belongsInTier1 =
          isPinned ||
          (agentsForDisplay.isNotEmpty && (node.online || node.sleeping));
      if (belongsInTier1) {
        final nonIdle = <RoomAgent>[
          for (final agent in agentsForDisplay)
            if (agent.state != AgentState.idle) agent,
        ];
        final idle = <RoomAgent>[
          for (final agent in agentsForDisplay)
            if (agent.state == AgentState.idle) agent,
        ];
        tier1.add(
          _NodeGroupEntry(
            node: node,
            isPinned: isPinned,
            nonIdleAgents: nonIdle,
            idleAgents: idle,
            forceExpandIdle: forceExpandIdle,
          ),
        );
      } else {
        switch (node.status) {
          case NodeStatus.online:
            tier2Online.add(node);
          case NodeStatus.sleeping:
            tier3Sleeping.add(node);
          case NodeStatus.offline:
            tier3Offline.add(node);
        }
      }
    }

    tier1.sort(_compareTier1Entries);
    tier2Online.sort((a, b) => a.name.compareTo(b.name));
    tier3Sleeping.sort((a, b) => a.name.compareTo(b.name));
    tier3Offline.sort((a, b) => a.name.compareTo(b.name));

    final hasVisibleNodes =
        tier1.isNotEmpty ||
        tier2Online.isNotEmpty ||
        tier3Sleeping.isNotEmpty ||
        tier3Offline.isNotEmpty;

    return RefreshIndicator(
      color: colorScheme.primary,
      onRefresh: widget.controller.pullRefresh,
      child: ListView(
        physics: const AlwaysScrollableScrollPhysics(),
        padding: const EdgeInsets.fromLTRB(
          TunnSpace.lg,
          TunnSpace.sm,
          TunnSpace.lg,
          TunnSpace.xxl,
        ),
        children: [
          if (activeInvite != null) ...[
            _ActiveInviteBanner(
              invite: activeInvite,
              onTap: () => _openActiveInvite(activeInvite),
            ),
            const SizedBox(height: TunnSpace.md),
          ],
          if (showFleetControls) ...[
            _RoomFleetControls(
              searchController: _searchController,
              searchFocus: _searchFocus,
              activeOnly: _activeOnly,
              onSearchChanged: (value) => setState(() => _searchQuery = value),
              onClearSearch: () {
                _searchController.clear();
                setState(() => _searchQuery = '');
              },
              onActiveOnlyChanged: (value) =>
                  setState(() => _activeOnly = value),
            ),
            const SizedBox(height: TunnSpace.md),
          ],
          if (room.nodes.isEmpty)
            const _EmptyNodes()
          else if (!hasVisibleNodes)
            _EmptyFilteredNodes(
              onClear: () {
                _searchController.clear();
                setState(() {
                  _searchQuery = '';
                  _activeOnly = false;
                });
              },
            )
          else ...[
            // Tier 1: Pinned & Active Nodes (Expanded Grouped Cards)
            for (var i = 0; i < tier1.length; i++) ...[
              if (i > 0) const SizedBox(height: 10),
              _buildGroupCard(tier1[i], now),
            ],
            // Tier 2: Other Online Nodes (0 agents)
            if (tier2Online.isNotEmpty) ...[
              if (tier1.isNotEmpty) ...[
                const SizedBox(height: TunnSpace.lg),
                TunnSectionHeader(
                  key: const ValueKey('room-section-online'),
                  label: TunnSectionLabel('Online · ${tier2Online.length}'),
                ),
                const SizedBox(height: TunnSpace.sm),
              ],
              _buildCompactOnlineGroup(context, tier2Online),
            ],
            // Tier 3: Sleeping & Offline Nodes (Collapsed by default)
            if (tier3Sleeping.isNotEmpty) ...[
              SizedBox(
                height: (tier1.isNotEmpty || tier2Online.isNotEmpty)
                    ? TunnSpace.md
                    : 0,
              ),
              RoomCollapsibleNodeSection(
                toggleKey: const ValueKey('room-section-sleeping-toggle'),
                label: 'Sleeping (${tier3Sleeping.length})',
                dotColor: RoomNodeStatusIndicator.sleepingColor,
                expanded: isSearching || _sleepingExpanded,
                onToggle: () =>
                    setState(() => _sleepingExpanded = !_sleepingExpanded),
                children: [
                  for (final node in tier3Sleeping)
                    RoomCompactNodeRow(
                      node: node,
                      rowKey: ValueKey('room-node-row:${node.name}'),
                      onOpenTerminal: () => widget.onOpenTerminal(node),
                      onTogglePin: () => _togglePin(node),
                    ),
                ],
              ),
            ],
            if (tier3Offline.isNotEmpty) ...[
              SizedBox(
                height:
                    (tier1.isNotEmpty ||
                        tier2Online.isNotEmpty ||
                        tier3Sleeping.isNotEmpty)
                    ? TunnSpace.sm
                    : 0,
              ),
              RoomCollapsibleNodeSection(
                toggleKey: const ValueKey('room-section-offline-toggle'),
                label: 'Offline (${tier3Offline.length})',
                dotColor: colorScheme.outline,
                expanded: isSearching || _offlineExpanded,
                onToggle: () =>
                    setState(() => _offlineExpanded = !_offlineExpanded),
                children: [
                  for (final node in tier3Offline)
                    RoomCompactNodeRow(
                      node: node,
                      rowKey: ValueKey('room-node-row:${node.name}'),
                      onOpenTerminal: () => widget.onOpenTerminal(node),
                      onTogglePin: () => _togglePin(node),
                    ),
                ],
              ),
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

  Widget _buildGroupCard(_NodeGroupEntry entry, DateTime now) {
    final node = entry.node;
    final collapseIdle =
        (entry.nonIdleAgents.isNotEmpty && entry.idleAgents.isNotEmpty) ||
        entry.idleAgents.length > 2;
    final idleExpanded =
        entry.forceExpandIdle || _expandedIdleNodes.contains(node.name);
    return RoomNodeGroupCard(
      node: node,
      nonIdleAgents: entry.nonIdleAgents,
      idleAgents: entry.idleAgents,
      collapseIdle: collapseIdle,
      idleExpanded: idleExpanded,
      isPinned: entry.isPinned,
      palette: widget.palette,
      now: now,
      onOpenTerminal: () => widget.onOpenTerminal(node),
      onOpenNodeWeb: widget.onOpenNodeWeb == null
          ? null
          : () => widget.onOpenNodeWeb!(node),
      onTogglePin: () => _togglePin(node),
      onToggleIdleExpanded: () {
        setState(() {
          if (_expandedIdleNodes.contains(node.name)) {
            _expandedIdleNodes.remove(node.name);
          } else {
            _expandedIdleNodes.add(node.name);
          }
        });
      },
      agentRowBuilder: (agent) =>
          _nestedAgentRow(node: node, agent: agent, now: now),
    );
  }

  Widget _buildCompactOnlineGroup(BuildContext context, List<RoomNode> nodes) {
    final scheme = Theme.of(context).colorScheme;
    final dividerColor = scheme.outlineVariant.withValues(alpha: 0.7);
    return Card(
      key: const ValueKey('room-online-nodes-card'),
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(12),
        side: BorderSide(color: scheme.outlineVariant),
      ),
      clipBehavior: Clip.antiAlias,
      child: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          for (var i = 0; i < nodes.length; i++) ...[
            if (i > 0)
              Divider(
                height: 1,
                thickness: 0.5,
                indent: 52,
                endIndent: TunnSpace.md,
                color: dividerColor,
              ),
            RoomCompactNodeRow(
              node: nodes[i],
              rowKey: ValueKey('room-node-row:${nodes[i].name}'),
              onOpenTerminal: () => widget.onOpenTerminal(nodes[i]),
              onOpenNodeWeb: widget.onOpenNodeWeb == null
                  ? null
                  : () => widget.onOpenNodeWeb!(nodes[i]),
              onTogglePin: () => _togglePin(nodes[i]),
            ),
          ],
        ],
      ),
    );
  }
}

class _NodeGroupEntry {
  const _NodeGroupEntry({
    required this.node,
    required this.isPinned,
    required this.nonIdleAgents,
    required this.idleAgents,
    required this.forceExpandIdle,
  });

  final RoomNode node;
  final bool isPinned;
  final List<RoomAgent> nonIdleAgents;
  final List<RoomAgent> idleAgents;
  final bool forceExpandIdle;

  int get priorityRank {
    var hasBlocked = false;
    var hasError = false;
    var hasWorking = false;
    var hasDone = false;
    for (final agent in nonIdleAgents) {
      switch (agent.state) {
        case AgentState.blocked:
          hasBlocked = true;
        case AgentState.error:
          hasError = true;
        case AgentState.working:
          hasWorking = true;
        case AgentState.done:
          hasDone = true;
        case AgentState.idle:
          break;
      }
    }
    if (hasBlocked) return 0;
    if (hasError) return 1;
    if (isPinned) return 2;
    if (hasWorking) return 3;
    if (hasDone) return 4;
    return 5;
  }
}

int _compareTier1Entries(_NodeGroupEntry a, _NodeGroupEntry b) {
  final byRank = a.priorityRank.compareTo(b.priorityRank);
  if (byRank != 0) return byRank;
  return a.node.name.compareTo(b.node.name);
}

int _agentStateOrder(AgentState state) => switch (state) {
  AgentState.blocked => 0,
  AgentState.error => 1,
  AgentState.done => 2,
  AgentState.working => 3,
  AgentState.idle => 4,
};

int _compareAgents(RoomAgent a, RoomAgent b) {
  final byState = _agentStateOrder(a.state).compareTo(_agentStateOrder(b.state));
  if (byState != 0) return byState;
  final byTab = a.tab.compareTo(b.tab);
  if (byTab != 0) return byTab;
  return a.since.compareTo(b.since);
}

/// Compact tappable room title rendered in [RoomPage]'s AppBar, replacing the
/// tall in-body `_RoomHeader` card. Tapping opens the Members page.
class _RoomAppBarTitle extends StatelessWidget {
  const _RoomAppBarTitle({required this.room, required this.onTap});

  final RoomInfo room;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final total = room.nodes.length;
    final online = room.nodes.where((node) => node.online).length;
    final summary = '$online/$total online';
    final dotColor = online > 0
        ? RoomNodeStatusIndicator.onlineColor
        : scheme.outline;

    return Semantics(
      button: true,
      label: '${room.room}, $online of $total online, open room members',
      child: InkWell(
        key: const ValueKey('room-appbar-title'),
        onTap: onTap,
        borderRadius: BorderRadius.circular(TunnRadius.well),
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 4),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  Flexible(
                    child: Text(
                      room.room,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: theme.textTheme.titleMedium?.copyWith(
                        fontWeight: FontWeight.w700,
                        letterSpacing: -0.2,
                      ),
                    ),
                  ),
                  const SizedBox(width: 2),
                  Icon(
                    Icons.keyboard_arrow_down_rounded,
                    size: 18,
                    color: scheme.onSurfaceVariant,
                  ),
                ],
              ),
              Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  Container(
                    width: 6,
                    height: 6,
                    decoration: BoxDecoration(
                      color: dotColor,
                      shape: BoxShape.circle,
                    ),
                  ),
                  const SizedBox(width: 5),
                  Text(
                    summary,
                    key: const ValueKey('room-header-summary'),
                    style: theme.textTheme.labelSmall?.copyWith(
                      fontSize: 11,
                      fontWeight: FontWeight.w500,
                      color: scheme.onSurfaceVariant,
                      fontFeatures: const [FontFeature.tabularFigures()],
                    ),
                  ),
                ],
              ),
            ],
          ),
        ),
      ),
    );
  }
}

/// Slim search + `All | Active` filter bar shown when a room has > 5 nodes.
class _RoomFleetControls extends StatelessWidget {
  const _RoomFleetControls({
    required this.searchController,
    required this.searchFocus,
    required this.activeOnly,
    required this.onSearchChanged,
    required this.onClearSearch,
    required this.onActiveOnlyChanged,
  });

  final TextEditingController searchController;
  final FocusNode searchFocus;
  final bool activeOnly;
  final ValueChanged<String> onSearchChanged;
  final VoidCallback onClearSearch;
  final ValueChanged<bool> onActiveOnlyChanged;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Row(
      key: const ValueKey('room-fleet-controls'),
      children: [
        Expanded(
          child: SizedBox(
            height: 38,
            child: ListenableBuilder(
              listenable: searchController,
              builder: (context, _) => TextField(
                key: const ValueKey('room-search-input'),
                controller: searchController,
                focusNode: searchFocus,
                onChanged: onSearchChanged,
                textInputAction: TextInputAction.search,
                autocorrect: false,
                style: theme.textTheme.bodyMedium?.copyWith(fontSize: 13.5),
                decoration: InputDecoration(
                  isDense: true,
                  filled: true,
                  fillColor: scheme.surfaceContainerHighest,
                  hintText: 'Search nodes & agents',
                  hintStyle: theme.textTheme.bodyMedium?.copyWith(
                    fontSize: 13.5,
                    color: scheme.onSurfaceVariant,
                  ),
                  contentPadding: const EdgeInsets.symmetric(
                    horizontal: 10,
                    vertical: 9,
                  ),
                  prefixIcon: Icon(
                    Icons.search_rounded,
                    size: 18,
                    color: scheme.onSurfaceVariant,
                  ),
                  prefixIconConstraints: const BoxConstraints(minWidth: 34),
                  suffixIcon: searchController.text.isEmpty
                      ? null
                      : IconButton(
                          key: const ValueKey('room-search-clear'),
                          tooltip: 'Clear search',
                          icon: const Icon(Icons.close_rounded, size: 16),
                          padding: EdgeInsets.zero,
                          visualDensity: VisualDensity.compact,
                          onPressed: onClearSearch,
                        ),
                  suffixIconConstraints: const BoxConstraints(minWidth: 32),
                  border: OutlineInputBorder(
                    borderRadius: BorderRadius.circular(TunnRadius.control),
                    borderSide: BorderSide(color: scheme.outlineVariant),
                  ),
                  enabledBorder: OutlineInputBorder(
                    borderRadius: BorderRadius.circular(TunnRadius.control),
                    borderSide: BorderSide(color: scheme.outlineVariant),
                  ),
                ),
              ),
            ),
          ),
        ),
        const SizedBox(width: TunnSpace.sm),
        Container(
          height: 38,
          padding: const EdgeInsets.all(2.5),
          decoration: BoxDecoration(
            color: scheme.surfaceContainerHighest,
            borderRadius: BorderRadius.circular(TunnRadius.control),
            border: Border.all(color: scheme.outlineVariant),
          ),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              _FilterPill(
                key: const ValueKey('room-filter-all'),
                label: 'All',
                selected: !activeOnly,
                onTap: () => onActiveOnlyChanged(false),
              ),
              _FilterPill(
                key: const ValueKey('room-filter-active'),
                label: 'Active',
                selected: activeOnly,
                onTap: () => onActiveOnlyChanged(true),
              ),
            ],
          ),
        ),
      ],
    );
  }
}

class _FilterPill extends StatelessWidget {
  const _FilterPill({
    required this.label,
    required this.selected,
    required this.onTap,
    super.key,
  });

  final String label;
  final bool selected;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Semantics(
      button: true,
      selected: selected,
      child: Material(
        color: selected
            ? scheme.primary.withValues(alpha: 0.16)
            : Colors.transparent,
        borderRadius: BorderRadius.circular(7),
        child: InkWell(
          borderRadius: BorderRadius.circular(7),
          onTap: onTap,
          child: Padding(
            padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 6),
            child: Text(
              label,
              maxLines: 1,
              softWrap: false,
              style: theme.textTheme.labelMedium?.copyWith(
                fontSize: 12,
                color: selected ? scheme.primary : scheme.onSurfaceVariant,
                fontWeight: selected ? FontWeight.w600 : FontWeight.w500,
              ),
            ),
          ),
        ),
      ),
    );
  }
}

class _EmptyFilteredNodes extends StatelessWidget {
  const _EmptyFilteredNodes({required this.onClear});

  final VoidCallback onClear;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Card(
      key: const ValueKey('room-empty-filter-card'),
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.lg),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Text(
              'No matching nodes or agents',
              style: theme.textTheme.titleSmall?.copyWith(
                fontWeight: FontWeight.w600,
              ),
            ),
            const SizedBox(height: TunnSpace.sm),
            TextButton(
              onPressed: onClear,
              child: const Text('Clear filter'),
            ),
          ],
        ),
      ),
    );
  }
}

/// The remove background a swipe-left reveals behind an agent row.
class _AgentCloseBackground extends StatelessWidget {
  const _AgentCloseBackground();

  @override
  Widget build(BuildContext context) {
    final danger = Theme.of(context).colorScheme.error;
    return Container(
      alignment: Alignment.centerRight,
      padding: const EdgeInsets.symmetric(horizontal: TunnSpace.xl),
      decoration: BoxDecoration(color: danger.withValues(alpha: 0.16)),
      child: Icon(Icons.delete_outline_rounded, color: danger),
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
