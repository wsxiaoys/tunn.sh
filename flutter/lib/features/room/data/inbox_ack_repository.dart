import 'dart:convert';

import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/features/room/domain/inbox_ack_repository.dart';

/// Persists per-room Inbox acknowledgement maps (`"${node}:${tab}" -> since`)
/// in a [KvStore].
///
/// Anything unreadable (missing key, malformed JSON, wrong value types) loads
/// as an empty map rather than throwing.
class KvInboxAckRepository implements InboxAckRepository {
  const KvInboxAckRepository(this._storage);

  static const String acksKey = 'tunn.inbox_acks.v1';

  final KvStore _storage;

  /// Loads the persisted ack map for [roomId], or an empty map when absent.
  @override
  Future<Map<String, String>> load(String roomId) async {
    if (roomId.isEmpty) return <String, String>{};
    final all = _decodeAll(await _storage.read(acksKey));
    final roomAcks = all[roomId];
    return roomAcks == null ? <String, String>{} : Map<String, String>.from(roomAcks);
  }

  /// Persists [ackedSince] for [roomId]. Saving an empty map removes the room's
  /// entry so unused rooms do not linger in local storage.
  @override
  Future<void> save(String roomId, Map<String, String> ackedSince) async {
    if (roomId.isEmpty) return;
    final all = _decodeAll(await _storage.read(acksKey));
    if (ackedSince.isEmpty) {
      all.remove(roomId);
    } else {
      all[roomId] = Map<String, String>.from(ackedSince);
    }
    if (all.isEmpty) {
      await _storage.delete(acksKey);
    } else {
      await _storage.write(acksKey, jsonEncode(all));
    }
  }

  static Map<String, Map<String, String>> _decodeAll(String? raw) {
    if (raw == null || raw.trim().isEmpty) {
      return <String, Map<String, String>>{};
    }
    try {
      final decoded = jsonDecode(raw);
      if (decoded is! Map) {
        return <String, Map<String, String>>{};
      }
      final result = <String, Map<String, String>>{};
      for (final roomEntry in decoded.entries) {
        final roomId = roomEntry.key;
        final roomValue = roomEntry.value;
        if (roomId is! String || roomId.isEmpty || roomValue is! Map) {
          continue;
        }
        final acks = <String, String>{};
        for (final entry in roomValue.entries) {
          if (entry.key is String && entry.value is String) {
            acks[entry.key as String] = entry.value as String;
          }
        }
        if (acks.isNotEmpty) {
          result[roomId] = acks;
        }
      }
      return result;
    } catch (_) {
      return <String, Map<String, String>>{};
    }
  }
}
