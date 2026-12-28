import 'dart:async';
import 'dart:ffi';
import 'dart:math';

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/app/room_watch_coordinator.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/terminal_doubles.dart';

class _FakeConnectivity implements NetworkConnectivity {
  final StreamController<void> _controller = StreamController<void>.broadcast();

  bool get hasListener => _controller.hasListener;

  @override
  Stream<void> get onNetworkChanged => _controller.stream;

  void emitChange() {
    if (!_controller.isClosed) _controller.add(null);
  }

  void emitError(Object error) {
    if (!_controller.isClosed) _controller.addError(error);
  }

  Future<void> close() => _controller.close();
}

class _CountingWorkspaceController extends TerminalWorkspaceController {
  _CountingWorkspaceController(super.repository);

  int handleAppResumedCount = 0;
  void Function()? onResumed;

  @override
  Future<void> handleAppResumed() {
    handleAppResumedCount += 1;
    onResumed?.call();
    return super.handleAppResumed();
  }
}

class _ProbingRoamingSession extends FakeRoamingTerminalSession {
  _ProbingRoamingSession(this._onRehome);

  final VoidCallback _onRehome;

  @override
  Future<void> rehome() async {
    await super.rehome();
    _onRehome();
  }
}

class _PbtDialBackend extends FakeTunnDialBackend {
  _PbtDialBackend() : super('{"id":1}');

  bool throwOnProbe = false;
  void Function(int handle)? onProbeCalled;

  @override
  void probe(int handle) {
    onProbeCalled?.call(handle);
    if (throwOnProbe) throw StateError('simulated probe failure');
    super.probe(handle);
  }
}

Future<void> _pumpMicrotasks([int turns = 8]) async {
  for (var i = 0; i < turns; i++) {
    await Future<void>.microtask(() {});
  }
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  Future<({FakeRoomClient client, RoomController controller})> makeRoom({
    bool init = false,
  }) async {
    final client = FakeRoomClient(
      info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
    );
    final controller = RoomController(
      InMemoryRoomRepository(paired: true),
      client,
    );
    addTearDown(controller.dispose);
    if (init) await controller.init();
    return (client: client, controller: controller);
  }

  group('AppResumeCoordinator foreground network roam & serialization', () {
    test(
      'triggers relay reset, SOCKS5 reset, room refresh, and watch restart when foregrounded, and ignores when backgrounded',
      () async {
        final room = await makeRoom(init: true);
        final initialFetchCount = room.client.fetchCount;
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);

        final socksGate = Completer<String>();
        var socksResetCalls = 0;
        final socksProxy = TunnSocksProxy(
          FakeSocksBackend(),
          resetInvoker: (_) {
            socksResetCalls += 1;
            return socksGate.future;
          },
        )..start(relay: 'tunn.sh', keyPem: 'KEY');

        final relayGate = Completer<void>();
        var relayResetCalls = 0;
        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);

        var watchRestarts = 0;
        final endpointChanges = <String>[];
        final coordinator = AppResumeCoordinator(
          roomController: room.controller,
          workspaceController: workspace,
          resetSocksProxy: ({required isStillCurrent}) {
            if (!socksProxy.isRunning) return false;
            final before = socksProxy.endpoint?.addr;
            unawaited(() async {
              final ep = await socksProxy.resetAsync();
              if (!isStillCurrent()) return;
              if (before != null && ep.addr != before) {
                endpointChanges.add(ep.addr);
              }
            }());
            return true;
          },
          resetRelay: () {
            relayResetCalls += 1;
            return relayGate.future;
          },
          connectivity: connectivity,
          initialState: AppLifecycleState.paused,
        );
        addTearDown(coordinator.dispose);
        coordinator.attachShell(
          onBackground: () {},
          onResumedAfterReset: () => watchRestarts += 1,
        );

        // Ignored while backgrounded.
        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);
        expect(relayResetCalls, 0);
        expect(socksResetCalls, 0);

        // Foreground roam waits on relay reset before refresh & watch restart.
        final fgCoord = AppResumeCoordinator(
          roomController: room.controller,
          workspaceController: workspace,
          resetSocksProxy: ({required isStillCurrent}) {
            if (!socksProxy.isRunning) return false;
            final before = socksProxy.endpoint?.addr;
            unawaited(() async {
              final ep = await socksProxy.resetAsync();
              if (!isStillCurrent()) return;
              if (before != null && ep.addr != before) {
                endpointChanges.add(ep.addr);
              }
            }());
            return true;
          },
          resetRelay: () {
            relayResetCalls += 1;
            return relayGate.future;
          },
          connectivity: connectivity,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(fgCoord.dispose);
        fgCoord.attachShell(
          onBackground: () {},
          onResumedAfterReset: () => watchRestarts += 1,
        );

        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);
        expect(relayResetCalls, 1);
        expect(socksResetCalls, 1);
        expect(watchRestarts, 0);
        expect(room.client.fetchCount, initialFetchCount);

        relayGate.complete();
        await Future<void>.delayed(Duration.zero);
        expect(watchRestarts, 1);
        expect(room.client.fetchCount, initialFetchCount + 1);

        socksGate.complete('{"ok":true,"addr":"127.0.0.1:61234"}');
        await Future<void>.delayed(Duration.zero);
        expect(endpointChanges, ['127.0.0.1:61234']);
      },
    );

    test(
      'generation race drops stale callbacks when backgrounded mid-roam and update swaps connectivity cleanly',
      () async {
        final room = await makeRoom();
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);

        final relayGate = Completer<void>();
        final socksGate = Completer<String>();
        final socksProxy = TunnSocksProxy(
          FakeSocksBackend(),
          resetInvoker: (_) => socksGate.future,
        )..start(relay: 'tunn.sh', keyPem: 'KEY');
        final conn1 = _FakeConnectivity();
        final conn2 = _FakeConnectivity();
        addTearDown(() async {
          await conn1.close();
          await conn2.close();
        });

        var watchRestarts = 0;
        var endpointChanges = 0;
        var relayCalls = 0;
        final coordinator = AppResumeCoordinator(
          roomController: room.controller,
          workspaceController: workspace,
          resetSocksProxy: ({required isStillCurrent}) {
            if (!socksProxy.isRunning) return false;
            final before = socksProxy.endpoint?.addr;
            unawaited(() async {
              final ep = await socksProxy.resetAsync();
              if (!isStillCurrent()) return;
              if (before != null && ep.addr != before) endpointChanges += 1;
            }());
            return true;
          },
          resetRelay: () {
            relayCalls += 1;
            return relayCalls == 1 ? relayGate.future : Future<void>.value();
          },
          connectivity: conn1,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(coordinator.dispose);
        coordinator.attachShell(
          onBackground: () {},
          onResumedAfterReset: () => watchRestarts += 1,
        );

        conn1.emitChange();
        await Future<void>.delayed(Duration.zero);
        coordinator.handleLifecycleState(AppLifecycleState.paused);
        relayGate.complete();
        socksGate.complete('{"ok":true,"addr":"127.0.0.1:61236"}');
        await Future<void>.delayed(Duration.zero);

        expect(watchRestarts, 0);
        expect(endpointChanges, 0);
        expect(room.client.fetchCount, 0);

        // Resume and swap connectivity via update().
        coordinator.handleLifecycleState(AppLifecycleState.resumed);
        await Future<void>.delayed(Duration.zero);
        final callsBeforeSwap = relayCalls;
        coordinator.update(
          roomController: room.controller,
          workspaceController: workspace,
          resetRelay: () async => relayCalls += 1,
          connectivity: conn2,
        );
        conn1.emitChange();
        await Future<void>.delayed(Duration.zero);
        expect(relayCalls, callsBeforeSwap);

        conn2.emitChange();
        await Future<void>.delayed(Duration.zero);
        expect(relayCalls, callsBeforeSwap + 1);
      },
    );

    test(
      'restarts RoomWatchCoordinator, probes dial library once, and reconnects disconnected sessions on foreground roam',
      () async {
        final room = await makeRoom(init: true);
        final dialBackend = FakeTunnDialBackend('{"id":301}');
        final dial = NativeTunnDial(dialBackend, dartApi: nullptr);
        final socket =
            await dial.connect(
                  const TunnDialTarget(
                    relay: 'tunn.sh',
                    relayPort: 22,
                    target: 'node-2.tunn',
                  ),
                  keyPem: 'KEY',
                  timeout: const Duration(seconds: 5),
                )
                as TunnDialSocket;
        addTearDown(socket.close);

        final roamingSession = _ProbingRoamingSession(socket.probe);
        var disconnectedAttempts = 0;
        final workspace = _CountingWorkspaceController(
          FakeTerminalRepository.callback((host, _, _) async {
            if (host.id == 'node-2') return roamingSession;
            disconnectedAttempts += 1;
            if (disconnectedAttempts == 1) throw Exception('network down');
            return FakeTerminalSession();
          }),
        );
        addTearDown(workspace.dispose);

        await workspace.open(buildHost('node-2')).connect();
        final disconnectedSession = workspace.open(buildHost('node-roam'));
        await disconnectedSession.connect();
        expect(disconnectedSession.isConnected, isFalse);

        final watchSource = FakeRoomWatchSource();
        final watchCoordinator = RoomWatchCoordinator(
          roomController: room.controller,
          canWatch: () => true,
          source: watchSource,
        );
        addTearDown(watchCoordinator.dispose);
        watchCoordinator.sync();

        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);
        final coordinator = AppResumeCoordinator(
          roomController: room.controller,
          workspaceController: workspace,
          dialLibrary: dialBackend,
          resetRelay: () async {},
          connectivity: connectivity,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(coordinator.dispose);
        coordinator.attachShell(
          onBackground: () {},
          onResumedAfterReset: watchCoordinator.sync,
          onForegroundNetworkReset: watchCoordinator.restart,
        );

        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);
        await Future<void>.delayed(Duration.zero);

        expect(watchSource.handles, hasLength(2));
        expect(watchSource.handles.first.stopped, isTrue);
        expect(dialBackend.probes, [0]);
        expect(roamingSession.rehomeCount, 0);
        expect(workspace.handleAppResumedCount, 1);
        expect(disconnectedSession.isConnected, isTrue);
      },
    );

    test(
      'serializes Phase 1 resetRelay, coalesces bursts, queues background resume behind roam, and recovers from throws',
      () async {
        final room = await makeRoom();
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);
        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);

        final gates = <Completer<void>>[];
        var activeResets = 0;
        var maxConcurrent = 0;
        var fgPhase2 = 0;
        var bgPhase2 = 0;
        var phase2SawActive = false;

        final coordinator = AppResumeCoordinator(
          roomController: room.controller,
          workspaceController: workspace,
          resetRelay: () {
            activeResets += 1;
            if (activeResets > maxConcurrent) maxConcurrent = activeResets;
            final gate = Completer<void>();
            gates.add(gate);
            return gate.future.whenComplete(() => activeResets -= 1);
          },
          connectivity: connectivity,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(coordinator.dispose);
        coordinator.attachShell(
          onBackground: () {},
          onResumedAfterReset: () => bgPhase2 += 1,
          onForegroundNetworkReset: () {
            fgPhase2 += 1;
            if (activeResets > 0) phase2SawActive = true;
          },
        );

        // 3 concurrent foreground triggers coalesce into 2 sequential runs, 1 Phase 2.
        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);
        connectivity.emitChange();
        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);
        expect(gates, hasLength(1));

        gates[0].complete();
        await Future<void>.delayed(Duration.zero);
        expect(gates, hasLength(2));
        expect(fgPhase2, 0);

        // Background + resume while #2 is still in flight queues #3 for bg resume.
        coordinator.handleLifecycleState(AppLifecycleState.paused);
        coordinator.handleLifecycleState(AppLifecycleState.resumed);
        await Future<void>.delayed(Duration.zero);
        expect(coordinator.isForeground, isFalse);

        gates[1].complete();
        await Future<void>.delayed(Duration.zero);
        expect(gates, hasLength(3));
        expect(fgPhase2, 0);
        expect(bgPhase2, 0);

        gates[2].complete();
        await Future<void>.delayed(Duration.zero);
        expect(maxConcurrent, 1);
        expect(phase2SawActive, isFalse);
        expect(coordinator.isForeground, isTrue);
        expect(bgPhase2, 1);

        // Throwing inside resetRelay or Phase 2 must not wedge the loop.
        var resetAttempts = 0;
        var throwInPhase2 = true;
        var phase2Successes = 0;
        final uncaught = <Object>[];
        final connErr = _FakeConnectivity();
        addTearDown(connErr.close);
        await runZonedGuarded(() async {
          final errCoord = AppResumeCoordinator(
            roomController: room.controller,
            workspaceController: workspace,
            resetRelay: () async {
              resetAttempts += 1;
              if (resetAttempts == 1) throw StateError('transient relay fail');
            },
            connectivity: connErr,
            initialState: AppLifecycleState.resumed,
          );
          addTearDown(errCoord.dispose);
          errCoord.attachShell(
            onBackground: () {},
            onResumedAfterReset: () {},
            onForegroundNetworkReset: () {
              if (throwInPhase2) {
                throwInPhase2 = false;
                throw StateError('phase2 error');
              }
              phase2Successes += 1;
            },
          );
          connErr.emitChange();
          await Future<void>.delayed(Duration.zero);
        }, (e, _) => uncaught.add(e));
        expect(uncaught, hasLength(1));

        connErr.emitChange();
        await Future<void>.delayed(Duration.zero);
        expect(resetAttempts, 2);
        expect(phase2Successes, 1);
      },
    );
  });

  group('AppResumeCoordinator stateful PBT (30 seeds x 60 steps)', () {
    const seedCount = 30;
    const stepsPerSeed = 60;

    test(
      'preserves phase ordering, single-flight serialization, error resilience, and clean dispose across randomized interleavings',
      () async {
        for (var seed = 0; seed < seedCount; seed++) {
          final rng = Random(seed);
          final trace = <String>[];
          final uncaughtErrors = <Object>[];
          final seedDone = Completer<void>();

          unawaited(
            runZonedGuarded(() async {
              try {
                final roomController = RoomController(
                  InMemoryRoomRepository(paired: true),
                  FakeRoomClient(
                    info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
                  ),
                );
                await roomController.init();
                final workspace = _CountingWorkspaceController(
                  FakeTerminalRepository.noNetwork(),
                );
                final dialBackend = _PbtDialBackend();
                final latencyTracker = ResumeLatencyTracker();

                final pendingRelay = <Completer<void>>[];
                final pendingSocks = <Completer<String>>[];
                var activeRelay = 0;
                var maxConcurrentRelay = 0;
                var totalRelayStarted = 0;
                var totalRelayCompleted = 0;
                var nextSocksPort = 61000;

                final socksProxy = TunnSocksProxy(
                  FakeSocksBackend(),
                  resetInvoker: (_) {
                    final c = Completer<String>();
                    pendingSocks.add(c);
                    return c.future;
                  },
                )..start(relay: 'tunn.sh', keyPem: 'KEY');

                final connectivities = <_FakeConnectivity>[_FakeConnectivity()];
                var activeConn = connectivities.first;
                final initialLifecycle = rng.nextBool()
                    ? AppLifecycleState.resumed
                    : AppLifecycleState.paused;

                var modelWasBg = isBackgroundedLifecycleState(initialLifecycle);
                var modelDisposed = false;
                var shellAttached = true;
                var phase2Count = 0;
                var bgCallbacks = 0;
                var probeCount = 0;
                var lastPhase2Completed = -1;

                void checkNotDisposed(String event) {
                  if (modelDisposed) {
                    fail('Seed $seed: post-dispose "$event"\n${trace.join('\n')}');
                  }
                }

                dialBackend.onProbeCalled = (_) {
                  probeCount += 1;
                  checkNotDisposed('dial.probe');
                  expect(totalRelayCompleted, greaterThan(0));
                };
                workspace.onResumed = () =>
                    checkNotDisposed('workspace.handleAppResumed');

                Future<void> resetRelay() {
                  checkNotDisposed('resetRelay');
                  totalRelayStarted += 1;
                  activeRelay += 1;
                  if (activeRelay > maxConcurrentRelay) {
                    maxConcurrentRelay = activeRelay;
                  }
                  final c = Completer<void>();
                  pendingRelay.add(c);
                  return c.future.whenComplete(() {
                    activeRelay -= 1;
                    totalRelayCompleted += 1;
                  });
                }

                void onBg() {
                  bgCallbacks += 1;
                  checkNotDisposed('onBackground');
                }

                void onPhase2(String name) {
                  phase2Count += 1;
                  checkNotDisposed(name);
                  expect(activeRelay, 0);
                  expect(totalRelayCompleted, greaterThan(lastPhase2Completed));
                  lastPhase2Completed = totalRelayCompleted;
                }

                void onResumedAfterReset() => onPhase2('onResumedAfterReset');
                void onFgNetReset() => onPhase2('onForegroundNetworkReset');

                bool resetSocks({required bool Function() isStillCurrent}) {
                  if (!socksProxy.isRunning) return false;
                  unawaited(() async {
                    try {
                      await socksProxy.resetAsync();
                      if (isStillCurrent()) checkNotDisposed('socksChanged');
                    } catch (_) {}
                  }());
                  return true;
                }

                final coordinator = AppResumeCoordinator(
                  roomController: roomController,
                  workspaceController: workspace,
                  resetSocksProxy: resetSocks,
                  dialLibrary: dialBackend,
                  resetRelay: resetRelay,
                  latencyTracker: latencyTracker,
                  connectivity: activeConn,
                  initialState: initialLifecycle,
                );
                coordinator.attachShell(
                  onBackground: onBg,
                  onResumedAfterReset: onResumedAfterReset,
                  onForegroundNetworkReset: onFgNetReset,
                );

                var awaitingBgResume = false;
                const activeSteps = stepsPerSeed - 10;
                for (var step = 0; step < activeSteps; step++) {
                  switch (rng.nextInt(10)) {
                    case 0:
                      const bgStates = [
                        AppLifecycleState.paused,
                        AppLifecycleState.hidden,
                        AppLifecycleState.detached,
                      ];
                      final state = bgStates[rng.nextInt(bgStates.length)];
                      final prevBg = bgCallbacks;
                      coordinator.handleLifecycleState(state);
                      modelWasBg = true;
                      awaitingBgResume = false;
                      expect(coordinator.isForeground, isFalse);
                      if (shellAttached) expect(bgCallbacks, prevBg + 1);
                    case 1:
                      final prevStarted = totalRelayStarted;
                      final prevFg = coordinator.isForeground;
                      coordinator.handleLifecycleState(
                        AppLifecycleState.inactive,
                      );
                      expect(coordinator.isForeground, prevFg);
                      expect(totalRelayStarted, prevStarted);
                    case 2:
                      final prevStarted = totalRelayStarted;
                      final wasBg = modelWasBg;
                      final hadInFlight = pendingRelay.isNotEmpty;
                      coordinator.handleLifecycleState(
                        AppLifecycleState.resumed,
                      );
                      await _pumpMicrotasks(1);
                      if (!wasBg) {
                        expect(totalRelayStarted, prevStarted);
                      } else {
                        modelWasBg = false;
                        awaitingBgResume = true;
                        expect(
                          totalRelayStarted,
                          hadInFlight ? prevStarted : prevStarted + 1,
                        );
                        expect(coordinator.isForeground, isFalse);
                      }
                    case 3:
                      final prevStarted = totalRelayStarted;
                      final wasFg = coordinator.isForeground;
                      final hadInFlight = pendingRelay.isNotEmpty;
                      activeConn.emitChange();
                      await _pumpMicrotasks(1);
                      expect(
                        totalRelayStarted,
                        wasFg && !hadInFlight ? prevStarted + 1 : prevStarted,
                      );
                    case 4:
                      activeConn.emitError(StateError('net error'));
                      await _pumpMicrotasks(1);
                    case 5:
                      if (pendingRelay.isNotEmpty) {
                        final c = pendingRelay.removeAt(
                          rng.nextInt(pendingRelay.length),
                        );
                        if (rng.nextInt(4) == 0) {
                          c.completeError(StateError('relay err'));
                        } else {
                          c.complete();
                        }
                        await _pumpMicrotasks(2);
                        if (awaitingBgResume &&
                            !modelWasBg &&
                            pendingRelay.isEmpty) {
                          awaitingBgResume = false;
                          expect(coordinator.isForeground, isTrue);
                        }
                      }
                    case 6:
                      if (pendingSocks.isNotEmpty) {
                        final c = pendingSocks.removeAt(
                          rng.nextInt(pendingSocks.length),
                        );
                        final mode = rng.nextInt(3);
                        if (mode == 0) {
                          c.completeError(StateError('socks err'));
                        } else if (mode == 1) {
                          c.complete(
                            '{"ok":true,"addr":"${socksProxy.endpoint?.addr ?? '127.0.0.1:54321'}"}',
                          );
                        } else {
                          nextSocksPort += 1;
                          c.complete(
                            '{"ok":true,"addr":"127.0.0.1:$nextSocksPort"}',
                          );
                        }
                        await _pumpMicrotasks(2);
                      }
                    case 7:
                      dialBackend.throwOnProbe = rng.nextBool();
                    case 8:
                      final oldConn = activeConn;
                      final newConn = _FakeConnectivity();
                      connectivities.add(newConn);
                      activeConn = newConn;
                      coordinator.update(
                        roomController: roomController,
                        workspaceController: workspace,
                        resetSocksProxy: resetSocks,
                        dialLibrary: dialBackend,
                        resetRelay: resetRelay,
                        latencyTracker: latencyTracker,
                        connectivity: newConn,
                      );
                      final prevStarted = totalRelayStarted;
                      oldConn.emitChange();
                      await _pumpMicrotasks(1);
                      expect(totalRelayStarted, prevStarted);
                    case 9:
                      if (shellAttached) {
                        coordinator.detachShell(
                          onBackground: onBg,
                          onResumedAfterReset: onResumedAfterReset,
                          onForegroundNetworkReset: onFgNetReset,
                        );
                      } else {
                        coordinator.attachShell(
                          onBackground: onBg,
                          onResumedAfterReset: onResumedAfterReset,
                          onForegroundNetworkReset: onFgNetReset,
                        );
                      }
                      shellAttached = !shellAttached;
                  }
                }

                // Drain and verify coordinator is never wedged.
                while (pendingRelay.isNotEmpty) {
                  pendingRelay.removeAt(0).complete();
                  await _pumpMicrotasks(2);
                }
                while (pendingSocks.isNotEmpty) {
                  nextSocksPort += 1;
                  pendingSocks
                      .removeAt(0)
                      .complete('{"ok":true,"addr":"127.0.0.1:$nextSocksPort"}');
                }
                await _pumpMicrotasks();

                dialBackend.throwOnProbe = false;
                if (!shellAttached) {
                  coordinator.attachShell(
                    onBackground: onBg,
                    onResumedAfterReset: onResumedAfterReset,
                    onForegroundNetworkReset: onFgNetReset,
                  );
                }
                final preP2 = phase2Count;
                final preProbes = probeCount;
                coordinator.handleLifecycleState(AppLifecycleState.paused);
                coordinator.handleLifecycleState(AppLifecycleState.resumed);
                await _pumpMicrotasks(1);
                expect(pendingRelay, isNotEmpty);
                while (pendingRelay.isNotEmpty) {
                  pendingRelay.removeAt(0).complete();
                }
                while (pendingSocks.isNotEmpty) {
                  nextSocksPort += 1;
                  pendingSocks
                      .removeAt(0)
                      .complete('{"ok":true,"addr":"127.0.0.1:$nextSocksPort"}');
                }
                await _pumpMicrotasks();
                expect(coordinator.isForeground, isTrue);
                expect(phase2Count, preP2 + 1);
                expect(probeCount, preProbes + 1);

                // Dispose mid-flight and exercise post-dispose operations.
                activeConn.emitChange();
                await _pumpMicrotasks(1);
                coordinator.dispose();
                modelDisposed = true;
                await _pumpMicrotasks(1);
                expect(activeConn.hasListener, isFalse);

                while (pendingRelay.isNotEmpty) {
                  final c = pendingRelay.removeAt(0);
                  rng.nextBool() ? c.complete() : c.completeError(StateError('x'));
                }
                while (pendingSocks.isNotEmpty) {
                  final c = pendingSocks.removeAt(0);
                  rng.nextBool()
                      ? c.complete('{"ok":true,"addr":"127.0.0.1:62000"}')
                      : c.completeError(StateError('x'));
                }
                await _pumpMicrotasks(2);

                for (var step = activeSteps; step < stepsPerSeed; step++) {
                  switch (rng.nextInt(4)) {
                    case 0:
                      coordinator.handleLifecycleState(AppLifecycleState.paused);
                    case 1:
                      coordinator.handleLifecycleState(AppLifecycleState.resumed);
                    case 2:
                      activeConn.emitChange();
                    case 3:
                      coordinator.update(
                        roomController: roomController,
                        workspaceController: workspace,
                        resetSocksProxy: resetSocks,
                        dialLibrary: dialBackend,
                        resetRelay: resetRelay,
                        connectivity: activeConn,
                      );
                  }
                  await _pumpMicrotasks(1);
                }

                expect(maxConcurrentRelay, 1);
                for (final c in connectivities) {
                  await c.close();
                }
                roomController.dispose();
                workspace.dispose();
                if (!seedDone.isCompleted) seedDone.complete();
              } catch (e, st) {
                if (!seedDone.isCompleted) seedDone.completeError(e, st);
              }
            }, (error, _) => uncaughtErrors.add(error)),
          );
          await seedDone.future;
          expect(uncaughtErrors, isEmpty, reason: 'Seed $seed: $uncaughtErrors');
        }
      },
    );
  });
}
