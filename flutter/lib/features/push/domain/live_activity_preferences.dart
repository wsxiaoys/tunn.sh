/// Persists the user's preference for Live Activity / Live Status (enabled by
/// default unless explicitly disabled).
abstract interface class LiveActivityPreferences {
  Future<bool> readEnabled();

  Future<void> writeEnabled(bool enabled);

  Future<void> clear();
}
