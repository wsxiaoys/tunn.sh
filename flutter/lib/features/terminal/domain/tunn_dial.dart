import 'dart:convert';

import 'package:conduit/core/app_failure.dart';
import 'package:dartssh2/dartssh2.dart';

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
