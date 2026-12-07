import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/core/domain/delivered_push_alert.dart';
import 'package:conduit/features/room/domain/room_info.dart';

export 'package:conduit/core/domain/agent_display.dart'
    show formatCompactRelativeTime;

/// How long a read + resolved Inbox reminder waits before being auto-archived.
const Duration kInboxAutoArchiveAfter = Duration(hours: 1);

/// How long an archived Inbox reminder is retained before being auto-purged.
const Duration kInboxArchivedMaxAge = Duration(days: 7);

/// Maximum number of archived Inbox reminders retained per room.
const int kInboxArchivedMaxCount = 200;

/// Lifecycle status of a persisted Inbox reminder.
enum InboxItemStatus {
  unread,
  read,
  archived;

  static InboxItemStatus? fromWire(Object? value) {
    for (final status in values) {
      if (status.name == value) return status;
    }
    return null;
  }
}

/// Top-level filter tabs on the Inbox page.
enum InboxFilter { inbox, unread, archived }

/// Returns true when [state] is an actionable alert state tracked by Inbox.
bool isInboxAlertState(AgentState state) =>
    state == AgentState.blocked ||
    state == AgentState.error ||
    state == AgentState.done;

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
    DateTime? archivedAt,
  }) : receivedAt = receivedAt.toUtc(),
       readAt = readAt?.toUtc(),
       resolvedAt = resolvedAt?.toUtc(),
       archivedAt = archivedAt?.toUtc();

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
  final DateTime? archivedAt;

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
    DateTime? archivedAt,
    bool clearArchivedAt = false,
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
    archivedAt: clearArchivedAt ? null : (archivedAt ?? this.archivedAt),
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
    if (archivedAt != null)
      'archived_at': archivedAt!.toUtc().toIso8601String(),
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
      archivedAt: parseTime('archived_at'),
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
      other.resolvedAt == resolvedAt &&
      other.archivedAt == archivedAt;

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
    archivedAt,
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

  /// Live `blocked` reminders cannot be archived until resolved.
  bool get canArchive => !(isLiveAlert && entry.alertState == AgentState.blocked);

  /// Counts toward the Inbox nav badge: any `unread` item plus any non-archived
  /// live `blocked` item (so an active blocker never hides behind "read").
  bool get countsTowardBadge =>
      entry.status == InboxItemStatus.unread ||
      (entry.status != InboxItemStatus.archived &&
          isLiveAlert &&
          entry.alertState == AgentState.blocked);

  /// Effective timestamp for relative age display.
  String get effectiveTimestamp => entry.since.isNotEmpty
      ? entry.since
      : entry.receivedAt.toUtc().toIso8601String();

  @override
  bool operator ==(Object other) =>
      other is InboxProjectionItem &&
      other.entry == entry &&
      other.liveNode?.name == liveNode?.name &&
      other.liveNode?.online == liveNode?.online &&
      other.liveAgent == liveAgent &&
      other.isLiveAlert == isLiveAlert;

  @override
  int get hashCode =>
      Object.hash(entry, liveNode?.name, liveNode?.online, liveAgent, isLiveAlert);
}

/// The projected Inbox state for a room: filtered lists, badge/unread counts,
/// and live working/idle counts for empty-state hints.
class InboxProjection {
  const InboxProjection({
    required this.inboxItems,
    required this.unreadItems,
    required this.archivedItems,
    required this.badgeCount,
    required this.workingCount,
    required this.idleCount,
  });

  static const InboxProjection empty = InboxProjection(
    inboxItems: <InboxProjectionItem>[],
    unreadItems: <InboxProjectionItem>[],
    archivedItems: <InboxProjectionItem>[],
    badgeCount: 0,
    workingCount: 0,
    idleCount: 0,
  );

  /// All non-archived items (`unread` + `read`), sorted for triage.
  final List<InboxProjectionItem> inboxItems;

  /// Subset of [inboxItems] whose status is `unread`.
  final List<InboxProjectionItem> unreadItems;

  /// Archived items sorted newest `archivedAt ?? receivedAt` first.
  final List<InboxProjectionItem> archivedItems;

  /// Nav badge count (`unread` items + non-archived live `blocked` items).
  final int badgeCount;

  final int workingCount;
  final int idleCount;

  int get unreadCount => unreadItems.length;

  /// True when at least one `read` + resolved item exists in [inboxItems].
  bool get hasArchivableReadItems => inboxItems.any(
    (item) => item.entry.status == InboxItemStatus.read && item.isResolved,
  );

  List<InboxProjectionItem> itemsFor(InboxFilter filter) => switch (filter) {
    InboxFilter.inbox => inboxItems,
    InboxFilter.unread => unreadItems,
    InboxFilter.archived => archivedItems,
  };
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

  final inboxItems = <InboxProjectionItem>[];
  final archivedItems = <InboxProjectionItem>[];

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
    if (entry.status == InboxItemStatus.archived) {
      archivedItems.add(item);
    } else {
      inboxItems.add(item);
    }
  }

  inboxItems.sort(_compareInboxProjectionItems);
  archivedItems.sort(_compareArchivedProjectionItems);

  final unreadItems = <InboxProjectionItem>[
    for (final item in inboxItems)
      if (item.entry.status == InboxItemStatus.unread) item,
  ];

  var badgeCount = 0;
  for (final item in inboxItems) {
    if (item.countsTowardBadge) {
      badgeCount += 1;
    }
  }

  return InboxProjection(
    inboxItems: List<InboxProjectionItem>.unmodifiable(inboxItems),
    unreadItems: List<InboxProjectionItem>.unmodifiable(unreadItems),
    archivedItems: List<InboxProjectionItem>.unmodifiable(archivedItems),
    badgeCount: badgeCount,
    workingCount: workingCount,
    idleCount: idleCount,
  );
}

/// Reconciles persisted [entries] with a fresh live [room] snapshot:
/// - New online `blocked`/`error`/`done` agents are added as `unread`.
/// - Matching live entries refresh metadata and clear `resolvedAt` without
///   changing their `status`.
/// - Entries no longer live in [room] have `resolvedAt` stamped to [now] (when
///   not already set).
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
    if (!isLive && wasUnresolved) {
      entry = entry.copyWith(resolvedAt: nowUtc);
    }
    final tabKey = '${entry.nodeName}:${entry.tab}';
    if (!isLive &&
        entry.status != InboxItemStatus.archived &&
        entry.resolvedAt != null &&
        activeLiveTabs.contains(tabKey) &&
        (newlyLiveTabs.contains(tabKey) || wasUnresolved)) {
      entry = entry.copyWith(
        status: InboxItemStatus.archived,
        archivedAt: nowUtc,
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
    final existing = byId[id];
    if (existing != null) {
      // If live RoomInfo created this entry before the delivered push queue
      // drained, backfill the alert's screen-tail snippet without resetting
      // read/archive status.
      if (existing.snippet.isEmpty && alert.snippet.isNotEmpty) {
        byId[id] = existing.copyWith(snippet: alert.snippet);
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
        if (matched.snippet.isEmpty && alert.snippet.isNotEmpty) {
          byId[matchId] = matched.copyWith(snippet: alert.snippet);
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
      snippet: alert.snippet,
      since: since,
      receivedAt: alert.receivedAt?.toUtc() ?? nowUtc,
    );
    byId[id] = inserted;

    // Supersede older non-archived resolved entries for the same (node, tab).
    for (final key in byId.keys.toList()) {
      if (key == id) continue;
      final existing = byId[key]!;
      if (existing.nodeName == inserted.nodeName &&
          existing.tab == inserted.tab &&
          existing.status != InboxItemStatus.archived &&
          existing.resolvedAt != null &&
          !existing.receivedAt.isAfter(inserted.receivedAt)) {
        byId[key] = existing.copyWith(
          status: InboxItemStatus.archived,
          archivedAt: nowUtc,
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

/// Marks a single entry as `unread` (also unarchiving it if archived).
List<InboxEntry> markInboxEntryUnread(List<InboxEntry> entries, String id) {
  return List<InboxEntry>.unmodifiable([
    for (final entry in entries)
      if (entry.id == id)
        entry.copyWith(
          status: InboxItemStatus.unread,
          clearReadAt: true,
          clearArchivedAt: true,
        )
      else
        entry,
  ]);
}

/// Archives a single entry.
List<InboxEntry> archiveInboxEntry(
  List<InboxEntry> entries,
  String id, {
  required DateTime now,
}) {
  final nowUtc = now.toUtc();
  return List<InboxEntry>.unmodifiable([
    for (final entry in entries)
      if (entry.id == id)
        entry.copyWith(status: InboxItemStatus.archived, archivedAt: nowUtc)
      else
        entry,
  ]);
}

/// Restores an archived entry back to Inbox (as `read` by default, or `unread`
/// when [asUnread] is true).
List<InboxEntry> unarchiveInboxEntry(
  List<InboxEntry> entries,
  String id, {
  bool asUnread = false,
  DateTime? now,
}) {
  final nowUtc = (now ?? DateTime.now()).toUtc();
  return List<InboxEntry>.unmodifiable([
    for (final entry in entries)
      if (entry.id == id)
        asUnread
            ? entry.copyWith(
                status: InboxItemStatus.unread,
                clearReadAt: true,
                clearArchivedAt: true,
              )
            : entry.copyWith(
                status: InboxItemStatus.read,
                readAt: nowUtc,
                clearArchivedAt: true,
              )
      else
        entry,
  ]);
}

/// Marks all `unread` entries as `read`.
List<InboxEntry> markAllInboxRead(
  List<InboxEntry> entries, {
  required DateTime now,
}) {
  final nowUtc = now.toUtc();
  return List<InboxEntry>.unmodifiable([
    for (final entry in entries)
      if (entry.status == InboxItemStatus.unread)
        entry.copyWith(status: InboxItemStatus.read, readAt: nowUtc)
      else
        entry,
  ]);
}

/// Archives all entries that are both `read` and resolved (`resolvedAt != null`).
List<InboxEntry> archiveReadResolvedInboxEntries(
  List<InboxEntry> entries, {
  required DateTime now,
}) {
  final nowUtc = now.toUtc();
  return List<InboxEntry>.unmodifiable([
    for (final entry in entries)
      if (entry.status == InboxItemStatus.read && entry.resolvedAt != null)
        entry.copyWith(status: InboxItemStatus.archived, archivedAt: nowUtc)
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

/// Applies automatic lifecycle housekeeping:
/// 1. Auto-archives any entry with `status == read` and `resolvedAt != null`
///    whose `max(readAt ?? resolvedAt, resolvedAt)` is at least
///    [kInboxAutoArchiveAfter] ago.
/// 2. Purges `archived` entries whose `archivedAt ?? receivedAt` is at least
///    [kInboxArchivedMaxAge] ago.
/// 3. Caps total `archived` entries to [kInboxArchivedMaxCount], keeping the
///    newest by `archivedAt ?? receivedAt`.
List<InboxEntry> applyInboxHousekeeping(
  List<InboxEntry> entries, {
  required DateTime now,
}) {
  final nowUtc = now.toUtc();
  final active = <InboxEntry>[];
  final archived = <InboxEntry>[];

  for (final raw in entries) {
    var entry = raw;
    if (entry.status == InboxItemStatus.read && entry.resolvedAt != null) {
      final resolvedAt = entry.resolvedAt!;
      final readAt = entry.readAt ?? resolvedAt;
      final anchor = readAt.isAfter(resolvedAt) ? readAt : resolvedAt;
      if (nowUtc.difference(anchor) >= kInboxAutoArchiveAfter) {
        entry = entry.copyWith(
          status: InboxItemStatus.archived,
          archivedAt: nowUtc,
        );
      }
    }

    if (entry.status == InboxItemStatus.archived) {
      final archivedTime = entry.archivedAt ?? entry.receivedAt;
      if (nowUtc.difference(archivedTime) < kInboxArchivedMaxAge) {
        archived.add(entry);
      }
    } else {
      active.add(entry);
    }
  }

  if (archived.length > kInboxArchivedMaxCount) {
    archived.sort((a, b) {
      final aTime = a.archivedAt ?? a.receivedAt;
      final bTime = b.archivedAt ?? b.receivedAt;
      final byTime = bTime.compareTo(aTime);
      if (byTime != 0) return byTime;
      return a.id.compareTo(b.id);
    });
    archived.removeRange(kInboxArchivedMaxCount, archived.length);
  }

  return List<InboxEntry>.unmodifiable(<InboxEntry>[...active, ...archived]);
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

int _compareInboxProjectionItems(InboxProjectionItem a, InboxProjectionItem b) {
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

int _compareArchivedProjectionItems(
  InboxProjectionItem a,
  InboxProjectionItem b,
) {
  final aTime = a.entry.archivedAt ?? a.entry.receivedAt;
  final bTime = b.entry.archivedAt ?? b.entry.receivedAt;
  final byTime = bTime.compareTo(aTime);
  if (byTime != 0) return byTime;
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
