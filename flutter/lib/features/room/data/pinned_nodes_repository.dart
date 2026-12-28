import 'dart:convert';

import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/room/domain/pinned_nodes_repository.dart';

/// Persists per-room pinned node names in a [KvStore] under a single JSON map.
class KvPinnedNodesRepository implements PinnedNodesRepository {
  const KvPinnedNodesRepository(this._storage);

  static const String storageKey = 'tunn.room_pinned_nodes.v1';

  final KvStore _storage;

  @override
  Future<Set<String>> load(String roomId) async {
    if (roomId.isEmpty) return <String>{};
    final map = await _readAll();
    final raw = map[roomId];
    if (raw is! List) return <String>{};
    return <String>{
      for (final item in raw)
        if (item is String && item.trim().isNotEmpty) item.trim(),
    };
  }

  @override
  Future<void> save(String roomId, Set<String> nodeNames) async {
    if (roomId.isEmpty) return;
    final map = await _readAll();
    final cleaned = <String>[
      for (final name in nodeNames)
        if (name.trim().isNotEmpty) name.trim(),
    ]..sort();
    if (cleaned.isEmpty) {
      map.remove(roomId);
    } else {
      map[roomId] = cleaned;
    }
    await _storage.write(storageKey, jsonEncode(map));
  }

  Future<Map<String, Object?>> _readAll() async {
    final raw = await _storage.read(storageKey);
    if (raw == null || raw.trim().isEmpty) {
      return <String, Object?>{};
    }
    try {
      final decoded = jsonDecode(raw);
      if (decoded is Map) {
        return decoded.cast<String, Object?>();
      }
    } catch (_) {
      // Corrupt data falls back to empty.
    }
    return <String, Object?>{};
  }
}
