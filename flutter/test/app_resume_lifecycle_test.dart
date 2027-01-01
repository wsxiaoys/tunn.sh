import 'dart:async';

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_ssh_backend.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/main.dart';

import 'support/core_doubles.dart';
import 'support/pump_helpers.dart';
import 'support/room_doubles.dart';
import 'support/sftp_doubles.dart';
import 'support/terminal_doubles.dart';

void main() {
  const testRoom = RoomInfo(
    room: 'ab12',
    self: 'meng',
    nodes: [
      RoomNode(
        name: 'laptop',
        status: NodeStatus.online,
        hostKey: 'ssh-ed25519 LAPTOP',
      ),
    ],
  );

  /// Advances both the FakeAsync zone and the root microtask queue once.
  ///
  /// `TerminalSessionTransport.closeSession()` awaits
  /// `StreamSubscription.cancel()` on stdout/stderr/done, which in Dart's
  /// `dart:async` returns `Future._nullFuture` whose continuation drains on
  /// the root zone's microtask queue rather than inside `FakeAsync`.
  Future<void> pumpOnce(WidgetTester tester) async {
    await tester.pump();
    await tester.runAsync(() => Future<void>.microtask(() {}));
    await tester.pump();
  }

  /// Drains pending FakeAsync and root-zone microtasks for negative assertions
  /// (verifying that no unwanted background work triggers).
  Future<void> drainAsync(WidgetTester tester) async {
    for (var i = 0; i < 5; i++) {
      await pumpOnce(tester);
    }
  }

  Future<
    ({
      List<String> events,
      FakeRoomClient roomClient,
      FakeRoomWatchSource watchSource,
      FakeTerminalRepository? terminalRepo,
    })
  >
  pumpTunnApp(
    WidgetTester tester, {
    bool openDeadTerminal = false,
    Future<String> Function(List<String> events, String addr)?
    socksResetInvoker,
    Future<String> Function(List<String> events, String addr)?
    socksResumeInvoker,
    Future<void> Function(List<String> events)? resetRelay,
    TunnDialBackend? dialLibrary,
    TunnSshBackend? sshLibrary,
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
    addTearDown(roomController.dispose);

    FakeTerminalRepository? countingRepo;
    final SshTerminalRepository terminalRepo;
    FakeTerminalSession? initialSession;
    if (openDeadTerminal) {
      initialSession = FakeTerminalSession();
      countingRepo = FakeTerminalRepository.counting((count) {
        if (count > 0) events.add('terminal_reconnect');
        return count == 0 ? initialSession! : FakeTerminalSession();
      });
      terminalRepo = countingRepo;
    } else {
      terminalRepo = FakeTerminalRepository.noNetwork();
    }

    final workspaceController = TerminalWorkspaceController(terminalRepo);
    addTearDown(workspaceController.dispose);
    if (openDeadTerminal) {
      final sessionCtrl = workspaceController.open(buildHost('laptop'));
      await sessionCtrl.connect();
      initialSession!.alive = false;
    }

    TunnSocksProxy? socksProxy;
    if (socksResetInvoker != null || socksResumeInvoker != null) {
      socksProxy = TunnSocksProxy(
        FakeSocksBackend(),
        resetInvoker: socksResetInvoker == null
            ? null
            : (addr) => socksResetInvoker(events, addr),
        resumeInvoker: socksResumeInvoker == null
            ? null
            : (addr) => socksResumeInvoker(events, addr),
      )..start(relay: 'tunn.sh', keyPem: 'KEY');
    }

    final watchSource = FakeRoomWatchSource(
      onStart: () => events.add('room_watch_start'),
    );

    final themeController = ThemeController(InMemoryThemePreferences());
    addTearDown(themeController.dispose);
    final deps = AppDependencies.create(
      themeController: themeController,
      roomController: roomController,
      terminalRepository: terminalRepo,
      workspaceController: workspaceController,
      sftpRepository: NoNetworkSftpRepository(),
      browserStorage: BrowserStorageRepository(MemoryKvStore()),
      socksProxy: socksProxy,
      resetRelay: resetRelay == null ? null : () => resetRelay(events),
      dialLibrary: dialLibrary,
      sshLibrary: sshLibrary,
      roomWatch: watchSource,
    );
    addTearDown(deps.dispose);

    await tester.pumpWidget(TunnApp(deps: deps));
    await pumpUntilCondition(
      tester,
      () => roomClient.fetchCount >= 1 && watchSource.handles.isNotEmpty,
      checkFirst: true,
      pollInterval: Duration.zero,
      reason: 'initial room load and RoomWatch startup',
    );

    return (
      events: events,
      roomClient: roomClient,
      watchSource: watchSource,
      terminalRepo: countingRepo,
    );
  }

  testWidgets(
    'transient inactive -> resumed does NOT reset/resume relay/socks or restart RoomWatch',
    (tester) async {
      final h = await pumpTunnApp(
        tester,
        openDeadTerminal: true,
        socksResetInvoker: (events, _) async {
          events.add('socks_reset');
          return '{"ok":true}';
        },
        socksResumeInvoker: (events, _) async {
          events.add('socks_resume');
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
      await drainAsync(tester);

      expect(h.events, isEmpty);
      expect(h.roomClient.fetchCount, 1);
      expect(h.terminalRepo!.connectCount, 1);
      expect(h.watchSource.handles, hasLength(1));
      expect(h.watchSource.handles.single.stopCount, 0);
    },
  );

  testWidgets(
    'paused/hidden -> resumed awaits relay reset BEFORE Phase 2 while SOCKS resume runs in background',
    (tester) async {
      var relayResetGate = Completer<void>();
      var socksResumeGate = Completer<String>();
      final h = await pumpTunnApp(
        tester,
        openDeadTerminal: true,
        socksResetInvoker: (events, _) async {
          events.add('socks_reset_start');
          return '{"ok":true}';
        },
        socksResumeInvoker: (events, _) async {
          events.add('socks_resume_start');
          final reply = await socksResumeGate.future;
          events.add('socks_resume_done');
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

      // Phase 2 MUST NOT start while relay reset is pending, and background
      // resume must invoke soft SOCKS resume (not hard reset).
      expect(
        h.events,
        containsAll(['relay_reset_start', 'socks_resume_start']),
      );
      expect(h.events, isNot(contains('socks_reset_start')));
      expect(h.events, isNot(contains('room_refresh')));
      expect(h.events, isNot(contains('terminal_reconnect')));
      expect(h.events, isNot(contains('room_watch_start')));
      expect(h.watchSource.handles, hasLength(1));

      // Completing relay reset unblocks Phase 2 even while SOCKS resume is pending.
      relayResetGate.complete();
      await pumpUntilCondition(
        tester,
        () =>
            h.events.contains('relay_reset_done') &&
            h.events.contains('room_refresh') &&
            h.events.contains('terminal_reconnect') &&
            h.events.contains('room_watch_start'),
        checkFirst: true,
        pollInterval: Duration.zero,
        reason: 'Phase 2 refresh, reconnect, and RoomWatch after relay reset',
      );

      expect(
        h.events,
        containsAll([
          'relay_reset_done',
          'room_refresh',
          'terminal_reconnect',
          'room_watch_start',
        ]),
      );
      expect(h.events, isNot(contains('socks_resume_done')));
      expect(h.events, isNot(contains('socks_reset_start')));
      expect(h.roomClient.fetchCount, 2);
      expect(h.terminalRepo!.connectCount, 2);
      expect(h.watchSource.handles, hasLength(2));
      expect(h.watchSource.handles[1].stopCount, 0);

      socksResumeGate.complete('{"ok":true}');
      await pumpUntilCondition(
        tester,
        () => h.events.contains('socks_resume_done'),
        checkFirst: true,
        pollInterval: Duration.zero,
        reason: 'background SOCKS resume completion',
      );

      final relayDoneIdx = h.events.indexOf('relay_reset_done');
      final socksDoneIdx = h.events.indexOf('socks_resume_done');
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
      socksResumeGate = Completer<String>()..complete('{"ok":true}');

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.hidden);
      await tester.pump();
      expect(h.watchSource.handles[1].stopCount, 1);

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await pumpUntilCondition(
        tester,
        () =>
            h.events.contains('relay_reset_done') &&
            h.events.contains('room_refresh') &&
            h.events.contains('room_watch_start') &&
            h.watchSource.handles.length >= 3,
        checkFirst: true,
        pollInterval: Duration.zero,
        reason: 'hidden -> resumed Phase 1 and Phase 2 completion',
      );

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
      await drainAsync(tester);

      // Stale Phase 2 MUST NOT run while backgrounded.
      expect(h.events, isEmpty);
      expect(h.watchSource.handles, hasLength(1));

      // Second resume runs Phase 1 + Phase 2 cleanly.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await tester.pump();
      expect(resetCount, 2);
      secondResetGate.complete();
      await pumpUntilCondition(
        tester,
        () =>
            h.events.contains('room_refresh') &&
            h.events.contains('room_watch_start'),
        checkFirst: true,
        pollInterval: Duration.zero,
        reason: 'second resume Phase 2 completion',
      );

      expect(h.events, containsAll(['room_refresh', 'room_watch_start']));
      expect(h.watchSource.handles, hasLength(2));
    },
  );

  testWidgets(
    'reset/resume errors are non-fatal and still proceed to refresh, reconnect, and RoomWatch',
    (tester) async {
      final h = await pumpTunnApp(
        tester,
        socksResumeInvoker: (_, _) async => '{"error":"resume failed"}',
        resetRelay: (_) async => throw StateError('relay reset failed'),
      );
      h.events.clear();

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await pumpUntilCondition(
        tester,
        () =>
            h.events.contains('room_refresh') &&
            h.events.contains('room_watch_start'),
        checkFirst: true,
        pollInterval: Duration.zero,
        reason: 'Phase 2 completion after non-fatal reset errors',
      );

      expect(h.events, containsAll(['room_refresh', 'room_watch_start']));
      expect(h.watchSource.handles, hasLength(2));
    },
  );

  testWidgets(
    'foreground resume invokes sshLibrary.probe(0) after resetRelay, while transient inactive -> resumed does not',
    (tester) async {
      final dialEvents = <String>[];
      final dialBackend = FakeTunnDialBackend.named(
        onResetRelay: () => dialEvents.add('relay_reset'),
      );
      final sshBackend = FakeTunnSshBackend(
        onProbe: (id) => dialEvents.add('ssh_probe:$id'),
      );
      final h = await pumpTunnApp(
        tester,
        dialLibrary: dialBackend,
        sshLibrary: sshBackend,
      );
      h.events.clear();
      dialEvents.clear();
      sshBackend.probes.clear();

      // Transient inactive -> resumed must NOT probe SSH sessions.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await drainAsync(tester);

      expect(sshBackend.probes, isEmpty);
      expect(h.events, isEmpty);
      expect(dialEvents, isEmpty);

      // Real background (paused -> inactive -> resumed) must run resetRelay
      // first, then invoke sshLibrary.probe(0).
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await pumpUntilCondition(
        tester,
        () =>
            sshBackend.probes.isNotEmpty &&
            dialEvents.contains('relay_reset') &&
            dialEvents.contains('ssh_probe:0'),
        checkFirst: true,
        pollInterval: Duration.zero,
        reason: 'resetRelay followed by sshLibrary.probe(0)',
      );

      expect(sshBackend.probes, [0]);
      final resetIdx = dialEvents.indexOf('relay_reset');
      final probeIdx = dialEvents.indexOf('ssh_probe:0');
      expect(resetIdx, greaterThanOrEqualTo(0));
      expect(probeIdx, greaterThan(resetIdx));
    },
  );

  testWidgets(
    'AppShell on Root (TerminalPage hidden) does not focus or resize warm sessions on inactive/paused resume or close()',
    (tester) async {
      final auxA = ControllableAuxSession(
        state: const TermState(muxer: 'rex', cwd: '/repo-a'),
      );
      final auxB = ControllableAuxSession(
        state: const TermState(muxer: 'rex', cwd: '/repo-b'),
      );
      final repo = FakeTerminalRepository.callback((host, _, _) {
        return host.id == 'node-a' ? auxA : auxB;
      });
      final workspaceController = TerminalWorkspaceController(repo)
        ..setAutoResize(true);
      addTearDown(workspaceController.dispose);

      final sessionA = workspaceController.open(buildHost('node-a'));
      final sessionB = workspaceController.open(buildHost('node-b'));
      await sessionA.connect();
      await sessionB.connect();
      // Simulate TerminalPage popped back to Room: active session blurred.
      sessionB.notifyBlur();
      auxA.resizes.clear();
      auxB.resizes.clear();
      final focusABefore = auxA.focusCalls;
      final focusBBefore = auxB.focusCalls;

      final roomClient = FakeRoomClient(info: testRoom);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        roomClient,
      );
      addTearDown(roomController.dispose);
      final watchSource = FakeRoomWatchSource();
      final themeController = ThemeController(InMemoryThemePreferences());
      addTearDown(themeController.dispose);
      final deps = AppDependencies.create(
        themeController: themeController,
        roomController: roomController,
        terminalRepository: repo,
        workspaceController: workspaceController,
        sftpRepository: NoNetworkSftpRepository(),
        browserStorage: BrowserStorageRepository(MemoryKvStore()),
        resetRelay: () async {},
        roomWatch: watchSource,
      );
      addTearDown(deps.dispose);

      await tester.pumpWidget(TunnApp(deps: deps));
      await pumpUntilCondition(
        tester,
        () => roomClient.fetchCount >= 1 && watchSource.handles.isNotEmpty,
        checkFirst: true,
        pollInterval: Duration.zero,
        reason: 'initial room load and RoomWatch startup',
      );

      // 1. inactive -> resumed on Root must NOT focus or resize either session.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await drainAsync(tester);

      expect(auxA.focusCalls, focusABefore);
      expect(auxB.focusCalls, focusBBefore);
      expect(auxA.resizes, isEmpty);
      expect(auxB.resizes, isEmpty);

      // 2. paused -> inactive -> resumed on Root must NOT focus or resize.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.inactive);
      await tester.pump();
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await pumpUntilCondition(
        tester,
        () => roomClient.fetchCount >= 2 && watchSource.handles.length >= 2,
        checkFirst: true,
        pollInterval: Duration.zero,
        reason: 'Phase 2 resume on Root',
      );
      await drainAsync(tester);

      expect(auxA.focusCalls, focusABefore);
      expect(auxB.focusCalls, focusBBefore);
      expect(auxA.resizes, isEmpty);
      expect(auxB.resizes, isEmpty);

      // 3. Closing active sessionB while TerminalPage is hidden must NOT focus sessionA.
      unawaited(workspaceController.close(sessionB));
      await drainAsync(tester);
      expect(workspaceController.activeSession, same(sessionA));
      expect(auxA.focusCalls, focusABefore);
    },
  );
}
