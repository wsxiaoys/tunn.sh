import 'package:conduit/features/alerts/domain/alert_prefs.dart';

/// Optional offline-push control capability exposed by a live SSH terminal
/// session over `tunn.ctrl:0`. Kept separate from [SshTerminalSession] and
/// `SshSessionAux` so unrelated test doubles stay clean.
abstract interface class SshSessionPush {
  /// Uploads the device's APNs [token] and [prefs] to the node.
  Future<bool> registerPush(String token, AlertPrefs prefs);

  /// Sends a liveness/visibility heartbeat (`{"watching":…,"visible":…}`).
  Future<bool> sendHeartbeat({required String? watching, required bool visible});
}
