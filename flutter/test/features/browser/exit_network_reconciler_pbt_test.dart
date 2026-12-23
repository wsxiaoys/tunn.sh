import 'dart:async';
import 'dart:math';

import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_library_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab_state.dart';
import 'package:tunn_app/features/browser/presentation/exit_network_coordinator.dart';
import 'package:tunn_app/features/browser/presentation/exit_network_reconciler.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import '../../support/core_doubles.dart';
import 'browser_test_support.dart';

enum _PendingOpKind {
  vpnGetState,
  vpnInstall,
  vpnStart,
  vpnStop,
  vpnSetExit,
  vpnSetRoutePolicy,
  vpnSetRewriteHosts,
  socksSetExit,
  proxyStart,
}

class _PendingOp {
  _PendingOp({
    required this.id,
    required this.kind,
    required this.detail,
    required this.completeOk,
    required this.completeErr,
  });

  final int id;
  final _PendingOpKind kind;
  final String detail;
  final void Function() completeOk;
  final void Function(Object error) completeErr;
}

/// Controllable SystemVpnService that tracks actual backend state, gates every
/// async call via completers, and detects overlapping conflicting VPN mutations.
class _PbtSystemVpnService implements SystemVpnService {
  _PbtSystemVpnService({
    required this.pendingOps,
    required this.nextOpId,
    required this.onOverlap,
  });

  final List<_PendingOp> pendingOps;
  final int Function() nextOpId;
  final void Function(String message) onOverlap;

  final StreamController<SystemVpnSnapshot> _controller =
      StreamController<SystemVpnSnapshot>.broadcast();

  // Simulated native tunnel state.
  bool profileInstalled = false;
  SystemVpnStatus status = SystemVpnStatus.disconnected;
  String? exitNode;
  String exitStatus = '';
  String routePolicy = '';
  List<String> rewriteHosts = const <String>[];

  // Concurrency tracking for conflicting VPN mutations.
  int inFlightMutations = 0;
  final List<String> activeMutationNames = <String>[];

  SystemVpnSnapshot get currentSnapshot => SystemVpnSnapshot(
    status: status,
    profileInstalled: profileInstalled,
    exitNodeName: exitNode,
    exitStatus: exitStatus,
    routePolicy: routePolicy,
  );

  void emitSnapshot(SystemVpnSnapshot snapshot) {
    profileInstalled = snapshot.profileInstalled || profileInstalled;
    status = snapshot.status;
    if (status == SystemVpnStatus.disconnected ||
        status == SystemVpnStatus.invalid) {
      exitNode = null;
      exitStatus = '';
      routePolicy = '';
    } else {
      if (snapshot.exitNodeName != null) {
        exitNode = snapshot.exitNodeName;
      }
      exitStatus = snapshot.exitStatus;
      if (snapshot.routePolicy.isNotEmpty) {
        routePolicy = snapshot.routePolicy;
      }
    }
    if (!_controller.isClosed) {
      _controller.add(snapshot);
    }
  }

  void _enterMutation(String label) {
    inFlightMutations += 1;
    activeMutationNames.add(label);
    if (inFlightMutations > 1) {
      onOverlap(
        'Overlapping VPN mutations: ${activeMutationNames.join(', ')}',
      );
    }
  }

  void _exitMutation(String label) {
    inFlightMutations -= 1;
    activeMutationNames.remove(label);
  }

  Future<void> close() => _controller.close();

  @override
  Future<SystemVpnSnapshot> getState() {
    final completer = Completer<SystemVpnSnapshot>();
    pendingOps.add(
      _PendingOp(
        id: nextOpId(),
        kind: _PendingOpKind.vpnGetState,
        detail: 'getState',
        completeOk: () {
          if (!completer.isCompleted) completer.complete(currentSnapshot);
        },
        completeErr: (err) {
          if (!completer.isCompleted) completer.completeError(err);
        },
      ),
    );
    return completer.future;
  }

  @override
  Future<SystemVpnInstallResult> installProfile() {
    _enterMutation('installProfile');
    final completer = Completer<SystemVpnInstallResult>();
    pendingOps.add(
      _PendingOp(
        id: nextOpId(),
        kind: _PendingOpKind.vpnInstall,
        detail: 'installProfile',
        completeOk: () {
          _exitMutation('installProfile');
          profileInstalled = true;
          if (!completer.isCompleted) {
            completer.complete(SystemVpnInstallResult.installed);
          }
        },
        completeErr: (err) {
          _exitMutation('installProfile');
          if (!completer.isCompleted) completer.completeError(err);
        },
      ),
    );
    return completer.future;
  }

  @override
  Future<SystemVpnSnapshot> start(SystemVpnStartConfig config) {
    final label = 'start(${config.exitNode})';
    _enterMutation(label);
    final completer = Completer<SystemVpnSnapshot>();
    pendingOps.add(
      _PendingOp(
        id: nextOpId(),
        kind: _PendingOpKind.vpnStart,
        detail: label,
        completeOk: () {
          _exitMutation(label);
          profileInstalled = true;
          status = SystemVpnStatus.connected;
          exitNode = config.exitNode.isEmpty ? null : config.exitNode;
          exitStatus = exitNode != null ? 'direct-wan' : '';
          routePolicy = config.routePolicy;
          rewriteHosts = List<String>.of(config.rewriteHosts);
          if (!completer.isCompleted) completer.complete(currentSnapshot);
        },
        completeErr: (err) {
          _exitMutation(label);
          if (!completer.isCompleted) completer.completeError(err);
        },
      ),
    );
    return completer.future;
  }

  @override
  Future<void> stop() {
    _enterMutation('stop');
    final completer = Completer<void>();
    pendingOps.add(
      _PendingOp(
        id: nextOpId(),
        kind: _PendingOpKind.vpnStop,
        detail: 'stop',
        completeOk: () {
          _exitMutation('stop');
          status = SystemVpnStatus.disconnected;
          exitNode = null;
          exitStatus = '';
          routePolicy = '';
          if (!completer.isCompleted) completer.complete();
        },
        completeErr: (err) {
          _exitMutation('stop');
          if (!completer.isCompleted) completer.completeError(err);
        },
      ),
    );
    return completer.future;
  }

  @override
  Future<void> updateNodes(List<Map<String, String>> nodes) async {}

  @override
  Future<SystemVpnSnapshot> setExit(String nodeName) {
    final label = 'setExit($nodeName)';
    _enterMutation(label);
    final completer = Completer<SystemVpnSnapshot>();
    pendingOps.add(
      _PendingOp(
        id: nextOpId(),
        kind: _PendingOpKind.vpnSetExit,
        detail: label,
        completeOk: () {
          _exitMutation(label);
          if (status.isActive) {
            exitNode = nodeName.isEmpty ? null : nodeName;
            exitStatus = exitNode != null ? 'direct' : '';
          }
          if (!completer.isCompleted) completer.complete(currentSnapshot);
        },
        completeErr: (err) {
          _exitMutation(label);
          if (!completer.isCompleted) completer.completeError(err);
        },
      ),
    );
    return completer.future;
  }

  @override
  Future<void> setRoutePolicy(String policy) {
    final label = 'setRoutePolicy($policy)';
    _enterMutation(label);
    final completer = Completer<void>();
    pendingOps.add(
      _PendingOp(
        id: nextOpId(),
        kind: _PendingOpKind.vpnSetRoutePolicy,
        detail: label,
        completeOk: () {
          _exitMutation(label);
          if (status.isActive) {
            routePolicy = policy;
          }
          if (!completer.isCompleted) completer.complete();
        },
        completeErr: (err) {
          _exitMutation(label);
          if (!completer.isCompleted) completer.completeError(err);
        },
      ),
    );
    return completer.future;
  }

  @override
  Future<void> setRewriteHosts(List<String> origins) {
    final snapshotOrigins = List<String>.of(origins);
    final label = 'setRewriteHosts(${snapshotOrigins.join('|')})';
    _enterMutation(label);
    final completer = Completer<void>();
    pendingOps.add(
      _PendingOp(
        id: nextOpId(),
        kind: _PendingOpKind.vpnSetRewriteHosts,
        detail: label,
        completeOk: () {
          _exitMutation(label);
          if (status.isActive) {
            rewriteHosts = snapshotOrigins;
          }
          if (!completer.isCompleted) completer.complete();
        },
        completeErr: (err) {
          _exitMutation(label);
          if (!completer.isCompleted) completer.completeError(err);
        },
      ),
    );
    return completer.future;
  }

  @override
  Future<String?> configureTunnelDebugLog({required bool enabled}) async =>
      null;

  @override
  Future<void> clearTunnelDebugLog() async {}

  @override
  Stream<SystemVpnSnapshot> get stateStream => _controller.stream;
}

Future<void> _pumpMicrotasks([int turns = 10]) async {
  for (var i = 0; i < turns; i++) {
    await Future<void>.microtask(() {});
  }
}

void main() {
  const seedCount = 100;
  const stepsPerSeed = 80;

  group('planNextNetworkAction pure planner PBT ($seedCount seeds x $stepsPerSeed steps)', () {
    test('always converges in bounded steps with strict priority ordering', () {
      const exitCandidates = <String?>[null, 'node-a', 'node-b', 'Node-A'];
      const routeCandidates = <String>['', 'bypass:86', 'only:86'];

      for (var seed = 0; seed < seedCount; seed++) {
        final rng = Random(seed);
        final hasSystemVpn = rng.nextBool();
        final hasSocksProxy = rng.nextBool();
        var isSocksRunning = hasSocksProxy && rng.nextBool();
        var intent = NetworkIntent.initial;
        var observed = NetworkObserved.initial;

        for (var step = 0; step < stepsPerSeed; step++) {
          // Mutate intent randomly.
          switch (rng.nextInt(4)) {
            case 0:
              intent = intent.copyWith(vpnEnabled: rng.nextBool());
            case 1:
              intent = intent.copyWith(
                exitNode: exitCandidates[rng.nextInt(exitCandidates.length)],
              );
            case 2:
              intent = intent.copyWith(
                exitRoute: routeCandidates[rng.nextInt(routeCandidates.length)],
              );
            case 3:
              observed = observed.copyWith(rewriteHostsSyncedForVpn: false);
          }

          // Drive planner to quiescence and assert bounded convergence (<= 6 steps).
          var transitions = 0;
          while (true) {
            final action = planNextNetworkAction(
              intent: intent,
              observed: observed,
              hasSystemVpn: hasSystemVpn,
              hasSocksProxy: hasSocksProxy,
              isSocksRunning: isSocksRunning,
            );
            if (action is NetworkNoopAction) {
              break;
            }
            transitions += 1;
            expect(
              transitions,
              lessThanOrEqualTo(6),
              reason:
                  'Seed $seed step $step: planner did not converge within 6 steps '
                  '(intent=$intent, observed=$observed, action=$action)',
            );

            switch (action) {
              case NetworkNoopAction():
                break;
              case InstallVpnProfileAction():
                expect(intent.vpnEnabled && hasSystemVpn, isTrue);
                expect(observed.vpnProfileInstalled, isFalse);
                observed = observed.copyWith(vpnProfileInstalled: true);
              case StartSystemVpnAction(:final exitNode, :final clearSocksExit):
                expect(observed.vpnProfileInstalled, isTrue);
                expect(observed.isVpnRunning, isFalse);
                if (clearSocksExit) {
                  observed = observed.copyWith(socksActiveExit: null);
                }
                observed = observed.copyWith(
                  vpnStatus: SystemVpnStatus.connected,
                  vpnActiveExit: normalizeExitNode(exitNode),
                  vpnRoutePolicy: intent.exitRoute,
                  rewriteHostsSyncedForVpn: false,
                );
              case StopSystemVpnAction():
                expect(hasSystemVpn && observed.isVpnRunning, isTrue);
                observed = observed.copyWith(
                  vpnStatus: SystemVpnStatus.disconnected,
                  vpnActiveExit: null,
                  vpnRoutePolicy: '',
                  rewriteHostsSyncedForVpn: false,
                );
              case SetVpnExitAction(:final nodeName):
                expect(observed.isVpnRunning, isTrue);
                observed = observed.copyWith(
                  vpnActiveExit: normalizeExitNode(nodeName),
                );
              case SetVpnRoutePolicyAction(:final routePolicy):
                expect(observed.isVpnRunning, isTrue);
                expect(
                  sameExitNode(intent.exitNode, observed.vpnActiveExit),
                  isTrue,
                );
                observed = observed.copyWith(vpnRoutePolicy: routePolicy);
              case SyncVpnRewriteHostsAction():
                expect(observed.isVpnConnected, isTrue);
                expect(
                  sameExitNode(intent.exitNode, observed.vpnActiveExit),
                  isTrue,
                );
                expect(observed.vpnRoutePolicy, intent.exitRoute);
                observed = observed.copyWith(rewriteHostsSyncedForVpn: true);
              case EnsureSocksProxyAction():
                expect(hasSocksProxy && !isSocksRunning, isTrue);
                expect(observed.isVpnRunning, isFalse);
                isSocksRunning = true;
              case SetSocksExitAction(:final nodeName):
                expect(hasSocksProxy && isSocksRunning, isTrue);
                expect(observed.isVpnRunning, isFalse);
                observed = observed.copyWith(
                  socksActiveExit: normalizeExitNode(nodeName),
                );
            }
          }

          // Verify converged postcondition.
          if (intent.vpnEnabled && hasSystemVpn) {
            expect(observed.vpnProfileInstalled, isTrue);
            expect(observed.isVpnRunning, isTrue);
            expect(
              sameExitNode(intent.exitNode, observed.vpnActiveExit),
              isTrue,
            );
            expect(observed.vpnRoutePolicy, intent.exitRoute);
            if (observed.isVpnConnected) {
              expect(observed.rewriteHostsSyncedForVpn, isTrue);
            }
          } else {
            if (hasSystemVpn) {
              expect(observed.isVpnRunning, isFalse);
            }
            if (hasSocksProxy) {
              if (intent.exitNode != null) {
                expect(isSocksRunning, isTrue);
                expect(
                  sameExitNode(intent.exitNode, observed.socksActiveExit),
                  isTrue,
                );
              } else if (isSocksRunning) {
                expect(observed.socksActiveExit, isNull);
              }
            }
          }
        }
      }
    });
  });

  group('ExitNetworkCoordinator stateful async PBT ($seedCount seeds x $stepsPerSeed steps)', () {
    test('enforces declarative convergence, single-flight safety, error recovery, and clean dispose', () async {
      const nodeNames = <String>['node-a', 'node-b', 'node-c'];
      const routes = <String>['', 'bypass:86', 'only:86'];
      const rewriteOrigins = <String>['app.tunn:3000', 'api.tunn:8080'];

      final firstViolationByCategory = <String, String>{};
      final countsByCategory = <String, int>{};

      void recordViolation(String category, int seed, String detail, List<String> trace) {
        countsByCategory[category] = (countsByCategory[category] ?? 0) + 1;
        firstViolationByCategory.putIfAbsent(
          category,
          () => 'Seed $seed [$category]: $detail\nTrace:\n${trace.join('\n')}',
        );
      }

      for (var seed = 0; seed < seedCount; seed++) {
        final rng = Random(seed);
        final trace = <String>[];
        final uncaughtErrors = <Object>[];
        final overlapViolations = <String>[];

        final seedDone = Completer<void>();
        unawaited(
          runZonedGuarded(
            () async {
              try {
            final pendingOps = <_PendingOp>[];
            var opCounter = 0;
            int nextOpId() => ++opCounter;

            final vpn = _PbtSystemVpnService(
              pendingOps: pendingOps,
              nextOpId: nextOpId,
              onOverlap: overlapViolations.add,
            );

            // Track backend SOCKS5 state.
            String? backendSocksExit;
            final socksBackend = FakeSocksBackend();
            final socksProxy = TunnSocksProxy(
              socksBackend,
              setExitInvoker: (_, nodeName) {
                final completer = Completer<String>();
                pendingOps.add(
                  _PendingOp(
                    id: nextOpId(),
                    kind: _PendingOpKind.socksSetExit,
                    detail: 'socks.setExit($nodeName)',
                    completeOk: () {
                      backendSocksExit = normalizeExitNode(nodeName);
                      final status = backendSocksExit != null
                          ? 'direct-wan'
                          : 'idle';
                      if (!completer.isCompleted) {
                        completer.complete(
                          '{"ok":true,"node":"$nodeName","status":"$status"}',
                        );
                      }
                    },
                    completeErr: (err) {
                      if (!completer.isCompleted) {
                        completer.completeError(err);
                      }
                    },
                  ),
                );
                return completer.future;
              },
            );

            final proxyState = BrowserProxyState(
              startProxy: () {
                final completer = Completer<TunnSocksEndpoint>();
                pendingOps.add(
                  _PendingOp(
                    id: nextOpId(),
                    kind: _PendingOpKind.proxyStart,
                    detail: 'startProxy',
                    completeOk: () {
                      if (!socksProxy.isRunning) {
                        socksProxy.start(
                          relay: 'tunn.sh',
                          user: 'tunn',
                          keyPem: 'KEY',
                        );
                      }
                      if (!completer.isCompleted) {
                        completer.complete(
                          socksProxy.endpoint ?? testSocksEndpoint,
                        );
                      }
                    },
                    completeErr: (err) {
                      if (!completer.isCompleted) completer.completeError(err);
                    },
                  ),
                );
                return completer.future;
              },
            );

            final driverFactory = FakeBrowserDriverFactory();
            final tabState = BrowserTabState(createDriver: driverFactory.call);
            final libraryState = BrowserLibraryState();
            final storage = BrowserStorageRepository(MemoryKvStore());

            var hostKeySeq = 1;
            List<RoomNode> currentNodes = [
              for (final name in nodeNames)
                RoomNode(
                  name: name,
                  status: NodeStatus.online,
                  relay: true,
                  hostKey: 'ssh-ed25519 KEY_${name}_$hostKeySeq',
                ),
            ];
            libraryState.updateNodes(currentNodes);

            final coordinator = ExitNetworkCoordinator(
              proxyState: proxyState,
              tabState: tabState,
              libraryState: libraryState,
              storage: storage,
              socksProxy: socksProxy,
              systemVpn: vpn,
              buildVpnStartConfig: (exitNode) => SystemVpnStartConfig(
                relay: 'tunn.sh',
                user: 'tunn',
                keyPem: 'KEY',
                relayHostKey: 'HK',
                nodes: [
                  for (final n in libraryState.nodes)
                    {'name': n.name, 'host_key': n.hostKey},
                ],
                exitNode: exitNode,
                routePolicy: proxyState.exitRoute,
                rewriteHosts: tabState.effectiveRewriteHostOrigins,
              ),
            );

            // Track post-dispose notifications.
            var disposed = false;
            var postDisposeNotifications = 0;
            proxyState.addListener(() {
              if (disposed) {
                postDisposeNotifications += 1;
              }
            });

            // Track outstanding user-facing futures so we verify they all settle.
            final userFutures = <Future<Object?>>[];

            const activeSteps = stepsPerSeed - 10;
            for (var step = 0; step < activeSteps; step++) {
              final op = rng.nextInt(10);
              switch (op) {
                case 0:
                  final enable = rng.nextBool();
                  trace.add('step $step: toggleVpnMode($enable)');
                  userFutures.add(coordinator.toggleVpnMode(enable));
                  await _pumpMicrotasks(1);
                case 1:
                  final target = rng.nextInt(4) == 0
                      ? null
                      : nodeNames[rng.nextInt(nodeNames.length)];
                  trace.add('step $step: selectExitNode($target)');
                  userFutures.add(coordinator.selectExitNode(target));
                  await _pumpMicrotasks(1);
                case 2:
                  final route = routes[rng.nextInt(routes.length)];
                  trace.add('step $step: setExitRoute($route)');
                  coordinator.setExitRoute(route);
                  await _pumpMicrotasks(1);
                case 3:
                  final origin =
                      rewriteOrigins[rng.nextInt(rewriteOrigins.length)];
                  final enabled = rng.nextBool();
                  trace.add('step $step: setRewriteHost($origin, $enabled)');
                  tabState.setRewriteHostForUrl('http://$origin/', enabled);
                  coordinator.syncRewriteHostsToProxy();
                  await _pumpMicrotasks(1);
                case 4:
                  // Complete a pending op (possibly out-of-order, ok or transient error).
                  if (pendingOps.isNotEmpty) {
                    final idx = rng.nextInt(pendingOps.length);
                    final pending = pendingOps.removeAt(idx);
                    final shouldFail = rng.nextInt(5) == 0;
                    trace.add(
                      'step $step: complete(${pending.detail}, fail=$shouldFail)',
                    );
                    if (shouldFail) {
                      pending.completeErr(
                        AppFailure('transient error on ${pending.detail}'),
                      );
                    } else {
                      pending.completeOk();
                    }
                    await _pumpMicrotasks(2);
                  }
                case 5:
                  // Complete oldest pending op cleanly to keep progress moving.
                  if (pendingOps.isNotEmpty) {
                    final pending = pendingOps.removeAt(0);
                    trace.add('step $step: completeFifo(${pending.detail})');
                    pending.completeOk();
                    await _pumpMicrotasks(2);
                  }
                case 6:
                  // Native OS VPN snapshot push.
                  final snapKind = rng.nextInt(4);
                  final snap = switch (snapKind) {
                    0 => const SystemVpnSnapshot(
                      status: SystemVpnStatus.disconnected,
                      profileInstalled: true,
                      lastError: 'os disconnect',
                    ),
                    1 => SystemVpnSnapshot(
                      status: SystemVpnStatus.connected,
                      profileInstalled: true,
                      exitNodeName: vpn.exitNode,
                      exitStatus: vpn.exitNode != null ? 'peer-relay' : '',
                      routePolicy: vpn.routePolicy,
                    ),
                    2 => SystemVpnSnapshot(
                      status: SystemVpnStatus.connecting,
                      profileInstalled: true,
                      exitNodeName: vpn.exitNode,
                      exitStatus: vpn.exitNode != null ? 'idle' : '',
                    ),
                    _ => SystemVpnSnapshot(
                      status: SystemVpnStatus.connected,
                      profileInstalled: true,
                      exitNodeName:
                          nodeNames[rng.nextInt(nodeNames.length)],
                      exitStatus: 'direct-wan',
                    ),
                  };
                  trace.add('step $step: emitVpnSnapshot($snap)');
                  vpn.emitSnapshot(snap);
                  await _pumpMicrotasks(1);
                case 7:
                  // Room node update (rotate a key or keep all nodes online).
                  final rotateIdx = rng.nextInt(nodeNames.length);
                  hostKeySeq += 1;
                  currentNodes = [
                    for (var i = 0; i < nodeNames.length; i++)
                      RoomNode(
                        name: nodeNames[i],
                        status: NodeStatus.online,
                        relay: true,
                        hostKey: i == rotateIdx
                            ? 'ssh-ed25519 KEY_${nodeNames[i]}_$hostKeySeq'
                            : currentNodes[i].hostKey,
                      ),
                  ];
                  trace.add('step $step: onNodesUpdated(rotate=${nodeNames[rotateIdx]})');
                  libraryState.updateNodes(currentNodes);
                  coordinator.onNodesUpdated(currentNodes);
                  await _pumpMicrotasks(1);
                case 8:
                  trace.add('step $step: stopSystemVpn()');
                  userFutures.add(coordinator.stopSystemVpn());
                  await _pumpMicrotasks(1);
                case 9:
                  trace.add('step $step: ensureProxy()');
                  userFutures.add(coordinator.ensureProxy());
                  await _pumpMicrotasks(1);
              }
            }

            // Quiescence & Declarative Convergence check:
            // Drain all pending ops cleanly with a healthy backend.
            await _pumpMicrotasks();
            var drainGuard = 0;
            while (pendingOps.isNotEmpty) {
              drainGuard += 1;
              expect(
                drainGuard,
                lessThan(200),
                reason:
                    'Seed $seed: reconciler infinite loop during drain!\n'
                    'Trace:\n${trace.join('\n')}',
              );
              final pending = pendingOps.removeAt(0);
              trace.add('drain: ${pending.detail}');
              pending.completeOk();
              await _pumpMicrotasks();
            }

            // Wait for all outstanding user futures to settle.
            await Future.wait<Object?>(userFutures).timeout(
              const Duration(seconds: 2),
              onTimeout: () {
                fail(
                  'Seed $seed: userFutures hung at quiescence '
                  '(pendingOps=${pendingOps.map((p) => p.detail).toList()}).\n'
                  'Trace:\n${trace.join('\n')}',
                );
              },
            );
            await _pumpMicrotasks();

            // Record all invariant violations by category so all 100 seeds run
            // and every distinct failure mode is reported with its first seed.
            if (overlapViolations.isNotEmpty) {
              recordViolation(
                'single_flight_overlap',
                seed,
                overlapViolations.join('; '),
                trace,
              );
            }

            // Assert Declarative Convergence at quiescence.
            final intent = proxyState.intent;
            final observed = proxyState.observed;
            final nextAction = planNextNetworkAction(
              intent: intent,
              observed: observed,
              hasSystemVpn: true,
              hasSocksProxy: true,
              isSocksRunning: socksProxy.isRunning,
            );
            if (nextAction != const NetworkNoopAction()) {
              recordViolation(
                'not_converged_noop',
                seed,
                'intent=$intent, observed=$observed, next=$nextAction',
                trace,
              );
            }
            if (proxyState.vpnBusy) {
              recordViolation('vpn_busy_stuck', seed, 'vpnBusy still true', trace);
            }

            if (intent.vpnEnabled) {
              if (!observed.isVpnRunning || !vpn.status.isActive) {
                recordViolation(
                  'vpn_enabled_not_running',
                  seed,
                  'observed.isVpnRunning=${observed.isVpnRunning}, backend.status=${vpn.status}',
                  trace,
                );
              }
              if (!sameExitNode(intent.exitNode, observed.vpnActiveExit) ||
                  !sameExitNode(intent.exitNode, vpn.exitNode)) {
                recordViolation(
                  'vpn_exit_mismatch',
                  seed,
                  'intent=${intent.exitNode}, observed=${observed.vpnActiveExit}, backend=${vpn.exitNode}',
                  trace,
                );
              }
              if (observed.vpnRoutePolicy != intent.exitRoute ||
                  vpn.routePolicy != intent.exitRoute) {
                recordViolation(
                  'vpn_route_mismatch',
                  seed,
                  'intent=${intent.exitRoute}, observed=${observed.vpnRoutePolicy}, backend=${vpn.routePolicy}',
                  trace,
                );
              }
              if (observed.isVpnConnected &&
                  !listEquals(
                    vpn.rewriteHosts,
                    tabState.effectiveRewriteHostOrigins,
                  )) {
                recordViolation(
                  'vpn_rewrite_hosts_mismatch',
                  seed,
                  'backend=${vpn.rewriteHosts} != desired=${tabState.effectiveRewriteHostOrigins}',
                  trace,
                );
              }
            } else {
              if (observed.isVpnRunning || vpn.status.isActive) {
                recordViolation(
                  'vpn_disabled_still_running',
                  seed,
                  'observed.isVpnRunning=${observed.isVpnRunning}, backend.status=${vpn.status}',
                  trace,
                );
              }
              if (intent.exitNode != null) {
                if (!socksProxy.isRunning ||
                    !sameExitNode(intent.exitNode, observed.socksActiveExit) ||
                    !sameExitNode(intent.exitNode, backendSocksExit)) {
                  recordViolation(
                    'socks_exit_mismatch',
                    seed,
                    'intent=${intent.exitNode}, observed=${observed.socksActiveExit}, backend=$backendSocksExit, running=${socksProxy.isRunning}',
                    trace,
                  );
                }
              } else if (socksProxy.isRunning) {
                if (observed.socksActiveExit != null || backendSocksExit != null) {
                  recordViolation(
                    'socks_clear_mismatch',
                    seed,
                    'observed=${observed.socksActiveExit}, backend=$backendSocksExit',
                    trace,
                  );
                }
              }
            }

            // Error recovery check: issue a fresh VPN + exit + route intent
            // with healthy backend and verify full convergence.
            final recoveryFuture = coordinator.toggleVpnMode(true);
            final recoveryExit = coordinator.selectExitNode('node-a');
            coordinator.setExitRoute('bypass:86');
            await _pumpMicrotasks();
            while (pendingOps.isNotEmpty) {
              pendingOps.removeAt(0).completeOk();
              await _pumpMicrotasks();
            }
            await Future.wait<Object?>([recoveryFuture, recoveryExit]).timeout(
              const Duration(seconds: 2),
              onTimeout: () {
                fail(
                  'Seed $seed: recovery future hung '
                  '(pendingOps=${pendingOps.map((p) => p.detail).toList()}).\n'
                  'Trace:\n${trace.join('\n')}',
                );
              },
            );
            if (!proxyState.vpnModeEnabled ||
                proxyState.exitNodeName != 'node-a' ||
                vpn.exitNode != 'node-a' ||
                vpn.routePolicy != 'bypass:86') {
              recordViolation(
                'recovery_failed',
                seed,
                'vpnModeEnabled=${proxyState.vpnModeEnabled}, '
                'exitNodeName=${proxyState.exitNodeName}, '
                'backend.exitNode=${vpn.exitNode}, '
                'observed.route=${proxyState.observed.vpnRoutePolicy}, '
                'backend.route=${vpn.routePolicy}',
                trace,
              );
            }

            // Start one more op so dispose() happens mid-flight!
            final disposeMidFlight = coordinator.selectExitNode('node-b');
            await _pumpMicrotasks(1);

            // Dispose & post-dispose checks (10 steps).
            disposed = true;
            coordinator.dispose();
            await _pumpMicrotasks(1);
            expect(await disposeMidFlight, isNull);

            // Complete any ops that were still in flight when disposed.
            while (pendingOps.isNotEmpty) {
              final pending = pendingOps.removeAt(0);
              if (rng.nextBool()) {
                pending.completeOk();
              } else {
                pending.completeErr(const AppFailure('late post-dispose err'));
              }
            }
            await _pumpMicrotasks(2);

            for (var step = activeSteps; step < stepsPerSeed; step++) {
              switch (rng.nextInt(5)) {
                case 0:
                  await coordinator.toggleVpnMode(rng.nextBool());
                case 1:
                  await coordinator.selectExitNode('node-c');
                case 2:
                  coordinator.syncRewriteHostsToProxy();
                case 3:
                  vpn.emitSnapshot(
                    const SystemVpnSnapshot(
                      status: SystemVpnStatus.disconnected,
                      profileInstalled: true,
                    ),
                  );
                case 4:
                  coordinator.onNodesUpdated(const []);
              }
              await _pumpMicrotasks(1);
            }

            expect(
              postDisposeNotifications,
              0,
              reason:
                  'Seed $seed: proxyState notified listeners after coordinator.dispose()',
            );

            await vpn.close();
            driverFactory.disposeAll();
            tabState.dispose();
            libraryState.dispose();
            proxyState.dispose();
            if (!seedDone.isCompleted) seedDone.complete();
            } catch (e, st) {
              if (!seedDone.isCompleted) seedDone.completeError(e, st);
            }
          },
            (error, stack) {
              uncaughtErrors.add(error);
            },
          ),
        );
        await seedDone.future;

        expect(
          uncaughtErrors,
          isEmpty,
          reason:
              'Seed $seed had uncaught async errors: $uncaughtErrors\n'
              'Trace:\n${trace.join('\n')}',
        );
      }

      if (firstViolationByCategory.isNotEmpty) {
        final summary = StringBuffer('Invariant violations across $seedCount seeds:\n');
        for (final entry in countsByCategory.entries) {
          summary.writeln('  - ${entry.key}: ${entry.value} seed(s)');
        }
        summary.writeln('\nFirst failing seed per category:');
        for (final entry in firstViolationByCategory.entries) {
          summary.writeln('=== ${entry.key} ===');
          summary.writeln(entry.value);
        }
        fail(summary.toString());
      }
    });

    test('mid-flight rewriteHosts update during SyncVpnRewriteHostsAction converges to latest origins', () async {
      final pendingOps = <_PendingOp>[];
      var opCounter = 0;
      final vpn = _PbtSystemVpnService(
        pendingOps: pendingOps,
        nextOpId: () => ++opCounter,
        onOverlap: (_) {},
      )..profileInstalled = true;
      addTearDown(vpn.close);

      final proxyState = BrowserProxyState(
        startProxy: () async => testSocksEndpoint,
      );
      addTearDown(proxyState.dispose);
      final tabState = BrowserTabState();
      addTearDown(tabState.dispose);
      final libraryState = BrowserLibraryState();
      addTearDown(libraryState.dispose);

      final coordinator = ExitNetworkCoordinator(
        proxyState: proxyState,
        tabState: tabState,
        libraryState: libraryState,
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
      addTearDown(coordinator.dispose);

      // Drain initial getState.
      await _pumpMicrotasks();
      while (pendingOps.isNotEmpty) {
        pendingOps.removeAt(0).completeOk();
        await _pumpMicrotasks();
      }

      // Start VPN and let start() complete; SyncVpnRewriteHostsAction is now in flight with [].
      tabState.setRewriteHostForUrl('http://app.tunn:3000/', true);
      final startFuture = coordinator.toggleVpnMode(true);
      await _pumpMicrotasks();
      // Complete vpn.start -> triggers SyncVpnRewriteHostsAction(['app.tunn:3000']).
      pendingOps.removeAt(0).completeOk();
      await _pumpMicrotasks();
      expect(pendingOps.map((p) => p.kind), [_PendingOpKind.vpnSetRewriteHosts]);

      // While setRewriteHosts(['app.tunn:3000']) is in flight, mutate rewrite hosts!
      tabState.setRewriteHostForUrl('http://api.tunn:8080/', true);
      coordinator.syncRewriteHostsToProxy();
      await _pumpMicrotasks();

      // Complete all pending ops and verify backend converges to both origins.
      while (pendingOps.isNotEmpty) {
        pendingOps.removeAt(0).completeOk();
        await _pumpMicrotasks();
      }
      await startFuture;

      expect(
        vpn.rewriteHosts,
        tabState.effectiveRewriteHostOrigins,
        reason:
            'Stale in-flight SyncVpnRewriteHostsAction overwrote rewriteHostsSyncedForVpn=true '
            'and dropped mid-flight rewrite host update.',
      );
    });
  });
}
