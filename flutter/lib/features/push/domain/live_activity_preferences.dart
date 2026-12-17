/// Persists the user's opt-in preference for Live Activity / Live Status.
abstract interface class LiveActivityPreferences {
  Future<bool> readEnabled();

  Future<void> writeEnabled(bool enabled);

  Future<void> clear();
}
