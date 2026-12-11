import 'dart:convert';

import 'package:crypto/crypto.dart';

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

/// The app's own SSH identity: an Ed25519 keypair generated on first launch and
/// kept in the platform Keychain/Keystore. The same key authenticates both
/// relay hops (the outer SSH to `tunn.sh` and the inner SSH to each node's
/// embedded server) and is enrolled once via pairing as an access-only `app`
/// device key (cannot open the room TUI or administer the room).
class RoomIdentity {
  const RoomIdentity({
    required this.privateKeyPem,
    required this.publicKeyOpenSsh,
    required this.fingerprintSha256,
    this.comment = '',
  });

  final String privateKeyPem;

  /// The `authorized_keys` line the caller pastes into `ssh tunn.sh`.
  final String publicKeyOpenSsh;
  final String fingerprintSha256;
  final String comment;

  Map<String, Object?> toJson() => {
    'privateKeyPem': privateKeyPem,
    'publicKeyOpenSsh': publicKeyOpenSsh,
    'fingerprintSha256': fingerprintSha256,
    'comment': comment,
  };

  static RoomIdentity? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final privateKeyPem = json['privateKeyPem'];
    final publicKeyOpenSsh = json['publicKeyOpenSsh'];
    if (privateKeyPem is! String ||
        privateKeyPem.trim().isEmpty ||
        publicKeyOpenSsh is! String ||
        publicKeyOpenSsh.trim().isEmpty) {
      return null;
    }
    return RoomIdentity(
      privateKeyPem: privateKeyPem,
      publicKeyOpenSsh: publicKeyOpenSsh,
      fingerprintSha256: json['fingerprintSha256'] as String? ?? '',
      comment: json['comment'] as String? ?? '',
    );
  }
}
