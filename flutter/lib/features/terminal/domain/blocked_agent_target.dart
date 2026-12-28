import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

final RegExp _numericWorkspacePattern = RegExp(r'^\d+$');

/// One actionable `blocked` agent tab in the room that the user can jump to
/// from inside the terminal flow.
class BlockedAgentTarget {
  const BlockedAgentTarget({
    required this.nodeName,
    required this.tab,
    this.title = '',
    this.app = '',
    this.workspaceLabel = '',
    this.cwd = '',
    this.cwdLabel = '',
    this.blockedKind,
    this.msg = '',
    this.since = '',
    this.previewSnippet = '',
    this.previewTimestamp = '',
  });

  final String nodeName;
  final String tab;
  final String title;
  final String app;
  final String workspaceLabel;
  final String cwd;
  final String cwdLabel;
  final AgentBlockedKind? blockedKind;
  final String msg;

  /// RFC3339 timestamp when the agent entered `blocked`, used for deterministic
  /// oldest-first ordering matching Inbox.
  final String since;

  /// Optional screen-tail preview snippet (e.g. from Inbox / push alert).
  final String previewSnippet;

  /// Optional timestamp string for the switching-overlay preview card.
  final String previewTimestamp;

  /// Short tab label prioritizing an explicit non-generic title, then folder
  /// name, then raw title / tab id.
  String get compactTabLabel {
    final trimmedTitle = title.trim();
    if (trimmedTitle.isNotEmpty && !isGenericAgentTitle(trimmedTitle, app)) {
      return trimmedTitle;
    }
    final trimmedCwd = cwd.trim();
    if (trimmedCwd.isNotEmpty) {
      return trimmedCwd == '~' ? '~' : baseName(trimmedCwd);
    }
    final trimmedCwdLabel = cwdLabel.trim();
    if (trimmedCwdLabel.isNotEmpty) {
      return trimmedCwdLabel;
    }
    final trimmedWs = workspaceLabel.trim();
    if (trimmedWs.isNotEmpty && !_numericWorkspacePattern.hasMatch(trimmedWs)) {
      return trimmedWs;
    }
    if (trimmedTitle.isNotEmpty) {
      return trimmedTitle;
    }
    return tab;
  }

  /// Compact display label for in-terminal triage UI: shows [nodeName] when
  /// jumping to a different node than [currentNodeName], or [compactTabLabel]
  /// when staying on the same node.
  String displayLabel({String? currentNodeName}) {
    final current = currentNodeName?.trim() ?? '';
    if (current.isNotEmpty && current != nodeName) {
      return nodeName;
    }
    return compactTabLabel;
  }

  @override
  bool operator ==(Object other) =>
      other is BlockedAgentTarget &&
      other.nodeName == nodeName &&
      other.tab == tab &&
      other.title == title &&
      other.app == app &&
      other.workspaceLabel == workspaceLabel &&
      other.cwd == cwd &&
      other.cwdLabel == cwdLabel &&
      other.blockedKind == blockedKind &&
      other.msg == msg &&
      other.since == since &&
      other.previewSnippet == previewSnippet &&
      other.previewTimestamp == previewTimestamp;

  @override
  int get hashCode => Object.hash(
    nodeName,
    tab,
    title,
    app,
    workspaceLabel,
    cwd,
    cwdLabel,
    blockedKind,
    msg,
    since,
    previewSnippet,
    previewTimestamp,
  );

  @override
  String toString() =>
      'BlockedAgentTarget(nodeName: $nodeName, tab: $tab, title: $title, '
      'since: $since)';
}

/// Live multiplexer tabs observed on an open terminal session, used to
/// reconcile stale room snapshots against fresh `TermState`.
class LiveSessionTabsSnapshot {
  const LiveSessionTabsSnapshot({
    required this.nodeName,
    required this.tabs,
    this.isLiveConnected = true,
  });

  final String nodeName;
  final List<TerminalTab> tabs;

  /// True when [tabs] come from a live connected `TermState` rather than
  /// room-snapshot fallback tabs.
  final bool isLiveConnected;
}

/// Resolves the ordered queue of other `blocked` agents in the room, excluding
/// the currently viewed `(currentNodeName, currentTabId)`.
///
/// Ordering matches Inbox's `_compareUnreadProjectionItems` for live `blocked`
/// items:
/// 1. `since` timestamp oldest-first (valid RFC3339 timestamps before empty)
/// 2. `nodeName` ascending
/// 3. `tab` ascending
///
/// Reconciles against [liveSessions] so:
/// - A tab that a live connected `TermState` already knows is no longer
///   blocked (or was closed) is excluded even before the room snapshot catches
///   up.
/// - A background tab that a live connected `TermState` already knows is
///   blocked is included immediately.
List<BlockedAgentTarget> resolveBlockedAgentTargets({
  RoomInfo? room,
  InboxProjection? inboxProjection,
  Iterable<LiveSessionTabsSnapshot> liveSessions =
      const <LiveSessionTabsSnapshot>[],
  String? currentNodeName,
  String? currentTabId,
}) {
  final byKey = <String, BlockedAgentTarget>{};

  // 1. Seed from Inbox projection (already reconciled with live room nodes and
  // carrying push preview snippets/timestamps).
  if (inboxProjection != null) {
    for (final item in inboxProjection.unreadItems) {
      if (!item.isLiveBlocked) continue;
      final entry = item.entry;
      final live = item.liveAgent;
      final key = '${entry.nodeName}:${entry.tab}';
      byKey[key] = BlockedAgentTarget(
        nodeName: entry.nodeName,
        tab: entry.tab,
        title: live != null && live.title.isNotEmpty ? live.title : entry.title,
        app: live != null && live.app.isNotEmpty ? live.app : entry.app,
        workspaceLabel: live != null && live.workspaceLabel.isNotEmpty
            ? live.workspaceLabel
            : entry.workspaceLabel,
        cwd: live != null && live.cwd.isNotEmpty ? live.cwd : entry.cwd,
        cwdLabel: live != null && live.cwdLabel.isNotEmpty
            ? live.cwdLabel
            : entry.cwdLabel,
        blockedKind: live?.kind ?? entry.blockedKind,
        msg: live != null && live.status.msg.isNotEmpty
            ? live.status.msg
            : entry.msg,
        since: live != null && live.effectiveSince.trim().isNotEmpty
            ? live.effectiveSince.trim()
            : entry.since.trim(),
        previewSnippet: entry.snippet.isNotEmpty
            ? entry.snippet
            : (live?.snippet ?? ''),
        previewTimestamp: item.effectiveTimestamp,
      );
    }
  }

  // 2. Supplement with any online blocked agents in `room` not yet in
  // `inboxProjection` (e.g. before async Inbox hydration finishes).
  if (room != null) {
    for (final node in room.nodes) {
      if (!node.online) continue;
      for (final agent in node.agents) {
        if (!agent.status.isBlocked) continue;
        final key = '${node.name}:${agent.tab}';
        byKey.putIfAbsent(
          key,
          () => BlockedAgentTarget(
            nodeName: node.name,
            tab: agent.tab,
            title: agent.title,
            app: agent.app,
            workspaceLabel: agent.workspaceLabel,
            cwd: agent.cwd,
            cwdLabel: agent.cwdLabel,
            blockedKind: agent.kind,
            msg: agent.status.msg,
            since: agent.effectiveSince.trim(),
            previewSnippet: agent.snippet,
            previewTimestamp: agent.effectiveSince.trim(),
          ),
        );
      }
    }
  }

  // 3. Reconcile with live connected TermState from open sessions.
  for (final session in liveSessions) {
    if (!session.isLiveConnected || session.nodeName.isEmpty) continue;
    final liveByTab = <String, TerminalTab>{
      for (final tab in session.tabs) tab.id: tab,
    };

    // Drop stale room/inbox blocked entries for this node if live TermState
    // reports the tab is no longer blocked or was closed (including when the
    // last tab on the node was closed and `liveByTab` is empty).
    final staleKeys = <String>[];
    for (final entry in byKey.entries) {
      if (entry.value.nodeName != session.nodeName) continue;
      final liveTab = liveByTab[entry.value.tab];
      if (liveTab == null || !(liveTab.status?.isBlocked ?? false)) {
        staleKeys.add(entry.key);
      }
    }
    for (final key in staleKeys) {
      byKey.remove(key);
    }

    // Add or refresh any live-blocked tabs reported by this session.
    for (final tab in session.tabs) {
      final status = tab.status;
      if (status == null || !status.isBlocked) continue;
      final key = '${session.nodeName}:${tab.id}';
      final existing = byKey[key];
      final liveSince = status.since.trim();
      byKey[key] = BlockedAgentTarget(
        nodeName: session.nodeName,
        tab: tab.id,
        title: tab.title.isNotEmpty ? tab.title : (existing?.title ?? ''),
        app: tab.app.isNotEmpty ? tab.app : (existing?.app ?? ''),
        workspaceLabel: tab.workspaceLabel.isNotEmpty
            ? tab.workspaceLabel
            : (existing?.workspaceLabel ?? ''),
        cwd: tab.cwd.isNotEmpty ? tab.cwd : (existing?.cwd ?? ''),
        cwdLabel: tab.cwdLabel.isNotEmpty
            ? tab.cwdLabel
            : (existing?.cwdLabel ?? ''),
        blockedKind: status.kind ?? existing?.blockedKind,
        msg: status.msg.isNotEmpty ? status.msg : (existing?.msg ?? ''),
        since: liveSince.isNotEmpty ? liveSince : (existing?.since ?? ''),
        previewSnippet: existing?.previewSnippet ?? '',
        previewTimestamp: existing?.previewTimestamp.isNotEmpty == true
            ? existing!.previewTimestamp
            : liveSince,
      );
    }
  }

  // 4. Exclude the currently viewed (node, tab).
  final activeNode = currentNodeName?.trim() ?? '';
  final activeTab = currentTabId?.trim() ?? '';
  if (activeNode.isNotEmpty && activeTab.isNotEmpty) {
    byKey.remove('$activeNode:$activeTab');
  }

  final targets = byKey.values.toList()..sort(_compareBlockedTargets);
  return List<BlockedAgentTarget>.unmodifiable(targets);
}

/// Structural equality check for two lists of [BlockedAgentTarget].
bool sameBlockedAgentTargets(
  List<BlockedAgentTarget> a,
  List<BlockedAgentTarget> b,
) {
  if (identical(a, b)) return true;
  if (a.length != b.length) return false;
  for (var i = 0; i < a.length; i++) {
    if (a[i] != b[i]) return false;
  }
  return true;
}

int _compareBlockedTargets(BlockedAgentTarget a, BlockedAgentTarget b) {
  final byTime = _compareSinceOldestFirst(a.since, b.since);
  if (byTime != 0) return byTime;
  final byNode = a.nodeName.compareTo(b.nodeName);
  if (byNode != 0) return byNode;
  return a.tab.compareTo(b.tab);
}

int _compareSinceOldestFirst(String a, String b) {
  final aTime = a.isEmpty ? null : DateTime.tryParse(a)?.toUtc();
  final bTime = b.isEmpty ? null : DateTime.tryParse(b)?.toUtc();
  if (aTime != null && bTime != null) {
    final cmp = aTime.compareTo(bTime);
    if (cmp != 0) return cmp;
  } else if (aTime != null) {
    return -1;
  } else if (bTime != null) {
    return 1;
  }
  return 0;
}
