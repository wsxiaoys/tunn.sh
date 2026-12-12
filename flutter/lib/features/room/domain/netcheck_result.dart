import 'dart:convert';

/// The local NAT / edge state `tunn netcheck` reports — the client-side twin of
/// `internal/netcheck.Result`'s JSON. Parsing is tolerant: a field the check did
/// not report (or could not measure) falls back to a safe default, so a partial
/// report still renders.
class NetcheckResult {
  const NetcheckResult({
    required this.nat,
    required this.external,
    required this.relayRtt,
    required this.relayRegion,
    this.notes = const [],
  });

  /// The NAT class the dual-STUN check measured (e.g. a cone or symmetric
  /// classification); "" when it could not classify the network.
  final String nat;

  /// The check socket's mapped external endpoint (`ip:port`), "" when unknown.
  final String external;

  /// The relay edge's TCP round-trip, null when the probe failed.
  final Duration? relayRtt;

  /// The relay edge's landing region (e.g. "sjc"), "" when the edge did not
  /// report one.
  final String relayRegion;

  /// Per-leg STUN observations (one informational line per leg, success
  /// included) plus any reasons a step could not complete.
  final List<String> notes;

  /// Parses one already-isolated JSON object. Throws [FormatException] when
  /// the object is an error envelope (`{"error": ...}`); use [tryParse] for
  /// the tolerant string path.
  factory NetcheckResult.fromJson(Map<String, Object?> json) {
    if (json['error'] != null) {
      throw const FormatException('netcheck result: error object');
    }
    final relay = json['relay'];
    final relayMap = relay is Map ? relay : const <Object?, Object?>{};
    final rttMs = relayMap['rtt_ms'];
    final rawNotes = json['notes'];
    final notes = rawNotes is List
        ? rawNotes.whereType<String>().toList(growable: false)
        : const <String>[];
    final nat = json['nat'];
    final external = json['external'];
    final region = relayMap['region'];
    return NetcheckResult(
      nat: nat is String ? nat : '',
      external: external is String ? external : '',
      relayRtt: rttMs is num && rttMs > 0
          ? Duration(milliseconds: rttMs.round())
          : null,
      relayRegion: region is String ? region : '',
      notes: notes,
    );
  }

  /// Parses the JSON `tunn_netcheck` returns. Returns null on a malformed reply
  /// or an error object (so the caller can surface a failure instead of an empty
  /// row).
  static NetcheckResult? tryParse(String json) {
    final Object? decoded;
    try {
      decoded = jsonDecode(json);
    } on FormatException {
      return null;
    }
    if (decoded is! Map) {
      return null;
    }
    try {
      return NetcheckResult.fromJson(decoded.cast<String, Object?>());
    } on FormatException {
      return null;
    }
  }
}
