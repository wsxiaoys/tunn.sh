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
    this.maxRewriteHosts = defaultBrowserMaxRewriteHosts,
  });

  static const String bookmarksKey = 'tunn.browser_bookmarks.v1';
  static const String recentsKey = 'tunn.browser_recents.v1';
  static const String tabsKey = 'tunn.browser_tabs.v1';
  static const String rewriteHostsKey = 'tunn.browser_rewrite_host.v1';
  static const String exitRouteKey = 'tunn.browser_exit_route.v1';
  static const String vpnModeKey = 'tunn.browser_vpn_mode.v1';

  final KvStore _storage;

  @override
  final int maxRecent;

  @override
  final int maxPersistedTabs;

  @override
  final int maxRewriteHosts;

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
    final (urls, bookmarkUrls) = _cleanUrlsAndBookmarks(
      decoded['urls'],
      decoded['bookmarkUrls'],
    );
    final index = decoded['activeIndex'];
    return BrowserTabSession(
      urls: urls,
      activeIndex: _clampIndex(index is int ? index : 0, urls.length),
      bookmarkUrls: bookmarkUrls,
    );
  }

  @override
  Future<void> saveTabSession(BrowserTabSession session) {
    final (urls, bookmarkUrls) = _cleanUrlsAndBookmarks(
      session.urls,
      session.bookmarkUrls,
    );
    final hasAnyBookmark = bookmarkUrls.any((entry) => entry != null);
    return _storage.write(
      tabsKey,
      jsonEncode(<String, Object?>{
        'urls': urls,
        'activeIndex': _clampIndex(session.activeIndex, urls.length),
        if (hasAnyBookmark) 'bookmarkUrls': bookmarkUrls,
      }),
    );
  }

  @override
  Future<Map<String, bool>> loadRewriteHosts() async {
    final decoded = _decodeObject(await _storage.read(rewriteHostsKey));
    if (decoded == null) {
      return <String, bool>{};
    }
    return _cleanRewriteHosts(decoded);
  }

  @override
  Future<void> saveRewriteHosts(Map<String, bool> overrides) {
    final cleaned = _cleanRewriteHosts(overrides);
    return _storage.write(rewriteHostsKey, jsonEncode(cleaned));
  }

  @override
  Future<String> loadExitRoute() async {
    final raw = await _storage.read(exitRouteKey);
    if (raw == null) {
      return '';
    }
    final trimmed = raw.trim();
    if (trimmed.isEmpty || trimmed.toLowerCase() == 'all') {
      return '';
    }
    return trimmed;
  }

  @override
  Future<void> saveExitRoute(String route) {
    final trimmed = route.trim();
    if (trimmed.isEmpty || trimmed.toLowerCase() == 'all') {
      return _storage.delete(exitRouteKey);
    }
    return _storage.write(exitRouteKey, trimmed);
  }

  @override
  Future<bool> loadVpnModeEnabled() async {
    final raw = await _storage.read(vpnModeKey);
    return raw?.trim().toLowerCase() == 'true';
  }

  @override
  Future<void> saveVpnModeEnabled(bool enabled) {
    if (!enabled) {
      return _storage.delete(vpnModeKey);
    }
    return _storage.write(vpnModeKey, 'true');
  }

  /// Normalizes and caps per-origin Host-rewrite entries to the last
  /// [maxRewriteHosts] entries (preserving recency / insertion order).
  Map<String, bool> _cleanRewriteHosts(Map<Object?, Object?> raw) {
    if (maxRewriteHosts <= 0) {
      return <String, bool>{};
    }
    final cleaned = <String, bool>{};
    for (final entry in raw.entries) {
      final rawKey = entry.key;
      final value = entry.value;
      if (rawKey is! String || value is! bool) {
        continue;
      }
      final normalized = _normalizeRewriteHostKey(rawKey);
      if (normalized == null) {
        continue;
      }
      cleaned.remove(normalized);
      cleaned[normalized] = value;
    }
    if (cleaned.length <= maxRewriteHosts) {
      return cleaned;
    }
    final dropCount = cleaned.length - maxRewriteHosts;
    final entries = cleaned.entries.skip(dropCount);
    return <String, bool>{
      for (final entry in entries) entry.key: entry.value,
    };
  }

  /// Validates and lowercases a `<host>:<port>` origin key, returning null
  /// when malformed.
  static String? _normalizeRewriteHostKey(String raw) {
    final trimmed = raw.trim().toLowerCase();
    if (trimmed.isEmpty) {
      return null;
    }
    final colon = trimmed.lastIndexOf(':');
    if (colon <= 0 || colon == trimmed.length - 1) {
      return null;
    }
    final host = trimmed.substring(0, colon);
    final port = int.tryParse(trimmed.substring(colon + 1));
    if (host.isEmpty ||
        host.contains(RegExp(r'\s')) ||
        port == null ||
        port < 1 ||
        port > 65535) {
      return null;
    }
    return '$host:$port';
  }

  /// The non-blank string URLs in [rawUrls] paired with optional normalized
  /// bookmark slot keys from [rawBookmarks], capped at [maxPersistedTabs].
  (List<String>, List<String?>) _cleanUrlsAndBookmarks(
    Object? rawUrls,
    Object? rawBookmarks,
  ) {
    final urls = <String>[];
    final bookmarks = <String?>[];
    final rawBookmarkList = rawBookmarks is List ? rawBookmarks : null;
    if (rawUrls is List) {
      for (var i = 0; i < rawUrls.length; i++) {
        final entry = rawUrls[i];
        if (entry is! String || entry.trim().isEmpty) {
          continue;
        }
        urls.add(entry);
        final rawSlot =
            rawBookmarkList != null && i < rawBookmarkList.length
            ? rawBookmarkList[i]
            : null;
        final normalizedSlot =
            rawSlot is String && rawSlot.trim().isNotEmpty
            ? normalizeBrowserSlotUrl(rawSlot)
            : null;
        bookmarks.add(normalizedSlot);
        if (urls.length == maxPersistedTabs) {
          break;
        }
      }
    }
    final hasAny = bookmarks.any((slot) => slot != null);
    return (urls, hasAny ? bookmarks : const <String?>[]);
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
