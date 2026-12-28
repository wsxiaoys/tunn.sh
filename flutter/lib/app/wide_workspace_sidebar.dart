import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/semantics.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/inbox_unread_pill.dart';
import 'package:tunn_app/core/presentation/sidebar_toggle_button.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/relay_host_key_dialog.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_tab_display.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart'
    show tunnelRouteLabel;

/// Whether any online node in [room] currently has a blocked agent. Shared by
/// the sidebar footer and the workspace toolbar Inbox button so their badges
/// use the same colour rule.
bool roomHasBlockedAgent(RoomInfo? room) =>
    room?.nodes.any(
      (node) =>
          node.online &&
          node.agents.any((agent) => agent.state == AgentState.blocked),
    ) ??
    false;

/// Callback to open a node's terminal from [WideWorkspaceSidebar].
///
/// When [tabId] is non-null, switches to [node] and focuses that exact muxer
/// tab (a room agent's tab or a cached tab); when null, opens or focuses the
/// node's terminal directly.
typedef WideOpenTerminalCallback = void Function(RoomNode node, String? tabId);

enum _WideSidebarMenuAction { roomInfo, network, feedback, disconnect }

/// The node-tree triage filter under `NODES`: all nodes, online/active nodes,
/// or nodes with an agent needing attention (blocked / error).
enum _WideNodeFilter { all, active, attention }

const Color _onlineDotColor = Color(0xFF22C55E);
const Color _sleepingDotColor = Color(0xFFF59E0B);

/// The sidebar background used by both the expanded tree and its slim rail,
/// so collapsing the sidebar does not change the surface tone beside the
/// terminal.
Color wideSidebarBackground(AppPalette palette, Brightness brightness) =>
    brightness == Brightness.dark
    ? Color.lerp(
        palette.canvasFor(brightness),
        palette.panelFor(brightness),
        0.85,
      )!
    : Color.lerp(
        palette.canvasFor(brightness),
        palette.hairlineFor(brightness),
        0.22,
      )!;

/// Dedicated standalone tree sidebar for the wide iPad workspace.
///
/// Renders a brand row (with the sidebar toggle), a `ROOM` section with a
/// transparent room summary block, a collapsible `NODES → tabs` tree (with an
/// All / Active / Attention triage filter) whose active leaf follows the active
/// session's tab, and a bottom utility dock with the Inbox drawer trigger above
/// Appearance. `ROOM` and `NODES` are separated by generous spacing only (no
/// hairline); the dock keeps its 1px top hairline.
///
/// The tree is the iPad's primary tab manager: every live leaf swipes left
/// (or long-presses) to close, and every online node row carries an inline `+`
/// that opens the new-tab flow on that node. Every action is tappable without
/// hover and meets the 44dp touch target.
class WideWorkspaceSidebar extends StatefulWidget {
  const WideWorkspaceSidebar({
    required this.controller,
    required this.hasOpenWork,
    required this.palette,
    required this.inboxCount,
    required this.onOpenInbox,
    required this.onOpenTerminal,
    required this.onOpenAppearance,
    required this.onOpenRoomInfo,
    required this.onDisconnect,
    this.onOpenNetwork,
    this.networkSubtitle,
    this.onSendFeedback,
    this.activeWebTabCount = 0,
    this.onOpenWebHub,
    this.onToggleSidebar,
    this.onDismissRequested,
    this.presentedAsOverlay = false,
    this.onQuickSwitch,
    this.onNewTab,
    this.onNewTabForNode,
    this.activeSession,
    this.workspaceController,
    this.toggleKey = const ValueKey('wide-sidebar-toggle'),
    this.clock = DateTime.now,
    super.key,
  });

  final RoomController controller;
  final bool Function() hasOpenWork;
  final AppPalette palette;
  final int inboxCount;
  final VoidCallback onOpenInbox;
  final WideOpenTerminalCallback onOpenTerminal;
  final VoidCallback onOpenAppearance;
  final VoidCallback onOpenRoomInfo;
  final VoidCallback onDisconnect;

  /// Opens the shared Network sheet (exit node, System VPN, routing, Host
  /// rewrite) from the Room overflow menu.
  final VoidCallback? onOpenNetwork;

  /// Concise live status subtitle shown under `Network` in the Room menu.
  final String? networkSubtitle;
  final VoidCallback? onSendFeedback;
  final int activeWebTabCount;
  final VoidCallback? onOpenWebHub;

  /// Hides the sidebar; shown as the `sidebar.left` button on the brand row.
  final VoidCallback? onToggleSidebar;

  /// Called after selecting a live tab leaf so an overlay sidebar can close.
  final VoidCallback? onDismissRequested;

  /// Whether the sidebar is currently presented as a floating overlay.
  final bool presentedAsOverlay;

  /// Optional touch entry point for the Quick Node Switcher (brand row search).
  final VoidCallback? onQuickSwitch;

  /// Opens the new-tab flow for the active session; drives the touch `+` on
  /// the active node's row while its session is connected with a muxer.
  final VoidCallback? onNewTab;

  /// Opens (or focuses) [RoomNode]'s terminal and then its new-tab flow;
  /// drives the touch `+` on every other online node row (and on the active
  /// node while its session is still connecting).
  final ValueChanged<RoomNode>? onNewTabForNode;

  /// The workspace's active terminal session. Its node lists the session's
  /// live muxer tabs as leaves, and tab switches made anywhere (the sidebar,
  /// a header swipe or a shortcut) move the active-leaf highlight.
  final TerminalSessionController? activeSession;

  /// The terminal workspace whose [TerminalWorkspaceController.cachedTabsForNode]
  /// keeps listing a node's last-known tabs after focus moves to another node.
  final TerminalWorkspaceController? workspaceController;

  /// Key on the brand-row sidebar toggle so the overlay sidebar and the
  /// terminal header's nav cluster never expose duplicate keys at once.
  final Key toggleKey;

  /// Injectable clock for deterministic relative-time formatting in tests.
  final DateTime Function() clock;

  @override
  State<WideWorkspaceSidebar> createState() => _WideWorkspaceSidebarState();
}

/// One child row under a node: a live muxer tab of the active session, a
/// cached tab of a non-active node, or a room-reported agent of a node without
/// a known tab list.
class _WideLeaf {
  const _WideLeaf({
    required this.tabId,
    required this.primaryText,
    this.secondaryText = '',
    this.statusDetail = '',
    this.harness = '',
    this.status,
    this.relativeTime = '',
    this.liveTab = false,
    this.pending = false,
  });

  final String tabId;
  final String primaryText;

  /// The muted location line (cwd / workspace); every leaf state, including
  /// blocked and error, keeps it on line 2.
  final String secondaryText;

  /// The agent's own status message (a blocked agent's question, an error),
  /// surfaced in the status pill's tooltip instead of the location line.
  final String statusDetail;

  /// Harness id for [AgentHarnessIcon]; empty for a plain shell tab.
  final String harness;

  /// Agent status; null for a plain shell tab (no status dot).
  final AgentStatus? status;
  final String relativeTime;

  /// Whether this leaf is a tab of the active session (selected in place).
  final bool liveTab;

  /// Whether this is an unconfirmed new-tab placeholder (not selectable).
  final bool pending;

  AgentState? get state => status?.state;

  bool get isAgent => harness.isNotEmpty || status != null;
}

class _WideWorkspaceSidebarState extends State<WideWorkspaceSidebar> {
  final Set<String> _collapsedNodes = <String>{};
  _WideNodeFilter _nodeFilter = _WideNodeFilter.all;
  late Listenable _listenable;

  @override
  void initState() {
    super.initState();
    _listenable = _buildListenable();
  }

  @override
  void didUpdateWidget(WideWorkspaceSidebar oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.controller != widget.controller ||
        oldWidget.activeSession != widget.activeSession) {
      _listenable = _buildListenable();
    }
  }

  Listenable _buildListenable() {
    final session = widget.activeSession;
    return session == null
        ? widget.controller
        : Listenable.merge([widget.controller, session]);
  }

  /// The active session while it still owns a visible pane.
  TerminalSessionController? get _visibleSession {
    final session = widget.activeSession;
    return session == null || session.lastTabClosed ? null : session;
  }

  bool _isSessionNode(RoomNode node, TerminalSessionController? session) {
    if (session == null) {
      return false;
    }
    final hostId = session.host.id;
    return hostId == node.name || hostId == roomNodeHostId(node.name);
  }

  void _toggleNodeExpanded(String nodeName) {
    setState(() {
      if (!_collapsedNodes.remove(nodeName)) {
        _collapsedNodes.add(nodeName);
      }
    });
  }

  Color _sidebarBackground(Brightness brightness) =>
      wideSidebarBackground(widget.palette, brightness);

  bool _nodeNeedsAttention(
    RoomNode node,
    TerminalSessionController? session,
    DateTime now,
  ) {
    final leaves = _leavesFor(
      node,
      _isSessionNode(node, session) ? session : null,
      now,
    );
    return leaves.any(
      (leaf) =>
          leaf.state == AgentState.blocked || leaf.state == AgentState.error,
    );
  }

  Future<void> _handleDisconnect() async {
    if (widget.hasOpenWork()) {
      final confirmed = await showDialog<bool>(
        context: context,
        builder: (dialogContext) => AlertDialog(
          title: const Text('Disconnect?'),
          content: const Text(
            'This closes your open terminal sessions and browser tabs and '
            'returns to the connection screen.',
          ),
          actions: [
            TextButton(
              onPressed: () => Navigator.of(dialogContext).pop(false),
              child: const Text('Cancel'),
            ),
            FilledButton(
              onPressed: () => Navigator.of(dialogContext).pop(true),
              child: const Text('Disconnect'),
            ),
          ],
        ),
      );
      if (confirmed ?? false) {
        widget.onDisconnect();
      }
      return;
    }
    widget.onDisconnect();
  }

  @override
  Widget build(BuildContext context) {
    final brightness = Theme.of(context).brightness;
    final palette = widget.palette;
    final sidebarBg = _sidebarBackground(brightness);

    return Material(
      color: sidebarBg,
      child: ListenableBuilder(
        listenable: _listenable,
        builder: (context, _) {
          final room = widget.controller.room;
          // The footer dock runs to the physical bottom edge: the iPad's
          // bottom safe area guards the centered home indicator, not the
          // left-anchored sidebar, and keeping it outside the dock leaves a
          // blank strip below Appearance.
          return SafeArea(
            right: false,
            bottom: false,
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                _WideSidebarBrandRow(
                  palette: palette,
                  brightness: brightness,
                  onToggleSidebar: widget.onToggleSidebar,
                  onQuickSwitch: widget.onQuickSwitch,
                  toggleDimension: 44,
                  toggleKey: widget.toggleKey,
                ),
                _WideSectionHeader(
                  key: const ValueKey('wide-sidebar-room-section'),
                  label: 'ROOM',
                  palette: palette,
                  brightness: brightness,
                  padding: const EdgeInsets.fromLTRB(18, 12, 18, 6),
                ),
                _WideRoomCard(
                  controller: widget.controller,
                  room: room,
                  palette: palette,
                  brightness: brightness,
                  activeWebTabCount: widget.activeWebTabCount,
                  onOpenRoomInfo: widget.onOpenRoomInfo,
                  onOpenNetwork: widget.onOpenNetwork,
                  networkSubtitle: widget.networkSubtitle,
                  onOpenWebHub: widget.onOpenWebHub,
                  onSendFeedback: widget.onSendFeedback,
                  onDisconnect: () => unawaited(_handleDisconnect()),
                ),
                // Keep ROOM and NODES apart with breathing room only; a
                // hairline here added visual noise to the sidebar.
                const SizedBox(height: 4),
                Expanded(
                  child: _buildNodesTree(
                    context,
                    room: room,
                    sidebarBg: sidebarBg,
                    brightness: brightness,
                  ),
                ),
                _WideSidebarFooter(
                  palette: palette,
                  brightness: brightness,
                  inboxCount: widget.inboxCount,
                  hasBlockedAgent: roomHasBlockedAgent(room),
                  onOpenInbox: widget.onOpenInbox,
                  onOpenAppearance: widget.onOpenAppearance,
                  rowHeight: 44,
                ),
              ],
            ),
          );
        },
      ),
    );
  }

  Widget _buildNodesTree(
    BuildContext context, {
    required RoomInfo? room,
    required Color sidebarBg,
    required Brightness brightness,
  }) {
    final controller = widget.controller;
    final palette = widget.palette;
    final muted = palette.mutedForegroundFor(brightness);
    final colorScheme = Theme.of(context).colorScheme;

    if (room == null) {
      if (controller.status == RoomStatus.error) {
        return _WideErrorState(
          message: controller.errorMessage ?? 'Could not load the room.',
          isHostKeyMismatch: controller.isHostKeyMismatch,
          onRetry: controller.refresh,
          onReenroll: controller.showOnboarding,
          onResetHostKey: () =>
              unawaited(confirmResetRelayHostKey(context, controller)),
        );
      }
      return const TunnSurfaceOverlay(
        loading: true,
        title: 'Connecting to your room…',
      );
    }

    final orderedNodes = <RoomNode>[
      for (final node in room.nodes)
        if (node.online) node,
      for (final node in room.nodes)
        if (!node.online) node,
    ];
    final now = widget.clock();
    final session = _visibleSession;
    final visibleNodes = switch (_nodeFilter) {
      _WideNodeFilter.all => orderedNodes,
      _WideNodeFilter.active => [
        for (final node in orderedNodes)
          if (node.online) node,
      ],
      _WideNodeFilter.attention => [
        for (final node in orderedNodes)
          if (_nodeNeedsAttention(node, session, now)) node,
      ],
    };

    return ListView(
      padding: const EdgeInsets.fromLTRB(10, 12, 10, 12),
      children: [
        _WideSectionHeader(
          key: const ValueKey('wide-sidebar-nodes-section'),
          label: 'NODES',
          palette: palette,
          brightness: brightness,
          padding: const EdgeInsets.fromLTRB(8, 0, 8, 6),
        ),
        if (orderedNodes.isNotEmpty) ...[
          _WideNodeFilterStrip(
            selected: _nodeFilter,
            palette: palette,
            brightness: brightness,
            onChanged: (filter) => setState(() => _nodeFilter = filter),
          ),
          const SizedBox(height: 8),
        ],
        if (orderedNodes.isEmpty)
          Padding(
            padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 8),
            child: Text(
              'No nodes yet. On the machine you want to reach, run '
              '`ssh tunn.sh connect | sh`.',
              style: TextStyle(color: muted, fontSize: 12.5, height: 1.4),
            ),
          )
        else if (visibleNodes.isEmpty)
          Padding(
            key: const ValueKey('wide-sidebar-filter-empty'),
            padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 12),
            child: Text(
              _nodeFilter == _WideNodeFilter.attention
                  ? 'No agents need attention.'
                  : 'No active nodes right now.',
              style: TextStyle(color: muted, fontSize: 12.5, height: 1.4),
            ),
          )
        else
          for (final node in visibleNodes)
            _buildNodeBranch(
              node: node,
              session: _isSessionNode(node, session) ? session : null,
              sidebarBg: sidebarBg,
              brightness: brightness,
              now: now,
            ),
        if (controller.errorMessage != null) ...[
          const SizedBox(height: 10),
          Padding(
            padding: const EdgeInsets.symmetric(horizontal: 10),
            child: Text(
              controller.errorMessage!,
              style: TextStyle(color: colorScheme.error, fontSize: 12),
            ),
          ),
          if (controller.isHostKeyMismatch) ...[
            const SizedBox(height: 8),
            Padding(
              padding: const EdgeInsets.symmetric(horizontal: 4),
              child: RelayHostKeyMismatchNotice(
                onResetHostKey: () =>
                    unawaited(confirmResetRelayHostKey(context, controller)),
              ),
            ),
          ],
        ],
      ],
    );
  }

  /// The leaves under [node]: every live muxer tab when [session] (the active
  /// session on this node) has a tab list, otherwise the node's cached tabs
  /// (refreshed with the room's latest agent status), otherwise the room's
  /// agents.
  List<_WideLeaf> _leavesFor(
    RoomNode node,
    TerminalSessionController? session,
    DateTime now,
  ) {
    if (!node.online) {
      return const [];
    }
    final agentsByTab = {for (final agent in node.agents) agent.tab: agent};
    if (session != null && session.hasMuxer && session.tabs.isNotEmpty) {
      return [
        for (final tab in session.tabs)
          _leafForTab(tab, agentsByTab[tab.id], now),
      ];
    }
    final cachedTabs =
        widget.workspaceController?.cachedTabsForNode(node.name) ??
        const <TerminalTab>[];
    if (cachedTabs.isNotEmpty) {
      final cachedTabIds = {for (final tab in cachedTabs) tab.id};
      return [
        for (final tab in cachedTabs)
          _leafForTab(tab, agentsByTab[tab.id], now, cached: true),
        for (final agent in node.agents)
          if (!cachedTabIds.contains(agent.tab)) _roomAgentLeaf(agent, now),
      ];
    }
    return [for (final agent in node.agents) _roomAgentLeaf(agent, now)];
  }

  _WideLeaf _roomAgentLeaf(RoomAgent agent, DateTime now) => _agentLeaf(
    tabId: agent.tab,
    title: agent.title,
    app: agent.app,
    status: agent.status,
    cwd: agent.cwd,
    cwdLabel: agent.cwdLabel,
    workspaceLabel: agent.workspaceLabel,
    since: agent.effectiveSince,
    now: now,
  );

  /// A leaf for muxer [tab], titled like the tab selector row and the header
  /// chip ([resolveTerminalTabDisplay]). A live tab ([cached] false) is
  /// selected in place on the active session and reads only its own fields,
  /// so its title, status and age match the header chip and the phone tab
  /// selector exactly. A [cached] tab of a non-active node reopens that node
  /// on the tab and prefers the room [agent]'s fresher status and age.
  _WideLeaf _leafForTab(
    TerminalTab tab,
    RoomAgent? agent,
    DateTime now, {
    bool cached = false,
  }) {
    final pending = TerminalSessionController.isPendingTabId(tab.id);
    if (cached && agent != null) {
      // A cached tab is a frozen snapshot, so the polled room agent wins.
      String field(String tabValue, String agentValue) =>
          agentValue.isNotEmpty ? agentValue : tabValue;

      return _agentLeaf(
        tabId: tab.id,
        title: field(tab.title, agent.title),
        app: field(tab.app, agent.app),
        status: agent.status,
        cwd: field(tab.cwd, agent.cwd),
        cwdLabel: field(tab.cwdLabel, agent.cwdLabel),
        workspaceLabel: field(tab.workspaceLabel, agent.workspaceLabel),
        since: agent.effectiveSince,
        liveTab: false,
        pending: pending,
        now: now,
      );
    }
    if (tab.app.isNotEmpty || tab.status != null) {
      return _agentLeaf(
        tabId: tab.id,
        title: tab.title,
        app: tab.app,
        status: tab.status,
        cwd: tab.cwd,
        cwdLabel: tab.cwdLabel,
        workspaceLabel: tab.workspaceLabel,
        since: tab.status?.since ?? '',
        liveTab: !cached,
        pending: pending,
        now: now,
      );
    }
    final primaryText = resolveTerminalTabDisplay(tab).primaryText;
    final location = tab.cwdLabel.trim();
    return _WideLeaf(
      tabId: tab.id,
      primaryText: primaryText,
      secondaryText: location == primaryText ? '' : location,
      liveTab: !cached,
      pending: pending,
    );
  }

  /// Builds an agent leaf titled by [resolveAgentRowDisplay]'s primary text,
  /// the same title the phone tab selector row shows.
  ///
  /// The location line is dropped when it only repeats the title (`work`
  /// beside `~/c/work`).
  _WideLeaf _agentLeaf({
    required String tabId,
    required String title,
    required String app,
    required AgentStatus? status,
    required String cwd,
    required String cwdLabel,
    required String workspaceLabel,
    required String since,
    required DateTime now,
    bool liveTab = false,
    bool pending = false,
  }) {
    final display = resolveAgentRowDisplay(
      title: title,
      app: app,
      status: status,
      fallbackId: tabId,
      cwd: cwd,
      cwdLabel: cwdLabel,
      workspaceLabel: workspaceLabel,
    );
    final name = display.primaryText;
    var location = resolveAgentLocationLabel(
      workspaceLabel: workspaceLabel,
      cwd: cwd,
      cwdLabel: cwdLabel,
      primaryText: name,
    );
    if (location == name || location.endsWith('/$name')) {
      location = '';
    }
    // Line 2 always keeps the location; a blocked / error agent's own message
    // moves to the status pill's tooltip.
    final statusDetail =
        (status?.state == AgentState.blocked ||
                status?.state == AgentState.error) &&
            display.secondaryMsg != null &&
            !display.secondaryIsBlockedFallback &&
            !display.secondaryIsPrevMsg
        ? display.secondaryMsg!
        : '';
    return _WideLeaf(
      tabId: tabId,
      primaryText: name,
      secondaryText: location,
      statusDetail: statusDetail,
      harness: app,
      status: status,
      relativeTime: since.isEmpty
          ? ''
          : formatCompactRelativeTime(since, now: now),
      liveTab: liveTab,
      pending: pending,
    );
  }

  void _handleLeafTap(
    RoomNode node,
    _WideLeaf leaf,
    TerminalSessionController? session,
    String? activeTabId,
  ) {
    if (leaf.liveTab && session != null) {
      if (leaf.pending) {
        return;
      }
      if (leaf.tabId != activeTabId) {
        unawaited(session.selectTab(leaf.tabId));
      }
      // Tapping the current tab still returns an overlay sidebar to the
      // terminal.
      widget.onDismissRequested?.call();
      return;
    }
    widget.onOpenTerminal(node, leaf.tabId);
  }

  /// Asks before closing a live tab that is still working, waiting for input,
  /// or the session's last tab. Resolves true when the close may proceed.
  Future<bool> _confirmTabClose(
    RoomNode node,
    _WideLeaf leaf,
    TerminalSessionController session,
  ) async {
    final lastTab = session.tabs.length <= 1;
    final state = leaf.state;
    final busy = state == AgentState.working || state == AgentState.blocked;
    if (!lastTab && !busy) {
      return true;
    }
    final String title;
    final String message;
    if (lastTab) {
      title = 'Close last tab?';
      message =
          'Closing "${leaf.primaryText}" ends the terminal session on '
          '${node.name}.';
    } else if (state == AgentState.blocked) {
      title = 'Close tab?';
      message =
          '"${leaf.primaryText}" is waiting for your input. Closing the tab '
          'ends the agent.';
    } else {
      title = 'Close tab?';
      message =
          '"${leaf.primaryText}" is still working. Closing the tab stops the '
          'agent.';
    }
    final confirmed = await showDialog<bool>(
      context: context,
      builder: (dialogContext) => AlertDialog(
        key: const ValueKey('wide-close-tab-dialog'),
        title: Text(title),
        content: Text(message),
        actions: [
          TextButton(
            key: const ValueKey('wide-close-tab-cancel'),
            onPressed: () => Navigator.of(dialogContext).pop(false),
            child: const Text('Cancel'),
          ),
          FilledButton(
            key: const ValueKey('wide-close-tab-confirm'),
            style: FilledButton.styleFrom(
              backgroundColor: widget.palette.dangerFor(
                Theme.of(dialogContext).brightness,
              ),
            ),
            onPressed: () => Navigator.of(dialogContext).pop(true),
            child: const Text('Close tab'),
          ),
        ],
      ),
    );
    return confirmed ?? false;
  }

  /// Closes [leaf]'s live tab on [session] (the touch close button or a left
  /// swipe), mirroring the tab selector's semantics: confirm first when
  /// needed; while the control channel is degraded or the link is down the
  /// result is awaited so a failed close bounces the row back, otherwise the
  /// controller removes the tab optimistically. A failure is toasted. Never
  /// dismisses an overlay sidebar.
  Future<bool> _closeLiveTab(
    RoomNode node,
    _WideLeaf leaf,
    TerminalSessionController session,
  ) async {
    if (leaf.pending || !leaf.liveTab) {
      return false;
    }
    final messenger = ScaffoldMessenger.maybeOf(context);
    if (!await _confirmTabClose(node, leaf, session)) {
      return false;
    }
    if (!mounted) {
      return false;
    }
    void reportFailure(bool ok) {
      if (!ok) {
        showTunnToastForMessenger(
          messenger,
          session.tabActionFailure ??
              'Could not close tab: control channel unavailable',
        );
      }
    }

    session.clearTabActionFailure();
    final awaitResult = session.isCtrlDegraded || !session.isConnected;
    final result = session.closeTab(leaf.tabId);
    final stillListed = session.tabs.any((tab) => tab.id == leaf.tabId);
    if (!awaitResult && !stillListed) {
      unawaited(result.then(reportFailure));
      return true;
    }
    final ok = await result;
    reportFailure(ok);
    return ok;
  }

  void _handleNewTab() {
    final onNewTab = widget.onNewTab;
    if (onNewTab == null) {
      return;
    }
    // An overlay sidebar steps aside before the new-tab dialog opens.
    widget.onDismissRequested?.call();
    onNewTab();
  }

  /// The touch `+` action on [node]'s row, or null when it has none. The
  /// active node's connected muxer session opens the new-tab flow in place
  /// ([WideWorkspaceSidebar.onNewTab]); any other online node (or an active
  /// session still connecting) goes through
  /// [WideWorkspaceSidebar.onNewTabForNode], which focuses that node first.
  /// Offline nodes and a connected plain shell without a muxer get no `+`.
  VoidCallback? _newTabActionFor(
    RoomNode node,
    TerminalSessionController? session,
  ) {
    if (!node.online) {
      return null;
    }
    if (session != null && session.isConnected) {
      if (!session.hasMuxer) {
        return null;
      }
      if (widget.onNewTab != null) {
        return _handleNewTab;
      }
    }
    final onNewTabForNode = widget.onNewTabForNode;
    if (onNewTabForNode == null) {
      return null;
    }
    return () {
      widget.onDismissRequested?.call();
      onNewTabForNode(node);
    };
  }

  Widget _buildNodeBranch({
    required RoomNode node,
    required TerminalSessionController? session,
    required Color sidebarBg,
    required Brightness brightness,
    required DateTime now,
  }) {
    final leaves = _leavesFor(node, session, now);
    final hasLeaves = leaves.isNotEmpty;
    final isExpanded = hasLeaves && !_collapsedNodes.contains(node.name);
    final nodeSelected = session != null;
    final activeTabId = session == null
        ? null
        : (session.switchingTabId ?? session.effectiveActiveTabId);
    final hasActiveLeaf =
        activeTabId != null && leaves.any((leaf) => leaf.tabId == activeTabId);
    // A collapsed active node has no visible active leaf, so the node row
    // takes over the highlight to keep the current location visible.
    final hasVisibleActiveLeaf = isExpanded && hasActiveLeaf;

    // Blocked agents are always summarized on the node (with a count), even
    // while it is expanded.
    final blockedCount = leaves
        .where((leaf) => leaf.state == AgentState.blocked)
        .length;
    AgentState? attentionState;
    if (hasLeaves) {
      if (leaves.any((leaf) => leaf.state == AgentState.blocked)) {
        attentionState = AgentState.blocked;
      } else if (!isExpanded &&
          leaves.any((leaf) => leaf.state == AgentState.error)) {
        attentionState = AgentState.error;
      }
    }

    // The new-tab `+` lives inside each online node's own row instead of a
    // separate row below the leaves, so switching/collapsing nodes never
    // inserts or removes height in the tree.
    final newTabAction = _newTabActionFor(node, session);
    final route = session?.tunnelRoute;
    // A detached transport reads `Resuming` like the header's route badge.
    final routeLabel = route == null
        ? null
        : route.linkDown
        ? 'Resuming'
        : tunnelRouteLabel(route);

    final isDark = brightness == Brightness.dark;
    final groupTint = widget.palette
        .foregroundFor(brightness)
        .withValues(alpha: isDark ? 0.038 : 0.032);
    final nodeBackdrop = isExpanded
        ? Color.alphaBlend(groupTint, sidebarBg)
        : sidebarBg;

    final branchContent = Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        _WideNodeRow(
          key: ValueKey('wide-node-row-${node.name}'),
          node: node,
          palette: widget.palette,
          brightness: brightness,
          sidebarBg: nodeBackdrop,
          selected: nodeSelected,
          hasActiveLeaf: hasVisibleActiveLeaf,
          showChevron: hasLeaves,
          expanded: isExpanded,
          attentionState: attentionState,
          blockedCount: blockedCount,
          routeLabel: routeLabel,
          onToggleExpanded: hasLeaves
              ? () => _toggleNodeExpanded(node.name)
              : null,
          onOpenTerminal: (node.online || node.sleeping)
              ? () => widget.onOpenTerminal(node, null)
              : null,
          onNewTab: newTabAction,
        ),
        if (isExpanded) ...[
          Padding(
            padding: const EdgeInsets.symmetric(horizontal: 8),
            child: SizedBox(
              key: ValueKey('wide-node-divider-${node.name}'),
              height: 1,
              child: ColoredBox(
                color: widget.palette
                    .hairlineFor(brightness)
                    .withValues(alpha: isDark ? 0.50 : 0.45),
              ),
            ),
          ),
          const SizedBox(height: 2),
          _WideNodeLeavesScroller(
            key: ValueKey('wide-node-tabs-scroll-${node.name}'),
            // The active node gets a little more room for its tabs.
            maxHeight: session != null
                ? _WideNodeLeavesScroller.touchActiveMaxHeight
                : _WideNodeLeavesScroller.defaultMaxHeight,
            children: [
              for (final leaf in leaves)
                _WideLeafRow(
                  key: ValueKey(
                    leaf.isAgent
                        ? 'wide-agent-row-${node.name}-${leaf.tabId}'
                        : 'wide-tab-row-${node.name}-${leaf.tabId}',
                  ),
                  nodeName: node.name,
                  leaf: leaf,
                  palette: widget.palette,
                  brightness: brightness,
                  active: activeTabId != null && activeTabId == leaf.tabId,
                  onTap: leaf.pending
                      ? null
                      : () => _handleLeafTap(node, leaf, session, activeTabId),
                  onClose: session != null && leaf.liveTab && !leaf.pending
                      ? () => _closeLiveTab(node, leaf, session)
                      : null,
                ),
            ],
          ),
          // With the last leaf's own 1dp gap, the active pill's bottom edge
          // sits 8dp above the card's bottom edge, matching its side insets.
          const SizedBox(
            height: _WideLeafRow.horizontalInset - _WideLeafRow.verticalGap,
          ),
        ],
      ],
    );

    return Padding(
      padding: EdgeInsets.only(bottom: isExpanded ? 8 : 2),
      child: isExpanded
          ? DecoratedBox(
              key: ValueKey('wide-node-group-${node.name}'),
              decoration: BoxDecoration(
                color: groupTint,
                borderRadius: BorderRadius.circular(10),
              ),
              child: branchContent,
            )
          : branchContent,
    );
  }
}

/// A quiet uppercase `ROOM` / `NODES` section label (text only, no icon).
class _WideSectionHeader extends StatelessWidget {
  const _WideSectionHeader({
    required this.label,
    required this.palette,
    required this.brightness,
    required this.padding,
    super.key,
  });

  final String label;
  final AppPalette palette;
  final Brightness brightness;
  final EdgeInsetsGeometry padding;

  @override
  Widget build(BuildContext context) {
    final ink = palette.foregroundFor(brightness).withValues(alpha: 0.56);
    return Padding(
      padding: padding,
      child: SizedBox(
        height: 16,
        child: Align(
          alignment: Alignment.centerLeft,
          child: Text(
            label,
            maxLines: 1,
            style: TextStyle(
              color: ink,
              fontSize: 11.5,
              fontWeight: FontWeight.w700,
              letterSpacing: 0.8,
              height: 1.2,
            ),
          ),
        ),
      ),
    );
  }
}

/// The All / Active / Attention triage strip under `NODES`, styled as one
/// compact segmented control so many nodes can be narrowed in a single tap.
/// Each 36dp segment is exposed to assistive tech as a selectable button.
class _WideNodeFilterStrip extends StatelessWidget {
  const _WideNodeFilterStrip({
    required this.selected,
    required this.palette,
    required this.brightness,
    required this.onChanged,
  });

  final _WideNodeFilter selected;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<_WideNodeFilter> onChanged;

  /// The strip's total height: 36dp segments inside a 1dp border and a 3dp
  /// inset.
  static const double height = 44;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final isDark = brightness == Brightness.dark;
    final labels = const {
      _WideNodeFilter.all: 'All',
      _WideNodeFilter.active: 'Active',
      _WideNodeFilter.attention: 'Attention',
    };
    return Container(
      key: const ValueKey('wide-sidebar-node-filter'),
      height: height,
      decoration: BoxDecoration(
        color: foreground.withValues(alpha: isDark ? 0.045 : 0.035),
        borderRadius: BorderRadius.circular(9),
        border: Border.all(color: palette.hairlineFor(brightness)),
      ),
      padding: const EdgeInsets.all(3),
      child: Row(
        children: [
          for (final filter in _WideNodeFilter.values)
            Expanded(
              child: Semantics(
                button: true,
                selected: selected == filter,
                child: Material(
                  type: MaterialType.transparency,
                  borderRadius: BorderRadius.circular(7),
                  clipBehavior: Clip.antiAlias,
                  child: InkWell(
                    key: ValueKey('wide-sidebar-filter-${filter.name}'),
                    onTap: () => onChanged(filter),
                    child: ColoredBox(
                      color: selected == filter
                          ? accent.withValues(alpha: isDark ? 0.18 : 0.13)
                          : Colors.transparent,
                      child: Center(
                        child: Text(
                          labels[filter]!,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            color: selected == filter ? accent : muted,
                            fontSize: 12,
                            fontWeight: selected == filter
                                ? FontWeight.w700
                                : FontWeight.w500,
                            letterSpacing: -0.1,
                            height: 1.1,
                          ),
                        ),
                      ),
                    ),
                  ),
                ),
              ),
            ),
        ],
      ),
    );
  }
}

/// Caps a node's child leaves at [maxHeight] (about five rows) and scrolls them
/// independently, so one busy node never pushes the other nodes off the
/// sidebar.
class _WideNodeLeavesScroller extends StatefulWidget {
  const _WideNodeLeavesScroller({
    required this.children,
    this.maxHeight = defaultMaxHeight,
    super.key,
  });

  final List<Widget> children;
  final double maxHeight;

  /// About five of the 50dp leaf rows ([_WideLeafRow.touchHeight] plus its
  /// [_WideLeafRow.verticalGap] above and below).
  static const double defaultMaxHeight = 250;

  /// The touch sidebar's active node: about 5.5 of its 50dp leaf rows.
  static const double touchActiveMaxHeight = 275;

  @override
  State<_WideNodeLeavesScroller> createState() =>
      _WideNodeLeavesScrollerState();
}

class _WideNodeLeavesScrollerState extends State<_WideNodeLeavesScroller> {
  final ScrollController _scrollController = ScrollController();

  @override
  void dispose() {
    _scrollController.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return ConstrainedBox(
      constraints: BoxConstraints(maxHeight: widget.maxHeight),
      child: Scrollbar(
        controller: _scrollController,
        // The explicit Scrollbar replaces the platform's automatic one.
        child: ScrollConfiguration(
          behavior: ScrollConfiguration.of(context).copyWith(scrollbars: false),
          child: SingleChildScrollView(
            controller: _scrollController,
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: widget.children,
            ),
          ),
        ),
      ),
    );
  }
}

/// Ovis-style top row: the tunn.sh mark + wordmark, with the `sidebar.left`
/// toggle on the right.
class _WideSidebarBrandRow extends StatelessWidget {
  const _WideSidebarBrandRow({
    required this.palette,
    required this.brightness,
    this.onToggleSidebar,
    this.onQuickSwitch,
    this.toggleDimension = 36,
    this.toggleKey = const ValueKey('wide-sidebar-toggle'),
  });

  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onToggleSidebar;
  final VoidCallback? onQuickSwitch;
  final double toggleDimension;
  final Key toggleKey;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    return SizedBox(
      key: const ValueKey('wide-sidebar-brand'),
      height: 52,
      child: Padding(
        padding: const EdgeInsets.only(left: 18, right: 8),
        child: Row(
          children: [
            const TunnGlyph(size: 22),
            const SizedBox(width: 9),
            Expanded(
              child: Text(
                'tunn.sh',
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                style: TextStyle(
                  color: foreground,
                  fontSize: 15,
                  fontWeight: FontWeight.w700,
                  letterSpacing: -0.2,
                ),
              ),
            ),
            if (onQuickSwitch != null) ...[
              IconButton(
                key: const ValueKey('wide-sidebar-quick-switch'),
                tooltip: 'Switch node or agent',
                onPressed: onQuickSwitch,
                style: IconButton.styleFrom(
                  minimumSize: Size.square(toggleDimension),
                  fixedSize: Size.square(toggleDimension),
                  padding: EdgeInsets.zero,
                  tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  shape: RoundedRectangleBorder(
                    borderRadius: BorderRadius.circular(8),
                  ),
                  hoverColor: foreground.withValues(alpha: 0.07),
                ),
                icon: Icon(
                  Icons.search_rounded,
                  size: 18,
                  color: palette.mutedForegroundFor(brightness),
                ),
              ),
              const SizedBox(width: 2),
            ],
            if (onToggleSidebar != null)
              WideSidebarToggleButton(
                key: toggleKey,
                sidebarVisible: true,
                palette: palette,
                brightness: brightness,
                dimension: toggleDimension,
                onPressed: onToggleSidebar!,
              ),
          ],
        ),
      ),
    );
  }
}

/// The room root context: a transparent, borderless block (resting card tint is
/// reserved for expanded node groups) with the bare accent `groups` root icon
/// (the phone RoomPage's room icon) + larger room name on a hoverable header
/// (tap for Room info), the Web Hub / Refresh / More actions right-aligned on
/// that same line, and the online summary directly underneath.
///
/// The room icon is centred in the nodes' leading icon column (`x = 18..42`)
/// and both the room name and the online summary start on their reading spine
/// (`x = 50`), keeping the two text lines left-aligned. Like the phone
/// RoomPage, the summary text alone carries the online count (no status dot
/// under the icon).
class _WideRoomCard extends StatelessWidget {
  const _WideRoomCard({
    required this.controller,
    required this.room,
    required this.palette,
    required this.brightness,
    required this.activeWebTabCount,
    required this.onOpenRoomInfo,
    required this.onDisconnect,
    this.onOpenNetwork,
    this.networkSubtitle,
    this.onOpenWebHub,
    this.onSendFeedback,
  });

  /// Matches [_WideNodeRow.iconWellSize] so the room root icon and node icon
  /// wells share the same `x = 18..42` parent column.
  static const double iconColumnWidth = _WideNodeRow.iconWellSize;

  /// The bare `groups` glyph inside [iconColumnWidth]: a touch larger than
  /// the node's 15dp computer icon, without a plate.
  static const double iconGlyphSize = 20;

  /// Matches [_WideNodeRow.leadingInset] so the room root icon and the summary
  /// align with the node icon wells and quiet section labels at `x = 18`.
  static const double leadingInset = _WideNodeRow.leadingInset;

  /// Matches [_WideNodeRow.iconGap] so the room title sits on the shared
  /// `x = 50` (`40dp` card-local) reading spine with node and leaf labels.
  static const double iconGap = _WideNodeRow.iconGap;

  /// Gap between the room name and the first action button's hit area; kept
  /// small so the name has room beside three 44dp touch actions at 320dp.
  static const double nameTrailingInset = 4;

  final RoomController controller;
  final RoomInfo? room;
  final AppPalette palette;
  final Brightness brightness;
  final int activeWebTabCount;
  final VoidCallback onOpenRoomInfo;
  final VoidCallback? onOpenNetwork;
  final String? networkSubtitle;
  final VoidCallback? onOpenWebHub;
  final VoidCallback? onSendFeedback;
  final VoidCallback onDisconnect;

  @override
  Widget build(BuildContext context) {
    final isDark = brightness == Brightness.dark;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);

    final current = room;
    final online = current?.nodes.where((n) => n.online).length ?? 0;
    final String subtitle;
    if (current == null) {
      subtitle = controller.status == RoomStatus.error
          ? 'Connection error'
          : 'Connecting…';
    } else {
      final total = current.nodes.length;
      subtitle = '$online online · $total ${total == 1 ? 'node' : 'nodes'}';
    }

    const actionDimension = 44.0;
    // The header line (icon + name) is shorter than the 44dp actions so the
    // summary can sit tight under the name; the actions keep their full 44x44
    // hit area hanging below the header line, with the glyphs pulled up to
    // the header's vertical centre.
    const headerHeight = 36.0;
    const actionVisualPadding = EdgeInsets.only(
      bottom: actionDimension - headerHeight,
    );
    // Air below the summary so its distance to the NODES label stays ~36dp.
    const subtitleBottomPadding = 20.0;
    final actionStyle = IconButton.styleFrom(
      padding: actionVisualPadding,
      minimumSize: Size.square(actionDimension),
      fixedSize: Size.square(actionDimension),
      tapTargetSize: MaterialTapTargetSize.shrinkWrap,
      shape: RoundedRectangleBorder(borderRadius: BorderRadius.circular(8)),
      hoverColor: foreground.withValues(alpha: 0.07),
    );

    return Padding(
      padding: const EdgeInsets.symmetric(horizontal: 10),
      child: Column(
        key: const ValueKey('wide-sidebar-room-card'),
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          Row(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Expanded(
                child: Column(
                  mainAxisSize: MainAxisSize.min,
                  crossAxisAlignment: CrossAxisAlignment.stretch,
                  children: [
                    // Header line: room root mark + room name (tap for Room
                    // info). The actions stay outside this InkWell.
                    Material(
                      type: MaterialType.transparency,
                      child: InkWell(
                        key: const ValueKey('wide-sidebar-room-header'),
                        onTap: onOpenRoomInfo,
                        borderRadius: BorderRadius.circular(8),
                        hoverColor: foreground.withValues(
                          alpha: isDark ? 0.06 : 0.05,
                        ),
                        highlightColor: foreground.withValues(
                          alpha: isDark ? 0.09 : 0.07,
                        ),
                        splashColor: foreground.withValues(
                          alpha: isDark ? 0.08 : 0.06,
                        ),
                        child: SizedBox(
                          height: headerHeight,
                          child: Padding(
                            padding: const EdgeInsets.only(
                              left: leadingInset,
                              right: nameTrailingInset,
                            ),
                            child: Row(
                              children: [
                                SizedBox.square(
                                  key: const ValueKey('wide-sidebar-room-icon'),
                                  dimension: iconColumnWidth,
                                  child: Center(
                                    child: Icon(
                                      Icons.groups_rounded,
                                      size: iconGlyphSize,
                                      color: accent,
                                    ),
                                  ),
                                ),
                                const SizedBox(width: iconGap),
                                Expanded(
                                  child: Text(
                                    current?.room ?? 'Room',
                                    key: const ValueKey(
                                      'wide-sidebar-room-name',
                                    ),
                                    maxLines: 1,
                                    overflow: TextOverflow.ellipsis,
                                    style: TextStyle(
                                      color: foreground,
                                      fontSize: 15.5,
                                      fontWeight: FontWeight.w700,
                                      letterSpacing: -0.2,
                                      height: 1.15,
                                    ),
                                  ),
                                ),
                              ],
                            ),
                          ),
                        ),
                      ),
                    ),
                    // Online summary, left-aligned with the room name on
                    // the shared reading spine.
                    Padding(
                      padding: EdgeInsets.fromLTRB(
                        leadingInset + iconColumnWidth + iconGap,
                        0,
                        leadingInset,
                        subtitleBottomPadding,
                      ),
                      child: Text(
                        subtitle,
                        key: const ValueKey('wide-sidebar-room-subtitle'),
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(
                          color: muted,
                          fontSize: 12,
                          height: 1.2,
                          fontFeatures: const [FontFeature.tabularFigures()],
                        ),
                      ),
                    ),
                  ],
                ),
              ),
              if (onOpenWebHub != null)
                IconButton(
                  key: const ValueKey('wide-sidebar-web-hub'),
                  tooltip: 'Web & browser',
                  onPressed: onOpenWebHub,
                  style: actionStyle,
                  icon: Stack(
                    clipBehavior: Clip.none,
                    children: [
                      Icon(Icons.public_rounded, size: 17, color: muted),
                      if (activeWebTabCount > 0)
                        PositionedDirectional(
                          end: -8,
                          top: -8,
                          child: Badge.count(
                            key: const ValueKey('wide-sidebar-web-hub-badge'),
                            count: activeWebTabCount,
                            backgroundColor: accent,
                            textColor: onAccent,
                            largeSize: 14,
                            maxCount: 99,
                            padding: const EdgeInsets.symmetric(
                              horizontal: 3.5,
                            ),
                            textStyle: const TextStyle(
                              fontSize: 9,
                              fontWeight: FontWeight.w700,
                              height: 1.0,
                              fontFeatures: [FontFeature.tabularFigures()],
                            ),
                          ),
                        ),
                    ],
                  ),
                ),
              TunnRefreshButton(
                key: const ValueKey('wide-sidebar-refresh'),
                busy: controller.status == RoomStatus.connecting,
                suppressed: controller.room == null,
                color: muted,
                iconSize: 17,
                spinnerSize: 13,
                style: actionStyle,
                onPressed: controller.refresh,
              ),
              PopupMenuButton<_WideSidebarMenuAction>(
                key: const ValueKey('wide-sidebar-more-menu'),
                tooltip: 'More options',
                position: PopupMenuPosition.under,
                offset: Offset.zero,
                constraints: const BoxConstraints(minWidth: 200, maxWidth: 260),
                padding: actionVisualPadding,
                style: actionStyle,
                icon: Icon(Icons.more_horiz_rounded, size: 18, color: muted),
                onSelected: (action) {
                  switch (action) {
                    case _WideSidebarMenuAction.roomInfo:
                      onOpenRoomInfo();
                    case _WideSidebarMenuAction.network:
                      onOpenNetwork?.call();
                    case _WideSidebarMenuAction.feedback:
                      onSendFeedback?.call();
                    case _WideSidebarMenuAction.disconnect:
                      onDisconnect();
                  }
                },
                itemBuilder: (context) => [
                  const PopupMenuItem(
                    value: _WideSidebarMenuAction.roomInfo,
                    padding: EdgeInsets.symmetric(horizontal: 16),
                    child: Text('Room info'),
                  ),
                  if (onOpenNetwork != null)
                    PopupMenuItem(
                      key: const ValueKey('wide-sidebar-menu-network'),
                      value: _WideSidebarMenuAction.network,
                      padding: const EdgeInsets.symmetric(
                        horizontal: 16,
                        vertical: 8,
                      ),
                      child: Column(
                        mainAxisSize: MainAxisSize.min,
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          const Text('Network'),
                          if (networkSubtitle != null &&
                              networkSubtitle!.isNotEmpty) ...[
                            const SizedBox(height: 2),
                            Text(
                              networkSubtitle!,
                              key: const ValueKey(
                                'wide-sidebar-network-subtitle',
                              ),
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: Theme.of(context).textTheme.bodySmall
                                  ?.copyWith(
                                    color: Theme.of(
                                      context,
                                    ).colorScheme.onSurfaceVariant,
                                  ),
                            ),
                          ],
                        ],
                      ),
                    ),
                  if (onSendFeedback != null)
                    const PopupMenuItem(
                      key: ValueKey('wide-sidebar-menu-feedback'),
                      value: _WideSidebarMenuAction.feedback,
                      padding: EdgeInsets.symmetric(horizontal: 16),
                      child: Text('Send feedback'),
                    ),
                  const PopupMenuItem(
                    key: ValueKey('wide-sidebar-menu-disconnect'),
                    value: _WideSidebarMenuAction.disconnect,
                    padding: EdgeInsets.symmetric(horizontal: 16),
                    child: Text('Disconnect'),
                  ),
                ],
              ),
            ],
          ),
        ],
      ),
    );
  }
}

/// A lightweight sidebar list row (Inbox, Appearance) with a hover tint.
class _WideSidebarListRow extends StatefulWidget {
  const _WideSidebarListRow({
    required this.rowKey,
    required this.icon,
    required this.iconColor,
    required this.label,
    required this.palette,
    required this.brightness,
    required this.onTap,
    this.fontWeight = FontWeight.w600,
    this.trailing,
    this.rowHeight = 40,
  });

  final Key rowKey;
  final IconData icon;
  final Color iconColor;
  final String label;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onTap;
  final FontWeight fontWeight;
  final Widget? trailing;
  final double rowHeight;

  @override
  State<_WideSidebarListRow> createState() => _WideSidebarListRowState();
}

class _WideSidebarListRowState extends State<_WideSidebarListRow> {
  bool _hovered = false;

  @override
  Widget build(BuildContext context) {
    final foreground = widget.palette.foregroundFor(widget.brightness);
    return Padding(
      padding: const EdgeInsets.symmetric(horizontal: 10),
      child: MouseRegion(
        cursor: SystemMouseCursors.click,
        onEnter: (_) => setState(() => _hovered = true),
        onExit: (_) => setState(() => _hovered = false),
        child: Material(
          color: _hovered
              ? foreground.withValues(alpha: 0.05)
              : Colors.transparent,
          borderRadius: BorderRadius.circular(8),
          child: InkWell(
            key: widget.rowKey,
            onTap: widget.onTap,
            borderRadius: BorderRadius.circular(8),
            child: SizedBox(
              height: widget.rowHeight,
              child: Padding(
                padding: const EdgeInsets.symmetric(horizontal: 10),
                child: Row(
                  children: [
                    Icon(widget.icon, size: 18, color: widget.iconColor),
                    const SizedBox(width: 10),
                    Expanded(
                      child: Text(
                        widget.label,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(
                          color: foreground,
                          fontSize: 13.5,
                          fontWeight: widget.fontWeight,
                        ),
                      ),
                    ),
                    if (widget.trailing != null) widget.trailing!,
                  ],
                ),
              ),
            ),
          ),
        ),
      ),
    );
  }
}

class _WideInboxEntryRow extends StatelessWidget {
  const _WideInboxEntryRow({
    required this.inboxCount,
    required this.hasBlockedAgent,
    required this.palette,
    required this.brightness,
    required this.onTap,
    this.rowHeight = 40,
  });

  final int inboxCount;

  /// Whether a live agent in the room is blocked; the unread pill is then
  /// filled with the blocked status color instead of the accent.
  final bool hasBlockedAgent;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onTap;
  final double rowHeight;

  @override
  Widget build(BuildContext context) {
    final muted = palette.mutedForegroundFor(brightness);
    final hasUnread = inboxCount > 0;
    final badgeColor = hasBlockedAgent
        ? agentStatusColor(AgentState.blocked, palette, brightness)!
        : palette.accentFor(brightness);
    return _WideSidebarListRow(
      rowKey: const ValueKey('wide-sidebar-inbox-entry'),
      icon: hasUnread ? Icons.inbox_rounded : Icons.inbox_outlined,
      iconColor: hasUnread ? badgeColor : muted,
      label: 'Inbox',
      palette: palette,
      brightness: brightness,
      onTap: onTap,
      rowHeight: rowHeight,
      trailing: hasUnread
          ? InboxUnreadPill(
              key: const ValueKey('wide-sidebar-inbox-badge'),
              count: inboxCount,
              color: badgeColor,
            )
          : null,
    );
  }
}

class _WideNodeRow extends StatefulWidget {
  const _WideNodeRow({
    required this.node,
    required this.palette,
    required this.brightness,
    required this.sidebarBg,
    required this.selected,
    required this.hasActiveLeaf,
    required this.showChevron,
    required this.expanded,
    this.attentionState,
    this.blockedCount = 0,
    this.routeLabel,
    this.onToggleExpanded,
    this.onOpenTerminal,
    this.onNewTab,
    super.key,
  });

  final RoomNode node;
  final AppPalette palette;
  final Brightness brightness;
  final Color sidebarBg;

  /// Whether this node hosts the active terminal session.
  final bool selected;

  /// Whether one of this node's leaves is the active tab; the node then stays
  /// grounded (no slab) so only the leaf carries the active pill.
  final bool hasActiveLeaf;
  final bool showChevron;
  final bool expanded;

  /// The node's attention summary: blocked (or, while collapsed, error).
  final AgentState? attentionState;

  /// Blocked leaves under the node; a touch node shows the count beside its
  /// attention dot (even while expanded).
  final int blockedCount;

  /// Live route hint for the active node (`Direct · 8ms`, `Peer relay · 24ms`,
  /// or `Resuming` while the link is down), shown in place of the platform
  /// when the node hosts the active session.
  final String? routeLabel;
  final VoidCallback? onToggleExpanded;
  final VoidCallback? onOpenTerminal;

  /// Touch only: opens the new-tab flow on this online node.
  final VoidCallback? onNewTab;

  /// Touch width of the trailing `+` button.
  static const double touchNewTabSlotWidth = 44;

  /// Node row height; leaves are deliberately slimmer ([_WideLeafRow.height]).
  static const double height = 48;

  /// Width of the trailing disclosure chevron: a small arrow in a 44dp hit
  /// area.
  static const double chevronSlotWidth = 44;

  /// Leading padding before the icon well. The disclosure chevron sits at the
  /// trailing edge, so the leading edge only holds the 24dp icon well.
  static const double leadingInset = 8;

  static const double iconWellSize = 24;

  static const double iconGap = 8;

  @override
  State<_WideNodeRow> createState() => _WideNodeRowState();
}

class _WideNodeRowState extends State<_WideNodeRow> {
  bool _hovered = false;

  @override
  Widget build(BuildContext context) {
    final node = widget.node;
    final online = node.online;
    final interactive = online || node.sleeping;
    final palette = widget.palette;
    final brightness = widget.brightness;
    final isDark = brightness == Brightness.dark;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final emphasized = widget.selected && !widget.hasActiveLeaf;

    final Color bgColor;
    if (emphasized) {
      bgColor = accent.withValues(alpha: isDark ? 0.14 : 0.10);
    } else if (_hovered && interactive) {
      bgColor = foreground.withValues(alpha: 0.05);
    } else {
      bgColor = Colors.transparent;
    }

    final attentionState = widget.attentionState;
    final attentionColor = attentionState == null
        ? null
        : agentStatusColor(attentionState, palette, brightness);
    final blockedCount = widget.blockedCount;
    final radius = BorderRadius.circular(10);

    return MouseRegion(
      cursor: interactive ? SystemMouseCursors.click : SystemMouseCursors.basic,
      onEnter: (_) => setState(() => _hovered = true),
      onExit: (_) => setState(() => _hovered = false),
      child: Opacity(
        opacity: interactive ? 1.0 : 0.52,
        child: Material(
          color: bgColor,
          borderRadius: radius,
          child: SizedBox(
            height: _WideNodeRow.height,
            child: Row(
              children: [
                Expanded(
                  child: InkWell(
                    onTap: widget.onOpenTerminal,
                    borderRadius: radius,
                    child: _buildContent(
                      context,
                      node: node,
                      online: online,
                      bgColor: bgColor,
                      emphasized: emphasized,
                      muted: muted,
                      attentionColor: attentionColor,
                      blockedCount: blockedCount,
                    ),
                  ),
                ),
                if (widget.showChevron)
                  Semantics(
                    button: true,
                    label: widget.expanded
                        ? 'Collapse ${node.name}'
                        : 'Expand ${node.name}',
                    excludeSemantics: true,
                    child: GestureDetector(
                      key: ValueKey('wide-node-toggle-${node.name}'),
                      behavior: HitTestBehavior.opaque,
                      onTap: widget.onToggleExpanded,
                      child: SizedBox(
                        width: _WideNodeRow.chevronSlotWidth,
                        height: _WideNodeRow.height,
                        child: Center(
                          child: Icon(
                            widget.expanded
                                ? Icons.keyboard_arrow_down_rounded
                                : Icons.keyboard_arrow_right_rounded,
                            size: 18,
                            color: muted,
                          ),
                        ),
                      ),
                    ),
                  )
                else
                  // Keep the disclosure slot empty for childless nodes so
                  // the trailing `+` buttons line up across all node rows.
                  SizedBox(
                    width: _WideNodeRow.chevronSlotWidth,
                    height: _WideNodeRow.height,
                  ),
              ],
            ),
          ),
        ),
      ),
    );
  }

  Widget _buildContent(
    BuildContext context, {
    required RoomNode node,
    required bool online,
    required Color bgColor,
    required bool emphasized,
    required Color muted,
    required Color? attentionColor,
    required int blockedCount,
  }) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final isDark = brightness == Brightness.dark;
    final foreground = palette.foregroundFor(brightness);
    final accent = palette.accentFor(brightness);
    return Padding(
      padding: const EdgeInsets.only(left: _WideNodeRow.leadingInset),
      child: Row(
        children: [
          SizedBox.square(
            dimension: _WideNodeRow.iconWellSize,
            child: Stack(
              clipBehavior: Clip.none,
              children: [
                Container(
                  width: _WideNodeRow.iconWellSize,
                  height: _WideNodeRow.iconWellSize,
                  decoration: BoxDecoration(
                    color: widget.selected
                        ? accent.withValues(alpha: isDark ? 0.18 : 0.13)
                        : foreground.withValues(alpha: isDark ? 0.07 : 0.055),
                    borderRadius: BorderRadius.circular(7),
                  ),
                  alignment: Alignment.center,
                  child: Icon(
                    Icons.computer_rounded,
                    size: 15,
                    color: widget.selected
                        ? accent
                        : foreground.withValues(alpha: 0.72),
                  ),
                ),
                Positioned(
                  right: -2,
                  bottom: -2,
                  child: Container(
                    key: ValueKey('wide-node-status-dot-${node.name}'),
                    width: 9,
                    height: 9,
                    decoration: BoxDecoration(
                      shape: BoxShape.circle,
                      color: switch (node.status) {
                        NodeStatus.online => _onlineDotColor,
                        NodeStatus.sleeping => _sleepingDotColor,
                        NodeStatus.offline => palette.mutedForegroundFor(
                          brightness,
                        ),
                      },
                      border: Border.all(color: widget.sidebarBg, width: 1.5),
                    ),
                  ),
                ),
              ],
            ),
          ),
          const SizedBox(width: _WideNodeRow.iconGap),
          Expanded(
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Text(
                  node.name,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    color: emphasized ? accent : foreground,
                    fontSize: 13.5,
                    fontWeight: widget.selected
                        ? FontWeight.w700
                        : FontWeight.w600,
                    letterSpacing: -0.1,
                    height: 1.2,
                  ),
                ),
                const SizedBox(height: 1),
                Text(
                  switch (node.status) {
                    NodeStatus.online =>
                      widget.routeLabel ??
                          (node.platform.isEmpty ? 'online' : node.platform),
                    NodeStatus.sleeping => 'sleeps · wakes on connect',
                    NodeStatus.offline => 'offline',
                  },
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(color: muted, fontSize: 11, height: 1.2),
                ),
              ],
            ),
          ),
          if (attentionColor != null) ...[
            const SizedBox(width: 4),
            Tooltip(
              message: blockedCount > 0
                  ? '$blockedCount ${blockedCount == 1 ? 'agent needs' : 'agents need'} input'
                  : 'Agent needs attention',
              child: blockedCount > 0
                  ? _WideBlockedCountBadge(
                      key: ValueKey('wide-node-attention-${node.name}'),
                      count: blockedCount,
                      color: attentionColor,
                    )
                  : AgentStatusDot(
                      key: ValueKey('wide-node-attention-${node.name}'),
                      color: attentionColor,
                      size: 8,
                    ),
            ),
          ],
          // The `+` sits nearest the disclosure chevron.
          if (widget.onNewTab != null)
            Semantics(
              button: true,
              label: 'New tab on ${node.name}',
              onTap: widget.onNewTab,
              excludeSemantics: true,
              child: IconButton(
                key: ValueKey('wide-node-new-tab-${node.name}'),
                tooltip: 'New tab on ${node.name}',
                onPressed: widget.onNewTab,
                padding: EdgeInsets.zero,
                style: IconButton.styleFrom(
                  minimumSize: const Size.square(
                    _WideNodeRow.touchNewTabSlotWidth,
                  ),
                  fixedSize: const Size.square(
                    _WideNodeRow.touchNewTabSlotWidth,
                  ),
                  tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  shape: RoundedRectangleBorder(
                    borderRadius: BorderRadius.circular(8),
                  ),
                  hoverColor: foreground.withValues(alpha: 0.08),
                ),
                icon: Icon(Icons.add_rounded, size: 18, color: muted),
              ),
            ),
        ],
      ),
    );
  }
}

/// A slim single-line child row under a node: harness (or terminal) icon,
/// label with an inline muted location, relative age and status dot. Leaf
/// pills sit inside the grouped node card with a symmetric [horizontalInset]
/// (no left tree gutter or vertical guide rail), spanning exactly the header
/// hairline's `8..W-8dp` run. Hierarchy comes from the enclosing group card,
/// the inset header hairline, bare 15dp icons right-aligned to the node's 24dp
/// icon well (`17..32dp`), lighter single-line typography aligned on the node
/// title's `40dp` reading spine, and the active pill tint.
///
/// All rows share the same right edge: relative time (tabular, right aligned)
/// aligns at 17dp from the node edge ([horizontalInset] + [plainRightInset]);
/// when present, the status dot sits just left of the time so the time column
/// aligns across active and inactive rows.
///
/// With [onClose] (touch density, live tabs only) every live leaf — active or
/// not — swipes left to close and offers a long-press `Close tab` menu. The
/// active row scrolls itself into view whenever it becomes active or is
/// mounted (the sidebar opening, its node expanding).
class _WideLeafRow extends StatefulWidget {
  const _WideLeafRow({
    required this.nodeName,
    required this.leaf,
    required this.palette,
    required this.brightness,
    required this.active,
    required this.onTap,
    this.onClose,
    super.key,
  });

  final String nodeName;
  final _WideLeaf leaf;
  final AppPalette palette;
  final Brightness brightness;
  final bool active;
  final VoidCallback? onTap;

  /// Closes this live tab; resolves whether it closed (false bounces a swiped
  /// row back). Null for pending, cached and room-only leaves.
  final Future<bool> Function()? onClose;

  /// Gap above and below each leaf pill.
  static const double verticalGap = 1;

  /// Leaf pill height: a >= 44dp tap target with a title line and an
  /// optional muted location line.
  static const double touchHeight = 48;

  /// Left and right inset of a leaf pill inside the expanded node group card:
  /// the same 8dp as the node icon well's leading edge and the header
  /// hairline, so an active pill reads as deliberately inset rather than a
  /// thin misaligned rim along the card edge.
  static const double horizontalInset = _WideNodeRow.leadingInset;

  /// Corner radius of a leaf pill.
  static const double pillRadius = 8;

  /// Leading padding inside a leaf pill before its 15dp icon. Combined with
  /// [horizontalInset] (`8 + 9 = 17dp`), the 15dp icon occupies `17..32dp`,
  /// right-aligned with the node's `8..32dp` icon well and stepped 9dp inward
  /// from its left edge.
  static const double contentInset = 9;

  static const double iconSize = 15;

  /// Gap between the leaf icon and label, matching [_WideNodeRow.iconGap] so
  /// leaf labels align on the node title's `40dp` reading spine without
  /// overhanging to its left.
  static const double iconGap = _WideNodeRow.iconGap;

  /// Inner right padding inside a leaf pill, mirroring [contentInset];
  /// combined with [horizontalInset] (8 + 9 = 17dp), relative time ends 17dp
  /// from the node edge, under the disclosure chevron's glyph.
  static const double plainRightInset = 9;

  /// Minimum width reserved for the relative time, right-aligned.
  static const double timeMinWidth = 24;

  /// Gap between the status dot and the relative time (dot sits to the left of
  /// time so the time column always ends at the same right edge).
  static const double timeStatusGap = 6;

  @override
  State<_WideLeafRow> createState() => _WideLeafRowState();
}

class _WideLeafRowState extends State<_WideLeafRow> {
  bool _hovered = false;

  @override
  void initState() {
    super.initState();
    if (widget.active) {
      _scheduleReveal();
    }
  }

  @override
  void didUpdateWidget(_WideLeafRow oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (widget.active && !oldWidget.active) {
      _scheduleReveal();
    }
  }

  /// Scrolls the leaf (through the node's leaf list and the nodes tree) just
  /// enough to be fully visible; a visible leaf does not move.
  void _scheduleReveal() {
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted || !widget.active) {
        return;
      }
      unawaited(
        Scrollable.ensureVisible(
          context,
          alignmentPolicy: ScrollPositionAlignmentPolicy.keepVisibleAtEnd,
        ),
      );
      unawaited(
        Scrollable.ensureVisible(
          context,
          alignmentPolicy: ScrollPositionAlignmentPolicy.keepVisibleAtStart,
        ),
      );
    });
  }

  /// Long-press fallback for closing a touch leaf without relying on the
  /// swipe gesture alone (also exposed as a semantics custom action).
  Future<void> _showCloseMenu() async {
    final onClose = widget.onClose;
    if (onClose == null) {
      return;
    }
    HapticFeedback.selectionClick();
    var position = const RelativeRect.fromLTRB(0, 0, 0, 0);
    final overlay = Overlay.of(context).context.findRenderObject();
    final box = context.findRenderObject();
    if (overlay is RenderBox && box is RenderBox) {
      final start = box.localToGlobal(Offset.zero, ancestor: overlay);
      final end = box.localToGlobal(
        box.size.bottomRight(Offset.zero),
        ancestor: overlay,
      );
      position = RelativeRect.fromRect(
        Rect.fromPoints(start, end),
        Offset.zero & overlay.size,
      );
    }
    final palette = widget.palette;
    final brightness = widget.brightness;
    final danger = palette.dangerFor(brightness);
    final choice = await showMenu<bool>(
      context: context,
      position: position,
      items: [
        PopupMenuItem<bool>(
          key: ValueKey(
            'wide-leaf-menu-close-${widget.nodeName}-${widget.leaf.tabId}',
          ),
          value: true,
          height: 48,
          child: Row(
            children: [
              Icon(Icons.close_rounded, size: 18, color: danger),
              const SizedBox(width: 10),
              Text(
                'Close tab',
                style: TextStyle(
                  color: danger,
                  fontSize: 14,
                  fontWeight: FontWeight.w600,
                ),
              ),
            ],
          ),
        ),
      ],
    );
    if (!mounted || choice != true) {
      return;
    }
    await onClose();
  }

  @override
  Widget build(BuildContext context) {
    final leaf = widget.leaf;
    final palette = widget.palette;
    final brightness = widget.brightness;
    final isDark = brightness == Brightness.dark;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final danger = palette.dangerFor(brightness);
    final state = leaf.state;
    final onClose = widget.onClose;
    final swipeToClose = onClose != null;

    final urgentColor = state == AgentState.blocked || state == AgentState.error
        ? agentStatusColor(state!, palette, brightness)
        : null;
    final dotColor = state == null
        ? null
        : agentStatusDotColor(state, palette, brightness);
    final enabled = widget.onTap != null;
    final hasTime = leaf.relativeTime.isNotEmpty;

    final bgColor = widget.active
        ? accent.withValues(alpha: isDark ? 0.16 : 0.12)
        : _hovered && enabled
        ? foreground.withValues(alpha: 0.05)
        : Colors.transparent;
    final iconColor = widget.active
        ? accent
        : urgentColor ?? foreground.withValues(alpha: 0.62);
    final labelColor = widget.active
        ? accent
        : foreground.withValues(alpha: 0.88);
    final radius = BorderRadius.circular(_WideLeafRow.pillRadius);
    final keySuffix = '${widget.nodeName}-${leaf.tabId}';

    Widget? statusWidget;
    if (state != null) {
      if (urgentColor != null) {
        final pillLabel = agentStatusPillLabel(leaf.status!);
        statusWidget = Tooltip(
          message: leaf.statusDetail.isEmpty
              ? pillLabel
              : '$pillLabel: ${leaf.statusDetail}',
          child: TunnStatusPill(
            key: ValueKey('wide-leaf-status-$keySuffix'),
            label: state == AgentState.blocked ? 'Blocked' : 'Error',
            color: urgentColor,
            compact: true,
          ),
        );
      } else if (dotColor != null) {
        final progress = leaf.status?.progress;
        final showProgress = state == AgentState.working && progress != null;
        statusWidget = Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            if (showProgress) ...[
              Text(
                '$progress%',
                style: TextStyle(
                  color: muted,
                  fontSize: 11,
                  fontWeight: FontWeight.w500,
                  height: 1.15,
                  fontFeatures: const [FontFeature.tabularFigures()],
                ),
              ),
              const SizedBox(width: 4),
            ],
            Tooltip(
              message: agentStatusPillLabel(leaf.status!),
              child: AgentStatusDot(
                key: ValueKey('wide-leaf-status-$keySuffix'),
                color: dotColor,
                size: 7,
                outlined: agentStatusDotIsRing(state),
              ),
            ),
          ],
        );
      }
    }

    Widget pill = MouseRegion(
      cursor: enabled ? SystemMouseCursors.click : SystemMouseCursors.basic,
      onEnter: (_) => setState(() => _hovered = true),
      onExit: (_) => setState(() => _hovered = false),
      child: Opacity(
        opacity: leaf.pending ? 0.55 : 1,
        child: Material(
          color: bgColor,
          borderRadius: radius,
          child: InkWell(
            onTap: widget.onTap,
            onLongPress: onClose != null
                ? () => unawaited(_showCloseMenu())
                : null,
            borderRadius: radius,
            child: SizedBox(
              height: _WideLeafRow.touchHeight,
              child: Padding(
                padding: const EdgeInsets.only(
                  left: _WideLeafRow.contentInset,
                  right: _WideLeafRow.plainRightInset,
                ),
                child: Row(
                  children: [
                    if (leaf.harness.isNotEmpty)
                      AgentHarnessIcon(
                        harness: leaf.harness,
                        color: iconColor,
                        size: _WideLeafRow.iconSize,
                      )
                    else
                      Icon(
                        Icons.terminal_rounded,
                        size: _WideLeafRow.iconSize,
                        color: iconColor,
                      ),
                    const SizedBox(width: _WideLeafRow.iconGap),
                    Expanded(
                      child: Column(
                        mainAxisSize: MainAxisSize.min,
                        mainAxisAlignment: MainAxisAlignment.center,
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Row(
                            children: [
                              Expanded(
                                child: Text(
                                  leaf.primaryText,
                                  maxLines: 1,
                                  overflow: TextOverflow.ellipsis,
                                  style: TextStyle(
                                    color: labelColor,
                                    fontSize: 13,
                                    fontWeight: widget.active
                                        ? FontWeight.w600
                                        : FontWeight.w500,
                                    letterSpacing: -0.1,
                                    height: 1.2,
                                  ),
                                ),
                              ),
                              if (statusWidget != null) ...[
                                const SizedBox(width: 6),
                                statusWidget,
                              ],
                              if (hasTime) ...[
                                const SizedBox(
                                  width: _WideLeafRow.timeStatusGap,
                                ),
                                ConstrainedBox(
                                  constraints: const BoxConstraints(
                                    minWidth: _WideLeafRow.timeMinWidth,
                                  ),
                                  child: Text(
                                    leaf.relativeTime,
                                    key: ValueKey('wide-leaf-time-$keySuffix'),
                                    textAlign: TextAlign.right,
                                    maxLines: 1,
                                    style: TextStyle(
                                      color: muted,
                                      fontSize: 11,
                                      height: 1.15,
                                      fontFeatures: const [
                                        FontFeature.tabularFigures(),
                                      ],
                                    ),
                                  ),
                                ),
                              ],
                            ],
                          ),
                          if (leaf.secondaryText.isNotEmpty) ...[
                            const SizedBox(height: 1),
                            Text(
                              leaf.secondaryText,
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TextStyle(
                                color: muted,
                                fontSize: 11.5,
                                fontWeight: FontWeight.w400,
                                height: 1.15,
                              ),
                            ),
                          ],
                        ],
                      ),
                    ),
                  ],
                ),
              ),
            ),
          ),
        ),
      ),
    );

    if (swipeToClose) {
      // Clipping at the pill keeps the sliding foreground and Close reveal
      // neatly inside the pill's rounded corners without spilling past the
      // enclosing group card.
      pill = ClipRRect(
        borderRadius: radius,
        child: Dismissible(
          key: ValueKey('wide-leaf-dismiss-$keySuffix'),
          direction: DismissDirection.endToStart,
          dismissThresholds: const {DismissDirection.endToStart: 0.4},
          confirmDismiss: (_) => onClose(),
          background: DecoratedBox(
            decoration: BoxDecoration(
              color: danger.withValues(alpha: isDark ? 0.22 : 0.14),
              borderRadius: radius,
            ),
            child: Padding(
              padding: const EdgeInsets.only(right: 14),
              child: Row(
                mainAxisAlignment: MainAxisAlignment.end,
                children: [
                  Icon(Icons.close_rounded, size: 16, color: danger),
                  const SizedBox(width: 4),
                  Text(
                    'Close',
                    style: TextStyle(
                      color: danger,
                      fontSize: 12.5,
                      fontWeight: FontWeight.w600,
                    ),
                  ),
                ],
              ),
            ),
          ),
          child: pill,
        ),
      );
    }

    // `selected` mirrors the active pill so the highlight is observable to
    // assistive tech (and tests) without reading colors; every closable live
    // row also exposes Close tab as a semantics custom action.
    return Semantics(
      container: true,
      button: true,
      selected: widget.active,
      customSemanticsActions: swipeToClose
          ? {
              const CustomSemanticsAction(label: 'Close tab'): () =>
                  unawaited(onClose()),
            }
          : null,
      child: Padding(
        padding: const EdgeInsets.symmetric(
          horizontal: _WideLeafRow.horizontalInset,
          vertical: _WideLeafRow.verticalGap,
        ),
        child: pill,
      ),
    );
  }
}

/// The touch node's blocked-agent summary: a compact count pill in the blocked
/// status colour, shown even while the node is expanded.
class _WideBlockedCountBadge extends StatelessWidget {
  const _WideBlockedCountBadge({
    required this.count,
    required this.color,
    super.key,
  });

  final int count;
  final Color color;

  @override
  Widget build(BuildContext context) {
    return Container(
      constraints: const BoxConstraints(minWidth: 20),
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 2),
      decoration: BoxDecoration(
        color: color.withValues(alpha: 0.16),
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: color.withValues(alpha: 0.4)),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          AgentStatusDot(color: color, size: 6),
          const SizedBox(width: 4),
          Text(
            '$count',
            style: TextStyle(
              color: color,
              fontSize: 11,
              fontWeight: FontWeight.w700,
              height: 1.2,
              fontFeatures: const [FontFeature.tabularFigures()],
            ),
          ),
        ],
      ),
    );
  }
}

/// The bottom utility dock: the Inbox drawer trigger directly above
/// Appearance, set apart from the nodes tree by a soft tint and a 1px top
/// hairline.
class _WideSidebarFooter extends StatelessWidget {
  const _WideSidebarFooter({
    required this.palette,
    required this.brightness,
    required this.inboxCount,
    required this.hasBlockedAgent,
    required this.onOpenInbox,
    required this.onOpenAppearance,
    this.rowHeight = 40,
  });

  final AppPalette palette;
  final Brightness brightness;
  final int inboxCount;
  final bool hasBlockedAgent;
  final VoidCallback onOpenInbox;
  final VoidCallback onOpenAppearance;
  final double rowHeight;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final isDark = brightness == Brightness.dark;
    return DecoratedBox(
      key: const ValueKey('wide-sidebar-footer-dock'),
      decoration: BoxDecoration(
        color: foreground.withValues(alpha: isDark ? 0.025 : 0.02),
        border: Border(top: BorderSide(color: palette.hairlineFor(brightness))),
      ),
      child: Padding(
        padding: const EdgeInsets.only(top: 6, bottom: 8),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            _WideInboxEntryRow(
              inboxCount: inboxCount,
              hasBlockedAgent: hasBlockedAgent,
              palette: palette,
              brightness: brightness,
              rowHeight: rowHeight,
              onTap: onOpenInbox,
            ),
            const SizedBox(height: 2),
            _WideSidebarListRow(
              rowKey: const ValueKey('wide-sidebar-appearance'),
              icon: Icons.palette_outlined,
              iconColor: palette.mutedForegroundFor(brightness),
              label: 'Appearance',
              palette: palette,
              brightness: brightness,
              rowHeight: rowHeight,
              fontWeight: FontWeight.w500,
              onTap: onOpenAppearance,
            ),
          ],
        ),
      ),
    );
  }
}

/// The 56dp sidebar rail for the iPad workspace (docked with the sidebar
/// collapsed, and portrait overlay behind the slide-over sidebar): keeps the
/// sidebar toggle, Inbox badge, one-tap node tiles (initials + status dot +
/// attention badge), Quick Switcher, Appearance and the light/dark toggle
/// reachable while the terminal gets the rest of the width.
class WideSidebarRail extends StatelessWidget {
  const WideSidebarRail({
    required this.controller,
    required this.palette,
    required this.brightness,
    required this.inboxCount,
    required this.hasBlockedAgent,
    required this.onToggleSidebar,
    required this.onOpenInbox,
    required this.onOpenAppearance,
    this.activeSession,
    this.onOpenQuickSwitch,
    this.onOpenTerminal,
    this.onToggleTheme,
    this.toggleKey = const ValueKey('wide-sidebar-toggle'),
    super.key,
  });

  /// The rail's fixed width.
  static const double width = 56;

  final RoomController controller;
  final AppPalette palette;
  final Brightness brightness;
  final int inboxCount;
  final bool hasBlockedAgent;
  final TerminalSessionController? activeSession;
  final VoidCallback onToggleSidebar;
  final VoidCallback onOpenInbox;
  final VoidCallback onOpenAppearance;
  final VoidCallback? onOpenQuickSwitch;
  final WideOpenTerminalCallback? onOpenTerminal;
  final VoidCallback? onToggleTheme;
  final Key toggleKey;

  bool _isSessionNode(RoomNode node, TerminalSessionController? session) {
    if (session == null || session.lastTabClosed) return false;
    final hostId = session.host.id;
    return hostId == node.name || hostId == roomNodeHostId(node.name);
  }

  @override
  Widget build(BuildContext context) {
    final session = activeSession;
    final listenable = session == null
        ? controller
        : Listenable.merge([controller, session]);
    final sidebarBg = wideSidebarBackground(palette, brightness);
    return Material(
      color: sidebarBg,
      // A 1px trailing hairline separates the rail from the terminal (the
      // surfaces are close in tone, especially in dark mode).
      child: Container(
        key: const ValueKey('wide-rail-divider'),
        width: width,
        decoration: BoxDecoration(
          border: Border(
            right: BorderSide(color: palette.hairlineFor(brightness)),
          ),
        ),
        child: ListenableBuilder(
          listenable: listenable,
          builder: (context, _) {
            final room = controller.room;
            final muted = palette.mutedForegroundFor(brightness);
            final foreground = palette.foregroundFor(brightness);
            final accent = palette.accentFor(brightness);
            final blockedColor =
                agentStatusColor(AgentState.blocked, palette, brightness) ??
                palette.warningFor(brightness);
            final hasUnread = inboxCount > 0;
            final badgeColor = hasBlockedAgent ? blockedColor : accent;
            final orderedNodes = <RoomNode>[
              for (final node in room?.nodes ?? const <RoomNode>[])
                if (node.online) node,
              for (final node in room?.nodes ?? const <RoomNode>[])
                if (!node.online) node,
            ];
            final railButtonStyle = IconButton.styleFrom(
              minimumSize: const Size.square(44),
              fixedSize: const Size.square(44),
              padding: EdgeInsets.zero,
              tapTargetSize: MaterialTapTargetSize.shrinkWrap,
              shape: RoundedRectangleBorder(
                borderRadius: BorderRadius.circular(10),
              ),
              hoverColor: foreground.withValues(alpha: 0.07),
            );
            return SafeArea(
              right: false,
              bottom: false,
              child: Column(
                children: [
                  const SizedBox(height: 6),
                  WideSidebarToggleButton(
                    key: toggleKey,
                    sidebarVisible: false,
                    palette: palette,
                    brightness: brightness,
                    dimension: 44,
                    onPressed: onToggleSidebar,
                  ),
                  const SizedBox(height: 2),
                  IconButton(
                    key: const ValueKey('wide-rail-inbox'),
                    tooltip: 'Inbox',
                    onPressed: onOpenInbox,
                    style: railButtonStyle,
                    icon: Stack(
                      clipBehavior: Clip.none,
                      children: [
                        Icon(
                          hasUnread
                              ? Icons.inbox_rounded
                              : Icons.inbox_outlined,
                          size: 20,
                          color: hasUnread ? badgeColor : muted,
                        ),
                        if (hasUnread)
                          Positioned(
                            right: -10,
                            top: -7,
                            child: InboxUnreadPill(
                              key: const ValueKey('wide-rail-inbox-badge'),
                              count: inboxCount,
                              color: badgeColor,
                            ),
                          ),
                      ],
                    ),
                  ),
                  Padding(
                    padding: const EdgeInsets.symmetric(
                      horizontal: 14,
                      vertical: 8,
                    ),
                    child: Container(
                      height: 1,
                      color: palette.hairlineFor(brightness),
                    ),
                  ),
                  Expanded(
                    child: ListView(
                      padding: const EdgeInsets.symmetric(vertical: 4),
                      children: [
                        for (final node in orderedNodes) ...[
                          // Centered at 44dp so tiles line up with the rail's
                          // icon buttons instead of stretching edge to edge.
                          Center(
                            child: _WideRailNodeTile(
                              node: node,
                              palette: palette,
                              brightness: brightness,
                              railBackground: sidebarBg,
                              selected: _isSessionNode(node, session),
                              session: _isSessionNode(node, session)
                                  ? session
                                  : null,
                              onTap:
                                  (node.online || node.sleeping) &&
                                      onOpenTerminal != null
                                  ? () => onOpenTerminal!(node, null)
                                  : null,
                            ),
                          ),
                          const SizedBox(height: 6),
                        ],
                      ],
                    ),
                  ),
                  if (onOpenQuickSwitch != null)
                    IconButton(
                      key: const ValueKey('wide-rail-quick-switch'),
                      tooltip: 'Switch node or agent',
                      onPressed: onOpenQuickSwitch,
                      style: railButtonStyle,
                      icon: Icon(Icons.search_rounded, size: 20, color: muted),
                    ),
                  IconButton(
                    key: const ValueKey('wide-rail-appearance'),
                    tooltip: 'Appearance',
                    onPressed: onOpenAppearance,
                    style: railButtonStyle,
                    icon: Icon(Icons.palette_outlined, size: 20, color: muted),
                  ),
                  if (onToggleTheme != null)
                    IconButton(
                      key: const ValueKey('wide-rail-theme-toggle'),
                      tooltip: brightness == Brightness.dark
                          ? 'Switch to light theme'
                          : 'Switch to dark theme',
                      onPressed: onToggleTheme,
                      style: railButtonStyle,
                      icon: Icon(
                        brightness == Brightness.dark
                            ? Icons.light_mode_outlined
                            : Icons.dark_mode_outlined,
                        size: 20,
                        color: muted,
                      ),
                    ),
                  const SizedBox(height: 6),
                ],
              ),
            );
          },
        ),
      ),
    );
  }
}

/// Two-letter node initial for the collapsed rail (`workstation-a` → `WO`),
/// ASCII-alphanumeric only so punctuation never becomes a tile label.
String wideRailNodeInitials(String name) {
  final cleaned = name.replaceAll(RegExp(r'[^A-Za-z0-9]'), '');
  if (cleaned.isEmpty) {
    return name.isEmpty ? '?' : name.substring(0, 1).toUpperCase();
  }
  return cleaned.substring(0, cleaned.length >= 2 ? 2 : 1).toUpperCase();
}

class _WideRailNodeTile extends StatelessWidget {
  const _WideRailNodeTile({
    required this.node,
    required this.palette,
    required this.brightness,
    required this.railBackground,
    required this.selected,
    required this.session,
    required this.onTap,
  });

  final RoomNode node;
  final AppPalette palette;
  final Brightness brightness;
  final Color railBackground;
  final bool selected;
  final TerminalSessionController? session;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final isDark = brightness == Brightness.dark;
    final foreground = palette.foregroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    var blocked = 0;
    var errors = 0;
    final statuses = session != null && session!.tabs.isNotEmpty
        ? session!.tabs.map((tab) => tab.status)
        : node.agents.map((agent) => agent.status);
    for (final status in statuses) {
      if (status?.state == AgentState.blocked) blocked++;
      if (status?.state == AgentState.error) errors++;
    }
    final attentionCount = blocked + errors;
    final attentionColor =
        agentStatusColor(
          blocked > 0 ? AgentState.blocked : AgentState.error,
          palette,
          brightness,
        ) ??
        palette.dangerFor(brightness);
    final interactive = onTap != null;
    final radius = BorderRadius.circular(10);
    return Opacity(
      opacity: interactive ? 1 : 0.45,
      child: Tooltip(
        message: node.name,
        child: Semantics(
          button: interactive,
          selected: selected,
          label: attentionCount > 0
              ? '${node.name}, $attentionCount need attention'
              : node.name,
          excludeSemantics: true,
          child: SizedBox(
            width: 44,
            height: 44,
            child: Stack(
              clipBehavior: Clip.none,
              alignment: Alignment.center,
              children: [
                Material(
                  key: ValueKey('wide-rail-node-${node.name}'),
                  color: selected
                      ? accent.withValues(alpha: isDark ? 0.20 : 0.13)
                      : foreground.withValues(alpha: isDark ? 0.06 : 0.045),
                  shape: RoundedRectangleBorder(
                    borderRadius: radius,
                    side: BorderSide(
                      color: selected
                          ? accent.withValues(alpha: 0.38)
                          : Colors.transparent,
                    ),
                  ),
                  child: InkWell(
                    onTap: onTap,
                    borderRadius: radius,
                    child: Center(
                      child: Text(
                        wideRailNodeInitials(node.name),
                        style: TextStyle(
                          color: selected
                              ? accent
                              : foreground.withValues(alpha: 0.78),
                          fontSize: 12,
                          fontWeight: FontWeight.w700,
                          letterSpacing: 0.2,
                          height: 1.1,
                        ),
                      ),
                    ),
                  ),
                ),
                Positioned(
                  right: -1,
                  bottom: -1,
                  child: Container(
                    key: ValueKey('wide-rail-node-status-${node.name}'),
                    width: 9,
                    height: 9,
                    decoration: BoxDecoration(
                      shape: BoxShape.circle,
                      color: switch (node.status) {
                        NodeStatus.online => _onlineDotColor,
                        NodeStatus.sleeping => _sleepingDotColor,
                        NodeStatus.offline => muted,
                      },
                      border: Border.all(color: railBackground, width: 1.5),
                    ),
                  ),
                ),
                if (attentionCount > 0)
                  Positioned(
                    right: -3,
                    top: -3,
                    child: Container(
                      key: ValueKey('wide-rail-node-attention-${node.name}'),
                      constraints: const BoxConstraints(minWidth: 16),
                      height: 16,
                      padding: const EdgeInsets.symmetric(horizontal: 4),
                      alignment: Alignment.center,
                      decoration: BoxDecoration(
                        color: attentionColor,
                        borderRadius: BorderRadius.circular(8),
                        border: Border.all(color: railBackground, width: 1.5),
                      ),
                      child: Text(
                        attentionCount > 9 ? '9+' : '$attentionCount',
                        style: const TextStyle(
                          color: Colors.white,
                          fontSize: 9.5,
                          fontWeight: FontWeight.w700,
                          height: 1.1,
                          fontFeatures: [FontFeature.tabularFigures()],
                        ),
                      ),
                    ),
                  ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

class _WideErrorState extends StatelessWidget {
  const _WideErrorState({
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
        padding: const EdgeInsets.all(20),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.cloud_off_rounded, size: 34, color: colorScheme.error),
            const SizedBox(height: 10),
            Text(
              message,
              textAlign: TextAlign.center,
              style: theme.textTheme.bodySmall,
            ),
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
            const SizedBox(height: 14),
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
