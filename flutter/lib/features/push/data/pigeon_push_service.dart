import 'dart:async';

import 'package:flutter/services.dart';
import 'package:tunn_app/core/platform/push_bridge.g.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/domain/push_service.dart';

/// Pigeon-backed implementation of [PushService] targeting `TunnPushHostApi`
/// and `TunnPushFlutterApi`.
///
/// Missing-plugin / channel errors (e.g. on macOS desktop or headless tests)
/// degrade gracefully to no-op defaults so desktop builds keep working without
/// any desktop notification plumbing.
class PigeonPushService implements PushService {
  PigeonPushService({
    TunnPushHostApi? hostApi,
    BinaryMessenger? binaryMessenger,
    String messageChannelSuffix = '',
  }) : _binaryMessenger = binaryMessenger,
       _messageChannelSuffix = messageChannelSuffix,
       _hostApi =
           hostApi ??
           TunnPushHostApi(
             binaryMessenger: binaryMessenger,
             messageChannelSuffix: messageChannelSuffix,
           ) {
    TunnPushFlutterApi.setUp(
      _PigeonPushFlutterApiHandler(this),
      binaryMessenger: binaryMessenger,
      messageChannelSuffix: messageChannelSuffix,
    );
  }

  final BinaryMessenger? _binaryMessenger;
  final String _messageChannelSuffix;
  final TunnPushHostApi _hostApi;

  final StreamController<PushTokenEvent> _tokenController =
      StreamController<PushTokenEvent>.broadcast();
  final StreamController<PushTapPayload> _tapController =
      StreamController<PushTapPayload>.broadcast();
  final StreamController<PushAlertDismissEvent> _dismissController =
      StreamController<PushAlertDismissEvent>.broadcast();
  final StreamController<void> _deliveredAlertController =
      StreamController<void>.broadcast();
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
  Stream<void> get onDeliveredAlert => _deliveredAlertController.stream;

  @override
  Stream<LiveActivityTokenEvent> get onLiveActivityToken =>
      _liveActivityTokenController.stream;

  @override
  Stream<String> get onDeepLink => _deepLinkController.stream;

  void _handleToken(BridgePushTokenEvent raw) {
    if (_disposed) return;
    final event = mapPushTokenEvent(raw);
    if (event != null && !_tokenController.isClosed) {
      _tokenController.add(event);
    }
  }

  void _handleNotificationTap(BridgePushTapPayload raw) {
    if (_disposed) return;
    final payload = mapPushTapPayload(raw);
    if (!_tapController.isClosed) {
      _tapController.add(payload);
    }
  }

  bool _handleAlertDismiss(BridgePushAlertDismissEvent raw) {
    if (_disposed) return false;
    final event = mapPushAlertDismissEvent(raw);
    if (event != null &&
        !_dismissController.isClosed &&
        _dismissController.hasListener) {
      _dismissController.add(event);
      return true;
    }
    return false;
  }

  void _handleDeliveredAlert() {
    if (_disposed) return;
    if (!_deliveredAlertController.isClosed) {
      _deliveredAlertController.add(null);
    }
  }

  void _handleLiveActivityToken(BridgeLiveActivityTokenEvent raw) {
    if (_disposed) return;
    final event = mapLiveActivityTokenEvent(raw);
    if (event != null && !_liveActivityTokenController.isClosed) {
      _liveActivityTokenController.add(event);
    }
  }

  void _handleDeepLink(String rawUrl) {
    if (_disposed) return;
    final uri = rawUrl.trim();
    if (uri.isNotEmpty && !_deepLinkController.isClosed) {
      _deepLinkController.add(uri);
    }
  }

  @override
  Future<PushPermissionResult> requestPermission() async {
    try {
      final raw = await _hostApi.requestPermission();
      return PushPermissionResult(
        granted: raw.granted,
        status: mapPushAuthorizationStatus(raw.status),
      );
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
      final raw = await _hostApi.getStatus();
      return mapPushStatus(raw);
    } on MissingPluginException {
      return const PushStatus(status: PushAuthorizationStatus.unknown);
    } on PlatformException {
      return const PushStatus(status: PushAuthorizationStatus.unknown);
    }
  }

  @override
  Future<PushTapPayload?> getInitialNotification() async {
    try {
      final raw = await _hostApi.getInitialNotification();
      return raw == null ? null : mapPushTapPayload(raw);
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
    String? hwKeyId,
  }) async {
    try {
      return await _hostApi.syncSharedPushKeychain(
        BridgeSharedPushKeychain(
          x25519Priv: x25519PrivHex,
          roomId: roomId,
          nodes: nodes,
          hwKeyId: hwKeyId,
        ),
      );
    } on MissingPluginException {
      return false;
    } on PlatformException {
      return false;
    }
  }

  @override
  Future<bool> clearSharedPushKeychain() async {
    try {
      return await _hostApi.clearSharedPushKeychain();
    } on MissingPluginException {
      return false;
    } on PlatformException {
      return false;
    }
  }

  @override
  Future<void> clearDeliveredNotifications({String? node, String? tab}) async {
    final normalizedNode = node != null && node.isNotEmpty ? node : null;
    final normalizedTab = tab != null && tab.isNotEmpty ? tab : null;
    try {
      await _hostApi.clearDeliveredNotifications(normalizedNode, normalizedTab);
    } on MissingPluginException {
      // No-op on non-mobile platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<void> clearBadge() async {
    try {
      await _hostApi.clearBadge();
    } on MissingPluginException {
      // No-op on non-mobile platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<bool> openSystemSettings() async {
    try {
      return await _hostApi.openSettings();
    } on MissingPluginException {
      return false;
    } on PlatformException {
      return false;
    }
  }

  @override
  Future<List<DeliveredPushAlert>> drainDeliveredAlerts() async {
    try {
      final raw = await _hostApi.drainDeliveredAlerts();
      if (raw.isEmpty) return const <DeliveredPushAlert>[];
      final alerts = <DeliveredPushAlert>[];
      for (final item in raw) {
        final parsed = mapDeliveredPushAlert(item);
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
      final raw = await _hostApi.drainDismissedAlerts();
      if (raw.isEmpty) return const <PushAlertDismissEvent>[];
      final events = <PushAlertDismissEvent>[];
      for (final item in raw) {
        final parsed = mapPushAlertDismissEvent(item);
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
      await _hostApi.reconcileDeliveredNotifications(
        roomId,
        sortedNodes,
        sortedAlerts,
      );
    } on MissingPluginException {
      // No-op on non-mobile platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<bool> isLiveActivitySupported() async {
    try {
      return await _hostApi.isLiveActivitySupported();
    } on MissingPluginException {
      return false;
    } on PlatformException {
      return false;
    }
  }

  @override
  Future<void> setLiveActivityEnabled(bool enabled) async {
    try {
      await _hostApi.setLiveActivityEnabled(enabled);
    } on MissingPluginException {
      // No-op on unsupported platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<void> syncLiveActivity(LiveActivityCounts counts) async {
    try {
      await _hostApi.syncLiveActivity(
        BridgeLiveActivityCounts(
          working: counts.working,
          blocked: counts.blocked,
          error: counts.error,
          done: counts.done,
        ),
      );
    } on MissingPluginException {
      // No-op on unsupported platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<void> endLiveActivity({bool dismissImmediately = false}) async {
    try {
      await _hostApi.endLiveActivity(dismissImmediately);
    } on MissingPluginException {
      // No-op on unsupported platforms.
    } on PlatformException {
      // Non-fatal.
    }
  }

  @override
  Future<String?> getInitialDeepLink() async {
    try {
      final raw = await _hostApi.getInitialDeepLink();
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
    TunnPushFlutterApi.setUp(
      null,
      binaryMessenger: _binaryMessenger,
      messageChannelSuffix: _messageChannelSuffix,
    );
    unawaited(_tokenController.close());
    unawaited(_tapController.close());
    unawaited(_dismissController.close());
    unawaited(_deliveredAlertController.close());
    unawaited(_liveActivityTokenController.close());
    unawaited(_deepLinkController.close());
  }

  static PushAuthorizationStatus mapPushAuthorizationStatus(
    BridgePushAuthorizationStatus status,
  ) {
    return switch (status) {
      BridgePushAuthorizationStatus.notDetermined =>
        PushAuthorizationStatus.notDetermined,
      BridgePushAuthorizationStatus.denied => PushAuthorizationStatus.denied,
      BridgePushAuthorizationStatus.authorized =>
        PushAuthorizationStatus.authorized,
      BridgePushAuthorizationStatus.provisional =>
        PushAuthorizationStatus.provisional,
      BridgePushAuthorizationStatus.ephemeral =>
        PushAuthorizationStatus.ephemeral,
      BridgePushAuthorizationStatus.unknown => PushAuthorizationStatus.unknown,
    };
  }

  static PushStatus mapPushStatus(BridgePushStatus raw) {
    final platform = raw.platform.isNotEmpty ? raw.platform : 'ios';
    final env = raw.env.isNotEmpty ? raw.env : 'prod';
    final token = raw.token != null && raw.token!.isNotEmpty ? raw.token : null;
    return PushStatus(
      status: mapPushAuthorizationStatus(raw.status),
      platform: platform,
      env: env,
      token: token,
    );
  }

  static PushTokenEvent? mapPushTokenEvent(BridgePushTokenEvent raw) {
    if (raw.token.isEmpty) return null;
    final env = raw.env.isNotEmpty ? raw.env : 'prod';
    final platform = raw.platform.isNotEmpty ? raw.platform : 'ios';
    return PushTokenEvent(token: raw.token, env: env, platform: platform);
  }

  static PushTapPayload mapPushTapPayload(BridgePushTapPayload raw) {
    String? nonEmpty(String? v) => v != null && v.isNotEmpty ? v : null;
    final trimmedSnippet = raw.snippet?.trim() ?? '';
    return PushTapPayload(
      node: nonEmpty(raw.node),
      tab: nonEmpty(raw.tab),
      state: nonEmpty(raw.state),
      since: raw.since,
      snippet: trimmedSnippet.isEmpty ? null : trimmedSnippet,
      room: nonEmpty(raw.room),
      id: nonEmpty(raw.id),
    );
  }

  static DeliveredPushAlert? mapDeliveredPushAlert(
    BridgeDeliveredPushAlert raw,
  ) {
    final id = raw.id.trim();
    final room = raw.room.trim();
    final node = raw.node.trim();
    final tab = raw.tab.trim();
    final state = raw.state.trim();
    if (room.isEmpty || node.isEmpty || tab.isEmpty || state.isEmpty) {
      return null;
    }
    final rawKind = raw.kind?.trim() ?? '';
    final rawReceivedAt = raw.receivedAt.trim();
    final receivedAt = rawReceivedAt.isEmpty
        ? null
        : DateTime.tryParse(rawReceivedAt)?.toUtc();
    return DeliveredPushAlert(
      id: id,
      room: room,
      node: node,
      tab: tab,
      state: state,
      kind: rawKind.isEmpty ? null : rawKind,
      title: raw.title.trim(),
      app: raw.app.trim(),
      workspace: raw.workspace.trim(),
      workspaceLabel: raw.workspaceLabel.trim(),
      cwd: raw.cwd.trim(),
      cwdLabel: raw.cwdLabel.trim(),
      msg: raw.msg.trim(),
      snippet: raw.snippet.trim(),
      since: raw.since.trim(),
      receivedAt: receivedAt,
    );
  }

  static PushAlertDismissEvent? mapPushAlertDismissEvent(
    BridgePushAlertDismissEvent raw,
  ) {
    final id = raw.id.trim();
    final room = raw.room.trim();
    final node = raw.node.trim();
    if (id.isEmpty || room.isEmpty || node.isEmpty) {
      return null;
    }
    final rawDismissedAt = raw.dismissedAt.trim();
    final dismissedAt = rawDismissedAt.isEmpty
        ? null
        : DateTime.tryParse(rawDismissedAt)?.toUtc();
    return PushAlertDismissEvent(
      id: id,
      room: room,
      node: node,
      dismissedAt: dismissedAt,
    );
  }

  static LiveActivityTokenEvent? mapLiveActivityTokenEvent(
    BridgeLiveActivityTokenEvent raw,
  ) {
    final kind = switch (raw.kind) {
      BridgeLiveActivityTokenKind.start => LiveActivityTokenKind.start,
      BridgeLiveActivityTokenKind.update => LiveActivityTokenKind.update,
      BridgeLiveActivityTokenKind.clearUpdate =>
        LiveActivityTokenKind.clearUpdate,
    };
    final env = raw.env.isNotEmpty ? raw.env : 'prod';
    if (kind == LiveActivityTokenKind.clearUpdate) {
      return LiveActivityTokenEvent(kind: kind, env: env);
    }
    final trimmedToken = raw.token?.trim() ?? '';
    if (trimmedToken.isEmpty) return null;
    return LiveActivityTokenEvent(
      kind: kind,
      token: trimmedToken.toLowerCase(),
      env: env,
    );
  }
}

class _PigeonPushFlutterApiHandler implements TunnPushFlutterApi {
  _PigeonPushFlutterApiHandler(this._service);

  final PigeonPushService _service;

  @override
  void onToken(BridgePushTokenEvent event) => _service._handleToken(event);

  @override
  void onNotificationTap(BridgePushTapPayload payload) =>
      _service._handleNotificationTap(payload);

  @override
  bool onAlertDismiss(BridgePushAlertDismissEvent event) =>
      _service._handleAlertDismiss(event);

  @override
  void onDeliveredAlert() => _service._handleDeliveredAlert();

  @override
  void onLiveActivityToken(BridgeLiveActivityTokenEvent event) =>
      _service._handleLiveActivityToken(event);

  @override
  void onDeepLink(String url) => _service._handleDeepLink(url);
}
