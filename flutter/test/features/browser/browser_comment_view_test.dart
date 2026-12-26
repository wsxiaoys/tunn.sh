import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/browser_view_pool.dart';
import 'package:tunn_app/core/platform/browser_bridge.g.dart';
import 'package:tunn_app/core/presentation/image_markup/image_markup_page.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/presentation/browser_comment_js.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';

import '../../support/pump_helpers.dart';
import '../../support/room_doubles.dart';
import 'browser_test_support.dart';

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
  const palette = AppPalette.catppuccin;

  group('parseBrowserSelectionJson & JS helpers', () {
    test('parses plain and double-encoded JSON selection payloads', () {
      final raw = jsonEncode({
        'selectedText': 'ACTIVE TUNNELS',
        'selector': '.kpi-card .label',
        'targetKind': 'text',
      });
      final parsed = parseBrowserSelectionJson(
        raw,
        defaultKind: TerminalInlineCommentKind.element,
      );
      expect(
        parsed,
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
      final parsedElement = parseBrowserSelectionJson(
        doubleEncoded,
        defaultKind: TerminalInlineCommentKind.text,
      );
      expect(
        parsedElement,
        const BrowserPageSelection(
          selectedText: '<button> Submit',
          selector: 'button#save',
          kind: TerminalInlineCommentKind.element,
        ),
      );
    });

    test('returns null on empty/null/invalid payloads and defaults selector', () {
      expect(
        parseBrowserSelectionJson(
          null,
          defaultKind: TerminalInlineCommentKind.text,
        ),
        isNull,
      );
      expect(
        parseBrowserSelectionJson(
          'null',
          defaultKind: TerminalInlineCommentKind.text,
        ),
        isNull,
      );
      expect(
        parseBrowserSelectionJson(
          'not json',
          defaultKind: TerminalInlineCommentKind.text,
        ),
        isNull,
      );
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
    testWidgets('hidden when showCommentMode is false', (tester) async {
      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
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
              showCommentMode: false,
            ),
          ),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.byKey(const ValueKey('page-action-comment-mode')), findsNothing);
    });

    testWidgets('shown when showCommentMode is true and pops toggleCommentMode', (
      tester,
    ) async {
      BrowserPageAction? result;
      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
          home: Scaffold(
            body: Builder(
              builder: (context) => TextButton(
                onPressed: () async {
                  result = await showModalBottomSheet<BrowserPageAction>(
                    context: context,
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
      final sw = tester.widget<Switch>(
        find.byKey(const ValueKey('page-action-comment-mode-switch')),
      );
      expect(sw.value, isTrue);

      await tester.tap(row);
      await tester.pumpAndSettle();
      expect(result, BrowserPageAction.toggleCommentMode);
    });
  });

  group('BrowserPage Comment View & view pool', () {
    Future<
      ({
        RoomController room,
        BrowserWorkspaceController workspace,
        FakeBrowserDriverFactory drivers,
      })
    >
    buildHarness({BrowserViewPool? pool}) async {
      final room = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'dev-room',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                platform: 'linux',
                status: NodeStatus.online,
              ),
            ],
          ),
        ),
      );
      await room.init();
      final drivers = FakeBrowserDriverFactory();
      final workspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        createDriver: drivers.call,
        browserViews: pool,
      );
      await workspace.ensureProxy();
      return (room: room, workspace: workspace, drivers: drivers);
    }

    testWidgets(
      'toggling Comment mode via More sheet hides/restores floating bar while preserving queued comments (normal and fullscreen)',
      (tester) async {
        final h = await buildHarness();
        addTearDown(() {
          h.workspace.dispose();
          h.room.dispose();
        });

        final tab = h.workspace.newTab(
          url: 'http://workstation-a.tunn:5173/dashboard',
          commentModeEnabled: true,
        );
        h.drivers.drivers.single.navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/dashboard',
          title: 'Dev App',
        );

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
            home: BrowserPage(
              workspace: h.workspace,
              roomController: h.room,
              palette: palette,
              enableCommentMode: true,
              onFloatToTerminal: () {},
              onSendComments: (_, _, {summary}) => true,
            ),
          ),
        );
        await tester.pumpAndSettle();

        // Floating comment bar is visible when commentModeEnabled is true.
        expect(find.byKey(BrowserPage.addCommentButtonKey), findsOneWidget);
        expect(find.byKey(BrowserPage.elementPickerButtonKey), findsOneWidget);
        expect(
          find.byKey(BrowserPage.screenshotCommentButtonKey),
          findsOneWidget,
        );

        // Add a queued comment via JS text selection.
        h.drivers.drivers.single.onEvaluateJavaScript = (script) {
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
        await tester.pumpAndSettle();
        expect(find.byKey(BrowserPage.inlineCommentPopoverKey), findsOneWidget);
        expect(find.textContaining('ACTIVE TUNNELS'), findsOneWidget);

        await tester.enterText(
          find.byKey(BrowserPage.inlineCommentInputKey),
          'Tighten label',
        );
        await tester.tap(find.byKey(BrowserPage.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        expect(tab.commentCount, 1);
        expect(find.byKey(BrowserPage.commentsTrayTriggerKey), findsOneWidget);

        // Activate element picker, then toggle Comment mode OFF via ••• sheet.
        await tester.tap(find.byKey(BrowserPage.elementPickerButtonKey));
        await tester.pumpAndSettle();
        expect(find.byKey(BrowserPage.elementPickerHintKey), findsOneWidget);

        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('page-action-comment-mode')));
        await tester.pumpAndSettle();

        // Bar and element picker are hidden, JS picker disabled, comments preserved.
        expect(tab.commentModeEnabled, isFalse);
        expect(tab.commentCount, 1);
        expect(find.byKey(BrowserPage.addCommentButtonKey), findsNothing);
        expect(find.byKey(BrowserPage.elementPickerHintKey), findsNothing);
        expect(
          h.drivers.drivers.single.evaluatedScripts,
          contains(browserDisableElementPickerJs),
        );

        // Enter fullscreen (standalone) mode and toggle Comment mode back ON.
        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('page-action-standalone')));
        await tester.pumpAndSettle();
        expect(h.workspace.tabState.activeStandalone, isTrue);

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
        final h = await buildHarness();
        addTearDown(() {
          h.workspace.dispose();
          h.room.dispose();
        });

        final tab1 = h.workspace.newTab(
          url: 'http://workstation-a.tunn:5173/page1',
          commentModeEnabled: true,
        );
        h.drivers.drivers[0].navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/page1',
          title: 'Page 1',
        );
        final tab2 = h.workspace.newTab(
          url: 'http://workstation-a.tunn:5173/page2',
          commentModeEnabled: false,
          activate: false,
        );
        h.drivers.drivers[1].navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/page2',
          title: 'Page 2',
        );

        String? queuedPick;
        h.drivers.drivers[0].onEvaluateJavaScript = (script) {
          if (script == browserConsumePickedElementJs) {
            final res = queuedPick;
            queuedPick = null;
            return res;
          }
          return 'ok';
        };

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
            home: BrowserPage(
              workspace: h.workspace,
              roomController: h.room,
              palette: palette,
              enableCommentMode: true,
              onSendComments: (_, _, {summary}) => true,
            ),
          ),
        );
        await tester.pumpAndSettle();

        // Enable element picker on tab1.
        await tester.tap(find.byKey(BrowserPage.elementPickerButtonKey));
        await tester.pump();
        expect(find.byKey(BrowserPage.elementPickerHintKey), findsOneWidget);
        expect(
          h.drivers.drivers[0].evaluatedScripts,
          contains(browserEnableElementPickerJs),
        );

        // Simulate user tapping a DOM element -> poll picks it up.
        queuedPick = jsonEncode({
          'selectedText': '<button> Deploy',
          'selector': 'button#deploy',
          'targetKind': 'element',
        });
        await tester.pump(const Duration(milliseconds: 220));
        await tester.pumpAndSettle();

        expect(find.byKey(BrowserPage.inlineCommentPopoverKey), findsOneWidget);
        expect(find.text('<button> Deploy'), findsOneWidget);
        await tester.enterText(
          find.byKey(BrowserPage.inlineCommentInputKey),
          'Add confirmation dialog',
        );
        await tester.tap(find.byKey(BrowserPage.inlineCommentSubmitKey));
        await tester.pumpAndSettle();
        expect(tab1.comments.single.kind, TerminalInlineCommentKind.element);
        expect(tab1.comments.single.anchor, 'button#deploy');

        // Re-enable picker on tab1, then switch to tab2 -> disables picker on tab1 and hides bar (tab2 has commentModeEnabled=false).
        await tester.tap(find.byKey(BrowserPage.elementPickerButtonKey));
        await tester.pump();
        expect(find.byKey(BrowserPage.elementPickerHintKey), findsOneWidget);
        h.drivers.drivers[0].evaluatedScripts.clear();

        h.workspace.switchTab(tab2.id);
        await tester.pumpAndSettle();
        expect(
          h.drivers.drivers[0].evaluatedScripts,
          contains(browserDisableElementPickerJs),
        );
        expect(find.byKey(BrowserPage.elementPickerHintKey), findsNothing);
        expect(find.byKey(BrowserPage.addCommentButtonKey), findsNothing);

        // Switching back to tab1 restores tab1's comment mode & queued count.
        h.workspace.switchTab(tab1.id);
        await tester.pumpAndSettle();
        expect(find.byKey(BrowserPage.commentsTrayTriggerKey), findsOneWidget);
      },
    );

    testWidgets(
      'screenshot markup appends screenshot comment and review tray sends summary to onSendComments',
      (tester) async {
        final h = await buildHarness();
        addTearDown(() {
          h.workspace.dispose();
          h.room.dispose();
        });

        final testPng = await tester.runAsync(_createValidTestPng);
        final tab = h.workspace.newTab(
          url: 'http://workstation-a.tunn:5173/metrics',
          commentModeEnabled: true,
        );
        h.drivers.drivers.single.snapshotResult = testPng;
        h.drivers.drivers.single.navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/metrics',
          title: 'Metrics',
        );

        List<TerminalInlineComment>? sentComments;
        String? sentSummary;

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
            home: BrowserPage(
              workspace: h.workspace,
              roomController: h.room,
              palette: palette,
              enableCommentMode: true,
              onSendComments: (_, comments, {summary}) {
                sentComments = comments;
                sentSummary = summary;
                return true;
              },
            ),
          ),
        );
        await tester.pumpAndSettle();

        // Tap screenshot markup button -> opens TerminalImageMarkupPage.
        await tester.tap(find.byKey(BrowserPage.screenshotCommentButtonKey));
        await pumpUntilCondition(
          tester,
          () =>
              find.byType(TerminalImageMarkupPage).evaluate().isNotEmpty &&
              find.byType(CircularProgressIndicator).evaluate().isEmpty &&
              find.text('Add to comments').evaluate().isNotEmpty,
          settle: true,
          reason: 'screenshot markup page should finish decoding snapshot',
        );
        expect(find.byType(TerminalImageMarkupPage), findsOneWidget);
        expect(h.drivers.drivers.single.snapshotRequests, 1);

        // Confirm markup (returns annotated PNG) -> adds screenshot comment.
        await tester.tap(find.text('Add to comments'));
        await pumpUntilCondition(
          tester,
          () => tab.commentCount == 1,
          settle: true,
          reason: 'confirming screenshot markup should add a comment',
        );

        expect(tab.commentCount, 1);
        expect(tab.comments.single.kind, TerminalInlineCommentKind.screenshot);
        expect(tab.comments.single.screenshotBytes, isNotEmpty);

        // Open review tray, enter summary, and send.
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
        expect(tab.commentCount, 0);
      },
    );

    testWidgets(
      'BrowserPage wires BrowserViewPool markVisible, markHidden, and takeViewDead reload on restore',
      (tester) async {
        final released = <String>[];
        final pool = BrowserViewPool(
          releaseView: (id) async => released.add(id),
        );
        final h = await buildHarness(pool: pool);
        addTearDown(() {
          h.workspace.dispose();
          h.room.dispose();
        });

        final tab = h.workspace.newTab(
          url: 'http://workstation-a.tunn:5173/',
        );
        h.drivers.drivers.single.navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/',
          title: 'App',
        );
        final initialLoads = h.drivers.drivers.single.loads.length;

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
            home: BrowserPage(
              workspace: h.workspace,
              roomController: h.room,
              palette: palette,
            ),
          ),
        );
        await tester.pumpAndSettle();
        expect(pool.isVisible(tab.id), isTrue);

        // Pop / unmount BrowserPage -> marks tab hidden (parked).
        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pumpAndSettle();
        expect(pool.isHidden(tab.id), isTrue);

        // Simulate native OS killing the parked WebView process.
        pool.markViewDead(tab.id);
        expect(pool.isDead(tab.id), isTrue);

        // Re-mount BrowserPage -> consumes dead flag, marks visible, and triggers fresh load.
        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
            home: BrowserPage(
              workspace: h.workspace,
              roomController: h.room,
              palette: palette,
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(pool.isDead(tab.id), isFalse);
        expect(pool.isVisible(tab.id), isTrue);
        expect(h.drivers.drivers.single.loads.length, greaterThan(initialLoads));

        // Closing the tab releases it from the pool.
        await h.workspace.closeTab(tab.id);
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
        final room = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'dev-room',
              self: 'dev',
              nodes: [
                RoomNode(
                  name: 'workstation-a',
                  platform: 'linux',
                  status: NodeStatus.online,
                ),
              ],
            ),
          ),
        );
        await room.init();
        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: NativeBrowserController.new,
          browserViews: pool,
        );
        await workspace.ensureProxy();
        addTearDown(() {
          workspace.dispose();
          room.dispose();
        });

        final tab = workspace.newTab(
          url: 'http://workstation-a.tunn:5173/dashboard',
        );
        final native = tab.nativeController!;

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
            home: BrowserPage(
              workspace: workspace,
              roomController: room,
              palette: palette,
            ),
          ),
        );
        await tester.pumpAndSettle();

        // Simulate platform view 1 attaching and reporting navigation state.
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
        await tester.pumpAndSettle();
        expect(native.viewId, 1);
        expect(tab.title, 'Dashboard');

        // Unmount BrowserPage -> detaches channel 1 without losing url/title.
        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pumpAndSettle();
        expect(native.viewId, isNull);
        expect(pool.isHidden(tab.id), isTrue);
        expect(tab.url, 'http://workstation-a.tunn:5173/dashboard');
        expect(tab.title, 'Dashboard');

        // Tear down channel 1 and simulate OS killing parked WebView.
        messenger.setMockMessageHandler(hostChannel(1, 'loadUrl'), null);
        pool.markViewDead(tab.id);
        expect(pool.isDead(tab.id), isTrue);

        // Remount BrowserPage -> consumes dead flag, marks visible, and does
        // NOT schedule a Dart-side loadUrl that would clobber native
        // `.recreateFromDead` / iOS `interactionState`.
        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
            home: BrowserPage(
              workspace: workspace,
              roomController: room,
              palette: palette,
            ),
          ),
        );
        await tester.pumpAndSettle();

        registerLoadRecorder(2, loadUrls2);
        native.attach(2);
        await tester.pumpAndSettle();

        expect(pool.isDead(tab.id), isFalse);
        expect(pool.isVisible(tab.id), isTrue);
        expect(loadUrls1, isEmpty);
        expect(loadUrls2, isEmpty);
      },
    );

    testWidgets(
      'closing active tab while screenshot markup sheet is open does not mutate disposed tab',
      (tester) async {
        final h = await buildHarness();
        addTearDown(() {
          h.workspace.dispose();
          h.room.dispose();
        });

        final testPng = await tester.runAsync(_createValidTestPng);
        final tab1 = h.workspace.newTab(
          url: 'http://workstation-a.tunn:5173/metrics',
          commentModeEnabled: true,
        );
        h.drivers.drivers[0].snapshotResult = testPng;
        h.drivers.drivers[0].navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/metrics',
          title: 'Metrics',
        );
        final tab2 = h.workspace.newTab(
          url: 'http://workstation-a.tunn:5173/logs',
          commentModeEnabled: true,
          activate: false,
        );
        h.drivers.drivers[1].navigation.value = navigationState(
          url: 'http://workstation-a.tunn:5173/logs',
          title: 'Logs',
        );

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
            home: BrowserPage(
              workspace: h.workspace,
              roomController: h.room,
              palette: palette,
              enableCommentMode: true,
              onSendComments: (_, _, {summary}) => true,
            ),
          ),
        );
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(BrowserPage.screenshotCommentButtonKey));
        await pumpUntilCondition(
          tester,
          () =>
              find.byType(TerminalImageMarkupPage).evaluate().isNotEmpty &&
              find.byType(CircularProgressIndicator).evaluate().isEmpty &&
              find.text('Add to comments').evaluate().isNotEmpty,
          settle: true,
          reason: 'screenshot markup page should finish decoding snapshot',
        );
        expect(find.byType(TerminalImageMarkupPage), findsOneWidget);

        // Close tab1 while markup sheet is still open.
        await h.workspace.closeTab(tab1.id);
        await tester.pump();

        // Confirming markup returns safely without mutating the closed tab.
        await tester.tap(find.text('Add to comments'));
        await pumpUntilCondition(
          tester,
          () => find.byType(TerminalImageMarkupPage).evaluate().isEmpty,
          settle: true,
          reason: 'markup page should dismiss after confirmation',
        );

        expect(tab2.commentCount, 0);
        expect(h.workspace.tabById(tab1.id), isNull);
      },
    );
  });
}
