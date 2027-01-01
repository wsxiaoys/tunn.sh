import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';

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

    test('round-trip preserves the fullscreen flag and the icon', () async {
      final repository = BrowserStorageRepository(store);
      final saved = [
        BrowserBookmark(
          url: 'http://box.tunn:3000',
          title: 'Box dev',
          createdAt: DateTime.utc(2026, 1, 2),
          iconDataUrl: 'data:image/png;base64,AAAA',
        ),
        BrowserBookmark(
          url: 'http://grafana.tunn:8080',
          title: 'Grafana',
          createdAt: DateTime.utc(2026, 1, 2, 3, 4, 5),
          standalone: false,
        ),
      ];

      await repository.saveBookmarks(saved);
      final loaded = await BrowserStorageRepository(store).loadBookmarks();

      expect(loaded, saved);
      expect(loaded.first.standalone, isTrue);
      expect(loaded.first.iconDataUrl, 'data:image/png;base64,AAAA');
      expect(loaded.last.standalone, isFalse);
      expect(loaded.last.iconDataUrl, isNull);
    });

    test('legacy bookmarks default missing/non-bool standalone to true and preserve explicit false', () async {
      await store.write(
        BrowserStorageRepository.bookmarksKey,
        jsonEncode([
          {
            'url': 'http://a.tunn:3000',
            'title': 'A',
            'createdAt': '2026-01-02T00:00:00.000Z',
          },
          {
            'url': 'http://b.tunn:3000',
            'title': 'B',
            'standalone': 'yes',
            'iconDataUrl': 'https://b.tunn/favicon.ico',
          },
          {
            'url': 'http://c.tunn:3000',
            'title': 'C',
            'standalone': false,
          },
        ]),
      );

      final loaded = await BrowserStorageRepository(store).loadBookmarks();

      expect(loaded[0].standalone, isTrue);
      expect(loaded[0].iconDataUrl, isNull);
      // Missing or non-bool `standalone` defaults to true, and only a
      // `data:image/` icon is kept.
      expect(loaded[1].standalone, isTrue);
      expect(loaded[1].iconDataUrl, isNull);
      // Explicit `false` is preserved.
      expect(loaded[2].standalone, isFalse);
    });

    test('copyWith replaces fields and keeps createdAt and the icon', () {
      final original = BrowserBookmark(
        url: 'http://a.tunn:3000',
        title: 'A',
        createdAt: DateTime.utc(2026, 1, 2),
        iconDataUrl: 'data:image/png;base64,AAAA',
      );
      expect(original.standalone, isTrue);

      final edited = original.copyWith(
        url: 'http://b.tunn:3000',
        title: 'B',
        standalone: false,
      );

      expect(edited.url, 'http://b.tunn:3000');
      expect(edited.title, 'B');
      expect(edited.standalone, isFalse);
      expect(edited.createdAt, original.createdAt);
      expect(edited.iconDataUrl, original.iconDataUrl);
      expect(edited == original, isFalse);
      expect(original.copyWith(), original);
      expect(original.copyWith().hashCode, original.hashCode);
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

  group('rewrite hosts', () {
    test('missing key loads an empty map', () async {
      expect(await BrowserStorageRepository(store).loadRewriteHosts(), isEmpty);
    });

    test('round-trip preserves origin keys, values, and order', () async {
      final repository = BrowserStorageRepository(store);
      final overrides = <String, bool>{
        'laptop.tunn:5173': true,
        'gpu.tunn:8080': false,
      };

      await repository.saveRewriteHosts(overrides);
      final loaded = await BrowserStorageRepository(store).loadRewriteHosts();

      expect(loaded, overrides);
      expect(loaded.keys.toList(), ['laptop.tunn:5173', 'gpu.tunn:8080']);
    });

    test('filters invalid keys and non-bool values and normalizes case', () async {
      await store.write(
        BrowserStorageRepository.rewriteHostsKey,
        jsonEncode({
          'Laptop.TUNN:5173': true,
          '': true,
          'no-port': true,
          'bad.tunn:0': true,
          'bad.tunn:99999': true,
          'bad.tunn:abc': true,
          'gpu.tunn:3000': 'yes',
          'dev.tunn:80': false,
        }),
      );

      final loaded = await BrowserStorageRepository(store).loadRewriteHosts();
      expect(loaded, {
        'laptop.tunn:5173': true,
        'dev.tunn:80': false,
      });
    });

    test('caps to the last maxRewriteHosts entries on save and load', () async {
      final repository = BrowserStorageRepository(store, maxRewriteHosts: 2);
      await repository.saveRewriteHosts({
        'a.tunn:3000': true,
        'b.tunn:3000': false,
        'c.tunn:3000': true,
      });

      final raw = await store.read(BrowserStorageRepository.rewriteHostsKey);
      expect(jsonDecode(raw!), {
        'b.tunn:3000': false,
        'c.tunn:3000': true,
      });

      await store.write(
        BrowserStorageRepository.rewriteHostsKey,
        jsonEncode({
          'a.tunn:1': true,
          'b.tunn:2': true,
          'c.tunn:3': false,
        }),
      );
      final loaded = await repository.loadRewriteHosts();
      expect(loaded, {
        'b.tunn:2': true,
        'c.tunn:3': false,
      });
    });

    test('unreadable or wrong-shaped JSON loads an empty map', () async {
      final repository = BrowserStorageRepository(store);
      for (final raw in ['{"a":', 'not json', '["a.tunn:80"]', '42', '  ']) {
        await store.write(BrowserStorageRepository.rewriteHostsKey, raw);
        expect(
          await repository.loadRewriteHosts(),
          isEmpty,
          reason: 'raw: $raw',
        );
      }
    });
  });

  group('exit route', () {
    test('missing key loads empty string', () async {
      expect(await BrowserStorageRepository(store).loadExitRoute(), '');
    });

    test('round-trips non-empty policies and removes key when cleared', () async {
      final repository = BrowserStorageRepository(store);

      await repository.saveExitRoute('bypass:86');
      expect(
        await store.read(BrowserStorageRepository.exitRouteKey),
        'bypass:86',
      );
      expect(await BrowserStorageRepository(store).loadExitRoute(), 'bypass:86');

      await repository.saveExitRoute('only:86');
      expect(await BrowserStorageRepository(store).loadExitRoute(), 'only:86');

      // Saving empty or "all" deletes the stored key.
      await repository.saveExitRoute('');
      expect(await store.read(BrowserStorageRepository.exitRouteKey), isNull);
      expect(await BrowserStorageRepository(store).loadExitRoute(), '');

      await repository.saveExitRoute('bypass:86');
      await repository.saveExitRoute(' ALL ');
      expect(await store.read(BrowserStorageRepository.exitRouteKey), isNull);
      expect(await BrowserStorageRepository(store).loadExitRoute(), '');
    });

    test('normalizes stored "all" or whitespace to empty string on load', () async {
      await store.write(BrowserStorageRepository.exitRouteKey, ' all ');
      expect(await BrowserStorageRepository(store).loadExitRoute(), '');

      await store.write(BrowserStorageRepository.exitRouteKey, '   ');
      expect(await BrowserStorageRepository(store).loadExitRoute(), '');
    });
  });

  group('vpn mode', () {
    test('missing key loads false', () async {
      expect(await BrowserStorageRepository(store).loadVpnModeEnabled(), isFalse);
    });

    test('round-trips true and removes key when disabled', () async {
      final repository = BrowserStorageRepository(store);

      await repository.saveVpnModeEnabled(true);
      expect(
        await store.read(BrowserStorageRepository.vpnModeKey),
        'true',
      );
      expect(await BrowserStorageRepository(store).loadVpnModeEnabled(), isTrue);

      await repository.saveVpnModeEnabled(false);
      expect(await store.read(BrowserStorageRepository.vpnModeKey), isNull);
      expect(
        await BrowserStorageRepository(store).loadVpnModeEnabled(),
        isFalse,
      );
    });

    test('unexpected stored values load false', () async {
      await store.write(BrowserStorageRepository.vpnModeKey, 'yes');
      expect(await BrowserStorageRepository(store).loadVpnModeEnabled(), isFalse);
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
