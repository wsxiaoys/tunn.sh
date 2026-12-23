/// The route-kind vocabulary the Go dial engine assigns to a winning path
/// (`internal/x/link/Route.Kind`). It is the single source of truth the UI maps to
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
    this.amp = false,
    this.link = TunnelLink.unknown,
    this.reconnect,
  });

  final String kind;
  final Duration rtt;

  /// Whether a [TunnelRouteKind.peerRelay] route is riding an amp relay.
  final bool amp;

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
      other.amp == amp &&
      other.link == link &&
      other.reconnect == reconnect;

  @override
  int get hashCode => Object.hash(kind, rtt, amp, link, reconnect);
}
