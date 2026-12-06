import 'dart:async';

import 'package:conduit/features/alerts/domain/agent_alert_event.dart';
import 'package:conduit/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:conduit/features/push/domain/push_models.dart';
import 'package:conduit/features/push/presentation/push_controller.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/foundation.dart';

/// Coordinates cross-tab shell navigation, pending terminal tab jumps, and
/// alert banner / push notification tap routing.
class ShellNavigationCoordinator extends ChangeNotifier {
  ShellNavigationCoordinator({
    required RoomController roomController,
    required TerminalWorkspaceController workspaceController,
    required InAppAlertController alertController,
    required bool Function() isActive,
    required bool Function() isUnlocked,
    required bool Function() isTerminalOpen,
    required VoidCallback popToRoot,
    required VoidCallback popToTerminalRoute,
    required Future<void> Function(RoomNode node, {String? initialTabId})
    openTerminal,
    required VoidCallback onTerminalTargetPrepared,
    PushController? pushController,
    Duration tabJumpTimeout = const Duration(seconds: 15),
  }) : _roomController = roomController,
       _workspaceController = workspaceController,
       _alertController = alertController,
       _isActive = isActive,
       _isUnlocked = isUnlocked,
       _isTerminalOpen = isTerminalOpen,
       _popToRoot = popToRoot,
       _popToTerminalRoute = popToTerminalRoute,
       _openTerminal = openTerminal,
       _onTerminalTargetPrepared = onTerminalTargetPrepared,
       _pushController = pushController,
       _tabJumpTimeout = tabJumpTimeout;

  RoomController _roomController;
  TerminalWorkspaceController _workspaceController;
  InAppAlertController _alertController;
  final bool Function() _isActive;
  final bool Function() _isUnlocked;
  final bool Function() _isTerminalOpen;
  final VoidCallback _popToRoot;
  final VoidCallback _popToTerminalRoute;
  final Future<void> Function(RoomNode node, {String? initialTabId})
  _openTerminal;
  final VoidCallback _onTerminalTargetPrepared;
  PushController? _pushController;
  final Duration _tabJumpTimeout;

  int _selectedTab = 0;
  bool _pendingBrowserHubFocus = false;
  bool _preparingTerminalSession = false;
  PushTapPayload? _pendingPushTap;

  TerminalSessionController? _pendingJumpSession;
  VoidCallback? _pendingJumpListener;
  Timer? _pendingJumpTimer;
  bool _disposed = false;

  /// Currently selected bottom-bar tab index (`0` Inbox, `1` Room, `2` Browser).
  int get selectedTab => _selectedTab;

  /// Whether the Browser Hub should focus its address bar on next frame.
  bool get pendingBrowserHubFocus => _pendingBrowserHubFocus;

  /// True while synchronously preparing a terminal session for navigation, so
  /// workspace listeners ignore intermediate state changes.
  bool get isPreparingTerminalSession => _preparingTerminalSession;

  /// Whether a push tap is currently queued waiting for unlock or room load.
  bool get hasPendingPushTap => _pendingPushTap != null;

  void update({
    required RoomController roomController,
    required TerminalWorkspaceController workspaceController,
    required InAppAlertController alertController,
    PushController? pushController,
  }) {
    _roomController = roomController;
    _workspaceController = workspaceController;
    _alertController = alertController;
    _pushController = pushController;
  }

  /// Selects a bottom-bar tab (`0` Inbox, `1` Room, `2` Browser).
  void selectTab(int index) {
    if (_disposed || _selectedTab == index) return;
    _selectedTab = index;
    if (index == 0) {
      _alertController.dismiss();
    }
    notifyListeners();
  }

  /// Clears the pending Browser Hub address-bar focus request once handled.
  void consumeBrowserHubFocus() {
    if (_disposed || !_pendingBrowserHubFocus) return;
    _pendingBrowserHubFocus = false;
    notifyListeners();
  }

  /// Pops to the root shell and switches to the Browser Hub tab, optionally
  /// requesting address-bar focus.
  void exitBrowserToHub({bool focusAddress = false}) {
    if (_disposed) return;
    var changed = false;
    if (focusAddress && !_pendingBrowserHubFocus) {
      _pendingBrowserHubFocus = true;
      changed = true;
    }
    if (_selectedTab != 2) {
      _selectedTab = 2;
      changed = true;
    }
    if (changed) {
      notifyListeners();
    }
    _popToRoot();
  }

  /// Pops any pushed routes and selects the Inbox tab.
  void navigateToInboxTab() {
    if (_disposed) return;
    _popToRoot();
    if (_selectedTab != 0) {
      _selectedTab = 0;
      notifyListeners();
    }
  }

  /// Routes a tap on an in-app alert banner.
  void handleAlertTap(AgentAlertEvent event) {
    _alertController.consumeAll();
    if (_disposed || !_isActive()) return;
    navigateToAgentTarget(nodeName: event.nodeName, tab: event.tab);
  }

  /// Routes a tap on the `+N` overflow chip of an in-app alert banner.
  void handleAlertOverflow() {
    _alertController.consumeAll();
    if (_disposed || !_isActive()) return;
    navigateToInboxTab();
  }

  /// Queues a push notification tap and immediately flushes it if the app is
  /// unlocked and the room is ready.
  void handlePushTap(PushTapPayload payload) {
    if (_disposed) return;
    _pendingPushTap = payload;
    flushPendingPushTap();
  }

  /// Dispatches any queued push notification tap once the shell is active,
  /// unlocked, and the room controller has settled.
  void flushPendingPushTap() {
    final payload = _pendingPushTap;
    if (_disposed || payload == null || !_isActive() || !_isUnlocked()) {
      return;
    }
    final status = _roomController.status;
    if (status == RoomStatus.loading || status == RoomStatus.connecting) {
      return;
    }
    _pendingPushTap = null;
    if (status == RoomStatus.needsSetup) {
      return;
    }
    _alertController.consumeAll();
    if (payload.hasTerminalTarget) {
      navigateToAgentTarget(nodeName: payload.node!, tab: payload.tab!);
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

  /// Navigates to `(nodeName, tab)` when that node is still online in the
  /// room, or falls back to the Inbox when the target is stale or missing.
  /// Shared by the in-app alert banner and push notification taps.
  void navigateToAgentTarget({required String nodeName, required String tab}) {
    if (_disposed) return;
    RoomNode? targetNode;
    final nodes = _roomController.room?.nodes;
    if (nodes != null) {
      for (final node in nodes) {
        if (node.name == nodeName && node.online) {
          targetNode = node;
          break;
        }
      }
    }
    if (targetNode == null) {
      navigateToInboxTab();
      return;
    }
    if (_isTerminalOpen()) {
      _popToTerminalRoute();
      _preparingTerminalSession = true;
      try {
        cancelPendingTabJump(clearExpectedBlocked: true, clearTabSwitch: true);
        prepareTerminalSession(targetNode, initialTabId: tab);
      } finally {
        _preparingTerminalSession = false;
      }
      _onTerminalTargetPrepared();
      return;
    }
    _popToRoot();
    unawaited(_openTerminal(targetNode, initialTabId: tab));
  }

  /// Opens or reuses the terminal session for [node], configuring expected
  /// blocked-tab state and scheduling a tab jump when [initialTabId] is set.
  TerminalSessionController prepareTerminalSession(
    RoomNode node, {
    String? initialTabId,
  }) {
    final session = _workspaceController.open(
      _roomController.hostFor(node),
      snapshotAgents: node.agents,
    );
    final expectBlocked =
        initialTabId != null &&
        initialTabId.isNotEmpty &&
        node.agents.any(
          (agent) => agent.tab == initialTabId && agent.status.isBlocked,
        );
    if (expectBlocked) {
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
      scheduleTabJump(session, initialTabId, title: initialTabTitle);
    } else {
      session.cancelTabSwitch();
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
  }) {
    cancelPendingTabJump(clearTabSwitch: true);
    if (session.isConnected &&
        session.activeTab?.id == tabId &&
        !session.isSwitchingTab) {
      return;
    }
    session.beginTabSwitch(tabId, title: title);
    if (session.isConnected &&
        !session.isUsingSnapshotTabs &&
        session.tabs.any((tab) => tab.id == tabId)) {
      unawaited(session.selectTab(tabId));
      return;
    }
    if (session.isConnected) {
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
      if (session.status == TerminalConnectionStatus.failed ||
          session.status == TerminalConnectionStatus.disconnected) {
        cancelPendingTabJump(clearExpectedBlocked: true, clearTabSwitch: true);
        return;
      }
      if (session.isConnected &&
          !session.isUsingSnapshotTabs &&
          session.tabs.any((tab) => tab.id == tabId)) {
        cancelPendingTabJump();
        if (session.activeTab?.id == tabId) {
          session.cancelTabSwitch();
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
  void handleTerminalClosed() {
    cancelPendingTabJump(clearExpectedBlocked: true, clearTabSwitch: true);
    for (final session in List<TerminalSessionController>.of(
      _workspaceController.sessions,
    )) {
      session.clearExpectedBlockedTab();
      session.cancelTabSwitch();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    cancelPendingTabJump();
    super.dispose();
  }
}
