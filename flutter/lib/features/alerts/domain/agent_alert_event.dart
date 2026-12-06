import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:flutter/foundation.dart';

/// One live coding-agent alert event emitted from a room snapshot.
///
/// Immutable value object shared by the Phase 1 in-app banner controller and
/// future offline push/notification adapters.
@immutable
class AgentAlertEvent {
  const AgentAlertEvent({
    required this.nodeName,
    required this.tab,
    required this.status,
    this.app = '',
    this.title = '',
    this.workspaceLabel = '',
    this.cwdLabel = '',
    this.since = '',
  });

  factory AgentAlertEvent.fromRoomAgent({
    required String nodeName,
    required RoomAgent agent,
  }) {
    return AgentAlertEvent(
      nodeName: nodeName,
      tab: agent.tab,
      app: agent.app,
      title: agent.title,
      workspaceLabel: agent.workspaceLabel,
      cwdLabel: agent.cwdLabel,
      status: agent.status,
      since: agent.effectiveSince,
    );
  }

  final String nodeName;
  final String tab;
  final String app;
  final String title;
  final String workspaceLabel;
  final String cwdLabel;
  final AgentStatus status;
  final String since;

  AgentState get state => status.state;
  AgentBlockedKind? get kind => status.kind;
  String get message => status.msg;

  /// Identifies the target `(node, tab)` for coalescing and self-healing.
  String get targetKey => '$nodeName:$tab';

  /// Identifies one specific state transition for deduplication across
  /// reconnects and repeated snapshots.
  String get dedupKey => '$nodeName:$tab:${state.name}:$since';

  @override
  bool operator ==(Object other) =>
      other is AgentAlertEvent &&
      other.nodeName == nodeName &&
      other.tab == tab &&
      other.app == app &&
      other.title == title &&
      other.workspaceLabel == workspaceLabel &&
      other.cwdLabel == cwdLabel &&
      other.status == status &&
      other.since == since;

  @override
  int get hashCode => Object.hash(
    nodeName,
    tab,
    app,
    title,
    workspaceLabel,
    cwdLabel,
    status,
    since,
  );

  @override
  String toString() =>
      'AgentAlertEvent(nodeName: $nodeName, tab: $tab, app: $app, '
      'title: $title, workspaceLabel: $workspaceLabel, cwdLabel: $cwdLabel, '
      'status: $status, since: $since)';
}
