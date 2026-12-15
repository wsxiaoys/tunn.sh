import 'dart:async';

import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';

class FakeScreenshotSignal implements ScreenshotSignal {
  FakeScreenshotSignal({this.deviceInfo = defaultDeviceInfo});

  static const DeviceFeedbackInfo defaultDeviceInfo = DeviceFeedbackInfo(
    platform: 'ios',
    appVersion: '1.5.0',
    buildNumber: '39',
    osVersion: '18.2',
    deviceModel: 'iPhone16,1',
  );

  final DeviceFeedbackInfo deviceInfo;
  final StreamController<void> _controller = StreamController<void>.broadcast();

  void emitScreenshot() => _controller.add(null);

  Future<void> dispose() => _controller.close();

  @override
  Stream<void> get onScreenshot => _controller.stream;

  @override
  Future<DeviceFeedbackInfo> getDeviceInfo() async => deviceInfo;
}

class FakeFeedbackService implements FeedbackService {
  FakeFeedbackService({this.errorToThrow});

  final List<FeedbackSubmission> submissions = <FeedbackSubmission>[];
  Object? errorToThrow;

  @override
  Future<void> submit(FeedbackSubmission submission) async {
    if (errorToThrow != null) {
      throw errorToThrow!;
    }
    submissions.add(submission);
  }
}
