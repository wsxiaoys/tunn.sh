import 'dart:async';
import 'dart:io' show Platform;

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';

/// Bridges native screenshot events (`sh.tunn.app/screenshot_events`) and
/// redacted device metadata (`sh.tunn.app/feedback_device_info`) to Dart.
///
/// Gracefully degrades on unsupported platforms (macOS, Linux, Windows, unit
/// tests) by returning an empty stream and a fallback [DeviceFeedbackInfo].
class PlatformFeedbackBridge implements ScreenshotSignal {
  PlatformFeedbackBridge({
    EventChannel? screenshotChannel,
    MethodChannel? deviceInfoChannel,
    this.isSupportedOverride,
  }) : _screenshotChannel =
           screenshotChannel ?? const EventChannel(screenshotChannelName),
       _deviceInfoChannel =
           deviceInfoChannel ?? const MethodChannel(deviceInfoChannelName);

  static const String screenshotChannelName = 'sh.tunn.app/screenshot_events';
  static const String deviceInfoChannelName = 'sh.tunn.app/feedback_device_info';

  final EventChannel _screenshotChannel;
  final MethodChannel _deviceInfoChannel;
  final bool? isSupportedOverride;

  Stream<void>? _cachedStream;

  bool get _isMobilePlatform {
    if (isSupportedOverride != null) return isSupportedOverride!;
    if (kIsWeb) return false;
    return Platform.isIOS || Platform.isAndroid;
  }

  @override
  Stream<void> get onScreenshot {
    if (!_isMobilePlatform) {
      return const Stream<void>.empty();
    }
    return _cachedStream ??= _screenshotChannel
        .receiveBroadcastStream()
        .map<void>((_) {})
        .handleError((Object _) {});
  }

  @override
  Future<DeviceFeedbackInfo> getDeviceInfo() async {
    if (!_isMobilePlatform) {
      return _fallbackInfo();
    }
    try {
      final raw = await _deviceInfoChannel.invokeMapMethod<Object?, Object?>(
        'getDeviceInfo',
      );
      if (raw == null) {
        return _fallbackInfo();
      }
      return DeviceFeedbackInfo(
        platform: _stringField(raw['platform']) ?? defaultTargetPlatform.name,
        appVersion: _stringField(raw['appVersion']) ?? '',
        buildNumber: _stringField(raw['buildNumber']) ?? '',
        osVersion: _stringField(raw['osVersion']) ?? '',
        deviceModel: _stringField(raw['deviceModel']) ?? '',
      );
    } on MissingPluginException {
      return _fallbackInfo();
    } on PlatformException {
      return _fallbackInfo();
    }
  }

  static String? _stringField(Object? value) {
    if (value is String) {
      final trimmed = value.trim();
      if (trimmed.isNotEmpty) return trimmed;
    }
    return null;
  }

  static DeviceFeedbackInfo _fallbackInfo() =>
      DeviceFeedbackInfo(platform: defaultTargetPlatform.name);
}
