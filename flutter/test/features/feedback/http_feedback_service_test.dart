import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/feedback/data/http_feedback_service.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';

void main() {
  group('HttpFeedbackService', () {
    late HttpServer server;
    late Uri endpoint;
    String? capturedContentType;
    Uint8List? capturedBody;
    int responseStatus = 200;
    String responseBody = '{"ok":true}';

    setUp(() async {
      capturedContentType = null;
      capturedBody = null;
      responseStatus = 200;
      responseBody = '{"ok":true}';

      server = await HttpServer.bind(InternetAddress.loopbackIPv4, 0);
      endpoint = Uri.parse('http://127.0.0.1:${server.port}/feedback');
      server.listen((request) async {
        capturedContentType = request.headers.value(
          HttpHeaders.contentTypeHeader,
        );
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

    test('defaultEndpoint points at https://app.tunn.sh/feedback', () {
      expect(
        HttpFeedbackService.defaultEndpoint.toString(),
        'https://app.tunn.sh/feedback',
      );
    });

    test(
      'encodes multipart message, contact, meta, and multiple screenshots on 200',
      () async {
        final service = HttpFeedbackService(endpoint: endpoint);
        final pngBytes = Uint8List.fromList(<int>[
          0x89,
          0x50,
          0x4E,
          0x47,
          0x0D,
          0x0A,
          0x1A,
          0x0A,
          0x00,
          0x01,
          0x02,
        ]);
        final jpgBytes = Uint8List.fromList(<int>[
          0xFF,
          0xD8,
          0xFF,
          0xE0,
          0x00,
          0x10,
          0x4A,
          0x46,
        ]);

        await service.submit(
          FeedbackSubmission(
            message: '  Terminal scroll jumped on reconnect  ',
            contact: '  @dev  ',
            deviceInfo: const DeviceFeedbackInfo(
              platform: 'ios',
              appVersion: '1.5.0',
              buildNumber: '39',
              osVersion: '18.2',
              deviceModel: 'iPhone16,1',
            ),
            diagnostics: 'room=ready, nodes=2/2 online',
            screenshots: <Uint8List>[pngBytes, jpgBytes],
          ),
        );

        expect(capturedContentType, isNotNull);
        expect(
          capturedContentType,
          startsWith('multipart/form-data; boundary='),
        );
        expect(capturedBody, isNotNull);

        final raw = latin1.decode(capturedBody!);
        expect(raw, contains('name="message"'));
        expect(raw, contains('Terminal scroll jumped on reconnect'));
        expect(raw, contains('name="contact"'));
        expect(raw, contains('@dev'));
        expect(raw, contains('name="meta"'));
        expect(raw, contains('"platform":"ios"'));
        expect(raw, contains('"appVersion":"1.5.0"'));
        expect(raw, contains('"buildNumber":"39"'));
        expect(raw, contains('"osVersion":"18.2"'));
        expect(raw, contains('"deviceModel":"iPhone16,1"'));
        expect(raw, contains('"diagnostics":"room=ready, nodes=2/2 online"'));
        expect(raw, contains('name="screenshot"; filename="screenshot-1.png"'));
        expect(raw, contains('Content-Type: image/png'));
        expect(raw, contains('name="screenshot"; filename="screenshot-2.jpg"'));
        expect(raw, contains('Content-Type: image/jpeg'));

        // Verify exact raw image bytes appear verbatim in the multipart body.
        expect(raw, contains(latin1.decode(pngBytes)));
        expect(raw, contains(latin1.decode(jpgBytes)));
        expect(raw, isNot(contains('name="log"')));
      },
    );

    test(
      'includes multipart log part when submission.debugLog is set',
      () async {
        final service = HttpFeedbackService(endpoint: endpoint);
        const logContent =
            '14:21:03.104 INF dial: start target=workstation-a\n'
            '14:21:03.719 INF upgrade: peer-relay active';

        await service.submit(
          const FeedbackSubmission(
            message: 'Attached log',
            debugLog: DebugLogAttachment(
              fileName: 'debug.log',
              sizeBytes: 94,
              content: logContent,
            ),
          ),
        );

        expect(capturedBody, isNotNull);
        final raw = utf8.decode(capturedBody!);
        expect(
          raw,
          contains(
            'Content-Disposition: form-data; name="log"; filename="debug.log"',
          ),
        );
        expect(raw, contains('Content-Type: text/plain; charset=utf-8'));
        expect(raw, contains(logContent));
      },
    );

    test(
      'tail-truncates debug log cleanly to 1 MiB when content exceeds limit',
      () async {
        final service = HttpFeedbackService(endpoint: endpoint);
        // Build content > 1 MiB with a distinct prefix, multi-byte UTF-8
        // boundary characters, and a distinct tail sentinel.
        const headMarker = 'HEAD_MARKER_SHOULD_BE_DROPPED\n';
        const tailMarker = '\nTAIL_MARKER_MUST_BE_KEPT';
        final filler = 'é' * 600000; // 1,200,000 UTF-8 bytes (> 1 MiB)
        final content = '$headMarker$filler$tailMarker';

        await service.submit(
          FeedbackSubmission(
            message: 'Large log',
            debugLog: DebugLogAttachment(
              fileName: 'debug.log',
              sizeBytes: utf8.encode(content).length,
              content: content,
            ),
          ),
        );

        expect(capturedBody, isNotNull);
        // Must decode cleanly as valid UTF-8 (no split multi-byte char).
        final raw = utf8.decode(capturedBody!);
        expect(raw, contains('name="log"; filename="debug.log"'));
        expect(raw, isNot(contains('HEAD_MARKER_SHOULD_BE_DROPPED')));
        expect(raw, contains('TAIL_MARKER_MUST_BE_KEPT'));

        // Extract the log part payload and confirm it is <= 1 MiB.
        const header =
            'Content-Disposition: form-data; name="log"; filename="debug.log"\r\n'
            'Content-Type: text/plain; charset=utf-8\r\n\r\n';
        final start = raw.indexOf(header) + header.length;
        final end = raw.indexOf('\r\n--', start);
        final logPartBytes = utf8.encode(raw.substring(start, end));
        expect(
          logPartBytes.length,
          lessThanOrEqualTo(maxFeedbackDebugLogBytes),
        );
        expect(logPartBytes.length, greaterThan(maxFeedbackDebugLogBytes - 4));
      },
    );

    test('throws FeedbackException on 400 with server error message', () async {
      responseStatus = 400;
      responseBody = '{"error":"message is required"}';
      final service = HttpFeedbackService(endpoint: endpoint);

      await expectLater(
        () => service.submit(const FeedbackSubmission(message: 'hello')),
        throwsA(
          isA<FeedbackException>()
              .having((e) => e.statusCode, 'statusCode', 400)
              .having(
                (e) => e.message,
                'message',
                contains('message is required'),
              ),
        ),
      );
    });

    test('throws FeedbackException on 413 payload too large', () async {
      responseStatus = 413;
      responseBody = '{"error":"screenshot exceeds 2 MiB limit"}';
      final service = HttpFeedbackService(endpoint: endpoint);

      await expectLater(
        () => service.submit(const FeedbackSubmission(message: 'hello')),
        throwsA(
          isA<FeedbackException>()
              .having((e) => e.statusCode, 'statusCode', 413)
              .having((e) => e.message, 'message', contains('2 MiB')),
        ),
      );
    });

    test('throws FeedbackException on 503 service unavailable', () async {
      responseStatus = 503;
      responseBody = '{"error":"feedback endpoint not configured"}';
      final service = HttpFeedbackService(endpoint: endpoint);

      await expectLater(
        () => service.submit(const FeedbackSubmission(message: 'hello')),
        throwsA(
          isA<FeedbackException>()
              .having((e) => e.statusCode, 'statusCode', 503)
              .having(
                (e) => e.message,
                'message',
                contains('temporarily unavailable'),
              ),
        ),
      );
    });

    test('rejects blank message without hitting network', () async {
      final service = HttpFeedbackService(endpoint: endpoint);
      await expectLater(
        () => service.submit(const FeedbackSubmission(message: '   ')),
        throwsA(isA<FeedbackException>()),
      );
      expect(capturedBody, isNull);
    });
  });
}
