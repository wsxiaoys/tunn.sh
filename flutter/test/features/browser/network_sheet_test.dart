import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/browser/presentation/widgets/network_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

const List<RoomNode> _sampleNodes = <RoomNode>[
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
  RoomNode(name: 'archive-01', status: NodeStatus.offline, relay: true),
];

ThemeData _darkTheme() =>
    AppTheme.build(brightness: Brightness.dark, palette: AppPalette.tunn);

void main() {
  group('formatNetworkSummary', () {
    test('formats all four Exit / System VPN combinations concisely', () {
      expect(
        formatNetworkSummary(exitNodeName: null, vpnModeEnabled: false),
        'Direct',
      );
      expect(
        formatNetworkSummary(exitNodeName: 'tokyo-vps', vpnModeEnabled: false),
        'tokyo-vps',
      );
      expect(
        formatNetworkSummary(exitNodeName: 'tokyo-vps', vpnModeEnabled: true),
        'VPN · tokyo-vps',
      );
      expect(
        formatNetworkSummary(exitNodeName: null, vpnModeEnabled: true),
        'System VPN',
      );
    });
  });

  group('NetworkSheet Host rewrite sub-view', () {
    testWidgets('omits Host rewrite row when rewriteHostOrigins is empty', (
      tester,
    ) async {
      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: Scaffold(
            body: NetworkSheet(
              state: const NetworkSheetStateData(
                nodes: _sampleNodes,
                selectedNodeName: null,
                status: BrowserExitStatus.off,
              ),
              callbacks: NetworkSheetCallbacks(
                onToggleRewriteHostOrigin: (_, _) {},
              ),
            ),
          ),
        ),
      );

      expect(
        find.byKey(const ValueKey('network-host-rewrite-row')),
        findsNothing,
      );
    });

    testWidgets(
      'switches in-sheet to Host rewrite view, toggles origin, and returns via back header without pushing a 3rd modal',
      (tester) async {
        final origins = <String, bool>{
          'dev-box.tunn:5173': false,
          'mac-studio.tunn:3000': true,
        };
        final toggled = <(String, bool)>[];
        var pushedRoutes = 0;

        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            navigatorObservers: [_CountingObserver(() => pushedRoutes += 1)],
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    onPressed: () {
                      unawaited(
                        showNetworkSheet(
                          context,
                          state: NetworkSheetStateData(
                            nodes: _sampleNodes,
                            selectedNodeName: 'tokyo-vps',
                            status: BrowserExitStatus.directWan,
                            rewriteHostOrigins: origins,
                          ),
                          callbacks: NetworkSheetCallbacks(
                            onToggleRewriteHostOrigin: (origin, enabled) {
                              origins[origin] = enabled;
                              toggled.add((origin, enabled));
                            },
                          ),
                        ),
                      );
                    },
                    child: const Text('Open Network'),
                  ),
                ),
              ),
            ),
          ),
        );

        final initialRoutes = pushedRoutes;
        await tester.tap(find.text('Open Network'));
        await tester.pumpAndSettle();
        // Opening NetworkSheet pushed exactly 1 modal route.
        expect(pushedRoutes, initialRoutes + 1);

        final rewriteRow = find.byKey(
          const ValueKey('network-host-rewrite-row'),
        );
        expect(rewriteRow, findsOneWidget);
        expect(find.text('Host rewrite'), findsOneWidget);
        expect(find.text('2 origins'), findsOneWidget);

        await tester.ensureVisible(rewriteRow);
        await tester.pumpAndSettle();
        await tester.tap(rewriteRow);
        await tester.pumpAndSettle();

        // No additional modal route was pushed — it switched in-sheet!
        expect(pushedRoutes, initialRoutes + 1);
        expect(
          find.byKey(const ValueKey('network-host-rewrite-view')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('network-host-rewrite-back')),
          findsOneWidget,
        );
        expect(find.text('Network'), findsOneWidget);
        expect(find.text('mac-studio.tunn:3000'), findsOneWidget);
        expect(find.text('dev-box.tunn:5173'), findsOneWidget);

        // Toggle dev-box.tunn:5173 ON.
        final devBoxSwitch = find.byKey(
          const ValueKey('network-rewrite-switch-dev-box.tunn:5173'),
        );
        expect(tester.widget<Switch>(devBoxSwitch).value, isFalse);
        await tester.tap(devBoxSwitch);
        await tester.pumpAndSettle();

        expect(toggled, [('dev-box.tunn:5173', true)]);
        expect(tester.widget<Switch>(devBoxSwitch).value, isTrue);

        // Return to main Network view via `< Network` back header.
        await tester.tap(
          find.byKey(const ValueKey('network-host-rewrite-back')),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('browser-exit-sheet')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('network-host-rewrite-view')),
          findsNothing,
        );
      },
    );

    testWidgets('showNetworkSheet presents on the root navigator', (
      tester,
    ) async {
      final rootKey = GlobalKey<NavigatorState>();
      final nestedKey = GlobalKey<NavigatorState>();
      var rootPushes = 0;
      var nestedPushes = 0;

      await tester.pumpWidget(
        MaterialApp(
          navigatorKey: rootKey,
          navigatorObservers: [_CountingObserver(() => rootPushes += 1)],
          theme: _darkTheme(),
          home: Navigator(
            key: nestedKey,
            observers: [_CountingObserver(() => nestedPushes += 1)],
            onGenerateRoute: (_) => MaterialPageRoute<void>(
              builder: (nestedContext) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    onPressed: () {
                      unawaited(
                        showNetworkSheet(
                          nestedContext,
                          state: const NetworkSheetStateData(
                            nodes: _sampleNodes,
                            selectedNodeName: null,
                            status: BrowserExitStatus.off,
                          ),
                        ),
                      );
                    },
                    child: const Text('Open From Nested'),
                  ),
                ),
              ),
            ),
          ),
        ),
      );

      final rootBefore = rootPushes;
      final nestedBefore = nestedPushes;

      await tester.tap(find.text('Open From Nested'));
      await tester.pumpAndSettle();

      expect(rootPushes, rootBefore + 1);
      expect(nestedPushes, nestedBefore);
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
    });
  });

  testWidgets(
    'showNetworkSheet presents a centered adaptive dialog on wide iPad',
    (tester) async {
      debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
      addTearDown(() => debugDefaultTargetPlatformOverride = null);
      tester.view.physicalSize = const Size(1194, 834);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: Builder(
            builder: (context) => Scaffold(
              body: Center(
                child: ElevatedButton(
                  onPressed: () {
                    unawaited(
                      showNetworkSheet(
                        context,
                        state: const NetworkSheetStateData(
                          nodes: _sampleNodes,
                          selectedNodeName: null,
                          status: BrowserExitStatus.off,
                        ),
                      ),
                    );
                  },
                  child: const Text('Open Wide Network'),
                ),
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.text('Open Wide Network'));
      await tester.pumpAndSettle();
      expect(find.byKey(kAdaptiveDialogSurfaceKey), findsOneWidget);
      expect(find.byType(BottomSheet), findsNothing);
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
    },
  );

  group('NetworkSheet System VPN error surfacing', () {
    testWidgets(
      'shows async vpnError in red under System VPN row and clears when error resolves',
      (tester) async {
        final notifier = ValueNotifier<String?>(null);
        addTearDown(notifier.dispose);

        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    onPressed: () {
                      NetworkSheetStateData buildState() =>
                          NetworkSheetStateData(
                            nodes: _sampleNodes,
                            selectedNodeName: null,
                            status: BrowserExitStatus.off,
                            vpnModeEnabled: true,
                            vpnProfileInstalled: true,
                            vpnError: notifier.value,
                          );
                      unawaited(
                        showNetworkSheet(
                          context,
                          state: buildState(),
                          refreshListenable: notifier,
                          readState: buildState,
                        ),
                      );
                    },
                    child: const Text('Open Network'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Open Network'));
        await tester.pumpAndSettle();

        expect(find.text('Active · Direct'), findsOneWidget);

        // Async VPN failure updates the open sheet live.
        notifier.value = 'tun: CreateTUNFromFile: operation not permitted';
        await tester.pumpAndSettle();

        final errorTextFinder = find.text(
          'tun: CreateTUNFromFile: operation not permitted',
        );
        expect(errorTextFinder, findsOneWidget);
        final errorText = tester.widget<Text>(errorTextFinder);
        expect(errorText.style?.color, _darkTheme().colorScheme.error);

        // Clearing the error restores the normal subtitle.
        notifier.value = null;
        await tester.pumpAndSettle();

        expect(errorTextFinder, findsNothing);
        expect(find.text('Active · Direct'), findsOneWidget);
      },
    );
  });

  group('NetworkSheet in-place exit node selection', () {
    testWidgets(
      'keeps sheet open while connecting and surfaces connected status and inline errors',
      (tester) async {
        final state = ValueNotifier<({String? node, BrowserExitStatus status})>(
          (node: null, status: BrowserExitStatus.off),
        );
        addTearDown(state.dispose);

        Completer<String?>? pending;

        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    onPressed: () {
                      NetworkSheetStateData buildState() =>
                          NetworkSheetStateData(
                            nodes: _sampleNodes,
                            selectedNodeName: state.value.node,
                            status: state.value.status,
                          );
                      unawaited(
                        showNetworkSheet(
                          context,
                          state: buildState(),
                          refreshListenable: state,
                          readState: buildState,
                          callbacks: NetworkSheetCallbacks(
                            onSelectExitNode: (nodeName) {
                              pending = Completer<String?>();
                              return pending!.future;
                            },
                          ),
                        ),
                      );
                    },
                    child: const Text('Open Network'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Open Network'));
        await tester.pumpAndSettle();

        // Enter Exit node sub-view.
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsOneWidget,
        );

        // Tap tokyo-vps: sub-view stays open and shows Connecting… + spinner.
        await tester.tap(find.byKey(const ValueKey('exit-option-tokyo-vps')));
        await tester.pump();

        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsOneWidget,
        );
        expect(find.text('Connecting…'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('exit-option-tokyo-vps-loading')),
          findsOneWidget,
        );

        // Complete successfully as direct-wan: sub-view stays open showing result.
        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.directWan);
        pending!.complete(null);
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsOneWidget,
        );
        expect(find.text('Active · Direct WAN'), findsOneWidget);

        // Tap frankfurt-01 and fail: sub-view stays open with inline red error.
        await tester.tap(
          find.byKey(const ValueKey('exit-option-frankfurt-01')),
        );
        await tester.pump();
        pending!.complete('exit handshake timed out');
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsOneWidget,
        );
        final errFinder = find.text('exit handshake timed out');
        expect(errFinder, findsOneWidget);
        expect(
          tester.widget<Text>(errFinder).style?.color,
          _darkTheme().colorScheme.error,
        );

        // Returning to main view surfaces the exit error on the Exit node row.
        await tester.tap(find.byKey(const ValueKey('network-exit-node-back')));
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('browser-exit-sheet')),
          findsOneWidget,
        );
        final mainErrFinder = find.text('exit handshake timed out');
        expect(mainErrFinder, findsOneWidget);
        expect(
          tester.widget<Text>(mainErrFinder).style?.color,
          _darkTheme().colorScheme.error,
        );
      },
    );

    testWidgets(
      'switching from an initially active node to Direct (Off) clears the active node in-place',
      (tester) async {
        final state = ValueNotifier<({String? node, BrowserExitStatus status})>(
          (node: 'tokyo-vps', status: BrowserExitStatus.directWan),
        );
        addTearDown(state.dispose);

        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    onPressed: () {
                      NetworkSheetStateData buildState() =>
                          NetworkSheetStateData(
                            nodes: _sampleNodes,
                            selectedNodeName: state.value.node,
                            status: state.value.status,
                            vpnModeEnabled: true,
                            vpnProfileInstalled: true,
                          );
                      unawaited(
                        showNetworkSheet(
                          context,
                          state: buildState(),
                          refreshListenable: state,
                          readState: buildState,
                          callbacks: NetworkSheetCallbacks(
                            onSelectExitNode: (nodeName) async {
                              state.value = (
                                node: nodeName,
                                status: nodeName == null
                                    ? BrowserExitStatus.off
                                    : BrowserExitStatus.directWan,
                              );
                              return null;
                            },
                          ),
                        ),
                      );
                    },
                    child: const Text('Open Network'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Open Network'));
        await tester.pumpAndSettle();

        expect(find.text('tokyo-vps · Direct WAN'), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pumpAndSettle();

        expect(find.text('Active · Direct WAN'), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('exit-option-direct')));
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsOneWidget,
        );
        expect(find.text('Active · Direct WAN'), findsNothing);

        await tester.tap(find.byKey(const ValueKey('network-exit-node-back')));
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('browser-exit-sheet')),
          findsOneWidget,
        );
        expect(find.text('Direct (Off)'), findsOneWidget);
        expect(find.text('Active · Direct'), findsOneWidget);
      },
    );

    testWidgets(
      'System VPN row shows Connecting… while vpnStatus is connecting in Direct mode',
      (tester) async {
        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: const Scaffold(
              body: NetworkSheet(
                state: NetworkSheetStateData(
                  nodes: _sampleNodes,
                  selectedNodeName: null,
                  status: BrowserExitStatus.off,
                  vpnModeEnabled: true,
                  vpnStatus: SystemVpnStatus.connecting,
                  vpnProfileInstalled: true,
                ),
              ),
            ),
          ),
        );

        expect(find.text('Connecting…'), findsOneWidget);
      },
    );
  });

  group('NetworkSheet main hub & Exit node sub-view', () {
    testWidgets(
      'renders compact Network hub with System VPN and live Exit node summary without room nodes inline',
      (tester) async {
        final state = ValueNotifier<({String? node, BrowserExitStatus status})>(
          (node: null, status: BrowserExitStatus.off),
        );
        addTearDown(state.dispose);

        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: Scaffold(
              body: ListenableBuilder(
                listenable: state,
                builder: (context, _) => NetworkSheet(
                  state: NetworkSheetStateData(
                    nodes: _sampleNodes,
                    selectedNodeName: state.value.node,
                    status: state.value.status,
                  ),
                ),
              ),
            ),
          ),
        );

        expect(find.text('Network'), findsOneWidget);
        expect(find.text('VPN and exit routing'), findsOneWidget);
        expect(find.byKey(const ValueKey('exit-vpn-mode-row')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('network-exit-node-row')),
          findsOneWidget,
        );
        expect(find.text('Direct (Off)'), findsOneWidget);
        // Room nodes are NOT rendered inline on the main view.
        expect(
          find.byKey(const ValueKey('exit-option-tokyo-vps')),
          findsNothing,
        );
        expect(find.byKey(const ValueKey('exit-option-direct')), findsNothing);

        // Live state: Direct WAN
        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.directWan);
        await tester.pump();
        expect(find.text('tokyo-vps · Direct WAN'), findsOneWidget);

        // Live state: Direct
        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.direct);
        await tester.pump();
        expect(find.text('tokyo-vps · Direct'), findsOneWidget);

        // Live state: amp (normal subtitle color, not error color)
        state.value = (
          node: 'tokyo-vps',
          status: BrowserExitStatus.peerRelay,
        );
        await tester.pump();
        final peerRelayFinder = find.text('tokyo-vps · amp');
        expect(peerRelayFinder, findsOneWidget);
        expect(
          tester.widget<Text>(peerRelayFinder).style?.color,
          _darkTheme().colorScheme.onSurfaceVariant,
        );

        // Live state: Connecting… with spinner
        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.connecting);
        await tester.pump();
        expect(find.text('tokyo-vps · Connecting…'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('network-exit-node-loading')),
          findsOneWidget,
        );

        // Live state: UDP blocked in error color
        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.udpBlocked);
        await tester.pump();
        final udpBlockedFinder = find.text('tokyo-vps · UDP blocked');
        expect(udpBlockedFinder, findsOneWidget);
        expect(
          tester.widget<Text>(udpBlockedFinder).style?.color,
          _darkTheme().colorScheme.error,
        );

        // Live state: selected node with status off
        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.off);
        await tester.pump();
        expect(find.text('tokyo-vps'), findsOneWidget);
      },
    );

    testWidgets(
      'switches in-sheet to Exit node sub-view without pushing a modal route, selects node or Direct, and returns via back header',
      (tester) async {
        final state = ValueNotifier<({String? node, BrowserExitStatus status})>(
          (node: null, status: BrowserExitStatus.off),
        );
        addTearDown(state.dispose);

        var pushedRoutes = 0;

        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            navigatorObservers: [_CountingObserver(() => pushedRoutes += 1)],
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    onPressed: () {
                      NetworkSheetStateData buildState() =>
                          NetworkSheetStateData(
                            nodes: _sampleNodes,
                            selectedNodeName: state.value.node,
                            status: state.value.status,
                          );
                      unawaited(
                        showNetworkSheet(
                          context,
                          state: buildState(),
                          refreshListenable: state,
                          readState: buildState,
                          callbacks: NetworkSheetCallbacks(
                            onSelectExitNode: (nodeName) async {
                              state.value = (
                                node: nodeName,
                                status: nodeName == null
                                    ? BrowserExitStatus.off
                                    : BrowserExitStatus.directWan,
                              );
                              return null;
                            },
                          ),
                        ),
                      );
                    },
                    child: const Text('Open Network'),
                  ),
                ),
              ),
            ),
          ),
        );

        final initialRoutes = pushedRoutes;
        await tester.tap(find.text('Open Network'));
        await tester.pumpAndSettle();
        expect(pushedRoutes, initialRoutes + 1);
        expect(
          find.byKey(const ValueKey('browser-exit-sheet')),
          findsOneWidget,
        );

        // Tap Exit node row -> switches in-sheet without pushing a route.
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pumpAndSettle();

        expect(pushedRoutes, initialRoutes + 1);
        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('network-exit-node-back')),
          findsOneWidget,
        );

        // Select tokyo-vps in-place, then return to main view.
        await tester.tap(find.byKey(const ValueKey('exit-option-tokyo-vps')));
        await tester.pumpAndSettle();
        expect(find.text('Active · Direct WAN'), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('network-exit-node-back')));
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('browser-exit-sheet')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsNothing,
        );
        expect(find.text('tokyo-vps · Direct WAN'), findsOneWidget);

        // Re-enter Exit node sub-view, switch to Direct (Off), and return.
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('exit-option-direct')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('network-exit-node-back')));
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('browser-exit-sheet')),
          findsOneWidget,
        );
        expect(find.text('Direct (Off)'), findsOneWidget);
      },
    );
  });

  group('NetworkSheet external exitRoute sync', () {
    testWidgets(
      'syncs external exitRoute updates in didUpdateWidget without clobbering active typing when unchanged',
      (tester) async {
        final state =
            ValueNotifier<({String exitRoute, BrowserExitStatus status})>((
              exitRoute: 'bypass:86',
              status: BrowserExitStatus.directWan,
            ));
        addTearDown(state.dispose);

        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: Scaffold(
              body: ListenableBuilder(
                listenable: state,
                builder: (context, _) => NetworkSheet(
                  state: NetworkSheetStateData(
                    nodes: _sampleNodes,
                    selectedNodeName: 'tokyo-vps',
                    status: state.value.status,
                    exitRoute: state.value.exitRoute,
                  ),
                ),
              ),
            ),
          ),
        );

        final codeInput = find.byKey(const ValueKey('exit-route-code-input'));
        expect(codeInput, findsOneWidget);
        expect(tester.widget<TextField>(codeInput).controller?.text, '86');

        // User edits code locally while exitRoute prop has not yet changed.
        await tester.ensureVisible(codeInput);
        await tester.pumpAndSettle();
        await tester.enterText(codeInput, '44');
        await tester.pump();
        expect(tester.widget<TextField>(codeInput).controller?.text, '44');

        // Unrelated widget update (status changes, exitRoute unchanged) must
        // NOT clobber the user's in-progress typing.
        state.value = (
          exitRoute: 'bypass:86',
          status: BrowserExitStatus.direct,
        );
        await tester.pump();
        expect(tester.widget<TextField>(codeInput).controller?.text, '44');

        // External exitRoute change updates mode and code controller.
        state.value = (exitRoute: 'only:1', status: BrowserExitStatus.direct);
        await tester.pumpAndSettle();
        expect(tester.widget<TextField>(codeInput).controller?.text, '1');

        // External reset to '' switches mode back to All and hides code input.
        state.value = (exitRoute: '', status: BrowserExitStatus.direct);
        await tester.pumpAndSettle();
        expect(codeInput, findsNothing);
      },
    );

    testWidgets(
      'labels sleeping exit nodes as Sleeping and offline nodes as Offline',
      (tester) async {
        const nodes = <RoomNode>[
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            nat: 'cone',
          ),
          RoomNode(
            name: 'now-sandbox',
            status: NodeStatus.sleeping,
            relay: true,
          ),
          RoomNode(name: 'archive-01', status: NodeStatus.offline, relay: true),
        ];

        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: const Scaffold(
              body: NetworkSheet(
                state: NetworkSheetStateData(
                  nodes: nodes,
                  selectedNodeName: null,
                  status: BrowserExitStatus.off,
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pumpAndSettle();

        final sleepingTile = find.byKey(
          const ValueKey('exit-option-now-sandbox'),
        );
        final offlineTile = find.byKey(
          const ValueKey('exit-option-archive-01'),
        );
        expect(sleepingTile, findsOneWidget);
        expect(offlineTile, findsOneWidget);
        expect(
          find.descendant(of: sleepingTile, matching: find.text('Sleeping')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: offlineTile, matching: find.text('Offline')),
          findsOneWidget,
        );
        expect(tester.widget<ListTile>(sleepingTile).enabled, isFalse);
        expect(tester.widget<ListTile>(offlineTile).enabled, isFalse);
      },
    );

    testWidgets(
      'switches inner menu views immediately with isolated Material ink and NoSplash on navigation triggers',
      (tester) async {
        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    onPressed: () {
                      unawaited(
                        showNetworkSheet(
                          context,
                          state: const NetworkSheetStateData(
                            nodes: _sampleNodes,
                            selectedNodeName: 'tokyo-vps',
                            status: BrowserExitStatus.directWan,
                            rewriteHostOrigins: {'dev-box.tunn:5173': true},
                          ),
                          callbacks: NetworkSheetCallbacks(
                            onToggleRewriteHostOrigin: (_, _) {},
                          ),
                        ),
                      );
                    },
                    child: const Text('Open Network'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Open Network'));
        await tester.pumpAndSettle();

        final exitRow = find.byKey(const ValueKey('network-exit-node-row'));
        final rewriteRow = find.byKey(
          const ValueKey('network-host-rewrite-row'),
        );

        // Navigation rows disable InkSparkle so no ripple lags after switching.
        expect(
          Theme.of(tester.element(exitRow)).splashFactory,
          NoSplash.splashFactory,
        );
        expect(
          Theme.of(tester.element(rewriteRow)).splashFactory,
          NoSplash.splashFactory,
        );

        // Main view has its own transparent Material boundary inside NetworkSheet.
        final mainMaterialFinder = find.ancestor(
          of: find.byKey(const ValueKey('browser-exit-sheet')),
          matching: find.byType(Material),
        );
        final mainMaterial = tester.widget<Material>(mainMaterialFinder.first);
        expect(mainMaterial.type, MaterialType.transparency);

        // Tapping Exit node unmounts main view on the very next frame (no
        // lingering outgoing cross-fade widget).
        await tester.tap(exitRow);
        await tester.pump();
        expect(find.byKey(const ValueKey('browser-exit-sheet')), findsNothing);
        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsOneWidget,
        );

        final exitBack = find.byKey(const ValueKey('network-exit-node-back'));
        final backButton = tester.widget<TextButton>(exitBack);
        expect(backButton.style?.splashFactory, NoSplash.splashFactory);

        // Tapping Back unmounts exit sub-view immediately on the next frame.
        await tester.tap(exitBack);
        await tester.pump();
        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('browser-exit-sheet')),
          findsOneWidget,
        );
        await tester.pumpAndSettle();
      },
    );

    testWidgets(
      'does not render a Network diagnostics row or divider',
      (tester) async {
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => ElevatedButton(
                  onPressed: () => unawaited(
                    showNetworkSheet(
                      context,
                      state: const NetworkSheetStateData(
                        nodes: _sampleNodes,
                        selectedNodeName: null,
                        status: BrowserExitStatus.off,
                      ),
                    ),
                  ),
                  child: const Text('Open network'),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Open network'));
        await tester.pumpAndSettle();

        expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('network-sheet-diagnostics')),
          findsNothing,
        );
        expect(find.text('Network diagnostics'), findsNothing);
        expect(find.byType(BrowserSheetDivider), findsNothing);
      },
    );
  });
}

class _CountingObserver extends NavigatorObserver {
  _CountingObserver(this.onPush);

  final VoidCallback onPush;

  @override
  void didPush(Route<dynamic> route, Route<dynamic>? previousRoute) {
    super.didPush(route, previousRoute);
    onPush();
  }
}
