import 'dart:async';
import 'dart:math';

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/terminal_doubles.dart';

class _PbtConnectivity implements NetworkConnectivity {
  final StreamController<void> _controller = StreamController<void>.broadcast();

  bool get hasListener => _controller.hasListener;

  @override
  Stream<void> get onNetworkChanged => _controller.stream;

  void emitChange() {
    if (!_controller.isClosed) {
      _controller.add(null);
    }
  }

  void emitError(Object error) {
    if (!_controller.isClosed) {
      _controller.addError(error);
    }
  }

  Future<void> close() => _controller.close();
}

class _PbtDialBackend extends FakeTunnDialBackend {
  _PbtDialBackend() : super('{"id":1}');

  bool throwOnProbe = false;
  void Function(int handle)? onProbeCalled;

  @override
  void probe(int handle) {
    onProbeCalled?.call(handle);
    if (throwOnProbe) {
      throw StateError('simulated probe failure');
    }
    super.probe(handle);
  }
}

class _PbtWorkspaceController extends TerminalWorkspaceController {
  _PbtWorkspaceController(super.repository);

  int pauseCount = 0;
  int resumeCount = 0;
  int resumeFromInactiveCount = 0;
  void Function()? onResumed;

  @override
  void handleAppPaused() {
    pauseCount += 1;
    super.handleAppPaused();
  }

  @override
  Future<void> handleAppResumed() {
    resumeCount += 1;
    onResumed?.call();
    return super.handleAppResumed();
  }

  @override
  void handleAppResumedFromInactive() {
    resumeFromInactiveCount += 1;
    super.handleAppResumedFromInactive();
  }
}

class _PendingRelayReset {
  _PendingRelayReset({required this.id, required this.completer});

  final int id;
  final Completer<void> completer;
}

class _PendingSocksReset {
  _PendingSocksReset({required this.id, required this.completer});

  final int id;
  final Completer<String> completer;
}

Future<void> _pumpMicrotasks([int turns = 10]) async {
  for (var i = 0; i < turns; i++) {
    await Future<void>.microtask(() {});
  }
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  const seedCount = 100;
  const stepsPerSeed = 80;

  group('AppResumeCoordinator stateful PBT ($seedCount seeds x $stepsPerSeed steps)', () {
    test('preserves phase ordering, error resilience, and clean dispose across randomized interleavings', () async {
      for (var seed = 0; seed < seedCount; seed++) {
        final rng = Random(seed);
        final trace = <String>[];
        final uncaughtErrors = <Object>[];

        final seedDone = Completer<void>();
        unawaited(
          runZonedGuarded(
            () async {
              try {
            final roomClient = FakeRoomClient(
              info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
            );
            final roomController = RoomController(
              InMemoryRoomRepository(paired: true),
              roomClient,
            );
            await roomController.init();

            final workspace = _PbtWorkspaceController(
              FakeTerminalRepository.noNetwork(),
            );
            final dialBackend = _PbtDialBackend();
            final latencyTracker = ResumeLatencyTracker();

            final pendingRelayResets = <_PendingRelayReset>[];
            final pendingSocksResets = <_PendingSocksReset>[];
            var nextRelayId = 0;
            var nextSocksId = 0;
            var activeRelayResets = 0;
            var maxConcurrentRelayResets = 0;
            var totalRelayResetsStarted = 0;
            var totalRelayResetsCompleted = 0;
            var totalSocksResetsStarted = 0;
            var nextSocksPort = 61000;

            final socksProxy = TunnSocksProxy(
              FakeSocksBackend(),
              resetInvoker: (_) {
                totalSocksResetsStarted += 1;
                final completer = Completer<String>();
                pendingSocksResets.add(
                  _PendingSocksReset(id: ++nextSocksId, completer: completer),
                );
                return completer.future;
              },
            )..start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY');

            final connectivities = <_PbtConnectivity>[_PbtConnectivity()];
            var activeConn = connectivities.first;

            final initialLifecycle = rng.nextBool()
                ? AppLifecycleState.resumed
                : AppLifecycleState.paused;

            // Shadow model for expected state.
            var modelWasBackgrounded = isBackgroundedLifecycleState(
              initialLifecycle,
            );
            var modelIsForeground = !modelWasBackgrounded;
            var modelDisposed = false;
            var shellAttached = true;

            var phase2Count = 0;
            var backgroundCallbackCount = 0;
            var endpointChangedCount = 0;
            var probeCount = 0;
            var lastPhase2RelayCompletedSnapshot = -1;
            var postDisposeEvents = 0;

            void recordPostDisposeIfNeeded(String event) {
              if (modelDisposed) {
                postDisposeEvents += 1;
                fail(
                  'Seed $seed: post-dispose event "$event" fired.\n'
                  'Trace:\n${trace.join('\n')}',
                );
              }
            }

            dialBackend.onProbeCalled = (_) {
              probeCount += 1;
              trace.add('  -> dial.probe #$probeCount (phase2=$phase2Count)');
              recordPostDisposeIfNeeded('dial.probe');
              // Phase 2 (probe) must never run before at least one relay reset
              // has completed since the trigger.
              expect(
                totalRelayResetsCompleted,
                greaterThan(0),
                reason:
                    'Seed $seed: dial.probe ran before any relay reset completed.\n'
                    'Trace:\n${trace.join('\n')}',
              );
            };

            workspace.onResumed = () {
              recordPostDisposeIfNeeded('workspace.handleAppResumed');
            };

            Future<void> resetRelay() {
              recordPostDisposeIfNeeded('resetRelay');
              totalRelayResetsStarted += 1;
              activeRelayResets += 1;
              if (activeRelayResets > maxConcurrentRelayResets) {
                maxConcurrentRelayResets = activeRelayResets;
              }
              final completer = Completer<void>();
              final entry = _PendingRelayReset(
                id: ++nextRelayId,
                completer: completer,
              );
              pendingRelayResets.add(entry);
              return completer.future.whenComplete(() {
                activeRelayResets -= 1;
                totalRelayResetsCompleted += 1;
              });
            }

            void onBackground() {
              backgroundCallbackCount += 1;
              recordPostDisposeIfNeeded('onBackground');
            }

            void onResumedAfterReset() {
              phase2Count += 1;
              recordPostDisposeIfNeeded('onResumedAfterReset');
              expect(
                totalRelayResetsCompleted,
                greaterThan(lastPhase2RelayCompletedSnapshot),
                reason:
                    'Seed $seed: Phase 2 fired without a newly completed Phase 1.\n'
                    'Trace:\n${trace.join('\n')}',
              );
              lastPhase2RelayCompletedSnapshot = totalRelayResetsCompleted;
            }

            void onForegroundNetworkReset() {
              phase2Count += 1;
              recordPostDisposeIfNeeded('onForegroundNetworkReset');
              expect(
                totalRelayResetsCompleted,
                greaterThan(lastPhase2RelayCompletedSnapshot),
                reason:
                    'Seed $seed: Foreground Phase 2 fired without a newly completed Phase 1.\n'
                    'Trace:\n${trace.join('\n')}',
              );
              lastPhase2RelayCompletedSnapshot = totalRelayResetsCompleted;
            }

            bool resetSocksProxy({required bool Function() isStillCurrent}) {
              if (!socksProxy.isRunning) return false;
              final beforeAddr = socksProxy.endpoint?.addr;
              unawaited(() async {
                try {
                  final ep = await socksProxy.resetAsync();
                  if (!isStillCurrent()) return;
                  if (beforeAddr != null && ep.addr != beforeAddr) {
                    endpointChangedCount += 1;
                    recordPostDisposeIfNeeded('onSocksEndpointChanged');
                  }
                } catch (_) {}
              }());
              return true;
            }

            final coordinator = AppResumeCoordinator(
              roomController: roomController,
              workspaceController: workspace,
              resetSocksProxy: resetSocksProxy,
              dialLibrary: dialBackend,
              resetRelay: resetRelay,
              latencyTracker: latencyTracker,
              connectivity: activeConn,
              initialState: initialLifecycle,
            );
            coordinator.attachShell(
              onBackground: onBackground,
              onResumedAfterReset: onResumedAfterReset,
              onForegroundNetworkReset: onForegroundNetworkReset,
            );

            trace.add('init(state=$initialLifecycle)');
            expect(coordinator.isForeground, modelIsForeground);

            // Track whether a resumeFromBackground is currently pending.
            var awaitingBackgroundResume = false;

            // Active phase: 70 randomized steps.
            const activeSteps = stepsPerSeed - 10;
            for (var step = 0; step < activeSteps; step++) {
              final op = rng.nextInt(10);
              switch (op) {
                case 0:
                  // Real backgrounding (paused / hidden / detached).
                  const bgStates = [
                    AppLifecycleState.paused,
                    AppLifecycleState.hidden,
                    AppLifecycleState.detached,
                  ];
                  final state = bgStates[rng.nextInt(bgStates.length)];
                  trace.add('step $step: lifecycle($state)');
                  final prevBgCallbacks = backgroundCallbackCount;
                  coordinator.handleLifecycleState(state);
                  modelWasBackgrounded = true;
                  modelIsForeground = false;
                  awaitingBackgroundResume = false;
                  expect(
                    coordinator.isForeground,
                    isFalse,
                    reason:
                        'Seed $seed step $step: isForeground must be false after $state',
                  );
                  if (shellAttached) {
                    expect(backgroundCallbackCount, prevBgCallbacks + 1);
                  }
                case 1:
                  // Transient inactive overlay.
                  trace.add('step $step: lifecycle(inactive)');
                  final prevRelayStarted = totalRelayResetsStarted;
                  final prevFg = coordinator.isForeground;
                  coordinator.handleLifecycleState(AppLifecycleState.inactive);
                  expect(coordinator.isForeground, prevFg);
                  expect(totalRelayResetsStarted, prevRelayStarted);
                case 2:
                  // Lifecycle resumed.
                  trace.add('step $step: lifecycle(resumed)');
                  final prevRelayStarted = totalRelayResetsStarted;
                  final wasBg = modelWasBackgrounded;
                  final hadInFlightRelay = pendingRelayResets.isNotEmpty;
                  coordinator.handleLifecycleState(AppLifecycleState.resumed);
                  await _pumpMicrotasks(1);
                  if (!wasBg) {
                    // Transient inactive -> resumed must NOT reset relay/socks.
                    expect(
                      totalRelayResetsStarted,
                      prevRelayStarted,
                      reason:
                          'Seed $seed step $step: transient resume must not reset relay',
                    );
                  } else {
                    modelWasBackgrounded = false;
                    awaitingBackgroundResume = true;
                    expect(
                      totalRelayResetsStarted,
                      hadInFlightRelay
                          ? prevRelayStarted
                          : prevRelayStarted + 1,
                      reason:
                          'Seed $seed step $step: background resume must start relay reset (or coalesce while one is in flight)',
                    );
                    // While Phase 1 is still pending, isForeground must remain false.
                    expect(
                      coordinator.isForeground,
                      isFalse,
                      reason:
                          'Seed $seed step $step: isForeground must stay false while Phase 1 pending',
                    );
                  }
                case 3:
                  // Foreground network change event.
                  trace.add('step $step: networkChanged');
                  final prevRelayStarted = totalRelayResetsStarted;
                  final wasFg = coordinator.isForeground;
                  final hadInFlightRelay = pendingRelayResets.isNotEmpty;
                  activeConn.emitChange();
                  await _pumpMicrotasks(1);
                  if (wasFg) {
                    expect(
                      totalRelayResetsStarted,
                      hadInFlightRelay
                          ? prevRelayStarted
                          : prevRelayStarted + 1,
                      reason:
                          'Seed $seed step $step: foreground network change must trigger relay reset (or coalesce while one is in flight)',
                    );
                  } else {
                    expect(
                      totalRelayResetsStarted,
                      prevRelayStarted,
                      reason:
                          'Seed $seed step $step: background network change must be ignored',
                    );
                  }
                case 4:
                  // Stream error on connectivity (must not crash or cancel sub).
                  trace.add('step $step: networkError');
                  activeConn.emitError(StateError('transient net error'));
                  await _pumpMicrotasks(1);
                case 5:
                  // Complete an in-flight relay reset (possibly out-of-order, ok or error).
                  if (pendingRelayResets.isNotEmpty) {
                    final idx = rng.nextInt(pendingRelayResets.length);
                    final entry = pendingRelayResets.removeAt(idx);
                    final shouldFail = rng.nextInt(4) == 0;
                    trace.add(
                      'step $step: completeRelay(id=${entry.id}, fail=$shouldFail)',
                    );
                    if (shouldFail) {
                      entry.completer.completeError(
                        StateError('relay reset error ${entry.id}'),
                      );
                    } else {
                      entry.completer.complete();
                    }
                    await _pumpMicrotasks(2);
                    if (awaitingBackgroundResume &&
                        !modelWasBackgrounded &&
                        pendingRelayResets.isEmpty) {
                      // Latest background resume finished Phase 1 -> must now be foreground.
                      modelIsForeground = true;
                      awaitingBackgroundResume = false;
                      expect(
                        coordinator.isForeground,
                        isTrue,
                        reason:
                            'Seed $seed step $step: isForeground must become true after latest resume Phase 1 (even on error).\n'
                            'Trace:\n${trace.join('\n')}',
                      );
                    }
                  }
                case 6:
                  // Complete an in-flight SOCKS reset (possibly out-of-order, ok/rebind/error).
                  if (pendingSocksResets.isNotEmpty) {
                    final idx = rng.nextInt(pendingSocksResets.length);
                    final entry = pendingSocksResets.removeAt(idx);
                    final mode = rng.nextInt(3);
                    trace.add(
                      'step $step: completeSocks(id=${entry.id}, mode=$mode)',
                    );
                    if (mode == 0) {
                      entry.completer.completeError(
                        StateError('socks reset error ${entry.id}'),
                      );
                    } else if (mode == 1) {
                      final addr =
                          socksProxy.endpoint?.addr ?? '127.0.0.1:54321';
                      entry.completer.complete('{"ok":true,"addr":"$addr"}');
                    } else {
                      nextSocksPort += 1;
                      entry.completer.complete(
                        '{"ok":true,"addr":"127.0.0.1:$nextSocksPort"}',
                      );
                    }
                    await _pumpMicrotasks(2);
                  }
                case 7:
                  // Toggle dial.probe(0) throwing.
                  dialBackend.throwOnProbe = rng.nextBool();
                  trace.add(
                    'step $step: throwOnProbe=${dialBackend.throwOnProbe}',
                  );
                case 8:
                  // Swap connectivity via update() and verify old stream is ignored.
                  final oldConn = activeConn;
                  final newConn = _PbtConnectivity();
                  connectivities.add(newConn);
                  activeConn = newConn;
                  trace.add('step $step: swapConnectivity');
                  coordinator.update(
                    roomController: roomController,
                    workspaceController: workspace,
                    resetSocksProxy: resetSocksProxy,
                    dialLibrary: dialBackend,
                    resetRelay: resetRelay,
                    latencyTracker: latencyTracker,
                    connectivity: newConn,
                  );
                  final prevRelayStarted = totalRelayResetsStarted;
                  oldConn.emitChange();
                  await _pumpMicrotasks(1);
                  expect(
                    totalRelayResetsStarted,
                    prevRelayStarted,
                    reason:
                        'Seed $seed step $step: old connectivity must not trigger after update()',
                  );
                case 9:
                  // Toggle shell attachment.
                  if (shellAttached) {
                    coordinator.detachShell(
                      onBackground: onBackground,
                      onResumedAfterReset: onResumedAfterReset,
                      onForegroundNetworkReset: onForegroundNetworkReset,
                    );
                    shellAttached = false;
                  } else {
                    coordinator.attachShell(
                      onBackground: onBackground,
                      onResumedAfterReset: onResumedAfterReset,
                      onForegroundNetworkReset: onForegroundNetworkReset,
                    );
                    shellAttached = true;
                  }
                  trace.add('step $step: shellAttached=$shellAttached');
              }
            }

            // Quiescence & error-recovery check before dispose:
            // Drain all remaining in-flight (and any queued trailing) resets.
            while (pendingRelayResets.isNotEmpty) {
              pendingRelayResets.removeAt(0).completer.complete();
              await _pumpMicrotasks(2);
            }
            while (pendingSocksResets.isNotEmpty) {
              nextSocksPort += 1;
              pendingSocksResets
                  .removeAt(0)
                  .completer
                  .complete('{"ok":true,"addr":"127.0.0.1:$nextSocksPort"}');
            }
            await _pumpMicrotasks();

            // Recovery check: coordinator must NEVER be wedged after any sequence
            // of errors/interleavings. Force a clean background -> resume cycle
            // and verify Phase 1 + Phase 2 execute end-to-end.
            dialBackend.throwOnProbe = false;
            if (!shellAttached) {
              coordinator.attachShell(
                onBackground: onBackground,
                onResumedAfterReset: onResumedAfterReset,
                onForegroundNetworkReset: onForegroundNetworkReset,
              );
              shellAttached = true;
            }
            final preRecoveryPhase2 = phase2Count;
            final preRecoveryProbes = probeCount;
            coordinator.handleLifecycleState(AppLifecycleState.paused);
            coordinator.handleLifecycleState(AppLifecycleState.resumed);
            await _pumpMicrotasks(1);
            expect(
              pendingRelayResets,
              isNotEmpty,
              reason:
                  'Seed $seed: coordinator wedged — recovery resume did not start Phase 1.\n'
                  'Trace:\n${trace.join('\n')}',
            );
            while (pendingRelayResets.isNotEmpty) {
              pendingRelayResets.removeAt(0).completer.complete();
            }
            while (pendingSocksResets.isNotEmpty) {
              nextSocksPort += 1;
              pendingSocksResets
                  .removeAt(0)
                  .completer
                  .complete('{"ok":true,"addr":"127.0.0.1:$nextSocksPort"}');
            }
            await _pumpMicrotasks();
            expect(coordinator.isForeground, isTrue);
            expect(
              phase2Count,
              preRecoveryPhase2 + 1,
              reason:
                  'Seed $seed: coordinator wedged — recovery resume did not execute Phase 2.\n'
                  'Trace:\n${trace.join('\n')}',
            );
            expect(
              probeCount,
              preRecoveryProbes + 1,
              reason:
                  'Seed $seed: unexpected probeCount delta.\n'
                  'Trace:\n${trace.join('\n')}',
            );

            // Now trigger one more in-flight roam so we test dispose() mid-flight!
            activeConn.emitChange();
            await _pumpMicrotasks(1);

            // Dispose & post-dispose phase (10 steps).
            trace.add('dispose()');
            coordinator.dispose();
            modelDisposed = true;
            await _pumpMicrotasks(1);

            expect(
              activeConn.hasListener,
              isFalse,
              reason: 'Seed $seed: connectivity subscription not cancelled on dispose()',
            );

            // Drain any in-flight completers that were pending at dispose time.
            while (pendingRelayResets.isNotEmpty) {
              final entry = pendingRelayResets.removeAt(0);
              if (rng.nextBool()) {
                entry.completer.complete();
              } else {
                entry.completer.completeError(StateError('post-dispose err'));
              }
            }
            while (pendingSocksResets.isNotEmpty) {
              final entry = pendingSocksResets.removeAt(0);
              if (rng.nextBool()) {
                nextSocksPort += 1;
                entry.completer.complete(
                  '{"ok":true,"addr":"127.0.0.1:$nextSocksPort"}',
                );
              } else {
                entry.completer.completeError(StateError('post-dispose socks'));
              }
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
                    resetSocksProxy: resetSocksProxy,
                    dialLibrary: dialBackend,
                    resetRelay: resetRelay,
                    connectivity: activeConn,
                  );
              }
              await _pumpMicrotasks(1);
            }

            expect(postDisposeEvents, 0);
            expect(endpointChangedCount, greaterThanOrEqualTo(0));
            expect(totalSocksResetsStarted, greaterThanOrEqualTo(0));
            expect(
              maxConcurrentRelayResets,
              1,
              reason:
                  'Seed $seed: Phase 1 resetRelay() must never overlap concurrently.\n'
                  'Trace:\n${trace.join('\n')}',
            );

            for (final c in connectivities) {
              await c.close();
            }
            roomController.dispose();
            workspace.dispose();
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
    });

    test('serialization check: concurrent triggers must not overlap Phase 1 resetRelay out of order', () async {
      // Targeted check for whether concurrent triggers serialize Phase 1
      // (`resetRelay`) so a slow earlier reset cannot finish after a newer
      // reset's Phase 2 has already started.
      for (var seed = 0; seed < 20; seed++) {
        final rng = Random(1000 + seed);
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
          ),
        );
        await roomController.init();
        final workspace = _PbtWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        final connectivity = _PbtConnectivity();

        final pending = <Completer<void>>[];
        var activeResetCount = 0;
        var overlapDetected = false;
        var phase2WhileResetActive = false;

        final coordinator = AppResumeCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          resetRelay: () {
            activeResetCount += 1;
            if (activeResetCount > 1) {
              overlapDetected = true;
            }
            final c = Completer<void>();
            pending.add(c);
            return c.future.whenComplete(() {
              activeResetCount -= 1;
            });
          },
          connectivity: connectivity,
          initialState: AppLifecycleState.resumed,
        );
        coordinator.attachShell(
          onBackground: () {},
          onResumedAfterReset: () {
            if (activeResetCount > 0) {
              phase2WhileResetActive = true;
            }
          },
          onForegroundNetworkReset: () {
            if (activeResetCount > 0) {
              phase2WhileResetActive = true;
            }
          },
        );

        // Fire two foreground network changes back-to-back.
        connectivity.emitChange();
        await _pumpMicrotasks(1);
        connectivity.emitChange();
        await _pumpMicrotasks(1);

        // Complete the newer reset first if two overlapped, then the older one.
        if (pending.length >= 2 && rng.nextBool()) {
          pending.removeLast().complete();
          await _pumpMicrotasks(2);
        }
        while (pending.isNotEmpty) {
          pending.removeAt(0).complete();
          await _pumpMicrotasks(2);
        }

        coordinator.dispose();
        await connectivity.close();
        roomController.dispose();
        workspace.dispose();

        expect(
          overlapDetected,
          isFalse,
          reason:
              'Seed ${1000 + seed}: concurrent triggers overlapped Phase 1 resetRelay() calls',
        );
        expect(
          phase2WhileResetActive,
          isFalse,
          reason:
              'Seed ${1000 + seed}: Phase 2 executed while an earlier Phase 1 resetRelay() was still active',
        );
      }
    });
  });
}
