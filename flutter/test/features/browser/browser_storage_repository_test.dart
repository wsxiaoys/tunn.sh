import 'dart:convert';

import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  late MemoryKvStore store;

  setUp(() => store = MemoryKvStore());

  BrowserBookmark bookmark(String url, {String? title, DateTime? createdAt}) {
    return BrowserBookmark(
      url: url,
      title: title ?? url,
      createdAt: createdAt ?? DateTime.utc(2026, 1, 2, 3, 4, 5),
    );
  }

  group('bookmarks', () {
    test('round-trip preserves order, title and timestamp', () async {
      final repository = BrowserStorageRepository(store);
      final saved = [
        bookmark('http://box.tunn:3000', title: 'Box dev'),
        bookmark('http://grafana.tunn:8080', title: 'Grafana'),
      ];

      await repository.saveBookmarks(saved);
      final loaded = await BrowserStorageRepository(store).loadBookmarks();

      expect(loaded, saved);
      expect(loaded.first.title, 'Box dev');
      expect(loaded.first.createdAt, DateTime.utc(2026, 1, 2, 3, 4, 5));
    });

    test('missing key loads an empty list', () async {
      expect(await BrowserStorageRepository(store).loadBookmarks(), isEmpty);
    });

    test('de-duplicates by URL, keeping the first occurrence', () async {
      await store.write(
        BrowserStorageRepository.bookmarksKey,
        jsonEncode([
          bookmark('http://a.tunn:3000', title: 'first').toJson(),
          bookmark('http://b.tunn:3000').toJson(),
          bookmark('http://a.tunn:3000', title: 'second').toJson(),
        ]),
      );

      final loaded = await BrowserStorageRepository(store).loadBookmarks();

      expect(loaded.map((bookmark) => bookmark.url), [
        'http://a.tunn:3000',
        'http://b.tunn:3000',
      ]);
      expect(loaded.first.title, 'first');
    });

    test('skips malformed entries and defaults a missing title', () async {
      await store.write(
        BrowserStorageRepository.bookmarksKey,
        jsonEncode([
          {'url': 'http://a.tunn:3000'},
          {'title': 'no url'},
          'not a map',
          {'url': 42},
          {
            'url': 'http://b.tunn:3000',
            'title': 'B',
            'createdAt': 'not-a-date',
          },
        ]),
      );

      final loaded = await BrowserStorageRepository(store).loadBookmarks();

      expect(loaded.map((bookmark) => bookmark.url), [
        'http://a.tunn:3000',
        'http://b.tunn:3000',
      ]);
      // An untitled bookmark labels itself with its URL.
      expect(loaded.first.title, 'http://a.tunn:3000');
      expect(loaded.last.title, 'B');
      // An unparseable timestamp does not drop the bookmark.
      expect(loaded.last.createdAt.year, 1970);
    });
  });

  group('recents', () {
    test('round-trip preserves the most-recent-first order', () async {
      final repository = BrowserStorageRepository(store);

      await repository.saveRecents([
        'http://b.tunn:3000',
        'http://a.tunn:8080',
      ]);
      final loaded = await BrowserStorageRepository(store).loadRecents();

      expect(loaded, ['http://b.tunn:3000', 'http://a.tunn:8080']);
    });

    test('de-duplicates and caps at maxRecent on load', () async {
      await store.write(
        BrowserStorageRepository.recentsKey,
        jsonEncode([
          'http://a.tunn',
          'http://a.tunn',
          'http://b.tunn',
          'http://c.tunn',
          'http://d.tunn',
        ]),
      );

      final loaded = await BrowserStorageRepository(
        store,
        maxRecent: 3,
      ).loadRecents();

      expect(loaded, ['http://a.tunn', 'http://b.tunn', 'http://c.tunn']);
    });

    test('save caps at maxRecent', () async {
      final repository = BrowserStorageRepository(store, maxRecent: 2);

      await repository.saveRecents([
        'http://a.tunn',
        'http://b.tunn',
        'http://c.tunn',
      ]);

      final raw = await store.read(BrowserStorageRepository.recentsKey);
      expect(jsonDecode(raw!), ['http://a.tunn', 'http://b.tunn']);
    });

    test('skips non-string and blank entries', () async {
      await store.write(
        BrowserStorageRepository.recentsKey,
        jsonEncode([1, '  ', 'http://a.tunn', {'url': 'x'}]),
      );

      expect(await BrowserStorageRepository(store).loadRecents(), [
        'http://a.tunn',
      ]);
    });
  });

  group('corrupt storage', () {
    test('unreadable JSON loads as empty lists', () async {
      final repository = BrowserStorageRepository(store);
      await store.write(BrowserStorageRepository.bookmarksKey, '{"oops":');
      await store.write(BrowserStorageRepository.recentsKey, 'not json at all');

      expect(await repository.loadBookmarks(), isEmpty);
      expect(await repository.loadRecents(), isEmpty);
    });

    test('a JSON value of the wrong shape loads as empty', () async {
      final repository = BrowserStorageRepository(store);
      await store.write(BrowserStorageRepository.bookmarksKey, '{"a": 1}');
      await store.write(BrowserStorageRepository.recentsKey, '"plain"');

      expect(await repository.loadBookmarks(), isEmpty);
      expect(await repository.loadRecents(), isEmpty);
    });

    test('an empty stored string loads as empty', () async {
      final repository = BrowserStorageRepository(store);
      await store.write(BrowserStorageRepository.bookmarksKey, '');
      await store.write(BrowserStorageRepository.recentsKey, '  ');

      expect(await repository.loadBookmarks(), isEmpty);
      expect(await repository.loadRecents(), isEmpty);
    });
  });
}
