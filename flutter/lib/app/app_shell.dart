import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/app/dev_preview_view_pool_channel.dart';
import 'package:tunn_app/app/dial_recorder_feedback.dart';
import 'package:tunn_app/app/inbox_coordinator.dart';
import 'package:tunn_app/app/room_watch_coordinator.dart';
import 'package:tunn_app/app/share_to_agent_coordinator.dart';
import 'package:tunn_app/app/shell_bottom_nav_bar.dart';
import 'package:tunn_app/app/shell_navigation_coordinator.dart';
import 'package:tunn_app/app/socks_sync_coordinator.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/demo_mode.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/dev_preview_view_pool.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/platform/share_handoff_service.dart';
import 'package:tunn_app/core/presentation/theme_sheet.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_banner.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_hub_sheet.dart';
import 'package:tunn_app/features/browser/presentation/widgets/network_sheet.dart';
import 'package:tunn_app/features/demo/presentation/demo_terminal_page.dart';
import 'package:tunn_app/features/feedback/data/http_feedback_service.dart';
import 'package:tunn_app/features/feedback/data/platform_feedback_bridge.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/feedback/presentation/feedback_screenshot_host.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/live_activity_section.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/data/tunn_dial_probe.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/dial_recorder.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_page.dart';
import 'package:tunn_app/features/room/presentation/inbox_page.dart';
import 'package:tunn_app/features/room/presentation/network_diagnostics_page.dart';
import 'package:tunn_app/features/room/presentation/onboarding_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_info_page.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/sftp/data/demo_sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart' show SftpUploadFile;
import 'package:tunn_app/features/terminal/data/demo_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_float_route.dart';
import 'package:vt/vt.dart' show VtKey;

part 'app_shell_alerts.dart';
part 'app_shell_inbox.dart';
part 'app_shell_lifecycle.dart';
part 'app_shell_pages.dart';
part 'app_shell_routes.dart';
part 'app_shell_support.dart';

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

  /// Shared debug-log store for Network diagnostics and Feedback; defaults to a local
  /// [DebugLogStore.mock] when omitted.
  final DebugLogStore? debugLogStore;
}

/// Explicit arguments of one shell `_openTerminal` call, captured before
/// `ShellNavigationCoordinator.prepareTerminalSession` derives fallback blocked
/// state from the node's live agent snapshot.
typedef TerminalOpenCall = ({
  RoomNode node,
  String? initialTabId,
  bool expectBlocked,
  String? previewSnippet,
  String? previewTimestamp,
  AgentState? previewAlertState,
});

/// Optional dependencies and configuration for [AppShell].
class AppShellDeps {
  const AppShellDeps({
    this.controllers = const AppShellControllers(),
    this.inboxRepository,
    this.socksProxy,
    this.dialLibrary,
    this.resetRelay,
    this.roomWatch,
    this.roomManagementService,
    this.pushController,
    this.liveActivityController,
    this.latencyTracker,
    this.netcheckProbe,
    this.pingProbe,
    this.feedbackService,
    this.screenshotSignal,
    this.onSendFeedback,
    this.shareHandoffService,
    this.relayHostKey = '',
    this.clock = DateTime.now,
    this.alertAutoDismissAfter = const Duration(seconds: 5),
    this.onTerminalOpenObserved,
  });

  /// Test-only observer invoked at the top of `_openTerminal` with the explicit
  /// arguments the caller passed. Unlike the resulting session state, this is
  /// not masked by `prepareTerminalSession` deriving blocked state from
  /// `RoomNode.agents`, so a test can pin that a caller (e.g. an Inbox item
  /// tap) actually propagated `expectBlocked`.
  @visibleForTesting
  final void Function(TerminalOpenCall call)? onTerminalOpenObserved;

  /// Optional pre-constructed controllers borrowed from the parent; any omitted
  /// controller is created, owned, and disposed by [AppShell].
  final AppShellControllers controllers;

  /// Where per-room Inbox reminders are persisted across app restarts.
  /// Keeps entries in memory when omitted (e.g. in widget tests).
  final InboxRepository? inboxRepository;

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

  /// Optional in-app room management service (create room, invites, node/device
  /// management, close room). When null, room management UI stays hidden.
  final RoomManagementService? roomManagementService;

  /// Optional push coordinator handling APNs registration, shared Keychain
  /// sync, tap routing, and the passive denied-permission Inbox hint.
  final PushController? pushController;

  /// Optional opt-in Live Activity (iOS) / Live Status (Android) controller.
  final LiveActivityController? liveActivityController;

  /// Optional structured latency diagnostics tracker (`t0`–`t4`) shared across
  /// push taps, foreground resume, SSH connects, tab switches, and keypad UI.
  final ResumeLatencyTracker? latencyTracker;

  /// The local NAT/edge probe the Network diagnostics page runs. Wired in `main.dart`
  /// and injectable for tests.
  final NetcheckProbe? netcheckProbe;

  /// The per-node four-route probe the Network diagnostics page runs. Wired in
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

  /// Optional OS share handoff service (Android Share Intent / iOS Share
  /// Extension); defaults to [PlatformShareHandoffService].
  final ShareHandoffService? shareHandoffService;

  /// Optional override for the relay's pinned `authorized_keys` line (primarily
  /// for tests and demos). When empty (the production default), coordinators
  /// read the live `roomController.relay.hostKey` synchronously.
  final String relayHostKey;

  /// Injectable clock for Inbox relative timestamps (for tests).
  final DateTime Function() clock;

  /// Auto-dismiss duration for floating in-app agent alert banners when
  /// [AppShellControllers.alertController] is owned by [AppShell].
  final Duration alertAutoDismissAfter;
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
    required this.sftpRepository,
    required this.browserStorage,
    this.deps = const AppShellDeps(),
    super.key,
  });

  final RoomController roomController;
  final SshTerminalRepository terminalRepository;
  final TerminalWorkspaceController workspaceController;
  final ThemeController themeController;
  final SftpRepository sftpRepository;

  /// Where the Browser's bookmarks and recent URLs are persisted, so they
  /// survive an app restart.
  final BrowserStorage browserStorage;

  /// Optional dependencies and configuration for [AppShell].
  final AppShellDeps deps;

  @override
  State<AppShell> createState() => _AppShellState();
}

class _AppShellState extends State<AppShell> with WidgetsBindingObserver {
  bool _terminalPageOpen = false;
  bool _browserPageOpen = false;
  bool _sendingBrowserComments = false;
  TerminalSendCommentsPrompt? _terminalCommentSender;
  bool _webHubSheetOpen = false;
  bool _demoPageOpen = false;
  bool _roomInfoPageOpen = false;
  bool _networkDiagnosticsPageOpen = false;
  bool _dialRecorderPageOpen = false;
  bool _pairingConfirmDialogOpen = false;

  late final _OwnedSlot<InAppAlertController> _alertSlot =
      _OwnedSlot<InAppAlertController>(
        create: () => InAppAlertController(
          autoDismissAfter: widget.deps.alertAutoDismissAfter,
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
            socksProxy: widget.deps.socksProxy,
            buildVpnStartConfig: (exitNode) =>
                _socksSyncCoordinator.buildVpnStartConfig(exitNode),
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
          socksProxy: widget.deps.socksProxy,
          relayHostKey: widget.deps.relayHostKey,
        ),
        onAttachBorrowed: (coordinator) => coordinator.update(
          roomController: widget.roomController,
          browserWorkspace: _browserWorkspace,
          socksProxy: widget.deps.socksProxy,
          relayHostKey: widget.deps.relayHostKey,
        ),
        disposeOwned: (coordinator) => coordinator.dispose(),
        onReleaseBorrowed: (coordinator) => coordinator.stopProxy(),
      );

  late final _OwnedSlot<AppResumeCoordinator> _resumeSlot =
      _OwnedSlot<AppResumeCoordinator>(
        create: () => AppResumeCoordinator(
          roomController: widget.roomController,
          workspaceController: widget.workspaceController,
          socksProxy: widget.deps.socksProxy,
          dialLibrary: widget.deps.dialLibrary,
          resetRelay: widget.deps.resetRelay,
          pushController: widget.deps.pushController,
          liveActivityController: widget.deps.liveActivityController,
          latencyTracker: widget.deps.latencyTracker,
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
  String? _lastRoomName;
  late int _lastLiveSnapshotVersion;
  Map<String, List<RoomAgent>> _lastLiveNodeAgentsMap = const {};

  late final RoomWatchCoordinator _watchCoordinator;
  late final InboxCoordinator _inboxCoordinator;
  late final ShellNavigationCoordinator _navigationCoordinator;
  late final ShareToAgentCoordinator _shareCoordinator;
  RoomManagementController? _managementController;
  late final ShareHandoffService _defaultShareHandoffService =
      PlatformShareHandoffService();
  final ValueNotifier<List<BlockedAgentTarget>> _blockedTargets =
      ValueNotifier<List<BlockedAgentTarget>>(const <BlockedAgentTarget>[]);
  final ValueNotifier<String> _terminalBackTooltip = ValueNotifier<String>(
    'Room',
  );

  OverlayEntry? _alertOverlayEntry;
  Route<void>? _terminalRoute;
  Route<void>? _browserRoute;
  String? _pendingPairingDeepLink;
  NetworkDiagnosticDeepLink? _pendingDiagnosticDeepLink;
  String? _activeFloatingBrowserNodeId;
  final GlobalKey<FeedbackScreenshotHostState> _feedbackHostKey =
      GlobalKey<FeedbackScreenshotHostState>();
  late final FeedbackService _defaultFeedbackService = HttpFeedbackService();
  late final ScreenshotSignal _defaultScreenshotSignal =
      PlatformFeedbackBridge();

  @override
  void initState() {
    super.initState();
    _alertSlot.init(widget.deps.controllers.alertController);
    _composeDraftSlot.init(widget.deps.controllers.composeDraftStore);
    _debugLogSlot.init(widget.deps.controllers.debugLogStore);
    _lastRoomStatus = widget.roomController.status;
    _lastRoomName = widget.roomController.room?.room;
    _lastLiveSnapshotVersion = widget.roomController.liveSnapshotVersion;
    _browserWorkspaceSlot.init(widget.deps.controllers.browserWorkspace);
    _socksSyncSlot.init(widget.deps.controllers.socksSyncCoordinator);
    _resumeSlot.init(widget.deps.controllers.resumeCoordinator);

    _watchCoordinator = RoomWatchCoordinator(
      roomController: widget.roomController,
      canWatch: () => _resumeCoordinator.isForeground && !_demoPageOpen,
      source: widget.deps.roomWatch,
      relayHostKey: widget.deps.relayHostKey,
    );

    _inboxCoordinator = InboxCoordinator(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      isTerminalActivelyViewed: () =>
          _resumeCoordinator.isForeground &&
          _terminalPageOpen &&
          !_browserPageOpen &&
          !_roomInfoPageOpen &&
          !_networkDiagnosticsPageOpen &&
          !_dialRecorderPageOpen,
      repository: widget.deps.inboxRepository,
      pushController: widget.deps.pushController,
      clock: widget.deps.clock,
    );

    _navigationCoordinator = ShellNavigationCoordinator(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      alertController: _alertController,
      pushController: widget.deps.pushController,
      latencyTracker: widget.deps.latencyTracker,
      isActive: () => mounted,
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
      shareHandoffService:
          widget.deps.shareHandoffService ?? _defaultShareHandoffService,
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      sftpRepository: widget.sftpRepository,
      themeController: widget.themeController,
      contextProvider: () => mounted ? context : null,
      openTerminalForNode: _openTerminalForShare,
      clock: widget.deps.clock,
    );

    final mgmtService = widget.deps.roomManagementService;
    if (mgmtService != null) {
      _managementController = RoomManagementController(
        service: mgmtService,
        clock: widget.deps.clock,
      );
      unawaited(_managementController!.restore());
    }

    _syncBrowserNodes();
    _syncTerminalSnapshots();
    _attachWorkspaceTabCloseHooks(widget.workspaceController);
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
      unawaited(widget.roomController.init());
    });
    widget.roomController.addListener(_onRoomControllerChanged);
    widget.workspaceController.addListener(_onWorkspaceControllerChanged);
    widget.workspaceController.floatingWindows.addEvictionListener(
      _onFloatingItemEvicted,
    );
    _inboxCoordinator.addListener(_syncBlockedTargets);
    _inboxCoordinator.addListener(_syncTerminalBackTooltip);
    _navigationCoordinator.addListener(_syncTerminalBackTooltip);
    _inboxCoordinator.sync();
    _syncBlockedTargets();
    _syncTerminalBackTooltip();
    _watchCoordinator.sync();
  }

  @override
  void didUpdateWidget(covariant AppShell oldWidget) {
    super.didUpdateWidget(oldWidget);
    var resyncWatch = false;
    var resyncSocks = false;
    var deferAlertSync = false;
    var deferOverlayRebuild = false;

    if (_alertSlot.sync(widget.deps.controllers.alertController)) {
      deferAlertSync = true;
      deferOverlayRebuild = true;
    }

    _composeDraftSlot.sync(widget.deps.controllers.composeDraftStore);
    _debugLogSlot.sync(widget.deps.controllers.debugLogStore);

    if (oldWidget.deps.controllers.browserWorkspace !=
            widget.deps.controllers.browserWorkspace ||
        oldWidget.deps.controllers.socksSyncCoordinator !=
            widget.deps.controllers.socksSyncCoordinator) {
      _socksSyncSlot.releaseForRebind();
      _browserWorkspaceSlot.releaseForRebind();
      _browserWorkspaceSlot.init(widget.deps.controllers.browserWorkspace);
      _socksSyncSlot.init(widget.deps.controllers.socksSyncCoordinator);
      unawaited(_browserWorkspace.loadPersisted());
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          _syncBrowserNodes();
        }
      });
      resyncSocks = true;
    }

    _socksSyncCoordinator.update(
      roomController: widget.roomController,
      browserWorkspace: _browserWorkspace,
      socksProxy: widget.deps.socksProxy,
      relayHostKey: widget.deps.relayHostKey,
    );
    _inboxCoordinator.update(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      repository: widget.deps.inboxRepository,
      pushController: widget.deps.pushController,
      clock: widget.deps.clock,
    );
    _navigationCoordinator.update(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      alertController: _alertController,
      pushController: widget.deps.pushController,
      latencyTracker: widget.deps.latencyTracker,
    );
    _watchCoordinator.update(
      roomController: widget.roomController,
      source: widget.deps.roomWatch,
      relayHostKey: widget.deps.relayHostKey,
    );
    _shareCoordinator.update(
      shareHandoffService:
          widget.deps.shareHandoffService ?? _defaultShareHandoffService,
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      sftpRepository: widget.sftpRepository,
      themeController: widget.themeController,
      clock: widget.deps.clock,
    );

    if (oldWidget.roomController != widget.roomController ||
        oldWidget.deps.inboxRepository != widget.deps.inboxRepository) {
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
      final nextRoomName = widget.roomController.room?.room;
      final roomSwitched =
          _lastRoomName != null &&
          nextRoomName != null &&
          nextRoomName != _lastRoomName;
      _lastRoomName = nextRoomName;
      _lastLiveSnapshotVersion = widget.roomController.liveSnapshotVersion;
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          if (roomSwitched) {
            _navigationCoordinator.resetRoomSection();
          }
          _syncLiveNodeAgents(force: true);
          _syncBrowserNodes();
          _syncTerminalSnapshots();
          _syncBlockedTargets();
          _syncTerminalBackTooltip();
        }
      });
      resyncSocks = true;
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
    if (_resumeSlot.sync(widget.deps.controllers.resumeCoordinator)) {
      resyncWatch = true;
    } else {
      _resumeSlot.ownedValue?.update(
        roomController: widget.roomController,
        workspaceController: widget.workspaceController,
        socksProxy: widget.deps.socksProxy,
        dialLibrary: widget.deps.dialLibrary,
        resetRelay: widget.deps.resetRelay,
        pushController: widget.deps.pushController,
        liveActivityController: widget.deps.liveActivityController,
        latencyTracker: widget.deps.latencyTracker,
      );
    }
    if (oldWidget.deps.pushController != widget.deps.pushController) {
      oldWidget.deps.pushController?.detachTapHandler(
        _navigationCoordinator.handlePushTap,
      );
      widget.deps.pushController?.attachTapHandler(
        _navigationCoordinator.handlePushTap,
      );
      widget.deps.pushController?.start();
    }
    if (oldWidget.deps.liveActivityController != widget.deps.liveActivityController) {
      oldWidget.deps.liveActivityController?.detachDeepLinkHandler(_handleDeepLink);
      widget.deps.liveActivityController?.attachDeepLinkHandler(_handleDeepLink);
      unawaited(widget.deps.liveActivityController?.load());
    }
    if (oldWidget.deps.roomWatch != widget.deps.roomWatch ||
        oldWidget.deps.relayHostKey != widget.deps.relayHostKey) {
      resyncWatch = true;
    }
    if (oldWidget.deps.roomManagementService !=
        widget.deps.roomManagementService) {
      _managementController?.dispose();
      final mgmtService = widget.deps.roomManagementService;
      if (mgmtService != null) {
        _managementController = RoomManagementController(
          service: mgmtService,
          clock: widget.deps.clock,
        );
        unawaited(_managementController!.restore());
      } else {
        _managementController = null;
      }
    }
    if (oldWidget.deps.socksProxy != widget.deps.socksProxy ||
        oldWidget.deps.relayHostKey != widget.deps.relayHostKey) {
      resyncSocks = true;
    }
    if (resyncWatch) {
      _watchCoordinator.sync();
    }
    if (resyncSocks) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          _socksSyncCoordinator.sync();
        }
      });
    }
  }

  @override
  void dispose() {
    _shareCoordinator.dispose();
    _managementController?.dispose();
    _managementController = null;
    _navigationCoordinator.removeListener(_syncTerminalBackTooltip);
    _navigationCoordinator.dispose();
    _watchCoordinator.dispose();
    _inboxCoordinator.removeListener(_syncBlockedTargets);
    _inboxCoordinator.removeListener(_syncTerminalBackTooltip);
    _inboxCoordinator.dispose();
    _blockedTargets.dispose();
    _terminalBackTooltip.dispose();
    _resumeSlot.dispose();
    widget.deps.pushController?.detachTapHandler(
      _navigationCoordinator.handlePushTap,
    );
    widget.deps.liveActivityController?.detachDeepLinkHandler(_handleDeepLink);
    _pendingPairingDeepLink = null;
    _pendingDiagnosticDeepLink = null;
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
    final workspace = _browserWorkspace;
    final browserRoute = _browserRoute;
    final floatingNodeId = _activeFloatingBrowserNodeId;
    if (_browserPageOpen && floatingNodeId != null) {
      scheduleMicrotask(() {
        if (browserRoute != null && browserRoute.isActive) return;
        unawaited(_cleanupUnfloatedBrowserTabs(workspace, floatingNodeId));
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
    if (!item.isBrowser || tabId == null || tabId.isEmpty) {
      return;
    }
    unawaited(_browserWorkspace.closeFloatingTab(tabId));
  }

  void _onRoomControllerChanged() {
    final status = widget.roomController.status;
    final liveSnapshotChanged =
        widget.roomController.liveSnapshotVersion != _lastLiveSnapshotVersion;
    _lastLiveSnapshotVersion = widget.roomController.liveSnapshotVersion;
    if (_lastRoomStatus != RoomStatus.loading &&
        _lastRoomStatus != RoomStatus.needsSetup &&
        status == RoomStatus.needsSetup) {
      _teardownRoomWorkspace();
    }
    final nextRoomName = widget.roomController.room?.room;
    if (_lastRoomName != null &&
        nextRoomName != null &&
        nextRoomName != _lastRoomName) {
      _navigationCoordinator.resetRoomSection();
    }
    _lastRoomName = nextRoomName;
    if (status == RoomStatus.needsSetup) {
      _managementController?.clearRoomState();
    } else if (widget.roomController.room != null) {
      unawaited(_managementController?.syncMembers());
    }
    _lastRoomStatus = status;
    _syncBrowserNodes();
    _syncTerminalSnapshots();
    _socksSyncCoordinator.sync();
    _inboxCoordinator.sync();
    _syncBlockedTargets();
    _syncTerminalBackTooltip();
    _syncInAppAlerts();
    _inboxCoordinator.maybeAutoReadViewedTab();
    _navigationCoordinator.flushPendingPushTap();
    _watchCoordinator.sync(
      allowBypassBackoff:
          widget.roomController.status == RoomStatus.ready &&
          liveSnapshotChanged,
    );
    final pendingPairingUrl = _pendingPairingDeepLink;
    if (pendingPairingUrl != null &&
        widget.roomController.identity != null &&
        status != RoomStatus.loading) {
      _pendingPairingDeepLink = null;
      _handlePairingDeepLink(pendingPairingUrl);
    }
    if (status == RoomStatus.needsSetup) {
      _pendingDiagnosticDeepLink = null;
    } else if (_pendingDiagnosticDeepLink != null &&
        widget.roomController.identity != null &&
        widget.roomController.room != null) {
      final pending = _pendingDiagnosticDeepLink;
      _pendingDiagnosticDeepLink = null;
      unawaited(_openDialRecorder(launch: pending));
    }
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

  void _syncTerminalBackTooltip() {
    final next = _navigationCoordinator.terminalBackDestinationLabel(
      inboxUnreadCount: _inboxCoordinator.badgeCount,
    );
    if (_terminalBackTooltip.value != next) {
      _terminalBackTooltip.value = next;
    }
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    _resumeSlot.ownedValue?.handleLifecycleState(state);
  }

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
              palette: widget.themeController.palette,
              onCreateRoom: onCreateRoom,
              onOpenDemo: tunnDemoEnabled ? () => unawaited(_openDemo()) : null,
            );
          case RoomStatus.connecting:
            final room = controller.room;
            if (room == null) {
              if (controller.isFinishingPairing) {
                return OnboardingPage(
                  controller: controller,
                  palette: widget.themeController.palette,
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

    return ListenableBuilder(
      listenable: widget.themeController,
      builder: (context, _) => FeedbackScreenshotHost(
        key: _feedbackHostKey,
        enabled: true,
        palette: widget.themeController.palette,
        feedbackService: widget.deps.feedbackService ?? _defaultFeedbackService,
        screenshotSignal: widget.deps.screenshotSignal ?? _defaultScreenshotSignal,
        diagnosticsBuilder: _buildRedactedDiagnostics,
        debugLogAttachmentBuilder: _buildDebugLogAttachment,
        child: content,
      ),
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
    final diagnostic = parseNetworkDiagnosticDeepLink(url);
    if (diagnostic != null) {
      if (widget.roomController.status == RoomStatus.needsSetup) {
        return;
      }
      if (widget.roomController.identity == null ||
          widget.roomController.room == null) {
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
    final controller = widget.roomController;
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
    if (_pairingConfirmDialogOpen || !mounted) return;
    _pairingConfirmDialogOpen = true;
    final currentRoom = widget.roomController.room?.room.trim() ?? '';
    final message = currentRoom.isNotEmpty
        ? 'You are currently connected to room "$currentRoom". '
              'Switching disconnects this room and closes your open terminal '
              'sessions and browser tabs.'
        : 'Switching disconnects your current room and closes your open '
              'terminal sessions and browser tabs.';
    final bool? confirmed;
    try {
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
    } finally {
      _pairingConfirmDialogOpen = false;
    }
    if (!mounted || confirmed != true) return;
    _teardownRoomWorkspace();
    await widget.roomController.disconnect();
    if (!mounted) return;
    Navigator.of(context).popUntil((route) => route.isFirst);
    unawaited(widget.roomController.pairWithLink(url));
  }
}
