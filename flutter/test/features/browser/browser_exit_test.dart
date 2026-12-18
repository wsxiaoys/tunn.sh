import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_address_bar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_exit_sheet.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_hub_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/room_doubles.dart';
import 'browser_test_support.dart';

const List<RoomNode> _sampleNodes = <RoomNode>[
  RoomNode(name: 'tokyo-vps', online: true, relay: true, nat: 'full-cone'),
  RoomNode(name: 'frankfurt-01', online: true, relay: true, nat: 'cone'),
  RoomNode(name: 'workstation-a', online: true, relay: true, nat: 'symmetric'),
  RoomNode(name: 'build-box', online: true),
  RoomNode(name: 'archive-01', online: false, relay: true),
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
      expect(BrowserExitStatus.udpBlocked.label, 'UDP blocked');
    });

    test('selectExitNode toggles exit state and notifies listeners', () {
      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
      );
      addTearDown(workspace.dispose);

      var proxyNotifications = 0;
      workspace.proxyState.addListener(() => proxyNotifications += 1);

      expect(workspace.exitNodeName, isNull);
      expect(workspace.exitStatus, BrowserExitStatus.off);

      workspace.selectExitNode('tokyo-vps');
      expect(workspace.exitNodeName, 'tokyo-vps');
      expect(workspace.exitStatus, BrowserExitStatus.directWan);
      expect(proxyNotifications, 1);

      // Selecting the same node is a no-op.
      workspace.selectExitNode('tokyo-vps');
      expect(proxyNotifications, 1);

      // Clearing with null or empty resets to Off.
      workspace.selectExitNode('');
      expect(workspace.exitNodeName, isNull);
      expect(workspace.exitStatus, BrowserExitStatus.off);
      expect(proxyNotifications, 2);
    });

    test('setExitRoute normalizes values and notifies only on change', () {
      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
      );
      addTearDown(workspace.dispose);

      var proxyNotifications = 0;
      workspace.proxyState.addListener(() => proxyNotifications += 1);

      expect(workspace.exitRoute, '');

      // Normalizing whitespace or 'all' when already '' is a no-op.
      workspace.setExitRoute('  ');
      workspace.setExitRoute('all');
      workspace.setExitRoute('ALL');
      expect(workspace.exitRoute, '');
      expect(proxyNotifications, 0);

      workspace.setExitRoute('bypass:86');
      expect(workspace.exitRoute, 'bypass:86');
      expect(proxyNotifications, 1);

      // Same value does not notify again.
      workspace.setExitRoute(' bypass:86 ');
      expect(proxyNotifications, 1);

      workspace.setExitRoute('only:81');
      expect(workspace.exitRoute, 'only:81');
      expect(proxyNotifications, 2);

      // 'all' normalizes back to ''.
      workspace.setExitRoute('all');
      expect(workspace.exitRoute, '');
      expect(proxyNotifications, 3);
    });
  });

  group('BrowserExitSheet', () {
    testWidgets('lists eligible nodes first and ineligible nodes disabled below', (
      tester,
    ) async {
      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: const Scaffold(
            body: BrowserExitSheet(
              nodes: _sampleNodes,
              selectedNodeName: 'tokyo-vps',
              status: BrowserExitStatus.directWan,
            ),
          ),
        ),
      );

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
      expect(find.text('Active'), findsOneWidget);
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
            body: BrowserExitSheet(
              nodes: <RoomNode>[],
              selectedNodeName: null,
              status: BrowserExitStatus.off,
            ),
          ),
        ),
      );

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
                      result = await showBrowserExitSheet(
                        context,
                        nodes: _sampleNodes,
                        selectedNodeName: 'tokyo-vps',
                        status: BrowserExitStatus.directWan,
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
        await tester.tap(find.byKey(const ValueKey('exit-option-frankfurt-01')));
        await tester.pumpAndSettle();
        expect(completed, isTrue);
        expect(result, const BrowserExitSelection.node('frankfurt-01'));

        // 2. Pick Direct (Off)
        await tester.tap(find.text('Open'));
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
            body: BrowserExitSheet(
              nodes: _sampleNodes,
              selectedNodeName: 'tokyo-vps',
              status: BrowserExitStatus.connecting,
            ),
          ),
        ),
      );

      expect(find.text('Connecting…'), findsOneWidget);
      expect(find.byType(CircularProgressIndicator), findsOneWidget);
    });

    testWidgets('shows subtle check icon if selected node became ineligible', (
      tester,
    ) async {
      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: const Scaffold(
            body: BrowserExitSheet(
              nodes: _sampleNodes,
              selectedNodeName: 'archive-01',
              status: BrowserExitStatus.directWan,
            ),
          ),
        ),
      );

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
      'routing section is hidden by default, stays hidden after 4 taps, and unlocks on 5th tap',
      (tester) async {
        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: const Scaffold(
              body: BrowserExitSheet(
                nodes: _sampleNodes,
                selectedNodeName: 'tokyo-vps',
                status: BrowserExitStatus.directWan,
              ),
            ),
          ),
        );

        final header = find.byKey(const ValueKey('exit-sheet-header'));
        final routeSection = find.byKey(const ValueKey('exit-route-section'));

        expect(header, findsOneWidget);
        expect(routeSection, findsNothing);

        for (var i = 0; i < BrowserExitSheet.routeUnlockTaps - 1; i++) {
          await tester.tap(header);
          await tester.pump();
          expect(routeSection, findsNothing);
        }

        await tester.tap(header);
        await tester.pump();
        expect(routeSection, findsOneWidget);
        expect(find.text('ROUTING'), findsOneWidget);
        expect(find.byKey(const ValueKey('exit-route-mode-all')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('exit-route-mode-bypass')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('exit-route-mode-only')),
          findsOneWidget,
        );
        expect(find.byKey(const ValueKey('exit-route-code-row')), findsNothing);
      },
    );

    testWidgets(
      'switching routing mode and editing region code emits canonical routes',
      (tester) async {
        final emitted = <String>[];

        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: Scaffold(
              body: BrowserExitSheet(
                nodes: _sampleNodes,
                selectedNodeName: 'tokyo-vps',
                status: BrowserExitStatus.directWan,
                onExitRouteChanged: emitted.add,
              ),
            ),
          ),
        );

        final header = find.byKey(const ValueKey('exit-sheet-header'));
        for (var i = 0; i < BrowserExitSheet.routeUnlockTaps; i++) {
          await tester.tap(header);
          await tester.pump();
        }
        expect(
          find.byKey(const ValueKey('exit-route-section')),
          findsOneWidget,
        );

        // All -> Bypass emits 'bypass:86'
        await tester.tap(find.byKey(const ValueKey('exit-route-mode-bypass')));
        await tester.pump();
        expect(emitted, ['bypass:86']);
        expect(
          find.byKey(const ValueKey('exit-route-code-row')),
          findsOneWidget,
        );
        expect(find.text('Region code'), findsOneWidget);
        expect(find.text('Bypass matching traffic'), findsOneWidget);

        // Bypass -> Only emits 'only:86'
        await tester.tap(find.byKey(const ValueKey('exit-route-mode-only')));
        await tester.pump();
        expect(emitted, ['bypass:86', 'only:86']);
        expect(find.text('Exit only matching traffic'), findsOneWidget);

        // Editing code to '81' emits 'only:81'
        await tester.enterText(
          find.byKey(const ValueKey('exit-route-code-input')),
          '81',
        );
        await tester.pump();
        expect(emitted, ['bypass:86', 'only:86', 'only:81']);

        // Switching back to All emits '' and hides code row
        await tester.tap(find.byKey(const ValueKey('exit-route-mode-all')));
        await tester.pump();
        expect(emitted, ['bypass:86', 'only:86', 'only:81', '']);
        expect(find.byKey(const ValueKey('exit-route-code-row')), findsNothing);
      },
    );

    testWidgets(
      'reopening with non-default exitRoute shows routing section immediately',
      (tester) async {
        await tester.pumpWidget(
          MaterialApp(
            theme: _darkTheme(),
            home: const Scaffold(
              body: BrowserExitSheet(
                nodes: _sampleNodes,
                selectedNodeName: 'tokyo-vps',
                status: BrowserExitStatus.directWan,
                exitRoute: 'bypass:86',
              ),
            ),
          ),
        );

        expect(
          find.byKey(const ValueKey('exit-route-section')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('exit-route-code-row')),
          findsOneWidget,
        );
        expect(find.text('Bypass matching traffic'), findsOneWidget);
        final input = tester.widget<TextField>(
          find.byKey(const ValueKey('exit-route-code-input')),
        );
        expect(input.controller?.text, '86');
      },
    );
  });

  group('BrowserAddressBar exit badge', () {
    testWidgets('shown on public URL and triggers onTapExitBadge', (
      tester,
    ) async {
      final controller = TextEditingController(text: 'example.com');
      final focusNode = FocusNode();
      addTearDown(controller.dispose);
      addTearDown(focusNode.dispose);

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
              accent: AppPalette.tunn.accentFor(Brightness.dark),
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
      expect(find.text('tokyo-vps'), findsOneWidget);

      await tester.tap(badge);
      await tester.pump();
      expect(badgeTapped, 1);
      expect(barTapped, 0);
    });

    testWidgets('shows subtle Exit pill when off on public URL', (
      tester,
    ) async {
      final controller = TextEditingController(text: 'example.com');
      final focusNode = FocusNode();
      addTearDown(controller.dispose);
      addTearDown(focusNode.dispose);

      var badgeTapped = 0;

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
      expect(find.descendant(of: badge, matching: find.text('Exit')), findsOneWidget);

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
    testWidgets('shows off/active pill in URL bar, updates workspace, and survives dismiss', (
      tester,
    ) async {
      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
      );
      workspace.updateNodes(_sampleNodes);
      addTearDown(workspace.dispose);

      await tester.pumpWidget(
        MaterialApp(
          theme: _darkTheme(),
          home: Scaffold(
            body: BrowserHubSheet(
              workspace: workspace,
              onOpenBrowser: () {},
            ),
          ),
        ),
      );

      final badge = find.byKey(const ValueKey('hub-exit-badge'));
      expect(badge, findsOneWidget);
      expect(
        find.descendant(of: badge, matching: find.text('Exit')),
        findsOneWidget,
      );

      // Open sheet and select tokyo-vps
      await tester.tap(badge);
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(const ValueKey('exit-option-tokyo-vps')));
      await tester.pumpAndSettle();

      expect(workspace.exitNodeName, 'tokyo-vps');
      expect(
        find.descendant(of: badge, matching: find.text('tokyo-vps')),
        findsOneWidget,
      );

      // Reopen sheet and dismiss on scrim -> keeps tokyo-vps
      await tester.tap(badge);
      await tester.pumpAndSettle();
      await tester.tapAt(const Offset(10, 10));
      await tester.pumpAndSettle();

      expect(workspace.exitNodeName, 'tokyo-vps');
      expect(
        find.descendant(of: badge, matching: find.text('tokyo-vps')),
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
    });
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
      workspace.selectExitNode('tokyo-vps');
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

      // Switch to Direct (Off) -> badge stays visible as subtle "Exit" pill
      await tester.tap(find.byKey(const ValueKey('exit-option-direct')));
      await tester.pumpAndSettle();

      expect(workspace.exitNodeName, isNull);
      expect(badge, findsOneWidget);
      expect(find.descendant(of: badge, matching: find.text('Exit')), findsOneWidget);
      expect(find.text('Exit off'), findsOneWidget);

      // Reopen via off-state address bar pill and pick frankfurt-01
      await tester.tap(badge);
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(const ValueKey('exit-option-frankfurt-01')));
      await tester.pumpAndSettle();

      expect(workspace.exitNodeName, 'frankfurt-01');
      expect(badge, findsOneWidget);
      expect(
        find.descendant(of: badge, matching: find.text('frankfurt-01')),
        findsOneWidget,
      );
      expect(find.text('Exit: frankfurt-01'), findsOneWidget);
    });
  });
}
