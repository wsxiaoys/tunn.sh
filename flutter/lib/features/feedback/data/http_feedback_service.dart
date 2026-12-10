import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:math';
import 'dart:typed_data';

import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';

/// Zero-dependency `dart:io` [HttpClient] implementation of [FeedbackService]
/// that posts `multipart/form-data` to `https://tunn.sh/app/feedback`.
class HttpFeedbackService implements FeedbackService {
  HttpFeedbackService({
    Uri? endpoint,
    this.timeout = const Duration(seconds: 15),
  }) : endpoint = endpoint ?? defaultEndpoint;

  static final Uri defaultEndpoint = Uri.parse('https://tunn.sh/app/feedback');

  final Uri endpoint;
  final Duration timeout;

  @override
  Future<void> submit(FeedbackSubmission submission) async {
    final trimmedMessage = submission.message.trim();
    if (trimmedMessage.isEmpty) {
      throw const FeedbackException('Please enter a feedback message.');
    }

    final boundary = _generateBoundary();
    final bodyBytes = _encodeMultipart(
      boundary: boundary,
      message: trimmedMessage,
      contact: submission.contact?.trim(),
      deviceInfo: submission.deviceInfo,
      diagnostics: submission.diagnostics?.trim(),
      screenshotPngBytes: submission.screenshotPngBytes,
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
    final suffix = List<int>.generate(16, (_) => random.nextInt(16))
        .map((n) => n.toRadixString(16))
        .join();
    return '----tunnFeedbackBoundary$suffix';
  }

  static Uint8List _encodeMultipart({
    required String boundary,
    required String message,
    String? contact,
    DeviceFeedbackInfo? deviceInfo,
    String? diagnostics,
    Uint8List? screenshotPngBytes,
  }) {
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

    if (deviceInfo != null) {
      final metaMap = deviceInfo.toMetaMap(diagnostics: diagnostics);
      if (metaMap.isNotEmpty) {
        addTextField('meta', jsonEncode(metaMap));
      }
    } else if (diagnostics != null && diagnostics.isNotEmpty) {
      addTextField('meta', jsonEncode(<String, Object?>{'diagnostics': diagnostics}));
    }

    if (screenshotPngBytes != null && screenshotPngBytes.isNotEmpty) {
      builder.add(
        utf8.encode(
          '--$boundary\r\n'
          'Content-Disposition: form-data; name="screenshot"; filename="screenshot.png"\r\n'
          'Content-Type: image/png\r\n'
          '\r\n',
        ),
      );
      builder.add(screenshotPngBytes);
      builder.add(utf8.encode('\r\n'));
    }

    builder.add(utf8.encode('--$boundary--\r\n'));
    return builder.takeBytes();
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
