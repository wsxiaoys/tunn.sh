import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/browser/presentation/widgets/network_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import 'browser_widget_test_support.dart';

void main() {
  final darkTheme = testBrowserTheme(AppPalette.tunn);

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

  group('NetworkSheet Host rewrite sub-view & modal presentation', () {
    testWidgets(
      'omits Host rewrite row when empty and never renders Network diagnostics',
      (tester) async {
        await pumpNetworkSheet(
          tester,
          state: const NetworkSheetStateData(
            nodes: sampleExitNodes,
            selectedNodeName: null,
            status: BrowserExitStatus.off,
          ),
          callbacks: NetworkSheetCallbacks(
            onToggleRewriteHostOrigin: (_, _) {},
          ),
        );

        expect(
          find.byKey(const ValueKey('network-host-rewrite-row')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('network-sheet-diagnostics')),
          findsNothing,
        );
        expect(find.text('Network diagnostics'), findsNothing);
        expect(find.byType(BrowserSheetDivider), findsNothing);
      },
    );

    testWidgets(
      'switches in-sheet to Host rewrite view, toggles origin, and returns via back header without pushing a 3rd modal',
      (tester) async {
        final origins = <String, bool>{
          'dev-box.tunn:5173': false,
          'mac-studio.tunn:3000': true,
        };
        final toggled = <(String, bool)>[];
        var pushedRoutes = 0;

        await pumpNetworkSheetModal(
          tester,
          navigatorObservers: [_CountingObserver(() => pushedRoutes += 1)],
          openImmediately: false,
          readState: () => NetworkSheetStateData(
            nodes: sampleExitNodes,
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
        );

        final initialRoutes = pushedRoutes;
        await tester.tap(find.text('Open Network'));
        await tester.pumpAndSettle();
        expect(pushedRoutes, initialRoutes + 1);

        final rewriteRow = find.byKey(
          const ValueKey('network-host-rewrite-row'),
        );
        expect(rewriteRow, findsOneWidget);
        expect(find.text('Host rewrite'), findsOneWidget);
        expect(find.text('2 origins'), findsOneWidget);

        await tester.ensureVisible(rewriteRow);
        await tester.tap(rewriteRow);
        await tester.pump();

        // Switched in-sheet without pushing another modal route.
        expect(pushedRoutes, initialRoutes + 1);
        expect(
          find.byKey(const ValueKey('network-host-rewrite-view')),
          findsOneWidget,
        );
        expect(find.text('mac-studio.tunn:3000'), findsOneWidget);
        expect(find.text('dev-box.tunn:5173'), findsOneWidget);

        final devBoxSwitch = find.byKey(
          const ValueKey('network-rewrite-switch-dev-box.tunn:5173'),
        );
        expect(tester.widget<Switch>(devBoxSwitch).value, isFalse);
        await tester.tap(devBoxSwitch);
        await tester.pump();

        expect(toggled, [('dev-box.tunn:5173', true)]);
        expect(tester.widget<Switch>(devBoxSwitch).value, isTrue);

        await tester.tap(
          find.byKey(const ValueKey('network-host-rewrite-back')),
        );
        await tester.pump();
        expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('network-host-rewrite-view')),
          findsNothing,
        );
      },
    );

    testWidgets('showNetworkSheet presents on the root navigator', (
      tester,
    ) async {
      var rootPushes = 0;
      var nestedPushes = 0;

      await tester.pumpWidget(
        MaterialApp(
          navigatorObservers: [_CountingObserver(() => rootPushes += 1)],
          theme: darkTheme,
          home: Navigator(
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
                            nodes: sampleExitNodes,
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

  group('NetworkSheet Exit node list, selection & status', () {
    testWidgets(
      'lists eligible nodes first, disabled ineligible/sleeping/offline nodes below, empty state, and ineligible check icon',
      (tester) async {
        const mixedNodes = <RoomNode>[
          ...sampleExitNodes,
          RoomNode(
            name: 'now-sandbox',
            status: NodeStatus.sleeping,
            relay: true,
          ),
        ];

        await pumpNetworkSheet(
          tester,
          state: const NetworkSheetStateData(
            nodes: mixedNodes,
            selectedNodeName: 'tokyo-vps',
            status: BrowserExitStatus.directWan,
          ),
        );

        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pump();

        expect(find.text('Exit node'), findsOneWidget);
        expect(
          find.text('Route public sites through a room node'),
          findsOneWidget,
        );
        expect(find.text('Direct (Off)'), findsOneWidget);
        expect(find.text("Use this device's network"), findsOneWidget);
        expect(find.text('ROOM NODES'), findsOneWidget);

        expect(find.text('tokyo-vps'), findsOneWidget);
        expect(find.text('Active · Direct WAN'), findsOneWidget);
        expect(find.text('frankfurt-01'), findsOneWidget);
        expect(find.text('Online'), findsOneWidget);

        expect(find.text('Symmetric NAT'), findsOneWidget);
        expect(find.text('Exit unavailable'), findsOneWidget);
        expect(find.text('Sleeping'), findsOneWidget);
        expect(find.text('Offline'), findsOneWidget);

        for (final name in [
          'workstation-a',
          'build-box',
          'now-sandbox',
          'archive-01',
        ]) {
          final tile = tester.widget<ListTile>(
            find.byKey(ValueKey('exit-option-$name')),
          );
          expect(tile.enabled, isFalse);
          expect(tile.onTap, isNull);
        }

        // Eligible nodes appear above ineligible nodes.
        final frankfurtY = tester
            .getTopLeft(find.byKey(const ValueKey('exit-option-frankfurt-01')))
            .dy;
        final workstationY = tester
            .getTopLeft(find.byKey(const ValueKey('exit-option-workstation-a')))
            .dy;
        expect(frankfurtY, lessThan(workstationY));

        // Selected ineligible node shows subtle check icon.
        await tester.pumpWidget(const SizedBox.shrink());
        await pumpNetworkSheet(
          tester,
          state: const NetworkSheetStateData(
            nodes: sampleExitNodes,
            selectedNodeName: 'archive-01',
            status: BrowserExitStatus.directWan,
          ),
        );
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pump();
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('exit-option-archive-01')),
            matching: find.byIcon(Icons.check_rounded),
          ),
          findsOneWidget,
        );

        // Empty room shows empty state.
        await tester.pumpWidget(const SizedBox.shrink());
        await pumpNetworkSheet(
          tester,
          state: const NetworkSheetStateData(
            nodes: <RoomNode>[],
            selectedNodeName: null,
            status: BrowserExitStatus.off,
          ),
        );
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pump();
        expect(find.text('No nodes in this room yet'), findsOneWidget);
      },
    );

    testWidgets(
      'modal showNetworkSheet returns selected node, Direct (Off), or null on scrim dismiss',
      (tester) async {
        BrowserExitSelection? result;
        var completed = false;

        await pumpNetworkSheetModal(
          tester,
          openImmediately: false,
          readState: () => const NetworkSheetStateData(
            nodes: sampleExitNodes,
            selectedNodeName: 'tokyo-vps',
            status: BrowserExitStatus.directWan,
          ),
          onResult: (value) {
            result = value;
            completed = true;
          },
        );

        // 1. Pick a node.
        await tester.tap(find.text('Open Network'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('exit-option-frankfurt-01')),
        );
        await tester.pumpAndSettle();
        expect(completed, isTrue);
        expect(result, const BrowserExitSelection.node('frankfurt-01'));

        // 2. Pick Direct (Off).
        completed = false;
        await tester.tap(find.text('Open Network'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('exit-option-direct')));
        await tester.pumpAndSettle();
        expect(completed, isTrue);
        expect(result, const BrowserExitSelection.direct());

        // 3. Dismiss via scrim -> returns null.
        completed = false;
        await tester.tap(find.text('Open Network'));
        await tester.pumpAndSettle();
        await tester.tapAt(const Offset(10, 10));
        await tester.pumpAndSettle();
        expect(completed, isTrue);
        expect(result, isNull);
      },
    );

    testWidgets(
      'renders compact Network hub with live Exit node statuses (including amp sub-view) without room nodes inline',
      (tester) async {
        final state =
            ValueNotifier<({String? node, BrowserExitStatus status})>((
              node: null,
              status: BrowserExitStatus.off,
            ));
        addTearDown(state.dispose);

        await tester.pumpWidget(
          MaterialApp(
            theme: darkTheme,
            home: Scaffold(
              body: ListenableBuilder(
                listenable: state,
                builder: (context, _) => NetworkSheet(
                  state: NetworkSheetStateData(
                    nodes: sampleExitNodes,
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
        expect(find.text('Direct (Off)'), findsOneWidget);
        expect(find.byKey(const ValueKey('exit-option-tokyo-vps')), findsNothing);

        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.directWan);
        await tester.pump();
        expect(find.text('tokyo-vps · Direct WAN'), findsOneWidget);

        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.direct);
        await tester.pump();
        expect(find.text('tokyo-vps · Direct'), findsOneWidget);

        // peerRelay renders "amp" on both main row and exit sub-view.
        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.peerRelay);
        await tester.pump();
        final peerRelayFinder = find.text('tokyo-vps · amp');
        expect(peerRelayFinder, findsOneWidget);
        expect(
          tester.widget<Text>(peerRelayFinder).style?.color,
          darkTheme.colorScheme.onSurfaceVariant,
        );
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pump();
        expect(find.text('Active · amp'), findsOneWidget);
        expect(find.textContaining('Direct WAN'), findsNothing);
        await tester.tap(find.byKey(const ValueKey('network-exit-node-back')));
        await tester.pump();

        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.connecting);
        await tester.pump();
        expect(find.text('tokyo-vps · Connecting…'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('network-exit-node-loading')),
          findsOneWidget,
        );

        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.udpBlocked);
        await tester.pump();
        final udpFinder = find.text('tokyo-vps · UDP blocked');
        expect(udpFinder, findsOneWidget);
        expect(
          tester.widget<Text>(udpFinder).style?.color,
          darkTheme.colorScheme.error,
        );

        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.off);
        await tester.pump();
        expect(find.text('tokyo-vps'), findsOneWidget);
      },
    );

    testWidgets(
      'in-place exit selection stays open while connecting, surfaces inline errors, switches to Direct, and never pushes a 2nd route',
      (tester) async {
        final state = ValueNotifier<({String? node, BrowserExitStatus status})>(
          (node: null, status: BrowserExitStatus.off),
        );
        addTearDown(state.dispose);
        Completer<String?>? pending;
        var pushedRoutes = 0;

        await pumpNetworkSheetModal(
          tester,
          navigatorObservers: [_CountingObserver(() => pushedRoutes += 1)],
          openImmediately: false,
          refreshListenable: state,
          readState: () => NetworkSheetStateData(
            nodes: sampleExitNodes,
            selectedNodeName: state.value.node,
            status: state.value.status,
            vpnModeEnabled: true,
            vpnProfileInstalled: true,
          ),
          callbacks: NetworkSheetCallbacks(
            onSelectExitNode: (nodeName) {
              pending = Completer<String?>();
              return pending!.future;
            },
          ),
        );

        final initialRoutes = pushedRoutes;
        await tester.tap(find.text('Open Network'));
        await tester.pumpAndSettle();
        expect(pushedRoutes, initialRoutes + 1);

        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pumpAndSettle();
        expect(pushedRoutes, initialRoutes + 1);
        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsOneWidget,
        );

        // Tap tokyo-vps -> shows Connecting… + spinner.
        await tester.tap(find.byKey(const ValueKey('exit-option-tokyo-vps')));
        await tester.pump();
        expect(find.text('Connecting…'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('exit-option-tokyo-vps-loading')),
          findsOneWidget,
        );

        // Complete as direct-wan.
        state.value = (node: 'tokyo-vps', status: BrowserExitStatus.directWan);
        pending!.complete(null);
        await tester.pump();
        expect(find.text('Active · Direct WAN'), findsOneWidget);

        // Switch from active node back to Direct (Off) in-place.
        await tester.tap(find.byKey(const ValueKey('exit-option-direct')));
        await tester.pump();
        state.value = (node: null, status: BrowserExitStatus.off);
        pending!.complete(null);
        await tester.pump();
        expect(find.text('Active · Direct WAN'), findsNothing);

        // Tap frankfurt-01 and fail -> inline red error, also visible on main view.
        await tester.tap(
          find.byKey(const ValueKey('exit-option-frankfurt-01')),
        );
        await tester.pump();
        pending!.complete('exit handshake timed out');
        await tester.pump();

        final errFinder = find.text('exit handshake timed out');
        expect(errFinder, findsOneWidget);
        expect(
          tester.widget<Text>(errFinder).style?.color,
          darkTheme.colorScheme.error,
        );

        await tester.tap(find.byKey(const ValueKey('network-exit-node-back')));
        await tester.pump();
        expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
        expect(find.text('exit handshake timed out'), findsOneWidget);
      },
    );

    testWidgets(
      'switches inner menu views immediately with isolated Material ink and NoSplash on navigation triggers',
      (tester) async {
        await pumpNetworkSheetModal(
          tester,
          readState: () => const NetworkSheetStateData(
            nodes: sampleExitNodes,
            selectedNodeName: 'tokyo-vps',
            status: BrowserExitStatus.directWan,
            rewriteHostOrigins: {'dev-box.tunn:5173': true},
          ),
          callbacks: NetworkSheetCallbacks(
            onToggleRewriteHostOrigin: (_, _) {},
          ),
        );

        final exitRow = find.byKey(const ValueKey('network-exit-node-row'));
        final rewriteRow = find.byKey(
          const ValueKey('network-host-rewrite-row'),
        );

        expect(
          Theme.of(tester.element(exitRow)).splashFactory,
          NoSplash.splashFactory,
        );
        expect(
          Theme.of(tester.element(rewriteRow)).splashFactory,
          NoSplash.splashFactory,
        );

        final mainMaterial = tester.widget<Material>(
          find
              .ancestor(
                of: find.byKey(const ValueKey('browser-exit-sheet')),
                matching: find.byType(Material),
              )
              .first,
        );
        expect(mainMaterial.type, MaterialType.transparency);

        await tester.tap(exitRow);
        await tester.pump();
        expect(find.byKey(const ValueKey('browser-exit-sheet')), findsNothing);
        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsOneWidget,
        );

        final exitBack = find.byKey(const ValueKey('network-exit-node-back'));
        expect(
          tester.widget<TextButton>(exitBack).style?.splashFactory,
          NoSplash.splashFactory,
        );

        await tester.tap(exitBack);
        await tester.pump();
        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsNothing,
        );
        expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
      },
    );
  });

  group('NetworkSheet System VPN & Routing', () {
    testWidgets(
      'System VPN toggle is visible without 5-tap, handles loading/approval/errors/permission-denied, and shows Connecting…',
      (tester) async {
        // 1. Toggle loading -> approval without mock dialog.
        final completer = Completer<String?>();
        final calls = <bool>[];
        var vpnEnabled = false;
        var profileInstalled = false;
        late StateSetter rebuild;

        await tester.pumpWidget(
          MaterialApp(
            theme: darkTheme,
            home: Scaffold(
              body: StatefulBuilder(
                builder: (context, setState) {
                  rebuild = setState;
                  return NetworkSheet(
                    state: NetworkSheetStateData(
                      nodes: sampleExitNodes,
                      selectedNodeName: 'tokyo-vps',
                      status: BrowserExitStatus.directWan,
                      vpnModeEnabled: vpnEnabled,
                      vpnProfileInstalled: profileInstalled,
                    ),
                    callbacks: NetworkSheetCallbacks(
                      onToggleVpnMode: (next) async {
                        calls.add(next);
                        return completer.future;
                      },
                    ),
                  );
                },
              ),
            ),
          ),
        );

        expect(find.byKey(const ValueKey('exit-vpn-mode-row')), findsOneWidget);
        expect(
          find.text('Route all device traffic · Installs VPN profile'),
          findsOneWidget,
        );

        await tester.tap(find.byKey(const ValueKey('exit-vpn-mode-switch')));
        await tester.pump();
        expect(
          find.byKey(const ValueKey('vpn-profile-install-dialog')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('exit-vpn-mode-loading')),
          findsOneWidget,
        );
        expect(find.text('Installing VPN profile…'), findsOneWidget);
        expect(calls, [true]);

        rebuild(() {
          profileInstalled = true;
          vpnEnabled = true;
        });
        completer.complete(null);
        await tester.pump();

        expect(
          find.byKey(const ValueKey('exit-vpn-mode-loading')),
          findsNothing,
        );
        expect(
          tester
              .widget<Switch>(
                find.byKey(const ValueKey('exit-vpn-mode-switch')),
              )
              .value,
          isTrue,
        );
        expect(find.text('System VPN and exit routing'), findsOneWidget);
        expect(find.text('Active · All device traffic'), findsOneWidget);

        // 2. Permission denied subtitle.
        await pumpNetworkSheet(
          tester,
          state: const NetworkSheetStateData(
            nodes: sampleExitNodes,
            selectedNodeName: null,
            status: BrowserExitStatus.off,
            vpnPermissionDenied: true,
          ),
        );
        expect(find.text('Permission denied'), findsOneWidget);
        expect(
          tester
              .widget<Switch>(
                find.byKey(const ValueKey('exit-vpn-mode-switch')),
              )
              .value,
          isFalse,
        );

        // 3. Connecting… in Direct mode and error subtitle while enabled.
        await pumpNetworkSheet(
          tester,
          state: const NetworkSheetStateData(
            nodes: sampleExitNodes,
            selectedNodeName: null,
            status: BrowserExitStatus.off,
            vpnModeEnabled: true,
            vpnStatus: SystemVpnStatus.connecting,
            vpnProfileInstalled: true,
          ),
          callbacks: NetworkSheetCallbacks(
            onToggleVpnMode: (_) async => 'Room credentials unavailable.',
          ),
        );
        expect(find.text('Connecting…'), findsOneWidget);
        await tester.tap(find.byKey(const ValueKey('exit-vpn-mode-switch')));
        await tester.pump();
        expect(find.text('Room credentials unavailable.'), findsOneWidget);
      },
    );

    testWidgets(
      'shows async vpnError in red under System VPN row and clears when error resolves',
      (tester) async {
        final notifier = ValueNotifier<String?>(null);
        addTearDown(notifier.dispose);

        await pumpNetworkSheetModal(
          tester,
          refreshListenable: notifier,
          readState: () => NetworkSheetStateData(
            nodes: sampleExitNodes,
            selectedNodeName: null,
            status: BrowserExitStatus.off,
            vpnModeEnabled: true,
            vpnProfileInstalled: true,
            vpnError: notifier.value,
          ),
        );

        expect(find.text('Active · Direct'), findsOneWidget);
        expect(find.byKey(const ValueKey('exit-route-section')), findsNothing);

        notifier.value = 'tun: CreateTUNFromFile: operation not permitted';
        await tester.pump();
        final errFinder = find.text(
          'tun: CreateTUNFromFile: operation not permitted',
        );
        expect(errFinder, findsOneWidget);
        expect(
          tester.widget<Text>(errFinder).style?.color,
          darkTheme.colorScheme.error,
        );

        notifier.value = null;
        await tester.pump();
        expect(errFinder, findsNothing);
        expect(find.text('Active · Direct'), findsOneWidget);
      },
    );

    testWidgets(
      'routing section unlocks after 5 header taps, emits bypass/only/all, and syncs external exitRoute without clobbering active typing',
      (tester) async {
        final routes = <String>[];
        await pumpNetworkSheet(
          tester,
          state: const NetworkSheetStateData(
            nodes: sampleExitNodes,
            selectedNodeName: 'tokyo-vps',
            status: BrowserExitStatus.directWan,
          ),
          callbacks: NetworkSheetCallbacks(onExitRouteChanged: routes.add),
        );

        expect(find.byKey(const ValueKey('exit-route-section')), findsNothing);
        final header = find.byKey(const ValueKey('exit-sheet-header'));
        for (var i = 0; i < 4; i++) {
          await tester.tap(header);
          await tester.pump();
        }
        expect(find.byKey(const ValueKey('exit-route-section')), findsNothing);

        // 5th tap unlocks Routing section.
        await tester.tap(header);
        await tester.pump();
        expect(find.byKey(const ValueKey('exit-route-section')), findsOneWidget);
        expect(find.text('ROUTING'), findsOneWidget);
        expect(find.byKey(const ValueKey('exit-route-code-input')), findsNothing);

        final bypassButton = find.byKey(
          const ValueKey('exit-route-mode-bypass'),
        );
        await tester.ensureVisible(bypassButton);
        await tester.pumpAndSettle();
        await tester.tap(bypassButton);
        await tester.pumpAndSettle();
        expect(routes, isEmpty);
        final codeInput = find.byKey(const ValueKey('exit-route-code-input'));
        expect(tester.widget<TextField>(codeInput).controller?.text, isEmpty);

        await tester.ensureVisible(codeInput);
        await tester.pumpAndSettle();
        await tester.enterText(codeInput, '44');
        await tester.pump();
        expect(routes.last, 'bypass:44');

        final onlyButton = find.byKey(const ValueKey('exit-route-mode-only'));
        await tester.ensureVisible(onlyButton);
        await tester.pumpAndSettle();
        await tester.tap(onlyButton);
        await tester.pumpAndSettle();
        expect(routes.last, 'only:44');

        final allButton = find.byKey(const ValueKey('exit-route-mode-all'));
        await tester.ensureVisible(allButton);
        await tester.pumpAndSettle();
        await tester.tap(allButton);
        await tester.pumpAndSettle();
        expect(routes.last, '');
        expect(codeInput, findsNothing);

        // External exitRoute didUpdateWidget sync without clobbering active typing.
        await tester.pumpWidget(const SizedBox.shrink());
        final state =
            ValueNotifier<({String exitRoute, BrowserExitStatus status})>((
              exitRoute: 'bypass:86',
              status: BrowserExitStatus.directWan,
            ));
        addTearDown(state.dispose);

        await tester.pumpWidget(
          MaterialApp(
            theme: darkTheme,
            home: Scaffold(
              body: ListenableBuilder(
                listenable: state,
                builder: (context, _) => NetworkSheet(
                  state: NetworkSheetStateData(
                    nodes: sampleExitNodes,
                    selectedNodeName: 'tokyo-vps',
                    status: state.value.status,
                    exitRoute: state.value.exitRoute,
                  ),
                ),
              ),
            ),
          ),
        );

        expect(tester.widget<TextField>(codeInput).controller?.text, '86');
        await tester.ensureVisible(codeInput);
        await tester.pumpAndSettle();
        await tester.enterText(codeInput, '44');
        await tester.pump();

        // Unrelated status change does not clobber in-progress typing.
        state.value = (
          exitRoute: 'bypass:86',
          status: BrowserExitStatus.direct,
        );
        await tester.pump();
        expect(tester.widget<TextField>(codeInput).controller?.text, '44');

        state.value = (exitRoute: 'only:1', status: BrowserExitStatus.direct);
        await tester.pump();
        expect(tester.widget<TextField>(codeInput).controller?.text, '1');

        state.value = (exitRoute: '', status: BrowserExitStatus.direct);
        await tester.pump();
        expect(codeInput, findsNothing);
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
