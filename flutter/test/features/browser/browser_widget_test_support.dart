import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/browser_view_pool.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/network_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import 'browser_test_support.dart';

export 'browser_test_support.dart';

/// Standard dark theme used by browser widget tests.
ThemeData testBrowserTheme([AppPalette palette = AppPalette.catppuccin]) =>
    AppTheme.build(brightness: Brightness.dark, palette: palette);

/// Canonical room node fixture covering eligible, NAT-limited, non-relay, and
/// offline exit-node cases.
const List<RoomNode> sampleExitNodes = <RoomNode>[
  RoomNode(
    name: 'tokyo-vps',
    status: NodeStatus.online,
    relay: true,
    nat: 'full-cone',
  ),
  RoomNode(
    name: 'frankfurt-01',
    status: NodeStatus.online,
    relay: true,
    nat: 'cone',
  ),
  RoomNode(
    name: 'workstation-a',
    status: NodeStatus.online,
    relay: true,
    nat: 'symmetric',
  ),
  RoomNode(name: 'build-box', status: NodeStatus.online),
  RoomNode(name: 'archive-01', status: NodeStatus.offline, relay: true),
];

/// Wraps [BrowserPage] in a themed [MaterialApp].
Widget wrapBrowserPage(
  BrowserWorkspaceController workspace, {
  AppPalette palette = AppPalette.catppuccin,
  String? initialUrl,
  bool enableCommentMode = false,
  void Function({bool focusAddress})? onExitToHub,
  VoidCallback? onLastTabClosed,
  VoidCallback? onFloatToTerminal,
  FutureOr<bool> Function(
    BrowserTab tab,
    List<TerminalInlineComment> comments, {
    String? summary,
  })?
  onSendComments,
  Widget Function(BuildContext context, BrowserTab tab)? tabBodyBuilder,
}) {
  return MaterialApp(
    theme: testBrowserTheme(palette),
    home: BrowserPage(
      workspace: workspace,
      palette: palette,
      initialUrl: initialUrl,
      enableCommentMode: enableCommentMode,
      onExitToHub: onExitToHub,
      onLastTabClosed: onLastTabClosed,
      onFloatToTerminal: onFloatToTerminal,
      onSendComments: onSendComments,
      tabBodyBuilder: tabBodyBuilder,
    ),
  );
}

/// Creates a [BrowserWorkspaceController] wired to [drivers] (or a fresh
/// [FakeBrowserDriverFactory]), ensures the proxy, mounts [BrowserPage], and
/// registers automatic disposal via [addTearDown].
Future<BrowserWorkspaceController> pumpBrowserPage(
  WidgetTester tester, {
  FakeBrowserDriverFactory? drivers,
  List<RoomNode> nodes = const <RoomNode>[],
  BrowserStorageRepository? storage,
  BrowserViewPool? browserViews,
  Future<TunnSocksEndpoint> Function()? startProxy,
  bool loadPersisted = false,
  bool ensureProxy = true,
  String? initialUrl,
  String? url,
  bool commentModeEnabled = false,
  AppPalette palette = AppPalette.catppuccin,
  bool enableCommentMode = false,
  void Function({bool focusAddress})? onExitToHub,
  VoidCallback? onLastTabClosed,
  VoidCallback? onFloatToTerminal,
  FutureOr<bool> Function(
    BrowserTab tab,
    List<TerminalInlineComment> comments, {
    String? summary,
  })?
  onSendComments,
  Widget Function(BuildContext context, BrowserTab tab)? tabBodyBuilder,
  bool settle = false,
}) async {
  final ownedDrivers = drivers == null ? FakeBrowserDriverFactory() : null;
  final resolvedDrivers = drivers ?? ownedDrivers!;
  if (ownedDrivers != null) {
    addTearDown(ownedDrivers.disposeAll);
  }
  final workspace = BrowserWorkspaceController(
    startProxy: startProxy ?? () async => testSocksEndpoint,
    createDriver: resolvedDrivers.call,
    storage: storage,
    browserViews: browserViews,
  );
  addTearDown(workspace.dispose);
  if (loadPersisted) {
    await workspace.loadPersisted();
  }
  if (ensureProxy) {
    await workspace.ensureProxy();
  }
  if (nodes.isNotEmpty) {
    workspace.updateNodes(nodes);
  }
  if (url != null) {
    workspace.newTab(url: url, commentModeEnabled: commentModeEnabled);
  }
  await tester.pumpWidget(
    wrapBrowserPage(
      workspace,
      palette: palette,
      initialUrl: initialUrl,
      enableCommentMode: enableCommentMode,
      onExitToHub: onExitToHub,
      onLastTabClosed: onLastTabClosed,
      onFloatToTerminal: onFloatToTerminal,
      onSendComments: onSendComments,
      tabBodyBuilder: tabBodyBuilder,
    ),
  );
  if (settle) {
    await tester.pumpAndSettle();
  } else {
    await tester.pump();
  }
  return workspace;
}

/// Mounts a [NetworkSheet] directly inside a themed [Scaffold].
Future<void> pumpNetworkSheet(
  WidgetTester tester, {
  required NetworkSheetStateData state,
  NetworkSheetCallbacks callbacks = const NetworkSheetCallbacks(),
  AppPalette palette = AppPalette.tunn,
}) async {
  await tester.pumpWidget(
    MaterialApp(
      theme: testBrowserTheme(palette),
      home: Scaffold(
        body: NetworkSheet(state: state, callbacks: callbacks),
      ),
    ),
  );
}

/// Mounts a button that opens [showNetworkSheet] and optionally taps it open.
Future<void> pumpNetworkSheetModal(
  WidgetTester tester, {
  required NetworkSheetStateData Function() readState,
  NetworkSheetCallbacks callbacks = const NetworkSheetCallbacks(),
  Listenable? refreshListenable,
  List<NavigatorObserver> navigatorObservers = const <NavigatorObserver>[],
  void Function(BrowserExitSelection? result)? onResult,
  bool openImmediately = true,
  AppPalette palette = AppPalette.tunn,
}) async {
  await tester.pumpWidget(
    MaterialApp(
      theme: testBrowserTheme(palette),
      navigatorObservers: navigatorObservers,
      home: Builder(
        builder: (context) => Scaffold(
          body: Center(
            child: ElevatedButton(
              onPressed: () async {
                final result = await showNetworkSheet(
                  context,
                  state: readState(),
                  refreshListenable: refreshListenable,
                  readState: refreshListenable != null ? readState : null,
                  callbacks: callbacks,
                );
                onResult?.call(result);
              },
              child: const Text('Open Network'),
            ),
          ),
        ),
      ),
    ),
  );
  if (openImmediately) {
    await tester.tap(find.text('Open Network'));
    await tester.pumpAndSettle();
  }
}
