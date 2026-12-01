import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/browser/presentation/browser_controller.dart';
import 'package:conduit/features/room/domain/room_info.dart';

/// Where an address-bar suggestion comes from: a saved bookmark, the recents
/// list, or an online room node.
enum BrowserSuggestionKind { bookmark, recent, node }

/// One typed suggestion the address bar offers while it is focused.
///
/// [url] is the resolved navigation target: a bookmark or recent keeps its
/// stored URL, while a node is `http://<name>.tunn`. [node] is set only for a
/// [BrowserSuggestionKind.node] suggestion, so the UI can open that node's port
/// picker instead of navigating straight to a bare `<name>.tunn`.
class BrowserAddressSuggestion {
  const BrowserAddressSuggestion({
    required this.kind,
    required this.title,
    required this.subtitle,
    required this.url,
    this.node,
  });

  /// Where this suggestion came from.
  final BrowserSuggestionKind kind;

  /// The primary line (a bookmark's title, a recent URL, or a node name).
  final String title;

  /// The secondary line (a bookmark's host, `Recent`, or a node's platform).
  final String subtitle;

  /// The resolved URL tapping this suggestion navigates to.
  final String url;

  /// The room node behind a [BrowserSuggestionKind.node] suggestion, else null.
  final RoomNode? node;

  @override
  bool operator ==(Object other) =>
      other is BrowserAddressSuggestion &&
      other.kind == kind &&
      other.title == title &&
      other.subtitle == subtitle &&
      other.url == url;

  @override
  int get hashCode => Object.hash(kind, title, subtitle, url);

  @override
  String toString() => 'BrowserAddressSuggestion(${kind.name}, $url)';
}

/// How many suggestions the address bar shows at once by default.
const int browserAddressSuggestionLimit = 6;

/// Builds the address bar's suggestions for [query] from the pinned
/// [bookmarks], the [recents] list, and the room's [nodes].
///
/// Matching is case-insensitive and substring-based: a bookmark matches on its
/// title or URL, a recent on its URL, and a node on its name. Only online nodes
/// are offered. Results are ordered by source — bookmarks, then recents, then
/// nodes, each keeping its input order — de-duplicated by resolved URL (the
/// first wins) and capped at [limit].
///
/// With a blank [query] the list is the one-tap starting points instead: the
/// pinned bookmarks followed by the online nodes (recents are dropped, since a
/// raw history list is noise before anything has been typed).
List<BrowserAddressSuggestion> browserAddressSuggestions({
  required String query,
  required List<BrowserBookmark> bookmarks,
  required List<String> recents,
  required List<RoomNode> nodes,
  int limit = browserAddressSuggestionLimit,
}) {
  if (limit <= 0) {
    return const <BrowserAddressSuggestion>[];
  }
  final needle = query.trim().toLowerCase();
  final candidates = <BrowserAddressSuggestion>[];
  if (needle.isEmpty) {
    for (final bookmark in bookmarks) {
      candidates.add(_bookmarkSuggestion(bookmark));
    }
    for (final node in nodes) {
      if (node.online) {
        candidates.add(_nodeSuggestion(node));
      }
    }
  } else {
    for (final bookmark in bookmarks) {
      if (_matches(needle, bookmark.title) || _matches(needle, bookmark.url)) {
        candidates.add(_bookmarkSuggestion(bookmark));
      }
    }
    for (final url in recents) {
      if (_matches(needle, url)) {
        candidates.add(_recentSuggestion(url));
      }
    }
    for (final node in nodes) {
      if (node.online && _matches(needle, node.name)) {
        candidates.add(_nodeSuggestion(node));
      }
    }
  }
  return _dedupeAndCap(candidates, limit);
}

bool _matches(String needle, String haystack) =>
    haystack.toLowerCase().contains(needle);

BrowserAddressSuggestion _bookmarkSuggestion(BrowserBookmark bookmark) =>
    BrowserAddressSuggestion(
      kind: BrowserSuggestionKind.bookmark,
      title: bookmark.title,
      subtitle: browserHostOf(bookmark.url) ?? bookmark.url,
      url: bookmark.url,
    );

BrowserAddressSuggestion _recentSuggestion(String url) =>
    BrowserAddressSuggestion(
      kind: BrowserSuggestionKind.recent,
      title: url,
      subtitle: 'Recent',
      url: url,
    );

BrowserAddressSuggestion _nodeSuggestion(RoomNode node) =>
    BrowserAddressSuggestion(
      kind: BrowserSuggestionKind.node,
      title: '${node.name}.tunn',
      subtitle: node.platform.isEmpty ? 'online' : node.platform,
      url: 'http://${node.name}.tunn',
      node: node,
    );

/// Keeps the first suggestion per resolved URL, then truncates to [limit].
List<BrowserAddressSuggestion> _dedupeAndCap(
  List<BrowserAddressSuggestion> suggestions,
  int limit,
) {
  final seen = <String>{};
  final result = <BrowserAddressSuggestion>[];
  for (final suggestion in suggestions) {
    if (!seen.add(suggestion.url)) {
      continue;
    }
    if (result.length == limit) {
      break;
    }
    result.add(suggestion);
  }
  return result;
}
