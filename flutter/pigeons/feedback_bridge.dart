import 'package:pigeon/pigeon.dart';

@ConfigurePigeon(
  PigeonOptions(
    dartOut: 'lib/core/platform/feedback_bridge.g.dart',
    swiftOut: 'ios/Runner/FeedbackBridge.g.swift',
    swiftOptions: SwiftOptions(errorClassName: 'FeedbackBridgeError'),
    kotlinOut: 'android/app/src/main/kotlin/sh/tunn/app/FeedbackBridge.g.kt',
    kotlinOptions: KotlinOptions(
      package: 'sh.tunn.app',
      errorClassName: 'FeedbackBridgeError',
    ),
    dartPackageName: 'tunn_app',
  ),
)
class BridgeFeedbackDeviceInfo {
  const BridgeFeedbackDeviceInfo({
    required this.platform,
    required this.appVersion,
    required this.buildNumber,
    required this.osVersion,
    required this.deviceModel,
  });

  final String platform;
  final String appVersion;
  final String buildNumber;
  final String osVersion;
  final String deviceModel;
}

@HostApi()
abstract class TunnFeedbackHostApi {
  BridgeFeedbackDeviceInfo getDeviceInfo();
}

@EventChannelApi(
  swiftOptions: SwiftEventChannelOptions(includeSharedClasses: false),
  kotlinOptions: KotlinEventChannelOptions(includeSharedClasses: false),
)
abstract class TunnFeedbackEventApi {
  bool screenshotEvents();
}
