import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter/foundation.dart';

export 'package:conduit/core/domain/delivered_push_alert.dart';

/// Notification authorization status reported by `sh.tunn/push` (iOS APNs and
/// Android FCM).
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
    this.platform = 'ios',
    this.env = 'prod',
    this.token,
  });

  final PushAuthorizationStatus status;

  /// Push transport platform (`"ios"` for APNs or `"android"` for FCM), passed
  /// straight through to `push register --platform`.
  final String platform;

  /// Push environment (`"sandbox"` or `"prod"`), passed straight through to
  /// `push register --env` (APNs sandbox/prod on iOS; `"prod"` on Android FCM).
  final String env;

  /// Cached push device token (lowercase hex APNs token on iOS, or FCM
  /// registration token on Android), or null if not yet registered.
  final String? token;

  factory PushStatus.fromWire(Object? raw) {
    if (raw is! Map) {
      return const PushStatus(status: PushAuthorizationStatus.unknown);
    }
    final status = PushAuthorizationStatus.fromWire(raw['status']);
    final rawPlatform = raw['platform'];
    final platform =
        rawPlatform is String && rawPlatform.isNotEmpty ? rawPlatform : 'ios';
    final rawEnv = raw['env'];
    final env = rawEnv is String && rawEnv.isNotEmpty ? rawEnv : 'prod';
    final rawToken = raw['token'];
    final token = rawToken is String && rawToken.isNotEmpty ? rawToken : null;
    return PushStatus(
      status: status,
      platform: platform,
      env: env,
      token: token,
    );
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

/// Push device token delivery from `sh.tunn/push` `onToken` (APNs on iOS, FCM
/// on Android).
@immutable
class PushTokenEvent {
  const PushTokenEvent({
    required this.token,
    required this.env,
    this.platform = 'ios',
  });

  final String token;
  final String env;
  final String platform;

  static PushTokenEvent? fromWire(Object? raw) {
    if (raw is! Map) return null;
    final token = raw['token'];
    final env = raw['env'];
    final platform = raw['platform'];
    if (token is! String || token.isEmpty) return null;
    final resolvedEnv = env is String && env.isNotEmpty ? env : 'prod';
    final resolvedPlatform =
        platform is String && platform.isNotEmpty ? platform : 'ios';
    return PushTokenEvent(
      token: token,
      env: resolvedEnv,
      platform: resolvedPlatform,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is PushTokenEvent &&
      other.token == token &&
      other.env == env &&
      other.platform == platform;

  @override
  int get hashCode => Object.hash(token, env, platform);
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

  /// True when the payload carries a complete `(node, tab)` terminal target.
  bool get hasTerminalTarget =>
      node != null && node!.isNotEmpty && tab != null && tab!.isNotEmpty;

  static PushTapPayload? fromWire(Object? raw) {
    if (raw is! Map) return null;
    String? str(String key) {
      final v = raw[key];
      return v is String && v.isNotEmpty ? v : null;
    }

    final rawSnippet = raw['snippet'];
    final trimmedSnippet = rawSnippet is String ? rawSnippet.trim() : '';

    return PushTapPayload(
      node: str('node'),
      tab: str('tab'),
      state: str('state'),
      since: raw['since'] is String ? raw['since'] as String : null,
      snippet: trimmedSnippet.isEmpty ? null : trimmedSnippet,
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
      other.snippet == snippet &&
      other.room == room &&
      other.id == id;

  @override
  int get hashCode => Object.hash(node, tab, state, since, snippet, room, id);
}

/// Verified alert dismissal delivered by `sh.tunn/push` `onAlertDismiss` or
/// `drainDismissedAlerts()`.
@immutable
class PushAlertDismissEvent {
  const PushAlertDismissEvent({
    required this.id,
    required this.room,
    required this.node,
    this.dismissedAt,
  });

  final String id;
  final String room;
  final String node;
  final DateTime? dismissedAt;

  static PushAlertDismissEvent? fromWire(Object? raw) {
    if (raw is! Map) return null;
    String str(String key) {
      final v = raw[key];
      return v is String ? v.trim() : '';
    }

    final id = str('id');
    final room = str('room');
    final node = str('node');
    if (id.isEmpty || room.isEmpty || node.isEmpty) {
      return null;
    }
    final rawDismissedAt = str('dismissed_at');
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

  @override
  bool operator ==(Object other) =>
      other is PushAlertDismissEvent &&
      other.id == id &&
      other.room == room &&
      other.node == node &&
      other.dismissedAt == dismissedAt;

  @override
  int get hashCode => Object.hash(id, room, node, dismissedAt);
}

/// Desensitized room-level aggregate coding-agent counts used by iOS Live
/// Activity and Android Live Status notification.
///
/// Carries ONLY non-negative aggregate counts — never node names, paths,
/// commands, prompts, or terminal snippets.
@immutable
class LiveActivityCounts {
  const LiveActivityCounts({
    this.working = 0,
    this.blocked = 0,
    this.error = 0,
    this.done = 0,
  });

  static const LiveActivityCounts zero = LiveActivityCounts();

  final int working;
  final int blocked;
  final int error;
  final int done;

  /// True when at least one agent is actively working, blocked, or errored.
  bool get isActive => working + blocked + error > 0;

  /// Computes aggregate counts across all online nodes in [room], ignoring
  /// `idle` agents and offline nodes.
  factory LiveActivityCounts.fromRoom(RoomInfo room) {
    var working = 0;
    var blocked = 0;
    var error = 0;
    var done = 0;
    for (final node in room.nodes) {
      if (!node.online) continue;
      for (final agent in node.agents) {
        switch (agent.state) {
          case AgentState.working:
            working += 1;
          case AgentState.blocked:
            blocked += 1;
          case AgentState.error:
            error += 1;
          case AgentState.done:
            done += 1;
          case AgentState.idle:
            break;
        }
      }
    }
    return LiveActivityCounts(
      working: working,
      blocked: blocked,
      error: error,
      done: done,
    );
  }

  Map<String, int> toWire() => <String, int>{
    'working': working,
    'blocked': blocked,
    'error': error,
    'done': done,
  };

  @override
  bool operator ==(Object other) =>
      other is LiveActivityCounts &&
      other.working == working &&
      other.blocked == blocked &&
      other.error == error &&
      other.done == done;

  @override
  int get hashCode => Object.hash(working, blocked, error, done);

  @override
  String toString() =>
      'LiveActivityCounts(working: $working, blocked: $blocked, '
      'error: $error, done: $done)';
}

/// Kind of Live Activity token event delivered by iOS ActivityKit.
enum LiveActivityTokenKind {
  start,
  update,
  clearUpdate;

  static LiveActivityTokenKind? fromWire(Object? raw) {
    switch (raw) {
      case 'start':
        return LiveActivityTokenKind.start;
      case 'update':
        return LiveActivityTokenKind.update;
      case 'clear_update':
        return LiveActivityTokenKind.clearUpdate;
      default:
        return null;
    }
  }
}

/// Live Activity push token event delivered by `sh.tunn/push`
/// `onLiveActivityToken`.
@immutable
class LiveActivityTokenEvent {
  const LiveActivityTokenEvent({
    required this.kind,
    this.token,
    this.env = 'prod',
  });

  final LiveActivityTokenKind kind;

  /// Lowercase hex APNs Live Activity token (`start` / `update`), or null for
  /// [LiveActivityTokenKind.clearUpdate].
  final String? token;

  /// APNs environment (`"sandbox"` or `"prod"`).
  final String env;

  static LiveActivityTokenEvent? fromWire(Object? raw) {
    if (raw is! Map) return null;
    final kind = LiveActivityTokenKind.fromWire(raw['kind']);
    if (kind == null) return null;
    final rawEnv = raw['env'];
    final env = rawEnv is String && rawEnv.isNotEmpty ? rawEnv : 'prod';
    if (kind == LiveActivityTokenKind.clearUpdate) {
      return LiveActivityTokenEvent(kind: kind, env: env);
    }
    final rawToken = raw['token'];
    if (rawToken is! String || rawToken.trim().isEmpty) return null;
    return LiveActivityTokenEvent(
      kind: kind,
      token: rawToken.trim().toLowerCase(),
      env: env,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is LiveActivityTokenEvent &&
      other.kind == kind &&
      other.token == token &&
      other.env == env;

  @override
  int get hashCode => Object.hash(kind, token, env);
}
