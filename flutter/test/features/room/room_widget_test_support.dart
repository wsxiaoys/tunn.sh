import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/dial_recorder.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/room_agents_decoder.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/inbox_page.dart';
import 'package:tunn_app/features/room/presentation/network_diagnostics_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

/// Drives a short bounded number of frames, exiting early once no further
/// frames are scheduled (avoiding infinite spinner hangs from [pumpAndSettle]).
Future<void> pumpRoomFrames(
  WidgetTester tester, {
  int maxFrames = 8,
  Duration step = const Duration(milliseconds: 50),
  bool allowEarlyExit = true,
}) async {
  for (var i = 0; i < maxFrames; i++) {
    await tester.pump(step);
    if (allowEarlyExit && i >= 1 && !tester.binding.hasScheduledFrame) {
      break;
    }
  }
}

/// Configures a phone viewport with optional safe-area padding and soft
/// keyboard inset, restoring it automatically in [addTearDown].
void setPhoneViewport(
  WidgetTester tester, {
  Size logicalSize = const Size(390, 844),
  double dpr = 3.0,
  double topPadding = 47,
  double bottomPadding = 34,
  double keyboardInset = 0,
}) {
  tester.view.physicalSize = logicalSize * dpr;
  tester.view.devicePixelRatio = dpr;
  if (topPadding > 0 || bottomPadding > 0) {
    tester.view.padding = FakeViewPadding(
      top: topPadding * dpr,
      bottom: bottomPadding * dpr,
    );
  }
  if (keyboardInset > 0) {
    tester.view.viewInsets = FakeViewPadding(bottom: keyboardInset * dpr);
  }
  addTearDown(tester.view.reset);
}

/// Installs a mock clipboard handler on [SystemChannels.platform] and clears
/// it automatically on tearDown.
void mockClipboard(
  WidgetTester tester, {
  String? readText,
  ValueChanged<String?>? onWrite,
}) {
  tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
    SystemChannels.platform,
    (call) async {
      if (call.method == 'Clipboard.getData') {
        return readText == null ? null : <String, Object?>{'text': readText};
      }
      if (call.method == 'Clipboard.setData') {
        final args = call.arguments as Map<Object?, Object?>;
        onWrite?.call(args['text'] as String?);
      }
      return null;
    },
  );
  addTearDown(
    () => tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
      SystemChannels.platform,
      null,
    ),
  );
}

/// Concise builder for [RoomAgent] fixtures.
RoomAgent testRoomAgent(
  String tab,
  AgentState state, {
  AgentBlockedKind? kind,
  String title = '',
  String app = '',
  String workspace = '',
  String workspaceLabel = '',
  String cwd = '',
  String cwdLabel = '',
  String msg = '',
  String since = '',
  int? progress,
  String snippet = '',
}) => RoomAgent(
  tab: tab,
  title: title,
  app: app,
  workspace: workspace,
  workspaceLabel: workspaceLabel,
  cwd: cwd,
  cwdLabel: cwdLabel,
  status: AgentStatus(
    state: state,
    kind: kind,
    msg: msg,
    progress: progress,
    since: since,
  ),
  since: since,
  snippet: snippet,
);

/// Creates and initializes a paired [RoomController] with automatic disposal.
Future<RoomController> createReadyRoomController({
  List<RoomNode> nodes = const <RoomNode>[],
  List<RoomDevice> devices = const <RoomDevice>[],
  String room = 'ab12',
  String self = 'meng',
  String relayHostKey = '',
  RelayConfig relay = const RelayConfig(),
  RoomClient? client,
  InMemoryRoomRepository? repository,
  RoomAgentsDecoder? agentsDecoder,
  bool autoDispose = true,
}) async {
  final repo = repository ?? InMemoryRoomRepository(paired: true, relay: relay);
  final resolvedClient =
      client ??
      FakeRoomClient(
        info: RoomInfo(
          room: room,
          self: self,
          relayHostKey: relayHostKey,
          nodes: nodes,
          devices: devices,
        ),
      );
  final controller = RoomController(
    repo,
    resolvedClient,
    agentsDecoder: agentsDecoder,
  );
  if (autoDispose) {
    addTearDown(controller.dispose);
  }
  await controller.init();
  return controller;
}

/// Wraps [RoomPage] in a [MaterialApp] with no-network defaults.
Widget wrapRoomPage(
  RoomController controller, {
  RoomManagementController? managementController,
  OpenTerminalCallback? onTerminal,
  ValueChanged<RoomNode>? onOpenNodeWeb,
  CloseAgentTabCallback? onCloseAgentTab,
  Set<String>? pinnedNodes,
  ValueChanged<String>? onTogglePinNode,
  VoidCallback? onAppearance,
  VoidCallback? onSendFeedback,
  VoidCallback? onRoomInfo,
  VoidCallback? onDisconnect,
  BrowserWorkspaceController? browser,
  TerminalWorkspaceController? workspace,
  bool Function()? hasOpenWork,
  AppPalette palette = AppPalette.catppuccin,
  DateTime Function() clock = DateTime.now,
}) {
  final ws =
      workspace ??
      (() {
        final created = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(created.dispose);
        return created;
      })();
  final bws =
      browser ??
      (() {
        final created = BrowserWorkspaceController(
          startProxy: () async => throw StateError('no proxy in this test'),
        );
        addTearDown(created.dispose);
        return created;
      })();
  return MaterialApp(
    home: RoomPage(
      controller: controller,
      managementController: managementController,
      hasOpenWork: hasOpenWork ?? () => ws.sessions.isNotEmpty || bws.tabCount > 0,
      palette: palette,
      onOpenTerminal: onTerminal ?? (_, {String? initialTabId}) {},
      onOpenNodeWeb: onOpenNodeWeb,
      onCloseAgentTab: onCloseAgentTab,
      pinnedNodes: pinnedNodes,
      onTogglePinNode: onTogglePinNode,
      onOpenAppearance: onAppearance ?? () {},
      onSendFeedback: onSendFeedback,
      onOpenRoomInfo: onRoomInfo ?? () {},
      onDisconnect: onDisconnect ?? () {},
      clock: clock,
    ),
  );
}

/// Wraps [InboxPage] in a [MaterialApp] with no-network defaults.
Widget wrapInboxPage(
  RoomController controller, {
  List<InboxEntry> entries = const <InboxEntry>[],
  ValueChanged<InboxProjectionItem>? onMarkRead,
  ValueChanged<InboxProjectionItem>? onMarkUnread,
  VoidCallback? onMarkAllRead,
  ValueChanged<InboxProjectionItem>? onOpenItem,
  VoidCallback? onOpenRoomTab,
  InboxPushHintConfig pushHint = const InboxPushHintConfig(),
  AppPalette palette = AppPalette.catppuccin,
  DateTime Function()? clock,
}) {
  return MaterialApp(
    home: InboxPage(
      controller: controller,
      hasOpenWork: () => false,
      palette: palette,
      entries: entries,
      pushHint: pushHint,
      actions: InboxPageActions(
        onMarkRead: onMarkRead ?? (_) {},
        onMarkUnread: onMarkUnread ?? (_) {},
        onMarkAllRead: onMarkAllRead ?? () {},
        onOpenItem: onOpenItem ?? (_) {},
        onOpenRoomTab: onOpenRoomTab ?? () {},
        onOpenAppearance: () {},
        onDisconnect: () {},
      ),
      options: InboxPageOptions(clock: clock ?? DateTime.now),
    ),
  );
}

/// Wraps [NetworkDiagnosticsPage] in a [MaterialApp].
Widget wrapNetworkDiagnosticsPage(
  RoomController controller, {
  NetcheckProbe? netcheckProbe,
  PingProbe? pingProbe,
  DebugLogStore? debugLogStore,
  DialRecorderFeedbackSubmitter? onSubmitDialRecorderFeedback,
  String relayHostKey = '',
  int? maxConcurrentPings,
  AppPalette palette = AppPalette.catppuccin,
  ThemeData? theme,
}) {
  return MaterialApp(
    theme: theme,
    home: NetworkDiagnosticsPage(
      roomController: controller,
      palette: palette,
      netcheckProbe: netcheckProbe ?? FakeNetcheckProbe(),
      pingProbe: pingProbe ?? FakePingProbe(),
      debugLogStore: debugLogStore,
      onSubmitDialRecorderFeedback: onSubmitDialRecorderFeedback,
      relayHostKey: relayHostKey,
      maxConcurrentPings: maxConcurrentPings ?? 3,
    ),
  );
}
