import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/dial_recorder_feedback.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/room/domain/dial_probe.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/dial_recorder.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_controller.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/core_doubles.dart';
import '../../support/feedback_doubles.dart';
import '../../support/room_doubles.dart';
import 'room_widget_test_support.dart';


class _FakeDialProbeSession implements DialProbeSession {
  _FakeDialProbeSession(this.target);

  final String target;
  final ValueNotifier<TunnelRoute?> routeNotifier = ValueNotifier<TunnelRoute?>(null);
  final Completer<void> _done = Completer<void>();
  bool closed = false;
  bool stopped = false;
  String? _closeError;

  @override
  ValueListenable<TunnelRoute?> get route => routeNotifier;

  @override
  Future<void> get done => _done.future;

  @override
  String? get closeError => _closeError;

  @override
  Future<void> close() async {
    if (closed) return;
    closed = true;
    stopped = true;
    if (!_done.isCompleted) _done.complete();
    routeNotifier.dispose();
  }
}

class _FakeDialProbe implements DialProbe {
  _FakeDialProbe({this.onSessionConnect});

  final void Function(_FakeDialProbeSession session)? onSessionConnect;
  final List<_FakeDialProbeSession> sessions = <_FakeDialProbeSession>[];

  @override
  Future<DialProbeSession> connect({
    required String relayHost,
    required int relayPort,
    required String targetNode,
    required String keyPem,
    String relayHostKey = '',
    Duration timeout = const Duration(seconds: 15),
  }) async {
    final target = targetNode.endsWith('.tunn') ? targetNode : '$targetNode.tunn';
    final session = _FakeDialProbeSession(target);
    sessions.add(session);
    onSessionConnect?.call(session);
    return session;
  }
}

const _singleOnlineNode = [
  RoomNode(name: 'workstation-a', status: NodeStatus.online, platform: 'linux/amd64'),
];

FakePingProbe _defaultPingProbe() => FakePingProbe(
  onRun: (target) => PingResult(
    target: target,
    callerNat: 'cone',
    nodeNat: 'symmetric',
    routes: const [
      PingRouteResult(route: 'direct-lan', status: 'skipped', detail: 'diff'),
      PingRouteResult(route: 'direct-wan', status: 'failed', detail: 'timeout'),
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
  ),
);

DialRecorderFeedbackSubmitter _feedbackSubmitter(
  FeedbackService feedbackService, {
  ScreenshotSignal? screenshotSignal,
}) => (payload) => submitDialRecorderFeedback(
  payload: payload,
  feedbackService: feedbackService,
  screenshotSignal: screenshotSignal,
);

DebugLogFile _logFile(String name, List<String> lines) => DebugLogFile(
  name: name,
  updatedAt: DateTime(2026, 12, 13, 10),
  sizeBytes: utf8.encode(lines.join('\n')).length,
  lines: lines,
);

({Directory dir, DebugLogStore store}) _createPersistentLogStore({
  bool enabled = false,
}) {
  final dir = Directory.systemTemp.createTempSync('dial_recorder_log_test_');
  addTearDown(() {
    if (dir.existsSync()) dir.deleteSync(recursive: true);
  });
  final store = DebugLogStore.persistent(
    kvStore: MemoryKvStore(),
    logDir: dir.path,
  );
  if (enabled) store.setEnabled(true);
  addTearDown(store.dispose);
  return (dir: dir, store: store);
}

Future<
  ({
    DialRecorderController recorder,
    RoomController roomController,
    DebugLogStore debugLogStore,
    FakeNetcheckProbe netcheckProbe,
    FakePingProbe pingProbe,
    _FakeDialProbe tunnDial,
    FakeFeedbackService feedbackService,
    List<bool> wakelockCalls,
  })
>
_createRecorder({
  List<RoomNode> nodes = _singleOnlineNode,
  RoomController? roomController,
  DebugLogStore? debugLogStore,
  void Function(_FakeDialProbeSession session)? onConnect,
  bool autoShareFeedback = true,
  bool withFeedbackSubmitter = false,
  ScreenshotSignal? screenshotSignal,
  bool loop = false,
  Duration holdDuration = const Duration(seconds: 45),
  DateTime Function()? clock,
  bool disposeOnTearDown = true,
}) async {
  final room =
      roomController ??
      await createReadyRoomController(room: 'calm-otter-42', nodes: nodes);
  final store = debugLogStore ?? DebugLogStore.mock(enabled: true);
  if (debugLogStore == null) addTearDown(store.dispose);
  final netcheckProbe = FakeNetcheckProbe();
  final pingProbe = _defaultPingProbe();
  final tunnDial = _FakeDialProbe(onSessionConnect: onConnect);
  final feedbackService = FakeFeedbackService();
  final wakelockCalls = <bool>[];
  final recorder = DialRecorderController(
    roomController: room,
    netcheckProbe: netcheckProbe,
    pingProbe: pingProbe,
    dialProbe: tunnDial,
    debugLogStore: store,
    onSubmitFeedback: withFeedbackSubmitter
        ? _feedbackSubmitter(feedbackService, screenshotSignal: screenshotSignal)
        : null,
    autoShareFeedback: autoShareFeedback,
    loop: loop,
    setWakelock: (enabled) async => wakelockCalls.add(enabled),
    holdDuration: holdDuration,
    clock: clock,
  );
  if (disposeOnTearDown) addTearDown(recorder.dispose);
  return (
    recorder: recorder,
    roomController: room,
    debugLogStore: store,
    netcheckProbe: netcheckProbe,
    pingProbe: pingProbe,
    tunnDial: tunnDial,
    feedbackService: feedbackService,
    wakelockCalls: wakelockCalls,
  );
}

Future<({List<String> messages, List<String> routeLines})>
_recordRouteTransitions({
  required TunnelRoute initial,
  required List<TunnelRoute> transitions,
  void Function(DialRecorderController recorder)? afterTransitions,
}) async {
  _FakeDialProbeSession? activeSession;
  final env = await _createRecorder(
    autoShareFeedback: false,
    holdDuration: const Duration(seconds: 30),
    onConnect: (session) {
      activeSession = session;
      session.routeNotifier.value = initial;
    },
  );
  final recorder = env.recorder;
  final initialRecorded = Completer<void>();
  void onChanged() {
    if (recorder.activeRoute != null && !initialRecorded.isCompleted) {
      initialRecorded.complete();
    }
  }

  recorder.addListener(onChanged);
  addTearDown(() => recorder.removeListener(onChanged));

  final runFuture = recorder.start();
  await initialRecorded.future;
  for (final route in transitions) {
    activeSession!.routeNotifier.value = route;
  }
  afterTransitions?.call(recorder);
  recorder.stop();
  await runFuture;

  final messages = recorder.events.map((e) => e.message).toList();
  final routeLines = recorder.events
      .where(
        (e) =>
            e.node == 'workstation-a' &&
            e.message.startsWith('dial workstation-a: route='),
      )
      .map((e) => e.message)
      .toList();
  return (messages: messages, routeLines: routeLines);
}

void main() {
  group('sliceRecordedDebugLog', () {
    test('handles append, unchanged, single/double/full rotation, clear, and empty pre-existing rotated files', () {
      // Unchanged & simple append.
      final snap = [_logFile('debug.log', ['old-1', 'old-2']), _logFile('debug.1.log', ['older-1'])];
      expect(sliceRecordedDebugLog(snap, snap), isNull);
      expect(
        sliceRecordedDebugLog(snap, [
          _logFile('debug.log', ['old-1', 'old-2', 'new-1', 'new-2']),
          _logFile('debug.1.log', ['older-1']),
        ]),
        'new-1\nnew-2',
      );

      // Single rotation.
      expect(
        sliceRecordedDebugLog(
          [_logFile('debug.log', ['old-1', 'old-2']), _logFile('debug.1.log', ['anc'])],
          [
            _logFile('debug.log', ['new-2', 'new-3']),
            _logFile('debug.1.log', ['old-1', 'old-2', 'new-1']),
            _logFile('debug.2.log', ['anc']),
          ],
        ),
        'new-1\nnew-2\nnew-3',
      );

      // Double rotation & full rollover (>=3).
      expect(
        sliceRecordedDebugLog(
          [_logFile('debug.log', ['old-1', 'old-2'])],
          [
            _logFile('debug.log', ['new-4']),
            _logFile('debug.1.log', ['new-2', 'new-3']),
            _logFile('debug.2.log', ['old-1', 'old-2', 'new-1']),
          ],
        ),
        'new-1\nnew-2\nnew-3\nnew-4',
      );
      expect(
        sliceRecordedDebugLog(
          [_logFile('debug.log', ['old-1', 'old-2'])],
          [
            _logFile('debug.log', ['new-5']),
            _logFile('debug.1.log', ['new-3', 'new-4']),
            _logFile('debug.2.log', ['new-1', 'new-2']),
          ],
        ),
        'new-1\nnew-2\nnew-3\nnew-4\nnew-5',
      );

      // Cleared mid-recording & empty before.
      expect(
        sliceRecordedDebugLog(
          [_logFile('debug.log', ['old-1'])],
          [_logFile('debug.log', ['post-clear'])],
        ),
        'post-clear',
      );
      expect(sliceRecordedDebugLog([_logFile('debug.log', ['old'])], const []), isNull);
      expect(
        sliceRecordedDebugLog(const [], [
          _logFile('debug.log', ['new-3']),
          _logFile('debug.1.log', ['new-1', 'new-2']),
        ]),
        'new-1\nnew-2\nnew-3',
      );

      // Excludes pre-existing debug.1.log / debug.2.log when debug.log is empty/missing.
      final emptyBefore = [
        _logFile('debug.log', const []),
        _logFile('debug.1.log', ['old-rot']),
      ];
      expect(sliceRecordedDebugLog(emptyBefore, emptyBefore), isNull);
      expect(
        sliceRecordedDebugLog(emptyBefore, [
          _logFile('debug.log', ['new-2']),
          _logFile('debug.1.log', ['new-1']),
          _logFile('debug.2.log', ['old-rot']),
        ]),
        'new-1\nnew-2',
      );
      final d2Only = [_logFile('debug.2.log', ['anc'])];
      expect(sliceRecordedDebugLog(d2Only, d2Only), isNull);
      expect(
        sliceRecordedDebugLog(d2Only, [_logFile('debug.log', ['n1']), _logFile('debug.2.log', ['anc'])]),
        'n1',
      );
    });
  });

  group('DialRecorderController', () {
    test(
      'one-shot recording enables logs/wakelock, probes online nodes, captures route upgrade, closes sockets, and auto-submits feedback',
      () async {
        final logEnv = _createPersistentLogStore();
        final debugLogFile = File('${logEnv.dir.path}/debug.log')
          ..writeAsStringSync('10:00:00.000 INF historical-pre-recording-line\n');
        final screenshotSignal = FakeScreenshotSignal();
        addTearDown(screenshotSignal.dispose);

        final pendingUpgrade = <_FakeDialProbeSession>[];
        final env = await _createRecorder(
          nodes: const [
            RoomNode(name: 'workstation-a', status: NodeStatus.online, platform: 'linux/amd64'),
            RoomNode(name: 'offline-box', status: NodeStatus.offline, platform: 'linux/amd64'),
            RoomNode(name: 'build-01', status: NodeStatus.online, platform: 'darwin/arm64'),
          ],
          debugLogStore: logEnv.store,
          withFeedbackSubmitter: true,
          screenshotSignal: screenshotSignal,
          holdDuration: const Duration(milliseconds: 60),
          clock: () => DateTime(2026, 12, 13, 10),
          onConnect: (session) {
            debugLogFile.writeAsStringSync(
              '10:01:00.000 INF dial target=${session.target}\n',
              mode: FileMode.append,
            );
            session.routeNotifier.value = const TunnelRoute(
              kind: TunnelRouteKind.relay,
              rtt: Duration(milliseconds: 44),
              link: TunnelLink.up,
            );
            pendingUpgrade.add(session);
          },
        );
        final recorder = env.recorder;
        void upgradeOnRelay() {
          if (pendingUpgrade.isEmpty ||
              recorder.activeRoute?.kind != TunnelRouteKind.relay) {
            return;
          }
          final session = pendingUpgrade.removeAt(0);
          if (!session.closed) {
            scheduleMicrotask(() {
              if (!session.closed) {
                session.routeNotifier.value = const TunnelRoute(
                  kind: TunnelRouteKind.peerRelay,
                  rtt: Duration(milliseconds: 16),
                  link: TunnelLink.up,
                );
              }
            });
          }
        }

        recorder.addListener(upgradeOnRelay);
        addTearDown(() => recorder.removeListener(upgradeOnRelay));

        await recorder.start();

        expect(env.debugLogStore.enabled, isTrue);
        expect(env.wakelockCalls, const [true, false]);
        expect(env.pingProbe.targets, const ['workstation-a', 'build-01']);
        expect(env.tunnDial.sessions.every((s) => s.closed && s.stopped), isTrue);

        final messages = recorder.events.map((e) => e.message).toList();
        expect(messages, contains(contains('dial workstation-a: route=peer-relay rtt=16ms')));
        expect(messages, contains(contains('dial build-01: route=peer-relay rtt=16ms')));

        final sub = env.feedbackService.submissions.single;
        expect(sub.message, '[dial-probe] 2 node(s), 1 round(s)');
        expect(sub.deviceInfo?.deviceModel, 'iPhone16,1');
        expect(sub.debugLog!.content, isNot(contains('historical-pre-recording-line')));
        expect(sub.debugLog!.content, contains('dial target='));
      },
    );

    test('stop() mid-hold, dispose() mid-hold, and loop mode behave cleanly', () async {
      // 1. stop() mid-hold cancels quickly and closes socket.
      final connected1 = Completer<_FakeDialProbeSession>();
      final env1 = await _createRecorder(
        autoShareFeedback: false,
        holdDuration: const Duration(seconds: 90),
        onConnect: (s) {
          if (!connected1.isCompleted) connected1.complete(s);
        },
      );
      final run1 = env1.recorder.start();
      final s1 = await connected1.future;
      expect(env1.recorder.phase, DialRecorderPhase.holding);
      env1.recorder.stop();
      await run1;
      expect(s1.closed && s1.stopped, isTrue);
      expect(env1.wakelockCalls, const [true, false]);

      // 2. dispose() mid-hold closes socket without throwing.
      final connected2 = Completer<_FakeDialProbeSession>();
      final env2 = await _createRecorder(
        withFeedbackSubmitter: true,
        holdDuration: const Duration(seconds: 90),
        disposeOnTearDown: false,
        onConnect: (s) {
          if (!connected2.isCompleted) connected2.complete(s);
        },
      );
      final run2 = env2.recorder.start();
      final s2 = await connected2.future;
      env2.recorder.dispose();
      await expectLater(run2, completes);
      expect(s2.closed && s2.stopped, isTrue);

      // 3. loop mode runs >=2 rounds until stop().
      final env3 = await _createRecorder(
        autoShareFeedback: false,
        loop: true,
        holdDuration: const Duration(milliseconds: 15),
      );
      void stopOnRound2() {
        if (env3.recorder.round >= 2 &&
            env3.recorder.phase == DialRecorderPhase.holding) {
          env3.recorder.stop();
        }
      }

      env3.recorder.addListener(stopOnRound2);
      addTearDown(() => env3.recorder.removeListener(stopOnRound2));
      await env3.recorder.start();
      expect(env3.recorder.round, greaterThanOrEqualTo(2));
    });

    test('no online nodes and missing room identity reset isRecording without submitting feedback', () async {
      final emptyEnv = await _createRecorder(
        nodes: const [RoomNode(name: 'offline-box', status: NodeStatus.offline)],
        withFeedbackSubmitter: true,
      );
      await emptyEnv.recorder.start();
      expect(emptyEnv.recorder.phase, DialRecorderPhase.done);
      expect(emptyEnv.feedbackService.submissions, isEmpty);

      final uninitRoom = RoomController(InMemoryRoomRepository(), FakeRoomClient());
      addTearDown(uninitRoom.dispose);
      final noIdEnv = await _createRecorder(
        roomController: uninitRoom,
        withFeedbackSubmitter: true,
      );
      await noIdEnv.recorder.start();
      expect(noIdEnv.recorder.phase, DialRecorderPhase.failed);
      expect(noIdEnv.recorder.statusError, isNotNull);
      expect(noIdEnv.feedbackService.submissions, isEmpty);
    });

    test(
      'UTF-8 tail truncation stays within maxFeedbackDebugLogBytes, empty slice omits log, and manual/listener shareFeedback slices cleanly',
      () async {
        // 1. Multi-byte UTF-8 truncation with no leading replacement char.
        const repeatCount = (maxFeedbackDebugLogBytes ~/ 2) + 50;
        final oversized = 'a${'é' * repeatCount}';
        final logEnv1 = _createPersistentLogStore(enabled: true);
        final f1 = File('${logEnv1.dir.path}/debug.log')
          ..writeAsStringSync('pre-existing-line\n');
        final env1 = await _createRecorder(
          debugLogStore: logEnv1.store,
          withFeedbackSubmitter: true,
          holdDuration: const Duration(milliseconds: 10),
          onConnect: (_) => f1.writeAsStringSync('$oversized\n', mode: FileMode.append),
        );
        await env1.recorder.start();
        final att1 = env1.feedbackService.submissions.single.debugLog!;
        expect(utf8.encode(att1.content).length, lessThanOrEqualTo(maxFeedbackDebugLogBytes));
        expect(att1.content.contains('\uFFFD'), isFalse);

        // 2. Unchanged log omits attachment.
        final logEnv2 = _createPersistentLogStore(enabled: true);
        File('${logEnv2.dir.path}/debug.log').writeAsStringSync('stale\n');
        final env2 = await _createRecorder(
          debugLogStore: logEnv2.store,
          withFeedbackSubmitter: true,
          holdDuration: const Duration(milliseconds: 10),
        );
        await env2.recorder.start();
        expect(env2.feedbackService.submissions.single.debugLog, isNull);

        // 3. Manual & listener-invoked shareFeedback exclude post-recording lines.
        final logEnv3 = _createPersistentLogStore(enabled: true);
        final f3 = File('${logEnv3.dir.path}/debug.log')
          ..writeAsStringSync('before\n');
        final env3 = await _createRecorder(
          debugLogStore: logEnv3.store,
          withFeedbackSubmitter: true,
          autoShareFeedback: false,
          holdDuration: const Duration(milliseconds: 10),
          onConnect: (_) => f3.writeAsStringSync('during\n', mode: FileMode.append),
        );
        var sawRecording = false;
        Future<void>? listenerShare;
        void onChanged() {
          if (env3.recorder.isRecording) {
            sawRecording = true;
          } else if (sawRecording && listenerShare == null) {
            listenerShare = env3.recorder.shareFeedback();
          }
        }

        env3.recorder.addListener(onChanged);
        addTearDown(() => env3.recorder.removeListener(onChanged));
        await env3.recorder.start();
        await listenerShare;

        f3.writeAsStringSync('after\n', mode: FileMode.append);
        await logEnv3.store.refresh();
        await env3.recorder.shareFeedback();
        expect(env3.feedbackService.submissions, hasLength(2));
        for (final sub in env3.feedbackService.submissions) {
          expect(sub.debugLog!.content, 'during');
        }
      },
    );

    test('route transitions suppress unknown->up duplicate, log kind change, and avoid duplicate link-down lines', () async {
      final linkUp = await _recordRouteTransitions(
        initial: const TunnelRoute(kind: TunnelRouteKind.relay, rtt: Duration(milliseconds: 44)),
        transitions: const [
          TunnelRoute(kind: TunnelRouteKind.relay, rtt: Duration(milliseconds: 44), link: TunnelLink.up),
        ],
        afterTransitions: (r) => expect(r.activeRoute?.link, TunnelLink.up),
      );
      expect(linkUp.routeLines, ['dial workstation-a: route=relay rtt=44ms']);

      final kindAndDown = await _recordRouteTransitions(
        initial: const TunnelRoute(kind: TunnelRouteKind.relay, rtt: Duration(milliseconds: 44), link: TunnelLink.up),
        transitions: const [
          TunnelRoute(kind: TunnelRouteKind.direct, rtt: Duration(milliseconds: 9), link: TunnelLink.up),
          TunnelRoute(kind: TunnelRouteKind.direct, rtt: Duration(milliseconds: 9), link: TunnelLink.down),
          TunnelRoute(kind: TunnelRouteKind.directWan, rtt: Duration(milliseconds: 69), link: TunnelLink.down),
          TunnelRoute(kind: TunnelRouteKind.directWan, rtt: Duration(milliseconds: 69), link: TunnelLink.up),
        ],
      );
      expect(kindAndDown.messages, contains('dial workstation-a: route=direct rtt=9ms'));
      expect(kindAndDown.messages, contains('dial workstation-a: link down (direct)'));
      expect(kindAndDown.messages, contains('dial workstation-a: route=direct-wan rtt=69ms'));
      expect(
        kindAndDown.messages.where((m) => m.contains('link down') && m.contains('direct-wan')),
        isEmpty,
      );
    });
  });

  group('NetworkDiagnosticsPage, DialRecorderPage, and deep link parsing', () {
    testWidgets('NetworkDiagnosticsPage opens DialRecorderPage; DialRecorderPage handles idle -> recording -> amp -> submitted and autoStart', (
      tester,
    ) async {
      final roomController = await createReadyRoomController(
        room: 'calm-otter-42',
        nodes: _singleOnlineNode,
      );
      final debugLogStore = DebugLogStore.mock(enabled: true);
      addTearDown(debugLogStore.dispose);

      await tester.pumpWidget(
        wrapNetworkDiagnosticsPage(
          roomController,
          palette: AppPalette.tunn,
          theme: AppTheme.build(brightness: Brightness.dark, palette: AppPalette.tunn),
          pingProbe: _defaultPingProbe(),
          debugLogStore: debugLogStore,
          onSubmitDialRecorderFeedback: _feedbackSubmitter(FakeFeedbackService()),
        ),
      );
      await tester.pumpAndSettle();

      final rowFinder = find.byKey(const ValueKey('room-info-dial-recorder'));
      await tester.scrollUntilVisible(rowFinder, 200);
      await tester.tap(rowFinder);
      await tester.pumpAndSettle();
      expect(find.byType(DialRecorderPage), findsOneWidget);

      // Controlled DialRecorderPage idle -> recording -> amp -> submitted.
      await tester.pumpWidget(const SizedBox.shrink());
      await tester.pump();
      final connected = Completer<_FakeDialProbeSession>();
      final env = await _createRecorder(
        withFeedbackSubmitter: true,
        onConnect: (s) {
          s.routeNotifier.value = const TunnelRoute(
            kind: TunnelRouteKind.peerRelay,
            rtt: Duration(milliseconds: 194),
            link: TunnelLink.up,
          );
          if (!connected.isCompleted) connected.complete(s);
        },
      );
      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(brightness: Brightness.dark, palette: AppPalette.tunn),
          home: DialRecorderPage(palette: AppPalette.tunn, controller: env.recorder),
        ),
      );
      await tester.pump();
      expect(find.text('Idle'), findsOneWidget);
      expect(find.byKey(const ValueKey('dial-recorder-share-button')), findsNothing);

      await tester.tap(find.byKey(const ValueKey('dial-recorder-toggle-button')));
      await tester.pump();
      final s = await connected.future;
      await tester.pump();
      expect(find.text('Recording · Round 1'), findsOneWidget);
      expect(find.text('peer-relay · 194ms'), findsOneWidget);

      s.routeNotifier.value = const TunnelRoute(
        kind: TunnelRouteKind.peerRelay,
        rtt: Duration(milliseconds: 42),
        amp: true,
        link: TunnelLink.up,
      );
      await tester.pump();
      expect(find.text('amp · 42ms'), findsOneWidget);

      await tester.tap(find.byKey(const ValueKey('dial-recorder-toggle-button')));
      await tester.pumpAndSettle();
      expect(find.text('Submitted'), findsOneWidget);
      expect(env.feedbackService.submissions, hasLength(1));

      // autoStart: true with custom hold chip.
      await tester.pumpWidget(const SizedBox.shrink());
      await tester.pump();
      final autoConn = Completer<_FakeDialProbeSession>();
      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(brightness: Brightness.dark, palette: AppPalette.tunn),
          home: DialRecorderPage(
            palette: AppPalette.tunn,
            roomController: roomController,
            netcheckProbe: FakeNetcheckProbe(),
            pingProbe: _defaultPingProbe(),
            dialProbe: _FakeDialProbe(
              onSessionConnect: (s) {
                if (!autoConn.isCompleted) autoConn.complete(s);
              },
            ),
            debugLogStore: debugLogStore,
            onSubmitFeedback: _feedbackSubmitter(FakeFeedbackService()),
            setWakelock: (_) async {},
            autoStart: true,
            initialHoldDuration: const Duration(seconds: 10),
          ),
        ),
      );
      await tester.pump();
      await autoConn.future;
      await tester.pump();
      expect(find.text('10s'), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('dial-recorder-toggle-button')));
      await tester.pumpAndSettle();
      expect(find.text('Submitted'), findsOneWidget);
    });

    test('parseNetworkDiagnosticDeepLink parses params, clamps hold, and rejects invalid links', () {
      final bare = parseNetworkDiagnosticDeepLink('tunn://network-diagnostic')!;
      expect(bare.autoStart, isFalse);
      expect(bare.holdDuration, isNull);

      final parsed = parseNetworkDiagnosticDeepLink(
        'TUNN://Network-Diagnostic/?start=1&hold=15&loop=0&share=1',
      )!;
      expect(parsed.autoStart, isTrue);
      expect(parsed.holdDuration, const Duration(seconds: 15));
      expect(parsed.loop, isFalse);
      expect(parsed.autoShareFeedback, isTrue);

      expect(
        parseNetworkDiagnosticDeepLink('tunn://network-diagnostic?hold=1')!.holdDuration,
        const Duration(seconds: 5),
      );
      expect(
        parseNetworkDiagnosticDeepLink('tunn://network-diagnostic?hold=999')!.holdDuration,
        const Duration(seconds: 300),
      );

      for (final bad in const [
        'https://tunn.sh/network-diagnostic?start=true',
        'tunn://inbox',
        'https://app.tunn.sh/#t=abc',
        'tunn://network-diagnostic/extra',
        'tunn://network-diagnostic?start=%FF',
        '',
      ]) {
        expect(parseNetworkDiagnosticDeepLink(bad), isNull, reason: bad);
      }
    });
  });
}
