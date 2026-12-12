import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/app/dev_preview_view_pool_channel.dart';
import 'package:tunn_app/app/inbox_coordinator.dart';
import 'package:tunn_app/app/room_watch_coordinator.dart';
import 'package:tunn_app/app/shell_bottom_nav_bar.dart';
import 'package:tunn_app/app/shell_navigation_coordinator.dart';
import 'package:tunn_app/app/socks_sync_coordinator.dart';
import 'package:tunn_app/app/terminal_dev_preview_native_bridge.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/demo_mode.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/presentation/theme_sheet.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_banner.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_hub_sheet.dart';
import 'package:tunn_app/features/demo/presentation/demo_terminal_page.dart';
import 'package:tunn_app/features/feedback/data/http_feedback_service.dart';
import 'package:tunn_app/features/feedback/data/platform_feedback_bridge.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/feedback/presentation/feedback_screenshot_host.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/live_activity_section.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/inbox_page.dart';
import 'package:tunn_app/features/room/presentation/onboarding_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_info_page.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/sftp/data/demo_sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/data/demo_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/domain/dev_preview_view_pool.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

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

/// Optional pre-constructed controllers that [AppShell] borrows from its parent
/// (typically [TunnApp] in `main.dart`). Any omitted slot is created, owned,
/// and disposed by [AppShell] itself.
class AppShellControllers {
  const AppShellControllers({
    this.browserWorkspace,
    this.socksSyncCoordinator,
    this.alertController,
    this.composeDraftStore,
    this.resumeCoordinator,
    this.debugLogStore,
  });

  /// Pre-constructed Browser workspace; created and owned by [AppShell] when
  /// omitted (e.g. in standalone widget tests).
  final BrowserWorkspaceController? browserWorkspace;

  /// Pre-constructed SOCKS5 sync coordinator paired with [browserWorkspace];
  /// created and owned by [AppShell] when omitted.
  final SocksSyncCoordinator? socksSyncCoordinator;

  /// Pre-constructed in-app alert controller; created and owned by [AppShell]
  /// when omitted.
  final InAppAlertController? alertController;

  /// Persisted per-(node, tab) terminal compose drafts; keeps entries in memory
  /// when omitted.
  final ComposeDraftStore? composeDraftStore;

  /// App-wide resume lifecycle coordinator owned by [TunnApp]; created and
  /// owned by [AppShell] when mounted standalone.
  final AppResumeCoordinator? resumeCoordinator;

  /// Shared debug-log store for Room info and Feedback; defaults to a local
  /// [DebugLogStore.mock] when omitted.
  final DebugLogStore? debugLogStore;
}

/// The top-level app shell. It composes onboarding vs. the room tabs (Inbox,
/// Room), pushes the Terminal, Browser, Room Info, and Demo routes, mounts the
/// floating in-app alert overlay, and wires the single-responsibility app
/// coordinators.
class AppShell extends StatefulWidget {
  const AppShell({
    required this.roomController,
    required this.terminalRepository,
    required this.workspaceController,
    required this.themeController,
    required this.lockController,
    required this.sftpRepository,
    required this.browserStorage,
    this.controllers = const AppShellControllers(),
    this.inboxRepository,
    this.socksProxy,
    this.dialLibrary,
    this.resetRelay,
    this.roomWatch,
    this.pushController,
    this.liveActivityController,
    this.latencyTracker,
    this.netcheckProbe,
    this.pingProbe,
    this.feedbackService,
    this.screenshotSignal,
    this.onSendFeedback,
    this.relayHostKey = '',
    this.clock = DateTime.now,
    this.alertAutoDismissAfter = const Duration(seconds: 5),
    super.key,
  });

  final RoomController roomController;
  final SshTerminalRepository terminalRepository;
  final TerminalWorkspaceController workspaceController;
  final ThemeController themeController;
  final AppLockController lockController;
  final SftpRepository sftpRepository;

  /// Where the Browser's bookmarks and recent URLs are persisted, so they
  /// survive an app restart.
  final BrowserStorage browserStorage;

  /// Optional pre-constructed controllers borrowed from the parent; any omitted
  /// controller is created, owned, and disposed by [AppShell].
  final AppShellControllers controllers;

  /// Where per-room Inbox reminders are persisted across app restarts.
  /// Keeps entries in memory when omitted (e.g. in widget tests).
  final InboxRepository? inboxRepository;

  /// Injectable clock for Inbox relative timestamps (for tests).
  final DateTime Function() clock;

  /// Auto-dismiss duration for floating in-app agent alert banners when
  /// [AppShellControllers.alertController] is owned by [AppShell].
  final Duration alertAutoDismissAfter;

  /// The room's in-process SOCKS5 proxy, or null when the embedded native
  /// engine is missing from this build (browsing then reports it unavailable).
  final BrowserSocksProxy? socksProxy;

  /// The embedded dial engine, or null when this build has no engine. A
  /// foreground resume drops its pooled relay connections so a half-open socket
  /// left by a suspend is not reused.
  final TunnDialBackend? dialLibrary;

  /// Optional override for dropping pooled relay connections on foreground
  /// resume (used in tests to verify async resume ordering without FFI).
  final Future<void> Function()? resetRelay;

  /// Live `info --json --watch` source, or null to disable watching (tests and
  /// builds without the embedded engine).
  final RoomWatchSource? roomWatch;

  /// Optional push coordinator handling APNs registration, shared Keychain
  /// sync, tap routing, and the passive denied-permission Inbox hint.
  final PushController? pushController;

  /// Optional opt-in Live Activity (iOS) / Live Status (Android) controller.
  final LiveActivityController? liveActivityController;

  /// Optional structured latency diagnostics tracker (`t0`–`t4`) shared across
  /// push taps, foreground resume, SSH connects, tab switches, and keypad UI.
  final ResumeLatencyTracker? latencyTracker;

  /// The local NAT/edge probe the Room info page runs. Wired in `main.dart`
  /// and injectable for tests.
  final NetcheckProbe? netcheckProbe;

  /// The per-node four-route probe the Room info page runs. Wired in
  /// `main.dart` and injectable for tests.
  final PingProbe? pingProbe;

  /// Optional feedback upload service (defaults to [HttpFeedbackService] when
  /// [AppShell] owns its own [FeedbackScreenshotHost]).
  final FeedbackService? feedbackService;

  /// Optional native screenshot signal (defaults to [PlatformFeedbackBridge]).
  final ScreenshotSignal? screenshotSignal;

  /// Optional parent-provided callback for opening the feedback sheet (used
  /// when [TunnApp] mounts the top-level [FeedbackScreenshotHost]).
  final VoidCallback? onSendFeedback;

  /// The relay's pinned `authorized_keys` line passed to the embedded engine,
  /// or `""` to accept any — the same trust the room refresh
  /// (`NativeRoomClient`) and terminal dials use.
  final String relayHostKey;

  @override
  State<AppShell> createState() => _AppShellState();
}

class _AppShellState extends State<AppShell> with WidgetsBindingObserver {
  bool _terminalPageOpen = false;
  bool _browserPageOpen = false;
  bool _webHubSheetOpen = false;
  bool _demoPageOpen = false;
  bool _roomInfoPageOpen = false;

  late final _OwnedSlot<InAppAlertController> _alertSlot =
      _OwnedSlot<InAppAlertController>(
        create: () => InAppAlertController(
          autoDismissAfter: widget.alertAutoDismissAfter,
        ),
        disposeOwned: (controller) => controller.dispose(),
      );

  late final _OwnedSlot<ComposeDraftStore> _composeDraftSlot =
      _OwnedSlot<ComposeDraftStore>(
        create: ComposeDraftStore.new,
        disposeOwned: (store) => store.dispose(),
      );

  late final _OwnedSlot<DebugLogStore> _debugLogSlot =
      _OwnedSlot<DebugLogStore>(
        create: DebugLogStore.mock,
        disposeOwned: (store) => store.dispose(),
      );

  DevPreviewViewPoolChannel? _ownedDevPreviewPoolChannel;

  late final _OwnedSlot<BrowserWorkspaceController> _browserWorkspaceSlot =
      _OwnedSlot<BrowserWorkspaceController>(
        create: () {
          late final DevPreviewViewPool pool;
          final channel = DevPreviewViewPoolChannel(
            onViewDead: (tabId) => pool.markViewDead(tabId),
          );
          pool = DevPreviewViewPool(
            releaseView: channel.releaseView,
            releaseAllViews: channel.releaseAllViews,
          );
          _ownedDevPreviewPoolChannel = channel;
          return BrowserWorkspaceController(
            startProxy: () => _socksSyncCoordinator.ensureProxy(),
            storage: widget.browserStorage,
            devPreviewViews: pool,
          );
        },
        disposeOwned: (workspace) {
          workspace.dispose();
          _ownedDevPreviewPoolChannel?.dispose();
          _ownedDevPreviewPoolChannel = null;
        },
      );

  late final _OwnedSlot<SocksSyncCoordinator> _socksSyncSlot =
      _OwnedSlot<SocksSyncCoordinator>(
        create: () => SocksSyncCoordinator(
          roomController: widget.roomController,
          browserWorkspace: _browserWorkspace,
          socksProxy: widget.socksProxy,
          relayHostKey: widget.relayHostKey,
        ),
        onAttachBorrowed: (coordinator) => coordinator.update(
          roomController: widget.roomController,
          browserWorkspace: _browserWorkspace,
          socksProxy: widget.socksProxy,
          relayHostKey: widget.relayHostKey,
        ),
        disposeOwned: (coordinator) => coordinator.dispose(),
        onReleaseBorrowed: (coordinator) => coordinator.stopProxy(),
      );

  late final _OwnedSlot<AppResumeCoordinator> _resumeSlot =
      _OwnedSlot<AppResumeCoordinator>(
        create: () => AppResumeCoordinator(
          roomController: widget.roomController,
          workspaceController: widget.workspaceController,
          socksProxy: widget.socksProxy,
          dialLibrary: widget.dialLibrary,
          resetRelay: widget.resetRelay,
          pushController: widget.pushController,
          liveActivityController: widget.liveActivityController,
          latencyTracker: widget.latencyTracker,
        ),
        onAcquireOwned: (_) => WidgetsBinding.instance.addObserver(this),
        onAttach: (coordinator) => coordinator.attachShell(
          onBackground: _handleAppBackground,
          onResumedAfterReset: _handleAppResumedAfterReset,
          onForegroundNetworkReset: _handleForegroundNetworkReset,
          onSocksEndpointChanged: _onSocksEndpointChanged,
        ),
        onDetach: (coordinator) => coordinator.detachShell(
          onBackground: _handleAppBackground,
          onResumedAfterReset: _handleAppResumedAfterReset,
          onForegroundNetworkReset: _handleForegroundNetworkReset,
          onSocksEndpointChanged: _onSocksEndpointChanged,
        ),
        disposeOwned: (coordinator) {
          WidgetsBinding.instance.removeObserver(this);
          coordinator.dispose();
        },
      );

  InAppAlertController get _alertController => _alertSlot.value;
  ComposeDraftStore get _composeDraftStore => _composeDraftSlot.value;
  DebugLogStore get _debugLogStore => _debugLogSlot.value;
  BrowserWorkspaceController get _browserWorkspace =>
      _browserWorkspaceSlot.value;
  SocksSyncCoordinator get _socksSyncCoordinator => _socksSyncSlot.value;
  AppResumeCoordinator get _resumeCoordinator => _resumeSlot.value;

  late RoomStatus _lastRoomStatus;
  late int _lastLiveSnapshotVersion;
  Map<String, List<RoomAgent>> _lastLiveNodeAgentsMap = const {};

  late final RoomWatchCoordinator _watchCoordinator;
  late final InboxCoordinator _inboxCoordinator;
  late final ShellNavigationCoordinator _navigationCoordinator;
  final ValueNotifier<List<BlockedAgentTarget>> _blockedTargets =
      ValueNotifier<List<BlockedAgentTarget>>(const <BlockedAgentTarget>[]);

  OverlayEntry? _alertOverlayEntry;
  Route<void>? _terminalRoute;
  Route<void>? _browserRoute;
  String? _pendingPairingDeepLink;
  String? _transientPreviousActiveTabId;
  final GlobalKey<FeedbackScreenshotHostState> _feedbackHostKey =
      GlobalKey<FeedbackScreenshotHostState>();
  late final FeedbackService _defaultFeedbackService = HttpFeedbackService();
  late final ScreenshotSignal _defaultScreenshotSignal =
      PlatformFeedbackBridge();

  @override
  void initState() {
    super.initState();
    _alertSlot.init(widget.controllers.alertController);
    _composeDraftSlot.init(widget.controllers.composeDraftStore);
    _debugLogSlot.init(widget.controllers.debugLogStore);
    _lastRoomStatus = widget.roomController.status;
    _lastLiveSnapshotVersion = widget.roomController.liveSnapshotVersion;
    _browserWorkspaceSlot.init(widget.controllers.browserWorkspace);
    _socksSyncSlot.init(widget.controllers.socksSyncCoordinator);
    _resumeSlot.init(widget.controllers.resumeCoordinator);

    _watchCoordinator = RoomWatchCoordinator(
      roomController: widget.roomController,
      canWatch: () =>
          _resumeCoordinator.isForeground &&
          widget.lockController.isUnlocked &&
          !_demoPageOpen,
      source: widget.roomWatch,
      relayHostKey: widget.relayHostKey,
    );

    _inboxCoordinator = InboxCoordinator(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      isTerminalActivelyViewed: () =>
          _resumeCoordinator.isForeground &&
          widget.lockController.isUnlocked &&
          _terminalPageOpen &&
          !_browserPageOpen &&
          !_roomInfoPageOpen,
      repository: widget.inboxRepository,
      pushController: widget.pushController,
      clock: widget.clock,
    );

    _navigationCoordinator = ShellNavigationCoordinator(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      alertController: _alertController,
      pushController: widget.pushController,
      latencyTracker: widget.latencyTracker,
      isActive: () => mounted,
      isUnlocked: () => widget.lockController.isUnlocked,
      isTerminalOpen: () =>
          _terminalPageOpen &&
          _terminalRoute != null &&
          _terminalRoute!.isActive,
      popToRoot: () {
        if (!mounted) return;
        Navigator.of(context).popUntil((route) => route.isFirst);
      },
      popToTerminalRoute: () {
        final route = _terminalRoute;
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
    );

    _syncBrowserNodes();
    _syncTerminalSnapshots();
    _attachWorkspaceTabCloseHooks(widget.workspaceController);
    unawaited(_browserWorkspace.loadPersisted());
    widget.pushController?.attachTapHandler(
      _navigationCoordinator.handlePushTap,
    );
    widget.liveActivityController?.attachDeepLinkHandler(_handleDeepLink);
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted) return;
      _syncLiveNodeAgents();
      _mountAlertOverlay();
      widget.pushController?.start();
      unawaited(widget.liveActivityController?.load());
      unawaited(widget.roomController.init());
    });
    widget.roomController.addListener(_onRoomControllerChanged);
    widget.workspaceController.addListener(_onWorkspaceControllerChanged);
    widget.workspaceController.floatingWindows.addEvictionListener(
      _onFloatingItemEvicted,
    );
    widget.lockController.addListener(_onLockControllerChanged);
    _inboxCoordinator.addListener(_syncBlockedTargets);
    _inboxCoordinator.sync();
    _syncBlockedTargets();
    _watchCoordinator.sync();
  }

  @override
  void didUpdateWidget(covariant AppShell oldWidget) {
    super.didUpdateWidget(oldWidget);
    var resyncWatch = false;
    var deferAlertSync = false;
    var deferOverlayRebuild = false;

    if (_alertSlot.sync(widget.controllers.alertController)) {
      deferAlertSync = true;
      deferOverlayRebuild = true;
    }

    _composeDraftSlot.sync(widget.controllers.composeDraftStore);
    _debugLogSlot.sync(widget.controllers.debugLogStore);

    if (oldWidget.controllers.browserWorkspace !=
            widget.controllers.browserWorkspace ||
        oldWidget.controllers.socksSyncCoordinator !=
            widget.controllers.socksSyncCoordinator) {
      _socksSyncSlot.releaseForRebind();
      _browserWorkspaceSlot.releaseForRebind();
      _browserWorkspaceSlot.init(widget.controllers.browserWorkspace);
      _socksSyncSlot.init(widget.controllers.socksSyncCoordinator);
      unawaited(_browserWorkspace.loadPersisted());
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          _syncBrowserNodes();
        }
      });
      _socksSyncCoordinator.sync();
    }

    _socksSyncCoordinator.update(
      roomController: widget.roomController,
      browserWorkspace: _browserWorkspace,
      socksProxy: widget.socksProxy,
      relayHostKey: widget.relayHostKey,
    );
    _inboxCoordinator.update(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      repository: widget.inboxRepository,
      pushController: widget.pushController,
      clock: widget.clock,
    );
    _navigationCoordinator.update(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      alertController: _alertController,
      pushController: widget.pushController,
      latencyTracker: widget.latencyTracker,
    );
    _watchCoordinator.update(
      roomController: widget.roomController,
      source: widget.roomWatch,
      relayHostKey: widget.relayHostKey,
    );

    if (oldWidget.roomController != widget.roomController ||
        oldWidget.inboxRepository != widget.inboxRepository) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          _inboxCoordinator.sync();
        }
      });
    }
    if (oldWidget.roomController != widget.roomController) {
      oldWidget.roomController.removeListener(_onRoomControllerChanged);
      widget.roomController.addListener(_onRoomControllerChanged);
      _lastRoomStatus = widget.roomController.status;
      _lastLiveSnapshotVersion = widget.roomController.liveSnapshotVersion;
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          _syncLiveNodeAgents(force: true);
          _syncBrowserNodes();
          _syncTerminalSnapshots();
          _syncBlockedTargets();
        }
      });
      _socksSyncCoordinator.sync();
      deferAlertSync = true;
      resyncWatch = true;
    }
    if (oldWidget.workspaceController != widget.workspaceController) {
      oldWidget.workspaceController.setTabCloseHooks();
      oldWidget.workspaceController.removeListener(
        _onWorkspaceControllerChanged,
      );
      oldWidget.workspaceController.floatingWindows.removeEvictionListener(
        _onFloatingItemEvicted,
      );
      _attachWorkspaceTabCloseHooks(widget.workspaceController);
      widget.workspaceController.addListener(_onWorkspaceControllerChanged);
      widget.workspaceController.floatingWindows.addEvictionListener(
        _onFloatingItemEvicted,
      );
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          _syncLiveNodeAgents(force: true);
          _syncBlockedTargets();
        }
      });
    }
    if (oldWidget.lockController != widget.lockController) {
      oldWidget.lockController.removeListener(_onLockControllerChanged);
      widget.lockController.addListener(_onLockControllerChanged);
      resyncWatch = true;
      deferOverlayRebuild = true;
    }
    if (oldWidget.themeController != widget.themeController) {
      deferOverlayRebuild = true;
    }
    if (deferAlertSync || deferOverlayRebuild) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted) return;
        if (deferAlertSync) {
          _syncInAppAlerts();
        }
        if (deferOverlayRebuild) {
          _alertOverlayEntry?.markNeedsBuild();
        }
      });
    }
    if (_resumeSlot.sync(widget.controllers.resumeCoordinator)) {
      resyncWatch = true;
    } else {
      _resumeSlot.ownedValue?.update(
        roomController: widget.roomController,
        workspaceController: widget.workspaceController,
        socksProxy: widget.socksProxy,
        dialLibrary: widget.dialLibrary,
        resetRelay: widget.resetRelay,
        pushController: widget.pushController,
        liveActivityController: widget.liveActivityController,
        latencyTracker: widget.latencyTracker,
      );
    }
    if (oldWidget.pushController != widget.pushController) {
      oldWidget.pushController?.detachTapHandler(
        _navigationCoordinator.handlePushTap,
      );
      widget.pushController?.attachTapHandler(
        _navigationCoordinator.handlePushTap,
      );
      widget.pushController?.start();
    }
    if (oldWidget.liveActivityController != widget.liveActivityController) {
      oldWidget.liveActivityController?.detachDeepLinkHandler(_handleDeepLink);
      widget.liveActivityController?.attachDeepLinkHandler(_handleDeepLink);
      unawaited(widget.liveActivityController?.load());
    }
    if (oldWidget.roomWatch != widget.roomWatch ||
        oldWidget.relayHostKey != widget.relayHostKey) {
      resyncWatch = true;
    }
    if (resyncWatch) {
      _watchCoordinator.sync();
    }
  }

  @override
  void dispose() {
    _navigationCoordinator.dispose();
    _watchCoordinator.dispose();
    _inboxCoordinator.removeListener(_syncBlockedTargets);
    _inboxCoordinator.dispose();
    _blockedTargets.dispose();
    _resumeSlot.dispose();
    widget.pushController?.detachTapHandler(
      _navigationCoordinator.handlePushTap,
    );
    widget.liveActivityController?.detachDeepLinkHandler(_handleDeepLink);
    _pendingPairingDeepLink = null;
    _alertOverlayEntry?.remove();
    _alertOverlayEntry?.dispose();
    _alertOverlayEntry = null;
    _alertSlot.dispose();
    _composeDraftSlot.dispose();
    _debugLogSlot.dispose();
    widget.roomController.removeListener(_onRoomControllerChanged);
    widget.workspaceController.setTabCloseHooks();
    widget.workspaceController.removeListener(_onWorkspaceControllerChanged);
    widget.workspaceController.floatingWindows.removeEvictionListener(
      _onFloatingItemEvicted,
    );
    widget.lockController.removeListener(_onLockControllerChanged);
    final workspace = _browserWorkspace;
    final browserRoute = _browserRoute;
    if (_browserPageOpen) {
      scheduleMicrotask(() {
        if (browserRoute != null && browserRoute.isActive) return;
        unawaited(_cleanupTransientBrowserTabs(workspace));
      });
    }
    _socksSyncSlot.dispose();
    _browserWorkspaceSlot.dispose();
    super.dispose();
  }

  void _onSocksEndpointChanged(TunnSocksEndpoint endpoint) {
    if (!mounted) return;
    _socksSyncCoordinator.handleEndpointChanged(endpoint);
  }

  void _handleAppBackground() {
    _composeDraftStore.flush().ignore();
    _alertController.suspendForBackground(widget.roomController.room);
    _inboxCoordinator.markRoomSnapshotStale();
    widget.liveActivityController?.markRoomSnapshotStale();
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

  void _onLockControllerChanged() {
    if (!widget.lockController.isUnlocked) {
      _alertController.suspendForBackground(widget.roomController.room);
      _inboxCoordinator.markRoomSnapshotStale();
      widget.liveActivityController?.markRoomSnapshotStale();
      _navigationCoordinator.resetInboxFilter();
    } else {
      unawaited(_inboxCoordinator.drainDeliveredAlerts());
      _navigationCoordinator.flushPendingPushTap();
    }
    _watchCoordinator.sync();
  }

  void _dismissWatchedTargetAlert() {
    if (!_terminalPageOpen || _browserPageOpen || _roomInfoPageOpen) {
      return;
    }
    final session = widget.workspaceController.activeSession;
    if (session == null) return;
    final watchedTab =
        session.switchingTabId ??
        session.activeTab?.id ??
        session.effectiveActiveTabId;
    if (watchedTab != null && watchedTab.isNotEmpty) {
      _alertController.dismissTarget(session.host.name, watchedTab);
    }
  }

  void _attachWorkspaceTabCloseHooks(TerminalWorkspaceController workspace) {
    workspace.setTabCloseHooks(
      onStarted: (nodeName, tabId) =>
          widget.roomController.markTabClosedOptimistically(nodeName, tabId),
      onRolledBack: (nodeName, tabId) =>
          widget.roomController.rollbackClosedTab(nodeName, tabId),
    );
  }

  void _syncLiveNodeAgents({bool force = false}) {
    final next = buildLiveNodeAgentsMap(widget.workspaceController.sessions);
    if (!force && _sameLiveNodeAgentsMap(_lastLiveNodeAgentsMap, next)) {
      return;
    }
    _lastLiveNodeAgentsMap = next;
    widget.roomController.applyLiveNodeAgents(next);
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

  void _onFloatingItemEvicted(TerminalFloatingItem item) {
    final tabId = item.browserTabId;
    if (tabId != null && tabId.isNotEmpty) {
      unawaited(_browserWorkspace.closeEphemeralTab(tabId));
    }
  }

  void _onRoomControllerChanged() {
    final status = widget.roomController.status;
    final liveSnapshotChanged =
        widget.roomController.liveSnapshotVersion != _lastLiveSnapshotVersion;
    _lastLiveSnapshotVersion = widget.roomController.liveSnapshotVersion;
    if (_lastRoomStatus != RoomStatus.loading &&
        _lastRoomStatus != RoomStatus.needsSetup &&
        status == RoomStatus.needsSetup) {
      _lastLiveNodeAgentsMap = const <String, List<RoomAgent>>{};
      _composeDraftStore.clear().ignore();
      _navigationCoordinator.resetInboxFilter();
    }
    _lastRoomStatus = status;
    _syncBrowserNodes();
    _syncTerminalSnapshots();
    _socksSyncCoordinator.sync();
    _inboxCoordinator.sync();
    _syncBlockedTargets();
    _syncInAppAlerts();
    _inboxCoordinator.maybeAutoReadViewedTab();
    _navigationCoordinator.flushPendingPushTap();
    _watchCoordinator.sync(
      allowBypassBackoff:
          widget.roomController.status == RoomStatus.ready &&
          liveSnapshotChanged,
    );
    final pendingPairingUrl = _pendingPairingDeepLink;
    if (pendingPairingUrl != null && widget.roomController.identity != null) {
      _pendingPairingDeepLink = null;
      unawaited(widget.roomController.pairWithLink(pendingPairingUrl));
    }
  }

  void _syncBrowserNodes() {
    _browserWorkspace.updateNodes(
      widget.roomController.room?.nodes ?? const <RoomNode>[],
    );
  }

  void _syncTerminalSnapshots() {
    final room = widget.roomController.room;
    if (room == null) {
      return;
    }
    widget.workspaceController.syncRoomNodes(room.nodes);
  }

  void _syncBlockedTargets() {
    final room = widget.roomController.room;
    final active = widget.workspaceController.activeSession;
    final currentTabId = active?.switchingTabId ?? active?.effectiveActiveTabId;
    final liveSessions = <LiveSessionTabsSnapshot>[
      for (final session in widget.workspaceController.sessions)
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

  void _onSelectBlockedTarget(BlockedAgentTarget target) {
    _navigationCoordinator.navigateToAgentTarget(
      nodeName: target.nodeName,
      tab: target.tab,
      expectBlocked: true,
      previewSnippet: target.previewSnippet.isNotEmpty
          ? target.previewSnippet
          : null,
      previewTimestamp: target.previewTimestamp.isNotEmpty
          ? target.previewTimestamp
          : null,
      previewAlertState: AgentState.blocked,
    );
  }

  bool get _isRoomPageVisible =>
      !_terminalPageOpen &&
      !_browserPageOpen &&
      !_demoPageOpen &&
      !_roomInfoPageOpen;

  bool get _shouldSuppressAllAlerts =>
      !_resumeCoordinator.isForeground ||
      !widget.lockController.isUnlocked ||
      _demoPageOpen ||
      (_isRoomPageVisible && _navigationCoordinator.selectedTab == 0);

  bool _isWatchingAlertTarget(String nodeName, String tab) {
    if (!_terminalPageOpen || _browserPageOpen || _roomInfoPageOpen) {
      return false;
    }
    final session = widget.workspaceController.activeSession;
    if (session == null || session.host.name != nodeName) {
      return false;
    }
    final switching = session.switchingTabId;
    if (switching != null) {
      return switching == tab;
    }
    return session.activeTab?.id == tab || session.effectiveActiveTabId == tab;
  }

  void _syncInAppAlerts() {
    final controller = widget.roomController;
    _alertController.ingestSnapshot(
      status: controller.status,
      room: controller.room,
      suspended:
          !_resumeCoordinator.isForeground || !widget.lockController.isUnlocked,
      suppressAll: _shouldSuppressAllAlerts,
      isWatchingTarget: _isWatchingAlertTarget,
    );
  }

  void _mountAlertOverlay() {
    if (_alertOverlayEntry != null || !mounted) return;
    final overlay = Overlay.maybeOf(context, rootOverlay: true);
    if (overlay == null) return;
    final entry = OverlayEntry(builder: _buildAlertOverlay);
    _alertOverlayEntry = entry;
    overlay.insert(entry);
  }

  Widget _buildAlertOverlay(BuildContext overlayContext) {
    return ListenableBuilder(
      listenable: Listenable.merge([
        _alertController,
        widget.themeController,
        widget.lockController,
      ]),
      builder: (context, _) {
        final unlocked = widget.lockController.isUnlocked;
        return Positioned(
          top: 0,
          left: 0,
          right: 0,
          child: InAppAlertBanner(
            alert: unlocked ? _alertController.currentAlert : null,
            overflowCount: unlocked ? _alertController.overflowCount : 0,
            palette: widget.themeController.palette,
            onTapAlert: _navigationCoordinator.handleAlertTap,
            onTapOverflow: _navigationCoordinator.handleAlertOverflow,
            onDismiss: _alertController.dismiss,
          ),
        );
      },
    );
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    _resumeSlot.ownedValue?.handleLifecycleState(state);
  }

  String get _effectiveRelayHostKey => widget.relayHostKey.isNotEmpty
      ? widget.relayHostKey
      : widget.roomController.relay.hostKey;

  bool _hasOpenWork() =>
      widget.workspaceController.sessions.isNotEmpty ||
      _browserWorkspace.tabCount > 0;

  @override
  Widget build(BuildContext context) {
    final content = ListenableBuilder(
      listenable: Listenable.merge([
        widget.roomController,
        _inboxCoordinator,
        _navigationCoordinator,
      ]),
      builder: (context, _) {
        final controller = widget.roomController;
        switch (controller.status) {
          case RoomStatus.loading:
            return const Scaffold(
              body: TunnSurfaceOverlay(loading: true, title: ''),
            );
          case RoomStatus.needsSetup:
            return OnboardingPage(
              controller: controller,
              palette: widget.themeController.palette,
              onOpenDemo: tunnDemoEnabled ? () => unawaited(_openDemo()) : null,
            );
          case RoomStatus.connecting:
            final room = controller.room;
            if (room == null) {
              if (controller.isFinishingPairing) {
                return OnboardingPage(
                  controller: controller,
                  palette: widget.themeController.palette,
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

    return ListenableBuilder(
      listenable: Listenable.merge([
        widget.lockController,
        widget.themeController,
      ]),
      builder: (context, _) => FeedbackScreenshotHost(
        key: _feedbackHostKey,
        enabled: widget.lockController.isUnlocked,
        palette: widget.themeController.palette,
        feedbackService: widget.feedbackService ?? _defaultFeedbackService,
        screenshotSignal: widget.screenshotSignal ?? _defaultScreenshotSignal,
        diagnosticsBuilder: _buildRedactedDiagnostics,
        debugLogAttachmentBuilder: _buildDebugLogAttachment,
        child: content,
      ),
    );
  }

  Future<DebugLogAttachment?> _buildDebugLogAttachment() async {
    await _debugLogStore.refresh();
    final file = _debugLogStore.latestFile;
    if (file == null) return null;
    return DebugLogAttachment(
      fileName: file.name,
      sizeBytes: file.sizeBytes,
      content: file.content,
    );
  }

  String _buildRedactedDiagnostics() {
    final room = widget.roomController.room;
    final totalNodes = room?.nodes.length ?? 0;
    final onlineNodes = room?.nodes.where((n) => n.online).length ?? 0;
    final sessions = widget.workspaceController.sessions.length;
    return 'room=${widget.roomController.status.name}, '
        'nodes=$onlineNodes/$totalNodes online, '
        'sessions=$sessions, '
        'browserTabs=${_browserWorkspace.tabCount}';
  }

  void _openFeedback() {
    final parentCallback = widget.onSendFeedback;
    if (parentCallback != null) {
      parentCallback();
      return;
    }
    final host =
        _feedbackHostKey.currentState ??
        FeedbackScreenshotHost.maybeOf(context);
    if (host != null) {
      unawaited(host.openFeedbackSheet());
    }
  }

  Widget _roomPage(RoomController controller) {
    final selectedTab = _navigationCoordinator.selectedTab;
    final inboxCount = _inboxCoordinator.badgeCount;
    if (_navigationCoordinator.pendingBrowserHubFocus && !_webHubSheetOpen) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted || !_navigationCoordinator.pendingBrowserHubFocus) {
          return;
        }
        _navigationCoordinator.consumeBrowserHubFocus();
        unawaited(_openWebHub(focusAddress: true));
      });
    }
    return Scaffold(
      body: IndexedStack(
        index: selectedTab,
        children: [
          _buildInboxPage(controller),
          ListenableBuilder(
            listenable: _browserWorkspace.tabState,
            builder: (context, _) => RoomPage(
              controller: controller,
              hasOpenWork: _hasOpenWork,
              palette: widget.themeController.palette,
              onOpenTerminal: _openTerminal,
              onOpenAppearance: _openAppearance,
              onSendFeedback: _openFeedback,
              onOpenRoomInfo: () => unawaited(_openRoomInfo()),
              onDisconnect: _disconnect,
              activeWebTabCount: _browserWorkspace.tabCount,
              onOpenWebHub: () => unawaited(_openWebHub()),
              onOpenNodeWeb: (node) => unawaited(_openNodeWeb(node)),
            ),
          ),
        ],
      ),
      bottomNavigationBar: ShellBottomNavBar(
        key: const ValueKey('room-shell-nav-bar'),
        selectedIndex: selectedTab,
        onSelected: _navigationCoordinator.selectTab,
        items: [
          ShellBottomNavItem(
            key: const ValueKey('nav-tab-inbox'),
            icon: Badge.count(
              key: const ValueKey('nav-inbox-badge'),
              count: inboxCount,
              isLabelVisible: inboxCount > 0,
              child: const Icon(Icons.inbox_outlined),
            ),
            selectedIcon: Badge.count(
              key: const ValueKey('nav-inbox-badge'),
              count: inboxCount,
              isLabelVisible: inboxCount > 0,
              child: const Icon(Icons.inbox_rounded),
            ),
            label: 'Inbox',
          ),
          const ShellBottomNavItem(
            key: ValueKey('nav-tab-room'),
            icon: Icon(Icons.dns_outlined),
            selectedIcon: Icon(Icons.dns_rounded),
            label: 'Room',
          ),
        ],
      ),
    );
  }

  String _formatCompactHost(String url) {
    final display = formatBrowserDisplayUrl(url);
    return display
        .replaceFirst('.tunn:', ':')
        .replaceFirst(RegExp(r'\.tunn$'), '');
  }

  Future<void> _openWebHub({bool focusAddress = false}) async {
    if (_webHubSheetOpen || !mounted) return;
    _webHubSheetOpen = true;
    try {
      await showBrowserHubSheet(
        context,
        workspace: _browserWorkspace,
        onOpenBrowser: () => unawaited(_openBrowser()),
        focusAddress: focusAddress,
      );
    } finally {
      _webHubSheetOpen = false;
    }
  }

  Future<void> _openNodeWeb(RoomNode node) async {
    final port = await showBrowserPortSheet(
      context,
      node: node,
      ports: defaultBrowserPorts,
    );
    if (!mounted || port == null) {
      return;
    }
    unawaited(
      _browserWorkspace.openUrl('${node.name}.tunn:$port', inNewTab: true),
    );
    unawaited(_openBrowser());
  }

  void _onOpenInboxItem(InboxProjectionItem item) {
    final node = item.liveNode;
    if (node != null && node.online) {
      _inboxCoordinator.markOpened(item);
      unawaited(
        _openTerminal(
          node,
          initialTabId: item.entry.tab,
          previewSnippet: item.entry.snippet,
          previewTimestamp: item.effectiveTimestamp,
          previewAlertState: item.entry.alertState,
        ),
      );
      return;
    }
    if (!mounted) return;
    ScaffoldMessenger.of(context)
      ..hideCurrentSnackBar()
      ..showSnackBar(
        SnackBar(
          content: Text('${item.entry.nodeName} is offline'),
          duration: const Duration(seconds: 2),
        ),
      );
  }

  Widget _buildInboxPage(RoomController controller) {
    final push = widget.pushController;
    Widget buildPage({required bool showDeniedHint}) => InboxPage(
      controller: controller,
      hasOpenWork: _hasOpenWork,
      palette: widget.themeController.palette,
      entries: _inboxCoordinator.entries,
      onMarkRead: _inboxCoordinator.markRead,
      onMarkUnread: _inboxCoordinator.markUnread,
      onMarkAllRead: _inboxCoordinator.markAllRead,
      onOpenItem: _onOpenInboxItem,
      onOpenRoomTab: () => _navigationCoordinator.selectTab(1),
      onOpenAppearance: _openAppearance,
      onSendFeedback: _openFeedback,
      activeWebTabCount: _browserWorkspace.tabCount,
      onOpenWebHub: () => unawaited(_openWebHub()),
      onDisconnect: _disconnect,
      showPushDeniedHint: showDeniedHint,
      onOpenPushSettings: push == null
          ? null
          : () => unawaited(push.openSystemSettings()),
      onDismissPushDeniedHint: push?.dismissDeniedHint,
      clock: widget.clock,
      filter: _navigationCoordinator.inboxFilter,
      onFilterChanged: _navigationCoordinator.setInboxFilter,
      projectRoom: _inboxCoordinator.project,
    );
    return ListenableBuilder(
      listenable: push == null
          ? _browserWorkspace
          : Listenable.merge([push, _browserWorkspace]),
      builder: (context, _) =>
          buildPage(showDeniedHint: push?.showDeniedHint ?? false),
    );
  }

  Future<void> _openTerminal(
    RoomNode node, {
    String? initialTabId,
    bool expectBlocked = false,
    String? previewSnippet,
    String? previewTimestamp,
    AgentState? previewAlertState,
  }) async {
    if (_terminalPageOpen) return;
    _terminalPageOpen = true;
    _navigationCoordinator.runPreparingTerminal(() {
      _navigationCoordinator.prepareTerminalSession(
        node,
        initialTabId: initialTabId,
        expectBlocked: expectBlocked,
        previewSnippet: previewSnippet,
        previewTimestamp: previewTimestamp,
        previewAlertState: previewAlertState,
      );
    });
    _dismissWatchedTargetAlert();
    _inboxCoordinator.maybeAutoReadViewedTab();
    _syncBlockedTargets();
    final route = MaterialPageRoute<void>(
      builder: (_) => TerminalPage(
        workspace: widget.workspaceController,
        themeController: widget.themeController,
        sftpRepository: widget.sftpRepository,
        draftStore: _composeDraftStore,
        onOpenBrowserUrl: _openTerminalUrl,
        onBookmarkPreview: _toggleBookmarkPreview,
        isPreviewBookmarked: _browserWorkspace.isBookmarked,
        previewBookmarkListenable: _browserWorkspace,
        devPreviewBridgeFactory: createTerminalDevPreviewNativeBridgeFactory(
          workspace: _browserWorkspace,
          socksProxy: widget.socksProxy,
          ensureProxy: _socksSyncCoordinator.ensureProxy,
          endpointListenable: _socksSyncCoordinator.endpointListenable,
        ),
        devPreviewViewPool: _browserWorkspace.devPreviewViews,
        blockedTargets: _blockedTargets,
        onSelectBlockedTarget: _onSelectBlockedTarget,
        screenshotEvents:
            (widget.screenshotSignal ?? _defaultScreenshotSignal).onScreenshot,
      ),
    );
    _terminalRoute = route;
    await Navigator.of(context).push(route);
    _terminalPageOpen = false;
    if (identical(_terminalRoute, route)) {
      _terminalRoute = null;
    }
    _navigationCoordinator.handleTerminalClosed();
  }

  /// Opens [url] in a transient tab in the room Browser from a tap on a
  /// terminal-printed link: pushes [BrowserPage] on top of the Terminal so Back
  /// returns straight to the terminal, and closes all transient tabs when
  /// leaving [BrowserPage] so temporary terminal links are not left behind in
  /// the Browser tab list or persisted to storage.
  void _openTerminalUrl(String url) {
    unawaited(_openTransientBrowserUrl(url));
  }

  Future<void> _openTransientBrowserUrl(String url) async {
    if (_browserPageOpen) return;
    final workspace = _browserWorkspace;
    final previousActiveTab = workspace.activeTab;
    _transientPreviousActiveTabId =
        (previousActiveTab != null && !previousActiveTab.transient)
        ? previousActiveTab.id
        : null;
    workspace.newTab(url: url, transient: true);
    await _openBrowser();
    await _cleanupTransientBrowserTabs(workspace);
  }

  Future<void> _cleanupTransientBrowserTabs(
    BrowserWorkspaceController workspace,
  ) async {
    if (workspace.isDisposed) return;
    final wasOnTransient = workspace.activeTab?.transient ?? false;
    final previousActiveTabId = _transientPreviousActiveTabId;
    _transientPreviousActiveTabId = null;
    await workspace.closeTransientTabs();
    if (workspace.isDisposed) return;
    if (wasOnTransient && previousActiveTabId != null) {
      workspace.switchTab(previousActiveTabId);
    }
  }

  void _toggleBookmarkPreview(String url, {String? title}) {
    unawaited(
      _browserWorkspace.toggleBookmark(
        url: url,
        title: title ?? _formatCompactHost(url),
      ),
    );
  }

  /// Opens the in-app demo: the ordinary terminal screen running the bundled,
  /// fully local session (and its bundled files tree). It shares nothing with
  /// the room's live sessions or its store, so a reviewer can exercise the
  /// client with no room, key or node.
  Future<void> _openDemo() async {
    if (_demoPageOpen) return;
    _demoPageOpen = true;
    _alertController.dismiss();
    _watchCoordinator.sync();
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => DemoTerminalPage(
          themeController: widget.themeController,
          terminalRepository: DemoSshTerminalRepository(
            fallback: widget.terminalRepository,
          ),
          sftpRepository: const DemoSftpRepository(),
          target: demoRoomTarget,
        ),
      ),
    );
    _demoPageOpen = false;
    if (mounted) {
      _watchCoordinator.sync();
    }
  }

  /// Opens the room-wide Browser on its active tab, starting the room's SOCKS5
  /// proxy lazily. The tabs belong to the shell, so popping the page keeps
  /// every tab (and its `WKWebView`) alive.
  Future<void> _openBrowser() async {
    if (_browserPageOpen) return;
    _browserPageOpen = true;
    unawaited(_browserWorkspace.ensureProxy());
    final route = MaterialPageRoute<void>(
      builder: (_) => BrowserPage(
        workspace: _browserWorkspace,
        roomController: widget.roomController,
        palette: widget.themeController.palette,
        onExitToHub: _navigationCoordinator.exitBrowserToHub,
      ),
    );
    _browserRoute = route;
    await Navigator.of(context).push(route);
    if (identical(_browserRoute, route)) {
      _browserRoute = null;
    }
    _browserPageOpen = false;
    if (mounted) {
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
    }
  }

  Future<void> _openAppearance() async {
    final liveActivity = widget.liveActivityController;
    final showLiveActivity = liveActivity != null && liveActivity.isSupported;
    if (showLiveActivity) {
      unawaited(liveActivity.refreshStatus());
    }
    await showThemeSheet(
      context: context,
      controller: widget.themeController,
      extraSection: showLiveActivity
          ? LiveActivitySection(controller: liveActivity)
          : null,
    );
  }

  void _handleDeepLink(String url) {
    if (!mounted) return;
    if (isInboxDeepLink(url)) {
      _navigationCoordinator.navigateToInboxTab();
      if (widget.roomController.status != RoomStatus.needsSetup) {
        unawaited(widget.roomController.refreshSilently());
      }
      return;
    }
    if (isPairingDeepLink(url)) {
      if (widget.roomController.identity == null) {
        _pendingPairingDeepLink = url;
      } else {
        unawaited(widget.roomController.pairWithLink(url));
      }
    }
  }

  /// Opens the Room info page from the room header card: the device-global
  /// netcheck runs on open, and each online node is pinged only on demand.
  Future<void> _openRoomInfo() async {
    if (_roomInfoPageOpen) return;
    _roomInfoPageOpen = true;
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => RoomInfoPage(
          roomController: widget.roomController,
          palette: widget.themeController.palette,
          netcheckProbe:
              widget.netcheckProbe ?? const _UnavailableNetcheckProbe(),
          pingProbe: widget.pingProbe ?? const _UnavailablePingProbe(),
          debugLogStore: _debugLogStore,
          relayHostKey: _effectiveRelayHostKey,
        ),
      ),
    );
    _roomInfoPageOpen = false;
    if (mounted) {
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
    }
  }

  /// Disconnects from the room: stops the room's SOCKS5 proxy and returns to
  /// onboarding at once (via [RoomController.disconnect], which persists the
  /// disconnected state), while every live terminal session and browser tab is
  /// torn down in the background so a slow SSH close never freezes the UI.
  Future<void> _disconnect() async {
    _socksSyncCoordinator.stopProxy();
    _composeDraftStore.clear().ignore();
    unawaited(widget.workspaceController.closeAll());
    unawaited(_browserWorkspace.closeAllTabs(includeEphemeral: true));
    await widget.roomController.disconnect();
  }
}

class _OwnedSlot<T extends Object> {
  _OwnedSlot({
    required this.create,
    required this.disposeOwned,
    this.onAcquireOwned,
    this.onAttach,
    this.onAttachBorrowed,
    this.onDetach,
    this.onReleaseBorrowed,
  });

  final T Function() create;
  final void Function(T value) disposeOwned;
  final void Function(T value)? onAcquireOwned;
  final void Function(T value)? onAttach;
  final void Function(T value)? onAttachBorrowed;
  final void Function(T value)? onDetach;
  final void Function(T value)? onReleaseBorrowed;

  T? _provided;
  T? _value;
  bool _owned = false;

  T get value => _value!;
  T? get ownedValue => _owned ? _value : null;

  void init(T? provided) {
    _provided = provided;
    if (provided != null) {
      _value = provided;
      _owned = false;
      onAttachBorrowed?.call(provided);
    } else {
      final created = create();
      _value = created;
      _owned = true;
      onAcquireOwned?.call(created);
    }
    onAttach?.call(_value!);
  }

  /// Rebinds the slot if [provided] changed, disposing any previously owned
  /// instance. Returns true when rebound.
  bool sync(T? provided) {
    if (provided == _provided) {
      return false;
    }
    releaseForRebind();
    init(provided);
    return true;
  }

  void releaseForRebind() {
    _release(forDispose: false);
  }

  void dispose() {
    _release(forDispose: true);
  }

  void _release({required bool forDispose}) {
    final current = _value;
    if (current == null) return;
    onDetach?.call(current);
    if (_owned) {
      disposeOwned(current);
    } else if (forDispose) {
      onReleaseBorrowed?.call(current);
    }
    _value = null;
    _provided = null;
    _owned = false;
  }
}

class _UnavailableNetcheckProbe implements NetcheckProbe {
  const _UnavailableNetcheckProbe();

  @override
  Future<NetcheckResult> run(String relay) => Future<NetcheckResult>.error(
    const AppFailure('The tunn dial bridge is unavailable.'),
  );
}

class _UnavailablePingProbe implements PingProbe {
  const _UnavailablePingProbe();

  @override
  Future<PingResult> run({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) => Future<PingResult>.error(
    const AppFailure('The tunn dial bridge is unavailable.'),
  );
}
