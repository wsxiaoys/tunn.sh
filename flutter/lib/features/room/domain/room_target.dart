enum TmuxPrefixKey { controlB, controlA }

const defaultTmuxPrefixKey = TmuxPrefixKey.controlB;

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
    required this.username,
    this.privateKey = '',
    this.passphrase = '',
    this.connectionTimeoutSeconds = 15,
    this.tmuxPrefixKey = defaultTmuxPrefixKey,
    this.bastionHostId = '',
    this.uploadDirectory = '',
    this.nodeUploadDirectory = '',
    this.uploadCleanupDays,
  });

  final String id;
  final String name;
  final String host;
  final int port;
  final String username;
  final String privateKey;
  final String passphrase;
  final int connectionTimeoutSeconds;
  final TmuxPrefixKey tmuxPrefixKey;

  /// The relay host id this target hops through when the embedded dial bridge
  /// is unavailable. Empty means a direct connection.
  final String bastionHostId;

  /// Remote directory for phone-file uploads. Empty means the default (the
  /// node-advertised uploads root, else `~/.local/share/tunn.sh/uploads/<date>`);
  /// may be absolute or `~/`-relative.
  final String uploadDirectory;

  /// The absolute uploads root the node advertised in its handshake (its
  /// resolved XDG data dir), used when [uploadDirectory] is empty. Empty when
  /// the node advertised none or this target has no advertised root.
  final String nodeUploadDirectory;

  /// Age in days after which tunn.sh-uploaded files are deleted on the next
  /// upload. Null disables automatic cleanup (the default).
  final int? uploadCleanupDays;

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
    TmuxPrefixKey? tmuxPrefixKey,
    String? bastionHostId,
    String? uploadDirectory,
    String? nodeUploadDirectory,
    int? uploadCleanupDays,
    bool clearUploadCleanupDays = false,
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
      tmuxPrefixKey: tmuxPrefixKey ?? this.tmuxPrefixKey,
      bastionHostId: bastionHostId ?? this.bastionHostId,
      uploadDirectory: uploadDirectory ?? this.uploadDirectory,
      nodeUploadDirectory: nodeUploadDirectory ?? this.nodeUploadDirectory,
      uploadCleanupDays: clearUploadCleanupDays
          ? null
          : uploadCleanupDays ?? this.uploadCleanupDays,
    );
  }
}
