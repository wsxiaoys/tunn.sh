/// Persistence contract for per-room Inbox acknowledgement maps
/// (`"${node}:${tab}" -> since`).
abstract interface class InboxAckRepository {
  /// Loads the persisted ack map for [roomId], or an empty map when absent.
  Future<Map<String, String>> load(String roomId);

  /// Persists [ackedSince] for [roomId]. Saving an empty map removes the room's
  /// entry so unused rooms do not linger in local storage.
  Future<void> save(String roomId, Map<String, String> ackedSince);
}
