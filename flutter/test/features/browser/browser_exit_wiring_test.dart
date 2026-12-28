import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/vpn_doubles.dart';
import 'browser_test_support.dart';

const List<Map<String, String>> _defaultVpnNodes = <Map<String, String>>[
  {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
];

({
  MemoryKvStore kv,
  BrowserStorageRepository storage,
  FakeSocksBackend backend,
  TunnSocksProxy proxy,
  TunnSocksEndpoint? endpoint,
  FakeSystemVpnService vpn,
  FakeBrowserDriverFactory drivers,
  BrowserWorkspaceController workspace,
})
_buildWiringHarness({
  bool startSocksNow = true,
  bool includeVpn = false,
  FakeSystemVpnService? vpnOverride,
  Future<String> Function(String addr, String node)? setExitInvoker,
  Future<TunnSocksEndpoint> Function()? startProxy,
  MemoryKvStore? kv,
  List<Map<String, String>> vpnNodes = _defaultVpnNodes,
  String vpnRoutePolicy = '',
  bool includeRewriteHostsInConfig = false,
}) {
  final resolvedKv = kv ?? MemoryKvStore();
  final storage = BrowserStorageRepository(resolvedKv);
  final backend = FakeSocksBackend();
  final proxy = TunnSocksProxy(backend, setExitInvoker: setExitInvoker);
  final endpoint = startSocksNow
      ? proxy.start(relay: 'tunn.sh', keyPem: 'KEY')
      : null;
  final vpn = vpnOverride ?? FakeSystemVpnService();
  final drivers = FakeBrowserDriverFactory();
  addTearDown(() {
    unawaited(vpn.close());
    drivers.disposeAll();
  });

  late final BrowserWorkspaceController workspace;
  workspace = BrowserWorkspaceController(
    startProxy:
        startProxy ??
        () async => endpoint ?? proxy.start(relay: 'tunn.sh', keyPem: 'KEY'),
    socksProxy: proxy,
    systemVpn: includeVpn ? vpn : null,
    buildVpnStartConfig: includeVpn
        ? (exitNode) => SystemVpnStartConfig(
            relay: 'tunn.sh',
            keyPem: 'KEY',
            relayHostKey: 'HK',
            nodes: vpnNodes,
            exitNode: exitNode,
            routePolicy: vpnRoutePolicy,
            rewriteHosts: includeRewriteHostsInConfig
                ? workspace.tabState.effectiveRewriteHostOrigins
                : const <String>[],
          )
        : null,
    createDriver: drivers.call,
    storage: storage,
  );
  addTearDown(workspace.dispose);
  return (
    kv: resolvedKv,
    storage: storage,
    backend: backend,
    proxy: proxy,
    endpoint: endpoint,
    vpn: vpn,
    drivers: drivers,
    workspace: workspace,
  );
}

void main() {
  group('BrowserExitStatus & workspace exit state', () {
    test('status labels and bridge peer-relay parsing', () {
      expect(BrowserExitStatus.off.label, 'Off');
      expect(BrowserExitStatus.connecting.label, 'connecting…');
      expect(BrowserExitStatus.direct.label, 'direct');
      expect(BrowserExitStatus.directWan.label, 'direct-wan');
      expect(BrowserExitStatus.peerRelay.label, 'amp');
      expect(BrowserExitStatus.udpBlocked.label, 'UDP blocked');

      expect(
        BrowserExitStatus.fromBridgeStatus('peer-relay', hasNode: true),
        BrowserExitStatus.peerRelay,
      );
      expect(
        BrowserExitStatus.fromBridgeStatus(' Peer-Relay ', hasNode: true),
        BrowserExitStatus.peerRelay,
      );
    });

    test('selectExitNode resolves peer-relay status from bridge reply', () async {
      final h = _buildWiringHarness(
        setExitInvoker: (_, _) async =>
            '{"ok":true,"node":"rig-a847c6","status":"peer-relay"}',
      );
      await h.workspace.ensureProxy();

      expect(await h.workspace.selectExitNode('rig-a847c6'), isNull);
      expect(h.workspace.exitNodeName, 'rig-a847c6');
      expect(h.workspace.exitStatus, BrowserExitStatus.peerRelay);
    });

    test('selectExitNode and VPN state transitions notify listeners cleanly', () async {
      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
      );
      addTearDown(workspace.dispose);

      var notifications = 0;
      workspace.proxyState.addListener(() => notifications += 1);

      expect(workspace.exitNodeName, isNull);
      expect(workspace.exitStatus, BrowserExitStatus.off);

      await workspace.selectExitNode('tokyo-vps');
      expect(workspace.exitNodeName, 'tokyo-vps');
      expect(workspace.exitStatus, BrowserExitStatus.directWan);
      expect(notifications, 1);

      // Selecting the same node is a no-op.
      await workspace.selectExitNode('tokyo-vps');
      expect(notifications, 1);

      // Clearing with empty resets to Off.
      await workspace.selectExitNode('');
      expect(workspace.exitNodeName, isNull);
      expect(workspace.exitStatus, BrowserExitStatus.off);
      expect(notifications, 2);

      // Observed VPN state transitions deduplicate identical updates.
      workspace.proxyState.updateState(
        observed: workspace.proxyState.observed.copyWith(
          vpnPermissionDenied: true,
        ),
      );
      expect(workspace.proxyState.vpnPermissionDenied, isTrue);
      expect(notifications, 3);

      workspace.proxyState.updateState(
        observed: workspace.proxyState.observed.copyWith(
          vpnPermissionDenied: true,
        ),
      );
      expect(notifications, 3);

      workspace.proxyState.updateState(
        observed: workspace.proxyState.observed.copyWith(
          vpnProfileInstalled: true,
          vpnPermissionDenied: false,
        ),
      );
      expect(workspace.proxyState.vpnProfileInstalled, isTrue);
      expect(workspace.proxyState.vpnPermissionDenied, isFalse);
      expect(notifications, 4);

      workspace.setVpnModeEnabled(true);
      expect(workspace.vpnModeEnabled, isTrue);
      expect(notifications, 5);

      workspace.setVpnModeEnabled(false);
      expect(workspace.vpnModeEnabled, isFalse);
      expect(notifications, 6);
    });
  });

  group('TunnSocksProxy.setExitAsync', () {
    test('parses status on success, uses custom invoker, and throws AppFailure on error', () async {
      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend);

      await expectLater(
        proxy.setExitAsync('tokyo-vps'),
        throwsA(isA<AppFailure>()),
      );

      proxy.start(relay: 'tunn.sh', keyPem: 'k');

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

      final calls = <(String, String)>[];
      final customProxy = TunnSocksProxy(
        FakeSocksBackend(),
        setExitInvoker: (addr, node) async {
          calls.add((addr, node));
          return '{"ok":true,"node":"$node","status":"direct"}';
        },
      )..start(relay: 'tunn.sh', keyPem: 'k');
      expect(await customProxy.setExitAsync('frankfurt-01'), 'direct');
      expect(calls.single.$2, 'frankfurt-01');
    });
  });

  group('BrowserWorkspaceController exit wiring with TunnSocksProxy', () {
    test(
      'selectExitNode transitions connecting -> resolved status and rolls back to off on error',
      () async {
        final completers = <Completer<String>>[
          Completer<String>(),
          Completer<String>(),
          Completer<String>(),
        ];
        var callCount = 0;
        final h = _buildWiringHarness(
          setExitInvoker: (_, _) => completers[callCount++].future,
        );
        await h.workspace.ensureProxy();

        // Failing from Off rolls back to (null, off) and returns error.
        final offFailFuture = h.workspace.selectExitNode('bad-initial');
        expect(h.workspace.exitNodeName, 'bad-initial');
        expect(h.workspace.exitStatus, BrowserExitStatus.connecting);
        completers[0].complete('{"error":"exit: dial failed"}');
        expect(await offFailFuture, 'exit: dial failed');
        expect(h.workspace.exitNodeName, isNull);
        expect(h.workspace.exitStatus, BrowserExitStatus.off);

        // Selecting tokyo-vps enters connecting, then resolves.
        final okFuture = h.workspace.selectExitNode('tokyo-vps');
        expect(h.workspace.exitNodeName, 'tokyo-vps');
        expect(h.workspace.exitStatus, BrowserExitStatus.connecting);
        completers[1].complete(
          '{"ok":true,"node":"tokyo-vps","status":"direct"}',
        );
        expect(await okFuture, isNull);
        expect(h.workspace.exitNodeName, 'tokyo-vps');
        expect(h.workspace.exitStatus, BrowserExitStatus.direct);

        // Failing from an active node rolls back to (null, off).
        final activeFailFuture = h.workspace.selectExitNode('bad-node');
        expect(h.workspace.exitNodeName, 'bad-node');
        expect(h.workspace.exitStatus, BrowserExitStatus.connecting);
        completers[2].complete('{"error":"exit: UDP blocked"}');
        expect(await activeFailFuture, 'exit: UDP blocked');
        expect(h.workspace.exitNodeName, isNull);
        expect(h.workspace.exitStatus, BrowserExitStatus.off);
      },
    );

    test(
      'racing selectExitNode calls: superseded failure returns null and second failure rolls back to off',
      () async {
        final completers = <String, Completer<String>>{
          'tokyo-vps': Completer<String>(),
          'frankfurt-01': Completer<String>(),
          'sydney-01': Completer<String>(),
          'london-01': Completer<String>(),
        };
        final h = _buildWiringHarness(
          setExitInvoker: (_, node) => completers[node]!.future,
        );
        await h.workspace.ensureProxy();

        // Case A: first fails after second succeeds -> superseded returns null.
        final f1 = h.workspace.selectExitNode('tokyo-vps');
        final f2 = h.workspace.selectExitNode('frankfurt-01');
        completers['frankfurt-01']!.complete(
          '{"ok":true,"node":"frankfurt-01","status":"direct-wan"}',
        );
        expect(await f2, isNull);
        expect(h.workspace.exitNodeName, 'frankfurt-01');
        expect(h.workspace.exitStatus, BrowserExitStatus.directWan);

        completers['tokyo-vps']!.complete('{"error":"timed out"}');
        expect(await f1, isNull);
        expect(h.workspace.exitNodeName, 'frankfurt-01');

        // Case B: second fails -> rolls back to off, superseded success ignored.
        final f3 = h.workspace.selectExitNode('sydney-01');
        final f4 = h.workspace.selectExitNode('london-01');
        completers['london-01']!.complete('{"error":"exit: UDP blocked"}');
        expect(await f4, 'exit: UDP blocked');
        expect(h.workspace.exitNodeName, isNull);
        expect(h.workspace.exitStatus, BrowserExitStatus.off);

        completers['sydney-01']!.complete(
          '{"ok":true,"node":"sydney-01","status":"direct"}',
        );
        expect(await f3, isNull);
        expect(h.workspace.exitNodeName, isNull);
      },
    );

    test(
      'ensureProxy while selectExitNode is connecting does not duplicate setExitAsync, and selectExitNode awaits in-flight ensureProxy',
      () async {
        // 1. ensureProxy while selectExitNode is connecting.
        final exitCompleter = Completer<String>();
        var setExitCalls = 0;
        final h1 = _buildWiringHarness(
          setExitInvoker: (_, _) {
            setExitCalls += 1;
            return exitCompleter.future;
          },
        );
        await h1.workspace.ensureProxy();

        final pending = h1.workspace.selectExitNode('tokyo-vps');
        expect(h1.workspace.exitStatus, BrowserExitStatus.connecting);
        expect(setExitCalls, 1);

        await h1.workspace.ensureProxy();
        expect(setExitCalls, 1);

        exitCompleter.complete(
          '{"ok":true,"node":"tokyo-vps","status":"direct-wan"}',
        );
        expect(await pending, isNull);
        expect(h1.workspace.exitStatus, BrowserExitStatus.directWan);

        // 2. selectExitNode awaits in-flight ensureProxy startup.
        final startCompleter = Completer<TunnSocksEndpoint>();
        final h2 = _buildWiringHarness(
          startSocksNow: false,
          startProxy: () => startCompleter.future,
        );
        final ensureFuture = h2.workspace.ensureProxy();
        expect(h2.workspace.status, BrowserProxyStatus.starting);

        final selectFuture = h2.workspace.selectExitNode('tokyo-vps');
        expect(h2.workspace.exitNodeName, 'tokyo-vps');
        expect(h2.workspace.exitStatus, BrowserExitStatus.connecting);

        startCompleter.complete(h2.proxy.start(relay: 'tunn.sh', keyPem: 'k'));
        expect(await selectFuture, isNull);
        await ensureFuture;
        expect(h2.workspace.exitStatus, BrowserExitStatus.directWan);
        expect(h2.backend.exitCalls.length, 1);
      },
    );

    test(
      'selectExitNode starts proxy on demand and rolls back if startup fails',
      () async {
        final h = _buildWiringHarness(startSocksNow: false);
        expect(await h.workspace.selectExitNode('tokyo-vps'), isNull);
        expect(h.proxy.isRunning, isTrue);
        expect(h.backend.exitCalls, [
          {'addr': h.backend.addr, 'node': 'tokyo-vps'},
        ]);
        expect(h.workspace.exitStatus, BrowserExitStatus.directWan);

        await h.workspace.ensureProxy();
        expect(h.backend.exitCalls.length, 1);

        // On-demand proxy start failure rolls back cleanly.
        final hFail = _buildWiringHarness(
          startSocksNow: false,
          startProxy: () async => throw StateError('keychain locked'),
        );
        final err = await hFail.workspace.selectExitNode('tokyo-vps');
        expect(err, contains('keychain locked'));
        expect(hFail.workspace.exitNodeName, isNull);
        expect(hFail.workspace.exitStatus, BrowserExitStatus.off);
        expect(hFail.backend.exitCalls, isEmpty);
      },
    );

    test(
      'updateNodes clears selected exit node on removal, host key rotation, or empty host key',
      () async {
        final h = _buildWiringHarness();
        await h.workspace.ensureProxy();

        h.workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA1',
          ),
          RoomNode(name: 'frankfurt-01', status: NodeStatus.online, relay: true),
        ]);
        expect(await h.workspace.selectExitNode('tokyo-vps'), isNull);

        // Case-insensitive match with same hostKey -> kept.
        h.workspace.updateNodes(const [
          RoomNode(
            name: 'TOKYO-VPS',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA1',
          ),
        ]);
        expect(h.workspace.exitNodeName, 'tokyo-vps');

        // Host key rotated -> cleared.
        h.workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA2',
          ),
        ]);
        expect(h.workspace.exitNodeName, isNull);
        expect(h.workspace.exitStatus, BrowserExitStatus.off);

        // Empty host key -> cleared.
        expect(await h.workspace.selectExitNode('tokyo-vps'), isNull);
        h.workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
          ),
        ]);
        expect(h.workspace.exitNodeName, isNull);

        // Node removed -> cleared.
        h.workspace.updateNodes(const [
          RoomNode(name: 'tokyo-vps', status: NodeStatus.online, relay: true),
          RoomNode(name: 'frankfurt-01', status: NodeStatus.online, relay: true),
        ]);
        expect(await h.workspace.selectExitNode('tokyo-vps'), isNull);
        h.workspace.updateNodes(const [
          RoomNode(name: 'frankfurt-01', status: NodeStatus.online, relay: true),
        ]);
        expect(h.workspace.exitNodeName, isNull);
      },
    );

    test(
      'setExitRoute persists, syncs to running proxy, and hydrates on loadPersisted + ensureProxy',
      () async {
        final kv = MemoryKvStore();
        await BrowserStorageRepository(kv).saveExitRoute('bypass:86');
        final h = _buildWiringHarness(startSocksNow: false, kv: kv);

        await h.workspace.loadPersisted();
        expect(h.workspace.exitRoute, 'bypass:86');
        expect(h.backend.exitRouteCalls, isEmpty);

        await h.workspace.ensureProxy();
        expect(h.backend.exitRouteCalls, [
          {'addr': h.backend.addr, 'route': 'bypass:86'},
        ]);

        h.workspace.setExitRoute('only:86');
        expect(h.workspace.exitRoute, 'only:86');
        expect(h.backend.exitRouteCalls.last, {
          'addr': h.backend.addr,
          'route': 'only:86',
        });
        expect(await h.storage.loadExitRoute(), 'only:86');

        h.workspace.setExitRoute('all');
        expect(h.workspace.exitRoute, '');
        expect(h.backend.exitRouteCalls.last, {
          'addr': h.backend.addr,
          'route': '',
        });
        expect(await kv.read(BrowserStorageRepository.exitRouteKey), isNull);
      },
    );
  });

  group('BrowserWorkspaceController System VPN wiring', () {
    test(
      'toggleVpnMode installs profile, handles denial, switches active exit from SOCKS to VPN, forwards updates, and restores SOCKS on off',
      () async {
        final h = _buildWiringHarness(
          includeVpn: true,
          vpnRoutePolicy: 'bypass:86',
        );
        await h.workspace.ensureProxy();
        await h.workspace.openUrl('https://example.com');
        h.workspace.updateNodes(const [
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

        expect(await h.workspace.selectExitNode('tokyo-vps'), isNull);
        expect(h.backend.exitCalls.length, 1);

        // User denies VPN profile install -> stays off, sets permission denied.
        h.vpn.installResult = SystemVpnInstallResult.denied;
        expect(await h.workspace.toggleVpnMode(true), isNull);
        expect(h.vpn.installCalls, 1);
        expect(h.workspace.vpnModeEnabled, isFalse);
        expect(h.workspace.proxyState.vpnPermissionDenied, isTrue);
        expect(await h.storage.loadVpnModeEnabled(), isFalse);

        // User allows install -> clears SOCKS exit & tab proxy, starts VPN.
        h.vpn.installResult = SystemVpnInstallResult.installed;
        expect(await h.workspace.toggleVpnMode(true), isNull);
        expect(h.vpn.installCalls, 2);
        expect(h.workspace.vpnModeEnabled, isTrue);
        expect(h.workspace.proxyState.vpnProfileInstalled, isTrue);
        expect(h.workspace.proxyState.vpnPermissionDenied, isFalse);
        expect(await h.storage.loadVpnModeEnabled(), isTrue);
        expect(h.backend.exitCalls.last, {'addr': h.backend.addr, 'node': ''});
        expect(h.drivers.last.proxyUpdates.last, ('', 0));
        expect(h.vpn.startCalls.single.exitNode, 'tokyo-vps');
        expect(h.workspace.exitStatus, BrowserExitStatus.directWan);

        // Switching exit while VPN is active calls vpn.setExit (not SOCKS).
        final socksBefore = h.backend.exitCalls.length;
        expect(await h.workspace.selectExitNode('frankfurt-01'), isNull);
        expect(h.backend.exitCalls.length, socksBefore);
        expect(h.vpn.setExitCalls, ['frankfurt-01']);
        expect(h.workspace.exitStatus, BrowserExitStatus.direct);

        // Node and route updates forward to running VPN.
        h.workspace.updateNodes(const [
          RoomNode(
            name: 'frankfurt-01',
            status: NodeStatus.online,
            relay: true,
            hostKey: 'ssh-ed25519 BBBB',
          ),
        ]);
        expect(h.vpn.updateNodesCalls.length, 1);
        h.workspace.setExitRoute('only:86');
        expect(h.vpn.setRoutePolicyCalls, ['only:86']);

        // Direct (Off) clears exit via vpn.setExit('') keeping VPN active.
        expect(await h.workspace.selectExitNode(null), isNull);
        expect(h.vpn.stopCalls, 0);
        expect(h.vpn.setExitCalls.last, '');
        expect(h.workspace.exitNodeName, isNull);
        expect(h.workspace.isSystemVpnActive, isTrue);
        expect(h.drivers.last.proxyUpdates.last, ('', 0));

        // Turning System VPN OFF stops tunnel and restores SOCKS proxy.
        expect(await h.workspace.toggleVpnMode(false), isNull);
        expect(h.vpn.stopCalls, 1);
        expect(h.workspace.vpnModeEnabled, isFalse);
        expect(h.workspace.isSystemVpnActive, isFalse);
        expect(h.drivers.last.proxyUpdates.last, (
          h.endpoint!.host,
          h.endpoint!.port,
        ));
      },
    );

    test(
      'external VPN disconnect disables vpnModeEnabled, clears exit, and restores SOCKS proxy; lastError surfaces & clears',
      () async {
        final h = _buildWiringHarness(includeVpn: true);
        await h.workspace.ensureProxy();
        await h.workspace.openUrl('https://example.com');

        expect(await h.workspace.toggleVpnMode(true), isNull);
        expect(await h.workspace.selectExitNode('tokyo-vps'), isNull);
        final socksCallsBefore = h.backend.exitCalls.length;

        // Async failure with lastError surfaces and disables VPN without falling back to SOCKS exit.
        h.vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
            lastError: 'tun: CreateTUNFromFile: operation not permitted',
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(h.workspace.exitNodeName, isNull);
        expect(h.workspace.exitStatus, BrowserExitStatus.off);
        expect(h.workspace.vpnModeEnabled, isFalse);
        expect(h.workspace.isSystemVpnActive, isFalse);
        expect(
          h.workspace.proxyState.vpnLastError,
          'tun: CreateTUNFromFile: operation not permitted',
        );
        expect(await h.storage.loadVpnModeEnabled(), isFalse);
        expect(h.backend.exitCalls.length, socksCallsBefore);
        expect(h.drivers.last.proxyUpdates.last, (
          h.endpoint!.host,
          h.endpoint!.port,
        ));

        // Reconnect clears vpnLastError, and toggling off also clears a subsequent error.
        h.vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
            exitStatus: 'direct-wan',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(h.workspace.proxyState.vpnLastError, isNull);

        h.vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
            lastError: 'Exit dial timed out',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(h.workspace.proxyState.vpnLastError, 'Exit dial timed out');

        expect(await h.workspace.toggleVpnMode(false), isNull);
        expect(h.workspace.proxyState.vpnLastError, isNull);
      },
    );

    test(
      'toggling System VPN OFF stops VPN, restores/starts SOCKS5 on demand, and re-applies exit to SOCKS',
      () async {
        // Case 1: SOCKS5 never started before VPN was enabled.
        final h = _buildWiringHarness(startSocksNow: false, includeVpn: true);
        h.workspace.updateNodes(const <RoomNode>[
          RoomNode(
            name: 'tokyo-vps',
            status: NodeStatus.online,
            relay: true,
            nat: 'full-cone',
            hostKey: 'ssh-ed25519 TOKYO',
          ),
        ]);

        expect(await h.workspace.toggleVpnMode(true), isNull);
        expect(await h.workspace.selectExitNode('tokyo-vps'), isNull);
        await h.workspace.openUrl('https://example.com');
        expect(h.drivers.last.proxyUpdates, isEmpty);

        expect(await h.workspace.toggleVpnMode(false), isNull);
        expect(h.vpn.stopCalls, 1);
        expect(h.proxy.isRunning, isTrue);
        expect(h.backend.exitCalls, [
          {'addr': h.backend.addr, 'node': 'tokyo-vps'},
        ]);
        expect(h.workspace.exitNodeName, 'tokyo-vps');
        expect(h.workspace.exitStatus, BrowserExitStatus.directWan);
        expect(h.drivers.last.proxyUpdates.last.$2, greaterThan(0));
      },
    );

    test(
      'updateProxyEndpoint skips pushing SOCKS onto tabs while System VPN is active, then restores updated endpoint on stop',
      () async {
        final h = _buildWiringHarness(includeVpn: true);
        await h.workspace.ensureProxy();
        await h.workspace.openUrl('https://example.com');

        expect(await h.workspace.toggleVpnMode(true), isNull);
        expect(await h.workspace.selectExitNode('tokyo-vps'), isNull);
        expect(h.drivers.last.proxyUpdates.last, ('', 0));
        final updatesBeforeRebind = h.drivers.last.proxyUpdates.length;

        const rebound = TunnSocksEndpoint(addr: '127.0.0.1:59999');
        await h.workspace.updateProxyEndpoint(rebound);
        expect(h.workspace.endpoint, rebound);
        expect(h.drivers.last.proxyUpdates.length, updatesBeforeRebind);

        expect(await h.workspace.selectExitNode(null), isNull);
        expect(h.drivers.last.proxyUpdates.length, updatesBeforeRebind);

        expect(await h.workspace.toggleVpnMode(false), isNull);
        expect(h.drivers.last.proxyUpdates.last, ('127.0.0.1', 59999));
      },
    );

    test(
      'System VPN receives rewriteHosts on hydration, live toggle, reconnect, and while start is in flight',
      () async {
        // 1. Hydration + live toggle + reconnect / reasserting.
        final kv = MemoryKvStore();
        final storage = BrowserStorageRepository(kv);
        await storage.saveVpnModeEnabled(true);
        await storage.saveRewriteHosts({'laptop.tunn:22879': true});
        final h = _buildWiringHarness(
          includeVpn: true,
          kv: kv,
          vpnOverride: FakeSystemVpnService(
            currentState: const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo-vps',
              exitStatus: 'direct-wan',
            ),
          ),
        );

        await Future<void>.delayed(Duration.zero);
        await h.workspace.loadPersisted();
        await Future<void>.delayed(Duration.zero);
        expect(h.vpn.setRewriteHostsCalls.last, ['laptop.tunn:22879']);

        h.workspace.setRewriteHostForOrigin('mac.tunn:5173', true);
        await Future<void>.delayed(Duration.zero);
        expect(h.vpn.setRewriteHostsCalls.last, [
          'laptop.tunn:22879',
          'mac.tunn:5173',
        ]);

        // Reconnect and reasserting both re-sync rewriteHosts.
        for (final intermediate in [
          SystemVpnStatus.disconnected,
          SystemVpnStatus.connecting,
        ]) {
          final before = h.vpn.setRewriteHostsCalls.length;
          h.vpn.emit(
            SystemVpnSnapshot(
              status: intermediate,
              profileInstalled: true,
              exitNodeName: intermediate == SystemVpnStatus.connecting
                  ? 'tokyo-vps'
                  : null,
            ),
          );
          await Future<void>.delayed(Duration.zero);
          h.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo-vps',
              exitStatus: 'direct-wan',
            ),
          );
          await Future<void>.delayed(Duration.zero);
          expect(h.vpn.setRewriteHostsCalls.length, greaterThan(before));
          expect(h.vpn.setRewriteHostsCalls.last, [
            'laptop.tunn:22879',
            'mac.tunn:5173',
          ]);
        }

        // 2. Toggled while VPN start is in flight.
        final startCompleter = Completer<SystemVpnSnapshot>();
        final h2 = _buildWiringHarness(
          includeVpn: true,
          includeRewriteHostsInConfig: true,
          vpnOverride: FakeSystemVpnService()..pendingStart = startCompleter,
        );
        await Future<void>.delayed(Duration.zero);
        final startFuture = h2.workspace.toggleVpnMode(true);
        await Future<void>.delayed(Duration.zero);
        expect(h2.vpn.startCalls.single.rewriteHosts, isEmpty);

        h2.vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connecting,
            profileInstalled: true,
          ),
        );
        await Future<void>.delayed(Duration.zero);
        h2.workspace.setRewriteHostForOrigin('laptop.tunn:22879', true);

        startCompleter.complete(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
          ),
        );
        await startFuture;
        await Future<void>.delayed(Duration.zero);
        expect(h2.vpn.setRewriteHostsCalls.last, ['laptop.tunn:22879']);
      },
    );

    test(
      'overlapping VPN stop and start preserves exit state across transient disconnected snapshot',
      () async {
        final h = _buildWiringHarness(includeVpn: true);
        await Future<void>.delayed(Duration.zero);
        expect(await h.workspace.toggleVpnMode(true), isNull);
        expect(await h.workspace.selectExitNode('tokyo-vps'), isNull);

        final stopCompleter = Completer<void>();
        h.vpn.pendingStop = stopCompleter;
        final stopFuture = h.workspace.toggleVpnMode(false);
        await Future<void>.delayed(Duration.zero);

        final startCompleter = Completer<SystemVpnSnapshot>();
        h.vpn.pendingStart = startCompleter;
        final startFuture = h.workspace.toggleVpnMode(true);
        await Future<void>.delayed(Duration.zero);

        stopCompleter.complete();
        await stopFuture;

        // Transient disconnected snapshot while start is still in flight.
        h.vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(h.workspace.vpnModeEnabled, isTrue);
        expect(h.workspace.exitNodeName, 'tokyo-vps');

        startCompleter.complete(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
            exitStatus: 'direct-wan',
          ),
        );
        expect(await startFuture, isNull);
        expect(h.workspace.exitStatus, BrowserExitStatus.directWan);
      },
    );

    test(
      'Direct global VPN starts with empty exit, switches via setExit, and keeps VPN active on failed setExit',
      () async {
        final h = _buildWiringHarness(includeVpn: true);
        await h.workspace.ensureProxy();
        await h.workspace.openUrl('https://example.com');

        // Start Direct global VPN (no exit node).
        expect(await h.workspace.toggleVpnMode(true), isNull);
        expect(h.vpn.startCalls.single.exitNode, '');
        expect(h.workspace.isSystemVpnActive, isTrue);
        expect(h.workspace.exitNodeName, isNull);
        expect(h.drivers.last.proxyUpdates.last, ('', 0));
        expect(await h.storage.loadVpnModeEnabled(), isTrue);

        // Switching to an exit node uses vpn.setExit (not vpn.start).
        expect(await h.workspace.selectExitNode('tokyo-vps'), isNull);
        expect(h.vpn.startCalls, hasLength(1));
        expect(h.vpn.setExitCalls, ['tokyo-vps']);
        expect(h.workspace.exitStatus, BrowserExitStatus.direct);

        // Switching back to Direct clears exit without stopping VPN.
        expect(await h.workspace.selectExitNode(null), isNull);
        expect(h.vpn.stopCalls, 0);
        expect(h.vpn.setExitCalls, ['tokyo-vps', '']);

        // Failed vpn.setExit keeps VPN active in Direct mode without restoring SOCKS.
        final proxyUpdatesBefore = h.drivers.last.proxyUpdates.length;
        h.vpn.setExitError = const AppFailure(
          'exit dial failed',
          'exit: UDP blocked',
        );
        expect(await h.workspace.selectExitNode('bad-node'), 'exit: UDP blocked');
        expect(h.workspace.isSystemVpnActive, isTrue);
        expect(h.workspace.exitNodeName, isNull);
        expect(h.vpn.stopCalls, 0);
        expect(h.drivers.last.proxyUpdates.length, proxyUpdatesBefore);
      },
    );

    test(
      'cold-launch _hydrateVpnState clears proxy on already-open tabs when OS VPN is connected in Direct mode',
      () async {
        final getStateCompleter = Completer<SystemVpnSnapshot>();
        final h = _buildWiringHarness(
          includeVpn: true,
          vpnOverride: FakeSystemVpnService()
            ..pendingGetState = getStateCompleter,
        );

        await h.workspace.ensureProxy();
        await h.workspace.openUrl('https://example.com');
        expect(h.drivers.last.proxyUpdates, isEmpty);

        getStateCompleter.complete(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(h.workspace.vpnModeEnabled, isTrue);
        expect(h.workspace.isSystemVpnActive, isTrue);
        expect(h.workspace.exitNodeName, isNull);
        expect(h.drivers.last.proxyUpdates.last, ('', 0));
      },
    );

    test(
      'toggleVpnMode(true) failing vpn.start rolls back selected SOCKS exit cleanly and restores SOCKS proxy',
      () async {
        final h = _buildWiringHarness(
          includeVpn: true,
          vpnOverride: FakeSystemVpnService()
            ..startError = const AppFailure(
              'System VPN failed to start.',
              'start_failed: tunnel error',
            ),
        );
        await h.workspace.ensureProxy();
        await h.workspace.openUrl('https://example.com');

        expect(await h.workspace.selectExitNode('tokyo-vps'), isNull);
        expect(h.workspace.exitStatus, BrowserExitStatus.directWan);

        expect(
          await h.workspace.toggleVpnMode(true),
          'start_failed: tunnel error',
        );
        expect(h.workspace.exitNodeName, isNull);
        expect(h.workspace.exitStatus, BrowserExitStatus.off);
        expect(h.workspace.vpnModeEnabled, isFalse);
        expect(h.workspace.isSystemVpnActive, isFalse);
        expect(
          h.workspace.proxyState.vpnLastError,
          'start_failed: tunnel error',
        );
        expect(await h.storage.loadVpnModeEnabled(), isFalse);
        expect(h.drivers.last.proxyUpdates.last, (
          h.endpoint!.host,
          h.endpoint!.port,
        ));
      },
    );

    test(
      'syncRoom skips empty update while room is null during loading/error, propagates once on update or host key rotation, and tears down on needsSetup',
      () async {
        final vpn = FakeSystemVpnService(
          currentState: const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
            exitStatus: 'direct-wan',
          ),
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
        await Future<void>.delayed(Duration.zero);
        expect(workspace.isSystemVpnActive, isTrue);
        expect(workspace.exitNodeName, 'tokyo-vps');

        workspace.syncRoom();
        expect(roomController.status, RoomStatus.loading);
        expect(vpn.updateNodesCalls, isEmpty);
        expect(workspace.exitNodeName, 'tokyo-vps');

        final initFuture = roomController.init();
        await Future<void>.delayed(Duration.zero);
        expect(roomController.status, RoomStatus.connecting);
        expect(vpn.updateNodesCalls, isEmpty);

        fetchCompleter.completeError(const AppFailure('offline'));
        await initFuture;
        expect(roomController.status, RoomStatus.error);
        expect(vpn.updateNodesCalls, isEmpty);
        expect(workspace.exitNodeName, 'tokyo-vps');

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
        expect(vpn.updateNodesCalls, hasLength(2));
        expect(vpn.updateNodesCalls.last, [
          {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 KEY2'},
        ]);
        expect(workspace.exitNodeName, isNull);

        // Disconnect (needsSetup) -> tears down VPN and clears nodes.
        await roomController.disconnect();
        await Future<void>.delayed(Duration.zero);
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
