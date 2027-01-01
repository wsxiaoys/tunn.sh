import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// Bookmarks, recent URLs, and room-node state for the room Browser.
///
/// Separated from proxy and tab state so bookmarking, history edits, or node
/// refreshes never rebuild live web-view trees.
class BrowserLibraryState extends ChangeNotifier {
  BrowserLibraryState({BrowserStorage? storage})
    : _storage = storage,
      _maxRecent = storage?.maxRecent ?? defaultBrowserMaxRecent;

  final BrowserStorage? _storage;
  final int _maxRecent;
  final List<BrowserBookmark> _bookmarks = <BrowserBookmark>[];
  final List<String> _recent = <String>[];
  List<RoomNode> _nodes = const <RoomNode>[];
  bool _disposed = false;

  /// The pinned bookmarks, newest first.
  List<BrowserBookmark> get bookmarks =>
      List<BrowserBookmark>.unmodifiable(_bookmarks);

  /// Whether [url] is pinned, so the UI can fill or outline its star.
  bool isBookmarked(String url) {
    final target = normalizeBrowserSlotUrl(url);
    if (target.isEmpty) return false;
    return _bookmarks.any(
      (bookmark) => normalizeBrowserSlotUrl(bookmark.url) == target,
    );
  }

  /// Returns the pinned bookmark matching [url] (normalized), or null.
  BrowserBookmark? bookmarkForUrl(String url) {
    final target = normalizeBrowserSlotUrl(url);
    if (target.isEmpty) return null;
    for (final bookmark in _bookmarks) {
      if (normalizeBrowserSlotUrl(bookmark.url) == target) {
        return bookmark;
      }
    }
    return null;
  }

  /// The recent URLs, most recent first.
  List<String> get recentUrls => List<String>.unmodifiable(_recent);

  /// The room's nodes, so the address bar can auto-qualify bare node names and
  /// the Browser Hub can list them.
  List<RoomNode> get nodes => List<RoomNode>.unmodifiable(_nodes);

  /// The names of the room's known nodes for URL auto-qualification.
  Iterable<String> get knownNodeNames => [for (final node in _nodes) node.name];

  /// Updates the room's nodes (the page keeps this in step with the room
  /// controller), so node refreshes reach the Browser Hub and the address bar's
  /// node auto-qualification.
  void updateNodes(List<RoomNode> nodes) {
    if (_disposed || listEquals(_nodes, nodes)) {
      return;
    }
    _nodes = List<RoomNode>.of(nodes);
    notifyListeners();
  }

  /// Replaces the in-memory bookmarks and recents with persisted values,
  /// excluding any recent URL that matches a loaded bookmark.
  ///
  /// Returns `true` when filtering removed at least one stale bookmarked entry
  /// from [recents] so the caller can persist the cleaned list.
  bool applyLoaded({
    required List<BrowserBookmark> bookmarks,
    required List<String> recents,
  }) {
    if (_disposed) {
      return false;
    }
    _bookmarks
      ..clear()
      ..addAll(bookmarks);
    final bookmarked = _normalizedBookmarkUrls();
    final filtered = <String>[
      for (final url in recents)
        if (!bookmarked.contains(normalizeBrowserSlotUrl(url))) url,
    ];
    final pruned = filtered.length != recents.length;
    _recent
      ..clear()
      ..addAll(_capacity(filtered, _maxRecent));
    notifyListeners();
    return pruned;
  }

  /// Pins [url] (with [title] as its name, falling back to the URL, and
  /// [iconDataUrl] as its icon), or unpins it when it is already pinned. A new
  /// bookmark defaults to opening fullscreen (`standalone: true`). The in-memory
  /// list updates first so the star flips immediately; the write follows.
  Future<void> toggleBookmark({
    required String url,
    String? title,
    String? iconDataUrl,
  }) async {
    if (_disposed) {
      return;
    }
    final trimmed = url.trim();
    if (trimmed.isEmpty) {
      return;
    }
    if (isBookmarked(trimmed)) {
      await removeBookmark(trimmed);
      return;
    }
    final label = (title ?? '').trim();
    _bookmarks.insert(
      0,
      BrowserBookmark(
        url: trimmed,
        title: label.isEmpty ? trimmed : label,
        createdAt: DateTime.now(),
        iconDataUrl: iconDataUrl,
      ),
    );
    final recentsChanged = _pruneBookmarkedRecents();
    if (!_disposed) {
      notifyListeners();
    }
    await _persistBookmarks();
    if (recentsChanged) {
      await _persistRecents();
    }
  }

  /// Unpins the bookmark for [url]. An unknown URL is a no-op.
  Future<void> removeBookmark(String url) async {
    if (_disposed) {
      return;
    }
    final before = _bookmarks.length;
    final target = normalizeBrowserSlotUrl(url);
    _bookmarks.removeWhere(
      (bookmark) =>
          bookmark.url == url ||
          (target.isNotEmpty && normalizeBrowserSlotUrl(bookmark.url) == target),
    );
    if (_bookmarks.length == before) {
      return;
    }
    if (!_disposed) {
      notifyListeners();
    }
    await _persistBookmarks();
  }

  /// Edits the bookmark for [url] in place: its name becomes [title], it opens
  /// [newUrl] (normalized like the address bar), and [standalone] sets whether
  /// it opens fullscreen. The entry keeps its slot, `createdAt` and icon.
  /// [title] falls back to the new URL when blank. An unknown [url] or a blank
  /// [newUrl] is a no-op, and so is an edit that changes nothing, so the store
  /// is not rewritten needlessly. When [newUrl] is already another bookmark's
  /// URL, that duplicate is dropped so URLs stay unique.
  Future<void> updateBookmark(
    String url, {
    required String title,
    required String newUrl,
    required bool standalone,
  }) async {
    if (_disposed) {
      return;
    }
    final index = _bookmarks.indexWhere((bookmark) => bookmark.url == url);
    if (index == -1) {
      return;
    }
    final resolvedUrl = normalizeBrowserUrl(
      newUrl,
      knownNodes: knownNodeNames,
    );
    if (resolvedUrl.isEmpty) {
      return;
    }
    final name = title.trim();
    final current = _bookmarks[index];
    final updated = current.copyWith(
      url: resolvedUrl,
      title: name.isEmpty ? resolvedUrl : name,
      standalone: standalone,
    );
    if (updated == current) {
      return;
    }
    _bookmarks[index] = updated;
    for (var i = _bookmarks.length - 1; i >= 0; i--) {
      if (i != index && _bookmarks[i].url == resolvedUrl) {
        _bookmarks.removeAt(i);
      }
    }
    final recentsChanged = _pruneBookmarkedRecents();
    if (!_disposed) {
      notifyListeners();
    }
    await _persistBookmarks();
    if (recentsChanged) {
      await _persistRecents();
    }
  }

  /// Remembers [url] as the most recent, de-duplicating and capping the list,
  /// then notifies and persists it. Bookmarked URLs are ignored so they never
  /// duplicate entries in Bookmarks.
  void remember(String url) {
    if (_disposed || isBookmarked(url)) {
      return;
    }
    _recent.remove(url);
    _recent.insert(0, url);
    if (_recent.length > _maxRecent) {
      _recent.removeRange(_maxRecent, _recent.length);
    }
    notifyListeners();
    unawaited(_persistRecents());
  }

  /// Drops [url] from the recents. An unknown URL is a no-op.
  Future<void> removeRecent(String url) async {
    if (_disposed || !_recent.remove(url)) {
      return;
    }
    if (!_disposed) {
      notifyListeners();
    }
    await _persistRecents();
  }

  /// Drops every recent URL, keeping the bookmarks.
  Future<void> clearRecents() async {
    if (_disposed || _recent.isEmpty) {
      return;
    }
    _recent.clear();
    if (!_disposed) {
      notifyListeners();
    }
    await _persistRecents();
  }

  Set<String> _normalizedBookmarkUrls() => <String>{
    for (final bookmark in _bookmarks)
      if (normalizeBrowserSlotUrl(bookmark.url) case final key
          when key.isNotEmpty)
        key,
  };

  bool _pruneBookmarkedRecents() {
    if (_recent.isEmpty || _bookmarks.isEmpty) {
      return false;
    }
    final bookmarked = _normalizedBookmarkUrls();
    final before = _recent.length;
    _recent.removeWhere(
      (entry) => bookmarked.contains(normalizeBrowserSlotUrl(entry)),
    );
    return _recent.length != before;
  }

  Future<void> _persistBookmarks() async {
    if (_disposed) {
      return;
    }
    final storage = _storage;
    if (storage == null) {
      return;
    }
    await storage.saveBookmarks(List<BrowserBookmark>.of(_bookmarks));
  }

  Future<void> _persistRecents() async {
    if (_disposed) {
      return;
    }
    final storage = _storage;
    if (storage == null) {
      return;
    }
    await storage.saveRecents(List<String>.of(_recent));
  }

  static List<String> _capacity(List<String> urls, int max) {
    final result = <String>[];
    for (final url in urls) {
      if (!result.contains(url)) {
        result.add(url);
      }
      if (result.length == max) {
        break;
      }
    }
    return result;
  }

  @override
  void dispose() {
    if (_disposed) {
      return;
    }
    _disposed = true;
    super.dispose();
  }
}
