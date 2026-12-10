import 'dart:async';
import 'dart:ffi';
import 'dart:isolate';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/data/dart_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_recovery_sheet.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';
import 'tunn_dial_test.dart';

/// The embedded dial bridge detaches its transport on a drop but holds the
/// session in the resume engine, so the terminal must show a non-destructive
/// "reconnecting" state: never the fresh-shell overlay, and never a teardown
/// (the engine alone can recover the link).
void main() {
  const routeKind = TunnelRouteKind.peerRelay;
  const rtt = Duration(milliseconds: 7);

  setUpAll(() {
    WakelockPlusPlatformInterface.instance = _NoopWakelock();
  });

  testWidgets('a detached resume link shows Resuming header chip with no '
      'floating banner and without dropping the session', (tester) async {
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
    final controller = workspace.open(buildHost('reconnecting'));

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
    'R5: transient link down (< 1.5s) keeps linkReconnecting false, while >= 1.5s flips it without a floating banner and clears immediately on link up',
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

  testWidgets(
    'tapping Resuming header chip opens unified recovery sheet with live diagnostics, Copy, and Reconnect',
    (tester) async {
      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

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

      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(
          kind: TunnelRouteKind.directWan,
          rtt: rtt,
          link: TunnelLink.down,
          reconnect: TunnelReconnectInfo(
            phase: 'backoff',
            attempt: 3,
            lastError: 'dial udp: timeout',
          ),
        ),
      );
      addTearDown(route.dispose);
      final sessions = <TrackableTerminalSession>[];
      final repository = CountingTerminalRepository((_) {
        final s = TrackableTerminalSession(tunnelRoute: route);
        sessions.add(s);
        return s;
      });
      final workspace = TerminalWorkspaceController(repository);
      addTearDown(workspace.dispose);
      workspace.open(buildHost('diag-node'));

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
      await tester.pump(const Duration(milliseconds: 1600));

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
      await tester.runAsync(
        () => Future<void>.delayed(const Duration(milliseconds: 50)),
      );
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
      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(
          kind: TunnelRouteKind.direct,
          rtt: rtt,
          link: TunnelLink.down,
        ),
      );
      addTearDown(route.dispose);
      final session = TrackableTerminalSession(tunnelRoute: route);
      final repository = CountingTerminalRepository((_) => session);
      final workspace = TerminalWorkspaceController(repository);
      addTearDown(workspace.dispose);
      workspace.open(buildHost('auto-dismiss-link'));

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
      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(
          kind: TunnelRouteKind.direct,
          rtt: rtt,
          link: TunnelLink.down,
        ),
      );
      addTearDown(route.dispose);
      final session = TrackableTerminalSession(tunnelRoute: route);
      final repository = CountingTerminalRepository((_) => session);
      final workspace = TerminalWorkspaceController(repository);
      addTearDown(workspace.dispose);
      workspace.open(buildHost('no-double-pop'));

      final navKey = GlobalKey<NavigatorState>();
      await tester.pumpWidget(
        MaterialApp(
          navigatorKey: navKey,
          home: const Scaffold(body: Text('RoomRoot')),
        ),
      );
      unawaited(
        navKey.currentState!.push<void>(
          MaterialPageRoute<void>(
            builder: (_) => TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));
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

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}
