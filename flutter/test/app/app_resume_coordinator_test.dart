import 'dart:async';
import 'dart:ffi';

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/app/room_watch_coordinator.dart';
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

  @override
  Stream<void> get onNetworkChanged => _controller.stream;

  void emitChange() => _controller.add(null);

  Future<void> close() => _controller.close();
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  group('AppResumeCoordinator foreground network roam', () {
    test(
      'triggers relay reset, SOCKS5 reset, room refresh, and watch restart when foregrounded',
      () async {
        final roomClient = FakeRoomClient(
          info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
        );
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          roomClient,
        );
        addTearDown(roomController.dispose);
        await roomController.init();
        final initialFetchCount = roomClient.fetchCount;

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
        )..start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY');

        final relayGate = Completer<void>();
        var relayResetCalls = 0;
        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);

        var watchRestarts = 0;
        final endpointChanges = <String>[];

        final coordinator = AppResumeCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          resetSocksProxy: ({required isStillCurrent}) {
            if (!socksProxy.isRunning) return false;
            final beforeAddr = socksProxy.endpoint?.addr;
            unawaited(() async {
              final ep = await socksProxy.resetAsync();
              if (!isStillCurrent()) return;
              if (beforeAddr != null && ep.addr != beforeAddr) {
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
        addTearDown(coordinator.dispose);
        coordinator.attachShell(
          onBackground: () {},
          onResumedAfterReset: () => watchRestarts += 1,
        );

        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);

        expect(relayResetCalls, 1);
        expect(socksResetCalls, 1);
        // Room refresh and watch restart wait until relay reset completes.
        expect(watchRestarts, 0);
        expect(roomClient.fetchCount, initialFetchCount);

        relayGate.complete();
        await Future<void>.delayed(Duration.zero);

        expect(watchRestarts, 1);
        expect(roomClient.fetchCount, initialFetchCount + 1);

        // SOCKS reset completes in parallel with a rebound loopback port.
        socksGate.complete('{"ok":true,"addr":"127.0.0.1:61234"}');
        await Future<void>.delayed(Duration.zero);
        expect(endpointChanges, ['127.0.0.1:61234']);
      },
    );

    test('ignores network changes while backgrounded', () async {
      final roomClient = FakeRoomClient(
        info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
      );
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );
      addTearDown(roomController.dispose);
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.noNetwork(),
      );
      addTearDown(workspace.dispose);

      var relayResetCalls = 0;
      var socksResetCalls = 0;
      final socksProxy = TunnSocksProxy(
        FakeSocksBackend(),
        resetInvoker: (_) async {
          socksResetCalls += 1;
          return '{"ok":true,"addr":"127.0.0.1:61235"}';
        },
      )..start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY');

      final connectivity = _FakeConnectivity();
      addTearDown(connectivity.close);

      var watchRestarts = 0;
      final coordinator = AppResumeCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        resetSocksProxy: ({required isStillCurrent}) {
          if (!socksProxy.isRunning) return false;
          unawaited(socksProxy.resetAsync());
          return true;
        },
        resetRelay: () async => relayResetCalls += 1,
        connectivity: connectivity,
        initialState: AppLifecycleState.paused,
      );
      addTearDown(coordinator.dispose);
      coordinator.attachShell(
        onBackground: () {},
        onResumedAfterReset: () => watchRestarts += 1,
      );

      connectivity.emitChange();
      await Future<void>.delayed(Duration.zero);

      expect(relayResetCalls, 0);
      expect(socksResetCalls, 0);
      expect(watchRestarts, 0);
      expect(roomClient.fetchCount, 0);
    });

    test(
      'generation race drops stale callbacks when backgrounded mid-roam',
      () async {
        final roomClient = FakeRoomClient(
          info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
        );
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          roomClient,
        );
        addTearDown(roomController.dispose);
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);

        final relayGate = Completer<void>();
        final socksGate = Completer<String>();
        final socksProxy = TunnSocksProxy(
          FakeSocksBackend(),
          resetInvoker: (_) => socksGate.future,
        )..start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY');

        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);

        var watchRestarts = 0;
        var endpointChanges = 0;
        final coordinator = AppResumeCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          resetSocksProxy: ({required isStillCurrent}) {
            if (!socksProxy.isRunning) return false;
            final beforeAddr = socksProxy.endpoint?.addr;
            unawaited(() async {
              final ep = await socksProxy.resetAsync();
              if (!isStillCurrent()) return;
              if (beforeAddr != null && ep.addr != beforeAddr) {
                endpointChanges += 1;
              }
            }());
            return true;
          },
          resetRelay: () => relayGate.future,
          connectivity: connectivity,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(coordinator.dispose);
        coordinator.attachShell(
          onBackground: () {},
          onResumedAfterReset: () => watchRestarts += 1,
        );

        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);

        // Background before the in-flight roam completes.
        coordinator.handleLifecycleState(AppLifecycleState.paused);
        relayGate.complete();
        socksGate.complete('{"ok":true,"addr":"127.0.0.1:61236"}');
        await Future<void>.delayed(Duration.zero);

        expect(watchRestarts, 0);
        expect(endpointChanges, 0);
        expect(roomClient.fetchCount, 0);
      },
    );

    test('update swaps connectivity subscription cleanly', () async {
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'ios', nodes: [])),
      );
      addTearDown(roomController.dispose);
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.noNetwork(),
      );
      addTearDown(workspace.dispose);

      final conn1 = _FakeConnectivity();
      final conn2 = _FakeConnectivity();
      addTearDown(conn1.close);
      addTearDown(conn2.close);

      var relayResetCalls = 0;
      final coordinator = AppResumeCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        resetRelay: () async => relayResetCalls += 1,
        connectivity: conn1,
        initialState: AppLifecycleState.resumed,
      );
      addTearDown(coordinator.dispose);

      coordinator.update(
        roomController: roomController,
        workspaceController: workspace,
        resetRelay: () async => relayResetCalls += 1,
        connectivity: conn2,
      );

      conn1.emitChange();
      await Future<void>.delayed(Duration.zero);
      expect(relayResetCalls, 0);

      conn2.emitChange();
      await Future<void>.delayed(Duration.zero);
      expect(relayResetCalls, 1);
    });

    test(
      'tears down and restarts active RoomWatchCoordinator watch on foreground roam',
      () async {
        final roomClient = FakeRoomClient(
          info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
        );
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          roomClient,
        );
        addTearDown(roomController.dispose);
        await roomController.init();

        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);

        final watchSource = FakeRoomWatchSource();
        final watchCoordinator = RoomWatchCoordinator(
          roomController: roomController,
          canWatch: () => true,
          source: watchSource,
        );
        addTearDown(watchCoordinator.dispose);
        watchCoordinator.sync();
        expect(watchSource.handles, hasLength(1));
        expect(watchSource.handles.first.stopped, isFalse);

        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);

        var backgroundCalls = 0;
        final coordinator = AppResumeCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          resetRelay: () async {},
          connectivity: connectivity,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(coordinator.dispose);
        coordinator.attachShell(
          onBackground: () => backgroundCalls += 1,
          onResumedAfterReset: watchCoordinator.sync,
          onForegroundNetworkReset: watchCoordinator.restart,
        );

        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);

        expect(backgroundCalls, 0);
        expect(watchSource.handles, hasLength(2));
        expect(watchSource.handles.first.stopped, isTrue);
        expect(watchSource.handles.last.stopped, isFalse);
        expect(watchCoordinator.isWatching, isTrue);
      },
    );

    test(
      'probes dial library exactly once per network change with a live roaming terminal session',
      () async {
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
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(roamingSession),
        );
        addTearDown(workspace.dispose);
        final sessionController = workspace.open(buildHost('node-2'));
        await sessionController.connect();

        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
          ),
        );
        addTearDown(roomController.dispose);

        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);

        final coordinator = AppResumeCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          dialLibrary: dialBackend,
          resetRelay: () async {},
          connectivity: connectivity,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(coordinator.dispose);

        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);

        expect(dialBackend.probes, [0]);
        expect(roamingSession.rehomeCount, 0);
      },
    );

    test(
      'triggers workspaceController.handleAppResumed once on foreground network roam with a disconnected session',
      () async {
        var attempts = 0;
        final workspace = _CountingResumeWorkspaceController(
          FakeTerminalRepository.callback((host, initialTabId, callIndex) async {
            attempts += 1;
            if (attempts == 1) {
              throw Exception('network unreachable');
            }
            return FakeTerminalSession();
          }),
        );
        addTearDown(workspace.dispose);

        final session = workspace.open(buildHost('node-roam'));
        await session.connect();
        expect(session.isConnected, isFalse);
        expect(attempts, 1);

        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
          ),
        );
        addTearDown(roomController.dispose);

        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);

        final coordinator = AppResumeCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          resetRelay: () async {},
          connectivity: connectivity,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(coordinator.dispose);

        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);
        await Future<void>.delayed(Duration.zero);

        expect(workspace.handleAppResumedCount, 1);
        expect(attempts, 2);
        expect(session.isConnected, isTrue);
      },
    );

    test(
      'serializes Phase 1 resetRelay and coalesces multiple concurrent triggers into one trailing run',
      () async {
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
          ),
        );
        addTearDown(roomController.dispose);
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);
        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);

        final gates = <Completer<void>>[];
        var activeResets = 0;
        var maxConcurrentResets = 0;
        var phase2Calls = 0;
        var phase2SawActiveReset = false;

        final coordinator = AppResumeCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          resetRelay: () {
            activeResets += 1;
            if (activeResets > maxConcurrentResets) {
              maxConcurrentResets = activeResets;
            }
            final gate = Completer<void>();
            gates.add(gate);
            return gate.future.whenComplete(() {
              activeResets -= 1;
            });
          },
          connectivity: connectivity,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(coordinator.dispose);
        coordinator.attachShell(
          onBackground: () {},
          onResumedAfterReset: () {},
          onForegroundNetworkReset: () {
            phase2Calls += 1;
            if (activeResets > 0) {
              phase2SawActiveReset = true;
            }
          },
        );

        // Emit three foreground network changes while #1 is still in flight.
        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);
        connectivity.emitChange();
        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);

        expect(gates, hasLength(1));
        expect(maxConcurrentResets, 1);
        expect(phase2Calls, 0);

        // Complete #1 -> stale Phase 2 is skipped and exactly one coalesced
        // trailing reset (#2) starts.
        gates[0].complete();
        await Future<void>.delayed(Duration.zero);

        expect(gates, hasLength(2));
        expect(maxConcurrentResets, 1);
        expect(phase2Calls, 0);

        // Complete #2 -> Phase 2 runs once with no active reset.
        gates[1].complete();
        await Future<void>.delayed(Duration.zero);

        expect(gates, hasLength(2));
        expect(maxConcurrentResets, 1);
        expect(phase2Calls, 1);
        expect(phase2SawActiveReset, isFalse);
      },
    );

    test(
      'serializes background resume behind an in-flight foreground roam resetRelay',
      () async {
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
          ),
        );
        addTearDown(roomController.dispose);
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);
        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);

        final gates = <Completer<void>>[];
        var foregroundPhase2 = 0;
        var backgroundResumePhase2 = 0;

        final coordinator = AppResumeCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          resetRelay: () {
            final gate = Completer<void>();
            gates.add(gate);
            return gate.future;
          },
          connectivity: connectivity,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(coordinator.dispose);
        coordinator.attachShell(
          onBackground: () {},
          onResumedAfterReset: () => backgroundResumePhase2 += 1,
          onForegroundNetworkReset: () => foregroundPhase2 += 1,
        );

        // Start foreground roam #1.
        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);
        expect(gates, hasLength(1));

        // Background then resume while #1 is still in flight.
        coordinator.handleLifecycleState(AppLifecycleState.paused);
        coordinator.handleLifecycleState(AppLifecycleState.resumed);
        await Future<void>.delayed(Duration.zero);

        expect(gates, hasLength(1));
        expect(coordinator.isForeground, isFalse);

        // Finishing #1 starts #2 for the queued background resume.
        gates[0].complete();
        await Future<void>.delayed(Duration.zero);
        expect(gates, hasLength(2));
        expect(coordinator.isForeground, isFalse);
        expect(foregroundPhase2, 0);
        expect(backgroundResumePhase2, 0);

        // Finishing #2 completes background resume Phase 2.
        gates[1].complete();
        await Future<void>.delayed(Duration.zero);
        expect(coordinator.isForeground, isTrue);
        expect(foregroundPhase2, 0);
        expect(backgroundResumePhase2, 1);
      },
    );

    test(
      'does not wedge single-flight loop if resetRelay or Phase 2 callback throws',
      () async {
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
          ),
        );
        addTearDown(roomController.dispose);
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);
        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);

        var resetAttempts = 0;
        var shouldThrowInCallback = true;
        var phase2Successes = 0;

        final uncaught = <Object>[];
        late final AppResumeCoordinator coordinator;
        await runZonedGuarded(
          () async {
            coordinator = AppResumeCoordinator(
              roomController: roomController,
              workspaceController: workspace,
              resetRelay: () async {
                resetAttempts += 1;
                if (resetAttempts == 1) {
                  throw StateError('transient relay reset failure');
                }
              },
              connectivity: connectivity,
              initialState: AppLifecycleState.resumed,
            );
            addTearDown(coordinator.dispose);
            coordinator.attachShell(
              onBackground: () {},
              onResumedAfterReset: () {},
              onForegroundNetworkReset: () {
                if (shouldThrowInCallback) {
                  shouldThrowInCallback = false;
                  throw StateError('simulated phase2 callback error');
                }
                phase2Successes += 1;
              },
            );

            // First trigger: resetRelay throws (caught by _runSafely) and Phase 2
            // callback throws (caught by zone, finally must still clear in-flight).
            connectivity.emitChange();
            await Future<void>.delayed(Duration.zero);
          },
          (error, _) => uncaught.add(error),
        );
        expect(resetAttempts, 1);
        expect(uncaught, hasLength(1));

        // Second trigger must still run end-to-end (coordinator is not wedged).
        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);
        expect(resetAttempts, 2);
        expect(phase2Successes, 1);
      },
    );
  });
}

class _CountingResumeWorkspaceController extends TerminalWorkspaceController {
  _CountingResumeWorkspaceController(super.repository);

  int handleAppResumedCount = 0;

  @override
  Future<void> handleAppResumed() {
    handleAppResumedCount += 1;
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
