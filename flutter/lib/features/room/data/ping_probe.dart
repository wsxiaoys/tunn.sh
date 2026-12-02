import 'dart:isolate';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/room/domain/ping_result.dart';
import 'package:conduit/features/terminal/data/tunn_dial_library.dart';

/// Runs the `tunn ping` four-route RTT diagnostic against one node. It is a
/// seam so a test — or a build without the embedded engine — can stand in for
/// the real isolate probe.
abstract interface class PingProbe {
  Future<PingResult> run({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  });
}

/// The real probe: it loads the embedded engine inside a background isolate and
/// calls `tunn_ping`, which blocks up to ~25s (it probes all four routes over
/// the in-process relay client). Running it in an isolate keeps the UI thread
/// responsive; the result is parsed on the main isolate. There is no fallback:
/// a build without the engine reports the bridge as unavailable.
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
    final raw = await Isolate.run(() {
      final library = TunnDialLibrary.tryLoad();
      if (library == null) {
        return '{"error":"the tunn dial bridge is unavailable"}';
      }
      return library.ping(
        relay: relay,
        target: target,
        user: user,
        keyPem: keyPem,
        relayHostKey: relayHostKey,
      );
    });
    return parsePingReply(raw);
  }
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
