import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/presentation/browser_library_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab_state.dart';
import 'package:tunn_app/features/browser/presentation/exit_network_coordinator.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import '../../support/vpn_doubles.dart';
import 'browser_test_support.dart';

({
  BrowserProxyState proxyState,
  ExitNetworkCoordinator coordinator,
  FakeSystemVpnService vpn,
})
_createHarness(SystemVpnSnapshot initial) {
  final proxyState = BrowserProxyState();
  final tabState = BrowserTabState();
  final libraryState = BrowserLibraryState();
  final vpn = FakeSystemVpnService(currentState: initial);
  final coordinator = ExitNetworkCoordinator(
    proxyState: proxyState,
    tabState: tabState,
    libraryState: libraryState,
    systemVpn: vpn,
    startProxy: () async => testSocksEndpoint,
  );
  return (proxyState: proxyState, coordinator: coordinator, vpn: vpn);
}

void main() {
  group('ExitNetworkCoordinator live VPN exit status updates', () {
    test('updates directWan -> peerRelay immediately from native snapshot', () {
      fakeAsync((async) {
        final h = _createHarness(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo',
            exitStatus: 'direct-wan',
          ),
        );
        async.flushMicrotasks();

        expect(h.proxyState.exitNodeName, 'tokyo');
        expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);

        h.vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo',
            exitStatus: 'peer-relay',
          ),
        );
        async.flushMicrotasks();

        expect(h.proxyState.exitNodeName, 'tokyo');
        expect(h.proxyState.exitStatus, BrowserExitStatus.peerRelay);

        h.coordinator.dispose();
        unawaited(h.vpn.close());
        async.flushMicrotasks();
      });
    });

    test(
      'directWan -> idle -> directWan within 1s holds label with no connecting flash',
      () {
        fakeAsync((async) {
          final h = _createHarness(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          async.flushMicrotasks();

          final observedStatuses = <BrowserExitStatus>[];
          h.proxyState.addListener(() {
            observedStatuses.add(h.proxyState.exitStatus);
          });

          // Transient idle (e.g. Reset() on network roam) holds directWan.
          h.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'idle',
            ),
          );
          async.flushMicrotasks();
          expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);

          // Advance 600ms (< 1s): still held at directWan.
          async.elapse(const Duration(milliseconds: 600));
          expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);

          // Recovery arrives before 1s: cancels hold timer.
          h.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          async.flushMicrotasks();

          // Advance past the original 1s deadline: must stay directWan, never connecting.
          async.elapse(const Duration(seconds: 2));
          expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);
          expect(
            observedStatuses,
            isNot(contains(BrowserExitStatus.connecting)),
          );

          h.coordinator.dispose();
          unawaited(h.vpn.close());
          async.flushMicrotasks();
        });
      },
    );

    test('directWan -> idle longer than 1s degrades to connecting', () {
      fakeAsync((async) {
        final h = _createHarness(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo',
            exitStatus: 'direct-wan',
          ),
        );
        async.flushMicrotasks();

        h.vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo',
            exitStatus: 'idle',
          ),
        );
        async.flushMicrotasks();
        expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);

        // Just before 1s: still held.
        async.elapse(const Duration(milliseconds: 999));
        expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);

        // At 1s: degrades to connecting.
        async.elapse(const Duration(milliseconds: 1));
        expect(h.proxyState.exitStatus, BrowserExitStatus.connecting);

        h.coordinator.dispose();
        unawaited(h.vpn.close());
        async.flushMicrotasks();
      });
    });

    test('idle hold timer is cancelled on disconnect and node change', () {
      fakeAsync((async) {
        final h = _createHarness(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo',
            exitStatus: 'direct-wan',
          ),
        );
        async.flushMicrotasks();

        h.vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo',
            exitStatus: 'idle',
          ),
        );
        async.flushMicrotasks();

        // Disconnect before 1s cancels timer and moves cleanly to off.
        h.vpn.emit(
          const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
          ),
        );
        async.flushMicrotasks();
        expect(h.proxyState.exitStatus, BrowserExitStatus.off);

        async.elapse(const Duration(seconds: 2));
        expect(h.proxyState.exitStatus, BrowserExitStatus.off);

        h.coordinator.dispose();
        unawaited(h.vpn.close());
        async.flushMicrotasks();
      });
    });

    test(
      'recovery via setExit RPC cancels armed idle hold timer so label stays active',
      () {
        fakeAsync((async) {
          final h = _createHarness(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
            ),
          );
          async.flushMicrotasks();

          final setExitCompleter = Completer<SystemVpnSnapshot>();
          h.vpn.onSetExit = (_) => setExitCompleter.future;

          // Start selecting 'tokyo' via RPC (reconcile is now in flight).
          unawaited(h.coordinator.selectExitNode('tokyo'));
          async.flushMicrotasks();

          // Native pushes active status, then transient idle -> arms 1s hold.
          h.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          async.flushMicrotasks();
          expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);

          h.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'idle',
            ),
          );
          async.flushMicrotasks();
          expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);

          // Advance 500ms (< 1s): still held.
          async.elapse(const Duration(milliseconds: 500));
          expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);

          // setExit RPC completes with active status -> _applyActiveVpnSnapshot
          // must cancel the armed idle-hold timer.
          setExitCompleter.complete(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          async.flushMicrotasks();
          expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);

          // At and after the original 1s deadline, label must remain active.
          async.elapse(const Duration(milliseconds: 500));
          expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);
          async.elapse(const Duration(seconds: 2));
          expect(h.proxyState.exitStatus, BrowserExitStatus.directWan);

          h.coordinator.dispose();
          unawaited(h.vpn.close());
          async.flushMicrotasks();
        });
      },
    );
  });

  group('ExitNetworkCoordinator routePolicy and mutation races', () {
    test(
      'connected VPN snapshot with canonical empty routePolicy clears prior non-empty policy while connecting preserves it',
      () {
        fakeAsync((async) {
          final h = _createHarness(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
              routePolicy: 'bypass:86',
            ),
          );
          h.coordinator.setExitRoute('bypass:86');
          async.flushMicrotasks();
          expect(h.proxyState.observed.vpnRoutePolicy, 'bypass:86');

          // Transient connecting snapshot without policy must NOT clobber cached policy.
          h.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connecting,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'idle',
            ),
          );
          async.flushMicrotasks();
          expect(h.proxyState.observed.vpnRoutePolicy, 'bypass:86');

          // Switch intent to Global ("") while native connected snapshot carries
          // canonical "" -> must clear observed policy back to "".
          h.coordinator.setExitRoute('');
          h.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
              // ignore: avoid_redundant_argument_values
              routePolicy: '',
            ),
          );
          async.flushMicrotasks();
          expect(h.proxyState.observed.vpnRoutePolicy, '');

          // Even if intent is still non-empty, a connected snapshot with "" must
          // update observed to "" and schedule reconciliation back to intent.
          h.coordinator.setExitRoute('bypass:86');
          async.flushMicrotasks();
          expect(h.proxyState.observed.vpnRoutePolicy, 'bypass:86');
          h.vpn.setRoutePolicyCalls.clear();

          final policyCompleter = Completer<void>();
          h.vpn.onSetRoutePolicy = (_) => policyCompleter.future;
          h.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
              // ignore: avoid_redundant_argument_values
              routePolicy: '',
            ),
          );
          async.flushMicrotasks();
          expect(h.proxyState.observed.vpnRoutePolicy, '');
          expect(h.vpn.setRoutePolicyCalls, ['bypass:86']);

          policyCompleter.complete();
          async.flushMicrotasks();
          expect(h.proxyState.observed.vpnRoutePolicy, 'bypass:86');

          h.coordinator.dispose();
          unawaited(h.vpn.close());
          async.flushMicrotasks();
        });
      },
    );

    test(
      'clearExitSelection preempts in-flight SOCKS exit transition without stale overwrite when proxy stops or stays running',
      () {
        fakeAsync((async) {
          // Case 1: Proxy stops/restarts after clearExitSelection before stale RPC completes.
          final proxy1 = FakeSocksProxy(initialEndpoint: testSocksEndpoint);
          final pendingExit1 = Completer<String>();
          proxy1.onSetExitAsync = (node) => node == 'tokyo'
              ? pendingExit1.future
              : Future<String>.value('idle');

          final proxyState1 = BrowserProxyState();
          final coord1 = ExitNetworkCoordinator(
            proxyState: proxyState1,
            tabState: BrowserTabState(),
            libraryState: BrowserLibraryState(),
            socksProxy: proxy1,
          );

          String? firstResult = 'unset';
          unawaited(
            coord1.selectExitNode('tokyo').then((value) => firstResult = value),
          );
          async.flushMicrotasks();
          expect(proxy1.exitUpdates, ['tokyo']);

          // Proxy stopped (e.g. relay/identity changed) + clearExitSelection.
          proxy1.stop();
          coord1.clearExitSelection();
          async.flushMicrotasks();

          expect(firstResult, isNull);
          expect(proxyState1.exitNodeName, isNull);
          expect(proxyState1.observed.socksActiveExit, isNull);
          expect(proxyState1.exitStatus, BrowserExitStatus.off);

          // Late stale completion from old proxy must NOT overwrite cleared state.
          pendingExit1.complete('direct-wan');
          async.flushMicrotasks();
          expect(proxyState1.exitNodeName, isNull);
          expect(proxyState1.observed.socksActiveExit, isNull);
          expect(proxyState1.exitStatus, BrowserExitStatus.off);
          coord1.dispose();

          // Case 2: Proxy stays running on the same endpoint -> late completion
          // triggers reconciliation to clear the live proxy back to "".
          final proxy2 = FakeSocksProxy(initialEndpoint: testSocksEndpoint);
          final pendingExit2 = Completer<String>();
          proxy2.onSetExitAsync = (node) => node == 'tokyo'
              ? pendingExit2.future
              : Future<String>.value('idle');

          final proxyState2 = BrowserProxyState();
          final coord2 = ExitNetworkCoordinator(
            proxyState: proxyState2,
            tabState: BrowserTabState(),
            libraryState: BrowserLibraryState(),
            socksProxy: proxy2,
          );

          String? secondResult = 'unset';
          unawaited(
            coord2
                .selectExitNode('tokyo')
                .then((value) => secondResult = value),
          );
          async.flushMicrotasks();

          coord2.clearExitSelection();
          async.flushMicrotasks();
          expect(secondResult, isNull);
          expect(proxyState2.exitNodeName, isNull);
          expect(proxyState2.exitStatus, BrowserExitStatus.off);

          pendingExit2.complete('direct-wan');
          async.flushMicrotasks();
          expect(proxy2.exitUpdates, ['tokyo', '']);
          expect(proxyState2.exitNodeName, isNull);
          expect(proxyState2.observed.socksActiveExit, isNull);
          expect(proxyState2.exitStatus, BrowserExitStatus.off);
          coord2.dispose();
        });
      },
    );

    test(
      'clearExitSelection advances intentVersion during in-flight VPN setExit so stale errors do not overwrite',
      () {
        fakeAsync((async) {
          final h = _createHarness(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          async.flushMicrotasks();

          final clearCompleter = Completer<SystemVpnSnapshot>();
          h.vpn.onSetExit = (_) => clearCompleter.future;

          // Start clearing exit via RPC; fail it later after external clearExitSelection.
          String? rpcResult = 'unset';
          unawaited(
            h.coordinator.selectExitNode(null).then((v) => rpcResult = v),
          );
          async.flushMicrotasks();

          h.coordinator.clearExitSelection();
          async.flushMicrotasks();
          expect(rpcResult, isNull);
          expect(h.proxyState.exitNodeName, isNull);

          // Stale failure from the superseded clear RPC must not restore 'tokyo'.
          clearCompleter.completeError(StateError('stale setExit error'));
          async.flushMicrotasks();
          expect(h.proxyState.exitNodeName, isNull);
          expect(h.proxyState.observed.vpnActiveExit, isNull);
          expect(h.proxyState.exitStatus, BrowserExitStatus.off);

          h.coordinator.dispose();
          unawaited(h.vpn.close());
          async.flushMicrotasks();
        });
      },
    );

    test(
      'hydratePersisted racing with in-flight VPN start respects live intent and syncs hydrated route without clobbering',
      () {
        fakeAsync((async) {
          final vpn = FakeSystemVpnService(
            currentState: const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: true,
            ),
          );
          final startCompleter = Completer<SystemVpnSnapshot>();
          vpn.onStart = (_) => startCompleter.future;

          final proxyState = BrowserProxyState();
          final coordinator = ExitNetworkCoordinator(
            proxyState: proxyState,
            tabState: BrowserTabState(),
            libraryState: BrowserLibraryState(),
            systemVpn: vpn,
            buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
              relay: 'tunn.sh',
              keyPem: 'KEY',
              relayHostKey: 'HK',
              nodes: const [],
              exitNode: exitNode,
              routePolicy: proxyState.exitRoute,
            ),
          );
          async.flushMicrotasks();

          // User starts VPN before loadPersisted() finishes.
          String? toggleErr = 'unset';
          unawaited(coordinator.toggleVpnMode(true).then((v) => toggleErr = v));
          async.flushMicrotasks();
          expect(proxyState.vpnModeEnabled, isTrue);

          // Late persisted hydration arrives with stale vpnModeEnabled=false and route 'bypass:86'.
          coordinator.hydratePersisted(
            exitRoute: 'bypass:86',
            vpnModeEnabled: false,
          );
          async.flushMicrotasks();

          // Live VPN intent must NOT be overwritten to false.
          expect(proxyState.vpnModeEnabled, isTrue);
          expect(proxyState.exitRoute, 'bypass:86');

          // Complete VPN start; reconciler must keep VPN enabled and push 'bypass:86'.
          startCompleter.complete(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              // ignore: avoid_redundant_argument_values
              routePolicy: '',
            ),
          );
          async.flushMicrotasks();
          expect(toggleErr, isNull);
          expect(proxyState.vpnModeEnabled, isTrue);
          expect(proxyState.exitRoute, 'bypass:86');
          expect(proxyState.observed.vpnRoutePolicy, 'bypass:86');
          expect(vpn.setRoutePolicyCalls, contains('bypass:86'));

          // Explicit user setExitRoute must not be overwritten by another late hydratePersisted.
          coordinator.setExitRoute('only:86');
          async.flushMicrotasks();
          coordinator.hydratePersisted(
            exitRoute: 'bypass:86',
            vpnModeEnabled: false,
          );
          async.flushMicrotasks();
          expect(proxyState.exitRoute, 'only:86');
          expect(proxyState.vpnModeEnabled, isTrue);

          coordinator.dispose();
          unawaited(vpn.close());
          async.flushMicrotasks();
        });
      },
    );
  });

  group('ExitNetworkCoordinator VPN updateNodes deduplication', () {
    test(
      'skips redundant updateNodes IPC on unchanged refreshes and sends on diff, restart, or retry after error',
      () {
        fakeAsync((async) {
          final h = _createHarness(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          async.flushMicrotasks();

          const initialNodes = <RoomNode>[
            RoomNode(
              name: 'tokyo',
              status: NodeStatus.online,
              relay: true,
              hostKey: 'ssh-ed25519 TOKYO-1',
            ),
            RoomNode(
              name: 'london',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 LONDON-1',
            ),
          ];

          // Hydrated running VPN receives initial node sync once.
          h.coordinator.onNodesUpdated(initialNodes);
          async.flushMicrotasks();
          expect(h.vpn.updateNodesCalls, hasLength(1));

          // Identical refresh (and non-wire field change like NodeStatus/relay)
          // must NOT wake up PacketTunnel / Android VPN via updateNodes.
          h.coordinator.onNodesUpdated(initialNodes);
          h.coordinator.onNodesUpdated(const <RoomNode>[
            RoomNode(
              name: 'tokyo',
              status: NodeStatus.offline,
              hostKey: 'ssh-ed25519 TOKYO-1',
            ),
            RoomNode(
              name: 'london',
              status: NodeStatus.online,
              relay: true,
              hostKey: 'ssh-ed25519 LONDON-1',
            ),
          ]);
          async.flushMicrotasks();
          expect(h.vpn.updateNodesCalls, hasLength(1));

          // Host-key rotation or membership change pushes exactly one update.
          const rotatedNodes = <RoomNode>[
            RoomNode(
              name: 'tokyo',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 TOKYO-2',
            ),
            RoomNode(
              name: 'london',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 LONDON-1',
            ),
          ];
          h.coordinator.onNodesUpdated(rotatedNodes);
          async.flushMicrotasks();
          expect(h.vpn.updateNodesCalls, hasLength(2));
          expect(h.vpn.updateNodesCalls.last, [
            {'name': 'tokyo', 'host_key': 'ssh-ed25519 TOKYO-2'},
            {'name': 'london', 'host_key': 'ssh-ed25519 LONDON-1'},
          ]);

          // Failed updateNodes resets dedup cache so the next refresh retries.
          h.vpn.onUpdateNodes = (_) =>
              Future<void>.error(StateError('ipc err'));
          const addedNodes = <RoomNode>[
            RoomNode(
              name: 'tokyo',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 TOKYO-2',
            ),
            RoomNode(
              name: 'london',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 LONDON-1',
            ),
            RoomNode(
              name: 'gpu',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 GPU-1',
            ),
          ];
          h.coordinator.onNodesUpdated(addedNodes);
          async.flushMicrotasks();
          expect(h.vpn.updateNodesCalls, hasLength(3));

          h.vpn.onUpdateNodes = null;
          h.coordinator.onNodesUpdated(addedNodes);
          async.flushMicrotasks();
          expect(h.vpn.updateNodesCalls, hasLength(4));

          // Subsequent identical refresh after retry succeeds is suppressed.
          h.coordinator.onNodesUpdated(addedNodes);
          async.flushMicrotasks();
          expect(h.vpn.updateNodesCalls, hasLength(4));

          // OS disconnect + reconnect clears dedup cache so nodes re-sync once.
          h.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: true,
            ),
          );
          async.flushMicrotasks();
          h.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
            ),
          );
          async.flushMicrotasks();

          h.coordinator.onNodesUpdated(addedNodes);
          async.flushMicrotasks();
          expect(h.vpn.updateNodesCalls, hasLength(5));

          h.coordinator.dispose();
          unawaited(h.vpn.close());
          async.flushMicrotasks();
        });
      },
    );

    test(
      'VPN start seeds synced node baseline so unchanged refresh right after start is skipped',
      () {
        fakeAsync((async) {
          final vpn = FakeSystemVpnService(
            currentState: const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: true,
            ),
          );
          final proxyState = BrowserProxyState();
          final coordinator = ExitNetworkCoordinator(
            proxyState: proxyState,
            tabState: BrowserTabState(),
            libraryState: BrowserLibraryState(),
            systemVpn: vpn,
            buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
              relay: 'tunn.sh',
              keyPem: 'KEY',
              relayHostKey: 'HK',
              nodes: const [
                {'name': 'tokyo', 'host_key': 'ssh-ed25519 TOKYO-1'},
              ],
              exitNode: exitNode,
            ),
          );
          async.flushMicrotasks();

          unawaited(coordinator.toggleVpnMode(true));
          async.flushMicrotasks();
          expect(vpn.startCalls, hasLength(1));
          expect(vpn.updateNodesCalls, isEmpty);

          // Same nodes already passed to start(): no redundant updateNodes IPC.
          coordinator.onNodesUpdated(const <RoomNode>[
            RoomNode(
              name: 'tokyo',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 TOKYO-1',
            ),
          ]);
          async.flushMicrotasks();
          expect(vpn.updateNodesCalls, isEmpty);

          // Stopping and restarting with the same nodes still skips unchanged,
          // while a real change pushes once.
          coordinator.onNodesUpdated(const <RoomNode>[
            RoomNode(
              name: 'tokyo',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 TOKYO-1',
            ),
            RoomNode(
              name: 'gpu',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 GPU-1',
            ),
          ]);
          async.flushMicrotasks();
          expect(vpn.updateNodesCalls, hasLength(1));

          coordinator.dispose();
          unawaited(vpn.close());
          async.flushMicrotasks();
        });
      },
    );
  });

  group('ExitNetworkCoordinator VPN connected side-effect rollback', () {
    test(
      'OS disconnect during in-flight setRoutePolicy rolls back on both success and error without restarting VPN',
      () {
        fakeAsync((async) {
          // Case 1: RPC succeeds after OS disconnect with existing vpnLastError.
          final h1 = _createHarness(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          async.flushMicrotasks();

          final policyCompleter1 = Completer<void>();
          h1.vpn.onSetRoutePolicy = (_) => policyCompleter1.future;
          h1.coordinator.setExitRoute('bypass:86');
          async.flushMicrotasks();
          expect(h1.vpn.setRoutePolicyCalls, ['bypass:86']);

          h1.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: true,
              lastError: 'os revoked tunnel',
            ),
          );
          async.flushMicrotasks();
          policyCompleter1.complete();
          async.flushMicrotasks();

          expect(h1.proxyState.vpnModeEnabled, isFalse);
          expect(h1.proxyState.exitNodeName, isNull);
          expect(h1.proxyState.observed.vpnLastError, 'os revoked tunnel');
          expect(h1.vpn.startCalls, isEmpty);

          h1.coordinator.dispose();
          unawaited(h1.vpn.close());
          async.flushMicrotasks();

          // Case 2: RPC rejects after OS disconnect with no snapshot lastError ->
          // falls back to formatted RPC error and rolls back without restarting.
          final h2 = _createHarness(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          async.flushMicrotasks();

          final policyCompleter2 = Completer<void>();
          h2.vpn.onSetRoutePolicy = (_) => policyCompleter2.future;
          h2.coordinator.setExitRoute('only:86');
          async.flushMicrotasks();

          h2.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: true,
            ),
          );
          async.flushMicrotasks();
          policyCompleter2.completeError(StateError('policy ipc broken'));
          async.flushMicrotasks();

          expect(h2.proxyState.vpnModeEnabled, isFalse);
          expect(h2.proxyState.exitNodeName, isNull);
          expect(
            h2.proxyState.observed.vpnLastError,
            contains('policy ipc broken'),
          );
          expect(h2.vpn.startCalls, isEmpty);

          h2.coordinator.dispose();
          unawaited(h2.vpn.close());
          async.flushMicrotasks();
        });
      },
    );

    test(
      'OS disconnect during in-flight setRewriteHosts rolls back on both success and error, while running error keeps VPN enabled',
      () {
        fakeAsync((async) {
          // Case 1: OS disconnects while setRewriteHosts is in flight, then RPC resolves.
          final h1 = _createHarness(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          final rewriteCompleter1 = Completer<void>();
          h1.vpn.onSetRewriteHosts = (_) => rewriteCompleter1.future;
          async.flushMicrotasks();
          expect(h1.vpn.setRewriteHostsCalls, hasLength(1));

          h1.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: true,
              lastError: 'tunnel crashed',
            ),
          );
          async.flushMicrotasks();
          rewriteCompleter1.complete();
          async.flushMicrotasks();

          expect(h1.proxyState.vpnModeEnabled, isFalse);
          expect(h1.proxyState.exitNodeName, isNull);
          expect(h1.proxyState.observed.vpnLastError, 'tunnel crashed');
          expect(h1.proxyState.observed.rewriteHostsSyncedForVpn, isFalse);
          expect(h1.vpn.startCalls, isEmpty);

          h1.coordinator.dispose();
          unawaited(h1.vpn.close());
          async.flushMicrotasks();

          // Case 2: OS disconnects while setRewriteHosts is in flight, then RPC rejects.
          final h2 = _createHarness(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          final rewriteCompleter2 = Completer<void>();
          h2.vpn.onSetRewriteHosts = (_) => rewriteCompleter2.future;
          async.flushMicrotasks();
          expect(h2.vpn.setRewriteHostsCalls, hasLength(1));

          h2.vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: true,
            ),
          );
          async.flushMicrotasks();
          rewriteCompleter2.completeError(StateError('rewrite ipc broken'));
          async.flushMicrotasks();

          expect(h2.proxyState.vpnModeEnabled, isFalse);
          expect(
            h2.proxyState.observed.vpnLastError,
            contains('rewrite ipc broken'),
          );
          expect(h2.vpn.startCalls, isEmpty);

          h2.coordinator.dispose();
          unawaited(h2.vpn.close());
          async.flushMicrotasks();

          // Case 3: setRewriteHosts rejects while VPN remains running ->
          // keeps VPN enabled (no disconnect rollback).
          final h3 = _createHarness(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          h3.vpn.onSetRewriteHosts = (_) =>
              Future<void>.error(StateError('transient rewrite err'));
          async.flushMicrotasks();

          expect(h3.proxyState.vpnModeEnabled, isTrue);
          expect(h3.proxyState.observed.isVpnRunning, isTrue);
          expect(h3.proxyState.observed.rewriteHostsSyncedForVpn, isFalse);

          h3.coordinator.dispose();
          unawaited(h3.vpn.close());
          async.flushMicrotasks();
        });
      },
    );
  });

  group('ExitNetworkCoordinator VPN revocation & profile-deletion recovery', () {
    test(
      'active revocation snapshot (profileInstalled: false) clears latched profileInstalled and prompts install on next toggle',
      () {
        fakeAsync((async) {
          final vpn = FakeSystemVpnService(
            currentState: const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: 'tokyo',
              exitStatus: 'direct-wan',
            ),
          );
          final proxyState = BrowserProxyState();
          final coordinator = ExitNetworkCoordinator(
            proxyState: proxyState,
            tabState: BrowserTabState(),
            libraryState: BrowserLibraryState(),
            systemVpn: vpn,
            buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
              relay: 'tunn.sh',
              keyPem: 'KEY',
              relayHostKey: 'HK',
              nodes: const [],
              exitNode: exitNode,
            ),
          );
          async.flushMicrotasks();

          expect(proxyState.vpnModeEnabled, isTrue);
          expect(proxyState.vpnProfileInstalled, isTrue);

          // Native revokes VPN permission (Android onRevoke / iOS profile deleted).
          vpn.emit(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: false,
            ),
          );
          async.flushMicrotasks();

          expect(proxyState.vpnModeEnabled, isFalse);
          expect(proxyState.vpnProfileInstalled, isFalse);
          expect(proxyState.exitNodeName, isNull);

          // Next user toggle must run installProfile() before start().
          String? err = 'unset';
          unawaited(coordinator.toggleVpnMode(true).then((v) => err = v));
          async.flushMicrotasks();

          expect(err, isNull);
          expect(vpn.installCalls, 1);
          expect(vpn.startCalls, hasLength(1));
          expect(proxyState.vpnModeEnabled, isTrue);
          expect(proxyState.vpnProfileInstalled, isTrue);
          expect(proxyState.observed.isVpnConnected, isTrue);

          coordinator.dispose();
          unawaited(vpn.close());
          async.flushMicrotasks();
        });
      },
    );

    test(
      'idle preemption (start throws not_installed) auto-reinstalls and connects in a single tap',
      () {
        fakeAsync((async) {
          final vpn = FakeSystemVpnService(
            currentState: const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: true,
            ),
          );
          var firstStart = true;
          vpn.onStart = (config) async {
            if (firstStart) {
              firstStart = false;
              vpn.emit(
                const SystemVpnSnapshot(
                  status: SystemVpnStatus.disconnected,
                  profileInstalled: false,
                ),
              );
              throw const SystemVpnProfileNotInstalledException(
                'VPN permission has not been granted.',
              );
            }
            return SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
              exitNodeName: config.exitNode.isEmpty ? null : config.exitNode,
              exitStatus: config.exitNode.isEmpty ? '' : 'direct-wan',
              routePolicy: config.routePolicy,
            );
          };

          final proxyState = BrowserProxyState();
          final coordinator = ExitNetworkCoordinator(
            proxyState: proxyState,
            tabState: BrowserTabState(),
            libraryState: BrowserLibraryState(),
            systemVpn: vpn,
            buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
              relay: 'tunn.sh',
              keyPem: 'KEY',
              relayHostKey: 'HK',
              nodes: const [],
              exitNode: exitNode,
            ),
          );
          async.flushMicrotasks();

          expect(proxyState.vpnProfileInstalled, isTrue);
          expect(proxyState.vpnModeEnabled, isFalse);

          String? err = 'unset';
          unawaited(coordinator.toggleVpnMode(true).then((v) => err = v));
          async.flushMicrotasks();

          expect(err, isNull);
          expect(vpn.installCalls, 1);
          expect(vpn.startCalls, hasLength(2));
          expect(proxyState.vpnModeEnabled, isTrue);
          expect(proxyState.vpnProfileInstalled, isTrue);
          expect(proxyState.observed.isVpnConnected, isTrue);
          expect(proxyState.observed.vpnLastError, isNull);

          coordinator.dispose();
          unawaited(vpn.close());
          async.flushMicrotasks();
        });
      },
    );

    test(
      'idle preemption stops cleanly without looping when user declines OS VPN consent',
      () {
        fakeAsync((async) {
          final vpn = FakeSystemVpnService(
            currentState: const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: true,
            ),
            installResult: SystemVpnInstallResult.denied,
          );
          vpn.onStart = (_) async {
            throw const SystemVpnProfileNotInstalledException(
              'VPN permission has not been granted.',
            );
          };

          final proxyState = BrowserProxyState();
          final coordinator = ExitNetworkCoordinator(
            proxyState: proxyState,
            tabState: BrowserTabState(),
            libraryState: BrowserLibraryState(),
            systemVpn: vpn,
            buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
              relay: 'tunn.sh',
              keyPem: 'KEY',
              relayHostKey: 'HK',
              nodes: const [],
              exitNode: exitNode,
            ),
          );
          async.flushMicrotasks();

          String? err = 'unset';
          unawaited(coordinator.toggleVpnMode(true).then((v) => err = v));
          async.flushMicrotasks();

          expect(err, isNull);
          expect(vpn.startCalls, hasLength(1));
          expect(vpn.installCalls, 1);
          expect(proxyState.vpnModeEnabled, isFalse);
          expect(proxyState.vpnProfileInstalled, isFalse);
          expect(proxyState.observed.vpnPermissionDenied, isTrue);

          coordinator.dispose();
          unawaited(vpn.close());
          async.flushMicrotasks();
        });
      },
    );

    test(
      'repeated not_installed within one toggle intent is bounded to 1 reinstall attempt and allows fresh retry on next toggle',
      () {
        fakeAsync((async) {
          final vpn = FakeSystemVpnService(
            currentState: const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: true,
            ),
          );
          var failNotInstalled = true;
          vpn.onStart = (config) async {
            if (failNotInstalled) {
              throw const SystemVpnProfileNotInstalledException(
                'VPN profile is not installed.',
              );
            }
            return const SystemVpnSnapshot(
              status: SystemVpnStatus.connected,
              profileInstalled: true,
            );
          };

          final proxyState = BrowserProxyState();
          final coordinator = ExitNetworkCoordinator(
            proxyState: proxyState,
            tabState: BrowserTabState(),
            libraryState: BrowserLibraryState(),
            systemVpn: vpn,
            buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
              relay: 'tunn.sh',
              keyPem: 'KEY',
              relayHostKey: 'HK',
              nodes: const [],
              exitNode: exitNode,
            ),
          );
          async.flushMicrotasks();

          // First toggle: start (not_installed) -> installProfile (1) -> start (not_installed) -> rollback.
          String? err1 = 'unset';
          unawaited(coordinator.toggleVpnMode(true).then((v) => err1 = v));
          async.flushMicrotasks();

          expect(err1, contains('VPN profile is not installed.'));
          expect(vpn.installCalls, 1);
          expect(vpn.startCalls, hasLength(2));
          expect(proxyState.vpnModeEnabled, isFalse);
          expect(proxyState.vpnProfileInstalled, isFalse);

          // Second toggle (new intent version) gets a fresh install + start attempt and succeeds.
          failNotInstalled = false;
          String? err2 = 'unset';
          unawaited(coordinator.toggleVpnMode(true).then((v) => err2 = v));
          async.flushMicrotasks();

          expect(err2, isNull);
          expect(vpn.installCalls, 2);
          expect(vpn.startCalls, hasLength(3));
          expect(proxyState.vpnModeEnabled, isTrue);
          expect(proxyState.vpnProfileInstalled, isTrue);
          expect(proxyState.observed.isVpnConnected, isTrue);

          coordinator.dispose();
          unawaited(vpn.close());
          async.flushMicrotasks();
        });
      },
    );

    test(
      'stale initial _hydrateVpnState(profileInstalled: false) does not clobber user-initiated installProfile()',
      () {
        fakeAsync((async) {
          final pendingHydrate = Completer<SystemVpnSnapshot>();
          final vpn = FakeSystemVpnService()..pendingGetState = pendingHydrate;

          final proxyState = BrowserProxyState();
          final coordinator = ExitNetworkCoordinator(
            proxyState: proxyState,
            tabState: BrowserTabState(),
            libraryState: BrowserLibraryState(),
            systemVpn: vpn,
            buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
              relay: 'tunn.sh',
              keyPem: 'KEY',
              relayHostKey: 'HK',
              nodes: const [],
              exitNode: exitNode,
            ),
          );
          async.flushMicrotasks();

          // User toggles VPN ON before initial getState() resolves.
          String? err = 'unset';
          unawaited(coordinator.toggleVpnMode(true).then((v) => err = v));
          async.flushMicrotasks();

          expect(err, isNull);
          expect(vpn.installCalls, 1);
          expect(proxyState.vpnProfileInstalled, isTrue);
          expect(proxyState.observed.isVpnConnected, isTrue);

          // Now the stale constructor getState() resolves with profileInstalled: false.
          pendingHydrate.complete(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: false,
            ),
          );
          async.flushMicrotasks();

          // Must preserve vpnProfileInstalled: true (Trap 1 invariant).
          expect(proxyState.vpnProfileInstalled, isTrue);
          expect(proxyState.observed.vpnHydrated, isTrue);

          coordinator.dispose();
          unawaited(vpn.close());
          async.flushMicrotasks();
        });
      },
    );
  });
}
