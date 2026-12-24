import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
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
      expect(controller.proxyError, isNull);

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
      expect(controller.unavailableMessage, contains('engine is missing'));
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
        ('127.0.0.1', 60000, '', ''),
      ]);
      expect(factory.drivers[1].proxyUpdates, [
        ('127.0.0.1', 60000, '', ''),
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
      expect(factory.drivers[1].proxyUpdates, const <(String, int, String, String)>[
        ('127.0.0.1', 60000, '', ''),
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
      expect(controller.switchAdjacentTab(1), isFalse);
      controller.newTab();
      expect(controller.switchAdjacentTab(1), isFalse);

      controller.newTab();
      controller.newTab();
      expect(controller.activeIndex, 2);

      // At the last tab, forward is a no-op.
      expect(controller.switchAdjacentTab(1), isFalse);
      expect(controller.activeIndex, 2);

      // Backwards steps one tab at a time and reports the move.
      expect(controller.switchAdjacentTab(-1), isTrue);
      expect(controller.activeIndex, 1);
      expect(controller.switchAdjacentTab(-1), isTrue);
      expect(controller.activeIndex, 0);

      // At the first tab, backwards is a no-op.
      expect(controller.switchAdjacentTab(-1), isFalse);
      expect(controller.activeIndex, 0);

      // Forward returns.
      expect(controller.switchAdjacentTab(1), isTrue);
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
      expect(controller.hasPage, isTrue);
      expect(controller.recentUrls, ['http://laptop.tunn:8080']);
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
          standalone: true,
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

      expect(controller.recentUrls, [
        'http://d.tunn',
        'http://c.tunn',
        'http://b.tunn',
      ]);
      expect(await storage.loadRecents(), controller.recentUrls);
    });
  });

  group('history persistence', () {
    test('loads the persisted bookmarks and recents once', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      await storage.saveBookmarks([
        BrowserBookmark(
          url: 'http://box.tunn:3000',
          title: 'Box',
          createdAt: DateTime.utc(2026),
        ),
      ]);
      await storage.saveRecents(['http://box.tunn:3000']);

      final controller = build(storage: storage);
      await controller.loadPersisted();

      expect(controller.bookmarks.single.url, 'http://box.tunn:3000');
      expect(controller.bookmarks.single.title, 'Box');
      expect(controller.recentUrls, ['http://box.tunn:3000']);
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

      expect(second.recentUrls, ['http://box.tunn:3000']);
    });

    test('without a storage the history stays in memory', () async {
      final controller = build();
      await controller.openUrl('http://a.tunn');

      expect(controller.recentUrls, ['http://a.tunn']);
      expect(controller.bookmarks, isEmpty);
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

      await controller.toggleBookmark(
        url: controller.url,
        title: controller.title,
      );

      expect(controller.isBookmarked('http://box.tunn:3000'), isTrue);
      expect(controller.bookmarks.single.title, 'Box dev');

      await controller.toggleBookmark(url: controller.url);

      expect(controller.bookmarks, isEmpty);
      expect(controller.isBookmarked('http://box.tunn:3000'), isFalse);
      expect(await storage.loadBookmarks(), isEmpty);
    });

    test('a blank URL is never pinned', () async {
      final (controller, storage) = withStorage();

      await controller.toggleBookmark(url: '   ');

      expect(controller.bookmarks, isEmpty);
      expect(await storage.loadBookmarks(), isEmpty);
    });

    test('an empty title falls back to the URL', () async {
      final (controller, _) = withStorage();

      await controller.toggleBookmark(url: 'http://a.tunn:3000');

      expect(controller.bookmarks.single.title, 'http://a.tunn:3000');
    });

    test('newest bookmark comes first and duplicates collapse', () async {
      final (controller, storage) = withStorage();

      await controller.toggleBookmark(url: 'http://a.tunn', title: 'A');
      await controller.toggleBookmark(url: 'http://b.tunn', title: 'B');
      await controller.toggleBookmark(url: 'http://a.tunn', title: 'A');

      expect(controller.bookmarks.map((bookmark) => bookmark.url), [
        'http://b.tunn',
      ]);
      expect(controller.isBookmarked('http://a.tunn'), isFalse);
      expect((await storage.loadBookmarks()).map((b) => b.url), [
        'http://b.tunn',
      ]);
    });

    test('removeBookmark drops one entry and persists the rest', () async {
      final (controller, storage) = withStorage();
      await controller.toggleBookmark(url: 'http://a.tunn', title: 'A');
      await controller.toggleBookmark(url: 'http://b.tunn', title: 'B');

      await controller.removeBookmark('http://a.tunn');

      expect(controller.bookmarks.map((bookmark) => bookmark.url), [
        'http://b.tunn',
      ]);
      expect(await storage.loadBookmarks().then((b) => b.length), 1);

      // An unknown URL is a no-op.
      await controller.removeBookmark('http://nope.tunn');
      expect(controller.bookmarks, hasLength(1));
    });

    test('pinning stores the given icon and opens non-fullscreen', () async {
      final (controller, storage) = withStorage();

      await controller.toggleBookmark(
        url: 'http://a.tunn:3000',
        title: 'A',
        iconDataUrl: 'data:image/png;base64,AAAA',
      );

      final pinned = controller.bookmarks.single;
      expect(pinned.iconDataUrl, 'data:image/png;base64,AAAA');
      expect(pinned.standalone, isFalse);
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

      await controller.updateBookmark(
        'http://b.tunn:3000',
        title: '  Laptop dev  ',
        newUrl: 'b.tunn:5173',
        standalone: true,
      );

      // Same order, same createdAt and icon; new (trimmed) name, normalized
      // URL and the fullscreen flag.
      expect(controller.bookmarks.map((b) => b.url), [
        'http://a.tunn:3000',
        'http://b.tunn:5173',
      ]);
      final edited = controller.bookmarks[1];
      expect(edited.title, 'Laptop dev');
      expect(edited.standalone, isTrue);
      expect(edited.createdAt, DateTime.utc(2026, 2, 2));
      expect(edited.iconDataUrl, 'data:image/png;base64,AAAA');
      expect(controller.isBookmarked('http://b.tunn:3000'), isFalse);

      final stored = await storage.loadBookmarks();
      expect(stored[1], edited);
    });

    test('updateBookmark ignores an unknown URL or a blank new URL', () async {
      final (controller, storage) = withStorage();
      await controller.toggleBookmark(url: 'http://a.tunn:3000', title: 'A');

      await controller.updateBookmark(
        'http://a.tunn:3000',
        title: 'B',
        newUrl: '   ',
        standalone: true,
      );
      await controller.updateBookmark(
        'http://nope.tunn',
        title: 'Nope',
        newUrl: 'http://nope.tunn',
        standalone: true,
      );

      expect(controller.bookmarks.single.title, 'A');
      expect(controller.bookmarks.single.standalone, isFalse);
      expect((await storage.loadBookmarks()).single.title, 'A');
    });

    test('updateBookmark falls back to the URL for a blank name', () async {
      final (controller, _) = withStorage();
      await controller.toggleBookmark(url: 'http://a.tunn:3000', title: 'A');

      await controller.updateBookmark(
        'http://a.tunn:3000',
        title: '  ',
        newUrl: 'http://a.tunn:3000',
        standalone: false,
      );

      expect(controller.bookmarks.single.title, 'http://a.tunn:3000');
    });

    test('updateBookmark onto another bookmark URL keeps URLs unique',
        () async {
      final (controller, _) = withStorage();
      await controller.toggleBookmark(url: 'http://a.tunn:3000', title: 'A');
      await controller.toggleBookmark(url: 'http://b.tunn:3000', title: 'B');

      await controller.updateBookmark(
        'http://b.tunn:3000',
        title: 'B',
        newUrl: 'http://a.tunn:3000',
        standalone: false,
      );

      expect(controller.bookmarks, hasLength(1));
      expect(controller.bookmarks.single.title, 'B');
    });
  });

  group('recent edits', () {
    test('removeRecent drops one entry and persists the rest', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final controller = build(storage: storage);

      await controller.openUrl('http://a.tunn');
      await controller.openUrl('http://b.tunn');
      await pumpEventQueue();
      expect(controller.recentUrls, ['http://b.tunn', 'http://a.tunn']);

      await controller.removeRecent('http://b.tunn');

      expect(controller.recentUrls, ['http://a.tunn']);
      expect(await storage.loadRecents(), ['http://a.tunn']);

      await controller.removeRecent('http://nope.tunn');
      expect(controller.recentUrls, ['http://a.tunn']);
    });

    test('clearRecents empties the list but keeps the bookmarks', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final controller = build(storage: storage);
      await controller.openUrl('http://a.tunn');
      await controller.toggleBookmark(url: 'http://a.tunn', title: 'A');

      await controller.clearRecents();

      expect(controller.recentUrls, isEmpty);
      expect(await storage.loadRecents(), isEmpty);
      expect(controller.bookmarks, hasLength(1));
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
      expect(controller.canGoBack, isTrue);
      expect(controller.canGoForward, isTrue);
      expect(controller.isLoading, isTrue);
      expect(controller.progress, 0.4);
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
      expect(controller.pageZoom, 1.0);

      await first.zoomIn();

      expect(first.pageZoom, 1.15);
      expect(second.pageZoom, 1.0);
      expect(controller.pageZoom, 1.0);
      expect(factory.drivers[0].pageZooms, [1.15]);
      expect(factory.drivers[1].pageZooms, isEmpty);

      await first.zoomOut();
      expect(first.pageZoom, 1.0);
      expect(factory.drivers[0].pageZooms, [1.15, 1.0]);

      // The workspace's own stepping reaches the active tab only.
      await controller.zoomIn();
      expect(second.pageZoom, 1.15);
      expect(first.pageZoom, 1.0);
      expect(factory.drivers[1].pageZooms, [1.15]);

      await controller.resetZoom();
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
      expect(tab.pageZoom, 2.0);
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
      expect(tab.pageZoom, 2.0);
      expect(factory.drivers.single.pageZooms, [2.0]);

      await tab.setPageZoom(0.1);
      expect(tab.pageZoom, 0.5);
      expect(factory.drivers.single.pageZooms, [2.0, 0.5]);

      await tab.setPageZoom(1.0);
      expect(tab.pageZoom, 1.0);
      expect(tab.canZoomIn, isTrue);
      expect(tab.canZoomOut, isTrue);
    });

    test('the chrome collapse follows the driver and can be forced open',
        () async {
      final controller = build();
      final tab = controller.newTab(url: 'http://a.tunn:3000');

      expect(controller.chromeCollapsed, isFalse);

      factory.drivers.single.emitChromeCollapsed(true);
      await pumpEventQueue();
      expect(tab.chromeCollapsed, isTrue);
      expect(controller.chromeCollapsed, isTrue);

      controller.expandChrome();
      expect(controller.chromeCollapsed, isFalse);

      // The driver stays collapsed, but the tab's own state was reset.
      factory.drivers.single.emitChromeCollapsed(true);
      await pumpEventQueue();
      expect(controller.chromeCollapsed, isTrue);
    });

    test('find, clear-find and clear-site-data reach the active tab', () async {
      final controller = build();
      controller.newTab(url: 'http://a.tunn:3000');
      factory.drivers.single.findResult = const BrowserFindResult(
        activeMatch: 3,
        totalMatches: 4,
      );

      final result = await controller.findInPage('log', forward: false);
      await controller.clearFindInPage();
      await controller.clearSiteData();

      expect(factory.drivers.single.finds, [('log', false)]);
      expect(result, const BrowserFindResult(activeMatch: 3, totalMatches: 4));
      expect(factory.drivers.single.findClears, 1);
      expect(factory.drivers.single.siteDataClears, 1);
    });

    test('the page actions are inert with no tab open', () async {
      final controller = build();

      expect(await controller.findInPage('log'), BrowserFindResult.none);
      await controller.clearFindInPage();
      await controller.setPageZoom(1.5);
      await controller.zoomIn();
      await controller.zoomOut();
      await controller.resetZoom();
      controller.expandChrome();
      await controller.clearSiteData();

      expect(controller.pageZoom, 1.0);
      expect(controller.chromeCollapsed, isFalse);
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
        standalone: true,
      );

      await controller.openBookmark(bookmark);

      expect(controller.tabCount, 1);
      expect(controller.activeStandalone, isTrue);
      expect(factory.last.loads, ['http://laptop.tunn:7317']);
      expect(controller.recentUrls.first, 'http://laptop.tunn:7317');

      // A non-fullscreen bookmark opened in the same tab leaves fullscreen.
      await controller.openBookmark(
        bookmark.copyWith(url: 'http://box.tunn:3000', standalone: false),
      );
      expect(controller.tabCount, 1);
      expect(controller.activeStandalone, isFalse);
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

  group('ephemeral tabs', () {
    test(
      'openEphemeralTab starts proxy lazily, is excluded from tabs/tabCount/persistence, and closes cleanly',
      () async {
        var proxyStarts = 0;
        final storage = BrowserStorageRepository(MemoryKvStore());
        final controller = build(
          startProxy: () async {
            proxyStarts += 1;
            return testSocksEndpoint;
          },
          storage: storage,
        );
        controller.updateNodes(const [
          RoomNode(name: 'workstation-a', status: NodeStatus.online, platform: 'linux'),
        ]);

        final ephemeral = controller.openEphemeralTab(
          url: 'http://workstation-a.tunn:5173/dashboard',
        );
        await pumpEventQueue();

        expect(proxyStarts, 1);
        expect(controller.status, BrowserProxyStatus.ready);
        expect(controller.ephemeralTabCount, 1);
        expect(controller.ephemeralTab(ephemeral.id), same(ephemeral));
        expect(ephemeral.url, 'http://workstation-a.tunn:5173/dashboard');

        // Excluded from persistent tabs, tabCount, activeTab, and storage.
        expect(controller.tabs, isEmpty);
        expect(controller.tabCount, 0);
        expect(controller.hasTabs, isFalse);
        expect(controller.activeTab, isNull);
        expect(await storage.loadTabSession(), BrowserTabSession.empty);

        // Persistent tabs stay isolated from ephemeral tabs.
        final persistent = controller.newTab(url: 'http://studio-b.tunn:3000');
        await pumpEventQueue();
        expect(controller.tabCount, 1);
        expect(controller.activeTab, same(persistent));
        expect(controller.ephemeralTabCount, 1);
        expect(
          await storage.loadTabSession(),
          const BrowserTabSession(urls: ['http://studio-b.tunn:3000']),
        );

        await controller.closeEphemeralTab(ephemeral.id);
        expect(controller.ephemeralTabCount, 0);
        expect(controller.ephemeralTab(ephemeral.id), isNull);
        expect(controller.tabCount, 1);

        // Unknown id is a no-op.
        await controller.closeEphemeralTab('ephemeral-missing');
      },
    );

    test('updateProxyEndpoint propagates to ephemeral tabs too', () async {
      final controller = build();
      controller.newTab(url: 'http://a.tunn:3000');
      final ephemeral = controller.openEphemeralTab(
        url: 'http://b.tunn:5173',
      );
      await pumpEventQueue();

      const rebound = TunnSocksEndpoint(addr: '127.0.0.1:54322');
      await controller.updateProxyEndpoint(rebound);

      final persistentDriver = factory.drivers[0];
      final ephemeralDriver = factory.drivers[1];
      expect(persistentDriver.proxyUpdates.last.$2, 54322);
      expect(ephemeralDriver.proxyUpdates.last.$2, 54322);
      expect(controller.ephemeralTab(ephemeral.id), same(ephemeral));
    });

    test(
      'closeAllTabs preserves ephemeral tabs by default, includeEphemeral and dispose close them',
      () async {
        final controller = build();
        final e1 = controller.openEphemeralTab(url: 'http://a.tunn:5173');
        final e2 = controller.openEphemeralTab(url: 'http://a.tunn:3000');
        controller.newTab(url: 'http://b.tunn:8080');
        expect(controller.ephemeralTabCount, 2);

        // User-facing "Close all" under Open Tabs keeps ephemeral node floats alive.
        await controller.closeAllTabs();
        expect(controller.tabCount, 0);
        expect(controller.ephemeralTabCount, 2);
        expect(controller.ephemeralTab(e1.id), same(e1));
        expect(controller.ephemeralTab(e2.id), same(e2));

        // Room disconnect / reset closes both persistent and ephemeral tabs.
        await controller.closeAllTabs(includeEphemeral: true);
        expect(controller.tabCount, 0);
        expect(controller.ephemeralTabCount, 0);
        expect(controller.ephemeralTab(e1.id), isNull);
        expect(controller.ephemeralTab(e2.id), isNull);

        final disposable = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: factory.call,
        );
        final e3 = disposable.openEphemeralTab(url: 'http://a.tunn:4000');
        expect(disposable.ephemeralTabCount, 1);
        disposable.dispose();
        expect(disposable.ephemeralTabCount, 0);
        expect(disposable.ephemeralTab(e3.id), isNull);
      },
    );
  });

  group('transient tabs', () {
    const a = 'http://a.tunn:3000';
    const b = 'http://b.tunn:8080';
    const t1 = 'https://github.com/org/repo/pull/42';
    const t2 = 'https://github.com/org/repo/issues/99';

    test('newTab with transient: true is excluded from persistence and preserves persisted activeIndex',
        () async {
      final store = CountingKvStore();
      final storage = BrowserStorageRepository(store);
      final controller = build(storage: storage);

      // Opening only a transient tab never persists anything.
      final solo = controller.newTab(url: t1, transient: true);
      await pumpEventQueue();
      expect(solo.transient, isTrue);
      expect(controller.tabCount, 1);
      expect(controller.activeTab, same(solo));
      expect(await storage.loadTabSession(), BrowserTabSession.empty);
      await controller.closeTransientTabs();
      expect(controller.tabCount, 0);

      // With persistent tabs [a, b] and activeIndex == 1, opening a transient
      // tab keeps [a, b] with activeIndex == 1 in storage without rewriting.
      controller.newTab(url: a);
      controller.newTab(url: b);
      await pumpEventQueue();
      expect(
        await storage.loadTabSession(),
        const BrowserTabSession(urls: [a, b], activeIndex: 1),
      );
      final writesBefore = store.writesFor(BrowserStorageRepository.tabsKey);

      final transient = controller.newTab(url: t1, transient: true);
      await pumpEventQueue();
      expect(controller.activeTab, same(transient));
      expect(
        await storage.loadTabSession(),
        const BrowserTabSession(urls: [a, b], activeIndex: 1),
      );
      expect(store.writesFor(BrowserStorageRepository.tabsKey), writesBefore);
    });

    test('loadPersisted restores persistent tabs without clobbering an active transient tab',
        () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      await storage.saveTabSession(
        const BrowserTabSession(urls: [a, b], activeIndex: 1),
      );
      final controller = build(storage: storage);

      final transient = controller.newTab(url: t1, transient: true);
      expect(controller.activeTab, same(transient));

      await controller.loadPersisted();

      expect(controller.tabs.map((tab) => tab.url), [a, b, t1]);
      expect(controller.activeTab, same(transient));
      expect(controller.activeIndex, 2);
      expect(
        await storage.loadTabSession(),
        const BrowserTabSession(urls: [a, b], activeIndex: 1),
      );
    });

    test('target=_blank inherits transient from its opener tab', () async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      final controller = build(storage: storage);

      final persistent = controller.newTab(url: a);
      controller.newTab(url: t1, transient: true);
      await pumpEventQueue();

      // target=_blank from a transient tab opens another transient tab.
      factory.drivers[1].emitOpenNewTab(t2);
      await pumpEventQueue();
      expect(controller.tabCount, 3);
      expect(controller.activeTab!.transient, isTrue);
      expect(controller.activeTab!.url, t2);
      expect(
        await storage.loadTabSession(),
        const BrowserTabSession(urls: [a]),
      );

      // target=_blank from a persistent tab opens a persistent tab.
      factory.drivers[0].emitOpenNewTab(b);
      await pumpEventQueue();
      expect(controller.tabCount, 4);
      expect(controller.activeTab!.transient, isFalse);
      expect(controller.activeTab!.url, b);
      expect(
        await storage.loadTabSession(),
        const BrowserTabSession(urls: [a, b], activeIndex: 1),
      );

      // Closing transient tabs removes both transient tabs, leaving persistent ones.
      await controller.closeTransientTabs();
      expect(controller.tabs.map((tab) => tab.id), [
        persistent.id,
        controller.tabs.last.id,
      ]);
      expect(controller.tabs.map((tab) => tab.url), [a, b]);
      expect(controller.activeTab!.url, b);
    });

    test('closeTransientTabs handles empty, active transient, and active persistent tabs',
        () async {
      final controller = build();
      var notifications = 0;
      controller.addListener(() => notifications += 1);

      // No-op when no transient tabs exist.
      final first = controller.newTab(url: a);
      final second = controller.newTab(url: b);
      notifications = 0;
      await controller.closeTransientTabs();
      expect(notifications, 0);
      expect(controller.tabCount, 2);
      expect(controller.activeTab, same(second));

      // Active tab is transient: closes all transient tabs and clamps index.
      controller.newTab(url: t1, transient: true);
      controller.newTab(url: t2, transient: true);
      expect(controller.tabCount, 4);
      expect(controller.activeTab!.transient, isTrue);

      await controller.closeTransientTabs();
      expect(controller.tabCount, 2);
      expect(controller.tabs, [first, second]);
      expect(controller.activeTab, same(second));

      // Active tab is persistent (with transient tabs around it): keeps it active.
      controller.newTab(url: t1, transient: true);
      controller.switchTab(first.id);
      expect(controller.activeTab, same(first));

      await controller.closeTransientTabs();
      expect(controller.tabCount, 2);
      expect(controller.tabs, [first, second]);
      expect(controller.activeTab, same(first));
    });

    test('closeTransientTabs(keepTabIds:) preserves kept transient tabs and tabById looks up tabs',
        () async {
      final controller = build();
      final persistent = controller.newTab(url: a);
      final keptTransient = controller.newTab(url: t1, transient: true);
      final droppedTransient = controller.newTab(url: t2, transient: true);

      expect(controller.tabById(persistent.id), same(persistent));
      expect(controller.tabById(keptTransient.id), same(keptTransient));
      expect(controller.tabById('missing-tab'), isNull);

      // Keep one transient tab alive while closing the other.
      controller.switchTab(keptTransient.id);
      await controller.closeTransientTabs(keepTabIds: {keptTransient.id});

      expect(controller.tabs, [persistent, keptTransient]);
      expect(controller.activeTab, same(keptTransient));
      expect(controller.tabById(keptTransient.id), same(keptTransient));
      expect(controller.tabById(droppedTransient.id), isNull);

      // Calling again with the same keepTabIds is a no-op.
      var notifications = 0;
      controller.addListener(() => notifications += 1);
      await controller.closeTransientTabs(keepTabIds: {keptTransient.id});
      expect(notifications, 0);
      expect(controller.tabs, [persistent, keptTransient]);
    });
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
        controller.resetProxy();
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

        await controller.toggleBookmark(
          url: 'http://box.tunn:3000',
          title: 'Box',
        );
        expect(libraryNotifies, 1);

        await controller.updateBookmark(
          'http://box.tunn:3000',
          title: 'Box Dev',
          newUrl: 'http://box.tunn:3000',
          standalone: true,
        );
        expect(libraryNotifies, 2);

        await controller.removeBookmark('http://box.tunn:3000');
        expect(libraryNotifies, 3);

        controller.libraryState.remember('http://box.tunn:3000');
        controller.libraryState.remember('http://gpu.tunn:8080');
        expect(libraryNotifies, 5);

        await controller.removeRecent('http://box.tunn:3000');
        expect(libraryNotifies, 6);

        await controller.clearRecents();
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
        controller.switchAdjacentTab(1);
        controller.setStandalone(true);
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
        controller.setStandalone(true);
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
      expect(controller.activeRewriteHost, isFalse);
      expect(controller.toggleRewriteHostForActivePage(), isNull);
      expect(tabStateNotifications, 0);

      final tabA = controller.newTab(url: 'http://laptop.tunn:5173/app');
      final tabB = controller.newTab(url: 'http://laptop.tunn:3000/api');
      controller.switchTab(tabA.id);
      tabStateNotifications = 0;

      expect(controller.activeRewriteHost, isFalse);
      expect(
        controller.rewriteHostEnabledForUrl('http://laptop.tunn:5173/other'),
        isFalse,
      );

      // Toggling ON affects only laptop.tunn:5173 (case-insensitive, any path)
      // and notifies tabState.
      expect(controller.toggleRewriteHostForActivePage(), isTrue);
      expect(tabStateNotifications, 1);
      expect(controller.activeRewriteHost, isTrue);
      expect(
        controller.rewriteHostEnabledForUrl('http://LAPTOP.TUNN:5173/settings'),
        isTrue,
      );
      expect(
        controller.rewriteHostEnabledForUrl('http://laptop.tunn:3000/api'),
        isFalse,
      );

      // Switching to port 3000 shows OFF.
      controller.switchTab(tabB.id);
      expect(controller.activeRewriteHost, isFalse);

      // Switching back to port 5173 preserves ON, then toggling OFF disables it.
      controller.switchTab(tabA.id);
      expect(controller.activeRewriteHost, isTrue);
      expect(controller.toggleRewriteHostForActivePage(), isFalse);
      expect(controller.activeRewriteHost, isFalse);
    });

    test('returns null no-op on https://*.tunn and non-.tunn URLs', () {
      final controller = build();
      controller.newTab(url: 'https://laptop.tunn:5173');
      expect(controller.toggleRewriteHostForActivePage(), isNull);
      expect(controller.activeRewriteHost, isFalse);

      controller.newTab(url: 'https://example.com');
      expect(controller.toggleRewriteHostForActivePage(), isNull);
      expect(controller.activeRewriteHost, isFalse);
    });
  });
}
