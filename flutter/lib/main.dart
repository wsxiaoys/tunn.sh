import 'dart:async';
import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';
import 'package:markdown_engine_flutter/markdown_engine_flutter.dart';
import 'package:path_provider/path_provider.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/app/dev_preview_view_pool_channel.dart';
import 'package:tunn_app/app/socks_sync_coordinator.dart';
import 'package:tunn_app/core/domain/dev_preview_view_pool.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/native/tunn_native_library.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/ssh_client_factory.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/feedback/data/http_feedback_service.dart';
import 'package:tunn_app/features/feedback/data/platform_feedback_bridge.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/feedback/presentation/feedback_screenshot_host.dart';
import 'package:tunn_app/features/push/data/kv_live_activity_preferences.dart';
import 'package:tunn_app/features/push/data/native_push_relay_client.dart';
import 'package:tunn_app/features/push/data/pigeon_push_service.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/data/native_room_client.dart';
import 'package:tunn_app/features/room/data/native_room_management_service.dart';
import 'package:tunn_app/features/room/data/native_room_watch.dart';
import 'package:tunn_app/features/room/data/native_ssh_key_service.dart';
import 'package:tunn_app/features/room/data/netcheck_probe.dart';
import 'package:tunn_app/features/room/data/pairing_client.dart';
import 'package:tunn_app/features/room/data/ping_probe.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart';
import 'package:tunn_app/features/room/data/secure_room_repository.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/data/dart_ssh_sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/data/dart_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/data/kv_compose_draft_repository.dart';
import 'package:tunn_app/features/terminal/data/native_network_connectivity.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

void _logDiagEvent(TerminalEvent event) {
  debugPrint('[diag] ${jsonEncode(event.toJson())}');
}

Future<void> main() async {
  WidgetsFlutterBinding.ensureInitialized();
  unawaited(SystemChrome.setEnabledSystemUIMode(SystemUiMode.edgeToEdge));
  final appSupportDir = await getApplicationSupportDirectory();

  // Ad-hoc-signed macOS dev builds have no keychain entitlement, so the
  // data-protection keychain (the macOS default) is unavailable. Fall back to
  // the legacy keychain for local desktop testing.
  final secureStorage = FlutterSecureStorage(
    mOptions: defaultTargetPlatform == TargetPlatform.macOS
        ? const MacOsOptions(usesDataProtectionKeychain: false)
        : const MacOsOptions(),
  );
  // Only the Ed25519 identity stays in the Keychain; every other preference
  // goes through the JSON file store so rebuilds don't trigger a prompt per key.
  final kvStore = FileKvStore.inDirectory(appSupportDir);
  final composeDraftStore = ComposeDraftStore(
    repository: KvComposeDraftRepository(kvStore),
  );
  final implicitView = WidgetsBinding.instance.platformDispatcher.implicitView;
  final windowSize = implicitView == null || implicitView.devicePixelRatio <= 0
      ? null
      : implicitView.physicalSize / implicitView.devicePixelRatio;
  final themeController = ThemeController(
    ThemePreferencesRepository(kvStore),
    windowSize: windowSize,
  );

  const TerminalEventSink? diagEventSink = kDebugMode ? _logDiagEvent : null;
  final latencyTracker = ResumeLatencyTracker(eventSink: diagEventSink);

  // The room-first client: an app-generated key in the Keychain, a live node
  // list from `ssh tunn.sh info --json`, and a two-hop terminal for each
  // node. The relay is addressed as a bastion, so the existing bastion
  // machinery drives both hops.
  late final PushController pushController;
  late final LiveActivityController liveActivityController;
  Future<void> handleClearIdentity(
    RoomIdentity? identity,
    RelayConfig relay,
  ) async {
    try {
      await composeDraftStore.clear();
    } finally {
      try {
        await liveActivityController.handleClearIdentity(identity, relay);
      } finally {
        await pushController.handleClearIdentity(identity, relay);
      }
    }
  }

  // The embedded Go engine (`libtunn`), probed once so the dial bridge,
  // SOCKS5 bridge, room-watch bridge, and RoomAgentsBlob decoder all share the
  // same loaded library handle. Seed the default SSH dialer here so
  // SshClientFactory does not probe `libtunn` a second time on the main
  // isolate.
  final nativeLibrary = TunnNativeLibrary.tryLoad();
  final socksLibrary = nativeLibrary?.socks;
  final BrowserSocksProxy? socksProxy = socksLibrary == null
      ? null
      : TunnSocksProxy(socksLibrary);
  final dialLibrary = nativeLibrary?.dial;
  final agentsDecoder = CryptoRoomAgentsDecoder(backend: dialLibrary);

  final roomRepository = SecureRoomRepository(
    secureStorage,
    kvStore,
    NativeSshKeyService(dialLibrary?.ed25519Generate),
    onClearIdentity: handleClearIdentity,
  );
  final RoomController roomController = RoomController(
    roomRepository,
    // Runs `info --json` over the embedded engine's pooled relay connection,
    // so a room refresh reuses the same warm relay connection a terminal open
    // uses. The engine is the only production room client: a build without it
    // fails loudly rather than falling back to a cold SSH handshake.
    NativeRoomClient(),
    pairingClient: dialLibrary == null
        ? null
        : NativePairingClient(dialLibrary),
    agentsDecoder: agentsDecoder,
  );
  final roomManagementService = NativeRoomManagementService(
    roomController: roomController,
    repository: roomRepository,
  );
  final pushService = PigeonPushService();
  final pushRelayClient = NativePushRelayClient();
  pushController = PushController(
    pushService: pushService,
    relayClient: pushRelayClient,
    roomController: roomController,
    latencyTracker: latencyTracker,
    agentsDecoder: agentsDecoder,
  );
  liveActivityController = LiveActivityController(
    pushService: pushService,
    relayClient: pushRelayClient,
    roomController: roomController,
    preferences: KvLiveActivityPreferences(kvStore),
  );
  roomController.setOnUnpair(handleClearIdentity);

  RoomTarget? resolveBastionHost(String id) =>
      roomController.isRelayHost(id) ? roomController.relayHost : null;

  configureDefaultTunnDial(
    dialLibrary == null ? null : NativeTunnDial(dialLibrary),
  );
  final RoomWatchSource? roomWatch = dialLibrary == null
      ? null
      : NativeRoomWatch(dialLibrary);

  final networkConnectivity = NativeNetworkConnectivity(
    onInterfacesChanged: dialLibrary?.setNetworkInterfaces,
  );
  if (dialLibrary != null) {
    networkConnectivity.startInterfaceSync();
  }
  final terminalRepository = DartSshTerminalRepository(
    resolveBastionHost: resolveBastionHost,
    eventSink: diagEventSink,
  );
  final workspaceController = TerminalWorkspaceController(
    terminalRepository,
    eventSink: diagEventSink,
    latencyTracker: latencyTracker,
  );
  final sftpRepository = DartSshSftpRepository(
    resolveBastionHost: resolveBastionHost,
  );

  // The Browser's bookmarks and recent URLs, so pinning a dev URL survives an
  // app restart.
  final BrowserStorage browserStorage = BrowserStorageRepository(kvStore);
  final InboxRepository inboxRepository = KvInboxRepository(kvStore);

  late final DevPreviewViewPool devPreviewViewPool;
  final devPreviewViewPoolChannel = DevPreviewViewPoolChannel(
    onViewDead: (tabId) => devPreviewViewPool.markViewDead(tabId),
  );
  devPreviewViewPool = DevPreviewViewPool(
    releaseView: devPreviewViewPoolChannel.releaseView,
    releaseAllViews: devPreviewViewPoolChannel.releaseAllViews,
  );

  late final SocksSyncCoordinator socksSyncCoordinator;
  final systemVpnService = PigeonSystemVpnService();
  final browserWorkspace = BrowserWorkspaceController(
    startProxy: () => socksSyncCoordinator.ensureProxy(),
    socksProxy: socksProxy,
    systemVpn: systemVpnService,
    buildVpnStartConfig: (exitNode) =>
        socksSyncCoordinator.buildVpnStartConfig(exitNode),
    storage: browserStorage,
    devPreviewViews: devPreviewViewPool,
  );
  socksSyncCoordinator = SocksSyncCoordinator(
    roomController: roomController,
    browserWorkspace: browserWorkspace,
    socksProxy: socksProxy,
  );
  final alertController = InAppAlertController();
  const NetcheckProbe netcheckProbe = IsolateNetcheckProbe();
  const PingProbe pingProbe = IsolatePingProbe();
  final debugLogStore = DebugLogStore.persistent(
    kvStore: kvStore,
    configureNative: dialLibrary == null
        ? null
        : (dir, enabled) =>
              dialLibrary.configureDebugLog(dir: dir, enabled: enabled),
    clearNative: dialLibrary?.clearDebugLog,
    configureExtraNative: (enabled) =>
        systemVpnService.configureTunnelDebugLog(enabled: enabled),
    clearExtraNative: systemVpnService.clearTunnelDebugLog,
  );

  unawaited(themeController.load());
  unawaited(composeDraftStore.load());
  unawaited(debugLogStore.load());
  unawaited(liveActivityController.load());
  // Load the TeX math font and prime the Mermaid registry off the UI thread,
  // so the first reply with math or a diagram does not render cold.
  unawaited(MarkdownBuiltInRenderers.warmUp());

  runApp(
    TunnApp(
      themeController: themeController,
      roomController: roomController,
      terminalRepository: terminalRepository,
      workspaceController: workspaceController,
      sftpRepository: sftpRepository,
      browserStorage: browserStorage,
      browserWorkspace: browserWorkspace,
      socksSyncCoordinator: socksSyncCoordinator,
      alertController: alertController,
      inboxRepository: inboxRepository,
      composeDraftStore: composeDraftStore,
      socksProxy: socksProxy,
      dialLibrary: dialLibrary,
      networkConnectivity: networkConnectivity,
      roomWatch: roomWatch,
      roomManagementService: roomManagementService,
      pushController: pushController,
      liveActivityController: liveActivityController,
      latencyTracker: latencyTracker,
      netcheckProbe: netcheckProbe,
      pingProbe: pingProbe,
      debugLogStore: debugLogStore,
    ),
  );
}

class TunnApp extends StatefulWidget {
  const TunnApp({
    required this.themeController,
    required this.roomController,
    required this.terminalRepository,
    required this.workspaceController,
    required this.sftpRepository,
    required this.browserStorage,
    this.browserWorkspace,
    this.socksSyncCoordinator,
    this.alertController,
    this.inboxRepository,
    this.composeDraftStore,
    this.socksProxy,
    this.dialLibrary,
    this.networkConnectivity,
    this.resetRelay,
    this.roomWatch,
    this.roomManagementService,
    this.pushController,
    this.liveActivityController,
    this.latencyTracker,
    this.netcheckProbe,
    this.pingProbe,
    this.debugLogStore,
    this.feedbackService,
    this.screenshotSignal,
    super.key,
  });

  final ThemeController themeController;
  final RoomController roomController;
  final SshTerminalRepository terminalRepository;
  final TerminalWorkspaceController workspaceController;
  final SftpRepository sftpRepository;

  /// The Browser's bookmark / recent-URL persistence.
  final BrowserStorage browserStorage;

  /// Optional pre-constructed Browser workspace (created in `main`).
  final BrowserWorkspaceController? browserWorkspace;

  /// Optional pre-constructed SOCKS5 sync coordinator (created in `main`).
  final SocksSyncCoordinator? socksSyncCoordinator;

  /// Optional pre-constructed in-app alert controller (created in `main`).
  final InAppAlertController? alertController;

  /// Per-room persistent Inbox storage.
  final InboxRepository? inboxRepository;

  /// Persisted per-(node, tab) terminal compose drafts.
  final ComposeDraftStore? composeDraftStore;

  /// The room's SOCKS5 proxy for the standalone Browser, or null when the
  /// embedded engine is absent.
  final BrowserSocksProxy? socksProxy;

  /// The embedded dial engine, or null when this build has no engine. Used to
  /// drop pooled relay connections on a foreground resume.
  final TunnDialBackend? dialLibrary;

  /// Native OS network path change stream, used by [AppResumeCoordinator] to
  /// reset pooled relay and SOCKS5 connections on foreground Wi-Fi <-> 5G roams.
  final NetworkConnectivity? networkConnectivity;

  /// Optional override for dropping pooled relay connections on foreground
  /// resume (used in tests to verify async resume ordering without FFI).
  final Future<void> Function()? resetRelay;

  /// Live `info --json --watch` source, or null when the embedded engine is
  /// absent.
  final RoomWatchSource? roomWatch;

  /// Optional in-app room management service wired into [AppShell].
  final RoomManagementService? roomManagementService;

  /// Push registration, shared Keychain sync, and notification tap coordinator.
  final PushController? pushController;

  /// Opt-in Live Activity (iOS) / Live Status (Android) coordinator.
  final LiveActivityController? liveActivityController;

  /// Optional structured latency diagnostics tracker (`t0`–`t4`).
  final ResumeLatencyTracker? latencyTracker;

  /// The local NAT/edge probe the Room info page runs.
  final NetcheckProbe? netcheckProbe;

  /// The per-node four-route probe the Room info page runs.
  final PingProbe? pingProbe;

  /// Shared debug-log store for Room info and Feedback; defaults to a local
  /// [DebugLogStore.mock] when omitted (e.g. in widget tests).
  final DebugLogStore? debugLogStore;

  /// Optional feedback upload service (defaults to [HttpFeedbackService]).
  final FeedbackService? feedbackService;

  /// Optional native screenshot signal (defaults to [PlatformFeedbackBridge]).
  final ScreenshotSignal? screenshotSignal;

  @override
  State<TunnApp> createState() => _TunnAppState();
}

class _TunnAppState extends State<TunnApp> with WidgetsBindingObserver {
  late final AppResumeCoordinator _resumeCoordinator;
  DebugLogStore? _ownedDebugLogStore;
  final GlobalKey<NavigatorState> _navigatorKey = GlobalKey<NavigatorState>();
  final GlobalKey<FeedbackScreenshotHostState> _feedbackHostKey =
      GlobalKey<FeedbackScreenshotHostState>();
  late final FeedbackService _defaultFeedbackService = HttpFeedbackService();
  late final ScreenshotSignal _defaultScreenshotSignal =
      PlatformFeedbackBridge();

  DebugLogStore get _debugLogStore =>
      widget.debugLogStore ?? (_ownedDebugLogStore ??= DebugLogStore.mock());

  @override
  void initState() {
    super.initState();
    _resumeCoordinator = AppResumeCoordinator(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      socksProxy: widget.socksProxy,
      dialLibrary: widget.dialLibrary,
      resetRelay: widget.resetRelay,
      pushController: widget.pushController,
      liveActivityController: widget.liveActivityController,
      latencyTracker: widget.latencyTracker,
      connectivity: widget.networkConnectivity,
    );
    WidgetsBinding.instance.addObserver(this);
    widget.themeController.addListener(_syncTerminalPreferences);
    _syncTerminalPreferences();
  }

  @override
  void didUpdateWidget(covariant TunnApp oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.themeController != widget.themeController) {
      oldWidget.themeController.removeListener(_syncTerminalPreferences);
      widget.themeController.addListener(_syncTerminalPreferences);
      _syncTerminalPreferences();
    }
    _resumeCoordinator.update(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      socksProxy: widget.socksProxy,
      dialLibrary: widget.dialLibrary,
      resetRelay: widget.resetRelay,
      pushController: widget.pushController,
      liveActivityController: widget.liveActivityController,
      latencyTracker: widget.latencyTracker,
      connectivity: widget.networkConnectivity,
    );
  }

  void _syncTerminalPreferences() {
    widget.workspaceController.setEnterSequence(
      widget.themeController.terminalEnterSequence,
    );
    // Once a session exists, TerminalPage owns the effective Fit Width value:
    // the embedded tablet workspace always forces it on, while a
    // compact phone route follows the theme preference. Letting a late theme
    // notification (for example the initial preference load) write
    // `autoResize=false` here would release hc size control on an iPad session
    // and leave the remote pane stuck at its previous orientation's grid.
    if (!widget.themeController.isTabletShell ||
        !widget.workspaceController.hasSessions) {
      widget.workspaceController.setAutoResize(
        widget.themeController.terminalAutoResize,
      );
    }
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    _resumeCoordinator.handleLifecycleState(state);
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    widget.themeController.removeListener(_syncTerminalPreferences);
    _resumeCoordinator.dispose();
    _ownedDebugLogStore?.dispose();
    super.dispose();
  }

  String _buildRedactedDiagnostics() {
    final room = widget.roomController.room;
    final totalNodes = room?.nodes.length ?? 0;
    final onlineNodes = room?.nodes.where((n) => n.online).length ?? 0;
    final sessions = widget.workspaceController.sessions.length;
    final browserTabs = widget.browserWorkspace?.tabCount ?? 0;
    return 'room=${widget.roomController.status.name}, '
        'nodes=$onlineNodes/$totalNodes online, '
        'sessions=$sessions, '
        'browserTabs=$browserTabs';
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

  void _openFeedback() {
    unawaited(_feedbackHostKey.currentState?.openFeedbackSheet());
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: widget.themeController,
      builder: (context, _) {
        return MaterialApp(
          navigatorKey: _navigatorKey,
          title: 'tunn.sh',
          debugShowCheckedModeBanner: false,
          theme: AppTheme.build(
            brightness: Brightness.light,
            palette: widget.themeController.palette,
          ),
          darkTheme: AppTheme.build(
            brightness: Brightness.dark,
            palette: widget.themeController.palette,
          ),
          themeMode: widget.themeController.themeMode,
          builder: (context, child) {
            final overlayStyle = AppTheme.systemUiOverlayStyle(
              Theme.of(context).brightness,
            );
            SystemChrome.setSystemUIOverlayStyle(overlayStyle);
            return AnnotatedRegion<SystemUiOverlayStyle>(
              value: overlayStyle,
              child: FeedbackScreenshotHost(
                key: _feedbackHostKey,
                enabled: true,
                palette: widget.themeController.palette,
                feedbackService:
                    widget.feedbackService ?? _defaultFeedbackService,
                screenshotSignal:
                    widget.screenshotSignal ?? _defaultScreenshotSignal,
                navigatorKey: _navigatorKey,
                diagnosticsBuilder: _buildRedactedDiagnostics,
                debugLogAttachmentBuilder: _buildDebugLogAttachment,
                child: child ?? const SizedBox.shrink(),
              ),
            );
          },
          home: ListenableBuilder(
            listenable: widget.roomController,
            builder: (context, _) {
              return AppShell(
                roomController: widget.roomController,
                terminalRepository: widget.terminalRepository,
                workspaceController: widget.workspaceController,
                themeController: widget.themeController,
                sftpRepository: widget.sftpRepository,
                browserStorage: widget.browserStorage,
                deps: AppShellDeps(
                  controllers: AppShellControllers(
                    browserWorkspace: widget.browserWorkspace,
                    socksSyncCoordinator: widget.socksSyncCoordinator,
                    alertController: widget.alertController,
                    composeDraftStore: widget.composeDraftStore,
                    resumeCoordinator: _resumeCoordinator,
                    debugLogStore: _debugLogStore,
                  ),
                  inboxRepository: widget.inboxRepository,
                  socksProxy: widget.socksProxy,
                  dialLibrary: widget.dialLibrary,
                  resetRelay: widget.resetRelay,
                  roomWatch: widget.roomWatch,
                  roomManagementService: widget.roomManagementService,
                  pushController: widget.pushController,
                  liveActivityController: widget.liveActivityController,
                  latencyTracker: widget.latencyTracker,
                  netcheckProbe: widget.netcheckProbe,
                  pingProbe: widget.pingProbe,
                  feedbackService: widget.feedbackService,
                  screenshotSignal:
                      widget.screenshotSignal ?? _defaultScreenshotSignal,
                  onSendFeedback: _openFeedback,
                ),
              );
            },
          ),
        );
      },
    );
  }
}
