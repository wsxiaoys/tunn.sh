import 'dart:async';

import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/domain/push_service.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';

class FakePushService implements PushService {
  FakePushService({
    this.status = const PushStatus(
      status: PushAuthorizationStatus.notDetermined,
      env: 'sandbox',
    ),
    this.permissionResult = const PushPermissionResult(
      granted: true,
      status: PushAuthorizationStatus.authorized,
    ),
    this.initialNotification,
    this.initialDeepLink,
    this.liveActivitySupported = true,
    List<DeliveredPushAlert>? deliveredAlerts,
    List<PushAlertDismissEvent>? dismissedAlerts,
  }) : queuedDeliveredAlerts = List<DeliveredPushAlert>.from(
         deliveredAlerts ?? const <DeliveredPushAlert>[],
       ),
       queuedDismissedAlerts = List<PushAlertDismissEvent>.from(
         dismissedAlerts ?? const <PushAlertDismissEvent>[],
       );

  PushStatus status;
  PushPermissionResult permissionResult;
  PushTapPayload? initialNotification;
  String? initialDeepLink;
  bool liveActivitySupported;
  List<DeliveredPushAlert> queuedDeliveredAlerts;
  List<PushAlertDismissEvent> queuedDismissedAlerts;
  bool syncShouldSucceed = true;
  bool drainDismissedShouldThrow = false;
  Completer<void>? drainGate;
  final List<List<DeliveredPushAlert>> drainBatches = [];
  Completer<bool>? isSupportedGate;
  Completer<PushStatus>? getStatusGate;

  final StreamController<PushTokenEvent> tokenController =
      StreamController<PushTokenEvent>.broadcast();
  final StreamController<PushTapPayload> tapController =
      StreamController<PushTapPayload>.broadcast();
  final StreamController<PushAlertDismissEvent> dismissController =
      StreamController<PushAlertDismissEvent>.broadcast();
  final StreamController<void> deliveredAlertController =
      StreamController<void>.broadcast();
  final StreamController<LiveActivityTokenEvent> liveActivityTokenController =
      StreamController<LiveActivityTokenEvent>.broadcast();
  final StreamController<String> deepLinkController =
      StreamController<String>.broadcast();

  int requestPermissionCalls = 0;
  int getStatusCalls = 0;
  int getInitialNotificationCalls = 0;
  int getInitialDeepLinkCalls = 0;
  int clearSharedKeychainCalls = 0;
  int clearBadgeCalls = 0;
  int openSettingsCalls = 0;
  int drainDeliveredAlertsCalls = 0;
  int drainDismissedAlertsCalls = 0;
  int isSupportedCalls = 0;
  final List<bool> liveActivityEnabledCalls = [];
  final List<LiveActivityCounts> syncedLiveActivityCounts = [];
  final List<bool> endedLiveActivities = [];
  final List<Map<String, Object?>> keychainSyncs = [];
  final List<Map<String, String?>> clearedDeliveries = [];
  final List<Map<String, Object?>> reconciledDeliveries = [];

  @override
  Stream<PushTokenEvent> get onToken => tokenController.stream;

  @override
  Stream<PushTapPayload> get onNotificationTap => tapController.stream;

  @override
  Stream<PushAlertDismissEvent> get onAlertDismiss => dismissController.stream;

  @override
  Stream<void> get onDeliveredAlert => deliveredAlertController.stream;

  @override
  Stream<LiveActivityTokenEvent> get onLiveActivityToken =>
      liveActivityTokenController.stream;

  @override
  Stream<String> get onDeepLink => deepLinkController.stream;

  @override
  Future<PushPermissionResult> requestPermission() async {
    requestPermissionCalls += 1;
    status = PushStatus(
      status: permissionResult.status,
      env: status.env,
      token: status.token,
    );
    return permissionResult;
  }

  @override
  Future<PushStatus> getStatus() async {
    getStatusCalls += 1;
    final gate = getStatusGate;
    if (gate != null) {
      getStatusGate = null;
      return gate.future;
    }
    return status;
  }

  @override
  Future<PushTapPayload?> getInitialNotification() async {
    getInitialNotificationCalls += 1;
    final pending = initialNotification;
    initialNotification = null;
    return pending;
  }

  @override
  Future<bool> syncSharedPushKeychain({
    required String x25519PrivHex,
    required String roomId,
    required Map<String, String> nodes,
    String? hwKeyId,
  }) async {
    keychainSyncs.add({
      'x25519_priv': x25519PrivHex,
      if (hwKeyId != null && hwKeyId.isNotEmpty) 'hw_key_id': hwKeyId,
      'room_id': roomId,
      'nodes': Map<String, String>.from(nodes),
    });
    return syncShouldSucceed;
  }

  @override
  Future<bool> clearSharedPushKeychain() async {
    clearSharedKeychainCalls += 1;
    return true;
  }

  @override
  Future<void> clearDeliveredNotifications({String? node, String? tab}) async {
    clearedDeliveries.add({'node': node, 'tab': tab});
  }

  @override
  Future<void> clearBadge() async {
    clearBadgeCalls += 1;
  }

  @override
  Future<bool> openSystemSettings() async {
    openSettingsCalls += 1;
    return true;
  }

  @override
  Future<List<DeliveredPushAlert>> drainDeliveredAlerts() async {
    final gate = drainGate;
    if (gate != null) {
      drainGate = null;
      await gate.future;
    }
    drainDeliveredAlertsCalls += 1;
    if (drainBatches.isNotEmpty) {
      return drainBatches.removeAt(0);
    }
    final out = List<DeliveredPushAlert>.from(queuedDeliveredAlerts);
    queuedDeliveredAlerts.clear();
    return out;
  }

  @override
  Future<List<PushAlertDismissEvent>> drainDismissedAlerts() async {
    drainDismissedAlertsCalls += 1;
    if (drainDismissedShouldThrow) {
      throw StateError('drainDismissed failed');
    }
    final out = List<PushAlertDismissEvent>.from(queuedDismissedAlerts);
    queuedDismissedAlerts.clear();
    return out;
  }

  @override
  Future<void> reconcileDeliveredNotifications({
    required String roomId,
    required Set<String> onlineNodes,
    required Set<String> activeAlertIds,
  }) async {
    reconciledDeliveries.add({
      'room': roomId,
      'online_nodes': Set<String>.from(onlineNodes),
      'active_alert_ids': Set<String>.from(activeAlertIds),
    });
  }

  @override
  Future<bool> isLiveActivitySupported() async {
    isSupportedCalls += 1;
    final gate = isSupportedGate;
    if (gate != null) {
      isSupportedGate = null;
      return gate.future;
    }
    return liveActivitySupported;
  }

  @override
  Future<void> setLiveActivityEnabled(bool enabled) async {
    liveActivityEnabledCalls.add(enabled);
  }

  @override
  Future<void> syncLiveActivity(LiveActivityCounts counts) async {
    syncedLiveActivityCounts.add(counts);
  }

  @override
  Future<void> endLiveActivity({bool dismissImmediately = false}) async {
    endedLiveActivities.add(dismissImmediately);
  }

  @override
  Future<String?> getInitialDeepLink() async {
    getInitialDeepLinkCalls += 1;
    final pending = initialDeepLink;
    initialDeepLink = null;
    return pending;
  }

  @override
  void dispose() {
    unawaited(tokenController.close());
    unawaited(tapController.close());
    unawaited(dismissController.close());
    unawaited(deliveredAlertController.close());
    unawaited(liveActivityTokenController.close());
    unawaited(deepLinkController.close());
  }
}

class NoopPushRelayClient implements PushRelayClient {
  @override
  Future<void> registerToken({
    required RelayConfig relay,
    required RoomIdentity identity,
    String platform = 'ios',
    required String env,
    required String token,
  }) async {}

  @override
  Future<void> unregister({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {}

  @override
  Future<void> registerLiveActivity({
    required RoomIdentity identity,
    required RelayConfig relay,
    required bool enabled,
    String? platform,
    String? env,
    String? startToken,
    String? updateToken,
    bool clearUpdateToken = false,
    bool armed = false,
  }) async {}
}
