import 'dart:async';
import 'dart:collection';

import 'package:tunn_app/features/terminal/domain/compose_draft_repository.dart';

const int defaultMaxComposeDraftEntries = 30;
const int defaultMaxComposeDraftBytes = 8 * 1024;
const Duration defaultComposeDraftDebounce = Duration(milliseconds: 300);

/// Holds per-(node, tab) terminal compose drafts in memory with bounded LRU
/// eviction, per-entry UTF-8 byte capping, and debounced persistence via
/// [ComposeDraftRepository].
class ComposeDraftStore {
  ComposeDraftStore({
    ComposeDraftRepository? repository,
    this.maxEntries = defaultMaxComposeDraftEntries,
    this.maxEntryBytes = defaultMaxComposeDraftBytes,
    this.debounceDuration = defaultComposeDraftDebounce,
  }) : _repository = repository,
       _loaded = repository == null;

  final ComposeDraftRepository? _repository;
  final int maxEntries;
  final int maxEntryBytes;
  final Duration debounceDuration;

  final LinkedHashMap<String, String> _drafts = LinkedHashMap<String, String>();
  final LinkedHashMap<String, String> _setBeforeLoad =
      LinkedHashMap<String, String>();
  final LinkedHashMap<String, String> _migratedBeforeLoad =
      LinkedHashMap<String, String>();
  final Set<String> _removedBeforeLoad = <String>{};
  final List<void Function()> _clearListeners = <void Function()>[];
  bool _clearedBeforeLoad = false;

  bool _loaded;
  Future<void>? _loadFuture;
  Future<void> _persistChain = Future<void>.value();
  Timer? _debounceTimer;
  bool _dirty = false;
  int _mutationVersion = 0;
  bool _disposed = false;

  bool get isLoaded => _loaded;

  Map<String, String> get drafts => Map<String, String>.unmodifiable(_drafts);

  void addClearListener(void Function() listener) {
    if (!_clearListeners.contains(listener)) {
      _clearListeners.add(listener);
    }
  }

  void removeClearListener(void Function() listener) {
    _clearListeners.remove(listener);
  }

  /// Truncates [text] so its UTF-8 encoding does not exceed [maxBytes] without
  /// splitting multi-byte characters or UTF-16 surrogate pairs.
  static String truncateUtf8(String text, int maxBytes) {
    if (maxBytes <= 0 || text.isEmpty) {
      return '';
    }
    if (text.length * 4 <= maxBytes) {
      return text;
    }
    var bytes = 0;
    var codeUnits = 0;
    for (final rune in text.runes) {
      final runeBytes = rune <= 0x7F
          ? 1
          : rune <= 0x7FF
          ? 2
          : rune <= 0xFFFF
          ? 3
          : 4;
      if (bytes + runeBytes > maxBytes) {
        break;
      }
      bytes += runeBytes;
      codeUnits += rune > 0xFFFF ? 2 : 1;
    }
    return codeUnits == text.length ? text : text.substring(0, codeUnits);
  }

  /// Loads persisted drafts once, merging cleanly with any edits, removals, or
  /// clears that occurred before the load finished.
  Future<void> load() {
    if (_loaded) {
      return Future<void>.value();
    }
    return _loadFuture ??= _loadFromRepository();
  }

  Future<void> _loadFromRepository() async {
    final repo = _repository;
    if (repo == null) {
      _loaded = true;
      return;
    }
    Map<String, String> disk;
    try {
      disk = await repo.load();
    } catch (_) {
      disk = const <String, String>{};
    }
    var removedFromDisk = false;
    if (!_clearedBeforeLoad) {
      final merged = <String, String>{};
      for (final entry in disk.entries) {
        final key = entry.key;
        if (key.isEmpty) {
          continue;
        }
        if (_removedBeforeLoad.contains(key)) {
          removedFromDisk = true;
          continue;
        }
        if (_setBeforeLoad.containsKey(key)) {
          continue;
        }
        final clamped = truncateUtf8(entry.value, maxEntryBytes);
        if (clamped.trim().isEmpty) {
          continue;
        }
        merged.remove(key);
        merged[key] = clamped;
      }
      // Pre-load migrations only fill scopes that had no saved draft on disk,
      // so an existing persisted draft for the hydrated tab is never lost.
      for (final entry in _migratedBeforeLoad.entries) {
        if (!merged.containsKey(entry.key) &&
            !_setBeforeLoad.containsKey(entry.key)) {
          merged[entry.key] = entry.value;
        }
      }
      for (final entry in _setBeforeLoad.entries) {
        merged.remove(entry.key);
        merged[entry.key] = entry.value;
      }
      _drafts
        ..clear()
        ..addAll(merged);
      _evictOverflow();
    }
    _loaded = true;
    _clearedBeforeLoad = false;
    _setBeforeLoad.clear();
    _migratedBeforeLoad.clear();
    _removedBeforeLoad.clear();
    if (removedFromDisk && !_dirty) {
      _mutationVersion++;
      _dirty = true;
      if (!_disposed) {
        _scheduleDebounce();
      }
    }
  }

  /// Returns the current draft for [scopeKey], or null if none is stored.
  String? draftFor(String scopeKey) => _drafts[scopeKey];

  /// Sets or updates the draft for [scopeKey], preserving verbatim whitespace
  /// for non-blank content and deleting the entry when blank.
  void setDraft(String scopeKey, String text) {
    if (scopeKey.isEmpty || _disposed) {
      return;
    }
    final clamped = truncateUtf8(text, maxEntryBytes);
    if (clamped.trim().isEmpty) {
      removeDraft(scopeKey);
      return;
    }
    if (_loaded &&
        _drafts[scopeKey] == clamped &&
        _drafts.keys.last == scopeKey) {
      return;
    }
    _drafts.remove(scopeKey);
    _drafts[scopeKey] = clamped;
    _evictOverflow();
    if (!_loaded) {
      _removedBeforeLoad.remove(scopeKey);
      _migratedBeforeLoad.remove(scopeKey);
      _setBeforeLoad.remove(scopeKey);
      _setBeforeLoad[scopeKey] = clamped;
    }
    _markDirtyAndScheduleFlush();
  }

  /// Removes any stored draft for [scopeKey] and schedules a debounced persist.
  void removeDraft(String scopeKey) {
    if (scopeKey.isEmpty || _disposed) {
      return;
    }
    final existed = _drafts.remove(scopeKey) != null;
    if (!_loaded) {
      _setBeforeLoad.remove(scopeKey);
      _migratedBeforeLoad.remove(scopeKey);
      _removedBeforeLoad.add(scopeKey);
    }
    if (!existed) {
      return;
    }
    _markDirtyAndScheduleFlush();
  }

  /// Migrates an unsaved/temporary draft from [fromScopeKey] (e.g. `hostId:`)
  /// to [toScopeKey] (e.g. `hostId:tabId`) during initial tab hydration without
  /// overwriting an existing saved draft at [toScopeKey].
  bool migrateDraft({
    required String fromScopeKey,
    required String toScopeKey,
    String? liveText,
  }) {
    if (fromScopeKey.isEmpty ||
        toScopeKey.isEmpty ||
        fromScopeKey == toScopeKey ||
        _disposed) {
      return false;
    }
    if (_drafts.containsKey(toScopeKey)) {
      return false;
    }
    final candidate = liveText ?? _drafts[fromScopeKey] ?? '';
    final clamped = truncateUtf8(candidate, maxEntryBytes);
    if (clamped.trim().isEmpty) {
      removeDraft(fromScopeKey);
      return false;
    }
    _drafts.remove(fromScopeKey);
    _drafts[toScopeKey] = clamped;
    _evictOverflow();
    if (!_loaded) {
      _setBeforeLoad.remove(fromScopeKey);
      _migratedBeforeLoad.remove(fromScopeKey);
      _removedBeforeLoad.add(fromScopeKey);
      _removedBeforeLoad.remove(toScopeKey);
      _setBeforeLoad.remove(toScopeKey);
      _migratedBeforeLoad.remove(toScopeKey);
      _migratedBeforeLoad[toScopeKey] = clamped;
    }
    _markDirtyAndScheduleFlush();
    return true;
  }

  /// Removes [scopeKey] and flushes immediately to storage without waiting for
  /// the debounce window (used on Send / Insert without Enter).
  Future<void> deleteImmediately(String scopeKey) {
    if (scopeKey.isEmpty || _disposed) {
      return _persistChain;
    }
    final existed = _drafts.remove(scopeKey) != null;
    if (!_loaded) {
      _setBeforeLoad.remove(scopeKey);
      _migratedBeforeLoad.remove(scopeKey);
      _removedBeforeLoad.add(scopeKey);
    }
    if (!existed && _loaded && !_dirty) {
      return _persistChain;
    }
    _mutationVersion++;
    _dirty = true;
    _cancelDebounce();
    return flush();
  }

  /// Cancels any pending debounce timer and writes dirty state to storage on a
  /// serialized FIFO queue. If storage has not been loaded yet, loads first so
  /// unrelated persisted entries are never overwritten.
  Future<void> flush() {
    _cancelDebounce();
    final repo = _repository;
    if (repo == null) {
      _dirty = false;
      return Future<void>.value();
    }
    if (!_dirty && (_loaded || _removedBeforeLoad.isEmpty)) {
      return _persistChain;
    }
    return _enqueuePersist(() async {
      if (!_loaded) {
        await load();
        _cancelDebounce();
      }
      if (!_dirty) {
        return;
      }
      final versionAtStart = _mutationVersion;
      final snapshot = LinkedHashMap<String, String>.from(_drafts);
      await repo.save(snapshot);
      if (_mutationVersion == versionAtStart) {
        _dirty = false;
      }
    });
  }

  /// Clears all drafts from memory and storage, cancelling any pending
  /// debounced write.
  Future<void> clear() {
    _cancelDebounce();
    _drafts.clear();
    if (!_loaded) {
      _clearedBeforeLoad = true;
      _setBeforeLoad.clear();
      _migratedBeforeLoad.clear();
      _removedBeforeLoad.clear();
    }
    _mutationVersion++;
    _dirty = false;
    for (final listener in List<void Function()>.of(_clearListeners)) {
      listener();
    }
    final repo = _repository;
    if (repo == null) {
      return Future<void>.value();
    }
    return _enqueuePersist(repo.clear);
  }

  void dispose() {
    if (_disposed) {
      return;
    }
    _clearListeners.clear();
    if (_dirty || (!_loaded && _removedBeforeLoad.isNotEmpty)) {
      unawaited(
        flush().then<void>((_) {}, onError: (Object _, StackTrace _) {}),
      );
    } else {
      _cancelDebounce();
    }
    _disposed = true;
  }

  void _evictOverflow() {
    final cap = maxEntries < 0 ? 0 : maxEntries;
    while (_drafts.length > cap) {
      _drafts.remove(_drafts.keys.first);
    }
  }

  void _markDirtyAndScheduleFlush() {
    _mutationVersion++;
    _dirty = true;
    _scheduleDebounce();
  }

  void _scheduleDebounce() {
    _cancelDebounce();
    if (_repository == null) {
      return;
    }
    _debounceTimer = Timer(debounceDuration, () {
      _debounceTimer = null;
      unawaited(
        flush().then<void>((_) {}, onError: (Object _, StackTrace _) {}),
      );
    });
  }

  void _cancelDebounce() {
    _debounceTimer?.cancel();
    _debounceTimer = null;
  }

  Future<void> _enqueuePersist(Future<void> Function() action) {
    final result = _persistChain.then((_) => action());
    _persistChain = result.then<void>(
      (_) {},
      onError: (Object _, StackTrace _) {},
    );
    return result;
  }
}
