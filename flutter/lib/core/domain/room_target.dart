/// The `RoomTarget.id` a node is addressed by, so an already-open session is
/// reused when the same node is tapped twice.
String roomNodeHostId(String nodeName) => 'tunn.room.node.$nodeName';

/// An SSH connection target in the room: the relay itself or one of its nodes.
///
/// Every target authenticates with the app's own Ed25519 [privateKey] — either
/// over the embedded tunn dial bridge or, as a fallback, through the relay
/// addressed by [bastionHostId]. This is the slimmed connection model the
/// terminal, SFTP, and upload flows open sessions against.
class RoomTarget {
  const RoomTarget({
    required this.id,
    required this.name,
    required this.host,
    required this.port,
    this.username = '',
    this.privateKey = '',
    this.passphrase = '',
    this.connectionTimeoutSeconds = 25,
    this.bastionHostId = '',
    this.uploadDirectory = '',
    this.shell = '',
    this.platform = '',
    this.hostKey = '',
    this.roomId = '',
  });

  final String id;
  final String name;
  final String host;
  final int port;

  /// Optional SSH username. tunn.sh authenticates by public key and leaves the
  /// username intentionally unused (reserved for future use), so room targets
  /// leave this empty.
  final String username;
  final String privateKey;
  final String passphrase;
  final int connectionTimeoutSeconds;

  /// The relay host id this target hops through when the embedded dial bridge
  /// is unavailable. Empty means a direct connection.
  final String bastionHostId;

  /// Remote directory for phone-file uploads. Empty means the default
  /// (`~/.cache/tunn.sh/uploads/<date>`); may be absolute or `~/`-relative.
  final String uploadDirectory;

  /// The node's advertised `--shell` command line, used to detect which
  /// multiplexer the terminal attaches to. Empty for the relay or a plain-shell
  /// node.
  final String shell;

  /// The node's platform in `os/arch` form (e.g. `darwin/arm64`), read from
  /// `info --json`. Empty for the relay or an old node. The docs walk uses it to
  /// gate the skip of macOS TCC-protected folders.
  final String platform;

  /// The target's pinned SSH host key in OpenSSH `authorized_keys` form
  /// (`ssh-ed25519 AAAA…`). SSH host-key verification fails closed when empty.
  final String hostKey;

  /// The room ID this target belongs to, passed to the embedded dial bridge for
  /// passive LAN mDNS discovery. Empty when unknown.
  final String roomId;

  bool get hasBastion => bastionHostId.trim().isNotEmpty;

  String get endpoint {
    final trimmedUsername = username.trim();
    final trimmedHost = host.trim();
    if (trimmedUsername.isEmpty) {
      return '$trimmedHost:$port';
    }
    return '$trimmedUsername@$trimmedHost:$port';
  }

  RoomTarget copyWith({
    String? id,
    String? name,
    String? host,
    int? port,
    String? username,
    String? privateKey,
    String? passphrase,
    int? connectionTimeoutSeconds,
    String? bastionHostId,
    String? uploadDirectory,
    String? shell,
    String? platform,
    String? hostKey,
    String? roomId,
  }) {
    return RoomTarget(
      id: id ?? this.id,
      name: name ?? this.name,
      host: host ?? this.host,
      port: port ?? this.port,
      username: username ?? this.username,
      privateKey: privateKey ?? this.privateKey,
      passphrase: passphrase ?? this.passphrase,
      connectionTimeoutSeconds:
          connectionTimeoutSeconds ?? this.connectionTimeoutSeconds,
      bastionHostId: bastionHostId ?? this.bastionHostId,
      uploadDirectory: uploadDirectory ?? this.uploadDirectory,
      shell: shell ?? this.shell,
      platform: platform ?? this.platform,
      hostKey: hostKey ?? this.hostKey,
      roomId: roomId ?? this.roomId,
    );
  }
}
