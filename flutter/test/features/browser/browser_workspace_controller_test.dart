import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/browser/presentation/browser_controller.dart';
import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter_test/flutter_test.dart';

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
    List<String> initialRecent = const [],
    void Function(List<String>)? onRecentChanged,
    int maxRecent = 10,
    Future<TunnSocksEndpoint> Function()? startProxy,
  }) {
    workspace = BrowserWorkspaceController(
      startProxy: startProxy ?? () async => testSocksEndpoint,
      createDriver: factory.call,
      initialRecent: initialRecent,
      onRecentChanged: onRecentChanged,
      maxRecent: maxRecent,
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
  });

  group('openUrl', () {
    test('creates a tab, auto-qualifies a room node, and remembers the URL',
        () async {
      final controller = build();
      controller.updateNodes(const [
        RoomNode(name: 'laptop', online: true),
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
      controller.updateNodes(const [RoomNode(name: 'laptop', online: true)]);

      await controller.openUrl('example.com');

      expect(factory.last.loads, ['http://example.com']);
    });

    test('navigates the active tab rather than opening a new one', () async {
      final controller = build();
      controller.newTab();

      await controller.openUrl('http://a.tunn');
      await controller.openUrl('http://b.tunn');

      expect(controller.tabCount, 1);
      expect(factory.last.loads, ['http://a.tunn', 'http://b.tunn']);
    });

    test('a blank address is ignored', () async {
      final controller = build();
      await controller.openUrl('   ');
      expect(controller.tabCount, 0);
      expect(factory.drivers, isEmpty);
    });

    test('recents de-duplicate and cap at maxRecent', () async {
      final recents = <List<String>>[];
      final controller = build(
        initialRecent: const ['http://a.tunn', 'http://b.tunn'],
        onRecentChanged: recents.add,
        maxRecent: 3,
      );

      await controller.openUrl('http://b.tunn'); // moves b to the front
      await controller.openUrl('http://c.tunn');
      await controller.openUrl('http://d.tunn');

      expect(controller.recentUrls, [
        'http://d.tunn',
        'http://c.tunn',
        'http://b.tunn',
      ]);
      expect(recents.last, controller.recentUrls);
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
}
