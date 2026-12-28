import 'dart:async';
import 'dart:ffi';
import 'dart:isolate';

import 'package:dartssh2/dartssh2.dart';
import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/data/dart_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_recovery_sheet.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

/// The embedded dial bridge detaches its transport on a drop but holds the
/// session in the resume engine, so the terminal must show a non-destructive
/// "reconnecting" state: never the fresh-shell overlay, and never a teardown
/// (the engine alone can recover the link).
void main() {
  const routeKind = TunnelRouteKind.peerRelay;
  const rtt = Duration(milliseconds: 7);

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
      wrapApp: pushOverRoot != null
          ? (page) => MaterialApp(
              navigatorKey: pushOverRoot,
              onGenerateRoute: (_) =>
                  MaterialPageRoute<void>(builder: (_) => page),
              onGenerateInitialRoutes: (_) => [
                MaterialPageRoute<void>(
                  builder: (_) => const Scaffold(body: Text('RoomRoot')),
                ),
                MaterialPageRoute<void>(builder: (_) => page),
              ],
            )
          : null,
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
    final (:route, :repository, :sessions, :controller) =
        await pumpReconnectingTerminalPage(
          tester,
          hostId: 'reconnecting',
          initialRoute: const TunnelRoute(
            kind: routeKind,
            rtt: rtt,
            link: TunnelLink.up,
          ),
        );
    final session = sessions.single;

    expect(repository.connectCount, 1);
    expect(find.byType(TerminalDisconnectedOverlay), findsNothing);
    expect(
      find.descendant(
        of: find.byType(TunnelRouteChip),
        matching: find.text('Peer relay · 7ms'),
      ),
      findsOneWidget,
    );
    // Healthy route chip is not tappable and does not open the recovery sheet.
    await tester.tap(find.byType(TunnelRouteChip));
    await tester.pumpAndSettle();
    expect(find.byKey(terminalRecoverySheetKey), findsNothing);

    // The transport drops. Same route, same RTT — only the link flips, which is
    // why the link has to be part of the value's identity. Advance past the
    // 1.5s grace delay so linkReconnecting becomes true.
    route.value = const TunnelRoute(
      kind: routeKind,
      rtt: rtt,
      link: TunnelLink.down,
    );
    await tester.pump(const Duration(milliseconds: 1600));

    expect(controller.linkReconnecting, isTrue);
    // No floating reconnecting banner over the terminal surface.
    expect(resolveTerminalOverlayState(controller), isA<TerminalOverlayLive>());
    expect(find.text('Reconnecting…'), findsNothing);
    // Header route chip shows static 'Resuming' (no spinner).
    expect(
      find.descendant(
        of: find.byType(TunnelRouteChip),
        matching: find.text('Resuming'),
      ),
      findsOneWidget,
    );
    expect(
      find.descendant(
        of: find.byType(TunnelRouteChip),
        matching: find.byType(CircularProgressIndicator),
      ),
      findsNothing,
    );
    // The shell is intact, so the fresh-shell overlay must NOT take over.
    expect(find.byType(TerminalDisconnectedOverlay), findsNothing);
    expect(find.text('Connection lost'), findsNothing);
    // Nothing was torn down or redialed: the resume engine owns the recovery.
    expect(repository.connectCount, 1);
    expect(session.closeCount, 0);
    expect(session.sent, isEmpty);

    // The link returns: the chip returns to the healthy route with no churn.
    route.value = const TunnelRoute(
      kind: routeKind,
      rtt: rtt,
      link: TunnelLink.up,
    );
    await tester.pump();

    expect(controller.linkReconnecting, isFalse);
    expect(
      find.descendant(
        of: find.byType(TunnelRouteChip),
        matching: find.text('Peer relay · 7ms'),
      ),
      findsOneWidget,
    );
    expect(repository.connectCount, 1);
    expect(session.closeCount, 0);
  });

  test(
    'R1: TerminalSessionController + AppResumeCoordinator with TunnDialSocket stays alive across paused -> inactive -> resumed + link down -> up and never enters TerminalOverlayDisconnected',
    () async {
      late ReceivePort port;
      final backend = FakeTunnDialBackend('{"id":401}');
      final dial = NativeTunnDial(
        backend,
        dartApi: nullptr,
        createReceivePort: () {
          port = ReceivePort();
          return port;
        },
      );
      final socket =
          await dial.connect(
                const TunnDialTarget(
                  relay: 'tunn.sh',
                  relayPort: 22,
                  target: 'gpu.tunn',
                ),
                keyPem: 'KEY',
                timeout: const Duration(seconds: 5),
              )
              as TunnDialSocket;
      addTearDown(socket.close);

      // Session liveness tracks the in-process FFI TunnDialSocket directly:
      // because no 127.0.0.1 TCP socket exists, backgrounding the app does not
      // close the socket or flip isAlive to false.
      final session = FakeTerminalSession(tunnelRoute: socket.route);
      unawaited(
        socket.done.then((_) {
          session.alive = false;
        }),
      );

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
        dialLibrary: backend,
        resetRelay: () async {
          relayResets += 1;
          if (!relayResetDone.isCompleted) {
            relayResetDone.complete();
          }
        },
        initialState: AppLifecycleState.resumed,
      );
      addTearDown(coordinator.dispose);

      final sessionCtrl = workspace.open(buildHost('gpu'));
      await sessionCtrl.connect();

      Future<void> waitForSession(bool Function() predicate) {
        if (predicate()) {
          return Future<void>.value();
        }
        final completer = Completer<void>();
        void check() {
          if (!completer.isCompleted && predicate()) {
            sessionCtrl.removeListener(check);
            completer.complete();
          }
        }
        sessionCtrl.addListener(check);
        return completer.future.timeout(const Duration(seconds: 2));
      }

      final observedOverlays = <TerminalOverlayState>[];
      sessionCtrl.addListener(() {
        observedOverlays.add(resolveTerminalOverlayState(sessionCtrl));
      });

      // Push initial ready + link up over the ReceivePort.
      port.sendPort.send(
        '{"event":"status","state":"ready","route":"direct","rtt_ms":8,"link":"up"}',
      );
      await waitForSession(
        () => sessionCtrl.tunnelRoute != null && !sessionCtrl.tunnelRoute!.linkDown,
      );

      expect(session.isAlive, isTrue);
      expect(sessionCtrl.status, TerminalConnectionStatus.connected);
      expect(
        resolveTerminalOverlayState(sessionCtrl),
        isA<TerminalOverlayLive>(),
      );

      // Simulate iOS app suspend -> foreground resume (`paused -> inactive ->
      // resumed`) while the underlying resume transport detaches (`link: down`).
      coordinator.handleLifecycleState(AppLifecycleState.paused);
      port.sendPort.send(
        '{"event":"status","state":"ready","route":"direct","rtt_ms":8,"link":"down"}',
      );
      await waitForSession(() => sessionCtrl.tunnelRoute?.linkDown == true);

      expect(session.isAlive, isTrue);
      // Raw route reports linkDown immediately, while the 1.5s grace delay
      // keeps the banner hidden for sub-second foreground reattaches.
      expect(sessionCtrl.tunnelRoute?.linkDown, isTrue);
      expect(sessionCtrl.linkReconnecting, isFalse);
      expect(
        resolveTerminalOverlayState(sessionCtrl),
        isA<TerminalOverlayLive>(),
      );

      coordinator.handleLifecycleState(AppLifecycleState.inactive);
      coordinator.handleLifecycleState(AppLifecycleState.resumed);
      await relayResetDone.future.timeout(const Duration(seconds: 2));
      await pumpEventQueue();

      expect(relayResets, 1);
      expect(backend.probes, [0]);
      // Session stayed alive across background/foreground: no full SSH redial.
      expect(session.isAlive, isTrue);
      expect(terminalRepo.connectCount, 1);
      expect(session.closeCount, 0);

      // Go resume engine reattaches and pushes `link: up`.
      port.sendPort.send(
        '{"event":"status","state":"ready","route":"direct","rtt_ms":8,"link":"up"}',
      );
      await waitForSession(() => sessionCtrl.tunnelRoute?.linkDown == false);

      expect(session.isAlive, isTrue);
      expect(sessionCtrl.linkReconnecting, isFalse);
      expect(sessionCtrl.status, TerminalConnectionStatus.connected);
      expect(
        resolveTerminalOverlayState(sessionCtrl),
        isA<TerminalOverlayLive>(),
      );
      expect(terminalRepo.connectCount, 1);
      expect(session.closeCount, 0);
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
      final (:route, :controller, repository: _, sessions: _) =
          await pumpReconnectingTerminalPage(
            tester,
            hostId: 'debounce',
            initialRoute: const TunnelRoute(
              kind: routeKind,
              rtt: rtt,
              link: TunnelLink.up,
            ),
            eventSink: events.add,
          );
      events.clear();

      expect(controller.linkReconnecting, isFalse);
      expect(
        resolveTerminalOverlayState(controller),
        isA<TerminalOverlayLive>(),
      );

      // Transient drop: down for 1400ms (< 1500ms) -> raw telemetry emits
      // immediately, but linkReconnecting stays false.
      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.down,
      );
      await tester.pump();
      expect(
        events.any((e) => e.kind == 'link' && e.fields['down'] == true),
        isTrue,
      );
      expect(controller.linkReconnecting, isFalse);

      await tester.pump(const Duration(milliseconds: 1400));
      expect(controller.linkReconnecting, isFalse);

      // Reattached before grace elapsed.
      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.up,
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(controller.linkReconnecting, isFalse);

      // Sustained drop (>= 1500ms): flips linkReconnecting after 1.5s (with no
      // floating overlay) and clears immediately (0ms) on link up.
      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.down,
      );
      await tester.pump(const Duration(milliseconds: 1400));
      expect(controller.linkReconnecting, isFalse);

      await tester.pump(const Duration(milliseconds: 200));
      expect(controller.linkReconnecting, isTrue);
      expect(
        resolveTerminalOverlayState(controller),
        isA<TerminalOverlayLive>(),
      );

      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.up,
      );
      await tester.pump();
      expect(controller.linkReconnecting, isFalse);
    },
  );

  testWidgets(
    'R5: disconnecting or disposing cancels pending link reconnect timer without leaking',
    (tester) async {
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.up),
      );
      addTearDown(route.dispose);
      final controller = TerminalSessionController(
        host: buildHost('timer-cleanup'),
        repository: FakeTerminalRepository.counting(
          (_) => FakeTerminalSession(tunnelRoute: route),
        ),
      );
      await tester.runAsync(controller.connect);
      expect(controller.status, TerminalConnectionStatus.connected);

      // Arm the 1.5s grace timer in FakeAsync, then disconnect before it fires.
      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.down,
      );
      expect(controller.linkReconnecting, isFalse);
      await tester.runAsync(controller.disconnect);
      await tester.pump(const Duration(seconds: 2));
      expect(controller.status, TerminalConnectionStatus.disconnected);
      expect(controller.linkReconnecting, isFalse);

      // Reconnect, arm the 1.5s grace timer again, then dispose before it fires.
      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.up,
      );
      await tester.runAsync(controller.connect);
      expect(controller.status, TerminalConnectionStatus.connected);

      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.down,
      );
      controller.dispose();
      // Flutter's test binding fails the test if any pending Timer remains.
      await tester.pump(const Duration(seconds: 2));
    },
  );

  testWidgets(
    'R5: linkReconnectNoticeDelay == Duration.zero flips linkReconnecting immediately at 0ms',
    (tester) async {
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.up),
      );
      addTearDown(route.dispose);
      final controller = TerminalSessionController(
        host: buildHost('zero-delay'),
        repository: FakeTerminalRepository.counting(
          (_) => FakeTerminalSession(tunnelRoute: route),
        ),
        linkReconnectNoticeDelay: Duration.zero,
      );
      addTearDown(controller.dispose);
      await tester.runAsync(controller.connect);

      expect(controller.linkReconnecting, isFalse);

      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.down,
      );
      expect(controller.linkReconnecting, isTrue);

      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.up,
      );
      expect(controller.linkReconnecting, isFalse);
    },
  );

  testWidgets(
    'R5: connecting when tunnelRoute is already linkDown respects 1.5s grace delay and clears on linkUp',
    (tester) async {
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.down),
      );
      addTearDown(route.dispose);
      final controller = TerminalSessionController(
        host: buildHost('connect-down'),
        repository: FakeTerminalRepository.counting(
          (_) => FakeTerminalSession(tunnelRoute: route),
        ),
      );
      addTearDown(controller.dispose);

      // Connect inside FakeAsync so the 1.5s grace timer armed on connect is
      // controlled by tester.pump().
      unawaited(controller.connect());
      await tester.pump();
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(controller.linkReconnecting, isFalse);

      await tester.pump(const Duration(milliseconds: 1400));
      expect(controller.linkReconnecting, isFalse);

      await tester.pump(const Duration(milliseconds: 200));
      expect(controller.linkReconnecting, isTrue);

      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.up,
      );
      expect(controller.linkReconnecting, isFalse);
    },
  );

  testWidgets(
    'tapping Resuming header chip opens unified recovery sheet with live diagnostics, Copy, and Reconnect',
    (tester) async {
      String? copiedText;
      TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
          .setMockMethodCallHandler(SystemChannels.platform, (call) async {
            if (call.method == 'Clipboard.setData') {
              copiedText = (call.arguments as Map?)?['text'] as String?;
            }
            return null;
          });
      addTearDown(
        () => TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
            .setMockMethodCallHandler(SystemChannels.platform, null),
      );

      final (:route, :repository, :sessions, controller: _) =
          await pumpReconnectingTerminalPage(
            tester,
            hostId: 'diag-node',
            initialRoute: const TunnelRoute(
              kind: TunnelRouteKind.directWan,
              rtt: rtt,
              link: TunnelLink.down,
              reconnect: TunnelReconnectInfo(
                phase: 'backoff',
                attempt: 3,
                lastError: 'dial udp: timeout',
              ),
            ),
            settleDelay: const Duration(milliseconds: 1600),
          );

      // Tap the yellow Resuming chip in the header to open the recovery sheet.
      await tester.tap(find.byType(TunnelRouteChip));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));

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

      // Diagnostics update live while the sheet is open.
      route.value = const TunnelRoute(
        kind: TunnelRouteKind.directWan,
        rtt: rtt,
        link: TunnelLink.down,
        reconnect: TunnelReconnectInfo(
          phase: 'dial',
          attempt: 4,
          lastError: 'dial udp: timeout',
        ),
      );
      await tester.pump();
      expect(find.text('Phase: dial · Attempt #4'), findsOneWidget);

      // Copy diagnostics to clipboard.
      await tester.tap(find.byKey(terminalRecoveryCopyKey));
      await tester.pump();
      expect(copiedText, contains('host=Host diag-node'));
      expect(copiedText, contains('route=direct-wan'));
      expect(copiedText, contains('dial #4: dial udp: timeout'));
      expect(find.text('Copied'), findsOneWidget);

      // Tap Reconnect button: pops the sheet and triggers a fresh reconnect.
      expect(repository.connectCount, 1);
      await tester.tap(find.byKey(terminalRecoveryReconnectKey));
      await tester.runAsync(pumpEventQueue);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));
      expect(find.byKey(terminalRecoverySheetKey), findsNothing);
      expect(sessions.first.closeCount, 1);
      expect(repository.connectCount, 2);
    },
  );

  testWidgets(
    'unified recovery sheet in linkResuming mode auto-dismisses when link recovers',
    (tester) async {
      final (:route, :repository, :sessions, controller: _) =
          await pumpReconnectingTerminalPage(
            tester,
            hostId: 'auto-dismiss-link',
            initialRoute: const TunnelRoute(
              kind: TunnelRouteKind.direct,
              rtt: rtt,
              link: TunnelLink.down,
            ),
          );
      final session = sessions.single;

      await tester.tap(find.byType(TunnelRouteChip));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));
      expect(find.byKey(terminalRecoverySheetKey), findsOneWidget);
      expect(find.text('Waiting for resume status…'), findsOneWidget);

      // Link recovers -> sheet auto-dismisses cleanly.
      route.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: rtt,
        link: TunnelLink.up,
      );
      await tester.pumpAndSettle();
      expect(find.byKey(terminalRecoverySheetKey), findsNothing);
      expect(repository.connectCount, 1);
      expect(session.closeCount, 0);
    },
  );

  testWidgets(
    'link recovery during sheet closing animation does not pop TerminalPage',
    (tester) async {
      final navKey = GlobalKey<NavigatorState>();
      final (:route, repository: _, sessions: _, controller: _) =
          await pumpReconnectingTerminalPage(
            tester,
            hostId: 'no-double-pop',
            initialRoute: const TunnelRoute(
              kind: TunnelRouteKind.direct,
              rtt: rtt,
              link: TunnelLink.down,
            ),
            settleDelay: const Duration(milliseconds: 350),
            pushOverRoot: navKey,
          );
      expect(find.byType(TerminalPage), findsOneWidget);

      await tester.tap(find.byType(TunnelRouteChip));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));
      expect(find.byKey(terminalRecoverySheetKey), findsOneWidget);

      // Start dismissing the modal sheet, then recover link mid-animation.
      navKey.currentState!.pop();
      await tester.pump(const Duration(milliseconds: 50));
      route.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: rtt,
        link: TunnelLink.up,
      );
      await tester.pumpAndSettle();

      // Sheet is gone, and TerminalPage itself must NOT have been popped.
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
          final route = ValueNotifier<TunnelRoute?>(
            const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.up),
          );
          final sessions = <FakeTerminalSession>[];
          final events = <TerminalEvent>[];
          var relayResets = 0;

          final repo = FakeTerminalRepository.counting((_) {
            final s = FakeTerminalSession(tunnelRoute: route);
            sessions.add(s);
            return s;
          });
          final controller = TerminalSessionController(
            host: buildHost('recover-before-8s'),
            repository: repo,
            resetRelay: () async => relayResets += 1,
            eventSink: events.add,
          );
          try {
            expect(
              controller.linkResumeHardTimeout,
              const Duration(seconds: 8),
            );
            unawaited(controller.connect());
            async.flushMicrotasks();
            expect(controller.status, TerminalConnectionStatus.connected);

            // Drop link and emit intermediate reconnect progress updates.
            route.value = const TunnelRoute(
              kind: routeKind,
              rtt: rtt,
              link: TunnelLink.down,
              reconnect: TunnelReconnectInfo(phase: 'dial', attempt: 1),
            );
            async.elapse(const Duration(seconds: 4));
            route.value = const TunnelRoute(
              kind: routeKind,
              rtt: rtt,
              link: TunnelLink.down,
              reconnect: TunnelReconnectInfo(phase: 'backoff', attempt: 2),
            );
            async.elapse(const Duration(milliseconds: 3900));

            // Still under 8s total: no hard fallback yet.
            expect(controller.status, TerminalConnectionStatus.connected);
            expect(repo.connectCount, 1);
            expect(sessions.single.closeCount, 0);
            expect(relayResets, 0);

            // Link returns before 8s: cancels hard-timeout countdown.
            route.value = const TunnelRoute(
              kind: routeKind,
              rtt: rtt,
              link: TunnelLink.up,
            );
            async.elapse(const Duration(seconds: 10));

            expect(controller.status, TerminalConnectionStatus.connected);
            expect(controller.linkReconnecting, isFalse);
            expect(repo.connectCount, 1);
            expect(sessions.single.closeCount, 0);
            expect(relayResets, 0);
            expect(
              events.where((e) => e.kind == 'link_resume_timeout'),
              isEmpty,
            );
          } finally {
            controller.dispose();
            route.dispose();
          }
        });
      },
    );

    test(
      'foreground linkDown exceeding 8s calls resetRelay, tears down wedged session, preserves lastKnownActiveTabId, and reconnects cleanly on success',
      () async {
        final fake = FakeAsync();
        final firstRoute = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.up),
        );
        final secondRoute = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.direct,
            rtt: rtt,
            link: TunnelLink.up,
          ),
        );
        final firstSession = ControllableAuxSession(
          route: firstRoute,
          state: const TermState(
            cwd: '/repo/work',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one'),
              TerminalTab(id: 'tab2', title: 'two', active: true),
            ],
          ),
        );
        final secondSession = ControllableAuxSession(
          route: secondRoute,
          initialTabAccepted: true,
          state: const TermState(
            cwd: '/repo/work',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one'),
              TerminalTab(id: 'tab2', title: 'two', active: true),
            ],
          ),
        );
        final events = <TerminalEvent>[];
        var relayResets = 0;

        final repo = FakeTerminalRepository.callback((host, initialTabId, i) {
          return i == 0 ? firstSession : secondSession;
        });
        late final TerminalSessionController controller;
        fake.run((_) {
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
        try {
          await pumpFakeMicrotasks(fake);
          expect(controller.status, TerminalConnectionStatus.connected);
          expect(controller.activeTab?.id, 'tab2');

          // Link detaches while foregrounded.
          fake.run((async) {
            firstRoute.value = const TunnelRoute(
              kind: routeKind,
              rtt: rtt,
              link: TunnelLink.down,
              reconnect: TunnelReconnectInfo(
                phase: 'backoff',
                attempt: 4,
                lastError: 'dial timeout',
              ),
            );
            // Intermediate diagnostic updates must NOT restart the 8s timer.
            async.elapse(const Duration(seconds: 5));
            firstRoute.value = const TunnelRoute(
              kind: routeKind,
              rtt: rtt,
              link: TunnelLink.down,
              reconnect: TunnelReconnectInfo(
                phase: 'dial',
                attempt: 5,
                lastError: 'dial timeout',
              ),
            );
            async.elapse(const Duration(seconds: 3));
          });
          await pumpFakeMicrotasks(fake);

          final timeoutEvents = events
              .where((e) => e.kind == 'link_resume_timeout')
              .toList();
          expect(timeoutEvents, hasLength(1));
          expect(timeoutEvents.single.fields['timeout_ms'], 8000);
          expect(timeoutEvents.single.fields['route'], routeKind);
          expect(timeoutEvents.single.fields['phase'], 'dial');
          expect(timeoutEvents.single.fields['attempt'], 5);
          expect(timeoutEvents.single.fields['has_muxer'], isTrue);
          expect(timeoutEvents.single.fields['is_active'], isTrue);

          expect(relayResets, 1);
          expect(firstSession.closeCount, 1);
          expect(repo.connectCalls, hasLength(2));
          expect(repo.connectCalls[1].initialTabId, 'tab2');
          expect(controller.status, TerminalConnectionStatus.connected);
          expect(controller.isReconnecting, isFalse);
          expect(controller.linkReconnecting, isFalse);
          expect(
            resolveTerminalOverlayState(controller),
            isA<TerminalOverlayLive>(),
          );
        } finally {
          controller.dispose();
          firstRoute.dispose();
          secondRoute.dispose();
        }
      },
    );

    testWidgets(
      'foreground linkDown exceeding 8s with failed fresh connect settles directly in failed with immediate Reconnect button and auto-dismisses TerminalRecoverySheet',
      (tester) async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.up),
        );
        addTearDown(route.dispose);
        final sessions = <FakeTerminalSession>[];
        var failNextConnect = false;
        var relayResets = 0;

        final repo = FakeTerminalRepository.callback((host, initialTabId, i) {
          if (failNextConnect) {
            throw const AppFailure('Network unreachable');
          }
          final session = FakeTerminalSession(tunnelRoute: route);
          sessions.add(session);
          return session;
        });
        final workspace = TerminalWorkspaceController(
          repo,
          resetRelay: () async => relayResets += 1,
        );
        addTearDown(workspace.dispose);

        final harness = await pumpTerminalPage(
          tester,
          workspace: workspace,
          host: buildHost('hard-fallback-fail'),
        );
        final controller = harness.controller;
        expect(controller.status, TerminalConnectionStatus.connected);
        expect(repo.connectCalls, hasLength(1));

        // Link drops in foreground -> wait 1.6s to open TerminalRecoverySheet.
        route.value = const TunnelRoute(
          kind: routeKind,
          rtt: rtt,
          link: TunnelLink.down,
          reconnect: TunnelReconnectInfo(phase: 'dial', attempt: 2),
        );
        await tester.pump(const Duration(milliseconds: 1600));
        expect(controller.linkReconnecting, isTrue);

        await tester.tap(find.byType(TunnelRouteChip));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));
        expect(find.byKey(terminalRecoverySheetKey), findsOneWidget);

        // Fresh connect will fail (genuine offline / blackhole).
        failNextConnect = true;

        // Advance past remaining ~6.1s of the 8s foreground hard timeout.
        await tester.pump(const Duration(milliseconds: 6200));
        await tester.runAsync(pumpEventQueue);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        // Sheet auto-dismissed, wedged session torn down, relay reset once,
        // single fresh connect failed -> settles directly in failed with
        // isReconnecting == false and immediate Reconnect button.
        expect(find.byKey(terminalRecoverySheetKey), findsNothing);
        expect(sessions.single.closeCount, 1);
        expect(relayResets, 1);
        expect(repo.connectCalls, hasLength(2));
        expect(controller.status, TerminalConnectionStatus.failed);
        expect(controller.isReconnecting, isFalse);
        expect(controller.linkReconnecting, isFalse);
        expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);
        expect(find.text("Couldn't connect"), findsOneWidget);
        expect(find.widgetWithText(FilledButton, 'Reconnect'), findsOneWidget);

        // No hidden exponential-backoff loop runs in the background.
        await tester.pump(const Duration(seconds: 60));
        expect(repo.connectCalls, hasLength(2));
        expect(controller.status, TerminalConnectionStatus.failed);
        expect(controller.isReconnecting, isFalse);

        // Network returns and user taps Reconnect -> invokes resetRelay again
        // and reconnects cleanly.
        failNextConnect = false;
        route.value = const TunnelRoute(
          kind: routeKind,
          rtt: rtt,
          link: TunnelLink.up,
        );
        await tester.tap(find.widgetWithText(FilledButton, 'Reconnect'));
        await tester.runAsync(pumpEventQueue);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        expect(relayResets, 2);
        expect(repo.connectCalls, hasLength(3));
        expect(controller.status, TerminalConnectionStatus.connected);
        expect(find.byType(TerminalDisconnectedOverlay), findsNothing);
      },
    );

    test(
      'backgrounding via handleAppPaused pauses hard timeout indefinitely; returning via handleAppResumed or handleAppResumedFromInactive starts a fresh countdown',
      () async {
        final fake = FakeAsync();
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.up),
        );
        final sessions = <FakeTerminalSession>[];
        var relayResets = 0;

        final repo = FakeTerminalRepository.counting((_) {
          final s = FakeTerminalSession(tunnelRoute: route);
          sessions.add(s);
          return s;
        });
        late final TerminalSessionController controller;
        fake.run((_) {
          controller = TerminalSessionController(
            host: buildHost('bg-pause-preserves-grace'),
            repository: repo,
            resetRelay: () async => relayResets += 1,
          );
          unawaited(controller.connect());
        });
        try {
          await pumpFakeMicrotasks(fake);
          expect(controller.status, TerminalConnectionStatus.connected);

          fake.run((async) {
            // Drop link while foregrounded, advance 5s, then background app.
            route.value = const TunnelRoute(
              kind: routeKind,
              rtt: rtt,
              link: TunnelLink.down,
            );
            async.elapse(const Duration(seconds: 5));
            controller.handleAppPaused();

            // Backgrounded for 10 minutes (> 8s, well within Go 15m GraceTTL):
            // must NEVER tear down or call resetRelay.
            async.elapse(const Duration(minutes: 10));
            expect(controller.status, TerminalConnectionStatus.connected);
            expect(sessions.single.closeCount, 0);
            expect(repo.connectCount, 1);
            expect(relayResets, 0);

            // Transient inactive -> resumed starts a fresh 8s timer (not 3s).
            controller.handleAppResumedFromInactive();
            async.elapse(const Duration(seconds: 5));
            expect(controller.status, TerminalConnectionStatus.connected);
            expect(repo.connectCount, 1);

            // Background again before 8s elapses, then resume via handleAppResumed.
            controller.handleAppPaused();
            async.elapse(const Duration(minutes: 5));
            expect(controller.status, TerminalConnectionStatus.connected);
            expect(repo.connectCount, 1);

            unawaited(controller.handleAppResumed());
          });
          await pumpFakeMicrotasks(fake);

          fake.run((async) {
            // Fresh 8s countdown: still connected at 7.9s.
            async.elapse(const Duration(milliseconds: 7900));
            expect(controller.status, TerminalConnectionStatus.connected);
            expect(repo.connectCount, 1);
            expect(relayResets, 0);

            // Crossing 8s triggers hard fallback.
            async.elapse(const Duration(milliseconds: 200));
          });
          await pumpFakeMicrotasks(fake);

          expect(relayResets, 1);
          expect(sessions.first.closeCount, 1);
          expect(repo.connectCount, 2);
          expect(controller.status, TerminalConnectionStatus.connected);
        } finally {
          controller.dispose();
          route.dispose();
        }
      },
    );

    test(
      'inactive workspace session hitting hard timeout closes cleanly to disconnected without dialing in background, and reconnects when activated',
      () async {
        final fake = FakeAsync();
        final routeA = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.up),
        );
        final routeB = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.up),
        );
        final sessionsA = <FakeTerminalSession>[];
        final sessionsB = <FakeTerminalSession>[];
        final events = <TerminalEvent>[];
        var relayResets = 0;

        final repo = FakeTerminalRepository.callback((host, initialTabId, i) {
          if (host.id == 'node-a') {
            final s = FakeTerminalSession(tunnelRoute: routeA);
            sessionsA.add(s);
            return s;
          }
          final s = FakeTerminalSession(tunnelRoute: routeB);
          sessionsB.add(s);
          return s;
        });
        late final TerminalWorkspaceController workspace;
        late final TerminalSessionController ctrlA;
        late final TerminalSessionController ctrlB;
        fake.run((_) {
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
        try {
          await pumpFakeMicrotasks(fake);
          expect(workspace.activeSession, same(ctrlB));
          expect(ctrlA.status, TerminalConnectionStatus.connected);
          expect(ctrlB.status, TerminalConnectionStatus.connected);

          // Inactive node-a's link detaches and stays down past 8s.
          fake.run((async) {
            routeA.value = const TunnelRoute(
              kind: routeKind,
              rtt: rtt,
              link: TunnelLink.down,
              reconnect: TunnelReconnectInfo(phase: 'backoff', attempt: 3),
            );
            async.elapse(const Duration(seconds: 9));
          });
          await pumpFakeMicrotasks(fake);

          expect(ctrlA.status, TerminalConnectionStatus.disconnected);
          expect(ctrlA.isReconnecting, isFalse);
          expect(sessionsA.single.closeCount, 1);
          expect(sessionsA, hasLength(1));
          expect(relayResets, 0);
          expect(ctrlB.status, TerminalConnectionStatus.connected);
          expect(sessionsB.single.closeCount, 0);

          final timeoutEvents = events
              .where((e) => e.kind == 'link_resume_timeout')
              .toList();
          expect(timeoutEvents, hasLength(1));
          expect(timeoutEvents.single.fields['is_active'], isFalse);

          // Advancing further must not dial node-a in the background.
          fake.run((async) {
            async.elapse(const Duration(seconds: 30));
          });
          await pumpFakeMicrotasks(fake);
          expect(sessionsA, hasLength(1));

          // Switching back to node-a triggers a fresh connect via focus/intent.
          fake.run((_) {
            routeA.value = const TunnelRoute(
              kind: routeKind,
              rtt: rtt,
              link: TunnelLink.up,
            );
            workspace.activate(ctrlA);
          });
          await pumpFakeMicrotasks(fake);

          expect(sessionsA, hasLength(2));
          expect(ctrlA.status, TerminalConnectionStatus.connected);
        } finally {
          workspace.dispose();
          routeA.dispose();
          routeB.dispose();
        }
      },
    );

    test(
      'manual reconnect invokes best-effort resetRelay and still connects when resetRelay throws or times out',
      () async {
        final fake = FakeAsync();
        var mode = 'ok';
        var resetCalls = 0;
        final order = <String>[];

        final repo = FakeTerminalRepository.callback((host, initialTabId, i) {
          order.add('connect:$i');
          return FakeTerminalSession();
        });
        late final TerminalSessionController controller;
        fake.run((_) {
          controller = TerminalSessionController(
            host: buildHost('manual-reset-relay'),
            repository: repo,
            resetRelayTimeout: const Duration(milliseconds: 200),
            resetRelay: () {
              resetCalls += 1;
              order.add('resetRelay:$mode');
              if (mode == 'throw') {
                return Future<void>.error(StateError('ffi reset failed'));
              }
              if (mode == 'hang') {
                return Completer<void>().future;
              }
              return Future<void>.value();
            },
          );
          unawaited(controller.connect());
        });
        try {
          await pumpFakeMicrotasks(fake);
          expect(controller.status, TerminalConnectionStatus.connected);
          expect(resetCalls, 0);

          // 1. Normal manual reconnect invokes resetRelay before connect.
          fake.run((_) => unawaited(controller.reconnect()));
          await pumpFakeMicrotasks(fake);
          expect(resetCalls, 1);
          expect(controller.status, TerminalConnectionStatus.connected);
          expect(order, ['connect:0', 'resetRelay:ok', 'connect:1']);

          // 2. Throwing resetRelay is swallowed and reconnect still succeeds.
          mode = 'throw';
          fake.run((_) => unawaited(controller.reconnect()));
          await pumpFakeMicrotasks(fake);
          expect(resetCalls, 2);
          expect(controller.status, TerminalConnectionStatus.connected);
          expect(order.last, 'connect:2');

          // 3. Hung resetRelay is bounded by resetRelayTimeout and still connects.
          mode = 'hang';
          fake.run((_) => unawaited(controller.reconnect()));
          await pumpFakeMicrotasks(fake);
          expect(resetCalls, 3);
          expect(order.last, 'resetRelay:hang');

          fake.run((async) => async.elapse(const Duration(milliseconds: 250)));
          await pumpFakeMicrotasks(fake);
          expect(controller.status, TerminalConnectionStatus.connected);
          expect(order.last, 'connect:3');
        } finally {
          controller.dispose();
        }
      },
    );
  });

  test(
    'DartSshTerminalRepository.connect bounds a hung client.shell with AppFailure timeout',
    () async {
      final fakeClient = _HungShellSshClient();
      final repo = DartSshTerminalRepository(
        connectClient: (_) async => fakeClient,
      );
      final host = buildHost('hung-shell').copyWith(connectionTimeoutSeconds: 1);

      await expectLater(
        repo.connect(host, columns: 80, rows: 24, initialTabId: 't1'),
        throwsA(isA<AppFailure>()),
      );
      expect(fakeClient.closed, isTrue);
    },
  );
}

class _HungShellSshClient implements SSHClient {
  bool closed = false;

  @override
  Future<SSHSession> shell({
    SSHPtyConfig? pty = const SSHPtyConfig(),
    SSHX11Config? x11,
    Map<String, String>? environment,
  }) => Completer<SSHSession>().future;

  @override
  void close() {
    closed = true;
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}
