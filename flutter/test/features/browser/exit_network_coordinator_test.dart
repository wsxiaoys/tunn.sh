import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/presentation/browser_library_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab_state.dart';
import 'package:tunn_app/features/browser/presentation/exit_network_coordinator.dart';

import 'browser_test_support.dart';

class _FakeSystemVpnService implements SystemVpnService {
  _FakeSystemVpnService(this.currentState);

  SystemVpnSnapshot currentState;
  Future<SystemVpnSnapshot> Function(String nodeName)? onSetExit;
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
      currentState;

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

({
  BrowserProxyState proxyState,
  ExitNetworkCoordinator coordinator,
  _FakeSystemVpnService vpn,
}) _createHarness(SystemVpnSnapshot initial) {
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
          expect(observedStatuses, isNot(contains(BrowserExitStatus.connecting)));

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
}
