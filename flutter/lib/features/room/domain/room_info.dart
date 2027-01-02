import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/agent_status.dart';

/// The tunn.sh room as `ssh tunn.sh info --json` reports it.
///
/// The relay prints exactly one JSON object on stdout:
///
///   {"room":"ab12","self":"meng",
///    "nodes":[{"name":"laptop","status":"online","platform":"darwin/arm64",
///              "note":"","host_key":"ssh-ed25519 AAAA…"}]}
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
    this.devices = const [],
    this.relayHostKey = '',
  });

  final String room;
  final String self;
  final List<RoomNode> nodes;

  /// Authorized client devices in the room (membership-only, no presence).
  /// Populated for device callers; empty for node-only callers or legacy caches.
  final List<RoomDevice> devices;

  /// The relay's SSH host key in OpenSSH `authorized_keys` form, observed by
  /// `tunn_room_info` during the relay handshake (empty when unavailable, e.g.
  /// from a cached snapshot or watch line).
  final String relayHostKey;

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
    final rawNodes = json['nodes'];
    if (rawNodes != null && rawNodes is! List) {
      throw const FormatException('room info: "nodes" must be a list');
    }
    final nodes = rawNodes is List
        ? rawNodes
              .whereType<Map<Object?, Object?>>()
              .map((node) => RoomNode.fromJson(node.cast<String, Object?>()))
              .toList(growable: false)
        : const <RoomNode>[];
    final rawDevices = json['devices'];
    final devices = rawDevices is List
        ? rawDevices
              .whereType<Map<Object?, Object?>>()
              .map(
                (device) => RoomDevice.fromJson(device.cast<String, Object?>()),
              )
              .toList(growable: false)
        : const <RoomDevice>[];
    final self = json['self'];
    final relayHostKey = json['relay_host_key'];
    return RoomInfo(
      room: room,
      self: self is String ? self : '',
      nodes: nodes,
      devices: devices,
      relayHostKey: relayHostKey is String ? relayHostKey.trim() : '',
    );
  }

  /// Returns a copy of this room with [relayHostKey] replaced.
  RoomInfo withRelayHostKey(String relayHostKey) => RoomInfo(
    room: room,
    self: self,
    nodes: nodes,
    devices: devices,
    relayHostKey: relayHostKey.trim(),
  );

  /// The inverse of [RoomInfo.fromJson], using the relay's own keys, so the
  /// last-known room can be cached locally and re-read on the next launch.
  Map<String, Object?> toJson() => {
    'room': room,
    'self': self,
    'nodes': [for (final node in nodes) node.toJson()],
    if (devices.isNotEmpty)
      'devices': [for (final device in devices) device.toJson()],
    if (relayHostKey.isNotEmpty) 'relay_host_key': relayHostKey,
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

/// One coding-agent tab inside a node's decrypted `nodes[].presence["agents"]`
/// payload (`{"agents":[…]}`) - the client-side twin of
/// `internal/proto/presence.go`'s `Agent`.
///
/// It is never parsed straight from `info --json`: the relay carries the agent
/// list sealed inside [PresenceBlob], so instances are produced only by a
/// `RoomAgentsDecoder`, after the presence blob has been verified and decrypted.
class RoomAgent {
  const RoomAgent({
    required this.tab,
    required this.status,
    this.title = '',
    this.app = '',
    this.workspace = '',
    this.workspaceLabel = '',
    this.cwd = '',
    this.cwdLabel = '',
    this.since = '',
    this.snippet = '',
  });

  /// The muxer-native, opaque tab id that `selectTab` addresses.
  final String tab;

  /// The agent's state, blocked kind, optional status message (`msg`/`prevMsg`),
  /// optional `progress`, and transition timestamp (`since`).
  final AgentStatus status;

  /// The tab's display title.
  final String title;

  /// Canonical coding-agent harness id (`claude`, `antigravity`, `codex`,
  /// `opencode`, `pi`), or empty when unspecified.
  final String app;

  /// The herdr workspace id; empty for zellij.
  final String workspace;

  /// The workspace's human label; empty when unspecified.
  final String workspaceLabel;

  /// The tab's tilde-collapsed working directory path, or empty when unknown.
  final String cwd;

  /// Short directory label (e.g. basename of the tab's cwd), or empty.
  final String cwdLabel;

  /// RFC3339 timestamp of the last state transition, or empty.
  final String since;

  /// Optional bounded plain-text terminal tail snippet (multi-line, up to
  /// 5 lines / 300 UTF-8 bytes), or empty.
  final String snippet;

  /// The effective transition timestamp, falling back to [status.since].
  String get effectiveSince => since.isNotEmpty ? since : status.since;

  AgentState get state => status.state;
  AgentBlockedKind? get kind => status.kind;

  @override
  bool operator ==(Object other) =>
      other is RoomAgent &&
      other.tab == tab &&
      other.status == status &&
      other.title == title &&
      other.app == app &&
      other.workspace == workspace &&
      other.workspaceLabel == workspaceLabel &&
      other.cwd == cwd &&
      other.cwdLabel == cwdLabel &&
      other.since == since &&
      other.snippet == snippet;

  @override
  int get hashCode => Object.hash(
    tab,
    status,
    title,
    app,
    workspace,
    workspaceLabel,
    cwd,
    cwdLabel,
    since,
    snippet,
  );

  @override
  String toString() =>
      'RoomAgent(tab: $tab, status: $status, title: $title, app: $app, '
      'workspace: $workspace, workspaceLabel: $workspaceLabel, '
      'cwd: $cwd, cwdLabel: $cwdLabel, since: $since, snippet: $snippet)';
}

/// A sealed room presence envelope attached to a node (`nodes[].presence[key]`).
///
/// The relay trims [keys] to the single entry addressed to the caller (or omits
/// the entry when the caller is not a recipient).
class PresenceBlob {
  const PresenceBlob({required this.ct, required this.sig, required this.keys});

  /// Base64-encoded `nonce(24) || XSalsa20-Poly1305(payload, DEK)`.
  final String ct;

  /// Base64-encoded Ed25519 signature by the node host key over `"$room:$ct"`.
  final String sig;

  /// Recipient fingerprint -> base64-encoded `crypto_box_seal(DEK, recipientX25519)`.
  final Map<String, String> keys;

  /// Parses one `nodes[].presence[key]` entry, or returns null if absent or
  /// malformed.
  static PresenceBlob? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final ct = json['ct'];
    final sig = json['sig'];
    final rawKeys = json['keys'];
    if (ct is! String || sig is! String || rawKeys is! Map) {
      return null;
    }
    final keys = <String, String>{};
    for (final entry in rawKeys.entries) {
      final key = entry.key;
      final value = entry.value;
      if (key is! String || value is! String) {
        return null;
      }
      keys[key] = value;
    }
    return PresenceBlob(
      ct: ct,
      sig: sig,
      keys: Map<String, String>.unmodifiable(keys),
    );
  }

  /// Parses `nodes[].presence` (`Map<String, PresenceBlob>`), dropping any
  /// malformed entries safely.
  static Map<String, PresenceBlob> parseMap(Object? json) {
    if (json is! Map) {
      return const {};
    }
    final result = <String, PresenceBlob>{};
    for (final entry in json.entries) {
      final key = entry.key;
      if (key is! String || key.isEmpty) {
        continue;
      }
      final parsed = PresenceBlob.fromJson(entry.value);
      if (parsed != null) {
        result[key] = parsed;
      }
    }
    if (result.isEmpty) {
      return const {};
    }
    return Map<String, PresenceBlob>.unmodifiable(result);
  }
}

/// Structural equality over two [RoomNode] lists, optionally including
/// [RoomNode.hasVerifiedAgentsSnapshot] and [RoomNode.agents].
bool sameRoomNodes(
  List<RoomNode> a,
  List<RoomNode> b, {
  bool includeAgents = false,
}) {
  if (identical(a, b)) return true;
  if (a.length != b.length) return false;
  for (var i = 0; i < a.length; i++) {
    final na = a[i];
    final nb = b[i];
    if (!na.sameMetadataAs(nb)) {
      return false;
    }
    if (includeAgents &&
        (na.hasVerifiedAgentsSnapshot != nb.hasVerifiedAgentsSnapshot ||
            !listEquals(na.agents, nb.agents))) {
      return false;
    }
  }
  return true;
}

/// Wire status of a node in `ssh tunn.sh info --json`.
enum NodeStatus {
  online('online'),
  sleeping('sleeping'),
  offline('offline');

  const NodeStatus(this.wireName);

  final String wireName;

  static NodeStatus fromWire(Object? raw) => switch (raw) {
    'online' => NodeStatus.online,
    'sleeping' => NodeStatus.sleeping,
    _ => NodeStatus.offline,
  };
}

/// One node in the room: its name, status, and note always; its platform and
/// host key while it is online.
class RoomNode {
  const RoomNode({
    required this.name,
    required this.status,
    this.platform = '',
    this.note = '',
    this.restricted = false,
    this.relay = false,
    this.nat = '',
    this.hostKey = '',
    this.shell = '',
    this.agents = const [],
    this.presence = const {},
    this.hasVerifiedAgentsSnapshot = false,
  });

  final String name;
  final NodeStatus status;

  bool get online => status == NodeStatus.online;
  bool get sleeping => status == NodeStatus.sleeping;

  final String platform;
  final String note;

  /// True when the node accepts inbound connections but cannot dial or reach
  /// other nodes in the room.
  final bool restricted;

  /// True when the node advertises exit-node relay capability.
  final bool relay;

  /// The node's detected NAT type (e.g. `cone`, `symmetric`), or empty
  /// when unreported.
  final String nat;

  /// The node's inner SSH host key, as an OpenSSH `authorized_keys` line
  /// (`ssh-ed25519 AAAA…`). Shown to the caller for out-of-band verification;
  /// empty when the node did not report one.
  final String hostKey;

  /// The node's advertised `--shell` command line (e.g. `herdr`,
  /// `zellij attach -c tunn`). The terminal reads it to decide which
  /// multiplexer key to offer. Empty when the node advertised none (an old
  /// node).
  final String shell;

  /// Whether this node matches [other] across all non-agent metadata fields.
  bool sameMetadataAs(RoomNode other) =>
      name == other.name &&
      status == other.status &&
      platform == other.platform &&
      note == other.note &&
      restricted == other.restricted &&
      relay == other.relay &&
      nat == other.nat &&
      hostKey == other.hostKey &&
      shell == other.shell;

  /// Coding agents decoded from [agentsPresence] for rendering. Live-only:
  /// intentionally omitted from [toJson] so the local cold-start cache never
  /// carries a stale `blocked` badge.
  final List<RoomAgent> agents;

  /// Raw sealed presence snapshots from `nodes[].presence` (keyed by presence
  /// topic, e.g. `"agents"`), awaiting verification and decryption via
  /// `RoomInfoAgentsDecoding.withDecodedAgents`. Live-only: intentionally
  /// omitted from [toJson].
  final Map<String, PresenceBlob> presence;

  /// Sealed `"agents"` presence snapshot (`nodes[].presence["agents"]`), or
  /// null when absent.
  PresenceBlob? get agentsPresence => presence['agents'];

  /// True only when [agents] came from a verified, decrypted live
  /// [agentsPresence] (as opposed to an absent blob, cached room snapshot, or
  /// failed decryption).
  final bool hasVerifiedAgentsSnapshot;

  factory RoomNode.fromJson(Map<String, Object?> json) {
    final name = json['name'];
    final platform = json['platform'];
    final note = json['note'];
    final nat = json['nat'];
    final hostKey = json['host_key'];
    final shell = json['shell'];
    return RoomNode(
      name: name is String ? name : '',
      status: NodeStatus.fromWire(json['status']),
      platform: platform is String ? platform : '',
      note: note is String ? note : '',
      restricted: json['restricted'] == true,
      relay: json['relay'] == true,
      nat: nat is String ? nat.trim() : '',
      hostKey: hostKey is String ? hostKey : '',
      shell: shell is String ? shell : '',
      presence: PresenceBlob.parseMap(json['presence']),
    );
  }

  /// Returns a copy of this node with [agents] replaced by the decoded list.
  RoomNode withAgents(List<RoomAgent> agents, {bool? verified}) => RoomNode(
    name: name,
    status: status,
    platform: platform,
    note: note,
    restricted: restricted,
    relay: relay,
    nat: nat,
    hostKey: hostKey,
    shell: shell,
    agents: List<RoomAgent>.unmodifiable(agents),
    presence: presence,
    hasVerifiedAgentsSnapshot: verified ?? hasVerifiedAgentsSnapshot,
  );

  /// The inverse of [RoomNode.fromJson], using the relay's own keys.
  ///
  /// Intentionally excludes [agents] and [presence] so the local cold-start
  /// cache never persists sealed or stale agent state.
  Map<String, Object?> toJson() => {
    'name': name,
    'status': status.wireName,
    'platform': platform,
    'note': note,
    if (restricted) 'restricted': true,
    if (relay) 'relay': true,
    if (nat.isNotEmpty) 'nat': nat,
    'host_key': hostKey,
    'shell': shell,
  };
}

/// A client device (phone, laptop, or standalone SSH key) authorized in a room.
@immutable
class RoomDevice {
  const RoomDevice({
    required this.name,
    required this.fingerprint,
    required this.isSelf,
    required this.addedAt,
  });

  final String name;
  final String fingerprint;
  final bool isSelf;
  final DateTime addedAt;

  static final DateTime _epochUtc = DateTime.fromMillisecondsSinceEpoch(
    0,
    isUtc: true,
  );

  factory RoomDevice.fromJson(Map<String, Object?> json) {
    final name = json['name'];
    final fingerprint = json['fingerprint'];
    final rawAdded = json['added'];
    final parsedAdded = rawAdded is String
        ? DateTime.tryParse(rawAdded)?.toUtc()
        : null;
    return RoomDevice(
      name: name is String ? name : '',
      fingerprint: fingerprint is String ? fingerprint : '',
      isSelf: json['self'] == true,
      addedAt: parsedAdded ?? _epochUtc,
    );
  }

  Map<String, Object?> toJson() => {
    'name': name,
    'fingerprint': fingerprint,
    'self': isSelf,
    'added': addedAt.toUtc().toIso8601String(),
  };

  RoomDevice copyWith({
    String? name,
    String? fingerprint,
    bool? isSelf,
    DateTime? addedAt,
  }) {
    return RoomDevice(
      name: name ?? this.name,
      fingerprint: fingerprint ?? this.fingerprint,
      isSelf: isSelf ?? this.isSelf,
      addedAt: addedAt ?? this.addedAt,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is RoomDevice &&
      other.name == name &&
      other.fingerprint == fingerprint &&
      other.isSelf == isSelf &&
      other.addedAt == addedAt;

  @override
  int get hashCode => Object.hash(name, fingerprint, isSelf, addedAt);
}
