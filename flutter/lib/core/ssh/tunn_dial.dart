import 'dart:convert';

import 'package:dartssh2/dartssh2.dart';
import 'package:tunn_app/core/app_failure.dart';

/// The route-kind vocabulary the Go dial engine assigns to a winning path
/// (`internal/dial/Route.Kind`). It is the single source of truth the UI maps to
/// labels, so a kind string is never spelled twice.
///
/// [direct] (`'direct'`) is intentionally distinct from `tunn ping`'s
/// `'direct-lan'` (`pingRoutes`), which qualifies LAN explicitly alongside
/// `'direct-wan'` in the four-route diagnostic table.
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

/// The resume transport's link state for an embedded dial session, as the Go
/// bridge pushes it in `{"event":"status",...}` events (`link`).
///
/// The link is not the session: the bridge holds the session in its resume
/// engine, so while the link is [down] the shell keeps running, the keystrokes
/// are buffered and replayed on reattach, and only the transport needs to come
/// back. It is therefore a "reconnecting" state, never a disconnect.
enum TunnelLink {
  /// The transport is live.
  up,

  /// The transport is detached and the engine is redialing.
  down,

  /// The bridge has not reported a state (no session yet), or reported a value
  /// this client does not know.
  unknown,
}

/// Reconnect progress reported by the Go resume engine while a session's
/// transport is detached (`link == TunnelLink.down`).
class TunnelReconnectInfo {
  const TunnelReconnectInfo({
    required this.phase,
    required this.attempt,
    this.lastError,
  });

  /// Current reconnect phase (`"dial"`, `"reattach"`, or `"backoff"`).
  final String phase;

  /// 1-based reconnect attempt count since detach.
  final int attempt;

  /// Most recent non-fatal dial or handshake error, if any.
  final String? lastError;

  /// Concise single-line summary for compact UI and clipboard diagnostics
  /// (e.g. `dial #2: <err>` or `backoff #3`).
  String get summary {
    final base = attempt > 0 ? '$phase #$attempt' : phase;
    final err = lastError?.trim();
    if (err != null && err.isNotEmpty) {
      return '$base: $err';
    }
    return base;
  }

  @override
  bool operator ==(Object other) =>
      other is TunnelReconnectInfo &&
      other.phase == phase &&
      other.attempt == attempt &&
      other.lastError == lastError;

  @override
  int get hashCode => Object.hash(phase, attempt, lastError);
}

/// The live path one embedded-dial session is riding, as the Go bridge pushes
/// it. [rtt] is the candidate path's measured latency; it is zero when the route
/// carries no measurement (the central relay).
class TunnelRoute {
  const TunnelRoute({
    required this.kind,
    required this.rtt,
    this.link = TunnelLink.unknown,
    this.reconnect,
  });

  final String kind;
  final Duration rtt;

  /// The resume transport's link state. It is part of this value's identity so
  /// a link-only change (same kind, same RTT) still notifies the listener.
  final TunnelLink link;

  /// Lightweight reconnect diagnostics while [link] is [TunnelLink.down].
  final TunnelReconnectInfo? reconnect;

  /// Whether the engine has detached the transport and is redialing. The
  /// session is intact while this is true, so the UI shows "reconnecting"
  /// rather than a disconnect.
  bool get linkDown => link == TunnelLink.down;

  @override
  bool operator ==(Object other) =>
      other is TunnelRoute &&
      other.kind == kind &&
      other.rtt == rtt &&
      other.link == link &&
      other.reconnect == reconnect;

  @override
  int get hashCode => Object.hash(kind, rtt, link, reconnect);
}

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

/// Terminal event pushed once after Go's `dial.Run` exits (strictly after the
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
