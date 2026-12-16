import 'dart:async';
import 'dart:typed_data';

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/terminal_dev_preview_native_bridge.dart';
import 'package:tunn_app/core/domain/dev_preview_view_pool.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_dev_preview_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';
import 'terminal_dev_preview_test_support.dart';

class _CountingSftpRepository implements SftpRepository {
  _CountingSftpRepository(this.session);

  final SftpSession session;
  int connectCalls = 0;

  @override
  Future<SftpSession> connect(RoomTarget host) async {
    connectCalls += 1;
    return session;
  }
}

void main() {
  group('TerminalPage Dev Preview host integration', () {
    testWidgets(
      'pushes a full-screen MaterialPageRoute, floats into TerminalFloatingDock alongside file cards, restores reusing bridge and queued comments, and dismisses cleanly',
      (tester) async {
        final fileId = TerminalFloatingItem.idFor('/workspace/README.md');
        final env = await pumpTerminalPageAndOpenDevPreview(
          tester,
          beforePump: (workspace) {
            workspace.floatingWindows.floatItem(
              TerminalFloatingItem(
                id: fileId,
                nodeId: 'workstation-a',
                path: '/workspace/README.md',
                title: 'README.md',
                subtitle: '/workspace/README.md',
                cachedText: '# tunn.sh\nTerminal dev preview',
                floatedAt: DateTime(2026, 12, 10),
              ),
            );
          },
        );
        final workspace = env.workspace;
        final createdBridges = env.bridges;

        expect(find.byType(TerminalDevPreviewPage), findsOneWidget);
        final route = ModalRoute.of(
          tester.element(find.byType(TerminalDevPreviewPage)),
        );
        expect(route, isA<MaterialPageRoute<bool>>());
        expect(createdBridges.length, 1);

        // Bridge URL changes reactively update the top-bar host pill.
        createdBridges.single.onUrlChanged?.call(
          'http://workstation-a.tunn:5174/settings',
        );
        await tester.pump();
        expect(find.text('workstation-a:5174'), findsOneWidget);

        // Queue a comment before floating to verify comments survive float/restore.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.commentButtonKey),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentInputKey),
          'Keep this queued across float',
        );
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentSubmitKey),
        );
        await tester.pumpAndSettle();
        expect(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayTriggerKey),
          findsOneWidget,
        );

        // Minimize via float button -> pops route back to terminal, starts
        // tucked in edge handle; tap handle to expand.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDevPreviewPage), findsNothing);
        expect(createdBridges.single.disposeCount, 0);
        expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();

        final previewId = TerminalFloatingItem.idForDevPreview(
          'workstation-a.tunn:5174',
        );
        expect(
          find.byKey(TerminalFloatingDock.cardKeyFor(previewId)),
          findsOneWidget,
        );
        expect(
          find.byKey(TerminalFloatingDock.cardKeyFor(fileId)),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: find.byKey(TerminalFloatingDock.cardKeyFor(previewId)),
            matching: find.byIcon(Icons.language_rounded),
          ),
          findsOneWidget,
        );
        expect(
          workspace.floatingWindows
              .itemsForNode('workstation-a')
              .firstWhere((item) => item.id == previewId)
              .hmrConnected,
          isTrue,
        );

        // Restore by tapping the Dev Preview PiP card; bridge is reused,
        // queued comments are preserved, and the file card remains floated.
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(previewId)),
        );
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDevPreviewPage), findsOneWidget);
        expect(createdBridges.length, 1);
        expect(createdBridges.single.disposeCount, 0);
        expect(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayTriggerKey),
          findsOneWidget,
        );
        expect(
          find.byKey(TerminalFloatingDock.cardKeyFor(previewId)),
          findsNothing,
        );
        expect(
          workspace.floatingWindows.itemsForNode('workstation-a').length,
          2,
        );
        expect(
          workspace.floatingWindows
              .itemsForNode('workstation-a')
              .map((item) => item.id),
          containsAll(<String>[previewId, fileId]),
        );
        expect(workspace.floatingWindows.tucked, isTrue);

        // Navigate to a new path while restored, then press Back -> Back must
        // keep the floated Dev Preview and its bridge alive with the updated URL.
        createdBridges.single.onUrlChanged?.call(
          'http://workstation-a.tunn:5174/updated',
        );
        await tester.pump();
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.backButtonKey));
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDevPreviewPage), findsNothing);
        expect(createdBridges.single.disposeCount, 0);
        expect(
          workspace.floatingWindows.itemsForNode('workstation-a'),
          hasLength(2),
        );
        expect(
          workspace.floatingWindows
              .itemsForNode('workstation-a')
              .firstWhere((item) => item.id == previewId)
              .previewUrl,
          'http://workstation-a.tunn:5174/updated',
        );
        expect(workspace.floatingWindows.tucked, isTrue);
        expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);

        // Expand the edge handle and explicitly dismiss the Dev Preview PiP
        // card -> bridge disposed, file card preserved.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardCloseKeyFor(previewId)),
        );
        await tester.pumpAndSettle();

        expect(createdBridges.single.disposeCount, 1);
        expect(find.byType(TerminalDevPreviewPage), findsNothing);
        expect(
          workspace.floatingWindows.itemsForNode('workstation-a').single.id,
          fileId,
        );
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'leading Back button pops the Dev Preview route and disposes the bridge',
      (tester) async {
        final env = await pumpTerminalPageAndOpenDevPreview(tester);
        final workspace = env.workspace;
        final createdBridges = env.bridges;

        expect(find.byType(TerminalDevPreviewPage), findsOneWidget);
        expect(createdBridges.single.disposeCount, 0);
        expect(
          workspace.floatingWindows.hasItemsForNode('workstation-a'),
          isFalse,
        );

        await tester.tap(find.byKey(TerminalDevPreviewOverlay.backButtonKey));
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDevPreviewPage), findsNothing);
        expect(createdBridges.single.disposeCount, 1);
        expect(
          workspace.floatingWindows.hasItemsForNode('workstation-a'),
          isFalse,
        );
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'system/swipe back (Navigator.maybePop) pops Dev Preview and disposes the bridge',
      (tester) async {
        final env = await pumpTerminalPageAndOpenDevPreview(tester);
        final workspace = env.workspace;
        final createdBridges = env.bridges;

        expect(find.byType(TerminalDevPreviewPage), findsOneWidget);
        expect(createdBridges.single.disposeCount, 0);

        final navigator = Navigator.of(
          tester.element(find.byType(TerminalDevPreviewPage)),
        );
        final popped = await navigator.maybePop();
        expect(popped, isTrue);
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDevPreviewPage), findsNothing);
        expect(createdBridges.single.disposeCount, 1);
        expect(
          workspace.floatingWindows.hasItemsForNode('workstation-a'),
          isFalse,
        );
        expect(tester.takeException(), isNull);
      },
    );
  });

  group('TerminalPage Dev Preview end-to-end wiring', () {
    testWidgets(
      'loopback URL opens Dev Preview route, floats into #756 dock with snapshot, restores, and sends SFTP screenshot prompt',
      (tester) async {
        final fakeSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final fakePng = _fakePngBytes;
        final env = await pumpTerminalPageAndOpenDevPreview(
          tester,
          hostName: 'box',
          sftpRepository: FakeSftpRepository(fakeSftp),
          snapshotBytes: fakePng,
          onLinkSheetOpen: () {
            // Sheet shows "Preview" instead of "Open".
            expect(find.text('Preview'), findsOneWidget);
            expect(find.text('Open'), findsNothing);
          },
        );
        final workspace = env.workspace;
        final terminalSession = env.terminalSession;
        final createdBridges = env.bridges;

        expect(createdBridges.length, 1);
        expect(
          createdBridges.single.initialUrl,
          'http://box.tunn:5173/dashboard',
        );
        expect(find.byKey(FakeDevPreviewBridge.viewKey), findsOneWidget);
        expect(find.text('box:5173'), findsOneWidget);

        // Minimize into #756 TerminalFloatingDock with snapshot + bridge alive.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDevPreviewPage), findsNothing);
        expect(createdBridges.single.disposeCount, 0);
        expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();

        final previewId = TerminalFloatingItem.idForDevPreview('box.tunn:5173');
        expect(
          find.byKey(TerminalFloatingDock.cardKeyFor(previewId)),
          findsOneWidget,
        );
        final floated = workspace.floatingWindows.itemsForNode('box').single;
        expect(floated.isDevPreview, isTrue);
        expect(floated.cachedImageBytes, fakePng);

        // Restore by tapping the PiP card (item remains floated in dock).
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(previewId)),
        );
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDevPreviewPage), findsOneWidget);
        expect(createdBridges.length, 1);
        expect(workspace.floatingWindows.hasItemsForNode('box'), isTrue);
        expect(workspace.floatingWindows.tucked, isTrue);

        // Send a unified comment queue containing text + screenshot bytes via
        // the mounted overlay's onSendComments callback and verify SFTP upload,
        // PiP minimize, and formatted prompt delivery to the terminal session.
        final overlay = tester.widget<TerminalDevPreviewOverlay>(
          find.byType(TerminalDevPreviewOverlay),
        );
        final sent = await overlay.onSendComments!(<TerminalDevPreviewComment>[
          const TerminalDevPreviewComment(
            id: 'c-1',
            selectedText: 'Hero title',
            selector: 'h1.hero',
            comment: 'Tighten line height',
          ),
          TerminalDevPreviewComment(
            id: 'shot-1',
            targetKind: TerminalDevPreviewCommentTargetKind.screenshot,
            selectedText: 'Annotated screenshot',
            selector: '/dashboard',
            comment: 'Annotated viewport screenshot',
            screenshotBytes: fakePng,
          ),
        ]);
        expect(sent, isTrue);
        await tester.pumpAndSettle();
        await tester.pump(const Duration(milliseconds: 200));

        // Screenshot was uploaded via FakeSftpRepository.
        expect(fakeSftp.writtenFiles.length, 1);
        final uploadedPath = fakeSftp.writtenFiles.keys.single;
        expect(uploadedPath, endsWith('.png'));

        // Dev Preview popped and minimized into PiP dock.
        expect(find.byType(TerminalDevPreviewPage), findsNothing);
        expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        expect(
          find.byKey(TerminalFloatingDock.cardKeyFor(previewId)),
          findsOneWidget,
        );

        // Formatted prompt was delivered to the active terminal session.
        final sentStrings = terminalSession.sent
            .map(String.fromCharCodes)
            .toList();
        expect(sentStrings, isNotEmpty);
        final prompt = sentStrings.first;
        expect(
          prompt,
          contains('Inline UI comments on http://box.tunn:5173/dashboard:'),
        );
        expect(
          prompt,
          contains('1. [Text] "Hero title" (h1.hero): Tighten line height'),
        );
        expect(
          prompt,
          contains(
            '2. [Screenshot] Annotated screenshot (/dashboard): Annotated viewport screenshot',
          ),
        );
        expect(prompt, contains('  Image: $uploadedPath'));
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'preserves comments and shows error toast without sending prompt when SFTP upload fails',
      (tester) async {
        final fakePng = _fakePngBytes;
        final env = await pumpTerminalPageAndOpenDevPreview(
          tester,
          hostName: 'box',
          sftpRepository: ThrowingSftpRepository(),
          snapshotBytes: fakePng,
        );
        final terminalSession = env.terminalSession;

        final overlay = tester.widget<TerminalDevPreviewOverlay>(
          find.byType(TerminalDevPreviewOverlay),
        );
        final sent = await overlay.onSendComments!(<TerminalDevPreviewComment>[
          TerminalDevPreviewComment(
            id: 'shot-fail',
            targetKind: TerminalDevPreviewCommentTargetKind.screenshot,
            selectedText: 'Annotated screenshot',
            selector: '/dashboard',
            comment: 'Annotated viewport screenshot',
            screenshotBytes: fakePng,
          ),
        ]);
        await tester.pump();

        expect(sent, isFalse);
        expect(terminalSession.sent, isEmpty);
        expect(find.byType(TerminalDevPreviewPage), findsOneWidget);
        expect(find.textContaining('boom'), findsOneWidget);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'switching to node B while Dev Preview is open on node A does NOT capture node A WebView in _captureScreenPng',
      (tester) async {
        final screenshotController = StreamController<void>.broadcast();
        addTearDown(screenshotController.close);

        final env = await pumpTerminalPageAndOpenDevPreview(
          tester,
          hostName: 'node-a',
          screenshotEvents: screenshotController.stream,
          snapshotBytes: _fakePngBytes,
          beforePump: (workspace) {
            final sessionA = workspace.activeSession!;
            workspace.open(buildHost('node-b').copyWith(name: 'node-b'));
            workspace.activate(sessionA);
          },
        );
        final workspace = env.workspace;
        final createdBridges = env.bridges;

        expect(createdBridges.length, 1);
        final bridgeA = createdBridges.single;

        // Switch active terminal session to node B while node A's Dev Preview
        // route remains open.
        workspace.activate(workspace.sessions.last);
        await tester.pumpAndSettle();

        // Fire OS screenshot event while active session is node B.
        screenshotController.add(null);
        await tester.pump(const Duration(milliseconds: 100));

        expect(bridgeA.takeSnapshotCount, 0);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'remounting Dev Preview after delete preserves unique comment IDs',
      (tester) async {
        const session = TerminalDevPreviewSession(
          nodeName: 'workstation-a',
          port: 5173,
          path: '/',
        );
        var persisted = <TerminalDevPreviewComment>[
          const TerminalDevPreviewComment(
            id: 'comment-2',
            selectedText: 'Active Tunnels',
            selector: '.metric-card:first-child',
            comment: 'Keep this one',
          ),
        ];

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: session,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              initialComments: persisted,
              onCommentsChanged: (next) => persisted = next,
            ),
          ),
        );
        await tester.pumpAndSettle();

        // Add a new comment after remounting (as happens after delete -> float -> restore).
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.commentButtonKey),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentInputKey),
          'Second surviving comment',
        );
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentSubmitKey),
        );
        await tester.pumpAndSettle();

        expect(persisted.map((c) => c.id).toList(), <String>[
          'comment-2',
          'comment-3',
        ]);

        // Open the comments tray and remove comment-2; comment-3 must remain.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayTriggerKey),
        );
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(
            TerminalDevPreviewOverlay.commentRemoveKeyFor('comment-2'),
          ),
        );
        await tester.pumpAndSettle();

        expect(persisted.map((c) => c.id).toList(), <String>['comment-3']);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'restoring a floated Dev Preview with no live bridge recreates bridge and keeps it floated on Back',
      (tester) async {
        final previewId = TerminalFloatingItem.idForDevPreview('box.tunn:5173');
        final env = await pumpTerminalPageAndOpenDevPreview(
          tester,
          hostName: 'box',
          sftpRepository: NoNetworkSftpRepository(),
          openDevPreview: false,
          beforePump: (workspace) {
            workspace.floatingWindows.floatItem(
              TerminalFloatingItem(
                id: previewId,
                nodeId: 'box',
                path: 'http://box.tunn:5173/dashboard',
                title: ':5173 · box',
                subtitle: 'http://box.tunn:5173/dashboard',
                floatedAt: DateTime(2026),
                kind: TerminalFloatingItemKind.devPreview,
                previewUrl: 'http://box.tunn:5173/dashboard',
                hmrConnected: true,
              ),
            );
          },
        );
        final workspace = env.workspace;
        final createdBridges = env.bridges;

        // No bridge exists yet; expand dock and tap floated Dev Preview card.
        expect(createdBridges, isEmpty);
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(previewId)),
        );
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDevPreviewPage), findsOneWidget);
        expect(createdBridges, hasLength(1));
        expect(workspace.floatingWindows.itemsForNode('box'), hasLength(1));

        // Press Back -> floated item must stay in dock and recreated bridge
        // must remain alive.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.backButtonKey));
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDevPreviewPage), findsNothing);
        expect(createdBridges.single.disposeCount, 0);
        expect(workspace.floatingWindows.itemsForNode('box'), hasLength(1));
        expect(
          workspace.floatingWindows.itemsForNode('box').single.id,
          previewId,
        );
        expect(workspace.floatingWindows.tucked, isTrue);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'in-place URL pill editing normalizes and calls bridge.loadUrl on submit and cancels cleanly',
      (tester) async {
        final bridge = FakeDevPreviewBridge(
          initialUrl: 'http://workstation-a.tunn:5173/dashboard',
        );
        String? navigatedUrl;

        await pumpDevPreviewOverlay(
          tester,
          bridge: bridge,
          onNavigateUrl: (url) => navigatedUrl = url,
        );

        // Tap pill -> inline URL field appears seeded with current URL.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.pillKey));
        await tester.pumpAndSettle();

        final urlField = find.byKey(TerminalDevPreviewOverlay.urlInputKey);
        expect(urlField, findsOneWidget);
        expect(find.byKey(TerminalDevPreviewOverlay.pillKey), findsNothing);
        // Right-side 3 actions stay untouched.
        expect(
          find.byKey(TerminalDevPreviewOverlay.reloadButtonKey),
          findsOneWidget,
        );
        expect(
          find.byKey(TerminalDevPreviewOverlay.bookmarkButtonKey),
          findsOneWidget,
        );
        expect(
          find.byKey(TerminalDevPreviewOverlay.floatButtonKey),
          findsOneWidget,
        );

        // Cancel returns to pill without calling loadUrl.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.urlCancelKey));
        await tester.pumpAndSettle();
        expect(find.byKey(TerminalDevPreviewOverlay.pillKey), findsOneWidget);
        expect(bridge.loadedUrls, isEmpty);

        // Tap pill again, type localhost:3000/metrics and submit.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.pillKey));
        await tester.pumpAndSettle();
        await tester.enterText(urlField, 'localhost:3000/metrics');
        await tester.testTextInput.receiveAction(TextInputAction.go);
        await tester.pumpAndSettle();

        expect(find.byKey(TerminalDevPreviewOverlay.pillKey), findsOneWidget);
        expect(bridge.loadedUrls, ['http://workstation-a.tunn:3000/metrics']);
        expect(navigatedUrl, 'http://workstation-a.tunn:3000/metrics');

        // Relative path normalization & port validation.
        final baseSession = mockTerminalDevPreviewSession();
        expect(
          TerminalDevPreviewOverlay.normalizeUrlInput(
            '/settings?tab=env',
            currentSession: baseSession,
          ),
          'http://workstation-a.tunn:5173/settings?tab=env',
        );
        expect(
          TerminalDevPreviewOverlay.normalizeUrlInput(
            ':3000/dashboard',
            currentSession: baseSession,
          ),
          'http://workstation-a.tunn:3000/dashboard',
        );
        expect(
          TerminalDevPreviewOverlay.normalizeUrlInput(
            ':',
            currentSession: baseSession,
          ),
          isNull,
        );
        expect(
          TerminalDevPreviewOverlay.normalizeUrlInput(
            ':abc',
            currentSession: baseSession,
          ),
          isNull,
        );
        expect(
          TerminalDevPreviewOverlay.normalizeUrlInput(
            ':0',
            currentSession: baseSession,
          ),
          isNull,
        );
        expect(
          TerminalDevPreviewOverlay.normalizeUrlInput(
            ':99999',
            currentSession: baseSession,
          ),
          isNull,
        );
      },
    );

    testWidgets(
      'multi-preview floating keeps :5173 and :3000 alive with distinct browserTabIds across TerminalPage re-mount and closes ephemeral tabs on dismiss or non-floated close',
      (tester) async {
        usePhoneViewport(tester);

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final terminalSession = FakeTerminalSession();
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(terminalSession),
        );
        addTearDown(workspace.dispose);
        final sessionController = workspace.open(
          buildHost('workstation-a').copyWith(name: 'workstation-a'),
        );

        const endpoint = TunnSocksEndpoint(
          addr: '127.0.0.1:43210',
          user: 'u',
          password: 'p',
        );
        final browserWorkspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          createDriver: NativeBrowserController.new,
        );
        addTearDown(browserWorkspace.dispose);

        // Wire eviction cleanup just like AppShell does.
        void onEvicted(TerminalFloatingItem item) {
          final id = item.browserTabId;
          if (id != null && id.isNotEmpty) {
            unawaited(browserWorkspace.closeEphemeralTab(id));
          }
        }

        workspace.floatingWindows.addEvictionListener(onEvicted);
        addTearDown(
          () => workspace.floatingWindows.removeEvictionListener(onEvicted),
        );

        Widget buildTerminalPage({Key? key}) => MaterialApp(
          home: TerminalPage(
            key: key,
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            deps: TerminalPageDeps(
              onOpenBrowserUrl: (_) {},
              devPreviewBridgeFactory:
                  createTerminalDevPreviewNativeBridgeFactory(
                    workspace: browserWorkspace,
                    ensureProxy: () async => endpoint,
                  ),
            ),
          ),
        );

        await tester.pumpWidget(buildTerminalPage(key: const ValueKey('tp-1')));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        // 1. Open :5173 and float it.
        sessionController.writeTerminal('Ready at http://localhost:5173/app\r\n');
        await tester.pump();
        var view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        view.onTapUp!(
          TapUpDetails(kind: PointerDeviceKind.touch),
          const VtCellOffset(14, 0),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Preview'));
        await tester.pumpAndSettle();

        expect(browserWorkspace.tabCount, 0);
        expect(browserWorkspace.ephemeralTabCount, 1);

        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.pumpAndSettle();

        final floatedAfterFirst = workspace.floatingWindows.itemsForNode(
          'workstation-a',
        );
        expect(floatedAfterFirst, hasLength(1));
        final tabId5173 = floatedAfterFirst.single.browserTabId;
        expect(tabId5173, isNotNull);
        expect(browserWorkspace.ephemeralTab(tabId5173!), isNotNull);

        // 2. Open :3000 on the same node and float it -> BOTH stay alive!
        sessionController.writeTerminal('API at http://localhost:3000/docs\r\n');
        await tester.pump();
        view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        view.onTapUp!(
          TapUpDetails(kind: PointerDeviceKind.touch),
          const VtCellOffset(12, 1),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Preview'));
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.pumpAndSettle();

        final floatedBoth = workspace.floatingWindows.itemsForNode(
          'workstation-a',
        );
        expect(floatedBoth, hasLength(2));
        final tabId3000 = floatedBoth.first.browserTabId;
        expect(tabId3000, isNotNull);
        expect(tabId3000, isNot(tabId5173));
        expect(browserWorkspace.ephemeralTabCount, 2);
        expect(browserWorkspace.ephemeralTab(tabId5173), isNotNull);
        expect(browserWorkspace.ephemeralTab(tabId3000!), isNotNull);

        // 3. Unmount TerminalPage (pop back to Room) -> floated ephemeral tabs survive!
        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pumpAndSettle();
        expect(browserWorkspace.ephemeralTabCount, 2);
        expect(browserWorkspace.ephemeralTab(tabId5173), isNotNull);
        expect(browserWorkspace.ephemeralTab(tabId3000), isNotNull);

        // 4. Re-mount TerminalPage and tap floated :3000 card -> reattaches without creating a 3rd tab!
        await tester.pumpWidget(buildTerminalPage(key: const ValueKey('tp-2')));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(
            TerminalFloatingDock.cardKeyFor(
              TerminalFloatingItem.idForDevPreview('workstation-a.tunn:3000'),
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDevPreviewPage), findsOneWidget);
        expect(browserWorkspace.ephemeralTabCount, 2);

        // Press Back -> returns to TerminalPage keeping both floated tabs alive.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.backButtonKey));
        await tester.pumpAndSettle();
        expect(browserWorkspace.ephemeralTabCount, 2);

        // 5. Dismiss :3000 from floating dock -> closes its ephemeral tab, keeps :5173 alive.
        workspace.floatingWindows.removeItem(
          'workstation-a',
          TerminalFloatingItem.idForDevPreview('workstation-a.tunn:3000'),
        );
        await tester.pumpAndSettle();
        expect(browserWorkspace.ephemeralTabCount, 1);
        expect(browserWorkspace.ephemeralTab(tabId3000), isNull);
        expect(browserWorkspace.ephemeralTab(tabId5173), isNotNull);

        // 6. Open a non-floated preview (:8080) and press Back -> closes its ephemeral tab!
        sessionController.writeTerminal(
          'Admin at http://localhost:8080/panel\r\n',
        );
        await tester.pump();
        view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        view.onTapUp!(
          TapUpDetails(kind: PointerDeviceKind.touch),
          const VtCellOffset(14, 2),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Preview'));
        await tester.pumpAndSettle();
        expect(browserWorkspace.ephemeralTabCount, 2);

        await tester.tap(find.byKey(TerminalDevPreviewOverlay.backButtonKey));
        await tester.pumpAndSettle();
        expect(browserWorkspace.ephemeralTabCount, 1);
        expect(browserWorkspace.ephemeralTab(tabId5173), isNotNull);
      },
    );

    testWidgets(
      'open Dev Preview -> minimize -> switch node -> reopen keeps single ephemeral tab, preserves tabId, and tracks pool visibility',
      (tester) async {
        usePhoneViewport(tester);

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final sessionA = FakeTerminalSession();
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(sessionA),
        );
        addTearDown(workspace.dispose);
        final controllerA = workspace.open(
          buildHost('workstation-a').copyWith(name: 'workstation-a'),
        );

        const endpoint = TunnSocksEndpoint(
          addr: '127.0.0.1:43210',
          user: 'u',
          password: 'p',
        );
        final released = <String>[];
        final pool = DevPreviewViewPool(
          releaseView: (tabId) async => released.add(tabId),
        );
        var driverCreates = 0;
        final browserWorkspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          createDriver: () {
            driverCreates++;
            return NativeBrowserController();
          },
          devPreviewViews: pool,
        );
        addTearDown(browserWorkspace.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
              deps: TerminalPageDeps(
                onOpenBrowserUrl: (_) {},
                devPreviewViewPool: pool,
                devPreviewBridgeFactory:
                    createTerminalDevPreviewNativeBridgeFactory(
                      workspace: browserWorkspace,
                      ensureProxy: () async => endpoint,
                    ),
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        // 1. Open Dev Preview on workstation-a.
        controllerA.writeTerminal('Ready at http://localhost:5173/app\r\n');
        await tester.pump();
        final view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        view.onTapUp!(
          TapUpDetails(kind: PointerDeviceKind.touch),
          const VtCellOffset(14, 0),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Preview'));
        await tester.pumpAndSettle();

        expect(browserWorkspace.ephemeralTabCount, 1);
        expect(driverCreates, 1);
        final firstNativeView = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        final tabId = firstNativeView.tabId;
        expect(tabId, isNotNull);
        expect(pool.isVisible(tabId!), isTrue);
        expect(pool.isHidden(tabId), isFalse);

        // 2. Minimize -> parked in pool as hidden.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.pumpAndSettle();
        expect(pool.isVisible(tabId), isFalse);
        expect(pool.isHidden(tabId), isTrue);
        expect(released, isEmpty);

        // 3. Switch to workstation-b and back to workstation-a -> still parked,
        //    driver count and ephemeral tab count do not grow.
        workspace.open(
          buildHost('workstation-b').copyWith(name: 'workstation-b'),
        );
        await tester.pumpAndSettle();
        expect(pool.isHidden(tabId), isTrue);
        expect(driverCreates, 1);
        expect(browserWorkspace.ephemeralTabCount, 1);
        expect(
          workspace.floatingWindows.hasItemsForNode('workstation-a'),
          isTrue,
        );

        workspace.activate(controllerA);
        await tester.pumpAndSettle();

        // 4. Reopen from floating dock -> same tabId, same controller, no new
        //    ephemeral tab or driver created.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(
            TerminalFloatingDock.cardKeyFor(
              TerminalFloatingItem.idForDevPreview('workstation-a.tunn:5173'),
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(driverCreates, 1);
        expect(browserWorkspace.ephemeralTabCount, 1);
        final reopenedView = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(reopenedView.tabId, tabId);
        expect(identical(reopenedView.controller, firstNativeView.controller), isTrue);
        expect(pool.isVisible(tabId), isTrue);
        expect(released, isEmpty);

        // 5. Minimize, mark view dead, and reopen -> dead flag consumed and
        //    reopen seeds initialUrl with the live URL.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.pumpAndSettle();
        pool.markViewDead(tabId);
        expect(pool.isDead(tabId), isTrue);

        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(
            TerminalFloatingDock.cardKeyFor(
              TerminalFloatingItem.idForDevPreview('workstation-a.tunn:5173'),
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(pool.isDead(tabId), isFalse);
        final reloadedView = tester.widget<NativeBrowserView>(
          find.byType(NativeBrowserView),
        );
        expect(reloadedView.tabId, tabId);
        expect(reloadedView.initialUrl, 'http://workstation-a.tunn:5173/app');
      },
    );

    testWidgets(
      'reuses active terminal session openSftp for Dev Preview screenshot upload and avoids sftpRepository.connect',
      (tester) async {
        final reusedSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final fallbackSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final fallbackRepo = _CountingSftpRepository(fallbackSftp);
        final auxSession = ControllableAuxSession(sftpSession: reusedSftp);
        final (:workspace, controller: sessionController, themeController: _) =
            await pumpTerminalPage(
              tester,
              session: auxSession,
              hostName: 'box',
              viewportSize: const Size(390, 844),
              sftpRepository: fallbackRepo,
              deps: TerminalPageDeps(
                onOpenBrowserUrl: (_) {},
                devPreviewBridgeFactory:
                    ({
                      required String initialUrl,
                      required ValueChanged<String>? onUrlChanged,
                      String? tabId,
                    }) => FakeDevPreviewBridge(
                      initialUrl: initialUrl,
                      onUrlChanged: onUrlChanged,
                      snapshotBytes: _fakePngBytes,
                      tabId: tabId,
                    ),
              ),
            );
        expect(workspace.activeSession, isNotNull);

        sessionController.writeTerminal(
          'Server ready at http://localhost:5173/dashboard\r\n',
        );
        await tester.pump();
        final view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        view.onTapUp!(
          TapUpDetails(kind: PointerDeviceKind.touch),
          const VtCellOffset(22, 0),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Preview'));
        await tester.pumpAndSettle();

        final overlay = tester.widget<TerminalDevPreviewOverlay>(
          find.byType(TerminalDevPreviewOverlay),
        );
        final sent = await overlay.onSendComments!(<TerminalDevPreviewComment>[
          TerminalDevPreviewComment(
            id: 'shot-reuse',
            targetKind: TerminalDevPreviewCommentTargetKind.screenshot,
            selectedText: 'Annotated screenshot',
            selector: '/dashboard',
            comment: 'Looks off',
            screenshotBytes: _fakePngBytes,
          ),
        ]);
        await tester.pumpAndSettle();
        await tester.pump(const Duration(milliseconds: 200));

        expect(sent, isTrue);
        expect(auxSession.openSftpCalls, 1);
        expect(fallbackRepo.connectCalls, 0);
        expect(reusedSftp.writtenFiles.length, 1);
        expect(reusedSftp.closeCount, 1);
        expect(fallbackSftp.writtenFiles, isEmpty);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'falls back to sftpRepository.connect for Dev Preview screenshot upload when session openSftp is unavailable',
      (tester) async {
        final fallbackSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final fallbackRepo = _CountingSftpRepository(fallbackSftp);
        final auxSession = ControllableAuxSession();
        final (:workspace, controller: sessionController, themeController: _) =
            await pumpTerminalPage(
              tester,
              session: auxSession,
              hostName: 'box',
              viewportSize: const Size(390, 844),
              sftpRepository: fallbackRepo,
              deps: TerminalPageDeps(
                onOpenBrowserUrl: (_) {},
                devPreviewBridgeFactory:
                    ({
                      required String initialUrl,
                      required ValueChanged<String>? onUrlChanged,
                      String? tabId,
                    }) => FakeDevPreviewBridge(
                      initialUrl: initialUrl,
                      onUrlChanged: onUrlChanged,
                      snapshotBytes: _fakePngBytes,
                      tabId: tabId,
                    ),
              ),
            );
        expect(workspace.activeSession, isNotNull);

        sessionController.writeTerminal(
          'Server ready at http://localhost:5173/dashboard\r\n',
        );
        await tester.pump();
        final view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        view.onTapUp!(
          TapUpDetails(kind: PointerDeviceKind.touch),
          const VtCellOffset(22, 0),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Preview'));
        await tester.pumpAndSettle();

        final overlay = tester.widget<TerminalDevPreviewOverlay>(
          find.byType(TerminalDevPreviewOverlay),
        );
        final sent = await overlay.onSendComments!(<TerminalDevPreviewComment>[
          TerminalDevPreviewComment(
            id: 'shot-fallback',
            targetKind: TerminalDevPreviewCommentTargetKind.screenshot,
            selectedText: 'Annotated screenshot',
            selector: '/dashboard',
            comment: 'Looks off',
            screenshotBytes: _fakePngBytes,
          ),
        ]);
        await tester.pumpAndSettle();
        await tester.pump(const Duration(milliseconds: 200));

        expect(sent, isTrue);
        expect(auxSession.openSftpCalls, 1);
        expect(fallbackRepo.connectCalls, 1);
        expect(fallbackSftp.writtenFiles.length, 1);
        expect(tester.takeException(), isNull);
      },
    );
  });
}

final Uint8List _fakePngBytes = Uint8List.fromList(const <int>[
  137,
  80,
  78,
  71,
  13,
  10,
  26,
  10,
  0,
  0,
  0,
  13,
]);
