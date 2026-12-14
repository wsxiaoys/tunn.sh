import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:isolate';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/dial_recorder_feedback.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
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
import 'package:tunn_app/features/room/presentation/dial_recorder_controller.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_info_page.dart';

import '../../support/room_doubles.dart';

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
        final roomController = await _readyRoomController();
        addTearDown(roomController.dispose);

        final logEnv = _createPersistentLogStore();
        final debugLogFile = File('${logEnv.dir.path}/debug.log');
        debugLogFile.writeAsStringSync(
          '10:00:00.000 INF historical-pre-recording-line\n',
        );
        final debugLogStore = logEnv.store;

        final netcheckProbe = _FakeNetcheckProbe();
        final pingProbe = _FakePingProbe();
        final feedbackService = _FakeFeedbackService();
        final screenshotSignal = _FakeScreenshotSignal();
        addTearDown(screenshotSignal.dispose);

        final wakelockCalls = <bool>[];
        final tunnDial = _FakeTunnDial(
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
          onSubmitFeedback: _feedbackSubmitter(
            feedbackService,
            screenshotSignal: screenshotSignal,
          ),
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
        expect(tunnDial.sessions.map((s) => s.target.target).toList(), const [
          'workstation-a.tunn',
          'build-01.tunn',
        ]);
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

    test(
      'onlineNodes.isEmpty resets isRecording to false and does not auto-submit feedback',
      () async {
        final roomController = await _readyRoomController(
          nodes: const [
            RoomNode(
              name: 'offline-box',
              online: false,
              platform: 'linux/amd64',
            ),
          ],
        );
        addTearDown(roomController.dispose);

        final debugLogStore = DebugLogStore.mock(enabled: true);
        addTearDown(debugLogStore.dispose);

        final feedbackService = _FakeFeedbackService();
        final wakelockCalls = <bool>[];
        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: _FakeNetcheckProbe(),
          pingProbe: _FakePingProbe(),
          tunnDial: _FakeTunnDial(),
          debugLogStore: debugLogStore,
          onSubmitFeedback: _feedbackSubmitter(feedbackService),
          setWakelock: (enabled) async => wakelockCalls.add(enabled),
        );
        addTearDown(recorder.dispose);

        await recorder.start();

        expect(recorder.isRecording, isFalse);
        expect(recorder.phase, DialRecorderPhase.done);
        expect(recorder.round, 0);
        expect(wakelockCalls, const [true, false]);
        expect(feedbackService.submissions, isEmpty);
      },
    );

    test(
      'missing room identity resets isRecording to false and does not auto-submit feedback',
      () async {
        final repo = InMemoryRoomRepository();
        final client = FakeRoomClient();
        final roomController = RoomController(repo, client);
        addTearDown(roomController.dispose);
        expect(roomController.identity, isNull);

        final debugLogStore = DebugLogStore.mock(enabled: true);
        addTearDown(debugLogStore.dispose);

        final feedbackService = _FakeFeedbackService();
        final wakelockCalls = <bool>[];
        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: _FakeNetcheckProbe(),
          pingProbe: _FakePingProbe(),
          tunnDial: _FakeTunnDial(),
          debugLogStore: debugLogStore,
          onSubmitFeedback: _feedbackSubmitter(feedbackService),
          setWakelock: (enabled) async => wakelockCalls.add(enabled),
        );
        addTearDown(recorder.dispose);

        await recorder.start();

        expect(recorder.isRecording, isFalse);
        expect(recorder.phase, DialRecorderPhase.failed);
        expect(recorder.statusError, isNotNull);
        expect(wakelockCalls, const [true, false]);
        expect(feedbackService.submissions, isEmpty);
      },
    );

    test(
      'dispose() mid-hold closes active socket and does not throw after dispose',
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
          onSubmitFeedback: _feedbackSubmitter(_FakeFeedbackService()),
          setWakelock: (enabled) async => wakelockCalls.add(enabled),
          holdDuration: const Duration(seconds: 90),
        );

        final runFuture = recorder.start();
        final session = await connected.future;

        recorder.dispose();
        await expectLater(runFuture, completes);

        expect(session.closed, isTrue);
        expect(session.stopped, isTrue);
        expect(wakelockCalls, const [true, false]);
      },
    );

    test(
      'multi-byte UTF-8 tail truncation stays within maxFeedbackDebugLogBytes '
      'with no leading replacement character',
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
        final debugLogFile = File('${logEnv.dir.path}/debug.log');
        debugLogFile.writeAsStringSync('pre-existing-line\n');
        final debugLogStore = logEnv.store;

        final feedbackService = _FakeFeedbackService();
        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: _FakeNetcheckProbe(),
          pingProbe: _FakePingProbe(),
          tunnDial: _FakeTunnDial(
            onConnect: (_) {
              debugLogFile.writeAsStringSync(
                '$oversizedContent\n',
                mode: FileMode.append,
              );
            },
          ),
          debugLogStore: debugLogStore,
          onSubmitFeedback: _feedbackSubmitter(feedbackService),
          setWakelock: (_) async {},
          holdDuration: const Duration(milliseconds: 10),
        );
        addTearDown(recorder.dispose);

        await recorder.start();

        expect(feedbackService.submissions, hasLength(1));
        final attachment = feedbackService.submissions.single.debugLog;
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

        final logEnv = _createPersistentLogStore(enabled: true);
        File(
          '${logEnv.dir.path}/debug.log',
        ).writeAsStringSync('10:00:00.000 INF stale-historical-line\n');

        final feedbackService = _FakeFeedbackService();
        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: _FakeNetcheckProbe(),
          pingProbe: _FakePingProbe(),
          tunnDial: _FakeTunnDial(),
          debugLogStore: logEnv.store,
          onSubmitFeedback: _feedbackSubmitter(feedbackService),
          setWakelock: (_) async {},
          holdDuration: const Duration(milliseconds: 10),
        );
        addTearDown(recorder.dispose);

        await recorder.start();

        expect(feedbackService.submissions, hasLength(1));
        expect(feedbackService.submissions.single.debugLog, isNull);
      },
    );

    test(
      'manual shareFeedback() after recording uploads only the recorded slice '
      'and excludes post-recording log lines',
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

        final logEnv = _createPersistentLogStore(enabled: true);
        final debugLogFile = File('${logEnv.dir.path}/debug.log');
        debugLogFile.writeAsStringSync('10:00:00.000 INF before-recording\n');

        final feedbackService = _FakeFeedbackService();
        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: _FakeNetcheckProbe(),
          pingProbe: _FakePingProbe(),
          tunnDial: _FakeTunnDial(
            onConnect: (_) {
              debugLogFile.writeAsStringSync(
                '10:01:00.000 INF during-recording\n',
                mode: FileMode.append,
              );
            },
          ),
          debugLogStore: logEnv.store,
          onSubmitFeedback: _feedbackSubmitter(feedbackService),
          autoShareFeedback: false,
          setWakelock: (_) async {},
          holdDuration: const Duration(milliseconds: 10),
        );
        addTearDown(recorder.dispose);

        await recorder.start();
        expect(feedbackService.submissions, isEmpty);

        // Append lines after recording has finished and refresh the store.
        debugLogFile.writeAsStringSync(
          '10:05:00.000 INF after-recording\n',
          mode: FileMode.append,
        );
        await logEnv.store.refresh();

        await recorder.shareFeedback();

        expect(feedbackService.submissions, hasLength(1));
        final attachment = feedbackService.submissions.single.debugLog;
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

        final logEnv = _createPersistentLogStore(enabled: true);
        final debugLogFile = File('${logEnv.dir.path}/debug.log');
        debugLogFile.writeAsStringSync('10:00:00.000 INF before-recording\n');

        final feedbackService = _FakeFeedbackService();
        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: _FakeNetcheckProbe(),
          pingProbe: _FakePingProbe(),
          tunnDial: _FakeTunnDial(
            onConnect: (_) {
              debugLogFile.writeAsStringSync(
                '10:01:00.000 INF during-recording\n',
                mode: FileMode.append,
              );
            },
          ),
          debugLogStore: logEnv.store,
          onSubmitFeedback: _feedbackSubmitter(feedbackService),
          autoShareFeedback: false,
          setWakelock: (_) async {},
          holdDuration: const Duration(milliseconds: 10),
        );
        addTearDown(recorder.dispose);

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

        expect(feedbackService.submissions, hasLength(1));
        final attachment = feedbackService.submissions.single.debugLog;
        expect(attachment, isNotNull);
        expect(attachment!.content, '10:01:00.000 INF during-recording');
      },
    );

    test(
      'suppresses duplicate route line on link-only unknown -> up change',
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

        _DialSessionRecord? activeSession;
        final tunnDial = _FakeTunnDial(
          onConnect: (session) {
            activeSession = session;
            // Default link is TunnelLink.unknown.
            session.routeNotifier.value = const TunnelRoute(
              kind: TunnelRouteKind.relay,
              rtt: Duration(milliseconds: 44),
            );
          },
        );

        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: _FakeNetcheckProbe(),
          pingProbe: _FakePingProbe(),
          tunnDial: tunnDial,
          debugLogStore: debugLogStore,
          autoShareFeedback: false,
          setWakelock: (_) async {},
          holdDuration: const Duration(seconds: 30),
        );
        addTearDown(recorder.dispose);

        final initialRouteRecorded = Completer<void>();
        void onRecorderChanged() {
          if (recorder.activeRoute != null &&
              !initialRouteRecorded.isCompleted) {
            initialRouteRecorded.complete();
          }
        }

        recorder.addListener(onRecorderChanged);
        addTearDown(() => recorder.removeListener(onRecorderChanged));

        final runFuture = recorder.start();
        await initialRouteRecorded.future;

        activeSession!.routeNotifier.value = const TunnelRoute(
          kind: TunnelRouteKind.relay,
          rtt: Duration(milliseconds: 44),
          link: TunnelLink.up,
        );
        expect(recorder.activeRoute?.link, TunnelLink.up);

        recorder.stop();
        await runFuture;

        final routeLines = recorder.events
            .where(
              (e) =>
                  e.node == 'workstation-a' &&
                  e.message.startsWith('dial workstation-a: route='),
            )
            .map((e) => e.message)
            .toList();
        expect(routeLines, const ['dial workstation-a: route=relay rtt=44ms']);
      },
    );

    test('records a new route line on a route kind change', () async {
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

      _DialSessionRecord? activeSession;
      final tunnDial = _FakeTunnDial(
        onConnect: (session) {
          activeSession = session;
          session.routeNotifier.value = const TunnelRoute(
            kind: TunnelRouteKind.relay,
            rtt: Duration(milliseconds: 44),
            link: TunnelLink.up,
          );
        },
      );

      final recorder = DialRecorderController(
        roomController: roomController,
        netcheckProbe: _FakeNetcheckProbe(),
        pingProbe: _FakePingProbe(),
        tunnDial: tunnDial,
        debugLogStore: debugLogStore,
        autoShareFeedback: false,
        setWakelock: (_) async {},
        holdDuration: const Duration(seconds: 30),
      );
      addTearDown(recorder.dispose);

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

      activeSession!.routeNotifier.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 9),
        link: TunnelLink.up,
      );

      recorder.stop();
      await runFuture;

      final routeLines = recorder.events
          .where(
            (e) =>
                e.node == 'workstation-a' &&
                e.message.startsWith('dial workstation-a: route='),
          )
          .map((e) => e.message)
          .toList();
      expect(routeLines, const [
        'dial workstation-a: route=relay rtt=44ms',
        'dial workstation-a: route=direct rtt=9ms',
      ]);
    });

    test(
      'records a link down line when linkDown flips true with unchanged kind',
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

        _DialSessionRecord? activeSession;
        final tunnDial = _FakeTunnDial(
          onConnect: (session) {
            activeSession = session;
            session.routeNotifier.value = const TunnelRoute(
              kind: TunnelRouteKind.relay,
              rtt: Duration(milliseconds: 44),
              link: TunnelLink.up,
            );
          },
        );

        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: _FakeNetcheckProbe(),
          pingProbe: _FakePingProbe(),
          tunnDial: tunnDial,
          debugLogStore: debugLogStore,
          autoShareFeedback: false,
          setWakelock: (_) async {},
          holdDuration: const Duration(seconds: 30),
        );
        addTearDown(recorder.dispose);

        final initialRouteRecorded = Completer<void>();
        void onRecorderChanged() {
          if (recorder.activeRoute != null &&
              !initialRouteRecorded.isCompleted) {
            initialRouteRecorded.complete();
          }
        }

        recorder.addListener(onRecorderChanged);
        addTearDown(() => recorder.removeListener(onRecorderChanged));

        final runFuture = recorder.start();
        await initialRouteRecorded.future;

        activeSession!.routeNotifier.value = const TunnelRoute(
          kind: TunnelRouteKind.relay,
          rtt: Duration(milliseconds: 44),
          link: TunnelLink.down,
        );

        recorder.stop();
        await runFuture;

        final messages = recorder.events.map((e) => e.message).toList();
        expect(messages, contains('dial workstation-a: route=relay rtt=44ms'));
        expect(messages, contains('dial workstation-a: link down (relay)'));
      },
    );

    test(
      'does not record a second link down line when kind changes while linkDown is already true',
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

        _DialSessionRecord? activeSession;
        final tunnDial = _FakeTunnDial(
          onConnect: (session) {
            activeSession = session;
            session.routeNotifier.value = const TunnelRoute(
              kind: TunnelRouteKind.relay,
              rtt: Duration(milliseconds: 44),
              link: TunnelLink.up,
            );
          },
        );

        final recorder = DialRecorderController(
          roomController: roomController,
          netcheckProbe: _FakeNetcheckProbe(),
          pingProbe: _FakePingProbe(),
          tunnDial: tunnDial,
          debugLogStore: debugLogStore,
          autoShareFeedback: false,
          setWakelock: (_) async {},
          holdDuration: const Duration(seconds: 30),
        );
        addTearDown(recorder.dispose);

        final initialRouteRecorded = Completer<void>();
        void onRecorderChanged() {
          if (recorder.activeRoute != null &&
              !initialRouteRecorded.isCompleted) {
            initialRouteRecorded.complete();
          }
        }

        recorder.addListener(onRecorderChanged);
        addTearDown(() => recorder.removeListener(onRecorderChanged));

        final runFuture = recorder.start();
        await initialRouteRecorded.future;

        activeSession!.routeNotifier.value = const TunnelRoute(
          kind: TunnelRouteKind.relay,
          rtt: Duration(milliseconds: 44),
          link: TunnelLink.down,
        );

        activeSession!.routeNotifier.value = const TunnelRoute(
          kind: TunnelRouteKind.directWan,
          rtt: Duration(milliseconds: 69),
          link: TunnelLink.down,
        );

        activeSession!.routeNotifier.value = const TunnelRoute(
          kind: TunnelRouteKind.directWan,
          rtt: Duration(milliseconds: 69),
          link: TunnelLink.up,
        );

        recorder.stop();
        await runFuture;

        final messages = recorder.events.map((e) => e.message).toList();
        expect(messages, contains('dial workstation-a: route=relay rtt=44ms'));
        expect(messages, contains('dial workstation-a: link down (relay)'));
        expect(
          messages,
          contains('dial workstation-a: route=direct-wan rtt=69ms'),
        );
        expect(
          messages.where(
            (m) => m.contains('link down') && m.contains('direct-wan'),
          ),
          isEmpty,
        );
        expect(
          messages
              .where(
                (m) => m.startsWith('dial workstation-a: route=direct-wan'),
              )
              .length,
          1,
        );
      },
    );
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
              onSubmitDialRecorderFeedback: _feedbackSubmitter(
                _FakeFeedbackService(),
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
          onSubmitFeedback: _feedbackSubmitter(feedbackService),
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
              netcheckProbe: _FakeNetcheckProbe(),
              pingProbe: _FakePingProbe(),
              tunnDial: tunnDial,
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
      expect(parseNetworkDiagnosticDeepLink('https://tunn.sh/app'), isNull);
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
