import 'package:tunn_app/core/domain/hardware_key_info.dart';

/// The `RoomTarget.id` a node is addressed by, so an already-open session is
/// reused when the same node is tapped twice.
String roomNodeHostId(String nodeName) => 'tunn.room.node.$nodeName';

/// An SSH connection target for one of the room's nodes.
///
/// Every target authenticates with the app's own device key — either a
/// hardware-backed NIST P-256 key ([hardwareKeyId] + [hardwarePublicKeyOpenSsh])
/// or a software Ed25519 [privateKey] PEM — over the embedded `libtunn` engine
/// using the relay configured by [relayHost], [relayPort], and [relayHostKey].
/// This is the slimmed connection model the terminal, SFTP, and upload flows
/// open sessions against.
class RoomTarget {
  const RoomTarget({
    required this.id,
    required this.name,
    required this.host,
    required this.port,
    this.privateKey = '',
    this.hardwareKeyId = '',
    this.hardwarePublicKeyOpenSsh = '',
    this.connectionTimeoutSeconds = 25,
    this.relayHost = '',
    this.relayPort = 22,
    this.relayHostKey = '',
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
  final String privateKey;

  /// Native hardware keystore identifier when this target authenticates with a
  /// hardware-backed NIST P-256 key. Empty for software PEM targets.
  final String hardwareKeyId;

  /// OpenSSH `ecdsa-sha2-nistp256 …` public key line paired with
  /// [hardwareKeyId]. Empty for software PEM targets.
  final String hardwarePublicKeyOpenSsh;

  final int connectionTimeoutSeconds;

  /// Relay hostname this target dials through (empty defaults to `tunn.sh`).
  final String relayHost;

  /// Relay SSH port this target dials through.
  final int relayPort;

  /// Pinned OpenSSH `authorized_keys` line for the relay (empty before TOFU).
  final String relayHostKey;

  /// Remote directory for phone-file uploads. Empty means the default
  /// (`~/.cache/tunn.sh/uploads/<date>`); may be absolute or `~/`-relative.
  final String uploadDirectory;

  /// The node's advertised `--shell` command line, used to detect which
  /// multiplexer the terminal attaches to. Empty for a plain-shell node.
  final String shell;

  /// The node's platform in `os/arch` form (e.g. `darwin/arm64`), read from
  /// `info --json`. Empty for an old node. The docs walk uses it to gate the
  /// skip of macOS TCC-protected folders.
  final String platform;

  /// The target's pinned SSH host key in OpenSSH `authorized_keys` form
  /// (`ssh-ed25519 AAAA…`). SSH host-key verification fails closed when empty.
  final String hostKey;

  /// The room ID this target belongs to, passed to the embedded dial bridge for
  /// passive LAN mDNS discovery. Empty when unknown.
  final String roomId;

  /// Whether this target authenticates via a native hardware-backed key.
  bool get isHardwareKey =>
      hardwareKeyId.trim().isNotEmpty &&
      hardwarePublicKeyOpenSsh.trim().isNotEmpty;

  /// Canonical key specifier for `cmd/libtunn` (`tunn_dial`): structured JSON
  /// when [isHardwareKey] is true, otherwise trimmed [privateKey] PEM.
  String get libtunnKeySpec {
    if (isHardwareKey) {
      return encodeHardwareKeySpec(
        keyId: hardwareKeyId.trim(),
        publicKeyOpenSsh: hardwarePublicKeyOpenSsh.trim(),
      );
    }
    return privateKey.trim();
  }

  String get endpoint => '${host.trim()}:$port';

  RoomTarget copyWith({
    String? id,
    String? name,
    String? host,
    int? port,
    String? privateKey,
    String? hardwareKeyId,
    String? hardwarePublicKeyOpenSsh,
    int? connectionTimeoutSeconds,
    String? relayHost,
    int? relayPort,
    String? relayHostKey,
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
      privateKey: privateKey ?? this.privateKey,
      hardwareKeyId: hardwareKeyId ?? this.hardwareKeyId,
      hardwarePublicKeyOpenSsh:
          hardwarePublicKeyOpenSsh ?? this.hardwarePublicKeyOpenSsh,
      connectionTimeoutSeconds:
          connectionTimeoutSeconds ?? this.connectionTimeoutSeconds,
      relayHost: relayHost ?? this.relayHost,
      relayPort: relayPort ?? this.relayPort,
      relayHostKey: relayHostKey ?? this.relayHostKey,
      uploadDirectory: uploadDirectory ?? this.uploadDirectory,
      shell: shell ?? this.shell,
      platform: platform ?? this.platform,
      hostKey: hostKey ?? this.hostKey,
      roomId: roomId ?? this.roomId,
    );
  }
}
