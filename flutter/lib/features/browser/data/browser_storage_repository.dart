import 'dart:convert';

import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';

export 'package:tunn_app/features/browser/domain/browser_storage.dart';

/// Persists the Browser's bookmarks and recent URLs in a [KvStore].
///
/// Both lists live under one JSON string each, so a read is a single store
/// lookup. Anything unreadable (a missing key, a truncated write, a value of
/// the wrong shape) loads as an empty list rather than throwing — the Browser
/// starts empty instead of failing to open.
class BrowserStorageRepository implements BrowserStorage {
  const BrowserStorageRepository(
    this._storage, {
    this.maxRecent = defaultBrowserMaxRecent,
    this.maxPersistedTabs = defaultBrowserMaxPersistedTabs,
  });

  static const String bookmarksKey = 'tunn.browser_bookmarks.v1';
  static const String recentsKey = 'tunn.browser_recents.v1';
  static const String tabsKey = 'tunn.browser_tabs.v1';

  final KvStore _storage;

  @override
  final int maxRecent;

  @override
  final int maxPersistedTabs;

  @override
  Future<List<BrowserBookmark>> loadBookmarks() async {
    final seen = <String>{};
    final bookmarks = <BrowserBookmark>[];
    for (final entry in _decodeList(await _storage.read(bookmarksKey))) {
      final bookmark = BrowserBookmark.tryParse(entry);
      if (bookmark == null || !seen.add(bookmark.url)) {
        continue;
      }
      bookmarks.add(bookmark);
    }
    return bookmarks;
  }

  @override
  Future<void> saveBookmarks(List<BrowserBookmark> bookmarks) => _storage.write(
    bookmarksKey,
    jsonEncode([for (final bookmark in bookmarks) bookmark.toJson()]),
  );

  @override
  Future<List<String>> loadRecents() async {
    final recents = <String>[];
    for (final entry in _decodeList(await _storage.read(recentsKey))) {
      if (entry is! String || entry.trim().isEmpty) {
        continue;
      }
      if (!recents.contains(entry)) {
        recents.add(entry);
      }
      if (recents.length == maxRecent) {
        break;
      }
    }
    return recents;
  }

  @override
  Future<void> saveRecents(List<String> recents) => _storage.write(
    recentsKey,
    jsonEncode(recents.take(maxRecent).toList()),
  );

  @override
  Future<BrowserTabSession> loadTabSession() async {
    final decoded = _decodeObject(await _storage.read(tabsKey));
    if (decoded == null) {
      return BrowserTabSession.empty;
    }
    final urls = _cleanUrls(decoded['urls']);
    final index = decoded['activeIndex'];
    return BrowserTabSession(
      urls: urls,
      activeIndex: _clampIndex(index is int ? index : 0, urls.length),
    );
  }

  @override
  Future<void> saveTabSession(BrowserTabSession session) {
    final urls = _cleanUrls(session.urls);
    return _storage.write(
      tabsKey,
      jsonEncode(<String, Object?>{
        'urls': urls,
        'activeIndex': _clampIndex(session.activeIndex, urls.length),
      }),
    );
  }

  /// The non-blank string URLs in [raw], capped at [maxPersistedTabs].
  List<String> _cleanUrls(Object? raw) {
    final urls = <String>[];
    if (raw is List) {
      for (final entry in raw) {
        if (entry is! String || entry.trim().isEmpty) {
          continue;
        }
        urls.add(entry);
        if (urls.length == maxPersistedTabs) {
          break;
        }
      }
    }
    return urls;
  }

  /// [index] clamped into `0..length - 1`, or 0 when there are no entries.
  static int _clampIndex(int index, int length) =>
      length == 0 ? 0 : index.clamp(0, length - 1);

  /// The decoded JSON object behind [raw], or null when it is missing, blank,
  /// unparseable, or not an object.
  static Map<Object?, Object?>? _decodeObject(String? raw) {
    if (raw == null || raw.trim().isEmpty) {
      return null;
    }
    try {
      final decoded = jsonDecode(raw);
      return decoded is Map ? decoded : null;
    } catch (_) {
      return null;
    }
  }

  static List<Object?> _decodeList(String? raw) {
    if (raw == null || raw.trim().isEmpty) {
      return const <Object?>[];
    }
    try {
      final decoded = jsonDecode(raw);
      return decoded is List ? decoded : const <Object?>[];
    } catch (_) {
      return const <Object?>[];
    }
  }
}
