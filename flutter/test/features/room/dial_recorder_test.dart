import 'dart:async';
import 'dart:isolate';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/dial_recorder.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_info_page.dart';

import '../../support/test_doubles.dart';

class _FakeNetcheckProbe implements NetcheckProbe {
  final relays = <String>[];

  @override
  Future<NetcheckResult> run(String relay) async {
    relays.add(relay);
    return const NetcheckResult(
      nat: 'cone',
      external: '203.0.113.42:54321',
      relayRtt: Duration(milliseconds: 18),
      relayRegion: 'sjc',
    );
  }
}

class _FakePingProbe implements PingProbe {
  final targets = <String>[];

  @override
  Future<PingResult> run({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) async {
    targets.add(target);
    return PingResult(
      target: target,
      callerNat: 'cone',
      nodeNat: 'symmetric',
      routes: const [
        PingRouteResult(
          route: 'direct-lan',
          status: 'skipped',
          detail: 'different subnet',
        ),
        PingRouteResult(
          route: 'direct-wan',
          status: 'failed',
          detail: 'timeout',
        ),
        PingRouteResult(
          route: 'peer-relay',
          status: 'ok',
          detail: 'via helper-1',
          count: 4,
          minMs: 14,
          avgMs: 16,
          p95Ms: 19,
        ),
        PingRouteResult(
          route: 'relay',
          status: 'ok',
          detail: 'relay',
          count: 4,
          minMs: 41,
          avgMs: 44,
          p95Ms: 52,
        ),
      ],
      verdict: 'fastest: peer-relay (14ms vs relay 41ms)',
    );
  }
}

class _DialSessionRecord {
  _DialSessionRecord({
    required this.target,
    required this.socket,
    required this.routeNotifier,
    required this.receivePort,
  });

  final TunnDialTarget target;
  final TunnDialSocket socket;
  final ValueNotifier<TunnelRoute?> routeNotifier;
  final ReceivePort receivePort;
  bool stopped = false;
  bool closed = false;
}

class _FakeTunnDial implements TunnDial {
  _FakeTunnDial({this.onConnect});

  final void Function(_DialSessionRecord session)? onConnect;
  final sessions = <_DialSessionRecord>[];

  @override
  Future<SSHSocket> connect(
    TunnDialTarget target, {
    required String keyPem,
    required Duration timeout,
  }) async {
    final receivePort = ReceivePort();
    final routeNotifier = ValueNotifier<TunnelRoute?>(null);
    late final _DialSessionRecord record;
    final socket = TunnDialSocket(
      receivePort: receivePort,
      write: (bytes) => bytes.length,
      stop: () => record.stopped = true,
      route: routeNotifier,
      onClose: () => record.closed = true,
    );
    record = _DialSessionRecord(
      target: target,
      socket: socket,
      routeNotifier: routeNotifier,
      receivePort: receivePort,
    );
    sessions.add(record);
    onConnect?.call(record);
    return socket;
  }
}

class _FakeFeedbackService implements FeedbackService {
  final submissions = <FeedbackSubmission>[];
  Object? error;

  @override
  Future<void> submit(FeedbackSubmission submission) async {
    if (error != null) {
      throw error!;
    }
    submissions.add(submission);
  }
}

class _FakeScreenshotSignal implements ScreenshotSignal {
  final _controller = StreamController<void>.broadcast();

  @override
  Stream<void> get onScreenshot => _controller.stream;

  @override
  Future<DeviceFeedbackInfo> getDeviceInfo() async => const DeviceFeedbackInfo(
    platform: 'ios',
    appVersion: '1.5.0',
    buildNumber: '39',
    osVersion: '18.2',
    deviceModel: 'iPhone16,1',
  );

  void dispose() {
    unawaited(_controller.close());
  }
}

Future<RoomController> _readyRoomController({
  List<RoomNode> nodes = const [
    RoomNode(name: 'workstation-a', online: true, platform: 'linux/amd64'),
    RoomNode(name: 'offline-box', online: false, platform: 'linux/amd64'),
    RoomNode(name: 'build-01', online: true, platform: 'darwin/arm64'),
  ],
}) async {
  final repo = InMemoryRoomRepository(paired: true);
  final client = FakeRoomClient(
    info: RoomInfo(room: 'calm-otter-42', self: 'dev', nodes: nodes),
  );
  final controller = RoomController(repo, client);
  await controller.init();
  return controller;
}

void main() {
  group('DialRecorderController', () {
    test(
      'full one-shot recording enables logs & wakelock, probes online nodes, '
      'captures route transitions, closes sockets, and auto-submits feedback',
      () async {
        final roomController = await _readyRoomController();
        addTearDown(roomController.dispose);

        final debugLogStore = DebugLogStore.mock();
        addTearDown(debugLogStore.dispose);

        final netcheckProbe = _FakeNetcheckProbe();
        final pingProbe = _FakePingProbe();
        final feedbackService = _FakeFeedbackService();
        final screenshotSignal = _FakeScreenshotSignal();
        addTearDown(screenshotSignal.dispose);

        final wakelockCalls = <bool>[];
        final tunnDial = _FakeTunnDial(
          onConnect: (session) {
            session.routeNotifier.value = const TunnelRoute(
              kind: TunnelRouteKind.relay,
              rtt: Duration(milliseconds: 44),
              link: TunnelLink.up,
            );
            Timer(const Duration(milliseconds: 20), () {
              if (!session.closed) {
                session.routeNotifier.value = const TunnelRoute(
                  kind: TunnelRouteKind.peerRelay,
                  rtt: Duration(milliseconds: 16),
                  link: TunnelLink.up,
                );
              }
            });
          },
        );

        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: netcheckProbe,
          pingProbe: pingProbe,
          tunnDial: tunnDial,
          debugLogStore: debugLogStore,
          feedbackService: feedbackService,
          screenshotSignal: screenshotSignal,
          setWakelock: (enabled) async => wakelockCalls.add(enabled),
          holdDuration: const Duration(milliseconds: 60),
          clock: () => DateTime(2026, 12, 13, 10),
        );
        addTearDown(recorder.dispose);

        await recorder.start();

        expect(debugLogStore.enabled, isTrue);
        expect(wakelockCalls, const [true, false]);
        expect(netcheckProbe.relays, const ['tunn.sh']);
        expect(pingProbe.targets, const ['workstation-a', 'build-01']);
        expect(
          tunnDial.sessions.map((s) => s.target.target).toList(),
          const ['workstation-a.tunn', 'build-01.tunn'],
        );
        for (final session in tunnDial.sessions) {
          expect(session.closed, isTrue);
          expect(session.stopped, isTrue);
        }

        // Route transitions captured for both online nodes.
        final messages = recorder.events.map((e) => e.message).toList();
        expect(
          messages,
          contains(contains('dial workstation-a: route=relay rtt=44ms')),
        );
        expect(
          messages,
          contains(contains('dial workstation-a: route=peer-relay rtt=16ms')),
        );
        expect(
          messages,
          contains(contains('dial build-01: route=peer-relay rtt=16ms')),
        );

        // Auto-submitted feedback payload.
        expect(recorder.phase, DialRecorderPhase.done);
        expect(recorder.isRecording, isFalse);
        expect(recorder.feedbackSubmitted, isTrue);
        expect(feedbackService.submissions, hasLength(1));

        final submission = feedbackService.submissions.single;
        expect(submission.message, '[dial-probe] 2 node(s), 1 round(s)');
        expect(submission.deviceInfo?.deviceModel, 'iPhone16,1');
        expect(submission.diagnostics, contains('netcheck: nat=cone'));
        expect(submission.diagnostics, contains('route=peer-relay'));
        expect(submission.debugLog, isNotNull);
        expect(submission.debugLog!.fileName, 'debug.log');
        expect(submission.debugLog!.content, isNotEmpty);
      },
    );

    test(
      'stop() mid-hold immediately cancels wait, closes socket, and disables wakelock',
      () async {
        final roomController = await _readyRoomController(
          nodes: const [
            RoomNode(
              name: 'workstation-a',
              online: true,
              platform: 'linux/amd64',
            ),
          ],
        );
        addTearDown(roomController.dispose);

        final debugLogStore = DebugLogStore.mock(enabled: true);
        addTearDown(debugLogStore.dispose);

        final wakelockCalls = <bool>[];
        final connected = Completer<_DialSessionRecord>();
        final tunnDial = _FakeTunnDial(
          onConnect: (session) {
            session.routeNotifier.value = const TunnelRoute(
              kind: TunnelRouteKind.relay,
              rtt: Duration(milliseconds: 50),
              link: TunnelLink.up,
            );
            if (!connected.isCompleted) {
              connected.complete(session);
            }
          },
        );

        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: _FakeNetcheckProbe(),
          pingProbe: _FakePingProbe(),
          tunnDial: tunnDial,
          debugLogStore: debugLogStore,
          autoShareFeedback: false,
          setWakelock: (enabled) async => wakelockCalls.add(enabled),
          holdDuration: const Duration(seconds: 90),
        );
        addTearDown(recorder.dispose);

        final runFuture = recorder.start();
        final session = await connected.future;

        expect(recorder.isRecording, isTrue);
        expect(recorder.phase, DialRecorderPhase.holding);
        expect(recorder.activeNode, 'workstation-a');

        final sw = Stopwatch()..start();
        recorder.stop();
        await runFuture;
        sw.stop();

        expect(sw.elapsed, lessThan(const Duration(seconds: 2)));
        expect(session.closed, isTrue);
        expect(session.stopped, isTrue);
        expect(wakelockCalls, const [true, false]);
        expect(recorder.isRecording, isFalse);
        expect(recorder.phase, DialRecorderPhase.done);
      },
    );

    test('loop mode runs multiple rounds until stop() is called', () async {
      final roomController = await _readyRoomController(
        nodes: const [
          RoomNode(
            name: 'workstation-a',
            online: true,
            platform: 'linux/amd64',
          ),
        ],
      );
      addTearDown(roomController.dispose);

      final debugLogStore = DebugLogStore.mock(enabled: true);
      addTearDown(debugLogStore.dispose);

      final pingProbe = _FakePingProbe();
      final tunnDial = _FakeTunnDial();
      final recorder = DialRecorderController(
        roomController: roomController,
        netcheckProbe: _FakeNetcheckProbe(),
        pingProbe: pingProbe,
        tunnDial: tunnDial,
        debugLogStore: debugLogStore,
        autoShareFeedback: false,
        loop: true,
        setWakelock: (_) async {},
        holdDuration: const Duration(milliseconds: 15),
      );
      addTearDown(recorder.dispose);

      late final VoidCallback listener;
      listener = () {
        if (recorder.round >= 2 &&
            recorder.phase == DialRecorderPhase.holding) {
          recorder.stop();
        }
      };
      recorder.addListener(listener);
      addTearDown(() => recorder.removeListener(listener));

      await recorder.start();

      expect(recorder.round, greaterThanOrEqualTo(2));
      expect(pingProbe.targets.length, greaterThanOrEqualTo(2));
      expect(tunnDial.sessions.length, greaterThanOrEqualTo(2));
      expect(recorder.isRecording, isFalse);
    });
  });

  group('RoomInfoPage & DialRecorderPage widgets', () {
    testWidgets(
      'RoomInfoPage shows Dial recorder row and navigates to DialRecorderPage',
      (tester) async {
        final roomController = await _readyRoomController();
        addTearDown(roomController.dispose);
        final debugLogStore = DebugLogStore.mock();
        addTearDown(debugLogStore.dispose);

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
            home: RoomInfoPage(
              roomController: roomController,
              palette: AppPalette.tunn,
              netcheckProbe: _FakeNetcheckProbe(),
              pingProbe: _FakePingProbe(),
              debugLogStore: debugLogStore,
              feedbackService: _FakeFeedbackService(),
            ),
          ),
        );
        await tester.pumpAndSettle();

        final rowFinder = find.byKey(const ValueKey('room-info-dial-recorder'));
        await tester.scrollUntilVisible(rowFinder, 200);
        expect(rowFinder, findsOneWidget);
        expect(find.text('Dial recorder'), findsOneWidget);
        expect(
          find.text('Auto-probe online nodes & share logs'),
          findsOneWidget,
        );

        await tester.tap(rowFinder);
        await tester.pumpAndSettle();

        expect(find.byType(DialRecorderPage), findsOneWidget);
        expect(
          find.byKey(const ValueKey('dial-recorder-status-card')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'DialRecorderPage renders idle, recording, and submitted states cleanly',
      (tester) async {
        final roomController = await _readyRoomController(
          nodes: const [
            RoomNode(
              name: 'workstation-a',
              online: true,
              platform: 'linux/amd64',
            ),
          ],
        );
        addTearDown(roomController.dispose);

        final debugLogStore = DebugLogStore.mock(enabled: true);
        addTearDown(debugLogStore.dispose);

        final feedbackService = _FakeFeedbackService();
        final connected = Completer<_DialSessionRecord>();
        final tunnDial = _FakeTunnDial(
          onConnect: (session) {
            session.routeNotifier.value = const TunnelRoute(
              kind: TunnelRouteKind.peerRelay,
              rtt: Duration(milliseconds: 194),
              link: TunnelLink.up,
            );
            if (!connected.isCompleted) {
              connected.complete(session);
            }
          },
        );

        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: _FakeNetcheckProbe(),
          pingProbe: _FakePingProbe(),
          tunnDial: tunnDial,
          debugLogStore: debugLogStore,
          feedbackService: feedbackService,
          setWakelock: (_) async {},
        );
        addTearDown(recorder.dispose);

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
            home: DialRecorderPage(
              palette: AppPalette.tunn,
              controller: recorder,
            ),
          ),
        );
        await tester.pumpAndSettle();

        // Idle state.
        expect(find.text('Idle'), findsOneWidget);
        expect(find.text('Start recording'), findsOneWidget);
        expect(
          find.text(
            'Start a recording to probe all online nodes and capture tunnel logs.',
          ),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('dial-recorder-share-button')),
          findsNothing,
        );

        // Start recording and inspect live holding state.
        await tester.tap(
          find.byKey(const ValueKey('dial-recorder-toggle-button')),
        );
        await tester.pump();
        await connected.future;
        await tester.pump();

        expect(find.text('Recording · Round 1'), findsOneWidget);
        expect(
          find.text('Holding dial session on workstation-a'),
          findsOneWidget,
        );
        expect(find.text('peer-relay · 194ms'), findsOneWidget);
        expect(find.text('45s left'), findsOneWidget);
        expect(
          find.text('Screen stays awake while recording'),
          findsOneWidget,
        );
        expect(find.text('Stop recording'), findsOneWidget);

        // Stop recording -> auto-submits via Feedback -> Submitted state.
        await tester.tap(
          find.byKey(const ValueKey('dial-recorder-toggle-button')),
        );
        await tester.pumpAndSettle();

        expect(find.text('Submitted'), findsOneWidget);
        expect(
          find.text('Diagnostics and debug log uploaded via Feedback.'),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('dial-recorder-share-button')),
          findsOneWidget,
        );
        expect(feedbackService.submissions, hasLength(1));
      },
    );
  });
}
