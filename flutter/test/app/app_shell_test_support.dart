import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/platform/share_handoff_service.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/dial_probe.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/pinned_nodes_repository.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/domain/room_repository.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/sftp_doubles.dart';
import '../support/terminal_doubles.dart';

/// Drives a bounded number of frames for [AppShell] widget tests.
///
/// With the default [FakeNetcheckProbe] injected by [buildTestAppDependencies],
/// most screens settle without an infinite spinner, so the default call exits
/// early once no further frames are scheduled (up to 8 × 80ms = 640ms for
/// Material route/sheet transitions). Callers passing an explicit [frames]
/// count without [step] keep the legacy 20ms step for deterministic timer math.
Future<void> settleAppShell(
  WidgetTester tester, {
  int? frames,
  Duration? step,
}) async {
  final maxFrames = frames ?? 8;
  final frameStep =
      step ??
      (frames == null
          ? const Duration(milliseconds: 80)
          : const Duration(milliseconds: 20));
  final allowEarlyExit = frames == null && step == null;
  for (var i = 0; i < maxFrames; i++) {
    await tester.pump(frameStep);
    if (allowEarlyExit && i >= 1 && !tester.binding.hasScheduledFrame) {
      break;
    }
  }
}

/// Creates and initializes a paired [RoomController] ready for [AppShell] tests.
Future<RoomController> readyRoomController({
  RoomClient? client,
  RoomInfo? info,
  RoomRepository? repository,
}) async {
  final controller = RoomController(
    repository ?? InMemoryRoomRepository(paired: true),
    client ?? FakeRoomClient(info: info),
  );
  await controller.init();
  return controller;
}

/// Builds a test [AppDependencies] container backed by [AppDependencies.create]
/// with no-network defaults and automatic [addTearDown] disposal.
AppDependencies buildTestAppDependencies({
  required RoomController roomController,
  SshTerminalRepository? terminalRepository,
  TerminalWorkspaceController? workspaceController,
  ThemeController? themeController,
  SftpRepository? sftpRepository,
  BrowserStorageRepository? browserStorage,
  BrowserWorkspaceController? browserWorkspace,
  InAppAlertController? alertController,
  ComposeDraftStore? composeDraftStore,
  DebugLogStore? debugLogStore,
  AppResumeCoordinator? resumeCoordinator,
  InboxRepository? inboxRepository,
  PinnedNodesRepository? pinnedNodesRepository,
  BrowserSocksProxy? socksProxy,
  SystemVpnService? systemVpn,
  NetworkConnectivity? networkConnectivity,
  TunnDialBackend? dialLibrary,
  Future<void> Function()? resetRelay,
  RoomWatchSource? roomWatch,
  RoomManagementService? roomManagementService,
  RoomManagementController? roomManagementController,
  PushController? pushController,
  LiveActivityController? liveActivityController,
  ResumeLatencyTracker? latencyTracker,
  NetcheckProbe? netcheckProbe,
  PingProbe? pingProbe,
  DialProbe? dialProbe,
  FeedbackService? feedbackService,
  ScreenshotSignal? screenshotSignal,
  ShareHandoffService? shareHandoffService,
  String relayHostKey = '',
  DateTime Function() clock = DateTime.now,
  Duration alertAutoDismissAfter = InAppAlertController.defaultAutoDismissAfter,
  void Function(TerminalOpenCall call)? onTerminalOpenObserved,
  bool autoDispose = true,
}) {
  final repo = terminalRepository ?? FakeTerminalRepository.noNetwork();
  final workspace =
      workspaceController ??
      (() {
        final created = TerminalWorkspaceController(repo);
        if (autoDispose) addTearDown(created.dispose);
        return created;
      })();
  final theme =
      themeController ??
      (() {
        final created = ThemeController(InMemoryThemePreferences());
        if (autoDispose) addTearDown(created.dispose);
        return created;
      })();
  final deps = AppDependencies.create(
    themeController: theme,
    roomController: roomController,
    terminalRepository: repo,
    workspaceController: workspace,
    sftpRepository: sftpRepository ?? NoNetworkSftpRepository(),
    browserStorage: browserStorage ?? BrowserStorageRepository(MemoryKvStore()),
    browserWorkspace: browserWorkspace,
    alertController: alertController,
    composeDraftStore: composeDraftStore,
    debugLogStore: debugLogStore,
    resumeCoordinator: resumeCoordinator,
    inboxRepository: inboxRepository,
    pinnedNodesRepository: pinnedNodesRepository,
    socksProxy: socksProxy,
    systemVpn: systemVpn,
    networkConnectivity: networkConnectivity,
    dialLibrary: dialLibrary,
    resetRelay: resetRelay,
    roomWatch: roomWatch,
    roomManagementService: roomManagementService,
    roomManagementController: roomManagementController,
    pushController: pushController,
    liveActivityController: liveActivityController,
    latencyTracker: latencyTracker,
    netcheckProbe: netcheckProbe ?? FakeNetcheckProbe(),
    pingProbe: pingProbe,
    dialProbe: dialProbe,
    feedbackService: feedbackService,
    screenshotSignal: screenshotSignal,
    shareHandoffService: shareHandoffService,
    relayHostKey: relayHostKey,
    clock: clock,
    alertAutoDismissAfter: alertAutoDismissAfter,
    onTerminalOpenObserved: onTerminalOpenObserved,
  );
  if (autoDispose) {
    addTearDown(deps.dispose);
  }
  return deps;
}

/// Builds a [MaterialApp] wrapping [AppShell] with no-network test defaults.
///
/// Pass either a prebuilt [deps] or individual overrides forwarded to
/// [buildTestAppDependencies].
Widget buildAppShell({
  required RoomController roomController,
  AppDependencies? deps,
  SshTerminalRepository? terminalRepository,
  TerminalWorkspaceController? workspaceController,
  ThemeController? themeController,
  SftpRepository? sftpRepository,
  BrowserStorageRepository? browserStorage,
  BrowserWorkspaceController? browserWorkspace,
  InAppAlertController? alertController,
  ComposeDraftStore? composeDraftStore,
  DebugLogStore? debugLogStore,
  AppResumeCoordinator? resumeCoordinator,
  InboxRepository? inboxRepository,
  PinnedNodesRepository? pinnedNodesRepository,
  BrowserSocksProxy? socksProxy,
  SystemVpnService? systemVpn,
  NetworkConnectivity? networkConnectivity,
  TunnDialBackend? dialLibrary,
  Future<void> Function()? resetRelay,
  RoomWatchSource? roomWatch,
  RoomManagementService? roomManagementService,
  RoomManagementController? roomManagementController,
  PushController? pushController,
  LiveActivityController? liveActivityController,
  ResumeLatencyTracker? latencyTracker,
  NetcheckProbe? netcheckProbe,
  PingProbe? pingProbe,
  DialProbe? dialProbe,
  FeedbackService? feedbackService,
  ScreenshotSignal? screenshotSignal,
  ShareHandoffService? shareHandoffService,
  String relayHostKey = '',
  DateTime Function() clock = DateTime.now,
  Duration alertAutoDismissAfter = InAppAlertController.defaultAutoDismissAfter,
  void Function(TerminalOpenCall call)? onTerminalOpenObserved,
  ThemeData? theme,
}) {
  final resolvedDeps =
      deps ??
      buildTestAppDependencies(
        roomController: roomController,
        terminalRepository: terminalRepository,
        workspaceController: workspaceController,
        themeController: themeController,
        sftpRepository: sftpRepository,
        browserStorage: browserStorage,
        browserWorkspace: browserWorkspace,
        alertController: alertController,
        composeDraftStore: composeDraftStore,
        debugLogStore: debugLogStore,
        resumeCoordinator: resumeCoordinator,
        inboxRepository: inboxRepository,
        pinnedNodesRepository: pinnedNodesRepository,
        socksProxy: socksProxy,
        systemVpn: systemVpn,
        networkConnectivity: networkConnectivity,
        dialLibrary: dialLibrary,
        resetRelay: resetRelay,
        roomWatch: roomWatch,
        roomManagementService: roomManagementService,
        roomManagementController: roomManagementController,
        pushController: pushController,
        liveActivityController: liveActivityController,
        latencyTracker: latencyTracker,
        netcheckProbe: netcheckProbe,
        pingProbe: pingProbe,
        dialProbe: dialProbe,
        feedbackService: feedbackService,
        screenshotSignal: screenshotSignal,
        shareHandoffService: shareHandoffService,
        relayHostKey: relayHostKey,
        clock: clock,
        alertAutoDismissAfter: alertAutoDismissAfter,
        onTerminalOpenObserved: onTerminalOpenObserved,
      );
  return MaterialApp(
    theme: theme,
    home: AppShell(deps: resolvedDeps),
  );
}

/// Pumps [buildAppShell] and settles the initial frames.
Future<void> mountAppShell(
  WidgetTester tester, {
  required RoomController roomController,
  AppDependencies? deps,
  SshTerminalRepository? terminalRepository,
  TerminalWorkspaceController? workspaceController,
  ThemeController? themeController,
  SftpRepository? sftpRepository,
  BrowserStorageRepository? browserStorage,
  BrowserWorkspaceController? browserWorkspace,
  InAppAlertController? alertController,
  ComposeDraftStore? composeDraftStore,
  DebugLogStore? debugLogStore,
  AppResumeCoordinator? resumeCoordinator,
  InboxRepository? inboxRepository,
  PinnedNodesRepository? pinnedNodesRepository,
  BrowserSocksProxy? socksProxy,
  SystemVpnService? systemVpn,
  NetworkConnectivity? networkConnectivity,
  TunnDialBackend? dialLibrary,
  Future<void> Function()? resetRelay,
  RoomWatchSource? roomWatch,
  RoomManagementService? roomManagementService,
  RoomManagementController? roomManagementController,
  PushController? pushController,
  LiveActivityController? liveActivityController,
  ResumeLatencyTracker? latencyTracker,
  NetcheckProbe? netcheckProbe,
  PingProbe? pingProbe,
  DialProbe? dialProbe,
  FeedbackService? feedbackService,
  ScreenshotSignal? screenshotSignal,
  ShareHandoffService? shareHandoffService,
  String relayHostKey = '',
  DateTime Function() clock = DateTime.now,
  Duration alertAutoDismissAfter = InAppAlertController.defaultAutoDismissAfter,
  void Function(TerminalOpenCall call)? onTerminalOpenObserved,
  ThemeData? theme,
  int? frames,
  Duration? step,
}) async {
  await tester.pumpWidget(
    buildAppShell(
      roomController: roomController,
      deps: deps,
      terminalRepository: terminalRepository,
      workspaceController: workspaceController,
      themeController: themeController,
      sftpRepository: sftpRepository,
      browserStorage: browserStorage,
      browserWorkspace: browserWorkspace,
      alertController: alertController,
      composeDraftStore: composeDraftStore,
      debugLogStore: debugLogStore,
      resumeCoordinator: resumeCoordinator,
      inboxRepository: inboxRepository,
      pinnedNodesRepository: pinnedNodesRepository,
      socksProxy: socksProxy,
      systemVpn: systemVpn,
      networkConnectivity: networkConnectivity,
      dialLibrary: dialLibrary,
      resetRelay: resetRelay,
      roomWatch: roomWatch,
      roomManagementService: roomManagementService,
      roomManagementController: roomManagementController,
      pushController: pushController,
      liveActivityController: liveActivityController,
      latencyTracker: latencyTracker,
      netcheckProbe: netcheckProbe,
      pingProbe: pingProbe,
      dialProbe: dialProbe,
      feedbackService: feedbackService,
      screenshotSignal: screenshotSignal,
      shareHandoffService: shareHandoffService,
      relayHostKey: relayHostKey,
      clock: clock,
      alertAutoDismissAfter: alertAutoDismissAfter,
      onTerminalOpenObserved: onTerminalOpenObserved,
      theme: theme,
    ),
  );
  await settleAppShell(tester, frames: frames, step: step);
}
