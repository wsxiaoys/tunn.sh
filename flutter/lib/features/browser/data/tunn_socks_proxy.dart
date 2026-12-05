import 'dart:convert';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/browser/data/tunn_socks_library.dart';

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

/// Encodes the node list the C API takes: a JSON array of `{name, host_key}`.
/// An empty list renders `[]`, which the engine reads as "no nodes".
String encodeSocksNodes(List<SocksNode> nodes) =>
    jsonEncode([for (final node in nodes) node.toJson()]);

/// Parses the JSON `tunn_socks_start` returns:
///
///   `{"addr":"127.0.0.1:<port>","user":"...","pass":"..."}` on success
///   `{"error":"..."}`                                        on failure
///
/// Returns the endpoint, or throws [AppFailure] with the bridge's error.
TunnSocksEndpoint parseTunnSocksStart(String json) {
  final Object? decoded;
  try {
    decoded = jsonDecode(json);
  } on FormatException {
    throw const AppFailure('The tunn socks bridge returned an invalid reply.');
  }
  if (decoded is! Map) {
    throw const AppFailure('The tunn socks bridge returned an invalid reply.');
  }
  final error = decoded['error'];
  if (error is String && error.isNotEmpty) {
    throw AppFailure('Could not start the tunn.sh SOCKS proxy.', error);
  }
  final addr = decoded['addr'];
  final user = decoded['user'];
  final pass = decoded['pass'];
  if (addr is! String ||
      addr.isEmpty ||
      user is! String ||
      pass is! String) {
    throw const AppFailure(
      'The tunn socks bridge returned no proxy address or credentials.',
    );
  }
  return TunnSocksEndpoint(addr: addr, user: user, password: pass);
}

/// Parses the `{"ok":true}` / `{"error":"..."}` reply the success-only verbs
/// (`tunn_socks_update_nodes`, `tunn_socks_reset`) return, throwing
/// [AppFailure] on an error or a malformed reply.
void parseTunnSocksAck(String json) {
  _decodeAck(json);
}

/// Parses the reply `tunn_socks_reset` returns:
///
///   `{"ok":true,"addr":"127.0.0.1:<port>"}` on success (the address in effect
///                                            after the listener was re-bound)
///   `{"ok":true}`                            on success, address unchanged
///   `{"error":"..."}`                        on failure
///
/// The engine re-binds its loopback listener on a foreground resume and returns
/// a new `addr` when it could not reuse the old port. The returned endpoint then
/// carries that address while keeping [current]'s credentials, so the caller can
/// re-point its web view; a reply without an address (or naming the same one)
/// returns [current] unchanged. Throws [AppFailure] on an error or a malformed
/// reply.
TunnSocksEndpoint parseTunnSocksReset(String json, TunnSocksEndpoint current) {
  final decoded = _decodeAck(json);
  final addr = decoded['addr'];
  if (addr is String && addr.isNotEmpty && addr != current.addr) {
    return TunnSocksEndpoint(
      addr: addr,
      user: current.user,
      password: current.password,
    );
  }
  return current;
}

/// Decodes a `{"ok":true[,"addr":"..."]}` reply, throwing [AppFailure] on a
/// bridge error or a malformed/missing confirmation.
Map<Object?, Object?> _decodeAck(String json) {
  final Object? decoded;
  try {
    decoded = jsonDecode(json);
  } on FormatException {
    throw const AppFailure('The tunn socks bridge returned an invalid reply.');
  }
  if (decoded is! Map) {
    throw const AppFailure('The tunn socks bridge returned an invalid reply.');
  }
  final error = decoded['error'];
  if (error is String && error.isNotEmpty) {
    throw AppFailure('The tunn.sh SOCKS proxy refused the request.', error);
  }
  if (decoded['ok'] != true) {
    throw const AppFailure('The tunn.sh SOCKS proxy returned no confirmation.');
  }
  return Map<Object?, Object?>.from(decoded);
}

/// Runs `tunn_socks_reset` for [addr] asynchronously (off the UI isolate in
/// production, or via an injectable fake in tests).
typedef SocksResetInvoker = Future<String> Function(String addr);

/// The lifecycle of the app's single in-process SOCKS5 proxy: start it once for
/// the current room, keep its node list current, drop pooled connections when
/// the app returns to the foreground ([reset] / [resetAsync]), and stop it when
/// browsing ends.
///
/// The backend is injectable so Card 3 and the unit tests can drive the manager
/// with a fake, with no native library present.
class TunnSocksProxy {
  TunnSocksProxy(this._backend, {this.resetInvoker});

  final TunnSocksBackend _backend;
  final SocksResetInvoker? resetInvoker;

  TunnSocksEndpoint? _endpoint;

  /// The running proxy's loopback endpoint and credentials, or null when the
  /// proxy is not running.
  TunnSocksEndpoint? get endpoint => _endpoint;

  /// Whether the proxy is running.
  bool get isRunning => _endpoint != null;

  /// Starts the proxy for one room ([relay], [user], the caller's [keyPem], the
  /// pinned relay [relayHostKey] or `""`, and the room's [nodes]) and returns
  /// the endpoint the WebView is configured with. Throws [AppFailure] on a
  /// bridge error.
  TunnSocksEndpoint start({
    required String relay,
    required String user,
    required String keyPem,
    String relayHostKey = '',
    List<SocksNode> nodes = const [],
  }) {
    final reply = _backend.start(
      relay: relay,
      user: user,
      keyPem: keyPem,
      relayHostKey: relayHostKey,
      nodesJson: encodeSocksNodes(nodes),
    );
    final endpoint = parseTunnSocksStart(reply);
    _endpoint = endpoint;
    return endpoint;
  }

  /// Replaces the running proxy's node list, leaving its listener and
  /// credentials untouched. Throws [AppFailure] when the proxy is not running
  /// or the bridge refuses the update.
  void updateNodes(List<SocksNode> nodes) {
    final endpoint = _requireEndpoint('update nodes on');
    parseTunnSocksAck(
      _backend.updateNodes(endpoint.addr, encodeSocksNodes(nodes)),
    );
  }

  /// Drops the proxy's pooled node connections and closes its stale loopback
  /// connections, re-binding its listener, so a foregrounded browser redials on
  /// the next request. Returns the endpoint in effect afterwards: the same one
  /// unless the engine could not reuse the loopback port (then its [addr]
  /// changed and the caller must re-point every live web view at it). Throws
  /// [AppFailure] when the proxy is not running or the bridge refuses the reset.
  TunnSocksEndpoint reset() {
    final endpoint = _requireEndpoint('reset');
    final updated = parseTunnSocksReset(_backend.reset(endpoint.addr), endpoint);
    _endpoint = updated;
    return updated;
  }

  /// Off-UI-isolate counterpart to [reset], used on foreground resume so Go
  /// mutex acquisition, socket teardown, and TCP listener rebinding never block
  /// the UI thread.
  ///
  /// Uses the injected reset invoker when provided, [isolateSocksReset] when
  /// backed by the real FFI [TunnSocksLibrary], and calls [_backend.reset]
  /// directly for non-FFI test doubles.
  Future<TunnSocksEndpoint> resetAsync() async {
    final endpoint = _requireEndpoint('reset');
    final String reply;
    final invoker = resetInvoker;
    if (invoker != null) {
      reply = await invoker(endpoint.addr);
    } else if (_backend is TunnSocksLibrary) {
      reply = await isolateSocksReset(endpoint.addr);
    } else {
      reply = _backend.reset(endpoint.addr);
    }
    final updated = parseTunnSocksReset(reply, endpoint);
    if (identical(_endpoint, endpoint)) {
      _endpoint = updated;
    }
    return updated;
  }

  /// Stops the proxy. It is idempotent: a second [stop] (or a [stop] before any
  /// [start]) does nothing.
  void stop() {
    final endpoint = _endpoint;
    if (endpoint == null) {
      return;
    }
    _endpoint = null;
    _backend.stop(endpoint.addr);
  }

  TunnSocksEndpoint _requireEndpoint(String verb) {
    final endpoint = _endpoint;
    if (endpoint == null) {
      throw AppFailure('Cannot $verb the tunn.sh SOCKS proxy: not running.');
    }
    return endpoint;
  }
}
