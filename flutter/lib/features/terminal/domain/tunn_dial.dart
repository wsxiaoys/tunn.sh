import 'dart:convert';

import 'package:conduit/core/app_failure.dart';
import 'package:dartssh2/dartssh2.dart';

/// The route-kind vocabulary the Go dial engine assigns to a winning path
/// (`internal/dial/Route.Kind`). It is the single source of truth the UI maps to
/// labels, so a kind string is never spelled twice.
abstract final class TunnelRouteKind {
  /// A LAN direct QUIC link (the node answered on a host candidate).
  static const String direct = 'direct';

  /// A WAN hole-punched direct QUIC link (an srflx candidate answered).
  static const String directWan = 'direct-wan';

  /// An in-room peer relay that splices the caller to the node.
  static const String peerRelay = 'peer-relay';

  /// The central relay fallback (`ssh -W`).
  static const String relay = 'relay';
}

/// The live path one embedded-dial session is riding, as the Go bridge reports
/// it. [rtt] is the candidate path's measured latency; it is zero when the route
/// carries no measurement (the central relay).
class TunnelRoute {
  const TunnelRoute({required this.kind, required this.rtt});

  final String kind;
  final Duration rtt;

  @override
  bool operator ==(Object other) =>
      other is TunnelRoute && other.kind == kind && other.rtt == rtt;

  @override
  int get hashCode => Object.hash(kind, rtt);
}

/// Parses the JSON `tunn_dial_status` returns:
///
///   `{"state":"ready","route":"direct","rtt_ms":12}` a route is known
///   `{"state":"pending"}`                             proxy up, no route yet
///   `{"error":"unknown proxy"}`                       the address is unregistered
///
/// Returns the route when ready, or null while pending, on an error, or on a
/// malformed reply (the badge simply does not show). It never throws, so a poll
/// against a proxy that is starting up or gone is not an error.
TunnelRoute? parseTunnDialStatus(String json) {
  final Object? decoded;
  try {
    decoded = jsonDecode(json);
  } on FormatException {
    return null;
  }
  if (decoded is! Map) {
    return null;
  }
  if (decoded['state'] != 'ready') {
    return null;
  }
  final kind = decoded['route'];
  if (kind is! String || kind.isEmpty) {
    return null;
  }
  final ms = decoded['rtt_ms'];
  return TunnelRoute(
    kind: kind,
    rtt: Duration(milliseconds: ms is num ? ms.round() : 0),
  );
}

/// Where the embedded Go `dial` engine should reach one tunn.sh node: the relay
/// to signal through and the node as the relay names it (`tunn.sh+<name>`).
class TunnDialTarget {
  const TunnDialTarget({
    required this.relay,
    required this.relayPort,
    required this.target,
    this.port = 22,
  });

  /// The relay's ssh host (e.g. `tunn.sh`).
  final String relay;

  /// The relay's ssh port.
  final int relayPort;

  /// The node as `ProxyCommand`/`-W` name it (e.g. `tunn.sh+gpu`).
  final String target;

  /// The node's inner ssh port.
  final int port;

  /// The relay host the C API dials: `host:port` unless the port is the default.
  String get relayAddress =>
      relayPort == 22 || relayPort <= 0 ? relay : '$relay:$relayPort';
}

/// Opens an [SSHSocket] to a tunn.sh node through the embedded Go `dial` engine
/// (LAN direct / WAN hole punching / relay fallback). The desktop app hands the
/// returned socket to `dartssh2`, which speaks ordinary SSH over it.
abstract interface class TunnDial {
  Future<SSHSocket> connect(
    TunnDialTarget target, {
    required String keyPem,
    required Duration timeout,
  });
}

/// Recognizes a tunn node from the `host` string the room UI gives it
/// (`tunn.sh+gpu`): the relay is the part before `+`, the node the part after.
/// Returns null for any ordinary `host:port` target, so the caller keeps the
/// existing transport.
TunnDialTarget? tunnTargetForHost(
  String host, {
  int? relayPort,
  int port = 22,
}) {
  final trimmed = host.trim();
  final plus = trimmed.indexOf('+');
  if (plus <= 0 || plus == trimmed.length - 1) {
    return null;
  }
  final relay = trimmed.substring(0, plus).trim();
  if (relay.isEmpty || relay.contains(RegExp(r'\s'))) {
    return null;
  }
  return TunnDialTarget(
    relay: relay,
    relayPort: relayPort ?? 22,
    target: trimmed,
    port: port,
  );
}

/// Parses the JSON object the Go bridge's `tunn_dial_start` returns:
/// `{"addr":"127.0.0.1:54321"}` on success, `{"error":"..."}` otherwise.
/// Returns the loopback address, or throws [AppFailure] with the bridge's error.
String parseTunnDialStart(String json) {
  final decoded = jsonDecode(json);
  if (decoded is! Map) {
    throw const AppFailure('The tunn dial bridge returned an invalid reply.');
  }
  final error = decoded['error'];
  if (error is String && error.isNotEmpty) {
    throw AppFailure('Could not start the tunn dial link.', error);
  }
  final addr = decoded['addr'];
  if (addr is! String || addr.isEmpty) {
    throw const AppFailure('The tunn dial bridge returned no address.');
  }
  return addr;
}
