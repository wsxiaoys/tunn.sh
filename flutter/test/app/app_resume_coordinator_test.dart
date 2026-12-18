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
          socksProxy: socksProxy,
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
          onSocksEndpointChanged: (ep) => endpointChanges.add(ep.addr),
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
        socksProxy: socksProxy,
        resetRelay: () async => relayResetCalls += 1,
        connectivity: connectivity,
        initialState: AppLifecycleState.paused,
      );
      addTearDown(coordinator.dispose);
      coordinator.attachShell(
        onBackground: () {},
        onResumedAfterReset: () => watchRestarts += 1,
        onSocksEndpointChanged: (_) {},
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
          socksProxy: socksProxy,
          resetRelay: () => relayGate.future,
          connectivity: connectivity,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(coordinator.dispose);
        coordinator.attachShell(
          onBackground: () {},
          onResumedAfterReset: () => watchRestarts += 1,
          onSocksEndpointChanged: (_) => endpointChanges += 1,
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
          onSocksEndpointChanged: (_) {},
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
