import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/presentation/browser_address_suggestions.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

void main() {
  BrowserBookmark bookmark(String url, String title) => BrowserBookmark(
        url: url,
        title: title,
        createdAt: DateTime.utc(2026),
      );

  group('browserAddressSuggestions', () {
    test('matches a bookmark by title, case-insensitively', () {
      final result = browserAddressSuggestions(
        query: 'GRAF',
        bookmarks: [bookmark('http://grafana.tunn:8080', 'Grafana Dash')],
        recents: const [],
        nodes: const [],
      );

      expect(result, hasLength(1));
      expect(result.single.kind, BrowserSuggestionKind.bookmark);
      expect(result.single.title, 'Grafana Dash');
      expect(result.single.subtitle, 'grafana.tunn');
      expect(result.single.url, 'http://grafana.tunn:8080');
    });

    test('matches a bookmark by URL', () {
      final result = browserAddressSuggestions(
        query: 'box.tunn',
        bookmarks: [bookmark('http://box.tunn:3000', 'Box dev')],
        recents: const [],
        nodes: const [],
      );

      expect(result, hasLength(1));
      expect(result.single.url, 'http://box.tunn:3000');
    });

    test('matches a recent by URL and labels it', () {
      final result = browserAddressSuggestions(
        query: '9090',
        bookmarks: const [],
        recents: const ['http://prom.tunn:9090'],
        nodes: const [],
      );

      expect(result, hasLength(1));
      expect(result.single.kind, BrowserSuggestionKind.recent);
      expect(result.single.title, 'http://prom.tunn:9090');
      expect(result.single.subtitle, 'Recent');
      expect(result.single.url, 'http://prom.tunn:9090');
    });

    test('matches an online node by name and resolves its tunnel URL', () {
      final result = browserAddressSuggestions(
        query: 'lap',
        bookmarks: const [],
        recents: const [],
        nodes: const [
          RoomNode(name: 'laptop', status: NodeStatus.online, platform: 'darwin/arm64'),
        ],
      );

      expect(result, hasLength(1));
      expect(result.single.kind, BrowserSuggestionKind.node);
      expect(result.single.title, 'laptop.tunn');
      expect(result.single.subtitle, 'darwin/arm64');
      expect(result.single.url, 'http://laptop.tunn');
      expect(result.single.node?.name, 'laptop');
    });

    test('excludes offline nodes even when the name matches', () {
      final result = browserAddressSuggestions(
        query: 'gpu',
        bookmarks: const [],
        recents: const [],
        nodes: const [
          RoomNode(name: 'gpu', status: NodeStatus.offline),
          RoomNode(name: 'laptop', status: NodeStatus.online),
        ],
      );

      expect(result, isEmpty);
    });

    test('de-duplicates by URL, keeping the first source', () {
      final result = browserAddressSuggestions(
        query: 'box',
        bookmarks: [bookmark('http://box.tunn:3000', 'Box dev')],
        recents: const ['http://box.tunn:3000'],
        nodes: const [],
      );

      expect(result, hasLength(1));
      expect(result.single.kind, BrowserSuggestionKind.bookmark);
    });

    test('orders bookmarks, then recents, then nodes', () {
      final result = browserAddressSuggestions(
        query: 't',
        bookmarks: [bookmark('http://box.tunn:3000', 'Box')],
        recents: const ['http://prom.tunn:9090'],
        nodes: const [RoomNode(name: 'laptop', status: NodeStatus.online)],
      );

      expect(
        [for (final s in result) s.kind],
        [
          BrowserSuggestionKind.bookmark,
          BrowserSuggestionKind.recent,
          BrowserSuggestionKind.node,
        ],
      );
    });

    test('caps the result at the limit', () {
      final result = browserAddressSuggestions(
        query: 'n',
        bookmarks: [
          for (var i = 0; i < 5; i++) bookmark('http://n$i.tunn:80', 'n$i'),
        ],
        recents: const [],
        nodes: const [],
        limit: 3,
      );

      expect(result, hasLength(3));
      expect([for (final s in result) s.url], [
        'http://n0.tunn:80',
        'http://n1.tunn:80',
        'http://n2.tunn:80',
      ]);
    });

    test('a blank query offers bookmarks then online nodes, no recents', () {
      final result = browserAddressSuggestions(
        query: '   ',
        bookmarks: [bookmark('http://box.tunn:3000', 'Box dev')],
        recents: const ['http://prom.tunn:9090'],
        nodes: const [
          RoomNode(name: 'laptop', status: NodeStatus.online),
          RoomNode(name: 'gpu', status: NodeStatus.offline),
        ],
      );

      expect(
        [for (final s in result) s.typeAndTitle],
        ['bookmark:Box dev', 'node:laptop.tunn'],
      );
    });

    test('a non-positive limit yields nothing', () {
      final result = browserAddressSuggestions(
        query: 'box',
        bookmarks: [bookmark('http://box.tunn:3000', 'Box dev')],
        recents: const [],
        nodes: const [],
        limit: 0,
      );

      expect(result, isEmpty);
    });
  });
}

extension on BrowserAddressSuggestion {
  /// `kind:title`, a compact label for order assertions.
  String get typeAndTitle => '${kind.name}:$title';
}
