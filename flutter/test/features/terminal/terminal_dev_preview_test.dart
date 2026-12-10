import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/terminal_dev_preview_native_bridge.dart';
import 'package:tunn_app/core/platform/browser_bridge.g.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_dev_preview_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:vt/vt.dart';

import '../../support/test_doubles.dart';

void main() {
  group('TerminalDevPreviewSession domain model', () {
    test('mockTerminalDevPreviewSession returns realistic defaults', () {
      final session = mockTerminalDevPreviewSession();

      expect(session.nodeName, 'workstation-a');
      expect(session.port, 5173);
      expect(session.path, '/dashboard');
      expect(session.hmrConnected, isTrue);
      expect(session.hostLabel, 'workstation-a.tunn:5173');
      expect(session.url, 'http://workstation-a.tunn:5173/dashboard');
    });

    test('hostLabel and url reflect custom session fields', () {
      const session = TerminalDevPreviewSession(
        nodeName: 'dev-box',
        port: 3000,
        path: '/settings',
        hmrConnected: false,
      );

      expect(session.hostLabel, 'dev-box.tunn:3000');
      expect(session.url, 'http://dev-box.tunn:3000/settings');
      expect(session.hmrConnected, isFalse);
      expect(session.commentCount, 0);
    });

    test(
      'TerminalDevPreviewComment, mockTerminalDevPreviewComments, and formatAgentCommentsPrompt',
      () {
        final comments = mockTerminalDevPreviewComments();
        expect(comments.length, 3);

        expect(
          comments[0].targetKind,
          TerminalDevPreviewCommentTargetKind.text,
        );
        expect(comments[0].selectedText, 'ACTIVE TUNNELS');
        expect(comments[0].selector, '.kpi-card[data-metric="tunnels"] .label');
        expect(
          comments[0].comment,
          'Shorten label to "TUNNELS" to match mobile density',
        );

        expect(
          comments[1].targetKind,
          TerminalDevPreviewCommentTargetKind.element,
        );
        expect(comments[1].selectedText, '<LatencyChart />');
        expect(comments[1].selector, 'section.latency-chart');
        expect(
          comments[1].comment,
          'Increase bar corner radius and add a 20ms max label',
        );

        expect(
          comments[2].targetKind,
          TerminalDevPreviewCommentTargetKind.screenshot,
        );
        expect(comments[2].selectedText, 'Annotated screenshot');
        expect(comments[2].selector, 'viewport · 390×844');
        expect(
          comments[2].comment,
          'Circled header spacing and arrowed the chart title (via #759 markup)',
        );
        expect(comments[2].screenshotBytes, isNull);

        final session = mockTerminalDevPreviewSession(comments: comments);
        expect(session.commentCount, 3);

        final prompt = session.formatAgentCommentsPrompt();
        expect(prompt, contains('http://workstation-a.tunn:5173/dashboard'));
        expect(
          prompt,
          contains(
            '1. [Text] "ACTIVE TUNNELS" (.kpi-card[data-metric="tunnels"] .label): '
            'Shorten label to "TUNNELS" to match mobile density',
          ),
        );
        expect(
          prompt,
          contains(
            '2. [Element] <LatencyChart /> (section.latency-chart): '
            'Increase bar corner radius and add a 20ms max label',
          ),
        );
        expect(
          prompt,
          contains(
            '3. [Screenshot] Annotated screenshot (viewport · 390×844): '
            'Circled header spacing and arrowed the chart title (via #759 markup)',
          ),
        );

        final promptWithImages = session.formatAgentCommentsPrompt(
          uploadedScreenshotPaths: const <String, String>{
            'comment-1': '/ignored/for/text.png',
            'comment-3': '/home/dev/.tunn/uploads/2026-12-10/shot.png',
          },
        );
        expect(
          promptWithImages,
          contains('  Image: /home/dev/.tunn/uploads/2026-12-10/shot.png'),
        );
        expect(promptWithImages, isNot(contains('/ignored/for/text.png')));
      },
    );

    test(
      'TerminalDevPreviewSession.fromUrl and copyWith parse URLs accurately',
      () {
        final roomHttp = TerminalDevPreviewSession.fromUrl(
          'http://workstation-a.tunn:5173/dashboard?tab=latency',
          fallbackNodeName: 'fallback',
        );
        expect(roomHttp, isNotNull);
        expect(roomHttp!.nodeName, 'workstation-a');
        expect(roomHttp.port, 5173);
        expect(roomHttp.path, '/dashboard?tab=latency');
        expect(
          roomHttp.url,
          'http://workstation-a.tunn:5173/dashboard?tab=latency',
        );

        final roomHttps = TerminalDevPreviewSession.fromUrl(
          'https://dev-box.tunn/settings',
          fallbackNodeName: 'fallback',
        );
        expect(roomHttps, isNotNull);
        expect(roomHttps!.nodeName, 'dev-box');
        expect(roomHttps.port, 443);
        expect(roomHttps.path, '/settings');
        expect(roomHttps.url, 'https://dev-box.tunn:443/settings');

        final defaultHttpPort = TerminalDevPreviewSession.fromUrl(
          'http://dev-box.tunn',
          fallbackNodeName: 'fallback',
        );
        expect(defaultHttpPort, isNotNull);
        expect(defaultHttpPort!.port, 80);
        expect(defaultHttpPort.path, '/');

        final loopback = TerminalDevPreviewSession.fromUrl(
          'http://localhost:3000/login',
          fallbackNodeName: 'laptop',
        );
        expect(loopback, isNotNull);
        expect(loopback!.nodeName, 'laptop');
        expect(loopback.port, 3000);
        expect(loopback.path, '/login');

        final copied = loopback.copyWith(
          port: 8080,
          path: '/home',
          hmrConnected: false,
        );
        expect(copied.nodeName, 'laptop');
        expect(copied.port, 8080);
        expect(copied.path, '/home');
        expect(copied.hmrConnected, isFalse);

        expect(
          TerminalDevPreviewSession.fromUrl('', fallbackNodeName: 'laptop'),
          isNull,
        );
        expect(
          TerminalDevPreviewSession.fromUrl(
            'ftp://box.tunn:21/',
            fallbackNodeName: 'laptop',
          ),
          isNull,
        );
      },
    );

    test(
      'TerminalFloatingItem supports devPreview defaults and idForDevPreview',
      () {
        final now = DateTime(2026, 12, 10);
        final fileItem = TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/workspace/README.md'),
          nodeId: 'workstation-a',
          path: '/workspace/README.md',
          title: 'README.md',
          subtitle: '/workspace/README.md',
          floatedAt: now,
        );

        expect(fileItem.kind, TerminalFloatingItemKind.file);
        expect(fileItem.isDevPreview, isFalse);
        expect(fileItem.previewUrl, isNull);
        expect(fileItem.hmrConnected, isFalse);

        expect(
          TerminalFloatingItem.idForDevPreview('workstation-a.tunn:5173'),
          'preview:workstation-a.tunn:5173',
        );

        final previewItem = fileItem.copyWith(
          id: TerminalFloatingItem.idForDevPreview('workstation-a.tunn:5173'),
          kind: TerminalFloatingItemKind.devPreview,
          previewUrl: 'http://workstation-a.tunn:5173/dashboard',
          hmrConnected: true,
        );

        expect(previewItem.isDevPreview, isTrue);
        expect(
          previewItem.previewUrl,
          'http://workstation-a.tunn:5173/dashboard',
        );
        expect(previewItem.hmrConnected, isTrue);
        expect(terminalFloatingItemIcon(previewItem), Icons.language_rounded);
      },
    );
  });

  group('TerminalDevPreviewOverlay', () {
    testWidgets(
      'renders at 390x844 in dark mode and fires top-bar action callbacks',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        var reloadCount = 0;
        var floatCount = 0;
        var openInBrowserCount = 0;
        var closeCount = 0;

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: mockTerminalDevPreviewSession(),
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              onReload: () => reloadCount++,
              onFloat: () => floatCount++,
              onOpenInBrowser: () => openInBrowserCount++,
              onClose: () => closeCount++,
            ),
          ),
        );

        expect(
          find.byKey(TerminalDevPreviewOverlay.backButtonKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalDevPreviewOverlay.pillKey), findsOneWidget);
        expect(
          tester
              .getTopLeft(find.byKey(TerminalDevPreviewOverlay.backButtonKey))
              .dx,
          lessThan(
            tester.getTopLeft(find.byKey(TerminalDevPreviewOverlay.pillKey)).dx,
          ),
        );
        expect(find.text('workstation-a.tunn:5173'), findsOneWidget);
        expect(find.text('tunn.sh · Node Telemetry'), findsOneWidget);
        expect(find.text('14 ms'), findsOneWidget);
        expect(
          find.byKey(TerminalDevPreviewOverlay.commentButtonKey),
          findsOneWidget,
        );
        expect(find.text('Comment'), findsOneWidget);
        expect(find.text('Annotate'), findsNothing);

        await tester.tap(find.byKey(TerminalDevPreviewOverlay.reloadButtonKey));
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.openInBrowserButtonKey),
        );
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.backButtonKey));
        await tester.pump();

        expect(reloadCount, 1);
        expect(floatCount, 1);
        expect(openInBrowserCount, 1);
        expect(closeCount, 1);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets('renders cleanly at 390x844 in light mode', (tester) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(() {
        tester.view.resetPhysicalSize();
        tester.view.resetDevicePixelRatio();
      });

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalDevPreviewOverlay(
            session: mockTerminalDevPreviewSession(),
            palette: AppPalette.tunn,
            brightness: Brightness.light,
          ),
        ),
      );

      expect(find.byKey(TerminalDevPreviewOverlay.pillKey), findsOneWidget);
      expect(
        find.byKey(TerminalDevPreviewOverlay.commentButtonKey),
        findsOneWidget,
      );
      expect(tester.takeException(), isNull);
    });

    testWidgets(
      'default mode: tapping LatencyChart does not open comment popover; Comment opens text flow -> tray -> Send 1 to agent at 390x844',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        List<TerminalDevPreviewComment>? sentComments;

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: mockTerminalDevPreviewSession(),
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              onSendComments: (comments) {
                sentComments = comments;
                return true;
              },
            ),
          ),
        );

        // Normal tap on LatencyChart does NOT open an element comment popover.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.elementTargetChartKey),
        );
        await tester.pumpAndSettle();
        expect(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentPopoverKey),
          findsNothing,
        );

        // Tap Comment pill to open text inline comment popover.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.commentButtonKey),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentPopoverKey),
          findsOneWidget,
        );
        expect(
          find.byKey(TerminalDevPreviewOverlay.commentButtonKey),
          findsNothing,
        );
        expect(find.text('"P95 LATENCY"'), findsOneWidget);
        expect(
          find.text('.kpi-card[data-metric="p95"] .label'),
          findsOneWidget,
        );

        // Enter comment text and tap Add comment.
        await tester.enterText(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentInputKey),
          'Change to "P95 Delay" and tighten card padding',
        );
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentSubmitKey),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentPopoverKey),
          findsNothing,
        );
        expect(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayTriggerKey),
          findsOneWidget,
        );
        expect(find.text('1 comment'), findsOneWidget);
        expect(find.text('#1'), findsOneWidget);

        // Open review tray and tap Send 1 to agent.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayTriggerKey),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayKey),
          findsOneWidget,
        );
        expect(find.text('Send 1 to agent'), findsOneWidget);

        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.sendCommentsPillKey),
        );
        await tester.pump();

        expect(sentComments, isNotNull);
        expect(sentComments!.length, 1);
        expect(
          sentComments!.single.targetKind,
          TerminalDevPreviewCommentTargetKind.text,
        );
        expect(sentComments!.single.selectedText, 'P95 LATENCY');
        expect(
          sentComments!.single.selector,
          '.kpi-card[data-metric="p95"] .label',
        );
        expect(
          sentComments!.single.comment,
          'Change to "P95 Delay" and tighten card padding',
        );
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'explicit Element Picker mode: toggle picker -> tap LatencyChart -> element comment queued at 390x844',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        List<TerminalDevPreviewComment>? sentComments;

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: mockTerminalDevPreviewSession(),
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              onSendComments: (comments) {
                sentComments = comments;
                return true;
              },
            ),
          ),
        );

        // Activate Element Picker mode explicitly.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.elementPickerButtonKey),
        );
        await tester.pumpAndSettle();

        expect(find.text('Select an element to comment'), findsOneWidget);

        // Tap LatencyChart to open element inline comment popover.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.elementTargetChartKey),
        );
        await tester.pumpAndSettle();

        expect(find.text('Select an element to comment'), findsNothing);
        expect(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentPopoverKey),
          findsOneWidget,
        );
        expect(find.text('<LatencyChart />'), findsOneWidget);
        expect(find.text('section.latency-chart'), findsOneWidget);
        expect(
          find.text('<LatencyChart /> · section.latency-chart'),
          findsOneWidget,
        );

        await tester.enterText(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentInputKey),
          'Increase bar corner radius',
        );
        await tester.tap(find.text('Send to agent'));
        await tester.pumpAndSettle();

        expect(sentComments, isNotNull);
        expect(sentComments!.length, 1);
        expect(
          sentComments!.single.targetKind,
          TerminalDevPreviewCommentTargetKind.element,
        );
        expect(sentComments!.single.selectedText, '<LatencyChart />');
        expect(sentComments!.single.selector, 'section.latency-chart');
        expect(sentComments!.single.comment, 'Increase bar corner radius');
        expect(find.text('#1'), findsNothing);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'multi-comment review tray displays Text, Element, and Screenshot items, supports delete and send at 390x844',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        List<TerminalDevPreviewComment>? sentComments;

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: mockTerminalDevPreviewSession(),
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              initialComments: mockTerminalDevPreviewComments(),
              onSendComments: (comments) {
                sentComments = comments;
                return true;
              },
            ),
          ),
        );

        expect(find.text('3 comments'), findsOneWidget);
        expect(find.text('#1'), findsOneWidget);
        expect(find.text('#2'), findsOneWidget);

        // Open review tray.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayTriggerKey),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayKey),
          findsOneWidget,
        );
        expect(find.text('3 inline comments'), findsOneWidget);
        expect(find.text('Text'), findsOneWidget);
        expect(find.text('Element'), findsOneWidget);
        expect(find.text('Shot'), findsOneWidget);
        expect(find.text('Annotated screenshot'), findsOneWidget);
        expect(find.text('Send 3 to agent'), findsOneWidget);

        // Remove the element comment (#2) and verify count updates to 2.
        await tester.tap(
          find.byKey(
            TerminalDevPreviewOverlay.commentRemoveKeyFor('comment-2'),
          ),
        );
        await tester.pumpAndSettle();

        expect(find.text('2 inline comments'), findsOneWidget);
        expect(find.text('Send 2 to agent'), findsOneWidget);

        // Tap Send 2 to agent.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.sendCommentsPillKey),
        );
        await tester.pump();

        expect(sentComments, isNotNull);
        expect(sentComments!.length, 2);
        expect(
          sentComments![0].targetKind,
          TerminalDevPreviewCommentTargetKind.text,
        );
        expect(
          sentComments![1].targetKind,
          TerminalDevPreviewCommentTargetKind.screenshot,
        );
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'screenshot button appends a screenshot comment into the unified queue at 390x844',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: mockTerminalDevPreviewSession(),
              palette: AppPalette.tunn,
              brightness: Brightness.light,
            ),
          ),
        );

        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.screenshotButtonKey),
        );
        await tester.pumpAndSettle();

        expect(find.text('1 comment'), findsOneWidget);

        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayTriggerKey),
        );
        await tester.pumpAndSettle();

        expect(find.text('Shot'), findsOneWidget);
        expect(find.text('Annotated screenshot'), findsOneWidget);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'preview control flags render highlighted element outline and open tray cleanly at 390x844',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: mockTerminalDevPreviewSession(),
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              initialElementPickerActive: true,
              initialHighlightedElementSelector: 'section.latency-chart',
            ),
          ),
        );

        expect(find.text('Select an element to comment'), findsOneWidget);
        expect(
          find.text('<LatencyChart /> · section.latency-chart'),
          findsOneWidget,
        );
        expect(tester.takeException(), isNull);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              key: const ValueKey('tray_open'),
              session: mockTerminalDevPreviewSession(),
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              initialComments: mockTerminalDevPreviewComments(),
              initialCommentsTrayOpen: true,
            ),
          ),
        );

        expect(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayKey),
          findsOneWidget,
        );
        expect(find.text('3 inline comments'), findsOneWidget);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'supports initialInlineDraft + initialComments and Send to agent at 390x844',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        List<TerminalDevPreviewComment>? sentComments;
        final existing = <TerminalDevPreviewComment>[
          mockTerminalDevPreviewComments().first,
        ];

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: mockTerminalDevPreviewSession(),
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              initialComments: existing,
              initialInlineDraft: const TerminalDevPreviewInlineDraft(
                selectedText: 'P95 LATENCY',
                selector: '.kpi-card[data-metric="p95"] .label',
                initialText: 'Change to "P95 Delay"',
              ),
              onSendComments: (comments) {
                sentComments = comments;
                return true;
              },
            ),
          ),
        );

        expect(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentPopoverKey),
          findsOneWidget,
        );
        expect(find.text('#1'), findsOneWidget);

        await tester.tap(find.text('Send to agent'));
        await tester.pumpAndSettle();

        expect(sentComments, isNotNull);
        expect(sentComments!.length, 2);
        expect(sentComments![0].selectedText, 'ACTIVE TUNNELS');
        expect(sentComments![1].selectedText, 'P95 LATENCY');
        expect(sentComments![1].comment, 'Change to "P95 Delay"');
        expect(find.text('2 comments'), findsNothing);
        expect(find.text('Comment'), findsOneWidget);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'sending comments clears queue on success, prevents concurrent double-tap sends, and preserves queue on failure',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        var sendCalls = 0;
        var nextCompleter = Completer<bool>();

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: mockTerminalDevPreviewSession(),
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              initialComments: mockTerminalDevPreviewComments(),
              initialCommentsTrayOpen: true,
              onSendComments: (_) {
                sendCalls++;
                return nextCompleter.future;
              },
            ),
          ),
        );

        expect(find.text('3 inline comments'), findsOneWidget);

        // Rapid double-tap while the first send is in flight must only fire once.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.sendCommentsPillKey),
        );
        await tester.pump();
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.sendCommentsPillKey),
        );
        await tester.pump();
        expect(sendCalls, 1);

        // Completing with `false` preserves comments and keeps the tray open.
        nextCompleter.complete(false);
        await tester.pumpAndSettle();
        expect(find.text('3 inline comments'), findsOneWidget);
        expect(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayKey),
          findsOneWidget,
        );

        // Retry and complete with `true` -> clears comments and closes tray.
        nextCompleter = Completer<bool>();
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.sendCommentsPillKey),
        );
        await tester.pump();
        expect(sendCalls, 2);

        nextCompleter.complete(true);
        await tester.pumpAndSettle();
        expect(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayKey),
          findsNothing,
        );
        expect(find.text('Comment'), findsOneWidget);
        expect(find.text('3 comments'), findsNothing);
        expect(tester.takeException(), isNull);
      },
    );
  });

  group('TerminalPage Dev Preview host integration', () {
    testWidgets(
      'pushes a full-screen MaterialPageRoute, floats into TerminalFloatingDock alongside file cards, restores reusing bridge and queued comments, and dismisses cleanly',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(TrackableTerminalSession()),
        );
        addTearDown(workspace.dispose);
        final sessionController = workspace.open(
          buildHost('workstation-a').copyWith(name: 'workstation-a'),
        );

        final fileId = TerminalFloatingItem.idFor('/workspace/README.md');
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

        final createdBridges = <_FakeDevPreviewBridge>[];
        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(
                FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true),
              ),
              onOpenBrowserUrl: (_) {},
              devPreviewBridgeFactory:
                  ({
                    required String initialUrl,
                    required ValueChanged<String>? onUrlChanged,
                  }) {
                    final bridge = _FakeDevPreviewBridge(
                      initialUrl: initialUrl,
                      onUrlChanged: onUrlChanged,
                    );
                    createdBridges.add(bridge);
                    return bridge;
                  },
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        // Open Dev Preview via loopback URL tap.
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
        expect(find.text('workstation-a.tunn:5174'), findsOneWidget);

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
        expect(find.text('HMR'), findsOneWidget);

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

        // Float again, expand the edge handle, and dismiss the Dev Preview PiP
        // card -> bridge disposed, file card preserved.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.pumpAndSettle();
        expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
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
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(TrackableTerminalSession()),
        );
        addTearDown(workspace.dispose);
        final sessionController = workspace.open(
          buildHost('workstation-a').copyWith(name: 'workstation-a'),
        );

        final createdBridges = <_FakeDevPreviewBridge>[];
        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(
                FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true),
              ),
              onOpenBrowserUrl: (_) {},
              devPreviewBridgeFactory:
                  ({
                    required String initialUrl,
                    required ValueChanged<String>? onUrlChanged,
                  }) {
                    final bridge = _FakeDevPreviewBridge(
                      initialUrl: initialUrl,
                      onUrlChanged: onUrlChanged,
                    );
                    createdBridges.add(bridge);
                    return bridge;
                  },
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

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

        expect(find.byType(TerminalDevPreviewPage), findsOneWidget);
        expect(createdBridges.single.disposeCount, 0);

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
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(TrackableTerminalSession()),
        );
        addTearDown(workspace.dispose);
        final sessionController = workspace.open(
          buildHost('workstation-a').copyWith(name: 'workstation-a'),
        );

        final createdBridges = <_FakeDevPreviewBridge>[];
        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(
                FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true),
              ),
              onOpenBrowserUrl: (_) {},
              devPreviewBridgeFactory:
                  ({
                    required String initialUrl,
                    required ValueChanged<String>? onUrlChanged,
                  }) {
                    final bridge = _FakeDevPreviewBridge(
                      initialUrl: initialUrl,
                      onUrlChanged: onUrlChanged,
                    );
                    createdBridges.add(bridge);
                    return bridge;
                  },
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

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

  group('TerminalDevPreviewBridge helpers & scripts', () {
    test(
      'parseDevPreviewSelectionJson handles null, empty, and invalid inputs',
      () {
        expect(
          parseDevPreviewSelectionJson(
            null,
            defaultKind: TerminalDevPreviewCommentTargetKind.text,
          ),
          isNull,
        );
        expect(
          parseDevPreviewSelectionJson(
            '   ',
            defaultKind: TerminalDevPreviewCommentTargetKind.text,
          ),
          isNull,
        );
        expect(
          parseDevPreviewSelectionJson(
            'null',
            defaultKind: TerminalDevPreviewCommentTargetKind.text,
          ),
          isNull,
        );
        expect(
          parseDevPreviewSelectionJson(
            '{not-json',
            defaultKind: TerminalDevPreviewCommentTargetKind.text,
          ),
          isNull,
        );
        expect(
          parseDevPreviewSelectionJson(
            '{"selectedText": "   ", "selector": "h1"}',
            defaultKind: TerminalDevPreviewCommentTargetKind.text,
          ),
          isNull,
        );
      },
    );

    test('parseDevPreviewSelectionJson parses text and element payloads', () {
      final textSelection = parseDevPreviewSelectionJson(
        jsonEncode(<String, Object?>{
          'selectedText': '  ACTIVE TUNNELS  ',
          'selector': 'div.kpi > span.label',
          'targetKind': 'text',
        }),
        defaultKind: TerminalDevPreviewCommentTargetKind.element,
      );
      expect(
        textSelection,
        const TerminalDevPreviewSelection(
          selectedText: 'ACTIVE TUNNELS',
          selector: 'div.kpi > span.label',
          targetKind: TerminalDevPreviewCommentTargetKind.text,
        ),
      );

      final elementSelection = parseDevPreviewSelectionJson(
        jsonEncode(<String, Object?>{
          'selectedText': '<button> Deploy',
          'selector': 'button#deploy-btn',
          'targetKind': 'element',
        }),
        defaultKind: TerminalDevPreviewCommentTargetKind.text,
      );
      expect(
        elementSelection,
        const TerminalDevPreviewSelection(
          selectedText: '<button> Deploy',
          selector: 'button#deploy-btn',
          targetKind: TerminalDevPreviewCommentTargetKind.element,
        ),
      );
    });

    test(
      'parseDevPreviewSelectionJson handles double-encoded JSON and defaults',
      () {
        final inner = jsonEncode(<String, Object?>{
          'selectedText': 'Header title',
          'selector': '',
        });
        final doubleEncoded = jsonEncode(inner);

        final parsed = parseDevPreviewSelectionJson(
          doubleEncoded,
          defaultKind: TerminalDevPreviewCommentTargetKind.element,
        );
        expect(
          parsed,
          const TerminalDevPreviewSelection(
            selectedText: 'Header title',
            selector: 'document',
            targetKind: TerminalDevPreviewCommentTargetKind.element,
          ),
        );
      },
    );

    test('JS script constants are non-empty self-invoking functions', () {
      for (final script in const <String>[
        devPreviewReadSelectionJs,
        devPreviewEnableElementPickerJs,
        devPreviewDisableElementPickerJs,
        devPreviewConsumePickedElementJs,
      ]) {
        expect(script.trim(), startsWith('(function ()'));
        expect(script.trim(), endsWith('})();'));
      }
    });
  });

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
  });

  group('TerminalDevPreviewOverlay live bridge integration', () {
    testWidgets(
      'uses bridge.buildView, reload, readTextSelection, element picker polling, and cleans up on dispose',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        final bridge = _FakeDevPreviewBridge(
          initialUrl: 'http://workstation-a.tunn:5173/dashboard',
        );
        bridge.nextTextSelection = const TerminalDevPreviewSelection(
          selectedText: 'Deploy now',
          selector: 'button#deploy',
          targetKind: TerminalDevPreviewCommentTargetKind.text,
        );

        var reloadCallbackCount = 0;

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: mockTerminalDevPreviewSession(),
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              bridge: bridge,
              onReload: () => reloadCallbackCount++,
            ),
          ),
        );

        expect(find.byKey(_FakeDevPreviewBridge.viewKey), findsOneWidget);
        expect(find.text('tunn.sh · Node Telemetry'), findsNothing);

        // Reload invokes bridge.reload() and onReload.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.reloadButtonKey));
        await tester.pump();
        expect(bridge.reloadCount, 1);
        expect(reloadCallbackCount, 1);

        // Comment reads text selection from bridge.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.commentButtonKey),
        );
        await tester.pumpAndSettle();
        expect(find.text('"Deploy now"'), findsOneWidget);
        expect(find.text('button#deploy'), findsOneWidget);

        // Cancel draft, clear selection, and verify page fallback.
        await tester.tap(find.text('Cancel'));
        await tester.pumpAndSettle();
        bridge.nextTextSelection = null;
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.commentButtonKey),
        );
        await tester.pumpAndSettle();
        expect(find.text('"/dashboard"'), findsOneWidget);
        expect(
          find.text('http://workstation-a.tunn:5173/dashboard'),
          findsOneWidget,
        );
        await tester.tap(find.text('Cancel'));
        await tester.pumpAndSettle();

        // Enable Element Picker -> polls bridge -> opens element draft -> disables picker.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.elementPickerButtonKey),
        );
        await tester.pump();
        expect(bridge.pickerHistory, [true]);

        bridge.nextPickedElement = const TerminalDevPreviewSelection(
          selectedText: '<header> Nav',
          selector: 'header.top-nav',
          targetKind: TerminalDevPreviewCommentTargetKind.element,
        );
        await tester.pump(const Duration(milliseconds: 220));
        await tester.pumpAndSettle();

        expect(bridge.pickerHistory, [true, false]);
        expect(find.text('<header> Nav'), findsOneWidget);
        expect(find.text('header.top-nav'), findsOneWidget);

        // Re-enable picker and dispose widget to verify clean teardown.
        await tester.tap(find.text('Cancel'));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.elementPickerButtonKey),
        );
        await tester.pump();
        expect(bridge.pickerHistory, [true, false, true]);

        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pump();
        expect(bridge.pickerHistory, [true, false, true, false]);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'tapping Float stops element picker polling and disables picker in bridge',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        final bridge = _FakeDevPreviewBridge(
          initialUrl: 'http://workstation-a.tunn:5173/dashboard',
        );
        var floatCount = 0;

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: mockTerminalDevPreviewSession(),
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              bridge: bridge,
              onFloat: () => floatCount++,
            ),
          ),
        );

        // Enable element picker and verify polling starts.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.elementPickerButtonKey),
        );
        await tester.pump();
        expect(bridge.pickerHistory, [true]);

        await tester.pump(const Duration(milliseconds: 220));
        final pollsBeforeFloat = bridge.consumePickedCount;
        expect(pollsBeforeFloat, greaterThan(0));

        // Tap Float -> picker disables in bridge and polling stops.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.pump();
        expect(floatCount, 1);
        expect(bridge.pickerHistory, [true, false]);

        await tester.pump(const Duration(milliseconds: 500));
        expect(bridge.consumePickedCount, pollsBeforeFloat);
        expect(tester.takeException(), isNull);
      },
    );
  });

  group('TerminalPage Dev Preview end-to-end wiring', () {
    testWidgets(
      'loopback URL opens Dev Preview route, floats into #756 dock with snapshot, restores, and sends SFTP screenshot prompt',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final terminalSession = TrackableTerminalSession();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(terminalSession),
        );
        addTearDown(workspace.dispose);
        final controller = workspace.open(
          buildHost('box').copyWith(name: 'box'),
        );

        final fakeSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final createdBridges = <_FakeDevPreviewBridge>[];
        final fakePng = Uint8List.fromList(<int>[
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

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(fakeSftp),
              onOpenBrowserUrl: (_) {},
              devPreviewBridgeFactory:
                  ({
                    required String initialUrl,
                    required ValueChanged<String>? onUrlChanged,
                  }) {
                    final bridge = _FakeDevPreviewBridge(
                      initialUrl: initialUrl,
                      onUrlChanged: onUrlChanged,
                      snapshotBytes: fakePng,
                    );
                    createdBridges.add(bridge);
                    return bridge;
                  },
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        // Emit a loopback dev server URL in the terminal and tap it.
        controller.writeTerminal(
          'VITE ready at http://localhost:5173/dashboard\r\n',
        );
        await tester.pump();

        final view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        view.onTapUp!(
          TapUpDetails(kind: PointerDeviceKind.touch),
          const VtCellOffset(20, 0),
        );
        await tester.pumpAndSettle();

        // Sheet shows "Preview" instead of "Open in Browser".
        expect(find.text('Preview'), findsOneWidget);
        expect(find.text('Open in Browser'), findsNothing);

        await tester.tap(find.text('Preview'));
        await tester.pumpAndSettle();

        expect(createdBridges.length, 1);
        expect(
          createdBridges.single.initialUrl,
          'http://box.tunn:5173/dashboard',
        );
        expect(find.byKey(_FakeDevPreviewBridge.viewKey), findsOneWidget);
        expect(find.text('box.tunn:5173'), findsOneWidget);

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
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final terminalSession = TrackableTerminalSession();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(terminalSession),
        );
        addTearDown(workspace.dispose);
        final controller = workspace.open(
          buildHost('box').copyWith(name: 'box'),
        );

        final fakePng = Uint8List.fromList(<int>[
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

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: ThrowingSftpRepository(),
              onOpenBrowserUrl: (_) {},
              devPreviewBridgeFactory:
                  ({
                    required String initialUrl,
                    required ValueChanged<String>? onUrlChanged,
                  }) => _FakeDevPreviewBridge(
                    initialUrl: initialUrl,
                    onUrlChanged: onUrlChanged,
                    snapshotBytes: fakePng,
                  ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        controller.writeTerminal('VITE http://localhost:5173/dashboard\r\n');
        await tester.pump();
        final view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        view.onTapUp!(
          TapUpDetails(kind: PointerDeviceKind.touch),
          const VtCellOffset(12, 0),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Preview'));
        await tester.pumpAndSettle();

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
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(TrackableTerminalSession()),
        );
        addTearDown(workspace.dispose);
        final sessionA = workspace.open(
          buildHost('node-a').copyWith(name: 'node-a'),
        );
        final sessionB = workspace.open(
          buildHost('node-b').copyWith(name: 'node-b'),
        );
        workspace.activate(sessionA);

        final screenshotController = StreamController<void>.broadcast();
        addTearDown(screenshotController.close);

        final createdBridges = <_FakeDevPreviewBridge>[];
        final fakePng = Uint8List.fromList(<int>[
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

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(
                FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true),
              ),
              onOpenBrowserUrl: (_) {},
              screenshotEvents: screenshotController.stream,
              devPreviewBridgeFactory:
                  ({
                    required String initialUrl,
                    required ValueChanged<String>? onUrlChanged,
                  }) {
                    final bridge = _FakeDevPreviewBridge(
                      initialUrl: initialUrl,
                      onUrlChanged: onUrlChanged,
                      snapshotBytes: fakePng,
                    );
                    createdBridges.add(bridge);
                    return bridge;
                  },
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        // Open Dev Preview on node A.
        sessionA.writeTerminal('VITE http://localhost:5173/dashboard\r\n');
        await tester.pump();
        final view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        view.onTapUp!(
          TapUpDetails(kind: PointerDeviceKind.touch),
          const VtCellOffset(12, 0),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Preview'));
        await tester.pumpAndSettle();

        expect(createdBridges.length, 1);
        final bridgeA = createdBridges.single;

        // Switch active terminal session to node B while node A's Dev Preview
        // route remains open.
        workspace.activate(sessionB);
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
      'restoring a floated Dev Preview and pressing Back keeps it floated and bridge alive; explicit close disposes it',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final terminalSession = TrackableTerminalSession();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(terminalSession),
        );
        addTearDown(workspace.dispose);
        final controller = workspace.open(
          buildHost('box').copyWith(name: 'box'),
        );

        final createdBridges = <_FakeDevPreviewBridge>[];
        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
              onOpenBrowserUrl: (_) {},
              devPreviewBridgeFactory:
                  ({
                    required String initialUrl,
                    required ValueChanged<String>? onUrlChanged,
                  }) {
                    final bridge = _FakeDevPreviewBridge(
                      initialUrl: initialUrl,
                      onUrlChanged: onUrlChanged,
                    );
                    createdBridges.add(bridge);
                    return bridge;
                  },
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        // Open Dev Preview via terminal URL tap.
        controller.writeTerminal(
          'VITE ready at http://localhost:5173/dashboard\r\n',
        );
        await tester.pump();
        final view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        view.onTapUp!(
          TapUpDetails(kind: PointerDeviceKind.touch),
          const VtCellOffset(20, 0),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Preview'));
        await tester.pumpAndSettle();

        expect(createdBridges, hasLength(1));
        final bridge = createdBridges.single;

        // Float Dev Preview into dock.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalDevPreviewPage), findsNothing);
        expect(bridge.disposeCount, 0);

        // Expand dock and restore Dev Preview.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        final previewId = TerminalFloatingItem.idForDevPreview('box.tunn:5173');
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(previewId)),
        );
        await tester.pumpAndSettle();
        expect(find.byType(TerminalDevPreviewPage), findsOneWidget);

        // Navigate to a new path while restored, then press Back.
        bridge.onUrlChanged?.call('http://box.tunn:5173/settings');
        await tester.pump();
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.backButtonKey));
        await tester.pumpAndSettle();

        // Back must NOT remove the floated Dev Preview or dispose its bridge.
        expect(find.byType(TerminalDevPreviewPage), findsNothing);
        expect(bridge.disposeCount, 0);
        expect(workspace.floatingWindows.itemsForNode('box'), hasLength(1));
        expect(
          workspace.floatingWindows.itemsForNode('box').single.previewUrl,
          'http://box.tunn:5173/settings',
        );
        expect(workspace.floatingWindows.tucked, isTrue);
        expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);

        // Explicitly close via card X button -> removes item & disposes bridge.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardCloseKeyFor(previewId)),
        );
        await tester.pumpAndSettle();

        expect(workspace.floatingWindows.hasItemsForNode('box'), isFalse);
        expect(bridge.disposeCount, 1);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'opening a non-floated Dev Preview and pressing Back closes and disposes the bridge',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final terminalSession = TrackableTerminalSession();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(terminalSession),
        );
        addTearDown(workspace.dispose);
        final controller = workspace.open(
          buildHost('box').copyWith(name: 'box'),
        );

        final createdBridges = <_FakeDevPreviewBridge>[];
        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
              onOpenBrowserUrl: (_) {},
              devPreviewBridgeFactory:
                  ({
                    required String initialUrl,
                    required ValueChanged<String>? onUrlChanged,
                  }) {
                    final bridge = _FakeDevPreviewBridge(
                      initialUrl: initialUrl,
                      onUrlChanged: onUrlChanged,
                    );
                    createdBridges.add(bridge);
                    return bridge;
                  },
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        // Open Dev Preview directly without floating it.
        controller.writeTerminal(
          'VITE ready at http://localhost:5173/dashboard\r\n',
        );
        await tester.pump();
        final view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        view.onTapUp!(
          TapUpDetails(kind: PointerDeviceKind.touch),
          const VtCellOffset(20, 0),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Preview'));
        await tester.pumpAndSettle();

        expect(createdBridges, hasLength(1));
        expect(workspace.floatingWindows.hasItemsForNode('box'), isFalse);

        // Press Back -> non-floated preview closes and disposes bridge.
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.backButtonKey));
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDevPreviewPage), findsNothing);
        expect(createdBridges.single.disposeCount, 1);
        expect(workspace.floatingWindows.hasItemsForNode('box'), isFalse);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'restoring a floated Dev Preview with no live bridge recreates bridge and keeps it floated on Back',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(TrackableTerminalSession()),
        );
        addTearDown(workspace.dispose);
        workspace.open(buildHost('box').copyWith(name: 'box'));

        final previewId = TerminalFloatingItem.idForDevPreview('box.tunn:5173');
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

        final createdBridges = <_FakeDevPreviewBridge>[];
        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
              onOpenBrowserUrl: (_) {},
              devPreviewBridgeFactory:
                  ({
                    required String initialUrl,
                    required ValueChanged<String>? onUrlChanged,
                  }) {
                    final bridge = _FakeDevPreviewBridge(
                      initialUrl: initialUrl,
                      onUrlChanged: onUrlChanged,
                    );
                    createdBridges.add(bridge);
                    return bridge;
                  },
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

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
  });
}

class _FakeDevPreviewBridge implements TerminalDevPreviewWebViewBridge {
  _FakeDevPreviewBridge({
    required this.initialUrl,
    this.onUrlChanged,
    this.snapshotBytes,
  });

  static const Key viewKey = Key('fake_dev_preview_bridge_view');

  final String initialUrl;
  final ValueChanged<String>? onUrlChanged;
  final Uint8List? snapshotBytes;

  final List<String> loadedUrls = <String>[];
  final List<bool> pickerHistory = <bool>[];
  int reloadCount = 0;
  int disposeCount = 0;
  int consumePickedCount = 0;
  int takeSnapshotCount = 0;
  TerminalDevPreviewSelection? nextTextSelection;
  TerminalDevPreviewSelection? nextPickedElement;

  @override
  Widget buildView(BuildContext context) {
    return ColoredBox(
      key: viewKey,
      color: const Color(0xFF101418),
      child: Center(child: Text('Live WebView: $initialUrl')),
    );
  }

  @override
  Future<void> loadUrl(String url) async {
    loadedUrls.add(url);
  }

  @override
  Future<void> reload() async {
    reloadCount++;
  }

  @override
  Future<Uint8List?> takeSnapshot() async {
    takeSnapshotCount++;
    return snapshotBytes;
  }

  @override
  Future<TerminalDevPreviewSelection?> readTextSelection() async =>
      nextTextSelection;

  @override
  Future<void> setElementPickerEnabled(bool enabled) async {
    pickerHistory.add(enabled);
  }

  @override
  Future<TerminalDevPreviewSelection?> consumePickedElement() async {
    consumePickedCount++;
    final picked = nextPickedElement;
    nextPickedElement = null;
    return picked;
  }

  @override
  Future<void> dispose() async {
    disposeCount++;
  }
}
