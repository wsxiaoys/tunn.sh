import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_inline_comments.dart';

void main() {
  const sampleComment = TerminalInlineComment(
    id: 'c1',
    kind: TerminalInlineCommentKind.line,
    targetLabel: 'lib/main.dart:12',
    anchor: 'lib/main.dart',
    comment: 'Check null safety here',
    lineNumber: 12,
  );
  const sampleDraft = TerminalInlineCommentDraft(
    kind: TerminalInlineCommentKind.line,
    targetLabel: 'lib/main.dart:15',
    anchor: 'lib/main.dart',
    lineNumber: 15,
  );

  const testKeys = TerminalInlineCommentsOverlayKeys(
    trayTriggerKey: ValueKey('overlay-trigger'),
    trayKey: ValueKey('overlay-tray'),
    summaryFieldKey: ValueKey('overlay-summary'),
    traySendButtonKey: ValueKey('overlay-tray-send'),
    clearAllKey: ValueKey('overlay-clear'),
    popoverKey: ValueKey('overlay-popover'),
    inputKey: ValueKey('overlay-input'),
    submitKey: ValueKey('overlay-submit'),
    popoverSendButtonKey: ValueKey('overlay-popover-send'),
  );

  testWidgets('renders tray trigger and invokes onOpenTray when tapped', (
    tester,
  ) async {
    final commentController = TextEditingController();
    final summaryController = TextEditingController();
    addTearDown(() {
      commentController.dispose();
      summaryController.dispose();
    });
    var opened = 0;

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) => Stack(
              fit: StackFit.expand,
              children: [
                const SizedBox.expand(),
                ...buildTerminalInlineCommentsOverlayLayers(
                  context: context,
                  comments: const [sampleComment],
                  activeDraft: null,
                  showTray: false,
                  sending: false,
                  palette: AppPalette.tunn,
                  brightness: Brightness.dark,
                  commentController: commentController,
                  summaryController: summaryController,
                  showTrayTrigger: true,
                  onOpenTray: () => opened += 1,
                  onCloseTray: () {},
                  onRemoveComment: (_) {},
                  onEditComment: (_) {},
                  onClearAll: () {},
                  onSendComments: () {},
                  onCancelDraft: () {},
                  onSaveComment: () {},
                  onSendDraftToAgent: () {},
                  keys: testKeys,
                ),
              ],
            ),
          ),
        ),
      ),
    );

    expect(find.byKey(const ValueKey('overlay-trigger')), findsOneWidget);
    await tester.tap(find.byKey(const ValueKey('overlay-trigger')));
    expect(opened, 1);
  });

  testWidgets('renders tray and dismisses via scrim tap', (tester) async {
    final commentController = TextEditingController();
    final summaryController = TextEditingController();
    addTearDown(() {
      commentController.dispose();
      summaryController.dispose();
    });
    var closed = 0;
    var sent = 0;

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) => Stack(
              fit: StackFit.expand,
              children: [
                const SizedBox.expand(),
                ...buildTerminalInlineCommentsOverlayLayers(
                  context: context,
                  comments: const [sampleComment],
                  activeDraft: null,
                  showTray: true,
                  sending: false,
                  palette: AppPalette.tunn,
                  brightness: Brightness.dark,
                  commentController: commentController,
                  summaryController: summaryController,
                  onCloseTray: () => closed += 1,
                  onRemoveComment: (_) {},
                  onEditComment: (_) {},
                  onClearAll: () {},
                  onSendComments: () => sent += 1,
                  onCancelDraft: () {},
                  onSaveComment: () {},
                  onSendDraftToAgent: () {},
                  keys: testKeys,
                ),
              ],
            ),
          ),
        ),
      ),
    );

    expect(find.byKey(const ValueKey('overlay-tray')), findsOneWidget);
    await tester.tap(find.byKey(const ValueKey('overlay-tray-send')));
    expect(sent, 1);

    // Tap near top of screen (scrim area above the bottom tray).
    await tester.tapAt(const Offset(20, 20));
    expect(closed, 1);
  });

  testWidgets(
    'renders popover with optional SafeArea wrapper and distinct send key',
    (tester) async {
      final commentController = TextEditingController();
      final summaryController = TextEditingController();
      addTearDown(() {
        commentController.dispose();
        summaryController.dispose();
      });
      var cancelled = 0;
      var sentDraft = 0;

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: Builder(
              builder: (context) => Stack(
                fit: StackFit.expand,
                children: [
                  const SizedBox.expand(),
                  ...buildTerminalInlineCommentsOverlayLayers(
                    context: context,
                    comments: const [],
                    activeDraft: sampleDraft,
                    showTray: false,
                    sending: false,
                    palette: AppPalette.tunn,
                    brightness: Brightness.light,
                    commentController: commentController,
                    summaryController: summaryController,
                    wrapPopoverInSafeArea: true,
                    onCloseTray: () {},
                    onRemoveComment: (_) {},
                    onEditComment: (_) {},
                    onClearAll: () {},
                    onSendComments: () {},
                    onCancelDraft: () => cancelled += 1,
                    onSaveComment: () {},
                    onSendDraftToAgent: () => sentDraft += 1,
                    keys: testKeys,
                  ),
                ],
              ),
            ),
          ),
        ),
      );

      expect(find.byKey(const ValueKey('overlay-popover')), findsOneWidget);
      expect(
        find.ancestor(
          of: find.byKey(const ValueKey('overlay-popover')),
          matching: find.byType(SafeArea),
        ),
        findsOneWidget,
      );

      await tester.tap(find.byKey(const ValueKey('overlay-popover-send')));
      expect(sentDraft, 1);

      await tester.tapAt(const Offset(20, 20));
      expect(cancelled, 1);
    },
  );
}
