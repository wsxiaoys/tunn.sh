import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_address_bar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_hub_sheet.dart';
import 'package:tunn_app/features/browser/presentation/widgets/network_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import 'browser_test_support.dart';

const List<RoomNode> _sampleNodes = <RoomNode>[
  RoomNode(name: 'tokyo-vps', status: NodeStatus.online, relay: true, nat: 'full-cone'),
  RoomNode(name: 'frankfurt-01', status: NodeStatus.online, relay: true, nat: 'cone'),
  RoomNode(name: 'workstation-a', status: NodeStatus.online, relay: true, nat: 'symmetric'),
  RoomNode(name: 'build-box', status: NodeStatus.online),
  RoomNode(name: 'archive-01', status: NodeStatus.offline, relay: true),
];

ThemeData _darkTheme() =>
    AppTheme.build(brightness: Brightness.dark, palette: AppPalette.tunn);

void main() {
  group('BrowserExitStatus & BrowserWorkspaceController exit state', () {
    test('status labels match expected strings', () {
      expect(BrowserExitStatus.off.label, 'Off');
      expect(BrowserExitStatus.connecting.label, 'connecting…');
      expect(BrowserExitStatus.direct.label, 'direct');
      expect(BrowserExitStatus.directWan.label, 'direct-wan');
      expect(BrowserExitStatus.peerRelay.label, 'amp');
      expect(BrowserExitStatus.udpBlocked.label, 'UDP blocked');
    });

    test('fromBridgeStatus maps peer-relay to BrowserExitStatus.peerRelay', () {
      expect(
        BrowserExitStatus.fromBridgeStatus('peer-relay', hasNode: true),
        BrowserExitStatus.peerRelay,
      );
      expect(
        BrowserExitStatus.fromBridgeStatus('peer-relay', hasNode: true),
        isNot(BrowserExitStatus.directWan),
      );
      expect(
        BrowserExitStatus.fromBridgeStatus(' Peer-Relay ', hasNode: true),
        BrowserExitStatus.peerRelay,
      );
    });

    test('selectExitNode resolves peer-relay status from bridge reply', () async {
      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(
        backend,
        setExitInvoker: (addr, node) async =>
            '{"ok":true,"node":"rig-a847c6","status":"peer-relay"}',
      );
      final endpoint = proxy.start(
        relay: 'tunn.sh',
        user: 'tunn',
        keyPem: 'k',
      );

      final workspace = BrowserWorkspaceController(
        startProxy: () async => endpoint,
        socksProxy: proxy,
      );
      addTearDown(workspace.dispose);
      await workspace.ensureProxy();

      expect(await workspace.selectExitNode('rig-a847c6'), isNull);
      expect(workspace.exitNodeName, 'rig-a847c6');
      expect(workspace.exitStatus, BrowserExitStatus.peerRelay);
    });

    test('selectExitNode toggles exit state and notifies listeners', () async {
      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
      );
      addTearDown(workspace.dispose);

      var proxyNotifications = 0;
      workspace.proxyState.addListener(() => proxyNotifications += 1);

      expect(workspace.exitNodeName, isNull);
      expect(workspace.exitStatus, BrowserExitStatus.off);

      await workspace.selectExitNode('tokyo-vps');
      expect(workspace.exitNodeName, 'tokyo-vps');
      expect(workspace.exitStatus, BrowserExitStatus.directWan);
      expect(proxyNotifications, 1);

      // Selecting the same node is a no-op.
      await workspace.selectExitNode('tokyo-vps');
      expect(proxyNotifications, 1);

      // Clearing with null or empty resets to Off.
      await workspace.selectExitNode('');
      expect(workspace.exitNodeName, isNull);
      expect(workspace.exitStatus, BrowserExitStatus.off);
      expect(proxyNotifications, 2);
    });

    test('System VPN mock state transitions notify listeners cleanly', () {
      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
      );
      addTearDown(workspace.dispose);

      var notifications = 0;
      workspace.proxyState.addListener(() => notifications += 1);

      expect(workspace.vpnModeEnabled, isFalse);
      expect(workspace.proxyState.vpnProfileInstalled, isFalse);
      expect(workspace.proxyState.vpnPermissionDenied, isFalse);

      workspace.proxyState.setVpnPermissionDenied(true);
      expect(workspace.proxyState.vpnPermissionDenied, isTrue);
      expect(notifications, 1);

      // Idempotent call does not notify.
      workspace.proxyState.setVpnPermissionDenied(true);
      expect(notifications, 1);

      // Marking profile installed clears permissionDenied.
      workspace.proxyState.markVpnProfileInstalled();
      expect(workspace.proxyState.vpnProfileInstalled, isTrue);
      expect(workspace.proxyState.vpnPermissionDenied, isFalse);
      expect(notifications, 2);

      // Enabling VPN mode updates state and notifies.
      workspace.setVpnModeEnabled(true);
      expect(workspace.vpnModeEnabled, isTrue);
      expect(notifications, 3);

      // Disabling VPN mode updates state and notifies.
      workspace.setVpnModeEnabled(false);
      expect(workspace.vpnModeEnabled, isFalse);
      expect(notifications, 4);
    });
  });

  group('NetworkSheet', () {
    testWidgets('lists eligible nodes first and ineligible nodes disabled below', (
      tester,
    ) async {
      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: const Scaffold(
            body: NetworkSheet(
              state: NetworkSheetStateData(
                nodes: _sampleNodes,
                selectedNodeName: 'tokyo-vps',
                status: BrowserExitStatus.directWan,
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await tester.pumpAndSettle();

      expect(find.text('Exit node'), findsOneWidget);
      expect(
        find.text('Route public sites through a room node'),
        findsOneWidget,
      );
      expect(find.text('Direct (Off)'), findsOneWidget);
      expect(find.text("Use this device's network"), findsOneWidget);
      expect(find.text('ROOM NODES'), findsOneWidget);

      // Eligible nodes
      expect(find.text('tokyo-vps'), findsOneWidget);
      expect(find.text('Active · Direct WAN'), findsOneWidget);
      expect(find.text('frankfurt-01'), findsOneWidget);
      expect(find.text('Online'), findsOneWidget);

      // Ineligible nodes with reasons and disabled state
      expect(find.text('workstation-a'), findsOneWidget);
      expect(find.text('Symmetric NAT'), findsOneWidget);
      expect(find.text('build-box'), findsOneWidget);
      expect(find.text('Exit unavailable'), findsOneWidget);
      expect(find.text('archive-01'), findsOneWidget);
      expect(find.text('Offline'), findsOneWidget);

      for (final name in ['workstation-a', 'build-box', 'archive-01']) {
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
    });

    testWidgets('shows empty state when room has no nodes', (tester) async {
      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: const Scaffold(
            body: NetworkSheet(
              state: NetworkSheetStateData(
                nodes: <RoomNode>[],
                selectedNodeName: null,
                status: BrowserExitStatus.off,
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await tester.pumpAndSettle();

      expect(find.text('No nodes in this room yet'), findsOneWidget);
    });

    testWidgets(
      'selects node, selects Direct (Off), and returns null on scrim dismiss',
      (tester) async {
        BrowserExitSelection? result;
        var completed = false;

        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    onPressed: () async {
                      completed = false;
                      result = await showNetworkSheet(
                        context,
                        state: const NetworkSheetStateData(
                          nodes: _sampleNodes,
                          selectedNodeName: 'tokyo-vps',
                          status: BrowserExitStatus.directWan,
                        ),
                      );
                      completed = true;
                    },
                    child: const Text('Open'),
                  ),
                ),
              ),
            ),
          ),
        );

        // 1. Pick a node
        await tester.tap(find.text('Open'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('exit-option-frankfurt-01')));
        await tester.pumpAndSettle();
        expect(completed, isTrue);
        expect(result, const BrowserExitSelection.node('frankfurt-01'));

        // 2. Pick Direct (Off)
        await tester.tap(find.text('Open'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('exit-option-direct')));
        await tester.pumpAndSettle();
        expect(completed, isTrue);
        expect(result, const BrowserExitSelection.direct());
        expect(result!.nodeName, isNull);

        // 3. Dismiss by tapping scrim -> returns null (no change)
        await tester.tap(find.text('Open'));
        await tester.pumpAndSettle();
        await tester.tapAt(const Offset(10, 10));
        await tester.pumpAndSettle();
        expect(completed, isTrue);
        expect(result, isNull);
      },
    );

    testWidgets('shows connecting spinner when selected node is connecting', (
      tester,
    ) async {
      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: const Scaffold(
            body: NetworkSheet(
              state: NetworkSheetStateData(
                nodes: _sampleNodes,
                selectedNodeName: 'tokyo-vps',
                status: BrowserExitStatus.connecting,
              ),
            ),
          ),
        ),
      );

      expect(find.text('tokyo-vps · Connecting…'), findsOneWidget);
      expect(find.byType(CircularProgressIndicator), findsOneWidget);

      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 250));

      expect(find.text('Connecting…'), findsOneWidget);
      expect(find.byType(CircularProgressIndicator), findsOneWidget);
    });

    testWidgets('shows amp wording for BrowserExitStatus.peerRelay', (
      tester,
    ) async {
      const nodes = <RoomNode>[
        RoomNode(
          name: 'rig-a847c6',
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
      ];

      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: const Scaffold(
            body: NetworkSheet(
              state: NetworkSheetStateData(
                nodes: nodes,
                selectedNodeName: 'rig-a847c6',
                status: BrowserExitStatus.peerRelay,
              ),
            ),
          ),
        ),
      );

      expect(find.text('rig-a847c6 · amp'), findsOneWidget);
      expect(find.textContaining('Direct WAN'), findsNothing);

      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await tester.pumpAndSettle();

      expect(find.text('Active · amp'), findsOneWidget);
      expect(find.textContaining('Direct WAN'), findsNothing);
    });

    testWidgets('shows subtle check icon if selected node became ineligible', (
      tester,
    ) async {
      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: const Scaffold(
            body: NetworkSheet(
              state: NetworkSheetStateData(
                nodes: _sampleNodes,
                selectedNodeName: 'archive-01',
                status: BrowserExitStatus.directWan,
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await tester.pumpAndSettle();

      final archiveTile = find.byKey(const ValueKey('exit-option-archive-01'));
      expect(archiveTile, findsOneWidget);
      expect(
        find.descendant(
          of: archiveTile,
          matching: find.byIcon(Icons.check_rounded),
        ),
        findsOneWidget,
      );
    });

    testWidgets(
      'routing section is hidden by default and unlocks after 5 taps on header',
      (tester) async {
        final routes = <String>[];
        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: Scaffold(
              body: NetworkSheet(
                state: const NetworkSheetStateData(
                  nodes: _sampleNodes,
                  selectedNodeName: 'tokyo-vps',
                  status: BrowserExitStatus.directWan,
                ),
                callbacks: NetworkSheetCallbacks(
                  onExitRouteChanged: routes.add,
                ),
              ),
            ),
          ),
        );

        expect(find.byKey(const ValueKey('exit-route-section')), findsNothing);

        final header = find.byKey(const ValueKey('exit-sheet-header'));
        for (var i = 0; i < 4; i++) {
          await tester.tap(header);
          await tester.pump();
        }
        expect(find.byKey(const ValueKey('exit-route-section')), findsNothing);

        // 5th tap unlocks the restrained Routing section.
        await tester.tap(header);
        await tester.pumpAndSettle();
        expect(find.byKey(const ValueKey('exit-route-section')), findsOneWidget);
        expect(find.text('ROUTING'), findsOneWidget);
        expect(find.byKey(const ValueKey('exit-route-code-input')), findsNothing);

        // Selecting Bypass leaves region code empty until user enters one.
        final bypassButton = find.byKey(const ValueKey('exit-route-mode-bypass'));
        await tester.ensureVisible(bypassButton);
        await tester.pumpAndSettle();
        await tester.tap(bypassButton);
        await tester.pumpAndSettle();
        expect(routes, isEmpty);
        final codeInput = find.byKey(const ValueKey('exit-route-code-input'));
        expect(codeInput, findsOneWidget);
        expect(tester.widget<TextField>(codeInput).controller?.text, isEmpty);

        // Editing region code emits updated bypass:<code>.
        await tester.ensureVisible(codeInput);
        await tester.pumpAndSettle();
        await tester.enterText(codeInput, '44');
        await tester.pump();
        expect(routes.last, 'bypass:44');

        // Switching to Only emits only:44.
        final onlyButton = find.byKey(const ValueKey('exit-route-mode-only'));
        await tester.ensureVisible(onlyButton);
        await tester.pumpAndSettle();
        await tester.tap(onlyButton);
        await tester.pumpAndSettle();
        expect(routes.last, 'only:44');

        // Switching back to All emits "" and hides code input.
        final allButton = find.byKey(const ValueKey('exit-route-mode-all'));
        await tester.ensureVisible(allButton);
        await tester.pumpAndSettle();
        await tester.tap(allButton);
        await tester.pumpAndSettle();
        expect(routes.last, '');
        expect(find.byKey(const ValueKey('exit-route-code-input')), findsNothing);
      },
    );

    testWidgets('routing section auto-unlocks when exitRoute is non-empty', (
      tester,
    ) async {
      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: const Scaffold(
            body: NetworkSheet(
              state: NetworkSheetStateData(
                nodes: _sampleNodes,
                selectedNodeName: 'tokyo-vps',
                status: BrowserExitStatus.directWan,
                exitRoute: 'only:86',
              ),
            ),
          ),
        ),
      );

      expect(find.byKey(const ValueKey('exit-route-section')), findsOneWidget);
      final field = tester.widget<TextField>(
        find.byKey(const ValueKey('exit-route-code-input')),
      );
      expect(field.controller?.text, '86');
    });

    testWidgets(
      'System VPN toggle is always visible without 5-tap while Routing stays hidden behind 5-tap',
      (tester) async {
        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: const Scaffold(
              body: NetworkSheet(
                state: NetworkSheetStateData(
                  nodes: _sampleNodes,
                  selectedNodeName: 'tokyo-vps',
                  status: BrowserExitStatus.directWan,
                ),
              ),
            ),
          ),
        );

        // System VPN is immediately visible without tapping the header.
        expect(find.byKey(const ValueKey('exit-vpn-mode-row')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('exit-vpn-mode-switch')),
          findsOneWidget,
        );
        expect(find.text('System VPN'), findsOneWidget);
        expect(
          find.text('Route all device traffic · Installs VPN profile'),
          findsOneWidget,
        );
        // Routing remains hidden until 5 taps.
        expect(find.byKey(const ValueKey('exit-route-section')), findsNothing);

        final header = find.byKey(const ValueKey('exit-sheet-header'));
        for (var i = 0; i < 4; i++) {
          await tester.tap(header);
          await tester.pump();
        }
        expect(find.byKey(const ValueKey('exit-route-section')), findsNothing);

        await tester.tap(header);
        await tester.pumpAndSettle();
        expect(find.byKey(const ValueKey('exit-route-section')), findsOneWidget);
      },
    );

    testWidgets(
      'vpnModeEnabled true keeps Routing hidden when exitRoute is empty',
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
                  vpnProfileInstalled: true,
                ),
              ),
            ),
          ),
        );

        expect(find.byKey(const ValueKey('exit-vpn-mode-row')), findsOneWidget);
        expect(find.byKey(const ValueKey('exit-route-section')), findsNothing);
        expect(
          find.text('System VPN and exit routing'),
          findsOneWidget,
        );
        expect(
          find.text('Active · Direct'),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'System VPN toggle calls onToggleVpnMode directly with loading indicator and no mock dialog',
      (tester) async {
        final completer = Completer<String?>();
        final calls = <bool>[];
        var vpnEnabled = false;
        var profileInstalled = false;
        var permissionDenied = false;

        late StateSetter rebuild;
        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: Scaffold(
              body: StatefulBuilder(
                builder: (context, setState) {
                  rebuild = setState;
                  return NetworkSheet(
                    state: NetworkSheetStateData(
                      nodes: _sampleNodes,
                      selectedNodeName: 'tokyo-vps',
                      status: BrowserExitStatus.directWan,
                      vpnModeEnabled: vpnEnabled,
                      vpnProfileInstalled: profileInstalled,
                      vpnPermissionDenied: permissionDenied,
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

        await tester.tap(find.byKey(const ValueKey('exit-vpn-mode-switch')));
        await tester.pump();

        // No mock dialog is shown; loading indicator is shown while awaiting.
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

        // Simulate user approving OS prompt -> state updates to enabled.
        rebuild(() {
          profileInstalled = true;
          vpnEnabled = true;
          permissionDenied = false;
        });
        completer.complete(null);
        await tester.pumpAndSettle();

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
        expect(
          find.text('System VPN and exit routing'),
          findsOneWidget,
        );
        expect(find.text('Active · All device traffic'), findsOneWidget);
      },
    );

    testWidgets(
      'System VPN permission denied state shows error subtitle',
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
                  vpnPermissionDenied: true,
                ),
              ),
            ),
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
      },
    );

    testWidgets(
      'System VPN renders error subtitle even when vpnModeEnabled is true',
      (tester) async {
        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: Scaffold(
              body: NetworkSheet(
                state: const NetworkSheetStateData(
                  nodes: _sampleNodes,
                  selectedNodeName: 'tokyo-vps',
                  status: BrowserExitStatus.off,
                  vpnModeEnabled: true,
                  vpnProfileInstalled: true,
                ),
                callbacks: NetworkSheetCallbacks(
                  onToggleVpnMode: (_) async => 'Room credentials unavailable.',
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.byKey(const ValueKey('exit-vpn-mode-switch')));
        await tester.pumpAndSettle();

        expect(find.text('Room credentials unavailable.'), findsOneWidget);
      },
    );
  });

  group('BrowserAddressBar exit badge', () {
    testWidgets('shows active exit icon on public URL and isolates tap', (
      tester,
    ) async {
      final controller = TextEditingController(text: 'example.com');
      final focusNode = FocusNode();
      addTearDown(controller.dispose);
      addTearDown(focusNode.dispose);

      final accent = AppPalette.tunn.accentFor(Brightness.dark);
      var badgeTapped = 0;
      var barTapped = 0;

      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: Scaffold(
            body: BrowserAddressBar(
              controller: controller,
              focusNode: focusNode,
              url: 'https://example.com',
              accent: accent,
              editing: false,
              exitNodeName: 'tokyo-vps',
              onTapExitBadge: () => badgeTapped += 1,
              onTap: () => barTapped += 1,
              onSubmitted: (_) {},
              onChanged: (_) {},
            ),
          ),
        ),
      );

      final badge = find.byKey(const ValueKey('address-bar-exit-badge'));
      expect(badge, findsOneWidget);
      expect(
        find.descendant(of: badge, matching: find.byType(Text)),
        findsNothing,
      );
      final icon = tester.widget<Icon>(
        find.descendant(of: badge, matching: find.byType(Icon)),
      );
      expect(icon.icon, Icons.outbound_rounded);
      expect(icon.color, accent);
      final tooltip = tester.widget<Tooltip>(
        find.descendant(of: badge, matching: find.byType(Tooltip)),
      );
      expect(tooltip.message, 'Exit: tokyo-vps');

      await tester.tap(badge);
      await tester.pump();
      expect(badgeTapped, 1);
      expect(barTapped, 0);
    });

    testWidgets('shows outlined Direct icon when off on public URL', (
      tester,
    ) async {
      final controller = TextEditingController(text: 'example.com');
      final focusNode = FocusNode();
      addTearDown(controller.dispose);
      addTearDown(focusNode.dispose);

      final theme = _darkTheme();
      final accent = AppPalette.tunn.accentFor(Brightness.dark);
      var badgeTapped = 0;

      await tester.pumpWidget(
        MaterialApp(
          theme: theme,
          home: Scaffold(
            body: BrowserAddressBar(
              controller: controller,
              focusNode: focusNode,
              url: 'https://example.com',
              accent: accent,
              editing: false,
              onTapExitBadge: () => badgeTapped += 1,
              onTap: () {},
              onSubmitted: (_) {},
              onChanged: (_) {},
            ),
          ),
        ),
      );

      final badge = find.byKey(const ValueKey('address-bar-exit-badge'));
      expect(badge, findsOneWidget);
      expect(
        find.descendant(of: badge, matching: find.byType(Text)),
        findsNothing,
      );
      final icon = tester.widget<Icon>(
        find.descendant(of: badge, matching: find.byType(Icon)),
      );
      expect(icon.icon, Icons.outbound_outlined);
      expect(icon.color, isNot(accent));
      final tooltip = tester.widget<Tooltip>(
        find.descendant(of: badge, matching: find.byType(Tooltip)),
      );
      expect(tooltip.message, 'Direct');

      await tester.tap(badge);
      await tester.pump();
      expect(badgeTapped, 1);
    });

    testWidgets('hidden on *.tunn URLs and when onTapExitBadge is null', (
      tester,
    ) async {
      final controller = TextEditingController(text: 'workstation-a.tunn:5173');
      final focusNode = FocusNode();
      addTearDown(controller.dispose);
      addTearDown(focusNode.dispose);

      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: Scaffold(
            body: BrowserAddressBar(
              controller: controller,
              focusNode: focusNode,
              url: 'http://workstation-a.tunn:5173',
              accent: AppPalette.tunn.accentFor(Brightness.dark),
              editing: false,
              exitNodeName: 'tokyo-vps',
              onTapExitBadge: () {},
              onTap: () {},
              onSubmitted: (_) {},
              onChanged: (_) {},
            ),
          ),
        ),
      );

      expect(
        find.byKey(const ValueKey('address-bar-exit-badge')),
        findsNothing,
      );

      // Also hidden on public URL when onTapExitBadge is omitted.
      controller.text = 'example.com';
      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: Scaffold(
            body: BrowserAddressBar(
              controller: controller,
              focusNode: focusNode,
              url: 'https://example.com',
              accent: AppPalette.tunn.accentFor(Brightness.dark),
              editing: false,
              onTap: () {},
              onSubmitted: (_) {},
              onChanged: (_) {},
            ),
          ),
        ),
      );

      expect(
        find.byKey(const ValueKey('address-bar-exit-badge')),
        findsNothing,
      );
    });
  });

  group('BrowserHubSheet exit badge', () {
    testWidgets(
      'shows direct/active icon in URL bar, updates workspace, and survives dismiss',
      (tester) async {
        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
        );
        workspace.updateNodes(_sampleNodes);
        addTearDown(workspace.dispose);

        final theme = _darkTheme();
        await tester.pumpWidget(
          MaterialApp(
            theme: theme,
            home: Scaffold(
              body: BrowserHubSheet(workspace: workspace, onOpenBrowser: () {}),
            ),
          ),
        );

        final badge = find.byKey(const ValueKey('hub-exit-badge'));
        expect(badge, findsOneWidget);
        expect(
          find.descendant(of: badge, matching: find.byType(Text)),
          findsNothing,
        );
        expect(
          find.descendant(
            of: badge,
            matching: find.byIcon(Icons.outbound_outlined),
          ),
          findsOneWidget,
        );
        expect(
          tester
              .widget<Tooltip>(
                find.descendant(of: badge, matching: find.byType(Tooltip)),
              )
              .message,
          'Direct',
        );

        // Open sheet, navigate to Exit node sub-view, and select tokyo-vps
        // (sheet stays open showing result)
        await tester.tap(badge);
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('exit-option-tokyo-vps')));
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsOneWidget,
        );
        expect(workspace.exitNodeName, 'tokyo-vps');

        // Dismiss sheet on scrim
        await tester.tapAt(const Offset(10, 10));
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('network-exit-node-view')),
          findsNothing,
        );
        expect(find.byKey(const ValueKey('browser-exit-sheet')), findsNothing);
        final activeIcon = tester.widget<Icon>(
          find.descendant(of: badge, matching: find.byType(Icon)),
        );
        expect(activeIcon.icon, Icons.outbound_rounded);
        expect(activeIcon.color, theme.colorScheme.primary);
        expect(
          tester
              .widget<Tooltip>(
                find.descendant(of: badge, matching: find.byType(Tooltip)),
              )
              .message,
          'Exit: tokyo-vps',
        );

        // Reopen sheet and dismiss on scrim -> keeps tokyo-vps
        await tester.tap(badge);
        await tester.pumpAndSettle();
        await tester.tapAt(const Offset(10, 10));
        await tester.pumpAndSettle();

        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(
          find.descendant(
            of: badge,
            matching: find.byIcon(Icons.outbound_rounded),
          ),
          findsOneWidget,
        );

        // Typing text swaps the badge for the Clear button; clearing restores it.
        await tester.enterText(
          find.byKey(const ValueKey('browser-hub-sheet-address-input')),
          'example.com',
        );
        await tester.pump();
        expect(badge, findsNothing);
        expect(find.byTooltip('Clear'), findsOneWidget);

        await tester.tap(find.byTooltip('Clear'));
        await tester.pump();
        expect(badge, findsOneWidget);
      },
    );
  });

  group('BrowserPage exit picker wiring', () {
    testWidgets('tapping address bar badge opens picker and updates exit', (
      tester,
    ) async {
      final driverFactory = FakeBrowserDriverFactory();
      addTearDown(driverFactory.disposeAll);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        createDriver: driverFactory.call,
      );
      addTearDown(workspace.dispose);

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'demo',
            self: 'phone',
            nodes: _sampleNodes,
          ),
        ),
      );
      await roomController.init();
      addTearDown(roomController.dispose);

      workspace.updateNodes(_sampleNodes);
      await workspace.selectExitNode('tokyo-vps');
      await workspace.ensureProxy();
      await workspace.openUrl('https://example.com');
      driverFactory.last.navigation.value = navigationState(
        url: 'https://example.com',
        title: 'Example Domain',
      );

      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: BrowserPage(
            workspace: workspace,
            roomController: roomController,
            palette: AppPalette.tunn,
            tabBodyBuilder: (context, tab) => const ColoredBox(
              color: Color(0xFF101216),
              child: Center(child: Text('Example Domain')),
            ),
          ),
        ),
      );
      await tester.pumpAndSettle();

      final badge = find.byKey(const ValueKey('address-bar-exit-badge'));
      expect(badge, findsOneWidget);

      await tester.tap(badge);
      await tester.pumpAndSettle();

      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);

      // Switch to Direct (Off) via Exit node sub-view -> sheet stays open;
      // dismiss and verify badge stays visible as outlined Direct icon
      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(const ValueKey('exit-option-direct')));
      await tester.pumpAndSettle();

      expect(
        find.byKey(const ValueKey('network-exit-node-view')),
        findsOneWidget,
      );
      expect(workspace.exitNodeName, isNull);

      await tester.tapAt(const Offset(10, 10));
      await tester.pumpAndSettle();

      expect(badge, findsOneWidget);
      expect(
        find.descendant(
          of: badge,
          matching: find.byIcon(Icons.outbound_outlined),
        ),
        findsOneWidget,
      );
      expect(
        tester
            .widget<Tooltip>(
              find.descendant(of: badge, matching: find.byType(Tooltip)),
            )
            .message,
        'Direct',
      );

      // Reopen via off-state address bar icon and pick frankfurt-01
      await tester.tap(badge);
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(const ValueKey('exit-option-frankfurt-01')));
      await tester.pumpAndSettle();

      expect(
        find.byKey(const ValueKey('network-exit-node-view')),
        findsOneWidget,
      );
      expect(workspace.exitNodeName, 'frankfurt-01');

      await tester.tapAt(const Offset(10, 10));
      await tester.pumpAndSettle();

      expect(badge, findsOneWidget);
      expect(
        find.descendant(
          of: badge,
          matching: find.byIcon(Icons.outbound_rounded),
        ),
        findsOneWidget,
      );
      expect(
        tester
            .widget<Tooltip>(
              find.descendant(of: badge, matching: find.byType(Tooltip)),
            )
            .message,
        'Exit: frankfurt-01',
      );
    });
  });
}
