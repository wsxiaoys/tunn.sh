/// How many recent URLs the Browser keeps.
const int defaultBrowserMaxRecent = 20;

/// How many open Browser tabs the workspace restores on the next launch.
const int defaultBrowserMaxPersistedTabs = 10;

/// How many per-origin Host-rewrite overrides the Browser persists.
const int defaultBrowserMaxRewriteHosts = 64;

/// The open Browser tabs — the tab URLs in order plus the index of the tab
/// that was active — kept across app restarts.
///
/// It is a value: two sessions with the same URLs and active index compare
/// equal, so the workspace can tell whether anything actually changed before
/// rewriting the store.
/// Normalizes a browser URL for canonical bookmark-slot and exact-URL matching:
/// lowercases scheme & host, preserves path/query/fragment, and drops a single
/// trailing `/` on root or non-root paths.
String normalizeBrowserSlotUrl(String url) {
  final trimmed = url.trim();
  if (trimmed.isEmpty) {
    return '';
  }
  final uri = Uri.tryParse(trimmed);
  if (uri != null && uri.hasScheme && uri.host.isNotEmpty) {
    final scheme = uri.scheme.toLowerCase();
    final host = uri.host.toLowerCase();
    final authority = uri.hasPort ? '$host:${uri.port}' : host;
    var path = uri.path;
    if (path == '/') {
      path = '';
    } else if (path.endsWith('/') && path.length > 1) {
      path = path.substring(0, path.length - 1);
    }
    final query = uri.hasQuery ? '?${uri.query}' : '';
    final fragment = uri.hasFragment ? '#${uri.fragment}' : '';
    return '$scheme://$authority$path$query$fragment';
  }
  final lower = trimmed.toLowerCase();
  return lower.endsWith('/') && lower.length > 1
      ? lower.substring(0, lower.length - 1)
      : lower;
}

class BrowserTabSession {
  const BrowserTabSession({
    this.urls = const <String>[],
    this.activeIndex = 0,
    this.bookmarkUrls = const <String?>[],
  });

  /// A session with no tabs open and index 0.
  static const BrowserTabSession empty = BrowserTabSession();

  /// The tab URLs, in tab order.
  final List<String> urls;

  /// The index of the active tab into [urls].
  final int activeIndex;

  /// Optional parallel list of normalized bookmark slot URLs owned by each tab
  /// (null or shorter list means unbound temporary tab).
  final List<String?> bookmarkUrls;

  /// Returns the normalized bookmark slot URL for tab [index], or null if
  /// unbound.
  String? bookmarkUrlAt(int index) {
    if (index < 0 || index >= bookmarkUrls.length) {
      return null;
    }
    final raw = bookmarkUrls[index];
    if (raw == null || raw.trim().isEmpty) {
      return null;
    }
    return normalizeBrowserSlotUrl(raw);
  }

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
      if (other.bookmarkUrlAt(i) != bookmarkUrlAt(i)) {
        return false;
      }
    }
    return true;
  }

  @override
  int get hashCode => Object.hash(
    Object.hashAll(urls),
    Object.hashAll([for (var i = 0; i < urls.length; i++) bookmarkUrlAt(i)]),
    activeIndex,
  );

  @override
  String toString() =>
      'BrowserTabSession($urls, active: $activeIndex, bookmarks: $bookmarkUrls)';
}

/// A pinned Browser URL, kept across app restarts: a name, the URL it opens,
/// whether it opens fullscreen, and the page icon captured when it was pinned.
class BrowserBookmark {
  const BrowserBookmark({
    required this.url,
    required this.title,
    required this.createdAt,
    this.standalone = true,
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
  /// unparseable timestamp falls back to the epoch, so the entry still loads;
  /// an explicit boolean `standalone` is preserved while a missing or non-bool
  /// value defaults to true, and a missing or non-image icon reads as null.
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
      standalone: json['standalone'] is bool
          ? json['standalone']! as bool
          : true,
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

/// Persistence boundary for Browser bookmarks, recent URLs, and tab sessions.
abstract interface class BrowserStorage {
  /// The most recent URLs kept; older entries are dropped.
  int get maxRecent;

  /// The most open tabs kept; later tabs are dropped.
  int get maxPersistedTabs;

  /// The most per-origin Host-rewrite overrides kept; oldest entries are
  /// dropped.
  int get maxRewriteHosts;

  /// The stored bookmarks, newest first, de-duplicated by URL.
  Future<List<BrowserBookmark>> loadBookmarks();

  Future<void> saveBookmarks(List<BrowserBookmark> bookmarks);

  /// The stored recent URLs, most recent first, de-duplicated and capped at
  /// [maxRecent].
  Future<List<String>> loadRecents();

  Future<void> saveRecents(List<String> recents);

  /// The open tabs saved for the next launch.
  Future<BrowserTabSession> loadTabSession();

  /// Saves the open [session].
  Future<void> saveTabSession(BrowserTabSession session);

  /// The stored per-origin Host-rewrite overrides (`"<host>:<port>" -> bool`),
  /// ordered from oldest to most recently updated.
  Future<Map<String, bool>> loadRewriteHosts();

  /// Saves the per-origin Host-rewrite [overrides].
  Future<void> saveRewriteHosts(Map<String, bool> overrides);

  /// The stored exit routing policy string (e.g. `""`, `"bypass:86"`,
  /// `"only:86"`). Empty means route all public traffic via the exit node.
  Future<String> loadExitRoute();

  /// Saves the exit routing policy [route], removing the key when empty.
  Future<void> saveExitRoute(String route);

  /// Whether System VPN (TUN) mode is enabled across app restarts.
  Future<bool> loadVpnModeEnabled();

  /// Persists whether System VPN (TUN) mode is enabled.
  Future<void> saveVpnModeEnabled(bool enabled);
}
