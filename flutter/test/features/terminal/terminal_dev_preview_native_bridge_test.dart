import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/terminal_dev_preview_native_bridge.dart';
import 'package:tunn_app/core/platform/browser_bridge.g.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  group('TerminalDevPreviewNativeBridge', () {
    final messenger =
        TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;

    String hostChannel(int viewId, String method) =>
        'dev.flutter.pigeon.tunn_app.TunnBrowserHostApi.$method.$viewId';

    String flutterChannel(int viewId, String method) =>
        'dev.flutter.pigeon.tunn_app.TunnBrowserFlutterApi.$method.$viewId';

    void clearChannels(int viewId) {
      for (final method in const <String>[
        'loadUrl',
        'reload',
        'evaluateJavaScript',
        'takeSnapshot',
      ]) {
        messenger.setMockMessageHandler(hostChannel(viewId, method), null);
      }
    }

    test(
      'delegates navigation, snapshot, selection, picker, and cleans up on dispose',
      () async {
        const viewId = 42;
        addTearDown(() => clearChannels(viewId));

        final calls = <(String, List<Object?>?)>[];
        final png = Uint8List.fromList(<int>[137, 80, 78, 71]);

        for (final method in const <String>[
          'loadUrl',
          'reload',
          'evaluateJavaScript',
          'takeSnapshot',
        ]) {
          messenger.setMockMessageHandler(hostChannel(viewId, method), (
            message,
          ) async {
            final decoded = message == null
                ? null
                : TunnBrowserHostApi.pigeonChannelCodec.decodeMessage(message)
                      as List<Object?>?;
            calls.add((method, decoded));
            if (method == 'takeSnapshot') {
              return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(
                <Object?>[png],
              );
            }
            if (method == 'evaluateJavaScript') {
              final script = decoded?.first as String? ?? '';
              if (script == devPreviewReadSelectionJs) {
                return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(
                  <Object?>[
                    jsonEncode(<String, Object?>{
                      'selectedText': 'Latency',
                      'selector': 'h2.title',
                      'targetKind': 'text',
                    }),
                  ],
                );
              }
              if (script == devPreviewConsumePickedElementJs) {
                return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(
                  <Object?>[
                    jsonEncode(<String, Object?>{
                      'selectedText': '<section> Chart',
                      'selector': 'section.chart',
                      'targetKind': 'element',
                    }),
                  ],
                );
              }
              return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(
                <Object?>['ok'],
              );
            }
            return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(
              <Object?>[null],
            );
          });
        }

        final observedUrls = <String>[];
        final controller = NativeBrowserController();
        controller.attach(viewId);
        addTearDown(controller.dispose);

        final bridge = TerminalDevPreviewNativeBridge(
          initialUrl: 'http://workstation-a.tunn:5173/dashboard',
          onUrlChanged: observedUrls.add,
          controller: controller,
        );

        // Push navigation state via FlutterApi channel and verify deduping.
        Future<void> emitNav(String url) => messenger.handlePlatformMessage(
          flutterChannel(viewId, 'onNavigationState'),
          TunnBrowserFlutterApi.pigeonChannelCodec.encodeMessage(<Object?>[
            BridgeBrowserNavigationState(
              url: url,
              title: 'App',
              canGoBack: false,
              canGoForward: false,
              isLoading: false,
              progress: 1.0,
            ),
          ]),
          (_) {},
        );

        await emitNav('http://workstation-a.tunn:5173/settings');
        await emitNav('http://workstation-a.tunn:5173/settings');
        expect(observedUrls, ['http://workstation-a.tunn:5173/settings']);

        await bridge.loadUrl('http://workstation-a.tunn:5173/logs');
        await bridge.reload();
        expect(await bridge.takeSnapshot(), png);

        final textSel = await bridge.readTextSelection();
        expect(
          textSel,
          const TerminalDevPreviewSelection(
            selectedText: 'Latency',
            selector: 'h2.title',
            targetKind: TerminalDevPreviewCommentTargetKind.text,
          ),
        );

        await bridge.setElementPickerEnabled(true);
        final picked = await bridge.consumePickedElement();
        expect(
          picked,
          const TerminalDevPreviewSelection(
            selectedText: '<section> Chart',
            selector: 'section.chart',
            targetKind: TerminalDevPreviewCommentTargetKind.element,
          ),
        );
        await bridge.setElementPickerEnabled(false);

        expect(calls.map((c) => c.$1), [
          'loadUrl',
          'reload',
          'takeSnapshot',
          'evaluateJavaScript',
          'evaluateJavaScript',
          'evaluateJavaScript',
          'evaluateJavaScript',
        ]);

        await bridge.dispose();
        // Subsequent navigation events must not fire onUrlChanged after dispose.
        await emitNav('http://workstation-a.tunn:5173/after-dispose');
        expect(observedUrls, ['http://workstation-a.tunn:5173/settings']);
      },
    );

    testWidgets(
      '_bootstrapProxy failure exits loading spinner into error state and endpointListenable change triggers updateProxy',
      (tester) async {
        const viewId = 43;
        addTearDown(() {
          messenger.setMockMessageHandler(
            hostChannel(viewId, 'updateProxy'),
            null,
          );
        });

        final updatedProxies = <BridgeBrowserProxyConfig>[];
        messenger.setMockMessageHandler(hostChannel(viewId, 'updateProxy'), (
          message,
        ) async {
          final decoded =
              TunnBrowserHostApi.pigeonChannelCodec.decodeMessage(message)
                  as List<Object?>?;
          if (decoded != null && decoded.isNotEmpty) {
            updatedProxies.add(decoded.first! as BridgeBrowserProxyConfig);
          }
          return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(<Object?>[
            null,
          ]);
        });

        final bootstrapCompleter = Completer<TunnSocksEndpoint>();
        final endpointNotifier = ValueNotifier<TunnSocksEndpoint?>(null);
        addTearDown(endpointNotifier.dispose);

        final controller = NativeBrowserController();
        controller.attach(viewId);
        addTearDown(controller.dispose);

        final bridge = TerminalDevPreviewNativeBridge(
          initialUrl: 'http://workstation-a.tunn:5173/dashboard',
          onUrlChanged: null,
          ensureProxy: () => bootstrapCompleter.future,
          endpointListenable: endpointNotifier,
          controller: controller,
        );
        addTearDown(bridge.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(body: Builder(builder: bridge.buildView)),
          ),
        );

        // Initially shows loading spinner while ensureProxy is pending.
        expect(find.byType(CircularProgressIndicator), findsOneWidget);

        // Failing ensureProxy must notify and exit spinner into error state.
        bootstrapCompleter.completeError(StateError('proxy failed'));
        await tester.pumpAndSettle();

        expect(find.byType(CircularProgressIndicator), findsNothing);
        expect(
          find.byKey(TerminalDevPreviewNativeBridge.proxyErrorKey),
          findsOneWidget,
        );

        // When endpointListenable updates (e.g. foreground resume re-bind),
        // bridge updates proxy on controller and exits error state.
        endpointNotifier.value = const TunnSocksEndpoint(
          addr: '127.0.0.1:49200',
          user: 'tunn',
          password: 'secret',
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(TerminalDevPreviewNativeBridge.proxyErrorKey),
          findsNothing,
        );
        expect(updatedProxies.length, 1);
        expect(updatedProxies.single.host, '127.0.0.1');
        expect(updatedProxies.single.port, 49200);
        expect(updatedProxies.single.user, 'tunn');
        expect(updatedProxies.single.password, 'secret');
      },
    );

    testWidgets(
      'NativeBrowserView carries tabId in creationParams when provided and omits it when null',
      (tester) async {
        final controllerA = NativeBrowserController();
        final controllerB = NativeBrowserController();
        addTearDown(controllerA.dispose);
        addTearDown(controllerB.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Column(
              children: [
                Expanded(
                  child: NativeBrowserView(
                    controller: controllerA,
                    proxyHost: '127.0.0.1',
                    proxyPort: 43210,
                    proxyUser: 'u',
                    proxyPass: 'p',
                    initialUrl: 'http://box.tunn:5173/',
                    tabId: 'ephemeral-7',
                    isIOS: true,
                    isAndroid: false,
                  ),
                ),
                Expanded(
                  child: NativeBrowserView(
                    controller: controllerB,
                    proxyHost: '127.0.0.1',
                    proxyPort: 43210,
                    proxyUser: 'u',
                    proxyPass: 'p',
                    initialUrl: 'http://box.tunn:3000/',
                    isIOS: true,
                    isAndroid: false,
                  ),
                ),
              ],
            ),
          ),
        );

        final views = tester
            .widgetList<UiKitView>(find.byType(UiKitView))
            .toList();
        expect(views, hasLength(2));
        final paramsWithTabId = views[0].creationParams as Map<String, Object?>;
        final paramsWithoutTabId =
            views[1].creationParams as Map<String, Object?>;
        expect(paramsWithTabId['tabId'], 'ephemeral-7');
        expect(paramsWithoutTabId.containsKey('tabId'), isFalse);
      },
    );

    test(
      'TerminalDevPreviewNativeBridge dispose parks without disposing owned controller; close disposes it',
      () async {
        final bridge = TerminalDevPreviewNativeBridge(
          initialUrl: 'http://box.tunn:5173/',
          onUrlChanged: null,
        );
        final controller = bridge.controller;

        // dispose() parks: owned controller must remain usable (not disposed).
        await bridge.dispose();
        expect(controller.clearError, returnsNormally);

        // close() destroys: owned controller is disposed.
        await bridge.close();
        expect(
          () => controller.navigation.addListener(() {}),
          throwsFlutterError,
        );
      },
    );
  });
}
