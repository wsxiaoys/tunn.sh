import 'dart:convert';

import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/features/alerts/domain/alert_prefs.dart';

/// Persisted alert settings: whether offline push is enabled and the user's
/// [AlertPrefs].
class AlertSettings {
  const AlertSettings({
    this.enabled = false,
    this.prefs = const AlertPrefs(),
  });

  final bool enabled;
  final AlertPrefs prefs;

  AlertSettings copyWith({bool? enabled, AlertPrefs? prefs}) => AlertSettings(
    enabled: enabled ?? this.enabled,
    prefs: prefs ?? this.prefs,
  );
}

/// Persists [AlertSettings] in [KvStore] alongside other non-secret
/// preferences.
class AlertPrefsRepository {
  AlertPrefsRepository(this._store);

  static const _key = 'alerts.settings.v1';

  final KvStore _store;

  Future<AlertSettings> load() async {
    final raw = await _store.read(_key);
    if (raw == null || raw.isEmpty) {
      return const AlertSettings();
    }
    try {
      final decoded = jsonDecode(raw);
      if (decoded is! Map) {
        return const AlertSettings();
      }
      final map = decoded.cast<String, Object?>();
      final rawPrefs = map['prefs'];
      return AlertSettings(
        enabled: map['enabled'] == true,
        prefs: rawPrefs is Map
            ? AlertPrefs.fromJson(rawPrefs.cast<String, Object?>())
            : const AlertPrefs(),
      );
    } on FormatException {
      return const AlertSettings();
    }
  }

  Future<void> save(AlertSettings settings) async {
    await _store.write(
      _key,
      jsonEncode({
        'enabled': settings.enabled,
        'prefs': settings.prefs.toJson(),
      }),
    );
  }
}
