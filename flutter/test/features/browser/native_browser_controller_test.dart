import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';

const _codec = StandardMethodCodec();

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  final messenger = TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;

  /// Feeds one platform -> Dart event into [channel] as the native view would.
  Future<void> emit(int viewId, String method, Map<String, Object?> args) {
    return messenger.handlePlatformMessage(
      nativeBrowserChannelName(viewId),
      _codec.encodeMethodCall(MethodCall(method, args)),
      (_) {},
    );
  }

  group('NativeBrowserController commands', () {
    late NativeBrowserController controller;
    late List<MethodCall> calls;

    setUp(() {
      controller = NativeBrowserController();
      calls = <MethodCall>[];
    });

    tearDown(() {
      controller.dispose();
      messenger.setMockMethodCallHandler(
        MethodChannel(nativeBrowserChannelName(7)),
        null,
      );
    });

    void attachWithRecorder() {
      messenger.setMockMethodCallHandler(
        MethodChannel(nativeBrowserChannelName(7)),
        (call) async {
          calls.add(call);
          return null;
        },
      );
      controller.attach(7);
    }

    test('loadUrl/goBack/goForward/reload/stopLoading reach the view channel',
        () async {
      attachWithRecorder();

      await controller.loadUrl('http://laptop.tunn:8080');
      await controller.goBack();
      await controller.goForward();
      await controller.reload();
      await controller.stopLoading();

      expect(calls.map((call) => call.method), [
        'loadUrl',
        'goBack',
        'goForward',
        'reload',
        'stopLoading',
      ]);
      expect(calls.first.arguments, {'url': 'http://laptop.tunn:8080'});
      expect(calls[1].arguments, isNull);
    });

    test('commands before attach are inert', () async {
      await controller.loadUrl('http://laptop.tunn:8080');
      expect(calls, isEmpty);
      expect(controller.viewId, isNull);
    });

    test('loadUrl clears a stale load error', () async {
      attachWithRecorder();
      controller.error.value = const BrowserLoadError(
        url: 'http://gpu.tunn:3000',
        code: -1004,
        message: 'Could not connect to the server.',
      );

      await controller.loadUrl('http://laptop.tunn:8080');

      expect(controller.error.value, isNull);
    });

    test('loadUrl clears a stale detected manifest', () async {
      attachWithRecorder();
      controller.detectedManifest.value = const DetectedWebAppManifest(
        name: 'Ovis',
        startUrl: 'http://laptop.tunn:7317',
      );

      await controller.loadUrl('http://laptop.tunn:8080');

      expect(controller.detectedManifest.value, isNull);
    });

    test('re-attaching detaches the previous view', () async {
      attachWithRecorder();
      controller.attach(7);
      expect(controller.viewId, 7);

      await controller.loadUrl('http://gpu.tunn:3000');
      expect(calls.single.arguments, {'url': 'http://gpu.tunn:3000'});
    });
  });

  group('NativeBrowserController events', () {
    late NativeBrowserController controller;

    setUp(() {
      controller = NativeBrowserController();
      controller.attach(7);
    });

    tearDown(() {
      controller.dispose();
      messenger.setMockMethodCallHandler(
        MethodChannel(nativeBrowserChannelName(7)),
        null,
      );
    });

    test('an onNavigationState event updates the navigation notifier', () async {
      await emit(7, 'onNavigationState', {
        'url': 'http://laptop.tunn:8080/login',
        'title': 'Sign in',
        'canGoBack': true,
        'canGoForward': false,
        'isLoading': false,
        'progress': 1.0,
      });

      final state = controller.navigation.value!;
      expect(state.url, 'http://laptop.tunn:8080/login');
      expect(state.title, 'Sign in');
      expect(state.canGoBack, isTrue);
      expect(state.canGoForward, isFalse);
      expect(state.isLoading, isFalse);
      expect(state.progress, 1.0);
    });

    test('an onLoadError event updates the error notifier', () async {
      await emit(7, 'onLoadError', {
        'url': 'http://gpu.tunn:3000',
        'code': -1004,
        'message': 'Could not connect to the server.',
      });

      final failure = controller.error.value!;
      expect(failure.url, 'http://gpu.tunn:3000');
      expect(failure.code, -1004);
      expect(failure.message, contains('connect'));
    });

    test('a malformed event payload is ignored', () async {
      await emit(7, 'onNavigationState', {'url': 42});
      expect(controller.navigation.value, isNull);

      await emit(7, 'onLoadError', {'code': 'nope'});
      expect(controller.error.value, isNull);
    });

    test('an onOpenNewTab event emits the URL on the stream', () async {
      final urls = <String>[];
      final subscription = controller.openNewTab.listen(urls.add);
      addTearDown(subscription.cancel);

      await emit(7, 'onOpenNewTab', {'url': 'http://api.tunn:8080'});
      await pumpEventQueue();

      expect(urls, ['http://api.tunn:8080']);
    });

    test('a malformed onOpenNewTab payload is ignored', () async {
      final urls = <String>[];
      final subscription = controller.openNewTab.listen(urls.add);
      addTearDown(subscription.cancel);

      await emit(7, 'onOpenNewTab', {'url': 42});
      await emit(7, 'onOpenNewTab', {'nope': true});
      await pumpEventQueue();

      expect(urls, isEmpty);
    });

    test('an onChromeCollapsed event emits the state on the stream', () async {
      final states = <bool>[];
      final subscription = controller.chromeCollapsed.listen(states.add);
      addTearDown(subscription.cancel);

      await emit(7, 'onChromeCollapsed', {'collapsed': true});
      await emit(7, 'onChromeCollapsed', {'collapsed': false});
      await pumpEventQueue();

      expect(states, [true, false]);
    });

    test('a malformed onChromeCollapsed payload is ignored', () async {
      final states = <bool>[];
      final subscription = controller.chromeCollapsed.listen(states.add);
      addTearDown(subscription.cancel);

      await emit(7, 'onChromeCollapsed', {'collapsed': 'yes'});
      await emit(7, 'onChromeCollapsed', {'nope': true});
      await pumpEventQueue();

      expect(states, isEmpty);
      expect(
        NativeBrowserController.chromeCollapsedFlag({'collapsed': true}),
        isTrue,
      );
      expect(NativeBrowserController.chromeCollapsedFlag(null), isNull);
    });

    test('a finished navigation clears a stale load error', () async {
      await emit(7, 'onLoadError', {
        'url': 'http://gpu.tunn:3000',
        'code': -1004,
        'message': 'Could not connect to the server.',
      });
      expect(controller.error.value, isNotNull);

      await emit(7, 'onNavigationState', {
        'url': 'http://laptop.tunn:8080',
        'title': 'home',
        'canGoBack': false,
        'canGoForward': false,
        'isLoading': false,
        'progress': 1.0,
      });

      expect(controller.error.value, isNull);
    });

    test('an in-flight navigation keeps the error until it finishes',
        () async {
      await emit(7, 'onLoadError', {
        'url': 'http://gpu.tunn:3000',
        'code': -1004,
        'message': 'Could not connect to the server.',
      });

      await emit(7, 'onNavigationState', {
        'url': 'http://laptop.tunn:8080',
        'title': 'home',
        'canGoBack': false,
        'canGoForward': false,
        'isLoading': true,
        'progress': 0.2,
      });

      expect(controller.error.value, isNotNull);
    });

    test('detach clears the state and stops listening', () async {
      await emit(7, 'onNavigationState', {
        'url': 'http://laptop.tunn:8080',
        'title': 'home',
        'canGoBack': false,
        'canGoForward': false,
        'isLoading': true,
        'progress': 0.4,
      });
      expect(controller.navigation.value, isNotNull);

      controller.detach();
      expect(controller.navigation.value, isNull);
      expect(controller.error.value, isNull);
      expect(controller.viewId, isNull);
    });

    test('an onWebAppManifest event updates the detected manifest', () async {
      await emit(7, 'onWebAppManifest', {
        'name': 'Ovis',
        'shortName': 'Ovis',
        'startUrl': 'http://laptop.tunn:7317/',
        'display': 'standalone',
        'themeColor': '#101014',
        'iconDataUrl': 'data:image/png;base64,AAAA',
      });

      final manifest = controller.detectedManifest.value!;
      expect(manifest.name, 'Ovis');
      expect(manifest.startUrl, 'http://laptop.tunn:7317/');
      expect(manifest.display, 'standalone');
      expect(manifest.isStandalone, isTrue);
    });

    test('a malformed or manifest-less event clears the detected manifest',
        () async {
      await emit(7, 'onWebAppManifest', {
        'name': 'Ovis',
        'startUrl': 'http://laptop.tunn:7317',
      });
      expect(controller.detectedManifest.value, isNotNull);

      await emit(7, 'onWebAppManifest', {'nope': true});
      expect(controller.detectedManifest.value, isNull);
    });

    test('detach clears the detected manifest', () async {
      await emit(7, 'onWebAppManifest', {
        'name': 'Ovis',
        'startUrl': 'http://laptop.tunn:7317',
      });
      expect(controller.detectedManifest.value, isNotNull);

      controller.detach();
      expect(controller.detectedManifest.value, isNull);
    });
  });

  group('NativeBrowserController page actions', () {
    late NativeBrowserController controller;
    late List<MethodCall> calls;
    Object? findReply;

    setUp(() {
      controller = NativeBrowserController();
      calls = <MethodCall>[];
      findReply = null;
    });

    tearDown(() {
      controller.dispose();
      messenger.setMockMethodCallHandler(
        MethodChannel(nativeBrowserChannelName(7)),
        null,
      );
    });

    void attachWithRecorder() {
      messenger.setMockMethodCallHandler(
        MethodChannel(nativeBrowserChannelName(7)),
        (call) async {
          calls.add(call);
          return call.method == 'findInPage' ? findReply : null;
        },
      );
      controller.attach(7);
    }

    test('findInPage sends the query and parses the native counters', () async {
      findReply = {'activeMatch': 2, 'totalMatches': 5};
      attachWithRecorder();

      final result = await controller.findInPage('log', forward: false);

      expect(calls.single.method, 'findInPage');
      expect(calls.single.arguments, {'query': 'log', 'forward': false});
      expect(result, const BrowserFindResult(activeMatch: 2, totalMatches: 5));
      expect(result.label, '2/5');
    });

    test('findInPage defaults to forward and reports 0/0 for a bad reply',
        () async {
      findReply = 'not-a-map';
      attachWithRecorder();

      final result = await controller.findInPage('log');

      expect(calls.single.arguments, {'query': 'log', 'forward': true});
      expect(result, BrowserFindResult.none);
    });

    test('clearFindInPage, setPageZoom and clearSiteData reach the channel',
        () async {
      attachWithRecorder();

      await controller.clearFindInPage();
      await controller.setPageZoom(1.25);
      await controller.clearSiteData();

      expect(calls.map((call) => call.method), [
        'clearFindInPage',
        'setPageZoom',
        'clearSiteData',
      ]);
      expect(calls[0].arguments, isNull);
      expect(calls[1].arguments, {'zoom': 1.25});
      expect(calls[2].arguments, isNull);
    });

    test('the page-action commands are inert before attach', () async {
      expect(await controller.findInPage('log'), BrowserFindResult.none);
      await controller.clearFindInPage();
      await controller.setPageZoom(1.25);
      await controller.clearSiteData();

      expect(calls, isEmpty);
    });

    test('updateProxy sends the new loopback endpoint to the view', () async {
      attachWithRecorder();

      await controller.updateProxy(
        host: '127.0.0.1',
        port: 60000,
        user: 'u',
        password: 'p',
      );

      expect(calls.single.method, 'updateProxy');
      expect(calls.single.arguments, {
        'proxyHost': '127.0.0.1',
        'proxyPort': 60000,
        'proxyUser': 'u',
        'proxyPass': 'p',
      });
    });

    test('updateProxy is inert before attach', () async {
      await controller.updateProxy(
        host: '127.0.0.1',
        port: 60000,
        user: 'u',
        password: 'p',
      );

      expect(calls, isEmpty);
    });
  });

  group('BrowserFindResult parsing', () {
    test('reads a well-formed reply', () {
      final result = BrowserFindResult.tryParse({
        'activeMatch': 1,
        'totalMatches': 3,
      });
      expect(result, const BrowserFindResult(activeMatch: 1, totalMatches: 3));
    });

    test('rejects a malformed reply', () {
      expect(BrowserFindResult.tryParse(null), isNull);
      expect(BrowserFindResult.tryParse('nope'), isNull);
      expect(BrowserFindResult.tryParse({'activeMatch': 1}), isNull);
      expect(
        BrowserFindResult.tryParse({'activeMatch': '1', 'totalMatches': 3}),
        isNull,
      );
    });
  });

  group('BrowserNavigationState/BrowserLoadError parsing', () {
    test('reads a well-formed navigation payload', () {
      final state = BrowserNavigationState.tryParse({
        'url': 'http://x.tunn',
        'title': 'x',
        'canGoBack': true,
        'canGoForward': true,
        'isLoading': false,
        'progress': 0.5,
      });
      expect(state, isNotNull);
      expect(state!.progress, 0.5);
    });

    test('rejects an incomplete navigation payload', () {
      expect(BrowserNavigationState.tryParse(null), isNull);
      expect(BrowserNavigationState.tryParse('nope'), isNull);
      expect(BrowserNavigationState.tryParse({'url': 'http://x.tunn'}), isNull);
    });

    test('reads a well-formed load-error payload and rejects others', () {
      final failure = BrowserLoadError.tryParse({
        'url': 'http://x.tunn',
        'code': -999,
        'message': 'cancelled',
      });
      expect(failure, isNotNull);
      expect(failure!.code, -999);

      expect(BrowserLoadError.tryParse({'url': 'http://x.tunn'}), isNull);
      expect(BrowserLoadError.tryParse(null), isNull);
    });
  });

  group('NativeBrowserView', () {
    testWidgets('renders a placeholder off iOS/macOS', (tester) async {
      final controller = NativeBrowserController();
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: NativeBrowserView(
            controller: controller,
            proxyHost: '127.0.0.1',
            proxyPort: 54321,
            proxyUser: 'u',
            proxyPass: 'p',
            isIOS: false,
            isMacOS: false,
          ),
        ),
      );

      expect(find.textContaining('available on iOS and macOS'), findsOneWidget);
      expect(controller.viewId, isNull);
    });
  });
}
