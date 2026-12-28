import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/alert_id.dart';
import 'package:tunn_app/core/domain/delivered_push_alert.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

export 'package:tunn_app/core/domain/agent_display.dart'
    show formatCompactRelativeTime;

/// How long a resolved `read` Inbox reminder is retained before being
/// auto-purged.
const Duration kInboxHistoryMaxAge = Duration(days: 7);

/// Maximum number of resolved `read` Inbox reminders retained per room.
const int kInboxHistoryMaxCount = 200;

/// Lifecycle status of a persisted Inbox reminder.
enum InboxItemStatus {
  unread,
  read;

  static InboxItemStatus? fromWire(Object? value) {
    for (final status in values) {
      if (status.name == value) return status;
    }
    return null;
  }
}

/// Returns true when [state] is an actionable alert state tracked by Inbox.
bool isInboxAlertState(AgentState state) =>
    state == AgentState.blocked ||
    state == AgentState.error ||
    state == AgentState.done;

/// Returns true when [state] carries a terminal tail snippet (`blocked` and
/// `error` only).
bool isInboxSnippetState(AgentState state) =>
    state == AgentState.blocked || state == AgentState.error;

/// Canonical identifier shared between live `RoomInfo` snapshots and iOS
/// `NotificationService` decrypted push alerts so both sources deduplicate to
/// the same Inbox entry.
String inboxEntryId({
  required String nodeName,
  required String tab,
  required AgentState state,
  required String since,
  String? pushEnvelopeId,
}) {
  final trimmedSince = since.trim();
  if (trimmedSince.isNotEmpty) {
    return '$nodeName:$tab:${state.name}:$trimmedSince';
  }
  final trimmedPushId = pushEnvelopeId?.trim() ?? '';
  if (trimmedPushId.isNotEmpty) {
    return '$nodeName:$tab:${state.name}:push:$trimmedPushId';
  }
  return '$nodeName:$tab:${state.name}:live';
}

/// One persisted Inbox reminder entry for a room.
class InboxEntry {
  InboxEntry({
    required this.id,
    required this.nodeName,
    required this.tab,
    required this.alertState,
    required DateTime receivedAt,
    this.blockedKind,
    this.title = '',
    this.app = '',
    this.workspace = '',
    this.workspaceLabel = '',
    this.cwd = '',
    this.cwdLabel = '',
    this.msg = '',
    this.snippet = '',
    this.since = '',
    this.status = InboxItemStatus.unread,
    DateTime? readAt,
    DateTime? resolvedAt,
  }) : receivedAt = receivedAt.toUtc(),
       readAt = readAt?.toUtc(),
       resolvedAt = resolvedAt?.toUtc();

  final String id;
  final String nodeName;
  final String tab;
  final AgentState alertState;
  final AgentBlockedKind? blockedKind;
  final String title;
  final String app;
  final String workspace;
  final String workspaceLabel;
  final String cwd;
  final String cwdLabel;
  final String msg;
  final String snippet;
  final String since;
  final DateTime receivedAt;
  final InboxItemStatus status;
  final DateTime? readAt;
  final DateTime? resolvedAt;

  /// Builds a snapshot [RoomAgent] representing this entry's alert metadata
  /// for rendering.
  RoomAgent toSnapshotAgent() => RoomAgent(
    tab: tab,
    status: AgentStatus(
      state: alertState,
      kind: alertState == AgentState.blocked ? blockedKind : null,
      msg: msg,
      since: since,
    ),
    title: title,
    app: app,
    workspace: workspace,
    workspaceLabel: workspaceLabel,
    cwd: cwd,
    cwdLabel: cwdLabel,
    since: since,
    snippet: snippet,
  );

  InboxEntry copyWith({
    String? id,
    String? nodeName,
    String? tab,
    AgentState? alertState,
    AgentBlockedKind? blockedKind,
    bool clearBlockedKind = false,
    String? title,
    String? app,
    String? workspace,
    String? workspaceLabel,
    String? cwd,
    String? cwdLabel,
    String? msg,
    String? snippet,
    String? since,
    DateTime? receivedAt,
    InboxItemStatus? status,
    DateTime? readAt,
    bool clearReadAt = false,
    DateTime? resolvedAt,
    bool clearResolvedAt = false,
  }) => InboxEntry(
    id: id ?? this.id,
    nodeName: nodeName ?? this.nodeName,
    tab: tab ?? this.tab,
    alertState: alertState ?? this.alertState,
    blockedKind: clearBlockedKind ? null : (blockedKind ?? this.blockedKind),
    title: title ?? this.title,
    app: app ?? this.app,
    workspace: workspace ?? this.workspace,
    workspaceLabel: workspaceLabel ?? this.workspaceLabel,
    cwd: cwd ?? this.cwd,
    cwdLabel: cwdLabel ?? this.cwdLabel,
    msg: msg ?? this.msg,
    snippet: snippet ?? this.snippet,
    since: since ?? this.since,
    receivedAt: receivedAt ?? this.receivedAt,
    status: status ?? this.status,
    readAt: clearReadAt ? null : (readAt ?? this.readAt),
    resolvedAt: clearResolvedAt ? null : (resolvedAt ?? this.resolvedAt),
  );

  Map<String, Object?> toJson() => <String, Object?>{
    'id': id,
    'node_name': nodeName,
    'tab': tab,
    'alert_state': alertState.name,
    if (blockedKind != null) 'blocked_kind': blockedKind!.name,
    if (title.isNotEmpty) 'title': title,
    if (app.isNotEmpty) 'app': app,
    if (workspace.isNotEmpty) 'workspace': workspace,
    if (workspaceLabel.isNotEmpty) 'workspace_label': workspaceLabel,
    if (cwd.isNotEmpty) 'cwd': cwd,
    if (cwdLabel.isNotEmpty) 'cwd_label': cwdLabel,
    if (msg.isNotEmpty) 'msg': msg,
    if (snippet.isNotEmpty) 'snippet': snippet,
    if (since.isNotEmpty) 'since': since,
    'received_at': receivedAt.toUtc().toIso8601String(),
    'status': status.name,
    if (readAt != null) 'read_at': readAt!.toUtc().toIso8601String(),
    if (resolvedAt != null)
      'resolved_at': resolvedAt!.toUtc().toIso8601String(),
  };

  static InboxEntry? fromJson(Object? raw) {
    if (raw is! Map) return null;
    String str(String key) {
      final v = raw[key];
      return v is String ? v : '';
    }

    DateTime? parseTime(String key) {
      final v = raw[key];
      if (v is! String || v.isEmpty) return null;
      return DateTime.tryParse(v)?.toUtc();
    }

    final id = str('id');
    final nodeName = str('node_name');
    final tab = str('tab');
    final alertState = AgentState.fromWire(raw['alert_state']);
    final receivedAt = parseTime('received_at');
    final status = InboxItemStatus.fromWire(raw['status']);
    if (id.isEmpty ||
        nodeName.isEmpty ||
        tab.isEmpty ||
        alertState == null ||
        !isInboxAlertState(alertState) ||
        receivedAt == null ||
        status == null) {
      return null;
    }

    return InboxEntry(
      id: id,
      nodeName: nodeName,
      tab: tab,
      alertState: alertState,
      blockedKind: alertState == AgentState.blocked
          ? AgentBlockedKind.fromWire(raw['blocked_kind'])
          : null,
      title: str('title'),
      app: str('app'),
      workspace: str('workspace'),
      workspaceLabel: str('workspace_label'),
      cwd: str('cwd'),
      cwdLabel: str('cwd_label'),
      msg: str('msg'),
      snippet: str('snippet'),
      since: str('since'),
      receivedAt: receivedAt,
      status: status,
      readAt: parseTime('read_at'),
      resolvedAt: parseTime('resolved_at'),
    );
  }

  @override
  bool operator ==(Object other) =>
      other is InboxEntry &&
      other.id == id &&
      other.nodeName == nodeName &&
      other.tab == tab &&
      other.alertState == alertState &&
      other.blockedKind == blockedKind &&
      other.title == title &&
      other.app == app &&
      other.workspace == workspace &&
      other.workspaceLabel == workspaceLabel &&
      other.cwd == cwd &&
      other.cwdLabel == cwdLabel &&
      other.msg == msg &&
      other.snippet == snippet &&
      other.since == since &&
      other.receivedAt == receivedAt &&
      other.status == status &&
      other.readAt == readAt &&
      other.resolvedAt == resolvedAt;

  @override
  int get hashCode => Object.hash(
    id,
    nodeName,
    tab,
    alertState,
    blockedKind,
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
    status,
    readAt,
    resolvedAt,
  );

  @override
  String toString() =>
      'InboxEntry(id: $id, status: ${status.name}, state: ${alertState.name})';
}

/// One projected Inbox row pairing a persisted [InboxEntry] with its live
/// room state (when the node/tab is still present).
class InboxProjectionItem {
  const InboxProjectionItem({
    required this.entry,
    required this.liveNode,
    required this.liveAgent,
    required this.isLiveAlert,
  });

  final InboxEntry entry;
  final RoomNode? liveNode;
  final RoomAgent? liveAgent;

  /// True when the agent is currently online in the room with the exact same
  /// alert state and transition timestamp as [entry].
  final bool isLiveAlert;

  bool get isResolved => !isLiveAlert;

  /// True when the agent is currently online and still `blocked` on this alert.
  bool get isLiveBlocked =>
      isLiveAlert && entry.alertState == AgentState.blocked;

  /// True when the agent is currently online and still `error` on this alert.
  bool get isLiveError =>
      isLiveAlert && entry.alertState == AgentState.error;

  /// True when this item is pinned to the top `Needs Action` section (live
  /// `blocked` or live `error`).
  bool get isLiveActionRequired => isLiveBlocked || isLiveError;

  /// Live `blocked` reminders cannot be manually marked read until resolved.
  bool get canMarkRead => !isLiveBlocked;

  /// True when this item still requires the user's attention: any `unread`
  /// entry or any still-live `blocked` entry (even if previously opened).
  bool get needsAttention =>
      entry.status == InboxItemStatus.unread || isLiveBlocked;

  /// Counts toward the Inbox nav badge.
  bool get countsTowardBadge => needsAttention;

  /// Effective timestamp for relative age display.
  String get effectiveTimestamp => entry.since.isNotEmpty
      ? entry.since
      : entry.receivedAt.toUtc().toIso8601String();

  @override
  bool operator ==(Object other) =>
      other is InboxProjectionItem &&
      other.entry == entry &&
      other.liveNode?.name == liveNode?.name &&
      other.liveNode?.status == liveNode?.status &&
      other.liveAgent == liveAgent &&
      other.isLiveAlert == isLiveAlert;

  @override
  int get hashCode => Object.hash(
    entry,
    liveNode?.name,
    liveNode?.status,
    liveAgent,
    isLiveAlert,
  );
}

/// The projected Inbox state for a room: `Needs Action` live alerts,
/// chronological `Recent` stream, unread/badge counts, and live working/idle
/// counts for empty-state hints.
class InboxProjection {
  const InboxProjection({
    required this.needsActionItems,
    required this.recentItems,
    required this.unreadItems,
    required this.allItems,
    required this.badgeCount,
    required this.workingCount,
    required this.idleCount,
  });

  static const InboxProjection empty = InboxProjection(
    needsActionItems: <InboxProjectionItem>[],
    recentItems: <InboxProjectionItem>[],
    unreadItems: <InboxProjectionItem>[],
    allItems: <InboxProjectionItem>[],
    badgeCount: 0,
    workingCount: 0,
    idleCount: 0,
  );

  /// Live `blocked` and `error` alerts pinned to the top `Needs Action`
  /// section, ordered by urgency (`blocked` before `error`).
  final List<InboxProjectionItem> needsActionItems;

  /// Remaining persisted entries (`done` completions, resolved alerts, etc.,
  /// excluding items already shown in [needsActionItems]), sorted
  /// chronologically newest-first.
  final List<InboxProjectionItem> recentItems;

  /// Items needing attention (`unread` or still-live `blocked`), sorted by
  /// urgency.
  final List<InboxProjectionItem> unreadItems;

  /// All persisted entries sorted chronologically newest-first.
  final List<InboxProjectionItem> allItems;

  /// Nav badge count (equals [unreadItems.length]).
  final int badgeCount;

  final int workingCount;
  final int idleCount;

  int get unreadCount => unreadItems.length;

  /// True when both [needsActionItems] and [recentItems] are empty.
  bool get isEmpty => needsActionItems.isEmpty && recentItems.isEmpty;

  /// True when at least one `unread` item in [unreadItems] can be manually
  /// marked read (i.e. is not a live `blocked` alert).
  bool get hasMarkableUnreadItems => unreadItems.any(
    (item) => item.entry.status == InboxItemStatus.unread && item.canMarkRead,
  );
}

/// Projects [entries] against the latest [room] snapshot into an
/// [InboxProjection].
InboxProjection projectInbox(RoomInfo room, List<InboxEntry> entries) {
  final nodesByName = <String, RoomNode>{};
  final liveAgents = <String, RoomAgent>{};
  var workingCount = 0;
  var idleCount = 0;

  for (final node in room.nodes) {
    nodesByName[node.name] = node;
    if (!node.online) continue;
    for (final agent in node.agents) {
      liveAgents['${node.name}:${agent.tab}'] = agent;
      if (agent.state == AgentState.working) {
        workingCount += 1;
      } else if (agent.state == AgentState.idle) {
        idleCount += 1;
      }
    }
  }

  final allItems = <InboxProjectionItem>[];
  final unreadItems = <InboxProjectionItem>[];
  final needsActionItems = <InboxProjectionItem>[];
  final recentItems = <InboxProjectionItem>[];

  for (final entry in entries) {
    final liveNode = nodesByName[entry.nodeName];
    final liveAgent = (liveNode != null && liveNode.online)
        ? liveAgents['${entry.nodeName}:${entry.tab}']
        : null;
    final isLiveAlert =
        liveAgent != null &&
        liveAgent.state == entry.alertState &&
        entry.since == liveAgent.effectiveSince.trim() &&
        (entry.since.isNotEmpty || entry.resolvedAt == null);
    final item = InboxProjectionItem(
      entry: entry,
      liveNode: liveNode,
      liveAgent: liveAgent,
      isLiveAlert: isLiveAlert,
    );
    allItems.add(item);
    if (item.needsAttention) {
      unreadItems.add(item);
    }
    if (item.isLiveActionRequired) {
      needsActionItems.add(item);
    } else {
      recentItems.add(item);
    }
  }

  needsActionItems.sort(_compareUnreadProjectionItems);
  recentItems.sort(_compareAllProjectionItems);
  unreadItems.sort(_compareUnreadProjectionItems);
  allItems.sort(_compareAllProjectionItems);

  return InboxProjection(
    needsActionItems: List<InboxProjectionItem>.unmodifiable(needsActionItems),
    recentItems: List<InboxProjectionItem>.unmodifiable(recentItems),
    unreadItems: List<InboxProjectionItem>.unmodifiable(unreadItems),
    allItems: List<InboxProjectionItem>.unmodifiable(allItems),
    badgeCount: unreadItems.length,
    workingCount: workingCount,
    idleCount: idleCount,
  );
}

/// Reconciles persisted [entries] with a fresh live [room] snapshot:
/// - New online `blocked`/`error`/`done` agents are added as `unread`.
/// - Matching live entries refresh metadata and clear `resolvedAt` without
///   changing their `status`.
/// - When an alert is no longer live on an online node (agent switched to
///   `working`/`idle`, switched to another alert, or tab was closed):
///   - Unresolved entries (`resolvedAt == null`) have `resolvedAt` stamped to
///     [now], and if still `unread`, automatically transition to `read`
///     (`readAt = now`) so they leave `Unread` and settle into `All` history.
///   - Already-resolved entries (`resolvedAt != null`) that were manually
///     marked `unread` remain `unread` unless superseded by a brand-new live
///     alert on the same `(node, tab)`.
/// - When an entry's node is offline (or absent from [room]):
///   - Unresolved `unread` entries preserve both `unread` and
///     `resolvedAt == null` so transient disconnects do not silently clear
///     reminders and reconnecting online can still auto-read if resolved.
///   - Unresolved `read` entries have `resolvedAt` stamped to [now] so 7-day
///     history housekeeping purges them cleanly.
/// - Runs [applyInboxHousekeeping] at the end.
List<InboxEntry> reconcileInboxWithRoom(
  List<InboxEntry> entries,
  RoomInfo room, {
  required DateTime now,
}) {
  final nowUtc = now.toUtc();
  final byId = <String, InboxEntry>{
    for (final entry in entries) entry.id: entry,
  };
  final onlineNodes = <String>{
    for (final node in room.nodes)
      if (node.online) node.name,
  };
  final matchedLiveIds = <String>{};
  final activeLiveTabs = <String>{};
  final newlyLiveTabs = <String>{};

  for (final node in room.nodes) {
    if (!node.online) continue;
    for (final agent in node.agents) {
      if (!isInboxAlertState(agent.state)) continue;
      final since = agent.effectiveSince.trim();
      var id = inboxEntryId(
        nodeName: node.name,
        tab: agent.tab,
        state: agent.state,
        since: since,
      );

      // If `since` is empty, match an existing unresolved push entry for the
      // same (node, tab, state) so a push-ingested alert does not duplicate.
      if (since.isEmpty && !byId.containsKey(id)) {
        for (final existing in byId.values) {
          if (existing.nodeName == node.name &&
              existing.tab == agent.tab &&
              existing.alertState == agent.state &&
              existing.since.isEmpty &&
              existing.resolvedAt == null) {
            id = existing.id;
            break;
          }
        }
      }

      matchedLiveIds.add(id);
      final tabKey = '${node.name}:${agent.tab}';
      activeLiveTabs.add(tabKey);
      final existing = byId[id];
      final allowSnippet = isInboxSnippetState(agent.state);
      if (existing != null) {
        byId[id] = existing.copyWith(
          blockedKind: agent.state == AgentState.blocked ? agent.kind : null,
          clearBlockedKind:
              agent.state != AgentState.blocked || agent.kind == null,
          title: agent.title,
          app: agent.app,
          workspace: agent.workspace,
          workspaceLabel: agent.workspaceLabel,
          cwd: agent.cwd,
          cwdLabel: agent.cwdLabel,
          msg: agent.status.msg,
          snippet: allowSnippet
              ? (agent.snippet.isNotEmpty ? agent.snippet : existing.snippet)
              : '',
          since: since,
          clearResolvedAt: true,
        );
      } else {
        newlyLiveTabs.add(tabKey);
        byId[id] = InboxEntry(
          id: id,
          nodeName: node.name,
          tab: agent.tab,
          alertState: agent.state,
          blockedKind: agent.state == AgentState.blocked ? agent.kind : null,
          title: agent.title,
          app: agent.app,
          workspace: agent.workspace,
          workspaceLabel: agent.workspaceLabel,
          cwd: agent.cwd,
          cwdLabel: agent.cwdLabel,
          msg: agent.status.msg,
          snippet: allowSnippet ? agent.snippet : '',
          since: since,
          receivedAt: nowUtc,
        );
      }
    }
  }

  final updated = <InboxEntry>[];
  for (final raw in byId.values) {
    var entry = raw;
    final isLive = matchedLiveIds.contains(entry.id);
    final wasUnresolved = raw.resolvedAt == null;
    final nodeOnline = onlineNodes.contains(entry.nodeName);
    if (!isLive &&
        wasUnresolved &&
        (nodeOnline || entry.status == InboxItemStatus.read)) {
      entry = entry.copyWith(resolvedAt: nowUtc);
      if (nodeOnline && entry.status == InboxItemStatus.unread) {
        entry = entry.copyWith(
          status: InboxItemStatus.read,
          readAt: nowUtc,
        );
      }
    }
    final tabKey = '${entry.nodeName}:${entry.tab}';
    if (!isLive &&
        entry.status == InboxItemStatus.unread &&
        entry.resolvedAt != null &&
        activeLiveTabs.contains(tabKey) &&
        newlyLiveTabs.contains(tabKey)) {
      entry = entry.copyWith(
        status: InboxItemStatus.read,
        readAt: nowUtc,
      );
    }
    updated.add(entry);
  }

  return applyInboxHousekeeping(updated, now: nowUtc);
}

/// Ingests decrypted push alerts drained from the iOS NotificationService
/// queue into [entries] for [roomId].
List<InboxEntry> ingestDeliveredPushAlerts(
  List<InboxEntry> entries,
  List<DeliveredPushAlert> alerts, {
  required String roomId,
  required DateTime now,
}) {
  if (alerts.isEmpty || roomId.isEmpty) {
    return List<InboxEntry>.unmodifiable(entries);
  }
  final nowUtc = now.toUtc();
  final byId = <String, InboxEntry>{
    for (final entry in entries) entry.id: entry,
  };

  for (final alert in alerts) {
    if (alert.room != roomId) continue;
    final state = AgentState.fromWire(alert.state);
    if (state == null || !isInboxAlertState(state)) continue;
    final since = alert.since.trim();
    final id = inboxEntryId(
      nodeName: alert.node,
      tab: alert.tab,
      state: state,
      since: since,
      pushEnvelopeId: alert.id,
    );
    final allowSnippet = isInboxSnippetState(state);
    final existing = byId[id];
    if (existing != null) {
      // If live RoomInfo created this entry before the delivered push queue
      // drained, backfill the alert's screen-tail snippet without resetting
      // read/archive status.
      if (allowSnippet) {
        if (existing.snippet.isEmpty && alert.snippet.isNotEmpty) {
          byId[id] = existing.copyWith(snippet: alert.snippet);
        }
      } else if (existing.snippet.isNotEmpty) {
        byId[id] = existing.copyWith(snippet: '');
      }
      continue;
    }

    if (since.isEmpty) {
      String? matchId;
      for (final candidate in byId.values) {
        if (candidate.nodeName == alert.node &&
            candidate.tab == alert.tab &&
            candidate.alertState == state &&
            candidate.since.isEmpty &&
            candidate.resolvedAt == null) {
          matchId = candidate.id;
          break;
        }
      }
      if (matchId != null) {
        final matched = byId[matchId]!;
        if (allowSnippet) {
          if (matched.snippet.isEmpty && alert.snippet.isNotEmpty) {
            byId[matchId] = matched.copyWith(snippet: alert.snippet);
          }
        } else if (matched.snippet.isNotEmpty) {
          byId[matchId] = matched.copyWith(snippet: '');
        }
        continue;
      }
    }

    final inserted = InboxEntry(
      id: id,
      nodeName: alert.node,
      tab: alert.tab,
      alertState: state,
      blockedKind: state == AgentState.blocked
          ? AgentBlockedKind.fromWire(alert.kind)
          : null,
      title: alert.title,
      app: alert.app,
      workspace: alert.workspace,
      workspaceLabel: alert.workspaceLabel,
      cwd: alert.cwd,
      cwdLabel: alert.cwdLabel,
      msg: alert.msg,
      snippet: allowSnippet ? alert.snippet : '',
      since: since,
      receivedAt: alert.receivedAt?.toUtc() ?? nowUtc,
    );
    byId[id] = inserted;

    // Supersede older unread resolved entries for the same (node, tab).
    for (final key in byId.keys.toList()) {
      if (key == id) continue;
      final existing = byId[key]!;
      if (existing.nodeName == inserted.nodeName &&
          existing.tab == inserted.tab &&
          existing.status == InboxItemStatus.unread &&
          existing.resolvedAt != null &&
          !existing.receivedAt.isAfter(inserted.receivedAt)) {
        byId[key] = existing.copyWith(
          status: InboxItemStatus.read,
          readAt: nowUtc,
        );
      }
    }
  }

  return applyInboxHousekeeping(byId.values.toList(), now: nowUtc);
}

/// Marks a single entry as `read`.
List<InboxEntry> markInboxEntryRead(
  List<InboxEntry> entries,
  String id, {
  required DateTime now,
}) {
  final nowUtc = now.toUtc();
  return List<InboxEntry>.unmodifiable([
    for (final entry in entries)
      if (entry.id == id && entry.status == InboxItemStatus.unread)
        entry.copyWith(status: InboxItemStatus.read, readAt: nowUtc)
      else
        entry,
  ]);
}

/// Marks a single entry as `unread`.
List<InboxEntry> markInboxEntryUnread(List<InboxEntry> entries, String id) {
  return List<InboxEntry>.unmodifiable([
    for (final entry in entries)
      if (entry.id == id)
        entry.copyWith(
          status: InboxItemStatus.unread,
          clearReadAt: true,
        )
      else
        entry,
  ]);
}

/// Marks all `unread` entries whose `id` is not in [skipIds] as `read`.
List<InboxEntry> markAllInboxRead(
  List<InboxEntry> entries, {
  required DateTime now,
  Set<String> skipIds = const <String>{},
}) {
  final nowUtc = now.toUtc();
  return List<InboxEntry>.unmodifiable([
    for (final entry in entries)
      if (entry.status == InboxItemStatus.unread && !skipIds.contains(entry.id))
        entry.copyWith(status: InboxItemStatus.read, readAt: nowUtc)
      else
        entry,
  ]);
}

/// Marks all `unread` entries for `(nodeName, tab)` as `read`.
List<InboxEntry> markTabInboxEntriesRead(
  List<InboxEntry> entries, {
  required String nodeName,
  required String tab,
  required DateTime now,
}) {
  final nowUtc = now.toUtc();
  return List<InboxEntry>.unmodifiable([
    for (final entry in entries)
      if (entry.status == InboxItemStatus.unread &&
          entry.nodeName == nodeName &&
          entry.tab == tab)
        entry.copyWith(status: InboxItemStatus.read, readAt: nowUtc)
      else
        entry,
  ]);
}

/// Identifies one dismissed alert scoped to its originating node.
typedef DismissedAlertTarget = ({String id, String node});

/// Returns true when [entry] corresponds to the opaque alert envelope
/// [alertId] in [roomId] (and [nodeName], when provided).
bool inboxEntryMatchesAlertId(
  InboxEntry entry, {
  required String roomId,
  required String alertId,
  String? nodeName,
}) {
  final trimmedAlertId = alertId.trim();
  if (roomId.isEmpty || trimmedAlertId.isEmpty) return false;
  if (nodeName != null && nodeName.isNotEmpty && entry.nodeName != nodeName) {
    return false;
  }
  final trimmedSince = entry.since.trim();
  if (trimmedSince.isNotEmpty) {
    final computed = computeAlertEnvelopeId(
      roomId: roomId,
      nodeName: entry.nodeName,
      tab: entry.tab,
      state: entry.alertState.name,
      since: trimmedSince,
    );
    if (computed == trimmedAlertId) return true;
  }
  return entry.id ==
      '${entry.nodeName}:${entry.tab}:${entry.alertState.name}:push:$trimmedAlertId';
}

/// Marks any Inbox entries matching [dismissed] in [roomId] as `read` and
/// `resolved`, then applies history housekeeping.
List<InboxEntry> dismissInboxAlerts(
  List<InboxEntry> entries, {
  required String roomId,
  required Iterable<DismissedAlertTarget> dismissed,
  required DateTime now,
}) {
  final targets = dismissed.toList(growable: false);
  if (targets.isEmpty || roomId.isEmpty || entries.isEmpty) {
    return entries;
  }
  final nowUtc = now.toUtc();
  var changed = false;
  final updated = <InboxEntry>[];
  for (final entry in entries) {
    var matched = false;
    for (final target in targets) {
      if (inboxEntryMatchesAlertId(
        entry,
        roomId: roomId,
        alertId: target.id,
        nodeName: target.node,
      )) {
        matched = true;
        break;
      }
    }
    if (matched &&
        (entry.status == InboxItemStatus.unread || entry.resolvedAt == null)) {
      updated.add(
        entry.copyWith(
          status: InboxItemStatus.read,
          readAt: entry.readAt ?? nowUtc,
          resolvedAt: entry.resolvedAt ?? nowUtc,
        ),
      );
      changed = true;
    } else {
      updated.add(entry);
    }
  }
  if (!changed) return entries;
  return applyInboxHousekeeping(updated, now: nowUtc);
}

/// Applies automatic history housekeeping:
/// 1. Never purges `unread` entries or still-live (`resolvedAt == null`) `read`
///    entries.
/// 2. Purges resolved `read` entries whose retention anchor
///    `max(readAt ?? resolvedAt, resolvedAt)` is at least [kInboxHistoryMaxAge]
///    ago.
/// 3. Caps total resolved `read` entries to [kInboxHistoryMaxCount], keeping
///    the newest by anchor (tie-breaking by `receivedAt` desc, then `id` asc).
List<InboxEntry> applyInboxHousekeeping(
  List<InboxEntry> entries, {
  required DateTime now,
}) {
  final nowUtc = now.toUtc();
  final retained = <InboxEntry>[];
  final resolvedRead = <InboxEntry>[];

  for (final entry in entries) {
    if (entry.status == InboxItemStatus.read && entry.resolvedAt != null) {
      final anchor = _historyAnchor(entry);
      if (nowUtc.difference(anchor) < kInboxHistoryMaxAge) {
        resolvedRead.add(entry);
      }
    } else {
      retained.add(entry);
    }
  }

  if (resolvedRead.length > kInboxHistoryMaxCount) {
    resolvedRead.sort((a, b) {
      final byAnchor = _historyAnchor(b).compareTo(_historyAnchor(a));
      if (byAnchor != 0) return byAnchor;
      final byReceived = b.receivedAt.compareTo(a.receivedAt);
      if (byReceived != 0) return byReceived;
      return a.id.compareTo(b.id);
    });
    resolvedRead.removeRange(kInboxHistoryMaxCount, resolvedRead.length);
  }

  return List<InboxEntry>.unmodifiable(<InboxEntry>[
    ...retained,
    ...resolvedRead,
  ]);
}

DateTime _historyAnchor(InboxEntry entry) {
  final resolvedAt = entry.resolvedAt!;
  return (entry.readAt != null && entry.readAt!.isAfter(resolvedAt))
      ? entry.readAt!
      : resolvedAt;
}

int _inboxBucket(InboxProjectionItem item) {
  if (!item.isLiveAlert) return 3;
  return switch (item.entry.alertState) {
    AgentState.blocked => 0,
    AgentState.error => 1,
    AgentState.done => 2,
    AgentState.working => 3,
    AgentState.idle => 3,
  };
}

int _compareUnreadProjectionItems(
  InboxProjectionItem a,
  InboxProjectionItem b,
) {
  final byBucket = _inboxBucket(a).compareTo(_inboxBucket(b));
  if (byBucket != 0) return byBucket;

  if (a.isLiveAlert && b.isLiveAlert) {
    final byTime = _compareSince(
      a.entry.since,
      b.entry.since,
      oldestFirst: a.entry.alertState == AgentState.blocked,
    );
    if (byTime != 0) return byTime;
  } else {
    final byReceived = b.entry.receivedAt.compareTo(a.entry.receivedAt);
    if (byReceived != 0) return byReceived;
  }

  final byNode = a.entry.nodeName.compareTo(b.entry.nodeName);
  if (byNode != 0) return byNode;
  final byTab = a.entry.tab.compareTo(b.entry.tab);
  if (byTab != 0) return byTab;
  return a.entry.id.compareTo(b.entry.id);
}

DateTime _chronologicalTimestamp(InboxEntry entry) {
  if (entry.since.isNotEmpty) {
    final parsed = DateTime.tryParse(entry.since)?.toUtc();
    if (parsed != null) return parsed;
  }
  return entry.receivedAt;
}

int _compareAllProjectionItems(InboxProjectionItem a, InboxProjectionItem b) {
  final aTime = _chronologicalTimestamp(a.entry);
  final bTime = _chronologicalTimestamp(b.entry);
  final byTime = bTime.compareTo(aTime);
  if (byTime != 0) return byTime;
  final byReceived = b.entry.receivedAt.compareTo(a.entry.receivedAt);
  if (byReceived != 0) return byReceived;
  final byNode = a.entry.nodeName.compareTo(b.entry.nodeName);
  if (byNode != 0) return byNode;
  final byTab = a.entry.tab.compareTo(b.entry.tab);
  if (byTab != 0) return byTab;
  return a.entry.id.compareTo(b.entry.id);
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
