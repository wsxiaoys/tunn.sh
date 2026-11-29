/// Where the relay lives. Defaults to the hosted service (`tunn.sh:22`); a
/// self-hosted relay sets only host/port.
class RelayConfig {
  const RelayConfig({this.host = defaultHost, this.port = defaultPort});

  static const String defaultHost = 'tunn.sh';
  static const int defaultPort = 22;

  final String host;
  final int port;

  bool get isValid => host.trim().isNotEmpty && port > 0 && port <= 65535;

  String get endpoint => '${host.trim()}:$port';

  RelayConfig copyWith({String? host, int? port}) {
    return RelayConfig(host: host ?? this.host, port: port ?? this.port);
  }

  Map<String, Object?> toJson() => {'host': host, 'port': port};

  factory RelayConfig.fromJson(Map<String, Object?> json) {
    final host = json['host'];
    final port = json['port'];
    return RelayConfig(
      host: host is String && host.trim().isNotEmpty ? host.trim() : defaultHost,
      port: port is int && port > 0 && port <= 65535 ? port : defaultPort,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is RelayConfig && other.host == host && other.port == port;

  @override
  int get hashCode => Object.hash(host, port);
}

/// The app's own SSH identity: an Ed25519 keypair generated on first launch and
/// kept in the macOS Keychain. The same key authenticates both relay hops (the
/// outer SSH to `tunn.sh` and the inner SSH to each node's embedded server), so
/// it is enrolled once, as an `admin` key, exactly like the desktop client's
/// first `ssh tunn.sh` setup.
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
