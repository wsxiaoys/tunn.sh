import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/dial_recorder_feedback.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/room/data/tunn_dial_probe.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/dial_recorder.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_controller.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/network_diagnostics_page.dart';

import '../../support/core_doubles.dart';
import '../../support/feedback_doubles.dart';
import '../../support/room_doubles.dart';

const _singleOnlineNode = [
  RoomNode(name: 'workstation-a', status: NodeStatus.online, platform: 'linux/amd64'),
];

FakePingProbe _defaultPingProbe() => FakePingProbe(
  onRun: (target) => PingResult(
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
  ),
);

Future<RoomController> _readyRoomController({
  List<RoomNode> nodes = const [
    RoomNode(name: 'workstation-a', status: NodeStatus.online, platform: 'linux/amd64'),
    RoomNode(name: 'offline-box', status: NodeStatus.offline, platform: 'linux/amd64'),
    RoomNode(name: 'build-01', status: NodeStatus.online, platform: 'darwin/arm64'),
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

DialRecorderFeedbackSubmitter _feedbackSubmitter(
  FeedbackService feedbackService, {
  ScreenshotSignal? screenshotSignal,
}) {
  return (payload) => submitDialRecorderFeedback(
    payload: payload,
    feedbackService: feedbackService,
    screenshotSignal: screenshotSignal,
  );
}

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
    if (dir.existsSync()) {
      dir.deleteSync(recursive: true);
    }
  });
  final kv = MemoryKvStore();
  final store = DebugLogStore.persistent(kvStore: kv, logDir: dir.path);
  if (enabled) {
    store.setEnabled(true);
  }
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
    FakeTunnDial tunnDial,
    FakeFeedbackService feedbackService,
    List<bool> wakelockCalls,
  })
>
_createRecorder({
  List<RoomNode> nodes = _singleOnlineNode,
  RoomController? roomController,
  DebugLogStore? debugLogStore,
  void Function(FakeTunnDialSession session)? onConnect,
  bool autoShareFeedback = true,
  bool withFeedbackSubmitter = false,
  ScreenshotSignal? screenshotSignal,
  bool loop = false,
  Duration holdDuration = const Duration(seconds: 45),
  DateTime Function()? clock,
  bool disposeOnTearDown = true,
}) async {
  final room = roomController ?? await _readyRoomController(nodes: nodes);
  if (roomController == null) {
    addTearDown(room.dispose);
  }
  final store = debugLogStore ?? DebugLogStore.mock(enabled: true);
  if (debugLogStore == null) {
    addTearDown(store.dispose);
  }
  final netcheckProbe = FakeNetcheckProbe();
  final pingProbe = _defaultPingProbe();
  final tunnDial = FakeTunnDial.withSessions(onSessionConnect: onConnect);
  final feedbackService = FakeFeedbackService();
  final wakelockCalls = <bool>[];
  final recorder = DialRecorderController(
    roomController: room,
    netcheckProbe: netcheckProbe,
    pingProbe: pingProbe,
    dialProbe: TunnDialProbe(tunnDial),
    debugLogStore: store,
    onSubmitFeedback: withFeedbackSubmitter
        ? _feedbackSubmitter(
            feedbackService,
            screenshotSignal: screenshotSignal,
          )
        : null,
    autoShareFeedback: autoShareFeedback,
    loop: loop,
    setWakelock: (enabled) async => wakelockCalls.add(enabled),
    holdDuration: holdDuration,
    clock: clock,
  );
  if (disposeOnTearDown) {
    addTearDown(recorder.dispose);
  }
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

Future<
  ({
    DialRecorderController recorder,
    List<String> messages,
    List<String> routeLines,
  })
>
_recordRouteTransitions({
  required TunnelRoute initial,
  required List<TunnelRoute> transitions,
  void Function(DialRecorderController recorder)? afterTransitions,
}) async {
  FakeTunnDialSession? activeSession;
  final env = await _createRecorder(
    autoShareFeedback: false,
    holdDuration: const Duration(seconds: 30),
    onConnect: (session) {
      activeSession = session;
      session.routeNotifier.value = initial;
    },
  );
  final recorder = env.recorder;

  final initialRouteRecorded = Completer<void>();
  void onRecorderChanged() {
    if (recorder.activeRoute != null && !initialRouteRecorded.isCompleted) {
      initialRouteRecorded.complete();
    }
  }

  recorder.addListener(onRecorderChanged);
  addTearDown(() => recorder.removeListener(onRecorderChanged));

  final runFuture = recorder.start();
  await initialRouteRecorded.future;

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
  return (recorder: recorder, messages: messages, routeLines: routeLines);
}

void main() {
  group('sliceRecordedDebugLog', () {
    test('returns only newly appended lines without rotation', () {
      final before = [
        _logFile('debug.log', ['old-1', 'old-2']),
        _logFile('debug.1.log', ['older-1']),
      ];
      final after = [
        _logFile('debug.log', ['old-1', 'old-2', 'new-1', 'new-2']),
        _logFile('debug.1.log', ['older-1']),
      ];

      expect(sliceRecordedDebugLog(before, after), 'new-1\nnew-2');
    });

    test('returns null when no new lines were written', () {
      final snapshot = [
        _logFile('debug.log', ['old-1', 'old-2']),
        _logFile('debug.1.log', ['older-1']),
      ];

      expect(sliceRecordedDebugLog(snapshot, snapshot), isNull);
    });

    test(
      'captures post-start lines across a single rotation in chronological order',
      () {
        final before = [
          _logFile('debug.log', ['old-1', 'old-2']),
          _logFile('debug.1.log', ['ancient-1']),
        ];
        final after = [
          _logFile('debug.log', ['new-2', 'new-3']),
          _logFile('debug.1.log', ['old-1', 'old-2', 'new-1']),
          _logFile('debug.2.log', ['ancient-1']),
        ];

        expect(sliceRecordedDebugLog(before, after), 'new-1\nnew-2\nnew-3');
      },
    );

    test(
      'captures post-start lines across a double rotation in chronological order',
      () {
        final before = [
          _logFile('debug.log', ['old-1', 'old-2']),
        ];
        final after = [
          _logFile('debug.log', ['new-4']),
          _logFile('debug.1.log', ['new-2', 'new-3']),
          _logFile('debug.2.log', ['old-1', 'old-2', 'new-1']),
        ];

        expect(
          sliceRecordedDebugLog(before, after),
          'new-1\nnew-2\nnew-3\nnew-4',
        );
      },
    );

    test(
      'captures all retained lines chronologically on full rollover (>= 3 rotations)',
      () {
        final before = [
          _logFile('debug.log', ['old-1', 'old-2']),
        ];
        final after = [
          _logFile('debug.log', ['new-5']),
          _logFile('debug.1.log', ['new-3', 'new-4']),
          _logFile('debug.2.log', ['new-1', 'new-2']),
        ];

        expect(
          sliceRecordedDebugLog(before, after),
          'new-1\nnew-2\nnew-3\nnew-4\nnew-5',
        );
      },
    );

    test(
      'captures post-clear lines when logs are cleared mid-recording and returns null if empty',
      () {
        final before = [
          _logFile('debug.log', ['old-1', 'old-2']),
        ];
        final afterWithLines = [
          _logFile('debug.log', ['post-clear-1']),
        ];

        expect(sliceRecordedDebugLog(before, afterWithLines), 'post-clear-1');
        expect(sliceRecordedDebugLog(before, const []), isNull);
      },
    );

    test('captures all new lines when before snapshot is empty', () {
      final after = [
        _logFile('debug.log', ['new-3']),
        _logFile('debug.1.log', ['new-1', 'new-2']),
      ];

      expect(sliceRecordedDebugLog(const [], after), 'new-1\nnew-2\nnew-3');
    });

    test(
      'excludes pre-existing debug.1.log when before debug.log is empty',
      () {
        final before = [
          _logFile('debug.log', const []),
          _logFile('debug.1.log', ['old-rotated-1', 'old-rotated-2']),
        ];
        final afterUnchanged = [
          _logFile('debug.log', const []),
          _logFile('debug.1.log', ['old-rotated-1', 'old-rotated-2']),
        ];
        final afterNewAndRotated = [
          _logFile('debug.log', ['new-2']),
          _logFile('debug.1.log', ['new-1']),
          _logFile('debug.2.log', ['old-rotated-1', 'old-rotated-2']),
        ];

        expect(sliceRecordedDebugLog(before, afterUnchanged), isNull);
        expect(
          sliceRecordedDebugLog(before, afterNewAndRotated),
          'new-1\nnew-2',
        );
      },
    );

    test(
      'excludes pre-existing debug.2.log when debug.log and debug.1.log are empty or missing',
      () {
        final before = [
          _logFile('debug.2.log', ['ancient-1', 'ancient-2']),
        ];
        final afterUnchanged = [
          _logFile('debug.2.log', ['ancient-1', 'ancient-2']),
        ];
        final afterWithNew = [
          _logFile('debug.log', ['new-1']),
          _logFile('debug.2.log', ['ancient-1', 'ancient-2']),
        ];

        expect(sliceRecordedDebugLog(before, afterUnchanged), isNull);
        expect(sliceRecordedDebugLog(before, afterWithNew), 'new-1');
      },
    );
  });

  group('DialRecorderController', () {
    test(
      'full one-shot recording enables logs & wakelock, probes online nodes, '
      'captures route transitions, closes sockets, and auto-submits feedback',
      () async {
        final logEnv = _createPersistentLogStore();
        final debugLogFile = File('${logEnv.dir.path}/debug.log')
          ..writeAsStringSync(
            '10:00:00.000 INF historical-pre-recording-line\n',
          );
        final screenshotSignal = FakeScreenshotSignal();
        addTearDown(screenshotSignal.dispose);

        final pendingUpgrade = <FakeTunnDialSession>[];
        final env = await _createRecorder(
          nodes: const [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              platform: 'linux/amd64',
            ),
            RoomNode(
              name: 'offline-box',
              status: NodeStatus.offline,
              platform: 'linux/amd64',
            ),
            RoomNode(name: 'build-01', status: NodeStatus.online, platform: 'darwin/arm64'),
          ],
          debugLogStore: logEnv.store,
          withFeedbackSubmitter: true,
          screenshotSignal: screenshotSignal,
          holdDuration: const Duration(milliseconds: 60),
          clock: () => DateTime(2026, 12, 13, 10),
          onConnect: (session) {
            debugLogFile.writeAsStringSync(
              '10:01:00.000 INF dial session target=${session.target.target}\n',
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
        // Trigger the relay -> peer-relay transition deterministically once the
        // recorder observes the initial relay route, avoiding a Timer vs holdDuration race.
        void upgradeOnRelayObserved() {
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
        recorder.addListener(upgradeOnRelayObserved);
        addTearDown(() => recorder.removeListener(upgradeOnRelayObserved));

        await recorder.start();

        expect(env.debugLogStore.enabled, isTrue);
        expect(env.wakelockCalls, const [true, false]);
        expect(env.netcheckProbe.relays, const ['tunn.sh']);
        expect(env.pingProbe.targets, const ['workstation-a', 'build-01']);
        expect(
          env.tunnDial.sessions.map((s) => s.target.target).toList(),
          const ['workstation-a.tunn', 'build-01.tunn'],
        );
        for (final session in env.tunnDial.sessions) {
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
        expect(env.feedbackService.submissions, hasLength(1));

        final submission = env.feedbackService.submissions.single;
        expect(submission.message, '[dial-probe] 2 node(s), 1 round(s)');
        expect(submission.deviceInfo?.deviceModel, 'iPhone16,1');
        expect(submission.diagnostics, contains('netcheck: nat=cone'));
        expect(submission.diagnostics, contains('route=peer-relay'));
        expect(submission.debugLog, isNotNull);
        expect(submission.debugLog!.fileName, 'debug.log');
        expect(
          submission.debugLog!.content,
          isNot(contains('historical-pre-recording-line')),
        );
        expect(submission.debugLog!.content, contains('dial session target='));
      },
    );

    test(
      'stop() mid-hold immediately cancels wait, closes socket, and disables wakelock',
      () async {
        final connected = Completer<FakeTunnDialSession>();
        final env = await _createRecorder(
          autoShareFeedback: false,
          holdDuration: const Duration(seconds: 90),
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
        final recorder = env.recorder;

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
        expect(env.wakelockCalls, const [true, false]);
        expect(recorder.isRecording, isFalse);
        expect(recorder.phase, DialRecorderPhase.done);
      },
    );

    test('loop mode runs multiple rounds until stop() is called', () async {
      final env = await _createRecorder(
        autoShareFeedback: false,
        loop: true,
        holdDuration: const Duration(milliseconds: 15),
      );
      final recorder = env.recorder;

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
      expect(env.pingProbe.targets.length, greaterThanOrEqualTo(2));
      expect(env.tunnDial.sessions.length, greaterThanOrEqualTo(2));
      expect(recorder.isRecording, isFalse);
    });

    test(
      'onlineNodes.isEmpty resets isRecording to false and does not auto-submit feedback',
      () async {
        final env = await _createRecorder(
          nodes: const [
            RoomNode(
              name: 'offline-box',
              status: NodeStatus.offline,
              platform: 'linux/amd64',
            ),
          ],
          withFeedbackSubmitter: true,
        );
        final recorder = env.recorder;

        await recorder.start();

        expect(recorder.isRecording, isFalse);
        expect(recorder.phase, DialRecorderPhase.done);
        expect(recorder.round, 0);
        expect(env.wakelockCalls, const [true, false]);
        expect(env.feedbackService.submissions, isEmpty);
      },
    );

    test(
      'missing room identity resets isRecording to false and does not auto-submit feedback',
      () async {
        final roomController = RoomController(
          InMemoryRoomRepository(),
          FakeRoomClient(),
        );
        addTearDown(roomController.dispose);
        expect(roomController.identity, isNull);

        final env = await _createRecorder(
          roomController: roomController,
          withFeedbackSubmitter: true,
        );
        final recorder = env.recorder;

        await recorder.start();

        expect(recorder.isRecording, isFalse);
        expect(recorder.phase, DialRecorderPhase.failed);
        expect(recorder.statusError, isNotNull);
        expect(env.wakelockCalls, const [true, false]);
        expect(env.feedbackService.submissions, isEmpty);
      },
    );

    test(
      'dispose() mid-hold closes active socket and does not throw after dispose',
      () async {
        final connected = Completer<FakeTunnDialSession>();
        final env = await _createRecorder(
          withFeedbackSubmitter: true,
          holdDuration: const Duration(seconds: 90),
          disposeOnTearDown: false,
          onConnect: (session) {
            if (!connected.isCompleted) {
              connected.complete(session);
            }
          },
        );
        final recorder = env.recorder;

        final runFuture = recorder.start();
        final session = await connected.future;

        recorder.dispose();
        await expectLater(runFuture, completes);

        expect(session.closed, isTrue);
        expect(session.stopped, isTrue);
        expect(env.wakelockCalls, const [true, false]);
      },
    );

    test(
      'multi-byte UTF-8 tail truncation stays within maxFeedbackDebugLogBytes '
      'with no leading replacement character',
      () async {
        // 'é' is 2 bytes (0xC3 0xA9); with a 1-byte 'a' prefix, slicing at
        // rawBytes.length - maxFeedbackDebugLogBytes lands squarely on a
        // continuation byte (0xA9).
        const emojiChar = 'é';
        const repeatCount = (maxFeedbackDebugLogBytes ~/ 2) + 50;
        final oversizedContent = 'a${emojiChar * repeatCount}';
        expect(
          utf8.encode(oversizedContent).length,
          greaterThan(maxFeedbackDebugLogBytes),
        );

        final logEnv = _createPersistentLogStore(enabled: true);
        final debugLogFile = File('${logEnv.dir.path}/debug.log')
          ..writeAsStringSync('pre-existing-line\n');

        final env = await _createRecorder(
          debugLogStore: logEnv.store,
          withFeedbackSubmitter: true,
          holdDuration: const Duration(milliseconds: 10),
          onConnect: (_) {
            debugLogFile.writeAsStringSync(
              '$oversizedContent\n',
              mode: FileMode.append,
            );
          },
        );

        await env.recorder.start();

        expect(env.feedbackService.submissions, hasLength(1));
        final attachment = env.feedbackService.submissions.single.debugLog;
        expect(attachment, isNotNull);
        expect(
          attachment!.sizeBytes,
          lessThanOrEqualTo(maxFeedbackDebugLogBytes),
        );
        expect(
          utf8.encode(attachment.content).length,
          lessThanOrEqualTo(maxFeedbackDebugLogBytes),
        );
        expect(attachment.content.startsWith('\uFFFD'), isFalse);
        expect(attachment.content.contains('\uFFFD'), isFalse);
        expect(attachment.content, isNot(contains('pre-existing-line')));
      },
    );

    test(
      'omits debug log attachment when no new lines are written during recording',
      () async {
        final logEnv = _createPersistentLogStore(enabled: true);
        File(
          '${logEnv.dir.path}/debug.log',
        ).writeAsStringSync('10:00:00.000 INF stale-historical-line\n');

        final env = await _createRecorder(
          debugLogStore: logEnv.store,
          withFeedbackSubmitter: true,
          holdDuration: const Duration(milliseconds: 10),
        );

        await env.recorder.start();

        expect(env.feedbackService.submissions, hasLength(1));
        expect(env.feedbackService.submissions.single.debugLog, isNull);
      },
    );

    test(
      'manual shareFeedback() after recording uploads only the recorded slice '
      'and excludes post-recording log lines',
      () async {
        final logEnv = _createPersistentLogStore(enabled: true);
        final debugLogFile = File('${logEnv.dir.path}/debug.log')
          ..writeAsStringSync('10:00:00.000 INF before-recording\n');

        final env = await _createRecorder(
          debugLogStore: logEnv.store,
          withFeedbackSubmitter: true,
          autoShareFeedback: false,
          holdDuration: const Duration(milliseconds: 10),
          onConnect: (_) {
            debugLogFile.writeAsStringSync(
              '10:01:00.000 INF during-recording\n',
              mode: FileMode.append,
            );
          },
        );

        await env.recorder.start();
        expect(env.feedbackService.submissions, isEmpty);

        // Append lines after recording has finished and refresh the store.
        debugLogFile.writeAsStringSync(
          '10:05:00.000 INF after-recording\n',
          mode: FileMode.append,
        );
        await logEnv.store.refresh();

        await env.recorder.shareFeedback();

        expect(env.feedbackService.submissions, hasLength(1));
        final attachment = env.feedbackService.submissions.single.debugLog;
        expect(attachment, isNotNull);
        expect(attachment!.fileName, 'debug.log');
        expect(attachment.content, '10:01:00.000 INF during-recording');
        expect(attachment.content, isNot(contains('before-recording')));
        expect(attachment.content, isNot(contains('after-recording')));
      },
    );

    test(
      'shareFeedback() invoked immediately when listener sees isRecording == false '
      'attaches the recorded log slice',
      () async {
        final logEnv = _createPersistentLogStore(enabled: true);
        final debugLogFile = File('${logEnv.dir.path}/debug.log')
          ..writeAsStringSync('10:00:00.000 INF before-recording\n');

        final env = await _createRecorder(
          debugLogStore: logEnv.store,
          withFeedbackSubmitter: true,
          autoShareFeedback: false,
          holdDuration: const Duration(milliseconds: 10),
          onConnect: (_) {
            debugLogFile.writeAsStringSync(
              '10:01:00.000 INF during-recording\n',
              mode: FileMode.append,
            );
          },
        );
        final recorder = env.recorder;

        var sawRecording = false;
        Future<void>? shareFuture;
        void onChanged() {
          if (recorder.isRecording) {
            sawRecording = true;
          } else if (sawRecording && shareFuture == null) {
            shareFuture = recorder.shareFeedback();
          }
        }

        recorder.addListener(onChanged);
        addTearDown(() => recorder.removeListener(onChanged));

        await recorder.start();
        expect(shareFuture, isNotNull);
        await shareFuture;

        expect(env.feedbackService.submissions, hasLength(1));
        final attachment = env.feedbackService.submissions.single.debugLog;
        expect(attachment, isNotNull);
        expect(attachment!.content, '10:01:00.000 INF during-recording');
      },
    );

    test(
      'suppresses duplicate route line on link-only unknown -> up change',
      () async {
        final result = await _recordRouteTransitions(
          // Default link is TunnelLink.unknown.
          initial: const TunnelRoute(
            kind: TunnelRouteKind.relay,
            rtt: Duration(milliseconds: 44),
          ),
          transitions: const [
            TunnelRoute(
              kind: TunnelRouteKind.relay,
              rtt: Duration(milliseconds: 44),
              link: TunnelLink.up,
            ),
          ],
          afterTransitions: (recorder) {
            expect(recorder.activeRoute?.link, TunnelLink.up);
          },
        );

        expect(result.routeLines, const [
          'dial workstation-a: route=relay rtt=44ms',
        ]);
      },
    );

    test('records a new route line on a route kind change', () async {
      final result = await _recordRouteTransitions(
        initial: const TunnelRoute(
          kind: TunnelRouteKind.relay,
          rtt: Duration(milliseconds: 44),
          link: TunnelLink.up,
        ),
        transitions: const [
          TunnelRoute(
            kind: TunnelRouteKind.direct,
            rtt: Duration(milliseconds: 9),
            link: TunnelLink.up,
          ),
        ],
      );

      expect(result.routeLines, const [
        'dial workstation-a: route=relay rtt=44ms',
        'dial workstation-a: route=direct rtt=9ms',
      ]);
    });

    test(
      'records a link down line when linkDown flips true with unchanged kind',
      () async {
        final result = await _recordRouteTransitions(
          initial: const TunnelRoute(
            kind: TunnelRouteKind.relay,
            rtt: Duration(milliseconds: 44),
            link: TunnelLink.up,
          ),
          transitions: const [
            TunnelRoute(
              kind: TunnelRouteKind.relay,
              rtt: Duration(milliseconds: 44),
              link: TunnelLink.down,
            ),
          ],
        );

        expect(
          result.messages,
          contains('dial workstation-a: route=relay rtt=44ms'),
        );
        expect(
          result.messages,
          contains('dial workstation-a: link down (relay)'),
        );
      },
    );

    test(
      'does not record a second link down line when kind changes while linkDown is already true',
      () async {
        final result = await _recordRouteTransitions(
          initial: const TunnelRoute(
            kind: TunnelRouteKind.relay,
            rtt: Duration(milliseconds: 44),
            link: TunnelLink.up,
          ),
          transitions: const [
            TunnelRoute(
              kind: TunnelRouteKind.relay,
              rtt: Duration(milliseconds: 44),
              link: TunnelLink.down,
            ),
            TunnelRoute(
              kind: TunnelRouteKind.directWan,
              rtt: Duration(milliseconds: 69),
              link: TunnelLink.down,
            ),
            TunnelRoute(
              kind: TunnelRouteKind.directWan,
              rtt: Duration(milliseconds: 69),
              link: TunnelLink.up,
            ),
          ],
        );

        expect(
          result.messages,
          contains('dial workstation-a: route=relay rtt=44ms'),
        );
        expect(
          result.messages,
          contains('dial workstation-a: link down (relay)'),
        );
        expect(
          result.messages,
          contains('dial workstation-a: route=direct-wan rtt=69ms'),
        );
        expect(
          result.messages.where(
            (m) => m.contains('link down') && m.contains('direct-wan'),
          ),
          isEmpty,
        );
        expect(
          result.messages
              .where(
                (m) => m.startsWith('dial workstation-a: route=direct-wan'),
              )
              .length,
          1,
        );
      },
    );
  });

  group('NetworkDiagnosticsPage & DialRecorderPage widgets', () {
    testWidgets(
      'NetworkDiagnosticsPage shows Dial recorder row and navigates to DialRecorderPage',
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
            home: NetworkDiagnosticsPage(
              roomController: roomController,
              palette: AppPalette.tunn,
              netcheckProbe: FakeNetcheckProbe(),
              pingProbe: _defaultPingProbe(),
              debugLogStore: debugLogStore,
              onSubmitDialRecorderFeedback: _feedbackSubmitter(
                FakeFeedbackService(),
              ),
            ),
          ),
        );
        await tester.pumpAndSettle();

        final rowFinder = find.byKey(const ValueKey('room-info-dial-recorder'));
        await tester.scrollUntilVisible(rowFinder, 200);
        expect(rowFinder, findsOneWidget);
        expect(find.text('Network diagnostic'), findsOneWidget);
        expect(
          find.text('Run full network check & share logs'),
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
        final connected = Completer<FakeTunnDialSession>();
        final env = await _createRecorder(
          withFeedbackSubmitter: true,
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
        final recorder = env.recorder;
        final feedbackService = env.feedbackService;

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
        expect(find.text('Run diagnostic'), findsOneWidget);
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

        // Switching to an amp peer-relay route renders lowercase "amp".
        (await connected.future).routeNotifier.value = const TunnelRoute(
          kind: TunnelRouteKind.peerRelay,
          rtt: Duration(milliseconds: 42),
          amp: true,
          link: TunnelLink.up,
        );
        await tester.pump();
        expect(find.text('amp · 42ms'), findsOneWidget);
        expect(
          recorder.events.map((e) => e.message),
          contains(contains('route=amp rtt=42ms')),
        );
        expect(find.text('Screen stays awake while recording'), findsOneWidget);
        expect(find.text('Stop diagnostic'), findsOneWidget);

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

    testWidgets(
      'DialRecorderPage(autoStart: true) starts recording on open and renders custom hold chip',
      (tester) async {
        final roomController = await _readyRoomController(
          nodes: _singleOnlineNode,
        );
        addTearDown(roomController.dispose);

        final debugLogStore = DebugLogStore.mock(enabled: true);
        addTearDown(debugLogStore.dispose);

        final feedbackService = FakeFeedbackService();
        final connected = Completer<FakeTunnDialSession>();
        final tunnDial = FakeTunnDial.withSessions(
          onSessionConnect: (session) {
            if (!connected.isCompleted) {
              connected.complete(session);
            }
          },
        );

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
            home: DialRecorderPage(
              palette: AppPalette.tunn,
              roomController: roomController,
              netcheckProbe: FakeNetcheckProbe(),
              pingProbe: _defaultPingProbe(),
              dialProbe: TunnDialProbe(tunnDial),
              debugLogStore: debugLogStore,
              onSubmitFeedback: _feedbackSubmitter(feedbackService),
              setWakelock: (_) async {},
              autoStart: true,
              initialHoldDuration: const Duration(seconds: 10),
            ),
          ),
        );
        await tester.pump();
        await connected.future;
        await tester.pump();

        expect(find.text('Recording · Round 1'), findsOneWidget);
        expect(find.text('10s'), findsOneWidget);

        await tester.tap(
          find.byKey(const ValueKey('dial-recorder-toggle-button')),
        );
        await tester.pumpAndSettle();

        expect(find.text('Submitted'), findsOneWidget);
      },
    );
  });

  group('parseNetworkDiagnosticDeepLink', () {
    test('parses bare custom scheme with defaults', () {
      final parsed = parseNetworkDiagnosticDeepLink(
        'tunn://network-diagnostic',
      );
      expect(parsed, isNotNull);
      expect(parsed!.autoStart, isFalse);
      expect(parsed.holdDuration, isNull);
      expect(parsed.loop, isNull);
      expect(parsed.autoShareFeedback, isNull);
    });

    test('parses query parameters and clamps hold duration', () {
      final parsed = parseNetworkDiagnosticDeepLink(
        'TUNN://Network-Diagnostic/?start=1&hold=15&loop=0&share=1',
      );
      expect(parsed, isNotNull);
      expect(parsed!.autoStart, isTrue);
      expect(parsed.holdDuration, const Duration(seconds: 15));
      expect(parsed.loop, isFalse);
      expect(parsed.autoShareFeedback, isTrue);

      final low = parseNetworkDiagnosticDeepLink(
        'tunn://network-diagnostic?start=true&hold=1&loop=true&share=false',
      );
      expect(low!.autoStart, isTrue);
      expect(low.holdDuration, const Duration(seconds: 5));
      expect(low.loop, isTrue);
      expect(low.autoShareFeedback, isFalse);

      final high = parseNetworkDiagnosticDeepLink(
        'tunn://network-diagnostic?hold=999',
      );
      expect(high!.holdDuration, const Duration(seconds: 300));
    });

    test('rejects universal links and unrelated URLs', () {
      expect(
        parseNetworkDiagnosticDeepLink(
          'https://tunn.sh/network-diagnostic?start=true',
        ),
        isNull,
      );
      expect(parseNetworkDiagnosticDeepLink('tunn://inbox'), isNull);
      expect(parseNetworkDiagnosticDeepLink('https://app.tunn.sh/#t=abc'), isNull);
      expect(
        parseNetworkDiagnosticDeepLink('tunn://network-diagnostic/extra'),
        isNull,
      );
      expect(
        parseNetworkDiagnosticDeepLink('tunn://network-diagnostic?start=%FF'),
        isNull,
      );
      expect(parseNetworkDiagnosticDeepLink(''), isNull);
    });
  });
}
