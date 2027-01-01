import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/app/app_dependencies.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/app/app_route_state.dart';
import 'package:tunn_app/app/dial_recorder_feedback.dart';
import 'package:tunn_app/app/floating_browser_coordinator.dart';
import 'package:tunn_app/app/inbox_coordinator.dart';
import 'package:tunn_app/app/room_watch_coordinator.dart';
import 'package:tunn_app/app/share_to_agent_coordinator.dart';
import 'package:tunn_app/app/shell_bottom_nav_bar.dart';
import 'package:tunn_app/app/shell_navigation_coordinator.dart';
import 'package:tunn_app/app/terminal_agent_web_host.dart';
import 'package:tunn_app/core/demo_mode.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/theme_sheet.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_banner.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/web_hub_page.dart';
import 'package:tunn_app/features/browser/presentation/widgets/network_sheet.dart';
import 'package:tunn_app/features/demo/presentation/demo_terminal_page.dart';
import 'package:tunn_app/features/feedback/presentation/feedback_screenshot_host.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/live_activity_section.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/dial_recorder.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/agent_widgets.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_page.dart';
import 'package:tunn_app/features/room/presentation/inbox_page.dart';
import 'package:tunn_app/features/room/presentation/network_diagnostics_page.dart';
import 'package:tunn_app/features/room/presentation/onboarding_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_info_page.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_float_route.dart';

export 'package:tunn_app/app/app_dependencies.dart';
export 'package:tunn_app/app/app_route_state.dart';

part 'app_shell_alerts.dart';
part 'app_shell_inbox.dart';
part 'app_shell_lifecycle.dart';
part 'app_shell_pages.dart';
part 'app_shell_routes.dart';

/// Builds the live per-node [RoomAgent] map from open connected terminal
/// sessions backed by a live multiplexer control channel (`tunn.ctrl:0`).
///
/// Every qualifying session produces an entry in the returned map—even when its
/// agent list is empty (e.g. after closing the last tab)—so
/// [RoomController.applyLiveNodeAgents] can clear stale relay-reported agents
/// for that node immediately.
Map<String, List<RoomAgent>> buildLiveNodeAgentsMap(
  Iterable<TerminalSessionController> sessions,
) {
  final result = <String, List<RoomAgent>>{};
  for (final session in sessions) {
    if (!session.isConnected ||
        session.isUsingSnapshotTabs ||
        !session.hasMuxer) {
      continue;
    }
    final nodeName = session.host.name;
    if (nodeName.isEmpty) continue;
    final agents = <RoomAgent>[
      for (final tab in session.tabs)
        if (tab.status != null &&
            !TerminalSessionController.isPendingTabId(tab.id))
          RoomAgent(
            tab: tab.id,
            status: tab.status!,
            title: tab.title,
            app: tab.app,
            workspace: tab.workspace,
            workspaceLabel: tab.workspaceLabel,
            cwd: tab.cwd,
            cwdLabel: tab.cwdLabel,
            since: tab.status!.since,
          ),
    ];
    result[nodeName] = List<RoomAgent>.unmodifiable(agents);
  }
  return result;
}

/// The top-level app shell. It composes onboarding vs. the room tabs (Inbox,
/// Room), pushes the Terminal, Browser, Room Info, and Demo routes, mounts the
/// floating in-app alert overlay, and wires the single-responsibility shell
/// coordinators against a single non-null [AppDependencies] container.
class AppShell extends StatefulWidget {
  const AppShell({required this.deps, super.key});

  final AppDependencies deps;

  @override
  State<AppShell> createState() => _AppShellState();
}

class _AppShellState extends State<AppShell> {
  final AppRouteState _routeState = AppRouteState();

  RoomController get _roomController => widget.deps.roomController;
  TerminalWorkspaceController get _workspaceController =>
      widget.deps.workspaceController;
  ThemeController get _themeController => widget.deps.themeController;
  SftpRepository get _sftpRepository => widget.deps.sftpRepository;
  InAppAlertController get _alertController => widget.deps.alertController;
  ComposeDraftStore get _composeDraftStore => widget.deps.composeDraftStore;
  DebugLogStore get _debugLogStore => widget.deps.debugLogStore;
  BrowserWorkspaceController get _browserWorkspace =>
      widget.deps.browserWorkspace;
  AppResumeCoordinator get _resumeCoordinator => widget.deps.resumeCoordinator;
  RoomManagementController? get _managementController =>
      widget.deps.roomManagementController;

  late RoomStatus _lastRoomStatus;
  String? _lastRoomName;
  late int _lastLiveSnapshotVersion;
  Map<String, List<RoomAgent>> _lastLiveNodeAgentsMap = const {};

  late final RoomWatchCoordinator _watchCoordinator;
  late final InboxCoordinator _inboxCoordinator;
  late final ShellNavigationCoordinator _navigationCoordinator;
  late final ShareToAgentCoordinator _shareCoordinator;
  late final FloatingBrowserCoordinator _floatingBrowserCoordinator;
  final ValueNotifier<List<BlockedAgentTarget>> _blockedTargets =
      ValueNotifier<List<BlockedAgentTarget>>(const <BlockedAgentTarget>[]);
  final ValueNotifier<String> _terminalBackTooltip = ValueNotifier<String>(
    'Room',
  );

  Set<String> _pinnedNodes = const <String>{};
  String? _pinnedNodesRoom;
  OverlayEntry? _alertOverlayEntry;
  String? _pendingPairingDeepLink;
  NetworkDiagnosticDeepLink? _pendingDiagnosticDeepLink;
  final GlobalKey<FeedbackScreenshotHostState> _feedbackHostKey =
      GlobalKey<FeedbackScreenshotHostState>();
  final GlobalKey _roomPageKey = GlobalKey(debugLabel: 'shell-room-page');
  final GlobalKey _webHubPageKey = GlobalKey(debugLabel: 'shell-web-hub-page');

  @override
  void initState() {
    super.initState();
    _lastRoomStatus = _roomController.status;
    _lastRoomName = _roomController.room?.room;
    _lastLiveSnapshotVersion = _roomController.liveSnapshotVersion;

    _resumeCoordinator
      ..startObservingLifecycle()
      ..attachShell(
        onBackground: _handleAppBackground,
        onResumedAfterReset: _handleAppResumedAfterReset,
        onForegroundNetworkReset: _handleForegroundNetworkReset,
        isTerminalVisible: _isTerminalVisible,
      );

    _watchCoordinator = RoomWatchCoordinator(
      roomController: _roomController,
      canWatch: () =>
          _resumeCoordinator.isForeground &&
          !_routeState.isPageOpen(AppShellPage.demo),
      source: widget.deps.roomWatch,
      relayHostKey: widget.deps.relayHostKey,
    );

    _inboxCoordinator = InboxCoordinator(
      roomController: _roomController,
      workspaceController: _workspaceController,
      isTerminalActivelyViewed: () =>
          _resumeCoordinator.isForeground && _routeState.isTerminalTopmost,
      repository: widget.deps.inboxRepository,
      pushController: widget.deps.pushController,
      clock: widget.deps.clock,
    );

    _navigationCoordinator = ShellNavigationCoordinator(
      roomController: _roomController,
      workspaceController: _workspaceController,
      alertController: _alertController,
      pushController: widget.deps.pushController,
      latencyTracker: widget.deps.latencyTracker,
      inboxVisible: _themeController.showInboxTab,
      isActive: () => mounted,
      isTerminalOpen: () => _routeState.isTerminalRouteActive,
      popToRoot: () {
        if (!mounted) return;
        Navigator.of(context).popUntil((route) => route.isFirst);
      },
      popToTerminalRoute: () {
        final route = _routeState.routeFor(AppShellPage.terminal);
        if (!mounted || route == null) return;
        Navigator.of(context).popUntil(
          (candidate) => identical(candidate, route) || candidate.isFirst,
        );
      },
      openTerminal: _openTerminal,
      onTerminalTargetPrepared: () {
        _syncLiveNodeAgents();
        _dismissWatchedTargetAlert();
        _inboxCoordinator.maybeAutoReadViewedTab();
        _syncBlockedTargets();
      },
      onAgentTargetOpened: (nodeName, tab) {
        _inboxCoordinator.markTabRead(nodeName: nodeName, tab: tab);
      },
      onTargetUnavailable: (nodeName) {
        if (!mounted) return;
        final messenger = ScaffoldMessenger.maybeOf(context);
        if (messenger == null) return;
        messenger
          ..hideCurrentSnackBar()
          ..showSnackBar(
            SnackBar(
              content: Text('$nodeName is offline'),
              duration: const Duration(seconds: 2),
            ),
          );
      },
    );

    _shareCoordinator = ShareToAgentCoordinator(
      shareHandoffService: widget.deps.shareHandoffService,
      roomController: _roomController,
      workspaceController: _workspaceController,
      sftpRepository: _sftpRepository,
      themeController: _themeController,
      contextProvider: () => mounted ? context : null,
      openTerminalForNode: _openTerminalForShare,
      clock: widget.deps.clock,
    );

    unawaited(_managementController?.restore());

    _browserWorkspace.syncRoom();
    _syncTerminalSnapshots();
    _attachWorkspaceTabCloseHooks(_workspaceController);
    _workspaceController.setTerminalVisibility(_isTerminalVisible);
    unawaited(_browserWorkspace.loadPersisted());
    widget.deps.pushController?.attachTapHandler(
      _navigationCoordinator.handlePushTap,
    );
    widget.deps.liveActivityController?.attachDeepLinkHandler(_handleDeepLink);
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted) return;
      _syncLiveNodeAgents();
      _mountAlertOverlay();
      widget.deps.pushController?.start();
      _shareCoordinator.start();
      unawaited(widget.deps.liveActivityController?.load());
      unawaited(_roomController.init());
    });
    _roomController.addListener(_onRoomControllerChanged);
    _workspaceController.addListener(_onWorkspaceControllerChanged);
    _themeController.addListener(_onThemeControllerChanged);
    _floatingBrowserCoordinator = FloatingBrowserCoordinator(
      browserWorkspace: _browserWorkspace,
      workspaceController: _workspaceController,
      sftpRepository: _sftpRepository,
      isMounted: () => mounted,
      showToast: (message) {
        if (mounted) {
          showTunnToast(context, message);
        }
      },
      clock: widget.deps.clock,
    );
    _inboxCoordinator.addListener(_syncBlockedTargets);
    _inboxCoordinator.addListener(_syncTerminalBackTooltip);
    _navigationCoordinator.addListener(_onNavigationCoordinatorChanged);
    _inboxCoordinator.sync();
    _syncPinnedNodes(notify: false);
    _syncBlockedTargets();
    _syncTerminalBackTooltip();
    _watchCoordinator.sync();
  }

  @override
  void didUpdateWidget(covariant AppShell oldWidget) {
    super.didUpdateWidget(oldWidget);
    final oldDeps = oldWidget.deps;
    final newDeps = widget.deps;
    if (identical(oldDeps, newDeps)) {
      return;
    }

    if (oldDeps.resumeCoordinator != newDeps.resumeCoordinator) {
      oldDeps.resumeCoordinator
        ..detachShell(
          onBackground: _handleAppBackground,
          onResumedAfterReset: _handleAppResumedAfterReset,
          onForegroundNetworkReset: _handleForegroundNetworkReset,
          isTerminalVisible: _isTerminalVisible,
        )
        ..stopObservingLifecycle();
      newDeps.resumeCoordinator
        ..startObservingLifecycle()
        ..attachShell(
          onBackground: _handleAppBackground,
          onResumedAfterReset: _handleAppResumedAfterReset,
          onForegroundNetworkReset: _handleForegroundNetworkReset,
          isTerminalVisible: _isTerminalVisible,
        );
    }

    if (oldDeps.roomController != newDeps.roomController) {
      oldDeps.roomController.removeListener(_onRoomControllerChanged);
      newDeps.roomController.addListener(_onRoomControllerChanged);
      _lastRoomStatus = newDeps.roomController.status;
      final nextRoomName = newDeps.roomController.room?.room;
      final roomChanged = _lastRoomName != nextRoomName;
      _lastRoomName = nextRoomName;
      _lastLiveSnapshotVersion = newDeps.roomController.liveSnapshotVersion;
      if (roomChanged) {
        _syncPinnedNodes(notify: false);
      }
    }

    if (oldDeps.workspaceController != newDeps.workspaceController) {
      oldDeps.workspaceController.setTabCloseHooks();
      oldDeps.workspaceController.setTerminalVisibility(null);
      oldDeps.workspaceController.removeListener(_onWorkspaceControllerChanged);
      _attachWorkspaceTabCloseHooks(newDeps.workspaceController);
      newDeps.workspaceController.setTerminalVisibility(_isTerminalVisible);
      newDeps.workspaceController.addListener(_onWorkspaceControllerChanged);
    }

    if (oldDeps.themeController != newDeps.themeController) {
      oldDeps.themeController.removeListener(_onThemeControllerChanged);
      newDeps.themeController.addListener(_onThemeControllerChanged);
    }

    if (oldDeps.pushController != newDeps.pushController) {
      oldDeps.pushController?.detachTapHandler(
        _navigationCoordinator.handlePushTap,
      );
      newDeps.pushController?.attachTapHandler(
        _navigationCoordinator.handlePushTap,
      );
      newDeps.pushController?.start();
    }

    if (oldDeps.liveActivityController != newDeps.liveActivityController) {
      oldDeps.liveActivityController?.detachDeepLinkHandler(_handleDeepLink);
      newDeps.liveActivityController?.attachDeepLinkHandler(_handleDeepLink);
      unawaited(newDeps.liveActivityController?.load());
    }

    if (oldDeps.roomManagementController != newDeps.roomManagementController) {
      unawaited(_managementController?.restore());
    }

    _browserWorkspace.updateNetworkConfig(
      roomController: newDeps.roomController,
      socksProxy: newDeps.socksProxy,
      updateSocksProxy: oldDeps.socksProxy != newDeps.socksProxy,
      relayHostKey: newDeps.relayHostKey,
    );
    if (oldDeps.browserWorkspace != newDeps.browserWorkspace) {
      unawaited(_browserWorkspace.loadPersisted());
    }

    _inboxCoordinator.update(
      roomController: newDeps.roomController,
      workspaceController: newDeps.workspaceController,
      repository: newDeps.inboxRepository,
      pushController: newDeps.pushController,
      clock: newDeps.clock,
    );
    _navigationCoordinator.update(
      roomController: newDeps.roomController,
      workspaceController: newDeps.workspaceController,
      alertController: newDeps.alertController,
      pushController: newDeps.pushController,
      latencyTracker: newDeps.latencyTracker,
      inboxVisible: newDeps.themeController.showInboxTab,
    );
    _watchCoordinator.update(
      roomController: newDeps.roomController,
      source: newDeps.roomWatch,
      relayHostKey: newDeps.relayHostKey,
    );
    _shareCoordinator.update(
      shareHandoffService: newDeps.shareHandoffService,
      roomController: newDeps.roomController,
      workspaceController: newDeps.workspaceController,
      sftpRepository: newDeps.sftpRepository,
      themeController: newDeps.themeController,
      clock: newDeps.clock,
    );
    _floatingBrowserCoordinator.update(
      browserWorkspace: newDeps.browserWorkspace,
      workspaceController: newDeps.workspaceController,
      sftpRepository: newDeps.sftpRepository,
      clock: newDeps.clock,
    );

    _watchCoordinator.sync();
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted) return;
      _browserWorkspace.syncRoom();
      _inboxCoordinator.sync();
      _syncLiveNodeAgents(force: true);
      _syncTerminalSnapshots();
      _syncBlockedTargets();
      _syncTerminalBackTooltip();
      _syncInAppAlerts();
      if (oldDeps.alertController != newDeps.alertController ||
          oldDeps.themeController != newDeps.themeController) {
        _alertOverlayEntry?.markNeedsBuild();
      }
    });
  }

  @override
  void dispose() {
    _shareCoordinator.dispose();
    _themeController.removeListener(_onThemeControllerChanged);
    _navigationCoordinator.removeListener(_onNavigationCoordinatorChanged);
    _navigationCoordinator.dispose();
    _watchCoordinator.dispose();
    _inboxCoordinator.removeListener(_syncBlockedTargets);
    _inboxCoordinator.removeListener(_syncTerminalBackTooltip);
    _inboxCoordinator.dispose();
    _blockedTargets.dispose();
    _terminalBackTooltip.dispose();
    _resumeCoordinator
      ..detachShell(
        onBackground: _handleAppBackground,
        onResumedAfterReset: _handleAppResumedAfterReset,
        onForegroundNetworkReset: _handleForegroundNetworkReset,
        isTerminalVisible: _isTerminalVisible,
      )
      ..stopObservingLifecycle();
    widget.deps.pushController?.detachTapHandler(
      _navigationCoordinator.handlePushTap,
    );
    widget.deps.liveActivityController?.detachDeepLinkHandler(_handleDeepLink);
    _pendingPairingDeepLink = null;
    _pendingDiagnosticDeepLink = null;
    _alertOverlayEntry?.remove();
    _alertOverlayEntry?.dispose();
    _alertOverlayEntry = null;
    _roomController.removeListener(_onRoomControllerChanged);
    _workspaceController.setTabCloseHooks();
    _workspaceController.setTerminalVisibility(null);
    _workspaceController.removeListener(_onWorkspaceControllerChanged);
    final workspace = _browserWorkspace;
    final floatingWindows = _workspaceController.floatingWindows;
    final browserRoute = _routeState.routeFor(AppShellPage.browser);
    final floatingNodeId = _routeState.activeFloatingBrowserNodeId;
    if (_routeState.isPageOpen(AppShellPage.browser) &&
        floatingNodeId != null) {
      scheduleMicrotask(() {
        if (browserRoute != null && browserRoute.isActive) return;
        if (workspace.isDisposed) return;
        unawaited(
          workspace.rootTabState.closeUnfloatedTabsForNode(
            floatingNodeId,
            keepTabIds: floatingWindows.floatedBrowserTabIds(),
          ),
        );
      });
    }
    _floatingBrowserCoordinator.dispose();
    if (!workspace.isDisposed) {
      scheduleMicrotask(() {
        if (browserRoute != null && browserRoute.isActive) return;
        if (workspace.isDisposed) return;
        workspace.stopSocksProxy();
      });
    }
    super.dispose();
  }

  bool _isTerminalVisible() => _routeState.isTerminalTopmost;

  void _handleAppBackground() {
    _composeDraftStore.flush().ignore();
    _alertController.suspendForBackground(_roomController.room);
    _inboxCoordinator.markRoomSnapshotStale();
    widget.deps.liveActivityController?.markRoomSnapshotStale();
    _watchCoordinator.sync();
  }

  void _handleAppResumedAfterReset() {
    _watchCoordinator.sync();
    unawaited(_inboxCoordinator.drainDeliveredAlerts());
  }

  void _handleForegroundNetworkReset() {
    _watchCoordinator.restart();
    unawaited(_inboxCoordinator.drainDeliveredAlerts());
  }

  void _syncLiveNodeAgents({bool force = false}) {
    final next = buildLiveNodeAgentsMap(_workspaceController.sessions);
    if (!force && _sameLiveNodeAgentsMap(_lastLiveNodeAgentsMap, next)) {
      return;
    }
    _lastLiveNodeAgentsMap = next;
    _roomController.applyLiveNodeAgents(next);
  }

  static bool _sameLiveNodeAgentsMap(
    Map<String, List<RoomAgent>> a,
    Map<String, List<RoomAgent>> b,
  ) {
    if (identical(a, b)) return true;
    if (a.length != b.length) return false;
    for (final entry in a.entries) {
      final other = b[entry.key];
      if (other == null || !listEquals(entry.value, other)) {
        return false;
      }
    }
    return true;
  }

  void _onWorkspaceControllerChanged() {
    if (_navigationCoordinator.isPreparingTerminalSession) return;
    _syncLiveNodeAgents();
    _dismissWatchedTargetAlert();
    _inboxCoordinator.maybeAutoReadViewedTab();
    _syncBlockedTargets();
  }

  void _onRoomControllerChanged() {
    final status = _roomController.status;
    final liveSnapshotChanged =
        _roomController.liveSnapshotVersion != _lastLiveSnapshotVersion;
    _lastLiveSnapshotVersion = _roomController.liveSnapshotVersion;
    if (_lastRoomStatus != RoomStatus.loading &&
        _lastRoomStatus != RoomStatus.needsSetup &&
        status == RoomStatus.needsSetup) {
      _teardownRoomWorkspace();
    }
    final nextRoomName = _roomController.room?.room;
    if (_lastRoomName != nextRoomName) {
      _lastRoomName = nextRoomName;
      _syncPinnedNodes();
    }
    if (status == RoomStatus.needsSetup) {
      _managementController?.clearRoomState();
    } else if (_roomController.room != null) {
      unawaited(_managementController?.syncMembers());
    }
    _lastRoomStatus = status;
    _syncTerminalSnapshots();
    _browserWorkspace.syncRoom();
    _inboxCoordinator.sync();
    _syncBlockedTargets();
    _syncTerminalBackTooltip();
    _syncInAppAlerts();
    _inboxCoordinator.maybeAutoReadViewedTab();
    _navigationCoordinator.flushPendingPushTap();
    _watchCoordinator.sync(
      allowBypassBackoff:
          _roomController.status == RoomStatus.ready && liveSnapshotChanged,
    );
    final pendingPairingUrl = _pendingPairingDeepLink;
    if (pendingPairingUrl != null &&
        _roomController.identity != null &&
        status != RoomStatus.loading) {
      _pendingPairingDeepLink = null;
      _handlePairingDeepLink(pendingPairingUrl);
    }
    if (status == RoomStatus.needsSetup) {
      _pendingDiagnosticDeepLink = null;
    } else if (_pendingDiagnosticDeepLink != null &&
        _roomController.identity != null &&
        _roomController.room != null) {
      final pending = _pendingDiagnosticDeepLink;
      _pendingDiagnosticDeepLink = null;
      unawaited(_openDialRecorder(launch: pending));
    }
  }

  void _syncBlockedTargets() {
    final room = _roomController.room;
    final active = _workspaceController.activeSession;
    final currentTabId = active?.switchingTabId ?? active?.effectiveActiveTabId;
    final liveSessions = <LiveSessionTabsSnapshot>[
      for (final session in _workspaceController.sessions)
        if (session.isConnected &&
            !session.isUsingSnapshotTabs &&
            session.hasMuxer)
          LiveSessionTabsSnapshot(
            nodeName: session.host.name,
            tabs: session.tabs,
          ),
    ];
    final next = resolveBlockedAgentTargets(
      room: room,
      inboxProjection: room == null ? null : _inboxCoordinator.project(room),
      liveSessions: liveSessions,
      currentNodeName: active?.host.name,
      currentTabId: currentTabId,
    );
    if (!sameBlockedAgentTargets(_blockedTargets.value, next)) {
      _blockedTargets.value = next;
    }
  }

  void _syncPinnedNodes({bool notify = true}) {
    final roomId = _roomController.room?.room ?? '';
    if (roomId.isEmpty) {
      if (_pinnedNodes.isNotEmpty || _pinnedNodesRoom != null) {
        _pinnedNodesRoom = null;
        _clearPinnedNodes(notify: notify);
      }
      return;
    }
    if (_pinnedNodesRoom == roomId) {
      return;
    }
    _pinnedNodesRoom = roomId;
    _clearPinnedNodes(notify: notify);
    final repo = widget.deps.pinnedNodesRepository;
    if (repo == null) {
      return;
    }
    unawaited(
      repo.load(roomId).then((loaded) {
        if (!mounted || _pinnedNodesRoom != roomId) return;
        setState(() => _pinnedNodes = Set<String>.unmodifiable(loaded));
      }),
    );
  }

  void _clearPinnedNodes({required bool notify}) {
    if (_pinnedNodes.isEmpty) {
      return;
    }
    if (notify && mounted) {
      setState(() => _pinnedNodes = const <String>{});
    } else {
      _pinnedNodes = const <String>{};
    }
  }

  void _togglePinNode(String nodeName) {
    final roomId = _roomController.room?.room ?? '';
    final next = Set<String>.of(_pinnedNodes);
    if (!next.remove(nodeName)) {
      next.add(nodeName);
    }
    setState(() => _pinnedNodes = Set<String>.unmodifiable(next));
    final repo = widget.deps.pinnedNodesRepository;
    if (repo != null && roomId.isNotEmpty) {
      unawaited(repo.save(roomId, next));
    }
  }

  void _onThemeControllerChanged() {
    _navigationCoordinator.setInboxVisible(_themeController.showInboxTab);
  }

  void _onNavigationCoordinatorChanged() {
    _syncTerminalBackTooltip();
    _syncInAppAlerts();
  }

  void _syncTerminalBackTooltip() {
    final next = _navigationCoordinator.terminalBackDestinationLabel();
    if (_terminalBackTooltip.value != next) {
      _terminalBackTooltip.value = next;
    }
  }

  @override
  Widget build(BuildContext context) {
    final content = ListenableBuilder(
      listenable: Listenable.merge([
        _roomController,
        _inboxCoordinator,
        _navigationCoordinator,
      ]),
      builder: (context, _) {
        final controller = _roomController;
        final mgmtService = widget.deps.roomManagementService;
        final onCreateRoom = mgmtService == null
            ? null
            : () => _createRoom(mgmtService);
        switch (controller.status) {
          case RoomStatus.loading:
            return const Scaffold(
              body: TunnSurfaceOverlay(loading: true, title: ''),
            );
          case RoomStatus.needsSetup:
            return OnboardingPage(
              controller: controller,
              palette: _themeController.palette,
              onCreateRoom: onCreateRoom,
              onOpenDemo: tunnDemoEnabled ? () => unawaited(_openDemo()) : null,
            );
          case RoomStatus.connecting:
            final room = controller.room;
            if (room == null) {
              if (controller.isFinishingPairing) {
                return OnboardingPage(
                  controller: controller,
                  palette: _themeController.palette,
                  onCreateRoom: onCreateRoom,
                  onOpenDemo: tunnDemoEnabled
                      ? () => unawaited(_openDemo())
                      : null,
                );
              }
              return const Scaffold(
                body: TunnSurfaceOverlay(
                  loading: true,
                  title: 'Connecting to your room…',
                ),
              );
            }
            return _roomPage(controller);
          case RoomStatus.ready:
          case RoomStatus.error:
            return _roomPage(controller);
        }
      },
    );

    // When TunnApp already mounts a top-level FeedbackScreenshotHost above the
    // Navigator, avoid nesting a second listener/host here.
    if (FeedbackScreenshotHost.maybeOf(context) != null) {
      return content;
    }

    return AppFeedbackHost(
      deps: widget.deps,
      hostKey: _feedbackHostKey,
      child: content,
    );
  }

  void _handleDeepLink(String url) {
    if (!mounted) return;
    if (isInboxDeepLink(url)) {
      _navigationCoordinator.navigateToInboxTab();
      if (_roomController.status != RoomStatus.needsSetup) {
        unawaited(_roomController.refreshSilently());
      }
      return;
    }
    final diagnostic = parseNetworkDiagnosticDeepLink(url);
    if (diagnostic != null) {
      if (_roomController.status == RoomStatus.needsSetup) {
        return;
      }
      if (_roomController.identity == null || _roomController.room == null) {
        _pendingDiagnosticDeepLink = diagnostic;
        return;
      }
      unawaited(_openDialRecorder(launch: diagnostic));
      return;
    }
    if (isPairingDeepLink(url)) {
      _handlePairingDeepLink(url);
    }
  }

  void _handlePairingDeepLink(String url) {
    if (!mounted) return;
    final controller = _roomController;
    if (controller.identity == null ||
        controller.status == RoomStatus.loading) {
      _pendingPairingDeepLink = url;
      return;
    }
    if (controller.status == RoomStatus.needsSetup) {
      Navigator.of(context).popUntil((route) => route.isFirst);
      unawaited(controller.pairWithLink(url));
      return;
    }
    unawaited(_confirmAndPairWithLink(url));
  }

  Future<void> _confirmAndPairWithLink(String url) async {
    if (!mounted) return;
    bool? confirmed;
    final ran = await _routeState.runModal(
      AppShellModal.pairingConfirmDialog,
      () async {
        final currentRoom = _roomController.room?.room.trim() ?? '';
        final message = currentRoom.isNotEmpty
            ? 'You are currently connected to room "$currentRoom". '
                  'Switching disconnects this room and closes your open '
                  'terminal sessions and browser tabs.'
            : 'Switching disconnects your current room and closes your open '
                  'terminal sessions and browser tabs.';
        confirmed = await showDialog<bool>(
          context: context,
          builder: (dialogContext) => AlertDialog(
            title: const Text('Switch rooms?'),
            content: Text(message),
            actions: [
              TextButton(
                onPressed: () => Navigator.of(dialogContext).pop(false),
                child: const Text('Cancel'),
              ),
              FilledButton(
                onPressed: () => Navigator.of(dialogContext).pop(true),
                child: const Text('Switch room'),
              ),
            ],
          ),
        );
      },
    );
    if (!ran || !mounted || confirmed != true) return;
    _teardownRoomWorkspace();
    await _roomController.disconnect();
    if (!mounted) return;
    Navigator.of(context).popUntil((route) => route.isFirst);
    unawaited(_roomController.pairWithLink(url));
  }
}
