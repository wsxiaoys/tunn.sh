import 'package:tunn_app/features/room/domain/ping_result.dart';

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
