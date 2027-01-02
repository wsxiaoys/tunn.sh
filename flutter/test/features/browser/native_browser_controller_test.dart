import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/platform/browser_bridge.g.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  final messenger =
      TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;

  String hostChannel(int viewId, String method) =>
      'dev.flutter.pigeon.tunn_app.TunnBrowserHostApi.$method.$viewId';

  String flutterChannel(int viewId, String method) =>
      'dev.flutter.pigeon.tunn_app.TunnBrowserFlutterApi.$method.$viewId';

  /// Feeds one platform -> Dart Pigeon event into the view's FlutterApi channel.
  Future<void> emit(int viewId, String method, List<Object?> args) {
    return messenger.handlePlatformMessage(
      flutterChannel(viewId, method),
      TunnBrowserFlutterApi.pigeonChannelCodec.encodeMessage(args),
      (_) {},
    );
  }

  /// Registers mock handlers for all 12 `TunnBrowserHostApi` channels for [viewId].
  void registerHostRecorder(
    int viewId,
    List<(String method, List<Object?>? args)> calls, {
    BridgeBrowserFindResult Function()? findReply,
    String? Function(String script)? evalReply,
    Uint8List? Function()? snapshotReply,
  }) {
    const methods = <String>[
      'loadUrl',
      'goBack',
      'goForward',
      'reload',
      'stopLoading',
      'findInPage',
      'clearFindInPage',
      'setPageZoom',
      'clearSiteData',
      'updateProxy',
      'evaluateJavaScript',
      'takeSnapshot',
    ];
    for (final method in methods) {
      messenger.setMockMessageHandler(hostChannel(viewId, method), (
        message,
      ) async {
        final decoded = message == null
            ? null
            : TunnBrowserHostApi.pigeonChannelCodec.decodeMessage(message)
                  as List<Object?>?;
        calls.add((method, decoded));
        if (method == 'findInPage') {
          final result =
              findReply?.call() ??
              BridgeBrowserFindResult(activeMatch: 0, totalMatches: 0);
          return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(<Object?>[
            result,
          ]);
        }
        if (method == 'evaluateJavaScript') {
          final script = decoded?.first as String? ?? '';
          return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(<Object?>[
            evalReply?.call(script),
          ]);
        }
        if (method == 'takeSnapshot') {
          return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(<Object?>[
            snapshotReply?.call(),
          ]);
        }
        return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(<Object?>[
          null,
        ]);
      });
    }
  }

  void clearHostRecorder(int viewId) {
    const methods = <String>[
      'loadUrl',
      'goBack',
      'goForward',
      'reload',
      'stopLoading',
      'findInPage',
      'clearFindInPage',
      'setPageZoom',
      'clearSiteData',
      'updateProxy',
      'evaluateJavaScript',
      'takeSnapshot',
    ];
    for (final method in methods) {
      messenger.setMockMessageHandler(hostChannel(viewId, method), null);
    }
  }

  group('NativeBrowserController commands', () {
    late NativeBrowserController controller;
    late List<(String method, List<Object?>? args)> calls;

    setUp(() {
      controller = NativeBrowserController();
      calls = <(String, List<Object?>?)>[];
    });

    tearDown(() {
      controller.dispose();
      clearHostRecorder(7);
    });

    void attachWithRecorder() {
      registerHostRecorder(7, calls);
      controller.attach(7);
    }

    test(
      'loadUrl/goBack/goForward/reload/stopLoading reach the view channels',
      () async {
        attachWithRecorder();

        await controller.loadUrl('http://laptop.tunn:8080');
        await controller.goBack();
        await controller.goForward();
        await controller.reload();
        await controller.stopLoading();

        expect(calls.map((c) => c.$1), [
          'loadUrl',
          'goBack',
          'goForward',
          'reload',
          'stopLoading',
        ]);
        expect(calls.first.$2, ['http://laptop.tunn:8080']);
        expect(calls[1].$2, isNull);
      },
    );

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

    test('loadUrl clears a stale favicon', () async {
      attachWithRecorder();
      controller.favicon.value = 'data:image/png;base64,AAAA';

      await controller.loadUrl('http://laptop.tunn:8080');

      expect(controller.favicon.value, isNull);
    });

    test('re-attaching detaches the previous view', () async {
      attachWithRecorder();
      controller.attach(7);
      expect(controller.viewId, 7);

      await controller.loadUrl('http://gpu.tunn:3000');
      expect(calls.single.$1, 'loadUrl');
      expect(calls.single.$2, ['http://gpu.tunn:3000']);
    });

    test(
      'loadUrl surfaces PlatformException(bad-url) from native bridge',
      () async {
        controller.attach(7);
        const channel =
            'dev.flutter.pigeon.tunn_app.TunnBrowserHostApi.loadUrl.7';
        const codec = TunnBrowserHostApi.pigeonChannelCodec;
        TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
            .setMockDecodedMessageHandler<Object?>(
              const BasicMessageChannel<Object?>(channel, codec),
              (Object? message) async => <Object?>[
                'bad-url',
                'loadUrl needs a valid URL string.',
                null,
              ],
            );

        await expectLater(
          () => controller.loadUrl('not a valid url'),
          throwsA(
            isA<PlatformException>().having((e) => e.code, 'code', 'bad-url'),
          ),
        );
      },
    );
  });

  group('NativeBrowserController events', () {
    late NativeBrowserController controller;

    setUp(() {
      controller = NativeBrowserController();
      controller.attach(7);
    });

    tearDown(() {
      controller.dispose();
      clearHostRecorder(7);
    });

    test(
      'an onNavigationState event updates the navigation notifier',
      () async {
        await emit(7, 'onNavigationState', [
          BridgeBrowserNavigationState(
            url: 'http://laptop.tunn:8080/login',
            title: 'Sign in',
            canGoBack: true,
            canGoForward: false,
            isLoading: false,
            progress: 1.0,
          ),
        ]);

        final state = controller.navigation.value!;
        expect(state.url, 'http://laptop.tunn:8080/login');
        expect(state.title, 'Sign in');
        expect(state.canGoBack, isTrue);
        expect(state.canGoForward, isFalse);
        expect(state.isLoading, isFalse);
        expect(state.progress, 1.0);
      },
    );

    test('an onLoadError event updates the error notifier', () async {
      await emit(7, 'onLoadError', [
        BridgeBrowserLoadError(
          url: 'http://gpu.tunn:3000',
          code: -1004,
          message: 'Could not connect to the server.',
        ),
      ]);

      final failure = controller.error.value!;
      expect(failure.url, 'http://gpu.tunn:3000');
      expect(failure.code, -1004);
      expect(failure.message, contains('connect'));
    });

    test('an onOpenNewTab event emits the URL on the stream', () async {
      final urls = <String>[];
      final subscription = controller.openNewTab.listen(urls.add);
      addTearDown(subscription.cancel);

      await emit(7, 'onOpenNewTab', ['http://api.tunn:8080']);
      await emit(7, 'onOpenNewTab', ['']);
      await pumpEventQueue();

      expect(urls, ['http://api.tunn:8080']);
    });

    test('an onChromeCollapsed event emits the state on the stream', () async {
      final states = <bool>[];
      final subscription = controller.chromeCollapsed.listen(states.add);
      addTearDown(subscription.cancel);

      await emit(7, 'onChromeCollapsed', [true]);
      await emit(7, 'onChromeCollapsed', [false]);
      await pumpEventQueue();

      expect(states, [true, false]);
    });

    test('a finished navigation clears a stale load error', () async {
      await emit(7, 'onLoadError', [
        BridgeBrowserLoadError(
          url: 'http://gpu.tunn:3000',
          code: -1004,
          message: 'Could not connect to the server.',
        ),
      ]);
      expect(controller.error.value, isNotNull);

      await emit(7, 'onNavigationState', [
        BridgeBrowserNavigationState(
          url: 'http://laptop.tunn:8080',
          title: 'home',
          canGoBack: false,
          canGoForward: false,
          isLoading: false,
          progress: 1.0,
        ),
      ]);

      expect(controller.error.value, isNull);
    });

    test('an in-flight navigation keeps the error until it finishes', () async {
      await emit(7, 'onLoadError', [
        BridgeBrowserLoadError(
          url: 'http://gpu.tunn:3000',
          code: -1004,
          message: 'Could not connect to the server.',
        ),
      ]);

      await emit(7, 'onNavigationState', [
        BridgeBrowserNavigationState(
          url: 'http://laptop.tunn:8080',
          title: 'home',
          canGoBack: false,
          canGoForward: false,
          isLoading: true,
          progress: 0.2,
        ),
      ]);

      expect(controller.error.value, isNotNull);
    });

    test('detach clears the state and stops listening', () async {
      await emit(7, 'onNavigationState', [
        BridgeBrowserNavigationState(
          url: 'http://laptop.tunn:8080',
          title: 'home',
          canGoBack: false,
          canGoForward: false,
          isLoading: true,
          progress: 0.4,
        ),
      ]);
      expect(controller.navigation.value, isNotNull);

      controller.detach();
      expect(controller.navigation.value, isNull);
      expect(controller.error.value, isNull);
      expect(controller.viewId, isNull);

      await emit(7, 'onNavigationState', [
        BridgeBrowserNavigationState(
          url: 'http://laptop.tunn:8080/after-detach',
          title: 'after',
          canGoBack: false,
          canGoForward: false,
          isLoading: false,
          progress: 1.0,
        ),
      ]);
      expect(controller.navigation.value, isNull);
    });

    test('an onFavicon event updates the favicon', () async {
      await emit(7, 'onFavicon', ['data:image/png;base64,AAAA']);

      expect(controller.favicon.value, 'data:image/png;base64,AAAA');
    });

    test('a null or non-raster onFavicon event clears it', () async {
      await emit(7, 'onFavicon', ['data:image/png;base64,AAAA']);
      expect(controller.favicon.value, isNotNull);

      await emit(7, 'onFavicon', [null]);
      expect(controller.favicon.value, isNull);

      await emit(7, 'onFavicon', ['data:image/png;base64,AAAA']);
      await emit(7, 'onFavicon', ['data:image/svg+xml;base64,AAAA']);
      expect(controller.favicon.value, isNull);

      await emit(7, 'onFavicon', ['https://a.tunn/favicon.ico']);
      expect(controller.favicon.value, isNull);
    });

    test('detach clears the favicon', () async {
      await emit(7, 'onFavicon', ['data:image/png;base64,AAAA']);
      expect(controller.favicon.value, isNotNull);

      controller.detach();
      expect(controller.favicon.value, isNull);
    });
  });

  group('NativeBrowserController page actions', () {
    late NativeBrowserController controller;
    late List<(String method, List<Object?>? args)> calls;
    BridgeBrowserFindResult? findReply;

    setUp(() {
      controller = NativeBrowserController();
      calls = <(String, List<Object?>?)>[];
      findReply = null;
    });

    tearDown(() {
      controller.dispose();
      clearHostRecorder(7);
    });

    void attachWithRecorder() {
      registerHostRecorder(
        7,
        calls,
        findReply: () =>
            findReply ??
            BridgeBrowserFindResult(activeMatch: 0, totalMatches: 0),
      );
      controller.attach(7);
    }

    test('findInPage sends the query and returns the typed counters', () async {
      findReply = BridgeBrowserFindResult(activeMatch: 2, totalMatches: 5);
      attachWithRecorder();

      final result = await controller.findInPage('log', forward: false);

      expect(calls.single.$1, 'findInPage');
      expect(calls.single.$2, ['log', false]);
      expect(result, const BrowserFindResult(activeMatch: 2, totalMatches: 5));
      expect(result.label, '2/5');
    });

    test('findInPage defaults to forward', () async {
      attachWithRecorder();

      final result = await controller.findInPage('log');

      expect(calls.single.$2, ['log', true]);
      expect(result, BrowserFindResult.none);
    });

    test(
      'clearFindInPage, setPageZoom (clamped), and clearSiteData reach the channels',
      () async {
        attachWithRecorder();

        await controller.clearFindInPage();
        await controller.setPageZoom(1.25);
        await controller.setPageZoom(0.1);
        await controller.setPageZoom(5.0);
        await controller.clearSiteData();

        expect(calls.map((c) => c.$1), [
          'clearFindInPage',
          'setPageZoom',
          'setPageZoom',
          'setPageZoom',
          'clearSiteData',
        ]);
        expect(calls[0].$2, isNull);
        expect(calls[1].$2, [1.25]);
        expect(calls[2].$2, [0.5]);
        expect(calls[3].$2, [3.0]);
        expect(calls[4].$2, isNull);
      },
    );

    test('the page-action commands are inert before attach', () async {
      expect(await controller.findInPage('log'), BrowserFindResult.none);
      await controller.clearFindInPage();
      await controller.setPageZoom(1.25);
      await controller.clearSiteData();

      expect(calls, isEmpty);
    });

    test('updateProxy sends the typed loopback endpoint to the view', () async {
      attachWithRecorder();

      await controller.updateProxy(host: '127.0.0.1', port: 60000);

      expect(calls.single.$1, 'updateProxy');
      expect(calls.single.$2, [
        BridgeBrowserProxyConfig(host: '127.0.0.1', port: 60000),
      ]);
    });

    test('updateProxy is inert before attach', () async {
      await controller.updateProxy(host: '127.0.0.1', port: 60000);

      expect(calls, isEmpty);
    });

    test(
      'evaluateJavaScript and takeSnapshot return results when attached',
      () async {
        final png = Uint8List.fromList(<int>[137, 80, 78, 71]);
        registerHostRecorder(
          7,
          calls,
          evalReply: (script) => 'result:$script',
          snapshotReply: () => png,
        );
        controller.attach(7);

        final jsResult = await controller.evaluateJavaScript('document.title');
        final snapResult = await controller.takeSnapshot();

        expect(jsResult, 'result:document.title');
        expect(snapResult, png);
        expect(calls.map((c) => c.$1), ['evaluateJavaScript', 'takeSnapshot']);
        expect(calls.first.$2, ['document.title']);
      },
    );

    test(
      'evaluateJavaScript and takeSnapshot return null when unattached or on PlatformException',
      () async {
        expect(await controller.evaluateJavaScript('1+1'), isNull);
        expect(await controller.takeSnapshot(), isNull);

        controller.attach(7);
        // No mock handler registered -> Pigeon throws PlatformException(channel-error).
        expect(await controller.evaluateJavaScript('1+1'), isNull);
        expect(await controller.takeSnapshot(), isNull);
      },
    );
  });

  group('NativeBrowserView', () {
    testWidgets('renders a placeholder off iOS/Android', (tester) async {
      final controller = NativeBrowserController();
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: NativeBrowserView(
            controller: controller,
            proxyHost: '127.0.0.1',
            proxyPort: 54321,
            isIOS: false,
            isAndroid: false,
          ),
        ),
      );

      expect(
        find.text('Browsing is available on iOS and Android.'),
        findsOneWidget,
      );
      expect(find.byType(AppKitView), findsNothing);
      expect(find.byType(UiKitView), findsNothing);
      expect(controller.viewId, isNull);
    });

    testWidgets(
      'UiKitView omits hideInputAccessoryView by default and forwards true when enabled',
      (tester) async {
        final controller = NativeBrowserController();
        addTearDown(controller.dispose);
        messenger.setMockMethodCallHandler(
          SystemChannels.platform_views,
          (MethodCall call) async => null,
        );
        addTearDown(
          () => messenger.setMockMethodCallHandler(
            SystemChannels.platform_views,
            null,
          ),
        );

        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              initialUrl: 'http://workstation-a.tunn:3000',
              tabId: 'tab-browser',
              isIOS: true,
              isAndroid: false,
            ),
          ),
        );

        final defaultUiKitView = tester.widget<UiKitView>(
          find.byType(UiKitView),
        );
        final defaultParams = Map<String, Object?>.from(
          defaultUiKitView.creationParams as Map<Object?, Object?>,
        );
        expect(defaultParams, <String, Object?>{
          'proxyHost': '127.0.0.1',
          'proxyPort': 54321,
          'initialUrl': 'http://workstation-a.tunn:3000',
          'tabId': 'tab-browser',
        });
        expect(defaultParams.containsKey('hideInputAccessoryView'), isFalse);

        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              initialUrl: 'http://workstation-a.tunn:7318/?embed=1',
              tabId: 'terminal-chat:node-1',
              hideInputAccessoryView: true,
              isIOS: true,
              isAndroid: false,
            ),
          ),
        );

        final hiddenUiKitView = tester.widget<UiKitView>(
          find.byType(UiKitView),
        );
        final hiddenParams = Map<String, Object?>.from(
          hiddenUiKitView.creationParams as Map<Object?, Object?>,
        );
        expect(hiddenParams, <String, Object?>{
          'proxyHost': '127.0.0.1',
          'proxyPort': 54321,
          'initialUrl': 'http://workstation-a.tunn:7318/?embed=1',
          'tabId': 'terminal-chat:node-1',
          'hideInputAccessoryView': true,
        });
      },
    );

    testWidgets('AndroidView omits hideInputAccessoryView even when enabled', (
      tester,
    ) async {
      final controller = NativeBrowserController();
      addTearDown(controller.dispose);
      messenger.setMockMethodCallHandler(
        SystemChannels.platform_views,
        (MethodCall call) async => null,
      );
      addTearDown(
        () => messenger.setMockMethodCallHandler(
          SystemChannels.platform_views,
          null,
        ),
      );

      await tester.pumpWidget(
        MaterialApp(
          home: NativeBrowserView(
            controller: controller,
            proxyHost: '127.0.0.1',
            proxyPort: 54321,
            hideInputAccessoryView: true,
            isIOS: false,
            isAndroid: true,
          ),
        ),
      );

      final androidView = tester.widget<AndroidView>(find.byType(AndroidView));
      final params = Map<String, Object?>.from(
        androidView.creationParams as Map<Object?, Object?>,
      );
      expect(params, <String, Object?>{
        'proxyHost': '127.0.0.1',
        'proxyPort': 54321,
      });
      expect(params.containsKey('hideInputAccessoryView'), isFalse);
      expect(
        params.containsKey('allowsBackForwardNavigationGestures'),
        isFalse,
      );
      expect(params.containsKey('backgroundColor'), isFalse);
    });

    testWidgets(
      'UiKitView omits allowsBackForwardNavigationGestures by default and forwards false when disabled',
      (tester) async {
        final controller = NativeBrowserController();
        addTearDown(controller.dispose);
        messenger.setMockMethodCallHandler(
          SystemChannels.platform_views,
          (MethodCall call) async => null,
        );
        addTearDown(
          () => messenger.setMockMethodCallHandler(
            SystemChannels.platform_views,
            null,
          ),
        );

        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              initialUrl: 'http://workstation-a.tunn:3000',
              tabId: 'tab-browser',
              isIOS: true,
              isAndroid: false,
            ),
          ),
        );

        final defaultBrowserView = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(defaultBrowserView.allowsBackForwardNavigationGestures, isTrue);

        final defaultUiKitView = tester.widget<UiKitView>(
          find.byType(UiKitView),
        );
        final defaultParams = Map<String, Object?>.from(
          defaultUiKitView.creationParams as Map<Object?, Object?>,
        );
        expect(defaultParams, <String, Object?>{
          'proxyHost': '127.0.0.1',
          'proxyPort': 54321,
          'initialUrl': 'http://workstation-a.tunn:3000',
          'tabId': 'tab-browser',
        });
        expect(
          defaultParams.containsKey('allowsBackForwardNavigationGestures'),
          isFalse,
        );

        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              initialUrl: 'http://workstation-a.tunn:7318/?embed=1',
              tabId: 'terminal-chat:node-1',
              hideInputAccessoryView: true,
              allowsBackForwardNavigationGestures: false,
              isIOS: true,
              isAndroid: false,
            ),
          ),
        );

        final disabledUiKitView = tester.widget<UiKitView>(
          find.byType(UiKitView),
        );
        final disabledParams = Map<String, Object?>.from(
          disabledUiKitView.creationParams as Map<Object?, Object?>,
        );
        expect(disabledParams, <String, Object?>{
          'proxyHost': '127.0.0.1',
          'proxyPort': 54321,
          'initialUrl': 'http://workstation-a.tunn:7318/?embed=1',
          'tabId': 'terminal-chat:node-1',
          'hideInputAccessoryView': true,
          'allowsBackForwardNavigationGestures': false,
        });
      },
    );

    testWidgets(
      'AndroidView omits allowsBackForwardNavigationGestures even when disabled',
      (tester) async {
        final controller = NativeBrowserController();
        addTearDown(controller.dispose);
        messenger.setMockMethodCallHandler(
          SystemChannels.platform_views,
          (MethodCall call) async => null,
        );
        addTearDown(
          () => messenger.setMockMethodCallHandler(
            SystemChannels.platform_views,
            null,
          ),
        );

        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              allowsBackForwardNavigationGestures: false,
              isIOS: false,
              isAndroid: true,
            ),
          ),
        );

        final androidView = tester.widget<AndroidView>(
          find.byType(AndroidView),
        );
        final params = Map<String, Object?>.from(
          androidView.creationParams as Map<Object?, Object?>,
        );
        expect(params, <String, Object?>{
          'proxyHost': '127.0.0.1',
          'proxyPort': 54321,
        });
        expect(
          params.containsKey('allowsBackForwardNavigationGestures'),
          isFalse,
        );
      },
    );

    testWidgets(
      'omits pullToRefreshEnabled by default and forwards false on both iOS and Android when disabled',
      (tester) async {
        final controller = NativeBrowserController();
        addTearDown(controller.dispose);
        messenger.setMockMethodCallHandler(
          SystemChannels.platform_views,
          (MethodCall call) async => null,
        );
        addTearDown(
          () => messenger.setMockMethodCallHandler(
            SystemChannels.platform_views,
            null,
          ),
        );

        // Default (true): omitted on both iOS and Android.
        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              isIOS: true,
              isAndroid: false,
            ),
          ),
        );
        expect(
          tester
              .widget<NativeBrowserView>(find.byType(NativeBrowserView))
              .pullToRefreshEnabled,
          isTrue,
        );
        final defaultIosParams = Map<String, Object?>.from(
          tester.widget<UiKitView>(find.byType(UiKitView)).creationParams
              as Map<Object?, Object?>,
        );
        expect(defaultIosParams.containsKey('pullToRefreshEnabled'), isFalse);

        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              isIOS: false,
              isAndroid: true,
            ),
          ),
        );
        final defaultAndroidParams = Map<String, Object?>.from(
          tester.widget<AndroidView>(find.byType(AndroidView)).creationParams
              as Map<Object?, Object?>,
        );
        expect(
          defaultAndroidParams.containsKey('pullToRefreshEnabled'),
          isFalse,
        );

        // Disabled (false): forwarded on both iOS and Android.
        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              pullToRefreshEnabled: false,
              isIOS: true,
              isAndroid: false,
            ),
          ),
        );
        final disabledIosParams = Map<String, Object?>.from(
          tester.widget<UiKitView>(find.byType(UiKitView)).creationParams
              as Map<Object?, Object?>,
        );
        expect(disabledIosParams['pullToRefreshEnabled'], isFalse);

        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              pullToRefreshEnabled: false,
              isIOS: false,
              isAndroid: true,
            ),
          ),
        );
        final disabledAndroidParams = Map<String, Object?>.from(
          tester.widget<AndroidView>(find.byType(AndroidView)).creationParams
              as Map<Object?, Object?>,
        );
        expect(disabledAndroidParams['pullToRefreshEnabled'], isFalse);
      },
    );

    testWidgets(
      'forwards backgroundColor ARGB32 in creationParams on iOS and Android when provided and omits when null',
      (tester) async {
        final controller = NativeBrowserController();
        addTearDown(controller.dispose);
        messenger.setMockMethodCallHandler(
          SystemChannels.platform_views,
          (MethodCall call) async => null,
        );
        addTearDown(
          () => messenger.setMockMethodCallHandler(
            SystemChannels.platform_views,
            null,
          ),
        );

        const canvasColor = Color(0xFF1E1E2E);

        // iOS with backgroundColor omitted -> key absent.
        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              isIOS: true,
              isAndroid: false,
            ),
          ),
        );
        var iosParams = Map<String, Object?>.from(
          tester.widget<UiKitView>(find.byType(UiKitView)).creationParams
              as Map<Object?, Object?>,
        );
        expect(iosParams.containsKey('backgroundColor'), isFalse);

        // iOS with backgroundColor provided -> ARGB32 int forwarded.
        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              backgroundColor: canvasColor,
              isIOS: true,
              isAndroid: false,
            ),
          ),
        );
        iosParams = Map<String, Object?>.from(
          tester.widget<UiKitView>(find.byType(UiKitView)).creationParams
              as Map<Object?, Object?>,
        );
        expect(iosParams['backgroundColor'], canvasColor.toARGB32());

        // Android with backgroundColor provided -> ARGB32 int forwarded.
        await tester.pumpWidget(
          MaterialApp(
            home: NativeBrowserView(
              controller: controller,
              proxyHost: '127.0.0.1',
              proxyPort: 54321,
              backgroundColor: canvasColor,
              isIOS: false,
              isAndroid: true,
            ),
          ),
        );
        final androidParams = Map<String, Object?>.from(
          tester.widget<AndroidView>(find.byType(AndroidView)).creationParams
              as Map<Object?, Object?>,
        );
        expect(androidParams['backgroundColor'], canvasColor.toARGB32());
      },
    );

    test(
      'detachChannel preserves state, ignores mismatched viewId, and queues loadUrl until next attach',
      () async {
        final controller = NativeBrowserController();
        final calls7 = <(String, List<Object?>?)>[];
        final calls8 = <(String, List<Object?>?)>[];
        addTearDown(() {
          controller.dispose();
          clearHostRecorder(7);
          clearHostRecorder(8);
        });

        registerHostRecorder(7, calls7);
        controller.attach(7);
        await emit(7, 'onNavigationState', [
          BridgeBrowserNavigationState(
            url: 'http://workstation-a.tunn:5173/dashboard',
            title: 'Dashboard',
            canGoBack: false,
            canGoForward: false,
            isLoading: false,
            progress: 1.0,
          ),
        ]);
        await emit(7, 'onFavicon', ['data:image/png;base64,AAAA']);

        // Mismatched expectedViewId leaves the channel bound.
        controller.detachChannel(expectedViewId: 99);
        expect(controller.viewId, 7);

        // Matching detachChannel unbinds Pigeon without clearing navigation/favicon.
        controller.detachChannel(expectedViewId: 7);
        expect(controller.viewId, isNull);
        expect(
          controller.navigation.value?.url,
          'http://workstation-a.tunn:5173/dashboard',
        );
        expect(controller.navigation.value?.title, 'Dashboard');
        expect(controller.favicon.value, 'data:image/png;base64,AAAA');

        // Events on the torn-down channel 7 are ignored.
        await emit(7, 'onNavigationState', [
          BridgeBrowserNavigationState(
            url: 'http://workstation-a.tunn:5173/stale',
            title: 'Stale',
            canGoBack: false,
            canGoForward: false,
            isLoading: false,
            progress: 1.0,
          ),
        ]);
        expect(
          controller.navigation.value?.url,
          'http://workstation-a.tunn:5173/dashboard',
        );

        // Clear channel 7 handler to simulate native deinit/dispose.
        clearHostRecorder(7);
        calls7.clear();

        // loadUrl while detached queues the URL instead of calling dead channel 7.
        await controller.loadUrl('http://workstation-a.tunn:5173/settings');
        expect(calls7, isEmpty);
        expect(
          controller.pendingLoadUrl,
          'http://workstation-a.tunn:5173/settings',
        );
        expect(controller.navigation.value, isNull);

        // Re-attaching on replacement viewId 8 flushes the queued loadUrl.
        registerHostRecorder(8, calls8);
        controller.attach(8);
        await pumpEventQueue();
        expect(controller.viewId, 8);
        expect(controller.pendingLoadUrl, isNull);
        expect(calls8.single.$1, 'loadUrl');
        expect(calls8.single.$2, ['http://workstation-a.tunn:5173/settings']);
      },
    );

    test(
      'loadUrl before first attach is not queued so initial mount does not double-load',
      () async {
        final controller = NativeBrowserController();
        final calls7 = <(String, List<Object?>?)>[];
        addTearDown(() {
          controller.dispose();
          clearHostRecorder(7);
        });

        await controller.loadUrl('http://workstation-a.tunn:5173/initial');
        expect(controller.pendingLoadUrl, isNull);

        registerHostRecorder(7, calls7);
        controller.attach(7);
        await pumpEventQueue();
        expect(calls7, isEmpty);
      },
    );
  });

  group('NativeBrowserController disposal guards', () {
    test('dispose is idempotent and sets isDisposed', () {
      final controller = NativeBrowserController();
      expect(controller.isDisposed, isFalse);

      controller.attach(7);
      expect(controller.viewId, 7);

      controller.dispose();
      expect(controller.isDisposed, isTrue);
      expect(controller.viewId, isNull);

      // Second dispose must be a safe no-op.
      expect(controller.dispose, returnsNormally);
      expect(controller.isDisposed, isTrue);
    });

    test(
      'post-dispose attach, loadUrl, clearError, and detach are no-ops and do not register Pigeon handlers',
      () async {
        final controller = NativeBrowserController();
        final calls99 = <(String, List<Object?>?)>[];
        registerHostRecorder(99, calls99);
        addTearDown(() => clearHostRecorder(99));

        controller.attach(7);
        // Confirm a live attached view has a registered FlutterApi handler.
        ByteData? liveReply;
        await messenger.handlePlatformMessage(
          flutterChannel(7, 'onFavicon'),
          TunnBrowserFlutterApi.pigeonChannelCodec.encodeMessage([null]),
          (ByteData? reply) => liveReply = reply,
        );
        expect(liveReply, isNotNull);

        controller.dispose();
        expect(controller.isDisposed, isTrue);
        expect(controller.viewId, isNull);

        // Post-dispose mutations must be safe no-ops.
        controller.attach(99);
        await controller.loadUrl('http://workstation-a.tunn:5173/after');
        controller.clearError();
        controller.detach();
        controller.detachChannel(expectedViewId: 99);

        expect(controller.viewId, isNull);
        expect(controller.pendingLoadUrl, isNull);
        expect(calls99, isEmpty);

        // No TunnBrowserFlutterApi handler was registered for viewId 99.
        for (final (method, args) in <(String, List<Object?>)>[
          (
            'onNavigationState',
            [
              BridgeBrowserNavigationState(
                url: 'http://workstation-a.tunn:5173/late',
                title: 'Late',
                canGoBack: false,
                canGoForward: false,
                isLoading: false,
                progress: 1.0,
              ),
            ],
          ),
          (
            'onLoadError',
            [
              BridgeBrowserLoadError(
                url: 'http://workstation-a.tunn:5173/late',
                code: -1004,
                message: 'Late error',
              ),
            ],
          ),
          ('onOpenNewTab', ['http://workstation-a.tunn:5173/popup']),
          ('onChromeCollapsed', [true]),
          ('onFavicon', ['data:image/png;base64,AAAA']),
        ]) {
          ByteData? reply = ByteData(1);
          await messenger.handlePlatformMessage(
            flutterChannel(99, method),
            TunnBrowserFlutterApi.pigeonChannelCodec.encodeMessage(args),
            (ByteData? response) => reply = response,
          );
          expect(
            reply,
            isNull,
            reason: 'Expected no FlutterApi handler for $method on viewId 99',
          );
        }
      },
    );

    testWidgets(
      'onViewAttached fires after controller attaches on initial create and controller swap',
      (tester) async {
        final controller1 = NativeBrowserController();
        final controller2 = NativeBrowserController();
        addTearDown(controller1.dispose);
        addTearDown(controller2.dispose);

        messenger.setMockMethodCallHandler(SystemChannels.platform_views, (
          MethodCall call,
        ) async {
          if (call.method == 'create') {
            return 0;
          }
          return null;
        });
        addTearDown(
          () => messenger.setMockMethodCallHandler(
            SystemChannels.platform_views,
            null,
          ),
        );

        final attached = <({int viewId, int? controllerViewId})>[];
        await tester.pumpWidget(
          MaterialApp(
            home: SizedBox(
              width: 300,
              height: 400,
              child: NativeBrowserView(
                controller: controller1,
                proxyHost: '127.0.0.1',
                proxyPort: 54321,
                onViewAttached: (viewId) => attached.add((
                  viewId: viewId,
                  controllerViewId: controller1.viewId,
                )),
                isIOS: false,
                isAndroid: true,
              ),
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(attached, hasLength(1));
        expect(attached.single.controllerViewId, attached.single.viewId);
        final viewId = attached.single.viewId;

        await tester.pumpWidget(
          MaterialApp(
            home: SizedBox(
              width: 300,
              height: 400,
              child: NativeBrowserView(
                controller: controller2,
                proxyHost: '127.0.0.1',
                proxyPort: 54321,
                onViewAttached: (id) => attached.add((
                  viewId: id,
                  controllerViewId: controller2.viewId,
                )),
                isIOS: false,
                isAndroid: true,
              ),
            ),
          ),
        );
        await tester.pump();

        expect(attached, hasLength(2));
        expect(attached.last.viewId, viewId);
        expect(attached.last.controllerViewId, viewId);
        expect(controller1.viewId, isNull);
        expect(controller2.viewId, viewId);
      },
    );
  });
}
