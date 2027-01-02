import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/terminal_agent_web_host.dart';

import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/browser_view_pool.dart';
import 'package:tunn_app/core/platform/browser_bridge.g.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page_deps.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_agent_web_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_url_sheet.dart';

import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/sftp_doubles.dart';
import '../support/terminal_doubles.dart';
import '../support/terminal_test_harness.dart' show sftpFile;
import 'app_shell_test_support.dart';

class _SpyNativeBrowserController extends NativeBrowserController {
  final List<String> loadedUrls = <String>[];
  final List<String> evaluatedScripts = <String>[];
  final List<int?> evalJsViewIds = <int?>[];
  final List<({String host, int port})> proxyUpdates =
      <({String host, int port})>[];
  final List<String> callOrder = <String>[];
  final StreamController<String> testOpenNewTab =
      StreamController<String>.broadcast();
  int reloadCalls = 0;
  Object? updateProxyError;
  Future<String?> Function(String script)? onEvaluateJavaScript;
  void Function(String event)? onLifecycleEvent;

  @override
  void attach(int viewId) {
    super.attach(viewId);
    onLifecycleEvent?.call('attach:$viewId');
  }

  @override
  void detachChannel({int? expectedViewId}) {
    onLifecycleEvent?.call('detachChannel:${expectedViewId ?? viewId}');
    super.detachChannel(expectedViewId: expectedViewId);
  }

  @override
  void dispose() {
    onLifecycleEvent?.call('dispose');
    super.dispose();
  }

  @override
  Future<String?> evaluateJavaScript(String script) async {
    evaluatedScripts.add(script);
    evalJsViewIds.add(viewId);
    callOrder.add('evalJs');
    onLifecycleEvent?.call('evalJs:viewId=$viewId');
    final handler = onEvaluateJavaScript;
    if (handler != null) {
      return handler(script);
    }
    return super.evaluateJavaScript(script);
  }

  @override
  Stream<String> get openNewTab => testOpenNewTab.stream;

  void emitOpenNewTab(String url) {
    if (!testOpenNewTab.isClosed) {
      testOpenNewTab.add(url);
    }
  }

  @override
  Future<void> loadUrl(String url) async {
    loadedUrls.add(url);
    callOrder.add('loadUrl:$url');
    await super.loadUrl(url);
  }

  @override
  Future<void> reload() async {
    reloadCalls += 1;
    callOrder.add('reload');
    await super.reload();
  }

  @override
  Future<void> updateProxy({required String host, required int port}) async {
    proxyUpdates.add((host: host, port: port));
    callOrder.add('updateProxy:$host:$port');
    final err = updateProxyError;
    if (err != null) {
      throw err;
    }
    await super.updateProxy(host: host, port: port);
  }
}

Future<void> _emitNativeOpenNewTab(int viewId, String url) {
  return TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
      .handlePlatformMessage(
        'dev.flutter.pigeon.tunn_app.TunnBrowserFlutterApi.onOpenNewTab.$viewId',
        TunnBrowserFlutterApi.pigeonChannelCodec.encodeMessage([url]),
        (_) {},
      );
}

class _FakeSystemVpnService implements SystemVpnService {
  final StreamController<SystemVpnSnapshot> _stream =
      StreamController<SystemVpnSnapshot>.broadcast();
  SystemVpnSnapshot _snapshot = const SystemVpnSnapshot(
    status: SystemVpnStatus.disconnected,
    profileInstalled: true,
  );

  void emit(SystemVpnSnapshot snapshot) {
    _snapshot = snapshot;
    if (!_stream.isClosed) {
      _stream.add(snapshot);
    }
  }

  @override
  Stream<SystemVpnSnapshot> get stateStream => _stream.stream;

  @override
  Future<SystemVpnSnapshot> getState() async => _snapshot;

  @override
  Future<SystemVpnInstallResult> installProfile() async =>
      SystemVpnInstallResult.installed;

  @override
  Future<SystemVpnSnapshot> start(SystemVpnStartConfig config) async =>
      _snapshot;

  @override
  Future<void> stop() async {}

  @override
  Future<SystemVpnSnapshot> setExit(String nodeName) async => _snapshot;

  @override
  Future<void> setRoutePolicy(String policy) async {}

  @override
  Future<void> setRewriteHosts(List<String> origins) async {}

  @override
  Future<void> updateNodes(List<Map<String, String>> nodes) async {}

  @override
  Future<String?> configureTunnelDebugLog({required bool enabled}) async =>
      null;

  @override
  Future<void> clearTunnelDebugLog() async {}

  void dispose() {
    unawaited(_stream.close());
  }
}

TerminalAgentWebViewRequest _makeRequest({
  String url =
      'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark',
  String nodeId = 'node-1',
  String nodeName = 'workstation-a',
  String tabId = 'pane-1',
  String tabTitle = 'claude',
  int reloadToken = 0,
  ValueChanged<String>? onOpenLink,
  bool isVisible = true,
  TerminalAgentWebController? controller,
}) => TerminalAgentWebViewRequest(
  url: url,
  nodeId: nodeId,
  nodeName: nodeName,
  tabId: tabId,
  tabTitle: tabTitle,
  reloadToken: reloadToken,
  onOpenLink: onOpenLink,
  isVisible: isVisible,
  controller: controller,
);

Widget _wrapHost(Widget child) => MaterialApp(
  theme: AppTheme.build(brightness: Brightness.dark, palette: AppPalette.tunn),
  home: Scaffold(body: child),
);

void main() {
  group('TerminalAgentWebHost', () {
    testWidgets(
      'uses node-scoped tabId, lazily calls ensureProxy(), and parks (does not release) on routine unmount',
      (tester) async {
        final completer = Completer<TunnSocksEndpoint>();
        var startCalls = 0;
        final releasedTabs = <String>[];
        final pool = BrowserViewPool(
          releaseView: (id) async => releasedTabs.add(id),
        );
        final workspace = BrowserWorkspaceController(
          startProxy: () {
            startCalls += 1;
            return completer.future;
          },
          browserViews: pool,
        );
        addTearDown(workspace.dispose);

        final created = <_SpyNativeBrowserController>[];
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(),
              createController: () {
                final c = _SpyNativeBrowserController();
                created.add(c);
                return c;
              },
            ),
          ),
        );

        // Inside the default 180ms grace window, render the solid themed
        // canvas without flashing the centered loading card.
        expect(
          find.byKey(TerminalAgentWebHost.loadingCanvasKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);
        await tester.pump();
        expect(startCalls, 1);
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);
        expect(find.byType(NativeBrowserView), findsNothing);

        // Once proxy startup exceeds the grace period, show the loading card.
        await tester.pump(TerminalAgentWebHost.defaultLoadingOverlayDelay);
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsOneWidget);
        expect(find.text('Connecting to workstation-a…'), findsOneWidget);
        expect(find.byType(NativeBrowserView), findsNothing);

        completer.complete(const TunnSocksEndpoint(addr: '127.0.0.1:1080'));
        await tester.pump();
        await tester.pump();

        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);
        final view = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(view.proxyHost, '127.0.0.1');
        expect(view.proxyPort, 1080);
        expect(
          view.initialUrl,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark',
        );
        expect(view.tabId, 'terminal-chat:node-1');
        expect(view.hideInputAccessoryView, isTrue);
        expect(view.allowsBackForwardNavigationGestures, isFalse);
        expect(view.pullToRefreshEnabled, isFalse);
        expect(pool.isVisible('terminal-chat:node-1'), isTrue);
        expect(created, hasLength(1));
        expect(created.single.isDisposed, isFalse);

        // Routine unmount disposes the Dart controller cleanly and marks the
        // node-level view hidden/parked in BrowserViewPool WITHOUT calling
        // pool.release().
        await tester.pumpWidget(const SizedBox.shrink());
        expect(created.single.isDisposed, isTrue);
        expect(releasedTabs, isEmpty);
        expect(pool.isVisible('terminal-chat:node-1'), isFalse);
        expect(pool.isHidden('terminal-chat:node-1'), isTrue);
      },
    );

    testWidgets(
      'renders error state with Retry when proxy fails and recovers on Retry',
      (tester) async {
        var attempts = 0;
        final workspace = BrowserWorkspaceController(
          startProxy: () async {
            attempts += 1;
            if (attempts == 1) {
              throw const AppFailure('SOCKS engine failed to bind');
            }
            return const TunnSocksEndpoint(addr: '127.0.0.1:1085');
          },
        );
        addTearDown(workspace.dispose);

        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(),
            ),
          ),
        );
        await tester.pump();
        await tester.pump();
        await tester.pump();

        expect(attempts, 1);
        expect(find.byKey(TerminalAgentWebHost.proxyErrorKey), findsOneWidget);
        expect(find.text('Chat view unavailable'), findsOneWidget);
        expect(find.text('SOCKS engine failed to bind'), findsOneWidget);

        await tester.tap(find.byKey(TerminalAgentWebHost.proxyRetryKey));
        await tester.pump();
        await tester.pump();

        expect(attempts, 2);
        expect(find.byKey(TerminalAgentWebHost.proxyErrorKey), findsNothing);
        final view = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(view.proxyHost, '127.0.0.1');
        expect(view.proxyPort, 1085);
      },
    );

    testWidgets(
      'bypasses SOCKS proxy when System VPN is active and pushes proxy updates on VPN/port changes',
      (tester) async {
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.dispose);
        final workspace = BrowserWorkspaceController(
          systemVpn: vpn,
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:1080'),
        );
        addTearDown(workspace.dispose);

        // Start with System VPN active.
        workspace.setVpnModeEnabled(true);
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
          ),
        );
        await workspace.ensureProxy();
        await tester.pump();

        late _SpyNativeBrowserController controller;
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(),
              createController: () {
                controller = _SpyNativeBrowserController();
                return controller;
              },
            ),
          ),
        );
        await tester.pump();

        var view = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(view.proxyHost, '');
        expect(view.proxyPort, 0);

        // Turn System VPN off -> switches to loopback SOCKS5 endpoint via updateProxy.
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
          ),
        );
        workspace.setVpnModeEnabled(false);
        await tester.pump();

        view = tester.widget<NativeBrowserView>(find.byType(NativeBrowserView));
        expect(view.proxyHost, '127.0.0.1');
        expect(view.proxyPort, 1080);
        expect(controller.proxyUpdates, [(host: '127.0.0.1', port: 1080)]);

        // Foreground resume rebinds SOCKS5 port -> updates proxy cleanly and reloads.
        await workspace.updateProxyEndpoint(
          const TunnSocksEndpoint(addr: '127.0.0.1:1099'),
        );
        await tester.pump();

        view = tester.widget<NativeBrowserView>(find.byType(NativeBrowserView));
        expect(view.proxyHost, '127.0.0.1');
        expect(view.proxyPort, 1099);
        expect(controller.proxyUpdates.last, (host: '127.0.0.1', port: 1099));
      },
    );

    testWidgets(
      'reloads mounted Chat WebView after updateProxy succeeds when (host, port) changes, and skips reload when unchanged or updateProxy fails',
      (tester) async {
        final workspace = BrowserWorkspaceController(
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:1080'),
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();

        late _SpyNativeBrowserController controller;
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(),
              createController: () {
                controller = _SpyNativeBrowserController();
                return controller;
              },
            ),
          ),
        );
        await tester.pump();
        expect(controller.proxyUpdates, isEmpty);
        expect(controller.reloadCalls, 0);

        // 1. Unchanged (host, port) notification (e.g. unrelated exitRoute
        // change or soft resume keeping same port) must NOT updateProxy or reload.
        workspace.setExitRoute('bypass:86');
        await workspace.updateProxyEndpoint(
          const TunnSocksEndpoint(addr: '127.0.0.1:1080'),
        );
        await tester.pump();
        expect(controller.proxyUpdates, isEmpty);
        expect(controller.reloadCalls, 0);

        // 2. Changed (host, port) on mounted view calls updateProxy then reload.
        await workspace.updateProxyEndpoint(
          const TunnSocksEndpoint(addr: '127.0.0.1:1099'),
        );
        await tester.pump();
        expect(controller.proxyUpdates, [(host: '127.0.0.1', port: 1099)]);
        expect(controller.reloadCalls, 1);
        expect(controller.callOrder, ['updateProxy:127.0.0.1:1099', 'reload']);

        // 3. Failing updateProxy must NOT trigger reload.
        controller.updateProxyError = StateError('bridge failed');
        await workspace.updateProxyEndpoint(
          const TunnSocksEndpoint(addr: '127.0.0.1:1100'),
        );
        await tester.pump();
        expect(controller.proxyUpdates.last, (host: '127.0.0.1', port: 1100));
        expect(controller.reloadCalls, 1);
      },
    );

    testWidgets(
      'reuses single node controller/view across tab and theme hash changes via loadUrl, and only releases when nodeId changes',
      (tester) async {
        final releasedTabs = <String>[];
        final pool = BrowserViewPool(
          releaseView: (id) async => releasedTabs.add(id),
        );
        final workspace = BrowserWorkspaceController(
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:1080'),
          browserViews: pool,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();

        final controllers = <_SpyNativeBrowserController>[];
        TerminalAgentWebViewRequest req = _makeRequest();

        Future<void> pumpReq(TerminalAgentWebViewRequest next) {
          req = next;
          return tester.pumpWidget(
            _wrapHost(
              TerminalAgentWebHost(
                browserWorkspace: workspace,
                request: req,
                createController: () {
                  final c = _SpyNativeBrowserController();
                  controllers.add(c);
                  return c;
                },
              ),
            ),
          );
        }

        await pumpReq(_makeRequest());
        await tester.pump();
        expect(controllers, hasLength(1));
        final first = controllers.first;

        // reloadToken increment calls controller.reload().
        await pumpReq(_makeRequest(reloadToken: 1));
        expect(first.reloadCalls, 1);
        expect(first.loadedUrls, isEmpty);

        // Theme flip URL change calls controller.loadUrl() without remounting.
        const lightUrl =
            'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=light';
        await pumpReq(_makeRequest(url: lightUrl, reloadToken: 1));
        expect(first.loadedUrls, [lightUrl]);
        expect(first.reloadCalls, 1);
        expect(first.isDisposed, isFalse);
        expect(releasedTabs, isEmpty);

        // WebView load error shows overlay; switching tab on SAME node clears
        // the error and reuses the exact same controller & pooled WebView!
        first.error.value = const BrowserLoadError(
          url: lightUrl,
          code: -1004,
          message: 'Connection refused',
        );
        await tester.pump();
        expect(find.byKey(TerminalAgentWebHost.loadErrorKey), findsOneWidget);

        const tab2Url =
            'http://workstation-a.tunn:7318/?embed=1#/pane/pane-2?theme=light';
        await pumpReq(
          _makeRequest(url: tab2Url, tabId: 'pane-2', reloadToken: 1),
        );
        await tester.pump();
        expect(first.error.value, isNull);
        expect(find.byKey(TerminalAgentWebHost.loadErrorKey), findsNothing);
        expect(first.isDisposed, isFalse);
        expect(controllers, hasLength(1));
        expect(releasedTabs, isEmpty);
        expect(first.loadedUrls.last, tab2Url);
        final sameNodeView = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(sameNodeView.tabId, 'terminal-chat:node-1');

        // Retry after load error on pane-2 calls loadUrl(tab2Url).
        first.error.value = const BrowserLoadError(
          url: tab2Url,
          code: -1004,
          message: 'Connection refused',
        );
        await tester.pump();
        expect(find.byKey(TerminalAgentWebHost.loadErrorKey), findsOneWidget);
        await tester.tap(find.byKey(TerminalAgentWebHost.loadErrorRetryKey));
        await tester.pump();
        expect(first.error.value, isNull);
        expect(first.loadedUrls.last, tab2Url);

        // Switching to a DIFFERENT nodeId disposes old controller, releases
        // old node pool entry, and mounts a fresh node-scoped WebView.
        const node2Url =
            'http://workstation-b.tunn:7318/?embed=1#/pane/pane-9?theme=light';
        await pumpReq(
          _makeRequest(
            url: node2Url,
            nodeId: 'node-2',
            nodeName: 'workstation-b',
            tabId: 'pane-9',
          ),
        );
        await tester.pump();
        expect(first.isDisposed, isTrue);
        expect(releasedTabs, ['terminal-chat:node-1']);
        expect(controllers, hasLength(2));
        expect(controllers.last.isDisposed, isFalse);
        final view = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(view.tabId, 'terminal-chat:node-2');
        expect(view.initialUrl, node2Url);
      },
    );

    testWidgets(
      're-acquiring a parked node WebView suppresses duplicate loadUrl on stale same-document fragment while preserving genuine recovery',
      (tester) async {
        final workspace = BrowserWorkspaceController(
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:1080'),
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();

        const pane1Url =
            'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark';
        const pane2Url =
            'http://workstation-a.tunn:7318/?embed=1#/pane/pane-2?theme=light';
        const pane3Url =
            'http://workstation-a.tunn:7318/?embed=1#/pane/pane-3?theme=light';

        // 1. Mounted with initialUrl == pane2Url: a stale pre-switch
        // same-document `#` fragment (pane-1) arriving before native fragment
        // sync completes must NOT trigger a duplicate loadUrl(pane2Url).
        late _SpyNativeBrowserController controller1;
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(url: pane2Url, tabId: 'pane-2'),
              createController: () {
                controller1 = _SpyNativeBrowserController();
                return controller1;
              },
            ),
          ),
        );
        await tester.pump();

        controller1.navigation.value = const BrowserNavigationState(
          url: pane1Url,
          title: 'tunn-sh-chat',
          canGoBack: false,
          canGoForward: false,
          isLoading: false,
          progress: 1.0,
        );
        await tester.pump();
        expect(controller1.loadedUrls, isEmpty);

        // Once native settles onto pane-2, still 0 duplicate loadUrl calls.
        controller1.navigation.value = const BrowserNavigationState(
          url: pane2Url,
          title: 'tunn-sh-chat',
          canGoBack: false,
          canGoForward: false,
          isLoading: false,
          progress: 1.0,
        );
        await tester.pump();
        expect(controller1.loadedUrls, isEmpty);

        // 2. If widget.request.url changes AFTER mount before native attach
        // (_mountedInitialUrl != widget.request.url), genuine stale-URL
        // recovery still fires loadUrl(pane3Url).
        await tester.pumpWidget(const SizedBox.shrink());
        late _SpyNativeBrowserController controller2;
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(url: pane2Url, tabId: 'pane-2'),
              createController: () {
                controller2 = _SpyNativeBrowserController();
                return controller2;
              },
            ),
          ),
        );
        await tester.pump();
        // Update request before controller2 is attached (viewId == null).
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(url: pane3Url, tabId: 'pane-3'),
              createController: () => controller2,
            ),
          ),
        );
        await tester.pump();
        controller2.loadedUrls.clear();
        controller2.navigation.value = const BrowserNavigationState(
          url: pane2Url,
          title: 'tunn-sh-chat',
          canGoBack: false,
          canGoForward: false,
          isLoading: false,
          progress: 1.0,
        );
        await tester.pump();
        expect(controller2.loadedUrls, [pane3Url]);

        // 3. If the reused view was on a different origin/path/query, genuine
        // recovery still fires loadUrl(pane2Url).
        await tester.pumpWidget(const SizedBox.shrink());
        late _SpyNativeBrowserController controller3;
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(url: pane2Url, tabId: 'pane-2'),
              createController: () {
                controller3 = _SpyNativeBrowserController();
                return controller3;
              },
            ),
          ),
        );
        await tester.pump();
        controller3.navigation.value = const BrowserNavigationState(
          url: 'http://workstation-a.tunn:7318/other?embed=1#/pane/pane-1',
          title: 'other',
          canGoBack: false,
          canGoForward: false,
          isLoading: false,
          progress: 1.0,
        );
        await tester.pump();
        expect(controller3.loadedUrls, [pane2Url]);

        // 4. Re-mount when parked view is ALREADY on the requested URL -> 0 extra loadUrl.
        await tester.pumpWidget(const SizedBox.shrink());
        late _SpyNativeBrowserController controller4;
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(url: pane2Url, tabId: 'pane-2'),
              createController: () {
                controller4 = _SpyNativeBrowserController();
                return controller4;
              },
            ),
          ),
        );
        await tester.pump();
        controller4.navigation.value = const BrowserNavigationState(
          url: pane2Url,
          title: 'tunn-sh-chat',
          canGoBack: false,
          canGoForward: false,
          isLoading: false,
          progress: 1.0,
        );
        await tester.pump();
        expect(controller4.loadedUrls, isEmpty);
      },
    );

    testWidgets(
      'AppShell end-to-end: plain shell has zero WebView/proxy overhead',
      (tester) async {
        addTearDown(installNoopWakelock());
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 WORKSTATIONA',
              ),
            ],
          ),
        );
        final roomController = await readyRoomController(client: client);
        final termSession = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [TerminalTab(id: 'pane-plain', title: 'zsh', active: true)],
          ),
        );

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            terminalRepository: FakeTerminalRepository.immediate(termSession),
            socksProxy: proxy,
          ),
        );
        await settleAppShell(tester);

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(find.text('workstation-a'));
        await settleAppShell(tester);

        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(
          find.byType(TerminalAgentWebHost, skipOffstage: false),
          findsNothing,
        );
        expect(backend.starts, isEmpty);
        expect(proxy.isRunning, isFalse);
      },
    );

    testWidgets(
      'AppShell end-to-end: pre-loads node-scoped WebView Offstage, docks below header, switches tabs on same WebView, and returns to Room',
      (tester) async {
        addTearDown(installNoopWakelock());
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 WORKSTATIONA',
              ),
            ],
          ),
        );
        final roomController = await readyRoomController(client: client);
        final termSession = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
              TerminalTab(
                id: 'pane-2',
                title: 'codex',
                app: 'codex',
                chat: true,
              ),
            ],
          ),
        );

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            terminalRepository: FakeTerminalRepository.immediate(termSession),
            socksProxy: proxy,
          ),
        );
        await settleAppShell(tester);

        // Open Terminal from Room tab.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(find.text('workstation-a'));
        await settleAppShell(tester);

        // Chat tab automatically pre-loaded the single node-level WebView Offstage.
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);
        expect(backend.starts, hasLength(1));
        expect(proxy.isRunning, isTrue);
        expect(find.byType(TerminalAgentWebHost), findsNothing);
        expect(
          find.byType(TerminalAgentWebHost, skipOffstage: false),
          findsOneWidget,
        );

        // Tap Chat toggle -> docks immediately below TerminalHeader.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await settleAppShell(tester);

        expect(find.byType(TerminalAgentWebHost), findsOneWidget);
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);
        expect(find.byIcon(Icons.refresh_rounded), findsNothing);
        final headerRect = tester.getRect(find.byType(TerminalHeader));
        final overlayRect = tester.getRect(
          find.byKey(TerminalAgentWebOverlay.overlayKey),
        );
        expect(overlayRect.top, closeTo(headerRect.bottom, 0.01));

        final view = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(view.proxyHost, '127.0.0.1');
        expect(view.proxyPort, proxy.endpoint!.port);
        const tunnLightParams =
            '&bg=f6f6f4&panel=ffffff&raised=ffffff&line=dadad6&fg=1f1f1f&dim=6b6b6b';
        expect(
          view.initialUrl,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=light$tunnLightParams&tabs=2',
        );
        expect(view.tabId, 'terminal-chat:tunn.room.node.workstation-a');

        // Header horizontal swipe switches to pane-2 keeping the exact same
        // node-scoped NativeBrowserView mounted.
        await tester.fling(
          find.byType(TerminalHeader),
          const Offset(-260, 0),
          900,
        );
        await settleAppShell(tester);

        final hostAfterSwipe = tester.widget<TerminalAgentWebHost>(
          find.byType(TerminalAgentWebHost),
        );
        expect(
          hostAfterSwipe.request.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-2?theme=light$tunnLightParams&tabs=2',
        );
        final viewAfterSwipe = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(
          viewAfterSwipe.tabId,
          'terminal-chat:tunn.room.node.workstation-a',
        );
        expect(identical(viewAfterSwipe.controller, view.controller), isTrue);

        // Header Back returns cleanly to Room.
        await tester.tap(find.byIcon(Icons.arrow_back_rounded));
        await settleAppShell(tester);
        expect(find.byType(TerminalHeader), findsNothing);
      },
    );

    testWidgets(
      'paints palette.canvasFor(brightness) behind loading, error, and NativeBrowserView states',
      (tester) async {
        final completer = Completer<TunnSocksEndpoint>();
        final workspace = BrowserWorkspaceController(
          startProxy: () => completer.future,
        );
        addTearDown(workspace.dispose);

        late _SpyNativeBrowserController controller;
        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.catppuccin,
            ),
            home: Scaffold(
              body: TerminalAgentWebHost(
                browserWorkspace: workspace,
                request: _makeRequest(),
                palette: AppPalette.catppuccin,
                createController: () {
                  controller = _SpyNativeBrowserController();
                  return controller;
                },
              ),
            ),
          ),
        );

        final expectedCanvas = AppPalette.catppuccin.canvasFor(Brightness.dark);
        expect(
          tester
              .widget<ColoredBox>(
                find.byKey(TerminalAgentWebHost.loadingCanvasKey),
              )
              .color,
          expectedCanvas,
        );
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);

        await tester.pump(TerminalAgentWebHost.defaultLoadingOverlayDelay);
        expect(
          tester
              .widget<TunnSurfaceOverlay>(
                find.byKey(TerminalAgentWebHost.loadingKey),
              )
              .backgroundColor,
          expectedCanvas,
        );

        completer.complete(const TunnSocksEndpoint(addr: '127.0.0.1:1080'));
        await tester.pump();
        await tester.pump();

        expect(
          tester
              .widget<ColoredBox>(find.byKey(TerminalAgentWebHost.containerKey))
              .color,
          expectedCanvas,
        );
        expect(
          tester
              .widget<NativeBrowserView>(find.byType(NativeBrowserView))
              .backgroundColor,
          expectedCanvas,
        );

        controller.error.value = const BrowserLoadError(
          url:
              'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark',
          code: -1004,
          message: 'Connection refused',
        );
        await tester.pump();
        expect(
          tester
              .widget<TunnSurfaceOverlay>(
                find.byKey(TerminalAgentWebHost.loadErrorKey),
              )
              .backgroundColor,
          expectedCanvas,
        );

        // Proxy unavailable overlay also paints palette.canvasFor(brightness).
        final failingWorkspace = BrowserWorkspaceController(
          startProxy: () async =>
              throw const AppFailure('SOCKS engine unavailable'),
        );
        addTearDown(failingWorkspace.dispose);
        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.light,
              palette: AppPalette.solarized,
            ),
            home: Scaffold(
              body: TerminalAgentWebHost(
                browserWorkspace: failingWorkspace,
                request: _makeRequest(),
                palette: AppPalette.solarized,
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));
        await tester.pump();
        expect(
          tester
              .widget<TunnSurfaceOverlay>(
                find.byKey(TerminalAgentWebHost.proxyErrorKey),
              )
              .backgroundColor,
          AppPalette.solarized.canvasFor(Brightness.light),
        );
      },
    );

    testWidgets(
      'AppShell end-to-end: live ThemeController palette switch updates TerminalAgentWebHost request.url and canvas background without unmounting',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setThemeMode(ThemeMode.dark);
        await themeController.setPalette(AppPalette.tunn);

        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 WORKSTATIONA',
              ),
            ],
          ),
        );
        final roomController = await readyRoomController(client: client);
        final termSession = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            themeController: themeController,
            terminalRepository: FakeTerminalRepository.immediate(termSession),
            socksProxy: proxy,
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
          ),
        );
        await settleAppShell(tester);

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(find.text('workstation-a'));
        await settleAppShell(tester);
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await settleAppShell(tester);

        final hostBefore = tester.widget<TerminalAgentWebHost>(
          find.byType(TerminalAgentWebHost),
        );
        final viewBefore = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(
          hostBefore.request.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '&bg=161616&panel=1c1c1c&raised=232323&line=2c2c2c&fg=e4e4e4&dim=8a8a8a&tabs=1',
        );
        expect(
          tester
              .widget<ColoredBox>(find.byKey(TerminalAgentWebHost.containerKey))
              .color,
          AppPalette.tunn.canvasFor(Brightness.dark),
        );

        await tester.runAsync(
          () => themeController.setPalette(AppPalette.catppuccin),
        );
        await settleAppShell(tester);

        final hostAfter = tester.widget<TerminalAgentWebHost>(
          find.byType(TerminalAgentWebHost),
        );
        final viewAfter = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(
          hostAfter.request.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '&bg=0f0f18&panel=181825&raised=1e1e2e&line=313244&fg=cdd6f4&dim=9399b2&tabs=1',
        );
        expect(identical(viewAfter.controller, viewBefore.controller), isTrue);
        expect(
          tester
              .widget<ColoredBox>(find.byKey(TerminalAgentWebHost.containerKey))
              .color,
          AppPalette.catppuccin.canvasFor(Brightness.dark),
        );
      },
    );

    testWidgets(
      'subscribes to controller.openNewTab, forwards non-empty URLs to request.onOpenLink, and cancels cleanly on node swap and dispose',
      (tester) async {
        final workspace = BrowserWorkspaceController(
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:1080'),
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();

        final controllers = <_SpyNativeBrowserController>[];
        addTearDown(() async {
          for (final c in controllers) {
            await c.testOpenNewTab.close();
          }
        });
        final opened = <String>[];

        Future<void> pumpReq(TerminalAgentWebViewRequest req) {
          return tester.pumpWidget(
            _wrapHost(
              TerminalAgentWebHost(
                browserWorkspace: workspace,
                request: req,
                createController: () {
                  final c = _SpyNativeBrowserController();
                  controllers.add(c);
                  return c;
                },
              ),
            ),
          );
        }

        await pumpReq(_makeRequest(onOpenLink: opened.add));
        await tester.pump();
        expect(controllers, hasLength(1));
        final first = controllers.first;

        // Empty / whitespace URLs are ignored; non-empty URLs are forwarded trimmed.
        first.emitOpenNewTab('');
        first.emitOpenNewTab('   ');
        first.emitOpenNewTab('  https://example.com/docs  ');
        await tester.pump();
        expect(opened, ['https://example.com/docs']);

        // Switching to a new nodeId swaps controllers and cancels old subscription.
        await pumpReq(
          _makeRequest(
            url:
                'http://workstation-b.tunn:7318/?embed=1#/pane/pane-9?theme=dark',
            nodeId: 'node-2',
            nodeName: 'workstation-b',
            tabId: 'pane-9',
            onOpenLink: opened.add,
          ),
        );
        await tester.pump();
        expect(controllers, hasLength(2));
        final second = controllers.last;

        // Stale controller must NOT forward anything; active controller must.
        first.emitOpenNewTab('https://stale.example');
        second.emitOpenNewTab('http://localhost:5173/app');
        await tester.pump();
        expect(opened, [
          'https://example.com/docs',
          'http://localhost:5173/app',
        ]);

        // Disposing the host cancels the active subscription cleanly.
        await tester.pumpWidget(const SizedBox.shrink());
        second.emitOpenNewTab('https://after-dispose.example');
        await tester.pump();
        expect(opened, [
          'https://example.com/docs',
          'http://localhost:5173/app',
        ]);
      },
    );

    testWidgets(
      'AppShell end-to-end: Chat openNewTab routes loopback URL through TerminalUrlSheet -> BrowserPage -> float onto Chat dock, and /__tunn_file -> TerminalFileViewer -> float onto Chat dock',
      (tester) async {
        addTearDown(installNoopWakelock());
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 WORKSTATIONA',
              ),
            ],
          ),
        );
        final roomController = await readyRoomController(client: client);
        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev/project': [
              sftpFile('/home/dev/project/README.md', 'README.md'),
            ],
          },
          files: {
            '/home/dev/project/README.md': Uint8List.fromList(
              utf8.encode('# Chat File Preview\n\nOpened from Chat link.\n'),
            ),
          },
        );
        final termSession = ControllableAuxSession(
          sftpSession: sftp,
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            terminalRepository: FakeTerminalRepository.immediate(termSession),
            socksProxy: proxy,
          ),
        );
        await settleAppShell(tester);

        // Enter Terminal and switch into Chat mode.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(find.text('workstation-a'));
        await settleAppShell(tester);
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await settleAppShell(tester);

        final view = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        // Attach a test viewId so Pigeon FlutterApi delivers onOpenNewTab.
        view.controller.attach(77);

        // 1. Tap a localhost link inside Chat -> TerminalUrlSheet with rewrite
        // -> Open launches BrowserPage in Comment mode -> Float returns to Chat
        // with TerminalFloatingDock visible & interactive above Chat WebView!
        await _emitNativeOpenNewTab(77, 'http://localhost:5173/dashboard');
        await settleAppShell(tester);

        expect(find.byType(TerminalUrlSheet), findsOneWidget);
        expect(
          find.text('http://workstation-a.tunn:5173/dashboard'),
          findsOneWidget,
        );
        expect(find.text('External'), findsNothing);

        await tester.tap(find.text('Open'));
        await settleAppShell(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(find.byKey(BrowserPage.addCommentButtonKey), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settleAppShell(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          find.byType(TerminalFloatingDock, skipOffstage: false),
          findsOneWidget,
        );
        expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);

        // Expand floating dock right over Chat and restore BrowserPage.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settleAppShell(tester);
        await tester.tap(find.byKey(TerminalFloatingDock.cardKey));
        await settleAppShell(tester);
        expect(find.byType(BrowserPage), findsOneWidget);

        // Pop back to Chat keeping the browser tab docked.
        await tester.binding.handlePopRoute();
        await settleAppShell(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);

        // 2. Tap a chat-origin /__tunn_file link -> TerminalFileSheet -> Open
        // -> TerminalFileViewer -> Float docks alongside browser card in Chat!
        const fileRedirect =
            'http://workstation-a.tunn:7318/__tunn_file?uri=file%3A%2F%2F%2Fhome%2Fdev%2Fproject%2FREADME.md%23L1-L3';
        await _emitNativeOpenNewTab(77, fileRedirect);
        await settleAppShell(tester);

        expect(find.text('README.md'), findsOneWidget);
        expect(find.text('~/project/README.md:1'), findsOneWidget);
        await tester.tap(find.text('Open'));
        await settleAppShell(tester);

        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('Chat File Preview'), findsWidgets);

        await tester.tap(
          find.byKey(const ValueKey('terminal-file-viewer-minimize')),
        );
        await settleAppShell(tester);

        expect(find.byType(TerminalFileViewer), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
      },
    );

    testWidgets(
      'AppShell end-to-end: Chat embed URL carries live &tabs=N and onOpenNewTab /__tunn_tabs opens TerminalTabSelectorSheet to switch Chat panes',
      (tester) async {
        addTearDown(installNoopWakelock());
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 WORKSTATIONA',
              ),
            ],
          ),
        );
        final roomController = await readyRoomController(client: client);
        final termSession = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
              TerminalTab(
                id: 'pane-2',
                title: 'codex',
                app: 'codex',
                chat: true,
              ),
            ],
          ),
        );

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            terminalRepository: FakeTerminalRepository.immediate(termSession),
            socksProxy: proxy,
          ),
        );
        await settleAppShell(tester);

        // Enter Terminal and toggle into Chat mode.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(find.text('workstation-a'));
        await settleAppShell(tester);
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await settleAppShell(tester);

        const tunnLightParams =
            '&bg=f6f6f4&panel=ffffff&raised=ffffff&line=dadad6&fg=1f1f1f&dim=6b6b6b';
        final initialHost = tester.widget<TerminalAgentWebHost>(
          find.byType(TerminalAgentWebHost),
        );
        expect(
          initialHost.request.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=light$tunnLightParams&tabs=2',
        );

        final view = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        view.controller.attach(88);

        // Emit native Pigeon onOpenNewTab with chat-origin /__tunn_tabs ->
        // opens TerminalTabSelectorSheet and NOT TerminalUrlSheet.
        await _emitNativeOpenNewTab(
          88,
          'http://workstation-a.tunn:7318/__tunn_tabs',
        );
        await settleAppShell(tester);

        expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
        expect(find.byType(TerminalTabSelectorSheet), findsOneWidget);
        expect(find.byType(TerminalUrlSheet), findsNothing);

        // Select pane-2 from TerminalTabSelectorSheet -> switches Chat WebView
        // in-place to #/pane/pane-2 with the exact same NativeBrowserView controller.
        await tester.tap(find.byKey(terminalTabRowKey('pane-2')));
        await settleAppShell(tester);

        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        final hostAfterSwitch = tester.widget<TerminalAgentWebHost>(
          find.byType(TerminalAgentWebHost),
        );
        expect(
          hostAfterSwitch.request.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-2?theme=light$tunnLightParams&tabs=2',
        );
        final viewAfterSwitch = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(identical(viewAfterSwitch.controller, view.controller), isTrue);

        // Simulate a 3rd tab appearing via TermState and switching back to pane-1
        // -> live embed URL updates to &tabs=3 without remounting WebView.
        termSession.state = const TermState(
          cwd: '/home/dev/project',
          muxer: 'hc',
          chatPort: 7318,
          tabs: [
            TerminalTab(
              id: 'pane-1',
              title: 'claude',
              app: 'claude',
              chat: true,
            ),
            TerminalTab(
              id: 'pane-2',
              title: 'codex',
              app: 'codex',
              chat: true,
              active: true,
            ),
            TerminalTab(id: 'pane-3', title: 'zsh'),
          ],
        );
        await _emitNativeOpenNewTab(
          88,
          'http://workstation-a.tunn:7318/__tunn_tabs',
        );
        await settleAppShell(tester);
        await tester.tap(find.byKey(terminalTabRowKey('pane-1')));
        await settleAppShell(tester);

        final hostWithThreeTabs = tester.widget<TerminalAgentWebHost>(
          find.byType(TerminalAgentWebHost),
        );
        expect(
          hostWithThreeTabs.request.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=light$tunnLightParams&tabs=3',
        );
        final viewWithThreeTabs = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(
          identical(viewWithThreeTabs.controller, view.controller),
          isTrue,
        );
      },
    );

    testWidgets(
      'loading grace timer suppresses flash on fast proxy starts, shows overlay after grace, supports Duration.zero, and cancels cleanly on dispose',
      (tester) async {
        // 1. Fast proxy start (<180ms): stays on solid themed canvas and never
        // flashes loadingKey/loadingTitleKey.
        final fastCompleter = Completer<TunnSocksEndpoint>();
        final fastWorkspace = BrowserWorkspaceController(
          startProxy: () => fastCompleter.future,
        );
        addTearDown(fastWorkspace.dispose);

        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: fastWorkspace,
              request: _makeRequest(),
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pump(const Duration(milliseconds: 100));
        expect(
          find.byKey(TerminalAgentWebHost.loadingCanvasKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);
        expect(find.byKey(TerminalAgentWebHost.loadingTitleKey), findsNothing);

        fastCompleter.complete(const TunnSocksEndpoint(addr: '127.0.0.1:1080'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 200));
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);
        expect(find.byType(NativeBrowserView), findsOneWidget);

        // 2. Slow proxy start (>=180ms): stays clean at 179ms, shows overlay at 180ms.
        final slowCompleter = Completer<TunnSocksEndpoint>();
        final slowWorkspace = BrowserWorkspaceController(
          startProxy: () => slowCompleter.future,
        );
        addTearDown(slowWorkspace.dispose);

        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: slowWorkspace,
              request: _makeRequest(),
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pump(const Duration(milliseconds: 179));
        expect(
          find.byKey(TerminalAgentWebHost.loadingCanvasKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);

        await tester.pump(const Duration(milliseconds: 1));
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsOneWidget);
        expect(
          find.byKey(TerminalAgentWebHost.loadingTitleKey),
          findsOneWidget,
        );
        expect(find.text('Connecting to workstation-a…'), findsOneWidget);

        // 3. Duration.zero renders loadingKey immediately on frame 0.
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: slowWorkspace,
              request: _makeRequest(),
              loadingOverlayDelay: Duration.zero,
            ),
          ),
        );
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsOneWidget);

        // 4. Disposing while grace timer is active cancels timer cleanly.
        final pendingWorkspace = BrowserWorkspaceController(
          startProxy: () => Completer<TunnSocksEndpoint>().future,
        );
        addTearDown(pendingWorkspace.dispose);
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: pendingWorkspace,
              request: _makeRequest(),
            ),
          ),
        );
        await tester.pump(const Duration(milliseconds: 50));
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);
        await tester.pumpWidget(const SizedBox.shrink());
        // No pending timers remain after dispose.
      },
    );

    testWidgets(
      'AppShell cold Room -> Agent tap with terminalChatMode=true eagerly calls ensureProxy() in parallel with SSH connect and never flashes loading overlay when proxy finishes first',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final proxyCompleter = Completer<TunnSocksEndpoint>();
        var proxyStarts = 0;
        final browserWorkspace = BrowserWorkspaceController(
          startProxy: () {
            proxyStarts += 1;
            return proxyCompleter.future;
          },
        );
        addTearDown(browserWorkspace.dispose);

        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 WORKSTATIONA',
                agents: [
                  RoomAgent(
                    tab: 'pane-a',
                    title: 'claude',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        final roomController = await readyRoomController(client: client);
        final terminalRepo = FakeTerminalRepository.pending();

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            themeController: themeController,
            browserWorkspace: browserWorkspace,
            terminalRepository: terminalRepo,
          ),
        );
        await settleAppShell(tester);

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        expect(proxyStarts, 0);

        // Tap agent while SSH connect is still pending: ensureProxy() MUST run
        // immediately in parallel BEFORE TermState arrives.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-a')),
        );
        await tester.pump();
        expect(proxyStarts, 1);
        expect(
          find.byType(TerminalAgentWebHost, skipOffstage: false),
          findsNothing,
        );

        // Proxy finishes before SSH/TermState arrives.
        proxyCompleter.complete(
          const TunnSocksEndpoint(addr: '127.0.0.1:1080'),
        );
        await tester.pump();
        expect(browserWorkspace.status, BrowserProxyStatus.ready);

        // Now SSH connects and delivers TermState with chatPort.
        terminalRepo.complete(
          ControllableAuxSession(
            state: const TermState(
              cwd: '/home/dev/project',
              muxer: 'hc',
              chatPort: 7318,
              tabs: [
                TerminalTab(
                  id: 'pane-a',
                  title: 'claude',
                  app: 'claude',
                  chat: true,
                  active: true,
                ),
              ],
            ),
          ),
        );

        // Check every frame as Chat mounts: loadingKey must NEVER flash.
        for (var i = 0; i < 6; i++) {
          await tester.pump(const Duration(milliseconds: 50));
          expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);
        }

        expect(find.byType(TerminalAgentWebHost), findsOneWidget);
        final view = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(view.initialUrl, contains('#/pane/pane-a'));
        expect(view.proxyHost, '127.0.0.1');
        expect(view.proxyPort, 1080);
      },
    );

    testWidgets(
      'AppShell cold Room -> Agent tap with slow proxy stays on solid canvas during <180ms grace window and shows Connecting only after grace elapses',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final proxyCompleter = Completer<TunnSocksEndpoint>();
        var proxyStarts = 0;
        final browserWorkspace = BrowserWorkspaceController(
          startProxy: () {
            proxyStarts += 1;
            return proxyCompleter.future;
          },
        );
        addTearDown(browserWorkspace.dispose);

        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 WORKSTATIONA',
                agents: [
                  RoomAgent(
                    tab: 'pane-a',
                    title: 'claude',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        final roomController = await readyRoomController(client: client);
        final termSession = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-a',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            themeController: themeController,
            browserWorkspace: browserWorkspace,
            terminalRepository: FakeTerminalRepository.immediate(termSession),
          ),
        );
        await settleAppShell(tester);

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);

        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-a')),
        );
        // Let route push & TermState mount TerminalAgentWebHost.
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 10));
        expect(proxyStarts, 1);
        expect(find.byType(TerminalAgentWebHost), findsOneWidget);
        expect(
          find.byKey(TerminalAgentWebHost.loadingCanvasKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);

        // Still clean inside the <180ms grace window after mount.
        await tester.pump(const Duration(milliseconds: 100));
        expect(
          find.byKey(TerminalAgentWebHost.loadingCanvasKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);

        // Once >=180ms elapses after TerminalAgentWebHost mounts, the loading
        // overlay appears.
        await tester.pump(const Duration(milliseconds: 90));
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsOneWidget);
        expect(find.text('Connecting to workstation-a…'), findsOneWidget);

        // Completing the proxy clears the loading overlay and mounts WebView.
        proxyCompleter.complete(
          const TunnSocksEndpoint(addr: '127.0.0.1:1080'),
        );
        await settleAppShell(tester);
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);
        expect(find.byType(NativeBrowserView), findsOneWidget);
      },
    );

    testWidgets(
      'AppShell warm switch Tab A -> Back to Room -> Tap Agent B passes #/pane/pane-b in NativeBrowserView.initialUrl on frame 0 with zero loading overlays',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 WORKSTATIONA',
                agents: [
                  RoomAgent(
                    tab: 'pane-a',
                    title: 'claude-a',
                    status: AgentStatus(state: AgentState.working),
                  ),
                  RoomAgent(
                    tab: 'pane-b',
                    title: 'codex-b',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        final roomController = await readyRoomController(client: client);
        final termSession = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-a',
                title: 'claude-a',
                app: 'claude',
                status: AgentStatus(state: AgentState.working),
                chat: true,
                active: true,
              ),
              TerminalTab(
                id: 'pane-b',
                title: 'codex-b',
                app: 'codex',
                status: AgentStatus(state: AgentState.working),
                chat: true,
              ),
            ],
          ),
        );

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            themeController: themeController,
            terminalRepository: FakeTerminalRepository.immediate(termSession),
            socksProxy: proxy,
          ),
        );
        await settleAppShell(tester);

        // 1. Enter Agent A from Room -> mounts Chat on #/pane/pane-a.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-a')),
        );
        await settleAppShell(tester);

        final firstView = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(firstView.initialUrl, contains('#/pane/pane-a'));
        expect(firstView.tabId, 'terminal-chat:tunn.room.node.workstation-a');

        // 2. Return to Room (session stays warm, WebView parks in pool).
        await tester.tap(find.byIcon(Icons.arrow_back_rounded));
        await settleAppShell(tester);
        expect(find.byType(TerminalAgentWebHost), findsNothing);

        // 3. Tap Agent B -> frame 0 of the pushed TerminalHeader already passes
        // #/pane/pane-b as NativeBrowserView.initialUrl with zero loading overlays.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-b')),
        );
        await tester.pump();
        expect(
          find.byKey(TerminalAgentWebHost.loadingKey, skipOffstage: false),
          findsNothing,
        );
        expect(
          find.byKey(
            TerminalAgentWebHost.loadingCanvasKey,
            skipOffstage: false,
          ),
          findsNothing,
        );
        final frame0View = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView, skipOffstage: false),
        );
        expect(frame0View.initialUrl, contains('#/pane/pane-b'));
        expect(frame0View.tabId, 'terminal-chat:tunn.room.node.workstation-a');

        await tester.pump();
        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsNothing);
        expect(find.byKey(TerminalAgentWebHost.loadingCanvasKey), findsNothing);
        final secondView = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(secondView.initialUrl, contains('#/pane/pane-b'));
        expect(secondView.tabId, 'terminal-chat:tunn.room.node.workstation-a');
        expect(secondView.hideInputAccessoryView, isTrue);
        expect(secondView.allowsBackForwardNavigationGestures, isFalse);
        expect(
          secondView.backgroundColor,
          themeController.palette.canvasFor(Brightness.light),
        );
      },
    );

    testWidgets(
      'AppShell warm Room -> newly created pane-b (not in session.tabs yet) with terminalChatMode=true holds solid canvas without flashing old pane-a or TUI Switching overlay, then mounts Chat once TermState confirms chat=true',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 WORKSTATIONA',
                agents: [
                  RoomAgent(
                    tab: 'pane-a',
                    title: 'claude-a',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        final roomController = await readyRoomController(client: client);
        final termSession = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-a',
                title: 'claude-a',
                app: 'claude',
                status: AgentStatus(state: AgentState.working),
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            themeController: themeController,
            terminalRepository: FakeTerminalRepository.immediate(termSession),
            socksProxy: proxy,
          ),
        );
        await settleAppShell(tester);

        // 1. Open pane-a from Room -> session warm with chatPort=7318, pane-a in Chat.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-a')),
        );
        await settleAppShell(tester);
        expect(
          tester
              .widget<NativeBrowserView>(find.byType(NativeBrowserView))
              .initialUrl,
          contains('#/pane/pane-a'),
        );

        // 2. Return to Room. A newly created pane-b appears in RoomInfo BEFORE
        // the session's next TermState poll has observed pane-b.
        await tester.tap(find.byIcon(Icons.arrow_back_rounded));
        await settleAppShell(tester);
        client.info = const RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 WORKSTATIONA',
              agents: [
                RoomAgent(
                  tab: 'pane-a',
                  title: 'claude-a',
                  status: AgentStatus(state: AgentState.working),
                ),
                RoomAgent(
                  tab: 'pane-b',
                  title: 'codex-b',
                  status: AgentStatus(state: AgentState.working),
                ),
              ],
            ),
          ],
        );
        await roomController.refresh();
        await settleAppShell(tester);

        // Hold selectTab in-flight so pane-b is not in session.tabs yet on frame 0.
        termSession.holdTabActions = true;
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-b')),
        );
        await tester.pump();
        await tester.pump();

        // Frame 0: holds cleanly on solid themed canvas — NEVER mounts old
        // pane-a WebView and NEVER exposes TUI Switching overlay.
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(
          tester
              .widget<ColoredBox>(
                find.byKey(TerminalPage.agentWebSwitchCanvasKey),
              )
              .color,
          themeController.palette.canvasFor(Brightness.light),
        );
        expect(
          find.byType(NativeBrowserView, skipOffstage: false),
          findsNothing,
        );
        expect(find.byType(TerminalSwitchingOverlay), findsNothing);
        expect(find.textContaining('Switching to'), findsNothing);

        // TermState confirms pane-b with chat=true -> switches cleanly to Chat on #/pane/pane-b.
        termSession.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-a',
                title: 'claude-a',
                app: 'claude',
                chat: true,
              ),
              TerminalTab(
                id: 'pane-b',
                title: 'codex-b',
                app: 'codex',
                chat: true,
                active: true,
              ),
            ],
          ),
        );
        await settleAppShell(tester);

        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byType(TerminalSwitchingOverlay), findsNothing);
        final chatView = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(chatView.initialUrl, contains('#/pane/pane-b'));
        expect(
          chatView.backgroundColor,
          themeController.palette.canvasFor(Brightness.light),
        );
      },
    );

    testWidgets(
      'AppShell warm Room -> newly created plain-shell tab (not in session.tabs yet) with terminalChatMode=true holds canvas then cleanly falls back to TUI once TermState confirms chat=false',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 WORKSTATIONA',
                agents: [
                  RoomAgent(
                    tab: 'pane-a',
                    title: 'claude-a',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        final roomController = await readyRoomController(client: client);
        final termSession = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-a',
                title: 'claude-a',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            themeController: themeController,
            terminalRepository: FakeTerminalRepository.immediate(termSession),
            socksProxy: proxy,
          ),
        );
        await settleAppShell(tester);

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-a')),
        );
        await settleAppShell(tester);
        await tester.tap(find.byIcon(Icons.arrow_back_rounded));
        await settleAppShell(tester);

        client.info = const RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 WORKSTATIONA',
              agents: [
                RoomAgent(
                  tab: 'pane-a',
                  title: 'claude-a',
                  status: AgentStatus(state: AgentState.working),
                ),
                RoomAgent(
                  tab: 'pane-shell',
                  title: 'zsh',
                  status: AgentStatus(state: AgentState.idle),
                ),
              ],
            ),
          ],
        );
        await roomController.refresh();
        await settleAppShell(tester);

        termSession.holdTabActions = true;
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-shell')),
        );
        await tester.pump();
        await tester.pump();

        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(
          find.byType(NativeBrowserView, skipOffstage: false),
          findsNothing,
        );
        expect(find.byType(TerminalSwitchingOverlay), findsNothing);

        // TermState confirms pane-shell is a plain shell (chat: false) ->
        // drops transition canvas cleanly and falls back to TUI.
        termSession.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-a',
                title: 'claude-a',
                app: 'claude',
                chat: true,
              ),
              TerminalTab(id: 'pane-shell', title: 'zsh', active: true),
            ],
          ),
        );
        await settleAppShell(tester);

        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(
          find.byType(TerminalAgentWebHost, skipOffstage: false),
          findsNothing,
        );
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(themeController.terminalChatMode, isTrue);
      },
    );

    testWidgets(
      'AppShell warm Room -> existing pane-b while activeTab is still pane-a (isSwitchingTab=true) mounts #/pane/pane-b directly on frame 0',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 WORKSTATIONA',
                agents: [
                  RoomAgent(
                    tab: 'pane-a',
                    title: 'claude-a',
                    status: AgentStatus(state: AgentState.working),
                  ),
                  RoomAgent(
                    tab: 'pane-b',
                    title: 'codex-b',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        final roomController = await readyRoomController(client: client);
        final termSession = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-a',
                title: 'claude-a',
                app: 'claude',
                status: AgentStatus(state: AgentState.working),
                chat: true,
                active: true,
              ),
              TerminalTab(
                id: 'pane-b',
                title: 'codex-b',
                app: 'codex',
                status: AgentStatus(state: AgentState.working),
                chat: true,
              ),
            ],
          ),
        );

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            themeController: themeController,
            terminalRepository: FakeTerminalRepository.immediate(termSession),
            socksProxy: proxy,
          ),
        );
        await settleAppShell(tester);

        // Open pane-a, then return to Room.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-a')),
        );
        await settleAppShell(tester);
        await tester.tap(find.byIcon(Icons.arrow_back_rounded));
        await settleAppShell(tester);

        // Hold selectTab in-flight so activeTab is STILL pane-a while
        // isSwitchingTab == true and switchingTabId == pane-b!
        termSession.holdTabActions = true;
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:pane-b')),
        );
        await tester.pump();
        await tester.pump();

        // Frame 0 mounts directly on #/pane/pane-b (NOT pane-a), with no
        // switching overlay and no intermediate blank canvas.
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byType(TerminalSwitchingOverlay), findsNothing);
        final frame0View = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(frame0View.initialUrl, contains('#/pane/pane-b'));
        expect(frame0View.initialUrl, isNot(contains('#/pane/pane-a')));

        termSession.releaseNextTabAction();
        await settleAppShell(tester);
        final settledView = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(settledView.initialUrl, contains('#/pane/pane-b'));
      },
    );

    testWidgets(
      'dispatches overlay dismissal before parking on dispose, proxy drop, and hide (isVisible true -> false)',
      (tester) async {
        final callLog = <String>[];
        final pool = BrowserViewPool(
          releaseView: (id) async => callLog.add('release:$id'),
        );
        final workspace = BrowserWorkspaceController(
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:1080'),
          browserViews: pool,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();

        final spy = _SpyNativeBrowserController()
          ..onEvaluateJavaScript = (script) async {
            callLog.add('eval');
            return '1';
          };
        final agentController = TerminalAgentWebController();

        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(controller: agentController),
              createController: () => spy,
            ),
          ),
        );
        await tester.pump();

        // Direct dismissal via attached controller returns true on "1".
        expect(await agentController.dismissEmbeddedOverlay(), isTrue);
        expect(
          spy.evaluatedScripts.single,
          TerminalAgentWebHost.dismissEmbeddedOverlayScript,
        );

        // Hiding Chat -> Terminal (isVisible: true -> false) fires Escape once.
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(
                isVisible: false,
                controller: agentController,
              ),
              createController: () => spy,
            ),
          ),
        );
        expect(spy.evaluatedScripts, hasLength(2));

        // Re-showing does NOT fire Escape.
        await tester.pumpWidget(
          _wrapHost(
            TerminalAgentWebHost(
              browserWorkspace: workspace,
              request: _makeRequest(controller: agentController),
              createController: () => spy,
            ),
          ),
        );
        expect(spy.evaluatedScripts, hasLength(2));

        // Unmounting (parking pooled view on dispose) dispatches Escape before
        // disposing the controller and marking the pooled view hidden.
        await tester.pumpWidget(const SizedBox.shrink());
        expect(spy.evaluatedScripts, hasLength(3));
        expect(
          spy.evaluatedScripts.last,
          TerminalAgentWebHost.dismissEmbeddedOverlayScript,
        );
        expect(pool.isHidden('terminal-chat:node-1'), isTrue);
        expect(spy.isDisposed, isTrue);
      },
    );

    testWidgets(
      'Android Back stays on TerminalPage when Chat overlay is dismissed ("1"), pops on "0" or timeout, and skips WebView when Chat is hidden',
      (tester) async {
        final browserWorkspace = BrowserWorkspaceController(
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:1080'),
        );
        addTearDown(browserWorkspace.dispose);
        await browserWorkspace.ensureProxy();

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        await themeController.setTerminalChatMode(true);
        addTearDown(themeController.dispose);

        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                status: AgentStatus(state: AgentState.working),
                chat: true,
                active: true,
              ),
            ],
          ),
        );
        final terminalWorkspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(session),
        );
        addTearDown(terminalWorkspace.dispose);
        final termController = terminalWorkspace.open(
          buildHost('workstation-a', name: 'workstation-a'),
        );
        await tester.runAsync(termController.connect);

        late _SpyNativeBrowserController spy;
        Future<void> pushTerminalRoute(WidgetTester tester) async {
          spy = _SpyNativeBrowserController();
          await tester.pumpWidget(
            MaterialApp(
              theme: AppTheme.build(
                brightness: Brightness.dark,
                palette: AppPalette.tunn,
              ),
              home: Builder(
                builder: (context) => Scaffold(
                  body: Center(
                    child: TextButton(
                      key: const Key('open_terminal'),
                      onPressed: () {
                        unawaited(
                          Navigator.of(context).push<void>(
                            MaterialPageRoute<void>(
                              builder: (_) => TerminalPage(
                                workspace: terminalWorkspace,
                                themeController: themeController,
                                sftpRepository: NoNetworkSftpRepository(),
                                deps: TerminalPageDeps(
                                  agentWebViewBuilder: (context, request) =>
                                      TerminalAgentWebHost(
                                        browserWorkspace: browserWorkspace,
                                        request: request,
                                        createController: () => spy,
                                      ),
                                ),
                              ),
                            ),
                          ),
                        );
                      },
                      child: const Text('Room'),
                    ),
                  ),
                ),
              ),
            ),
          );
          await tester.tap(find.byKey(const Key('open_terminal')));
          await tester.pumpAndSettle();
          expect(find.byType(TerminalPage), findsOneWidget);
          expect(
            find.byKey(TerminalAgentWebOverlay.overlayKey),
            findsOneWidget,
          );
        }

        // Case 1: evaluateJavaScript returns "1" -> overlay dismissed, stay on TerminalPage.
        await pushTerminalRoute(tester);
        spy.onEvaluateJavaScript = (_) async => '1';
        await tester.binding.handlePopRoute();
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(spy.evaluatedScripts, hasLength(1));

        // Case 2: evaluateJavaScript returns "0" -> no overlay open, pop back to Room.
        spy.onEvaluateJavaScript = (_) async => '0';
        await tester.binding.handlePopRoute();
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('Room'), findsOneWidget);
        // One call for Back check + one fire-and-forget call on dispose/park.
        expect(spy.evaluatedScripts, hasLength(3));

        // Case 3: evaluateJavaScript hangs -> bounded 150ms timeout pops cleanly to Room.
        await pushTerminalRoute(tester);
        final hung = Completer<String?>();
        spy.onEvaluateJavaScript = (_) => hung.future;
        await tester.binding.handlePopRoute();
        await tester.pump(const Duration(milliseconds: 50));
        expect(find.byType(TerminalPage), findsOneWidget);
        await tester.pump(const Duration(milliseconds: 150));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('Room'), findsOneWidget);

        // Case 4: Toggling Chat -> Terminal dispatches Escape on hide, and
        // subsequent Android Back pops immediately without intercepting.
        await pushTerminalRoute(tester);
        spy.onEvaluateJavaScript = (_) async => '1';
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(spy.evaluatedScripts, hasLength(1));

        await tester.binding.handlePopRoute();
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('Room'), findsOneWidget);
        // Only the hide call + dispose/park call (no Back interception call).
        expect(spy.evaluatedScripts, hasLength(2));

        // Case 5: On iOS, PopScope keeps canPop == true while Chat is visible so
        // iOS interactive edge-swipe back remains enabled.
        await themeController.setTerminalChatMode(true);
        debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
        try {
          await pushTerminalRoute(tester);
          final popScope = tester.widget<PopScope<dynamic>>(
            find.descendant(
              of: find.byType(TerminalPage),
              matching: find.byWidgetPredicate((w) => w is PopScope),
            ),
          );
          expect(popScope.canPop, isTrue);
        } finally {
          debugDefaultTargetPlatformOverride = null;
        }
      },
    );

    for (final platform in <({String name, bool isIOS, bool isAndroid})>[
      (name: 'Android', isIOS: false, isAndroid: true),
      (name: 'iOS', isIOS: true, isAndroid: false),
    ]) {
      testWidgets(
        '${platform.name}: dismisses overlay while attached on deactivate (before detachChannel and platform_views.dispose) and on attach/re-attach',
        (tester) async {
          final events = <String>[];
          final messenger =
              TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;
          messenger.setMockMethodCallHandler(SystemChannels.platform_views, (
            MethodCall call,
          ) async {
            events.add('platformViews:${call.method}');
            if (call.method == 'create') {
              return platform.isAndroid ? 0 : null;
            }
            return null;
          });
          addTearDown(
            () => messenger.setMockMethodCallHandler(
              SystemChannels.platform_views,
              null,
            ),
          );

          final pool = BrowserViewPool(
            releaseView: (id) async => events.add('release:$id'),
          );
          final workspace = BrowserWorkspaceController(
            startProxy: () async =>
                const TunnSocksEndpoint(addr: '127.0.0.1:1080'),
            browserViews: pool,
          );
          addTearDown(workspace.dispose);
          await workspace.ensureProxy();

          final firstSpy = _SpyNativeBrowserController()
            ..onLifecycleEvent = events.add
            ..onEvaluateJavaScript = (_) async => '0';

          // 1. Mount & attach: onViewAttached dispatches Escape while attached.
          await tester.pumpWidget(
            _wrapHost(
              SizedBox(
                width: 400,
                height: 600,
                child: TerminalAgentWebHost(
                  browserWorkspace: workspace,
                  request: _makeRequest(),
                  createController: () => firstSpy,
                  isIOS: platform.isIOS,
                  isAndroid: platform.isAndroid,
                ),
              ),
            ),
          );
          await tester.pumpAndSettle();

          final firstViewId = firstSpy.viewId;
          expect(firstViewId, isNotNull);
          expect(firstSpy.evaluatedScripts, [
            TerminalAgentWebHost.dismissEmbeddedOverlayScript,
          ]);
          expect(firstSpy.evalJsViewIds, [firstViewId]);
          expect(
            events.indexOf('attach:$firstViewId'),
            lessThan(events.indexOf('evalJs:viewId=$firstViewId')),
          );

          // 2. Unmount: deactivate() dispatches Escape BEFORE platform_views
          // dispose, BEFORE _NativeBrowserViewState.dispose() calls
          // detachChannel, and BEFORE controller.dispose().
          events.clear();
          await tester.pumpWidget(const SizedBox.shrink());
          await tester.pump();

          expect(firstSpy.evaluatedScripts, [
            TerminalAgentWebHost.dismissEmbeddedOverlayScript,
            TerminalAgentWebHost.dismissEmbeddedOverlayScript,
          ]);
          expect(firstSpy.evalJsViewIds, [firstViewId, firstViewId]);
          final evalIdx = events.indexOf('evalJs:viewId=$firstViewId');
          final platformDisposeIdx = events.indexOf('platformViews:dispose');
          final detachIdx = events.indexOf('detachChannel:$firstViewId');
          final controllerDisposeIdx = events.indexOf('dispose');
          expect(evalIdx, isNonNegative);
          expect(platformDisposeIdx, isNonNegative);
          expect(detachIdx, isNonNegative);
          expect(controllerDisposeIdx, isNonNegative);
          expect(evalIdx, lessThan(platformDisposeIdx));
          expect(evalIdx, lessThan(detachIdx));
          expect(evalIdx, lessThan(controllerDisposeIdx));
          expect(pool.isHidden('terminal-chat:node-1'), isTrue);
          expect(firstSpy.isDisposed, isTrue);

          // 3. Re-mount (warm pooled WebView re-entry): onViewAttached
          // dispatches Escape on the freshly attached channel so any popover
          // left open by an unmount race is cleared immediately.
          events.clear();
          final secondSpy = _SpyNativeBrowserController()
            ..onLifecycleEvent = events.add
            ..onEvaluateJavaScript = (_) async => '1';
          await tester.pumpWidget(
            _wrapHost(
              SizedBox(
                width: 400,
                height: 600,
                child: TerminalAgentWebHost(
                  browserWorkspace: workspace,
                  request: _makeRequest(),
                  createController: () => secondSpy,
                  isIOS: platform.isIOS,
                  isAndroid: platform.isAndroid,
                ),
              ),
            ),
          );
          await tester.pumpAndSettle();

          final secondViewId = secondSpy.viewId;
          expect(secondViewId, isNotNull);
          expect(secondSpy.evaluatedScripts, [
            TerminalAgentWebHost.dismissEmbeddedOverlayScript,
          ]);
          expect(secondSpy.evalJsViewIds, [secondViewId]);
          expect(
            events.indexOf('attach:$secondViewId'),
            lessThan(events.indexOf('evalJs:viewId=$secondViewId')),
          );
          expect(pool.isHidden('terminal-chat:node-1'), isFalse);

          // 4. Proxy drop dispatches dismissal while attached (before
          // detachChannel), and proxy recovery re-attaches and dispatches
          // dismissal again.
          events.clear();
          workspace.stopSocksProxy();
          await tester.pump();
          expect(secondSpy.evaluatedScripts, [
            TerminalAgentWebHost.dismissEmbeddedOverlayScript,
            TerminalAgentWebHost.dismissEmbeddedOverlayScript,
          ]);
          expect(secondSpy.evalJsViewIds, [secondViewId, secondViewId]);
          expect(
            events.indexOf('evalJs:viewId=$secondViewId'),
            lessThan(events.indexOf('detachChannel:$secondViewId')),
          );

          events.clear();
          await workspace.ensureProxy();
          await tester.pumpAndSettle();
          final thirdViewId = secondSpy.viewId;
          expect(thirdViewId, isNotNull);
          expect(secondSpy.evaluatedScripts, hasLength(3));
          expect(secondSpy.evalJsViewIds, [
            secondViewId,
            secondViewId,
            thirdViewId,
          ]);
          expect(
            events.indexOf('attach:$thirdViewId'),
            lessThan(events.indexOf('evalJs:viewId=$thirdViewId')),
          );
        },
      );
    }
  });
}
