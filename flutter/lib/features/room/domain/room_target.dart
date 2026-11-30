/// The prefix key a prefix-based muxer (tmux/herdr/screen) listens for, when a
/// target pins one. Null (the default) means the muxer's own default applies
/// (Ctrl+B for tmux/herdr, Ctrl+A for screen), so a screen node is not driven
/// with tmux's chord.
enum MuxerPrefixKey { controlB, controlA }

/// The fallback prefix when neither the target nor the muxer names one.
const defaultMuxerPrefixKey = MuxerPrefixKey.controlB;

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
    this.muxerPrefixKey,
    this.bastionHostId = '',
    this.uploadDirectory = '',
    this.nodeUploadDirectory = '',
    this.shell = '',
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

  /// The prefix key a prefix-based muxer listens for, pinned on the target
  /// because the user may move tmux off its default. Null (the default) lets the
  /// muxer use its own default prefix; ignored by zellij, which has none.
  final MuxerPrefixKey? muxerPrefixKey;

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

  /// The node's advertised `--shell` command line, used to detect which
  /// multiplexer the terminal attaches to. Empty for the relay or a plain-shell
  /// node.
  final String shell;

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
    MuxerPrefixKey? muxerPrefixKey,
    String? bastionHostId,
    String? uploadDirectory,
    String? nodeUploadDirectory,
    String? shell,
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
      muxerPrefixKey: muxerPrefixKey ?? this.muxerPrefixKey,
      bastionHostId: bastionHostId ?? this.bastionHostId,
      uploadDirectory: uploadDirectory ?? this.uploadDirectory,
      nodeUploadDirectory: nodeUploadDirectory ?? this.nodeUploadDirectory,
      shell: shell ?? this.shell,
      uploadCleanupDays: clearUploadCleanupDays
          ? null
          : uploadCleanupDays ?? this.uploadCleanupDays,
    );
  }
}
