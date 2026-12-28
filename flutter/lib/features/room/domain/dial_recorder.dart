import 'package:flutter/foundation.dart';

/// Maximum number of timeline events retained in memory during long loop runs.
const int maxDialRecorderEvents = 1000;

/// Parsed launch options from a `tunn://network-diagnostic` deep link.
@immutable
class NetworkDiagnosticDeepLink {
  const NetworkDiagnosticDeepLink({
    this.autoStart = false,
    this.holdDuration,
    this.loop,
    this.autoShareFeedback,
  });

  final bool autoStart;
  final Duration? holdDuration;
  final bool? loop;
  final bool? autoShareFeedback;
}

/// Parses a `tunn://network-diagnostic` deep link (case-insensitive
/// scheme/host, optional trailing slash).
///
/// Supported query parameters:
/// - `start`: `1` or `true` to auto-start recording on open (default `false`)
/// - `hold`: integer seconds clamped to `5..300`
/// - `loop`: `1|true|0|false`
/// - `share`: `1|true|0|false`
NetworkDiagnosticDeepLink? parseNetworkDiagnosticDeepLink(String rawUrl) {
  final trimmed = rawUrl.trim();
  if (trimmed.isEmpty) return null;
  final uri = Uri.tryParse(trimmed);
  if (uri == null) return null;

  final scheme = uri.scheme.toLowerCase();
  final host = uri.host.toLowerCase();
  final path = uri.path.toLowerCase();
  if (scheme != 'tunn' ||
      host != 'network-diagnostic' ||
      (path.isNotEmpty && path != '/')) {
    return null;
  }

  final Map<String, String> params;
  try {
    params = uri.queryParameters;
  } on FormatException {
    return null;
  }
  final holdSeconds = int.tryParse(params['hold']?.trim() ?? '');
  final holdDuration = holdSeconds != null
      ? Duration(seconds: holdSeconds.clamp(5, 300))
      : null;

  return NetworkDiagnosticDeepLink(
    autoStart: _parseBoolQuery(params['start']) ?? false,
    holdDuration: holdDuration,
    loop: _parseBoolQuery(params['loop']),
    autoShareFeedback: _parseBoolQuery(params['share']),
  );
}

bool? _parseBoolQuery(String? raw) {
  if (raw == null) return null;
  return switch (raw.trim().toLowerCase()) {
    '1' || 'true' => true,
    '0' || 'false' => false,
    _ => null,
  };
}

/// Current execution phase of a dial recorder pass.
enum DialRecorderPhase {
  idle,
  netcheck,
  pinging,
  holding,
  submitting,
  done,
  failed,
}

/// One timestamped diagnostic entry in the dial recorder's live timeline.
@immutable
class DialRecorderEvent {
  const DialRecorderEvent({
    required this.timestamp,
    required this.message,
    this.node,
    this.routeKind,
    this.rttMs,
  });

  final DateTime timestamp;
  final String message;
  final String? node;
  final String? routeKind;
  final int? rttMs;

  /// Formats this event as a single monospace diagnostic line (`HH:MM:SS.mmm ...`).
  String formatLine() {
    final hh = timestamp.hour.toString().padLeft(2, '0');
    final mm = timestamp.minute.toString().padLeft(2, '0');
    final ss = timestamp.second.toString().padLeft(2, '0');
    final ms = timestamp.millisecond.toString().padLeft(3, '0');
    return '$hh:$mm:$ss.$ms $message';
  }
}

/// Diagnostic payload produced by a dial recorder pass, handed off to the app
/// layer for redaction and feedback submission.
@immutable
class DialRecorderFeedbackPayload {
  const DialRecorderFeedbackPayload({
    required this.message,
    required this.diagnostics,
    this.knownNodes = const <String>[],
    this.debugLogFileName,
    this.debugLogContent,
    this.dialProbeRounds,
  });

  final String message;
  final String diagnostics;
  final List<String> knownNodes;
  final String? debugLogFileName;
  final String? debugLogContent;
  final int? dialProbeRounds;
}

/// Callback supplied by the app layer to redact and upload a
/// [DialRecorderFeedbackPayload].
typedef DialRecorderFeedbackSubmitter =
    Future<void> Function(DialRecorderFeedbackPayload payload);
