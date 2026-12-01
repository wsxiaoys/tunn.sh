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

/// A Web App Manifest detected inside a page's `WKWebView`: the values the
/// "Add App" flow prefills from, plus the icon the page captured as a `data:`
/// URI.
///
/// It is a value: a manifest equal field-for-field compares equal, so the
/// workspace can skip a redundant notify when a page reports the same manifest
/// again.
class DetectedWebAppManifest {
  const DetectedWebAppManifest({
    required this.name,
    required this.startUrl,
    this.shortName,
    this.display,
    this.themeColor,
    this.iconDataUrl,
  });

  /// The app's name: the manifest `name`, else its `short_name` (or the page's
  /// title) when no name is given.
  final String name;

  /// The manifest `short_name`, or null when it did not declare one. The
  /// launcher prefers it for a shorter label.
  final String? shortName;

  /// The absolute URL the app starts at: the manifest `start_url` resolved
  /// against the manifest URL, falling back to the page URL.
  final String startUrl;

  /// The manifest `display` mode (`standalone`, `fullscreen`, `minimal-ui`,
  /// `browser`), or null.
  final String? display;

  /// The manifest `theme_color` (a CSS colour string), or null.
  final String? themeColor;

  /// The chosen icon, converted to a `data:` URI inside the web view, or null
  /// when the page had no usable icon or it was too large to inline.
  final String? iconDataUrl;

  /// Whether the manifest asks for a chromeless app window (`standalone` or
  /// `fullscreen`), so a saved App defaults to Standalone mode.
  bool get isStandalone => display == 'standalone' || display == 'fullscreen';

  /// Reads a manifest out of an `onWebAppManifest` payload, or null when the
  /// payload is not one (so a malformed — or empty — event reads as "this page
  /// is not an app" rather than a crash).
  static DetectedWebAppManifest? tryParse(Object? json) {
    if (json is! Map) {
      return null;
    }
    final startUrl = json['startUrl'];
    if (startUrl is! String || startUrl.trim().isEmpty) {
      return null;
    }
    final name = _nonBlank(json['name']);
    final shortName = _nonBlank(json['shortName']);
    return DetectedWebAppManifest(
      name: name ?? shortName ?? startUrl,
      startUrl: startUrl,
      shortName: shortName,
      display: _nonBlank(json['display']),
      themeColor: _nonBlank(json['themeColor']),
      iconDataUrl: _nonBlank(json['iconDataUrl']),
    );
  }

  @override
  bool operator ==(Object other) =>
      other is DetectedWebAppManifest &&
      other.name == name &&
      other.shortName == shortName &&
      other.startUrl == startUrl &&
      other.display == display &&
      other.themeColor == themeColor &&
      other.iconDataUrl == iconDataUrl;

  @override
  int get hashCode =>
      Object.hash(name, shortName, startUrl, display, themeColor, iconDataUrl);

  @override
  String toString() => 'DetectedWebAppManifest($name, $startUrl)';
}

/// A saved intranet Web App: a page the user pinned onto the Browser Home
/// launcher, with the icon and metadata the "Add App" flow captured.
class WebAppEntry {
  const WebAppEntry({
    required this.id,
    required this.name,
    required this.startUrl,
    required this.createdAt,
    this.iconDataUrl,
    this.themeColor,
    this.standalone = false,
  });

  /// A stable id (the caller mints one when the app is added), used by
  /// [BrowserWorkspaceController.updateApp] / `removeApp` and as the launcher
  /// tile's key.
  final String id;

  /// The launcher label.
  final String name;

  /// The URL the app opens at.
  final String startUrl;

  /// A `data:` URI icon, or null for a monogram/theme-colour tile.
  final String? iconDataUrl;

  /// The app's theme colour (a CSS colour string), or null.
  final String? themeColor;

  /// Whether the app opens in Standalone full-screen mode.
  final bool standalone;

  /// When the app was added.
  final DateTime createdAt;

  /// Returns a copy of this app with the given fields replaced.
  WebAppEntry copyWith({
    String? name,
    String? startUrl,
    String? iconDataUrl,
    String? themeColor,
    bool? standalone,
  }) => WebAppEntry(
    id: id,
    name: name ?? this.name,
    startUrl: startUrl ?? this.startUrl,
    iconDataUrl: iconDataUrl ?? this.iconDataUrl,
    themeColor: themeColor ?? this.themeColor,
    standalone: standalone ?? this.standalone,
    createdAt: createdAt,
  );

  /// Reads an app from decoded JSON, or null when the entry is not a
  /// well-formed app (a wrong type, a missing id or start URL). A missing or
  /// unparseable timestamp falls back to the epoch, so the entry still loads.
  static WebAppEntry? tryParse(Object? json) {
    if (json is! Map) {
      return null;
    }
    final id = json['id'];
    final startUrl = json['startUrl'];
    if (id is! String ||
        id.trim().isEmpty ||
        startUrl is! String ||
        startUrl.trim().isEmpty) {
      return null;
    }
    final createdAt = json['createdAt'];
    return WebAppEntry(
      id: id,
      name: _nonBlank(json['name']) ?? startUrl,
      startUrl: startUrl,
      iconDataUrl: _nonBlank(json['iconDataUrl']),
      themeColor: _nonBlank(json['themeColor']),
      standalone: json['standalone'] == true,
      createdAt: createdAt is String
          ? DateTime.tryParse(createdAt) ?? _epochTimestamp
          : _epochTimestamp,
    );
  }

  Map<String, Object?> toJson() => <String, Object?>{
    'id': id,
    'name': name,
    'startUrl': startUrl,
    if (iconDataUrl != null) 'iconDataUrl': iconDataUrl,
    if (themeColor != null) 'themeColor': themeColor,
    'standalone': standalone,
    'createdAt': createdAt.toIso8601String(),
  };

  @override
  bool operator ==(Object other) =>
      other is WebAppEntry &&
      other.id == id &&
      other.name == name &&
      other.startUrl == startUrl &&
      other.iconDataUrl == iconDataUrl &&
      other.themeColor == themeColor &&
      other.standalone == standalone &&
      other.createdAt == createdAt;

  @override
  int get hashCode => Object.hash(
    id,
    name,
    startUrl,
    iconDataUrl,
    themeColor,
    standalone,
    createdAt,
  );

  @override
  String toString() => 'WebAppEntry($name, $startUrl)';
}

/// The epoch a malformed stored timestamp falls back to, so an entry still
/// loads.
final DateTime _epochTimestamp = DateTime.fromMillisecondsSinceEpoch(
  0,
  isUtc: true,
);

/// [value] when it is a non-blank string, else null.
String? _nonBlank(Object? value) =>
    value is String && value.trim().isNotEmpty ? value : null;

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
  static const String appsKey = 'tunn.browser_apps.v1';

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

  /// The saved Web Apps, newest first, de-duplicated by id. Missing or
  /// unreadable data loads as an empty list.
  Future<List<WebAppEntry>> loadApps() async {
    final seen = <String>{};
    final apps = <WebAppEntry>[];
    for (final entry in _decodeList(await _storage.read(appsKey))) {
      final app = WebAppEntry.tryParse(entry);
      if (app == null || !seen.add(app.id)) {
        continue;
      }
      apps.add(app);
    }
    return apps;
  }

  Future<void> saveApps(List<WebAppEntry> apps) => _storage.write(
    appsKey,
    jsonEncode([for (final app in apps) app.toJson()]),
  );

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
