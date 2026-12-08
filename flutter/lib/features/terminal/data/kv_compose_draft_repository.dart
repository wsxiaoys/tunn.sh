import 'dart:convert';

import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_repository.dart';

/// Persists terminal compose drafts (`scopeKey -> draftText`) as a single JSON
/// map in a [KvStore], preserving insertion order (oldest -> newest).
///
/// Anything unreadable (missing key, malformed JSON, wrong value types) loads
/// as an empty map rather than throwing.
class KvComposeDraftRepository implements ComposeDraftRepository {
  const KvComposeDraftRepository(this._storage);

  static const String storageKey = 'tunn.terminal.compose_drafts.v1';

  final KvStore _storage;

  @override
  Future<Map<String, String>> load() async {
    final raw = await _storage.read(storageKey);
    if (raw == null || raw.trim().isEmpty) {
      return <String, String>{};
    }
    try {
      final decoded = jsonDecode(raw);
      if (decoded is! Map) {
        return <String, String>{};
      }
      final result = <String, String>{};
      for (final entry in decoded.entries) {
        final key = entry.key;
        final value = entry.value;
        if (key is! String ||
            key.isEmpty ||
            value is! String ||
            value.trim().isEmpty) {
          continue;
        }
        result[key] = value;
      }
      return result;
    } catch (_) {
      return <String, String>{};
    }
  }

  @override
  Future<void> save(Map<String, String> drafts) async {
    if (drafts.isEmpty) {
      await _storage.delete(storageKey);
      return;
    }
    await _storage.write(storageKey, jsonEncode(drafts));
  }

  @override
  Future<void> clear() async {
    await _storage.delete(storageKey);
  }
}
