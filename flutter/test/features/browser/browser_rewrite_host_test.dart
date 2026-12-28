import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_address_bar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import '../../support/core_doubles.dart';
import '../../support/vpn_doubles.dart';
import 'browser_widget_test_support.dart';

void main() {
  group('BrowserPageActionsSheet & BrowserAddressBar rewrite host UI', () {
    Widget wrapSheet(BrowserPageActionsSheet sheet) => MaterialApp(
      theme: testBrowserTheme(AppPalette.tunn),
      home: Scaffold(body: sheet),
    );

    testWidgets(
      'sheet row hidden on non-.tunn, disabled on https://*.tunn, reflects ON/OFF, and pops toggleRewriteHost',
      (tester) async {
        // Hidden on non-.tunn pages.
        await tester.pumpWidget(
          wrapSheet(
            const BrowserPageActionsSheet(
              canCopyUrl: true,
              canUsePage: true,
              pageZoom: 1.0,
              canZoomIn: true,
              canZoomOut: true,
              standalone: false,
              pageTitle: 'Example',
              pageUrl: 'https://example.com',
            ),
          ),
        );
        expect(
          find.byKey(const ValueKey('page-action-rewrite-host')),
          findsNothing,
        );

        // ON state shows localhost target subtitle.
        await tester.pumpWidget(
          wrapSheet(
            const BrowserPageActionsSheet(
              canCopyUrl: true,
              canUsePage: true,
              pageZoom: 1.0,
              canZoomIn: true,
              canZoomOut: true,
              standalone: false,
              pageTitle: 'Vite',
              pageUrl: 'http://laptop.tunn:5173',
              showRewriteHost: true,
              canRewriteHost: true,
              rewriteHostEnabled: true,
              rewriteHostTarget: 'localhost:5173',
            ),
          ),
        );
        expect(find.text('Sending Host: localhost:5173'), findsOneWidget);
        expect(
          tester
              .widget<Switch>(
                find.byKey(const ValueKey('page-action-rewrite-host-switch')),
              )
              .value,
          isTrue,
        );

        // Disabled on https://*.tunn pages.
        await tester.pumpWidget(
          wrapSheet(
            const BrowserPageActionsSheet(
              canCopyUrl: true,
              canUsePage: true,
              pageZoom: 1.0,
              canZoomIn: true,
              canZoomOut: true,
              standalone: false,
              pageTitle: 'Secure',
              pageUrl: 'https://laptop.tunn:5173',
              showRewriteHost: true,
              rewriteHostEnabled: true,
            ),
          ),
        );
        expect(find.text('Only available for http:// pages'), findsOneWidget);
        final disabledSwitch = tester.widget<Switch>(
          find.byKey(const ValueKey('page-action-rewrite-host-switch')),
        );
        expect(disabledSwitch.value, isFalse);
        expect(disabledSwitch.onChanged, isNull);

        // OFF state pops toggleRewriteHost on tile & switch tap.
        BrowserPageAction? picked;
        await tester.pumpWidget(
          MaterialApp(
            theme: testBrowserTheme(AppPalette.tunn),
            home: Builder(
              builder: (context) => Scaffold(
                body: ElevatedButton(
                  onPressed: () async {
                    picked = await showModalBottomSheet<BrowserPageAction>(
                      context: context,
                      isScrollControlled: true,
                      builder: (_) => const BrowserPageActionsSheet(
                        canCopyUrl: true,
                        canUsePage: true,
                        pageZoom: 1.0,
                        canZoomIn: true,
                        canZoomOut: true,
                        standalone: false,
                        pageTitle: 'Vite',
                        pageUrl: 'http://laptop.tunn:5173',
                        showRewriteHost: true,
                        canRewriteHost: true,
                        rewriteHostTarget: 'localhost:5173',
                      ),
                    );
                  },
                  child: const Text('Open'),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Open'));
        await tester.pumpAndSettle();
        expect(find.text('Rewrite Host to localhost'), findsOneWidget);
        expect(find.text('Bypass dev server host checks'), findsOneWidget);
        await tester.tap(find.byKey(const ValueKey('page-action-rewrite-host')));
        await tester.pumpAndSettle();
        expect(picked, BrowserPageAction.toggleRewriteHost);

        picked = null;
        await tester.tap(find.text('Open'));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('page-action-rewrite-host-switch')),
        );
        await tester.pumpAndSettle();
        expect(picked, BrowserPageAction.toggleRewriteHost);
      },
    );

    testWidgets('BrowserAddressBar shows localhost badge only when rewriteHostActive is true', (
      tester,
    ) async {
      final controller = TextEditingController(text: 'laptop.tunn:5173');
      final focusNode = FocusNode();
      addTearDown(() {
        controller.dispose();
        focusNode.dispose();
      });

      Widget buildBar({required bool active}) => MaterialApp(
        theme: testBrowserTheme(AppPalette.tunn),
        home: Scaffold(
          body: BrowserAddressBar(
            controller: controller,
            focusNode: focusNode,
            url: 'http://laptop.tunn:5173',
            accent: AppPalette.tunn.accentFor(Brightness.dark),
            editing: false,
            rewriteHostActive: active,
            onTap: () {},
            onSubmitted: (_) {},
            onChanged: (_) {},
          ),
        ),
      );

      await tester.pumpWidget(buildBar(active: false));
      expect(
        find.byKey(const ValueKey('address-bar-rewrite-host-badge')),
        findsNothing,
      );

      await tester.pumpWidget(buildBar(active: true));
      expect(
        find.byKey(const ValueKey('address-bar-rewrite-host-badge')),
        findsOneWidget,
      );
      expect(find.text('localhost'), findsOneWidget);
    });
  });

  group('BrowserPage end-to-end rewrite host toggle', () {
    testWidgets(
      'toggling reloads active tab, shows toast, updates badge, and persists in reopened sheet',
      (tester) async {
        final factory = FakeBrowserDriverFactory();
        addTearDown(factory.disposeAll);

        final workspace = await pumpBrowserPage(
          tester,
          drivers: factory,
          palette: AppPalette.tunn,
          nodes: const [RoomNode(name: 'laptop', status: NodeStatus.online)],
          url: 'http://laptop.tunn:5173',
        );

        expect(
          find.byKey(const ValueKey('address-bar-rewrite-host-badge')),
          findsNothing,
        );
        expect(factory.drivers.single.reloads, 0);

        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        expect(find.text('Bypass dev server host checks'), findsOneWidget);

        await tester.tap(
          find.byKey(const ValueKey('page-action-rewrite-host')),
        );
        await tester.pumpAndSettle();

        expect(workspace.tabState.activeRewriteHost, isTrue);
        expect(factory.drivers.single.reloads, 1);
        expect(find.text('Host rewrite on · localhost:5173'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('address-bar-rewrite-host-badge')),
          findsOneWidget,
        );

        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        expect(find.text('Sending Host: localhost:5173'), findsOneWidget);
        expect(
          tester
              .widget<Switch>(
                find.byKey(const ValueKey('page-action-rewrite-host-switch')),
              )
              .value,
          isTrue,
        );

        await tester.tap(
          find.byKey(const ValueKey('page-action-rewrite-host-switch')),
        );
        await tester.pumpAndSettle();

        expect(workspace.tabState.activeRewriteHost, isFalse);
        expect(factory.drivers.single.reloads, 2);
        expect(find.text('Host rewrite off'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('address-bar-rewrite-host-badge')),
          findsNothing,
        );
      },
    );
  });

  group('BrowserWorkspaceController rewrite host persistence & proxy sync', () {
    test('loadPersisted and ensureProxy sync persisted overrides to Go proxy', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      await storage.saveRewriteHosts({
        'laptop.tunn:5173': true,
        'gpu.tunn:3000': false,
      });

      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend);
      final workspace = BrowserWorkspaceController(
        startProxy: () async => proxy.start(relay: 'tunn.sh', keyPem: 'k'),
        socksProxy: proxy,
        storage: storage,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(workspace.dispose);

      await workspace.loadPersisted();
      expect(
        workspace.tabState.rewriteHostEnabledForUrl('http://laptop.tunn:5173/a'),
        isTrue,
      );
      expect(
        workspace.tabState.rewriteHostEnabledForUrl('http://gpu.tunn:3000/b'),
        isFalse,
      );
      expect(backend.rewriteHostUpdates, isEmpty);

      await workspace.ensureProxy();
      expect(backend.rewriteHostUpdates, hasLength(1));
      expect(jsonDecode(backend.rewriteHostUpdates.last), ['laptop.tunn:5173']);

      // When proxy is already running, loadPersisted pushes immediately.
      final backend2 = FakeSocksBackend();
      final proxy2 = TunnSocksProxy(backend2)..start(relay: 'tunn.sh', keyPem: 'k');
      final storage2 = BrowserStorageRepository(MemoryKvStore());
      await storage2.saveRewriteHosts({'dev.tunn:8080': true});
      final workspace2 = BrowserWorkspaceController(
        startProxy: () async => proxy2.endpoint!,
        socksProxy: proxy2,
        storage: storage2,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(workspace2.dispose);
      await workspace2.loadPersisted();
      expect(jsonDecode(backend2.rewriteHostUpdates.single), ['dev.tunn:8080']);
    });

    test('Browser and Dev Preview share explicit overrides, sync proxy, and persist', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', keyPem: 'k');

      final workspace = BrowserWorkspaceController(
        startProxy: () async => proxy.endpoint!,
        socksProxy: proxy,
        storage: storage,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(workspace.dispose);

      expect(
        workspace.registerDefaultRewriteOrigin('http://laptop.tunn:5173/app'),
        isTrue,
      );
      expect(jsonDecode(backend.rewriteHostUpdates.last), ['laptop.tunn:5173']);
      expect(
        workspace.registerDefaultRewriteOrigin('https://laptop.tunn:5173/app'),
        isFalse,
      );

      expect(
        workspace.setRewriteHostForUrl('http://laptop.tunn:5173/app', false),
        isFalse,
      );
      expect(jsonDecode(backend.rewriteHostUpdates.last), isEmpty);
      expect(
        workspace.registerDefaultRewriteOrigin('http://laptop.tunn:5173/other'),
        isFalse,
      );

      workspace.newTab(url: 'http://laptop.tunn:5173/home');
      expect(workspace.tabState.activeRewriteHost, isFalse);
      expect(workspace.toggleRewriteHostForActivePage(), isTrue);
      expect(jsonDecode(backend.rewriteHostUpdates.last), ['laptop.tunn:5173']);

      await Future<void>.delayed(Duration.zero);
      final restored = BrowserWorkspaceController(
        startProxy: () async => proxy.endpoint!,
        socksProxy: proxy,
        storage: storage,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(restored.dispose);
      await restored.loadPersisted();
      expect(
        restored.tabState.rewriteHostEnabledForUrl('http://laptop.tunn:5173/'),
        isTrue,
      );
    });

    test('syncs rewrite hosts to active SystemVpnService even without running SOCKS5 proxy', () async {
      final vpn = FakeSystemVpnService();
      addTearDown(vpn.close);

      final workspace = BrowserWorkspaceController(
        startProxy: () async =>
            const TunnSocksEndpoint(addr: '127.0.0.1:41000'),
        systemVpn: vpn,
        createDriver: FakeBrowserWebViewDriver.new,
        buildVpnStartConfig: (node) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          keyPem: 'KEY',
          relayHostKey: 'ssh-ed25519 RELAY',
          nodes: const <Map<String, String>>[],
          exitNode: node,
        ),
      );
      addTearDown(workspace.dispose);

      expect(await workspace.toggleVpnMode(true), isNull);
      expect(await workspace.selectExitNode('tokyo-vps'), isNull);

      workspace.setRewriteHostForUrl('http://laptop.tunn:22879/app', true);
      await Future<void>.delayed(Duration.zero);
      expect(vpn.setRewriteHostsCalls.last, ['laptop.tunn:22879']);

      workspace.setRewriteHostForUrl('http://laptop.tunn:22879/app', false);
      await Future<void>.delayed(Duration.zero);
      expect(vpn.setRewriteHostsCalls.last, isEmpty);
    });
  });
}
