abstract interface class ComposeDraftRepository {
  /// Loads persisted compose drafts ordered from least-recently-used to
  /// most-recently-used. Corrupt or missing storage returns an empty map.
  Future<Map<String, String>> load();

  /// Persists [drafts] (ordered oldest -> newest). Saving an empty map removes
  /// the storage key.
  Future<void> save(Map<String, String> drafts);

  /// Removes all persisted compose drafts.
  Future<void> clear();
}
