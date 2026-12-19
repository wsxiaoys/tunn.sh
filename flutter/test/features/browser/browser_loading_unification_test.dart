import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_surface_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/room_doubles.dart';
import 'browser_test_support.dart';

void main() {
  group('resolveBrowserSurfaceState', () {
    test('top progress bar is strictly exclusive with connecting, empty, error, and editing', () {
      final driver = FakeBrowserWebViewDriver();
      final tab = BrowserTab(
        id: 't1',
        initialUrl: 'http://workstation-a.tunn:3000/',
        driver: driver,
      );
      addTearDown(tab.dispose);

      // Fresh load: connecting overlay owns loading, top progress bar is off.
      driver.navigation.value = const BrowserNavigationState(
        url: 'http://workstation-a.tunn:3000/',
        title: '',
        canGoBack: false,
        canGoForward: false,
        isLoading: true,
        progress: 0.1,
      );
      expect(
        resolveBrowserSurfaceState(
          proxyStatus: BrowserProxyStatus.ready,
          hasTabs: true,
          addressEditing: false,
          activeTab: tab,
        ),
        const BrowserSurfaceState(
          body: BrowserBodyView.connecting,
          showTopProgressBar: false,
          showStopAction: true,
        ),
      );

      // Once painted, subsequent navigation shows ONLY the top progress bar.
      driver.navigation.value = const BrowserNavigationState(
        url: 'http://workstation-a.tunn:3000/',
        title: 'App',
        canGoBack: false,
        canGoForward: false,
        isLoading: false,
        progress: 1.0,
      );
      driver.navigation.value = const BrowserNavigationState(
        url: 'http://workstation-a.tunn:3000/next',
        title: 'App',
        canGoBack: true,
        canGoForward: false,
        isLoading: true,
        progress: 0.4,
      );
      expect(
        resolveBrowserSurfaceState(
          proxyStatus: BrowserProxyStatus.ready,
          hasTabs: true,
          addressEditing: false,
          activeTab: tab,
        ),
        const BrowserSurfaceState(
          body: BrowserBodyView.page,
          showTopProgressBar: true,
          showStopAction: true,
        ),
      );

      // Empty (no tabs) and address-bar editing both suppress the top progress bar.
      expect(
        resolveBrowserSurfaceState(
          proxyStatus: BrowserProxyStatus.ready,
          hasTabs: false,
          addressEditing: false,
          activeTab: null,
        ),
        const BrowserSurfaceState(
          body: BrowserBodyView.empty,
          showTopProgressBar: false,
          showStopAction: false,
        ),
      );
      expect(
        resolveBrowserSurfaceState(
          proxyStatus: BrowserProxyStatus.ready,
          hasTabs: true,
          addressEditing: true,
          activeTab: tab,
        ).showTopProgressBar,
        isFalse,
      );
    });
  });

  group('BrowserPage loading unification', () {
    Future<RoomController> readyRoom() async {
      final room = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
          ),
        ),
      );
      await room.init();
      return room;
    }

    testWidgets(
      'first load suppresses AppBar LinearProgressIndicator while _ConnectingOverlay is shown',
      (tester) async {
        final drivers = <FakeBrowserWebViewDriver>[];
        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: () {
            final d = FakeBrowserWebViewDriver();
            drivers.add(d);
            return d;
          },
        );
        addTearDown(workspace.dispose);
        final room = await readyRoom();
        await workspace.ensureProxy();
        await workspace.openUrl('http://workstation-a.tunn:3000/');

        await tester.pumpWidget(
          MaterialApp(
            home: BrowserPage(
              workspace: workspace,
              roomController: room,
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pump();
        drivers.first.navigation.value = const BrowserNavigationState(
          url: 'http://workstation-a.tunn:3000/',
          title: '',
          canGoBack: false,
          canGoForward: false,
          isLoading: true,
          progress: 0.1,
        );
        await tester.pump();

        expect(find.byKey(const ValueKey('browser-connecting')), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
        expect(find.byType(LinearProgressIndicator), findsNothing);
      },
    );

    testWidgets(
      'address-bar editing hides top LinearProgressIndicator while tab loads',
      (tester) async {
        final drivers = <FakeBrowserWebViewDriver>[];
        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: () {
            final d = FakeBrowserWebViewDriver();
            drivers.add(d);
            return d;
          },
        );
        addTearDown(workspace.dispose);
        final room = await readyRoom();
        await workspace.ensureProxy();
        await workspace.openUrl('http://workstation-a.tunn:3000/');

        await tester.pumpWidget(
          MaterialApp(
            home: BrowserPage(
              workspace: workspace,
              roomController: room,
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pump();
        // Paint first load, then start a second navigation so page progress bar shows.
        drivers.first.navigation.value = const BrowserNavigationState(
          url: 'http://workstation-a.tunn:3000/',
          title: 'App',
          canGoBack: false,
          canGoForward: false,
          isLoading: false,
          progress: 1.0,
        );
        await tester.pump();
        drivers.first.navigation.value = const BrowserNavigationState(
          url: 'http://workstation-a.tunn:3000/next',
          title: 'App',
          canGoBack: true,
          canGoForward: false,
          isLoading: true,
          progress: 0.45,
        );
        await tester.pump();
        expect(find.byType(LinearProgressIndicator), findsOneWidget);

        // Focus address bar -> progress bar hides.
        await tester.tap(find.textContaining('workstation-a.tunn'));
        await tester.pump();
        expect(find.byType(LinearProgressIndicator), findsNothing);

        // Cancel editing -> progress bar returns.
        await tester.tap(find.byKey(const ValueKey('address-cancel')));
        await tester.pump();
        expect(find.byType(LinearProgressIndicator), findsOneWidget);
      },
    );

    testWidgets(
      'proxy starting uses unified framed TunnSurfaceOverlay with host label',
      (tester) async {
        final proxyGate = Completer<TunnSocksEndpoint>();
        final workspace = BrowserWorkspaceController(
          startProxy: () => proxyGate.future,
          createDriver: FakeBrowserWebViewDriver.new,
        );
        addTearDown(workspace.dispose);
        final room = await readyRoom();
        unawaited(workspace.openUrl('http://workstation-a.tunn:3000/'));

        await tester.pumpWidget(
          MaterialApp(
            home: BrowserPage(
              workspace: workspace,
              roomController: room,
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pump();

        expect(
          find.byKey(const ValueKey('browser-proxy-starting')),
          findsOneWidget,
        );
        expect(find.text('Connecting to workstation-a.tunn…'), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
        expect(find.byType(LinearProgressIndicator), findsNothing);
      },
    );

    testWidgets(
      'tapping AppBar Reload on a load error delegates to retry() and clears error view',
      (tester) async {
        final drivers = <FakeBrowserWebViewDriver>[];
        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: () {
            final d = FakeBrowserWebViewDriver();
            drivers.add(d);
            return d;
          },
        );
        addTearDown(workspace.dispose);
        final room = await readyRoom();
        await workspace.ensureProxy();
        await workspace.openUrl('http://workstation-a.tunn:3000/');

        await tester.pumpWidget(
          MaterialApp(
            home: BrowserPage(
              workspace: workspace,
              roomController: room,
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pump();

        drivers.first.error.value = const BrowserLoadError(
          url: 'http://workstation-a.tunn:3000/',
          code: -1004,
          message: 'Could not connect to the server.',
        );
        await tester.pump();
        expect(find.byKey(const ValueKey('browser-error')), findsOneWidget);

        await tester.tap(find.byTooltip('Reload page'));
        await tester.pump();

        expect(drivers.first.clears, 1);
        expect(drivers.first.loads.last, 'http://workstation-a.tunn:3000/');
        expect(find.byKey(const ValueKey('browser-error')), findsNothing);
      },
    );
  });
}
