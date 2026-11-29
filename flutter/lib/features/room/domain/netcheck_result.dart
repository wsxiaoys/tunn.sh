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

  /// Reasons a step could not complete, shown as context when the report is
  /// partial.
  final List<String> notes;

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
    if (decoded is! Map || decoded['error'] != null) {
      return null;
    }
    final relay = decoded['relay'];
    final relayMap = relay is Map ? relay : const <String, Object?>{};
    final rttMs = relayMap['rtt_ms'];
    final notes = (decoded['notes'] as List? ?? const [])
        .whereType<String>()
        .toList(growable: false);
    return NetcheckResult(
      nat: decoded['nat'] as String? ?? '',
      external: decoded['external'] as String? ?? '',
      relayRtt: rttMs is num && rttMs > 0
          ? Duration(milliseconds: rttMs.round())
          : null,
      relayRegion: relayMap['region'] as String? ?? '',
      notes: notes,
    );
  }
}
