import 'package:flutter/foundation.dart';

/// A decrypted push alert persisted by the iOS NotificationService extension
/// while the app was backgrounded or terminated, drained via
/// `PushService.drainDeliveredAlerts()`.
///
/// Lives in core/domain because the room feature folds delivered alerts
/// into the Inbox: both features read this type without room depending on
/// the push feature, which would make the feature graph cyclic.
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
    this.snippet = '',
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
  final String snippet;
  final String since;
  final DateTime? receivedAt;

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
      other.snippet == snippet &&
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
    snippet,
    since,
    receivedAt,
  );
}
