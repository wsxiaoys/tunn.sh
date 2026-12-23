import 'dart:convert';

import 'package:dartssh2/dartssh2.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';

/// A control event pushed by the Go dial bridge over the session's `Dart_Port`
/// alongside raw `Uint8List` SSH stream chunks.
sealed class TunnDialEvent {
  const TunnDialEvent();
}

/// Route and/or resume-link status pushed when either changes:
/// `{"event":"status","state":"ready","route":"direct","rtt_ms":12,"link":"up"}`
/// or `{"event":"status","state":"pending","link":"up"}`.
final class TunnDialStatusEvent extends TunnDialEvent {
  const TunnDialStatusEvent(this.route);

  /// Non-null when `state == 'ready'` and `route` is non-empty; null while
  /// `state == 'pending'` (the caller keeps any last-published route).
  final TunnelRoute? route;
}

/// Terminal event pushed once after Go's `dial.Dial` session exits (strictly after the
/// final data chunk): `{"event":"closed"}` or `{"event":"closed","error":"..."}`.
final class TunnDialClosedEvent extends TunnDialEvent {
  const TunnDialClosedEvent({this.error});

  final String? error;
}

TunnelRoute? _parseTunnelRouteMap(Map<Object?, Object?> decoded) {
  if (decoded['state'] != 'ready') {
    return null;
  }
  final kind = decoded['route'];
  if (kind is! String || kind.isEmpty) {
    return null;
  }
  final ms = decoded['rtt_ms'];
  final link = switch (decoded['link']) {
    'up' => TunnelLink.up,
    'down' => TunnelLink.down,
    _ => TunnelLink.unknown,
  };
  TunnelReconnectInfo? reconnect;
  if (link == TunnelLink.down) {
    final phase = decoded['reconnect_phase'];
    if (phase is String && phase.isNotEmpty) {
      final rawAttempt = decoded['reconnect_attempt'];
      final rawErr = decoded['reconnect_error'];
      reconnect = TunnelReconnectInfo(
        phase: phase,
        attempt: rawAttempt is num ? rawAttempt.round() : 0,
        lastError: rawErr is String && rawErr.isNotEmpty ? rawErr : null,
      );
    }
  }
  return TunnelRoute(
    kind: kind,
    rtt: Duration(milliseconds: ms is num ? ms.round() : 0),
    amp: decoded['amp'] == true,
    link: link,
    reconnect: reconnect,
  );
}

/// Parses one JSON control message pushed by the Go dial bridge over the
/// session's `Dart_Port`. Returns null on malformed or unrecognized payloads
/// without throwing.
TunnDialEvent? parseTunnDialEvent(String json) {
  final Object? decoded;
  try {
    decoded = jsonDecode(json);
  } on FormatException {
    return null;
  }
  if (decoded is! Map) {
    return null;
  }
  return switch (decoded['event']) {
    'status' => TunnDialStatusEvent(_parseTunnelRouteMap(decoded)),
    'closed' => TunnDialClosedEvent(
      error: switch (decoded['error']) {
        final String msg when msg.isNotEmpty => msg,
        _ => null,
      },
    ),
    _ => null,
  };
}

/// Where the embedded Go `dial` engine should reach one tunn.sh node: the relay
/// to signal through and the node as the relay names it (`<name>.tunn`).
class TunnDialTarget {
  const TunnDialTarget({
    required this.relay,
    required this.relayPort,
    required this.target,
    this.port = 22,
    this.relayHostKey = '',
    this.room = '',
  });

  /// The relay's ssh host (e.g. `tunn.sh`).
  final String relay;

  /// The relay's ssh port.
  final int relayPort;

  /// The node as `ProxyCommand`/`-W` name it (e.g. `gpu.tunn`).
  final String target;

  /// The node's inner ssh port.
  final int port;

  /// The relay's pinned SSH host key in OpenSSH `authorized_keys` form, or
  /// empty when unpinned.
  final String relayHostKey;

  /// The room ID used for passive LAN mDNS discovery, or empty when unknown.
  final String room;

  /// The relay host the C API dials: `host:port` unless the port is the default.
  String get relayAddress =>
      relayPort == 22 || relayPort <= 0 ? relay : '$relay:$relayPort';
}

/// Opens an [SSHSocket] to a tunn.sh node through the embedded Go `dial` engine
/// (LAN direct / WAN hole punching / relay fallback). The app hands the
/// returned socket to `dartssh2`, which speaks ordinary SSH over it.
abstract interface class TunnDial {
  Future<SSHSocket> connect(
    TunnDialTarget target, {
    required String keyPem,
    required Duration timeout,
  });
}

const String _tunnSuffix = '.tunn';

// Matches internal/store.ValidName: a single lowercase DNS label (1..32 chars,
// alphanumeric with interior hyphens).
final RegExp _validNodeName = RegExp(r'^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$');

/// Recognizes a tunn node from the `host` string the room UI gives it
/// (`<node>.tunn`): a valid single-label node name followed by `.tunn`
/// (case-insensitive). Returns null for any ordinary `host:port` target or
/// malformed name, so the caller keeps the existing transport.
TunnDialTarget? tunnTargetForHost(
  String host, {
  String? relayHost,
  int? relayPort,
  int port = 22,
  String relayHostKey = '',
  String room = '',
}) {
  final trimmed = host.trim();
  final lower = trimmed.toLowerCase();
  if (!lower.endsWith(_tunnSuffix)) {
    return null;
  }
  final node = lower.substring(0, lower.length - _tunnSuffix.length);
  if (!_validNodeName.hasMatch(node)) {
    return null;
  }
  final effectiveRelay =
      relayHost != null && relayHost.trim().isNotEmpty
          ? relayHost.trim()
          : 'tunn.sh';
  return TunnDialTarget(
    relay: effectiveRelay,
    relayPort: relayPort ?? 22,
    target: '$node$_tunnSuffix',
    port: port,
    relayHostKey: relayHostKey.trim(),
    room: room.trim(),
  );
}

/// Parses the JSON object the Go bridge's `tunn_dial_start` returns:
/// `{"id":1}` on success, `{"error":"..."}` otherwise.
/// Returns the positive numeric session handle, or throws [AppFailure] with the
/// bridge error.
int parseTunnDialStart(String json) {
  final Object? decoded;
  try {
    decoded = jsonDecode(json);
  } on FormatException {
    throw const AppFailure('The tunn dial bridge returned an invalid reply.');
  }
  if (decoded is! Map) {
    throw const AppFailure('The tunn dial bridge returned an invalid reply.');
  }
  final error = decoded['error'];
  if (error is String && error.isNotEmpty) {
    throw AppFailure('Could not start the tunn dial link.', error);
  }
  final id = decoded['id'];
  if (id is! int || id <= 0) {
    throw const AppFailure('The tunn dial bridge returned no session id.');
  }
  return id;
}
