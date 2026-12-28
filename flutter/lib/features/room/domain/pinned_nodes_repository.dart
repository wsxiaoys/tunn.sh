/// Per-room persistence boundary for user-pinned node names on the Room tab.
abstract interface class PinnedNodesRepository {
  /// Loads the pinned node names for [roomId].
  Future<Set<String>> load(String roomId);

  /// Saves the pinned node names for [roomId].
  Future<void> save(String roomId, Set<String> nodeNames);
}
