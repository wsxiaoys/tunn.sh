import 'dart:convert';

import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_redactor.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/room/domain/dial_recorder.dart';

/// Redacts and submits a [DialRecorderFeedbackPayload] via [feedbackService],
/// optionally attaching device metadata from [screenshotSignal].
Future<void> submitDialRecorderFeedback({
  required DialRecorderFeedbackPayload payload,
  required FeedbackService feedbackService,
  ScreenshotSignal? screenshotSignal,
}) async {
  DeviceFeedbackInfo? deviceInfo;
  if (screenshotSignal != null) {
    try {
      deviceInfo = await screenshotSignal.getDeviceInfo();
    } catch (_) {
      deviceInfo = null;
    }
  }

  final redactor = FeedbackRedactor(knownNodes: payload.knownNodes);
  final redactedDiagnostics = redactor.redact(payload.diagnostics);
  final submission = FeedbackSubmission(
    message: payload.message,
    deviceInfo: deviceInfo,
    diagnostics: redactedDiagnostics,
    debugLog: buildRedactedFeedbackDebugLogAttachment(
      fileName: payload.debugLogFileName,
      rawContent: payload.debugLogContent,
      redactor: redactor,
    ),
    dialProbeRounds: payload.dialProbeRounds,
  );

  await feedbackService.submit(submission);
}

/// Redacts [rawContent] and tail-truncates it on a valid UTF-8 boundary so the
/// resulting attachment fits within [maxFeedbackDebugLogBytes].
DebugLogAttachment? buildRedactedFeedbackDebugLogAttachment({
  required String? fileName,
  required String? rawContent,
  required FeedbackRedactor redactor,
}) {
  if (fileName == null || fileName.isEmpty) return null;
  if (rawContent == null || rawContent.isEmpty) return null;
  final redactedContent = redactor.redact(rawContent);
  final rawBytes = utf8.encode(redactedContent);
  if (rawBytes.length <= maxFeedbackDebugLogBytes) {
    return DebugLogAttachment(
      fileName: fileName,
      sizeBytes: rawBytes.length,
      content: redactedContent,
    );
  }
  var start = rawBytes.length - maxFeedbackDebugLogBytes;
  while (start < rawBytes.length && (rawBytes[start] & 0xC0) == 0x80) {
    start++;
  }
  final tailBytes = rawBytes.sublist(start);
  final truncated = utf8.decode(tailBytes, allowMalformed: true);
  final finalBytes = utf8.encode(truncated);
  return DebugLogAttachment(
    fileName: fileName,
    sizeBytes: finalBytes.length,
    content: truncated,
  );
}
