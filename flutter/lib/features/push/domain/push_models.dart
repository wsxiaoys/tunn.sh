import 'package:flutter/foundation.dart';

/// iOS notification authorization status reported by `sh.tunn/push`.
enum PushAuthorizationStatus {
  notDetermined,
  denied,
  authorized,
  provisional,
  ephemeral,
  unknown;

  bool get isAuthorized =>
      this == PushAuthorizationStatus.authorized ||
      this == PushAuthorizationStatus.provisional ||
      this == PushAuthorizationStatus.ephemeral;

  static PushAuthorizationStatus fromWire(Object? raw) {
    switch (raw) {
      case 'notDetermined':
        return PushAuthorizationStatus.notDetermined;
      case 'denied':
        return PushAuthorizationStatus.denied;
      case 'authorized':
        return PushAuthorizationStatus.authorized;
      case 'provisional':
        return PushAuthorizationStatus.provisional;
      case 'ephemeral':
        return PushAuthorizationStatus.ephemeral;
      default:
        return PushAuthorizationStatus.unknown;
    }
  }
}

/// Snapshot returned by `sh.tunn/push` `getStatus()`.
@immutable
class PushStatus {
  const PushStatus({
    required this.status,
    this.env = 'prod',
    this.token,
  });

  final PushAuthorizationStatus status;

  /// APNs environment (`"sandbox"` or `"prod"`), passed straight through to
  /// `push register --env`.
  final String env;

  /// Cached lowercase hex APNs device token, or null if not yet registered.
  final String? token;

  factory PushStatus.fromWire(Object? raw) {
    if (raw is! Map) {
      return const PushStatus(status: PushAuthorizationStatus.unknown);
    }
    final status = PushAuthorizationStatus.fromWire(raw['status']);
    final rawEnv = raw['env'];
    final env = rawEnv is String && rawEnv.isNotEmpty ? rawEnv : 'prod';
    final rawToken = raw['token'];
    final token = rawToken is String && rawToken.isNotEmpty ? rawToken : null;
    return PushStatus(status: status, env: env, token: token);
  }
}

/// Result returned by `sh.tunn/push` `requestPermission()`.
@immutable
class PushPermissionResult {
  const PushPermissionResult({
    required this.granted,
    required this.status,
  });

  final bool granted;
  final PushAuthorizationStatus status;

  factory PushPermissionResult.fromWire(Object? raw) {
    if (raw is! Map) {
      return const PushPermissionResult(
        granted: false,
        status: PushAuthorizationStatus.unknown,
      );
    }
    return PushPermissionResult(
      granted: raw['granted'] == true,
      status: PushAuthorizationStatus.fromWire(raw['status']),
    );
  }
}

/// APNs device token delivery from `sh.tunn/push` `onToken`.
@immutable
class PushTokenEvent {
  const PushTokenEvent({
    required this.token,
    required this.env,
  });

  final String token;
  final String env;

  static PushTokenEvent? fromWire(Object? raw) {
    if (raw is! Map) return null;
    final token = raw['token'];
    final env = raw['env'];
    if (token is! String || token.isEmpty) return null;
    final resolvedEnv = env is String && env.isNotEmpty ? env : 'prod';
    return PushTokenEvent(token: token, env: resolvedEnv);
  }

  @override
  bool operator ==(Object other) =>
      other is PushTokenEvent && other.token == token && other.env == env;

  @override
  int get hashCode => Object.hash(token, env);
}

/// Payload delivered by `getInitialNotification()` or `onNotificationTap`.
///
/// Rich decrypted pushes carry `{node, tab, state, since}` from
/// `userInfo["tunn_target"]`. Undecrypted fallback pushes carry `{room, node,
/// id}` (missing `tab`), which routes to the Inbox.
@immutable
class PushTapPayload {
  const PushTapPayload({
    this.node,
    this.tab,
    this.state,
    this.since,
    this.room,
    this.id,
  });

  final String? node;
  final String? tab;
  final String? state;
  final String? since;
  final String? room;
  final String? id;

  /// True when the payload carries a complete `(node, tab)` terminal target.
  bool get hasTerminalTarget =>
      node != null && node!.isNotEmpty && tab != null && tab!.isNotEmpty;

  static PushTapPayload? fromWire(Object? raw) {
    if (raw is! Map) return null;
    String? str(String key) {
      final v = raw[key];
      return v is String && v.isNotEmpty ? v : null;
    }

    return PushTapPayload(
      node: str('node'),
      tab: str('tab'),
      state: str('state'),
      since: raw['since'] is String ? raw['since'] as String : null,
      room: str('room'),
      id: str('id'),
    );
  }

  @override
  bool operator ==(Object other) =>
      other is PushTapPayload &&
      other.node == node &&
      other.tab == tab &&
      other.state == state &&
      other.since == since &&
      other.room == room &&
      other.id == id;

  @override
  int get hashCode => Object.hash(node, tab, state, since, room, id);
}

/// A decrypted push alert persisted by the iOS NotificationService extension
/// while the app was backgrounded or terminated, drained via
/// `PushService.drainDeliveredAlerts()`.
@immutable
class DeliveredPushAlert {
  const DeliveredPushAlert({
    required this.id,
    required this.room,
    required this.node,
    required this.tab,
    required this.state,
    this.kind,
    this.title = '',
    this.app = '',
    this.workspace = '',
    this.workspaceLabel = '',
    this.cwd = '',
    this.cwdLabel = '',
    this.msg = '',
    this.since = '',
    this.receivedAt,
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
  final String since;
  final DateTime? receivedAt;

  static DeliveredPushAlert? fromWire(Object? raw) {
    if (raw is! Map) return null;
    String str(String key) {
      final v = raw[key];
      return v is String ? v.trim() : '';
    }

    final id = str('id');
    final room = str('room');
    final node = str('node');
    final tab = str('tab');
    final state = str('state');
    if (room.isEmpty || node.isEmpty || tab.isEmpty || state.isEmpty) {
      return null;
    }
    final rawKind = str('kind');
    final rawReceivedAt = str('received_at');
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
      title: str('title'),
      app: str('app'),
      workspace: str('workspace'),
      workspaceLabel: str('workspace_label'),
      cwd: str('cwd'),
      cwdLabel: str('cwd_label'),
      msg: str('msg'),
      since: str('since'),
      receivedAt: receivedAt,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is DeliveredPushAlert &&
      other.id == id &&
      other.room == room &&
      other.node == node &&
      other.tab == tab &&
      other.state == state &&
      other.kind == kind &&
      other.title == title &&
      other.app == app &&
      other.workspace == workspace &&
      other.workspaceLabel == workspaceLabel &&
      other.cwd == cwd &&
      other.cwdLabel == cwdLabel &&
      other.msg == msg &&
      other.since == since &&
      other.receivedAt == receivedAt;

  @override
  int get hashCode => Object.hash(
    id,
    room,
    node,
    tab,
    state,
    kind,
    title,
    app,
    workspace,
    workspaceLabel,
    cwd,
    cwdLabel,
    msg,
    since,
    receivedAt,
  );
}
