/// One room node the SOCKS5 proxy may route to, as the Go bridge takes it: the
/// node's name and the inner SSH host key it must present (an `authorized_keys`
/// line). A node without a pinned key is not routed by the engine.
class SocksNode {
  const SocksNode({required this.name, required this.hostKey});

  /// The node name as `tunn dial` knows it (e.g. `laptop`).
  final String name;

  /// The node's inner SSH host key (an `authorized_keys` line); empty means the
  /// node is unpinned and the engine refuses to route to it.
  final String hostKey;

  Map<String, Object?> toJson() => {'name': name, 'host_key': hostKey};

  @override
  bool operator ==(Object other) =>
      other is SocksNode && other.name == name && other.hostKey == hostKey;

  @override
  int get hashCode => Object.hash(name, hostKey);

  @override
  String toString() => 'SocksNode($name)';
}

/// The loopback endpoint a running SOCKS5 proxy listens on, plus the fresh
/// username/password the engine generated for this run. The WebView's proxy
/// configuration and its credentials come from here.
class TunnSocksEndpoint {
  const TunnSocksEndpoint({
    required this.addr,
    required this.user,
    required this.password,
  });

  /// The proxy's loopback address (`127.0.0.1:<port>`).
  final String addr;
  final String user;
  final String password;

  /// The host half of [addr].
  String get host => addr.substring(0, addr.lastIndexOf(':'));

  /// The port half of [addr].
  int get port => int.parse(addr.substring(addr.lastIndexOf(':') + 1));

  @override
  bool operator ==(Object other) =>
      other is TunnSocksEndpoint &&
      other.addr == addr &&
      other.user == user &&
      other.password == password;

  @override
  int get hashCode => Object.hash(addr, user, password);

  @override
  String toString() => 'TunnSocksEndpoint($addr)';
}

/// Lifecycle contract for the room's in-process SOCKS5 proxy.
abstract interface class BrowserSocksProxy {
  /// The running proxy's loopback endpoint and credentials, or null when the
  /// proxy is not running.
  TunnSocksEndpoint? get endpoint;

  /// Whether the proxy is running.
  bool get isRunning;

  /// Starts the proxy for one room and returns its loopback endpoint.
  TunnSocksEndpoint start({
    required String relay,
    required String user,
    required String keyPem,
    String relayHostKey = '',
    List<SocksNode> nodes = const [],
  });

  /// Replaces the running proxy's node list.
  void updateNodes(List<SocksNode> nodes);

  /// Replaces the running proxy's set of `<host>:<port>` origins whose HTTP
  /// `Host` header is rewritten to `localhost:<port>`.
  void setRewriteHosts(List<String> origins);

  /// Selects (or clears, when [nodeName] is empty) the exit node used for
  /// outbound public traffic, running off the UI isolate. Returns the bridge's
  /// reported exit status string (e.g. `direct`, `direct-wan`, `UDP blocked`,
  /// `idle`).
  Future<String> setExitAsync(String nodeName);

  /// Updates the exit routing policy (e.g. `""`, `"all"`, `"bypass:86"`,
  /// `"only:86"`) on the running proxy.
  void setExitRoute(String route);

  /// Drops pooled connections and rebinds the listener synchronously.
  TunnSocksEndpoint reset();

  /// Off-UI-isolate counterpart to [reset].
  Future<TunnSocksEndpoint> resetAsync();

  /// Stops the proxy (idempotent).
  void stop();
}
