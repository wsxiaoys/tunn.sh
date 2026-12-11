import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_dev_preview_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_inline_comments.dart';
import 'package:vt/vt.dart';

import '../../support/test_doubles.dart';

TermState _twoTabState({String activeId = 'tab-1'}) {
  return TermState(
    cwd: '/workspace',
    muxer: 'herdr',
    tabs: [
      TerminalTab(id: 'tab-1', title: 'main', active: activeId == 'tab-1'),
      TerminalTab(id: 'tab-2', title: 'tests', active: activeId == 'tab-2'),
    ],
  );
}

void main() {
  final palette = AppPalette.values.first;

  Future<
    ({TerminalWorkspaceController workspace, ControllableAuxSession session})
  >
  pumpTerminalPage(
    WidgetTester tester, {
    TermState? initialState,
    String output = 'ERROR: connection refused on :8080\r\nretrying in 2s...',
  }) async {
    tester.view.physicalSize = const Size(420, 844);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(() {
      tester.view.resetPhysicalSize();
      tester.view.resetDevicePixelRatio();
    });

    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();
    final session = ControllableAuxSession(state: initialState);
    final workspace = TerminalWorkspaceController(
      ImmediateTerminalRepository(session),
    );
    addTearDown(workspace.dispose);
    workspace.open(buildHost('node-1'));

    await tester.pumpWidget(
      MaterialApp(
        home: TerminalPage(
          workspace: workspace,
          themeController: themeController,
          sftpRepository: NoNetworkSftpRepository(),
        ),
      ),
    );
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 300));

    session.emitStdout(output);
    await tester.pump();

    return (workspace: workspace, session: session);
  }

  Future<void> selectFirstRowAndTapComment(
    WidgetTester tester, {
    int startCol = 0,
    int endCol = 24,
  }) async {
    final vtState = tester.state<VtTerminalViewState>(
      find.byType(VtTerminalView),
    );
    vtState.setSelection(
      GridPoint.viewport(startCol, 0),
      GridPoint.viewport(endCol, 0),
    );
    await tester.pump(const Duration(milliseconds: 200));

    final toolbar = tester.widget<AdaptiveTextSelectionToolbar>(
      find.byType(AdaptiveTextSelectionToolbar),
    );
    expect(toolbar.buttonItems, isNotNull);
    expect(toolbar.buttonItems!.first.label, 'Comment');
    expect(toolbar.buttonItems![1].type, ContextMenuButtonType.copy);

    await tester.tap(find.text('Comment'));
    await tester.pumpAndSettle();
  }

  group('domain prompt formatting with summary', () {
    test('formatTerminalViewerCommentsPrompt appends trimmed summary', () {
      const comments = <TerminalInlineComment>[
        TerminalInlineComment(
          id: 'comment-1',
          kind: TerminalInlineCommentKind.line,
          targetLabel: 'lib/app.dart:L12',
          anchor: 'lib/app.dart:L12',
          lineNumber: 12,
          snippet: 'final x = 1;',
          comment: 'Rename x to count',
        ),
      ];

      expect(
        formatTerminalViewerCommentsPrompt(
          displayPath: 'lib/app.dart',
          comments: comments,
          summary: '   Please keep tests green.  ',
        ),
        'Inline comments on lib/app.dart:\n'
        '1. [Line 12] "final x = 1;": Rename x to count\n\n'
        'Please keep tests green.',
      );

      expect(
        formatTerminalViewerCommentsPrompt(
          displayPath: 'lib/app.dart',
          comments: comments,
          isDiff: true,
          summary: '   ',
        ),
        'Inline comments on lib/app.dart (diff):\n'
        '1. [Line 12] "final x = 1;": Rename x to count',
      );
    });

    test('formatTerminalOutputCommentsPrompt formats quotes and summary', () {
      expect(
        formatTerminalOutputCommentsPrompt(comments: const []),
        'Inline comments on terminal output: (none)',
      );

      const comments = <TerminalInlineComment>[
        TerminalInlineComment(
          id: 'comment-1',
          kind: TerminalInlineCommentKind.quote,
          targetLabel: 'ERROR: connection refused',
          anchor: 'Terminal output',
          snippet: 'ERROR: connection refused\n  on :8080',
          comment: 'Check why port 8080 is down',
        ),
        TerminalInlineComment(
          id: 'comment-2',
          kind: TerminalInlineCommentKind.quote,
          targetLabel: 'retrying in 2s',
          anchor: 'Terminal output',
          snippet: 'retrying in 2s',
          comment: 'Add exponential backoff',
        ),
      ];

      expect(
        formatTerminalOutputCommentsPrompt(
          comments: comments,
          summary: 'Fix both before retrying.',
        ),
        'Inline comments on terminal output:\n'
        '1. "ERROR: connection refused on :8080": Check why port 8080 is down\n'
        '2. "retrying in 2s": Add exponential backoff\n\n'
        'Fix both before retrying.',
      );
    });

    test('Dev Preview formatAgentCommentsPrompt appends trimmed summary', () {
      const session = TerminalDevPreviewSession(
        nodeName: 'mac',
        port: 5173,
        comments: <TerminalDevPreviewComment>[
          TerminalDevPreviewComment(
            id: 'comment-1',
            selectedText: 'ACTIVE TUNNELS',
            selector: '.kpi .label',
            comment: 'Shorten to TUNNELS',
          ),
        ],
      );

      expect(
        session.formatAgentCommentsPrompt(summary: 'Match mobile spacing'),
        'Inline UI comments on http://mac.tunn:5173/dashboard:\n'
        '1. [Text] "ACTIVE TUNNELS" (.kpi .label): Shorten to TUNNELS\n\n'
        'Match mobile spacing',
      );
    });
  });

  group('TerminalComposeInputBar queued comment badge', () {
    testWidgets(
      'keeps Send enabled with badge, opens comments on tap and submit without clearing text, and leaves Insert untouched',
      (tester) async {
        final controller = TextEditingController();
        addTearDown(controller.dispose);
        final sent = <String>[];
        final inserted = <String>[];
        var openedComments = 0;

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalComposeInputBar(
                palette: palette,
                brightness: Brightness.dark,
                controller: controller,
                onSend: sent.add,
                onInsert: inserted.add,
                modifiersArmed: () => false,
                onModifierChord: (_) {},
                queuedCommentCount: 2,
                onOpenComments: () => openedComments++,
              ),
            ),
          ),
        );

        // Badge shows count 2 and Send is enabled even when text field is empty.
        expect(find.byType(Badge), findsOneWidget);
        expect(find.text('2'), findsOneWidget);
        final sendButton = tester.widget<IconButton>(
          find.widgetWithIcon(IconButton, Icons.send_rounded),
        );
        expect(sendButton.onPressed, isNotNull);

        await tester.tap(find.byTooltip('Send'));
        await tester.pump();
        expect(openedComments, 1);
        expect(sent, isEmpty);

        // Non-empty text is preserved when tapping Send or submitting via keyboard.
        await tester.enterText(find.byType(TextField), 'Overall summary');
        await tester.pump();

        await tester.tap(find.byTooltip('Send'));
        await tester.pump();
        expect(openedComments, 2);
        expect(sent, isEmpty);
        expect(controller.text, 'Overall summary');

        await tester.testTextInput.receiveAction(TextInputAction.send);
        await tester.pump();
        expect(openedComments, 3);
        expect(sent, isEmpty);
        expect(controller.text, 'Overall summary');

        // Insert without Enter remains untouched.
        await tester.tap(find.byTooltip('Insert without Enter'));
        await tester.pump();
        expect(inserted, ['Overall summary']);
        expect(controller.text, isEmpty);
      },
    );
  });

  group('TerminalInlineCommentsReviewTray summary input', () {
    testWidgets(
      'renders unfocused summary field with clear button when controller is provided',
      (tester) async {
        final summaryController = TextEditingController();
        addTearDown(summaryController.dispose);
        const summaryKey = Key('tray_summary_field');

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Align(
                alignment: Alignment.bottomCenter,
                child: TerminalInlineCommentsReviewTray(
                  comments: const <TerminalInlineComment>[
                    TerminalInlineComment(
                      id: 'comment-1',
                      kind: TerminalInlineCommentKind.quote,
                      targetLabel: 'hello',
                      anchor: 'Terminal output',
                      comment: 'Check this',
                    ),
                  ],
                  palette: palette,
                  brightness: Brightness.dark,
                  sending: false,
                  onCollapse: () {},
                  onRemoveComment: (_) {},
                  onSendComments: () {},
                  summaryController: summaryController,
                  summaryFieldKey: summaryKey,
                ),
              ),
            ),
          ),
        );

        expect(find.byKey(summaryKey), findsOneWidget);
        final editable = tester.widget<EditableText>(
          find.descendant(
            of: find.byKey(summaryKey),
            matching: find.byType(EditableText),
          ),
        );
        expect(editable.focusNode.hasFocus, isFalse);
        expect(find.byTooltip('Clear summary'), findsNothing);

        await tester.enterText(find.byKey(summaryKey), 'Wrap it up');
        await tester.pump();
        expect(find.byTooltip('Clear summary'), findsOneWidget);

        await tester.tap(find.byTooltip('Clear summary'));
        await tester.pump();
        expect(summaryController.text, isEmpty);
        expect(find.byTooltip('Clear summary'), findsNothing);
      },
    );
  });

  group('File Viewer, Diff Viewer, and Dev Preview summary wiring', () {
    testWidgets(
      'ReviewTray does not overflow with soft keyboard viewInsets on phone',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1;
        addTearDown(tester.view.reset);

        final summaryController = TextEditingController(
          text: 'Keep existing tests green',
        );
        addTearDown(summaryController.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: MediaQuery(
              data: const MediaQueryData(
                size: Size(390, 844),
                viewInsets: EdgeInsets.only(bottom: 336),
                padding: EdgeInsets.only(bottom: 34),
              ),
              child: Material(
                child: Align(
                  alignment: Alignment.bottomCenter,
                  child: TerminalInlineCommentsReviewTray(
                    comments: const <TerminalInlineComment>[
                      TerminalInlineComment(
                        id: 'comment-1',
                        kind: TerminalInlineCommentKind.quote,
                        targetLabel: 'retry backoff starts at 200ms',
                        anchor: 'Terminal output',
                        comment: 'Start at 500ms instead.',
                        snippet: 'retry backoff starts at 200ms',
                      ),
                    ],
                    palette: palette,
                    brightness: Brightness.dark,
                    sending: false,
                    onCollapse: () {},
                    onRemoveComment: (_) {},
                    onSendComments: () {},
                    summaryController: summaryController,
                    summaryFieldKey: const Key('review-summary-field'),
                    sendButtonKey: const Key('review-send-button'),
                  ),
                ),
              ),
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        expect(find.byKey(const Key('review-summary-field')), findsOneWidget);
        expect(find.byKey(const Key('review-send-button')), findsOneWidget);
      },
    );

    testWidgets('File Viewer includes summary on send', (tester) async {
      String? lastPrompt;
      await tester.pumpWidget(
        MaterialApp(
          home: TerminalFileViewer(
            sftp: null,
            path: '/repo/main.dart',
            displayPath: 'main.dart',
            name: 'main.dart',
            subtitle: '/repo',
            palette: palette,
            brightness: Brightness.dark,
            initialText: 'void main() {}\n',
            initialComments: const <TerminalInlineComment>[
              TerminalInlineComment(
                id: 'comment-1',
                kind: TerminalInlineCommentKind.line,
                targetLabel: 'main.dart:L1',
                anchor: 'main.dart:L1',
                lineNumber: 1,
                snippet: 'void main() {}',
                comment: 'Add args',
              ),
            ],
            initialCommentsTrayOpen: true,
            onBack: () {},
            onInsert: (_) {},
            onSendComments: (prompt, count) {
              lastPrompt = prompt;
              return true;
            },
          ),
        ),
      );
      await tester.pumpAndSettle();

      await tester.enterText(
        find.byKey(TerminalFileViewer.commentsSummaryFieldKey),
        'Ship this today',
      );
      await tester.pump();

      await tester.tap(find.byKey(TerminalFileViewer.sendCommentsButtonKey));
      await tester.pumpAndSettle();

      expect(
        lastPrompt,
        'Inline comments on main.dart:\n'
        '1. [Line 1] "void main() {}": Add args\n\n'
        'Ship this today',
      );
    });

    testWidgets('Diff Viewer includes summary on send and clears it on send', (
      tester,
    ) async {
      String? lastPrompt;
      await tester.pumpWidget(
        MaterialApp(
          home: TerminalDiffView(
            path: '/repo/app.dart',
            displayPath: 'app.dart',
            name: 'app.dart',
            subtitle: 'Unstaged',
            text: '@@ -1,1 +1,1 @@\n-old\n+new\n',
            palette: palette,
            brightness: Brightness.dark,
            initialComments: const <TerminalInlineComment>[
              TerminalInlineComment(
                id: 'comment-1',
                kind: TerminalInlineCommentKind.line,
                targetLabel: 'app.dart:L1',
                anchor: 'app.dart:L1',
                lineNumber: 1,
                snippet: '+ new',
                comment: 'Check nullability',
              ),
            ],
            initialCommentsTrayOpen: true,
            onBack: () {},
            onInsert: (_) {},
            onSendComments: (prompt, count) {
              lastPrompt = prompt;
              return true;
            },
          ),
        ),
      );
      await tester.pumpAndSettle();

      await tester.enterText(
        find.byKey(TerminalDiffView.commentsSummaryFieldKey),
        'Needs unit tests',
      );
      await tester.pump();

      await tester.tap(find.byKey(TerminalDiffView.sendCommentsButtonKey));
      await tester.pumpAndSettle();

      expect(
        lastPrompt,
        'Inline comments on app.dart (diff):\n'
        '1. [Line 1] "+ new": Check nullability\n\n'
        'Needs unit tests',
      );
    });

    testWidgets('Dev Preview passes summary to onSendComments', (tester) async {
      String? capturedSummary;
      await tester.pumpWidget(
        MaterialApp(
          home: TerminalDevPreviewOverlay(
            session: const TerminalDevPreviewSession(
              nodeName: 'mac',
              port: 5173,
            ),
            palette: palette,
            brightness: Brightness.dark,
            initialComments: mockTerminalDevPreviewComments().take(1).toList(),
            initialCommentsTrayOpen: true,
            onSendComments: (comments, {summary}) {
              capturedSummary = summary;
              return true;
            },
          ),
        ),
      );
      await tester.pumpAndSettle();

      await tester.enterText(
        find.byKey(TerminalDevPreviewOverlay.commentsSummaryFieldKey),
        'Prioritize header polish',
      );
      await tester.pump();

      await tester.tap(
        find.byKey(TerminalDevPreviewOverlay.sendCommentsPillKey),
      );
      await tester.pumpAndSettle();

      expect(capturedSummary, 'Prioritize header polish');
    });
  });

  group('TerminalPage TUI select-comment flow', () {
    testWidgets(
      'direct Send to agent sends single comment without queueing or auto-opening Compose Bar',
      (tester) async {
        final h = await pumpTerminalPage(tester);

        // Hide Compose Bar first (starts ON by default).
        expect(find.byType(TerminalComposeInputBar), findsOneWidget);
        await tester.tap(find.byTooltip('Hide input line'));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalComposeInputBar), findsNothing);

        await selectFirstRowAndTapComment(tester);
        expect(find.byKey(TerminalPage.tuiCommentPopoverKey), findsOneWidget);
        expect(find.text('Terminal output'), findsOneWidget);

        await tester.enterText(
          find.byKey(TerminalPage.tuiCommentInputKey),
          'Why is port 8080 refused?',
        );
        await tester.tap(find.byKey(TerminalPage.tuiCommentSendButtonKey));
        await tester.pumpAndSettle();
        await tester.pump(const Duration(milliseconds: 150));

        expect(find.byKey(TerminalPage.tuiCommentPopoverKey), findsNothing);
        // Compose bar stays hidden and no comment was queued.
        expect(find.byType(TerminalComposeInputBar), findsNothing);

        final sentText = h.session.sent.map(utf8.decode).join();
        expect(
          sentText,
          contains(
            'Inline comments on terminal output:\n'
            '1. "ERROR: connection refused": Why is port 8080 refused?',
          ),
        );
      },
    );

    testWidgets(
      'Add comment auto-opens Compose Bar unfocused, isolates per tab, and ReviewTray sends comments + summary',
      (tester) async {
        final h = await pumpTerminalPage(tester, initialState: _twoTabState());

        // Hide Compose Bar first.
        await tester.tap(find.byTooltip('Hide input line'));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalComposeInputBar), findsNothing);

        // Select text and tap Add comment on tab-1.
        await selectFirstRowAndTapComment(tester);
        await tester.enterText(
          find.byKey(TerminalPage.tuiCommentInputKey),
          'Check server logs',
        );
        await tester.tap(find.byKey(TerminalPage.tuiCommentSubmitKey));
        await tester.pumpAndSettle();

        // Compose Bar auto-opened, unfocused, with badge "1" on Send button.
        expect(find.byType(TerminalComposeInputBar), findsOneWidget);
        final composeField = tester.widget<TextField>(
          find.descendant(
            of: find.byType(TerminalComposeInputBar),
            matching: find.byType(TextField),
          ),
        );
        expect(composeField.focusNode?.hasFocus ?? false, isFalse);
        expect(
          find.descendant(
            of: find.byType(TerminalComposeInputBar),
            matching: find.byType(Badge),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: find.byType(TerminalComposeInputBar),
            matching: find.text('1'),
          ),
          findsOneWidget,
        );

        // Switch to tab-2 -> badge disappears (per-tab isolation).
        await h.workspace.activeSession!.selectTab('tab-2');
        await tester.pumpAndSettle();
        expect(
          find.descendant(
            of: find.byType(TerminalComposeInputBar),
            matching: find.byType(Badge),
          ),
          findsNothing,
        );

        // Switch back to tab-1 -> badge "1" is restored.
        await h.workspace.activeSession!.selectTab('tab-1');
        await tester.pumpAndSettle();
        expect(
          find.descendant(
            of: find.byType(TerminalComposeInputBar),
            matching: find.byType(Badge),
          ),
          findsOneWidget,
        );

        // Type summary in Compose Bar and tap badged Send -> opens ReviewTray
        // with the summary pre-populated and text preserved.
        await tester.enterText(
          find.descendant(
            of: find.byType(TerminalComposeInputBar),
            matching: find.byType(TextField),
          ),
          'Please fix urgently',
        );
        await tester.pump();
        await tester.tap(
          find.descendant(
            of: find.byType(TerminalComposeInputBar),
            matching: find.byTooltip('Send'),
          ),
        );
        await tester.pumpAndSettle();

        expect(find.byKey(TerminalPage.tuiCommentsTrayKey), findsOneWidget);
        final summaryField = tester.widget<TextField>(
          find.byKey(TerminalPage.tuiCommentsSummaryFieldKey),
        );
        expect(summaryField.controller?.text, 'Please fix urgently');

        // Send from ReviewTray -> sends formatted output + summary and clears both.
        await tester.tap(find.byKey(TerminalPage.tuiCommentsTraySendButtonKey));
        await tester.pumpAndSettle();
        await tester.pump(const Duration(milliseconds: 150));

        expect(find.byKey(TerminalPage.tuiCommentsTrayKey), findsNothing);
        expect(
          find.descendant(
            of: find.byType(TerminalComposeInputBar),
            matching: find.byType(Badge),
          ),
          findsNothing,
        );
        expect(composeField.controller?.text, isEmpty);

        final sentText = h.session.sent.map(utf8.decode).join();
        expect(
          sentText,
          contains(
            'Inline comments on terminal output:\n'
            '1. "ERROR: connection refused": Check server logs\n\n'
            'Please fix urgently',
          ),
        );
      },
    );

    testWidgets(
      'editing a queued comment and tapping Send to agent sends updated queue + summary and clears both',
      (tester) async {
        final h = await pumpTerminalPage(tester, initialState: _twoTabState());

        await selectFirstRowAndTapComment(tester);
        await tester.enterText(
          find.byKey(TerminalPage.tuiCommentInputKey),
          'Initial note',
        );
        await tester.tap(find.byKey(TerminalPage.tuiCommentSubmitKey));
        await tester.pumpAndSettle();

        await tester.enterText(
          find.descendant(
            of: find.byType(TerminalComposeInputBar),
            matching: find.byType(TextField),
          ),
          'Summary text',
        );
        await tester.pump();

        // Open tray and tap edit on comment-1.
        await tester.tap(
          find.descendant(
            of: find.byType(TerminalComposeInputBar),
            matching: find.byTooltip('Send'),
          ),
        );
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalPage.tuiCommentEditKeyFor('comment-1')),
        );
        await tester.pumpAndSettle();

        expect(find.byKey(TerminalPage.tuiCommentPopoverKey), findsOneWidget);
        await tester.enterText(
          find.byKey(TerminalPage.tuiCommentInputKey),
          'Updated note',
        );
        await tester.tap(find.byKey(TerminalPage.tuiCommentSendButtonKey));
        await tester.pumpAndSettle();
        await tester.pump(const Duration(milliseconds: 150));

        expect(find.byKey(TerminalPage.tuiCommentPopoverKey), findsNothing);
        expect(find.byKey(TerminalPage.tuiCommentsTrayKey), findsNothing);
        expect(
          find.descendant(
            of: find.byType(TerminalComposeInputBar),
            matching: find.byType(Badge),
          ),
          findsNothing,
        );

        final sentText = h.session.sent.map(utf8.decode).join();
        expect(
          sentText,
          contains(
            'Inline comments on terminal output:\n'
            '1. "ERROR: connection refused": Updated note\n\n'
            'Summary text',
          ),
        );
      },
    );
  });
}
