import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import 'browser_test_support.dart';

class _FakeSystemVpnService implements SystemVpnService {
  SystemVpnSnapshot currentState = SystemVpnSnapshot.disconnected;
  SystemVpnInstallResult installResult = SystemVpnInstallResult.installed;
  final List<SystemVpnStartConfig> startCalls = <SystemVpnStartConfig>[];
  final List<String> setExitCalls = <String>[];
  final List<List<Map<String, String>>> updateNodesCalls =
      <List<Map<String, String>>>[];
  final List<String> setRoutePolicyCalls = <String>[];
  final List<List<String>> setRewriteHostsCalls = <List<String>>[];
  int installCalls = 0;
  int stopCalls = 0;
  Completer<SystemVpnSnapshot>? pendingGetState;
  Completer<SystemVpnSnapshot>? pendingStart;
  Completer<SystemVpnSnapshot>? pendingSetExit;
  Completer<void>? pendingStop;
  Object? startError;
  Object? setExitError;

  final StreamController<SystemVpnSnapshot> _controller =
      StreamController<SystemVpnSnapshot>.broadcast();

  void emit(SystemVpnSnapshot snapshot) {
    currentState = snapshot;
    _controller.add(snapshot);
  }

  Future<void> close() => _controller.close();

  @override
  Future<SystemVpnSnapshot> getState() async {
    final pending = pendingGetState;
    if (pending != null) {
      currentState = await pending.future;
    }
    return currentState;
  }

  @override
  Future<SystemVpnInstallResult> installProfile() async {
    installCalls += 1;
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
  Future<void> updateNodes(List<Map<String, String>> nodes) async {
    updateNodesCalls.add(nodes);
  }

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
  }

  @override
  Future<String?> configureTunnelDebugLog({required bool enabled}) async =>
      null;

  @override
  Future<void> clearTunnelDebugLog() async {}

  @override
  Future<void> setRewriteHosts(List<String> origins) async {
    setRewriteHostsCalls.add(List<String>.of(origins));
  }

  @override
  Stream<SystemVpnSnapshot> get stateStream => _controller.stream;
}

void main() {
  group('TunnSocksProxy.setExitAsync', () {
    test('parses status on success and throws AppFailure on error', () async {
      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend);

      // Calling before start throws AppFailure.
      await expectLater(
        proxy.setExitAsync('tokyo-vps'),
        throwsA(isA<AppFailure>()),
      );

      proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k');

      backend.setExitReply =
          '{"ok":true,"node":"tokyo-vps","status":"direct-wan"}';
      expect(await proxy.setExitAsync('tokyo-vps'), 'direct-wan');
      expect(backend.exitCalls.last, {
        'addr': backend.addr,
        'node': 'tokyo-vps',
      });

      backend.setExitReply = '{"ok":true,"node":"","status":"idle"}';
      expect(await proxy.setExitAsync(''), 'idle');

      backend.setExitReply = '{"error":"exit: UDP blocked"}';
      await expectLater(
        proxy.setExitAsync('blocked'),
        throwsA(
          isA<AppFailure>().having(
            (e) => e.cause,
            'cause',
            'exit: UDP blocked',
          ),
        ),
      );
    });

    test('uses injectable setExitInvoker when provided', () async {
      final backend = FakeSocksBackend();
      final calls = <(String, String)>[];
      final proxy = TunnSocksProxy(
        backend,
        setExitInvoker: (addr, node) async {
          calls.add((addr, node));
          return '{"ok":true,"node":"$node","status":"direct"}';
        },
      );
      proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k');

      expect(await proxy.setExitAsync('frankfurt-01'), 'direct');
      expect(calls, [(backend.addr, 'frankfurt-01')]);
      expect(backend.exitCalls, isEmpty);
    });
  });

  group('BrowserWorkspaceController exit wiring with TunnSocksProxy', () {
    test(
      'selectExitNode transitions connecting -> resolved status and rolls back to off on error',
      () async {
        final backend = FakeSocksBackend();
        final completers = <Completer<String>>[
          Completer<String>(),
          Completer<String>(),
          Completer<String>(),
        ];
        var callCount = 0;

        final proxy = TunnSocksProxy(
          backend,
          setExitInvoker: (addr, node) {
            final idx = callCount;
            callCount += 1;
            return completers[idx].future;
          },
        );
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'k',
        );

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();

        // Failing from Off rolls back to (null, off) and returns error.
        final offFailFuture = workspace.selectExitNode('bad-initial');
        expect(workspace.exitNodeName, 'bad-initial');
        expect(workspace.exitStatus, BrowserExitStatus.connecting);
        completers[0].complete('{"error":"exit: dial failed"}');
        expect(await offFailFuture, 'exit: dial failed');
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);

        // Selecting tokyo-vps: immediately enters connecting, then resolves.
        final okFuture = workspace.selectExitNode('tokyo-vps');
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.connecting);

        completers[1].complete(
          '{"ok":true,"node":"tokyo-vps","status":"direct"}',
        );
        expect(await okFuture, isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.direct);

        // Failing from an active node rolls back to (null, off) matching Go's
        // cleared state (never restoring the closed previous node).
        final activeFailFuture = workspace.selectExitNode('bad-node');
        expect(workspace.exitNodeName, 'bad-node');
        expect(workspace.exitStatus, BrowserExitStatus.connecting);

        completers[2].complete('{"error":"exit: UDP blocked"}');
        final err = await activeFailFuture;
        expect(err, 'exit: UDP blocked');
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
      },
    );

    test(
      'racing selectExitNode calls: superseded failure returns null and second failure rolls back to off',
      () async {
        final backend = FakeSocksBackend();
        final completers = <String, Completer<String>>{
          'tokyo-vps': Completer<String>(),
          'frankfurt-01': Completer<String>(),
          'sydney-01': Completer<String>(),
          'london-01': Completer<String>(),
        };
        final proxy = TunnSocksProxy(
          backend,
          setExitInvoker: (addr, node) => completers[node]!.future,
        );
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'k',
        );

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();

        // Case A: first fails after second succeeds -> superseded failure
        // returns null (no stale error toast) and keeps second node active.
        final f1 = workspace.selectExitNode('tokyo-vps');
        final f2 = workspace.selectExitNode('frankfurt-01');

        completers['frankfurt-01']!.complete(
          '{"ok":true,"node":"frankfurt-01","status":"direct-wan"}',
        );
        expect(await f2, isNull);
        expect(workspace.exitNodeName, 'frankfurt-01');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);

        completers['tokyo-vps']!.complete('{"error":"timed out"}');
        expect(await f1, isNull);
        expect(workspace.exitNodeName, 'frankfurt-01');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);

        // Case B: two racing calls where the second fails -> rolls back cleanly
        // to (null, off) and never strands UI in connecting.
        final f3 = workspace.selectExitNode('sydney-01');
        final f4 = workspace.selectExitNode('london-01');

        completers['london-01']!.complete('{"error":"exit: UDP blocked"}');
        expect(await f4, 'exit: UDP blocked');
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);

        completers['sydney-01']!.complete(
          '{"ok":true,"node":"sydney-01","status":"direct"}',
        );
        expect(await f3, isNull);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
      },
    );

    test(
      'ensureProxy called while selectExitNode is already connecting does not fire duplicate setExitAsync',
      () async {
        final backend = FakeSocksBackend();
        final completer = Completer<String>();
        var setExitCalls = 0;
        final proxy = TunnSocksProxy(
          backend,
          setExitInvoker: (addr, node) {
            setExitCalls += 1;
            return completer.future;
          },
        );
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'k',
        );

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();

        // Start dialing an exit node -> status is connecting.
        final pending = workspace.selectExitNode('tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.connecting);
        expect(setExitCalls, 1);

        // Calling ensureProxy() while selectExitNode is in flight must NOT
        // issue a second setExitAsync call.
        await workspace.ensureProxy();
        expect(setExitCalls, 1);

        completer.complete(
          '{"ok":true,"node":"tokyo-vps","status":"direct-wan"}',
        );
        expect(await pending, isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);
      },
    );

    test(
      'selectExitNode starts proxy on demand and connects immediately when proxy is not yet running',
      () async {
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);

        final workspace = BrowserWorkspaceController(
          startProxy: () async =>
              proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k'),
          socksProxy: proxy,
        );
        addTearDown(workspace.dispose);

        // Select before proxy starts -> starts proxy on demand and connects.
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(proxy.isRunning, isTrue);
        expect(backend.exitCalls, [
          {'addr': backend.addr, 'node': 'tokyo-vps'},
        ]);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);

        // Subsequent ensureProxy() does not issue a duplicate setExit call.
        await workspace.ensureProxy();
        expect(backend.exitCalls.length, 1);
      },
    );

    test(
      'selectExitNode rolls back to off and returns error if on-demand proxy start fails',
      () async {
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => throw StateError('keychain locked'),
          socksProxy: proxy,
        );
        addTearDown(workspace.dispose);

        final err = await workspace.selectExitNode('tokyo-vps');
        expect(err, contains('keychain locked'));
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
        expect(backend.exitCalls, isEmpty);
      },
    );

    test('updateNodes clears selected exit node when removed from room', () async {
      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend);
      final endpoint = proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k');

      final workspace = BrowserWorkspaceController(
        startProxy: () async => endpoint,
        socksProxy: proxy,
      );
      addTearDown(workspace.dispose);
      await workspace.ensureProxy();

      workspace.updateNodes(const [
        RoomNode(name: 'tokyo-vps', status: NodeStatus.online, relay: true),
        RoomNode(name: 'frankfurt-01', status: NodeStatus.online, relay: true),
      ]);
      expect(await workspace.selectExitNode('tokyo-vps'), isNull);
      expect(workspace.exitNodeName, 'tokyo-vps');

      // Node still present (case-insensitive) -> kept.
      workspace.updateNodes(const [
        RoomNode(name: 'TOKYO-VPS', status: NodeStatus.online, relay: true),
      ]);
      expect(workspace.exitNodeName, 'tokyo-vps');

      // Node removed -> cleared back to off.
      workspace.updateNodes(const [
        RoomNode(name: 'frankfurt-01', status: NodeStatus.online, relay: true),
      ]);
      expect(workspace.exitNodeName, isNull);
      expect(workspace.exitStatus, BrowserExitStatus.off);
    });

    test(
      'updateNodes clears selected exit node when its pinned host key rotates or empties',
      () async {
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'k',
        );

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();

        workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA1',
          ),
        ]);
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');

        // Same hostKey -> kept.
        workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA1',
          ),
        ]);
        expect(workspace.exitNodeName, 'tokyo-vps');

        // Host key rotated -> cleared.
        workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA2',
          ),
        ]);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);

        // Re-select with new key, then empty host key -> cleared.
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');
        workspace.updateNodes(const [
          RoomNode(name: 'tokyo-vps', status: NodeStatus.online, relay: true, hostKey: ''),
        ]);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
      },
    );

    test(
      'setExitRoute persists, syncs to running proxy, and hydrates on loadPersisted + ensureProxy',
      () async {
        final kv = MemoryKvStore();
        final storage = BrowserStorageRepository(kv);
        await storage.saveExitRoute('bypass:86');

        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);

        final workspace = BrowserWorkspaceController(
          startProxy: () async =>
              proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k'),
          socksProxy: proxy,
          storage: storage,
        );
        addTearDown(workspace.dispose);

        await workspace.loadPersisted();
        expect(workspace.exitRoute, 'bypass:86');
        expect(backend.exitRouteCalls, isEmpty);

        // Starting proxy pushes persisted non-empty exitRoute automatically.
        await workspace.ensureProxy();
        expect(backend.exitRouteCalls, [
          {'addr': backend.addr, 'route': 'bypass:86'},
        ]);

        // Changing route pushes immediately and persists.
        workspace.setExitRoute('only:86');
        expect(workspace.exitRoute, 'only:86');
        expect(backend.exitRouteCalls.last, {
          'addr': backend.addr,
          'route': 'only:86',
        });
        expect(await storage.loadExitRoute(), 'only:86');

        // Clearing via "all" normalizes to "" and deletes stored key.
        workspace.setExitRoute('all');
        expect(workspace.exitRoute, '');
        expect(backend.exitRouteCalls.last, {
          'addr': backend.addr,
          'route': '',
        });
        expect(await kv.read(BrowserStorageRepository.exitRouteKey), isNull);
      },
    );
  });

  group('BrowserWorkspaceController System VPN wiring', () {
    test(
      'toggleVpnMode installs profile, handles denial, switches active exit from SOCKS to VPN, and persists',
      () async {
        final kv = MemoryKvStore();
        final storage = BrowserStorageRepository(kv);
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
        );
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);
        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
          systemVpn: vpn,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: const [
              {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
            ],
            exitNode: exitNode,
            routePolicy: 'bypass:86',
          ),
          createDriver: driverFactory.call,
          storage: storage,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();
        await workspace.openUrl('https://example.com');
        workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA',
          ),
          RoomNode(
            name: 'frankfurt-01',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 BBBB',
          ),
        ]);

        // Pre-select exit node over SOCKS.
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(backend.exitCalls.length, 1);

        // User denies VPN profile install -> stays off and sets vpnPermissionDenied.
        vpn.installResult = SystemVpnInstallResult.denied;
        expect(await workspace.toggleVpnMode(true), isNull);
        expect(vpn.installCalls, 1);
        expect(workspace.vpnModeEnabled, isFalse);
        expect(workspace.proxyState.vpnPermissionDenied, isTrue);
        expect(await storage.loadVpnModeEnabled(), isFalse);

        // User allows VPN profile install -> clears SOCKS exit, clears browser
        // proxy, starts System VPN, and persists vpnModeEnabled=true.
        vpn.installResult = SystemVpnInstallResult.installed;
        expect(await workspace.toggleVpnMode(true), isNull);
        expect(vpn.installCalls, 2);
        expect(workspace.vpnModeEnabled, isTrue);
        expect(workspace.proxyState.vpnProfileInstalled, isTrue);
        expect(workspace.proxyState.vpnPermissionDenied, isFalse);
        expect(await storage.loadVpnModeEnabled(), isTrue);
        expect(backend.exitCalls.last, {'addr': backend.addr, 'node': ''});
        expect(driverFactory.last.proxyUpdates.last, ('', 0));
        expect(vpn.startCalls.length, 1);
        expect(vpn.startCalls.single.exitNode, 'tokyo-vps');
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);

        // Switching exit node while VPN is active calls vpn.setExit (NOT socks).
        final socksExitCountBefore = backend.exitCalls.length;
        expect(await workspace.selectExitNode('frankfurt-01'), isNull);
        expect(backend.exitCalls.length, socksExitCountBefore);
        expect(vpn.setExitCalls, ['frankfurt-01']);
        expect(workspace.exitNodeName, 'frankfurt-01');
        expect(workspace.exitStatus, BrowserExitStatus.direct);

        // Updating nodes & route policy forwards to running System VPN.
        workspace.updateNodes(const [
          RoomNode(
            name: 'frankfurt-01',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 BBBB',
          ),
        ]);
        expect(vpn.updateNodesCalls.length, 1);
        workspace.setExitRoute('only:86');
        expect(vpn.setRoutePolicyCalls, ['only:86']);

        // Selecting Direct (Off) clears the exit via vpn.setExit('') without
        // stopping System VPN, keeping tabs bypassing SOCKS.
        expect(await workspace.selectExitNode(null), isNull);
        expect(vpn.stopCalls, 0);
        expect(vpn.setExitCalls.last, '');
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
        expect(workspace.vpnModeEnabled, isTrue);
        expect(workspace.isSystemVpnActive, isTrue);
        expect(driverFactory.last.proxyUpdates.last, ('', 0));

        // Turning System VPN OFF stops the tunnel and restores browser SOCKS proxy.
        expect(await workspace.toggleVpnMode(false), isNull);
        expect(vpn.stopCalls, 1);
        expect(workspace.vpnModeEnabled, isFalse);
        expect(workspace.isSystemVpnActive, isFalse);
        expect(driverFactory.last.proxyUpdates.last.$1, endpoint.host);
        expect(driverFactory.last.proxyUpdates.last.$2, endpoint.port);
      },
    );

    test(
      'external VPN disconnect disables vpnModeEnabled, clears exit selection, and restores SOCKS proxy',
      () async {
        final kv = MemoryKvStore();
        final storage = BrowserStorageRepository(kv);
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
        );
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);
        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
          systemVpn: vpn,
          storage: storage,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: const [
              {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
            ],
            exitNode: exitNode,
          ),
          createDriver: driverFactory.call,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();
        await workspace.openUrl('https://example.com');

        expect(await workspace.toggleVpnMode(true), isNull);
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.vpnModeEnabled, isTrue);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(await storage.loadVpnModeEnabled(), isTrue);
        final socksCallsBeforeDisconnect = backend.exitCalls.length;

        // Simulate user turning off VPN in iOS Settings -> external disconnect.
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
        // Disables vpnModeEnabled, persists false, and never silently falls back to SOCKS exit.
        expect(workspace.vpnModeEnabled, isFalse);
        expect(workspace.vpnStatus, SystemVpnStatus.disconnected);
        expect(workspace.isSystemVpnActive, isFalse);
        expect(await storage.loadVpnModeEnabled(), isFalse);
        expect(backend.exitCalls.length, socksCallsBeforeDisconnect);
        // Restores loopback SOCKS proxy on tabs so *.tunn stays reachable.
        expect(driverFactory.last.proxyUpdates.last.$1, endpoint.host);
        expect(driverFactory.last.proxyUpdates.last.$2, endpoint.port);
      },
    );

    test(
      'toggling System VPN OFF stops VPN, restores browser proxy, and re-applies exit to SOCKS',
      () async {
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
        );
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);
        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
          systemVpn: vpn,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: const [
              {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
            ],
            exitNode: exitNode,
          ),
          createDriver: driverFactory.call,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();
        await workspace.openUrl('https://example.com');

        expect(await workspace.toggleVpnMode(true), isNull);
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        // Clearing SOCKS exit on VPN enable was best-effort with ''.
        expect(backend.exitCalls, [
          {'addr': backend.addr, 'node': ''},
        ]);

        // Turn System VPN OFF while tokyo-vps is selected.
        expect(await workspace.toggleVpnMode(false), isNull);
        expect(workspace.vpnModeEnabled, isFalse);
        expect(vpn.stopCalls, 1);
        expect(driverFactory.last.proxyUpdates.last.$1, endpoint.host);
        expect(driverFactory.last.proxyUpdates.last.$2, endpoint.port);
        expect(backend.exitCalls.last, {
          'addr': backend.addr,
          'node': 'tokyo-vps',
        });
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);
      },
    );

    test(
      'updateProxyEndpoint skips pushing SOCKS onto tabs while System VPN is active, then restores updated endpoint when VPN stops',
      () async {
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final initialEndpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
        );
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);
        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => initialEndpoint,
          socksProxy: proxy,
          systemVpn: vpn,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: const [
              {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
            ],
            exitNode: exitNode,
          ),
          createDriver: driverFactory.call,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();
        await workspace.openUrl('https://example.com');

        expect(await workspace.toggleVpnMode(true), isNull);
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.isSystemVpnActive, isTrue);
        expect(driverFactory.last.proxyUpdates.last, ('', 0));
        final updatesBeforeRebind = driverFactory.last.proxyUpdates.length;

        // Foreground resume re-binds SOCKS5 on a new port while VPN is active:
        // cached endpoint updates, but tabs MUST stay cleared (bypassing SOCKS).
        const reboundEndpoint = TunnSocksEndpoint(addr: '127.0.0.1:59999');
        await workspace.updateProxyEndpoint(reboundEndpoint);
        expect(workspace.endpoint, reboundEndpoint);
        expect(driverFactory.last.proxyUpdates.length, updatesBeforeRebind);

        // Switching to Direct (Off) keeps System VPN active, so tabs stay cleared.
        expect(await workspace.selectExitNode(null), isNull);
        expect(workspace.isSystemVpnActive, isTrue);
        expect(driverFactory.last.proxyUpdates.length, updatesBeforeRebind);

        // Once System VPN stops, tabs receive the updated rebound endpoint.
        expect(await workspace.toggleVpnMode(false), isNull);
        expect(driverFactory.last.proxyUpdates.last, ('127.0.0.1', 59999));
      },
    );

    test(
      'async disconnected snapshot with lastError populates vpnLastError and clears on reconnect or toggle off',
      () async {
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
        );
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);
        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
          systemVpn: vpn,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: const [
              {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
            ],
            exitNode: exitNode,
          ),
          createDriver: driverFactory.call,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();

        expect(await workspace.toggleVpnMode(true), isNull);
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.proxyState.vpnLastError, isNull);

        // Async failure from PacketTunnelProvider surfaces via lastError.
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
            lastError: 'tun: CreateTUNFromFile: operation not permitted',
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
        expect(
          workspace.proxyState.vpnLastError,
          'tun: CreateTUNFromFile: operation not permitted',
        );

        // Reconnect clears vpnLastError.
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
            exitStatus: 'direct-wan',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(workspace.proxyState.vpnLastError, isNull);

        // Another async error is cleared when toggling System VPN off.
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
            lastError: 'Exit dial timed out',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(workspace.proxyState.vpnLastError, 'Exit dial timed out');

        expect(await workspace.toggleVpnMode(false), isNull);
        expect(workspace.proxyState.vpnLastError, isNull);
      },
    );

    test(
      'toggling System VPN OFF starts local SOCKS5 proxy on demand when never started yet',
      () async {
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);

        final workspace = BrowserWorkspaceController(
          startProxy: () async =>
              proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k'),
          socksProxy: proxy,
          systemVpn: vpn,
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
        workspace.updateNodes(const <RoomNode>[
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            nat: 'full-cone',
            hostKey: 'ssh-ed25519 TOKYO',
          ),
        ]);

        // Enable VPN and connect to tokyo-vps without ever starting SOCKS5.
        expect(await workspace.toggleVpnMode(true), isNull);
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(proxy.isRunning, isFalse);

        // Toggling VPN OFF starts SOCKS5 on demand and syncs tokyo-vps to it.
        expect(await workspace.toggleVpnMode(false), isNull);
        expect(vpn.stopCalls, 1);
        expect(proxy.isRunning, isTrue);
        expect(backend.exitCalls, [
          {'addr': backend.addr, 'node': 'tokyo-vps'},
        ]);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);
      },
    );

    test(
      'selectExitNode awaits in-flight ensureProxy startup instead of returning Proxy unavailable',
      () async {
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final startCompleter = Completer<TunnSocksEndpoint>();

        final workspace = BrowserWorkspaceController(
          startProxy: () => startCompleter.future,
          socksProxy: proxy,
        );
        addTearDown(workspace.dispose);

        // Kick off ensureProxy() so proxyState enters `starting`.
        final ensureFuture = workspace.ensureProxy();
        expect(workspace.status, BrowserProxyStatus.starting);

        // Select an exit node while ensureProxy() is still in flight.
        final selectFuture = workspace.selectExitNode('tokyo-vps');
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.connecting);

        // Complete proxy startup: selectExitNode must await it and succeed.
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'k',
        );
        startCompleter.complete(endpoint);

        expect(await selectFuture, isNull);
        await ensureFuture;
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);
        expect(backend.exitCalls.length, 1);
      },
    );

    test(
      'toggling System VPN OFF restores SOCKS5 proxy on already-open tabs after on-demand ensureProxy',
      () async {
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);

        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async =>
              proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k'),
          socksProxy: proxy,
          systemVpn: vpn,
          createDriver: driverFactory.call,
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
        workspace.updateNodes(const <RoomNode>[
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            nat: 'full-cone',
            hostKey: 'ssh-ed25519 TOKYO',
          ),
        ]);

        // Open a tab while VPN is ON and SOCKS5 has never been started.
        expect(await workspace.toggleVpnMode(true), isNull);
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        await workspace.openUrl('https://example.com');
        expect(driverFactory.last.proxyUpdates, isEmpty);

        // Toggle VPN OFF -> starts SOCKS5 on demand AND pushes proxy to open tab.
        expect(await workspace.toggleVpnMode(false), isNull);
        expect(proxy.isRunning, isTrue);
        expect(driverFactory.last.proxyUpdates, isNotEmpty);
        expect(driverFactory.last.proxyUpdates.last.$2, greaterThan(0));
      },
    );

    test(
      'System VPN receives rewriteHosts on toggle, restart hydration, and reconnect',
      () async {
        final kv = MemoryKvStore();
        final storage = BrowserStorageRepository(kv);
        await storage.saveVpnModeEnabled(true);
        await storage.saveRewriteHosts({'laptop.tunn:22879': true});

        final vpn = _FakeSystemVpnService()
          ..currentState = const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
            exitStatus: 'direct-wan',
          );
        addTearDown(vpn.close);

        final workspace = BrowserWorkspaceController(
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:41000'),
          systemVpn: vpn,
          storage: storage,
          createDriver: FakeBrowserWebViewDriver.new,
        );
        addTearDown(workspace.dispose);

        // Wait for _hydrateVpnState() microtask, then loadPersisted().
        await Future<void>.delayed(Duration.zero);
        await workspace.loadPersisted();
        await Future<void>.delayed(Duration.zero);

        expect(vpn.setRewriteHostsCalls, isNotEmpty);
        expect(vpn.setRewriteHostsCalls.last, ['laptop.tunn:22879']);

        // Toggling another origin while VPN is active syncs immediately.
        workspace.setRewriteHostForOrigin('mac.tunn:5173', true);
        await Future<void>.delayed(Duration.zero);
        expect(vpn.setRewriteHostsCalls.last, [
          'laptop.tunn:22879',
          'mac.tunn:5173',
        ]);

        // External disconnect followed by connecting -> connected re-syncs rewriteHosts.
        final callsBeforeReconnect = vpn.setRewriteHostsCalls.length;
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
          ),
        );
        await Future<void>.delayed(Duration.zero);
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connecting,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
            exitStatus: 'direct-wan',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(vpn.setRewriteHostsCalls.length, greaterThan(callsBeforeReconnect));
        expect(vpn.setRewriteHostsCalls.last, [
          'laptop.tunn:22879',
          'mac.tunn:5173',
        ]);

        // Reasserting (connecting) -> connected also re-syncs rewriteHosts.
        final callsBeforeReassert = vpn.setRewriteHostsCalls.length;
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connecting,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
            exitStatus: 'direct-wan',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(vpn.setRewriteHostsCalls.length, greaterThan(callsBeforeReassert));
        expect(vpn.setRewriteHostsCalls.last, [
          'laptop.tunn:22879',
          'mac.tunn:5173',
        ]);
      },
    );

    test(
      'syncs rewriteHosts toggled while VPN start is in flight or connecting',
      () async {
        final store = MemoryKvStore();
        final storage = BrowserStorageRepository(store);
        await storage.saveVpnModeEnabled(true);
        final vpn = _FakeSystemVpnService();
        final startCompleter = Completer<SystemVpnSnapshot>();
        vpn.pendingStart = startCompleter;
        addTearDown(vpn.close);

        late final BrowserWorkspaceController workspace;
        workspace = BrowserWorkspaceController(
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:41000'),
          storage: storage,
          systemVpn: vpn,
          createDriver: FakeBrowserWebViewDriver.new,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'PEM',
            relayHostKey: 'HK',
            nodes: const [],
            exitNode: exitNode,
            rewriteHosts: workspace.tabState.effectiveRewriteHostOrigins,
          ),
        );
        addTearDown(workspace.dispose);

        await Future<void>.delayed(Duration.zero);
        await workspace.loadPersisted();

        // Start VPN in Direct mode (stays in flight until startCompleter resolves).
        final startFuture = workspace.toggleVpnMode(true);
        await Future<void>.delayed(Duration.zero);
        expect(vpn.startCalls, hasLength(1));
        expect(vpn.startCalls.single.rewriteHosts, isEmpty);

        // User toggles a rewrite host while VPN is still starting/connecting.
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connecting,
            profileInstalled: true,
          ),
        );
        await Future<void>.delayed(Duration.zero);
        workspace.setRewriteHostForOrigin('laptop.tunn:22879', true);

        // Complete VPN start as connected; latest rewriteHosts must be synced.
        startCompleter.complete(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
          ),
        );
        await startFuture;
        await Future<void>.delayed(Duration.zero);

        expect(vpn.setRewriteHostsCalls, isNotEmpty);
        expect(vpn.setRewriteHostsCalls.last, ['laptop.tunn:22879']);
      },
    );

    test(
      'overlapping VPN stop and start keeps transition-in-flight true until all finish so transient disconnected does not wipe exit state',
      () async {
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          systemVpn: vpn,
          createDriver: FakeBrowserWebViewDriver.new,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'PEM',
            relayHostKey: 'HK',
            nodes: const [],
            exitNode: exitNode,
          ),
        );
        addTearDown(workspace.dispose);

        await Future<void>.delayed(Duration.zero);
        expect(await workspace.toggleVpnMode(true), isNull);
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.direct);

        // Start a stop transition (holds vpn.stop in flight).
        final stopCompleter = Completer<void>();
        vpn.pendingStop = stopCompleter;
        final stopFuture = workspace.toggleVpnMode(false);
        await Future<void>.delayed(Duration.zero);
        expect(vpn.stopCalls, 1);

        // Before stop completes, user re-enables System VPN (holds vpn.start).
        final startCompleter = Completer<SystemVpnSnapshot>();
        vpn.pendingStart = startCompleter;
        final startFuture = workspace.toggleVpnMode(true);
        await Future<void>.delayed(Duration.zero);
        expect(workspace.vpnModeEnabled, isTrue);

        // First transition (stop) finishes while start is STILL in flight.
        stopCompleter.complete();
        await stopFuture;

        // A transient disconnected snapshot arrives from the earlier stop.
        // Because the start transition is still in flight, this must NOT wipe
        // vpnModeEnabled or the selected exit node.
        vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(workspace.vpnModeEnabled, isTrue);
        expect(workspace.exitNodeName, 'tokyo-vps');

        // Now complete the start transition.
        startCompleter.complete(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
            exitStatus: 'direct-wan',
          ),
        );
        expect(await startFuture, isNull);
        expect(workspace.vpnModeEnabled, isTrue);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);
      },
    );

    test(
      'disposing workspace while proxy.setExitAsync or vpn.start is in flight does not throw or mutate state',
      () async {
        final backend = FakeSocksBackend();
        final socksCompleter = Completer<String>();
        final proxy = TunnSocksProxy(
          backend,
          setExitInvoker: (_, _) => socksCompleter.future,
        );
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'k',
        );

        final socksWorkspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
        );
        await socksWorkspace.ensureProxy();

        final socksFuture = socksWorkspace.selectExitNode('tokyo-vps');
        socksWorkspace.dispose();
        socksCompleter.complete(
          '{"ok":true,"node":"tokyo-vps","status":"direct-wan"}',
        );
        expect(await socksFuture, isNull);

        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);
        final vpnStartCompleter = Completer<SystemVpnSnapshot>();
        vpn.pendingStart = vpnStartCompleter;

        final vpnWorkspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          systemVpn: vpn,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'PEM',
            relayHostKey: 'HK',
            nodes: const [],
            exitNode: exitNode,
          ),
        );
        await Future<void>.delayed(Duration.zero);

        final vpnFuture = vpnWorkspace.toggleVpnMode(true);
        await Future<void>.delayed(Duration.zero);
        vpnWorkspace.dispose();
        vpnStartCompleter.complete(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
          ),
        );
        expect(await vpnFuture, isNull);
      },
    );

    test(
      'toggling System VPN ON with no exit node starts Direct global VPN, clears tab proxy, and persists',
      () async {
        final kv = MemoryKvStore();
        final storage = BrowserStorageRepository(kv);
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
        );
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);
        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
          systemVpn: vpn,
          storage: storage,
          createDriver: driverFactory.call,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: const [
              {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
            ],
            exitNode: exitNode,
          ),
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();
        await workspace.openUrl('https://example.com');

        expect(workspace.exitNodeName, isNull);
        expect(workspace.isSystemVpnActive, isFalse);

        // Toggle System VPN ON with no exit node -> starts VPN with exitNode: ''.
        expect(await workspace.toggleVpnMode(true), isNull);
        expect(vpn.startCalls, hasLength(1));
        expect(vpn.startCalls.single.exitNode, '');
        expect(workspace.vpnModeEnabled, isTrue);
        expect(workspace.vpnStatus, SystemVpnStatus.connected);
        expect(workspace.isSystemVpnActive, isTrue);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
        expect(driverFactory.last.proxyUpdates.last, ('', 0));
        expect(await storage.loadVpnModeEnabled(), isTrue);

        // Switching from Direct System VPN to an exit node calls vpn.setExit (NOT vpn.start).
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(vpn.startCalls, hasLength(1));
        expect(vpn.setExitCalls, ['tokyo-vps']);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.direct);
        expect(workspace.isSystemVpnActive, isTrue);

        // Switching back to Direct (Off) calls vpn.setExit('') without calling vpn.stop().
        expect(await workspace.selectExitNode(null), isNull);
        expect(vpn.stopCalls, 0);
        expect(vpn.setExitCalls, ['tokyo-vps', '']);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
        expect(workspace.isSystemVpnActive, isTrue);
        expect(driverFactory.last.proxyUpdates.last, ('', 0));
      },
    );

    test(
      'failed vpn.setExit while System VPN is running keeps VPN active in Direct mode without restoring SOCKS',
      () async {
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
        );
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);
        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
          systemVpn: vpn,
          createDriver: driverFactory.call,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: const [
              {'name': 'bad-node', 'host_key': 'ssh-ed25519 AAAA'},
            ],
            exitNode: exitNode,
          ),
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();
        await workspace.openUrl('https://example.com');

        expect(await workspace.toggleVpnMode(true), isNull);
        expect(workspace.isSystemVpnActive, isTrue);
        final proxyUpdatesBefore = driverFactory.last.proxyUpdates.length;

        // Fail vpn.setExit -> VPN stays running in Direct mode.
        vpn.setExitError = const AppFailure('exit dial failed', 'exit: UDP blocked');
        final err = await workspace.selectExitNode('bad-node');
        expect(err, 'exit: UDP blocked');
        expect(workspace.vpnModeEnabled, isTrue);
        expect(workspace.vpnStatus, SystemVpnStatus.connected);
        expect(workspace.isSystemVpnActive, isTrue);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
        expect(vpn.stopCalls, 0);
        expect(driverFactory.last.proxyUpdates.length, proxyUpdatesBefore);
      },
    );

    test(
      'onNodesUpdated removing or rotating selected exit node clears exit selection while keeping System VPN running in Direct mode',
      () async {
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);
        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          systemVpn: vpn,
          createDriver: driverFactory.call,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: const [
              {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA1'},
            ],
            exitNode: exitNode,
          ),
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();
        await workspace.openUrl('https://example.com');

        workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA1',
          ),
        ]);
        expect(await workspace.toggleVpnMode(true), isNull);
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');

        // Rotating host key clears exit selection without stopping VPN.
        workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA2',
          ),
        ]);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
        expect(workspace.vpnModeEnabled, isTrue);
        expect(workspace.isSystemVpnActive, isTrue);
        expect(vpn.stopCalls, 0);

        // Re-select with new key, then remove node from room -> clears exit without stopping VPN.
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');
        workspace.updateNodes(const [
          RoomNode(
            name: 'frankfurt-01',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 BBBB',
          ),
        ]);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
        expect(workspace.vpnModeEnabled, isTrue);
        expect(workspace.isSystemVpnActive, isTrue);
        expect(vpn.stopCalls, 0);
      },
    );

    test(
      'failed vpn.start during toggleVpnMode(true) rolls back vpnModeEnabled to false and restores SOCKS proxy',
      () async {
        final kv = MemoryKvStore();
        final storage = BrowserStorageRepository(kv);
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
        );
        final vpn = _FakeSystemVpnService()
          ..startError = const AppFailure(
            'System VPN failed to start.',
            'start_failed: permission denied',
          );
        addTearDown(vpn.close);
        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
          systemVpn: vpn,
          storage: storage,
          createDriver: driverFactory.call,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: const [],
            exitNode: exitNode,
          ),
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();
        await workspace.openUrl('https://example.com');

        final err = await workspace.toggleVpnMode(true);
        expect(err, 'start_failed: permission denied');
        expect(workspace.vpnModeEnabled, isFalse);
        expect(workspace.vpnStatus, SystemVpnStatus.disconnected);
        expect(workspace.isSystemVpnActive, isFalse);
        expect(workspace.proxyState.vpnLastError, 'start_failed: permission denied');
        expect(await storage.loadVpnModeEnabled(), isFalse);
        expect(driverFactory.last.proxyUpdates.last.$1, endpoint.host);
        expect(driverFactory.last.proxyUpdates.last.$2, endpoint.port);
      },
    );

    test(
      'startup hydration keeps vpnModeEnabled false when OS VPN is disconnected despite persisted true',
      () async {
        final kv = MemoryKvStore();
        final storage = BrowserStorageRepository(kv);
        await storage.saveVpnModeEnabled(true);

        final vpn = _FakeSystemVpnService()
          ..currentState = const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
          );
        addTearDown(vpn.close);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          systemVpn: vpn,
          storage: storage,
        );
        addTearDown(workspace.dispose);

        await Future<void>.delayed(Duration.zero);
        await workspace.loadPersisted();

        expect(workspace.vpnModeEnabled, isFalse);
        expect(workspace.vpnStatus, SystemVpnStatus.disconnected);
        expect(workspace.isSystemVpnActive, isFalse);
        expect(await storage.loadVpnModeEnabled(), isFalse);
      },
    );

    test(
      'cold-launch _hydrateVpnState when OS VPN is already running in Direct mode clears proxy on already-open tabs',
      () async {
        final getStateCompleter = Completer<SystemVpnSnapshot>();
        final vpn = _FakeSystemVpnService()..pendingGetState = getStateCompleter;
        addTearDown(vpn.close);
        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          systemVpn: vpn,
          createDriver: driverFactory.call,
        );
        addTearDown(workspace.dispose);

        // Open a tab before vpn.getState() finishes resolving.
        await workspace.ensureProxy();
        await workspace.openUrl('https://example.com');
        expect(driverFactory.last.proxyUpdates, isEmpty);

        // OS reports System VPN is already connected in Direct mode (no exit node).
        getStateCompleter.complete(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(workspace.vpnModeEnabled, isTrue);
        expect(workspace.vpnStatus, SystemVpnStatus.connected);
        expect(workspace.isSystemVpnActive, isTrue);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
        expect(driverFactory.last.proxyUpdates.last, ('', 0));
      },
    );

    test(
      'toggleVpnMode(true) failing vpn.start when an exit node was already selected via SOCKS rolls back cleanly and restores SOCKS proxy',
      () async {
        final kv = MemoryKvStore();
        final storage = BrowserStorageRepository(kv);
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'KEY',
        );
        final vpn = _FakeSystemVpnService()
          ..startError = const AppFailure(
            'System VPN failed to start.',
            'start_failed: tunnel error',
          );
        addTearDown(vpn.close);
        final driverFactory = FakeBrowserDriverFactory();
        addTearDown(driverFactory.disposeAll);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
          systemVpn: vpn,
          storage: storage,
          createDriver: driverFactory.call,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: const [
              {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
            ],
            exitNode: exitNode,
          ),
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();
        await workspace.openUrl('https://example.com');

        // Select an exit node over SOCKS first.
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);

        // Now enable System VPN and fail vpn.start.
        final err = await workspace.toggleVpnMode(true);
        expect(err, 'start_failed: tunnel error');
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
        expect(workspace.vpnModeEnabled, isFalse);
        expect(workspace.vpnStatus, SystemVpnStatus.disconnected);
        expect(workspace.isSystemVpnActive, isFalse);
        expect(await storage.loadVpnModeEnabled(), isFalse);
        expect(driverFactory.last.proxyUpdates.last.$1, endpoint.host);
        expect(driverFactory.last.proxyUpdates.last.$2, endpoint.port);
      },
    );

    test(
      'selectExitNode(null) failing vpn.setExit("") while VPN is running preserves previous exit node and keeps VPN active',
      () async {
        final vpn = _FakeSystemVpnService();
        addTearDown(vpn.close);

        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          systemVpn: vpn,
          buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            user: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: const [
              {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
            ],
            exitNode: exitNode,
          ),
        );
        addTearDown(workspace.dispose);

        expect(await workspace.toggleVpnMode(true), isNull);
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.direct);

        // Clearing exit via vpn.setExit('') fails -> previous exit state is restored.
        vpn.setExitError = const AppFailure(
          'System VPN exit switch failed.',
          'ipc_timeout',
        );
        final err = await workspace.selectExitNode(null);
        expect(err, 'ipc_timeout');
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.direct);
        expect(workspace.vpnModeEnabled, isTrue);
        expect(workspace.vpnStatus, SystemVpnStatus.connected);
        expect(workspace.isSystemVpnActive, isTrue);
        expect(vpn.stopCalls, 0);
      },
    );

    testWidgets(
      'BrowserWorkspaceController.syncRoom skips empty update when room is null during loading/error, propagates once on room update or host key rotation, and tears down on needsSetup',
      (tester) async {
        final vpn = _FakeSystemVpnService()
          ..currentState = const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
            exitStatus: 'direct-wan',
          );
        addTearDown(vpn.close);

        final fetchCompleter = Completer<RoomInfo>();
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          _DeferredRoomClient(() => fetchCompleter.future),
        );
        addTearDown(roomController.dispose);

        final workspace = BrowserWorkspaceController(
          roomController: roomController,
          startProxy: () async => testSocksEndpoint,
          systemVpn: vpn,
        );
        addTearDown(workspace.dispose);
        roomController.addListener(workspace.syncRoom);
        addTearDown(() => roomController.removeListener(workspace.syncRoom));
        await tester.pump();
        expect(workspace.isSystemVpnActive, isTrue);
        expect(workspace.exitNodeName, 'tokyo-vps');

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
            home: BrowserPage(
              workspace: workspace,
              palette: AppPalette.tunn,
              tabBodyBuilder: (_, _) => const SizedBox.shrink(),
            ),
          ),
        );
        workspace.syncRoom();
        await tester.pump();

        // Status is loading with room == null -> must NOT call updateNodes([])
        // or clear exit selection.
        expect(roomController.status, RoomStatus.loading);
        expect(roomController.room, isNull);
        expect(vpn.updateNodesCalls, isEmpty);
        expect(workspace.exitNodeName, 'tokyo-vps');

        // Start init() and fail fetchRoom -> status becomes error with room == null.
        final initFuture = roomController.init();
        await tester.pump();
        expect(roomController.status, RoomStatus.connecting);
        expect(vpn.updateNodesCalls, isEmpty);
        expect(workspace.exitNodeName, 'tokyo-vps');

        fetchCompleter.completeError(const AppFailure('offline'));
        await initFuture;
        await tester.pump();
        expect(roomController.status, RoomStatus.error);
        expect(roomController.room, isNull);
        expect(vpn.updateNodesCalls, isEmpty);
        expect(workspace.exitNodeName, 'tokyo-vps');

        // Apply a loaded room with tokyo-vps -> propagated exactly once and exit kept.
        roomController.applyWatchedRoom(
          const RoomInfo(
            room: 'r1',
            self: 'ios-client',
            nodes: [
              RoomNode(
                name: 'tokyo-vps',
                status: NodeStatus.online,
                relay: true,
                hostKey: 'ssh-ed25519 KEY1',
              ),
            ],
          ),
        );
        await tester.pump();
        expect(vpn.updateNodesCalls, [
          [
            {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 KEY1'},
          ],
        ]);
        expect(workspace.exitNodeName, 'tokyo-vps');

        // Rotate host key -> propagated once and exit cleared.
        roomController.applyWatchedRoom(
          const RoomInfo(
            room: 'r1',
            self: 'ios-client',
            nodes: [
              RoomNode(
                name: 'tokyo-vps',
                status: NodeStatus.online,
                relay: true,
                hostKey: 'ssh-ed25519 KEY2',
              ),
            ],
          ),
        );
        await tester.pump();
        expect(vpn.updateNodesCalls, hasLength(2));
        expect(vpn.updateNodesCalls.last, [
          {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 KEY2'},
        ]);
        expect(workspace.exitNodeName, isNull);

        // Disconnect (needsSetup) -> tears down VPN and clears nodes.
        await roomController.disconnect();
        await tester.pump();
        expect(roomController.status, RoomStatus.needsSetup);
        expect(vpn.stopCalls, greaterThanOrEqualTo(1));
        expect(workspace.nodes, isEmpty);
      },
    );
  });
}

class _DeferredRoomClient implements RoomClient {
  _DeferredRoomClient(this._fetch);

  final Future<RoomInfo> Function() _fetch;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) => _fetch();
}
