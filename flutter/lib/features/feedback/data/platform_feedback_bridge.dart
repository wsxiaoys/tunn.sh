import 'dart:async';
import 'dart:io' show Platform;

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/platform/feedback_bridge.g.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';

/// Bridges native screenshot events and redacted device metadata to Dart via
/// Pigeon's `TunnFeedbackHostApi` and `TunnFeedbackEventApi`.
///
/// Gracefully degrades on unsupported platforms (macOS, Linux, Windows, unit
/// tests) by returning an empty stream and a fallback [DeviceFeedbackInfo].
class PlatformFeedbackBridge implements ScreenshotSignal {
  PlatformFeedbackBridge({
    TunnFeedbackHostApi? hostApi,
    Stream<bool> Function()? screenshotStreamFactory,
    this.isSupportedOverride,
  }) : _hostApi = hostApi ?? TunnFeedbackHostApi(),
       _screenshotStreamFactory = screenshotStreamFactory ?? screenshotEvents;

  final TunnFeedbackHostApi _hostApi;
  final Stream<bool> Function() _screenshotStreamFactory;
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
    return _cachedStream ??= _screenshotStreamFactory()
        .map<void>((_) {})
        .handleError((Object _) {});
  }

  @override
  Future<DeviceFeedbackInfo> getDeviceInfo() async {
    if (!_isMobilePlatform) {
      return _fallbackInfo();
    }
    try {
      final info = await _hostApi.getDeviceInfo();
      return DeviceFeedbackInfo(
        platform: _nonEmpty(info.platform) ?? defaultTargetPlatform.name,
        appVersion: _nonEmpty(info.appVersion) ?? '',
        buildNumber: _nonEmpty(info.buildNumber) ?? '',
        osVersion: _nonEmpty(info.osVersion) ?? '',
        deviceModel: _nonEmpty(info.deviceModel) ?? '',
      );
    } on MissingPluginException {
      return _fallbackInfo();
    } on PlatformException {
      return _fallbackInfo();
    }
  }

  static String? _nonEmpty(String value) {
    final trimmed = value.trim();
    return trimmed.isEmpty ? null : trimmed;
  }

  static DeviceFeedbackInfo _fallbackInfo() =>
      DeviceFeedbackInfo(platform: defaultTargetPlatform.name);
}
