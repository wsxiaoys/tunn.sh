import 'dart:async';

import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/browser/presentation/browser_controller.dart';
import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:flutter/material.dart';

/// Callback to open a node's terminal, optionally jumping straight to a
/// specific muxer tab (e.g. from a cross-node agent row).
typedef OpenTerminalCallback =
    void Function(RoomNode node, {String? initialTabId});

/// The room home: the room's name, your identity in it, and the live list of
/// nodes you can reach — the same shape `app.tunn.sh` renders. Tapping an
/// online node opens a two-hop terminal; tapping the room header card opens
/// the Room info page (the NAT/edge check and per-node route ping).
class RoomPage extends StatelessWidget {
  const RoomPage({
    required this.controller,
    required this.workspace,
    required this.palette,
    required this.onOpenTerminal,
    required this.onOpenAppearance,
    required this.onOpenRoomInfo,
    required this.onLock,
    required this.onDisconnect,
    this.browser,
    this.onOpenBrowser,
    super.key,
  });

  final RoomController controller;

  /// The live terminal sessions. The room list is the session switcher: a node
  /// card reads its state from here and long-press ends the node's session.
  final TerminalWorkspaceController workspace;

  final AppPalette palette;
  final OpenTerminalCallback onOpenTerminal;
  final VoidCallback onOpenAppearance;

  /// Opens the Room info page (netcheck + per-node ping). The room header
  /// card is its only entry.
  final VoidCallback onOpenRoomInfo;
  final VoidCallback onLock;

  /// Disconnects from the room, returning to the pre-connection onboarding
  /// screen. The shell tears down live sessions and browser tabs first.
  final VoidCallback onDisconnect;

  /// The room-wide Browser workspace, so the room-level entry can name the
  /// active tab. Null hides the entry.
  final BrowserWorkspaceController? browser;

  /// Opens the room-wide Browser (online nodes and recent URLs as its home
  /// state, plus any open tabs). Null hides the room-level entry.
  final VoidCallback? onOpenBrowser;

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(
        title: const Text('Room'),
        actions: [
          IconButton(
            tooltip: 'Refresh',
            onPressed: controller.refresh,
            icon: const Icon(Icons.refresh_rounded),
          ),
          PopupMenuButton<_RoomMenuAction>(
            onSelected: (action) => _handleMenu(context, action),
            itemBuilder: (context) => const [
              PopupMenuItem(
                value: _RoomMenuAction.appearance,
                child: Text('Appearance'),
              ),
              PopupMenuItem(value: _RoomMenuAction.lock, child: Text('Lock')),
              PopupMenuItem(
                value: _RoomMenuAction.disconnect,
                child: Text('Disconnect'),
              ),
            ],
          ),
        ],
      ),
      body: TunnBackdrop(
        palette: palette,
        child: SafeArea(
          child: ListenableBuilder(
            listenable: Listenable.merge([
              controller,
              workspace,
              ?browser,
            ]),
            builder: (context, _) => _buildBody(context),
          ),
        ),
      ),
    );
  }

  /// The open session for [node], matched by the same `RoomTarget.id` the
  /// terminal opens with, or null when the node has no session yet.
  TerminalSessionController? _sessionFor(
    RoomController controller,
    RoomNode node,
  ) {
    final hostId = controller.hostFor(node).id;
    for (final session in workspace.sessions) {
      if (session.host.id == hostId) {
        return session;
      }
    }
    return null;
  }

  Widget _nodeCard(RoomController controller, RoomNode node) {
    final session = _sessionFor(controller, node);
    return _NodeCard(
      node: node,
      palette: palette,
      sessionLive: session != null,
      onOpenTerminal: () => onOpenTerminal(node),
      onEndSession: session == null
          ? null
          : () => unawaited(workspace.close(session)),
    );
  }

  void _handleMenu(BuildContext context, _RoomMenuAction action) {
    switch (action) {
      case _RoomMenuAction.appearance:
        onOpenAppearance();
      case _RoomMenuAction.lock:
        onLock();
      case _RoomMenuAction.disconnect:
        unawaited(_handleDisconnect(context));
    }
  }

  /// Disconnects, but only after confirming when there is work to lose: an
  /// open terminal session or browser tab means the dialog explains that both
  /// will be closed. With nothing open the disconnect is immediate.
  Future<void> _handleDisconnect(BuildContext context) async {
    final hasOpenWork =
        workspace.sessions.isNotEmpty || (browser?.tabCount ?? 0) > 0;
    if (hasOpenWork) {
      final confirmed = await showDialog<bool>(
        context: context,
        builder: (context) => AlertDialog(
          title: const Text('Disconnect?'),
          content: const Text(
            'This closes your open terminal sessions and browser tabs and '
            'returns to the connection screen.',
          ),
          actions: [
            TextButton(
              onPressed: () => Navigator.of(context).pop(false),
              child: const Text('Cancel'),
            ),
            FilledButton(
              onPressed: () => Navigator.of(context).pop(true),
              child: const Text('Disconnect'),
            ),
          ],
        ),
      );
      if (confirmed ?? false) {
        onDisconnect();
      }
      return;
    }
    onDisconnect();
  }

  Widget _buildBody(BuildContext context) {
    final room = controller.room;
    if (room == null) {
      if (controller.status == RoomStatus.error) {
        return _ErrorState(
          message: controller.errorMessage ?? 'Could not load the room.',
          onRetry: controller.refresh,
          onReenroll: controller.showOnboarding,
        );
      }
      return const Center(child: CircularProgressIndicator());
    }

    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final activeAgents = _activeAgents(room);
    return RefreshIndicator(
      color: colorScheme.primary,
      onRefresh: controller.refresh,
      child: ListView(
        padding: const EdgeInsets.fromLTRB(
          TunnSpace.lg,
          TunnSpace.md,
          TunnSpace.lg,
          TunnSpace.xxl,
        ),
        children: [
          _RoomHeader(room: room, onTap: onOpenRoomInfo),
          const SizedBox(height: 12),
          if (browser != null && onOpenBrowser != null) ...[
            _BrowserEntry(browser: browser!, onTap: onOpenBrowser!),
            const SizedBox(height: TunnSpace.xl),
          ],
          if (activeAgents.isNotEmpty) ...[
            const TunnSectionLabel('Agents'),
            const SizedBox(height: TunnSpace.md),
            for (final entry in activeAgents) ...[
              _AgentRow(
                node: entry.node,
                agent: entry.agent,
                palette: palette,
                onTap: entry.node.online
                    ? () => onOpenTerminal(
                        entry.node,
                        initialTabId: entry.agent.tab,
                      )
                    : null,
              ),
              const SizedBox(height: 8),
            ],
            const SizedBox(height: TunnSpace.md),
          ],
          Row(
            children: [
              const TunnSectionLabel('Nodes'),
              const SizedBox(width: 8),
              if (controller.status == RoomStatus.connecting)
                const SizedBox(
                  width: 13,
                  height: 13,
                  child: CircularProgressIndicator(strokeWidth: 2),
                ),
            ],
          ),
          const SizedBox(height: TunnSpace.md),
          if (room.nodes.isEmpty)
            const _EmptyNodes()
          else
            for (final node in room.nodes) ...[
              _nodeCard(controller, node),
              const SizedBox(height: 8),
            ],
          if (controller.errorMessage != null) ...[
            const SizedBox(height: 12),
            Text(
              controller.errorMessage!,
              style: TextStyle(color: colorScheme.error),
            ),
          ],
        ],
      ),
    );
  }
}

enum _RoomMenuAction { appearance, lock, disconnect }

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

/// The room-level Browser entry, shown directly under the room header.
///
/// It is the single Browser affordance for the room: the browser spans every
/// node (`*.tunn`), so node cards stay terminal-only, and the entry names the
/// page open in the active tab.
class _BrowserEntry extends StatelessWidget {
  const _BrowserEntry({required this.browser, required this.onTap});

  final BrowserWorkspaceController browser;
  final VoidCallback onTap;

  String _subtitle() {
    if (browser.tabCount == 0) {
      return 'Every node in this room, one browser';
    }
    final title = browser.title;
    if (title.isNotEmpty) {
      return title;
    }
    final host = browserHostOf(browser.url);
    if (host != null) {
      return host;
    }
    return 'No page open yet';
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return ListenableBuilder(
      listenable: browser,
      builder: (context, _) {
        return TunnListRow(
          key: const ValueKey('room-browser-entry'),
          onTap: onTap,
          leading: TunnIconWell.icon(
            Icons.public_rounded,
            tint: theme.colorScheme.primary,
          ),
          title: 'Browser',
          subtitle: _subtitle(),
          trailing: [
            Icon(
              Icons.chevron_right_rounded,
              color: theme.colorScheme.onSurfaceVariant,
            ),
          ],
        );
      },
    );
  }
}

class _NodeCard extends StatelessWidget {
  const _NodeCard({
    required this.node,
    required this.palette,
    required this.sessionLive,
    required this.onOpenTerminal,
    this.onEndSession,
  });

  final RoomNode node;
  final AppPalette palette;

  /// Whether the workspace holds an open session for this node: the card shows
  /// a session badge and long-press offers to end it.
  final bool sessionLive;

  final VoidCallback onOpenTerminal;

  /// Ends this node's live session; null when there is none.
  final VoidCallback? onEndSession;

  Future<void> _confirmEndSession(BuildContext context) async {
    final confirmed = await showDialog<bool>(
      context: context,
      builder: (context) => AlertDialog(
        title: const Text('End session?'),
        content: Text(
          'Disconnect from ${node.name} and close its terminal session.',
        ),
        actions: [
          TextButton(
            onPressed: () => Navigator.of(context).pop(false),
            child: const Text('Cancel'),
          ),
          FilledButton(
            onPressed: () => Navigator.of(context).pop(true),
            child: const Text('End session'),
          ),
        ],
      ),
    );
    if (confirmed ?? false) {
      onEndSession?.call();
    }
  }

  @override
  Widget build(BuildContext context) {
    final online = node.online;
    final brightness = Theme.of(context).brightness;
    final agentSummary = _nodeAgentSummary(node);
    final badgeColor = agentSummary == null
        ? null
        : agentStatusColor(agentSummary.state, palette, brightness);
    return Opacity(
      opacity: online ? 1.0 : 0.55,
      child: TunnListRow(
        onTap: online ? onOpenTerminal : null,
        onLongPress: sessionLive
            ? () => unawaited(_confirmEndSession(context))
            : null,
        leading: _NodeStatusIndicator(
          online: online,
          sessionLive: sessionLive,
        ),
        title: node.name,
        subtitle: [
          online
              ? (node.platform.isEmpty ? 'online' : node.platform)
              : 'offline',
          if (node.note.isNotEmpty) node.note,
          // The long-press end affordance is otherwise invisible; name the
          // live state so a user learns there is something to end.
          if (sessionLive) 'session live — long-press to end',
        ].join(' · '),
        subtitleMaxLines: 2,
        accessory: agentSummary != null && badgeColor != null
            ? _fittedAccessory(
                context,
                TunnStatusPill(
                  key: ValueKey('node-agent-summary:${node.name}'),
                  label: agentSummary.label,
                  color: badgeColor,
                ),
              )
            : null,
        // A tappable node reads as a disclosure row, matching the Browser
        // entry above; an offline node opens nothing, so it gets no chevron.
        trailing: [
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

/// Bounds a status pill inside [TunnListRow]'s non-flexible accessory slot so
/// narrow viewports (e.g. 320pt) scale the pill down instead of overflowing or
/// squeezing the title/subtitle to zero width.
Widget _fittedAccessory(BuildContext context, Widget child) {
  final maxWidth = (MediaQuery.sizeOf(context).width * 0.42).clamp(96.0, 220.0);
  return ConstrainedBox(
    constraints: BoxConstraints(maxWidth: maxWidth),
    child: FittedBox(
      fit: BoxFit.scaleDown,
      alignment: Alignment.centerRight,
      child: child,
    ),
  );
}

typedef _ActiveAgentEntry = ({RoomNode node, RoomAgent agent});

int _agentStateOrder(AgentState state) => switch (state) {
  AgentState.blocked => 0,
  AgentState.error => 1,
  AgentState.done => 2,
  AgentState.working => 3,
  AgentState.idle => 4,
};

/// Active agents across all nodes, ordered by urgency (`blocked` -> `error` ->
/// `done` -> `working`). `AgentState.idle` agents are omitted.
List<_ActiveAgentEntry> _activeAgents(RoomInfo room) {
  final entries = <_ActiveAgentEntry>[
    for (final node in room.nodes)
      for (final agent in node.agents)
        if (agent.state != AgentState.idle) (node: node, agent: agent),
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

/// Compact per-node agent summary capped to the two most urgent non-idle states
/// with a `+N` remainder for any additional active agents. `AgentState.idle`
/// agents are omitted. Returns both the label and the most urgent shown state
/// so the pill's colour matches what is displayed.
({String label, AgentState state})? _nodeAgentSummary(RoomNode node) {
  var blocked = 0;
  var error = 0;
  var done = 0;
  var working = 0;
  for (final agent in node.agents) {
    switch (agent.state) {
      case AgentState.blocked:
        blocked += 1;
      case AgentState.error:
        error += 1;
      case AgentState.done:
        done += 1;
      case AgentState.working:
        working += 1;
      case AgentState.idle:
        break;
    }
  }
  final entries = <(AgentState, String, int)>[
    if (blocked > 0) (AgentState.blocked, '$blocked blocked', blocked),
    if (error > 0) (AgentState.error, '$error error', error),
    if (done > 0) (AgentState.done, '$done done', done),
    if (working > 0) (AgentState.working, '$working working', working),
  ];
  if (entries.isEmpty) return null;
  final shown = entries.take(2).toList();
  final remainder = entries
      .skip(2)
      .fold<int>(0, (sum, entry) => sum + entry.$3);
  final label = shown.map((entry) => entry.$2).join(' · ');
  return (
    label: remainder > 0 ? '$label +$remainder' : label,
    state: shown.first.$1,
  );
}

class _AgentRow extends StatelessWidget {
  const _AgentRow({
    required this.node,
    required this.agent,
    required this.palette,
    required this.onTap,
  });

  final RoomNode node;
  final RoomAgent agent;
  final AppPalette palette;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final brightness = theme.brightness;
    final color =
        agentStatusColor(agent.state, palette, brightness) ??
        theme.colorScheme.primary;
    final tabLabel = agent.title.isNotEmpty
        ? agent.title
        : (agent.harness.isNotEmpty ? agent.harness : agent.tab);
    final hasWorkspace = agent.workspaceLabel.isNotEmpty;
    final title = hasWorkspace ? agent.workspaceLabel : tabLabel;
    final subtitle = [
      node.name,
      if (hasWorkspace &&
          tabLabel.isNotEmpty &&
          tabLabel != agent.workspaceLabel)
        tabLabel,
    ].join(' · ');
    return TunnListRow(
      key: ValueKey('room-agent-row:${node.name}:${agent.tab}'),
      onTap: onTap,
      leading: TunnIconWell(
        tint: color,
        child: AgentStatusDot(color: color, size: 10),
      ),
      title: title,
      subtitle: subtitle,
      accessory: _fittedAccessory(
        context,
        TunnStatusPill(
          label: agentStatusLabel(agent.status),
          color: color,
        ),
      ),
      trailing: [
        if (onTap != null)
          Icon(
            Icons.chevron_right_rounded,
            color: theme.colorScheme.onSurfaceVariant,
          ),
      ],
    );
  }
}

/// The node card's leading well: the same machine glyph as Browser Home's
/// node rows, with a status dot at its corner — gray offline, green online —
/// and, for a node with a live session, the glyph switches to a terminal so
/// the room list distinguishes "reachable" from "reachable and already open".
class _NodeStatusIndicator extends StatelessWidget {
  const _NodeStatusIndicator({
    required this.online,
    required this.sessionLive,
  });

  final bool online;
  final bool sessionLive;

  static const Color _online = Color(0xFF22C55E);

  @override
  Widget build(BuildContext context) {
    final colorScheme = Theme.of(context).colorScheme;
    return SizedBox.square(
      dimension: 36,
      child: Stack(
        clipBehavior: Clip.none,
        children: [
          if (sessionLive)
            const TunnIconWell(
              key: ValueKey('node-session-badge'),
              tint: _online,
              child: Icon(
                Icons.terminal_rounded,
                size: 20,
                color: _online,
              ),
            )
          else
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
    required this.onRetry,
    required this.onReenroll,
  });

  final String message;
  final VoidCallback onRetry;
  final VoidCallback onReenroll;

  @override
  Widget build(BuildContext context) {
    final colorScheme = Theme.of(context).colorScheme;
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.cloud_off_rounded, size: 40, color: colorScheme.error),
            const SizedBox(height: 12),
            Text(message, textAlign: TextAlign.center),
            const SizedBox(height: 16),
            Row(
              mainAxisAlignment: MainAxisAlignment.center,
              children: [
                TextButton(onPressed: onReenroll, child: const Text('Re-enroll')),
                const SizedBox(width: 8),
                FilledButton(onPressed: onRetry, child: const Text('Retry')),
              ],
            ),
          ],
        ),
      ),
    );
  }
}
