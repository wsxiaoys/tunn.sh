import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/exit_network_reconciler.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import '../../support/core_doubles.dart';
import 'browser_test_support.dart';

class _TestVpnService implements SystemVpnService {
  SystemVpnSnapshot currentState = SystemVpnSnapshot.disconnected;
  SystemVpnInstallResult installResult = SystemVpnInstallResult.installed;
  Object? getStateError;
  Object? installError;
  Object? startError;
  Object? setExitError;
  Completer<SystemVpnSnapshot>? pendingGetState;
  Completer<SystemVpnSnapshot>? pendingStart;
  Completer<SystemVpnSnapshot>? pendingSetExit;
  Completer<void>? pendingSetRoutePolicy;
  Completer<void>? pendingStop;

  int installCalls = 0;
  final List<SystemVpnStartConfig> startCalls = <SystemVpnStartConfig>[];
  int stopCalls = 0;
  final List<String> setExitCalls = <String>[];
  final List<String> setRoutePolicyCalls = <String>[];
  final List<List<String>> setRewriteHostsCalls = <List<String>>[];

  final StreamController<SystemVpnSnapshot> _controller =
      StreamController<SystemVpnSnapshot>.broadcast();

  void emit(SystemVpnSnapshot snapshot) {
    currentState = snapshot;
    _controller.add(snapshot);
  }

  Future<void> close() => _controller.close();

  @override
  Future<SystemVpnSnapshot> getState() async {
    final err = getStateError;
    if (err != null) {
      throw err;
    }
    final pending = pendingGetState;
    if (pending != null) {
      currentState = await pending.future;
    }
    return currentState;
  }

  @override
  Future<SystemVpnInstallResult> installProfile() async {
    installCalls += 1;
    final err = installError;
    if (err != null) {
      throw err;
    }
    if (installResult.isAllowed) {
      currentState = SystemVpnSnapshot(
        status: currentState.status,
        profileInstalled: true,
        exitNodeName: currentState.exitNodeName,
        exitStatus: currentState.exitStatus,
      );
    }
    return installResult;
  }

  @override
  Future<SystemVpnSnapshot> start(SystemVpnStartConfig config) async {
    startCalls.add(config);
    final err = startError;
    if (err != null) {
      throw err;
    }
    final pending = pendingStart;
    if (pending != null) {
      currentState = await pending.future;
      return currentState;
    }
    final hasNode = config.exitNode.isNotEmpty;
    currentState = SystemVpnSnapshot(
      status: SystemVpnStatus.connected,
      profileInstalled: true,
      exitNodeName: hasNode ? config.exitNode : null,
      exitStatus: hasNode ? 'direct-wan' : '',
      routePolicy: config.routePolicy,
    );
    return currentState;
  }

  @override
  Future<void> stop() async {
    stopCalls += 1;
    final pending = pendingStop;
    if (pending != null) {
      await pending.future;
    }
    currentState = SystemVpnSnapshot(
      status: SystemVpnStatus.disconnected,
      profileInstalled: currentState.profileInstalled,
    );
  }

  @override
  Future<void> updateNodes(List<Map<String, String>> nodes) async {}

  @override
  Future<SystemVpnSnapshot> setExit(String nodeName) async {
    setExitCalls.add(nodeName);
    final err = setExitError;
    if (err != null) {
      throw err;
    }
    final pending = pendingSetExit;
    if (pending != null) {
      currentState = await pending.future;
      return currentState;
    }
    final hasNode = nodeName.isNotEmpty;
    currentState = SystemVpnSnapshot(
      status: SystemVpnStatus.connected,
      profileInstalled: true,
      exitNodeName: hasNode ? nodeName : null,
      exitStatus: hasNode ? 'direct' : '',
    );
    return currentState;
  }

  @override
  Future<void> setRoutePolicy(String policy) async {
    setRoutePolicyCalls.add(policy);
    final pending = pendingSetRoutePolicy;
    if (pending != null) {
      await pending.future;
    }
  }

  @override
  Future<void> setRewriteHosts(List<String> origins) async {
    setRewriteHostsCalls.add(List<String>.of(origins));
  }

  @override
  Future<String?> configureTunnelDebugLog({required bool enabled}) async =>
      null;

  @override
  Future<void> clearTunnelDebugLog() async {}

  @override
  Stream<SystemVpnSnapshot> get stateStream => _controller.stream;
}

void main() {
  group('NetworkIntent & NetworkObserved models', () {
    test('NetworkIntent copyWith supports explicit nulling and equality', () {
      const base = NetworkIntent(
        vpnEnabled: true,
        exitNode: 'tokyo-vps',
        exitRoute: 'bypass:86',
        selectedExitHostKey: 'ssh-ed25519 AAAA',
      );
      expect(base.copyWith(), base);
      expect(base.copyWith().hashCode, base.hashCode);

      final cleared = base.copyWith(
        exitNode: null,
        selectedExitHostKey: null,
      );
      expect(cleared.vpnEnabled, isTrue);
      expect(cleared.exitNode, isNull);
      expect(cleared.selectedExitHostKey, isNull);
      expect(cleared.exitRoute, 'bypass:86');
      expect(cleared, isNot(base));
    });

    test('NetworkObserved copyWith supports explicit nulling and helpers', () {
      const base = NetworkObserved(
        vpnHydrated: true,
        vpnProfileInstalled: true,
        vpnStatus: SystemVpnStatus.connected,
        vpnActiveExit: 'tokyo-vps',
        vpnExitStatus: BrowserExitStatus.directWan,
        vpnLastError: 'boom',
        socksActiveExit: 'frankfurt-01',
        socksExitStatus: BrowserExitStatus.direct,
      );
      expect(base.isVpnRunning, isTrue);
      expect(base.isVpnConnected, isTrue);
      expect(base.copyWith(), base);

      final cleared = base.copyWith(
        vpnStatus: SystemVpnStatus.connecting,
        vpnActiveExit: null,
        vpnLastError: null,
        socksActiveExit: null,
      );
      expect(cleared.isVpnRunning, isTrue);
      expect(cleared.isVpnConnected, isFalse);
      expect(cleared.vpnActiveExit, isNull);
      expect(cleared.vpnLastError, isNull);
      expect(cleared.socksActiveExit, isNull);
    });
  });

  group('planNextNetworkAction (pure state-transition table)', () {
    test('VPN enabled: installs profile before starting tunnel', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(vpnEnabled: true, exitNode: 'tokyo-vps'),
        observed: const NetworkObserved(),
        hasSystemVpn: true,
        hasSocksProxy: true,
        isSocksRunning: true,
      );
      expect(action, const InstallVpnProfileAction());
    });

    test('VPN enabled: starts Direct VPN when profile installed and stopped', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(vpnEnabled: true),
        observed: const NetworkObserved(vpnProfileInstalled: true),
        hasSystemVpn: true,
        hasSocksProxy: true,
        isSocksRunning: true,
      );
      expect(
        action,
        const StartSystemVpnAction(exitNode: '', clearSocksExit: true),
      );
    });

    test('VPN enabled: starts Exit VPN without clearing SOCKS when SOCKS not running', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(vpnEnabled: true, exitNode: 'tokyo-vps'),
        observed: const NetworkObserved(vpnProfileInstalled: true),
        hasSystemVpn: true,
        hasSocksProxy: true,
        isSocksRunning: false,
      );
      expect(
        action,
        const StartSystemVpnAction(exitNode: 'tokyo-vps', clearSocksExit: false),
      );
    });

    test('VPN enabled & running: switches exit node before route policy or rewrite hosts', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(
          vpnEnabled: true,
          exitNode: 'frankfurt-01',
          exitRoute: 'only:86',
        ),
        observed: const NetworkObserved(
          vpnProfileInstalled: true,
          vpnStatus: SystemVpnStatus.connected,
          vpnActiveExit: 'tokyo-vps',
        ),
        hasSystemVpn: true,
        hasSocksProxy: false,
        isSocksRunning: false,
      );
      expect(action, const SetVpnExitAction('frankfurt-01'));
    });

    test('VPN enabled & running: clears exit to Direct when intent.exitNode is null', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(vpnEnabled: true),
        observed: const NetworkObserved(
          vpnProfileInstalled: true,
          vpnStatus: SystemVpnStatus.connected,
          vpnActiveExit: 'tokyo-vps',
          rewriteHostsSyncedForVpn: true,
        ),
        hasSystemVpn: true,
        hasSocksProxy: false,
        isSocksRunning: false,
      );
      expect(action, const SetVpnExitAction(''));
    });

    test('VPN enabled & running: treats exit node comparison case-insensitively', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(vpnEnabled: true, exitNode: 'Tokyo-VPS'),
        observed: const NetworkObserved(
          vpnProfileInstalled: true,
          vpnStatus: SystemVpnStatus.connected,
          vpnActiveExit: 'tokyo-vps',
          rewriteHostsSyncedForVpn: true,
        ),
        hasSystemVpn: true,
        hasSocksProxy: false,
        isSocksRunning: false,
      );
      expect(action, const NetworkNoopAction());
    });

    test('VPN enabled & running: pushes route policy before rewrite hosts', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(
          vpnEnabled: true,
          exitNode: 'tokyo-vps',
          exitRoute: 'bypass:86',
        ),
        observed: const NetworkObserved(
          vpnProfileInstalled: true,
          vpnStatus: SystemVpnStatus.connected,
          vpnActiveExit: 'tokyo-vps',
        ),
        hasSystemVpn: true,
        hasSocksProxy: false,
        isSocksRunning: false,
      );
      expect(action, const SetVpnRoutePolicyAction('bypass:86'));
    });

    test('VPN enabled & connected: syncs rewrite hosts when unsynced', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(vpnEnabled: true),
        observed: const NetworkObserved(
          vpnProfileInstalled: true,
          vpnStatus: SystemVpnStatus.connected,
        ),
        hasSystemVpn: true,
        hasSocksProxy: false,
        isSocksRunning: false,
      );
      expect(action, const SyncVpnRewriteHostsAction());
    });

    test('VPN enabled & connecting: waits for connected before syncing rewrite hosts', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(vpnEnabled: true),
        observed: const NetworkObserved(
          vpnProfileInstalled: true,
          vpnStatus: SystemVpnStatus.connecting,
        ),
        hasSystemVpn: true,
        hasSocksProxy: false,
        isSocksRunning: false,
      );
      expect(action, const NetworkNoopAction());
    });

    test('VPN disabled while tunnel running: stops VPN before touching SOCKS', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(exitNode: 'tokyo-vps'),
        observed: const NetworkObserved(
          vpnProfileInstalled: true,
          vpnStatus: SystemVpnStatus.connected,
          vpnActiveExit: 'tokyo-vps',
        ),
        hasSystemVpn: true,
        hasSocksProxy: true,
        isSocksRunning: false,
      );
      expect(action, const StopSystemVpnAction());
    });

    test('VPN disabled & stopped: ensures SOCKS proxy on demand when exit wanted', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(exitNode: 'tokyo-vps'),
        observed: NetworkObserved.initial,
        hasSystemVpn: true,
        hasSocksProxy: true,
        isSocksRunning: false,
      );
      expect(action, const EnsureSocksProxyAction());
    });

    test('VPN disabled & stopped: sets SOCKS exit when running and mismatched', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(exitNode: 'tokyo-vps'),
        observed: NetworkObserved.initial,
        hasSystemVpn: false,
        hasSocksProxy: true,
        isSocksRunning: true,
      );
      expect(action, const SetSocksExitAction('tokyo-vps'));
    });

    test('VPN disabled & stopped: clears SOCKS exit when intent is Direct', () {
      final action = planNextNetworkAction(
        intent: const NetworkIntent(),
        observed: const NetworkObserved(
          socksActiveExit: 'tokyo-vps',
          socksExitStatus: BrowserExitStatus.directWan,
        ),
        hasSystemVpn: false,
        hasSocksProxy: true,
        isSocksRunning: true,
      );
      expect(action, const SetSocksExitAction(''));
    });

    test('VPN disabled & stopped: noop when converged or headless', () {
      expect(
        planNextNetworkAction(
          intent: const NetworkIntent(exitNode: 'tokyo-vps'),
          observed: const NetworkObserved(
            socksActiveExit: 'tokyo-vps',
            socksExitStatus: BrowserExitStatus.directWan,
          ),
          hasSystemVpn: true,
          hasSocksProxy: true,
          isSocksRunning: true,
        ),
        const NetworkNoopAction(),
      );
      expect(
        planNextNetworkAction(
          intent: const NetworkIntent(vpnEnabled: true, exitNode: 'tokyo-vps'),
          observed: NetworkObserved.initial,
          hasSystemVpn: false,
          hasSocksProxy: false,
          isSocksRunning: false,
        ),
        const NetworkNoopAction(),
      );
    });
  });

  group('Single-flight reconciler convergence & edge cases', () {
    test('rapid toggleVpnMode(true -> false -> true) converges to VPN ON without stale errors', () async {
      final vpn = _TestVpnService()
        ..currentState = const SystemVpnSnapshot(
          status: SystemVpnStatus.disconnected,
          profileInstalled: true,
        );
      addTearDown(vpn.close);
      final firstStart = Completer<SystemVpnSnapshot>();
      vpn.pendingStart = firstStart;

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
        buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
          relayHostKey: 'HK',
          nodes: const [],
          exitNode: exitNode,
        ),
      );
      addTearDown(workspace.dispose);
      await Future<void>.delayed(Duration.zero);

      final f1 = workspace.toggleVpnMode(true);
      await Future<void>.delayed(Duration.zero);
      expect(vpn.startCalls, hasLength(1));

      // Rapidly toggle OFF then ON while first start is still in flight.
      final f2 = workspace.toggleVpnMode(false);
      final f3 = workspace.toggleVpnMode(true);

      // Superseded futures resolve cleanly with null.
      expect(await f1, isNull);
      expect(await f2, isNull);

      firstStart.complete(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.connected,
          profileInstalled: true,
        ),
      );
      expect(await f3, isNull);
      expect(workspace.vpnModeEnabled, isTrue);
      expect(workspace.isSystemVpnActive, isTrue);
      expect(vpn.startCalls, hasLength(1));
      expect(vpn.stopCalls, 0);
    });

    test('rapid selectExitNode(a -> b -> null) in VPN mode converges cleanly to Direct', () async {
      final vpn = _TestVpnService();
      addTearDown(vpn.close);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
        buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
          relayHostKey: 'HK',
          nodes: const [],
          exitNode: exitNode,
        ),
      );
      addTearDown(workspace.dispose);
      expect(await workspace.toggleVpnMode(true), isNull);

      final firstSetExit = Completer<SystemVpnSnapshot>();
      vpn.pendingSetExit = firstSetExit;

      final f1 = workspace.selectExitNode('node-a');
      await Future<void>.delayed(Duration.zero);
      expect(vpn.setExitCalls, ['node-a']);

      // Supersede with node-b, then Direct (null) while node-a is in flight.
      final f2 = workspace.selectExitNode('node-b');
      final f3 = workspace.selectExitNode(null);

      expect(await f1, isNull);
      expect(await f2, isNull);

      // Finish first in-flight setExit; reconciler skips node-b and converges
      // straight to latest intent (Direct -> '').
      vpn.pendingSetExit = null;
      firstSetExit.complete(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.connected,
          profileInstalled: true,
          exitNodeName: 'node-a',
          exitStatus: 'direct',
        ),
      );

      expect(await f3, isNull);
      expect(vpn.setExitCalls, ['node-a', '']);
      expect(workspace.exitNodeName, isNull);
      expect(workspace.exitStatus, BrowserExitStatus.off);
      expect(workspace.isSystemVpnActive, isTrue);
    });

    test('cold-start hydration: loadPersisted before _hydrateVpnState reconciles disconnected and connected OS states', () async {
      // Subcase A: persisted true, OS reports disconnected after loadPersisted.
      final kvA = MemoryKvStore();
      final storageA = BrowserStorageRepository(kvA);
      await storageA.saveVpnModeEnabled(true);
      final getStateA = Completer<SystemVpnSnapshot>();
      final vpnA = _TestVpnService()..pendingGetState = getStateA;
      addTearDown(vpnA.close);

      final wsA = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpnA,
        storage: storageA,
      );
      addTearDown(wsA.dispose);

      await wsA.loadPersisted();
      expect(wsA.vpnModeEnabled, isTrue);

      getStateA.complete(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.disconnected,
          profileInstalled: true,
        ),
      );
      await Future<void>.delayed(Duration.zero);
      expect(wsA.vpnModeEnabled, isFalse);
      expect(await storageA.loadVpnModeEnabled(), isFalse);

      // Subcase B: persisted false, OS reports already connected after loadPersisted.
      final kvB = MemoryKvStore();
      final storageB = BrowserStorageRepository(kvB);
      await storageB.saveVpnModeEnabled(false);
      await storageB.saveRewriteHosts({'dev.tunn:3000': true});
      final getStateB = Completer<SystemVpnSnapshot>();
      final vpnB = _TestVpnService()..pendingGetState = getStateB;
      addTearDown(vpnB.close);
      final driverFactory = FakeBrowserDriverFactory();
      addTearDown(driverFactory.disposeAll);

      final wsB = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpnB,
        storage: storageB,
        createDriver: driverFactory.call,
      );
      addTearDown(wsB.dispose);

      await wsB.loadPersisted();
      await wsB.openUrl('https://example.com');
      expect(wsB.vpnModeEnabled, isFalse);

      getStateB.complete(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.connected,
          profileInstalled: true,
          exitNodeName: 'tokyo-vps',
          exitStatus: 'direct-wan',
        ),
      );
      await Future<void>.delayed(Duration.zero);
      expect(wsB.vpnModeEnabled, isTrue);
      expect(wsB.exitNodeName, 'tokyo-vps');
      expect(wsB.exitStatus, BrowserExitStatus.directWan);
      expect(driverFactory.last.proxyUpdates.last, ('', 0, '', ''));
      expect(vpnB.setRewriteHostsCalls.last, ['dev.tunn:3000']);
    });

    test('external OS VPN connected while idle adopts VPN state, clears tab proxy, and syncs rewrite hosts', () async {
      final kv = MemoryKvStore();
      final storage = BrowserStorageRepository(kv);
      final vpn = _TestVpnService();
      addTearDown(vpn.close);
      final driverFactory = FakeBrowserDriverFactory();
      addTearDown(driverFactory.disposeAll);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
        storage: storage,
        createDriver: driverFactory.call,
      );
      addTearDown(workspace.dispose);
      await Future<void>.delayed(Duration.zero);
      await workspace.ensureProxy();
      await workspace.openUrl('https://example.com');
      workspace.setRewriteHostForOrigin('app.tunn:5173', true);

      expect(workspace.vpnModeEnabled, isFalse);

      // OS starts VPN externally (e.g. from iOS Settings).
      vpn.emit(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.connected,
          profileInstalled: true,
          exitNodeName: 'tokyo-vps',
          exitStatus: 'direct',
        ),
      );
      await Future<void>.delayed(Duration.zero);

      expect(workspace.vpnModeEnabled, isTrue);
      expect(workspace.isSystemVpnActive, isTrue);
      expect(workspace.exitNodeName, 'tokyo-vps');
      expect(workspace.exitStatus, BrowserExitStatus.direct);
      expect(await storage.loadVpnModeEnabled(), isTrue);
      expect(driverFactory.last.proxyUpdates.last, ('', 0, '', ''));
      expect(vpn.setRewriteHostsCalls.last, ['app.tunn:5173']);
    });

    test('installProfile unavailable or throwing rolls back without retrying', () async {
      final vpn = _TestVpnService()
        ..installResult = SystemVpnInstallResult.unavailable;
      addTearDown(vpn.close);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
      );
      addTearDown(workspace.dispose);
      await Future<void>.delayed(Duration.zero);

      final err1 = await workspace.toggleVpnMode(true);
      expect(err1, 'System VPN is not available on this device.');
      expect(workspace.vpnModeEnabled, isFalse);
      expect(workspace.proxyState.vpnLastError, err1);
      expect(vpn.installCalls, 1);

      vpn.installError = const AppFailure('install failed', 'entitlement missing');
      final err2 = await workspace.toggleVpnMode(true);
      expect(err2, 'entitlement missing');
      expect(workspace.vpnModeEnabled, isFalse);
      expect(workspace.proxyState.vpnLastError, 'entitlement missing');
      expect(vpn.installCalls, 2);
    });

    test('missing buildVpnStartConfig rolls back intent, latches error, and restores tab proxy without retrying', () async {
      final kv = MemoryKvStore();
      final storage = BrowserStorageRepository(kv);
      final vpn = _TestVpnService()
        ..currentState = const SystemVpnSnapshot(
          status: SystemVpnStatus.disconnected,
          profileInstalled: true,
        );
      addTearDown(vpn.close);
      final driverFactory = FakeBrowserDriverFactory();
      addTearDown(driverFactory.disposeAll);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
        storage: storage,
        createDriver: driverFactory.call,
        buildVpnStartConfig: (_) => null,
      );
      addTearDown(workspace.dispose);
      await Future<void>.delayed(Duration.zero);
      await workspace.ensureProxy();
      await workspace.openUrl('https://example.com');

      final err = await workspace.toggleVpnMode(true);
      expect(err, 'Room credentials unavailable.');
      expect(workspace.vpnModeEnabled, isFalse);
      expect(workspace.vpnStatus, SystemVpnStatus.disconnected);
      expect(workspace.proxyState.vpnLastError, 'Room credentials unavailable.');
      expect(await storage.loadVpnModeEnabled(), isFalse);
      expect(vpn.startCalls, isEmpty);
      expect(driverFactory.last.proxyUpdates.last.$1, testSocksEndpoint.host);
      expect(driverFactory.last.proxyUpdates.last.$2, testSocksEndpoint.port);
    });

    test('selecting a udpBlocked node again retries dialing on SOCKS5', () async {
      final backend = FakeSocksBackend();
      var attempts = 0;
      final proxy = TunnSocksProxy(
        backend,
        setExitInvoker: (addr, node) async {
          attempts += 1;
          if (attempts == 1) {
            return '{"ok":true,"node":"$node","status":"UDP blocked"}';
          }
          return '{"ok":true,"node":"$node","status":"direct-wan"}';
        },
      );
      final endpoint = proxy.start(
        relay: 'tunn.sh',
        user: 'tunn',
        keyPem: 'KEY',
      );

      final workspace = BrowserWorkspaceController(
        startProxy: () async => endpoint,
        socksProxy: proxy,
      );
      addTearDown(workspace.dispose);
      await workspace.ensureProxy();

      expect(await workspace.selectExitNode('tokyo-vps'), isNull);
      expect(workspace.exitStatus, BrowserExitStatus.udpBlocked);

      // Re-selecting the same node while udpBlocked retries dialing.
      expect(await workspace.selectExitNode('tokyo-vps'), isNull);
      expect(attempts, 2);
      expect(workspace.exitStatus, BrowserExitStatus.directWan);
    });

    test('idle OS disconnected VPN snapshot does not wipe active SOCKS5 exit node', () async {
      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend);
      final endpoint = proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'KEY');
      final vpn = _TestVpnService();
      addTearDown(vpn.close);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => endpoint,
        socksProxy: proxy,
        systemVpn: vpn,
      );
      addTearDown(workspace.dispose);
      await Future<void>.delayed(Duration.zero);
      await workspace.ensureProxy();

      expect(await workspace.selectExitNode('tokyo-vps'), isNull);
      expect(workspace.vpnModeEnabled, isFalse);
      expect(workspace.exitNodeName, 'tokyo-vps');
      expect(workspace.exitStatus, BrowserExitStatus.directWan);

      // Spurious/idle OS VPN disconnected snapshot must NOT clear SOCKS5 exit.
      vpn.emit(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.disconnected,
          profileInstalled: true,
        ),
      );
      await Future<void>.delayed(Duration.zero);

      expect(workspace.vpnModeEnabled, isFalse);
      expect(workspace.exitNodeName, 'tokyo-vps');
      expect(workspace.exitStatus, BrowserExitStatus.directWan);
    });

    test('vpn.start returning a non-active snapshot rolls back without retrying', () async {
      final kv = MemoryKvStore();
      final storage = BrowserStorageRepository(kv);
      final vpn = _TestVpnService()
        ..currentState = const SystemVpnSnapshot(
          status: SystemVpnStatus.disconnected,
          profileInstalled: true,
        );
      final startCompleter = Completer<SystemVpnSnapshot>();
      vpn.pendingStart = startCompleter;
      addTearDown(vpn.close);
      final driverFactory = FakeBrowserDriverFactory();
      addTearDown(driverFactory.disposeAll);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
        storage: storage,
        createDriver: driverFactory.call,
        buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
          relayHostKey: 'HK',
          nodes: const [],
          exitNode: exitNode,
        ),
      );
      addTearDown(workspace.dispose);
      await Future<void>.delayed(Duration.zero);
      await workspace.ensureProxy();
      await workspace.openUrl('https://example.com');

      final startFuture = workspace.toggleVpnMode(true);
      await Future<void>.delayed(Duration.zero);
      startCompleter.complete(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.disconnected,
          profileInstalled: true,
          lastError: 'tunnel crashed on launch',
        ),
      );

      final err = await startFuture;
      expect(err, 'tunnel crashed on launch');
      expect(vpn.startCalls, hasLength(1));
      expect(workspace.vpnModeEnabled, isFalse);
      expect(workspace.vpnStatus, SystemVpnStatus.disconnected);
      expect(workspace.proxyState.vpnLastError, 'tunnel crashed on launch');
      expect(await storage.loadVpnModeEnabled(), isFalse);
      expect(driverFactory.last.proxyUpdates.last.$1, testSocksEndpoint.host);
    });

    test('slow startup getState does not clobber completed user action, and throwing getState still hydrates', () async {
      // Case A: slow getState resolves AFTER user already enabled VPN.
      final getStateCompleter = Completer<SystemVpnSnapshot>();
      final vpnA = _TestVpnService()..pendingGetState = getStateCompleter;
      addTearDown(vpnA.close);

      final wsA = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpnA,
        buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
          relayHostKey: 'HK',
          nodes: const [],
          exitNode: exitNode,
        ),
      );
      addTearDown(wsA.dispose);

      expect(await wsA.toggleVpnMode(true), isNull);
      expect(wsA.vpnModeEnabled, isTrue);
      expect(wsA.isSystemVpnActive, isTrue);

      // Now stale cold-start getState returns disconnected -> must NOT clobber!
      getStateCompleter.complete(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.disconnected,
          profileInstalled: true,
        ),
      );
      await Future<void>.delayed(Duration.zero);

      expect(wsA.proxyState.observed.vpnHydrated, isTrue);
      expect(wsA.vpnModeEnabled, isTrue);
      expect(wsA.isSystemVpnActive, isTrue);

      // Case B: getState throws -> marks vpnHydrated without throwing.
      final vpnB = _TestVpnService()
        ..getStateError = StateError('bridge unavailable');
      addTearDown(vpnB.close);

      final wsB = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpnB,
      );
      addTearDown(wsB.dispose);
      await Future<void>.delayed(Duration.zero);

      expect(wsB.proxyState.observed.vpnHydrated, isTrue);
      expect(wsB.vpnModeEnabled, isFalse);
    });

    test('OS disconnect during in-flight vpn.setExit reflects disconnect instead of restarting VPN', () async {
      final vpn = _TestVpnService();
      addTearDown(vpn.close);
      final driverFactory = FakeBrowserDriverFactory();
      addTearDown(driverFactory.disposeAll);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
        createDriver: driverFactory.call,
        buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
          relayHostKey: 'HK',
          nodes: const [],
          exitNode: exitNode,
        ),
      );
      addTearDown(workspace.dispose);
      await workspace.ensureProxy();
      await workspace.openUrl('https://example.com');
      expect(await workspace.toggleVpnMode(true), isNull);
      expect(vpn.startCalls, hasLength(1));

      final setExitCompleter = Completer<SystemVpnSnapshot>();
      vpn.pendingSetExit = setExitCompleter;
      final selectFuture = workspace.selectExitNode('tokyo-vps');
      await Future<void>.delayed(Duration.zero);

      // OS VPN disconnects while setExit is in flight, then setExit throws.
      vpn.emit(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.disconnected,
          profileInstalled: true,
        ),
      );
      await Future<void>.delayed(Duration.zero);
      setExitCompleter.completeError(const AppFailure('tunnel stopped'));

      final err = await selectFuture;
      expect(err, 'tunnel stopped');
      // Must NOT have restarted a fresh VPN tunnel.
      expect(vpn.startCalls, hasLength(1));
      expect(workspace.vpnModeEnabled, isFalse);
      expect(workspace.exitNodeName, isNull);
      expect(workspace.isSystemVpnActive, isFalse);
      expect(driverFactory.last.proxyUpdates.last.$1, testSocksEndpoint.host);
    });

    test('vpn.setExit("") failure restores previous exit node with no retry loop', () async {
      final vpn = _TestVpnService();
      addTearDown(vpn.close);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
        buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
          relayHostKey: 'HK',
          nodes: const [],
          exitNode: exitNode,
        ),
      );
      addTearDown(workspace.dispose);
      expect(await workspace.toggleVpnMode(true), isNull);
      expect(await workspace.selectExitNode('tokyo-vps'), isNull);

      vpn.setExitError = const AppFailure('clear failed', 'ipc_error');
      final err = await workspace.selectExitNode(null);
      expect(err, 'ipc_error');
      expect(vpn.setExitCalls, ['tokyo-vps', '']);
      expect(workspace.exitNodeName, 'tokyo-vps');
      expect(workspace.exitStatus, BrowserExitStatus.direct);
      expect(workspace.vpnModeEnabled, isTrue);
    });

    test('dispose while vpn.start, vpn.setExit, or socks.setExitAsync is in flight resolves waiters cleanly', () async {
      // 1. vpn.setExit in flight
      final vpn = _TestVpnService();
      addTearDown(vpn.close);
      final wsVpn = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
        buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
          relayHostKey: 'HK',
          nodes: const [],
          exitNode: exitNode,
        ),
      );
      expect(await wsVpn.toggleVpnMode(true), isNull);

      final setExitCompleter = Completer<SystemVpnSnapshot>();
      vpn.pendingSetExit = setExitCompleter;
      final setExitFuture = wsVpn.selectExitNode('tokyo-vps');
      await Future<void>.delayed(Duration.zero);

      wsVpn.dispose();
      expect(await setExitFuture, isNull);
      setExitCompleter.complete(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.connected,
          profileInstalled: true,
          exitNodeName: 'tokyo-vps',
          exitStatus: 'direct',
        ),
      );

      // 2. socks.setExitAsync in flight
      final backend = FakeSocksBackend();
      final socksCompleter = Completer<String>();
      final proxy = TunnSocksProxy(
        backend,
        setExitInvoker: (_, _) => socksCompleter.future,
      );
      final endpoint = proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'K');
      final wsSocks = BrowserWorkspaceController(
        startProxy: () async => endpoint,
        socksProxy: proxy,
      );
      await wsSocks.ensureProxy();

      final socksFuture = wsSocks.selectExitNode('tokyo-vps');
      await Future<void>.delayed(Duration.zero);
      wsSocks.dispose();
      expect(await socksFuture, isNull);
      socksCompleter.complete('{"error":"late error after dispose"}');
      await Future<void>.delayed(Duration.zero);
    });

    test('onNodesUpdated evicts active exit node on removal or hostKey rotation (idle and during reconcile)', () async {
      final vpn = _TestVpnService();
      addTearDown(vpn.close);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
        buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
          relayHostKey: 'HK',
          nodes: const [],
          exitNode: exitNode,
        ),
      );
      addTearDown(workspace.dispose);
      workspace.updateNodes(const [
        RoomNode(
          name: 'tokyo-vps',
          status: NodeStatus.online,
          relay: true,
          hostKey: 'ssh-ed25519 KEY1',
        ),
      ]);
      expect(await workspace.toggleVpnMode(true), isNull);

      // Evict during an in-flight setExit reconcile.
      final setExitCompleter = Completer<SystemVpnSnapshot>();
      vpn.pendingSetExit = setExitCompleter;
      final selectFuture = workspace.selectExitNode('tokyo-vps');
      await Future<void>.delayed(Duration.zero);

      // Rotate hostKey while setExit is still in flight.
      workspace.updateNodes(const [
        RoomNode(
          name: 'tokyo-vps',
          status: NodeStatus.online,
          relay: true,
          hostKey: 'ssh-ed25519 KEY2',
        ),
      ]);
      expect(workspace.exitNodeName, isNull);

      // Complete original setExit; reconciler clears back to Direct since intent is null.
      vpn.pendingSetExit = null;
      setExitCompleter.complete(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.connected,
          profileInstalled: true,
          exitNodeName: 'tokyo-vps',
          exitStatus: 'direct',
        ),
      );
      expect(await selectFuture, isNull);
      expect(workspace.exitNodeName, isNull);
      expect(workspace.exitStatus, BrowserExitStatus.off);
      expect(workspace.isSystemVpnActive, isTrue);

      // Re-select and remove while idle.
      expect(await workspace.selectExitNode('tokyo-vps'), isNull);
      expect(workspace.exitNodeName, 'tokyo-vps');
      workspace.updateNodes(const []);
      expect(workspace.exitNodeName, isNull);
      expect(workspace.exitStatus, BrowserExitStatus.off);
      expect(workspace.isSystemVpnActive, isTrue);
    });

    test('OS disconnect during in-flight setRoutePolicy rolls back intent instead of restarting VPN', () async {
      final kv = MemoryKvStore();
      final storage = BrowserStorageRepository(kv);
      final vpn = _TestVpnService();
      addTearDown(vpn.close);
      final driverFactory = FakeBrowserDriverFactory();
      addTearDown(driverFactory.disposeAll);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
        storage: storage,
        createDriver: driverFactory.call,
        buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
          relayHostKey: 'HK',
          nodes: const [],
          exitNode: exitNode,
        ),
      );
      addTearDown(workspace.dispose);
      await workspace.ensureProxy();
      await workspace.openUrl('https://example.com');
      expect(await workspace.toggleVpnMode(true), isNull);
      expect(vpn.startCalls, hasLength(1));

      final routeCompleter = Completer<void>();
      vpn.pendingSetRoutePolicy = routeCompleter;
      workspace.setExitRoute('bypass:86');
      await Future<void>.delayed(Duration.zero);
      expect(vpn.setRoutePolicyCalls, ['bypass:86']);

      // OS disconnects while setRoutePolicy is in flight.
      vpn.emit(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.disconnected,
          profileInstalled: true,
          lastError: 'VPN preempted',
        ),
      );
      await Future<void>.delayed(Duration.zero);
      routeCompleter.complete();
      await Future<void>.delayed(Duration.zero);

      // Must NOT restart VPN; rolls back intent, preserves error, restores tabs.
      expect(vpn.startCalls, hasLength(1));
      expect(workspace.vpnModeEnabled, isFalse);
      expect(workspace.isSystemVpnActive, isFalse);
      expect(workspace.proxyState.vpnLastError, 'VPN preempted');
      expect(await storage.loadVpnModeEnabled(), isFalse);
      expect(driverFactory.last.proxyUpdates.last.$1, testSocksEndpoint.host);
    });

    test('toggleVpnMode(false) superseding a failing vpn.start still restores SOCKS proxy on tabs', () async {
      final vpn = _TestVpnService()
        ..currentState = const SystemVpnSnapshot(
          status: SystemVpnStatus.disconnected,
          profileInstalled: true,
        );
      final startCompleter = Completer<SystemVpnSnapshot>();
      vpn.pendingStart = startCompleter;
      addTearDown(vpn.close);
      final driverFactory = FakeBrowserDriverFactory();
      addTearDown(driverFactory.disposeAll);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
        createDriver: driverFactory.call,
        buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
          relayHostKey: 'HK',
          nodes: const [],
          exitNode: exitNode,
        ),
      );
      addTearDown(workspace.dispose);
      await Future<void>.delayed(Duration.zero);
      await workspace.ensureProxy();
      await workspace.openUrl('https://example.com');

      // Start VPN (clears tab proxy and awaits startCompleter).
      final startFuture = workspace.toggleVpnMode(true);
      await Future<void>.delayed(Duration.zero);
      expect(driverFactory.last.proxyUpdates.last, ('', 0, '', ''));

      // User toggles VPN OFF while vpn.start is still in flight.
      final stopFuture = workspace.toggleVpnMode(false);
      expect(await startFuture, isNull);

      // Now vpn.start fails -> tab proxy MUST still be restored!
      startCompleter.completeError(const AppFailure('start failed'));
      expect(await stopFuture, isNull);
      expect(workspace.vpnModeEnabled, isFalse);
      expect(driverFactory.last.proxyUpdates.last.$1, testSocksEndpoint.host);
      expect(driverFactory.last.proxyUpdates.last.$2, testSocksEndpoint.port);
    });
  });
}
