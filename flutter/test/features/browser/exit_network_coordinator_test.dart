import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_library_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab_state.dart';
import 'package:tunn_app/features/browser/presentation/exit_network_coordinator.dart';

import 'browser_test_support.dart';

class _FakeSystemVpnService implements SystemVpnService {
  _FakeSystemVpnService(this.currentState);

  SystemVpnSnapshot currentState;
  Future<SystemVpnSnapshot> Function(SystemVpnStartConfig config)? onStart;
  Future<SystemVpnSnapshot> Function(String nodeName)? onSetExit;
  Future<void> Function(String policy)? onSetRoutePolicy;
  final List<String> setRoutePolicyCalls = <String>[];
  final StreamController<SystemVpnSnapshot> _controller =
      StreamController<SystemVpnSnapshot>.broadcast();

  void emit(SystemVpnSnapshot snapshot) {
    currentState = snapshot;
    _controller.add(snapshot);
  }

  Future<void> close() => _controller.close();

  @override
  Future<SystemVpnSnapshot> getState() async => currentState;

  @override
  Future<SystemVpnInstallResult> installProfile() async =>
      SystemVpnInstallResult.installed;

  @override
  Future<SystemVpnSnapshot> start(SystemVpnStartConfig config) async =>
      onStart != null ? onStart!(config) : currentState;

  @override
  Future<void> stop() async {
    currentState = const SystemVpnSnapshot(
      status: SystemVpnStatus.disconnected,
      profileInstalled: true,
    );
  }

  @override
  Future<void> updateNodes(List<Map<String, String>> nodes) async {}

  @override
  Future<SystemVpnSnapshot> setExit(String nodeName) async =>
      onSetExit != null ? onSetExit!(nodeName) : currentState;

  @override
  Future<void> setRoutePolicy(String policy) async {
    setRoutePolicyCalls.add(policy);
    if (onSetRoutePolicy != null) return onSetRoutePolicy!(policy);
  }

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

({
  BrowserProxyState proxyState,
  ExitNetworkCoordinator coordinator,
  _FakeSystemVpnService vpn,
})
_createHarness(SystemVpnSnapshot initial) {
  final proxyState = BrowserProxyState(
    startProxy: () async => testSocksEndpoint,
  );
  final tabState = BrowserTabState();
  final libraryState = BrowserLibraryState();
  final vpn = _FakeSystemVpnService(initial);
  final coordinator = ExitNetworkCoordinator(
    proxyState: proxyState,
    tabState: tabState,
    libraryState: libraryState,
    systemVpn: vpn,
  );
  return (proxyState: proxyState, coordinator: coordinator, vpn: vpn);
}

class _FakeSocksProxy implements BrowserSocksProxy {
  bool running = true;
  TunnSocksEndpoint? currentEndpoint = testSocksEndpoint;
  Future<String> Function(String nodeName)? onSetExitAsync;
  final List<String> exitCalls = <String>[];
  final List<String> routeCalls = <String>[];

  @override
  TunnSocksEndpoint? get endpoint => running ? currentEndpoint : null;

  @override
  bool get isRunning => running;

  @override
  TunnSocksEndpoint start({
    required String relay,
    required String user,
    required String keyPem,
    String relayHostKey = '',
    List<SocksNode> nodes = const [],
  }) {
    running = true;
    currentEndpoint ??= testSocksEndpoint;
    return currentEndpoint!;
  }

  @override
  void updateNodes(List<SocksNode> nodes) {}

  @override
  void setRewriteHosts(List<String> origins) {}

  @override
  Future<String> setExitAsync(String nodeName) {
    exitCalls.add(nodeName);
    if (onSetExitAsync != null) return onSetExitAsync!(nodeName);
    return Future<String>.value(nodeName.isEmpty ? 'idle' : 'direct-wan');
  }

  @override
  void setExitRoute(String route) {
    routeCalls.add(route);
  }

  @override
  TunnSocksEndpoint reset() => currentEndpoint ?? testSocksEndpoint;

  @override
  Future<TunnSocksEndpoint> resetAsync() async => reset();

  @override
  void stop() {
    running = false;
  }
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
          final proxy1 = _FakeSocksProxy();
          final pendingExit1 = Completer<String>();
          proxy1.onSetExitAsync = (node) => node == 'tokyo'
              ? pendingExit1.future
              : Future<String>.value('idle');

          final proxyState1 = BrowserProxyState(
            startProxy: () async => testSocksEndpoint,
          );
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
          expect(proxy1.exitCalls, ['tokyo']);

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
          final proxy2 = _FakeSocksProxy();
          final pendingExit2 = Completer<String>();
          proxy2.onSetExitAsync = (node) => node == 'tokyo'
              ? pendingExit2.future
              : Future<String>.value('idle');

          final proxyState2 = BrowserProxyState(
            startProxy: () async => testSocksEndpoint,
          );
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
          expect(proxy2.exitCalls, ['tokyo', '']);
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
          final vpn = _FakeSystemVpnService(
            const SystemVpnSnapshot(
              status: SystemVpnStatus.disconnected,
              profileInstalled: true,
            ),
          );
          final startCompleter = Completer<SystemVpnSnapshot>();
          vpn.onStart = (_) => startCompleter.future;

          final proxyState = BrowserProxyState(
            startProxy: () async => testSocksEndpoint,
          );
          final coordinator = ExitNetworkCoordinator(
            proxyState: proxyState,
            tabState: BrowserTabState(),
            libraryState: BrowserLibraryState(),
            systemVpn: vpn,
            buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
              relay: 'tunn.sh',
              user: 'tunn.sh',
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
}
