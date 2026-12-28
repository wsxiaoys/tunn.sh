import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/dial_recorder_feedback.dart';
import 'package:tunn_app/features/feedback/data/http_feedback_service.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_controller.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/golden_vectors.dart';
import '../../support/room_doubles.dart';

Map<String, Object?> _extractMetaJson(Uint8List multipartBody) {
  final raw = latin1.decode(multipartBody);
  const marker =
      'Content-Disposition: form-data; name="meta"\r\n'
      'Content-Type: text/plain; charset=utf-8\r\n\r\n';
  final start = raw.indexOf(marker);
  expect(start, greaterThanOrEqualTo(0), reason: 'missing meta multipart field');
  final bodyStart = start + marker.length;
  final end = raw.indexOf('\r\n--', bodyStart);
  expect(end, greaterThan(bodyStart), reason: 'unterminated meta multipart field');
  final metaText = raw.substring(bodyStart, end);
  return (jsonDecode(metaText) as Map<Object?, Object?>).cast<String, Object?>();
}

Future<RoomController> _readyRoom(List<RoomNode> nodes) async {
  final repo = InMemoryRoomRepository(paired: true);
  final client = FakeRoomClient(
    info: RoomInfo(room: 'calm-otter-42', self: 'dev', nodes: nodes),
  );
  final controller = RoomController(repo, client);
  await controller.init();
  return controller;
}

void main() {
  final doc = loadGoldenContractDoc('feedback_worker');
  final limits = (doc['limits']! as Map<Object?, Object?>)
      .cast<String, Object?>();

  group('feedback_worker.json shared contract', () {
    late HttpServer server;
    late Uri endpoint;
    Uint8List? capturedBody;
    int responseStatus = 200;
    String responseBody = '{"ok":true}';

    setUp(() async {
      capturedBody = null;
      responseStatus = 200;
      responseBody = '{"ok":true}';
      server = await HttpServer.bind(InternetAddress.loopbackIPv4, 0);
      endpoint = Uri.parse('http://127.0.0.1:${server.port}/feedback');
      server.listen((request) async {
        final builder = BytesBuilder(copy: false);
        await for (final chunk in request) {
          builder.add(chunk);
        }
        capturedBody = builder.takeBytes();
        request.response
          ..statusCode = responseStatus
          ..headers.contentType = ContentType.json
          ..write(responseBody);
        await request.response.close();
      });
    });

    tearDown(() async {
      await server.close(force: true);
    });

    test('endpoint path, limits, meta keys, and MIME allowlist match contract', () async {
      expect(doc['version'], 1);
      expect(doc['contract'], 'feedback_worker');
      expect(HttpFeedbackService.defaultEndpoint.path, doc['endpoint_path']);

      expect(maxFeedbackScreenshots, limits['max_screenshot_count']);
      expect(maxFeedbackScreenshotBytes, limits['max_screenshot_bytes']);
      expect(maxFeedbackDebugLogBytes, limits['max_log_bytes']);

      final expectedMetaKeys = (doc['meta_keys']! as List<Object?>).cast<String>();
      final metaMap = const DeviceFeedbackInfo(
        platform: 'ios',
        appVersion: '1.5.0',
        buildNumber: '42',
        osVersion: '18.2',
        deviceModel: 'iPhone16,1',
      ).toMetaMap(diagnostics: 'diag', dialProbeRounds: 1);
      expect(metaMap.keys.toSet(), expectedMetaKeys.toSet());

      final png = Uint8List.fromList(<int>[0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A]);
      final jpg = Uint8List.fromList(<int>[0xFF, 0xD8, 0xFF, 0xE0]);
      final webp = Uint8List.fromList(<int>[
        0x52, 0x49, 0x46, 0x46, 0x00, 0x00, 0x00, 0x00, 0x57, 0x45, 0x42, 0x50,
      ]);
      final service = HttpFeedbackService(endpoint: endpoint);
      await service.submit(
        FeedbackSubmission(
          message: 'All contract fields',
          contact: '@dev',
          deviceInfo: const DeviceFeedbackInfo(
            platform: 'ios',
            appVersion: '1.5.0',
            buildNumber: '42',
            osVersion: '18.2',
            deviceModel: 'iPhone16,1',
          ),
          diagnostics: 'diag line',
          dialProbeRounds: 2,
          debugLog: const DebugLogAttachment(
            fileName: 'debug.log',
            sizeBytes: 10,
            content: 'log line\n',
          ),
          screenshots: <Uint8List>[png, jpg, webp],
        ),
      );

      final raw = latin1.decode(capturedBody!);
      final fields = (doc['multipart_fields']! as List<Object?>).cast<String>();
      for (final field in fields) {
        expect(raw, contains('name="$field"'), reason: 'missing multipart field $field');
      }
      final allowedMimes = (doc['allowed_screenshot_mimes']! as Map<Object?, Object?>)
          .cast<String, Object?>();
      for (final entry in allowedMimes.entries) {
        expect(raw, contains('Content-Type: ${entry.key}'));
        expect(raw, contains('.${entry.value}"'));
      }
      final encodedMeta = _extractMetaJson(capturedBody!);
      expect(encodedMeta.keys.toSet(), expectedMetaKeys.toSet());
      expect(encodedMeta['dialProbeRounds'], 2);
    });

    test('parses every contract error envelope status/body cleanly', () async {
      final responses = (doc['responses']! as Map<Object?, Object?>)
          .cast<String, Object?>();
      final errors = (responses['errors']! as List<Object?>)
          .map((e) => (e! as Map<Object?, Object?>).cast<String, Object?>())
          .toList();
      final service = HttpFeedbackService(endpoint: endpoint);

      for (final row in errors) {
        final name = row['name']! as String;
        final status = row['status']! as int;
        final wire = (row['wire']! as Map<Object?, Object?>).cast<String, Object?>();
        responseStatus = status;
        responseBody = jsonEncode(wire);

        await expectLater(
          () => service.submit(const FeedbackSubmission(message: 'test')),
          throwsA(
            isA<FeedbackException>().having((e) => e.statusCode, 'statusCode', status),
          ),
          reason: 'responses.errors/$name',
        );
      }
    });

    test('DialRecorderController emits structured meta.dialProbeRounds for 0-round and multi-round runs', () async {
      final service = HttpFeedbackService(endpoint: endpoint);
      final pingProbe = FakePingProbe(
        onRun: (target) => PingResult(
          target: target,
          verdict: 'direct',
          routes: const <PingRouteResult>[],
        ),
      );

      // Case 1: 0 online nodes -> 0 rounds -> meta.dialProbeRounds == 0
      final emptyRoomController = await _readyRoom(const <RoomNode>[]);
      addTearDown(emptyRoomController.dispose);

      final debugLogStore = DebugLogStore.mock(enabled: true);
      addTearDown(debugLogStore.dispose);

      final emptyRecorder = DialRecorderController(
        roomController: emptyRoomController,
        netcheckProbe: FakeNetcheckProbe(),
        pingProbe: pingProbe,
        debugLogStore: debugLogStore,
        onSubmitFeedback: (payload) => submitDialRecorderFeedback(
          payload: payload,
          feedbackService: service,
        ),
        setWakelock: (_) async {},
        autoShareFeedback: false,
      );
      addTearDown(emptyRecorder.dispose);

      await emptyRecorder.start();
      expect(emptyRecorder.round, 0);
      await emptyRecorder.shareFeedback();

      expect(capturedBody, isNotNull);
      final emptyMeta = _extractMetaJson(capturedBody!);
      expect(emptyMeta['dialProbeRounds'], 0);

      // Case 2: 1 online node -> 1 round -> meta.dialProbeRounds == 1
      capturedBody = null;
      final onlineRoomController = await _readyRoom(const <RoomNode>[
        RoomNode(
          name: 'workstation-a',
          status: NodeStatus.online,
          platform: 'linux/amd64',
        ),
      ]);
      addTearDown(onlineRoomController.dispose);

      final onlineRecorder = DialRecorderController(
        roomController: onlineRoomController,
        netcheckProbe: FakeNetcheckProbe(),
        pingProbe: pingProbe,
        debugLogStore: debugLogStore,
        onSubmitFeedback: (payload) => submitDialRecorderFeedback(
          payload: payload,
          feedbackService: service,
        ),
        setWakelock: (_) async {},
        autoShareFeedback: true,
      );
      addTearDown(onlineRecorder.dispose);

      await onlineRecorder.start();
      expect(onlineRecorder.round, 1);
      expect(capturedBody, isNotNull);
      final onlineMeta = _extractMetaJson(capturedBody!);
      expect(onlineMeta['dialProbeRounds'], 1);
    });
  });
}
