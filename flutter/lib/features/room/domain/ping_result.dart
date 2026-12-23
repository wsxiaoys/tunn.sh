import 'dart:convert';

/// The four routes `tunn ping` measures, in the order it reports them: a LAN
/// direct path, a WAN hole punch, an in-room Peer Relay, and the relay itself.
const pingRoutes = <String>['direct-lan', 'direct-wan', 'peer-relay', 'relay'];

/// A route outcome's status, as `internal/device/ping` names it.
abstract final class PingRouteStatus {
  static const ok = 'ok';
  static const skipped = 'skipped';
  static const failed = 'failed';
}

/// One route's outcome — the client-side twin of `internal/device/ping.RouteResult`'s
/// JSON. The RTT values are milliseconds; a field the route did not report
/// (a skipped route has no RTT) parses as 0 / "".
class PingRouteResult {
  const PingRouteResult({
    required this.route,
    required this.status,
    this.amp = false,
    this.detail = '',
    this.count = 0,
    this.lost = 0,
    this.minMs = 0,
    this.avgMs = 0,
    this.p95Ms = 0,
    this.connectMs = 0,
    this.error = '',
  });

  /// `direct-lan`, `direct-wan`, `peer-relay`, or `relay`.
  final String route;

  /// Whether a `peer-relay` route won via an amp relay.
  final bool amp;

  /// User-facing route label: `amp` when a `peer-relay` route is an amp relay,
  /// otherwise [route].
  String get displayRoute => (route == 'peer-relay' && amp) ? 'amp' : route;

  /// `ok`, `skipped`, or `failed`.
  final String status;

  /// The winning endpoint (a candidate, `via <R>`) for an ok route, or the
  /// skip/failure reason otherwise.
  final String detail;

  /// Echo probes that returned.
  final int count;

  /// Echo probes that did not return.
  final int lost;

  final double minMs;
  final double avgMs;
  final double p95Ms;

  /// How long establishing the route's session took (dial + preface); 0 for a
  /// route skipped before a session was attempted.
  final double connectMs;

  /// A failure detail repeated for a machine consumer.
  final String error;

  bool get isOk => status == PingRouteStatus.ok;

  /// Probes sent: the ones that returned plus the ones lost.
  int get sent => count + lost;

  static PingRouteResult? _fromJson(Object? json) {
    if (json is! Map) return null;
    final route = json['route'];
    if (route is! String || route.isEmpty) return null;
    return PingRouteResult(
      route: route,
      status: _string(json['status']),
      amp: json['amp'] == true,
      detail: _string(json['detail']),
      count: _int(json['count']),
      lost: _int(json['lost']),
      minMs: _double(json['min_ms']),
      avgMs: _double(json['avg_ms']),
      p95Ms: _double(json['p95_ms']),
      connectMs: _double(json['connect_ms']),
      error: _string(json['error']),
    );
  }
}

/// One whole `tunn ping` comparison — the client-side twin of
/// `internal/device/ping.PingResult`'s JSON.
class PingResult {
  const PingResult({
    required this.target,
    required this.routes,
    required this.verdict,
    this.callerNat = '',
    this.nodeNat = '',
    this.region = '',
  });

  final String target;

  /// This device's NAT class as the ping measured it, "" when unknown.
  final String callerNat;

  /// The node's NAT class, "" when unknown.
  final String nodeNat;

  /// The relay region the ping landed on, "" when unreported.
  final String region;

  final List<PingRouteResult> routes;

  /// The one-line conclusion (`fastest: direct-lan (…)` or `no route: …`).
  final String verdict;

  /// The route that answered fastest (lowest min RTT, matching the verdict),
  /// or null when nothing answered.
  PingRouteResult? get best {
    PingRouteResult? fastest;
    for (final route in routes) {
      if (!route.isOk) continue;
      if (fastest == null || route.minMs < fastest.minMs) {
        fastest = route;
      }
    }
    return fastest;
  }

  /// The outcome for [route], or null when the reply did not carry it.
  PingRouteResult? routeNamed(String route) {
    for (final r in routes) {
      if (r.route == route) return r;
    }
    return null;
  }

  /// Parses one already-isolated JSON object. Throws [FormatException] when
  /// the object is an error envelope or missing required fields (`target`,
  /// `routes`); use [tryParse] for the tolerant string path.
  factory PingResult.fromJson(Map<String, Object?> json) {
    if (json['error'] != null) {
      throw const FormatException('ping result: error object');
    }
    final target = json['target'];
    final routes = json['routes'];
    if (target is! String || routes is! List) {
      throw const FormatException('ping result: missing target or routes');
    }
    return PingResult(
      target: target,
      callerNat: _string(json['caller_nat']),
      nodeNat: _string(json['node_nat']),
      region: _string(json['region']),
      routes: routes
          .map(PingRouteResult._fromJson)
          .whereType<PingRouteResult>()
          .toList(growable: false),
      verdict: _string(json['verdict']),
    );
  }

  /// Parses the JSON `tunn_ping` returns. Returns null on a malformed reply or
  /// an error object; use [errorOf] to read the bridge's error message.
  static PingResult? tryParse(String json) {
    final decoded = _decode(json);
    if (decoded is! Map) {
      return null;
    }
    try {
      return PingResult.fromJson(decoded.cast<String, Object?>());
    } on FormatException {
      return null;
    }
  }

  /// The bridge's `{"error":"..."}` message, or null when [json] is not an
  /// error object (a result, or malformed JSON).
  static String? errorOf(String json) {
    final decoded = _decode(json);
    if (decoded is! Map) return null;
    final error = decoded['error'];
    if (error is String && error.isNotEmpty) return error;
    return null;
  }

  static Object? _decode(String json) {
    try {
      return jsonDecode(json);
    } on FormatException {
      return null;
    }
  }
}

String _string(Object? value) => value is String ? value : '';

int _int(Object? value) => value is num ? value.round() : 0;

double _double(Object? value) => value is num ? value.toDouble() : 0;
