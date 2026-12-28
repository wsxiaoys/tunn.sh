import 'package:pigeon/pigeon.dart';

@ConfigurePigeon(
  PigeonOptions(
    dartOut: 'lib/core/platform/push_bridge.g.dart',
    swiftOut: 'ios/Runner/PushBridge.g.swift',
    swiftOptions: SwiftOptions(errorClassName: 'PushBridgeError'),
    kotlinOut: 'android/app/src/main/kotlin/sh/tunn/app/PushBridge.g.kt',
    kotlinOptions: KotlinOptions(
      package: 'sh.tunn.app',
      errorClassName: 'PushBridgeError',
    ),
    dartPackageName: 'tunn_app',
  ),
)
enum BridgePushAuthorizationStatus {
  notDetermined,
  denied,
  authorized,
  provisional,
  ephemeral,
  unknown,
}

enum BridgeLiveActivityTokenKind {
  start,
  update,
  clearUpdate,
}

class BridgePushPermissionResult {
  const BridgePushPermissionResult({
    required this.granted,
    required this.status,
  });

  final bool granted;
  final BridgePushAuthorizationStatus status;
}

class BridgePushStatus {
  const BridgePushStatus({
    required this.status,
    required this.platform,
    required this.env,
    this.token,
  });

  final BridgePushAuthorizationStatus status;
  final String platform;
  final String env;
  final String? token;
}

class BridgePushTokenEvent {
  const BridgePushTokenEvent({
    required this.token,
    required this.env,
    required this.platform,
  });

  final String token;
  final String env;
  final String platform;
}

class BridgePushTapPayload {
  const BridgePushTapPayload({
    this.node,
    this.tab,
    this.state,
    this.since,
    this.snippet,
    this.room,
    this.id,
  });

  final String? node;
  final String? tab;
  final String? state;
  final String? since;
  final String? snippet;
  final String? room;
  final String? id;
}

class BridgeDeliveredPushAlert {
  const BridgeDeliveredPushAlert({
    required this.id,
    required this.room,
    required this.node,
    required this.tab,
    required this.state,
    this.kind,
    required this.title,
    required this.app,
    required this.workspace,
    required this.workspaceLabel,
    required this.cwd,
    required this.cwdLabel,
    required this.msg,
    required this.snippet,
    required this.since,
    required this.receivedAt,
  });

  final String id;
  final String room;
  final String node;
  final String tab;
  final String state;
  final String? kind;
  final String title;
  final String app;
  final String workspace;
  final String workspaceLabel;
  final String cwd;
  final String cwdLabel;
  final String msg;
  final String snippet;
  final String since;
  final String receivedAt;
}

class BridgePushAlertDismissEvent {
  const BridgePushAlertDismissEvent({
    required this.id,
    required this.room,
    required this.node,
    required this.dismissedAt,
  });

  final String id;
  final String room;
  final String node;
  final String dismissedAt;
}

class BridgeSharedPushKeychain {
  const BridgeSharedPushKeychain({
    required this.x25519Priv,
    required this.roomId,
    required this.nodes,
    this.hwKeyId,
  });

  final String x25519Priv;
  final String roomId;
  final Map<String, String> nodes;
  final String? hwKeyId;
}

class BridgeLiveActivityCounts {
  const BridgeLiveActivityCounts({
    required this.working,
    required this.blocked,
    required this.error,
    required this.done,
  });

  final int working;
  final int blocked;
  final int error;
  final int done;
}

class BridgeLiveActivityTokenEvent {
  const BridgeLiveActivityTokenEvent({
    required this.kind,
    this.token,
    required this.env,
  });

  final BridgeLiveActivityTokenKind kind;
  final String? token;
  final String env;
}

@HostApi()
abstract class TunnPushHostApi {
  @async
  BridgePushPermissionResult requestPermission();

  @async
  BridgePushStatus getStatus();

  BridgePushTapPayload? getInitialNotification();

  bool syncSharedPushKeychain(BridgeSharedPushKeychain keychain);

  bool clearSharedPushKeychain();

  List<BridgeDeliveredPushAlert> drainDeliveredAlerts();

  List<BridgePushAlertDismissEvent> drainDismissedAlerts();

  @async
  void clearDeliveredNotifications(String? node, String? tab);

  @async
  void reconcileDeliveredNotifications(
    String roomId,
    List<String> onlineNodes,
    List<String> activeAlertIds,
  );

  @async
  void clearBadge();

  @async
  bool openSettings();

  bool isLiveActivitySupported();

  void setLiveActivityEnabled(bool enabled);

  void syncLiveActivity(BridgeLiveActivityCounts counts);

  void endLiveActivity(bool dismissImmediately);

  String? getInitialDeepLink();
}

@FlutterApi()
abstract class TunnPushFlutterApi {
  void onToken(BridgePushTokenEvent event);

  void onNotificationTap(BridgePushTapPayload payload);

  bool onAlertDismiss(BridgePushAlertDismissEvent event);

  void onDeliveredAlert();

  void onLiveActivityToken(BridgeLiveActivityTokenEvent event);

  void onDeepLink(String url);
}
