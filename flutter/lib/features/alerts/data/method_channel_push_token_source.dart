import 'dart:async';

import 'package:conduit/features/alerts/domain/push_token_source.dart';
import 'package:flutter/services.dart';

/// Platform implementation of [PushTokenSource] talking to the iOS Runner's
/// `sh.tunn/push` method channel (`AppDelegate.swift`). Platforms without the
/// channel (macOS dev builds, tests) degrade cleanly to inert nulls/false.
class MethodChannelPushTokenSource implements PushTokenSource {
  MethodChannelPushTokenSource({
    MethodChannel? channel,
  }) : _channel = channel ?? const MethodChannel('sh.tunn/push') {
    _channel.setMethodCallHandler(_handleCall);
  }

  final MethodChannel _channel;
  final StreamController<String> _tokens = StreamController<String>.broadcast();
  final StreamController<PushNotificationEvent> _notifications =
      StreamController<PushNotificationEvent>.broadcast();

  Future<Object?> _handleCall(MethodCall call) async {
    final arg = call.arguments;
    if (arg is! String || arg.isEmpty) {
      return null;
    }
    switch (call.method) {
      case 'onToken':
        _tokens.add(arg);
      case 'onNotificationReceived':
        _notifications.add(PushNotificationEvent(sealedBox: arg, tapped: false));
      case 'onNotificationTapped':
        _notifications.add(PushNotificationEvent(sealedBox: arg, tapped: true));
    }
    return null;
  }

  @override
  Future<bool> requestPermission() async {
    try {
      final granted = await _channel.invokeMethod<bool>('requestAuthorization');
      return granted ?? false;
    } on MissingPluginException {
      return false;
    } on PlatformException {
      return false;
    }
  }

  @override
  Future<String?> getToken() async {
    try {
      final token = await _channel.invokeMethod<String>('getToken');
      return token != null && token.isNotEmpty ? token : null;
    } on MissingPluginException {
      return null;
    } on PlatformException {
      return null;
    }
  }

  @override
  Stream<String> get onTokenRefresh => _tokens.stream;

  @override
  Stream<PushNotificationEvent> get onNotification => _notifications.stream;

  @override
  Future<PushNotificationEvent?> getInitialNotification() async {
    try {
      final box = await _channel.invokeMethod<String>('getInitialNotification');
      if (box == null || box.isEmpty) {
        return null;
      }
      return PushNotificationEvent(sealedBox: box, tapped: true);
    } on MissingPluginException {
      return null;
    } on PlatformException {
      return null;
    }
  }

  Future<void> dispose() async {
    _channel.setMethodCallHandler(null);
    await _tokens.close();
    await _notifications.close();
  }
}
