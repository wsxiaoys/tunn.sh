import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/push/domain/live_activity_preferences.dart';

/// Persisted preference key for the opt-in Live Activity / Live Status feature.
const String liveActivityEnabledKvKey = 'live_activity_enabled';

/// [LiveActivityPreferences] backed by a [KvStore].
class KvLiveActivityPreferences implements LiveActivityPreferences {
  const KvLiveActivityPreferences(this._kvStore);

  final KvStore _kvStore;

  @override
  Future<bool> readEnabled() async {
    return await _kvStore.read(liveActivityEnabledKvKey) == 'true';
  }

  @override
  Future<void> writeEnabled(bool enabled) {
    return _kvStore.write(
      liveActivityEnabledKvKey,
      enabled ? 'true' : 'false',
    );
  }

  @override
  Future<void> clear() => _kvStore.delete(liveActivityEnabledKvKey);
}
