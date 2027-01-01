import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';
import 'package:markdown_engine_flutter/markdown_engine_flutter.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/app/browser_view_pool_channel.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/browser_view_pool.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/native/tunn_ffi_isolate_ops.dart';
import 'package:tunn_app/core/native/tunn_native_library.dart';
import 'package:tunn_app/core/platform/pigeon_hardware_key_service.dart';
import 'package:tunn_app/core/platform/share_handoff_service.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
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
import 'package:tunn_app/features/push/domain/push_service.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/data/native_dial_probe.dart';
import 'package:tunn_app/features/room/data/native_room_client.dart';
import 'package:tunn_app/features/room/data/native_room_management_service.dart';
import 'package:tunn_app/features/room/data/native_room_watch.dart';
import 'package:tunn_app/features/room/data/native_ssh_key_service.dart';
import 'package:tunn_app/features/room/data/netcheck_probe.dart';
import 'package:tunn_app/features/room/data/pairing_client.dart';
import 'package:tunn_app/features/room/data/ping_probe.dart';
import 'package:tunn_app/features/room/data/pinned_nodes_repository.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart';
import 'package:tunn_app/features/room/data/secure_room_repository.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/dial_probe.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/pinned_nodes_repository.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';
import 'package:tunn_app/features/sftp/data/demo_sftp_repository.dart';
import 'package:tunn_app/features/sftp/data/native_ssh_sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/data/demo_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/data/kv_compose_draft_repository.dart';
import 'package:tunn_app/features/terminal/data/native_network_connectivity.dart';
import 'package:tunn_app/features/terminal/data/native_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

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

/// Bundle of local, network-free repositories and target for the in-app demo.
typedef DemoSessionRepositories = ({
  SshTerminalRepository terminalRepository,
  SftpRepository sftpRepository,
  RoomTarget target,
});

void _logDiagEvent(TerminalEvent event) {
  debugPrint('[diag] ${jsonEncode(event.toJson())}');
}

/// Single composition root for `TunnApp` and `AppShell`.
///
/// Constructs, wires, owns, and disposes the app's runtime controllers,
/// platform bridges (`BrowserViewPoolChannel`, `PigeonSystemVpnService`,
/// `NativeNetworkConnectivity`), and shared services so `TunnApp` and
/// `AppShell` never duplicate wiring or manage `_OwnedSlot` fallbacks.
class AppDependencies {
  AppDependencies._({
    required this.themeController,
    required this.roomController,
    required this.terminalRepository,
    required this.workspaceController,
    required this.sftpRepository,
    required this.browserStorage,
    required this.browserWorkspace,
    required this.alertController,
    required this.composeDraftStore,
    required this.debugLogStore,
    required this.resumeCoordinator,
    required this.feedbackService,
    required this.screenshotSignal,
    required this.shareHandoffService,
    required this.netcheckProbe,
    required this.pingProbe,
    required this.dialProbe,
    required this.createDemoRepositories,
    required this.clock,
    required this.relayHostKey,
    required this.inboxRepository,
    required this.pinnedNodesRepository,
    required this.socksProxy,
    required this.systemVpn,
    required this.networkConnectivity,
    required this.dialLibrary,
    required this.sshLibrary,
    required this.roomWatch,
    required this.roomManagementService,
    required this.roomManagementController,
    required this.pushController,
    required this.liveActivityController,
    required this.latencyTracker,
    required this.onTerminalOpenObserved,
    required this._disposers,
    this.browserViewPoolChannel,
    this.pushService,
  });

  /// Runs all identity-clear cleanup tasks concurrently, kicking off every
  /// task synchronously before awaiting so both [PushController] and
  /// [LiveActivityController] bump their epochs and enqueue their serialized
  /// RPC tails before `RoomController.disconnect()` yields to the event loop.
  ///
  /// Uses `Future.wait` (default `eagerError: false`) so error listeners are
  /// attached to all three futures immediately (avoiding unhandled async
  /// errors) while still waiting for every cleanup future to settle (so
  /// `RoomController.regenerateIdentity()` never deletes an outgoing hardware
  /// key while an unpair RPC is still in flight).
  @visibleForTesting
  static Future<void> clearIdentityCleanup({
    required ComposeDraftStore composeDraftStore,
    required LiveActivityController liveActivityController,
    required PushController pushController,
    required RoomIdentity? identity,
    required RelayConfig relay,
  }) async {
    final draftFuture = Future<void>.sync(composeDraftStore.clear);
    final liveFuture = Future<void>.sync(
      () => liveActivityController.handleClearIdentity(identity, relay),
    );
    final pushFuture = Future<void>.sync(
      () => pushController.handleClearIdentity(identity, relay),
    );
    await Future.wait<void>([draftFuture, liveFuture, pushFuture]);
  }

  /// Production composition root used by `main()`.
  factory AppDependencies.production({required Directory appSupportDir}) {
    final disposers = <void Function()>[];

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
    disposers.add(composeDraftStore.dispose);

    final themeController = ThemeController(
      ThemePreferencesRepository(kvStore),
    );
    disposers.add(themeController.dispose);

    const TerminalEventSink? diagEventSink = kDebugMode ? _logDiagEvent : null;
    final latencyTracker = ResumeLatencyTracker(eventSink: diagEventSink);

    late final PushController pushController;
    late final LiveActivityController liveActivityController;
    Future<void> handleClearIdentity(
      RoomIdentity? identity,
      RelayConfig relay,
    ) => AppDependencies.clearIdentityCleanup(
      composeDraftStore: composeDraftStore,
      liveActivityController: liveActivityController,
      pushController: pushController,
      identity: identity,
      relay: relay,
    );

    // The embedded Go engine (`libtunn`), probed once so the dial bridge,
    // SOCKS5 bridge, room-watch bridge, and RoomAgentsBlob decoder all share
    // the same loaded library handle and are wired explicitly via DI.
    final nativeLibrary = TunnNativeLibrary.tryLoad();
    final socksLibrary = nativeLibrary?.socks;
    final BrowserSocksProxy? socksProxy = socksLibrary == null
        ? null
        : TunnSocksProxy(socksLibrary);
    final dialLibrary = nativeLibrary?.dial;
    final sshLibrary = nativeLibrary?.ssh;
    final agentsDecoder = CryptoRoomAgentsDecoder(backend: dialLibrary);

    final hardwareKeyService = PigeonHardwareKeyService();

    final roomRepository = SecureRoomRepository(
      secureStorage,
      kvStore,
      NativeSshKeyService(dialLibrary?.ed25519Generate),
      hardwareKeyService: hardwareKeyService,
      onClearIdentity: handleClearIdentity,
    );
    final roomController = RoomController(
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
    disposers.add(roomController.dispose);

    final roomManagementService = NativeRoomManagementService(
      readRoom: () => roomController.room,
      readIdentity: () => roomController.identity,
      readRelay: () => roomController.relay,
      repository: roomRepository,
    );
    final pushService = PigeonPushService();
    disposers.add(pushService.dispose);
    final pushRelayClient = NativePushRelayClient();
    pushController = PushController(
      pushService: pushService,
      relayClient: pushRelayClient,
      roomController: roomController,
      latencyTracker: latencyTracker,
      agentsDecoder: agentsDecoder,
    );
    disposers.add(pushController.dispose);

    liveActivityController = LiveActivityController(
      pushService: pushService,
      relayClient: pushRelayClient,
      roomController: roomController,
      preferences: KvLiveActivityPreferences(kvStore),
    );
    disposers.add(liveActivityController.dispose);
    roomController.setOnUnpair(handleClearIdentity);

    final RoomWatchSource? roomWatch = dialLibrary == null
        ? null
        : NativeRoomWatch(dialLibrary);

    final networkConnectivity = NativeNetworkConnectivity(
      onInterfacesChanged: dialLibrary?.setNetworkInterfaces,
      onNat64PrefixChanged: dialLibrary?.setNetworkNat64Prefix,
    );
    if (dialLibrary != null &&
        defaultTargetPlatform == TargetPlatform.android) {
      networkConnectivity.startInterfaceSync();
    }
    disposers.add(() => unawaited(networkConnectivity.dispose()));

    final Future<void> Function()? resetRelay = dialLibrary == null
        ? null
        : () => resetRelayOffUiThread(dialLibrary);

    final sftpRepository = NativeSshSftpRepository(sshLibrary);
    final terminalRepository = NativeSshTerminalRepository(
      sshLibrary,
      openSharedSftp: sftpRepository.openShared,
      eventSink: diagEventSink,
    );
    final workspaceController = TerminalWorkspaceController(
      terminalRepository,
      eventSink: diagEventSink,
      latencyTracker: latencyTracker,
      resetRelay: resetRelay,
    );
    disposers.add(workspaceController.dispose);
    final BrowserStorage browserStorage = BrowserStorageRepository(kvStore);
    final InboxRepository inboxRepository = KvInboxRepository(kvStore);
    final PinnedNodesRepository pinnedNodesRepository = KvPinnedNodesRepository(
      kvStore,
    );

    final systemVpnService = PigeonSystemVpnService();
    disposers.add(systemVpnService.dispose);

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
    disposers.add(debugLogStore.dispose);

    return AppDependencies.create(
      themeController: themeController,
      roomController: roomController,
      terminalRepository: terminalRepository,
      workspaceController: workspaceController,
      sftpRepository: sftpRepository,
      browserStorage: browserStorage,
      composeDraftStore: composeDraftStore,
      debugLogStore: debugLogStore,
      inboxRepository: inboxRepository,
      pinnedNodesRepository: pinnedNodesRepository,
      socksProxy: socksProxy,
      systemVpn: systemVpnService,
      networkConnectivity: networkConnectivity,
      dialLibrary: dialLibrary,
      sshLibrary: sshLibrary,
      resetRelay: resetRelay,
      roomWatch: roomWatch,
      roomManagementService: roomManagementService,
      pushService: pushService,
      pushController: pushController,
      liveActivityController: liveActivityController,
      latencyTracker: latencyTracker,
      netcheckProbe: const IsolateNetcheckProbe(),
      pingProbe: const IsolatePingProbe(),
      extraDisposers: disposers,
    );
  }

  /// Single shared factory used by both [AppDependencies.production] and
  /// standalone `TunnApp` / `AppShell` widget tests.
  ///
  /// Any optional controller omitted by the caller is created, wired
  /// consistently (including `BrowserViewPoolChannel`, `systemVpn`,
  /// `networkConnectivity`, and `AppResumeCoordinator`), and registered for
  /// disposal by [dispose]. Caller-supplied instances remain owned by the
  /// caller.
  factory AppDependencies.create({
    required ThemeController themeController,
    required RoomController roomController,
    required SshTerminalRepository terminalRepository,
    required TerminalWorkspaceController workspaceController,
    required SftpRepository sftpRepository,
    required BrowserStorage browserStorage,
    BrowserWorkspaceController? browserWorkspace,
    InAppAlertController? alertController,
    ComposeDraftStore? composeDraftStore,
    DebugLogStore? debugLogStore,
    AppResumeCoordinator? resumeCoordinator,
    FeedbackService? feedbackService,
    ScreenshotSignal? screenshotSignal,
    ShareHandoffService? shareHandoffService,
    NetcheckProbe? netcheckProbe,
    PingProbe? pingProbe,
    DialProbe? dialProbe,
    DemoSessionRepositories Function()? createDemoRepositories,
    InboxRepository? inboxRepository,
    PinnedNodesRepository? pinnedNodesRepository,
    BrowserSocksProxy? socksProxy,
    SystemVpnService? systemVpn,
    NetworkConnectivity? networkConnectivity,
    TunnDialBackend? dialLibrary,
    TunnSshBackend? sshLibrary,
    Future<void> Function()? resetRelay,
    RoomWatchSource? roomWatch,
    RoomManagementService? roomManagementService,
    RoomManagementController? roomManagementController,
    PushService? pushService,
    PushController? pushController,
    LiveActivityController? liveActivityController,
    ResumeLatencyTracker? latencyTracker,
    String relayHostKey = '',
    DateTime Function() clock = DateTime.now,
    Duration alertAutoDismissAfter =
        InAppAlertController.defaultAutoDismissAfter,
    void Function(TerminalOpenCall call)? onTerminalOpenObserved,
    List<void Function()> extraDisposers = const <void Function()>[],
  }) {
    final disposers = <void Function()>[...extraDisposers];

    final Future<void> Function()? resolvedResetRelay =
        resetRelay ??
        (dialLibrary == null ? null : () => resetRelayOffUiThread(dialLibrary));
    if (resolvedResetRelay != null) {
      workspaceController.configureResetRelayIfUnset(resolvedResetRelay);
    }

    final resolvedAlert =
        alertController ??
        (() {
          final created = InAppAlertController(
            autoDismissAfter: alertAutoDismissAfter,
          );
          disposers.add(created.dispose);
          return created;
        })();

    final resolvedComposeDrafts =
        composeDraftStore ??
        (() {
          final created = ComposeDraftStore();
          disposers.add(created.dispose);
          return created;
        })();

    final resolvedDebugLog =
        debugLogStore ??
        (() {
          final created = DebugLogStore.mock();
          disposers.add(created.dispose);
          return created;
        })();

    BrowserViewPoolChannel? ownedPoolChannel;
    final resolvedBrowserWorkspace =
        browserWorkspace ??
        (() {
          late final BrowserViewPool pool;
          final channel = BrowserViewPoolChannel(
            onViewDead: (tabId) => pool.markViewDead(tabId),
          );
          ownedPoolChannel = channel;
          pool = BrowserViewPool(
            releaseView: channel.releaseView,
            releaseAllViews: channel.releaseAllViews,
          );
          final created = BrowserWorkspaceController(
            roomController: roomController,
            relayHostKey: relayHostKey,
            socksProxy: socksProxy,
            systemVpn: systemVpn,
            storage: browserStorage,
            browserViews: pool,
          );
          disposers.add(() {
            created.dispose();
            channel.dispose();
          });
          return created;
        })();

    final resolvedResume =
        resumeCoordinator ??
        (() {
          final created = AppResumeCoordinator(
            roomController: roomController,
            workspaceController: workspaceController,
            resumeSocksProxy:
                resolvedBrowserWorkspace.resumeSocksProxyInBackground,
            resetSocksProxy:
                resolvedBrowserWorkspace.resetSocksProxyInBackground,
            dialLibrary: dialLibrary,
            sshLibrary: sshLibrary,
            resetRelay: resetRelay,
            pushController: pushController,
            liveActivityController: liveActivityController,
            latencyTracker: latencyTracker,
            connectivity: networkConnectivity,
          );
          disposers.add(created.dispose);
          return created;
        })();

    final resolvedDialProbe =
        dialProbe ?? (sshLibrary == null ? null : NativeDialProbe(sshLibrary));

    final resolvedDemoFactory =
        createDemoRepositories ??
        () {
          const demoSftp = DemoSftpRepository();
          return (
            terminalRepository: DemoSshTerminalRepository(
              fallback: terminalRepository,
              sftpRepository: demoSftp,
            ),
            sftpRepository: demoSftp,
            target: demoRoomTarget,
          );
        };

    final resolvedRoomManagement =
        roomManagementController ??
        (roomManagementService == null
            ? null
            : (() {
                final created = RoomManagementController(
                  service: roomManagementService,
                  clock: clock,
                );
                disposers.add(created.dispose);
                return created;
              })());

    return AppDependencies._(
      themeController: themeController,
      roomController: roomController,
      terminalRepository: terminalRepository,
      workspaceController: workspaceController,
      sftpRepository: sftpRepository,
      browserStorage: browserStorage,
      browserWorkspace: resolvedBrowserWorkspace,
      alertController: resolvedAlert,
      composeDraftStore: resolvedComposeDrafts,
      debugLogStore: resolvedDebugLog,
      resumeCoordinator: resolvedResume,
      feedbackService: feedbackService ?? HttpFeedbackService(),
      screenshotSignal: screenshotSignal ?? PlatformFeedbackBridge(),
      shareHandoffService: shareHandoffService ?? PlatformShareHandoffService(),
      netcheckProbe: netcheckProbe ?? const _UnavailableNetcheckProbe(),
      pingProbe: pingProbe ?? const _UnavailablePingProbe(),
      dialProbe: resolvedDialProbe,
      createDemoRepositories: resolvedDemoFactory,
      clock: clock,
      relayHostKey: relayHostKey,
      inboxRepository: inboxRepository,
      pinnedNodesRepository: pinnedNodesRepository,
      socksProxy: socksProxy,
      systemVpn: systemVpn,
      networkConnectivity: networkConnectivity,
      dialLibrary: dialLibrary,
      sshLibrary: sshLibrary,
      roomWatch: roomWatch,
      roomManagementService: roomManagementService,
      roomManagementController: resolvedRoomManagement,
      pushController: pushController,
      liveActivityController: liveActivityController,
      latencyTracker: latencyTracker,
      onTerminalOpenObserved: onTerminalOpenObserved,
      disposers: disposers,
      browserViewPoolChannel: ownedPoolChannel,
      pushService: pushService,
    );
  }

  final ThemeController themeController;
  final RoomController roomController;
  final SshTerminalRepository terminalRepository;
  final TerminalWorkspaceController workspaceController;
  final SftpRepository sftpRepository;
  final BrowserStorage browserStorage;
  final BrowserWorkspaceController browserWorkspace;
  final InAppAlertController alertController;
  final ComposeDraftStore composeDraftStore;
  final DebugLogStore debugLogStore;
  final AppResumeCoordinator resumeCoordinator;
  final FeedbackService feedbackService;
  final ScreenshotSignal screenshotSignal;
  final ShareHandoffService shareHandoffService;
  final NetcheckProbe netcheckProbe;
  final PingProbe pingProbe;
  final DialProbe? dialProbe;
  final DemoSessionRepositories Function() createDemoRepositories;
  final DateTime Function() clock;
  final String relayHostKey;

  final InboxRepository? inboxRepository;
  final PinnedNodesRepository? pinnedNodesRepository;
  final BrowserSocksProxy? socksProxy;
  final SystemVpnService? systemVpn;
  final NetworkConnectivity? networkConnectivity;
  final TunnDialBackend? dialLibrary;
  final TunnSshBackend? sshLibrary;
  final RoomWatchSource? roomWatch;
  final RoomManagementService? roomManagementService;
  final RoomManagementController? roomManagementController;
  final PushController? pushController;
  final LiveActivityController? liveActivityController;
  final ResumeLatencyTracker? latencyTracker;

  /// The [BrowserViewPoolChannel] owned and disposed by this instance, if
  /// [browserWorkspace] was created by this composition root.
  @visibleForTesting
  final BrowserViewPoolChannel? browserViewPoolChannel;

  /// The [PushService] owned and disposed by [AppDependencies.production].
  @visibleForTesting
  final PushService? pushService;

  /// Test-only observer invoked at the top of `_openTerminal` with the explicit
  /// arguments the caller passed.
  final void Function(TerminalOpenCall call)? onTerminalOpenObserved;

  final List<void Function()> _disposers;
  bool _disposed = false;

  /// Whether [dispose] has been called.
  bool get isDisposed => _disposed;

  /// Starts non-blocking startup warmups (persisted preferences, debug logs,
  /// Live Activity state, and off-thread TeX/Mermaid renderers).
  void startBackgroundWarmup() {
    unawaited(themeController.load());
    unawaited(composeDraftStore.load());
    unawaited(debugLogStore.load());
    unawaited(liveActivityController?.load());
    unawaited(MarkdownBuiltInRenderers.warmUp());
  }

  /// Redacted runtime diagnostics included in feedback reports (never terminal
  /// contents, room IDs, IPs, or keys).
  String buildRedactedDiagnostics() {
    final room = roomController.room;
    final totalNodes = room?.nodes.length ?? 0;
    final onlineNodes = room?.nodes.where((n) => n.online).length ?? 0;
    final sessions = workspaceController.sessions.length;
    final browserTabs = browserWorkspace.tabCount;
    return 'room=${roomController.status.name}, '
        'nodes=$onlineNodes/$totalNodes online, '
        'sessions=$sessions, '
        'browserTabs=$browserTabs';
  }

  /// Refreshes and returns the latest debug-log attachment for feedback, if
  /// debug logging is enabled and has a log file.
  Future<DebugLogAttachment?> buildDebugLogAttachment() async {
    await debugLogStore.refresh();
    final file = debugLogStore.latestFile;
    if (file == null) return null;
    return DebugLogAttachment(
      fileName: file.name,
      sizeBytes: file.sizeBytes,
      content: file.content,
    );
  }

  /// Disposes every resource owned by this composition root in reverse
  /// construction order. Idempotent.
  void dispose() {
    if (_disposed) return;
    _disposed = true;
    for (var i = _disposers.length - 1; i >= 0; i--) {
      _disposers[i]();
    }
    _disposers.clear();
  }
}

/// Shared [FeedbackScreenshotHost] wrapper used by both `TunnApp` (above the
/// root `Navigator`) and standalone `AppShell` mounts when no ancestor host is
/// present.
class AppFeedbackHost extends StatelessWidget {
  const AppFeedbackHost({
    required this.deps,
    required this.child,
    this.hostKey,
    this.navigatorKey,
    super.key,
  });

  final AppDependencies deps;
  final Widget child;
  final GlobalKey<FeedbackScreenshotHostState>? hostKey;
  final GlobalKey<NavigatorState>? navigatorKey;

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: deps.themeController.appThemeListenable,
      builder: (context, _) => FeedbackScreenshotHost(
        key: hostKey,
        enabled: true,
        palette: deps.themeController.palette,
        feedbackService: deps.feedbackService,
        screenshotSignal: deps.screenshotSignal,
        navigatorKey: navigatorKey,
        diagnosticsBuilder: deps.buildRedactedDiagnostics,
        debugLogAttachmentBuilder: deps.buildDebugLogAttachment,
        child: child,
      ),
    );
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
    required String keyPem,
    required String relayHostKey,
  }) => Future<PingResult>.error(
    const AppFailure('The tunn dial bridge is unavailable.'),
  );
}
