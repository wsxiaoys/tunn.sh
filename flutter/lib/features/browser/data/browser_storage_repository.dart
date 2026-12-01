import 'dart:convert';

import 'package:conduit/core/storage/local_kv_store.dart';

/// How many recent URLs the Browser keeps.
const int defaultBrowserMaxRecent = 20;

/// How many open Browser tabs the workspace restores on the next launch.
const int defaultBrowserMaxPersistedTabs = 10;

/// The open Browser tabs — the tab URLs in order plus the index of the tab
/// that was active — kept across app restarts.
///
/// It is a value: two sessions with the same URLs and active index compare
/// equal, so the workspace can tell whether anything actually changed before
/// rewriting the store.
class BrowserTabSession {
  const BrowserTabSession({
    this.urls = const <String>[],
    this.activeIndex = 0,
  });

  /// A session with no tabs open and index 0.
  static const BrowserTabSession empty = BrowserTabSession();

  /// The tab URLs, in tab order.
  final List<String> urls;

  /// The index of the active tab into [urls].
  final int activeIndex;

  /// Whether no tab is open.
  bool get isEmpty => urls.isEmpty;

  @override
  bool operator ==(Object other) {
    if (other is! BrowserTabSession ||
        other.activeIndex != activeIndex ||
        other.urls.length != urls.length) {
      return false;
    }
    for (var i = 0; i < urls.length; i++) {
      if (other.urls[i] != urls[i]) {
        return false;
      }
    }
    return true;
  }

  @override
  int get hashCode => Object.hash(Object.hashAll(urls), activeIndex);

  @override
  String toString() => 'BrowserTabSession($urls, active: $activeIndex)';
}

/// A pinned Browser URL, kept across app restarts: a name, the URL it opens,
/// whether it opens fullscreen, and the page icon captured when it was pinned.
class BrowserBookmark {
  const BrowserBookmark({
    required this.url,
    required this.title,
    required this.createdAt,
    this.standalone = false,
    this.iconDataUrl,
  });

  /// The resolved URL this bookmark opens.
  final String url;

  /// The bookmark's name: the page title captured when it was pinned (falling
  /// back to [url] when the tab had no title yet), or the name the user gave it.
  final String title;

  /// When it was pinned.
  final DateTime createdAt;

  /// Whether opening this bookmark puts its tab in fullscreen (standalone)
  /// mode, hiding the browser header.
  final bool standalone;

  /// The page's favicon as an inlined `data:image/` URI, captured when the
  /// page was pinned, or null (the row then shows a monogram).
  final String? iconDataUrl;

  /// Returns a copy with the given fields replaced. [iconDataUrl] is kept
  /// unless a new one is given.
  BrowserBookmark copyWith({
    String? url,
    String? title,
    bool? standalone,
    String? iconDataUrl,
  }) => BrowserBookmark(
    url: url ?? this.url,
    title: title ?? this.title,
    createdAt: createdAt,
    standalone: standalone ?? this.standalone,
    iconDataUrl: iconDataUrl ?? this.iconDataUrl,
  );

  /// Reads a bookmark from decoded JSON, or null when the entry is not a
  /// well-formed bookmark (a wrong type, a missing URL). A missing or
  /// unparseable timestamp falls back to the epoch, so the entry still loads; a
  /// missing `standalone` reads as false and a missing or non-image icon as
  /// null, so bookmarks saved before those fields existed load unchanged.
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
    final icon = json['iconDataUrl'];
    return BrowserBookmark(
      url: url,
      title: title is String && title.trim().isNotEmpty ? title : url,
      createdAt: createdAt is String
          ? DateTime.tryParse(createdAt) ?? _epoch
          : _epoch,
      standalone: json['standalone'] == true,
      iconDataUrl: icon is String && icon.startsWith('data:image/')
          ? icon
          : null,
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
    'standalone': standalone,
    if (iconDataUrl != null) 'iconDataUrl': iconDataUrl,
  };

  @override
  bool operator ==(Object other) =>
      other is BrowserBookmark &&
      other.url == url &&
      other.title == title &&
      other.createdAt == createdAt &&
      other.standalone == standalone &&
      other.iconDataUrl == iconDataUrl;

  @override
  int get hashCode =>
      Object.hash(url, title, createdAt, standalone, iconDataUrl);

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
    this.maxPersistedTabs = defaultBrowserMaxPersistedTabs,
  });

  static const String bookmarksKey = 'tunn.browser_bookmarks.v1';
  static const String recentsKey = 'tunn.browser_recents.v1';
  static const String tabsKey = 'tunn.browser_tabs.v1';

  final KvStore _storage;

  /// The most recent URLs kept; older entries are dropped.
  final int maxRecent;

  /// The most open tabs kept; later tabs are dropped.
  final int maxPersistedTabs;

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

  /// The open tabs saved for the next launch: their URLs (blank and non-string
  /// entries dropped, capped at [maxPersistedTabs]) and the active index,
  /// clamped into range. A missing or unreadable value loads as an empty
  /// session rather than throwing.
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

  /// Saves the open [session], filtered and capped the same way the load is.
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
