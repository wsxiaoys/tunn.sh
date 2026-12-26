import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

/// Prefix for local placeholder tab ids assigned before the node confirms a
/// newly created tab.
const String pendingTabIdPrefix = 'tunn-pending-tab:';

/// Whether [id] is the local placeholder of a new tab the node has not
/// confirmed yet. It has no muxer id, so no tab action can address it.
bool isPendingTerminalTabId(String id) => id.startsWith(pendingTabIdPrefix);

/// Derives deduplicated fallback [TerminalTab] entries from a room node's
/// already-decrypted [RoomAgent] snapshot.
List<TerminalTab> snapshotTabsFromRoomAgents(List<RoomAgent> agents) {
  if (agents.isEmpty) {
    return const [];
  }
  final seen = <String>{};
  final result = <TerminalTab>[];
  for (final agent in agents) {
    if (agent.tab.isEmpty || !seen.add(agent.tab)) {
      continue;
    }
    final status = agent.status.since.isEmpty && agent.since.isNotEmpty
        ? AgentStatus(
            state: agent.status.state,
            kind: agent.status.kind,
            msg: agent.status.msg,
            prevMsg: agent.status.prevMsg,
            progress: agent.status.progress,
            since: agent.since,
          )
        : agent.status;
    result.add(
      TerminalTab(
        id: agent.tab,
        title: agent.title,
        app: agent.app,
        workspace: agent.workspace,
        workspaceLabel: agent.workspaceLabel,
        cwd: agent.cwd,
        cwdLabel: agent.cwdLabel,
        status: status,
      ),
    );
  }
  return List<TerminalTab>.unmodifiable(result);
}

/// Returns the currently active tab in [tabList], or null when none is active.
TerminalTab? activeTabIn(List<TerminalTab> tabList) {
  for (final tab in tabList) {
    if (tab.active) {
      return tab;
    }
  }
  return null;
}

/// Looks up [id] in [primary], then optionally [fallback].
TerminalTab? findTabById(
  String id, {
  required List<TerminalTab> primary,
  List<TerminalTab> fallback = const [],
}) {
  for (final tab in primary) {
    if (tab.id == id) {
      return tab;
    }
  }
  for (final tab in fallback) {
    if (tab.id == id) {
      return tab;
    }
  }
  return null;
}

/// Returns the non-empty title of tab [id] in [tabs], or null if missing/empty.
String? tabTitleForId(String id, List<TerminalTab> tabs) {
  for (final tab in tabs) {
    if (tab.id == id && tab.title.isNotEmpty) {
      return tab.title;
    }
  }
  return null;
}

/// Whether [workspace] names a native muxer container (e.g. a `rex`/`hc`
/// session or a `herdr`/`tuios` workspace) rather than a legacy folder-path
/// fallback (`/...`).
bool isNativeTerminalWorkspace(String workspace) =>
    workspace.isNotEmpty && !workspace.startsWith('/');

/// Returns the subset of [tabs] in the active tab's native workspace/session
/// when [tabs] spans 2+ distinct native workspaces; otherwise returns [tabs]
/// unchanged.
List<TerminalTab> tabsInActiveWorkspace(List<TerminalTab> tabs) {
  if (tabs.length < 2) {
    return tabs;
  }
  final nativeIds = <String>{};
  for (final tab in tabs) {
    if (isNativeTerminalWorkspace(tab.workspace)) {
      nativeIds.add(tab.workspace);
      if (nativeIds.length > 1) {
        break;
      }
    }
  }
  if (nativeIds.length <= 1) {
    return tabs;
  }
  final active = activeTabIn(tabs) ?? tabs.first;
  return [
    for (final tab in tabs)
      if (tab.workspace == active.workspace) tab,
  ];
}

/// Builds the optimistic tab list after inserting a pending new tab.
List<TerminalTab> buildOptimisticNewTabList(
  List<TerminalTab> currentTabs, {
  required int pendingTabSeq,
  String? cwd,
  String? harness,
  String? workspace,
}) {
  final targetWs = workspace?.trim() ?? '';
  final space = targetWs.isNotEmpty ? targetWs : (cwd ?? '');
  final agent = harness ?? '';
  var label = '';
  var insertAt = currentTabs.length;
  if (space.isNotEmpty) {
    final last = currentTabs.lastIndexWhere((tab) => tab.workspace == space);
    if (last >= 0) {
      insertAt = last + 1;
      label = currentTabs[last].workspaceLabel;
    }
  }
  final placeholder = TerminalTab(
    id: '$pendingTabIdPrefix$pendingTabSeq',
    title: agent.isEmpty ? 'New tab' : agent,
    app: agent,
    workspace: space,
    workspaceLabel: label,
    cwd: cwd ?? '',
    active: true,
  );
  return [for (final tab in currentTabs) tab.copyWith(active: false)]
    ..insert(insertAt, placeholder);
}

/// Builds the optimistic tab list after closing the tab at [closedIndex].
({List<TerminalTab> remaining, TerminalTab? nextActive, bool closedWasActive})
buildOptimisticCloseTabList(List<TerminalTab> currentTabs, int closedIndex) {
  final closed = currentTabs[closedIndex];
  final remaining = [
    for (final tab in currentTabs)
      if (tab.id != closed.id) tab,
  ];
  TerminalTab? nextActive;
  if (closed.active && remaining.isNotEmpty) {
    final next = closedIndex < remaining.length
        ? closedIndex
        : remaining.length - 1;
    remaining[next] = remaining[next].copyWith(active: true);
    nextActive = remaining[next];
  }
  return (
    remaining: remaining,
    nextActive: nextActive,
    closedWasActive: closed.active,
  );
}

/// Formats a user-facing error banner for a failed tab action.
String formatTabActionFailure(
  TerminalTabAction action, {
  required bool ctrlUnavailable,
}) {
  final phrase = switch (action) {
    TerminalTabAction.select => 'Could not switch tab',
    TerminalTabAction.newTab => 'Could not create tab',
    TerminalTabAction.close => 'Could not close tab',
  };
  return ctrlUnavailable ? '$phrase: control channel unavailable' : '$phrase.';
}
