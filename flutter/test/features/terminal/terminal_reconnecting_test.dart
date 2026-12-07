import 'dart:async';
import 'dart:ffi';
import 'dart:isolate';

import 'package:conduit/app/app_resume_coordinator.dart';
import 'package:conduit/core/ssh/native_tunn_dial.dart';
import 'package:conduit/core/ssh/tunn_dial.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/domain/terminal_event.dart';
import 'package:conduit/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_reconnecting_notice.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';
import 'tunn_dial_test.dart';

/// The embedded dial bridge detaches its transport on a drop but holds the
/// session in the resume engine, so the terminal must show a non-destructive
/// "reconnecting" state: never the fresh-shell overlay, and never a teardown
/// (the engine alone can recover the link).
void main() {
  const routeKind = TunnelRouteKind.peerRelay;
  const rtt = Duration(milliseconds: 7);

  testWidgets('a detached resume link shows reconnecting without dropping the '
      'session', (tester) async {
    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();

    final route = ValueNotifier<TunnelRoute?>(
      const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.up),
    );
    addTearDown(route.dispose);
    final session = TrackableTerminalSession(tunnelRoute: route);
    final repository = CountingTerminalRepository((_) => session);
    final workspace = TerminalWorkspaceController(repository);
    addTearDown(workspace.dispose);
    workspace.open(buildHost('reconnecting'));

    await tester.pumpWidget(
      MaterialApp(
        home: TerminalPage(
          workspace: workspace,
          themeController: themeController,
          sftpRepository: NoNetworkSftpRepository(),
        ),
      ),
    );
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 300));

    expect(repository.connectCount, 1);
    expect(find.byType(TerminalReconnectingNotice), findsNothing);
    expect(find.byType(TerminalDisconnectedOverlay), findsNothing);

    // The transport drops. Same route, same RTT — only the link flips, which is
    // why the link has to be part of the value's identity. Advance past the
    // 1.5s grace delay so the reconnecting notice surfaces.
    route.value = const TunnelRoute(
      kind: routeKind,
      rtt: rtt,
      link: TunnelLink.down,
    );
    await tester.pump(const Duration(milliseconds: 1600));

    expect(find.byType(TerminalReconnectingNotice), findsOneWidget);
    expect(find.text('Reconnecting…'), findsOneWidget);
    // The shell is intact, so the fresh-shell overlay must NOT take over.
    expect(find.byType(TerminalDisconnectedOverlay), findsNothing);
    expect(find.text('Connection lost'), findsNothing);
    // Nothing was torn down or redialed: the resume engine owns the recovery.
    expect(repository.connectCount, 1);
    expect(session.closeCount, 0);
    expect(session.sent, isEmpty);

    // The link returns: the notice clears with no session churn at all.
    route.value = const TunnelRoute(
      kind: routeKind,
      rtt: rtt,
      link: TunnelLink.up,
    );
    await tester.pump();

    expect(find.byType(TerminalReconnectingNotice), findsNothing);
    expect(repository.connectCount, 1);
    expect(session.closeCount, 0);
  });

  test(
    'R1: TerminalSessionController + AppResumeCoordinator with TunnDialSocket stays alive across paused -> inactive -> resumed + link down -> up and never enters TerminalOverlayDisconnected',
    () async {
      late ReceivePort port;
      final backend = FakeTunnDialBackend('{"id":"d-resume-1"}');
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
      final session = TrackableTerminalSession(tunnelRoute: socket.route);
      unawaited(
        socket.done.then((_) {
          session.alive = false;
        }),
      );

      final terminalRepo = CountingTerminalRepository((_) => session);
      final workspace = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspace.dispose);

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(),
      );
      addTearDown(roomController.dispose);

      var relayResets = 0;
      final coordinator = AppResumeCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        dialLibrary: backend,
        resetRelay: () async {
          relayResets += 1;
        },
        initialState: AppLifecycleState.resumed,
      );
      addTearDown(coordinator.dispose);

      final sessionCtrl = workspace.open(buildHost('gpu'));
      await sessionCtrl.connect();

      final observedOverlays = <TerminalOverlayState>[];
      sessionCtrl.addListener(() {
        observedOverlays.add(resolveTerminalOverlayState(sessionCtrl));
      });

      // Push initial ready + link up over the ReceivePort.
      port.sendPort.send(
        '{"event":"status","state":"ready","route":"direct","rtt_ms":8,"link":"up"}',
      );
      await Future<void>.delayed(const Duration(milliseconds: 20));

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
      await Future<void>.delayed(const Duration(milliseconds: 20));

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
      await Future<void>.delayed(const Duration(milliseconds: 30));

      expect(relayResets, 1);
      expect(backend.probes, ['']);
      // Session stayed alive across background/foreground: no full SSH redial.
      expect(session.isAlive, isTrue);
      expect(terminalRepo.connectCount, 1);
      expect(session.closeCount, 0);

      // Go resume engine reattaches and pushes `link: up`.
      port.sendPort.send(
        '{"event":"status","state":"ready","route":"direct","rtt_ms":8,"link":"up"}',
      );
      await Future<void>.delayed(const Duration(milliseconds: 20));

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
    'R5: transient link down (< 1.5s) does not flash TerminalReconnectingNotice, while >= 1.5s shows it and clears immediately on link up',
    (tester) async {
      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final events = <TerminalEvent>[];
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.up),
      );
      addTearDown(route.dispose);
      final session = TrackableTerminalSession(tunnelRoute: route);
      final repository = CountingTerminalRepository((_) => session);
      final workspace = TerminalWorkspaceController(
        repository,
        eventSink: events.add,
      );
      addTearDown(workspace.dispose);
      final controller = workspace.open(buildHost('debounce'));

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));
      events.clear();

      expect(controller.linkReconnecting, isFalse);
      expect(find.byType(TerminalReconnectingNotice), findsNothing);

      // Transient drop: down for 1400ms (< 1500ms) -> raw telemetry emits
      // immediately, but linkReconnecting stays false and
      // TerminalReconnectingNotice never flashes.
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
      expect(find.byType(TerminalReconnectingNotice), findsNothing);

      await tester.pump(const Duration(milliseconds: 1400));
      expect(controller.linkReconnecting, isFalse);
      expect(find.byType(TerminalReconnectingNotice), findsNothing);

      // Reattached before grace elapsed.
      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.up,
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(controller.linkReconnecting, isFalse);
      expect(find.byType(TerminalReconnectingNotice), findsNothing);

      // Sustained drop (>= 1500ms): shows notice after 1.5s and clears
      // immediately (0ms) on link up.
      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.down,
      );
      await tester.pump(const Duration(milliseconds: 1400));
      expect(controller.linkReconnecting, isFalse);
      expect(find.byType(TerminalReconnectingNotice), findsNothing);

      await tester.pump(const Duration(milliseconds: 200));
      expect(controller.linkReconnecting, isTrue);
      expect(find.byType(TerminalReconnectingNotice), findsOneWidget);

      route.value = const TunnelRoute(
        kind: routeKind,
        rtt: rtt,
        link: TunnelLink.up,
      );
      await tester.pump();
      expect(controller.linkReconnecting, isFalse);
      expect(find.byType(TerminalReconnectingNotice), findsNothing);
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
        repository: CountingTerminalRepository(
          (_) => TrackableTerminalSession(tunnelRoute: route),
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
        repository: CountingTerminalRepository(
          (_) => TrackableTerminalSession(tunnelRoute: route),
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
        repository: CountingTerminalRepository(
          (_) => TrackableTerminalSession(tunnelRoute: route),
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
}
