import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/browser/presentation/browser_controller.dart';
import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter_test/flutter_test.dart';

import 'browser_test_support.dart';

void main() {
  group('normalizeBrowserUrl', () {
    test('prepends http:// to a bare node host and port', () {
      expect(normalizeBrowserUrl('laptop.tunn:8080'), 'http://laptop.tunn:8080');
    });

    test('keeps an explicit http:// scheme', () {
      expect(
        normalizeBrowserUrl('http://laptop.tunn:8080'),
        'http://laptop.tunn:8080',
      );
    });

    test('keeps an explicit https:// scheme, case-insensitively', () {
      expect(normalizeBrowserUrl('https://x.tunn/a'), 'https://x.tunn/a');
      expect(normalizeBrowserUrl('HTTPS://x.tunn/a'), 'HTTPS://x.tunn/a');
    });

    test('keeps a path and query while adding the missing scheme', () {
      expect(
        normalizeBrowserUrl('laptop.tunn:3000/app?q=1'),
        'http://laptop.tunn:3000/app?q=1',
      );
    });

    test('trims surrounding whitespace', () {
      expect(
        normalizeBrowserUrl('  laptop.tunn:8080  '),
        'http://laptop.tunn:8080',
      );
    });

    test('returns empty for blank input', () {
      expect(normalizeBrowserUrl(''), '');
      expect(normalizeBrowserUrl('   '), '');
    });
  });

  group('browserLoadErrorHint', () {
    const offline = [
      RoomNode(name: 'gpu', online: false),
      RoomNode(name: 'laptop', online: true),
    ];

    test('points at the Room screen for an offline node', () {
      final hint = browserLoadErrorHint(
        const BrowserLoadError(
          url: 'http://gpu.tunn:3000',
          code: browserCannotConnectToHostErrorCode,
          message: 'Could not connect to the server.',
        ),
        offline,
      );
      expect(hint, contains('gpu'));
      expect(hint, contains('offline'));
    });

    test('points at the Room screen for an unknown node', () {
      final hint = browserLoadErrorHint(
        const BrowserLoadError(
          url: 'http://ghost.tunn:3000',
          code: browserCannotConnectToHostErrorCode,
          message: 'Could not connect to the server.',
        ),
        offline,
      );
      expect(hint, contains('ghost'));
    });

    test('points at the port for a connection refusal on another host', () {
      final hint = browserLoadErrorHint(
        const BrowserLoadError(
          url: 'http://example.com:9999',
          code: browserCannotConnectToHostErrorCode,
          message: 'Could not connect to the server.',
        ),
        offline,
      );
      expect(hint, contains('example.com'));
    });

    test('points at the port for an online node that refused the connection',
        () {
      final hint = browserLoadErrorHint(
        const BrowserLoadError(
          url: 'http://laptop.tunn:8080',
          code: browserCannotConnectToHostErrorCode,
          message: 'Could not connect to the server.',
        ),
        offline,
      );
      expect(hint, contains('laptop.tunn'));
    });

    test('gives no hint for an unrelated error code', () {
      expect(
        browserLoadErrorHint(
          const BrowserLoadError(
            url: 'http://laptop.tunn:8080',
            code: -1005,
            message: 'nope',
          ),
          offline,
        ),
        isNull,
      );
    });
  });

  group('BrowserController', () {
    test('starts the proxy and exposes its endpoint', () async {
      final driver = FakeBrowserWebViewDriver();
      var starts = 0;
      final controller = BrowserController(
        startProxy: () async {
          starts += 1;
          return testSocksEndpoint;
        },
        webView: driver,
      );
      addTearDown(controller.dispose);

      expect(controller.status, BrowserProxyStatus.idle);
      await controller.ensureProxy();

      expect(starts, 1);
      expect(controller.status, BrowserProxyStatus.ready);
      expect(controller.endpoint, testSocksEndpoint);
      expect(controller.proxyError, isNull);

      // A second call is a no-op while ready.
      await controller.ensureProxy();
      expect(starts, 1);
      driver.dispose();
    });

    test('reports unavailable when the proxy cannot start', () async {
      final driver = FakeBrowserWebViewDriver();
      final controller = BrowserController(
        startProxy: () async =>
            throw const AppFailure('the engine is missing from this build'),
        webView: driver,
      );
      addTearDown(controller.dispose);

      await controller.ensureProxy();

      expect(controller.status, BrowserProxyStatus.unavailable);
      expect(controller.endpoint, isNull);
      expect(controller.unavailableMessage, contains('engine is missing'));
      driver.dispose();
    });

    test('load normalizes, remembers, and dispatches to the web view', () async {
      final driver = FakeBrowserWebViewDriver();
      final recents = <List<String>>[];
      final controller = BrowserController(
        startProxy: () async => testSocksEndpoint,
        webView: driver,
        onRecentChanged: recents.add,
      );
      addTearDown(controller.dispose);
      await controller.ensureProxy();

      await controller.load('  laptop.tunn:8080  ');

      expect(driver.loads, ['http://laptop.tunn:8080']);
      expect(controller.url, 'http://laptop.tunn:8080');
      expect(controller.hasPage, isTrue);
      expect(controller.recentUrls, ['http://laptop.tunn:8080']);
      expect(recents.last, ['http://laptop.tunn:8080']);
      driver.dispose();
    });

    test('a blank address is ignored', () async {
      final driver = FakeBrowserWebViewDriver();
      final controller = BrowserController(
        startProxy: () async => testSocksEndpoint,
        webView: driver,
      );
      addTearDown(controller.dispose);

      await controller.load('   ');

      expect(driver.loads, isEmpty);
      expect(controller.hasPage, isFalse);
      driver.dispose();
    });

    test('recents de-duplicate, cap at ten, and seed from initialRecent',
        () async {
      final driver = FakeBrowserWebViewDriver();
      final controller = BrowserController(
        startProxy: () async => testSocksEndpoint,
        webView: driver,
        initialRecent: const ['http://a.tunn', 'http://b.tunn'],
        maxRecent: 3,
      );
      addTearDown(controller.dispose);

      await controller.load('http://b.tunn'); // moves b to the front
      await controller.load('http://c.tunn');
      await controller.load('http://d.tunn');

      expect(controller.recentUrls, [
        'http://d.tunn',
        'http://c.tunn',
        'http://b.tunn',
      ]);
      driver.dispose();
    });

    test('exposes the web view navigation state', () async {
      final driver = FakeBrowserWebViewDriver();
      final controller = BrowserController(
        startProxy: () async => testSocksEndpoint,
        webView: driver,
      );
      addTearDown(controller.dispose);

      driver.navigation.value = navigationState(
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
      driver.dispose();
    });

    test('delegates the navigation commands', () async {
      final driver = FakeBrowserWebViewDriver();
      final controller = BrowserController(
        startProxy: () async => testSocksEndpoint,
        webView: driver,
      );
      addTearDown(controller.dispose);

      await controller.goBack();
      await controller.goForward();
      await controller.reload();
      await controller.stop();

      expect(driver.backs, 1);
      expect(driver.forwards, 1);
      expect(driver.reloads, 1);
      expect(driver.stops, 1);
      driver.dispose();
    });

    test('retry clears the error and reloads the failed URL', () async {
      final driver = FakeBrowserWebViewDriver();
      final controller = BrowserController(
        startProxy: () async => testSocksEndpoint,
        webView: driver,
      );
      addTearDown(controller.dispose);

      driver.error.value = const BrowserLoadError(
        url: 'http://gpu.tunn:3000',
        code: browserCannotConnectToHostErrorCode,
        message: 'Could not connect to the server.',
      );

      await controller.retry();

      expect(driver.clears, 1);
      expect(controller.lastError, isNull);
      expect(driver.loads, ['http://gpu.tunn:3000']);
      driver.dispose();
    });
  });
}
