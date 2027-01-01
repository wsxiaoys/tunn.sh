import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/terminal_agent_web_host.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/browser_view_pool.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page_deps.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_agent_web_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';

import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/terminal_doubles.dart';
import 'app_shell_test_support.dart';

class _SpyNativeBrowserController extends NativeBrowserController {
  final List<String> loadedUrls = <String>[];
  final List<({String host, int port})> proxyUpdates =
      <({String host, int port})>[];
  int reloadCalls = 0;

  @override
  Future<void> loadUrl(String url) async {
    loadedUrls.add(url);
    await super.loadUrl(url);
  }

  @override
  Future<void> reload() async {
    reloadCalls += 1;
    await super.reload();
  }

  @override
  Future<void> updateProxy({required String host, required int port}) async {
    proxyUpdates.add((host: host, port: port));
    await super.updateProxy(host: host, port: port);
  }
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
  String url = 'http://workstation-a.tunn:7318/pane/pane-1?embed=1&theme=dark',
  String nodeId = 'node-1',
  String nodeName = 'workstation-a',
  String tabId = 'pane-1',
  String tabTitle = 'claude',
  int reloadToken = 0,
}) => TerminalAgentWebViewRequest(
  url: url,
  nodeId: nodeId,
  nodeName: nodeName,
  tabId: tabId,
  tabTitle: tabTitle,
  reloadToken: reloadToken,
);

Widget _wrapHost(Widget child) => MaterialApp(
  theme: AppTheme.build(brightness: Brightness.dark, palette: AppPalette.tunn),
  home: Scaffold(body: child),
);

void main() {
  group('TerminalAgentWebHost', () {
    testWidgets(
      'lazily calls ensureProxy(), shows TunnSurfaceOverlay while starting, and mounts NativeBrowserView when ready',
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

        expect(find.byKey(TerminalAgentWebHost.loadingKey), findsOneWidget);
        await tester.pump();
        expect(startCalls, 1);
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
          'http://workstation-a.tunn:7318/pane/pane-1?embed=1&theme=dark',
        );
        expect(view.tabId, 'terminal-chat:node-1:pane-1');
        expect(pool.isVisible('terminal-chat:node-1:pane-1'), isTrue);
        expect(created, hasLength(1));
        expect(created.single.isDisposed, isFalse);

        // Unmounting disposes NativeBrowserController and releases native pool entry.
        await tester.pumpWidget(const SizedBox.shrink());
        expect(created.single.isDisposed, isTrue);
        expect(releasedTabs, ['terminal-chat:node-1:pane-1']);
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

        // Foreground resume rebinds SOCKS5 port -> updates proxy cleanly.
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
      'handles reloadToken -> reload(), url changes -> loadUrl(), tabId changes -> clean remount, and load error Retry',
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
            'http://workstation-a.tunn:7318/pane/pane-1?embed=1&theme=light';
        await pumpReq(_makeRequest(url: lightUrl, reloadToken: 1));
        expect(first.loadedUrls, [lightUrl]);
        expect(first.reloadCalls, 1);
        expect(first.isDisposed, isFalse);

        // WebView load error shows overlay with Retry calling loadUrl(currentUrl).
        first.error.value = const BrowserLoadError(
          url: lightUrl,
          code: -1004,
          message: 'Connection refused',
        );
        await tester.pump();
        expect(find.byKey(TerminalAgentWebHost.loadErrorKey), findsOneWidget);
        await tester.tap(find.byKey(TerminalAgentWebHost.loadErrorRetryKey));
        await tester.pump();
        expect(first.error.value, isNull);
        expect(first.loadedUrls.last, lightUrl);

        // Switching tabId disposes old controller, releases old pool tab, mounts fresh view.
        const tab2Url =
            'http://workstation-a.tunn:7318/pane/pane-2?embed=1&theme=light';
        await pumpReq(_makeRequest(url: tab2Url, tabId: 'pane-2'));
        await tester.pump();
        expect(first.isDisposed, isTrue);
        expect(releasedTabs, ['terminal-chat:node-1:pane-1']);
        expect(controllers, hasLength(2));
        expect(controllers.last.isDisposed, isFalse);
        final view = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(view.tabId, 'terminal-chat:node-1:pane-2');
        expect(view.initialUrl, tab2Url);
      },
    );

    testWidgets(
      'AppShell end-to-end: Terminal toggle lazily starts proxy, mounts NativeBrowserView, and escalates to BrowserPage with embed=false',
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

        // Chat toggle is visible, but SOCKS5 proxy has NOT started yet (lazy!).
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);
        expect(backend.starts, isEmpty);
        expect(proxy.isRunning, isFalse);

        // Tap Chat toggle -> proxy starts and NativeBrowserView mounts.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await settleAppShell(tester);

        expect(backend.starts, hasLength(1));
        expect(proxy.isRunning, isTrue);
        expect(find.byType(TerminalAgentWebHost), findsOneWidget);
        final view = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(view.proxyHost, '127.0.0.1');
        expect(view.proxyPort, proxy.endpoint!.port);
        expect(
          view.initialUrl,
          'http://workstation-a.tunn:7318/pane/pane-1?embed=1&theme=light',
        );
        expect(view.tabId, 'terminal-chat:tunn.room.node.workstation-a:pane-1');

        // Escalate via ··· -> Open in Browser -> pushes BrowserPage with embed: false.
        await tester.tap(find.byKey(TerminalAgentWebOverlay.returnPillMoreKey));
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(TerminalAgentWebOverlay.actionOpenBrowserKey),
        );
        await settleAppShell(tester);

        expect(find.byType(BrowserPage), findsOneWidget);
        final browserPage = tester.widget<BrowserPage>(
          find.byType(BrowserPage),
        );
        expect(
          browserPage.workspace.activeTab?.url,
          'http://workstation-a.tunn:7318/pane/pane-1?theme=light',
        );
        expect(browserPage.workspace.activeTab?.commentModeEnabled, isFalse);
      },
    );
  });
}
