import 'dart:async';
import 'dart:ffi';
import 'dart:typed_data';

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/domain/app_authenticator.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/main.dart';

import 'support/test_doubles.dart';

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

  Future<
    ({
      List<String> events,
      FakeRoomClient roomClient,
      FakeRoomWatchSource watchSource,
      CountingTerminalRepository? terminalRepo,
      AppLockController lockController,
    })
  >
  pumpTunnApp(
    WidgetTester tester, {
    bool openDeadTerminal = false,
    bool unlock = true,
    AppAuthenticator? authenticator,
    Future<String> Function(List<String> events, String addr)?
    socksResetInvoker,
    Future<void> Function(List<String> events)? resetRelay,
    TunnDialBackend? dialLibrary,
  }) async {
    final events = <String>[];
    final roomClient = FakeRoomClient(
      info: testRoom,
      onFetch: () => events.add('room_refresh'),
    );
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      roomClient,
    );

    CountingTerminalRepository? countingRepo;
    final SshTerminalRepository terminalRepo;
    TrackableTerminalSession? initialSession;
    if (openDeadTerminal) {
      initialSession = TrackableTerminalSession();
      countingRepo = CountingTerminalRepository((count) {
        if (count > 0) events.add('terminal_reconnect');
        return count == 0 ? initialSession! : TrackableTerminalSession();
      });
      terminalRepo = countingRepo;
    } else {
      terminalRepo = NoNetworkTerminalRepository();
    }

    final workspaceController = TerminalWorkspaceController(terminalRepo);
    addTearDown(workspaceController.dispose);
    if (openDeadTerminal) {
      final sessionCtrl = workspaceController.open(buildHost('laptop'));
      await sessionCtrl.connect();
      initialSession!.alive = false;
    }

    TunnSocksProxy? socksProxy;
    if (socksResetInvoker != null) {
      socksProxy = TunnSocksProxy(
        FakeSocksBackend(),
        resetInvoker: (addr) => socksResetInvoker(events, addr),
      )..start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY');
    }

    final watchSource = FakeRoomWatchSource(
      onStart: () => events.add('room_watch_start'),
    );
    final lockController = AppLockController(
      authenticator ?? AlwaysAuthenticates(),
    );
    if (unlock) {
      await lockController.unlock();
    }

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
        resetRelay: resetRelay == null ? null : () => resetRelay(events),
        dialLibrary: dialLibrary,
        roomWatch: watchSource,
      ),
    );
    await settle(tester);

    return (
      events: events,
      roomClient: roomClient,
      watchSource: watchSource,
      terminalRepo: countingRepo,
      lockController: lockController,
    );
  }

  testWidgets(
    'transient inactive -> resumed does NOT reset relay/socks or restart RoomWatch',
    (tester) async {
      final h = await pumpTunnApp(
        tester,
        openDeadTerminal: true,
        socksResetInvoker: (events, _) async {
          events.add('socks_reset');
          return '{"ok":true}';
        },
        resetRelay: (events) async => events.add('relay_reset'),
      );

      expect(h.roomClient.fetchCount, 1);
      expect(h.watchSource.handles, hasLength(1));
      expect(h.watchSource.handles.single.stopCount, 0);
      h.events.clear();

      // Transient overlay (Control Center, Face ID, Notification Center):
      // inactive -> resumed without paused/hidden/detached.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      expect(h.watchSource.handles.single.stopCount, 0);

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      expect(h.events, isEmpty);
      expect(h.roomClient.fetchCount, 1);
      expect(h.terminalRepo!.connectCount, 1);
      expect(h.watchSource.handles, hasLength(1));
      expect(h.watchSource.handles.single.stopCount, 0);
    },
  );

  testWidgets(
    'paused/hidden -> resumed awaits relay reset BEFORE Phase 2 while SOCKS reset runs in background',
    (tester) async {
      var relayResetGate = Completer<void>();
      var socksResetGate = Completer<String>();
      final h = await pumpTunnApp(
        tester,
        openDeadTerminal: true,
        socksResetInvoker: (events, _) async {
          events.add('socks_reset_start');
          final reply = await socksResetGate.future;
          events.add('socks_reset_done');
          return reply;
        },
        resetRelay: (events) async {
          events.add('relay_reset_start');
          await relayResetGate.future;
          events.add('relay_reset_done');
        },
      );
      h.events.clear();

      // 1. iOS background -> foreground sequence: paused -> inactive -> resumed.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      expect(h.watchSource.handles.single.stopCount, 1);

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await tester.pump();

      // Phase 2 MUST NOT start while relay reset is pending.
      expect(h.events, containsAll(['relay_reset_start', 'socks_reset_start']));
      expect(h.events, isNot(contains('room_refresh')));
      expect(h.events, isNot(contains('terminal_reconnect')));
      expect(h.events, isNot(contains('room_watch_start')));
      expect(h.watchSource.handles, hasLength(1));

      // Completing relay reset unblocks Phase 2 even while SOCKS reset is pending.
      relayResetGate.complete();
      await settle(tester);

      expect(
        h.events,
        containsAll([
          'relay_reset_done',
          'room_refresh',
          'terminal_reconnect',
          'room_watch_start',
        ]),
      );
      expect(h.events, isNot(contains('socks_reset_done')));
      expect(h.roomClient.fetchCount, 2);
      expect(h.terminalRepo!.connectCount, 2);
      expect(h.watchSource.handles, hasLength(2));
      expect(h.watchSource.handles[1].stopCount, 0);

      socksResetGate.complete('{"ok":true}');
      await settle(tester);

      final relayDoneIdx = h.events.indexOf('relay_reset_done');
      final socksDoneIdx = h.events.indexOf('socks_reset_done');
      for (final phase2 in [
        'room_refresh',
        'terminal_reconnect',
        'room_watch_start',
      ]) {
        final idx = h.events.indexOf(phase2);
        expect(idx, greaterThan(relayDoneIdx));
        expect(idx, lessThan(socksDoneIdx));
      }

      // 2. hidden -> resumed also triggers Phase 1 -> Phase 2 cleanly.
      h.events.clear();
      relayResetGate = Completer<void>()..complete();
      socksResetGate = Completer<String>()..complete('{"ok":true}');

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.hidden);
      await tester.pump();
      expect(h.watchSource.handles[1].stopCount, 1);

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      expect(
        h.events.indexOf('room_refresh'),
        greaterThan(h.events.indexOf('relay_reset_done')),
      );
      expect(
        h.events.indexOf('room_watch_start'),
        greaterThan(h.events.indexOf('relay_reset_done')),
      );
      expect(h.watchSource.handles, hasLength(3));
    },
  );

  testWidgets(
    're-backgrounding while Phase 1 resets are in flight cancels stale Phase 2',
    (tester) async {
      var resetCount = 0;
      final firstResetGate = Completer<void>();
      final secondResetGate = Completer<void>();

      final h = await pumpTunnApp(
        tester,
        resetRelay: (_) async {
          resetCount += 1;
          await (resetCount == 1 ? firstResetGate : secondResetGate).future;
        },
      );
      h.events.clear();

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
      expect(h.events, isEmpty);
      expect(h.watchSource.handles, hasLength(1));

      // Second resume runs Phase 1 + Phase 2 cleanly.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await tester.pump();
      expect(resetCount, 2);
      secondResetGate.complete();
      await settle(tester);

      expect(h.events, containsAll(['room_refresh', 'room_watch_start']));
      expect(h.watchSource.handles, hasLength(2));
    },
  );

  testWidgets(
    'reset errors are non-fatal and still proceed to refresh, reconnect, and RoomWatch',
    (tester) async {
      final h = await pumpTunnApp(
        tester,
        socksResetInvoker: (_, _) async => '{"error":"reset failed"}',
        resetRelay: (_) async => throw StateError('relay reset failed'),
      );
      h.events.clear();

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      expect(h.events, containsAll(['room_refresh', 'room_watch_start']));
      expect(h.watchSource.handles, hasLength(2));
    },
  );

  testWidgets(
    'locked app preserves LockPage and ignores transient inactive -> resumed',
    (tester) async {
      final h = await pumpTunnApp(
        tester,
        unlock: false,
        authenticator: ScriptedAuthenticator(AppAuthenticationResult.cancelled),
        resetRelay: (events) async => events.add('relay_reset'),
      );

      expect(h.lockController.isUnlocked, isFalse);
      expect(h.events, isEmpty);

      // Face ID / biometric prompt causes inactive -> resumed.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      expect(h.lockController.isUnlocked, isFalse);
      expect(h.events, isEmpty);
      expect(h.watchSource.handles, isEmpty);
    },
  );

  testWidgets(
    'foreground resume invokes dialLibrary.probe("") after resetRelay, while transient inactive -> resumed does not',
    (tester) async {
      final dialEvents = <String>[];
      final dialBackend = _RecordingDialProbeBackend(dialEvents);
      final h = await pumpTunnApp(tester, dialLibrary: dialBackend);
      h.events.clear();
      dialEvents.clear();
      dialBackend.probedIds.clear();

      // Transient inactive -> resumed must NOT probe dial sessions.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      expect(dialBackend.probedIds, isEmpty);
      expect(h.events, isEmpty);
      expect(dialEvents, isEmpty);

      // Real background (paused -> inactive -> resumed) must run resetRelay
      // first, then invoke dialLibrary.probe('').
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await settle(tester);

      expect(dialBackend.probedIds, ['']);
      final resetIdx = dialEvents.indexOf('relay_reset');
      final probeIdx = dialEvents.indexOf('dial_probe:');
      expect(resetIdx, greaterThanOrEqualTo(0));
      expect(probeIdx, greaterThan(resetIdx));
    },
  );
}
