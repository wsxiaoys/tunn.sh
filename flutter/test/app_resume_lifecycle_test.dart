import 'dart:async';
import 'dart:ffi';
import 'dart:typed_data';

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_socks_library.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/domain/app_authenticator.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/main.dart';

import 'support/test_doubles.dart';

class _RecordingRoomClient implements RoomClient {
  _RecordingRoomClient(this.events, this.info);

  final List<String> events;
  final RoomInfo info;
  int fetchCount = 0;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {
    fetchCount += 1;
    events.add('room_refresh');
    return info;
  }
}

class _FakeWatchHandle implements RoomWatchHandle {
  final StreamController<String> _controller = StreamController<String>();
  int stopCount = 0;

  @override
  Stream<String> get lines => _controller.stream;

  @override
  void stop() {
    stopCount += 1;
    if (!_controller.isClosed) {
      unawaited(_controller.close());
    }
  }
}

class _RecordingRoomWatchSource implements RoomWatchSource {
  _RecordingRoomWatchSource(this.events);

  final List<String> events;
  final List<_FakeWatchHandle> handles = <_FakeWatchHandle>[];

  @override
  RoomWatchHandle start({
    required RelayConfig relay,
    required RoomIdentity identity,
    String relayHostKey = '',
  }) {
    events.add('room_watch_start');
    final handle = _FakeWatchHandle();
    handles.add(handle);
    return handle;
  }
}

class _FakeSocksBackend implements TunnSocksBackend {
  final List<String> resets = <String>[];

  @override
  String start({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String nodesJson,
  }) => '{"addr":"127.0.0.1:54321","user":"u","pass":"p"}';

  @override
  String updateNodes(String addr, String nodesJson) => '{"ok":true}';

  @override
  String reset(String addr) {
    resets.add(addr);
    return '{"ok":true}';
  }

  @override
  void stop(String addr) {}
}

class _RecordingDialProbeBackend implements TunnDialBackend {
  _RecordingDialProbeBackend(this.events);

  final List<String> events;
  final List<String> probedIds = <String>[];

  @override
  void probe(String id) {
    probedIds.add(id);
    events.add('dial_probe:$id');
  }

  @override
  String resetRelay() {
    events.add('relay_reset');
    return '{"ok":true}';
  }

  @override
  String start({
    required String relay,
    required String target,
    required String port,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int dartPort,
    required Pointer<Void> dartApi,
  }) => throw UnimplementedError();

  @override
  int write(String id, Uint8List data) => throw UnimplementedError();

  @override
  void stop(String id) => throw UnimplementedError();

  @override
  String netcheck(String relay) => throw UnimplementedError();

  @override
  String roomInfo({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) => throw UnimplementedError();

  @override
  String ping({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) => throw UnimplementedError();

  @override
  String relayExec({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
  }) => throw UnimplementedError();

  @override
  String roomWatchStart({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  }) => throw UnimplementedError();

  @override
  void roomWatchStop(String id) => throw UnimplementedError();
}

void main() {
  const testRoom = RoomInfo(
    room: 'ab12',
    self: 'meng',
    nodes: [
      RoomNode(name: 'laptop', online: true, hostKey: 'ssh-ed25519 LAPTOP'),
    ],
  );

  Future<void> settle(WidgetTester tester) async {
    await tester.runAsync(() => Future<void>.delayed(Duration.zero));
    for (var i = 0; i < 10; i++) {
      await tester.pump(const Duration(milliseconds: 20));
    }
  }

  testWidgets(
    'transient inactive -> resumed does NOT reset relay/socks or restart RoomWatch',
    (tester) async {
      final events = <String>[];
      final roomClient = _RecordingRoomClient(events, testRoom);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );

      final initialSession = TrackableTerminalSession();
      final terminalRepo = CountingTerminalRepository((count) {
        if (count > 0) events.add('terminal_reconnect');
        return count == 0 ? initialSession : TrackableTerminalSession();
      });
      final workspaceController = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspaceController.dispose);

      // Open a terminal session and mark it dead so handleAppResumed() would
      // reconnect it if triggered.
      final sessionCtrl = workspaceController.open(buildHost('laptop'));
      await sessionCtrl.connect();
      initialSession.alive = false;

      final socksBackend = _FakeSocksBackend();
      final socksProxy = TunnSocksProxy(
        socksBackend,
        resetInvoker: (addr) async {
          events.add('socks_reset');
          return '{"ok":true}';
        },
      )..start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY');

      final watchSource = _RecordingRoomWatchSource(events);
      final lockController = AppLockController(AlwaysAuthenticates());
      await lockController.unlock();

      await tester.pumpWidget(
        TunnApp(
          themeController: ThemeController(InMemoryThemePreferences()),
          lockController: lockController,
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspaceController,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          socksProxy: socksProxy,
          resetRelay: () async {
            events.add('relay_reset');
          },
          roomWatch: watchSource,
        ),
      );
      await settle(tester);

      // Baseline after initial mount: 1 room fetch, 1 watch handle, 0 stops.
      expect(roomClient.fetchCount, 1);
      expect(watchSource.handles, hasLength(1));
      expect(watchSource.handles.single.stopCount, 0);
      events.clear();

      // Transient overlay (Control Center, Face ID, Notification Center):
      // inactive -> resumed without paused/hidden/detached.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      expect(watchSource.handles.single.stopCount, 0);

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      expect(events, isEmpty);
      expect(roomClient.fetchCount, 1);
      expect(terminalRepo.connectCount, 1);
      expect(watchSource.handles, hasLength(1));
      expect(watchSource.handles.single.stopCount, 0);
    },
  );

  testWidgets(
    'paused -> inactive -> resumed awaits relay reset BEFORE Phase 2 while SOCKS reset runs in parallel in background',
    (tester) async {
      final events = <String>[];
      final roomClient = _RecordingRoomClient(events, testRoom);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );

      final initialSession = TrackableTerminalSession();
      final terminalRepo = CountingTerminalRepository((count) {
        if (count > 0) events.add('terminal_reconnect');
        return count == 0 ? initialSession : TrackableTerminalSession();
      });
      final workspaceController = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspaceController.dispose);

      final sessionCtrl = workspaceController.open(buildHost('laptop'));
      await sessionCtrl.connect();
      initialSession.alive = false;

      final relayResetGate = Completer<void>();
      final socksResetGate = Completer<String>();

      final socksProxy = TunnSocksProxy(
        _FakeSocksBackend(),
        resetInvoker: (addr) async {
          events.add('socks_reset_start');
          final reply = await socksResetGate.future;
          events.add('socks_reset_done');
          return reply;
        },
      )..start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY');

      final watchSource = _RecordingRoomWatchSource(events);
      final lockController = AppLockController(AlwaysAuthenticates());
      await lockController.unlock();

      await tester.pumpWidget(
        TunnApp(
          themeController: ThemeController(InMemoryThemePreferences()),
          lockController: lockController,
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspaceController,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          socksProxy: socksProxy,
          resetRelay: () async {
            events.add('relay_reset_start');
            await relayResetGate.future;
            events.add('relay_reset_done');
          },
          roomWatch: watchSource,
        ),
      );
      await settle(tester);

      expect(roomClient.fetchCount, 1);
      expect(watchSource.handles, hasLength(1));
      events.clear();

      // iOS background -> foreground sequence: paused -> inactive -> resumed.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      expect(watchSource.handles.single.stopCount, 1);

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await tester.pump();

      // Phase 1 relay reset and background SOCKS reset have started, but
      // Phase 2 MUST NOT have started yet while relay reset is pending.
      expect(events, containsAll(['relay_reset_start', 'socks_reset_start']));
      expect(events, isNot(contains('room_refresh')));
      expect(events, isNot(contains('terminal_reconnect')));
      expect(events, isNot(contains('room_watch_start')));
      expect(watchSource.handles, hasLength(1));

      // Completing relay reset IMMEDIATELY unblocks Phase 2 even while SOCKS
      // reset is still pending in the background.
      relayResetGate.complete();
      await settle(tester);

      expect(events, contains('relay_reset_done'));
      expect(events, contains('room_refresh'));
      expect(events, contains('terminal_reconnect'));
      expect(events, contains('room_watch_start'));
      expect(events, isNot(contains('socks_reset_done')));
      expect(roomClient.fetchCount, 2);
      expect(terminalRepo.connectCount, 2);
      expect(watchSource.handles, hasLength(2));
      expect(watchSource.handles[1].stopCount, 0);

      // Background SOCKS reset still completes cleanly afterwards.
      socksResetGate.complete('{"ok":true}');
      await settle(tester);

      final relayDoneIdx = events.indexOf('relay_reset_done');
      final socksDoneIdx = events.indexOf('socks_reset_done');
      final refreshIdx = events.indexOf('room_refresh');
      final reconnectIdx = events.indexOf('terminal_reconnect');
      final watchIdx = events.indexOf('room_watch_start');

      expect(relayDoneIdx, greaterThanOrEqualTo(0));
      expect(socksDoneIdx, greaterThanOrEqualTo(0));
      expect(refreshIdx, greaterThan(relayDoneIdx));
      expect(reconnectIdx, greaterThan(relayDoneIdx));
      expect(watchIdx, greaterThan(relayDoneIdx));
      expect(refreshIdx, lessThan(socksDoneIdx));
      expect(reconnectIdx, lessThan(socksDoneIdx));
      expect(watchIdx, lessThan(socksDoneIdx));
    },
  );

  testWidgets(
    'hidden -> resumed awaits relay reset before Phase 2 and runs SOCKS reset in background',
    (tester) async {
      final events = <String>[];
      final roomClient = _RecordingRoomClient(events, testRoom);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );

      final initialSession = TrackableTerminalSession();
      final terminalRepo = CountingTerminalRepository((count) {
        if (count > 0) events.add('terminal_reconnect');
        return count == 0 ? initialSession : TrackableTerminalSession();
      });
      final workspaceController = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspaceController.dispose);

      final sessionCtrl = workspaceController.open(buildHost('laptop'));
      await sessionCtrl.connect();
      initialSession.alive = false;

      final socksProxy = TunnSocksProxy(
        _FakeSocksBackend(),
        resetInvoker: (_) async {
          events.add('socks_reset');
          return '{"ok":true}';
        },
      )..start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY');

      final watchSource = _RecordingRoomWatchSource(events);
      final lockController = AppLockController(AlwaysAuthenticates());
      await lockController.unlock();

      await tester.pumpWidget(
        TunnApp(
          themeController: ThemeController(InMemoryThemePreferences()),
          lockController: lockController,
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspaceController,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          socksProxy: socksProxy,
          resetRelay: () async {
            events.add('relay_reset');
          },
          roomWatch: watchSource,
        ),
      );
      await settle(tester);
      events.clear();

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.hidden);
      await tester.pump();
      expect(watchSource.handles.single.stopCount, 1);

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      final relayIdx = events.indexOf('relay_reset');
      final socksIdx = events.indexOf('socks_reset');

      expect(relayIdx, greaterThanOrEqualTo(0));
      expect(socksIdx, greaterThanOrEqualTo(0));
      expect(events.indexOf('room_refresh'), greaterThan(relayIdx));
      expect(events.indexOf('terminal_reconnect'), greaterThan(relayIdx));
      expect(events.indexOf('room_watch_start'), greaterThan(relayIdx));
    },
  );

  testWidgets(
    're-backgrounding while Phase 1 resets are in flight cancels stale Phase 2',
    (tester) async {
      final events = <String>[];
      final roomClient = _RecordingRoomClient(events, testRoom);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );
      final workspaceController = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspaceController.dispose);

      var resetCount = 0;
      final firstResetGate = Completer<void>();
      final secondResetGate = Completer<void>();

      final watchSource = _RecordingRoomWatchSource(events);
      final lockController = AppLockController(AlwaysAuthenticates());
      await lockController.unlock();

      await tester.pumpWidget(
        TunnApp(
          themeController: ThemeController(InMemoryThemePreferences()),
          lockController: lockController,
          roomController: roomController,
          terminalRepository: NoNetworkTerminalRepository(),
          workspaceController: workspaceController,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          resetRelay: () async {
            resetCount += 1;
            if (resetCount == 1) {
              await firstResetGate.future;
            } else {
              await secondResetGate.future;
            }
          },
          roomWatch: watchSource,
        ),
      );
      await settle(tester);
      events.clear();

      // First resume starts Phase 1.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await tester.pump();
      expect(resetCount, 1);

      // Re-background before Phase 1 completes.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      firstResetGate.complete();
      await settle(tester);

      // Stale Phase 2 MUST NOT run while backgrounded.
      expect(events, isEmpty);
      expect(watchSource.handles, hasLength(1));

      // Second resume runs Phase 1 + Phase 2 cleanly.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await tester.pump();
      expect(resetCount, 2);
      secondResetGate.complete();
      await settle(tester);

      expect(events, containsAll(['room_refresh', 'room_watch_start']));
      expect(watchSource.handles, hasLength(2));
    },
  );

  testWidgets(
    'reset errors are non-fatal and still proceed to refresh, reconnect, and RoomWatch',
    (tester) async {
      final events = <String>[];
      final roomClient = _RecordingRoomClient(events, testRoom);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );
      final workspaceController = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspaceController.dispose);

      final socksProxy = TunnSocksProxy(
        _FakeSocksBackend(),
        resetInvoker: (_) async => '{"error":"reset failed"}',
      )..start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY');

      final watchSource = _RecordingRoomWatchSource(events);
      final lockController = AppLockController(AlwaysAuthenticates());
      await lockController.unlock();

      await tester.pumpWidget(
        TunnApp(
          themeController: ThemeController(InMemoryThemePreferences()),
          lockController: lockController,
          roomController: roomController,
          terminalRepository: NoNetworkTerminalRepository(),
          workspaceController: workspaceController,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          socksProxy: socksProxy,
          resetRelay: () async => throw StateError('relay reset failed'),
          roomWatch: watchSource,
        ),
      );
      await settle(tester);
      events.clear();

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      expect(events, containsAll(['room_refresh', 'room_watch_start']));
      expect(watchSource.handles, hasLength(2));
    },
  );

  testWidgets(
    'locked app preserves LockPage and ignores transient inactive -> resumed',
    (tester) async {
      final events = <String>[];
      final roomClient = _RecordingRoomClient(events, testRoom);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );
      final workspaceController = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspaceController.dispose);

      // Authenticator that stays locked (cancelled).
      final lockController = AppLockController(
        ScriptedAuthenticator(AppAuthenticationResult.cancelled),
      );
      final watchSource = _RecordingRoomWatchSource(events);

      await tester.pumpWidget(
        TunnApp(
          themeController: ThemeController(InMemoryThemePreferences()),
          lockController: lockController,
          roomController: roomController,
          terminalRepository: NoNetworkTerminalRepository(),
          workspaceController: workspaceController,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          resetRelay: () async {
            events.add('relay_reset');
          },
          roomWatch: watchSource,
        ),
      );
      await settle(tester);

      expect(lockController.isUnlocked, isFalse);
      expect(events, isEmpty);

      // Face ID / biometric prompt causes inactive -> resumed.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      expect(lockController.isUnlocked, isFalse);
      expect(events, isEmpty);
      expect(watchSource.handles, isEmpty);
    },
  );

  testWidgets(
    'foreground resume invokes dialLibrary.probe("") after resetRelay, while transient inactive -> resumed does not',
    (tester) async {
      final events = <String>[];
      final dialBackend = _RecordingDialProbeBackend(events);
      final roomClient = _RecordingRoomClient(events, testRoom);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );
      final workspaceController = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspaceController.dispose);
      final watchSource = _RecordingRoomWatchSource(events);
      final lockController = AppLockController(AlwaysAuthenticates());
      await lockController.unlock();

      await tester.pumpWidget(
        TunnApp(
          themeController: ThemeController(InMemoryThemePreferences()),
          lockController: lockController,
          roomController: roomController,
          terminalRepository: NoNetworkTerminalRepository(),
          workspaceController: workspaceController,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          dialLibrary: dialBackend,
          roomWatch: watchSource,
        ),
      );
      await settle(tester);
      events.clear();
      dialBackend.probedIds.clear();

      // Transient inactive -> resumed must NOT probe dial sessions.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      expect(dialBackend.probedIds, isEmpty);
      expect(events, isEmpty);

      // Real background (paused -> inactive -> resumed) must run resetRelay
      // first, then invoke dialLibrary.probe('').
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      expect(dialBackend.probedIds, ['']);
      final resetIdx = events.indexOf('relay_reset');
      final probeIdx = events.indexOf('dial_probe:');
      expect(resetIdx, greaterThanOrEqualTo(0));
      expect(probeIdx, greaterThan(resetIdx));
    },
  );
}
