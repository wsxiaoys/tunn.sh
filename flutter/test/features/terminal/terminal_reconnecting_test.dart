import 'dart:async';
import 'dart:ffi';
import 'dart:isolate';

import 'package:conduit/app/app_resume_coordinator.dart';
import 'package:conduit/core/ssh/native_tunn_dial.dart';
import 'package:conduit/core/ssh/tunn_dial.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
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
    // why the link has to be part of the value's identity.
    route.value = const TunnelRoute(
      kind: routeKind,
      rtt: rtt,
      link: TunnelLink.down,
    );
    await tester.pump();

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
      expect(sessionCtrl.linkReconnecting, isTrue);
      expect(
        resolveTerminalOverlayState(sessionCtrl),
        isA<TerminalOverlayReconnectingBanner>(),
      );

      coordinator.handleLifecycleState(AppLifecycleState.inactive);
      coordinator.handleLifecycleState(AppLifecycleState.resumed);
      await Future<void>.delayed(const Duration(milliseconds: 30));

      expect(relayResets, 1);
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
}
