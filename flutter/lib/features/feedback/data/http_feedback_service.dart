import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:math';
import 'dart:typed_data';

import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_redactor.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';

/// Zero-dependency `dart:io` [HttpClient] implementation of [FeedbackService]
/// that posts `multipart/form-data` to `https://app.tunn.sh/feedback`.
class HttpFeedbackService implements FeedbackService {
  HttpFeedbackService({
    Uri? endpoint,
    this.timeout = const Duration(seconds: 15),
  }) : endpoint = endpoint ?? defaultEndpoint;

  static final Uri defaultEndpoint = Uri.parse(
    'https://app.tunn.sh/feedback',
  );

  final Uri endpoint;
  final Duration timeout;

  @override
  Future<void> submit(FeedbackSubmission submission) async {
    final trimmedMessage = submission.message.trim();
    if (trimmedMessage.isEmpty && submission.screenshots.isEmpty) {
      throw const FeedbackException(
        'Please enter feedback or attach a screenshot.',
      );
    }

    final boundary = _generateBoundary();
    final bodyBytes = _encodeMultipart(
      boundary: boundary,
      message: trimmedMessage,
      contact: submission.contact?.trim(),
      deviceInfo: submission.deviceInfo,
      diagnostics: submission.diagnostics?.trim(),
      debugLog: submission.debugLog,
      screenshots: submission.screenshots,
      dialProbeRounds: submission.dialProbeRounds,
    );

    final client = HttpClient()..connectionTimeout = timeout;
    try {
      final request = await client.postUrl(endpoint).timeout(timeout);
      request.headers.set(
        HttpHeaders.contentTypeHeader,
        'multipart/form-data; boundary=$boundary',
      );
      request.contentLength = bodyBytes.length;
      request.add(bodyBytes);

      final response = await request.close().timeout(timeout);
      final responseBody = await utf8.decodeStream(response).timeout(timeout);

      if (response.statusCode >= 200 && response.statusCode < 300) {
        return;
      }

      throw FeedbackException(
        _errorMessageForStatus(response.statusCode, responseBody),
        statusCode: response.statusCode,
      );
    } on FeedbackException {
      rethrow;
    } on TimeoutException {
      throw const FeedbackException(
        'Feedback request timed out. Please try again.',
      );
    } on SocketException catch (error) {
      throw FeedbackException('Network error: ${error.message}');
    } on HttpException catch (error) {
      throw FeedbackException('HTTP error: ${error.message}');
    } finally {
      client.close(force: true);
    }
  }

  static String _generateBoundary() {
    final random = Random();
    final suffix = List<int>.generate(
      16,
      (_) => random.nextInt(16),
    ).map((n) => n.toRadixString(16)).join();
    return '----tunnFeedbackBoundary$suffix';
  }

  static Uint8List _encodeMultipart({
    required String boundary,
    required String message,
    String? contact,
    DeviceFeedbackInfo? deviceInfo,
    String? diagnostics,
    DebugLogAttachment? debugLog,
    List<Uint8List> screenshots = const <Uint8List>[],
    int? dialProbeRounds,
  }) {
    final redactor = FeedbackRedactor();
    final redactedDiagnostics =
        diagnostics != null && diagnostics.isNotEmpty
        ? redactor.redact(diagnostics)
        : diagnostics;
    final builder = BytesBuilder(copy: false);

    void addTextField(String name, String value) {
      builder.add(
        utf8.encode(
          '--$boundary\r\n'
          'Content-Disposition: form-data; name="$name"\r\n'
          'Content-Type: text/plain; charset=utf-8\r\n'
          '\r\n'
          '$value\r\n',
        ),
      );
    }

    addTextField('message', message);

    if (contact != null && contact.isNotEmpty) {
      addTextField('contact', contact);
    }

    final Map<String, Object?> metaMap;
    if (deviceInfo != null) {
      metaMap = deviceInfo.toMetaMap(
        diagnostics: redactedDiagnostics,
        dialProbeRounds: dialProbeRounds,
      );
    } else {
      metaMap = <String, Object?>{
        if (redactedDiagnostics != null && redactedDiagnostics.isNotEmpty)
          'diagnostics': redactedDiagnostics,
        if (dialProbeRounds != null && dialProbeRounds >= 0)
          'dialProbeRounds': dialProbeRounds,
      };
    }
    if (metaMap.isNotEmpty) {
      addTextField('meta', jsonEncode(metaMap));
    }

    var fileIndex = 0;
    for (final bytes in screenshots) {
      if (bytes.isEmpty) continue;
      if (fileIndex >= maxFeedbackScreenshots) break;
      fileIndex++;
      final format = _detectImageFormat(bytes);
      builder.add(
        utf8.encode(
          '--$boundary\r\n'
          'Content-Disposition: form-data; name="screenshot"; '
          'filename="screenshot-$fileIndex.${format.ext}"\r\n'
          'Content-Type: ${format.mime}\r\n'
          '\r\n',
        ),
      );
      builder.add(bytes);
      builder.add(utf8.encode('\r\n'));
    }

    if (debugLog != null && debugLog.content.isNotEmpty) {
      final redactedLog = redactor.redact(debugLog.content);
      final logBytes = _tailTruncateUtf8(
        utf8.encode(redactedLog),
        maxFeedbackDebugLogBytes,
      );
      builder.add(
        utf8.encode(
          '--$boundary\r\n'
          'Content-Disposition: form-data; name="log"; filename="debug.log"\r\n'
          'Content-Type: text/plain; charset=utf-8\r\n'
          '\r\n',
        ),
      );
      builder.add(logBytes);
      builder.add(utf8.encode('\r\n'));
    }

    builder.add(utf8.encode('--$boundary--\r\n'));
    return builder.takeBytes();
  }

  /// Keeps at most the last [maxBytes] of valid UTF-8 [bytes], advancing past
  /// any leading UTF-8 continuation bytes (`10xxxxxx`) so multi-byte code
  /// points are never split mid-sequence.
  static List<int> _tailTruncateUtf8(List<int> bytes, int maxBytes) {
    if (bytes.length <= maxBytes) {
      return bytes;
    }
    var start = bytes.length - maxBytes;
    while (start < bytes.length && (bytes[start] & 0xC0) == 0x80) {
      start++;
    }
    return bytes.sublist(start);
  }

  static ({String mime, String ext}) _detectImageFormat(Uint8List bytes) {
    if (bytes.length >= 3 &&
        bytes[0] == 0xFF &&
        bytes[1] == 0xD8 &&
        bytes[2] == 0xFF) {
      return (mime: 'image/jpeg', ext: 'jpg');
    }
    if (bytes.length >= 12 &&
        bytes[0] == 0x52 &&
        bytes[1] == 0x49 &&
        bytes[2] == 0x46 &&
        bytes[3] == 0x46 &&
        bytes[8] == 0x57 &&
        bytes[9] == 0x45 &&
        bytes[10] == 0x42 &&
        bytes[11] == 0x50) {
      return (mime: 'image/webp', ext: 'webp');
    }
    return (mime: 'image/png', ext: 'png');
  }

  static String _errorMessageForStatus(int statusCode, String body) {
    final parsedError = _extractServerError(body);
    if (statusCode == 413) {
      return parsedError ?? 'Screenshot is too large (max 2 MiB).';
    }
    if (statusCode == 503) {
      return 'Feedback service is temporarily unavailable.';
    }
    if (parsedError != null && parsedError.isNotEmpty) {
      return 'Could not send feedback ($statusCode): $parsedError';
    }
    return 'Could not send feedback (HTTP $statusCode).';
  }

  static String? _extractServerError(String body) {
    if (body.trim().isEmpty) return null;
    try {
      final decoded = jsonDecode(body);
      if (decoded is Map<String, Object?>) {
        final err = decoded['error'];
        if (err is String && err.trim().isNotEmpty) {
          return err.trim();
        }
      }
    } catch (_) {
      // Ignore non-JSON error responses.
    }
    return null;
  }
}
