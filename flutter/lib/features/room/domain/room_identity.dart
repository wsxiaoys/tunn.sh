import 'dart:convert';

import 'package:crypto/crypto.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';

/// Formats an OpenSSH `authorized_keys` line (`<type> <base64> [comment]`) as
/// its `SHA256:<base64>` fingerprint (matching `ssh-keygen -lf`), or falls back
/// to the trimmed key line if the base64 blob cannot be decoded.
String formatSshHostKeyFingerprint(String hostKey) {
  final trimmed = hostKey.trim();
  if (trimmed.isEmpty) return '';
  final parts = trimmed.split(RegExp(r'\s+'));
  if (parts.length >= 2) {
    try {
      final blob = base64Decode(parts[1]);
      final digest = sha256.convert(blob).bytes;
      final encoded = base64Encode(digest).replaceAll('=', '');
      return 'SHA256:$encoded';
    } on FormatException {
      // Fall through to raw trimmed line.
    }
  }
  return trimmed;
}

/// Where the relay lives. Defaults to the hosted service (`tunn.sh:22`); a
/// self-hosted relay sets only host/port. [hostKey] holds the relay's pinned
/// OpenSSH `authorized_keys` line learned via TOFU on the first successful
/// room fetch (empty until pinned).
class RelayConfig {
  const RelayConfig({
    this.host = defaultHost,
    this.port = defaultPort,
    this.hostKey = '',
  });

  static const String defaultHost = 'tunn.sh';
  static const int defaultPort = 22;

  final String host;
  final int port;
  final String hostKey;

  bool get isValid => host.trim().isNotEmpty && port > 0 && port <= 65535;

  String get endpoint => '${host.trim()}:$port';

  RelayConfig copyWith({String? host, int? port, String? hostKey}) {
    return RelayConfig(
      host: host ?? this.host,
      port: port ?? this.port,
      hostKey: hostKey ?? this.hostKey,
    );
  }

  Map<String, Object?> toJson() => {
    'host': host,
    'port': port,
    if (hostKey.trim().isNotEmpty) 'hostKey': hostKey.trim(),
  };

  factory RelayConfig.fromJson(Map<String, Object?> json) {
    final host = json['host'];
    final port = json['port'];
    final hostKey = json['hostKey'];
    return RelayConfig(
      host: host is String && host.trim().isNotEmpty ? host.trim() : defaultHost,
      port: port is int && port > 0 && port <= 65535 ? port : defaultPort,
      hostKey: hostKey is String ? hostKey.trim() : '',
    );
  }

  @override
  bool operator ==(Object other) =>
      other is RelayConfig &&
      other.host == host &&
      other.port == port &&
      other.hostKey == hostKey;

  @override
  int get hashCode => Object.hash(host, port, hostKey);
}

/// The app's own SSH identity: either a hardware-backed non-exportable NIST
/// P-256 key (Secure Enclave on iOS/macOS, StrongBox/TEE on Android) or a
/// software Ed25519 keypair kept in the platform Keychain/Keystore.
///
/// The same key authenticates both relay hops (the outer SSH to `tunn.sh` and
/// the inner SSH to each node's embedded server) and is enrolled once via
/// pairing as a `device` key in the room.
class RoomIdentity {
  const RoomIdentity({
    this.privateKeyPem = '',
    required this.publicKeyOpenSsh,
    required this.fingerprintSha256,
    this.comment = '',
    this.hardwareKeyId,
    this.hardwareBacking,
  });

  /// Software Ed25519 OpenSSH private key PEM, or empty (`''`) when
  /// [isHardwareBacked] is true (zero private key bytes leave hardware).
  final String privateKeyPem;

  /// The `authorized_keys` line enrolled in the room (`ecdsa-sha2-nistp256 …`
  /// for hardware keys, `ssh-ed25519 …` for software keys).
  final String publicKeyOpenSsh;
  final String fingerprintSha256;
  final String comment;

  /// Native keystore identifier when backed by device hardware; null for
  /// software Ed25519 keys.
  final String? hardwareKeyId;

  /// Hardware backing identifier (`"secure_enclave"`, `"strongbox"`, `"tee"`),
  /// or null for software Ed25519 keys.
  final String? hardwareBacking;

  /// Whether this identity signs via a non-exportable native hardware key.
  bool get isHardwareBacked =>
      hardwareKeyId != null && hardwareKeyId!.trim().isNotEmpty;

  /// Whether this identity carries usable signing material (either a native
  /// hardware key ID or a software PEM).
  bool get hasSigningMaterial =>
      isHardwareBacked || privateKeyPem.trim().isNotEmpty;

  /// Canonical key specifier passed to `cmd/libtunn` FFI entry points:
  /// structured JSON (`{"hw_key_id":…,"hw_public_key_openssh":…}`) for
  /// hardware-backed identities, or [privateKeyPem] verbatim for software keys.
  String get libtunnKeySpec {
    if (isHardwareBacked) {
      return encodeHardwareKeySpec(
        keyId: hardwareKeyId!.trim(),
        publicKeyOpenSsh: publicKeyOpenSsh.trim(),
      );
    }
    return privateKeyPem;
  }

  /// Human-readable description of this key's storage backing for UI badges.
  String get keyBackingLabel => isHardwareBacked
      ? formatHardwareBackingLabel(hardwareBacking)
      : 'Software (Ed25519)';

  Map<String, Object?> toJson() => {
    'privateKeyPem': privateKeyPem,
    'publicKeyOpenSsh': publicKeyOpenSsh,
    'fingerprintSha256': fingerprintSha256,
    'comment': comment,
    if (hardwareKeyId != null && hardwareKeyId!.trim().isNotEmpty)
      'hardwareKeyId': hardwareKeyId!.trim(),
    if (hardwareBacking != null && hardwareBacking!.trim().isNotEmpty)
      'hardwareBacking': hardwareBacking!.trim(),
  };

  static RoomIdentity? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final rawPrivateKeyPem = json['privateKeyPem'];
    final publicKeyOpenSsh = json['publicKeyOpenSsh'];
    final rawHwKeyId = json['hardwareKeyId'];
    final rawHwBacking = json['hardwareBacking'];

    if (publicKeyOpenSsh is! String || publicKeyOpenSsh.trim().isEmpty) {
      return null;
    }
    final privateKeyPem = rawPrivateKeyPem is String ? rawPrivateKeyPem : '';
    final hwKeyId = rawHwKeyId is String && rawHwKeyId.trim().isNotEmpty
        ? rawHwKeyId.trim()
        : null;
    final hwBacking = rawHwBacking is String && rawHwBacking.trim().isNotEmpty
        ? rawHwBacking.trim()
        : null;

    if (privateKeyPem.trim().isEmpty && hwKeyId == null) {
      return null;
    }
    return RoomIdentity(
      privateKeyPem: hwKeyId != null && privateKeyPem.trim().isEmpty
          ? ''
          : privateKeyPem,
      publicKeyOpenSsh: publicKeyOpenSsh,
      fingerprintSha256: json['fingerprintSha256'] as String? ?? '',
      comment: json['comment'] as String? ?? '',
      hardwareKeyId: hwKeyId,
      hardwareBacking: hwBacking,
    );
  }
}
