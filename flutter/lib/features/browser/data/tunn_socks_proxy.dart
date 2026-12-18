import 'dart:convert';

import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/native/tunn_socks_library.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';

export 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';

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

/// Parses the reply `tunn_socks_set_exit` returns:
///
///   `{"ok":true,"node":"<name>","status":"<status>"}` on success
///   `{"error":"..."}`                                 on failure
///
/// Returns the reported status string (defaulting to `'idle'` when omitted),
/// or throws [AppFailure] on an error or a malformed reply.
String parseTunnSocksSetExit(String json) {
  final decoded = _decodeAck(json);
  final status = decoded['status'];
  if (status is String && status.isNotEmpty) {
    return status;
  }
  return 'idle';
}

/// Parses the reply `tunn_socks_set_exit_route` returns:
///
///   `{"ok":true,"route":"<canonical>"}` on success
///   `{"error":"..."}`                   on failure
///
/// Returns the canonical route string (empty when omitted), or throws
/// [AppFailure] on an error or a malformed reply.
String parseTunnSocksSetExitRoute(String json) {
  final decoded = _decodeAck(json);
  final route = decoded['route'];
  return route is String ? route : '';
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

/// Runs `tunn_socks_set_exit` for [addr] and [nodeName] asynchronously (off the
/// UI isolate in production, or via an injectable fake in tests).
typedef SocksSetExitInvoker = Future<String> Function(String addr, String nodeName);

/// The lifecycle of the app's single in-process SOCKS5 proxy: start it once for
/// the current room, keep its node list current, drop pooled connections when
/// the app returns to the foreground ([reset] / [resetAsync]), and stop it when
/// browsing ends.
///
/// The backend is injectable so Card 3 and the unit tests can drive the manager
/// with a fake, with no native library present.
class TunnSocksProxy implements BrowserSocksProxy {
  TunnSocksProxy(this._backend, {this.resetInvoker, this.setExitInvoker});

  final TunnSocksBackend _backend;
  final SocksResetInvoker? resetInvoker;
  final SocksSetExitInvoker? setExitInvoker;

  TunnSocksEndpoint? _endpoint;

  @override
  TunnSocksEndpoint? get endpoint => _endpoint;

  @override
  bool get isRunning => _endpoint != null;

  @override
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

  @override
  void updateNodes(List<SocksNode> nodes) {
    final endpoint = _requireEndpoint('update nodes on');
    parseTunnSocksAck(
      _backend.updateNodes(endpoint.addr, encodeSocksNodes(nodes)),
    );
  }

  @override
  void setRewriteHosts(List<String> origins) {
    final endpoint = _requireEndpoint('update rewrite hosts on');
    parseTunnSocksAck(
      _backend.setRewriteHosts(endpoint.addr, jsonEncode(origins)),
    );
  }

  @override
  Future<String> setExitAsync(String nodeName) async {
    final endpoint = _requireEndpoint('set exit node on');
    final String reply;
    final invoker = setExitInvoker;
    if (invoker != null) {
      reply = await invoker(endpoint.addr, nodeName);
    } else if (_backend is TunnSocksLibrary) {
      reply = await isolateSocksSetExit(endpoint.addr, nodeName);
    } else {
      reply = _backend.setExit(endpoint.addr, nodeName);
    }
    return parseTunnSocksSetExit(reply);
  }

  @override
  void setExitRoute(String route) {
    final endpoint = _requireEndpoint('set exit route on');
    parseTunnSocksSetExitRoute(_backend.setExitRoute(endpoint.addr, route));
  }

  @override
  TunnSocksEndpoint reset() {
    final endpoint = _requireEndpoint('reset');
    final updated = parseTunnSocksReset(_backend.reset(endpoint.addr), endpoint);
    _endpoint = updated;
    return updated;
  }

  @override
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

  @override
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
