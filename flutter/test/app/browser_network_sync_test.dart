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
import '../support/vpn_doubles.dart';

void main() {
  Future<
    ({
      RoomController roomController,
      BrowserWorkspaceController workspace,
      FakeSocksProxy? proxy,
      FakeBrowserDriverFactory drivers,
    })
  >
  createHarness({
    List<RoomNode> nodes = const [],
    RelayConfig relay = const RelayConfig(),
    RoomIdentity? identity,
    FakeSocksProxy? proxy,
    bool withProxy = true,
    String relayHostKey = '',
    FakeSystemVpnService? vpn,
  }) async {
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true, relay: relay, identity: identity),
      FakeRoomClient(
        info: RoomInfo(room: 'r1', self: 'me', nodes: nodes),
      ),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final drivers = FakeBrowserDriverFactory();
    addTearDown(drivers.disposeAll);
    final resolvedProxy = withProxy ? (proxy ?? FakeSocksProxy()) : null;
    final workspace = BrowserWorkspaceController(
      roomController: roomController,
      socksProxy: resolvedProxy,
      relayHostKey: relayHostKey,
      systemVpn: vpn,
      createDriver: drivers.call,
    );
    addTearDown(workspace.dispose);
    return (
      roomController: roomController,
      workspace: workspace,
      proxy: resolvedProxy,
      drivers: drivers,
    );
  }

  test('ensureProxy reports unavailable when socksProxy is null', () async {
    final h = await createHarness(withProxy: false);
    await h.workspace.ensureProxy();
    expect(h.workspace.status, BrowserProxyStatus.unavailable);
    expect(h.workspace.proxyState.proxyError, contains('embedded tunn.sh'));
  });

  test(
    'starts proxy once, diffs node updates, and tears down on disconnect',
    () async {
      final h = await createHarness(
        nodes: const [
          RoomNode(
            name: 'a',
            status: NodeStatus.online,
            hostKey: 'ssh-ed25519 KEYA',
          ),
        ],
        relayHostKey: 'ssh-ed25519 RELAY',
      );
      final proxy = h.proxy!;

      await h.workspace.ensureProxy();
      final ep1 = h.workspace.endpoint;
      await h.workspace.ensureProxy();
      expect(ep1, isNotNull);
      expect(h.workspace.endpoint, ep1);
      expect(proxy.startCalls, 1);
      expect(proxy.lastRelayHostKey, 'ssh-ed25519 RELAY');
      expect(proxy.updatedNodes, hasLength(1));

      h.workspace.syncRoom();
      expect(proxy.updatedNodes, hasLength(1));

      h.roomController.applyWatchedRoom(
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
      h.workspace.syncRoom();
      expect(proxy.updatedNodes, hasLength(2));
      expect(proxy.updatedNodes.last.map((n) => n.name), ['a', 'b']);

      h.workspace.newTab(url: 'http://a.tunn:3000');
      await h.roomController.disconnect();
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);

      expect(proxy.isRunning, isFalse);
      expect(proxy.stopCalls, 1);
      expect(h.workspace.tabCount, 0);
    },
  );

  test('stopSocksProxy resets state so ensureProxy restarts cleanly', () async {
    final h = await createHarness(
      nodes: const [
        RoomNode(
          name: 'a',
          status: NodeStatus.online,
          hostKey: 'ssh-ed25519 KEYA',
        ),
      ],
    );
    final proxy = h.proxy!;

    await h.workspace.ensureProxy();
    expect(h.workspace.endpoint?.addr, '127.0.0.1:41001');

    h.workspace.stopSocksProxy();
    expect(proxy.isRunning, isFalse);
    expect(h.workspace.status, BrowserProxyStatus.idle);
    expect(h.workspace.endpoint, isNull);

    await h.workspace.ensureProxy();
    expect(proxy.startCalls, 2);
    expect(h.workspace.endpoint?.addr, '127.0.0.1:41002');
  });

  test(
    'ensureProxy pushes rewrite hosts and exit route once, and buildVpnStartConfig includes rewrite origins',
    () async {
      final h = await createHarness(
        nodes: const [
          RoomNode(
            name: 'tokyo',
            status: NodeStatus.online,
            hostKey: 'ssh-ed25519 KEY',
          ),
        ],
      );
      final proxy = h.proxy!;

      h.workspace.setRewriteHostForOrigin('laptop.tunn:22879', true);
      h.workspace.registerDefaultRewriteOrigin('http://a.tunn:5173/app');
      h.workspace.setExitRoute('bypass:86');
      expect(proxy.rewriteHostUpdates, isEmpty);
      expect(proxy.exitRouteUpdates, isEmpty);

      await h.workspace.ensureProxy();
      expect(proxy.rewriteHostUpdates, [
        ['a.tunn:5173', 'laptop.tunn:22879'],
      ]);
      expect(proxy.exitRouteUpdates, ['bypass:86']);

      final config = h.workspace.buildVpnStartConfig('tokyo');
      expect(config?.rewriteHosts, ['a.tunn:5173', 'laptop.tunn:22879']);
    },
  );

  test(
    'teardownRoom stops both SOCKS proxy and System VPN idempotently in one call',
    () async {
      final vpn = FakeSystemVpnService(
        currentState: const SystemVpnSnapshot(
          status: SystemVpnStatus.connected,
          profileInstalled: true,
          exitNodeName: 'tokyo',
          exitStatus: 'direct-wan',
        ),
      );
      addTearDown(vpn.close);
      final h = await createHarness(
        nodes: const [
          RoomNode(
            name: 'tokyo',
            status: NodeStatus.online,
            hostKey: 'ssh-ed25519 KEY',
          ),
        ],
        vpn: vpn,
      );
      await Future<void>.delayed(Duration.zero);

      await h.workspace.ensureProxy();
      h.workspace.newTab(url: 'http://tokyo.tunn:3000');

      h.workspace.teardownRoom();
      h.workspace.teardownRoom();
      await Future<void>.delayed(Duration.zero);

      expect(h.proxy!.stopCalls, 1);
      expect(vpn.stopCalls, 1);
      expect(h.workspace.tabCount, 0);
      expect(h.workspace.nodes, isEmpty);
    },
  );

  test(
    'resumeSocksProxyInBackground calls resumeAsync, keeps unchanged addr, and updates tabs on rebind',
    () async {
      var gate = Completer<TunnSocksEndpoint>();
      final h = await createHarness(
        proxy: FakeSocksProxy(onResumeAsync: () => gate.future),
      );

      expect(
        h.workspace.resumeSocksProxyInBackground(isStillCurrent: () => true),
        isFalse,
      );
      await h.workspace.ensureProxy();
      h.workspace.newTab(url: 'http://a.tunn:3000');
      final driver = h.drivers.last;
      expect(h.workspace.endpoint?.addr, '127.0.0.1:41001');

      // Same address -> does not re-push updateProxy on tabs.
      expect(
        h.workspace.resumeSocksProxyInBackground(isStillCurrent: () => true),
        isTrue,
      );
      gate.complete(const TunnSocksEndpoint(addr: '127.0.0.1:41001'));
      await Future<void>.delayed(Duration.zero);
      expect(h.proxy!.resumeCalls, 1);
      expect(h.proxy!.resetCalls, 0);
      expect(h.workspace.endpoint?.addr, '127.0.0.1:41001');
      expect(driver.proxyUpdates, isEmpty);

      // Rebound address while current -> updates proxyState and open tabs.
      gate = Completer<TunnSocksEndpoint>();
      expect(
        h.workspace.resumeSocksProxyInBackground(isStillCurrent: () => true),
        isTrue,
      );
      gate.complete(const TunnSocksEndpoint(addr: '127.0.0.1:49501'));
      await Future<void>.delayed(Duration.zero);
      expect(h.proxy!.resumeCalls, 2);
      expect(h.proxy!.resetCalls, 0);
      expect(h.workspace.endpoint?.addr, '127.0.0.1:49501');
      expect(driver.proxyUpdates, [('127.0.0.1', 49501)]);

      // Stale generation -> ignored.
      gate = Completer<TunnSocksEndpoint>();
      var stillCurrent = true;
      expect(
        h.workspace.resumeSocksProxyInBackground(
          isStillCurrent: () => stillCurrent,
        ),
        isTrue,
      );
      stillCurrent = false;
      gate.complete(const TunnSocksEndpoint(addr: '127.0.0.1:49502'));
      await Future<void>.delayed(Duration.zero);
      expect(h.workspace.endpoint?.addr, '127.0.0.1:49501');
      expect(driver.proxyUpdates, [('127.0.0.1', 49501)]);
    },
  );

  test(
    'resetSocksProxyInBackground updates endpoint directly and ignores stale generation',
    () async {
      var gate = Completer<TunnSocksEndpoint>();
      final h = await createHarness(
        proxy: FakeSocksProxy(onResetAsync: () => gate.future),
      );

      expect(
        h.workspace.resetSocksProxyInBackground(isStillCurrent: () => true),
        isFalse,
      );
      await h.workspace.ensureProxy();
      expect(h.workspace.endpoint?.addr, '127.0.0.1:41001');

      var stillCurrent = true;
      expect(
        h.workspace.resetSocksProxyInBackground(
          isStillCurrent: () => stillCurrent,
        ),
        isTrue,
      );
      stillCurrent = false;
      gate.complete(const TunnSocksEndpoint(addr: '127.0.0.1:49001'));
      await Future<void>.delayed(Duration.zero);
      expect(h.workspace.endpoint?.addr, '127.0.0.1:41001');

      gate = Completer<TunnSocksEndpoint>();
      expect(
        h.workspace.resetSocksProxyInBackground(isStillCurrent: () => true),
        isTrue,
      );
      gate.complete(const TunnSocksEndpoint(addr: '127.0.0.1:49002'));
      await Future<void>.delayed(Duration.zero);
      expect(h.workspace.endpoint?.addr, '127.0.0.1:49002');
    },
  );

  test(
    'resetSocksProxyInBackground completing after stopSocksProxy or teardownRoom does not resurrect endpoint or update tabs',
    () async {
      var gate = Completer<TunnSocksEndpoint>();
      final h = await createHarness(
        proxy: FakeSocksProxy(onResetAsync: () => gate.future),
      );

      // Case 1: stopSocksProxy() while background reset is in flight.
      await h.workspace.ensureProxy();
      h.workspace.newTab(url: 'http://a.tunn:3000');
      final tab1Driver = h.drivers.last;
      expect(
        h.workspace.resetSocksProxyInBackground(isStillCurrent: () => true),
        isTrue,
      );

      h.workspace.stopSocksProxy();
      expect(h.workspace.proxyState.endpoint, isNull);
      expect(h.workspace.status, BrowserProxyStatus.idle);

      gate.complete(const TunnSocksEndpoint(addr: '127.0.0.1:49011'));
      await Future<void>.delayed(Duration.zero);
      expect(h.workspace.proxyState.endpoint, isNull);
      expect(h.workspace.endpoint, isNull);
      expect(h.workspace.status, BrowserProxyStatus.idle);
      expect(tab1Driver.proxyUpdates, isEmpty);

      // Case 2: teardownRoom() while background reset is in flight.
      gate = Completer<TunnSocksEndpoint>();
      await h.workspace.ensureProxy();
      h.workspace.newTab(url: 'http://b.tunn:3000');
      final tab2Driver = h.drivers.last;
      expect(
        h.workspace.resetSocksProxyInBackground(isStillCurrent: () => true),
        isTrue,
      );

      h.workspace.teardownRoom();
      await Future<void>.delayed(Duration.zero);
      expect(h.workspace.proxyState.endpoint, isNull);
      expect(h.workspace.status, BrowserProxyStatus.idle);

      gate.complete(const TunnSocksEndpoint(addr: '127.0.0.1:49012'));
      await Future<void>.delayed(Duration.zero);
      expect(h.workspace.proxyState.endpoint, isNull);
      expect(h.workspace.endpoint, isNull);
      expect(h.workspace.status, BrowserProxyStatus.idle);
      expect(tab2Driver.proxyUpdates, isEmpty);
    },
  );

  test(
    'resetSocksProxyInBackground completing after syncRoom restart or proxy swap does not clobber live endpoint or tabs',
    () async {
      var gate = Completer<TunnSocksEndpoint>();
      final h = await createHarness(
        relay: const RelayConfig(host: 'relay-a.example'),
        proxy: FakeSocksProxy(onResetAsync: () => gate.future),
      );

      await h.workspace.ensureProxy();
      expect(h.workspace.endpoint?.addr, '127.0.0.1:41001');
      h.workspace.newTab(url: 'http://a.tunn:3000');
      final driver = h.drivers.last;

      // Case 1: relay change triggers syncRoom() target-change restart while reset is in flight.
      expect(
        h.workspace.resetSocksProxyInBackground(isStillCurrent: () => true),
        isTrue,
      );
      await h.roomController.setRelay(
        const RelayConfig(host: 'relay-b.example', port: 2222),
      );
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(h.workspace.proxyState.endpoint?.addr, '127.0.0.1:41002');
      expect(driver.proxyUpdates, [('127.0.0.1', 41002)]);

      gate.complete(const TunnSocksEndpoint(addr: '127.0.0.1:49021'));
      await Future<void>.delayed(Duration.zero);
      expect(h.workspace.proxyState.endpoint?.addr, '127.0.0.1:41002');
      expect(h.workspace.endpoint?.addr, '127.0.0.1:41002');
      expect(driver.proxyUpdates, [('127.0.0.1', 41002)]);

      // Case 2: updateNetworkConfig(updateSocksProxy: true) swaps proxy while reset is in flight.
      gate = Completer<TunnSocksEndpoint>();
      expect(
        h.workspace.resetSocksProxyInBackground(isStillCurrent: () => true),
        isTrue,
      );
      final replacement = FakeSocksProxy(
        initialEndpoint: const TunnSocksEndpoint(addr: '127.0.0.1:42000'),
      );
      h.workspace.updateNetworkConfig(
        socksProxy: replacement,
        updateSocksProxy: true,
      );
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(h.workspace.proxyState.endpoint?.addr, '127.0.0.1:41001');
      expect(driver.proxyUpdates, [('127.0.0.1', 41002), ('127.0.0.1', 41001)]);

      gate.complete(const TunnSocksEndpoint(addr: '127.0.0.1:49022'));
      await Future<void>.delayed(Duration.zero);
      expect(h.workspace.proxyState.endpoint?.addr, '127.0.0.1:41001');
      expect(driver.proxyUpdates, [('127.0.0.1', 41002), ('127.0.0.1', 41001)]);
    },
  );

  test(
    'syncRoom restarts proxy on relay, host-key pin/clear/override, and identity changes',
    () async {
      const id1 = RoomIdentity(
        privateKeyPem:
            '-----BEGIN OPENSSH PRIVATE KEY-----\nKEY1\n-----END OPENSSH PRIVATE KEY-----\n',
        publicKeyOpenSsh: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFIRST f@test',
        fingerprintSha256: 'SHA256:first',
        comment: 'f@test',
      );
      const id2 = RoomIdentity(
        privateKeyPem:
            '-----BEGIN OPENSSH PRIVATE KEY-----\nKEY2\n-----END OPENSSH PRIVATE KEY-----\n',
        publicKeyOpenSsh: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAISECOND s@test',
        fingerprintSha256: 'SHA256:second',
        comment: 's@test',
      );
      final h = await createHarness(
        relay: const RelayConfig(host: 'relay-a.example'),
        identity: id1,
        nodes: const [
          RoomNode(
            name: 'a',
            status: NodeStatus.online,
            hostKey: 'ssh-ed25519 KEYA',
          ),
        ],
      );
      final proxy = h.proxy!;

      h.workspace.registerDefaultRewriteOrigin('http://a.tunn:5173');
      await h.workspace.ensureProxy();
      expect(proxy.lastRelay, 'relay-a.example');
      expect(proxy.lastKeyPem, id1.privateKeyPem);

      // Unchanged tuple does not restart.
      h.workspace.syncRoom();
      expect(proxy.startCalls, 1);

      // Relay change restarts and re-pushes rewrite origins.
      final rewritesBefore = proxy.rewriteHostUpdates.length;
      await h.roomController.setRelay(
        const RelayConfig(host: 'relay-b.example', port: 2222),
      );
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy.stopCalls, 1);
      expect(proxy.startCalls, 2);
      expect(proxy.lastRelay, 'relay-b.example:2222');
      expect(proxy.rewriteHostUpdates.length, rewritesBefore + 1);

      // Adopt pin, clear pin, and override pin.
      await h.roomController.setRelay(
        const RelayConfig(
          host: 'relay-b.example',
          port: 2222,
          hostKey: 'ssh-ed25519 PIN1',
        ),
      );
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy.lastRelayHostKey, 'ssh-ed25519 PIN1');

      await h.roomController.clearRelayHostKey();
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy.lastRelayHostKey, '');

      h.workspace.updateNetworkConfig(relayHostKey: 'ssh-ed25519 OVERRIDE');
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy.lastRelayHostKey, 'ssh-ed25519 OVERRIDE');

      // Identity change via new RoomController restarts with new keyPem.
      final rc2 = RoomController(
        InMemoryRoomRepository(
          paired: true,
          relay: const RelayConfig(host: 'relay-b.example', port: 2222),
          identity: id2,
        ),
        FakeRoomClient(
          info: const RoomInfo(room: 'r1', self: 'me', nodes: []),
        ),
      );
      addTearDown(rc2.dispose);
      await rc2.init();
      h.workspace.updateNetworkConfig(roomController: rc2);
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy.lastKeyPem, id2.privateKeyPem);
    },
  );

  test(
    'syncRoom restarts already-running/replacement proxy and handles restart failure cleanly',
    () async {
      final proxy1 = FakeSocksProxy(
        initialEndpoint: const TunnSocksEndpoint(addr: '127.0.0.1:40000'),
      );
      final h = await createHarness(
        relay: const RelayConfig(host: 'relay-a.example'),
        proxy: proxy1,
        relayHostKey: 'ssh-ed25519 PIN-A',
      );

      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy1.stopCalls, 1);
      expect(proxy1.startCalls, 1);
      expect(proxy1.lastRelayHostKey, 'ssh-ed25519 PIN-A');

      final proxy2 = FakeSocksProxy(
        initialEndpoint: const TunnSocksEndpoint(addr: '127.0.0.1:40001'),
      );
      h.workspace.updateNetworkConfig(
        socksProxy: proxy2,
        updateSocksProxy: true,
      );
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy2.stopCalls, 1);
      expect(proxy2.startCalls, 1);

      // Restart failure resets to idle without throwing.
      proxy2.startError = const AppFailure('bridge refused restart');
      await h.roomController.setRelay(
        const RelayConfig(host: 'relay-b.example'),
      );
      expect(h.workspace.syncRoom, returnsNormally);
      expect(proxy2.isRunning, isFalse);
      expect(h.workspace.status, BrowserProxyStatus.idle);
      expect(h.workspace.endpoint, isNull);
    },
  );

  test(
    'syncRoom re-applies active SOCKS exit node on host-key restart, clears on relay change, and clears on restart failure',
    () async {
      final h = await createHarness(
        relay: const RelayConfig(
          host: 'relay-a.example',
          hostKey: 'ssh-ed25519 KEY1',
        ),
        nodes: const [
          RoomNode(
            name: 'tokyo',
            status: NodeStatus.online,
            hostKey: 'ssh-ed25519 TOKYO',
          ),
        ],
      );
      final proxy = h.proxy!;

      h.workspace.updateNodes(h.roomController.room!.nodes);
      await h.workspace.ensureProxy();
      expect(await h.workspace.selectExitNode('tokyo'), isNull);
      expect(proxy.exitUpdates, ['tokyo']);

      await h.roomController.clearRelayHostKey();
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy.exitUpdates, ['tokyo', 'tokyo']);
      expect(h.workspace.exitNodeName, 'tokyo');

      await h.roomController.setRelay(
        const RelayConfig(host: 'relay-b.example', port: 2222),
      );
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(proxy.exitUpdates, ['tokyo', 'tokyo']);
      expect(h.workspace.exitNodeName, isNull);
      expect(h.workspace.exitStatus, BrowserExitStatus.off);

      expect(await h.workspace.selectExitNode('tokyo'), isNull);
      expect(proxy.exitUpdates, ['tokyo', 'tokyo', 'tokyo']);

      proxy.startError = const AppFailure('restart failed');
      await h.roomController.setRelay(
        const RelayConfig(
          host: 'relay-b.example',
          port: 2222,
          hostKey: 'ssh-ed25519 KEY2',
        ),
      );
      h.workspace.syncRoom();
      await Future<void>.delayed(Duration.zero);
      expect(h.workspace.exitNodeName, isNull);
      expect(h.workspace.exitStatus, BrowserExitStatus.off);

      proxy.startError = null;
      expect(await h.workspace.selectExitNode('tokyo'), isNull);
      expect(h.workspace.exitNodeName, 'tokyo');
    },
  );
}
