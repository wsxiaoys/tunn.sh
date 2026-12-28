import 'dart:async';
import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_address_bar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import 'browser_test_support.dart';

void main() {
  group('BrowserPageActionsSheet rewrite host toggle', () {
    Widget wrapSheet(BrowserPageActionsSheet sheet) {
      return MaterialApp(
        theme: AppTheme.build(
          brightness: Brightness.dark,
          palette: AppPalette.tunn,
        ),
        home: Scaffold(body: sheet),
      );
    }

    testWidgets('hidden on non-.tunn pages', (tester) async {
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
            showRewriteHost: false,
          ),
        ),
      );

      expect(find.byKey(const ValueKey('page-action-rewrite-host')), findsNothing);
    });

    testWidgets('shows OFF state and pops toggleRewriteHost on tile & switch tap',
        (tester) async {
      BrowserPageAction? picked;

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          home: Builder(
            builder: (context) => Scaffold(
              body: ElevatedButton(
                onPressed: () async {
                  picked = await showModalBottomSheet<BrowserPageAction>(
                    context: context,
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
                      rewriteHostEnabled: false,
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

      // Tap tile -> pops toggleRewriteHost
      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();

      expect(find.text('Rewrite Host to localhost'), findsOneWidget);
      expect(find.text('Bypass dev server host checks'), findsOneWidget);
      final sw = tester.widget<Switch>(
        find.byKey(const ValueKey('page-action-rewrite-host-switch')),
      );
      expect(sw.value, isFalse);

      await tester.tap(find.byKey(const ValueKey('page-action-rewrite-host')));
      await tester.pumpAndSettle();
      expect(picked, BrowserPageAction.toggleRewriteHost);

      // Reopen and tap switch directly -> pops toggleRewriteHost
      picked = null;
      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();
      await tester.tap(
        find.byKey(const ValueKey('page-action-rewrite-host-switch')),
      );
      await tester.pumpAndSettle();
      expect(picked, BrowserPageAction.toggleRewriteHost);
    });

    testWidgets('shows ON state with localhost target subtitle', (tester) async {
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
      final sw = tester.widget<Switch>(
        find.byKey(const ValueKey('page-action-rewrite-host-switch')),
      );
      expect(sw.value, isTrue);
    });

    testWidgets('disabled on https://*.tunn pages', (tester) async {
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
            canRewriteHost: false,
            rewriteHostEnabled: true,
          ),
        ),
      );

      expect(find.text('Only available for http:// pages'), findsOneWidget);
      final sw = tester.widget<Switch>(
        find.byKey(const ValueKey('page-action-rewrite-host-switch')),
      );
      expect(sw.value, isFalse);
      expect(sw.onChanged, isNull);
    });
  });

  group('BrowserAddressBar rewrite host badge', () {
    testWidgets('shows localhost badge only when rewriteHostActive is true', (
      tester,
    ) async {
      final controller = TextEditingController(text: 'laptop.tunn:5173');
      final focusNode = FocusNode();
      addTearDown(controller.dispose);
      addTearDown(focusNode.dispose);

      Widget buildBar({required bool active}) => MaterialApp(
        theme: AppTheme.build(
          brightness: Brightness.dark,
          palette: AppPalette.tunn,
        ),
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
    late FakeBrowserDriverFactory factory;

    setUp(() => factory = FakeBrowserDriverFactory());
    tearDown(() => factory.disposeAll());

    testWidgets(
      'toggling reloads active tab, shows toast, updates badge, and persists in reopened sheet',
      (tester) async {
        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: factory.call,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();
        workspace.newTab(url: 'http://laptop.tunn:5173');

        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'ab12',
              self: 'meng',
              nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
            ),
          ),
        );
        await roomController.init();
        workspace.updateNodes(roomController.room!.nodes);

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
            home: BrowserPage(
              workspace: workspace,
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('address-bar-rewrite-host-badge')),
          findsNothing,
        );
        expect(factory.drivers.single.reloads, 0);

        // Open page actions sheet and toggle ON.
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

        // Reopen sheet -> shows ON state and target subtitle.
        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        expect(find.text('Sending Host: localhost:5173'), findsOneWidget);
        final swOn = tester.widget<Switch>(
          find.byKey(const ValueKey('page-action-rewrite-host-switch')),
        );
        expect(swOn.value, isTrue);

        // Toggle OFF -> reloads, shows off toast, removes badge.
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
      final kv = MemoryKvStore();
      final storage = BrowserStorageRepository(kv);
      await storage.saveRewriteHosts({
        'laptop.tunn:5173': true,
        'gpu.tunn:3000': false,
      });

      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend);
      final workspace = BrowserWorkspaceController(
        startProxy: () async =>
            proxy.start(relay: 'tunn.sh', user: 'u', keyPem: 'k'),
        socksProxy: proxy,
        storage: storage,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(workspace.dispose);

      // Load before proxy starts -> hydrated in memory, no proxy call yet.
      await workspace.loadPersisted();
      expect(workspace.tabState.rewriteHostEnabledForUrl('http://laptop.tunn:5173/a'), isTrue);
      expect(workspace.tabState.rewriteHostEnabledForUrl('http://gpu.tunn:3000/b'), isFalse);
      expect(backend.rewriteHostUpdates, isEmpty);

      // ensureProxy starts proxy and immediately pushes effective enabled origins.
      await workspace.ensureProxy();
      expect(backend.rewriteHostUpdates, hasLength(1));
      expect(jsonDecode(backend.rewriteHostUpdates.last), ['laptop.tunn:5173']);
    });

    test('loadPersisted pushes hydrated overrides if proxy is already running', () async {
      final kv = MemoryKvStore();
      final storage = BrowserStorageRepository(kv);
      await storage.saveRewriteHosts({'dev.tunn:8080': true});

      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', user: 'u', keyPem: 'k');
      final workspace = BrowserWorkspaceController(
        startProxy: () async => proxy.endpoint!,
        socksProxy: proxy,
        storage: storage,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(workspace.dispose);

      await workspace.loadPersisted();
      expect(backend.rewriteHostUpdates, hasLength(1));
      expect(jsonDecode(backend.rewriteHostUpdates.last), ['dev.tunn:8080']);
    });

    test('Browser and Dev Preview share explicit overrides, sync proxy, and persist', () async {
      final kv = MemoryKvStore();
      final storage = BrowserStorageRepository(kv);
      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', user: 'u', keyPem: 'k');

      final workspace = BrowserWorkspaceController(
        startProxy: () async => proxy.endpoint!,
        socksProxy: proxy,
        storage: storage,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(workspace.dispose);

      // Dev Preview defaults to ON for http://*.tunn and syncs to proxy.
      expect(
        workspace.registerDefaultRewriteOrigin('http://laptop.tunn:5173/app'),
        isTrue,
      );
      expect(jsonDecode(backend.rewriteHostUpdates.last), ['laptop.tunn:5173']);
      // HTTPS is unsupported -> false.
      expect(
        workspace.registerDefaultRewriteOrigin('https://laptop.tunn:5173/app'),
        isFalse,
      );

      // Explicit override from Dev Preview turns it OFF -> removes from proxy & persists.
      expect(
        workspace.setRewriteHostForUrl('http://laptop.tunn:5173/app', false),
        isFalse,
      );
      expect(jsonDecode(backend.rewriteHostUpdates.last), isEmpty);
      expect(
        workspace.registerDefaultRewriteOrigin('http://laptop.tunn:5173/other'),
        isFalse,
      );

      // Browser tab sees the same explicit override (OFF), toggling turns it ON & persists.
      workspace.newTab(url: 'http://laptop.tunn:5173/home');
      expect(workspace.tabState.activeRewriteHost, isFalse);
      expect(workspace.toggleRewriteHostForActivePage(), isTrue);
      expect(jsonDecode(backend.rewriteHostUpdates.last), ['laptop.tunn:5173']);
      expect(
        workspace.registerDefaultRewriteOrigin('http://laptop.tunn:5173/app'),
        isTrue,
      );

      // Wait a microtask for unawaited saveRewriteHosts, then verify persistence in a fresh workspace.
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
      final vpn = _RewriteFakeSystemVpnService();
      addTearDown(vpn.close);

      final workspace = BrowserWorkspaceController(
        startProxy: () async =>
            const TunnSocksEndpoint(addr: '127.0.0.1:41000'),
        systemVpn: vpn,
        createDriver: FakeBrowserWebViewDriver.new,
        buildVpnStartConfig: (node) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn',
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
      expect(vpn.rewriteHostUpdates.last, ['laptop.tunn:22879']);

      workspace.setRewriteHostForUrl('http://laptop.tunn:22879/app', false);
      await Future<void>.delayed(Duration.zero);
      expect(vpn.rewriteHostUpdates.last, isEmpty);
    });
  });
}

class _RewriteFakeSystemVpnService implements SystemVpnService {
  final List<List<String>> rewriteHostUpdates = <List<String>>[];
  final StreamController<SystemVpnSnapshot> _controller =
      StreamController<SystemVpnSnapshot>.broadcast();
  SystemVpnSnapshot _state = SystemVpnSnapshot.disconnected;

  Future<void> close() => _controller.close();

  @override
  Future<SystemVpnSnapshot> getState() async => _state;

  @override
  Future<SystemVpnInstallResult> installProfile() async =>
      SystemVpnInstallResult.installed;

  @override
  Future<SystemVpnSnapshot> start(SystemVpnStartConfig config) async {
    _state = SystemVpnSnapshot(
      status: SystemVpnStatus.connected,
      profileInstalled: true,
      exitNodeName: config.exitNode,
      exitStatus: 'direct-wan',
    );
    return _state;
  }

  @override
  Future<void> stop() async {
    _state = SystemVpnSnapshot.disconnected;
  }

  @override
  Future<void> updateNodes(List<Map<String, String>> nodes) async {}

  @override
  Future<SystemVpnSnapshot> setExit(String nodeName) async {
    _state = SystemVpnSnapshot(
      status: SystemVpnStatus.connected,
      profileInstalled: true,
      exitNodeName: nodeName,
      exitStatus: 'direct-wan',
    );
    return _state;
  }

  @override
  Future<void> setRoutePolicy(String policy) async {}

  @override
  Future<void> setRewriteHosts(List<String> origins) async {
    rewriteHostUpdates.add(List<String>.of(origins));
  }

  @override
  Future<String?> configureTunnelDebugLog({required bool enabled}) async =>
      null;

  @override
  Future<void> clearTunnelDebugLog() async {}

  @override
  Stream<SystemVpnSnapshot> get stateStream => _controller.stream;
}
