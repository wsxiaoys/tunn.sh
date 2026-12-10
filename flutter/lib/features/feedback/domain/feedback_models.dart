import 'dart:convert';

import 'package:flutter/foundation.dart';

/// Redacted device and app metadata attached to a feedback report when the
/// user opts in to diagnostics. Never includes terminal contents, room IDs,
/// IPs, or cryptographic keys.
@immutable
class DeviceFeedbackInfo {
  const DeviceFeedbackInfo({
    required this.platform,
    this.appVersion = '',
    this.buildNumber = '',
    this.osVersion = '',
    this.deviceModel = '',
  });

  final String platform;
  final String appVersion;
  final String buildNumber;
  final String osVersion;
  final String deviceModel;

  Map<String, Object?> toMetaMap({String? diagnostics}) {
    final map = <String, Object?>{};
    if (platform.trim().isNotEmpty) map['platform'] = platform.trim();
    if (appVersion.trim().isNotEmpty) map['appVersion'] = appVersion.trim();
    if (buildNumber.trim().isNotEmpty) map['buildNumber'] = buildNumber.trim();
    if (osVersion.trim().isNotEmpty) map['osVersion'] = osVersion.trim();
    if (deviceModel.trim().isNotEmpty) map['deviceModel'] = deviceModel.trim();
    final trimmedDiag = diagnostics?.trim() ?? '';
    if (trimmedDiag.isNotEmpty) map['diagnostics'] = trimmedDiag;
    return map;
  }

  /// Human-readable preview of the exact metadata that will be sent when
  /// "Include diagnostics" is enabled.
  String formatDiagnosticsPreview({String? diagnostics}) {
    final map = toMetaMap(diagnostics: diagnostics);
    return const JsonEncoder.withIndent('  ').convert(map);
  }

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is DeviceFeedbackInfo &&
          platform == other.platform &&
          appVersion == other.appVersion &&
          buildNumber == other.buildNumber &&
          osVersion == other.osVersion &&
          deviceModel == other.deviceModel;

  @override
  int get hashCode =>
      Object.hash(platform, appVersion, buildNumber, osVersion, deviceModel);
}

/// Maximum number of screenshots attached to a single feedback submission.
const int maxFeedbackScreenshots = 4;

/// Maximum size in bytes for a single feedback screenshot (2 MiB).
const int maxFeedbackScreenshotBytes = 2 * 1024 * 1024;

/// Payload submitted to the feedback relay.
@immutable
class FeedbackSubmission {
  const FeedbackSubmission({
    required this.message,
    this.contact,
    this.deviceInfo,
    this.diagnostics,
    this.screenshots = const <Uint8List>[],
  });

  final String message;
  final String? contact;
  final DeviceFeedbackInfo? deviceInfo;
  final String? diagnostics;
  final List<Uint8List> screenshots;
}
