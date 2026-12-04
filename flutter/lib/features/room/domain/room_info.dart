import 'dart:convert';

import 'package:conduit/features/terminal/domain/term_state.dart';

/// The tunn.sh room as `ssh tunn.sh info --json` reports it.
///
/// The relay prints exactly one JSON object on stdout:
///
///   {"room":"ab12","self":"meng",
///    "nodes":[{"name":"laptop","online":true,"platform":"darwin/arm64",
///              "note":"","host_key":"ssh-ed25519 AAAA…","reachable":true,
///              "uploads":"/home/u/.local/share/tunn.sh/uploads"}]}
///
/// This model is the client-side twin of `internal/server/info.go`'s
/// `infoOutput`. Parsing is tolerant: an SSH banner or a stray line before the
/// JSON object is skipped, and a field the relay did not send falls back to a
/// safe default, so a protocol addition never breaks an older client.
class RoomInfo {
  const RoomInfo({
    required this.room,
    required this.self,
    required this.nodes,
  });

  final String room;
  final String self;
  final List<RoomNode> nodes;

  /// Parses the single JSON object `info --json` prints, skipping anything the
  /// relay (or a login banner) wrote before it. Returns null when no JSON
  /// object is present, so the caller can show a clear error instead of a
  /// partially-populated room.
  static RoomInfo? tryParse(String output) {
    for (final line in const LineSplitter().convert(output).reversed) {
      final trimmed = line.trim();
      if (!trimmed.startsWith('{')) {
        continue;
      }
      final decoded = _tryDecodeObject(trimmed);
      if (decoded != null) {
        try {
          return RoomInfo.fromJson(decoded);
        } on FormatException {
          continue;
        }
      }
    }
    return null;
  }

  /// Parses one already-isolated JSON object. Throws [FormatException] when the
  /// shape is wrong; use [tryParse] for the tolerant stdout path.
  factory RoomInfo.fromJson(Map<String, Object?> json) {
    final room = json['room'];
    if (room is! String || room.isEmpty) {
      throw const FormatException('room info: missing "room"');
    }
    final nodes = (json['nodes'] as List? ?? const [])
        .whereType<Map<Object?, Object?>>()
        .map((node) => RoomNode.fromJson(node.cast<String, Object?>()))
        .toList(growable: false);
    return RoomInfo(
      room: room,
      self: json['self'] as String? ?? '',
      nodes: nodes,
    );
  }

  /// The inverse of [RoomInfo.fromJson], using the relay's own keys, so the
  /// last-known room can be cached locally and re-read on the next launch.
  Map<String, Object?> toJson() => {
    'room': room,
    'self': self,
    'nodes': [for (final node in nodes) node.toJson()],
  };

  static Map<String, Object?>? _tryDecodeObject(String line) {
    try {
      final decoded = jsonDecode(line);
      if (decoded is Map) {
        return decoded.cast<String, Object?>();
      }
    } on FormatException {
      return null;
    }
    return null;
  }
}

/// One coding-agent tab reported by a node in `info --json` under
/// `nodes[].agents[]` (the client-side twin of `internal/proto/proto.go`'s
/// `Agent`). The relay carries only structured status metadata (no `msg`).
class RoomAgent {
  const RoomAgent({
    required this.tab,
    required this.status,
    this.title = '',
    this.workspace = '',
    this.workspaceLabel = '',
    this.harness = '',
    this.since = '',
  });

  /// The muxer-native, opaque tab id that `selectTab` addresses.
  final String tab;

  /// The agent's state (and blocked kind when [AgentState.blocked]).
  final AgentStatus status;

  /// The tab's display title.
  final String title;

  /// The herdr workspace id; empty for zellij.
  final String workspace;

  /// The workspace's human label; empty when unspecified.
  final String workspaceLabel;

  /// The coding agent harness (`claude`, `codex`, `opencode`, `pi`, …).
  final String harness;

  /// RFC3339 timestamp of the last state transition, or empty.
  final String since;

  AgentState get state => status.state;
  AgentBlockedKind? get kind => status.kind;

  /// Parses one entry of `nodes[].agents[]`, or null when it lacks a usable
  /// `tab` or carries an unknown `state`.
  static RoomAgent? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final tab = json['tab'];
    if (tab is! String || tab.isEmpty) {
      return null;
    }
    final state = AgentState.fromWire(json['state']);
    if (state == null) {
      return null;
    }
    final kind = state == AgentState.blocked
        ? AgentBlockedKind.fromWire(json['kind'])
        : null;
    final title = json['title'];
    final workspace = json['workspace'];
    final workspaceLabel = json['workspace_label'];
    final harness = json['harness'];
    final since = json['since'];
    return RoomAgent(
      tab: tab,
      status: AgentStatus(state: state, kind: kind),
      title: title is String ? title : '',
      workspace: workspace is String ? workspace : '',
      workspaceLabel: workspaceLabel is String ? workspaceLabel : '',
      harness: harness is String ? harness : '',
      since: since is String ? since : '',
    );
  }

  @override
  bool operator ==(Object other) =>
      other is RoomAgent &&
      other.tab == tab &&
      other.status == status &&
      other.title == title &&
      other.workspace == workspace &&
      other.workspaceLabel == workspaceLabel &&
      other.harness == harness &&
      other.since == since;

  @override
  int get hashCode =>
      Object.hash(tab, status, title, workspace, workspaceLabel, harness, since);

  @override
  String toString() =>
      'RoomAgent(tab: $tab, status: $status, title: $title, '
      'workspace: $workspace, workspaceLabel: $workspaceLabel, '
      'harness: $harness, since: $since)';
}

/// One node in the room: its name and note always; its platform and host key
/// while it is online. [reachable] is the access flag the relay reports.
class RoomNode {
  const RoomNode({
    required this.name,
    required this.online,
    this.platform = '',
    this.note = '',
    this.hostKey = '',
    this.reachable = true,
    this.uploads = '',
    this.shell = '',
    this.agents = const [],
  });

  final String name;
  final bool online;
  final String platform;
  final String note;

  /// The node's inner SSH host key, as an OpenSSH `authorized_keys` line
  /// (`ssh-ed25519 AAAA…`). Shown to the caller for out-of-band verification;
  /// empty when the node did not report one.
  final String hostKey;
  final bool reachable;

  /// The absolute uploads root the node advertised (its resolved XDG data dir),
  /// with dated subdirectories beneath it. Empty when the node advertised none,
  /// so the client falls back to the XDG data default.
  final String uploads;

  /// The node's advertised `--shell` command line (e.g. `herdr`,
  /// `zellij attach -c tunn`). The terminal reads it to decide which
  /// multiplexer key to offer. Empty when the node advertised none (an old
  /// node).
  final String shell;

  /// Coding agents currently reported by this node. Live-only: intentionally
  /// omitted from [toJson] so the local cold-start cache never carries a stale
  /// `blocked` badge.
  final List<RoomAgent> agents;

  factory RoomNode.fromJson(Map<String, Object?> json) {
    final rawAgents = json['agents'];
    final agents = rawAgents is List
        ? List<RoomAgent>.unmodifiable(
            rawAgents.map(RoomAgent.fromJson).nonNulls,
          )
        : const <RoomAgent>[];
    return RoomNode(
      name: json['name'] as String? ?? '',
      online: json['online'] as bool? ?? false,
      platform: json['platform'] as String? ?? '',
      note: json['note'] as String? ?? '',
      hostKey: json['host_key'] as String? ?? '',
      reachable: json['reachable'] as bool? ?? true,
      uploads: json['uploads'] as String? ?? '',
      shell: json['shell'] as String? ?? '',
      agents: agents,
    );
  }

  /// The inverse of [RoomNode.fromJson], using the relay's own keys.
  ///
  /// Intentionally excludes [agents] so the local cold-start cache never
  /// persists a stale agent state.
  Map<String, Object?> toJson() => {
    'name': name,
    'online': online,
    'platform': platform,
    'note': note,
    'host_key': hostKey,
    'reachable': reachable,
    'uploads': uploads,
    'shell': shell,
  };
}
