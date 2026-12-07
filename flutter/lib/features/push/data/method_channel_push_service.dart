import 'dart:async';

import 'package:conduit/features/push/domain/push_models.dart';
import 'package:conduit/features/push/domain/push_service.dart';
import 'package:flutter/services.dart';

/// Default `sh.tunn/push` MethodChannel name hosted by `Runner/AppDelegate.swift`.
const String tunnPushChannelName = 'sh.tunn/push';

/// MethodChannel implementation of [PushService] targeting `sh.tunn/push`.
///
/// Missing-plugin errors (e.g. on macOS desktop or headless tests) degrade
/// gracefully to no-op defaults so desktop builds keep working without any
/// desktop notification plumbing.
class MethodChannelPushService implements PushService {
  MethodChannelPushService({MethodChannel? channel})
    : _channel = channel ?? const MethodChannel(tunnPushChannelName) {
    _channel.setMethodCallHandler(_handleNativeCall);
  }

  final MethodChannel _channel;
  final StreamController<PushTokenEvent> _tokenController =
      StreamController<PushTokenEvent>.broadcast();
  final StreamController<PushTapPayload> _tapController =
      StreamController<PushTapPayload>.broadcast();
  final StreamController<PushAlertDismissEvent> _dismissController =
      StreamController<PushAlertDismissEvent>.broadcast();
  final StreamController<LiveActivityTokenEvent> _liveActivityTokenController =
      StreamController<LiveActivityTokenEvent>.broadcast();
  final StreamController<String> _deepLinkController =
      StreamController<String>.broadcast();
  bool _disposed = false;

  @override
  Stream<PushTokenEvent> get onToken => _tokenController.stream;

  @override
  Stream<PushTapPayload> get onNotificationTap => _tapController.stream;

  @override
  Stream<PushAlertDismissEvent> get onAlertDismiss => _dismissController.stream;

  @override
  Stream<LiveActivityTokenEvent> get onLiveActivityToken =>
      _liveActivityTokenController.stream;

  @override
  Stream<String> get onDeepLink => _deepLinkController.stream;

  Future<Object?> _handleNativeCall(MethodCall call) async {
    if (_disposed) return null;
    switch (call.method) {
      case 'onToken':
        final event = PushTokenEvent.fromWire(call.arguments);
        if (event != null && !_tokenController.isClosed) {
          _tokenController.add(event);
        }
      case 'onNotificationTap':
        final payload = PushTapPayload.fromWire(call.arguments);
        if (payload != null && !_tapController.isClosed) {
          _tapController.add(payload);
        }
      case 'onAlertDismiss':
        final event = PushAlertDismissEvent.fromWire(call.arguments);
        if (event != null &&
            !_dismissController.isClosed &&
            _dismissController.hasListener) {
          _dismissController.add(event);
          return true;
        }
        return false;
      case 'onLiveActivityToken':
        final event = LiveActivityTokenEvent.fromWire(call.arguments);
        if (event != null && !_liveActivityTokenController.isClosed) {
          _liveActivityTokenController.add(event);
        }
      case 'onDeepLink':
        final raw = call.arguments;
        final uri = raw is String
            ? raw.trim()
            : raw is Map && raw['url'] is String
            ? (raw['url'] as String).trim()
            : '';
        if (uri.isNotEmpty && !_deepLinkController.isClosed) {
          _deepLinkController.add(uri);
        }
    }
    return null;
  }

  @override
  Future<PushPermissionResult> requestPermission() async {
    try {
      final raw = await _channel.invokeMethod<Object?>('requestPermission');
      return PushPermissionResult.fromWire(raw);
    } on MissingPluginException {
      return const PushPermissionResult(
        granted: false,
        status: PushAuthorizationStatus.unknown,
      );
    } on PlatformException {
      return const PushPermissionResult(
        granted: false,
        status: PushAuthorizationStatus.unknown,
      );
    }
  }

  @override
  Future<PushStatus> getStatus() async {
    try {
      final raw = await _channel.invokeMethod<Object?>('getStatus');
      return PushStatus.fromWire(raw);
    } on MissingPluginException {
      return const PushStatus(status: PushAuthorizationStatus.unknown);
    } on PlatformException {
      return const PushStatus(status: PushAuthorizationStatus.unknown);
    }
  }

  @override
  Future<PushTapPayload?> getInitialNotification() async {
    try {
      final raw = await _channel.invokeMethod<Object?>(
        'getInitialNotification',
      );
      return PushTapPayload.fromWire(raw);
    } on MissingPluginException {
      return null;
    } on PlatformException {
      return null;
    }
  }

  @override
  Future<bool> syncSharedPushKeychain({
    required String x25519PrivHex,
    required String roomId,
    required Map<String, String> nodes,
  }) async {
    try {
      final ok = await _channel.invokeMethod<bool>('syncSharedPushKeychain', {
        'x25519_priv': x25519PrivHex,
        'room_id': roomId,
        'nodes': nodes,
      });
      return ok == true;
    } on MissingPluginException {
      return false;
    } on PlatformException {
      return false;
    }
  }

  @override
  Future<bool> clearSharedPushKeychain() async {
    try {
      final ok = await _channel.invokeMethod<bool>('clearSharedPushKeychain');
      return ok == true;
    } on MissingPluginException {
      return false;
    } on PlatformException {
      return false;
    }
  }

  @override
  Future<void> clearDeliveredNotifications({String? node, String? tab}) async {
    final args = <String, String>{
      if (node != null && node.isNotEmpty) 'node': node,
      if (tab != null && tab.isNotEmpty) 'tab': tab,
    };
    try {
      await _channel.invokeMethod<void>(
        'clearDeliveredNotifications',
        args.isEmpty ? null : args,
      );
    } on MissingPluginException {
      // No-op on non-iOS platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<void> clearBadge() async {
    try {
      await _channel.invokeMethod<void>('clearBadge');
    } on MissingPluginException {
      // No-op on non-iOS platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<bool> openSystemSettings() async {
    try {
      final opened = await _channel.invokeMethod<bool>('openSettings');
      return opened == true;
    } on MissingPluginException {
      return false;
    } on PlatformException {
      return false;
    }
  }

  @override
  Future<List<DeliveredPushAlert>> drainDeliveredAlerts() async {
    try {
      final raw = await _channel.invokeMethod<List<Object?>>(
        'drainDeliveredAlerts',
      );
      if (raw == null || raw.isEmpty) return const <DeliveredPushAlert>[];
      final alerts = <DeliveredPushAlert>[];
      for (final item in raw) {
        final parsed = DeliveredPushAlert.fromWire(item);
        if (parsed != null) {
          alerts.add(parsed);
        }
      }
      return alerts;
    } on MissingPluginException {
      return const <DeliveredPushAlert>[];
    } on PlatformException {
      return const <DeliveredPushAlert>[];
    }
  }

  @override
  Future<List<PushAlertDismissEvent>> drainDismissedAlerts() async {
    try {
      final raw = await _channel.invokeMethod<List<Object?>>(
        'drainDismissedAlerts',
      );
      if (raw == null || raw.isEmpty) return const <PushAlertDismissEvent>[];
      final events = <PushAlertDismissEvent>[];
      for (final item in raw) {
        final parsed = PushAlertDismissEvent.fromWire(item);
        if (parsed != null) {
          events.add(parsed);
        }
      }
      return events;
    } on MissingPluginException {
      return const <PushAlertDismissEvent>[];
    } on PlatformException {
      return const <PushAlertDismissEvent>[];
    }
  }

  @override
  Future<void> reconcileDeliveredNotifications({
    required String roomId,
    required Set<String> onlineNodes,
    required Set<String> activeAlertIds,
  }) async {
    if (roomId.isEmpty || onlineNodes.isEmpty) return;
    final sortedNodes = onlineNodes.toList()..sort();
    final sortedAlerts = activeAlertIds.toList()..sort();
    try {
      await _channel.invokeMethod<void>(
        'reconcileDeliveredNotifications',
        <String, Object?>{
          'room': roomId,
          'online_nodes': sortedNodes,
          'active_alert_ids': sortedAlerts,
        },
      );
    } on MissingPluginException {
      // No-op on non-iOS platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<bool> isLiveActivitySupported() async {
    try {
      final supported = await _channel.invokeMethod<bool>(
        'isLiveActivitySupported',
      );
      return supported == true;
    } on MissingPluginException {
      return false;
    } on PlatformException {
      return false;
    }
  }

  @override
  Future<void> setLiveActivityEnabled(bool enabled) async {
    try {
      await _channel.invokeMethod<void>('setLiveActivityEnabled', {
        'enabled': enabled,
      });
    } on MissingPluginException {
      // No-op on unsupported platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<void> syncLiveActivity(LiveActivityCounts counts) async {
    try {
      await _channel.invokeMethod<void>('syncLiveActivity', counts.toWire());
    } on MissingPluginException {
      // No-op on unsupported platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<void> endLiveActivity({bool dismissImmediately = false}) async {
    try {
      await _channel.invokeMethod<void>('endLiveActivity', {
        'dismiss_immediately': dismissImmediately,
      });
    } on MissingPluginException {
      // No-op on unsupported platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<String?> getInitialDeepLink() async {
    try {
      final raw = await _channel.invokeMethod<String>('getInitialDeepLink');
      final trimmed = raw?.trim();
      return trimmed != null && trimmed.isNotEmpty ? trimmed : null;
    } on MissingPluginException {
      return null;
    } on PlatformException {
      return null;
    }
  }

  @override
  void dispose() {
    if (_disposed) return;
    _disposed = true;
    _channel.setMethodCallHandler(null);
    unawaited(_tokenController.close());
    unawaited(_tapController.close());
    unawaited(_dismissController.close());
    unawaited(_liveActivityTokenController.close());
    unawaited(_deepLinkController.close());
  }
}
