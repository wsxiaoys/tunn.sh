import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';

/// Stable local-ack key for an agent tab on a node.
String inboxAckKey(String nodeName, String tab) => '$nodeName:$tab';

/// One actionable agent item projected into the Inbox.
class InboxItem {
  const InboxItem({required this.node, required this.agent});

  final RoomNode node;
  final RoomAgent agent;

  String get ackKey => inboxAckKey(node.name, agent.tab);

  @override
  bool operator ==(Object other) =>
      other is InboxItem &&
      other.node.name == node.name &&
      other.agent == agent;

  @override
  int get hashCode => Object.hash(node.name, agent);

  @override
  String toString() => 'InboxItem(node: ${node.name}, agent: $agent)';
}

/// The projected Inbox state for a room: actionable items ordered for triage,
/// plus background counts for the Inbox Zero empty state.
class InboxProjection {
  const InboxProjection({
    required this.items,
    required this.workingCount,
    required this.idleCount,
  });

  static const InboxProjection empty = InboxProjection(
    items: <InboxItem>[],
    workingCount: 0,
    idleCount: 0,
  );

  final List<InboxItem> items;
  final int workingCount;
  final int idleCount;
}

/// Projects a [RoomInfo] and local [ackedSince] map into the Inbox view model.
///
/// Rules:
/// - Only online nodes' agents are considered.
/// - Only `blocked`, `error`, and `done` enter [InboxProjection.items];
///   `working` and `idle` are counted into [InboxProjection.workingCount] and
///   [InboxProjection.idleCount].
/// - `done` and `error` items are omitted when
///   `ackedSince["${node.name}:${agent.tab}"] == agent.since`.
/// - `blocked` items are never filtered out by [ackedSince].
/// - Ordering:
///   1. `blocked` — oldest `since` first (longest waiting at top).
///   2. `error` — newest `since` first.
///   3. `done` — newest `since` first.
///   Deterministic tie-breaker by `(node.name, agent.tab)`.
InboxProjection projectInbox(RoomInfo room, Map<String, String> ackedSince) {
  final items = <InboxItem>[];
  var workingCount = 0;
  var idleCount = 0;

  for (final node in room.nodes) {
    if (!node.online) continue;
    for (final agent in node.agents) {
      switch (agent.state) {
        case AgentState.working:
          workingCount += 1;
        case AgentState.idle:
          idleCount += 1;
        case AgentState.blocked:
          items.add(InboxItem(node: node, agent: agent));
        case AgentState.error:
        case AgentState.done:
          final key = inboxAckKey(node.name, agent.tab);
          if (ackedSince[key] == agent.since) {
            continue;
          }
          items.add(InboxItem(node: node, agent: agent));
      }
    }
  }

  items.sort(_compareInboxItems);

  return InboxProjection(
    items: List<InboxItem>.unmodifiable(items),
    workingCount: workingCount,
    idleCount: idleCount,
  );
}

/// Prunes [ackedSince] entries whose `(node, tab)` is no longer a live online
/// `done` or `error` agent with the exact same `since` timestamp.
Map<String, String> pruneAckedSince(
  RoomInfo room,
  Map<String, String> ackedSince,
) {
  if (ackedSince.isEmpty) return const <String, String>{};

  final liveAckable = <String, String>{};
  for (final node in room.nodes) {
    if (!node.online) continue;
    for (final agent in node.agents) {
      if (agent.state == AgentState.done || agent.state == AgentState.error) {
        liveAckable[inboxAckKey(node.name, agent.tab)] = agent.since;
      }
    }
  }

  final pruned = <String, String>{};
  for (final entry in ackedSince.entries) {
    if (liveAckable[entry.key] == entry.value) {
      pruned[entry.key] = entry.value;
    }
  }
  return pruned;
}

/// Formats an RFC3339 [since] timestamp as a compact relative duration
/// (`now`, `12m`, `2h`, `3d`), or returns `''` when [since] is empty or
/// unparseable.
String formatCompactRelativeTime(String since, {DateTime? now}) {
  if (since.isEmpty) return '';
  final parsed = DateTime.tryParse(since);
  if (parsed == null) return '';

  final reference = (now ?? DateTime.now()).toUtc();
  final diff = reference.difference(parsed.toUtc());
  if (diff.isNegative || diff.inMinutes < 1) {
    return 'now';
  }
  if (diff.inHours < 1) {
    return '${diff.inMinutes}m';
  }
  if (diff.inDays < 1) {
    return '${diff.inHours}h';
  }
  return '${diff.inDays}d';
}

int _inboxStatePriority(AgentState state) => switch (state) {
  AgentState.blocked => 0,
  AgentState.error => 1,
  AgentState.done => 2,
  AgentState.working => 3,
  AgentState.idle => 4,
};

int _compareInboxItems(InboxItem a, InboxItem b) {
  final byState = _inboxStatePriority(
    a.agent.state,
  ).compareTo(_inboxStatePriority(b.agent.state));
  if (byState != 0) return byState;

  final byTime = _compareSince(
    a.agent.since,
    b.agent.since,
    oldestFirst: a.agent.state == AgentState.blocked,
  );
  if (byTime != 0) return byTime;

  final byNode = a.node.name.compareTo(b.node.name);
  if (byNode != 0) return byNode;
  return a.agent.tab.compareTo(b.agent.tab);
}

int _compareSince(String a, String b, {required bool oldestFirst}) {
  final aTime = a.isEmpty ? null : DateTime.tryParse(a)?.toUtc();
  final bTime = b.isEmpty ? null : DateTime.tryParse(b)?.toUtc();
  if (aTime != null && bTime != null) {
    final cmp = oldestFirst ? aTime.compareTo(bTime) : bTime.compareTo(aTime);
    if (cmp != 0) return cmp;
  } else if (aTime != null) {
    return -1;
  } else if (bTime != null) {
    return 1;
  }
  return 0;
}
