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

  group('tab session', () {
    test('round-trip preserves the URLs, order and active index', () async {
      final repository = BrowserStorageRepository(store);
      const session = BrowserTabSession(
        urls: ['http://box.tunn:3000', 'http://grafana.tunn:8080'],
        activeIndex: 1,
      );

      await repository.saveTabSession(session);
      final loaded = await BrowserStorageRepository(store).loadTabSession();

      expect(loaded, session);
      expect(loaded.urls, ['http://box.tunn:3000', 'http://grafana.tunn:8080']);
      expect(loaded.activeIndex, 1);
    });

    test('an empty session round-trips', () async {
      final repository = BrowserStorageRepository(store);
      await repository.saveTabSession(BrowserTabSession.empty);

      final loaded = await BrowserStorageRepository(store).loadTabSession();

      expect(loaded, BrowserTabSession.empty);
      expect(loaded.isEmpty, isTrue);
      expect(loaded.activeIndex, 0);
    });

    test('missing key loads an empty session', () async {
      expect(
        await BrowserStorageRepository(store).loadTabSession(),
        BrowserTabSession.empty,
      );
    });

    test('filters blank and non-string URLs', () async {
      await store.write(
        BrowserStorageRepository.tabsKey,
        jsonEncode({
          'urls': ['http://a.tunn', '  ', 42, {'url': 'x'}, 'http://b.tunn'],
          'activeIndex': 1,
        }),
      );

      final loaded = await BrowserStorageRepository(store).loadTabSession();

      expect(loaded.urls, ['http://a.tunn', 'http://b.tunn']);
      expect(loaded.activeIndex, 1);
    });

    test('clamps the active index into the URL range', () async {
      await store.write(
        BrowserStorageRepository.tabsKey,
        jsonEncode({
          'urls': ['http://a.tunn', 'http://b.tunn'],
          'activeIndex': 9,
        }),
      );

      expect(
        (await BrowserStorageRepository(store).loadTabSession()).activeIndex,
        1,
      );

      await store.write(
        BrowserStorageRepository.tabsKey,
        jsonEncode({
          'urls': ['http://a.tunn', 'http://b.tunn'],
          'activeIndex': -3,
        }),
      );

      expect(
        (await BrowserStorageRepository(store).loadTabSession()).activeIndex,
        0,
      );
    });

    test('a non-integer active index loads as 0', () async {
      await store.write(
        BrowserStorageRepository.tabsKey,
        jsonEncode({
          'urls': ['http://a.tunn', 'http://b.tunn'],
          'activeIndex': 'one',
        }),
      );

      expect(
        (await BrowserStorageRepository(store).loadTabSession()).activeIndex,
        0,
      );
    });

    test('caps the URLs at maxPersistedTabs on load', () async {
      await store.write(
        BrowserStorageRepository.tabsKey,
        jsonEncode({
          'urls': [
            'http://a.tunn',
            'http://b.tunn',
            'http://c.tunn',
            'http://d.tunn',
          ],
          'activeIndex': 2,
        }),
      );

      final loaded = await BrowserStorageRepository(
        store,
        maxPersistedTabs: 3,
      ).loadTabSession();

      expect(loaded.urls, [
        'http://a.tunn',
        'http://b.tunn',
        'http://c.tunn',
      ]);
      expect(loaded.activeIndex, 2);
    });

    test('save caps and filters, and clamps the index', () async {
      final repository = BrowserStorageRepository(store, maxPersistedTabs: 2);

      await repository.saveTabSession(
        const BrowserTabSession(
          urls: ['http://a.tunn', ' ', 'http://b.tunn', 'http://c.tunn'],
          activeIndex: 5,
        ),
      );

      final raw = await store.read(BrowserStorageRepository.tabsKey);
      expect(jsonDecode(raw!), {
        'urls': ['http://a.tunn', 'http://b.tunn'],
        'activeIndex': 1,
      });
    });

    test('unreadable or wrong-shaped JSON loads an empty session', () async {
      final repository = BrowserStorageRepository(store);
      for (final raw in ['{"urls":', 'not json at all', '"plain"', '[1, 2]']) {
        await store.write(BrowserStorageRepository.tabsKey, raw);
        expect(
          await repository.loadTabSession(),
          BrowserTabSession.empty,
          reason: 'raw: $raw',
        );
      }
    });

    test('an empty stored string loads an empty session', () async {
      await store.write(BrowserStorageRepository.tabsKey, '  ');
      expect(
        await BrowserStorageRepository(store).loadTabSession(),
        BrowserTabSession.empty,
      );
    });

    test('value equality compares the URLs and the active index', () {
      const a = BrowserTabSession(urls: ['http://a.tunn']);
      const b = BrowserTabSession(urls: ['http://a.tunn']);
      const otherIndex =
          BrowserTabSession(urls: ['http://a.tunn'], activeIndex: 1);
      const otherUrls = BrowserTabSession(urls: ['http://b.tunn']);
      const longer =
          BrowserTabSession(urls: ['http://a.tunn', 'http://b.tunn']);

      expect(a, b);
      expect(a.hashCode, b.hashCode);
      expect(a, isNot(otherIndex));
      expect(a, isNot(otherUrls));
      expect(a, isNot(longer));
    });
  });

  group('apps', () {
    WebAppEntry app(
      String id, {
      String? name,
      String? startUrl,
      String? iconDataUrl,
      String? themeColor,
      bool standalone = false,
      DateTime? createdAt,
    }) {
      return WebAppEntry(
        id: id,
        name: name ?? id,
        startUrl: startUrl ?? 'http://$id.tunn:3000',
        iconDataUrl: iconDataUrl,
        themeColor: themeColor,
        standalone: standalone,
        createdAt: createdAt ?? DateTime.utc(2026, 3, 4, 5, 6, 7),
      );
    }

    test('round-trip preserves order, id and metadata', () async {
      final repository = BrowserStorageRepository(store);
      final saved = [
        app(
          'ovis',
          name: 'Ovis',
          startUrl: 'http://laptop.tunn:7317',
          iconDataUrl: 'data:image/png;base64,AAAA',
          themeColor: '#101014',
          standalone: true,
        ),
        app('grafana', name: 'Grafana'),
      ];

      await repository.saveApps(saved);
      final loaded = await BrowserStorageRepository(store).loadApps();

      expect(loaded, saved);
      expect(loaded.first.name, 'Ovis');
      expect(loaded.first.themeColor, '#101014');
      expect(loaded.first.standalone, isTrue);
      expect(loaded.first.createdAt, DateTime.utc(2026, 3, 4, 5, 6, 7));
    });

    test('missing key loads an empty list', () async {
      expect(await BrowserStorageRepository(store).loadApps(), isEmpty);
    });

    test('de-duplicates by id, keeping the first occurrence', () async {
      await store.write(
        BrowserStorageRepository.appsKey,
        jsonEncode([
          app('ovis', name: 'first').toJson(),
          app('grafana').toJson(),
          app('ovis', name: 'second').toJson(),
        ]),
      );

      final loaded = await BrowserStorageRepository(store).loadApps();

      expect(loaded.map((entry) => entry.id), ['ovis', 'grafana']);
      expect(loaded.first.name, 'first');
    });

    test('skips malformed entries and defaults the missing fields', () async {
      await store.write(
        BrowserStorageRepository.appsKey,
        jsonEncode([
          {'id': 'no-url'},
          {'startUrl': 'http://a.tunn:3000'},
          'not a map',
          {'id': 42, 'startUrl': 'http://a.tunn:3000'},
          {
            'id': 'grafana',
            'startUrl': 'http://grafana.tunn:8080',
            'createdAt': 'not-a-date',
          },
        ]),
      );

      final loaded = await BrowserStorageRepository(store).loadApps();

      expect(loaded.map((entry) => entry.id), ['grafana']);
      // An unnamed app labels itself with its start URL.
      expect(loaded.single.name, 'http://grafana.tunn:8080');
      expect(loaded.single.standalone, isFalse);
      // An unparseable timestamp does not drop the app.
      expect(loaded.single.createdAt.year, 1970);
    });
  });

  group('DetectedWebAppManifest', () {
    test('reads a well-formed payload', () {
      final manifest = DetectedWebAppManifest.tryParse({
        'name': 'Ovis',
        'shortName': 'Ovis',
        'startUrl': 'http://laptop.tunn:7317/',
        'display': 'standalone',
        'themeColor': '#101014',
        'iconDataUrl': 'data:image/png;base64,AAAA',
      });

      expect(manifest, isNotNull);
      expect(manifest!.name, 'Ovis');
      expect(manifest.shortName, 'Ovis');
      expect(manifest.startUrl, 'http://laptop.tunn:7317/');
      expect(manifest.display, 'standalone');
      expect(manifest.themeColor, '#101014');
      expect(manifest.iconDataUrl, 'data:image/png;base64,AAAA');
      expect(manifest.isStandalone, isTrue);
    });

    test('falls back through name, shortName and startUrl', () {
      final shortNameOnly = DetectedWebAppManifest.tryParse({
        'shortName': 'Grafana',
        'startUrl': 'http://grafana.tunn:8080',
      });
      expect(shortNameOnly!.name, 'Grafana');

      final bare = DetectedWebAppManifest.tryParse({
        'startUrl': 'http://box.tunn:3000',
      });
      expect(bare!.name, 'http://box.tunn:3000');
      expect(bare.shortName, isNull);
      expect(bare.display, isNull);
      expect(bare.iconDataUrl, isNull);
      expect(bare.isStandalone, isFalse);
    });

    test('rejects a payload without a start URL or of the wrong shape', () {
      expect(DetectedWebAppManifest.tryParse(null), isNull);
      expect(DetectedWebAppManifest.tryParse('nope'), isNull);
      expect(DetectedWebAppManifest.tryParse({'name': 'Ovis'}), isNull);
      expect(DetectedWebAppManifest.tryParse({'startUrl': '  '}), isNull);
      expect(DetectedWebAppManifest.tryParse({'startUrl': 42}), isNull);
    });

    test('value equality compares every field', () {
      const a = DetectedWebAppManifest(
        name: 'Ovis',
        startUrl: 'http://laptop.tunn:7317',
      );
      const b = DetectedWebAppManifest(
        name: 'Ovis',
        startUrl: 'http://laptop.tunn:7317',
      );
      const other = DetectedWebAppManifest(
        name: 'Ovis',
        startUrl: 'http://laptop.tunn:7318',
      );

      expect(a, b);
      expect(a.hashCode, b.hashCode);
      expect(a, isNot(other));
    });
  });

  group('corrupt storage', () {
    test('unreadable JSON loads as empty lists', () async {
      final repository = BrowserStorageRepository(store);
      await store.write(BrowserStorageRepository.bookmarksKey, '{"oops":');
      await store.write(BrowserStorageRepository.recentsKey, 'not json at all');
      await store.write(BrowserStorageRepository.appsKey, '{"oops":');

      expect(await repository.loadBookmarks(), isEmpty);
      expect(await repository.loadRecents(), isEmpty);
      expect(await repository.loadApps(), isEmpty);
    });

    test('a JSON value of the wrong shape loads as empty', () async {
      final repository = BrowserStorageRepository(store);
      await store.write(BrowserStorageRepository.bookmarksKey, '{"a": 1}');
      await store.write(BrowserStorageRepository.recentsKey, '"plain"');
      await store.write(BrowserStorageRepository.appsKey, '{"a": 1}');

      expect(await repository.loadBookmarks(), isEmpty);
      expect(await repository.loadRecents(), isEmpty);
      expect(await repository.loadApps(), isEmpty);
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
