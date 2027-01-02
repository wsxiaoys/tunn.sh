import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

/// Prefix for local placeholder tab ids assigned before the node confirms a
/// newly created tab.
const String pendingTabIdPrefix = 'tunn-pending-tab:';

/// Whether [id] is the local placeholder of a new tab the node has not
/// confirmed yet. It has no muxer id, so no tab action can address it.
bool isPendingTerminalTabId(String id) => id.startsWith(pendingTabIdPrefix);

const Set<String> _plainShellHarnessNames = <String>{
  'shell',
  'sh',
  'bash',
  'zsh',
  'fish',
  'csh',
  'tcsh',
  'ksh',
  'ash',
  'dash',
  'nu',
  'nushell',
  'pwsh',
  'powershell',
  'cmd',
  'cmd.exe',
};

/// Whether [harness] names an agent harness (rather than a plain shell)
/// expected to open in Chat mode when `terminalChatMode` is active.
bool isChatHarnessLaunch(String? harness) {
  final trimmed = harness?.trim() ?? '';
  if (trimmed.isEmpty) {
    return false;
  }
  return !_plainShellHarnessNames.contains(trimmed.toLowerCase());
}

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
    workspace.isNotEmpty &&
    !workspace.startsWith('/') &&
    !isWindowsDrivePath(workspace) &&
    workspace != '~' &&
    !workspace.startsWith('~/') &&
    !workspace.startsWith(r'~\');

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

bool _cwdMatchesTabFolder(String candidateCwd, String existingTabCwd) {
  if (candidateCwd.isEmpty || existingTabCwd.isEmpty) {
    return false;
  }
  if (candidateCwd == existingTabCwd) {
    return true;
  }
  final normCandidate = normalizeFolderPath(candidateCwd);
  final normExisting = normalizeFolderPath(existingTabCwd);
  if (normCandidate.isNotEmpty &&
      normExisting.isNotEmpty &&
      normCandidate == normExisting) {
    return true;
  }
  if (normCandidate.isNotEmpty &&
      (existingTabCwd.startsWith('~/') || existingTabCwd.startsWith(r'~\'))) {
    final suffix = existingTabCwd.substring(1).replaceAll('\\', '/');
    return normCandidate.endsWith(suffix);
  }
  return false;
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
  final targetCwd = cwd?.trim() ?? '';
  final agent = harness?.trim() ?? '';

  var space = targetWs;
  var label = '';
  var resolvedCwd = targetCwd;
  var resolvedCwdLabel = '';
  var insertAt = currentTabs.length;

  if (space.isEmpty) {
    final normTargetCwd = normalizeFolderPath(targetCwd);
    if (normTargetCwd.isNotEmpty &&
        currentTabs.any(
          (tab) =>
              tab.workspace == targetCwd ||
              (tab.workspace.isNotEmpty &&
                  normalizeFolderPath(tab.workspace) == normTargetCwd),
        )) {
      space = targetCwd;
    } else {
      final active = activeTabIn(currentTabs);
      if (active != null && isNativeTerminalWorkspace(active.workspace)) {
        space = active.workspace;
        label = active.workspaceLabel;
      }
    }
  }

  if (space.isNotEmpty) {
    var lastInWs = -1;
    var lastInFolder = -1;
    for (var i = 0; i < currentTabs.length; i++) {
      final tab = currentTabs[i];
      if (tab.workspace != space) {
        continue;
      }
      lastInWs = i;
      if (label.isEmpty && tab.workspaceLabel.isNotEmpty) {
        label = tab.workspaceLabel;
      }
      if (_cwdMatchesTabFolder(targetCwd, tab.cwd)) {
        lastInFolder = i;
        resolvedCwd = tab.cwd;
        if (resolvedCwdLabel.isEmpty && tab.cwdLabel.isNotEmpty) {
          resolvedCwdLabel = tab.cwdLabel;
        }
      }
    }
    if (lastInFolder >= 0) {
      insertAt = lastInFolder + 1;
    } else if (lastInWs >= 0) {
      insertAt = lastInWs + 1;
    }
  } else if (targetCwd.isNotEmpty) {
    var lastInFolder = -1;
    for (var i = 0; i < currentTabs.length; i++) {
      final tab = currentTabs[i];
      if (_cwdMatchesTabFolder(targetCwd, tab.cwd)) {
        lastInFolder = i;
        resolvedCwd = tab.cwd;
        if (resolvedCwdLabel.isEmpty && tab.cwdLabel.isNotEmpty) {
          resolvedCwdLabel = tab.cwdLabel;
        }
      }
    }
    if (lastInFolder >= 0) {
      insertAt = lastInFolder + 1;
    }
  }

  if (resolvedCwd.isNotEmpty && resolvedCwdLabel.isEmpty) {
    final base = resolvedCwd == '~' ? '~' : baseName(resolvedCwd);
    if (base.isNotEmpty && base != label && base != space) {
      resolvedCwdLabel = base;
    }
  }

  final placeholder = TerminalTab(
    id: '$pendingTabIdPrefix$pendingTabSeq',
    title: agent.isEmpty ? 'New tab' : agent,
    app: agent,
    workspace: space,
    workspaceLabel: label,
    cwd: resolvedCwd,
    cwdLabel: resolvedCwdLabel,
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
    var next = -1;
    if (isNativeTerminalWorkspace(closed.workspace)) {
      final sameWsIndices = <int>[];
      var closedWsPos = 0;
      for (var i = 0; i < currentTabs.length; i++) {
        if (currentTabs[i].workspace != closed.workspace) {
          continue;
        }
        if (i == closedIndex) {
          closedWsPos = sameWsIndices.length;
          continue;
        }
        sameWsIndices.add(i < closedIndex ? i : i - 1);
      }
      if (sameWsIndices.isNotEmpty) {
        final pick = closedWsPos < sameWsIndices.length
            ? closedWsPos
            : sameWsIndices.length - 1;
        next = sameWsIndices[pick];
      }
    }
    if (next < 0) {
      next = closedIndex < remaining.length
          ? closedIndex
          : remaining.length - 1;
    }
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
