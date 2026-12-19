import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/socks_sync_coordinator.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../features/browser/browser_test_support.dart';
import '../support/room_doubles.dart';

class _FakeSocksProxy implements BrowserSocksProxy {
  TunnSocksEndpoint? _endpoint;
  int startCalls = 0;
  int stopCalls = 0;
  final List<List<SocksNode>> updatedNodes = <List<SocksNode>>[];
  final List<List<String>> rewriteHostUpdates = <List<String>>[];
  String? lastRelay;
  String? lastRelayHostKey;

  @override
  TunnSocksEndpoint? get endpoint => _endpoint;

  @override
  bool get isRunning => _endpoint != null;

  @override
  TunnSocksEndpoint start({
    required String relay,
    required String user,
    required String keyPem,
    String relayHostKey = '',
    List<SocksNode> nodes = const [],
  }) {
    startCalls += 1;
    lastRelay = relay;
    lastRelayHostKey = relayHostKey;
    updatedNodes.add(List<SocksNode>.of(nodes));
    _endpoint = TunnSocksEndpoint(
      addr: '127.0.0.1:${41000 + startCalls}',
      user: 'u',
      password: 'p',
    );
    return _endpoint!;
  }

  @override
  void updateNodes(List<SocksNode> nodes) {
    updatedNodes.add(List<SocksNode>.of(nodes));
  }

  @override
  void setRewriteHosts(List<String> origins) {
    rewriteHostUpdates.add(List<String>.of(origins));
  }

  final List<String> exitUpdates = <String>[];
  final List<String> exitRouteUpdates = <String>[];

  @override
  Future<String> setExitAsync(String nodeName) async {
    exitUpdates.add(nodeName);
    return nodeName.isEmpty ? 'idle' : 'direct-wan';
  }

  @override
  void setExitRoute(String route) {
    exitRouteUpdates.add(route);
  }

  @override
  TunnSocksEndpoint reset() => _endpoint!;

  @override
  Future<TunnSocksEndpoint> resetAsync() async => _endpoint!;

  @override
  void stop() {
    stopCalls += 1;
    _endpoint = null;
  }
}

void main() {
  test('ensureProxy throws AppFailure when socksProxy is null', () async {
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    late final SocksSyncCoordinator coordinator;
    final browserWorkspace = BrowserWorkspaceController(
      startProxy: () => coordinator.ensureProxy(),
      createDriver: FakeBrowserWebViewDriver.new,
    );
    addTearDown(browserWorkspace.dispose);
    coordinator = SocksSyncCoordinator(
      roomController: roomController,
      browserWorkspace: browserWorkspace,
    );
    addTearDown(coordinator.dispose);

    await expectLater(coordinator.ensureProxy(), throwsA(isA<AppFailure>()));
  });

  test('starts proxy once, diffs node updates, and tears down on disconnect', () async {
    final client = FakeRoomClient(
      info: const RoomInfo(
        room: 'r1',
        self: 'me',
        nodes: [
          RoomNode(name: 'a', status: NodeStatus.online, hostKey: 'ssh-ed25519 KEYA'),
        ],
      ),
    );
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      client,
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final proxy = _FakeSocksProxy();
    late final SocksSyncCoordinator coordinator;
    final browserWorkspace = BrowserWorkspaceController(
      startProxy: () => coordinator.ensureProxy(),
      createDriver: FakeBrowserWebViewDriver.new,
    );
    addTearDown(browserWorkspace.dispose);
    coordinator = SocksSyncCoordinator(
      roomController: roomController,
      browserWorkspace: browserWorkspace,
      socksProxy: proxy,
      relayHostKey: 'ssh-ed25519 RELAY',
    );
    addTearDown(coordinator.dispose);

    final ep1 = await coordinator.ensureProxy();
    final ep2 = await coordinator.ensureProxy();
    expect(ep1, ep2);
    expect(proxy.startCalls, 1);
    expect(proxy.lastRelayHostKey, 'ssh-ed25519 RELAY');
    expect(proxy.updatedNodes, hasLength(1));

    // Unchanged nodes do not trigger updateNodes.
    coordinator.sync();
    expect(proxy.updatedNodes, hasLength(1));

    // Adding a node triggers updateNodes once.
    roomController.applyWatchedRoom(
      const RoomInfo(
        room: 'r1',
        self: 'me',
        nodes: [
          RoomNode(name: 'a', status: NodeStatus.online, hostKey: 'ssh-ed25519 KEYA'),
          RoomNode(name: 'b', status: NodeStatus.online, hostKey: 'ssh-ed25519 KEYB'),
        ],
      ),
    );
    coordinator.sync();
    expect(proxy.updatedNodes, hasLength(2));
    expect(proxy.updatedNodes.last.map((n) => n.name), ['a', 'b']);

    // Open a browser tab and disconnect -> proxy stops and tabs close.
    browserWorkspace.newTab(url: 'http://a.tunn:3000');
    expect(browserWorkspace.tabCount, 1);

    await roomController.disconnect();
    coordinator.sync();
    await Future<void>.delayed(Duration.zero);

    expect(proxy.isRunning, isFalse);
    expect(proxy.stopCalls, 1);
    expect(browserWorkspace.tabCount, 0);
  });

  test('stopProxy resets BrowserWorkspaceController so ensureProxy restarts cleanly', () async {
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: const RoomInfo(
          room: 'r1',
          self: 'me',
          nodes: [
            RoomNode(name: 'a', status: NodeStatus.online, hostKey: 'ssh-ed25519 KEYA'),
          ],
        ),
      ),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final proxy = _FakeSocksProxy();
    late final SocksSyncCoordinator coordinator;
    final browserWorkspace = BrowserWorkspaceController(
      startProxy: () => coordinator.ensureProxy(),
      createDriver: FakeBrowserWebViewDriver.new,
    );
    addTearDown(browserWorkspace.dispose);
    coordinator = SocksSyncCoordinator(
      roomController: roomController,
      browserWorkspace: browserWorkspace,
      socksProxy: proxy,
    );
    addTearDown(coordinator.dispose);

    await browserWorkspace.ensureProxy();
    expect(browserWorkspace.status, BrowserProxyStatus.ready);
    expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41001');
    expect(proxy.startCalls, 1);

    // Simulates Lock -> AppShell.dispose() calling stopProxy().
    coordinator.stopProxy();
    expect(proxy.isRunning, isFalse);
    expect(browserWorkspace.status, BrowserProxyStatus.idle);
    expect(browserWorkspace.endpoint, isNull);

    // Unlock -> reopening Browser calls ensureProxy() and restarts the listener.
    await browserWorkspace.ensureProxy();
    expect(proxy.isRunning, isTrue);
    expect(proxy.startCalls, 2);
    expect(browserWorkspace.status, BrowserProxyStatus.ready);
    expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41002');
  });

  test('handleEndpointChanged forwards new endpoint to BrowserWorkspaceController', () async {
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final proxy = _FakeSocksProxy();
    late final SocksSyncCoordinator coordinator;
    final browserWorkspace = BrowserWorkspaceController(
      startProxy: () => coordinator.ensureProxy(),
      createDriver: FakeBrowserWebViewDriver.new,
    );
    addTearDown(browserWorkspace.dispose);
    coordinator = SocksSyncCoordinator(
      roomController: roomController,
      browserWorkspace: browserWorkspace,
      socksProxy: proxy,
    );
    addTearDown(coordinator.dispose);

    await browserWorkspace.ensureProxy();
    const rebound = TunnSocksEndpoint(
      addr: '127.0.0.1:49999',
      user: 'u2',
      password: 'p2',
    );
    coordinator.handleEndpointChanged(rebound);
    await Future<void>.delayed(Duration.zero);

    expect(browserWorkspace.endpoint, rebound);
  });

  test('ensureProxy pushes effective rewrite hosts immediately after start', () async {
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final proxy = _FakeSocksProxy();
    late final SocksSyncCoordinator coordinator;
    final browserWorkspace = BrowserWorkspaceController(
      startProxy: () => coordinator.ensureProxy(),
      socksProxy: proxy,
      createDriver: FakeBrowserWebViewDriver.new,
    );
    addTearDown(browserWorkspace.dispose);
    coordinator = SocksSyncCoordinator(
      roomController: roomController,
      browserWorkspace: browserWorkspace,
      socksProxy: proxy,
    );
    addTearDown(coordinator.dispose);

    browserWorkspace.resolveDevPreviewRewriteHost('http://a.tunn:5173');
    expect(proxy.rewriteHostUpdates, isEmpty);

    await coordinator.ensureProxy();
    expect(proxy.rewriteHostUpdates, [
      ['a.tunn:5173'],
    ]);
  });

  test('buildVpnStartConfig includes effectiveRewriteHostOrigins', () async {
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: const RoomInfo(
          room: 'r1',
          self: 'me',
          nodes: [
            RoomNode(name: 'tokyo', status: NodeStatus.online, hostKey: 'ssh-ed25519 KEY'),
          ],
        ),
      ),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    late final SocksSyncCoordinator coordinator;
    final browserWorkspace = BrowserWorkspaceController(
      startProxy: () => coordinator.ensureProxy(),
      createDriver: FakeBrowserWebViewDriver.new,
    );
    addTearDown(browserWorkspace.dispose);
    coordinator = SocksSyncCoordinator(
      roomController: roomController,
      browserWorkspace: browserWorkspace,
    );
    addTearDown(coordinator.dispose);

    browserWorkspace.setRewriteHostForOrigin('laptop.tunn:22879', true);
    browserWorkspace.resolveDevPreviewRewriteHost('http://mac.tunn:5173/app');

    final config = coordinator.buildVpnStartConfig('tokyo');
    expect(config, isNotNull);
    expect(config!.rewriteHosts, ['laptop.tunn:22879', 'mac.tunn:5173']);
  });
}
