import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/app/inbox_coordinator.dart';
import 'package:tunn_app/app/room_watch_coordinator.dart';
import 'package:tunn_app/app/shell_navigation_coordinator.dart';
import 'package:tunn_app/app/socks_sync_coordinator.dart';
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
import 'package:tunn_app/features/browser/presentation/browser_hub_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/demo/presentation/demo_terminal_page.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/live_activity_section.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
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
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

/// The top-level app shell. It composes onboarding vs. the room tabs (Inbox,
/// Room, Browser), pushes the Terminal, Browser, Room Info, and Demo routes,
/// mounts the floating in-app alert overlay, and wires the single-responsibility
/// app coordinators.
class AppShell extends StatefulWidget {
  const AppShell({
    required this.roomController,
    required this.terminalRepository,
    required this.workspaceController,
    required this.themeController,
    required this.lockController,
    required this.sftpRepository,
    required this.browserStorage,
    this.browserWorkspace,
    this.socksSyncCoordinator,
    this.alertController,
    this.inboxRepository,
    this.composeDraftStore,
    this.socksProxy,
    this.dialLibrary,
    this.resetRelay,
    this.roomWatch,
    this.resumeCoordinator,
    this.pushController,
    this.liveActivityController,
    this.latencyTracker,
    this.netcheckProbe,
    this.pingProbe,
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

  /// Optional pre-constructed Browser workspace (created in `main.dart`).
  /// When omitted (e.g. in standalone widget tests), [AppShell] creates and
  /// owns its own instance.
  final BrowserWorkspaceController? browserWorkspace;

  /// Optional pre-constructed SOCKS5 sync coordinator paired with
  /// [browserWorkspace]. Created and owned by [AppShell] when omitted.
  final SocksSyncCoordinator? socksSyncCoordinator;

  /// Optional pre-constructed in-app alert controller (created in `main.dart`).
  /// When omitted (e.g. in standalone widget tests), [AppShell] creates and
  /// owns its own instance.
  final InAppAlertController? alertController;

  /// Where per-room Inbox reminders are persisted across app restarts.
  /// Keeps entries in memory when omitted (e.g. in widget tests).
  final InboxRepository? inboxRepository;

  /// Persisted per-(node, tab) terminal compose drafts. Keeps entries in
  /// memory when omitted (e.g. in standalone widget tests).
  final ComposeDraftStore? composeDraftStore;

  /// Injectable clock for Inbox relative timestamps (for tests).
  final DateTime Function() clock;

  /// Auto-dismiss duration for floating in-app agent alert banners when
  /// [alertController] is owned by [AppShell].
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

  /// App-wide resume lifecycle coordinator owned by [TunnApp], or null when
  /// [AppShell] is mounted standalone (in which case it owns its own).
  final AppResumeCoordinator? resumeCoordinator;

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
  bool _demoPageOpen = false;
  bool _roomInfoPageOpen = false;

  AppResumeCoordinator? _ownedResumeCoordinator;
  late AppResumeCoordinator _resumeCoordinator;

  late BrowserWorkspaceController _browserWorkspace;
  late bool _ownsBrowserWorkspace;
  late SocksSyncCoordinator _socksSyncCoordinator;
  late bool _ownsSocksSyncCoordinator;
  late InAppAlertController _alertController;
  late bool _ownsAlertController;
  late ComposeDraftStore _composeDraftStore;
  late bool _ownsComposeDraftStore;
  late RoomStatus _lastRoomStatus;

  late final RoomWatchCoordinator _watchCoordinator;
  late final InboxCoordinator _inboxCoordinator;
  late final ShellNavigationCoordinator _navigationCoordinator;

  OverlayEntry? _alertOverlayEntry;
  Route<void>? _terminalRoute;

  void _initAlertController() {
    final providedAlert = widget.alertController;
    _ownsAlertController = providedAlert == null;
    _alertController =
        providedAlert ??
        InAppAlertController(autoDismissAfter: widget.alertAutoDismissAfter);
  }

  void _initComposeDraftStore() {
    final provided = widget.composeDraftStore;
    _ownsComposeDraftStore = provided == null;
    _composeDraftStore = provided ?? ComposeDraftStore();
  }

  void _initBrowserAndSocks() {
    final providedBrowser = widget.browserWorkspace;
    final providedSocks = widget.socksSyncCoordinator;
    if (providedBrowser != null) {
      _browserWorkspace = providedBrowser;
      _ownsBrowserWorkspace = false;
    } else {
      _ownsBrowserWorkspace = true;
      _browserWorkspace = BrowserWorkspaceController(
        startProxy: () => _socksSyncCoordinator.ensureProxy(),
        storage: widget.browserStorage,
      );
    }
    if (providedSocks != null) {
      _socksSyncCoordinator = providedSocks;
      _ownsSocksSyncCoordinator = false;
      _socksSyncCoordinator.update(
        roomController: widget.roomController,
        browserWorkspace: _browserWorkspace,
        socksProxy: widget.socksProxy,
        relayHostKey: widget.relayHostKey,
      );
    } else {
      _ownsSocksSyncCoordinator = true;
      _socksSyncCoordinator = SocksSyncCoordinator(
        roomController: widget.roomController,
        browserWorkspace: _browserWorkspace,
        socksProxy: widget.socksProxy,
        relayHostKey: widget.relayHostKey,
      );
    }
  }

  @override
  void initState() {
    super.initState();
    _initAlertController();
    _initComposeDraftStore();
    _lastRoomStatus = widget.roomController.status;
    _initBrowserAndSocks();

    _attachResumeCoordinator();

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
        _dismissWatchedTargetAlert();
        _inboxCoordinator.maybeAutoReadViewedTab();
      },
      onAgentTargetOpened: (nodeName, tab) {
        _inboxCoordinator.markTabRead(nodeName: nodeName, tab: tab);
      },
    );

    _syncBrowserNodes();
    _syncTerminalSnapshots();
    unawaited(_browserWorkspace.loadPersisted());
    widget.pushController?.attachTapHandler(_navigationCoordinator.handlePushTap);
    widget.liveActivityController?.attachDeepLinkHandler(_handleDeepLink);
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted) return;
      _mountAlertOverlay();
      widget.pushController?.start();
      unawaited(widget.liveActivityController?.load());
      unawaited(widget.roomController.init());
    });
    widget.roomController.addListener(_onRoomControllerChanged);
    widget.workspaceController.addListener(_onWorkspaceControllerChanged);
    widget.lockController.addListener(_onLockControllerChanged);
    _inboxCoordinator.sync();
    _watchCoordinator.sync();
  }

  @override
  void didUpdateWidget(covariant AppShell oldWidget) {
    super.didUpdateWidget(oldWidget);
    var resyncWatch = false;
    var deferAlertSync = false;
    var deferOverlayRebuild = false;

    if (oldWidget.alertController != widget.alertController) {
      if (_ownsAlertController) {
        _alertController.dispose();
      }
      _initAlertController();
      deferAlertSync = true;
      deferOverlayRebuild = true;
    }

    if (oldWidget.composeDraftStore != widget.composeDraftStore) {
      if (_ownsComposeDraftStore) {
        _composeDraftStore.dispose();
      }
      _initComposeDraftStore();
    }

    if (oldWidget.browserWorkspace != widget.browserWorkspace ||
        oldWidget.socksSyncCoordinator != widget.socksSyncCoordinator) {
      if (_ownsSocksSyncCoordinator) {
        _socksSyncCoordinator.dispose();
      }
      if (_ownsBrowserWorkspace) {
        _browserWorkspace.dispose();
      }
      _initBrowserAndSocks();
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
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          _syncBrowserNodes();
          _syncTerminalSnapshots();
        }
      });
      _socksSyncCoordinator.sync();
      deferAlertSync = true;
      resyncWatch = true;
    }
    if (oldWidget.workspaceController != widget.workspaceController) {
      oldWidget.workspaceController.removeListener(
        _onWorkspaceControllerChanged,
      );
      widget.workspaceController.addListener(_onWorkspaceControllerChanged);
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
    if (oldWidget.resumeCoordinator != widget.resumeCoordinator) {
      _detachResumeCoordinator();
      _attachResumeCoordinator();
      resyncWatch = true;
    } else if (_ownedResumeCoordinator != null) {
      _ownedResumeCoordinator!.update(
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
    _inboxCoordinator.dispose();
    _detachResumeCoordinator();
    widget.pushController?.detachTapHandler(
      _navigationCoordinator.handlePushTap,
    );
    widget.liveActivityController?.detachDeepLinkHandler(_handleDeepLink);
    _alertOverlayEntry?.remove();
    _alertOverlayEntry?.dispose();
    _alertOverlayEntry = null;
    if (_ownsAlertController) {
      _alertController.dispose();
    }
    if (_ownsComposeDraftStore) {
      _composeDraftStore.dispose();
    }
    widget.roomController.removeListener(_onRoomControllerChanged);
    widget.workspaceController.removeListener(_onWorkspaceControllerChanged);
    widget.lockController.removeListener(_onLockControllerChanged);
    if (_ownsSocksSyncCoordinator) {
      _socksSyncCoordinator.dispose();
    } else {
      _socksSyncCoordinator.stopProxy();
    }
    if (_ownsBrowserWorkspace) {
      _browserWorkspace.dispose();
    }
    super.dispose();
  }

  void _attachResumeCoordinator() {
    final parentCoordinator = widget.resumeCoordinator;
    if (parentCoordinator != null) {
      _resumeCoordinator = parentCoordinator;
    } else {
      final owned = AppResumeCoordinator(
        roomController: widget.roomController,
        workspaceController: widget.workspaceController,
        socksProxy: widget.socksProxy,
        dialLibrary: widget.dialLibrary,
        resetRelay: widget.resetRelay,
        pushController: widget.pushController,
        liveActivityController: widget.liveActivityController,
        latencyTracker: widget.latencyTracker,
      );
      _ownedResumeCoordinator = owned;
      _resumeCoordinator = owned;
      WidgetsBinding.instance.addObserver(this);
    }
    _resumeCoordinator.attachShell(
      onBackground: _handleAppBackground,
      onResumedAfterReset: _handleAppResumedAfterReset,
      onSocksEndpointChanged: _onSocksEndpointChanged,
    );
  }

  void _detachResumeCoordinator() {
    _resumeCoordinator.detachShell(
      onBackground: _handleAppBackground,
      onResumedAfterReset: _handleAppResumedAfterReset,
      onSocksEndpointChanged: _onSocksEndpointChanged,
    );
    final owned = _ownedResumeCoordinator;
    if (owned != null) {
      WidgetsBinding.instance.removeObserver(this);
      owned.dispose();
      _ownedResumeCoordinator = null;
    }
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

  void _onWorkspaceControllerChanged() {
    if (_navigationCoordinator.isPreparingTerminalSession) return;
    _dismissWatchedTargetAlert();
    _inboxCoordinator.maybeAutoReadViewedTab();
  }

  void _onRoomControllerChanged() {
    final status = widget.roomController.status;
    if (_lastRoomStatus != RoomStatus.loading &&
        _lastRoomStatus != RoomStatus.needsSetup &&
        status == RoomStatus.needsSetup) {
      _composeDraftStore.clear().ignore();
      _navigationCoordinator.resetInboxFilter();
    }
    _lastRoomStatus = status;
    _syncBrowserNodes();
    _syncTerminalSnapshots();
    _socksSyncCoordinator.sync();
    _inboxCoordinator.sync();
    _syncInAppAlerts();
    _inboxCoordinator.maybeAutoReadViewedTab();
    _navigationCoordinator.flushPendingPushTap();
    _watchCoordinator.sync(
      allowBypassBackoff: widget.roomController.status == RoomStatus.ready,
    );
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
    return session.activeTab?.id == tab ||
        session.effectiveActiveTabId == tab;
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
    _ownedResumeCoordinator?.handleLifecycleState(state);
  }

  String get _effectiveRelayHostKey => widget.relayHostKey.isNotEmpty
      ? widget.relayHostKey
      : widget.roomController.relay.hostKey;

  bool _hasOpenWork() =>
      widget.workspaceController.sessions.isNotEmpty ||
      _browserWorkspace.tabCount > 0;

  TerminalSessionController? _sessionFor(RoomNode node) {
    final hostId = widget.roomController.hostFor(node).id;
    for (final session in widget.workspaceController.sessions) {
      if (session.host.id == hostId) {
        return session;
      }
    }
    return null;
  }

  bool _isSessionLive(RoomNode node) => _sessionFor(node) != null;

  void _endSession(RoomNode node) {
    final session = _sessionFor(node);
    if (session != null) {
      unawaited(widget.workspaceController.close(session));
    }
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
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
              onOpenDemo: tunnDemoEnabled
                  ? () => unawaited(_openDemo())
                  : null,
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
  }

  Widget _roomPage(RoomController controller) {
    final selectedTab = _navigationCoordinator.selectedTab;
    final inboxCount = _inboxCoordinator.badgeCount;
    return Scaffold(
      body: IndexedStack(
        index: selectedTab,
        children: [
          _buildInboxPage(controller),
          RoomPage(
            controller: controller,
            hasOpenWork: _hasOpenWork,
            sessionListenable: widget.workspaceController,
            isSessionLive: _isSessionLive,
            onEndSession: _endSession,
            palette: widget.themeController.palette,
            onOpenTerminal: _openTerminal,
            onOpenAppearance: _openAppearance,
            onOpenRoomInfo: () => unawaited(_openRoomInfo()),
            onLock: _lock,
            onDisconnect: _disconnect,
          ),
          if (selectedTab == 2)
            BrowserHubPage(
              workspace: _browserWorkspace,
              roomController: controller,
              hasOpenWork: _hasOpenWork,
              palette: widget.themeController.palette,
              onOpenBrowser: () => unawaited(_openBrowser()),
              onOpenAppearance: _openAppearance,
              onLock: _lock,
              onDisconnect: _disconnect,
              focusAddress: _navigationCoordinator.pendingBrowserHubFocus,
              onAddressFocused: _navigationCoordinator.consumeBrowserHubFocus,
            )
          else
            const SizedBox.shrink(),
        ],
      ),
      bottomNavigationBar: DecoratedBox(
        position: DecorationPosition.foreground,
        decoration: BoxDecoration(
          border: Border(
            top: BorderSide(
              color: Theme.of(context).colorScheme.outlineVariant,
            ),
          ),
        ),
        child: NavigationBar(
          key: const ValueKey('room-shell-nav-bar'),
          selectedIndex: selectedTab,
          onDestinationSelected: _navigationCoordinator.selectTab,
          destinations: [
            NavigationDestination(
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
            const NavigationDestination(
              key: ValueKey('nav-tab-room'),
              icon: Icon(Icons.dns_outlined),
              selectedIcon: Icon(Icons.dns_rounded),
              label: 'Room',
            ),
            const NavigationDestination(
              key: ValueKey('nav-tab-browser'),
              icon: Icon(Icons.explore_outlined),
              selectedIcon: Icon(Icons.explore_rounded),
              label: 'Browser',
            ),
          ],
        ),
      ),
    );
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
      onLock: _lock,
      onDisconnect: _disconnect,
      showPushDeniedHint: showDeniedHint,
      onOpenPushSettings: push == null
          ? null
          : () => unawaited(push.openSystemSettings()),
      onDismissPushDeniedHint: push?.dismissDeniedHint,
      clock: widget.clock,
      filter: _navigationCoordinator.inboxFilter,
      onFilterChanged: _navigationCoordinator.setInboxFilter,
    );
    if (push == null) {
      return buildPage(showDeniedHint: false);
    }
    return ListenableBuilder(
      listenable: push,
      builder: (context, _) => buildPage(showDeniedHint: push.showDeniedHint),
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
    final route = MaterialPageRoute<void>(
      builder: (_) => TerminalPage(
        workspace: widget.workspaceController,
        themeController: widget.themeController,
        sftpRepository: widget.sftpRepository,
        draftStore: _composeDraftStore,
        onOpenBrowserUrl: _openTerminalUrl,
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

  /// Opens [url] in the room Browser from a tap on a terminal-printed link:
  /// activate a tab for it, then push [BrowserPage] on top of the Terminal so
  /// Back returns straight to the terminal.
  void _openTerminalUrl(String url) {
    _browserWorkspace.newTab(url: url);
    unawaited(_openBrowser());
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
          sshRepository: widget.terminalRepository,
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
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => BrowserPage(
          workspace: _browserWorkspace,
          roomController: widget.roomController,
          palette: widget.themeController.palette,
          onExitToHub: _navigationCoordinator.exitBrowserToHub,
        ),
      ),
    );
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
    if (!mounted || !isInboxDeepLink(url)) return;
    _navigationCoordinator.navigateToInboxTab();
    if (widget.roomController.status != RoomStatus.needsSetup) {
      unawaited(widget.roomController.refreshSilently());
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
          netcheckProbe: widget.netcheckProbe ?? const _UnavailableNetcheckProbe(),
          pingProbe: widget.pingProbe ?? const _UnavailablePingProbe(),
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

  /// Locks the app at once; the terminal sessions are torn down in the
  /// background, so a stalled SSH close (a half-open socket after
  /// backgrounding) never delays the lock screen.
  void _lock() {
    widget.lockController.lock();
    unawaited(widget.workspaceController.closeAll());
  }

  /// Disconnects from the room: stops the room's SOCKS5 proxy and returns to
  /// onboarding at once (via [RoomController.disconnect], which persists the
  /// disconnected state), while every live terminal session and browser tab is
  /// torn down in the background so a slow SSH close never freezes the UI.
  Future<void> _disconnect() async {
    _socksSyncCoordinator.stopProxy();
    _composeDraftStore.clear().ignore();
    unawaited(widget.workspaceController.closeAll());
    unawaited(_browserWorkspace.closeAllTabs());
    await widget.roomController.disconnect();
  }
}

class _UnavailableNetcheckProbe implements NetcheckProbe {
  const _UnavailableNetcheckProbe();

  @override
  Future<NetcheckResult> run(String relay) =>
      Future<NetcheckResult>.error(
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
