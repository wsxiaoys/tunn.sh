import 'dart:convert';

import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';

/// Persists per-room Inbox reminder entries (`roomId -> List<InboxEntry>`)
/// in a [KvStore].
///
/// Anything unreadable (missing key, malformed JSON, wrong value types) loads
/// as an empty list rather than throwing.
class KvInboxRepository implements InboxRepository {
  const KvInboxRepository(this._storage);

  static const String storageKey = 'tunn.inbox.v3';

  final KvStore _storage;

  /// Loads the persisted Inbox entries for [roomId], or an empty list when
  /// absent.
  @override
  Future<List<InboxEntry>> load(String roomId) async {
    if (roomId.isEmpty) return const <InboxEntry>[];
    final all = _decodeAll(await _storage.read(storageKey));
    final entries = all[roomId];
    return entries == null
        ? const <InboxEntry>[]
        : List<InboxEntry>.unmodifiable(entries);
  }

  /// Persists [entries] for [roomId]. Saving an empty list removes the room's
  /// entry so unused rooms do not linger in local storage.
  @override
  Future<void> save(String roomId, List<InboxEntry> entries) async {
    if (roomId.isEmpty) return;
    final all = _decodeAll(await _storage.read(storageKey));
    if (entries.isEmpty) {
      all.remove(roomId);
    } else {
      all[roomId] = List<InboxEntry>.from(entries);
    }
    if (all.isEmpty) {
      await _storage.delete(storageKey);
    } else {
      final encoded = <String, Object?>{
        for (final pair in all.entries)
          pair.key: [for (final entry in pair.value) entry.toJson()],
      };
      await _storage.write(storageKey, jsonEncode(encoded));
    }
  }

  static Map<String, List<InboxEntry>> _decodeAll(String? raw) {
    if (raw == null || raw.trim().isEmpty) {
      return <String, List<InboxEntry>>{};
    }
    try {
      final decoded = jsonDecode(raw);
      if (decoded is! Map) {
        return <String, List<InboxEntry>>{};
      }
      final result = <String, List<InboxEntry>>{};
      for (final roomEntry in decoded.entries) {
        final roomId = roomEntry.key;
        final roomValue = roomEntry.value;
        if (roomId is! String || roomId.isEmpty || roomValue is! List) {
          continue;
        }
        final entries = <InboxEntry>[];
        for (final rawItem in roomValue) {
          final parsed = InboxEntry.fromJson(rawItem);
          if (parsed != null) {
            entries.add(parsed);
          }
        }
        if (entries.isNotEmpty) {
          result[roomId] = entries;
        }
      }
      return result;
    } catch (_) {
      return <String, List<InboxEntry>>{};
    }
  }
}
