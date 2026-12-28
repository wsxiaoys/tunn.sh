import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/alerts/domain/agent_alert_event.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

export 'package:tunn_app/features/room/domain/room_info.dart' show RoomSection;

/// Coordinates cross-tab shell navigation, pending terminal tab jumps, and
/// alert banner / push notification tap routing.
class ShellNavigationCoordinator extends ChangeNotifier {
  ShellNavigationCoordinator({
    required this._roomController,
    required this._workspaceController,
    required this._alertController,
    required this._isActive,
    required this._isTerminalOpen,
    required this._popToRoot,
    required this._popToTerminalRoute,
    required this._openTerminal,
    required this._onTerminalTargetPrepared,
    this._onAgentTargetOpened,
    this._onTargetUnavailable,
    this._isInboxSurfaceOpen,
    this._openInboxSurface,
    this._pushController,
    this._latencyTracker,
    this._tabJumpTimeout = const Duration(seconds: 15),
  });

  RoomController _roomController;
  TerminalWorkspaceController _workspaceController;
  InAppAlertController _alertController;
  final bool Function() _isActive;
  final bool Function() _isTerminalOpen;
  final VoidCallback _popToRoot;
  final VoidCallback _popToTerminalRoute;
  final Future<void> Function(
    RoomNode node, {
    String? initialTabId,
    bool expectBlocked,
    String? previewSnippet,
    String? previewTimestamp,
    AgentState? previewAlertState,
  })
  _openTerminal;
  final VoidCallback _onTerminalTargetPrepared;
  final void Function(String nodeName, String tab)? _onAgentTargetOpened;
  final void Function(String nodeName)? _onTargetUnavailable;

  /// Whether the Inbox surface is already open (e.g. the wide/tablet Inbox
  /// right drawer), so [navigateToInboxTab] does not pop or reopen it.
  final bool Function()? _isInboxSurfaceOpen;

  /// Opens the Inbox surface directly on layouts without bottom tabs (e.g.
  /// the wide workspace / tablet shell). Returns true when handled so
  /// [navigateToInboxTab] does not switch the hidden bottom-tab index.
  final bool Function()? _openInboxSurface;
  PushController? _pushController;
  ResumeLatencyTracker? _latencyTracker;
  final Duration _tabJumpTimeout;

  int _selectedTab = 0;
  InboxFilter _inboxFilter = InboxFilter.unread;
  RoomSection _roomSection = RoomSection.nodes;
  bool _pendingBrowserHubFocus = false;
  bool _suppressTerminalCloseRedirect = false;
  bool _preparingTerminalSession = false;
  PushTapPayload? _pendingPushTap;
  ({
    String nodeName,
    String tab,
    String hostId,
    bool expectBlocked,
    String? previewSnippet,
    String? previewTimestamp,
    AgentState? previewAlertState,
  })?
  _speculativePushTarget;

  TerminalSessionController? _pendingJumpSession;
  VoidCallback? _pendingJumpListener;
  Timer? _pendingJumpTimer;
  bool _disposed = false;

  /// Currently selected bottom-bar tab index (`0` Inbox, `1` Room).
  int get selectedTab => _selectedTab;

  /// Transient Inbox filter tab (always resets to [InboxFilter.unread] on
  /// shell navigation).
  InboxFilter get inboxFilter => _inboxFilter;

  /// Active section inside the Room tab (`Nodes`, `Agents`, or `Web`).
  RoomSection get roomSection => _roomSection;

  /// Whether the inline Room Web address bar should focus on the next frame.
  bool get pendingBrowserHubFocus => _pendingBrowserHubFocus;

  /// True while synchronously preparing a terminal session for navigation, so
  /// workspace listeners ignore intermediate state changes.
  bool get isPreparingTerminalSession => _preparingTerminalSession;

  /// Whether a push tap is currently queued waiting for room load.
  bool get hasPendingPushTap => _pendingPushTap != null;

  void update({
    required RoomController roomController,
    required TerminalWorkspaceController workspaceController,
    required InAppAlertController alertController,
    PushController? pushController,
    ResumeLatencyTracker? latencyTracker,
  }) {
    _roomController = roomController;
    _workspaceController = workspaceController;
    _alertController = alertController;
    _pushController = pushController;
    _latencyTracker = latencyTracker;
  }

  /// Updates the transient Inbox filter (`Unread` vs `All`).
  void setInboxFilter(InboxFilter filter) {
    if (_disposed || _inboxFilter == filter) return;
    _inboxFilter = filter;
    notifyListeners();
  }

  /// Resets the transient Inbox filter back to [InboxFilter.unread].
  void resetInboxFilter() => setInboxFilter(InboxFilter.unread);

  /// Updates the active section inside the Room tab (`Nodes`, `Agents`, or
  /// `Web`).
  void setRoomSection(RoomSection section) {
    if (_disposed || _roomSection == section) return;
    _roomSection = section;
    if (section != RoomSection.web) {
      _pendingBrowserHubFocus = false;
    }
    notifyListeners();
  }

  /// Resets the Room tab section back to [RoomSection.nodes].
  void resetRoomSection() => setRoomSection(RoomSection.nodes);

  /// Switches to the Room tab, resets the transient Inbox filter to
  /// [InboxFilter.unread], and optionally selects [section]. Notifies once
  /// when any state changed.
  void navigateToRoom({RoomSection? section}) {
    if (_disposed) return;
    var changed = false;
    if (_selectedTab != 1) {
      _selectedTab = 1;
      changed = true;
    }
    if (_inboxFilter != InboxFilter.unread) {
      _inboxFilter = InboxFilter.unread;
      changed = true;
    }
    if (section != null && _roomSection != section) {
      _roomSection = section;
      if (section != RoomSection.web && _pendingBrowserHubFocus) {
        _pendingBrowserHubFocus = false;
      }
      changed = true;
    }
    if (changed) {
      notifyListeners();
    }
  }

  /// Suppresses the automatic empty-Inbox -> Room redirect for the next
  /// [handleTerminalClosed] call (used by explicit navigation exits such as
  /// deep links, alert overflow, pairing switch, or disconnect).
  void suppressTerminalCloseRedirect() {
    if (_disposed || !_isTerminalOpen()) return;
    _suppressTerminalCloseRedirect = true;
  }

  /// Returns whether a normal terminal pop would redirect from an empty
  /// `Inbox (Unread)` view to the `Room` tab.
  bool willRedirectTerminalCloseToRoom({required int inboxUnreadCount}) {
    final room = _roomController.room;
    return _selectedTab == 0 &&
        _inboxFilter == InboxFilter.unread &&
        _roomController.status != RoomStatus.needsSetup &&
        room != null &&
        inboxUnreadCount == 0;
  }

  /// Returns the human-readable destination label (`'Inbox'` or `'Room'`) for
  /// the Terminal header back button.
  String terminalBackDestinationLabel({required int inboxUnreadCount}) {
    if (_selectedTab == 1 ||
        willRedirectTerminalCloseToRoom(inboxUnreadCount: inboxUnreadCount)) {
      return 'Room';
    }
    return 'Inbox';
  }

  /// Selects a bottom-bar tab (`0` Inbox, `1` Room).
  void selectTab(int index) {
    if (_disposed) return;
    final clamped = index.clamp(0, 1);
    if (_selectedTab == clamped) {
      if (clamped == 0 && _inboxFilter != InboxFilter.unread) {
        _inboxFilter = InboxFilter.unread;
        notifyListeners();
      }
      return;
    }
    _selectedTab = clamped;
    _inboxFilter = InboxFilter.unread;
    if (clamped == 0) {
      _pendingBrowserHubFocus = false;
      _alertController.dismiss();
    }
    notifyListeners();
  }

  /// Clears the pending inline Room Web address-bar focus request once handled.
  void consumeBrowserHubFocus() {
    if (_disposed || !_pendingBrowserHubFocus) return;
    _pendingBrowserHubFocus = false;
    notifyListeners();
  }

  /// Pops to the root shell on the Room tab's `Web` section, optionally
  /// requesting the inline Web address bar to focus on the next frame.
  void exitBrowserToHub({bool focusAddress = false}) {
    if (_disposed) return;
    _speculativePushTarget = null;
    suppressTerminalCloseRedirect();
    var changed = false;
    if (_selectedTab != 1) {
      _selectedTab = 1;
      changed = true;
    }
    if (_roomSection != RoomSection.web) {
      _roomSection = RoomSection.web;
      changed = true;
    }
    if (focusAddress && !_pendingBrowserHubFocus) {
      _pendingBrowserHubFocus = true;
      changed = true;
    }
    if (_inboxFilter != InboxFilter.unread) {
      _inboxFilter = InboxFilter.unread;
      changed = true;
    }
    if (changed) {
      notifyListeners();
    }
    _popToRoot();
  }

  /// Pops any pushed routes and opens the Inbox surface: the Inbox tab on
  /// compact layouts, or the right-hand Inbox drawer on wide layouts.
  void navigateToInboxTab() {
    if (_disposed) return;
    _speculativePushTarget = null;
    suppressTerminalCloseRedirect();
    final surfaceAlreadyOpen = _isInboxSurfaceOpen?.call() ?? false;
    if (!surfaceAlreadyOpen) {
      _popToRoot();
    }
    final openedSurface =
        surfaceAlreadyOpen || (_openInboxSurface?.call() ?? false);
    var changed = false;
    if (!openedSurface && _selectedTab != 0) {
      _selectedTab = 0;
      changed = true;
    }
    if (_inboxFilter != InboxFilter.unread) {
      _inboxFilter = InboxFilter.unread;
      changed = true;
    }
    if (_pendingBrowserHubFocus) {
      _pendingBrowserHubFocus = false;
      changed = true;
    }
    if (changed) {
      notifyListeners();
    }
  }

  /// Routes a tap on an in-app alert banner.
  void handleAlertTap(AgentAlertEvent event) {
    _alertController.consumeAll();
    if (_disposed || !_isActive()) return;
    navigateToAgentTarget(
      nodeName: event.nodeName,
      tab: event.tab,
      expectBlocked: event.status.isBlocked,
    );
  }

  /// Routes a tap on the `+N` overflow chip of an in-app alert banner.
  void handleAlertOverflow() {
    _alertController.consumeAll();
    if (_disposed || !_isActive()) return;
    navigateToInboxTab();
  }

  /// Queues a push notification tap and immediately flushes it if the shell is
  /// active and the room is ready (or speculatively dialable from a pinned
  /// cached room).
  void handlePushTap(PushTapPayload payload) {
    if (_disposed) return;
    _latencyTracker?.ensurePushTap(
      node: payload.node,
      tab: payload.tab,
      state: payload.state,
    );
    _pendingPushTap = payload;
    flushPendingPushTap();
  }

  /// Dispatches any queued push notification tap once the shell is active
  /// and the room controller has settled (or speculatively dials
  /// during cold-start `RoomStatus.connecting` when the cached room pins the
  /// target node's host key). Also reconciles any in-flight speculative cold-
  /// start dial once the live room settles.
  void flushPendingPushTap() {
    if (_disposed) {
      return;
    }
    final status = _roomController.status;
    if (status != RoomStatus.loading && status != RoomStatus.connecting) {
      _reconcileSpeculativePushTarget();
    }
    final payload = _pendingPushTap;
    if (payload == null || !_isActive()) {
      return;
    }
    if (status == RoomStatus.loading) {
      return;
    }
    if (status == RoomStatus.connecting) {
      _trySpeculativeColdStartPush(payload);
      return;
    }
    _pendingPushTap = null;
    if (status == RoomStatus.needsSetup) {
      return;
    }
    _alertController.consumeAll();
    if (payload.hasTerminalTarget) {
      navigateToAgentTarget(
        nodeName: payload.node!,
        tab: payload.tab!,
        expectBlocked: payload.state == 'blocked',
        previewSnippet: payload.snippet,
        previewTimestamp: payload.since,
        previewAlertState: AgentState.fromWire(payload.state),
      );
      final push = _pushController;
      if (push != null) {
        unawaited(
          push.clearDeliveredNotifications(
            node: payload.node,
            tab: payload.tab,
          ),
        );
      }
    } else {
      navigateToInboxTab();
      final push = _pushController;
      if (push != null) {
        unawaited(push.clearDeliveredNotifications());
      }
    }
  }

  void _trySpeculativeColdStartPush(PushTapPayload payload) {
    if (!payload.hasTerminalTarget ||
        _roomController.identity == null ||
        !_roomController.relay.isValid) {
      return;
    }
    RoomNode? cachedNode;
    final nodes = _roomController.room?.nodes;
    if (nodes != null) {
      for (final node in nodes) {
        if (node.name == payload.node &&
            (node.online || node.sleeping) &&
            node.hostKey.isNotEmpty) {
          cachedNode = node;
          break;
        }
      }
    }
    if (cachedNode == null) {
      return;
    }
    _pendingPushTap = null;
    final expectBlocked = payload.state == 'blocked';
    final previewAlertState = AgentState.fromWire(payload.state);
    _speculativePushTarget = (
      nodeName: cachedNode.name,
      tab: payload.tab!,
      hostId: roomNodeHostId(cachedNode.name),
      expectBlocked: expectBlocked,
      previewSnippet: payload.snippet,
      previewTimestamp: payload.since,
      previewAlertState: previewAlertState,
    );
    _latencyTracker?.markColdStartSpeculative(
      node: cachedNode.name,
      tab: payload.tab!,
    );
    _alertController.consumeAll();
    navigateToAgentTarget(
      nodeName: cachedNode.name,
      tab: payload.tab!,
      expectBlocked: expectBlocked,
      previewSnippet: payload.snippet,
      previewTimestamp: payload.since,
      previewAlertState: previewAlertState,
    );
    final push = _pushController;
    if (push != null) {
      unawaited(
        push.clearDeliveredNotifications(node: payload.node, tab: payload.tab),
      );
    }
  }

  void _reconcileSpeculativePushTarget() {
    final target = _speculativePushTarget;
    if (target == null) {
      return;
    }
    _speculativePushTarget = null;
    if (!_isActive()) {
      return;
    }
    final status = _roomController.status;
    if (status == RoomStatus.needsSetup) {
      for (final session in List<TerminalSessionController>.of(
        _workspaceController.sessions,
      )) {
        if (session.host.id == target.hostId) {
          unawaited(_workspaceController.close(session));
          break;
        }
      }
      suppressTerminalCloseRedirect();
      _popToRoot();
      return;
    }
    if (status != RoomStatus.ready) {
      return;
    }
    RoomNode? liveNode;
    final nodes = _roomController.room?.nodes;
    if (nodes != null) {
      for (final node in nodes) {
        if (node.name == target.nodeName && (node.online || node.sleeping)) {
          liveNode = node;
          break;
        }
      }
    }
    TerminalSessionController? speculativeSession;
    for (final session in _workspaceController.sessions) {
      if (session.host.id == target.hostId) {
        speculativeSession = session;
        break;
      }
    }
    if (liveNode != null) {
      if (speculativeSession != null &&
          !speculativeSession.isConnected &&
          liveNode.hostKey.isNotEmpty &&
          speculativeSession.host.hostKey != liveNode.hostKey) {
        final wasViewing =
            identical(_workspaceController.activeSession, speculativeSession) &&
            _isTerminalOpen();
        if (wasViewing) {
          final replacementNode = liveNode;
          runPreparingTerminal(() {
            cancelPendingTabJump(
              clearExpectedBlocked: true,
              clearTabSwitch: true,
            );
            unawaited(_workspaceController.close(speculativeSession!));
            prepareTerminalSession(
              replacementNode,
              initialTabId: target.tab,
              expectBlocked: target.expectBlocked,
              previewSnippet: target.previewSnippet,
              previewTimestamp: target.previewTimestamp,
              previewAlertState: target.previewAlertState,
            );
          });
          _onTerminalTargetPrepared();
        } else {
          unawaited(_workspaceController.close(speculativeSession));
        }
      }
      return;
    }
    if (speculativeSession != null && speculativeSession.isConnected) {
      return;
    }
    final shouldReturnToInbox =
        speculativeSession != null &&
        identical(_workspaceController.activeSession, speculativeSession) &&
        _isTerminalOpen();
    if (speculativeSession != null) {
      unawaited(_workspaceController.close(speculativeSession));
    }
    if (shouldReturnToInbox) {
      navigateToInboxTab();
      _onTargetUnavailable?.call(target.nodeName);
    }
  }

  /// Navigates to `(nodeName, tab)` when that node is online or sleeping
  /// (wakeable) in the room, or falls back to the Inbox when the target is
  /// offline or missing. Shared by the in-app alert banner, push notification
  /// taps, and the next-blocked pill.
  void navigateToAgentTarget({
    required String nodeName,
    required String tab,
    bool expectBlocked = false,
    String? previewSnippet,
    String? previewTimestamp,
    AgentState? previewAlertState,
  }) {
    if (_disposed) return;
    if (_speculativePushTarget != null &&
        _speculativePushTarget!.nodeName != nodeName) {
      _speculativePushTarget = null;
    }
    RoomNode? targetNode;
    final nodes = _roomController.room?.nodes;
    if (nodes != null) {
      for (final node in nodes) {
        if (node.name == nodeName && (node.online || node.sleeping)) {
          targetNode = node;
          break;
        }
      }
    }
    if (targetNode == null) {
      navigateToInboxTab();
      _onTargetUnavailable?.call(nodeName);
      return;
    }
    _onAgentTargetOpened?.call(nodeName, tab);
    if (_isTerminalOpen()) {
      _popToTerminalRoute();
      _preparingTerminalSession = true;
      try {
        cancelPendingTabJump(clearExpectedBlocked: true, clearTabSwitch: true);
        prepareTerminalSession(
          targetNode,
          initialTabId: tab,
          expectBlocked: expectBlocked,
          previewSnippet: previewSnippet,
          previewTimestamp: previewTimestamp,
          previewAlertState: previewAlertState,
        );
      } finally {
        _preparingTerminalSession = false;
      }
      _onTerminalTargetPrepared();
      return;
    }
    _popToRoot();
    unawaited(
      _openTerminal(
        targetNode,
        initialTabId: tab,
        expectBlocked: expectBlocked,
        previewSnippet: previewSnippet,
        previewTimestamp: previewTimestamp,
        previewAlertState: previewAlertState,
      ),
    );
  }

  /// Opens or reuses the terminal session for [node], configuring expected
  /// blocked-tab state and scheduling a tab jump when [initialTabId] is set.
  TerminalSessionController prepareTerminalSession(
    RoomNode node, {
    String? initialTabId,
    bool expectBlocked = false,
    String? previewSnippet,
    String? previewTimestamp,
    AgentState? previewAlertState,
  }) {
    _suppressTerminalCloseRedirect = false;
    final session = _workspaceController.open(
      _roomController.hostFor(node),
      snapshotAgents: node.agents,
    );
    final shouldExpectBlocked =
        initialTabId != null &&
        initialTabId.isNotEmpty &&
        (expectBlocked ||
            node.agents.any(
              (agent) => agent.tab == initialTabId && agent.status.isBlocked,
            ));
    if (shouldExpectBlocked) {
      session.expectBlockedTab(initialTabId);
    } else {
      session.clearExpectedBlockedTab();
    }
    if (initialTabId != null && initialTabId.isNotEmpty) {
      String? initialTabTitle;
      for (final agent in node.agents) {
        if (agent.tab == initialTabId && agent.title.isNotEmpty) {
          initialTabTitle = agent.title;
          break;
        }
      }
      scheduleTabJump(
        session,
        initialTabId,
        title: initialTabTitle,
        previewSnippet: previewSnippet,
        previewTimestamp: previewTimestamp,
        previewAlertState: previewAlertState,
      );
    } else {
      session.cancelTabSwitch();
    }
    session.requestSnapToBottom();
    // If reusing an already-opened session that is dead/disconnected/failed
    // (e.g. while TerminalPage is already mounted on this session), kick off a
    // silent reconnect immediately. Leave brand-new idle sessions to
    // TerminalSurface so connect() runs with laid-out viewport dimensions.
    if (session.status != TerminalConnectionStatus.idle &&
        session.status != TerminalConnectionStatus.connecting &&
        !session.isReconnecting &&
        (!session.isConnected || !session.isSessionAlive)) {
      unawaited(session.handleAppResumed());
    } else if (session.isConnected &&
        session.isSessionAlive &&
        (session.tunnelRoute?.linkDown ?? false)) {
      session.probeLink();
    }
    return session;
  }

  /// Runs [action] with [isPreparingTerminalSession] set to true.
  T runPreparingTerminal<T>(T Function() action) {
    _preparingTerminalSession = true;
    try {
      return action();
    } finally {
      _preparingTerminalSession = false;
    }
  }

  /// Schedules switching [session] to [tabId], waiting for connection / tab
  /// list hydration up to [_tabJumpTimeout] if needed.
  void scheduleTabJump(
    TerminalSessionController session,
    String tabId, {
    String? title,
    String? previewSnippet,
    String? previewTimestamp,
    AgentState? previewAlertState,
  }) {
    cancelPendingTabJump(clearTabSwitch: true);
    final liveConnected = session.isConnected && session.isSessionAlive;
    if (liveConnected &&
        session.activeTab?.id == tabId &&
        !session.isSwitchingTab) {
      _latencyTracker?.markTabSwitchReady(
        host: session.host.name,
        tab: tabId,
        reason: 'already_active',
        switchMs: 0,
      );
      return;
    }
    session.beginTabSwitch(
      tabId,
      title: title,
      previewSnippet: previewSnippet,
      previewTimestamp: previewTimestamp,
      previewAlertState: previewAlertState,
    );
    if (liveConnected && session.hasCtrl) {
      unawaited(session.selectTab(tabId, silentFailure: true));
      return;
    }
    if (liveConnected) {
      session.refreshState();
    }
    void startJumpTimeoutIfConnected() {
      if (_pendingJumpTimer != null || !session.isConnected) {
        return;
      }
      _pendingJumpTimer = Timer(
        _tabJumpTimeout,
        () => cancelPendingTabJump(
          clearExpectedBlocked: true,
          clearTabSwitch: true,
        ),
      );
    }

    void onSessionChanged() {
      if ((session.status == TerminalConnectionStatus.failed ||
              session.status == TerminalConnectionStatus.disconnected) &&
          !session.isReconnecting) {
        cancelPendingTabJump(clearExpectedBlocked: true, clearTabSwitch: true);
        return;
      }
      if (session.isConnected &&
          !session.isUsingSnapshotTabs &&
          session.tabs.any((tab) => tab.id == tabId)) {
        cancelPendingTabJump();
        if (session.activeTab?.id == tabId) {
          if (!session.isAwaitingSwitchRedraw) {
            session.cancelTabSwitch();
            _latencyTracker?.markTabSwitchReady(
              host: session.host.name,
              tab: tabId,
              reason: 'already_active',
              switchMs: 0,
            );
          }
        } else {
          unawaited(session.selectTab(tabId));
        }
      } else if (session.isConnected &&
          session.isCtrlDegraded &&
          session.isUsingSnapshotTabs) {
        cancelPendingTabJump();
        unawaited(session.selectTab(tabId));
      } else {
        startJumpTimeoutIfConnected();
      }
    }

    _pendingJumpSession = session;
    _pendingJumpListener = onSessionChanged;
    session.addListener(onSessionChanged);
    startJumpTimeoutIfConnected();
  }

  /// Cancels any in-flight pending tab jump and cleans up its listener/timer.
  void cancelPendingTabJump({
    bool clearExpectedBlocked = false,
    bool clearTabSwitch = false,
  }) {
    _pendingJumpTimer?.cancel();
    _pendingJumpTimer = null;
    final session = _pendingJumpSession;
    final listener = _pendingJumpListener;
    _pendingJumpSession = null;
    _pendingJumpListener = null;
    if (session != null && _workspaceController.sessions.contains(session)) {
      if (listener != null) {
        session.removeListener(listener);
      }
      if (clearExpectedBlocked) {
        session.clearExpectedBlockedTab();
      }
      if (clearTabSwitch) {
        session.cancelTabSwitch();
      }
    }
  }

  /// Cleans up pending tab-jump and switching state after the terminal route
  /// is popped.
  ///
  /// When [inboxUnreadCount] is provided and the close was a normal pop (not
  /// triggered by an explicit navigation exit), an empty `Inbox (Unread)` view
  /// redirects to `Room` (`RoomSection.agents` if any agents exist, otherwise
  /// `RoomSection.nodes`).
  void handleTerminalClosed({int? inboxUnreadCount}) {
    final suppressed = _suppressTerminalCloseRedirect;
    _suppressTerminalCloseRedirect = false;
    _speculativePushTarget = null;
    cancelPendingTabJump(clearExpectedBlocked: true, clearTabSwitch: true);
    for (final session in List<TerminalSessionController>.of(
      _workspaceController.sessions,
    )) {
      session.clearExpectedBlockedTab();
      session.cancelTabSwitch();
    }
    if (_disposed || suppressed || inboxUnreadCount == null) {
      return;
    }
    if (willRedirectTerminalCloseToRoom(inboxUnreadCount: inboxUnreadCount)) {
      final room = _roomController.room!;
      final hasAgents = room.nodes.any((node) => node.agents.isNotEmpty);
      navigateToRoom(
        section: hasAgents ? RoomSection.agents : RoomSection.nodes,
      );
    }
  }

  @override
  void dispose() {
    _disposed = true;
    cancelPendingTabJump();
    super.dispose();
  }
}
