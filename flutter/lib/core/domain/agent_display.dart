import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';

final RegExp _bareNumberedTabPattern = RegExp(r'^\d+(?:\s*·\s*\d+)?$');
final RegExp _numericWorkspacePattern = RegExp(r'^\d+$');

const Map<String, Set<String>> _harnessGenericTitles = <String, Set<String>>{
  'antigravity': {'antigravity', 'agy'},
  'claude': {'claude', 'claude code', 'claude-code'},
  'codex': {'codex', 'codex cli', 'openai codex'},
  'opencode': {'opencode', 'open code'},
  'pi': {'pi', 'pi agent'},
};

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

/// The compact status line for [status]: its own message, or for a blocked
/// agent without one a short reason from its kind. Null when there is nothing
/// worth a line (no status, idle, or a non-blocked state with no message).
String? agentStatusSubtitle(AgentStatus? status) {
  if (status == null || status.state == AgentState.idle) {
    return null;
  }
  if (status.msg.isNotEmpty) {
    return status.msg;
  }
  if (!status.isBlocked) {
    return null;
  }
  return _blockedKindLabel(status.kind);
}

/// A short label for [status] that is never empty: [agentStatusSubtitle], or
/// the state's own name.
String agentStatusLabel(AgentStatus status) =>
    agentStatusSubtitle(status) ??
    switch (status.state) {
      AgentState.idle => 'Idle',
      AgentState.working => 'Working',
      AgentState.blocked => 'Needs input',
      AgentState.done => 'Done',
      AgentState.error => 'Error',
    };

/// Compact structured label for a status pill (`Permission`, `Answer`,
/// `Sign in`, `Blocked`, `Error`, `Working`, `Working 45%`, `Done`, `Idle`).
/// Unlike [agentStatusLabel], this never puts free-text [AgentStatus.msg]
/// inside the pill.
String agentStatusPillLabel(AgentStatus status) => switch (status.state) {
  AgentState.idle => 'Idle',
  AgentState.working =>
    status.progress != null ? 'Working ${status.progress}%' : 'Working',
  AgentState.blocked => _blockedKindPillLabel(status.kind),
  AgentState.done => 'Done',
  AgentState.error => 'Error',
};

String _blockedKindPillLabel(AgentBlockedKind? kind) => switch (kind) {
  AgentBlockedKind.permission => 'Permission',
  AgentBlockedKind.question => 'Answer',
  AgentBlockedKind.auth => 'Sign in',
  null => 'Blocked',
};

String _blockedKindLabel(AgentBlockedKind? kind) => switch (kind) {
  AgentBlockedKind.permission => 'Needs permission',
  AgentBlockedKind.question => 'Needs answer',
  AgentBlockedKind.auth => 'Needs sign-in',
  null => 'Needs input',
};

/// Whether [title] is generic / redundant when the harness icon for [app] is
/// already shown (e.g. `Antigravity` with `app: 'antigravity'`, `Claude Code`
/// with `app: 'claude'`, or herdr's bare numbered tab titles `'1'` / `'1 · 2'`).
bool isGenericAgentTitle(String title, String app) {
  final normalizedApp = app.trim().toLowerCase();
  if (normalizedApp.isEmpty) {
    return false;
  }
  final trimmedTitle = title.trim();
  if (trimmedTitle.isEmpty) {
    return true;
  }
  if (_bareNumberedTabPattern.hasMatch(trimmedTitle)) {
    return true;
  }
  final normalizedTitle = trimmedTitle.toLowerCase();
  if (normalizedTitle == normalizedApp) {
    return true;
  }
  final aliases = _harnessGenericTitles[normalizedApp];
  return aliases != null && aliases.contains(normalizedTitle);
}

/// Resolved text slots for one tab or agent row across Tab Selector, Room, and
/// Inbox.
class AgentRowDisplay {
  const AgentRowDisplay({
    required this.primaryText,
    this.primaryIsPrevMsg = false,
    this.primaryIsBlockedFallback = false,
    this.secondaryMsg,
    this.secondaryIsPrevMsg = false,
    this.secondaryIsBlockedFallback = false,
  });

  final String primaryText;

  /// True when [primaryText] is a promoted previous-turn message (`prev_msg`)
  /// carried over while the agent is currently working.
  final bool primaryIsPrevMsg;

  /// True when [primaryText] is the fallback blocked reason (`Needs permission`,
  /// etc.) promoted because [title] was generic and `status.msg` was empty.
  final bool primaryIsBlockedFallback;

  /// Secondary status line when [primaryText] holds a title or folder identity;
  /// null when promoted to [primaryText] or when there is no status line.
  final String? secondaryMsg;

  /// True when [secondaryMsg] is a carried-over `prev_msg`.
  final bool secondaryIsPrevMsg;

  /// True when [secondaryMsg] is a fallback blocked reason rather than an
  /// explicit `status.msg`.
  final bool secondaryIsBlockedFallback;
}

/// Resolves the primary and secondary text slots for a tab or agent row.
///
/// When the harness icon (`app`) is present and [title] is generic/redundant
/// with [app] (or a bare numbered tab id):
/// 1. If an explicit status message exists, it is promoted to
///    [AgentRowDisplay.primaryText].
/// 2. Otherwise, if a folder name can be derived from [cwd], [cwdLabel], or a
///    non-numeric [workspaceLabel], that folder name replaces the generic app
///    title so the row identifies the project instead of repeating the icon
///    (keeping any blocked-kind fallback in [AgentRowDisplay.secondaryMsg]).
/// 3. Otherwise, if a blocked-kind fallback exists, it is promoted to
///    [AgentRowDisplay.primaryText]; else falls back to the raw title /
///    [fallbackId].
AgentRowDisplay resolveAgentRowDisplay({
  required String title,
  required String app,
  required AgentStatus? status,
  required String fallbackId,
  String cwd = '',
  String cwdLabel = '',
  String workspaceLabel = '',
}) {
  final trimmedTitle = title.trim();
  final rawTitle = trimmedTitle.isNotEmpty ? trimmedTitle : fallbackId;
  final statusLine = agentStatusSubtitle(status);
  final hasMsg =
      status != null && status.state != AgentState.idle && status.msg.isNotEmpty;
  final isPrevMsg = hasMsg && status.prevMsg;
  final isBlockedFallback =
      status != null && status.isBlocked && status.msg.isEmpty;

  if (isGenericAgentTitle(rawTitle, app)) {
    if (statusLine != null && !isBlockedFallback) {
      return AgentRowDisplay(
        primaryText: statusLine,
        primaryIsPrevMsg: isPrevMsg,
      );
    }
    final cwdBasename = _fallbackCwdBasename(
      cwd: cwd,
      cwdLabel: cwdLabel,
      workspaceLabel: workspaceLabel,
    );
    if (cwdBasename.isNotEmpty) {
      return AgentRowDisplay(
        primaryText: cwdBasename,
        secondaryMsg: statusLine,
        secondaryIsBlockedFallback: isBlockedFallback,
      );
    }
    if (statusLine != null) {
      return AgentRowDisplay(
        primaryText: statusLine,
        primaryIsBlockedFallback: isBlockedFallback,
      );
    }
  }
  return AgentRowDisplay(
    primaryText: rawTitle,
    secondaryMsg: statusLine,
    secondaryIsPrevMsg: isPrevMsg,
    secondaryIsBlockedFallback: isBlockedFallback,
  );
}

String _fallbackCwdBasename({
  required String cwd,
  required String cwdLabel,
  required String workspaceLabel,
}) {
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
  return '';
}

/// Resolves the location label shown after `host:` in Room, Inbox, and Alert
/// Banner rows (`host:path` or `host:path · workspace`).
///
/// When [cwd] is present, displays the Fish-shortened tilde path (optionally
/// suffixed by a distinct non-numeric [workspaceLabel] as `path · workspace`
/// so `host:` binds directly to the path) unless it exactly duplicates
/// [primaryText]. Otherwise falls back to combining [workspaceLabel] and
/// [cwdLabel] without duplicating either or repeating [primaryText].
String resolveAgentLocationLabel({
  required String workspaceLabel,
  required String cwdLabel,
  required String primaryText,
  String cwd = '',
}) {
  final ws = workspaceLabel.trim();
  final trimmedCwd = cwd.trim();
  if (trimmedCwd.isNotEmpty) {
    final pathDisplay = fishShortenPath(trimmedCwd);
    final cwdBase = trimmedCwd == '~' ? '~' : baseName(trimmedCwd);
    final String raw;
    if (ws.isNotEmpty &&
        !_numericWorkspacePattern.hasMatch(ws) &&
        ws != cwdBase &&
        ws != pathDisplay &&
        ws != primaryText) {
      raw = '$pathDisplay · $ws';
    } else {
      raw = pathDisplay;
    }
    return raw == primaryText ? '' : raw;
  }

  final label = cwdLabel.trim();
  final String raw;
  if (ws.isEmpty) {
    raw = label;
  } else if (label.isEmpty || label == ws) {
    raw = ws;
  } else if (_numericWorkspacePattern.hasMatch(ws)) {
    raw = label;
  } else {
    raw = '$ws / $label';
  }
  return raw == primaryText ? '' : raw;
}

/// Formats compact right-side status metadata for a tab row (optional progress
/// while working + optional elapsed time since last transition), e.g.
/// `45% · 3m`, `14m`, `60%`, or `''`.
String formatAgentStatusMeta(AgentStatus? status, {DateTime? now}) {
  if (status == null || status.state == AgentState.idle) {
    return '';
  }
  final parts = <String>[
    if (status.state == AgentState.working && status.progress != null)
      '${status.progress}%',
    if (status.since.isNotEmpty)
      formatCompactRelativeTime(status.since, now: now),
  ]..removeWhere((part) => part.isEmpty);
  return parts.join(' · ');
}
