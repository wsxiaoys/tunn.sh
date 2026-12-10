import 'package:tunn_app/features/feedback/domain/feedback_models.dart';

/// Error thrown when submitting feedback fails.
class FeedbackException implements Exception {
  const FeedbackException(this.message, {this.statusCode});

  final String message;
  final int? statusCode;

  @override
  String toString() => message;
}

/// Uploads user feedback submissions to the backend relay.
abstract class FeedbackService {
  Future<void> submit(FeedbackSubmission submission);
}

/// Platform signal for system screenshots and redacted device metadata.
abstract class ScreenshotSignal {
  Stream<void> get onScreenshot;
  Future<DeviceFeedbackInfo> getDeviceInfo();
}
