import 'dart:convert';

import 'package:conduit/core/storage/local_kv_store.dart';

/// How many recent URLs the Browser keeps.
const int defaultBrowserMaxRecent = 20;

/// A pinned Browser URL, kept across app restarts.
class BrowserBookmark {
  const BrowserBookmark({
    required this.url,
    required this.title,
    required this.createdAt,
  });

  /// The resolved URL this bookmark opens.
  final String url;

  /// The page title captured when it was pinned, falling back to [url] when the
  /// tab had no title yet.
  final String title;

  /// When it was pinned.
  final DateTime createdAt;

  /// Reads a bookmark from decoded JSON, or null when the entry is not a
  /// well-formed bookmark (a wrong type, a missing URL). A missing or
  /// unparseable timestamp falls back to the epoch, so the entry still loads.
  static BrowserBookmark? tryParse(Object? json) {
    if (json is! Map) {
      return null;
    }
    final url = json['url'];
    if (url is! String || url.trim().isEmpty) {
      return null;
    }
    final title = json['title'];
    final createdAt = json['createdAt'];
    return BrowserBookmark(
      url: url,
      title: title is String && title.trim().isNotEmpty ? title : url,
      createdAt: createdAt is String
          ? DateTime.tryParse(createdAt) ?? _epoch
          : _epoch,
    );
  }

  static final DateTime _epoch = DateTime.fromMillisecondsSinceEpoch(
    0,
    isUtc: true,
  );

  Map<String, Object?> toJson() => <String, Object?>{
    'url': url,
    'title': title,
    'createdAt': createdAt.toIso8601String(),
  };

  @override
  bool operator ==(Object other) =>
      other is BrowserBookmark &&
      other.url == url &&
      other.title == title &&
      other.createdAt == createdAt;

  @override
  int get hashCode => Object.hash(url, title, createdAt);

  @override
  String toString() => 'BrowserBookmark($url)';
}

/// Persists the Browser's bookmarks and recent URLs in a [KvStore].
///
/// Both lists live under one JSON string each, so a read is a single store
/// lookup. Anything unreadable (a missing key, a truncated write, a value of
/// the wrong shape) loads as an empty list rather than throwing — the Browser
/// starts empty instead of failing to open.
class BrowserStorageRepository {
  const BrowserStorageRepository(
    this._storage, {
    this.maxRecent = defaultBrowserMaxRecent,
  });

  static const String bookmarksKey = 'tunn.browser_bookmarks.v1';
  static const String recentsKey = 'tunn.browser_recents.v1';

  final KvStore _storage;

  /// The most recent URLs kept; older entries are dropped.
  final int maxRecent;

  /// The stored bookmarks, newest first, de-duplicated by URL.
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

  Future<void> saveBookmarks(List<BrowserBookmark> bookmarks) => _storage.write(
    bookmarksKey,
    jsonEncode([for (final bookmark in bookmarks) bookmark.toJson()]),
  );

  /// The stored recent URLs, most recent first, de-duplicated and capped at
  /// [maxRecent].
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

  Future<void> saveRecents(List<String> recents) => _storage.write(
    recentsKey,
    jsonEncode(recents.take(maxRecent).toList()),
  );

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
