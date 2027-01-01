import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import 'browser_test_support.dart';

void main() {
  late FakeBrowserDriverFactory factory;
  late BrowserWorkspaceController workspace;

  setUp(() {
    factory = FakeBrowserDriverFactory();
  });

  tearDown(() {
    workspace.dispose();
    factory.disposeAll();
  });

  BrowserWorkspaceController build({
    BrowserStorageRepository? storage,
    Future<TunnSocksEndpoint> Function()? startProxy,
  }) {
    workspace = BrowserWorkspaceController(
      startProxy: startProxy ?? () async => testSocksEndpoint,
      createDriver: factory.call,
      storage: storage,
    );
    return workspace;
  }

  group('proxy lifecycle', () {
    test('starts the proxy and exposes its endpoint', () async {
      var starts = 0;
      final controller = build(
        startProxy: () async {
          starts += 1;
          return testSocksEndpoint;
        },
      );

      expect(controller.status, BrowserProxyStatus.idle);
      await controller.ensureProxy();

      expect(starts, 1);
      expect(controller.status, BrowserProxyStatus.ready);
      expect(controller.endpoint, testSocksEndpoint);
      expect(controller.proxyState.proxyError, isNull);

      // A second call is a no-op while ready.
      await controller.ensureProxy();
      expect(starts, 1);
    });

    test('reports unavailable when the proxy cannot start', () async {
      final controller = build(
        startProxy: () async =>
            throw const AppFailure('the engine is missing from this build'),
      );

      await controller.ensureProxy();

      expect(controller.status, BrowserProxyStatus.unavailable);
      expect(controller.endpoint, isNull);
      expect(controller.proxyState.unavailableMessage, contains('engine is missing'));
    });

    test('re-points every live tab when a resume re-bound a new port', () async {
      final controller = build();
      await controller.ensureProxy();
      final first = controller.newTab();
      final second = controller.newTab();

      const rebound = TunnSocksEndpoint(addr: '127.0.0.1:60000');
      await controller.updateProxyEndpoint(rebound);

      expect(controller.endpoint, rebound);
      expect(factory.drivers[0].proxyUpdates, [
        ('127.0.0.1', 60000),
      ]);
      expect(factory.drivers[1].proxyUpdates, [
        ('127.0.0.1', 60000),
      ]);
      // The tabs themselves are untouched.
      expect(controller.tabs, containsAll(<BrowserTab>[first, second]));
    });

    test('an unchanged endpoint re-points nothing', () async {
      final controller = build();
      await controller.ensureProxy();
      controller.newTab();

      await controller.updateProxyEndpoint(testSocksEndpoint);

      expect(factory.drivers.single.proxyUpdates, isEmpty);
    });

    test('updateProxyEndpoint survives a tab closed while it awaits', () async {
      final controller = build();
      await controller.ensureProxy();
      final first = controller.newTab();
      controller.newTab();
      final gate = Completer<void>();
      factory.drivers[0].proxyGate = gate.future;

      const rebound = TunnSocksEndpoint(addr: '127.0.0.1:60000');
      final pending = controller.updateProxyEndpoint(rebound);
      await pumpEventQueue();
      await controller.closeTab(first.id);
      gate.complete();

      await expectLater(pending, completes);
      expect(factory.drivers[1].proxyUpdates, const <(String, int)>[
        ('127.0.0.1', 60000),
      ]);
    });
  });

  group('tabs', () {
    test('newTab creates a fresh driver and activates the new tab', () {
      final controller = build();

      final first = controller.newTab();
      expect(controller.tabCount, 1);
      expect(controller.activeTab!.id, first.id);
      expect(controller.activeIndex, 0);

      final second = controller.newTab();
      expect(controller.tabCount, 2);
      expect(controller.activeTab!.id, second.id);
      expect(controller.activeIndex, 1);
      expect(factory.drivers, hasLength(2));

      expect(first.id, isNot(second.id));
    });

    test('newTab with activate: false keeps the current tab active', () {
      final controller = build();
      final first = controller.newTab();
      final second = controller.newTab(activate: false);

      expect(controller.activeTab!.id, first.id);
      expect(controller.tabs.map((tab) => tab.id), contains(second.id));
    });

    test('switchTab makes the requested tab active', () {
      final controller = build();
      final first = controller.newTab();
      controller.newTab();

      controller.switchTab(first.id);
      expect(controller.activeTab!.id, first.id);

      // Unknown ids are ignored.
      controller.switchTab('nope');
      expect(controller.activeTab!.id, first.id);
    });

    test('closeTab falls back to the neighbour and empties on the last tab',
        () async {
      final controller = build();
      final first = controller.newTab();
      final second = controller.newTab();
      final third = controller.newTab();
      expect(controller.activeTab!.id, third.id);

      // Closing the active tab falls back to the next one (or the previous at
      // the end).
      await controller.closeTab(third.id);
      expect(controller.activeTab!.id, second.id);

      await controller.closeTab(first.id);
      expect(controller.activeTab!.id, second.id);
      expect(controller.tabCount, 1);

      await controller.closeTab(second.id);
      expect(controller.hasTabs, isFalse);
      expect(controller.tabCount, 0);
      expect(controller.activeTab, isNull);
    });

    test('closing the active middle tab activates the shifted neighbour',
        () async {
      final controller = build();
      final first = controller.newTab();
      final middle = controller.newTab();
      final last = controller.newTab();
      controller.switchTab(middle.id);
      expect(controller.activeTab!.id, middle.id);

      await controller.closeTab(middle.id);

      // The tab that slid into the closed index takes over.
      expect(controller.activeTab!.id, last.id);
      expect(controller.tabs.map((tab) => tab.id), [first.id, last.id]);
    });

    test('closeAllTabs drops every tab', () async {
      final controller = build();
      controller.newTab();
      controller.newTab();

      await controller.closeAllTabs();

      expect(controller.hasTabs, isFalse);
      expect(controller.activeTab, isNull);
    });

    test('switchAdjacentTab steps and clamps at the boundaries', () {
      final controller = build();
      // Fewer than two tabs: a no-op.
      expect(controller.tabState.switchAdjacentTab(1), isFalse);
      controller.newTab();
      expect(controller.tabState.switchAdjacentTab(1), isFalse);

      controller.newTab();
      controller.newTab();
      expect(controller.activeIndex, 2);

      // At the last tab, forward is a no-op.
      expect(controller.tabState.switchAdjacentTab(1), isFalse);
      expect(controller.activeIndex, 2);

      // Backwards steps one tab at a time and reports the move.
      expect(controller.tabState.switchAdjacentTab(-1), isTrue);
      expect(controller.activeIndex, 1);
      expect(controller.tabState.switchAdjacentTab(-1), isTrue);
      expect(controller.activeIndex, 0);

      // At the first tab, backwards is a no-op.
      expect(controller.tabState.switchAdjacentTab(-1), isFalse);
      expect(controller.activeIndex, 0);

      // Forward returns.
      expect(controller.tabState.switchAdjacentTab(1), isTrue);
      expect(controller.activeIndex, 1);
    });
  });

  group('openUrl', () {
    test('creates a tab, auto-qualifies a room node, and remembers the URL',
        () async {
      final controller = build();
      controller.updateNodes(const [
        RoomNode(name: 'laptop', status: NodeStatus.online),
      ]);

      await controller.openUrl('laptop:8080');

      expect(controller.tabCount, 1);
      expect(factory.last.loads, ['http://laptop.tunn:8080']);
      expect(controller.url, 'http://laptop.tunn:8080');
      expect(controller.tabState.hasPage, isTrue);
      expect(controller.libraryState.recentUrls, ['http://laptop.tunn:8080']);
    });

    test('leaves a non-node host unqualified', () async {
      final controller = build();
      controller.updateNodes(const [RoomNode(name: 'laptop', status: NodeStatus.online)]);

      await controller.openUrl('example.com');

      expect(factory.last.loads, ['http://example.com']);
    });

    test('navigates the active tab rather than opening a new one by default', () async {
      final controller = build();
      controller.newTab();

      await controller.openUrl('http://a.tunn');
      await controller.openUrl('http://b.tunn');

      expect(controller.tabCount, 1);
      expect(factory.last.loads, ['http://a.tunn', 'http://b.tunn']);
    });

    test('inNewTab opens a new tab without overwriting an existing tab', () async {
      final controller = build();
      await controller.openUrl('http://workstation-a.tunn:3000');
      await controller.openUrl('http://build-node.tunn:8080', inNewTab: true);

      expect(controller.tabCount, 2);
      expect(controller.tabs.map((tab) => tab.url), [
        'http://workstation-a.tunn:3000',
        'http://build-node.tunn:8080',
      ]);
      expect(controller.activeTab?.url, 'http://build-node.tunn:8080');
    });

    test('openBookmark with inNewTab opens a new tab and preserves existing tab', () async {
      final controller = build();
      await controller.openUrl('http://workstation-a.tunn:3000');

      await controller.openBookmark(
        BrowserBookmark(
          url: 'http://build-node.tunn:5173',
          title: 'Build App',
          createdAt: DateTime.utc(2026),
        ),
        inNewTab: true,
      );

      expect(controller.tabCount, 2);
      expect(controller.tabs[0].url, 'http://workstation-a.tunn:3000');
      expect(controller.tabs[0].standalone, isFalse);
      expect(controller.tabs[1].url, 'http://build-node.tunn:5173');
      expect(controller.tabs[1].standalone, isTrue);
      expect(controller.activeTab?.url, 'http://build-node.tunn:5173');
    });

    test('a blank address is ignored', () async {
      final controller = build();
      await controller.openUrl('   ');
      expect(controller.tabCount, 0);
      expect(factory.drivers, isEmpty);
    });

    test('recents de-duplicate and cap at the storage budget', () async {
      final storage = BrowserStorageRepository(MemoryKvStore(), maxRecent: 3);
      await storage.saveRecents(['http://a.tunn', 'http://b.tunn']);
      final controller = build(storage: storage);
      await controller.loadPersisted();

      await controller.openUrl('http://b.tunn'); // moves b to the front
      await controller.openUrl('http://c.tunn');
      await controller.openUrl('http://d.tunn');
      await pumpEventQueue();

      expect(controller.libraryState.recentUrls, [
        'http://d.tunn',
        'http://c.tunn',
        'http://b.tunn',
      ]);
      expect(await storage.loadRecents(), controller.libraryState.recentUrls);
    });
  });

  group('history persistence', () {
    test('loads the persisted bookmarks and recents once', () async {
      final store = CountingKvStore();
      final storage = BrowserStorageRepository(store);
      await storage.saveBookmarks([
        BrowserBookmark(
          url: 'http://box.tunn:3000',
          title: 'Box',
          createdAt: DateTime.utc(2026),
        ),
      ]);
      await storage.saveRecents(['http://dev-1.tunn:5173']);
      final writesBefore = store.writesFor(BrowserStorageRepository.recentsKey);

      final controller = build(storage: storage);
      await controller.loadPersisted();

      expect(controller.libraryState.bookmarks.single.url, 'http://box.tunn:3000');
      expect(controller.libraryState.bookmarks.single.title, 'Box');
      expect(controller.libraryState.recentUrls, ['http://dev-1.tunn:5173']);
      // Clean recents do not trigger a redundant rewrite on load.
      expect(store.writesFor(BrowserStorageRepository.recentsKey), writesBefore);
    });

    test('survives a restart: a second workspace reads what the first wrote',
        () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final first = build(storage: storage);
      await first.openUrl('http://box.tunn:3000');
      await pumpEventQueue();
      first.dispose();

      final second = build(storage: storage);
      await second.loadPersisted();

      expect(second.libraryState.recentUrls, ['http://box.tunn:3000']);
    });

    test('without a storage the history stays in memory', () async {
      final controller = build();
      await controller.openUrl('http://a.tunn');

      expect(controller.libraryState.recentUrls, ['http://a.tunn']);
      expect(controller.libraryState.bookmarks, isEmpty);
    });
  });

  group('bookmarks', () {
    (BrowserWorkspaceController, BrowserStorageRepository) withStorage() {
      final storage = BrowserStorageRepository(MemoryKvStore());
      return (build(storage: storage), storage);
    }

    test('toggling pins the active tab URL, then unpins it', () async {
      final (controller, storage) = withStorage();
      await controller.openUrl('http://box.tunn:3000');
      final driver = factory.last;
      driver.navigation.value = navigationState(
        url: 'http://box.tunn:3000',
        title: 'Box dev',
      );

      await controller.libraryState.toggleBookmark(
        url: controller.url,
        title: controller.title,
      );

      expect(controller.libraryState.isBookmarked('http://box.tunn:3000'), isTrue);
      expect(controller.libraryState.bookmarks.single.title, 'Box dev');

      await controller.libraryState.toggleBookmark(url: controller.url);

      expect(controller.libraryState.bookmarks, isEmpty);
      expect(controller.libraryState.isBookmarked('http://box.tunn:3000'), isFalse);
      expect(await storage.loadBookmarks(), isEmpty);
    });

    test('a blank URL is never pinned', () async {
      final (controller, storage) = withStorage();

      await controller.libraryState.toggleBookmark(url: '   ');

      expect(controller.libraryState.bookmarks, isEmpty);
      expect(await storage.loadBookmarks(), isEmpty);
    });

    test('an empty title falls back to the URL', () async {
      final (controller, _) = withStorage();

      await controller.libraryState.toggleBookmark(url: 'http://a.tunn:3000');

      expect(controller.libraryState.bookmarks.single.title, 'http://a.tunn:3000');
    });

    test('newest bookmark comes first and duplicates collapse', () async {
      final (controller, storage) = withStorage();

      await controller.libraryState.toggleBookmark(url: 'http://a.tunn', title: 'A');
      await controller.libraryState.toggleBookmark(url: 'http://b.tunn', title: 'B');
      await controller.libraryState.toggleBookmark(url: 'http://a.tunn', title: 'A');

      expect(controller.libraryState.bookmarks.map((bookmark) => bookmark.url), [
        'http://b.tunn',
      ]);
      expect(controller.libraryState.isBookmarked('http://a.tunn'), isFalse);
      expect((await storage.loadBookmarks()).map((b) => b.url), [
        'http://b.tunn',
      ]);
    });

    test('removeBookmark drops one entry and persists the rest', () async {
      final (controller, storage) = withStorage();
      await controller.libraryState.toggleBookmark(url: 'http://a.tunn', title: 'A');
      await controller.libraryState.toggleBookmark(url: 'http://b.tunn', title: 'B');

      await controller.libraryState.removeBookmark('http://a.tunn');

      expect(controller.libraryState.bookmarks.map((bookmark) => bookmark.url), [
        'http://b.tunn',
      ]);
      expect(await storage.loadBookmarks().then((b) => b.length), 1);

      // An unknown URL is a no-op.
      await controller.libraryState.removeBookmark('http://nope.tunn');
      expect(controller.libraryState.bookmarks, hasLength(1));
    });

    test('pinning stores the given icon and defaults to fullscreen', () async {
      final (controller, storage) = withStorage();

      await controller.libraryState.toggleBookmark(
        url: 'http://a.tunn:3000',
        title: 'A',
        iconDataUrl: 'data:image/png;base64,AAAA',
      );

      final pinned = controller.libraryState.bookmarks.single;
      expect(pinned.iconDataUrl, 'data:image/png;base64,AAAA');
      expect(pinned.standalone, isTrue);
      expect(
        (await storage.loadBookmarks()).single.iconDataUrl,
        'data:image/png;base64,AAAA',
      );
    });

    test('updateBookmark edits name, URL and fullscreen in place', () async {
      final (controller, storage) = withStorage();
      await storage.saveBookmarks([
        BrowserBookmark(
          url: 'http://a.tunn:3000',
          title: 'A',
          createdAt: DateTime.utc(2026),
        ),
        BrowserBookmark(
          url: 'http://b.tunn:3000',
          title: 'Vite App',
          createdAt: DateTime.utc(2026, 2, 2),
          iconDataUrl: 'data:image/png;base64,AAAA',
        ),
      ]);
      await controller.loadPersisted();

      await controller.libraryState.updateBookmark(
        'http://b.tunn:3000',
        title: '  Laptop dev  ',
        newUrl: 'b.tunn:5173',
        standalone: true,
      );

      // Same order, same createdAt and icon; new (trimmed) name, normalized
      // URL and the fullscreen flag.
      expect(controller.libraryState.bookmarks.map((b) => b.url), [
        'http://a.tunn:3000',
        'http://b.tunn:5173',
      ]);
      final edited = controller.libraryState.bookmarks[1];
      expect(edited.title, 'Laptop dev');
      expect(edited.standalone, isTrue);
      expect(edited.createdAt, DateTime.utc(2026, 2, 2));
      expect(edited.iconDataUrl, 'data:image/png;base64,AAAA');
      expect(controller.libraryState.isBookmarked('http://b.tunn:3000'), isFalse);

      final stored = await storage.loadBookmarks();
      expect(stored[1], edited);
    });

    test('updateBookmark ignores an unknown URL or a blank new URL', () async {
      final (controller, storage) = withStorage();
      await controller.libraryState.toggleBookmark(url: 'http://a.tunn:3000', title: 'A');

      await controller.libraryState.updateBookmark(
        'http://a.tunn:3000',
        title: 'B',
        newUrl: '   ',
        standalone: false,
      );
      await controller.libraryState.updateBookmark(
        'http://nope.tunn',
        title: 'Nope',
        newUrl: 'http://nope.tunn',
        standalone: false,
      );

      expect(controller.libraryState.bookmarks.single.title, 'A');
      expect(controller.libraryState.bookmarks.single.standalone, isTrue);
      expect((await storage.loadBookmarks()).single.title, 'A');
    });

    test('updateBookmark falls back to the URL for a blank name', () async {
      final (controller, _) = withStorage();
      await controller.libraryState.toggleBookmark(url: 'http://a.tunn:3000', title: 'A');

      await controller.libraryState.updateBookmark(
        'http://a.tunn:3000',
        title: '  ',
        newUrl: 'http://a.tunn:3000',
        standalone: false,
      );

      expect(controller.libraryState.bookmarks.single.title, 'http://a.tunn:3000');
    });

    test('updateBookmark onto another bookmark URL keeps URLs unique',
        () async {
      final (controller, _) = withStorage();
      await controller.libraryState.toggleBookmark(url: 'http://a.tunn:3000', title: 'A');
      await controller.libraryState.toggleBookmark(url: 'http://b.tunn:3000', title: 'B');

      await controller.libraryState.updateBookmark(
        'http://b.tunn:3000',
        title: 'B',
        newUrl: 'http://a.tunn:3000',
        standalone: false,
      );

      expect(controller.libraryState.bookmarks, hasLength(1));
      expect(controller.libraryState.bookmarks.single.title, 'B');
    });
  });

  group('recent edits', () {
    test('removeRecent drops one entry and persists the rest', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final controller = build(storage: storage);

      await controller.openUrl('http://a.tunn');
      await controller.openUrl('http://b.tunn');
      await pumpEventQueue();
      expect(controller.libraryState.recentUrls, ['http://b.tunn', 'http://a.tunn']);

      await controller.libraryState.removeRecent('http://b.tunn');

      expect(controller.libraryState.recentUrls, ['http://a.tunn']);
      expect(await storage.loadRecents(), ['http://a.tunn']);

      await controller.libraryState.removeRecent('http://nope.tunn');
      expect(controller.libraryState.recentUrls, ['http://a.tunn']);
    });

    test('clearRecents empties the list but keeps the bookmarks', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final controller = build(storage: storage);
      await controller.openUrl('http://a.tunn');
      await controller.openUrl('http://b.tunn');
      await controller.libraryState.toggleBookmark(url: 'http://a.tunn', title: 'A');
      expect(controller.libraryState.recentUrls, ['http://b.tunn']);

      await controller.libraryState.clearRecents();

      expect(controller.libraryState.recentUrls, isEmpty);
      expect(await storage.loadRecents(), isEmpty);
      expect(controller.libraryState.bookmarks, hasLength(1));
    });
  });

  group('target=_blank', () {
    test('a new-tab request from the active tab opens and activates a tab',
        () async {
      final controller = build();
      final first = controller.newTab();

      factory.drivers.first.emitOpenNewTab('http://api.tunn:8080/admin');
      await pumpEventQueue();

      expect(controller.tabCount, 2);
      expect(controller.activeTab!.id, isNot(first.id));
      expect(factory.last.loads, ['http://api.tunn:8080/admin']);
    });

    test('a blank new-tab request is ignored', () async {
      final controller = build();
      controller.newTab();

      factory.drivers.first.emitOpenNewTab('   ');
      await pumpEventQueue();

      expect(controller.tabCount, 1);
    });
  });

  group('per-tab navigation', () {
    test('exposes the active tab navigation state', () {
      final controller = build();
      final tab = controller.newTab();

      factory.drivers.single.navigation.value = navigationState(
        url: 'http://laptop.tunn:8080/login',
        title: 'Sign in',
        canGoBack: true,
        canGoForward: true,
        isLoading: true,
        progress: 0.4,
      );

      expect(controller.url, 'http://laptop.tunn:8080/login');
      expect(controller.title, 'Sign in');
      expect(controller.tabState.canGoBack, isTrue);
      expect(controller.tabState.canGoForward, isTrue);
      expect(controller.tabState.isLoading, isTrue);
      expect(controller.tabState.progress, 0.4);
      expect(tab.id, controller.activeTab!.id);
    });

    test('retry clears the error and reloads the failed URL', () async {
      final controller = build();
      final tab = controller.newTab();

      factory.drivers.single.error.value = const BrowserLoadError(
        url: 'http://gpu.tunn:3000',
        code: browserCannotConnectToHostErrorCode,
        message: 'Could not connect to the server.',
      );

      await tab.retry();

      expect(factory.drivers.single.clears, 1);
      expect(tab.lastError, isNull);
      expect(factory.drivers.single.loads, ['http://gpu.tunn:3000']);
    });

    test('navigation commands reach the active tab', () async {
      final controller = build();
      final tab = controller.newTab();

      await tab.goBack();
      await tab.goForward();
      await tab.reload();
      await tab.stop();

      expect(factory.drivers.single.backs, 1);
      expect(factory.drivers.single.forwards, 1);
      expect(factory.drivers.single.reloads, 1);
      expect(factory.drivers.single.stops, 1);
    });
  });

  group('page actions', () {
    test('page zoom is per-tab and steps through the factors', () async {
      final controller = build();
      final first = controller.newTab(url: 'http://a.tunn:3000');
      final second = controller.newTab(url: 'http://b.tunn:3000');

      // Both tabs start at the natural zoom, and the workspace reads the active
      // (second) tab's zoom.
      expect(first.pageZoom, 1.0);
      expect(second.pageZoom, 1.0);
      expect(controller.tabState.pageZoom, 1.0);

      await first.zoomIn();

      expect(first.pageZoom, 1.15);
      expect(second.pageZoom, 1.0);
      expect(controller.tabState.pageZoom, 1.0);
      expect(factory.drivers[0].pageZooms, [1.15]);
      expect(factory.drivers[1].pageZooms, isEmpty);

      await first.zoomOut();
      expect(first.pageZoom, 1.0);
      expect(factory.drivers[0].pageZooms, [1.15, 1.0]);

      // The workspace's own stepping reaches the active tab only.
      await controller.tabState.zoomIn();
      expect(second.pageZoom, 1.15);
      expect(first.pageZoom, 1.0);
      expect(factory.drivers[1].pageZooms, [1.15]);

      await controller.tabState.resetZoom();
      expect(second.pageZoom, 1.0);
      expect(factory.drivers[1].pageZooms, [1.15, 1.0]);
    });

    test('zoomIn/zoomOut clamp at the ends of the factor list', () async {
      final controller = build();
      final tab = controller.newTab();

      // Down to the minimum: 1.0 -> 0.9 -> 0.75 -> 0.5, then no further.
      await tab.zoomOut();
      await tab.zoomOut();
      await tab.zoomOut();
      expect(tab.pageZoom, 0.5);
      expect(tab.canZoomOut, isFalse);
      final atMin = factory.drivers.single.pageZooms.length;
      await tab.zoomOut();
      expect(tab.pageZoom, 0.5);
      expect(factory.drivers.single.pageZooms.length, atMin);

      // Up to the maximum, then no further.
      for (var i = 0; i < 20; i++) {
        await tab.zoomIn();
      }
      expect(tab.pageZoom, 3.0);
      expect(tab.canZoomIn, isFalse);
      final atMax = factory.drivers.single.pageZooms.length;
      await tab.zoomIn();
      expect(factory.drivers.single.pageZooms.length, atMax);
    });

    test('setPageZoom clamps and only tells the driver when it changes',
        () async {
      final controller = build();
      final tab = controller.newTab();

      await tab.setPageZoom(1.0);
      expect(factory.drivers.single.pageZooms, isEmpty);

      await tab.setPageZoom(5.0);
      expect(tab.pageZoom, 3.0);
      expect(factory.drivers.single.pageZooms, [3.0]);

      await tab.setPageZoom(0.1);
      expect(tab.pageZoom, 0.5);
      expect(factory.drivers.single.pageZooms, [3.0, 0.5]);

      await tab.setPageZoom(1.0);
      expect(tab.pageZoom, 1.0);
      expect(tab.canZoomIn, isTrue);
      expect(tab.canZoomOut, isTrue);
    });

    test('the chrome collapse follows the driver and can be forced open',
        () async {
      final controller = build();
      final tab = controller.newTab(url: 'http://a.tunn:3000');

      expect(controller.tabState.chromeCollapsed, isFalse);

      factory.drivers.single.emitChromeCollapsed(true);
      await pumpEventQueue();
      expect(tab.chromeCollapsed, isTrue);
      expect(controller.tabState.chromeCollapsed, isTrue);

      controller.tabState.expandChrome();
      expect(controller.tabState.chromeCollapsed, isFalse);

      // The driver stays collapsed, but the tab's own state was reset.
      factory.drivers.single.emitChromeCollapsed(true);
      await pumpEventQueue();
      expect(controller.tabState.chromeCollapsed, isTrue);
    });

    test('find, clear-find and clear-site-data reach the active tab', () async {
      final controller = build();
      controller.newTab(url: 'http://a.tunn:3000');
      factory.drivers.single.findResult = const BrowserFindResult(
        activeMatch: 3,
        totalMatches: 4,
      );

      final result = await controller.tabState.findInPage('log', forward: false);
      await controller.tabState.clearFindInPage();
      await controller.tabState.clearSiteData();

      expect(factory.drivers.single.finds, [('log', false)]);
      expect(result, const BrowserFindResult(activeMatch: 3, totalMatches: 4));
      expect(factory.drivers.single.findClears, 1);
      expect(factory.drivers.single.siteDataClears, 1);
    });

    test('the page actions are inert with no tab open', () async {
      final controller = build();

      expect(await controller.tabState.findInPage('log'), BrowserFindResult.none);
      await controller.tabState.clearFindInPage();
      await controller.tabState.setPageZoom(1.5);
      await controller.tabState.zoomIn();
      await controller.tabState.zoomOut();
      await controller.tabState.resetZoom();
      controller.tabState.expandChrome();
      await controller.tabState.clearSiteData();

      expect(controller.tabState.pageZoom, 1.0);
      expect(controller.tabState.chromeCollapsed, isFalse);
    });
  });

  group('tab session persistence', () {
    const a = 'http://a.tunn:3000';
    const b = 'http://b.tunn:8080';
    const c = 'http://c.tunn:9090';

    test('restores the saved tabs and active index across a restart', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final first = build(storage: storage);
      await first.openUrl(a);
      first.newTab(url: b);
      first.newTab(url: c);
      await pumpEventQueue();
      expect(first.activeIndex, 2);
      first.dispose();

      final driversBefore = factory.drivers.length;
      final second = build(storage: storage);
      await second.loadPersisted();

      expect(second.tabs.map((tab) => tab.url), [a, b, c]);
      expect(second.activeIndex, 2);
      expect(second.activeTab!.url, c);
      // The restored tabs were seeded, not loaded: no web view was told to load
      // a URL before it is mounted.
      final restored = factory.drivers.skip(driversBefore);
      expect(restored, hasLength(3));
      expect(restored.every((driver) => driver.loads.isEmpty), isTrue);
    });

    test('a blank saved session leaves no tabs open', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      await storage.saveTabSession(BrowserTabSession.empty);
      final controller = build(storage: storage);

      await controller.loadPersisted();

      expect(controller.hasTabs, isFalse);
      expect(controller.activeTab, isNull);
    });

    test('persists on open, switch, close and closeAllTabs', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final controller = build(storage: storage);

      final first = controller.newTab(url: a);
      controller.newTab(url: b);
      await pumpEventQueue();
      expect(
        await storage.loadTabSession(),
        const BrowserTabSession(urls: [a, b], activeIndex: 1),
      );

      controller.switchTab(first.id);
      await pumpEventQueue();
      expect(
        await storage.loadTabSession(),
        const BrowserTabSession(urls: [a, b]),
      );

      await controller.closeTab(first.id);
      await pumpEventQueue();
      expect(
        await storage.loadTabSession(),
        const BrowserTabSession(urls: [b]),
      );

      await controller.closeAllTabs();
      await pumpEventQueue();
      expect(await storage.loadTabSession(), BrowserTabSession.empty);
    });

    test('persists when a tab reports a new URL', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final controller = build(storage: storage);
      final tab = controller.newTab(url: a);
      await pumpEventQueue();

      factory.last.navigation.value = navigationState(url: '$a/login');
      await pumpEventQueue();

      expect(tab.url, '$a/login');
      expect(
        await storage.loadTabSession(),
        const BrowserTabSession(urls: ['$a/login']),
      );
    });

    test('does not rewrite storage on progress ticks with an unchanged URL',
        () async {
      final store = CountingKvStore();
      final controller = build(storage: BrowserStorageRepository(store));
      controller.newTab(url: a);
      await pumpEventQueue();
      final writes = store.writesFor(BrowserStorageRepository.tabsKey);
      expect(writes, greaterThan(0));

      // Loading progress ticks do not change the URL, so nothing is rewritten.
      factory.last.navigation.value = navigationState(
        url: a,
        isLoading: true,
        progress: 0.2,
      );
      await pumpEventQueue();
      factory.last.navigation.value = navigationState(
        url: a,
        isLoading: true,
        progress: 0.8,
      );
      await pumpEventQueue();

      expect(store.writesFor(BrowserStorageRepository.tabsKey), writes);
    });

    test('persists only the tabs with a URL, adjusting the active index',
        () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final controller = build(storage: storage);

      controller.newTab(url: a);
      controller.newTab(); // a blank new tab, never persisted
      controller.newTab(url: c);
      await pumpEventQueue();

      expect(
        await storage.loadTabSession(),
        const BrowserTabSession(urls: [a, c], activeIndex: 1),
      );
    });

    test('caps the persisted tabs at the storage budget', () async {
      final storage = BrowserStorageRepository(
        MemoryKvStore(),
        maxPersistedTabs: 2,
      );
      final controller = build(storage: storage);

      controller.newTab(url: a);
      controller.newTab(url: b);
      controller.newTab(url: c);
      await pumpEventQueue();

      expect(
        await storage.loadTabSession(),
        const BrowserTabSession(urls: [a, b], activeIndex: 1),
      );
    });

    test('without a storage the tabs stay in memory', () async {
      final controller = build();
      controller.newTab(url: a);

      expect(controller.tabs.single.url, a);
    });
  });

  group('opening a bookmark', () {
    test('applies its fullscreen flag to the active tab and navigates',
        () async {
      final controller = build();
      final bookmark = BrowserBookmark(
        url: 'http://laptop.tunn:7317',
        title: 'Chat',
        createdAt: DateTime.utc(2026),
      );

      await controller.openBookmark(bookmark);

      expect(controller.tabCount, 1);
      expect(controller.tabState.activeStandalone, isTrue);
      expect(factory.last.loads, ['http://laptop.tunn:7317']);
      expect(controller.libraryState.recentUrls, isEmpty);

      // Opening a second bookmark opens its own bound slot (leaving fullscreen)
      // without clobbering the first bookmark's live slot.
      await controller.openBookmark(
        bookmark.copyWith(url: 'http://box.tunn:3000', standalone: false),
      );
      expect(controller.tabCount, 2);
      expect(controller.tabs[0].standalone, isTrue);
      expect(controller.tabState.activeStandalone, isFalse);
      expect(factory.last.loads.last, 'http://box.tunn:3000');
    });
  });

  group('favicon', () {
    test('the active tab reads the driver favicon', () async {
      final controller = build();
      controller.newTab();

      expect(controller.activeTab!.favicon, isNull);
      factory.last.emitFavicon('data:image/png;base64,AAAA');
      expect(controller.activeTab!.favicon, 'data:image/png;base64,AAAA');
    });
  });

  group('isolated floating tabs', () {
    const a = 'http://a.tunn:3000';
    const b = 'http://b.tunn:8080';
    const t1 = 'https://github.com/org/repo/pull/42';
    const t2 = 'https://github.com/org/repo/issues/99';

    test(
      'floating tabs stay strictly isolated from Room tabs, tabCount, activeTab, and persisted storage',
      () async {
        final storage = BrowserStorageRepository(MemoryKvStore());
        final controller = build(storage: storage);
        controller.newTab(url: a);
        final floating = controller.rootTabState.openFloatingTab(
          nodeId: 'node-a',
          url: t1,
          commentModeEnabled: true,
        );
        await pumpEventQueue();

        // Main Room workspace never sees floating tabs.
        expect(controller.tabCount, 1);
        expect(controller.tabs.map((t) => t.url), [a]);
        expect(controller.activeTab?.url, a);
        expect(controller.tabById(floating.id), isNull);
        expect(controller.rootTabState.floatingTabCount, 1);
        expect(controller.rootTabState.floatingTabById(floating.id), same(floating));
        expect(floating.commentModeEnabled, isTrue);

        // Storage persists only Room tabs.
        final saved = await storage.loadTabSession();
        expect(saved.urls, [a]);
        expect(saved.activeIndex, 0);

        // Scoped view sees ONLY node-a's floating tabs (never Room tabs or node-b).
        controller.rootTabState.openFloatingTab(nodeId: 'node-b', url: t2);
        final scopedA = controller.scopedForFloatingNode('node-a');
        expect(scopedA.tabCount, 1);
        expect(scopedA.tabs.map((t) => t.id), [floating.id]);
        expect(scopedA.activeTab, same(floating));
        expect(scopedA.tabById(controller.activeTab!.id), isNull);
        scopedA.dispose();

        // Disposing the scoped view leaves parent & floating tabs intact.
        expect(controller.isDisposed, isFalse);
        expect(controller.rootTabState.floatingTabById(floating.id), same(floating));
      },
    );

    test(
      'target=_blank inside a floating tab navigates in place instead of spawning a hidden tab',
      () async {
        final controller = build();
        controller.newTab(url: a);
        final floating = controller.rootTabState.openFloatingTab(
          nodeId: 'node-a',
          url: t1,
        );
        final floatingDriver = factory.drivers.last;

        floatingDriver.emitOpenNewTab(t2);
        await pumpEventQueue();

        // Room tabs remain untouched.
        expect(controller.tabCount, 1);
        expect(controller.tabs.map((t) => t.url), [a]);
        // Node-a floating scope keeps the single tab navigated in place.
        expect(
          controller.rootTabState.floatingTabsForNode('node-a'),
          [floating],
        );
        expect(floating.url, t2);
        expect(floatingDriver.loads, [t1, t2]);
      },
    );

    test(
      'openBookmark inside a floating scope navigates without forcing fullscreen',
      () async {
        final controller = build();
        final floating = controller.rootTabState.openFloatingTab(
          nodeId: 'node-a',
          url: t1,
        );
        final scoped = controller.scopedForFloatingNode('node-a');
        addTearDown(scoped.dispose);

        await scoped.openBookmark(
          BrowserBookmark(
            url: 'http://dashboard.tunn:8080',
            title: 'Dashboard',
            createdAt: DateTime.utc(2026, 12, 30),
          ),
        );

        expect(floating.url, 'http://dashboard.tunn:8080');
        expect(floating.standalone, isFalse);
        expect(scoped.tabCount, 1);
      },
    );

    test(
      'updateProxyEndpoint and clearProxyOnTabs cover both Room and floating tabs',
      () async {
        final controller = build();
        controller.newTab(url: a);
        controller.rootTabState.openFloatingTab(nodeId: 'node-a', url: t1);
        await pumpEventQueue();

        const rebound = TunnSocksEndpoint(addr: '127.0.0.1:54322');
        await controller.updateProxyEndpoint(rebound);
        expect(factory.drivers[0].proxyUpdates.last.$2, 54322);
        expect(factory.drivers[1].proxyUpdates.last.$2, 54322);

        await controller.rootTabState.clearProxyOnTabs();
        expect(factory.drivers[0].proxyUpdates.last.$2, 0);
        expect(factory.drivers[1].proxyUpdates.last.$2, 0);
      },
    );

    test(
      'closeAllTabs preserves floating tabs by default; includeFloating closes both; closeUnfloatedTabsForNode keeps floated tabs',
      () async {
        final controller = build();
        controller.newTab(url: a);
        controller.newTab(url: b);
        final kept = controller.rootTabState.openFloatingTab(nodeId: 'node-a', url: t1);
        final dropped = controller.rootTabState.openFloatingTab(nodeId: 'node-a', url: t2);

        await controller.rootTabState.closeUnfloatedTabsForNode(
          'node-a',
          keepTabIds: {kept.id},
        );
        expect(controller.rootTabState.floatingTabById(kept.id), same(kept));
        expect(controller.rootTabState.floatingTabById(dropped.id), isNull);

        // Room Close-all never touches floating tabs.
        await controller.closeAllTabs();
        expect(controller.tabCount, 0);
        expect(controller.rootTabState.floatingTabCount, 1);
        expect(controller.rootTabState.floatingTabById(kept.id), same(kept));

        // Room teardown closes everything.
        await controller.closeAllTabs(includeFloating: true);
        expect(controller.rootTabState.floatingTabCount, 0);
        expect(controller.rootTabState.floatingTabById(kept.id), isNull);
      },
    );
  });

  group('sub-state isolation', () {
    test(
      'proxy state changes notify proxyState only, not tabState or libraryState',
      () async {
        final controller = build();
        controller.newTab(url: 'http://box.tunn:3000');

        var proxyNotifies = 0;
        var tabNotifies = 0;
        var libraryNotifies = 0;
        controller.proxyState.addListener(() => proxyNotifies += 1);
        controller.tabState.addListener(() => tabNotifies += 1);
        controller.libraryState.addListener(() => libraryNotifies += 1);

        await controller.ensureProxy();
        expect(proxyNotifies, greaterThan(0));
        expect(tabNotifies, 0);
        expect(libraryNotifies, 0);

        final afterEnsure = proxyNotifies;
        await controller.updateProxyEndpoint(
          const TunnSocksEndpoint(addr: '127.0.0.1:60001'),
        );
        expect(proxyNotifies, afterEnsure + 1);
        expect(tabNotifies, 0);
        expect(libraryNotifies, 0);

        final afterUpdate = proxyNotifies;
        controller.proxyState.resetProxy();
        expect(proxyNotifies, afterUpdate + 1);
        expect(tabNotifies, 0);
        expect(libraryNotifies, 0);
      },
    );

    test(
      'bookmark, history, and node changes notify libraryState only',
      () async {
        final controller = build();
        await controller.ensureProxy();
        controller.newTab(url: 'http://box.tunn:3000');

        var proxyNotifies = 0;
        var tabNotifies = 0;
        var libraryNotifies = 0;
        controller.proxyState.addListener(() => proxyNotifies += 1);
        controller.tabState.addListener(() => tabNotifies += 1);
        controller.libraryState.addListener(() => libraryNotifies += 1);

        await controller.libraryState.toggleBookmark(
          url: 'http://box.tunn:3000',
          title: 'Box',
        );
        expect(libraryNotifies, 1);

        await controller.libraryState.updateBookmark(
          'http://box.tunn:3000',
          title: 'Box Dev',
          newUrl: 'http://box.tunn:3000',
          standalone: true,
        );
        expect(libraryNotifies, 2);

        await controller.libraryState.removeBookmark('http://box.tunn:3000');
        expect(libraryNotifies, 3);

        controller.libraryState.remember('http://box.tunn:3000');
        controller.libraryState.remember('http://gpu.tunn:8080');
        expect(libraryNotifies, 5);

        await controller.libraryState.removeRecent('http://box.tunn:3000');
        expect(libraryNotifies, 6);

        await controller.libraryState.clearRecents();
        expect(libraryNotifies, 7);

        const nodes = <RoomNode>[RoomNode(name: 'laptop', status: NodeStatus.online)];
        controller.updateNodes(nodes);
        expect(libraryNotifies, 8);
        // Identical node list does not redundantly notify.
        controller.updateNodes(nodes);
        expect(libraryNotifies, 8);

        expect(proxyNotifies, 0);
        expect(tabNotifies, 0);
      },
    );

    test(
      'tab changes notify tabState only, not proxyState or libraryState',
      () async {
        final controller = build();
        await controller.ensureProxy();

        var proxyNotifies = 0;
        var tabNotifies = 0;
        var libraryNotifies = 0;
        controller.proxyState.addListener(() => proxyNotifies += 1);
        controller.tabState.addListener(() => tabNotifies += 1);
        controller.libraryState.addListener(() => libraryNotifies += 1);

        final first = controller.newTab(url: 'http://a.tunn:3000');
        final second = controller.newTab(url: 'http://b.tunn:3000');
        controller.switchTab(first.id);
        controller.tabState.switchAdjacentTab(1);
        controller.tabState.setStandalone(true);
        await second.navigate('http://b.tunn:3000/next');
        factory.last.navigation.value = const BrowserNavigationState(
          url: 'http://b.tunn:3000/next',
          title: 'Next',
          canGoBack: true,
          canGoForward: false,
          isLoading: false,
          progress: 1.0,
        );
        await controller.closeTab(first.id);
        await controller.closeAllTabs();

        expect(tabNotifies, greaterThan(0));
        expect(proxyNotifies, 0);
        expect(libraryNotifies, 0);
      },
    );

    test(
      'standaloneListenable only notifies when activeStandalone && hasPage changes',
      () async {
        final controller = build();
        var standaloneNotifies = 0;
        controller.tabState.standaloneListenable.addListener(
          () => standaloneNotifies += 1,
        );

        expect(controller.tabState.standaloneListenable.value, isFalse);

        // Blank tab: toggling standalone does not activate standaloneListenable
        // until the tab actually has a page.
        final first = controller.newTab();
        controller.tabState.setStandalone(true);
        expect(controller.tabState.standaloneListenable.value, isFalse);
        expect(standaloneNotifies, 0);

        // Navigating gives it a page -> flips to true (1 notification).
        await first.navigate('http://a.tunn:3000');
        expect(controller.tabState.standaloneListenable.value, isTrue);
        expect(standaloneNotifies, 1);

        // Regular navigation while still standalone does not re-notify.
        await first.navigate('http://a.tunn:3000/page2');
        expect(controller.tabState.standaloneListenable.value, isTrue);
        expect(standaloneNotifies, 1);

        // Adding and switching between non-standalone tabs flips to false once.
        final second = controller.newTab(url: 'http://b.tunn:3000');
        expect(controller.tabState.standaloneListenable.value, isFalse);
        expect(standaloneNotifies, 2);

        final third = controller.newTab(url: 'http://c.tunn:3000');
        controller.switchTab(second.id);
        controller.switchTab(third.id);
        expect(controller.tabState.standaloneListenable.value, isFalse);
        expect(standaloneNotifies, 2);

        // Switching back to the standalone tab flips to true.
        controller.switchTab(first.id);
        expect(controller.tabState.standaloneListenable.value, isTrue);
        expect(standaloneNotifies, 3);

        // Closing the standalone tab falls back to a non-standalone tab.
        await controller.closeTab(first.id);
        expect(controller.tabState.standaloneListenable.value, isFalse);
        expect(standaloneNotifies, 4);
      },
    );
  });

  group('rewrite Host to localhost', () {
    test('defaults off, toggles per origin, and isolates across ports', () async {
      final controller = build();
      var tabStateNotifications = 0;
      controller.tabState.addListener(() => tabStateNotifications += 1);

      // No active tab -> no-op returning null.
      expect(controller.tabState.activeRewriteHost, isFalse);
      expect(controller.toggleRewriteHostForActivePage(), isNull);
      expect(tabStateNotifications, 0);

      final tabA = controller.newTab(url: 'http://laptop.tunn:5173/app');
      final tabB = controller.newTab(url: 'http://laptop.tunn:3000/api');
      controller.switchTab(tabA.id);
      tabStateNotifications = 0;

      expect(controller.tabState.activeRewriteHost, isFalse);
      expect(
        controller.tabState.rewriteHostEnabledForUrl('http://laptop.tunn:5173/other'),
        isFalse,
      );

      // Toggling ON affects only laptop.tunn:5173 (case-insensitive, any path)
      // and notifies tabState.
      expect(controller.toggleRewriteHostForActivePage(), isTrue);
      expect(tabStateNotifications, 1);
      expect(controller.tabState.activeRewriteHost, isTrue);
      expect(
        controller.tabState.rewriteHostEnabledForUrl('http://LAPTOP.TUNN:5173/settings'),
        isTrue,
      );
      expect(
        controller.tabState.rewriteHostEnabledForUrl('http://laptop.tunn:3000/api'),
        isFalse,
      );

      // Switching to port 3000 shows OFF.
      controller.switchTab(tabB.id);
      expect(controller.tabState.activeRewriteHost, isFalse);

      // Switching back to port 5173 preserves ON, then toggling OFF disables it.
      controller.switchTab(tabA.id);
      expect(controller.tabState.activeRewriteHost, isTrue);
      expect(controller.toggleRewriteHostForActivePage(), isFalse);
      expect(controller.tabState.activeRewriteHost, isFalse);
    });

    test('returns null no-op on https://*.tunn and non-.tunn URLs', () {
      final controller = build();
      controller.newTab(url: 'https://laptop.tunn:5173');
      expect(controller.toggleRewriteHostForActivePage(), isNull);
      expect(controller.tabState.activeRewriteHost, isFalse);

      controller.newTab(url: 'https://example.com');
      expect(controller.toggleRewriteHostForActivePage(), isNull);
      expect(controller.tabState.activeRewriteHost, isFalse);
    });
  });

  group('Bookmark Slot Ownership deduplication', () {
    test('Rule 1: tapping bookmark reuses live bound slot across sub-path navigation without duplicating', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final bookmark = BrowserBookmark(
        url: 'http://dashboard.tunn:8080/',
        title: 'Dashboard',
        createdAt: DateTime.utc(2026, 12, 26),
      );
      await storage.saveBookmarks([bookmark]);
      final controller = build(storage: storage);
      await controller.loadPersisted();

      await controller.openBookmark(bookmark, inNewTab: true);
      expect(controller.tabCount, 1);
      final slotTab = controller.activeTab!;
      expect(slotTab.bookmarkUrl, 'http://dashboard.tunn:8080');
      expect(slotTab.standalone, isTrue);

      // Simulate navigating to a sub-path inside the live slot.
      factory.drivers.single.navigation.value = navigationState(
        url: 'http://dashboard.tunn:8080/tasks/123',
        title: 'Task 123',
      );
      final other = controller.newTab(url: 'http://metrics.tunn:3000');
      expect(controller.activeTab!.id, other.id);

      // Re-opening bookmark switches back to slotTab without reloading or duplicating.
      await controller.openBookmark(bookmark, inNewTab: true);
      expect(controller.tabCount, 2);
      expect(controller.activeTab!.id, slotTab.id);
      expect(slotTab.url, 'http://dashboard.tunn:8080/tasks/123');

      // Reset to home navigates the live slot back to bookmark.url.
      await controller.resetBookmarkSlot(bookmark);
      expect(controller.tabCount, 2);
      expect(controller.activeTab!.id, slotTab.id);
      expect(factory.drivers.first.loads.last, 'http://dashboard.tunn:8080/');

      // forceUnbound opens an unbound temporary copy without disturbing the slot.
      await controller.openBookmark(bookmark, inNewTab: true, forceUnbound: true);
      expect(controller.tabCount, 3);
      expect(controller.activeTab!.id, isNot(slotTab.id));
      expect(controller.activeTab!.bookmarkUrl, isNull);
    });

    test('Rule 3: openSmartUrl never hijacks bookmark slot by prefix; exact-matches live tab or unopened bookmark', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final bookmark = BrowserBookmark(
        url: 'http://dashboard.tunn:8080',
        title: 'Dashboard',
        createdAt: DateTime.utc(2026, 12, 26),
      );
      await storage.saveBookmarks([bookmark]);
      final controller = build(storage: storage);
      await controller.loadPersisted();

      // Exact-matching an unopened bookmark opens & binds that bookmark slot.
      await controller.openSmartUrl('http://dashboard.tunn:8080/');
      expect(controller.tabCount, 1);
      final slotTab = controller.activeTab!;
      expect(slotTab.bookmarkUrl, 'http://dashboard.tunn:8080');
      expect(slotTab.standalone, isTrue);

      // Opening a sub-path URL does NOT hijack the bookmark slot; opens a new temporary tab.
      await controller.openSmartUrl('http://dashboard.tunn:8080/settings');
      expect(controller.tabCount, 2);
      final subPathTab = controller.activeTab!;
      expect(subPathTab.id, isNot(slotTab.id));
      expect(subPathTab.bookmarkUrl, isNull);

      // Opening exact URL of an already-open tab switches to it instead of duplicating.
      controller.switchTab(slotTab.id);
      await controller.openSmartUrl('http://dashboard.tunn:8080/settings');
      expect(controller.tabCount, 2);
      expect(controller.activeTab!.id, subPathTab.id);
    });

    test('Rule 4: toggleBookmark/removeBookmark promotes and demotes live tabs in place and persists bookmarkUrls', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final controller = build(storage: storage);
      await controller.loadPersisted();

      final temp = controller.newTab(url: 'http://build-01.tunn:5173/preview');
      expect(temp.bookmarkUrl, isNull);

      // Pinning promotes temp tab into its Bookmark slot in place.
      await controller.toggleBookmark(
        url: 'http://build-01.tunn:5173/preview',
        title: 'Preview',
        tab: temp,
      );
      expect(temp.bookmarkUrl, 'http://build-01.tunn:5173/preview');
      expect(controller.tabCount, 1);

      // Persisted session carries bookmarkUrls and restores cleanly.
      final savedSession = await storage.loadTabSession();
      expect(savedSession.urls, ['http://build-01.tunn:5173/preview']);
      expect(savedSession.bookmarkUrlAt(0), 'http://build-01.tunn:5173/preview');

      // Removing bookmark demotes temp back to unbound temporary tab without closing it.
      await controller.removeBookmark('http://build-01.tunn:5173/preview');
      expect(temp.bookmarkUrl, isNull);
      expect(controller.tabCount, 1);
      expect(controller.tabs.single.id, temp.id);
    });

    test('loadPersisted hydrates standalone on restored bookmark-slot tabs', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      await storage.saveBookmarks([
        BrowserBookmark(
          url: 'http://app-a.tunn:3000',
          title: 'App A',
          createdAt: DateTime.utc(2026, 12, 30),
        ),
        BrowserBookmark(
          url: 'http://app-b.tunn:4000',
          title: 'App B',
          createdAt: DateTime.utc(2026, 12, 30),
          standalone: false,
        ),
      ]);
      await storage.saveTabSession(
        const BrowserTabSession(
          urls: [
            'http://app-a.tunn:3000/sub',
            'http://app-b.tunn:4000/sub',
            'http://temp.tunn:5173',
          ],
          bookmarkUrls: [
            'http://app-a.tunn:3000',
            'http://app-b.tunn:4000',
            null,
          ],
        ),
      );

      final controller = build(storage: storage);
      await controller.loadPersisted();

      expect(controller.tabs, hasLength(3));
      expect(controller.tabs[0].standalone, isTrue);
      expect(controller.tabs[1].standalone, isFalse);
      expect(controller.tabs[2].standalone, isFalse);
    });

    test('updateBookmark syncs standalone onto any live bound tab', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final bookmark = BrowserBookmark(
        url: 'http://dashboard.tunn:8080',
        title: 'Dashboard',
        createdAt: DateTime.utc(2026, 12, 30),
      );
      await storage.saveBookmarks([bookmark]);
      final controller = build(storage: storage);
      await controller.loadPersisted();

      await controller.openBookmark(bookmark, inNewTab: true);
      final liveTab = controller.activeTab!;
      expect(liveTab.standalone, isTrue);

      await controller.updateBookmark(
        bookmark.url,
        title: 'Dashboard',
        newUrl: bookmark.url,
        standalone: false,
      );
      expect(liveTab.standalone, isFalse);

      await controller.updateBookmark(
        bookmark.url,
        title: 'Dashboard v2',
        newUrl: 'http://dashboard.tunn:9090',
        standalone: true,
      );
      expect(liveTab.bookmarkUrl, 'http://dashboard.tunn:9090');
      expect(liveTab.standalone, isTrue);
    });

    test('navigateActiveBookmarkHome navigates bound tab to bookmark home URL and returns false when unbound', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final bookmark = BrowserBookmark(
        url: 'http://dashboard.tunn:8080/home',
        title: 'Dashboard',
        createdAt: DateTime.utc(2026, 12, 30),
      );
      await storage.saveBookmarks([bookmark]);
      final controller = build(storage: storage);
      await controller.loadPersisted();

      // Unbound tab returns false.
      final temp = controller.newTab(url: 'http://temp.tunn:5173');
      expect(await controller.navigateActiveBookmarkHome(), isFalse);
      expect(temp.url, 'http://temp.tunn:5173');

      // Bookmark tab navigated to a sub-path returns to bookmark home URL.
      await controller.openBookmark(bookmark, inNewTab: true);
      final bmTab = controller.activeTab!;
      factory.last.navigation.value = navigationState(
        url: 'http://dashboard.tunn:8080/settings/alerts',
        title: 'Alerts',
      );
      expect(bmTab.url, 'http://dashboard.tunn:8080/settings/alerts');

      expect(await controller.navigateActiveBookmarkHome(), isTrue);
      expect(factory.last.loads.last, 'http://dashboard.tunn:8080/home');
    });

    test('switchAdjacentTab skips bookmark slots when starting from a temporary tab', () async {
      final controller = build();
      final tmp0 = controller.newTab(url: 'http://tmp0.tunn:3000');
      final bm = controller.newTab(
        url: 'http://bm.tunn:8080',
        bookmarkUrl: 'http://bm.tunn:8080',
      );
      final tmp1 = controller.newTab(url: 'http://tmp1.tunn:5173');
      expect(controller.activeTab?.id, tmp1.id);

      // Swipe backward from tmp1 skips bm and lands on tmp0.
      expect(controller.tabState.switchAdjacentTab(-1), isTrue);
      expect(controller.activeTab?.id, tmp0.id);
      expect(controller.activeTab?.id, isNot(bm.id));

      // No earlier temporary tab -> false.
      expect(controller.tabState.switchAdjacentTab(-1), isFalse);
      expect(controller.activeTab?.id, tmp0.id);

      // Swipe forward from tmp0 skips bm and lands on tmp1.
      expect(controller.tabState.switchAdjacentTab(1), isTrue);
      expect(controller.activeTab?.id, tmp1.id);

      // Closing tmp0 leaves only one temporary tab -> swipe returns false.
      await controller.closeTab(tmp0.id);
      expect(controller.tabState.switchAdjacentTab(-1), isFalse);
      expect(controller.tabState.switchAdjacentTab(1), isFalse);
    });

    test('closeBlankTabs closes only empty unbound Start Page tabs', () async {
      final controller = build();
      final loaded = controller.newTab(url: 'http://loaded.tunn:3000');
      final bm = controller.newTab(
        url: 'http://bm.tunn:8080',
        bookmarkUrl: 'http://bm.tunn:8080',
      );
      final blank1 = controller.newTab();
      final blank2 = controller.newTab();
      final floating = controller.rootTabState.openFloatingTab(
        nodeId: 'node-a',
        url: 'http://float.tunn:5173',
      );
      expect(controller.tabCount, 4);

      await controller.closeBlankTabs();

      expect(controller.tabs.map((t) => t.id), [loaded.id, bm.id]);
      expect(controller.tabById(blank1.id), isNull);
      expect(controller.tabById(blank2.id), isNull);
      expect(
        controller.rootTabState.floatingTabById(floating.id),
        same(floating),
      );
    });

    test('opening bookmark, Open in new tab, or recent from active blank Start Page leaves no orphan blank tab', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final liveBm = BrowserBookmark(
        url: 'http://live.tunn:3000',
        title: 'Live',
        createdAt: DateTime.utc(2026, 12, 30),
      );
      final unopenedBm = BrowserBookmark(
        url: 'http://unopened.tunn:4000',
        title: 'Unopened',
        createdAt: DateTime.utc(2026, 12, 30),
      );
      await storage.saveBookmarks([liveBm, unopenedBm]);
      final controller = build(storage: storage);
      await controller.loadPersisted();

      await controller.openBookmark(liveBm, inNewTab: true);
      final liveSlot = controller.activeTab!;
      final existingTemp = controller.newTab(url: 'http://recent.tunn:5173');

      // 1. From blank Start Page, tapping an already-live bookmark switches and closes blank tab.
      final blankA = controller.newTab();
      expect(controller.tabCount, 3);
      await controller.openBookmark(liveBm);
      expect(controller.tabCount, 2);
      expect(controller.activeTab?.id, liveSlot.id);
      expect(controller.tabById(blankA.id), isNull);

      // 2. From blank Start Page, Open in new tab (forceUnbound, !inNewTab) reuses blank tab as unbound.
      final blankB = controller.newTab();
      await controller.openBookmark(liveBm, forceUnbound: true);
      expect(controller.tabCount, 3);
      expect(controller.activeTab?.id, blankB.id);
      expect(controller.activeTab?.bookmarkUrl, isNull);
      expect(controller.activeTab?.url, 'http://live.tunn:3000');

      // 3. From blank Start Page, exact-match recent switches to existing tab and closes blank tab.
      final blankC = controller.newTab();
      await controller.openSmartUrl('http://recent.tunn:5173');
      expect(controller.tabCount, 3);
      expect(controller.activeTab?.id, existingTemp.id);
      expect(controller.tabById(blankC.id), isNull);

      // 4. From blank Start Page, new recent URL reuses blank tab in place.
      final blankD = controller.newTab();
      await controller.openSmartUrl('http://brand-new.tunn:7000');
      expect(controller.tabCount, 4);
      expect(controller.activeTab?.id, blankD.id);
      expect(controller.activeTab?.url, 'http://brand-new.tunn:7000');

      // 5. From blank Start Page, unopened bookmark via openSmartUrl reuses blank tab & binds slot.
      final blankE = controller.newTab();
      await controller.openSmartUrl('http://unopened.tunn:4000');
      expect(controller.tabCount, 5);
      expect(controller.activeTab?.id, blankE.id);
      expect(controller.activeTab?.bookmarkUrl, 'http://unopened.tunn:4000');
      expect(controller.activeTab?.standalone, isTrue);
    });
  });

  group('bookmarks excluded from recent', () {
    test(
      'openBookmark, resetBookmarkSlot, openSmartUrl, and openUrl never record bookmarked URLs in recentUrls',
      () async {
        final store = CountingKvStore();
        final storage = BrowserStorageRepository(store);
        final bookmark = BrowserBookmark(
          url: 'http://node-a.tunn:8765',
          title: 'Dashboard',
          createdAt: DateTime.utc(2026, 12, 28),
        );
        await storage.saveBookmarks([bookmark]);
        final controller = build(storage: storage);
        await controller.loadPersisted();

        var libraryNotifies = 0;
        controller.libraryState.addListener(() => libraryNotifies += 1);
        final recentsWritesBefore = store.writesFor(
          BrowserStorageRepository.recentsKey,
        );

        // openBookmark (default slot) and forceUnbound
        await controller.openBookmark(bookmark, inNewTab: true);
        await controller.openBookmark(
          bookmark,
          inNewTab: true,
          forceUnbound: true,
        );

        // openBookmark inside a floating scope
        final floating = controller.scopedForFloatingNode('node-a');
        addTearDown(floating.dispose);
        await floating.openBookmark(bookmark);

        // openBookmark with an unpinned standalone BrowserBookmark instance
        await controller.openBookmark(
          BrowserBookmark(
            url: 'http://dev-1.tunn:9000',
            title: 'Standalone',
            createdAt: DateTime.utc(2026, 12, 28),
          ),
          inNewTab: true,
        );

        // resetBookmarkSlot on a live slot
        await controller.resetBookmarkSlot(bookmark);

        // openSmartUrl and openUrl with exact, trailing-slash, and case variants
        await controller.openSmartUrl('http://node-a.tunn:8765/');
        await controller.openSmartUrl('HTTP://NODE-A.TUNN:8765');
        await controller.openUrl('http://node-a.tunn:8765/');
        await controller.openUrl('HTTP://NODE-A.TUNN:8765/');
        await pumpEventQueue();

        expect(controller.libraryState.recentUrls, isEmpty);
        expect(await storage.loadRecents(), isEmpty);
        expect(libraryNotifies, 0);
        expect(
          store.writesFor(BrowserStorageRepository.recentsKey),
          recentsWritesBefore,
        );
      },
    );

    test(
      'pinning a URL in recentUrls prunes normalized matches and persists',
      () async {
        final storage = BrowserStorageRepository(MemoryKvStore());
        final controller = build(storage: storage);

        await controller.openUrl('http://node-a.tunn:8765/');
        await controller.openUrl('http://box.tunn:3000');
        await pumpEventQueue();
        expect(controller.libraryState.recentUrls, [
          'http://box.tunn:3000',
          'http://node-a.tunn:8765/',
        ]);

        await controller.toggleBookmark(
          url: 'http://node-a.tunn:8765',
          title: 'Node A',
        );

        expect(controller.libraryState.recentUrls, ['http://box.tunn:3000']);
        expect(await storage.loadRecents(), ['http://box.tunn:3000']);
      },
    );

    test(
      'editing a bookmark URL to match a recent entry prunes it and persists',
      () async {
        final storage = BrowserStorageRepository(MemoryKvStore());
        final controller = build(storage: storage);

        await controller.libraryState.toggleBookmark(
          url: 'http://node-a.tunn:8765',
          title: 'Node A',
        );
        await controller.openUrl('http://dev-1.tunn:5173/');
        await controller.openUrl('http://box.tunn:3000');
        await pumpEventQueue();
        expect(controller.libraryState.recentUrls, [
          'http://box.tunn:3000',
          'http://dev-1.tunn:5173/',
        ]);

        await controller.updateBookmark(
          'http://node-a.tunn:8765',
          title: 'Dev Preview',
          newUrl: 'http://dev-1.tunn:5173',
          standalone: false,
        );

        expect(controller.libraryState.recentUrls, ['http://box.tunn:3000']);
        expect(await storage.loadRecents(), ['http://box.tunn:3000']);
      },
    );

    test(
      'unpinning does not resurrect pruned recents, while revisiting records normally',
      () async {
        final storage = BrowserStorageRepository(MemoryKvStore());
        final controller = build(storage: storage);

        await controller.openUrl('http://node-a.tunn:8765');
        await pumpEventQueue();
        await controller.toggleBookmark(
          url: 'http://node-a.tunn:8765',
          title: 'Node A',
        );
        expect(controller.libraryState.recentUrls, isEmpty);

        await controller.removeBookmark('http://node-a.tunn:8765');
        expect(controller.libraryState.recentUrls, isEmpty);
        expect(await storage.loadRecents(), isEmpty);

        await controller.openUrl('http://node-a.tunn:8765');
        await pumpEventQueue();
        expect(controller.libraryState.recentUrls, ['http://node-a.tunn:8765']);
        expect(await storage.loadRecents(), ['http://node-a.tunn:8765']);
      },
    );

    test(
      'non-bookmarked sub-path on a bookmarked host still records in recentUrls',
      () async {
        final storage = BrowserStorageRepository(MemoryKvStore());
        final controller = build(storage: storage);

        await controller.libraryState.toggleBookmark(
          url: 'http://node-a.tunn:8765',
          title: 'Node A',
        );

        await controller.openUrl('http://node-a.tunn:8765/tasks/123');
        await pumpEventQueue();

        expect(controller.libraryState.recentUrls, [
          'http://node-a.tunn:8765/tasks/123',
        ]);
        expect(await storage.loadRecents(), [
          'http://node-a.tunn:8765/tasks/123',
        ]);
      },
    );

    test(
      'loadPersisted filters stale bookmarked recents before capping and cleans storage',
      () async {
        final sharedStore = MemoryKvStore();
        final writer = BrowserStorageRepository(sharedStore, maxRecent: 10);
        await writer.saveBookmarks([
          BrowserBookmark(
            url: 'http://node-a.tunn:8765',
            title: 'Node A',
            createdAt: DateTime.utc(2026, 12, 28),
          ),
        ]);
        await writer.saveRecents([
          'http://node-a.tunn:8765/',
          'HTTP://NODE-A.TUNN:8765',
          'http://box.tunn:3000',
          'http://dev-1.tunn:5173',
          'http://extra.tunn:4000',
        ]);

        final reader = BrowserStorageRepository(sharedStore, maxRecent: 2);
        // Save with maxRecent 10 so applyLoaded receives the unfiltered list
        // when we test cap-after-filter directly on libraryState too.
        final fullController = build(storage: writer);
        await fullController.loadPersisted();

        expect(fullController.libraryState.recentUrls, [
          'http://box.tunn:3000',
          'http://dev-1.tunn:5173',
          'http://extra.tunn:4000',
        ]);
        // Persisted storage was cleaned so unpinning + restart cannot resurrect.
        expect(await writer.loadRecents(), [
          'http://box.tunn:3000',
          'http://dev-1.tunn:5173',
          'http://extra.tunn:4000',
        ]);
        await fullController.removeBookmark('http://node-a.tunn:8765');
        fullController.dispose();

        final restarted = build(storage: writer);
        await restarted.loadPersisted();
        expect(restarted.libraryState.recentUrls, [
          'http://box.tunn:3000',
          'http://dev-1.tunn:5173',
          'http://extra.tunn:4000',
        ]);

        // Verify filtering happens before capping at maxRecent.
        final capped = BrowserLibraryState(storage: reader);
        addTearDown(capped.dispose);
        final pruned = capped.applyLoaded(
          bookmarks: [
            BrowserBookmark(
              url: 'http://node-a.tunn:8765',
              title: 'Node A',
              createdAt: DateTime.utc(2026, 12, 28),
            ),
          ],
          recents: const [
            'http://node-a.tunn:8765/',
            'HTTP://NODE-A.TUNN:8765',
            'http://box.tunn:3000',
            'http://dev-1.tunn:5173',
            'http://extra.tunn:4000',
          ],
        );
        expect(pruned, isTrue);
        expect(capped.recentUrls, [
          'http://box.tunn:3000',
          'http://dev-1.tunn:5173',
        ]);
      },
    );
  });

  group('BrowserTab disposal guards', () {
    test(
      'dispose is idempotent and post-dispose mutators and late driver notifications are safe no-ops',
      () async {
        final controller = build();
        final tab = controller.newTab(url: 'http://node-a.tunn:8080/start');
        final driver = factory.last;

        var notifications = 0;
        tab.addListener(() => notifications += 1);
        final openedTabs = <String>[];
        tab.onOpenNewTab = openedTabs.add;

        expect(tab.isDisposed, isFalse);
        tab.dispose();
        expect(tab.isDisposed, isTrue);
        // Second dispose must be a safe no-op.
        expect(tab.dispose, returnsNormally);

        final notificationsAtDispose = notifications;
        final loadsAtDispose = driver.loads.length;
        final zoomsAtDispose = driver.pageZooms.length;
        final clearsAtDispose = driver.clears;

        tab.setComments(const <TerminalInlineComment>[
          TerminalInlineComment(
            id: 'c-1',
            kind: TerminalInlineCommentKind.text,
            targetLabel: 'Header',
            anchor: 'h1',
            comment: 'Late comment',
          ),
        ]);
        await tab.navigate('http://node-a.tunn:8080/after-dispose');
        tab.setStandalone(true);
        await tab.setPageZoom(1.5);
        tab.setBookmarkUrl('http://node-a.tunn:8080/bookmark');
        tab.setCommentModeEnabled(true);
        tab.expandChrome();
        await tab.retry();

        // Late driver events after dispose must not throw or notify.
        driver.navigation.value = navigationState(
          url: 'http://node-a.tunn:8080/late-nav',
          title: 'Late Nav',
        );
        driver.error.value = const BrowserLoadError(
          url: 'http://node-a.tunn:8080/late-err',
          code: -1004,
          message: 'Late error',
        );
        driver.emitOpenNewTab('http://node-a.tunn:8080/popup');
        driver.emitChromeCollapsed(true);
        await pumpEventQueue();

        expect(notifications, notificationsAtDispose);
        expect(openedTabs, isEmpty);
        expect(tab.comments, isEmpty);
        expect(tab.standalone, isFalse);
        expect(tab.pageZoom, BrowserTab.defaultPageZoom);
        expect(tab.bookmarkUrl, isNull);
        expect(tab.commentModeEnabled, isFalse);
        expect(tab.chromeCollapsed, isFalse);
        expect(driver.loads.length, loadsAtDispose);
        expect(driver.pageZooms.length, zoomsAtDispose);
        expect(driver.clears, clearsAtDispose);
      },
    );
  });

  group('post-dispose persistence and mutation guards', () {
    for (final entryPoint in <String>[
      'openUrl',
      'openBookmark',
      'openSmartUrl',
      'resetBookmarkSlot',
    ]) {
      test(
        'disposing workspace while $entryPoint awaits slow driver.loadUrl does not wipe saved tab session',
        () async {
          final store = CountingKvStore();
          final storage = BrowserStorageRepository(store);
          final drivers = <_GatedBrowserWebViewDriver>[];
          Completer<void>? nextLoadGate;

          workspace = BrowserWorkspaceController(
            startProxy: () async => testSocksEndpoint,
            storage: storage,
            createDriver: () {
              final driver = _GatedBrowserWebViewDriver();
              if (nextLoadGate != null) {
                driver.loadGate = nextLoadGate!.future;
                nextLoadGate = null;
              }
              drivers.add(driver);
              return driver;
            },
          );
          addTearDown(() {
            for (final driver in drivers) {
              driver.dispose();
            }
          });

          const savedUrl = 'http://saved.tunn:8080';
          final bookmark = BrowserBookmark(
            url: 'http://bookmarked.tunn:3000',
            title: 'Bookmarked',
            createdAt: DateTime.utc(2026, 12, 29),
          );

          await workspace.openUrl(savedUrl);
          if (entryPoint == 'resetBookmarkSlot') {
            await workspace.openBookmark(bookmark, inNewTab: true);
          }
          await pumpEventQueue();
          expect(await storage.loadTabSession(), isNot(BrowserTabSession.empty));

          final gate = Completer<void>();
          if (entryPoint == 'resetBookmarkSlot') {
            drivers.last.loadGate = gate.future;
          } else {
            nextLoadGate = gate;
          }

          final Future<void> pending;
          switch (entryPoint) {
            case 'openUrl':
              pending = workspace.openUrl(
                'http://slow-open.tunn:3000',
                inNewTab: true,
              );
            case 'openBookmark':
              pending = workspace.openBookmark(bookmark, inNewTab: true);
            case 'openSmartUrl':
              pending = workspace.openSmartUrl('http://slow-smart.tunn:4000');
            case 'resetBookmarkSlot':
              pending = workspace.resetBookmarkSlot(bookmark);
            default:
              throw StateError('Unexpected entry point: $entryPoint');
          }
          await pumpEventQueue();

          final sessionBeforeDispose = await storage.loadTabSession();
          final writesBeforeDispose = store.writesFor(
            BrowserStorageRepository.tabsKey,
          );
          expect(sessionBeforeDispose.urls, isNotEmpty);

          workspace.dispose();
          gate.complete();
          await pending;
          await pumpEventQueue();

          expect(
            store.writesFor(BrowserStorageRepository.tabsKey),
            writesBeforeDispose,
          );
          final sessionAfterDispose = await storage.loadTabSession();
          expect(sessionAfterDispose, sessionBeforeDispose);
          expect(sessionAfterDispose, isNot(BrowserTabSession.empty));
        },
      );
    }

    test(
      'closeAllTabs and BrowserLibraryState mutations after dispose perform zero storage writes and do not throw',
      () async {
        final store = CountingKvStore();
        final storage = BrowserStorageRepository(store);
        final controller = build(storage: storage);

        await controller.openUrl('http://a.tunn:3000');
        await controller.toggleBookmark(
          url: 'http://bm.tunn:8080',
          title: 'Pinned',
        );
        controller.libraryState.remember('http://recent.tunn:4000');
        await pumpEventQueue();

        final tabsWrites = store.writesFor(BrowserStorageRepository.tabsKey);
        final bookmarksWrites = store.writesFor(
          BrowserStorageRepository.bookmarksKey,
        );
        final recentsWrites = store.writesFor(
          BrowserStorageRepository.recentsKey,
        );
        final rewriteWrites = store.writesFor(
          BrowserStorageRepository.rewriteHostsKey,
        );
        final savedTabs = await storage.loadTabSession();
        final savedBookmarks = await storage.loadBookmarks();
        final savedRecents = await storage.loadRecents();

        controller.dispose();

        await controller.closeAllTabs();
        await controller.closeAllTabs(includeFloating: true);
        await controller.closeTemporaryTabs();
        await controller.openUrl('http://after.tunn:3000');
        await controller.toggleBookmark(
          url: 'http://after-bm.tunn:3000',
          title: 'After',
        );
        await controller.removeBookmark('http://bm.tunn:8080');
        await controller.updateBookmark(
          'http://bm.tunn:8080',
          title: 'Edited',
          newUrl: 'http://edited.tunn:8080',
          standalone: true,
        );
        expect(
          controller.setRewriteHostForUrl('http://a.tunn:3000', false),
          isNull,
        );
        expect(controller.toggleRewriteHostForActivePage(), isNull);

        await controller.libraryState.toggleBookmark(
          url: 'http://direct-bm.tunn:3000',
          title: 'Direct',
        );
        await controller.libraryState.removeBookmark('http://bm.tunn:8080');
        await controller.libraryState.updateBookmark(
          'http://bm.tunn:8080',
          title: 'Direct Edit',
          newUrl: 'http://direct-edit.tunn:8080',
          standalone: true,
        );
        controller.libraryState.remember('http://direct-recent.tunn:3000');
        await controller.libraryState.removeRecent('http://recent.tunn:4000');
        await controller.libraryState.clearRecents();
        await pumpEventQueue();

        expect(store.writesFor(BrowserStorageRepository.tabsKey), tabsWrites);
        expect(
          store.writesFor(BrowserStorageRepository.bookmarksKey),
          bookmarksWrites,
        );
        expect(
          store.writesFor(BrowserStorageRepository.recentsKey),
          recentsWrites,
        );
        expect(
          store.writesFor(BrowserStorageRepository.rewriteHostsKey),
          rewriteWrites,
        );
        expect(await storage.loadTabSession(), savedTabs);
        expect(await storage.loadBookmarks(), savedBookmarks);
        expect(await storage.loadRecents(), savedRecents);
      },
    );
  });
}

class _GatedBrowserWebViewDriver extends FakeBrowserWebViewDriver {
  Future<void>? loadGate;

  @override
  Future<void> loadUrl(String url) async {
    final gate = loadGate;
    if (gate != null) {
      await gate;
    }
    await super.loadUrl(url);
  }
}
