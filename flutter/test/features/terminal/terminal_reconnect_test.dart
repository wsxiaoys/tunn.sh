import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/data/native_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_ctrl_coordinator.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_reconnect_coordinator.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_focus_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_io_bridge.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_transport.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tunnel_route_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_recovery_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

const _routeKind = TunnelRouteKind.peerRelay;
const _rtt = Duration(milliseconds: 7);

TunnelRoute _route({
  String kind = _routeKind,
  Duration rtt = _rtt,
  TunnelLink link = TunnelLink.up,
  TunnelReconnectInfo? reconnect,
}) => TunnelRoute(kind: kind, rtt: rtt, link: link, reconnect: reconnect);

Future<void> _flush() => Future<void>.delayed(Duration.zero);

Future<void> _fakeStep(FakeAsync fake, void Function(FakeAsync) fn) {
  fake.run(fn);
  return pumpFakeMicrotasks(fake);
}

Future<void> _fakeElapse(FakeAsync fake, Duration d) =>
    _fakeStep(fake, (a) => a.elapse(d));

void _expectLive(TerminalSessionController c) =>
    expect(resolveTerminalOverlayState(c), isA<TerminalOverlayLive>());

Finder _chipText(String text) => find.descendant(
  of: find.byType(TunnelRouteChip),
  matching: find.text(text),
);

({
  FakeTerminalRepository repository,
  ValueNotifier<TunnelRoute?> route,
  List<FakeTerminalSession> sessions,
  TerminalSessionController controller,
})
_reconnectController({
  required String hostId,
  TunnelLink initialLink = TunnelLink.up,
  Duration linkReconnectNoticeDelay = const Duration(milliseconds: 1500),
  Future<void> Function()? resetRelay,
  void Function(TerminalEvent)? eventSink,
  bool autoDispose = true,
}) {
  final route = ValueNotifier<TunnelRoute?>(_route(link: initialLink));
  final sessions = <FakeTerminalSession>[];
  final repository = FakeTerminalRepository.counting((_) {
    final s = FakeTerminalSession(tunnelRoute: route);
    sessions.add(s);
    return s;
  });
  final controller = TerminalSessionController(
    host: buildHost(hostId),
    repository: repository,
    linkReconnectNoticeDelay: linkReconnectNoticeDelay,
    resetRelay: resetRelay,
    eventSink: eventSink,
  );
  if (autoDispose)
    addTearDown(() {
      controller.dispose();
      route.dispose();
    });
  return (
    repository: repository,
    route: route,
    sessions: sessions,
    controller: controller,
  );
}

({
  FakeTerminalRepository repository,
  int Function() attempts,
  FakeTerminalSession Function() first,
  Completer<SshTerminalSession> secondGate,
})
_twoAttemptRepo() {
  var count = 0;
  late FakeTerminalSession first;
  final secondGate = Completer<SshTerminalSession>();
  final repository = FakeTerminalRepository.callback((_, _, _) {
    count += 1;
    return count == 1 ? (first = FakeTerminalSession()) : secondGate.future;
  });
  return (
    repository: repository,
    attempts: () => count,
    first: () => first,
    secondGate: secondGate,
  );
}

void main() {
  setUpAll(installNoopWakelock);

  Future<
    ({
      ValueNotifier<TunnelRoute?> route,
      FakeTerminalRepository repository,
      List<FakeTerminalSession> sessions,
      TerminalSessionController controller,
    })
  >
  pumpReconnectingTerminalPage(
    WidgetTester tester, {
    required String hostId,
    required TunnelRoute initialRoute,
    void Function(TerminalEvent)? eventSink,
    Duration? settleDelay,
    GlobalKey<NavigatorState>? pushOverRoot,
  }) async {
    final route = ValueNotifier<TunnelRoute?>(initialRoute);
    addTearDown(route.dispose);
    final sessions = <FakeTerminalSession>[];
    final repository = FakeTerminalRepository.counting((_) {
      final session = FakeTerminalSession(tunnelRoute: route);
      sessions.add(session);
      return session;
    });
    final workspace = TerminalWorkspaceController(
      repository,
      eventSink: eventSink,
    );
    addTearDown(workspace.dispose);

    final harness = await pumpTerminalPage(
      tester,
      workspace: workspace,
      host: buildHost(hostId),
      settleDuration: settleDelay ?? const Duration(milliseconds: 300),
      wrapApp: pushOverRoot == null
          ? null
          : (page) => MaterialApp(
              navigatorKey: pushOverRoot,
              onGenerateRoute: (_) =>
                  MaterialPageRoute<void>(builder: (_) => page),
              onGenerateInitialRoutes: (_) => [
                MaterialPageRoute<void>(
                  builder: (_) => const Scaffold(body: Text('RoomRoot')),
                ),
                MaterialPageRoute<void>(builder: (_) => page),
              ],
            ),
    );
    return (
      route: route,
      repository: repository,
      sessions: sessions,
      controller: harness.controller,
    );
  }

  testWidgets('a detached resume link shows Resuming header chip with no '
      'floating banner and without dropping the session', (tester) async {
    final (
      :route,
      :repository,
      :sessions,
      :controller,
    ) = await pumpReconnectingTerminalPage(
      tester,
      hostId: 'reconnecting',
      initialRoute: _route(),
    );
    final session = sessions.single;

    expect(repository.connectCount, 1);
    expect(find.byType(TerminalDisconnectedOverlay), findsNothing);
    expect(_chipText('Peer relay · 7ms'), findsOneWidget);

    await tester.tap(find.byType(TunnelRouteChip));
    await pumpTransition(tester);
    expect(find.byKey(terminalRecoverySheetKey), findsNothing);

    route.value = _route(link: TunnelLink.down);
    await tester.pump(const Duration(milliseconds: 1600));

    expect(controller.linkReconnecting, isTrue);
    _expectLive(controller);
    expect(find.text('Reconnecting…'), findsNothing);
    expect(_chipText('Resuming'), findsOneWidget);
    expect(
      find.descendant(
        of: find.byType(TunnelRouteChip),
        matching: find.byType(CircularProgressIndicator),
      ),
      findsNothing,
    );
    expect(find.byType(TerminalDisconnectedOverlay), findsNothing);
    expect(find.text('Connection lost'), findsNothing);
    expect(
      (repository.connectCount, session.closeCount, session.sent.isEmpty),
      (1, 0, true),
    );

    route.value = _route();
    await tester.pump();
    expect(controller.linkReconnecting, isFalse);
    expect(_chipText('Peer relay · 7ms'), findsOneWidget);
    expect((repository.connectCount, session.closeCount), (1, 0));
  });

  test(
    'R1: TerminalSessionController + AppResumeCoordinator with NativeSshTerminalSession stays alive across paused -> inactive -> resumed + link down -> up and never enters TerminalOverlayDisconnected',
    () async {
      late ReceivePort port;
      final backend = FakeTunnSshBackend(
        onConnect: (req, dartPort, dartApi) {
          scheduleMicrotask(() => port.sendPort.send('{"event":"ready"}'));
          return '{"id":401}';
        },
      );
      final nativeSession =
          await NativeSshTerminalRepository(
                backend,
                dartApi: nullptr,
                createReceivePort: () => port = ReceivePort(),
              ).connect(
                buildHost('gpu').copyWith(
                  privateKey: 'KEY',
                  hostKey: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest',
                ),
                columns: 80,
                rows: 24,
              )
              as NativeSshTerminalSession;
      addTearDown(nativeSession.close);

      final session = FakeTerminalSession(
        tunnelRoute: nativeSession.tunnelRoute,
      );
      unawaited(nativeSession.done.then((_) => session.alive = false));
      final terminalRepo = FakeTerminalRepository.counting((_) => session);
      final workspace = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspace.dispose);
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(),
      );
      addTearDown(roomController.dispose);

      var relayResets = 0;
      final relayResetDone = Completer<void>();
      final coordinator = AppResumeCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        sshLibrary: backend,
        resetRelay: () async {
          relayResets += 1;
          if (!relayResetDone.isCompleted) relayResetDone.complete();
        },
        initialState: AppLifecycleState.resumed,
      );
      addTearDown(coordinator.dispose);

      final sessionCtrl = workspace.open(buildHost('gpu'));
      await sessionCtrl.connect();

      Future<void> waitFor(bool Function() predicate) {
        if (predicate()) return Future<void>.value();
        final c = Completer<void>();
        void check() {
          if (!c.isCompleted && predicate()) {
            sessionCtrl.removeListener(check);
            c.complete();
          }
        }

        sessionCtrl.addListener(check);
        return c.future.timeout(const Duration(seconds: 2));
      }

      final observedOverlays = <TerminalOverlayState>[];
      sessionCtrl.addListener(
        () => observedOverlays.add(resolveTerminalOverlayState(sessionCtrl)),
      );
      void pushLink(String link) => port.sendPort.send(
        '{"event":"status","state":"ready","route":"direct","rtt_ms":8,"link":"$link"}',
      );

      pushLink('up');
      await waitFor(
        () =>
            sessionCtrl.tunnelRoute != null &&
            !sessionCtrl.tunnelRoute!.linkDown,
      );
      expect(
        (session.isAlive, sessionCtrl.status),
        (true, TerminalConnectionStatus.connected),
      );
      _expectLive(sessionCtrl);

      coordinator.handleLifecycleState(AppLifecycleState.paused);
      pushLink('down');
      await waitFor(() => sessionCtrl.tunnelRoute?.linkDown == true);
      expect(
        (
          session.isAlive,
          sessionCtrl.tunnelRoute?.linkDown,
          sessionCtrl.linkReconnecting,
        ),
        (true, true, false),
      );
      _expectLive(sessionCtrl);

      coordinator.handleLifecycleState(AppLifecycleState.inactive);
      coordinator.handleLifecycleState(AppLifecycleState.resumed);
      await relayResetDone.future.timeout(const Duration(seconds: 2));
      await pumpEventQueue();

      expect(backend.probes, [0]);
      expect(
        (
          relayResets,
          session.isAlive,
          terminalRepo.connectCount,
          session.closeCount,
        ),
        (1, true, 1, 0),
      );

      pushLink('up');
      await waitFor(() => sessionCtrl.tunnelRoute?.linkDown == false);
      expect(
        (
          session.isAlive,
          sessionCtrl.linkReconnecting,
          sessionCtrl.status,
          terminalRepo.connectCount,
          session.closeCount,
        ),
        (true, false, TerminalConnectionStatus.connected, 1, 0),
      );
      _expectLive(sessionCtrl);
      expect(
        observedOverlays.whereType<TerminalOverlayDisconnected>(),
        isEmpty,
      );
    },
  );

  testWidgets(
    'R5: transient link down (< 1.5s) keeps linkReconnecting false, while >= 1.5s flips it without a floating banner and clears immediately on link up',
    (tester) async {
      final events = <TerminalEvent>[];
      final (
        :route,
        :controller,
        repository: _,
        sessions: _,
      ) = await pumpReconnectingTerminalPage(
        tester,
        hostId: 'debounce',
        initialRoute: _route(),
        eventSink: events.add,
      );
      events.clear();
      expect(controller.linkReconnecting, isFalse);
      _expectLive(controller);

      // Transient drop (< 1500ms).
      route.value = _route(link: TunnelLink.down);
      await tester.pump();
      expect(
        events.any((e) => e.kind == 'link' && e.fields['down'] == true),
        isTrue,
      );
      expect(controller.linkReconnecting, isFalse);
      await tester.pump(const Duration(milliseconds: 1400));
      expect(controller.linkReconnecting, isFalse);

      route.value = _route();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(controller.linkReconnecting, isFalse);

      // Sustained drop (>= 1500ms), then immediate clear on link up.
      route.value = _route(link: TunnelLink.down);
      await tester.pump(const Duration(milliseconds: 1400));
      expect(controller.linkReconnecting, isFalse);
      await tester.pump(const Duration(milliseconds: 200));
      expect(controller.linkReconnecting, isTrue);
      _expectLive(controller);

      route.value = _route();
      await tester.pump();
      expect(controller.linkReconnecting, isFalse);
    },
  );

  test(
    'R5: disconnecting or disposing cancels pending link reconnect timer without leaking',
    () {
      fakeAsync((async) {
        final (:route, :controller, repository: _, sessions: _) =
            _reconnectController(hostId: 'timer-cleanup', autoDispose: false);
        addTearDown(route.dispose);

        unawaited(controller.connect());
        async.flushMicrotasks();
        expect(controller.status, TerminalConnectionStatus.connected);

        route.value = _route(link: TunnelLink.down);
        expect(controller.linkReconnecting, isFalse);
        unawaited(controller.disconnect());
        async.flushMicrotasks();
        async.elapse(const Duration(seconds: 2));
        expect(
          (controller.status, controller.linkReconnecting),
          (TerminalConnectionStatus.disconnected, false),
        );

        route.value = _route();
        unawaited(controller.connect());
        async.flushMicrotasks();
        route.value = _route(link: TunnelLink.down);
        controller.dispose();
        async.flushMicrotasks();
        expect(async.pendingTimers, isEmpty);
      });
    },
  );

  test(
    'R5: linkReconnectNoticeDelay == Duration.zero flips linkReconnecting immediately at 0ms',
    () async {
      final (
        :route,
        :controller,
        repository: _,
        sessions: _,
      ) = _reconnectController(
        hostId: 'zero-delay',
        linkReconnectNoticeDelay: Duration.zero,
      );
      await controller.connect();
      expect(controller.linkReconnecting, isFalse);
      route.value = _route(link: TunnelLink.down);
      expect(controller.linkReconnecting, isTrue);
      route.value = _route();
      expect(controller.linkReconnecting, isFalse);
    },
  );

  test(
    'R5: connecting when tunnelRoute is already linkDown respects 1.5s grace delay and clears on linkUp',
    () {
      fakeAsync((async) {
        final (
          :route,
          :controller,
          repository: _,
          sessions: _,
        ) = _reconnectController(
          hostId: 'connect-down',
          initialLink: TunnelLink.down,
        );
        unawaited(controller.connect());
        async.flushMicrotasks();
        expect(
          (controller.status, controller.linkReconnecting),
          (TerminalConnectionStatus.connected, false),
        );

        async.elapse(const Duration(milliseconds: 1400));
        expect(controller.linkReconnecting, isFalse);
        async.elapse(const Duration(milliseconds: 200));
        expect(controller.linkReconnecting, isTrue);

        route.value = _route();
        expect(controller.linkReconnecting, isFalse);
      });
    },
  );

  testWidgets(
    'tapping Resuming header chip opens unified recovery sheet with live diagnostics, Copy, and Reconnect',
    (tester) async {
      final messenger =
          TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;
      String? copiedText;
      messenger.setMockMethodCallHandler(SystemChannels.platform, (call) async {
        if (call.method == 'Clipboard.setData')
          copiedText = (call.arguments as Map?)?['text'] as String?;
        return null;
      });
      addTearDown(
        () => messenger.setMockMethodCallHandler(SystemChannels.platform, null),
      );

      final (
        :route,
        :repository,
        :sessions,
        controller: _,
      ) = await pumpReconnectingTerminalPage(
        tester,
        hostId: 'diag-node',
        initialRoute: _route(
          kind: TunnelRouteKind.directWan,
          link: TunnelLink.down,
          reconnect: const TunnelReconnectInfo(
            phase: 'backoff',
            attempt: 3,
            lastError: 'dial udp: timeout',
          ),
        ),
        settleDelay: const Duration(milliseconds: 1600),
      );

      await tester.tap(find.byType(TunnelRouteChip));
      await pumpTransition(tester);

      expect(find.byKey(terminalRecoverySheetKey), findsOneWidget);
      expect(find.text('Resuming…'), findsOneWidget);
      expect(
        find.text(
          'The shell keeps running; keystrokes are delivered when the link returns.',
        ),
        findsOneWidget,
      );
      expect(find.byKey(terminalRecoveryDiagnosticsKey), findsOneWidget);
      expect(find.text('Phase: backoff · Attempt #3'), findsOneWidget);
      expect(find.text('dial udp: timeout'), findsOneWidget);

      route.value = _route(
        kind: TunnelRouteKind.directWan,
        link: TunnelLink.down,
        reconnect: const TunnelReconnectInfo(
          phase: 'dial',
          attempt: 4,
          lastError: 'dial udp: timeout',
        ),
      );
      await tester.pump();
      expect(find.text('Phase: dial · Attempt #4'), findsOneWidget);

      await tester.tap(find.byKey(terminalRecoveryCopyKey));
      await tester.pump();
      expect(
        copiedText,
        allOf(
          contains('host=Host diag-node'),
          contains('route=direct-wan'),
          contains('dial #4: dial udp: timeout'),
        ),
      );
      expect(find.text('Copied'), findsOneWidget);

      expect(repository.connectCount, 1);
      await tester.tap(find.byKey(terminalRecoveryReconnectKey));
      await tester.runAsync(pumpEventQueue);
      await pumpTransition(tester);
      expect(find.byKey(terminalRecoverySheetKey), findsNothing);
      expect((sessions.first.closeCount, repository.connectCount), (1, 2));
    },
  );

  testWidgets(
    'unified recovery sheet in linkResuming mode auto-dismisses when link recovers',
    (tester) async {
      final (
        :route,
        :repository,
        :sessions,
        controller: _,
      ) = await pumpReconnectingTerminalPage(
        tester,
        hostId: 'auto-dismiss-link',
        initialRoute: _route(
          kind: TunnelRouteKind.direct,
          link: TunnelLink.down,
        ),
      );

      await tester.tap(find.byType(TunnelRouteChip));
      await pumpTransition(tester);
      expect(find.byKey(terminalRecoverySheetKey), findsOneWidget);
      expect(find.text('Waiting for resume status…'), findsOneWidget);

      route.value = _route(kind: TunnelRouteKind.direct);
      await pumpTransition(tester);
      expect(find.byKey(terminalRecoverySheetKey), findsNothing);
      expect((repository.connectCount, sessions.single.closeCount), (1, 0));
    },
  );

  testWidgets(
    'link recovery during sheet closing animation does not pop TerminalPage',
    (tester) async {
      final navKey = GlobalKey<NavigatorState>();
      final (
        :route,
        repository: _,
        sessions: _,
        controller: _,
      ) = await pumpReconnectingTerminalPage(
        tester,
        hostId: 'no-double-pop',
        initialRoute: _route(
          kind: TunnelRouteKind.direct,
          link: TunnelLink.down,
        ),
        settleDelay: const Duration(milliseconds: 350),
        pushOverRoot: navKey,
      );
      expect(find.byType(TerminalPage), findsOneWidget);

      await tester.tap(find.byType(TunnelRouteChip));
      await pumpTransition(tester);
      expect(find.byKey(terminalRecoverySheetKey), findsOneWidget);

      navKey.currentState!.pop();
      await tester.pump(const Duration(milliseconds: 50));
      route.value = _route(kind: TunnelRouteKind.direct);
      await pumpTransition(tester);

      expect(find.byKey(terminalRecoverySheetKey), findsNothing);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(find.text('RoomRoot'), findsNothing);
    },
  );

  group('Foreground 8s resume hard fallback & manual resetRelay', () {
    test(
      'foreground linkDown recovering before default 8s hard timeout does not tear down or call resetRelay',
      () {
        fakeAsync((async) {
          final events = <TerminalEvent>[];
          var relayResets = 0;
          final (
            :repository,
            :route,
            :sessions,
            :controller,
          ) = _reconnectController(
            hostId: 'recover-before-8s',
            resetRelay: () async => relayResets += 1,
            eventSink: events.add,
          );

          expect(controller.linkResumeHardTimeout, const Duration(seconds: 8));
          unawaited(controller.connect());
          async.flushMicrotasks();

          route.value = _route(
            link: TunnelLink.down,
            reconnect: const TunnelReconnectInfo(phase: 'dial', attempt: 1),
          );
          async.elapse(const Duration(seconds: 4));
          route.value = _route(
            link: TunnelLink.down,
            reconnect: const TunnelReconnectInfo(phase: 'backoff', attempt: 2),
          );
          async.elapse(const Duration(milliseconds: 3900));
          expect(
            (
              controller.status,
              repository.connectCount,
              sessions.single.closeCount,
              relayResets,
            ),
            (TerminalConnectionStatus.connected, 1, 0, 0),
          );

          route.value = _route();
          async.elapse(const Duration(seconds: 10));
          expect(
            (
              controller.status,
              controller.linkReconnecting,
              repository.connectCount,
              sessions.single.closeCount,
              relayResets,
            ),
            (TerminalConnectionStatus.connected, false, 1, 0, 0),
          );
          expect(events.where((e) => e.kind == 'link_resume_timeout'), isEmpty);
        });
      },
    );

    test(
      'foreground linkDown exceeding 8s calls resetRelay, tears down wedged session, preserves lastKnownActiveTabId, and reconnects cleanly on success',
      () async {
        final fake = FakeAsync();
        final firstRoute = ValueNotifier<TunnelRoute?>(_route());
        final secondRoute = ValueNotifier<TunnelRoute?>(
          _route(kind: TunnelRouteKind.direct),
        );
        const tabsState = TermState(
          cwd: '/repo/work',
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'tab1', title: 'one'),
            TerminalTab(id: 'tab2', title: 'two', active: true),
          ],
        );
        final firstSession = ControllableAuxSession(
          route: firstRoute,
          state: tabsState,
        );
        final secondSession = ControllableAuxSession(
          route: secondRoute,
          initialTabAccepted: true,
          state: tabsState,
        );
        final events = <TerminalEvent>[];
        var relayResets = 0;
        final repo = FakeTerminalRepository.callback(
          (_, _, i) => i == 0 ? firstSession : secondSession,
        );
        late final TerminalSessionController controller;
        await _fakeStep(fake, (_) {
          controller = TerminalSessionController(
            host: buildHost('hard-fallback-ok'),
            repository: repo,
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(hours: 1),
              cpuWarmupDelay: Duration(hours: 1),
            ),
            resetRelay: () async => relayResets += 1,
            eventSink: events.add,
          );
          unawaited(controller.connect());
        });
        addTearDown(() {
          controller.dispose();
          firstRoute.dispose();
          secondRoute.dispose();
        });
        expect(
          (controller.status, controller.activeTab?.id),
          (TerminalConnectionStatus.connected, 'tab2'),
        );

        await _fakeStep(fake, (async) {
          firstRoute.value = _route(
            link: TunnelLink.down,
            reconnect: const TunnelReconnectInfo(
              phase: 'backoff',
              attempt: 4,
              lastError: 'dial timeout',
            ),
          );
          async.elapse(const Duration(seconds: 5));
          // Diagnostic updates must NOT restart the 8s timer.
          firstRoute.value = _route(
            link: TunnelLink.down,
            reconnect: const TunnelReconnectInfo(
              phase: 'dial',
              attempt: 5,
              lastError: 'dial timeout',
            ),
          );
          async.elapse(const Duration(seconds: 3));
        });

        final timeout = events
            .where((e) => e.kind == 'link_resume_timeout')
            .single;
        expect(
          timeout.fields,
          allOf(
            containsPair('timeout_ms', 8000),
            containsPair('route', _routeKind),
            containsPair('phase', 'dial'),
            containsPair('attempt', 5),
            containsPair('has_muxer', true),
            containsPair('is_active', true),
          ),
        );

        expect(
          (
            relayResets,
            firstSession.closeCount,
            repo.connectCalls.length,
            repo.connectCalls[1].initialTabId,
          ),
          (1, 1, 2, 'tab2'),
        );
        expect(
          (
            controller.status,
            controller.isReconnecting,
            controller.linkReconnecting,
          ),
          (TerminalConnectionStatus.connected, false, false),
        );
        _expectLive(controller);
      },
    );

    testWidgets(
      'foreground linkDown exceeding 8s with failed fresh connect settles directly in failed with immediate Reconnect button and auto-dismisses TerminalRecoverySheet',
      (tester) async {
        final route = ValueNotifier<TunnelRoute?>(_route());
        addTearDown(route.dispose);
        final sessions = <FakeTerminalSession>[];
        var failNextConnect = false;
        var relayResets = 0;

        final repo = FakeTerminalRepository.callback((_, _, _) {
          if (failNextConnect) throw const AppFailure('Network unreachable');
          final session = FakeTerminalSession(tunnelRoute: route);
          sessions.add(session);
          return session;
        });
        final workspace = TerminalWorkspaceController(
          repo,
          resetRelay: () async => relayResets += 1,
        );
        addTearDown(workspace.dispose);

        final (
          :controller,
          workspace: _,
          themeController: _,
        ) = await pumpTerminalPage(
          tester,
          workspace: workspace,
          host: buildHost('hard-fallback-fail'),
        );
        expect(
          (controller.status, repo.connectCalls.length),
          (TerminalConnectionStatus.connected, 1),
        );

        route.value = _route(
          link: TunnelLink.down,
          reconnect: const TunnelReconnectInfo(phase: 'dial', attempt: 2),
        );
        await tester.pump(const Duration(milliseconds: 1600));
        expect(controller.linkReconnecting, isTrue);

        await tester.tap(find.byType(TunnelRouteChip));
        await pumpTransition(tester);
        expect(find.byKey(terminalRecoverySheetKey), findsOneWidget);

        failNextConnect = true;
        await tester.pump(const Duration(milliseconds: 6200));
        await tester.runAsync(pumpEventQueue);
        await pumpTransition(tester);

        expect(find.byKey(terminalRecoverySheetKey), findsNothing);
        expect(
          (sessions.single.closeCount, relayResets, repo.connectCalls.length),
          (1, 1, 2),
        );
        expect(
          (
            controller.status,
            controller.isReconnecting,
            controller.linkReconnecting,
          ),
          (TerminalConnectionStatus.failed, false, false),
        );
        expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);
        expect(find.text("Couldn't connect"), findsOneWidget);
        expect(find.widgetWithText(FilledButton, 'Reconnect'), findsOneWidget);

        // No hidden exponential-backoff loop runs in the background.
        await tester.pump(const Duration(seconds: 60));
        expect(
          (
            repo.connectCalls.length,
            controller.status,
            controller.isReconnecting,
          ),
          (2, TerminalConnectionStatus.failed, false),
        );

        failNextConnect = false;
        route.value = _route();
        await tester.tap(find.widgetWithText(FilledButton, 'Reconnect'));
        await tester.runAsync(pumpEventQueue);
        await pumpTransition(tester);

        expect(
          (relayResets, repo.connectCalls.length, controller.status),
          (2, 3, TerminalConnectionStatus.connected),
        );
        expect(find.byType(TerminalDisconnectedOverlay), findsNothing);
      },
    );

    test(
      'backgrounding via handleAppPaused pauses hard timeout indefinitely; returning via handleAppResumed or handleAppResumedFromInactive starts a fresh countdown',
      () async {
        final fake = FakeAsync();
        var relayResets = 0;
        late final ({
          FakeTerminalRepository repository,
          ValueNotifier<TunnelRoute?> route,
          List<FakeTerminalSession> sessions,
          TerminalSessionController controller,
        })
        env;
        await _fakeStep(fake, (_) {
          env = _reconnectController(
            hostId: 'bg-pause-preserves-grace',
            resetRelay: () async => relayResets += 1,
          );
          unawaited(env.controller.connect());
        });
        expect(env.controller.status, TerminalConnectionStatus.connected);

        await _fakeStep(fake, (async) {
          env.route.value = _route(link: TunnelLink.down);
          async.elapse(const Duration(seconds: 5));
          env.controller.handleAppPaused();

          // Backgrounded 10m (> 8s, within Go 15m GraceTTL): never tears down.
          async.elapse(const Duration(minutes: 10));
          expect(
            (
              env.controller.status,
              env.sessions.single.closeCount,
              env.repository.connectCount,
              relayResets,
            ),
            (TerminalConnectionStatus.connected, 0, 1, 0),
          );

          // Transient inactive -> resumed starts a fresh 8s timer (not 3s).
          env.controller.handleAppResumedFromInactive();
          async.elapse(const Duration(seconds: 5));
          expect(
            (env.controller.status, env.repository.connectCount),
            (TerminalConnectionStatus.connected, 1),
          );

          env.controller.handleAppPaused();
          async.elapse(const Duration(minutes: 5));
          expect(
            (env.controller.status, env.repository.connectCount),
            (TerminalConnectionStatus.connected, 1),
          );
          unawaited(env.controller.handleAppResumed());
        });

        await _fakeStep(fake, (async) {
          async.elapse(const Duration(milliseconds: 7900));
          expect(
            (env.controller.status, env.repository.connectCount, relayResets),
            (TerminalConnectionStatus.connected, 1, 0),
          );
          async.elapse(const Duration(milliseconds: 200));
        });

        expect(
          (
            relayResets,
            env.sessions.first.closeCount,
            env.repository.connectCount,
            env.controller.status,
          ),
          (1, 1, 2, TerminalConnectionStatus.connected),
        );
      },
    );

    test(
      'inactive workspace session hitting hard timeout closes cleanly to disconnected without dialing in background, and reconnects when activated',
      () async {
        final fake = FakeAsync();
        final routeA = ValueNotifier<TunnelRoute?>(_route());
        final routeB = ValueNotifier<TunnelRoute?>(_route());
        final sessionsA = <FakeTerminalSession>[];
        final sessionsB = <FakeTerminalSession>[];
        final events = <TerminalEvent>[];
        var relayResets = 0;

        final repo = FakeTerminalRepository.callback((host, _, _) {
          final isA = host.id == 'node-a';
          final s = FakeTerminalSession(tunnelRoute: isA ? routeA : routeB);
          (isA ? sessionsA : sessionsB).add(s);
          return s;
        });
        late final TerminalWorkspaceController workspace;
        late final TerminalSessionController ctrlA, ctrlB;
        await _fakeStep(fake, (_) {
          workspace = TerminalWorkspaceController(
            repo,
            resetRelay: () async => relayResets += 1,
            eventSink: events.add,
          );
          ctrlA = workspace.open(buildHost('node-a'));
          unawaited(ctrlA.connect());
          ctrlB = workspace.open(buildHost('node-b'));
          unawaited(ctrlB.connect());
        });
        addTearDown(() {
          workspace.dispose();
          routeA.dispose();
          routeB.dispose();
        });
        expect(workspace.activeSession, same(ctrlB));
        expect(
          (ctrlA.status, ctrlB.status),
          (
            TerminalConnectionStatus.connected,
            TerminalConnectionStatus.connected,
          ),
        );

        await _fakeStep(fake, (async) {
          routeA.value = _route(
            link: TunnelLink.down,
            reconnect: const TunnelReconnectInfo(phase: 'backoff', attempt: 3),
          );
          async.elapse(const Duration(seconds: 9));
        });

        expect(
          (
            ctrlA.status,
            ctrlA.isReconnecting,
            sessionsA.single.closeCount,
            sessionsA.length,
            relayResets,
          ),
          (TerminalConnectionStatus.disconnected, false, 1, 1, 0),
        );
        expect(
          (ctrlB.status, sessionsB.single.closeCount),
          (TerminalConnectionStatus.connected, 0),
        );
        expect(
          events
              .where((e) => e.kind == 'link_resume_timeout')
              .single
              .fields['is_active'],
          isFalse,
        );

        await _fakeElapse(fake, const Duration(seconds: 30));
        expect(sessionsA, hasLength(1));

        await _fakeStep(fake, (_) {
          routeA.value = _route();
          workspace.activate(ctrlA);
        });
        expect(
          (sessionsA.length, ctrlA.status),
          (2, TerminalConnectionStatus.connected),
        );
      },
    );

    test(
      'manual reconnect invokes best-effort resetRelay and still connects when resetRelay throws or times out',
      () async {
        final fake = FakeAsync();
        var mode = 'ok';
        var resetCalls = 0;
        final order = <String>[];
        late final TerminalSessionController controller;

        await _fakeStep(fake, (_) {
          controller = TerminalSessionController(
            host: buildHost('manual-reset-relay'),
            repository: FakeTerminalRepository.callback((_, _, i) {
              order.add('connect:$i');
              return FakeTerminalSession();
            }),
            resetRelayTimeout: const Duration(milliseconds: 200),
            resetRelay: () {
              resetCalls += 1;
              order.add('resetRelay:$mode');
              if (mode == 'throw')
                return Future<void>.error(StateError('ffi reset failed'));
              if (mode == 'hang') return Completer<void>().future;
              return Future<void>.value();
            },
          );
          unawaited(controller.connect());
        });
        addTearDown(controller.dispose);
        expect(
          (controller.status, resetCalls),
          (TerminalConnectionStatus.connected, 0),
        );

        await _fakeStep(fake, (_) => unawaited(controller.reconnect()));
        expect(order, ['connect:0', 'resetRelay:ok', 'connect:1']);
        expect(
          (resetCalls, controller.status),
          (1, TerminalConnectionStatus.connected),
        );

        mode = 'throw';
        await _fakeStep(fake, (_) => unawaited(controller.reconnect()));
        expect(
          (resetCalls, controller.status, order.last),
          (2, TerminalConnectionStatus.connected, 'connect:2'),
        );

        mode = 'hang';
        await _fakeStep(fake, (_) => unawaited(controller.reconnect()));
        expect((resetCalls, order.last), (3, 'resetRelay:hang'));

        await _fakeElapse(fake, const Duration(milliseconds: 250));
        expect(
          (controller.status, order.last),
          (TerminalConnectionStatus.connected, 'connect:3'),
        );
      },
    );
  });

  test(
    'NativeSshTerminalRepository.connect bounds a hung ready event with AppFailure timeout and closes session',
    () async {
      final backend = FakeTunnSshBackend(connectReply: '{"id":777}');
      final repo = NativeSshTerminalRepository(
        backend,
        dartApi: nullptr,
        connectTimeoutSafetyBuffer: Duration.zero,
      );
      final host = buildHost('hung-shell').copyWith(
        connectionTimeoutSeconds: 1,
        privateKey: 'KEY',
        hostKey: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest',
      );

      await expectLater(
        repo.connect(host, columns: 80, rows: 24, initialTabId: 't1'),
        throwsA(isA<AppFailure>()),
      );
      expect(backend.closes, [777]);
    },
  );

  group('TerminalReconnectCoordinator', () {
    TerminalReconnectCoordinator makeCoordinator({
      Duration initialDelay = const Duration(milliseconds: 10),
      Duration maxDelay = const Duration(milliseconds: 20),
      int maxAttempts = 3,
      required TerminalConnectionStatus Function() getStatus,
      bool Function()? isSessionAlive,
      Future<void> Function()? closeSessionForReconnect,
      VoidCallback? markReconnectDisconnected,
      required Future<void> Function() connect,
      ValueChanged<String>? writeTerminal,
      VoidCallback? onNotifyListeners,
      void Function({required bool isActive})? onResumeAliveSession,
      VoidCallback? onPrepareResumeReconnect,
      Future<void> Function()? resetRelay,
    }) {
      final c = TerminalReconnectCoordinator(
        initialDelay: initialDelay,
        maxDelay: maxDelay,
        maxAttempts: maxAttempts,
        getStatus: getStatus,
        isSessionAlive: isSessionAlive ?? () => false,
        closeSessionForReconnect: closeSessionForReconnect ?? () async {},
        markReconnectDisconnected: markReconnectDisconnected ?? () {},
        connect: connect,
        writeTerminal: writeTerminal ?? (_) {},
        onNotifyListeners: onNotifyListeners ?? () {},
        onAppPaused: () {},
        onResumeAliveSession:
            onResumeAliveSession ?? ({required bool isActive}) {},
        onPrepareResumeReconnect: onPrepareResumeReconnect ?? () {},
        resetRelay: resetRelay,
      );
      addTearDown(c.dispose);
      return c;
    }

    test(
      'exponential backoff retries up to maxAttempts and then reports closed',
      () {
        fakeAsync((async) {
          var status = TerminalConnectionStatus.disconnected,
              connectCalls = 0,
              closedCalls = 0,
              notifications = 0;
          final writes = <String>[];
          final coordinator = makeCoordinator(
            initialDelay: const Duration(milliseconds: 5),
            maxDelay: const Duration(milliseconds: 10),
            maxAttempts: 2,
            getStatus: () => status,
            closeSessionForReconnect: () async => closedCalls += 1,
            markReconnectDisconnected: () =>
                status = TerminalConnectionStatus.disconnected,
            connect: () async {
              connectCalls += 1;
              status = TerminalConnectionStatus.failed;
            },
            writeTerminal: writes.add,
            onNotifyListeners: () => notifications += 1,
          );
          coordinator.scheduleAutoReconnect();
          expect(
            (coordinator.isReconnecting, coordinator.reconnectAttempt),
            (true, 1),
          );
          async.elapse(const Duration(milliseconds: 60));
          expect(
            (connectCalls, closedCalls, coordinator.isReconnecting),
            (2, 2, false),
          );
          expect(writes, contains('\r\nConnection closed.\r\n'));
          expect(notifications, greaterThanOrEqualTo(1));
        });
      },
    );

    test(
      'onUserDisconnect cancels pending reconnect and blocks rescheduling',
      () {
        fakeAsync((async) {
          var connectCalls = 0;
          final coordinator = makeCoordinator(
            getStatus: () => TerminalConnectionStatus.disconnected,
            connect: () async => connectCalls += 1,
          );
          coordinator.scheduleAutoReconnect();
          expect(coordinator.isReconnecting, isTrue);
          coordinator.onUserDisconnect();
          expect(
            (coordinator.userDisconnected, coordinator.isReconnecting),
            (true, false),
          );
          coordinator.scheduleAutoReconnect();
          async.elapse(const Duration(milliseconds: 30));
          expect(connectCalls, 0);
        });
      },
    );

    test(
      'handleAppResumed resumes alive session in place without reconnecting',
      () async {
        var resumedAlive = false, lastIsActive = false, connectCalls = 0;
        final coordinator = makeCoordinator(
          getStatus: () => TerminalConnectionStatus.connected,
          isSessionAlive: () => true,
          connect: () async => connectCalls += 1,
          onResumeAliveSession: ({required bool isActive}) {
            resumedAlive = true;
            lastIsActive = isActive;
          },
        );
        await coordinator.handleAppResumed(isActive: false);
        expect((resumedAlive, lastIsActive, connectCalls), (true, false, 0));
      },
    );

    test(
      'handleAppResumed skips reconnect for inactive disconnected/failed tab and reconnects active tab',
      () async {
        for (final initialStatus in [
          TerminalConnectionStatus.disconnected,
          TerminalConnectionStatus.failed,
        ]) {
          var status = initialStatus, connectCalls = 0, closedCalls = 0;
          final coordinator = makeCoordinator(
            getStatus: () => status,
            closeSessionForReconnect: () async => closedCalls += 1,
            markReconnectDisconnected: () =>
                status = TerminalConnectionStatus.disconnected,
            connect: () async {
              connectCalls += 1;
              status = TerminalConnectionStatus.connected;
            },
          );
          await coordinator.handleAppResumed(isActive: false);
          expect(
            (connectCalls, closedCalls, coordinator.isReconnecting, status),
            (0, 0, false, initialStatus),
          );
        }

        var status = TerminalConnectionStatus.disconnected,
            connectCalls = 0,
            prepared = false;
        final active = makeCoordinator(
          getStatus: () => status,
          markReconnectDisconnected: () =>
              status = TerminalConnectionStatus.disconnected,
          connect: () async {
            connectCalls += 1;
            status = TerminalConnectionStatus.connected;
          },
          onPrepareResumeReconnect: () => prepared = true,
        );
        await active.handleAppResumed();
        expect(
          (prepared, connectCalls, status),
          (true, 1, TerminalConnectionStatus.connected),
        );
      },
    );

    test(
      'handleResumeHardTimeout resets relay and runs one fresh connect; failure settles without backoff loop',
      () async {
        var status = TerminalConnectionStatus.connected;
        final events = <String>[];
        final ok = makeCoordinator(
          getStatus: () => status,
          isSessionAlive: () => true,
          closeSessionForReconnect: () async {
            events.add('close');
            status = TerminalConnectionStatus.disconnected;
          },
          markReconnectDisconnected: () =>
              status = TerminalConnectionStatus.disconnected,
          connect: () async {
            events.add('connect');
            status = TerminalConnectionStatus.connected;
          },
          resetRelay: () async => events.add('resetRelay'),
        );
        await ok.handleResumeHardTimeout();
        expect(events, ['close', 'resetRelay', 'connect']);
        expect(
          (status, ok.isReconnecting, ok.reconnectAttempt),
          (TerminalConnectionStatus.connected, false, 0),
        );

        fakeAsync((async) {
          var failStatus = TerminalConnectionStatus.connected,
              connectCalls = 0,
              resetRelayCalls = 0;
          final observed = <(TerminalConnectionStatus, bool)>[];
          late final TerminalReconnectCoordinator failing;
          failing = makeCoordinator(
            maxAttempts: 6,
            getStatus: () => failStatus,
            isSessionAlive: () => true,
            closeSessionForReconnect: () async =>
                failStatus = TerminalConnectionStatus.disconnected,
            markReconnectDisconnected: () =>
                failStatus = TerminalConnectionStatus.disconnected,
            connect: () async {
              connectCalls += 1;
              failStatus = TerminalConnectionStatus.failed;
            },
            onNotifyListeners: () =>
                observed.add((failStatus, failing.isReconnecting)),
            resetRelay: () async => resetRelayCalls += 1,
          );
          unawaited(failing.handleResumeHardTimeout());
          async.flushMicrotasks();
          expect(
            (
              resetRelayCalls,
              connectCalls,
              failStatus,
              failing.isReconnecting,
              failing.reconnectAttempt,
            ),
            (1, 1, TerminalConnectionStatus.failed, false, 0),
          );
          expect(observed, contains((TerminalConnectionStatus.failed, false)));
          async.elapse(const Duration(seconds: 60));
          expect((connectCalls, failing.isReconnecting), (1, false));
        });
      },
    );
  });

  group('active tab restore on auto-reconnect', () {
    test(
      'unexpected disconnect auto-reconnect passes lastKnownActiveTabId as initialTabId without arming tab-switch scrim',
      () async {
        late ControllableAuxSession firstSession, secondSession;
        final reconnected = Completer<void>();

        TermState tabsState({required bool tab2Active}) => TermState(
          muxer: 'hc',
          tabs: [
            const TerminalTab(id: 't1', title: 'one'),
            TerminalTab(id: 't2', title: 'two', active: tab2Active),
            const TerminalTab(id: 't3', title: 'three'),
          ],
        );

        final repo = FakeTerminalRepository.callback((
          _,
          initialTabId,
          attempt,
        ) {
          if (attempt == 0) {
            return firstSession = ControllableAuxSession(
              state: tabsState(tab2Active: true),
            );
          }
          secondSession = ControllableAuxSession(
            initialTabAccepted: initialTabId == 't2',
            state: tabsState(tab2Active: initialTabId == 't2'),
          );
          if (!reconnected.isCompleted) reconnected.complete();
          return secondSession;
        });

        final controller = TerminalSessionController(
          host: buildHost('l2-reconnect-tab'),
          repository: repo,
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(minutes: 5),
          ),
          maxAutoReconnectAttempts: 3,
          reconnectInitialDelay: const Duration(milliseconds: 10),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await _flush();
        expect(repo.connects.map((c) => c.initialTabId), <String?>[null]);
        expect(
          (controller.activeTab?.id, controller.isSwitchingTab),
          ('t2', false),
        );

        firstSession.emitStdoutError(Exception('stream reset'));
        await reconnected.future.timeout(const Duration(seconds: 2));
        await _flush();

        expect(repo.connects.map((c) => c.initialTabId), <String?>[null, 't2']);
        expect(
          (
            controller.isConnected,
            controller.activeTab?.id,
            controller.isSwitchingTab,
            controller.isAwaitingSwitchRedraw,
          ),
          (true, 't2', false, false),
        );
        await secondSession.close();
      },
    );
  });

  group(
    'NativeSshTerminalRepository + TerminalSessionTransport closed-event propagation',
    () {
      test(
        'mid-session TunnSshClosedEvent with error triggers stream_error and auto-reconnects without clobbering to disconnected',
        () async {
          final ports = <ReceivePort>[];
          final secondReadyGate = Completer<void>();
          final secondConnectStarted = Completer<void>();
          var nextId = 500;

          final backend = FakeTunnSshBackend(
            onConnect: (req, dartPort, dartApi) {
              final attempt = ports.length;
              final port = ports.last;
              nextId += 1;
              if (attempt == 1) {
                scheduleMicrotask(
                  () => port.sendPort.send('{"event":"ready"}'),
                );
              } else {
                if (!secondConnectStarted.isCompleted) {
                  secondConnectStarted.complete();
                }
                unawaited(
                  secondReadyGate.future.then((_) {
                    port.sendPort.send('{"event":"ready"}');
                  }),
                );
              }
              return '{"id":$nextId}';
            },
          );

          final repo = NativeSshTerminalRepository(
            backend,
            dartApi: nullptr,
            createReceivePort: () {
              final port = ReceivePort();
              ports.add(port);
              return port;
            },
          );

          final statusEvents = <Map<String, Object?>>[];
          final controller = TerminalSessionController(
            host: buildHost('native-mid-drop').copyWith(
              privateKey: 'KEY',
              hostKey: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest',
            ),
            repository: repo,
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(hours: 1),
            ),
            reconnectInitialDelay: const Duration(milliseconds: 60),
            reconnectMaxDelay: const Duration(milliseconds: 120),
            maxAutoReconnectAttempts: 3,
            eventSink: (event) {
              if (event.kind == 'status') {
                statusEvents.add(event.fields);
              }
            },
          );
          addTearDown(controller.dispose);

          Future<void> waitFor(bool Function() predicate) {
            if (predicate()) return Future<void>.value();
            final c = Completer<void>();
            void check() {
              if (!c.isCompleted && predicate()) {
                controller.removeListener(check);
                c.complete();
              }
            }

            controller.addListener(check);
            return c.future.timeout(const Duration(seconds: 2));
          }

          await controller.connect();
          expect(controller.status, TerminalConnectionStatus.connected);
          expect(backend.connectCalls, hasLength(1));
          statusEvents.clear();

          // Emit stdout bytes and a mid-session transport error back-to-back to
          // verify doneCompleter.completeError wins deterministically with no
          // race against stream_closed.
          ports.first.sendPort.send(Uint8List.fromList(utf8.encode('hi\r\n')));
          ports.first.sendPort.send(
            '{"event":"closed","error":"ssh: unexpected EOF","code":"transport_closed"}',
          );

          await waitFor(
            () => controller.status == TerminalConnectionStatus.failed,
          );
          expect(controller.isReconnecting, isTrue);
          expect(
            resolveTerminalOverlayState(controller),
            isA<TerminalOverlayDisconnected>()
                .having((s) => s.isReconnecting, 'isReconnecting', isTrue)
                .having((s) => s.failed, 'failed', isTrue),
          );
          expect(
            statusEvents,
            contains(
              allOf(
                containsPair('to', 'failed'),
                containsPair('reason', 'stream_error'),
              ),
            ),
          );
          expect(
            statusEvents.where((e) => e['reason'] == 'stream_closed'),
            isEmpty,
          );

          await secondConnectStarted.future.timeout(const Duration(seconds: 2));
          expect(backend.connectCalls, hasLength(2));
          expect(controller.isReconnecting, isTrue);

          secondReadyGate.complete();
          await waitFor(
            () => controller.status == TerminalConnectionStatus.connected,
          );
          await pumpEventQueue();
          expect(controller.isReconnecting, isFalse);
          expect(backend.connectCalls, hasLength(2));
        },
      );

      test(
        'clean mid-session TunnSshClosedEvent without error parks at disconnected (stream_closed) without auto-reconnect',
        () async {
          final ports = <ReceivePort>[];
          final backend = FakeTunnSshBackend(
            onConnect: (req, dartPort, dartApi) {
              final port = ports.last;
              scheduleMicrotask(() => port.sendPort.send('{"event":"ready"}'));
              return '{"id":510}';
            },
          );
          final repo = NativeSshTerminalRepository(
            backend,
            dartApi: nullptr,
            createReceivePort: () {
              final port = ReceivePort();
              ports.add(port);
              return port;
            },
          );

          final statusEvents = <Map<String, Object?>>[];
          final controller = TerminalSessionController(
            host: buildHost('native-clean-exit').copyWith(
              privateKey: 'KEY',
              hostKey: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest',
            ),
            repository: repo,
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(hours: 1),
            ),
            reconnectInitialDelay: const Duration(milliseconds: 20),
            reconnectMaxDelay: const Duration(milliseconds: 40),
            maxAutoReconnectAttempts: 3,
            eventSink: (event) {
              if (event.kind == 'status') {
                statusEvents.add(event.fields);
              }
            },
          );
          addTearDown(controller.dispose);

          final disconnected = Completer<void>();
          controller.addListener(() {
            if (!disconnected.isCompleted &&
                controller.status == TerminalConnectionStatus.disconnected) {
              disconnected.complete();
            }
          });

          await controller.connect();
          expect(controller.status, TerminalConnectionStatus.connected);
          statusEvents.clear();

          ports.first.sendPort.send('{"event":"closed"}');
          await disconnected.future.timeout(const Duration(seconds: 2));

          await Future<void>.delayed(const Duration(milliseconds: 80));
          expect(controller.status, TerminalConnectionStatus.disconnected);
          expect(controller.isReconnecting, isFalse);
          expect(backend.connectCalls, hasLength(1));
          expect(
            statusEvents,
            contains(
              allOf(
                containsPair('to', 'disconnected'),
                containsPair('reason', 'stream_closed'),
              ),
            ),
          );
        },
      );

      test(
        'local session.close() through TerminalSessionTransport completes cleanly without triggering auto-reconnect',
        () async {
          final ports = <ReceivePort>[];
          final backend = FakeTunnSshBackend(
            onConnect: (req, dartPort, dartApi) {
              final port = ports.last;
              scheduleMicrotask(() => port.sendPort.send('{"event":"ready"}'));
              return '{"id":520}';
            },
            onClose: (_) {
              // Even if the native side pushes a closed-with-error event during
              // local close, local close must complete cleanly without reconnect.
              ports.last.sendPort.send(
                '{"event":"closed","error":"session closed","code":"transport_closed"}',
              );
            },
          );
          final repo = NativeSshTerminalRepository(
            backend,
            dartApi: nullptr,
            createReceivePort: () {
              final port = ReceivePort();
              ports.add(port);
              return port;
            },
          );

          final host = buildHost('native-local-close').copyWith(
            privateKey: 'KEY',
            hostKey: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest',
          );
          final terminal = VtTerminal(cols: 80, rows: 24);
          final keyboard = TerminalKeyboardController(VtKeyboard(terminal));
          var status = TerminalConnectionStatus.idle;
          String? lastReason;
          var disposed = false;
          final disconnected = Completer<void>();

          late final TerminalSessionTransport transport;
          late final TerminalReconnectCoordinator reconnect;
          final focus = TerminalSessionFocusTracker(
            isDisposed: () => disposed,
            isConnected: () => status == TerminalConnectionStatus.connected,
            getAux: () => transport.aux,
          );
          final routeTracker = TerminalTunnelRouteTracker(
            noticeDelay: const Duration(milliseconds: 1500),
            isDisposed: () => disposed,
            isConnected: () => status == TerminalConnectionStatus.connected,
            onNotifyStatus: () {},
            emitEvent: (_, _) {},
            onLinkRestored: () {},
          );
          final filesCache = TerminalFilesCache(
            openSftp: () =>
                Future<SftpSession>.error(UnsupportedError('unused')),
            fetchGitStatus: (_) async => null,
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => null,
          );
          final ctrl = TerminalCtrlCoordinator(
            switchRedrawGrace: const Duration(milliseconds: 400),
            loadGitStatus: (cwd, {bool force = false}) =>
                filesCache.loadGitStatus(cwd, force: force),
            isConnected: () => status == TerminalConnectionStatus.connected,
            getAux: () => transport.aux,
            onNotifyStatus: () {},
            onCwdChanged: (_) {},
            emitEvent: (_, _) {},
          );
          final io = TerminalSessionIoBridge(
            hostName: host.name,
            terminal: terminal,
            keyboard: keyboard,
            getSession: () => transport.session,
            isConnected: () => status == TerminalConnectionStatus.connected,
            hadMuxer: () => false,
            onNotifyStatus: () {},
            onTerminalOutput: (_) {},
            onStreamError: (error, [stackTrace]) =>
                transport.handleStreamError(error, stackTrace),
          );
          transport = TerminalSessionTransport(
            host: host,
            repository: repo,
            prefetchDebounce: const Duration(milliseconds: 1200),
            keyboard: keyboard,
            terminal: terminal,
            latencyTracker: null,
            ctrl: ctrl,
            focus: focus,
            routeTracker: routeTracker,
            io: io,
            getReconnect: () => reconnect,
            getFilesCache: () => filesCache,
            getStatus: () => status,
            setStatus: (next, {reason}) {
              status = next;
              lastReason = reason;
              routeTracker.syncNotice();
              if (!disconnected.isCompleted &&
                  next == TerminalConnectionStatus.disconnected) {
                disconnected.complete();
              }
            },
            isDisposed: () => disposed,
            notifyStatus: () {},
            onFail: (_) => status = TerminalConnectionStatus.failed,
            getLatencyTab: () => null,
            onLastTabClosed: () {},
          );
          reconnect = TerminalReconnectCoordinator(
            initialDelay: const Duration(milliseconds: 20),
            maxDelay: const Duration(milliseconds: 40),
            maxAttempts: 3,
            getStatus: () => status,
            isSessionAlive: () => transport.isSessionAlive,
            closeSessionForReconnect: transport.closeSessionForReconnect,
            markReconnectDisconnected: () =>
                status = TerminalConnectionStatus.disconnected,
            connect: transport.connect,
            writeTerminal: io.writeTerminal,
            onNotifyListeners: () {},
            onAppPaused: () {},
            onResumeAliveSession: ({required bool isActive}) {},
            onPrepareResumeReconnect: () {},
          );
          addTearDown(() {
            disposed = true;
            io.dispose();
            reconnect.dispose();
            ctrl.dispose();
            routeTracker.dispose();
            transport.dispose();
            keyboard.dispose();
            terminal.dispose();
          });

          await transport.connect();
          expect(status, TerminalConnectionStatus.connected);
          final activeSession = transport.session!;

          await activeSession.close();
          await disconnected.future.timeout(const Duration(seconds: 2));
          await Future<void>.delayed(const Duration(milliseconds: 80));

          expect(status, TerminalConnectionStatus.disconnected);
          expect(lastReason, 'stream_closed');
          expect(reconnect.isReconnecting, isFalse);
          expect(backend.connectCalls, hasLength(1));
        },
      );
    },
  );

  group('clean stream_closed behavior', () {
    Future<
      ({
        FakeAsync fake,
        TerminalSessionController controller,
        FakeTerminalRepository repo,
      })
    >
    connectFakeStream(
      String hostId,
      SshTerminalSession first,
      SshTerminalSession second,
    ) async {
      final fake = FakeAsync();
      final repo = FakeTerminalRepository.counting(
        (i) => i == 0 ? first : second,
      );
      late final TerminalSessionController controller;
      await _fakeStep(fake, (_) {
        controller = TerminalSessionController(
          host: buildHost(hostId),
          repository: repo,
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(milliseconds: 50),
          ),
          reconnectInitialDelay: const Duration(milliseconds: 10),
          reconnectMaxDelay: const Duration(milliseconds: 20),
        );
        unawaited(controller.connect());
      });
      addTearDown(() => fake.run((_) => controller.dispose()));
      return (fake: fake, controller: controller, repo: repo);
    }

    test(
      'clean stream_closed parks at disconnected without auto-reconnect, preserves output, stops polling, and allows explicit reconnect',
      () async {
        const state = TermState(
          cwd: '/home/dev',
          muxer: 'hc',
          tabs: [TerminalTab(id: 't1', title: 'main', active: true)],
        );
        final first = ControllableAuxSession(state: state);
        final second = ControllableAuxSession(state: state);
        final (:fake, :controller, :repo) = await connectFakeStream(
          'clean-close',
          first,
          second,
        );
        expect(controller.status, TerminalConnectionStatus.connected);
        controller.writeTerminal('SENTINEL-KEEP-OUTPUT\r\n');

        await _fakeElapse(fake, const Duration(milliseconds: 60));
        final pollsBeforeClose = first.fetchStateCalls;
        expect(pollsBeforeClose, greaterThanOrEqualTo(1));

        await _fakeStep(fake, (_) => first.triggerDrop());
        expect(
          (controller.status, controller.isReconnecting),
          (TerminalConnectionStatus.disconnected, false),
        );
        expect(
          terminalGridText(controller.terminal),
          contains('SENTINEL-KEEP-OUTPUT'),
        );

        await _fakeElapse(fake, const Duration(seconds: 5));
        expect(
          (
            repo.connectCount,
            controller.status,
            controller.isReconnecting,
            first.fetchStateCalls,
          ),
          (1, TerminalConnectionStatus.disconnected, false, pollsBeforeClose),
        );
        expect(
          terminalGridText(controller.terminal),
          contains('SENTINEL-KEEP-OUTPUT'),
        );

        await _fakeStep(fake, (_) => unawaited(controller.reconnect()));
        expect(
          (repo.connectCount, controller.status),
          (2, TerminalConnectionStatus.connected),
        );
      },
    );

    test('real stream error still schedules auto-reconnect', () async {
      final first = FakeTerminalSession();
      final second = FakeTerminalSession();
      final (:fake, :controller, :repo) = await connectFakeStream(
        'stream-error',
        first,
        second,
      );
      expect(controller.status, TerminalConnectionStatus.connected);

      await _fakeStep(fake, (_) => first.triggerStreamError('reset by peer'));
      expect(
        (controller.status, controller.isReconnecting),
        (TerminalConnectionStatus.failed, true),
      );

      await _fakeElapse(fake, const Duration(milliseconds: 10));
      expect(
        (repo.connectCount, controller.status),
        (2, TerminalConnectionStatus.connected),
      );
    });
  });

  group('transport teardown on stream_closed, stream_error, and dispose', () {
    test(
      'clean stream_closed closes session, cancels subscriptions, detaches tunnelRoute, cancels pending resize timer, and clears hasCtrl',
      () async {
        final fake = FakeAsync();
        final firstRoute = ValueNotifier<TunnelRoute?>(_route());
        const state = TermState(
          cwd: '/home/dev',
          muxer: 'hc',
          tabs: [TerminalTab(id: 't1', title: 'main', active: true)],
        );
        final first = _TrackedTeardownSession(state: state, route: firstRoute);
        final second = _TrackedTeardownSession(state: state);
        final repo = FakeTerminalRepository.counting(
          (i) => i == 0 ? first : second,
        );
        late final TerminalSessionController controller;
        await _fakeStep(fake, (_) {
          controller = TerminalSessionController(
            host: buildHost('teardown-stream-closed'),
            repository: repo,
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(milliseconds: 50),
            ),
            reconnectInitialDelay: const Duration(milliseconds: 10),
            reconnectMaxDelay: const Duration(milliseconds: 20),
          );
          unawaited(controller.connect());
        });
        addTearDown(() {
          fake.run((_) => controller.dispose());
          firstRoute.dispose();
        });

        expect(
          (controller.status, controller.tunnelRoute, controller.hasCtrl),
          (TerminalConnectionStatus.connected, firstRoute.value, true),
        );

        var notifications = 0;
        controller.addListener(() => notifications += 1);

        // Queue a debounced resize (250 ms) that must be cancelled on drop.
        fake.run((_) => controller.handleViewportResize(110, 35, 880, 560));
        final resizesBeforeDrop = first.resizes.length;

        await _fakeStep(fake, (_) => first.triggerDrop());
        expect(
          (
            controller.status,
            controller.isReconnecting,
            controller.tunnelRoute,
            controller.hasCtrl,
          ),
          (TerminalConnectionStatus.disconnected, false, null, false),
        );
        expect(first.closeCount, 1);
        expect(
          (
            first.stdoutCancelCount,
            first.stderrCancelCount,
            first.doneCancelCount,
          ),
          (1, 1, 1),
        );

        // Subsequent route updates on the old session must not notify or repopulate tunnelRoute.
        final notificationsAfterDrop = notifications;
        firstRoute.value = _route(rtt: const Duration(milliseconds: 99));
        expect(
          (controller.tunnelRoute, notifications),
          (null, notificationsAfterDrop),
        );

        // Pending debounced resize timer must be cancelled (no resize sent after drop).
        expect(fake.pendingTimers, isEmpty);
        await _fakeElapse(fake, const Duration(milliseconds: 500));
        expect(first.resizes.length, resizesBeforeDrop);
      },
    );

    test(
      'stream_error tears down session, subscriptions, tunnelRoute, and pending resize timer when auto-reconnect is suppressed (userDisconnected == true)',
      () async {
        final fake = FakeAsync();
        final firstRoute = ValueNotifier<TunnelRoute?>(_route());
        final first = _TrackedTeardownSession(route: firstRoute);
        final host = buildHost('teardown-error-user-disc');
        final terminal = VtTerminal(cols: 80, rows: 24);
        final keyboard = TerminalKeyboardController(VtKeyboard(terminal));
        var status = TerminalConnectionStatus.idle;
        var disposed = false;
        var notifications = 0;
        late final TerminalSessionTransport transport;
        late final TerminalReconnectCoordinator reconnect;
        late final TerminalTunnelRouteTracker routeTracker;
        late final TerminalSessionIoBridge io;
        late final TerminalCtrlCoordinator ctrl;

        await _fakeStep(fake, (_) {
          final focus = TerminalSessionFocusTracker(
            isDisposed: () => disposed,
            isConnected: () => status == TerminalConnectionStatus.connected,
            getAux: () => transport.aux,
          );
          routeTracker = TerminalTunnelRouteTracker(
            noticeDelay: const Duration(milliseconds: 1500),
            isDisposed: () => disposed,
            isConnected: () => status == TerminalConnectionStatus.connected,
            onNotifyStatus: () => notifications += 1,
            emitEvent: (_, _) {},
            onLinkRestored: () {},
          );
          final filesCache = TerminalFilesCache(
            openSftp: () =>
                Future<SftpSession>.error(UnsupportedError('unused')),
            fetchGitStatus: (_) async => null,
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => null,
          );
          ctrl = TerminalCtrlCoordinator(
            switchRedrawGrace: const Duration(milliseconds: 400),
            loadGitStatus: (cwd, {bool force = false}) =>
                filesCache.loadGitStatus(cwd, force: force),
            isConnected: () => status == TerminalConnectionStatus.connected,
            getAux: () => transport.aux,
            onNotifyStatus: () => notifications += 1,
            onCwdChanged: (_) {},
            emitEvent: (_, _) {},
          );
          io = TerminalSessionIoBridge(
            hostName: host.name,
            terminal: terminal,
            keyboard: keyboard,
            getSession: () => transport.session,
            isConnected: () => status == TerminalConnectionStatus.connected,
            hadMuxer: () => false,
            onNotifyStatus: () => notifications += 1,
            onTerminalOutput: (_) {},
            onStreamError: (error, [stackTrace]) =>
                transport.handleStreamError(error, stackTrace),
          );
          transport = TerminalSessionTransport(
            host: host,
            repository: FakeTerminalRepository.immediate(first),
            prefetchDebounce: const Duration(milliseconds: 1200),
            keyboard: keyboard,
            terminal: terminal,
            latencyTracker: null,
            ctrl: ctrl,
            focus: focus,
            routeTracker: routeTracker,
            io: io,
            getReconnect: () => reconnect,
            getFilesCache: () => filesCache,
            getStatus: () => status,
            setStatus: (next, {reason}) {
              status = next;
              routeTracker.syncNotice();
            },
            isDisposed: () => disposed,
            notifyStatus: () => notifications += 1,
            onFail: (_) => status = TerminalConnectionStatus.failed,
            getLatencyTab: () => null,
            onLastTabClosed: () {},
          );
          reconnect = TerminalReconnectCoordinator(
            initialDelay: const Duration(milliseconds: 10),
            maxDelay: const Duration(milliseconds: 20),
            maxAttempts: 3,
            getStatus: () => status,
            isSessionAlive: () => transport.isSessionAlive,
            closeSessionForReconnect: transport.closeSessionForReconnect,
            markReconnectDisconnected: () =>
                status = TerminalConnectionStatus.disconnected,
            connect: transport.connect,
            writeTerminal: io.writeTerminal,
            onNotifyListeners: () => notifications += 1,
            onAppPaused: () {},
            onResumeAliveSession: ({required bool isActive}) {},
            onPrepareResumeReconnect: () {},
          );
          unawaited(transport.connect());
        });
        addTearDown(() {
          fake.run((_) {
            disposed = true;
            io.dispose();
            reconnect.dispose();
            ctrl.dispose();
            routeTracker.dispose();
            transport.dispose();
            keyboard.dispose();
            terminal.dispose();
          });
          firstRoute.dispose();
        });

        expect(
          (status, routeTracker.tunnelRoute, transport.aux != null),
          (TerminalConnectionStatus.connected, firstRoute.value, true),
        );

        fake.run((_) {
          io.handleViewportResize(110, 35, 880, 560);
          reconnect.onUserDisconnect();
        });
        final resizesBeforeError = first.resizes.length;

        await _fakeStep(
          fake,
          (_) => first.emitStdoutError(StateError('stream reset')),
        );
        expect(
          (status, reconnect.userDisconnected, reconnect.isReconnecting),
          (TerminalConnectionStatus.failed, true, false),
        );
        expect(
          (routeTracker.tunnelRoute, transport.session, transport.aux),
          (null, null, null),
        );
        expect(first.closeCount, 1);
        expect(
          (
            first.stdoutCancelCount,
            first.stderrCancelCount,
            first.doneCancelCount,
          ),
          (1, 1, 1),
        );
        expect(terminalGridText(terminal), contains('stream reset'));

        final notificationsAfterError = notifications;
        firstRoute.value = _route(rtt: const Duration(milliseconds: 88));
        expect(
          (routeTracker.tunnelRoute, notifications),
          (null, notificationsAfterError),
        );

        expect(fake.pendingTimers, isEmpty);
        await _fakeElapse(fake, const Duration(milliseconds: 500));
        expect(first.resizes.length, resizesBeforeError);
      },
    );

    test(
      'stream_error tears down errored session before subsequent reconnect and connect',
      () async {
        final fake = FakeAsync();
        final firstRoute = ValueNotifier<TunnelRoute?>(_route());
        final secondRoute = ValueNotifier<TunnelRoute?>(
          _route(
            kind: TunnelRouteKind.direct,
            rtt: const Duration(milliseconds: 3),
          ),
        );
        final thirdRoute = ValueNotifier<TunnelRoute?>(
          _route(
            kind: TunnelRouteKind.direct,
            rtt: const Duration(milliseconds: 4),
          ),
        );
        final first = _TrackedTeardownSession(route: firstRoute);
        final second = _TrackedTeardownSession(route: secondRoute);
        final third = _TrackedTeardownSession(route: thirdRoute);
        final sessions = [first, second, third];
        final repo = FakeTerminalRepository.counting((i) => sessions[i]);
        late final TerminalSessionController controller;
        await _fakeStep(fake, (_) {
          controller = TerminalSessionController(
            host: buildHost('teardown-error-reconnect'),
            repository: repo,
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(milliseconds: 50),
            ),
            maxAutoReconnectAttempts: 0,
          );
          unawaited(controller.connect());
        });
        addTearDown(() {
          fake.run((_) => controller.dispose());
          firstRoute.dispose();
          secondRoute.dispose();
          thirdRoute.dispose();
        });

        var notifications = 0;
        controller.addListener(() => notifications += 1);
        fake.run((_) {
          controller.notifyFocus();
          controller.handleViewportResize(110, 35, 880, 560);
        });
        final firstResizesBeforeError = first.resizes.length;
        expect(first.focusCalls, 1);

        // First drop via stdout stream error, followed by explicit reconnect().
        await _fakeStep(fake, (_) => first.emitStdoutError('broken pipe'));
        expect(
          (controller.status, controller.tunnelRoute, controller.hasCtrl),
          (TerminalConnectionStatus.failed, null, false),
        );
        expect(first.closeCount, 1);
        expect(
          (
            first.stdoutCancelCount,
            first.stderrCancelCount,
            first.doneCancelCount,
          ),
          (1, 1, 1),
        );
        final notificationsAfterFirstError = notifications;
        firstRoute.value = _route(rtt: const Duration(milliseconds: 77));
        expect(
          (controller.tunnelRoute, notifications),
          (null, notificationsAfterFirstError),
        );
        expect(fake.pendingTimers, isEmpty);
        await _fakeElapse(fake, const Duration(milliseconds: 500));
        expect(first.resizes.length, firstResizesBeforeError);

        await _fakeStep(fake, (_) => unawaited(controller.reconnect()));
        expect(
          (
            repo.connectCount,
            controller.status,
            controller.tunnelRoute,
            controller.hasCtrl,
          ),
          (2, TerminalConnectionStatus.connected, secondRoute.value, true),
        );
        expect((first.closeCount, second.focusCalls), (1, 1));

        // Second drop via done error, followed by explicit connect().
        fake.run((_) => controller.handleViewportResize(120, 40, 960, 640));
        final secondResizesBeforeError = second.resizes.length;
        await _fakeStep(fake, (_) => second.triggerDoneError('eof error'));
        expect(
          (controller.status, controller.tunnelRoute, controller.hasCtrl),
          (TerminalConnectionStatus.failed, null, false),
        );
        expect(second.closeCount, 1);
        expect(
          (
            second.stdoutCancelCount,
            second.stderrCancelCount,
            second.doneCancelCount,
          ),
          (1, 1, 1),
        );
        expect(fake.pendingTimers, isEmpty);
        await _fakeElapse(fake, const Duration(milliseconds: 500));
        expect(second.resizes.length, secondResizesBeforeError);

        await _fakeStep(fake, (_) => unawaited(controller.connect()));
        expect(
          (
            repo.connectCount,
            controller.status,
            controller.tunnelRoute,
            controller.hasCtrl,
          ),
          (3, TerminalConnectionStatus.connected, thirdRoute.value, true),
        );
        expect((second.closeCount, third.focusCalls), (1, 1));
      },
    );

    test(
      'dispose swallows async session.close() rejection without uncaught error',
      () async {
        final uncaught = <Object>[];
        await runZonedGuarded<Future<void>>(() async {
          final session = FakeTerminalSession(
            onStdoutCancel: () async => throw StateError('cancel rejected'),
            closeError: StateError('close rejected'),
          );
          final controller = TerminalSessionController(
            host: buildHost('dispose-close-error'),
            repository: FakeTerminalRepository.immediate(session),
          );
          await controller.connect();
          expect(controller.status, TerminalConnectionStatus.connected);

          controller.dispose();
          await _flush();
          await _flush();

          expect(session.closeCount, 1);
        }, (error, _) => uncaught.add(error));
        expect(uncaught, isEmpty);
      },
    );
  });

  group('foreground resume active vs inactive disconnected tabs', () {
    test(
      'workspace handleAppResumed reconnects active disconnected tab but leaves inactive disconnected tab parked',
      () async {
        final sessionsByHost = <String, List<FakeTerminalSession>>{
          'inactive-node': [],
          'active-node': [],
        };
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.callback((host, _, _) {
            final s = FakeTerminalSession();
            sessionsByHost[host.id]!.add(s);
            return s;
          }),
          inactiveResumeHeadStart: Duration.zero,
        );
        addTearDown(workspace.dispose);

        final inactive = workspace.open(buildHost('inactive-node'));
        final active = workspace.open(buildHost('active-node'));
        await inactive.connect();
        await active.connect();
        expect(workspace.activeSession, same(active));

        await sessionsByHost['inactive-node']!.first.close();
        await sessionsByHost['active-node']!.first.close();
        await _flush();
        expect(
          (
            inactive.status,
            active.status,
            inactive.isReconnecting,
            active.isReconnecting,
          ),
          (
            TerminalConnectionStatus.disconnected,
            TerminalConnectionStatus.disconnected,
            false,
            false,
          ),
        );

        await workspace.handleAppResumed();
        expect(
          (active.status, sessionsByHost['active-node']!.length),
          (TerminalConnectionStatus.connected, 2),
        );
        expect(
          (
            inactive.status,
            inactive.isReconnecting,
            sessionsByHost['inactive-node']!.length,
          ),
          (TerminalConnectionStatus.disconnected, false, 1),
        );
      },
    );
  });

  group('reconnect on explicit user intent while disconnected', () {
    Future<
      ({
        TerminalSessionController controller,
        int Function() attempts,
        Completer<SshTerminalSession> secondGate,
      })
    >
    pumpDisconnectedPage(WidgetTester tester) async {
      final setup = _twoAttemptRepo();
      final (
        :controller,
        workspace: _,
        themeController: _,
      ) = await pumpTerminalPage(
        tester,
        repository: setup.repository,
        settleDuration: const Duration(milliseconds: 50),
      );
      await setup.first().close();
      await tester.pump();
      await tester.pump();
      expect(
        (controller.status, controller.isReconnecting, setup.attempts()),
        (TerminalConnectionStatus.disconnected, false, 1),
      );
      expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);
      expect(find.text('Reconnect'), findsOneWidget);
      return (
        controller: controller,
        attempts: setup.attempts,
        secondGate: setup.secondGate,
      );
    }

    testWidgets(
      'real pointer tap on disconnected terminal outside Reconnect button triggers exactly one reconnect',
      (tester) async {
        final (:controller, :attempts, :secondGate) =
            await pumpDisconnectedPage(tester);

        final scrimTapPoint =
            tester.getRect(find.byType(TerminalSurface)).topLeft +
            const Offset(16, 16);
        expect(
          tester.getRect(find.text('Reconnect')).contains(scrimTapPoint),
          isFalse,
        );

        await tester.tapAt(scrimTapPoint);
        await tester.tapAt(scrimTapPoint);
        await tester.pump();
        expect(
          (attempts(), controller.status),
          (2, TerminalConnectionStatus.connecting),
        );

        await tester.tapAt(scrimTapPoint);
        await tester.pump();
        expect(attempts(), 2);

        secondGate.complete(FakeTerminalSession());
        await tester.pump();
        await tester.pump();
        expect(
          (controller.status, attempts()),
          (TerminalConnectionStatus.connected, 2),
        );

        await tester.tapAt(scrimTapPoint);
        await tester.pump(const Duration(milliseconds: 400));
        expect(attempts(), 2);
      },
    );

    testWidgets(
      'real pointer tap on Reconnect button fires exactly one reconnect without double-firing from scrim',
      (tester) async {
        final (:controller, :attempts, :secondGate) =
            await pumpDisconnectedPage(tester);

        await tester.tap(find.text('Reconnect'));
        await tester.pump();
        expect(
          (attempts(), controller.status),
          (2, TerminalConnectionStatus.connecting),
        );

        secondGate.complete(FakeTerminalSession());
        await tester.pump();
        await tester.pump();
        expect(
          (controller.status, attempts()),
          (TerminalConnectionStatus.connected, 2),
        );
      },
    );

    test(
      'typing / user input entry points on disconnected terminal each trigger exactly one reconnect, while writeTerminal does not',
      () async {
        final inputs =
            <({String name, void Function(TerminalSessionController) send})>[
              (
                name: 'sendInputBytes',
                send: (c) =>
                    c.sendInputBytes(Uint8List.fromList(utf8.encode('a'))),
              ),
              (name: 'sendText', send: (c) => c.sendText('hello')),
              (name: 'sendKey', send: (c) => c.sendKey(VtKey.enter)),
              (name: 'sendControl', send: (c) => c.sendControl(VtKey.c)),
              (
                name: 'sendModifierChord',
                send: (c) => c.sendModifierChord('c'),
              ),
              (name: 'paste', send: (c) => c.paste('pasted')),
            ];

        for (final entry in inputs) {
          final setup = _twoAttemptRepo();
          final controller = await connectTerminalController(
            hostName: 'input-${entry.name}',
            repository: setup.repository,
            waitInitialPoll: false,
          );
          await setup.first().close();
          await _flush();
          expect(controller.status, TerminalConnectionStatus.disconnected);

          controller.writeTerminal('status line\r\n');
          await _flush();
          expect(
            setup.attempts(),
            1,
            reason: '${entry.name}: writeTerminal should not reconnect',
          );

          entry.send(controller);
          entry.send(controller);
          await _flush();
          expect(
            (setup.attempts(), controller.status),
            (2, TerminalConnectionStatus.connecting),
          );

          entry.send(controller);
          await _flush();
          expect(setup.attempts(), 2);

          setup.secondGate.complete(FakeTerminalSession());
          await _flush();
          expect(
            (controller.status, setup.attempts()),
            (TerminalConnectionStatus.connected, 2),
          );

          entry.send(controller);
          await _flush();
          expect(setup.attempts(), 2);
        }
      },
    );

    test(
      'becoming the active/focused tab while disconnected triggers exactly one reconnect',
      () async {
        final attemptsByHost = <String, int>{'node-a': 0, 'node-b': 0};
        final firstSessions = <String, FakeTerminalSession>{};
        final reconnectGate = Completer<SshTerminalSession>();

        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.callback((host, _, _) {
            final attempt = (attemptsByHost[host.id] ?? 0) + 1;
            attemptsByHost[host.id] = attempt;
            return attempt == 1
                ? (firstSessions[host.id] = FakeTerminalSession())
                : reconnectGate.future;
          }),
        );
        addTearDown(workspace.dispose);

        final tabA = workspace.open(buildHost('node-a'));
        final tabB = workspace.open(buildHost('node-b'));
        await tabA.connect();
        await tabB.connect();
        expect(workspace.activeSession, same(tabB));

        await firstSessions['node-a']!.close();
        await _flush();
        expect(
          (tabA.status, attemptsByHost['node-a']),
          (TerminalConnectionStatus.disconnected, 1),
        );

        workspace.activate(tabA);
        tabA.notifyFocus();
        await _flush();
        expect(
          (attemptsByHost['node-a'], tabA.status),
          (2, TerminalConnectionStatus.connecting),
        );

        reconnectGate.complete(FakeTerminalSession());
        await _flush();
        expect(
          (tabA.status, attemptsByHost['node-a']),
          (TerminalConnectionStatus.connected, 2),
        );
      },
    );

    test(
      'user intent is a no-op when idle, connecting, connected, or disposed',
      () async {
        var attempts = 0;
        final pending = Completer<SshTerminalSession>();
        final controller = TerminalSessionController(
          host: buildHost('noop-states'),
          repository: FakeTerminalRepository.callback((_, _, _) {
            attempts += 1;
            return pending.future;
          }),
        );

        expect(controller.status, TerminalConnectionStatus.idle);
        controller.notifyFocus(force: true);
        controller.sendText('x');
        await _flush();
        expect(attempts, 0);

        unawaited(controller.connect());
        expect(
          (controller.status, attempts),
          (TerminalConnectionStatus.connecting, 1),
        );
        controller.notifyFocus(force: true);
        controller.sendText('x');
        await _flush();
        expect(attempts, 1);

        pending.complete(FakeTerminalSession());
        await _flush();
        expect(controller.status, TerminalConnectionStatus.connected);
        controller.notifyFocus(force: true);
        controller.sendText('x');
        await _flush();
        expect(attempts, 1);

        controller.dispose();
        controller.notifyFocus(force: true);
        controller.sendText('x');
        expect(controller.reconnectOnUserIntent(allowFailed: true), isFalse);
        await _flush();
        expect(attempts, 1);
      },
    );

    test(
      'user-intent reconnect from a focused session re-sends focus over control channel',
      () async {
        final first = ControllableAuxSession();
        final second = ControllableAuxSession();
        final repo = FakeTerminalRepository.counting(
          (i) => i == 0 ? first : second,
        );
        final controller = await connectTerminalController(
          hostName: 'focus-resend',
          repository: repo,
          waitInitialPoll: false,
        );
        controller.notifyFocus();
        await _flush();
        expect(first.focusCalls, 1);

        first.triggerDrop();
        await _flush();
        expect(controller.status, TerminalConnectionStatus.disconnected);

        controller.sendText('ls');
        await _flush();
        await _flush();
        expect(
          (repo.connectCount, controller.status, second.focusCalls),
          (2, TerminalConnectionStatus.connected, 1),
        );
      },
    );
  });

  group('TerminalDisconnectedOverlay', () {
    Future<void> pumpOverlay(
      WidgetTester tester, {
      required bool isReconnecting,
      bool failed = false,
      VoidCallback? onReconnect,
    }) => pumpTerminalApp(
      tester,
      TerminalDisconnectedOverlay(
        isReconnecting: isReconnecting,
        failed: failed,
        palette: AppPalette.catppuccin,
        brightness: Brightness.dark,
        onReconnect: onReconnect ?? () {},
      ),
      scaffold: false,
    );

    Offset scrimPoint(WidgetTester tester) =>
        tester.getRect(find.byType(TerminalDisconnectedOverlay)).topLeft +
        const Offset(16, 16);

    testWidgets('offers Reconnect when no retry is pending', (tester) async {
      var reconnectCalls = 0;
      await pumpOverlay(
        tester,
        isReconnecting: false,
        onReconnect: () => reconnectCalls += 1,
      );
      expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
      expect(find.text('Connection lost'), findsOneWidget);
      expect(find.text('Reconnect'), findsOneWidget);
      expect(find.byType(CircularProgressIndicator), findsNothing);

      await tester.tap(find.text('Reconnect'));
      expect(reconnectCalls, 1);

      final point = scrimPoint(tester);
      expect(tester.getRect(find.text('Reconnect')).contains(point), isFalse);
      await tester.tapAt(point);
      expect(reconnectCalls, 2);
    });

    testWidgets('reports progress while an automatic retry is pending', (
      tester,
    ) async {
      var reconnectCalls = 0;
      await pumpOverlay(
        tester,
        isReconnecting: true,
        onReconnect: () => reconnectCalls += 1,
      );
      expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
      expect(find.text('Reconnecting…'), findsOneWidget);
      expect(find.byType(CircularProgressIndicator), findsOneWidget);
      expect(find.text('Reconnect'), findsNothing);

      await tester.tapAt(scrimPoint(tester));
      expect(reconnectCalls, 0);
    });

    testWidgets('distinguishes a failed connect from a dropped session', (
      tester,
    ) async {
      await pumpOverlay(tester, isReconnecting: false, failed: true);
      expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
      expect(find.text("Couldn't connect"), findsOneWidget);
      expect(find.text('Connection lost'), findsNothing);
    });
  });
}

class _CancelTrackedDoneFuture implements Future<void> {
  _CancelTrackedDoneFuture(this._completer, this._onCancel);

  final Completer<void> _completer;
  final VoidCallback _onCancel;

  @override
  Stream<void> asStream() {
    final controller = StreamController<void>(onCancel: _onCancel);
    unawaited(
      _completer.future.then(
        (_) {
          if (!controller.isClosed) {
            controller.add(null);
          }
        },
        onError: (Object error, StackTrace stackTrace) {
          if (!controller.isClosed) {
            controller.addError(error, stackTrace);
          }
        },
      ),
    );
    return controller.stream;
  }

  @override
  Future<void> catchError(
    Function onError, {
    bool Function(Object error)? test,
  }) => _completer.future.catchError(onError, test: test);

  @override
  Future<R> then<R>(
    FutureOr<R> Function(void value) onValue, {
    Function? onError,
  }) => _completer.future.then(onValue, onError: onError);

  @override
  Future<void> timeout(
    Duration timeLimit, {
    FutureOr<void> Function()? onTimeout,
  }) => _completer.future.timeout(timeLimit, onTimeout: onTimeout);

  @override
  Future<void> whenComplete(FutureOr<void> Function() action) =>
      _completer.future.whenComplete(action);
}

class _TrackedTeardownSession extends ControllableAuxSession {
  _TrackedTeardownSession({super.state, super.route});

  int stdoutCancelCount = 0;
  int stderrCancelCount = 0;
  int doneCancelCount = 0;

  late final StreamController<Uint8List> _trackedStdout =
      StreamController<Uint8List>(onCancel: () => stdoutCancelCount += 1);
  late final StreamController<Uint8List> _trackedStderr =
      StreamController<Uint8List>(onCancel: () => stderrCancelCount += 1);
  final Completer<void> _trackedDone = Completer<void>();
  late final Future<void> _doneFuture = _CancelTrackedDoneFuture(
    _trackedDone,
    () => doneCancelCount += 1,
  );

  @override
  Stream<Uint8List> get stdout => _trackedStdout.stream;

  @override
  Stream<Uint8List> get stderr => _trackedStderr.stream;

  @override
  Future<void> get done => _doneFuture;

  @override
  bool get isAlive => alive && !_trackedDone.isCompleted;

  @override
  void emitStdoutError(Object error) {
    if (!_trackedStdout.isClosed) {
      _trackedStdout.addError(error);
    }
  }

  @override
  void triggerDrop() {
    alive = false;
    if (!_trackedDone.isCompleted) {
      _trackedDone.complete();
    }
  }

  void triggerDoneError([Object error = 'stream error']) {
    alive = false;
    if (!_trackedDone.isCompleted) {
      _trackedDone.completeError(error);
    }
  }

  @override
  Future<void> close() async {
    closeCount += 1;
    alive = false;
    if (!_trackedDone.isCompleted) {
      _trackedDone.complete();
    }
    unawaited(_trackedStdout.close());
    unawaited(_trackedStderr.close());
  }
}
