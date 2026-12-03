import 'dart:convert';

/// The tunn.sh room as `ssh tunn.sh info --json` reports it.
///
/// The relay prints exactly one JSON object on stdout:
///
///   {"room":"ab12","self":"meng","manage":true,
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
    required this.manage,
    required this.nodes,
  });

  final String room;
  final String self;
  final bool manage;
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
        return RoomInfo.fromJson(decoded);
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
      manage: json['manage'] as bool? ?? false,
      nodes: nodes,
    );
  }

  /// The inverse of [RoomInfo.fromJson], using the relay's own keys, so the
  /// last-known room can be cached locally and re-read on the next launch.
  Map<String, Object?> toJson() => {
    'room': room,
    'self': self,
    'manage': manage,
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
  /// `tmux new -A -s tunn`). The terminal reads it to decide which multiplexer
  /// key to offer. Empty when the node advertised none (an old node).
  final String shell;

  factory RoomNode.fromJson(Map<String, Object?> json) {
    return RoomNode(
      name: json['name'] as String? ?? '',
      online: json['online'] as bool? ?? false,
      platform: json['platform'] as String? ?? '',
      note: json['note'] as String? ?? '',
      hostKey: json['host_key'] as String? ?? '',
      reachable: json['reachable'] as bool? ?? true,
      uploads: json['uploads'] as String? ?? '',
      shell: json['shell'] as String? ?? '',
    );
  }

  /// The inverse of [RoomNode.fromJson], using the relay's own keys.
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
