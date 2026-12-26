import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../features/browser/browser_test_support.dart';
import '../support/room_doubles.dart';

class _FakeSocksProxy implements BrowserSocksProxy {
  _FakeSocksProxy({
    TunnSocksEndpoint? initialEndpoint,
    this.onResetAsync,
  }) : _endpoint = initialEndpoint;

  TunnSocksEndpoint? _endpoint;
  Future<TunnSocksEndpoint> Function()? onResetAsync;
  int startCalls = 0;
  int stopCalls = 0;
  final List<List<SocksNode>> updatedNodes = <List<SocksNode>>[];
  final List<List<String>> rewriteHostUpdates = <List<String>>[];
  final List<({String relay, String relayHostKey, String keyPem})> startArgs =
      <({String relay, String relayHostKey, String keyPem})>[];
  Object? startError;
  String? lastRelay;
  String? lastRelayHostKey;
  String? lastKeyPem;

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
    lastKeyPem = keyPem;
    startArgs.add((
      relay: relay,
      relayHostKey: relayHostKey,
      keyPem: keyPem,
    ));
    final error = startError;
    if (error != null) {
      throw error;
    }
    updatedNodes.add(List<SocksNode>.of(nodes));
    _endpoint = TunnSocksEndpoint(addr: '127.0.0.1:${41000 + startCalls}');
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
  Object? setExitError;

  @override
  Future<String> setExitAsync(String nodeName) async {
    exitUpdates.add(nodeName);
    final error = setExitError;
    if (error != null) {
      throw error;
    }
    return nodeName.isEmpty ? 'idle' : 'direct-wan';
  }

  @override
  void setExitRoute(String route) {
    exitRouteUpdates.add(route);
  }

  @override
  TunnSocksEndpoint reset() => _endpoint!;

  @override
  Future<TunnSocksEndpoint> resetAsync() async {
    final handler = onResetAsync;
    if (handler != null) {
      final next = await handler();
      _endpoint = next;
      return next;
    }
    return _endpoint!;
  }

  @override
  void stop() {
    stopCalls += 1;
    _endpoint = null;
  }
}

class _FakeVpnService implements SystemVpnService {
  _FakeVpnService(this.currentState);

  SystemVpnSnapshot currentState;
  int stopCalls = 0;
  final StreamController<SystemVpnSnapshot> _controller =
      StreamController<SystemVpnSnapshot>.broadcast();

  Future<void> close() => _controller.close();

  @override
  Future<SystemVpnSnapshot> getState() async => currentState;

  @override
  Future<SystemVpnInstallResult> installProfile() async =>
      SystemVpnInstallResult.installed;

  @override
  Future<SystemVpnSnapshot> start(SystemVpnStartConfig config) async =>
      currentState;

  @override
  Future<void> stop() async {
    stopCalls += 1;
    currentState = const SystemVpnSnapshot(
      status: SystemVpnStatus.disconnected,
      profileInstalled: true,
    );
  }

  @override
  Future<void> updateNodes(List<Map<String, String>> nodes) async {}

  @override
  Future<SystemVpnSnapshot> setExit(String nodeName) async => currentState;

  @override
  Future<void> setRoutePolicy(String policy) async {}

  @override
  Future<void> setRewriteHosts(List<String> origins) async {}

  @override
  Future<String?> configureTunnelDebugLog({required bool enabled}) async =>
      null;

  @override
  Future<void> clearTunnelDebugLog() async {}

  @override
  Stream<SystemVpnSnapshot> get stateStream => _controller.stream;
}

void main() {
  test('ensureProxy reports unavailable when socksProxy is null', () async {
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final browserWorkspace = BrowserWorkspaceController(
      roomController: roomController,
      createDriver: FakeBrowserWebViewDriver.new,
    );
    addTearDown(browserWorkspace.dispose);

    await browserWorkspace.ensureProxy();
    expect(browserWorkspace.status, BrowserProxyStatus.unavailable);
    expect(browserWorkspace.proxyState.proxyError, contains('embedded tunn.sh'));
  });

  test(
    'starts proxy once, diffs node updates, and tears down on disconnect',
    () async {
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'r1',
          self: 'me',
          nodes: [
            RoomNode(
              name: 'a',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 KEYA',
            ),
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
      final browserWorkspace = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: proxy,
        relayHostKey: 'ssh-ed25519 RELAY',
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(browserWorkspace.dispose);

      await browserWorkspace.ensureProxy();
      final ep1 = browserWorkspace.endpoint;
      await browserWorkspace.ensureProxy();
      final ep2 = browserWorkspace.endpoint;
      expect(ep1, isNotNull);
      expect(ep1, ep2);
      expect(proxy.startCalls, 1);
      expect(proxy.lastRelayHostKey, 'ssh-ed25519 RELAY');
      expect(proxy.updatedNodes, hasLength(1));

      // Unchanged nodes do not trigger updateNodes.
      browserWorkspace.syncRoom();
      expect(proxy.updatedNodes, hasLength(1));

      // Adding a node triggers updateNodes once.
      roomController.applyWatchedRoom(
        const RoomInfo(
          room: 'r1',
          self: 'me',
          nodes: [
            RoomNode(
              name: 'a',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 KEYA',
            ),
            RoomNode(
              name: 'b',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 KEYB',
            ),
          ],
        ),
      );
      browserWorkspace.syncRoom();
      expect(proxy.updatedNodes, hasLength(2));
      expect(proxy.updatedNodes.last.map((n) => n.name), ['a', 'b']);

      // Open a browser tab and disconnect -> proxy stops and tabs close.
      browserWorkspace.newTab(url: 'http://a.tunn:3000');
      expect(browserWorkspace.tabCount, 1);

      await roomController.disconnect();
      browserWorkspace.syncRoom();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.isRunning, isFalse);
      expect(proxy.stopCalls, 1);
      expect(browserWorkspace.tabCount, 0);
    },
  );

  test(
    'stopSocksProxy resets state so ensureProxy restarts cleanly',
    () async {
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'r1',
            self: 'me',
            nodes: [
              RoomNode(
                name: 'a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 KEYA',
              ),
            ],
          ),
        ),
      );
      addTearDown(roomController.dispose);
      await roomController.init();

      final proxy = _FakeSocksProxy();
      final browserWorkspace = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: proxy,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(browserWorkspace.dispose);

      await browserWorkspace.ensureProxy();
      expect(browserWorkspace.status, BrowserProxyStatus.ready);
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41001');
      expect(proxy.startCalls, 1);

      // Simulates Lock -> AppShell.dispose() calling stopSocksProxy().
      browserWorkspace.stopSocksProxy();
      expect(proxy.isRunning, isFalse);
      expect(browserWorkspace.status, BrowserProxyStatus.idle);
      expect(browserWorkspace.endpoint, isNull);

      // Unlock -> reopening Browser calls ensureProxy() and restarts the listener.
      await browserWorkspace.ensureProxy();
      expect(proxy.isRunning, isTrue);
      expect(proxy.startCalls, 2);
      expect(browserWorkspace.status, BrowserProxyStatus.ready);
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41002');
    },
  );

  test(
    'ensureProxy pushes effective rewrite hosts and exit route exactly once (no duplicate push)',
    () async {
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
      );
      addTearDown(roomController.dispose);
      await roomController.init();

      final proxy = _FakeSocksProxy();
      final browserWorkspace = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: proxy,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(browserWorkspace.dispose);

      browserWorkspace.registerDefaultRewriteOrigin('http://a.tunn:5173');
      browserWorkspace.setExitRoute('bypass:86');
      expect(proxy.rewriteHostUpdates, isEmpty);
      expect(proxy.exitRouteUpdates, isEmpty);

      await browserWorkspace.ensureProxy();
      expect(proxy.rewriteHostUpdates, [
        ['a.tunn:5173'],
      ]);
      expect(proxy.exitRouteUpdates, ['bypass:86']);
    },
  );

  test('buildVpnStartConfig includes effectiveRewriteHostOrigins', () async {
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: const RoomInfo(
          room: 'r1',
          self: 'me',
          nodes: [
            RoomNode(
              name: 'tokyo',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 KEY',
            ),
          ],
        ),
      ),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final browserWorkspace = BrowserWorkspaceController(
      roomController: roomController,
      createDriver: FakeBrowserWebViewDriver.new,
    );
    addTearDown(browserWorkspace.dispose);

    browserWorkspace.setRewriteHostForOrigin('laptop.tunn:22879', true);
    browserWorkspace.registerDefaultRewriteOrigin('http://mac.tunn:5173/app');

    final config = browserWorkspace.buildVpnStartConfig('tokyo');
    expect(config, isNotNull);
    expect(config!.rewriteHosts, ['laptop.tunn:22879', 'mac.tunn:5173']);
  });

  test(
    'teardownRoom stops both SOCKS proxy and System VPN idempotently in one call',
    () async {
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'r1',
            self: 'me',
            nodes: [
              RoomNode(
                name: 'tokyo',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 KEY',
              ),
            ],
          ),
        ),
      );
      addTearDown(roomController.dispose);
      await roomController.init();

      final proxy = _FakeSocksProxy();
      final vpn = _FakeVpnService(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.connected,
          profileInstalled: true,
          exitNodeName: 'tokyo',
          exitStatus: 'direct-wan',
        ),
      );
      addTearDown(vpn.close);

      final browserWorkspace = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: proxy,
        systemVpn: vpn,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(browserWorkspace.dispose);
      await Future<void>.delayed(Duration.zero);

      await browserWorkspace.ensureProxy();
      browserWorkspace.newTab(url: 'http://tokyo.tunn:3000');
      expect(proxy.isRunning, isTrue);
      expect(browserWorkspace.isSystemVpnActive, isTrue);

      // Calling teardownRoom twice (e.g. _teardownRoomWorkspace followed by
      // needsSetup room change) stops both proxy and VPN exactly once.
      browserWorkspace.teardownRoom();
      browserWorkspace.teardownRoom();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.isRunning, isFalse);
      expect(proxy.stopCalls, 1);
      expect(vpn.stopCalls, 1);
      expect(browserWorkspace.tabCount, 0);
      expect(browserWorkspace.nodes, isEmpty);
    },
  );

  test(
    'resetSocksProxyInBackground updates endpoint directly and ignores stale generation',
    () async {
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
      );
      addTearDown(roomController.dispose);
      await roomController.init();

      var gate = Completer<TunnSocksEndpoint>();
      final proxy = _FakeSocksProxy(onResetAsync: () => gate.future);
      final browserWorkspace = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: proxy,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(browserWorkspace.dispose);

      // Not running -> returns false.
      expect(
        browserWorkspace.resetSocksProxyInBackground(
          isStillCurrent: () => true,
        ),
        isFalse,
      );

      await browserWorkspace.ensureProxy();
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41001');

      // Stale generation ignores rebound endpoint.
      var stillCurrent = true;
      expect(
        browserWorkspace.resetSocksProxyInBackground(
          isStillCurrent: () => stillCurrent,
        ),
        isTrue,
      );
      stillCurrent = false;
      gate.complete(const TunnSocksEndpoint(addr: '127.0.0.1:49001'));
      await Future<void>.delayed(Duration.zero);
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41001');

      // Current generation applies rebound endpoint directly.
      gate = Completer<TunnSocksEndpoint>();
      expect(
        browserWorkspace.resetSocksProxyInBackground(
          isStillCurrent: () => true,
        ),
        isTrue,
      );
      gate.complete(const TunnSocksEndpoint(addr: '127.0.0.1:49002'));
      await Future<void>.delayed(Duration.zero);
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:49002');
    },
  );

  test(
    'syncRoom restarts running proxy on relay change and propagates new endpoint',
    () async {
      final roomController = RoomController(
        InMemoryRoomRepository(
          paired: true,
          relay: const RelayConfig(host: 'relay-a.example'),
        ),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'r1',
            self: 'me',
            nodes: [
              RoomNode(
                name: 'a',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 KEYA',
              ),
            ],
          ),
        ),
      );
      addTearDown(roomController.dispose);
      await roomController.init();

      final proxy = _FakeSocksProxy();
      final browserWorkspace = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: proxy,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(browserWorkspace.dispose);

      browserWorkspace.registerDefaultRewriteOrigin('http://a.tunn:5173');
      await browserWorkspace.ensureProxy();
      expect(proxy.startCalls, 1);
      expect(proxy.stopCalls, 0);
      expect(proxy.lastRelay, 'relay-a.example');
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41001');

      // Unchanged tuple does not restart.
      browserWorkspace.syncRoom();
      expect(proxy.startCalls, 1);
      expect(proxy.stopCalls, 0);

      // Switch relay -> stops old proxy, restarts with new relay, updates endpoints.
      final rewriteUpdatesBeforeRestart = proxy.rewriteHostUpdates.length;
      await roomController.setRelay(
        const RelayConfig(host: 'relay-b.example', port: 2222),
      );
      browserWorkspace.syncRoom();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.stopCalls, 1);
      expect(proxy.startCalls, 2);
      expect(proxy.lastRelay, 'relay-b.example:2222');
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41002');
      expect(proxy.rewriteHostUpdates.length, rewriteUpdatesBeforeRestart + 1);
      expect(proxy.rewriteHostUpdates.last, ['a.tunn:5173']);

      // Another sync with the same new tuple does not restart or resend nodes.
      final nodeUpdatesAfterRestart = proxy.updatedNodes.length;
      browserWorkspace.syncRoom();
      expect(proxy.stopCalls, 1);
      expect(proxy.startCalls, 2);
      expect(proxy.updatedNodes.length, nodeUpdatesAfterRestart);
    },
  );

  test(
    'syncRoom restarts running proxy on host-key pin adoption, clear, and override',
    () async {
      final roomController = RoomController(
        InMemoryRoomRepository(
          paired: true,
          relay: const RelayConfig(host: 'relay.example'),
        ),
        FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
      );
      addTearDown(roomController.dispose);
      await roomController.init();

      final proxy = _FakeSocksProxy();
      final browserWorkspace = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: proxy,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(browserWorkspace.dispose);

      await browserWorkspace.ensureProxy();
      expect(proxy.startCalls, 1);
      expect(proxy.lastRelayHostKey, '');

      // Adopt pin via roomController.relay.hostKey.
      await roomController.setRelay(
        const RelayConfig(host: 'relay.example', hostKey: 'ssh-ed25519 PIN1'),
      );
      browserWorkspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy.stopCalls, 1);
      expect(proxy.startCalls, 2);
      expect(proxy.lastRelayHostKey, 'ssh-ed25519 PIN1');
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41002');

      // Clear pin via roomController.clearRelayHostKey().
      await roomController.clearRelayHostKey();
      browserWorkspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy.stopCalls, 2);
      expect(proxy.startCalls, 3);
      expect(proxy.lastRelayHostKey, '');
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41003');

      // Override pin via updateNetworkConfig(relayHostKey: ...).
      browserWorkspace.updateNetworkConfig(
        relayHostKey: 'ssh-ed25519 OVERRIDE',
      );
      browserWorkspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy.stopCalls, 3);
      expect(proxy.startCalls, 4);
      expect(proxy.lastRelayHostKey, 'ssh-ed25519 OVERRIDE');
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41004');
    },
  );

  test('syncRoom restarts running proxy on identity change', () async {
    const firstIdentity = RoomIdentity(
      privateKeyPem:
          '-----BEGIN OPENSSH PRIVATE KEY-----\nKEY1\n-----END OPENSSH PRIVATE KEY-----\n',
      publicKeyOpenSsh: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFIRST first@test',
      fingerprintSha256: 'SHA256:first',
      comment: 'first@test',
    );
    const secondIdentity = RoomIdentity(
      privateKeyPem:
          '-----BEGIN OPENSSH PRIVATE KEY-----\nKEY2\n-----END OPENSSH PRIVATE KEY-----\n',
      publicKeyOpenSsh:
          'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAISECOND second@test',
      fingerprintSha256: 'SHA256:second',
      comment: 'second@test',
    );
    final roomController1 = RoomController(
      InMemoryRoomRepository(paired: true, identity: firstIdentity),
      FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
    );
    addTearDown(roomController1.dispose);
    await roomController1.init();

    final roomController2 = RoomController(
      InMemoryRoomRepository(paired: true, identity: secondIdentity),
      FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
    );
    addTearDown(roomController2.dispose);
    await roomController2.init();

    final proxy = _FakeSocksProxy();
    final browserWorkspace = BrowserWorkspaceController(
      roomController: roomController1,
      socksProxy: proxy,
      createDriver: FakeBrowserWebViewDriver.new,
    );
    addTearDown(browserWorkspace.dispose);

    await browserWorkspace.ensureProxy();
    expect(proxy.startCalls, 1);
    expect(proxy.lastKeyPem, firstIdentity.privateKeyPem);

    browserWorkspace.updateNetworkConfig(roomController: roomController2);
    browserWorkspace.syncRoom();
    await Future<void>.delayed(Duration.zero);

    expect(proxy.stopCalls, 1);
    expect(proxy.startCalls, 2);
    expect(proxy.lastKeyPem, secondIdentity.privateKeyPem);
    expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41002');
  });

  test('syncRoom handles restart failure cleanly without throwing', () async {
    final roomController = RoomController(
      InMemoryRoomRepository(
        paired: true,
        relay: const RelayConfig(host: 'relay-a.example'),
      ),
      FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final proxy = _FakeSocksProxy();
    final browserWorkspace = BrowserWorkspaceController(
      roomController: roomController,
      socksProxy: proxy,
      createDriver: FakeBrowserWebViewDriver.new,
    );
    addTearDown(browserWorkspace.dispose);

    await browserWorkspace.ensureProxy();
    expect(browserWorkspace.status, BrowserProxyStatus.ready);

    proxy.startError = const AppFailure('bridge refused restart');
    await roomController.setRelay(const RelayConfig(host: 'relay-b.example'));

    expect(browserWorkspace.syncRoom, returnsNormally);
    expect(proxy.stopCalls, 1);
    expect(proxy.startCalls, 2);
    expect(proxy.isRunning, isFalse);
    expect(browserWorkspace.status, BrowserProxyStatus.idle);
    expect(browserWorkspace.endpoint, isNull);
  });

  test(
    'syncRoom restarts already-running proxy with unknown started target and replacement proxy',
    () async {
      final roomController = RoomController(
        InMemoryRoomRepository(
          paired: true,
          relay: const RelayConfig(host: 'relay-a.example'),
        ),
        FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
      );
      addTearDown(roomController.dispose);
      await roomController.init();

      final proxy1 = _FakeSocksProxy(
        initialEndpoint: const TunnSocksEndpoint(addr: '127.0.0.1:40000'),
      );
      final browserWorkspace = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: proxy1,
        relayHostKey: 'ssh-ed25519 PIN-A',
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(browserWorkspace.dispose);

      browserWorkspace.syncRoom();
      await Future<void>.delayed(Duration.zero);

      expect(proxy1.stopCalls, 1);
      expect(proxy1.startCalls, 1);
      expect(proxy1.lastRelay, 'relay-a.example');
      expect(proxy1.lastRelayHostKey, 'ssh-ed25519 PIN-A');
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41001');

      final proxy2 = _FakeSocksProxy(
        initialEndpoint: const TunnSocksEndpoint(addr: '127.0.0.1:40001'),
      );
      browserWorkspace.updateNetworkConfig(
        socksProxy: proxy2,
        updateSocksProxy: true,
      );
      browserWorkspace.syncRoom();
      await Future<void>.delayed(Duration.zero);

      expect(proxy2.stopCalls, 1);
      expect(proxy2.startCalls, 1);
      expect(proxy2.lastRelay, 'relay-a.example');
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41001');
    },
  );

  test(
    'syncRoom re-applies active SOCKS exit node on host-key restart, clears on relay change, and clears on restart failure',
    () async {
      final roomController = RoomController(
        InMemoryRoomRepository(
          paired: true,
          relay: const RelayConfig(
            host: 'relay-a.example',
            hostKey: 'ssh-ed25519 KEY1',
          ),
        ),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'r1',
            self: 'me',
            nodes: [
              RoomNode(
                name: 'tokyo',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 TOKYO',
              ),
            ],
          ),
        ),
      );
      addTearDown(roomController.dispose);
      await roomController.init();

      final proxy = _FakeSocksProxy();
      final browserWorkspace = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: proxy,
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(browserWorkspace.dispose);

      browserWorkspace.updateNodes(roomController.room!.nodes);
      await browserWorkspace.ensureProxy();
      expect(await browserWorkspace.selectExitNode('tokyo'), isNull);
      expect(browserWorkspace.exitNodeName, 'tokyo');
      expect(browserWorkspace.exitStatus, BrowserExitStatus.directWan);
      expect(proxy.exitUpdates, ['tokyo']);

      // Same relay & identity, host-key cleared -> restarts proxy and re-applies exit.
      await roomController.clearRelayHostKey();
      browserWorkspace.syncRoom();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.stopCalls, 1);
      expect(proxy.startCalls, 2);
      expect(proxy.exitUpdates, ['tokyo', 'tokyo']);
      expect(browserWorkspace.exitNodeName, 'tokyo');
      expect(browserWorkspace.exitStatus, BrowserExitStatus.directWan);

      // Switching relay -> clears old exit without re-dialing.
      await roomController.setRelay(
        const RelayConfig(host: 'relay-b.example', port: 2222),
      );
      browserWorkspace.syncRoom();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.stopCalls, 2);
      expect(proxy.startCalls, 3);
      expect(proxy.exitUpdates, ['tokyo', 'tokyo']);
      expect(browserWorkspace.exitNodeName, isNull);
      expect(browserWorkspace.exitStatus, BrowserExitStatus.off);

      // Re-selecting 'tokyo' on new relay dials cleanly.
      expect(await browserWorkspace.selectExitNode('tokyo'), isNull);
      expect(proxy.exitUpdates, ['tokyo', 'tokyo', 'tokyo']);
      expect(browserWorkspace.exitNodeName, 'tokyo');

      // Failed restart clears exit state so re-tapping reconnects cleanly.
      proxy.startError = const AppFailure('restart failed');
      await roomController.setRelay(
        const RelayConfig(
          host: 'relay-b.example',
          port: 2222,
          hostKey: 'ssh-ed25519 KEY2',
        ),
      );
      browserWorkspace.syncRoom();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.isRunning, isFalse);
      expect(browserWorkspace.status, BrowserProxyStatus.idle);
      expect(browserWorkspace.exitNodeName, isNull);
      expect(browserWorkspace.exitStatus, BrowserExitStatus.off);

      proxy.startError = null;
      expect(await browserWorkspace.selectExitNode('tokyo'), isNull);
      expect(proxy.isRunning, isTrue);
      expect(browserWorkspace.exitNodeName, 'tokyo');
      expect(browserWorkspace.exitStatus, BrowserExitStatus.directWan);
    },
  );
}
