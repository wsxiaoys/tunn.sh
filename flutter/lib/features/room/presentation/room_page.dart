import 'dart:async';

import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/browser/presentation/browser_controller.dart';
import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/agent_widgets.dart';
import 'package:conduit/features/room/presentation/relay_host_key_dialog.dart';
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
        actions: buildRoomAppBarActions(
          context: context,
          controller: controller,
          workspace: workspace,
          browser: browser,
          onOpenAppearance: onOpenAppearance,
          onLock: onLock,
          onDisconnect: onDisconnect,
        ),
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
      sessionLive: session != null,
      onOpenTerminal: () => onOpenTerminal(node),
      onEndSession: session == null
          ? null
          : () => unawaited(workspace.close(session)),
    );
  }

  Widget _buildBody(BuildContext context) {
    final room = controller.room;
    if (room == null) {
      if (controller.status == RoomStatus.error) {
        return _ErrorState(
          message: controller.errorMessage ?? 'Could not load the room.',
          isHostKeyMismatch: controller.isHostKeyMismatch,
          onRetry: controller.refresh,
          onReenroll: controller.showOnboarding,
          onResetHostKey: () =>
              unawaited(confirmResetRelayHostKey(context, controller)),
        );
      }
      return const Center(child: CircularProgressIndicator());
    }

    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final allAgents = _allAgents(room);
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
          if (allAgents.isNotEmpty) ...[
            const SizedBox(height: TunnSpace.lg),
            const TunnSectionLabel('Agents'),
            const SizedBox(height: TunnSpace.md),
            for (final entry in allAgents) ...[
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
          ],
          if (controller.errorMessage != null) ...[
            const SizedBox(height: 12),
            Text(
              controller.errorMessage!,
              style: TextStyle(color: colorScheme.error),
            ),
            if (controller.isHostKeyMismatch) ...[
              const SizedBox(height: TunnSpace.sm),
              RelayHostKeyMismatchNotice(
                onResetHostKey: () =>
                    unawaited(confirmResetRelayHostKey(context, controller)),
              ),
            ],
          ],
        ],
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
    required this.sessionLive,
    required this.onOpenTerminal,
    this.onEndSession,
  });

  final RoomNode node;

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
    final scheme = theme.colorScheme;
    final statusColor = agentStatusColor(agent.state, palette, theme.brightness);
    final displayColor = statusColor ?? scheme.onSurfaceVariant;
    final tabLabel = agent.title.isNotEmpty ? agent.title : agent.tab;
    final hasWorkspace = agent.workspaceLabel.isNotEmpty;
    final title = hasWorkspace
        ? (tabLabel.isNotEmpty && tabLabel != agent.workspaceLabel
              ? '${agent.workspaceLabel}/$tabLabel'
              : agent.workspaceLabel)
        : tabLabel;
    final subtitle = node.name;
    return TunnListRow(
      key: ValueKey('room-agent-row:${node.name}:${agent.tab}'),
      onTap: onTap,
      leading: TunnIconWell(
        tint: statusColor,
        child: AgentStatusDot(color: displayColor, size: 10),
      ),
      title: title,
      subtitle: subtitle,
      accessory: fittedAccessory(
        context,
        TunnStatusPill(
          label: agentStatusLabel(agent.status),
          color: displayColor,
        ),
      ),
      trailing: [
        if (onTap != null)
          Icon(
            Icons.chevron_right_rounded,
            color: scheme.onSurfaceVariant,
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
