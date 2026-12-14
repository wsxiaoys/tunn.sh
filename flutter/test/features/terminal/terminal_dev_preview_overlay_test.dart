import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_dev_preview_overlay.dart';

import 'terminal_dev_preview_test_support.dart';

void main() {
  group('TerminalDevPreviewOverlay', () {
    testWidgets(
      'renders at 390x844 in dark mode and fires top-bar action callbacks',
      (tester) async {
        var reloadCount = 0;
        var bookmarkCount = 0;
        var floatCount = 0;
        var closeCount = 0;

        await pumpDevPreviewOverlay(
          tester,
          previewBody: const Center(child: Text('Preview content')),
          onReload: () => reloadCount++,
          onBookmark: () => bookmarkCount++,
          onFloat: () => floatCount++,
          onClose: () => closeCount++,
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
        expect(
          find.descendant(
            of: find.byKey(TerminalDevPreviewOverlay.pillKey),
            matching: find.text('workstation-a:5173'),
          ),
          findsOneWidget,
        );
        expect(find.text('Preview content'), findsOneWidget);
        expect(
          find.byKey(TerminalDevPreviewOverlay.commentButtonKey),
          findsOneWidget,
        );
        expect(find.text('Comment'), findsOneWidget);
        expect(find.text('Annotate'), findsNothing);

        await tester.tap(find.byKey(TerminalDevPreviewOverlay.reloadButtonKey));
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.bookmarkButtonKey),
        );
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.backButtonKey));
        await tester.pump();

        expect(reloadCount, 1);
        expect(bookmarkCount, 1);
        expect(floatCount, 1);
        expect(closeCount, 1);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'default mode: tapping preview does not open comment popover; Comment opens text flow -> tray -> Send 1 to agent at 390x844',
      (tester) async {
        List<TerminalDevPreviewComment>? sentComments;
        final bridge =
            FakeDevPreviewBridge(
                initialUrl: 'http://workstation-a.tunn:5173/dashboard',
              )
              ..nextTextSelection = const TerminalDevPreviewSelection(
                selectedText: 'P95 LATENCY',
                selector: '.kpi-card[data-metric="p95"] .label',
                targetKind: TerminalDevPreviewCommentTargetKind.text,
              );

        await pumpDevPreviewOverlay(
          tester,
          bridge: bridge,
          onSendComments: (comments, {summary}) {
            sentComments = comments;
            return true;
          },
        );

        // Normal tap on preview view does NOT open an element comment popover.
        await tester.tap(find.byKey(FakeDevPreviewBridge.viewKey));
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
      'explicit Element Picker mode: toggle picker -> bridge consumePickedElement -> element comment sent at 390x844',
      (tester) async {
        List<TerminalDevPreviewComment>? sentComments;
        final bridge = FakeDevPreviewBridge(
          initialUrl: 'http://workstation-a.tunn:5173/dashboard',
        );

        await pumpDevPreviewOverlay(
          tester,
          bridge: bridge,
          onSendComments: (comments, {summary}) {
            sentComments = comments;
            return true;
          },
        );

        // Activate Element Picker mode explicitly.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.elementPickerButtonKey),
        );
        await tester.pump();

        expect(find.text('Select an element to comment'), findsOneWidget);
        expect(bridge.pickerHistory, <bool>[true]);

        // Simulate picking an element in the WebView bridge.
        bridge.nextPickedElement = const TerminalDevPreviewSelection(
          selectedText: '<LatencyChart />',
          selector: 'section.latency-chart',
          targetKind: TerminalDevPreviewCommentTargetKind.element,
        );
        await tester.pump(const Duration(milliseconds: 220));
        await tester.pumpAndSettle();

        expect(find.text('Select an element to comment'), findsNothing);
        expect(bridge.pickerHistory, <bool>[true, false]);
        expect(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentPopoverKey),
          findsOneWidget,
        );
        expect(find.text('<LatencyChart />'), findsOneWidget);
        expect(find.text('section.latency-chart'), findsOneWidget);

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
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'multi-comment review tray displays Text, Element, and Screenshot items, supports delete and send at 390x844',
      (tester) async {
        List<TerminalDevPreviewComment>? sentComments;

        await pumpDevPreviewOverlay(
          tester,
          initialComments: mockTerminalDevPreviewComments(),
          onSendComments: (comments, {summary}) {
            sentComments = comments;
            return true;
          },
        );

        expect(find.text('3 comments'), findsOneWidget);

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
        await pumpDevPreviewOverlay(tester, brightness: Brightness.light);

        expect(find.byKey(TerminalDevPreviewOverlay.pillKey), findsOneWidget);
        expect(
          find.byKey(TerminalDevPreviewOverlay.commentButtonKey),
          findsOneWidget,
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
      'preview control flags render element picker hint and open tray cleanly at 390x844',
      (tester) async {
        await pumpDevPreviewOverlay(
          tester,
          initialElementPickerActive: true,
        );

        expect(find.text('Select an element to comment'), findsOneWidget);
        expect(tester.takeException(), isNull);

        await pumpDevPreviewOverlay(
          tester,
          key: const ValueKey('tray_open'),
          initialComments: mockTerminalDevPreviewComments(),
          initialCommentsTrayOpen: true,
          setPhoneViewport: false,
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
        List<TerminalDevPreviewComment>? sentComments;
        final existing = <TerminalDevPreviewComment>[
          mockTerminalDevPreviewComments().first,
        ];

        await pumpDevPreviewOverlay(
          tester,
          initialComments: existing,
          initialInlineDraft: const TerminalDevPreviewInlineDraft(
            selectedText: 'P95 LATENCY',
            selector: '.kpi-card[data-metric="p95"] .label',
            initialText: 'Change to "P95 Delay"',
          ),
          onSendComments: (comments, {summary}) {
            sentComments = comments;
            return true;
          },
        );

        expect(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentPopoverKey),
          findsOneWidget,
        );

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
        var sendCalls = 0;
        var nextCompleter = Completer<bool>();

        await pumpDevPreviewOverlay(
          tester,
          initialComments: mockTerminalDevPreviewComments(),
          initialCommentsTrayOpen: true,
          onSendComments: (_, {summary}) {
            sendCalls++;
            return nextCompleter.future;
          },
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

  group('TerminalDevPreviewOverlay live bridge integration', () {
    testWidgets(
      'uses bridge.buildView, reload, readTextSelection, element picker polling, and cleans up on dispose',
      (tester) async {
        final bridge = FakeDevPreviewBridge(
          initialUrl: 'http://workstation-a.tunn:5173/dashboard',
        );
        bridge.nextTextSelection = const TerminalDevPreviewSelection(
          selectedText: 'Deploy now',
          selector: 'button#deploy',
          targetKind: TerminalDevPreviewCommentTargetKind.text,
        );

        var reloadCallbackCount = 0;

        await pumpDevPreviewOverlay(
          tester,
          bridge: bridge,
          onReload: () => reloadCallbackCount++,
        );

        expect(find.byKey(FakeDevPreviewBridge.viewKey), findsOneWidget);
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
        final bridge = FakeDevPreviewBridge(
          initialUrl: 'http://workstation-a.tunn:5173/dashboard',
        );
        var floatCount = 0;

        await pumpDevPreviewOverlay(
          tester,
          bridge: bridge,
          onFloat: () => floatCount++,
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
}
