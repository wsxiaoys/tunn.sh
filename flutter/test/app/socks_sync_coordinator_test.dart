import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/socks_sync_coordinator.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../features/browser/browser_test_support.dart';
import '../support/room_doubles.dart';

class _FakeSocksProxy implements BrowserSocksProxy {
  _FakeSocksProxy({TunnSocksEndpoint? initialEndpoint})
      : _endpoint = initialEndpoint;

  TunnSocksEndpoint? _endpoint;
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
    const rebound = TunnSocksEndpoint(addr: '127.0.0.1:49999');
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

  test('sync restarts running proxy on relay change and propagates new endpoint', () async {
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
    await browserWorkspace.ensureProxy();
    expect(proxy.startCalls, 1);
    expect(proxy.stopCalls, 0);
    expect(proxy.lastRelay, 'relay-a.example');
    expect(coordinator.endpointListenable.value?.addr, '127.0.0.1:41001');
    expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41001');

    // Unchanged tuple does not restart.
    coordinator.sync();
    expect(proxy.startCalls, 1);
    expect(proxy.stopCalls, 0);

    // Switch relay -> stops old proxy, restarts with new relay, updates endpoints.
    final rewriteUpdatesBeforeRestart = proxy.rewriteHostUpdates.length;
    await roomController.setRelay(
      const RelayConfig(host: 'relay-b.example', port: 2222),
    );
    coordinator.sync();
    await Future<void>.delayed(Duration.zero);

    expect(proxy.stopCalls, 1);
    expect(proxy.startCalls, 2);
    expect(proxy.lastRelay, 'relay-b.example:2222');
    expect(coordinator.endpointListenable.value?.addr, '127.0.0.1:41002');
    expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41002');
    expect(proxy.rewriteHostUpdates.length, rewriteUpdatesBeforeRestart + 1);
    expect(proxy.rewriteHostUpdates.last, ['a.tunn:5173']);

    // Another sync with the same new tuple does not restart or resend nodes.
    final nodeUpdatesAfterRestart = proxy.updatedNodes.length;
    coordinator.sync();
    expect(proxy.stopCalls, 1);
    expect(proxy.startCalls, 2);
    expect(proxy.updatedNodes.length, nodeUpdatesAfterRestart);
  });

  test('sync restarts running proxy on host-key pin adoption and clear', () async {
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
    expect(proxy.startCalls, 1);
    expect(proxy.lastRelayHostKey, '');

    // Adopt pin via roomController.relay.hostKey.
    await roomController.setRelay(
      const RelayConfig(host: 'relay.example', hostKey: 'ssh-ed25519 PIN1'),
    );
    coordinator.sync();
    await Future<void>.delayed(Duration.zero);
    expect(proxy.stopCalls, 1);
    expect(proxy.startCalls, 2);
    expect(proxy.lastRelayHostKey, 'ssh-ed25519 PIN1');
    expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41002');

    // Clear pin via roomController.clearRelayHostKey().
    await roomController.clearRelayHostKey();
    coordinator.sync();
    await Future<void>.delayed(Duration.zero);
    expect(proxy.stopCalls, 2);
    expect(proxy.startCalls, 3);
    expect(proxy.lastRelayHostKey, '');
    expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41003');

    // Override pin via coordinator.update(relayHostKey: ...).
    coordinator.update(
      roomController: roomController,
      browserWorkspace: browserWorkspace,
      socksProxy: proxy,
      relayHostKey: 'ssh-ed25519 OVERRIDE',
    );
    coordinator.sync();
    await Future<void>.delayed(Duration.zero);
    expect(proxy.stopCalls, 3);
    expect(proxy.startCalls, 4);
    expect(proxy.lastRelayHostKey, 'ssh-ed25519 OVERRIDE');
    expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41004');
  });

  test('sync restarts running proxy on identity change', () async {
    const firstIdentity = RoomIdentity(
      privateKeyPem: '-----BEGIN OPENSSH PRIVATE KEY-----\nKEY1\n-----END OPENSSH PRIVATE KEY-----\n',
      publicKeyOpenSsh: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFIRST first@test',
      fingerprintSha256: 'SHA256:first',
      comment: 'first@test',
    );
    const secondIdentity = RoomIdentity(
      privateKeyPem: '-----BEGIN OPENSSH PRIVATE KEY-----\nKEY2\n-----END OPENSSH PRIVATE KEY-----\n',
      publicKeyOpenSsh: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAISECOND second@test',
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
    late final SocksSyncCoordinator coordinator;
    final browserWorkspace = BrowserWorkspaceController(
      startProxy: () => coordinator.ensureProxy(),
      createDriver: FakeBrowserWebViewDriver.new,
    );
    addTearDown(browserWorkspace.dispose);
    coordinator = SocksSyncCoordinator(
      roomController: roomController1,
      browserWorkspace: browserWorkspace,
      socksProxy: proxy,
    );
    addTearDown(coordinator.dispose);

    await browserWorkspace.ensureProxy();
    expect(proxy.startCalls, 1);
    expect(proxy.lastKeyPem, firstIdentity.privateKeyPem);

    // Swap to a RoomController with a different identity while the proxy is
    // running -> sync() must stop and restart with the new identity.
    coordinator.update(
      roomController: roomController2,
      browserWorkspace: browserWorkspace,
      socksProxy: proxy,
    );
    coordinator.sync();
    await Future<void>.delayed(Duration.zero);

    expect(proxy.stopCalls, 1);
    expect(proxy.startCalls, 2);
    expect(proxy.lastKeyPem, secondIdentity.privateKeyPem);
    expect(coordinator.endpointListenable.value?.addr, '127.0.0.1:41002');
    expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41002');
  });

  test('sync handles restart failure cleanly without throwing', () async {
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
    expect(coordinator.endpointListenable.value?.addr, '127.0.0.1:41001');

    // Make the next start throw and switch relay.
    proxy.startError = const AppFailure('bridge refused restart');
    await roomController.setRelay(const RelayConfig(host: 'relay-b.example'));

    expect(() => coordinator.sync(), returnsNormally);
    expect(proxy.stopCalls, 1);
    expect(proxy.startCalls, 2);
    expect(proxy.isRunning, isFalse);
    expect(coordinator.endpointListenable.value, isNull);
    expect(browserWorkspace.status, BrowserProxyStatus.idle);
    expect(browserWorkspace.endpoint, isNull);
  });

  test('ensureProxy records start target so unchanged sync is a no-op and changed sync restarts', () async {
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
      relayHostKey: 'ssh-ed25519 INITIAL',
    );
    addTearDown(coordinator.dispose);

    await coordinator.ensureProxy();
    expect(proxy.startCalls, 1);
    expect(proxy.stopCalls, 0);

    // Unchanged tuple: sync must not call start or stop.
    coordinator.sync();
    expect(proxy.startCalls, 1);
    expect(proxy.stopCalls, 0);

    // Changed tuple: sync stops and restarts.
    coordinator.update(
      roomController: roomController,
      browserWorkspace: browserWorkspace,
      socksProxy: proxy,
      relayHostKey: 'ssh-ed25519 ROTATED',
    );
    coordinator.sync();
    expect(proxy.stopCalls, 1);
    expect(proxy.startCalls, 2);
    expect(proxy.startArgs, hasLength(2));
    expect(proxy.startArgs[0].relayHostKey, 'ssh-ed25519 INITIAL');
    expect(proxy.startArgs[1].relayHostKey, 'ssh-ed25519 ROTATED');
  });

  test(
    'sync restarts already-running proxy with unknown started target and continues restarting on relay change',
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

      final proxy = _FakeSocksProxy(
        initialEndpoint: const TunnSocksEndpoint(addr: '127.0.0.1:40000'),
      );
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
        relayHostKey: 'ssh-ed25519 PIN-A',
      );
      addTearDown(coordinator.dispose);

      expect(coordinator.endpointListenable.value?.addr, '127.0.0.1:40000');

      // First sync: _startedTarget is null while proxy is running -> must stop
      // and restart against the current room target.
      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.stopCalls, 1);
      expect(proxy.startCalls, 1);
      expect(proxy.lastRelay, 'relay-a.example');
      expect(proxy.lastRelayHostKey, 'ssh-ed25519 PIN-A');
      expect(coordinator.endpointListenable.value?.addr, '127.0.0.1:41001');
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41001');

      // Subsequent relay change + sync must restart again.
      await roomController.setRelay(
        const RelayConfig(host: 'relay-b.example', port: 2222),
      );
      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.stopCalls, 2);
      expect(proxy.startCalls, 2);
      expect(proxy.lastRelay, 'relay-b.example:2222');
      expect(coordinator.endpointListenable.value?.addr, '127.0.0.1:41002');
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41002');
    },
  );

  test(
    'sync restarts already-running replacement proxy passed via update()',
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

      final proxy1 = _FakeSocksProxy();
      late final SocksSyncCoordinator coordinator;
      final browserWorkspace = BrowserWorkspaceController(
        startProxy: () => coordinator.ensureProxy(),
        createDriver: FakeBrowserWebViewDriver.new,
      );
      addTearDown(browserWorkspace.dispose);
      coordinator = SocksSyncCoordinator(
        roomController: roomController,
        browserWorkspace: browserWorkspace,
        socksProxy: proxy1,
      );
      addTearDown(coordinator.dispose);

      await browserWorkspace.ensureProxy();
      expect(proxy1.startCalls, 1);
      expect(coordinator.endpointListenable.value?.addr, '127.0.0.1:41001');

      final proxy2 = _FakeSocksProxy(
        initialEndpoint: const TunnSocksEndpoint(addr: '127.0.0.1:40001'),
      );
      coordinator.update(
        roomController: roomController,
        browserWorkspace: browserWorkspace,
        socksProxy: proxy2,
      );
      expect(coordinator.endpointListenable.value?.addr, '127.0.0.1:40001');

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      expect(proxy2.stopCalls, 1);
      expect(proxy2.startCalls, 1);
      expect(proxy2.lastRelay, 'relay-a.example');
      expect(coordinator.endpointListenable.value?.addr, '127.0.0.1:41001');
      expect(browserWorkspace.endpoint?.addr, '127.0.0.1:41001');
    },
  );

  test(
    'sync re-applies active SOCKS exit node on host-key restart and clears on re-apply failure',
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

      browserWorkspace.updateNodes(roomController.room!.nodes);
      await browserWorkspace.ensureProxy();
      final selectErr = await browserWorkspace.selectExitNode('tokyo');
      expect(selectErr, isNull);
      expect(browserWorkspace.exitNodeName, 'tokyo');
      expect(browserWorkspace.exitStatus, BrowserExitStatus.directWan);
      expect(proxy.exitUpdates, ['tokyo']);

      // Same relay & identity, host-key cleared -> restarts proxy and re-applies exit.
      await roomController.clearRelayHostKey();
      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.stopCalls, 1);
      expect(proxy.startCalls, 2);
      expect(proxy.exitUpdates, ['tokyo', 'tokyo']);
      expect(browserWorkspace.exitNodeName, 'tokyo');
      expect(browserWorkspace.exitStatus, BrowserExitStatus.directWan);

      // If re-apply fails on restart, exit state clears to Off so re-tapping
      // the same node works instead of being a no-op.
      proxy.setExitError = const AppFailure('exit dial failed');
      await roomController.setRelay(
        const RelayConfig(
          host: 'relay-a.example',
          hostKey: 'ssh-ed25519 KEY2',
        ),
      );
      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.stopCalls, 2);
      expect(proxy.startCalls, 3);
      expect(proxy.exitUpdates, ['tokyo', 'tokyo', 'tokyo']);
      expect(browserWorkspace.exitNodeName, isNull);
      expect(browserWorkspace.exitStatus, BrowserExitStatus.off);

      // Re-tapping the same node now reconnects cleanly.
      proxy.setExitError = null;
      final retryErr = await browserWorkspace.selectExitNode('tokyo');
      expect(retryErr, isNull);
      expect(proxy.exitUpdates, ['tokyo', 'tokyo', 'tokyo', 'tokyo']);
      expect(browserWorkspace.exitNodeName, 'tokyo');
      expect(browserWorkspace.exitStatus, BrowserExitStatus.directWan);
    },
  );

  test(
    'sync clears active SOCKS exit node on relay change so re-tapping same node works',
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

      browserWorkspace.updateNodes(roomController.room!.nodes);
      await browserWorkspace.ensureProxy();
      await browserWorkspace.selectExitNode('tokyo');
      expect(browserWorkspace.exitNodeName, 'tokyo');
      expect(browserWorkspace.exitStatus, BrowserExitStatus.directWan);
      expect(proxy.exitUpdates, ['tokyo']);

      // Switching relay restarts the proxy and clears the old exit selection
      // without dialing the old node on the new relay.
      await roomController.setRelay(
        const RelayConfig(host: 'relay-b.example', port: 2222),
      );
      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.stopCalls, 1);
      expect(proxy.startCalls, 2);
      expect(proxy.exitUpdates, ['tokyo']);
      expect(browserWorkspace.exitNodeName, isNull);
      expect(browserWorkspace.exitStatus, BrowserExitStatus.off);

      // Re-tapping 'tokyo' on the new relay is not a no-op and dials setExitAsync.
      final retryErr = await browserWorkspace.selectExitNode('tokyo');
      expect(retryErr, isNull);
      expect(proxy.exitUpdates, ['tokyo', 'tokyo']);
      expect(browserWorkspace.exitNodeName, 'tokyo');
      expect(browserWorkspace.exitStatus, BrowserExitStatus.directWan);
    },
  );

  test(
    'sync clears active SOCKS exit node when proxy restart fails',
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

      browserWorkspace.updateNodes(roomController.room!.nodes);
      await browserWorkspace.ensureProxy();
      await browserWorkspace.selectExitNode('tokyo');
      expect(browserWorkspace.exitNodeName, 'tokyo');
      expect(browserWorkspace.exitStatus, BrowserExitStatus.directWan);

      // Fail the restart.
      proxy.startError = const AppFailure('restart failed');
      await roomController.clearRelayHostKey();
      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.isRunning, isFalse);
      expect(browserWorkspace.status, BrowserProxyStatus.idle);
      expect(browserWorkspace.exitNodeName, isNull);
      expect(browserWorkspace.exitStatus, BrowserExitStatus.off);

      // Clearing the error and re-tapping 'tokyo' restarts the proxy on demand
      // and reconnects the exit node.
      proxy.startError = null;
      final retryErr = await browserWorkspace.selectExitNode('tokyo');
      expect(retryErr, isNull);
      expect(proxy.isRunning, isTrue);
      expect(browserWorkspace.exitNodeName, 'tokyo');
      expect(browserWorkspace.exitStatus, BrowserExitStatus.directWan);
    },
  );
}
