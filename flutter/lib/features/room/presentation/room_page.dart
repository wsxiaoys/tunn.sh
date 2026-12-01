import 'dart:async';

import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/browser/presentation/browser_controller.dart';
import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/room/data/netcheck_probe.dart';
import 'package:conduit/features/room/domain/netcheck_result.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';

/// The room home: the room's name, your identity in it, the device-global
/// NAT/edge reading, and the live list of nodes you can reach — the same shape
/// `app.tunn.sh` renders. Tapping an online node opens a two-hop terminal.
class RoomPage extends StatelessWidget {
  const RoomPage({
    required this.controller,
    required this.workspace,
    required this.palette,
    required this.onOpenTerminal,
    required this.onOpenAppearance,
    required this.onOpenTrustedKeys,
    required this.onLock,
    this.browser,
    this.onOpenBrowser,
    this.netcheckProbe = const IsolateNetcheckProbe(),
    super.key,
  });

  final RoomController controller;

  /// The live terminal sessions. The room list is the session switcher: a node
  /// card reads its state from here and long-press ends the node's session.
  final TerminalWorkspaceController workspace;

  final AppPalette palette;
  final ValueChanged<RoomNode> onOpenTerminal;
  final VoidCallback onOpenAppearance;
  final VoidCallback onOpenTrustedKeys;
  final VoidCallback onLock;

  /// The room-wide Browser workspace, so the room-level entry can show the live
  /// tab count. Null hides the entry.
  final BrowserWorkspaceController? browser;

  /// Opens the room-wide Browser (online nodes and recent URLs as its home
  /// state, plus any open tabs). Null hides the room-level entry.
  final VoidCallback? onOpenBrowser;

  /// The blocking local NAT/edge probe behind the single device-global row.
  /// `netcheck` measures *this device → relay*, not a per-node path, so it is
  /// run once for the room. Injectable so a test does not spawn the
  /// isolate/FFI path.
  final NetcheckProbe netcheckProbe;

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
              PopupMenuItem(
                value: _RoomMenuAction.trustedKeys,
                child: Text('Trusted host keys'),
              ),
              PopupMenuItem(value: _RoomMenuAction.lock, child: Text('Lock')),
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
      case _RoomMenuAction.trustedKeys:
        onOpenTrustedKeys();
      case _RoomMenuAction.lock:
        onLock();
    }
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
    return RefreshIndicator(
      color: colorScheme.primary,
      onRefresh: controller.refresh,
      child: ListView(
        padding: const EdgeInsets.fromLTRB(18, 12, 18, 40),
        children: [
          _RoomHeader(
            room: room,
            palette: palette,
            netcheckProbe: netcheckProbe,
            relay: controller.relayHost.host,
          ),
          const SizedBox(height: 12),
          if (browser != null && onOpenBrowser != null) ...[
            _BrowserEntry(browser: browser!, onTap: onOpenBrowser!),
            const SizedBox(height: 16),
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
          const SizedBox(height: 10),
          if (room.nodes.isEmpty)
            _EmptyNodes(isAdmin: room.admin)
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

enum _RoomMenuAction { appearance, trustedKeys, lock }

/// The room's identity card. It carries the room name, your identity in it, and
/// — as one unit with that identity — the single device-global NAT/edge
/// reading. `netcheck` probes *this device → relay* (local NAT class, mapped
/// endpoint, relay RTT/region), so it is surfaced once here rather than
/// repeated on every node card. The probe runs automatically as soon as the
/// header appears (no tap needed), and tapping the identity row runs it again
/// to refresh; either way it happens in a background isolate, so the node list
/// never freezes.
class _RoomHeader extends StatefulWidget {
  const _RoomHeader({
    required this.room,
    required this.palette,
    required this.netcheckProbe,
    required this.relay,
  });

  final RoomInfo room;
  final AppPalette palette;
  final NetcheckProbe netcheckProbe;

  /// The relay `netcheck` probes (the room's relay host).
  final String relay;

  @override
  State<_RoomHeader> createState() => _RoomHeaderState();
}

class _RoomHeaderState extends State<_RoomHeader> {
  bool _loading = false;
  NetcheckResult? _result;
  Object? _error;

  @override
  void initState() {
    super.initState();
    // Run the probe on first paint so the reading is there without a tap.
    _probe();
  }

  @override
  void didUpdateWidget(_RoomHeader oldWidget) {
    super.didUpdateWidget(oldWidget);
    // Re-probe if the room's relay changed underneath us.
    if (oldWidget.relay != widget.relay) {
      _probe();
    }
  }

  /// Runs the probe; the automatic first run and every tap share this path.
  Future<void> _probe() async {
    if (_loading) return;
    setState(() {
      _loading = true;
      _error = null;
    });
    try {
      final result = await widget.netcheckProbe.run(widget.relay);
      if (!mounted) return;
      setState(() {
        _result = result;
        _loading = false;
      });
    } catch (error) {
      if (!mounted) return;
      setState(() {
        _error = error;
        _loading = false;
      });
    }
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final room = widget.room;
    return Card(
      elevation: 0,
      color: colorScheme.surfaceContainerHighest,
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
                if (room.admin)
                  const TunnStatusPill(
                    label: 'admin',
                    color: Color(0xFF3B82F6),
                  ),
              ],
            ),
            const SizedBox(height: 6),
            InkWell(
              onTap: _probe,
              borderRadius: BorderRadius.circular(6),
              child: Padding(
                padding: const EdgeInsets.symmetric(vertical: 2),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Row(
                      children: [
                        Flexible(
                          child: Text(
                            'you are '
                            '${room.self.isEmpty ? 'unknown' : room.self}',
                            style: theme.textTheme.bodyMedium?.copyWith(
                              color: colorScheme.onSurfaceVariant,
                            ),
                          ),
                        ),
                        const SizedBox(width: 8),
                        if (_loading)
                          const SizedBox(
                            width: 13,
                            height: 13,
                            child: CircularProgressIndicator(strokeWidth: 2),
                          )
                        else
                          Icon(
                            Icons.travel_explore_rounded,
                            size: 15,
                            color: widget.palette.accentFor(theme.brightness),
                          ),
                      ],
                    ),
                    const SizedBox(height: 3),
                    ConstrainedBox(
                      // Reserve two bodySmall lines so switching between
                      // loading, wrapped NAT/External/Relay pairs, and errors
                      // never bounces the node list below the header.
                      constraints: const BoxConstraints(minHeight: 36),
                      child: Align(
                        alignment: Alignment.topLeft,
                        child: _reading(theme),
                      ),
                    ),
                  ],
                ),
              ),
            ),
          ],
        ),
      ),
    );
  }

  Widget _reading(ThemeData theme) {
    final muted = theme.textTheme.bodySmall?.copyWith(
      color: theme.colorScheme.onSurfaceVariant,
    );
    final result = _result;
    // Keep the previous reading visible while a manual refresh runs (the
    // spinner next to the identity row already indicates activity); only show
    // the loading caption before the first sample arrives.
    if (_loading && result == null) {
      return Text('Checking NAT & relay…', style: muted);
    }
    if (!_loading && _error != null) {
      return Text(
        'Network check failed: ${_error!}',
        maxLines: 2,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.bodySmall?.copyWith(
          color: widget.palette.dangerFor(theme.brightness),
        ),
      );
    }
    if (result == null) {
      return Text(
        "Checking this device's NAT class and the relay round-trip…",
        style: muted,
      );
    }
    final relayParts = <String>[
      if (result.relayRtt != null) '${result.relayRtt!.inMilliseconds}ms',
      if (result.relayRegion.isNotEmpty) result.relayRegion,
    ];
    // Fixed two-line layout so NAT + Relay sit on row 1 and External sits on
    // row 2 (ellipsized if long, e.g. IPv6), keeping the card height constant.
    return Column(
      crossAxisAlignment: CrossAxisAlignment.start,
      mainAxisSize: MainAxisSize.min,
      children: [
        Row(
          children: [
            Flexible(
              child: _readingPair(
                theme,
                'NAT',
                result.nat.isEmpty ? 'unknown' : result.nat,
                valueColor: _natColor(theme.brightness, result.nat),
              ),
            ),
            const SizedBox(width: 12),
            Flexible(
              child: _readingPair(
                theme,
                'Relay',
                relayParts.isEmpty ? 'unknown' : relayParts.join(' · '),
              ),
            ),
          ],
        ),
        const SizedBox(height: 2),
        _readingPair(
          theme,
          'External',
          result.external.isEmpty ? 'unknown' : result.external,
        ),
      ],
    );
  }

  Widget _readingPair(
    ThemeData theme,
    String label,
    String value, {
    Color? valueColor,
  }) {
    final base = theme.textTheme.bodySmall;
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        Text(
          '$label ',
          style: base?.copyWith(color: theme.colorScheme.onSurfaceVariant),
        ),
        Flexible(
          child: Text(
            value,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: base?.copyWith(fontFamily: 'monospace', color: valueColor),
          ),
        ),
      ],
    );
  }

  /// The web app's NAT-class colouring: a full cone is the good case, a
  /// symmetric mapping is the hole-punch caveat, and a blocked/timed-out UDP
  /// path is the failure. Every tone comes from the palette's brightness-aware
  /// tokens so dark and light mode stay legible.
  Color _natColor(Brightness brightness, String nat) => switch (nat) {
    'cone' => widget.palette.accentFor(brightness),
    'symmetric' => widget.palette.warningFor(brightness),
    'udp-blocked' || 'stun-timeout' => widget.palette.dangerFor(brightness),
    _ => widget.palette.mutedForegroundFor(brightness),
  };
}

/// The room-level Browser entry, shown directly under the room header.
///
/// It is the single Browser affordance for the room: the browser spans every
/// node (`*.tunn`), so node cards stay terminal-only, and the entry shows the
/// live tab count once tabs are open.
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
        final count = browser.tabCount;
        return Card(
          elevation: 0,
          color: theme.colorScheme.surfaceContainerHighest,
          child: ListTile(
            key: const ValueKey('room-browser-entry'),
            onTap: onTap,
            leading: Icon(
              Icons.public_rounded,
              color: theme.colorScheme.primary,
            ),
            title: Text(
              'Browser',
              style: theme.textTheme.titleMedium?.copyWith(
                fontWeight: FontWeight.w700,
              ),
            ),
            subtitle: Text(
              _subtitle(),
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
            ),
            trailing: Row(
              mainAxisSize: MainAxisSize.min,
              children: [
                if (count > 0)
                  TunnStatusPill(
                    label: '$count tab${count == 1 ? '' : 's'} open',
                    color: theme.colorScheme.primary,
                  ),
                const SizedBox(width: 6),
                const Icon(Icons.chevron_right_rounded),
              ],
            ),
          ),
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
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final online = node.online;
    return Opacity(
      opacity: online ? 1.0 : 0.55,
      child: Card(
        elevation: 0,
        color: colorScheme.surfaceContainerHighest,
        child: ListTile(
          onTap: online ? onOpenTerminal : null,
          onLongPress: sessionLive
              ? () => unawaited(_confirmEndSession(context))
              : null,
          leading: _NodeStatusIndicator(
            online: online,
            sessionLive: sessionLive,
          ),
          title: Text(
            node.name,
            style: theme.textTheme.titleMedium?.copyWith(
              fontWeight: FontWeight.w700,
            ),
          ),
          subtitle: Text(
            [
              online
                  ? (node.platform.isEmpty ? 'online' : node.platform)
                  : 'offline',
              if (node.note.isNotEmpty) node.note,
              // The long-press end affordance is otherwise invisible; name the
              // live state so a user learns there is something to end.
              if (sessionLive) 'session live — long-press to end',
            ].join(' · '),
            maxLines: 2,
            overflow: TextOverflow.ellipsis,
          ),
          // A tappable node reads as a disclosure row, matching the Browser
          // card above; an offline node opens nothing, so it gets no chevron.
          trailing: online
              ? const Icon(Icons.chevron_right_rounded)
              : null,
        ),
      ),
    );
  }
}

/// The node card's leading status indicator. Offline is a gray dot; online is a
/// green dot; online with a live session adds a terminal badge so the room list
/// distinguishes "reachable" from "reachable and already open".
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
    return SizedBox(
      width: 22,
      height: 22,
      child: Stack(
        clipBehavior: Clip.none,
        alignment: Alignment.center,
        children: [
          Container(
            key: const ValueKey('node-status-dot'),
            width: 10,
            height: 10,
            decoration: BoxDecoration(
              shape: BoxShape.circle,
              color: online ? _online : colorScheme.outline,
            ),
          ),
          if (sessionLive)
            Positioned(
              right: -2,
              bottom: -2,
              child: Container(
                key: const ValueKey('node-session-badge'),
                padding: const EdgeInsets.all(1),
                decoration: BoxDecoration(
                  shape: BoxShape.circle,
                  color: colorScheme.surfaceContainerHighest,
                ),
                child: const Icon(
                  Icons.terminal_rounded,
                  size: 12,
                  color: _online,
                ),
              ),
            ),
        ],
      ),
    );
  }
}

class _EmptyNodes extends StatelessWidget {
  const _EmptyNodes({required this.isAdmin});

  final bool isAdmin;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      elevation: 0,
      color: theme.colorScheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(16),
        child: Text(
          isAdmin
              ? 'No nodes yet. On the machine you want to reach, run '
                    '`ssh tunn.sh connect | sh`.'
              : 'No nodes are reachable with your key yet. Ask an admin to '
                    'make nodes reachable.',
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
