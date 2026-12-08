import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

export 'package:tunn_app/core/domain/delivered_push_alert.dart';

/// Notification authorization status reported by `TunnPushHostApi` (iOS APNs
/// and Android FCM).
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
}

/// Snapshot returned by `TunnPushHostApi.getStatus()`.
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
}

/// Result returned by `TunnPushHostApi.requestPermission()`.
@immutable
class PushPermissionResult {
  const PushPermissionResult({
    required this.granted,
    required this.status,
  });

  final bool granted;
  final PushAuthorizationStatus status;
}

/// Push device token delivery from `TunnPushFlutterApi.onToken` (APNs on iOS,
/// FCM on Android).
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

/// Verified alert dismissal delivered by `TunnPushFlutterApi.onAlertDismiss` or
/// `TunnPushHostApi.drainDismissedAlerts()`.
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
enum LiveActivityTokenKind { start, update, clearUpdate }

/// Live Activity push token event delivered by `TunnPushFlutterApi`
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

  @override
  bool operator ==(Object other) =>
      other is LiveActivityTokenEvent &&
      other.kind == kind &&
      other.token == token &&
      other.env == env;

  @override
  int get hashCode => Object.hash(kind, token, env);
}
