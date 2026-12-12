import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/native/tunn_ffi_worker.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';

/// The real probe: it runs `tunn_ping` on the shared FFI worker isolate pool,
/// which blocks up to ~25s (it probes all four routes over the in-process relay
/// client). Running it in a background worker keeps the UI thread responsive;
/// the result is parsed on the main isolate. There is no fallback: a build
/// without the engine reports the bridge as unavailable.
class IsolatePingProbe implements PingProbe {
  const IsolatePingProbe();

  @override
  Future<PingResult> run({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) async {
    final raw = await _isolatePing(
      relay: relay,
      target: target,
      user: user,
      keyPem: keyPem,
      relayHostKey: relayHostKey,
    );
    return parsePingReply(raw);
  }
}

Future<String> _isolatePing({
  required String relay,
  required String target,
  required String user,
  required String keyPem,
  required String relayHostKey,
}) {
  return TunnFfiWorkerPool.instance.run((native) {
    final dial = native?.dial;
    if (dial == null) {
      return '{"error":"the tunn dial bridge is unavailable"}';
    }
    return dial.ping(
      relay: relay,
      target: target,
      user: user,
      keyPem: keyPem,
      relayHostKey: relayHostKey,
    );
  });
}

/// Parses a raw `tunn_ping` reply, throwing [AppFailure] with the bridge's own
/// error for an `{"error":...}` reply and a clear message for a malformed one.
PingResult parsePingReply(String raw) {
  final error = PingResult.errorOf(raw);
  if (error != null) {
    throw AppFailure(error);
  }
  final result = PingResult.tryParse(raw);
  if (result == null) {
    throw const AppFailure('The ping returned no result.');
  }
  return result;
}
