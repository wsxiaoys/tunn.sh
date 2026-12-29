import 'dart:convert';
import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/browser_view_pool.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/core/platform/browser_bridge.g.dart';
import 'package:tunn_app/core/presentation/image_markup/image_markup_page.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/presentation/browser_comment_js.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';

import '../../support/pump_helpers.dart';
import 'browser_widget_test_support.dart';

Future<Uint8List> _createValidTestPng() async {
  final recorder = ui.PictureRecorder();
  final canvas = Canvas(recorder);
  canvas.drawRect(
    const Rect.fromLTWH(0, 0, 16, 16),
    Paint()..color = const Color(0xFF336699),
  );
  final picture = recorder.endRecording();
  final image = await picture.toImage(16, 16);
  final byteData = await image.toByteData(format: ui.ImageByteFormat.png);
  image.dispose();
  picture.dispose();
  return byteData!.buffer.asUint8List();
}

void main() {
  group('parseBrowserSelectionJson & JS helpers', () {
    test('parses plain and double-encoded JSON selection payloads', () {
      final raw = jsonEncode({
        'selectedText': 'ACTIVE TUNNELS',
        'selector': '.kpi-card .label',
        'targetKind': 'text',
      });
      expect(
        parseBrowserSelectionJson(
          raw,
          defaultKind: TerminalInlineCommentKind.element,
        ),
        const BrowserPageSelection(
          selectedText: 'ACTIVE TUNNELS',
          selector: '.kpi-card .label',
          kind: TerminalInlineCommentKind.text,
        ),
      );

      final doubleEncoded = jsonEncode(
        jsonEncode({
          'selectedText': '<button> Submit',
          'selector': 'button#save',
          'targetKind': 'element',
        }),
      );
      expect(
        parseBrowserSelectionJson(
          doubleEncoded,
          defaultKind: TerminalInlineCommentKind.text,
        ),
        const BrowserPageSelection(
          selectedText: '<button> Submit',
          selector: 'button#save',
          kind: TerminalInlineCommentKind.element,
        ),
      );
    });

    test('returns null on empty/null/invalid payloads and defaults selector', () {
      for (final raw in [null, 'null', 'not json']) {
        expect(
          parseBrowserSelectionJson(
            raw,
            defaultKind: TerminalInlineCommentKind.text,
          ),
          isNull,
        );
      }
      final defaulted = parseBrowserSelectionJson(
        jsonEncode({'selectedText': 'Hello', 'selector': '   '}),
        defaultKind: TerminalInlineCommentKind.element,
      );
      expect(defaulted?.selector, 'document');
      expect(defaulted?.kind, TerminalInlineCommentKind.element);
    });
  });

  group('formatWebPageCommentsPrompt', () {
    test('formats text, element, screenshot with uploaded image path, and summary', () {
      final prompt = formatWebPageCommentsPrompt(
        url: 'http://workstation-a.tunn:5173/dashboard',
        comments: const <TerminalInlineComment>[
          TerminalInlineComment(
            id: 'c-1',
            kind: TerminalInlineCommentKind.text,
            targetLabel: 'ACTIVE TUNNELS',
            anchor: '.kpi .label',
            comment: 'Shorten to TUNNELS',
          ),
          TerminalInlineComment(
            id: 'c-2',
            kind: TerminalInlineCommentKind.element,
            targetLabel: '<button> Retry',
            anchor: 'button#retry',
            comment: 'Increase tap target',
          ),
          TerminalInlineComment(
            id: 'c-3',
            kind: TerminalInlineCommentKind.screenshot,
            targetLabel: 'Annotated screenshot',
            anchor: '/dashboard',
            comment: 'Circled header overlap',
          ),
        ],
        uploadedScreenshotPaths: const <String, String>{
          'c-3': '/tmp/tunn-uploads/screenshot-20261226-120000.png',
        },
        summary: 'Fix mobile density first.',
      );

      expect(
        prompt,
        'Inline UI comments on http://workstation-a.tunn:5173/dashboard:\n'
        '1. [Text] "ACTIVE TUNNELS" (.kpi .label): Shorten to TUNNELS\n'
        '2. [Element] <button> Retry (button#retry): Increase tap target\n'
        '3. [Screenshot] Annotated screenshot (/dashboard): Circled header overlap\n'
        '  Image: /tmp/tunn-uploads/screenshot-20261226-120000.png\n\n'
        'Fix mobile density first.',
      );
    });
  });

  group('BrowserPageActionsSheet Comment mode row', () {
    testWidgets('hidden when showCommentMode is false, and pops toggleCommentMode when true', (
      tester,
    ) async {
      await tester.pumpWidget(
        MaterialApp(
          theme: testBrowserTheme(),
          home: const Scaffold(
            body: BrowserPageActionsSheet(
              canCopyUrl: true,
              canUsePage: true,
              pageZoom: 1.0,
              canZoomIn: true,
              canZoomOut: true,
              standalone: false,
              pageTitle: 'Dashboard',
              pageUrl: 'http://workstation-a.tunn:5173',
            ),
          ),
        ),
      );
      expect(find.byKey(const ValueKey('page-action-comment-mode')), findsNothing);

      BrowserPageAction? result;
      await tester.pumpWidget(
        MaterialApp(
          theme: testBrowserTheme(),
          home: Scaffold(
            body: Builder(
              builder: (context) => TextButton(
                onPressed: () async {
                  result = await showModalBottomSheet<BrowserPageAction>(
                    context: context,
                    isScrollControlled: true,
                    builder: (_) => const BrowserPageActionsSheet(
                      canCopyUrl: true,
                      canUsePage: true,
                      pageZoom: 1.0,
                      canZoomIn: true,
                      canZoomOut: true,
                      standalone: false,
                      pageTitle: 'Dashboard',
                      pageUrl: 'http://workstation-a.tunn:5173',
                      showCommentMode: true,
                      commentModeEnabled: true,
                      commentCount: 2,
                    ),
                  );
                },
                child: const Text('Open sheet'),
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.text('Open sheet'));
      await tester.pumpAndSettle();

      final row = find.byKey(const ValueKey('page-action-comment-mode'));
      expect(row, findsOneWidget);
      expect(find.text('Comment mode'), findsOneWidget);
      expect(find.text('2 queued comments'), findsOneWidget);
      expect(
        tester
            .widget<Switch>(
              find.byKey(const ValueKey('page-action-comment-mode-switch')),
            )
            .value,
        isTrue,
      );

      await tester.tap(row);
      await tester.pumpAndSettle();
      expect(result, BrowserPageAction.toggleCommentMode);
    });
  });

  group('BrowserPage Comment View & view pool', () {
    testWidgets(
      'toggling Comment mode via More sheet hides/restores floating bar while preserving queued comments (normal and fullscreen)',
      (tester) async {
        final drivers = FakeBrowserDriverFactory();
        addTearDown(drivers.disposeAll);
        final workspace = await pumpBrowserPage(
          tester,
          drivers: drivers,
          url: 'http://workstation-a.tunn:5173/dashboard',
          commentModeEnabled: true,
          enableCommentMode: true,
          onFloatToTerminal: () {},
          onSendComments: (_, _, {summary}) => true,
        );
        final tab = workspace.activeTab!;
        drivers.drivers.single.navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/dashboard',
          title: 'Dev App',
        );
        await tester.pump();

        expect(find.byKey(BrowserPage.addCommentButtonKey), findsOneWidget);
        expect(find.byKey(BrowserPage.elementPickerButtonKey), findsOneWidget);
        expect(
          find.byKey(BrowserPage.screenshotCommentButtonKey),
          findsOneWidget,
        );

        drivers.drivers.single.onEvaluateJavaScript = (script) {
          if (script == browserReadSelectionJs) {
            return jsonEncode({
              'selectedText': 'ACTIVE TUNNELS',
              'selector': '.kpi-card .label',
              'targetKind': 'text',
            });
          }
          return 'ok';
        };
        await tester.tap(find.byKey(BrowserPage.addCommentButtonKey));
        await tester.pump();
        expect(find.byKey(BrowserPage.inlineCommentPopoverKey), findsOneWidget);
        expect(find.textContaining('ACTIVE TUNNELS'), findsOneWidget);

        await tester.enterText(
          find.byKey(BrowserPage.inlineCommentInputKey),
          'Tighten label',
        );
        await tester.tap(find.byKey(BrowserPage.inlineCommentSubmitKey));
        await tester.pump();
        expect(tab.commentCount, 1);
        expect(find.byKey(BrowserPage.commentsTrayTriggerKey), findsOneWidget);

        await tester.tap(find.byKey(BrowserPage.elementPickerButtonKey));
        await tester.pump();
        expect(find.byKey(BrowserPage.elementPickerHintKey), findsOneWidget);

        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('page-action-comment-mode')));
        await tester.pumpAndSettle();

        expect(tab.commentModeEnabled, isFalse);
        expect(tab.commentCount, 1);
        expect(find.byKey(BrowserPage.addCommentButtonKey), findsNothing);
        expect(find.byKey(BrowserPage.elementPickerHintKey), findsNothing);
        expect(
          drivers.drivers.single.evaluatedScripts,
          contains(browserDisableElementPickerJs),
        );

        // Enter fullscreen (standalone) mode and toggle Comment mode back ON.
        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('page-action-standalone')));
        await tester.pumpAndSettle();
        expect(workspace.tabState.activeStandalone, isTrue);

        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('page-action-comment-mode')));
        await tester.pumpAndSettle();

        expect(tab.commentModeEnabled, isTrue);
        expect(find.byKey(BrowserPage.commentsTrayTriggerKey), findsOneWidget);
      },
    );

    testWidgets(
      'element picker polls consumePickedElement, opens element draft, and disables cleanly on tab switch',
      (tester) async {
        final drivers = FakeBrowserDriverFactory();
        addTearDown(drivers.disposeAll);
        final workspace = await pumpBrowserPage(
          tester,
          drivers: drivers,
          url: 'http://workstation-a.tunn:5173/page1',
          commentModeEnabled: true,
          enableCommentMode: true,
          onSendComments: (_, _, {summary}) => true,
        );
        final tab1 = workspace.activeTab!;
        final tab2 = workspace.newTab(
          url: 'http://workstation-a.tunn:5173/page2',
          activate: false,
        );
        drivers.drivers[0].navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/page1',
          title: 'Page 1',
        );
        drivers.drivers[1].navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/page2',
          title: 'Page 2',
        );
        await tester.pump();

        String? queuedPick;
        drivers.drivers[0].onEvaluateJavaScript = (script) {
          if (script == browserConsumePickedElementJs) {
            final res = queuedPick;
            queuedPick = null;
            return res;
          }
          return 'ok';
        };

        await tester.tap(find.byKey(BrowserPage.elementPickerButtonKey));
        await tester.pump();
        expect(find.byKey(BrowserPage.elementPickerHintKey), findsOneWidget);
        expect(
          drivers.drivers[0].evaluatedScripts,
          contains(browserEnableElementPickerJs),
        );

        queuedPick = jsonEncode({
          'selectedText': '<button> Deploy',
          'selector': 'button#deploy',
          'targetKind': 'element',
        });
        await tester.pump(const Duration(milliseconds: 220));
        await tester.pump();

        expect(find.byKey(BrowserPage.inlineCommentPopoverKey), findsOneWidget);
        expect(find.text('<button> Deploy'), findsOneWidget);
        await tester.enterText(
          find.byKey(BrowserPage.inlineCommentInputKey),
          'Add confirmation dialog',
        );
        await tester.tap(find.byKey(BrowserPage.inlineCommentSubmitKey));
        await tester.pump();
        expect(tab1.comments.single.kind, TerminalInlineCommentKind.element);
        expect(tab1.comments.single.anchor, 'button#deploy');

        await tester.tap(find.byKey(BrowserPage.elementPickerButtonKey));
        await tester.pump();
        drivers.drivers[0].evaluatedScripts.clear();

        workspace.switchTab(tab2.id);
        await tester.pump();
        expect(
          drivers.drivers[0].evaluatedScripts,
          contains(browserDisableElementPickerJs),
        );
        expect(find.byKey(BrowserPage.elementPickerHintKey), findsNothing);
        expect(find.byKey(BrowserPage.addCommentButtonKey), findsNothing);

        workspace.switchTab(tab1.id);
        await tester.pump();
        expect(find.byKey(BrowserPage.commentsTrayTriggerKey), findsOneWidget);
      },
    );

    testWidgets(
      'screenshot markup appends screenshot comment, review tray sends summary, and closing tab mid-markup is safe',
      (tester) async {
        final drivers = FakeBrowserDriverFactory();
        addTearDown(drivers.disposeAll);
        final testPng = await tester.runAsync(_createValidTestPng);

        List<TerminalInlineComment>? sentComments;
        String? sentSummary;

        final workspace = await pumpBrowserPage(
          tester,
          drivers: drivers,
          url: 'http://workstation-a.tunn:5173/metrics',
          commentModeEnabled: true,
          enableCommentMode: true,
          onSendComments: (_, comments, {summary}) {
            sentComments = comments;
            sentSummary = summary;
            return true;
          },
        );
        final tab1 = workspace.activeTab!;
        final tab2 = workspace.newTab(
          url: 'http://workstation-a.tunn:5173/logs',
          commentModeEnabled: true,
          activate: false,
        );
        drivers.drivers[0].snapshotResult = testPng;
        drivers.drivers[0].navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/metrics',
          title: 'Metrics',
        );
        drivers.drivers[1].navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/logs',
          title: 'Logs',
        );
        await tester.pump();

        // 1. Markup -> add screenshot comment -> send with summary via tray.
        await tester.tap(find.byKey(BrowserPage.screenshotCommentButtonKey));
        await pumpUntilCondition(
          tester,
          () =>
              find.byType(TerminalImageMarkupPage).evaluate().isNotEmpty &&
              find.byType(CircularProgressIndicator).evaluate().isEmpty &&
              find.text('Add to comments').evaluate().isNotEmpty,
          pumpDuration: const Duration(milliseconds: 50),
          settle: true,
          reason: 'screenshot markup page should finish decoding snapshot',
        );
        expect(drivers.drivers[0].snapshotRequests, 1);

        await tester.tap(find.text('Add to comments'));
        await pumpUntilCondition(
          tester,
          () => tab1.commentCount == 1,
          pumpDuration: const Duration(milliseconds: 50),
          settle: true,
          reason: 'confirming screenshot markup should add a comment',
        );
        expect(tab1.comments.single.kind, TerminalInlineCommentKind.screenshot);
        expect(tab1.comments.single.screenshotBytes, isNotEmpty);

        await tester.tap(find.byKey(BrowserPage.commentsTrayTriggerKey));
        await tester.pumpAndSettle();
        expect(find.byKey(BrowserPage.commentsTrayKey), findsOneWidget);

        await tester.enterText(
          find.byKey(BrowserPage.commentsSummaryFieldKey),
          'Prioritize header polish',
        );
        await tester.pump();
        await tester.tap(find.byKey(BrowserPage.sendCommentsButtonKey));
        await tester.pumpAndSettle();

        expect(sentComments, hasLength(1));
        expect(sentComments!.single.kind, TerminalInlineCommentKind.screenshot);
        expect(sentSummary, 'Prioritize header polish');
        expect(tab1.commentCount, 0);

        // 2. Close tab1 while markup sheet is open -> confirming markup does not mutate disposed tab.
        await tester.tap(find.byKey(BrowserPage.screenshotCommentButtonKey));
        await pumpUntilCondition(
          tester,
          () =>
              find.byType(TerminalImageMarkupPage).evaluate().isNotEmpty &&
              find.byType(CircularProgressIndicator).evaluate().isEmpty &&
              find.text('Add to comments').evaluate().isNotEmpty,
          pumpDuration: const Duration(milliseconds: 50),
          settle: true,
          reason: 'screenshot markup page should open second time',
        );

        await workspace.closeTab(tab1.id);
        await tester.pump();

        await tester.tap(find.text('Add to comments'));
        await pumpUntilCondition(
          tester,
          () => find.byType(TerminalImageMarkupPage).evaluate().isEmpty,
          pumpDuration: const Duration(milliseconds: 50),
          settle: true,
          reason: 'markup page should dismiss after confirmation',
        );
        expect(tab2.commentCount, 0);
        expect(workspace.tabById(tab1.id), isNull);
      },
    );

    testWidgets(
      'BrowserPage wires BrowserViewPool markVisible, markHidden, and takeViewDead reload on restore',
      (tester) async {
        final released = <String>[];
        final pool = BrowserViewPool(
          releaseView: (id) async => released.add(id),
        );
        final drivers = FakeBrowserDriverFactory();
        addTearDown(drivers.disposeAll);

        final workspace = await pumpBrowserPage(
          tester,
          drivers: drivers,
          browserViews: pool,
          url: 'http://workstation-a.tunn:5173/',
        );
        final tab = workspace.activeTab!;
        drivers.drivers.single.navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/',
          title: 'App',
        );
        final initialLoads = drivers.drivers.single.loads.length;
        expect(pool.isVisible(tab.id), isTrue);

        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pump();
        expect(pool.isHidden(tab.id), isTrue);

        pool.markViewDead(tab.id);
        expect(pool.isDead(tab.id), isTrue);

        await tester.pumpWidget(wrapBrowserPage(workspace));
        await tester.pump();

        expect(pool.isDead(tab.id), isFalse);
        expect(pool.isVisible(tab.id), isTrue);
        expect(drivers.drivers.single.loads.length, greaterThan(initialLoads));

        await workspace.closeTab(tab.id);
        expect(released, [tab.id]);
      },
    );

    testWidgets(
      'BrowserPage detaches NativeBrowserController on unmount and does not clobber native recreateFromDead on restore',
      (tester) async {
        final messenger =
            TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;
        String hostChannel(int viewId, String method) =>
            'dev.flutter.pigeon.tunn_app.TunnBrowserHostApi.$method.$viewId';
        String flutterChannel(int viewId, String method) =>
            'dev.flutter.pigeon.tunn_app.TunnBrowserFlutterApi.$method.$viewId';

        final loadUrls1 = <String>[];
        final loadUrls2 = <String>[];
        void registerLoadRecorder(int viewId, List<String> sink) {
          messenger.setMockMessageHandler(hostChannel(viewId, 'loadUrl'), (
            message,
          ) async {
            final decoded =
                TunnBrowserHostApi.pigeonChannelCodec.decodeMessage(message)
                    as List<Object?>?;
            if (decoded != null && decoded.isNotEmpty) {
              sink.add(decoded.first! as String);
            }
            return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(
              <Object?>[null],
            );
          });
        }

        addTearDown(() {
          messenger.setMockMessageHandler(hostChannel(1, 'loadUrl'), null);
          messenger.setMockMessageHandler(hostChannel(2, 'loadUrl'), null);
        });

        final pool = BrowserViewPool(releaseView: (_) async {});
        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: NativeBrowserController.new,
          browserViews: pool,
        );
        await workspace.ensureProxy();
        addTearDown(workspace.dispose);

        final tab = workspace.newTab(
          url: 'http://workstation-a.tunn:5173/dashboard',
        );
        final native = tab.nativeController!;

        await tester.pumpWidget(wrapBrowserPage(workspace));
        await tester.pump();

        registerLoadRecorder(1, loadUrls1);
        native.attach(1);
        await messenger.handlePlatformMessage(
          flutterChannel(1, 'onNavigationState'),
          TunnBrowserFlutterApi.pigeonChannelCodec.encodeMessage(<Object?>[
            BridgeBrowserNavigationState(
              url: 'http://workstation-a.tunn:5173/dashboard',
              title: 'Dashboard',
              canGoBack: false,
              canGoForward: false,
              isLoading: false,
              progress: 1.0,
            ),
          ]),
          (_) {},
        );
        await tester.pump();
        expect(native.viewId, 1);
        expect(tab.title, 'Dashboard');

        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pump();
        expect(native.viewId, isNull);
        expect(pool.isHidden(tab.id), isTrue);
        expect(tab.url, 'http://workstation-a.tunn:5173/dashboard');
        expect(tab.title, 'Dashboard');

        messenger.setMockMessageHandler(hostChannel(1, 'loadUrl'), null);
        pool.markViewDead(tab.id);

        await tester.pumpWidget(wrapBrowserPage(workspace));
        await tester.pump();

        registerLoadRecorder(2, loadUrls2);
        native.attach(2);
        await tester.pump();

        expect(pool.isDead(tab.id), isFalse);
        expect(pool.isVisible(tab.id), isTrue);
        expect(loadUrls1, isEmpty);
        expect(loadUrls2, isEmpty);
      },
    );

    testWidgets(
      'swapping BrowserPage workspace while inline comment draft is open dismisses draft without mid-build error and disposes owned workspace',
      (tester) async {
        final drivers = FakeBrowserDriverFactory();
        addTearDown(drivers.disposeAll);

        final oldWorkspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: drivers.call,
        );
        addTearDown(oldWorkspace.dispose);
        await oldWorkspace.ensureProxy();
        oldWorkspace.newTab(
          url: 'http://workstation-a.tunn:5173/page-a',
          commentModeEnabled: true,
        );

        final newWorkspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: drivers.call,
        );
        addTearDown(newWorkspace.dispose);
        await newWorkspace.ensureProxy();
        newWorkspace.newTab(
          url: 'http://workstation-a.tunn:5173/page-b',
          commentModeEnabled: true,
        );

        Widget buildApp(BrowserWorkspaceController ws) => MaterialApp(
          theme: testBrowserTheme(),
          home: BrowserPage(
            workspace: ws,
            palette: AppPalette.catppuccin,
            enableCommentMode: true,
            disposeWorkspace: true,
            onSendComments: (_, _, {summary}) => true,
          ),
        );

        await tester.pumpWidget(buildApp(oldWorkspace));
        drivers.drivers.first.navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/page-a',
          title: 'Page A',
        );
        await tester.pump();

        await tester.tap(find.byKey(BrowserPage.addCommentButtonKey));
        await tester.pump();
        expect(find.byKey(BrowserPage.inlineCommentPopoverKey), findsOneWidget);

        await tester.pumpWidget(buildApp(newWorkspace));
        expect(tester.takeException(), isNull);
        await tester.pump();
        expect(tester.takeException(), isNull);
        expect(find.byKey(BrowserPage.inlineCommentPopoverKey), findsNothing);
        expect(oldWorkspace.isDisposed, isTrue);
        expect(newWorkspace.isDisposed, isFalse);
      },
    );

    testWidgets(
      'swapping BrowserPage workspace while comment review tray is open dismisses tray without mid-build error and disposes owned workspace',
      (tester) async {
        final drivers = FakeBrowserDriverFactory();
        addTearDown(drivers.disposeAll);

        final oldWorkspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: drivers.call,
        );
        addTearDown(oldWorkspace.dispose);
        await oldWorkspace.ensureProxy();
        oldWorkspace.newTab(
          url: 'http://workstation-a.tunn:5173/page-a',
          commentModeEnabled: true,
        );

        final newWorkspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: drivers.call,
        );
        addTearDown(newWorkspace.dispose);
        await newWorkspace.ensureProxy();
        newWorkspace.newTab(
          url: 'http://workstation-a.tunn:5173/page-b',
          commentModeEnabled: true,
        );

        Widget buildApp(BrowserWorkspaceController ws) => MaterialApp(
          theme: testBrowserTheme(),
          home: BrowserPage(
            workspace: ws,
            palette: AppPalette.catppuccin,
            enableCommentMode: true,
            disposeWorkspace: true,
            onSendComments: (_, _, {summary}) => true,
          ),
        );

        await tester.pumpWidget(buildApp(oldWorkspace));
        drivers.drivers.first.navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/page-a',
          title: 'Page A',
        );
        await tester.pump();

        await tester.tap(find.byKey(BrowserPage.addCommentButtonKey));
        await tester.pump();
        await tester.enterText(
          find.byKey(BrowserPage.inlineCommentInputKey),
          'Fix header contrast',
        );
        await tester.tap(find.byKey(BrowserPage.inlineCommentSubmitKey));
        await tester.pump();

        await tester.tap(find.byKey(BrowserPage.commentsTrayTriggerKey));
        await tester.pump();
        expect(find.byKey(BrowserPage.commentsTrayKey), findsOneWidget);

        await tester.pumpWidget(buildApp(newWorkspace));
        expect(tester.takeException(), isNull);
        await tester.pump();
        expect(tester.takeException(), isNull);
        expect(find.byKey(BrowserPage.commentsTrayKey), findsNothing);
        expect(oldWorkspace.isDisposed, isTrue);
        expect(newWorkspace.isDisposed, isFalse);
      },
    );
  });
}
