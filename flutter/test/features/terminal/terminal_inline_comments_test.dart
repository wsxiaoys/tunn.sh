import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/core/presentation/inline_comments/inline_comments_widgets.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_viewer_page.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

const String _testRepo = '/home/u/repo';
const _palette = AppPalette.tokyoNight;
final _tuiPalette = AppPalette.values.first;

const String _sampleDiff = '''diff --git a/lib/app.dart b/lib/app.dart
index 1234567..89abcdef 100644
--- a/lib/app.dart
+++ b/lib/app.dart
@@ -10,4 +10,5 @@ class App {
   final String title;
-  final int timeout = 5;
+  final int timeout = 15;
+  final bool retry = true;
   void run() {}
 }
''';

TerminalInlineComment _comment(
  String id,
  String targetLabel,
  String comment, {
  TerminalInlineCommentKind kind = TerminalInlineCommentKind.line,
  String? anchor,
  int? lineNumber,
  String? snippet,
}) => TerminalInlineComment(
  id: id,
  kind: kind,
  targetLabel: targetLabel,
  anchor: anchor ?? targetLabel,
  lineNumber: lineNumber,
  snippet: snippet,
  comment: comment,
);

ControllableAuxSession _buildRepoSession({bool includeFiles = true}) {
  const change = GitChange(x: ' ', y: 'M', path: 'lib/app.dart');
  final sftp = FakeSftpSession(
    home: '/home/u',
    tree: includeFiles
        ? {
            _testRepo: [sftpFile('$_testRepo/main.dart', 'main.dart')],
          }
        : const {},
    files: includeFiles
        ? {
            '$_testRepo/main.dart': Uint8List.fromList(
              utf8.encode('void main() {\n  final a = 1;\n  final b = 2;\n}\n'),
            ),
          }
        : const {},
    listMissingAsEmpty: true,
  );
  return ControllableAuxSession(
    state: const TermState(cwd: _testRepo),
    sftpSession: sftp,
    gitStatuses: {
      _testRepo: const NodeGitStatus(
        isRepo: true,
        gitAvailable: true,
        repo: _testRepo,
        changes: [change],
      ),
    },
    gitDiffs: {
      (_testRepo, 'lib/app.dart', false): const NodeGitDiff(diff: _sampleDiff),
    },
  );
}

TermState _twoTabState({String activeId = 'tab-1'}) => TermState(
  cwd: '/workspace',
  muxer: 'herdr',
  tabs: [
    TerminalTab(id: 'tab-1', title: 'main', active: activeId == 'tab-1'),
    TerminalTab(id: 'tab-2', title: 'tests', active: activeId == 'tab-2'),
  ],
);

Future<void> _tapT(WidgetTester tester, Finder finder) async {
  await tester.tap(finder);
  await pumpTransition(tester);
}

Future<void> _addDiffComment(
  WidgetTester tester,
  int rawIndex,
  String text,
) async {
  await _tapT(tester, find.byKey(TerminalDiffView.diffLineKeyFor(rawIndex)));
  expect(find.byKey(TerminalDiffView.inlineCommentPopoverKey), findsOneWidget);
  await tester.enterText(
    find.byKey(TerminalDiffView.inlineCommentInputKey),
    text,
  );
  await _tapT(tester, find.byKey(TerminalDiffView.inlineCommentSubmitKey));
}

Future<void> _addFileLineComment(
  WidgetTester tester,
  int line,
  String text, {
  String? expectedTargetLabel,
}) async {
  await _tapT(
    tester,
    find.byKey(TerminalFileViewer.codeLineGutterKeyFor(line)),
  );
  if (expectedTargetLabel != null) {
    expect(
      find.byKey(TerminalFileViewer.inlineCommentPopoverKey),
      findsOneWidget,
    );
    expect(find.text(expectedTargetLabel), findsOneWidget);
  }
  await tester.enterText(
    find.byKey(TerminalFileViewer.inlineCommentInputKey),
    text,
  );
  await _tapT(tester, find.byKey(TerminalFileViewer.inlineCommentSubmitKey));
}

Finder _inCompose(Finder matching) => find.descendant(
  of: find.byType(TerminalComposeInputBar),
  matching: matching,
);

Future<void> _pumpDiffView(
  WidgetTester tester, {
  required String path,
  required String displayPath,
  required String name,
  required String subtitle,
  required String text,
  AppPalette palette = _palette,
  List<TerminalInlineComment> initialComments = const [],
  bool initialTrayOpen = false,
  Size? viewportSize,
  required bool Function(String prompt, int count) onSendComments,
}) async {
  await pumpTerminalApp(
    tester,
    TerminalDiffView(
      path: path,
      displayPath: displayPath,
      name: name,
      subtitle: subtitle,
      text: text,
      palette: palette,
      brightness: Brightness.dark,
      initialComments: initialComments,
      initialCommentsTrayOpen: initialTrayOpen,
      onBack: () {},
      onInsert: (_) {},
      onSendComments: onSendComments,
    ),
    scaffold: false,
    viewportSize: viewportSize,
  );
  await pumpTransition(tester);
}

Future<void> _pumpFileViewer(
  WidgetTester tester, {
  required String path,
  required String displayPath,
  required String name,
  required String subtitle,
  required String cachedText,
  AppPalette palette = _palette,
  List<TerminalInlineComment> comments = const [],
  bool initialTrayOpen = false,
  Size? viewportSize,
  required bool Function(String prompt, int count) onSendComments,
}) async {
  await pumpTerminalApp(
    tester,
    TerminalFileViewer(
      sftp: null,
      file: TerminalFileViewerTarget(
        path: path,
        displayPath: displayPath,
        name: name,
        subtitle: subtitle,
      ),
      initialSnapshot: TerminalFileViewerSnapshot(
        cachedText: cachedText,
        comments: comments,
      ),
      palette: palette,
      brightness: Brightness.dark,
      actions: TerminalFileViewerActions(onBack: () {}, onInsert: (_) {}),
      comments: TerminalFileViewerCommentsConfig(
        initialTrayOpen: initialTrayOpen,
        onSendComments: onSendComments,
      ),
    ),
    scaffold: false,
    viewportSize: viewportSize,
  );
  await pumpTransition(tester);
}

void main() {
  group('Pure-Dart domain model (terminal_inline_comment)', () {
    test(
      'nextTerminalInlineCommentSeq stays monotonic across deletes/restores',
      () {
        expect(nextTerminalInlineCommentSeq(const <String>[]), 1);
        expect(nextTerminalInlineCommentSeq(const ['comment-1']), 2);
        expect(
          nextTerminalInlineCommentSeq(const ['comment-2', 'comment-5']),
          6,
        );
        expect(
          nextTerminalInlineCommentSeq(const ['shot-1', 'shot-2', 'shot-3']),
          4,
        );
      },
    );

    test(
      'parseUnifiedDiffLines tracks headers, hunks, and old/new line numbers',
      () {
        final lines = parseUnifiedDiffLines(_sampleDiff);
        expect(lines.length, greaterThanOrEqualTo(10));
        expect(lines[0].kind, DiffLineKind.header);
        expect(lines[0].isCommentable, isFalse);

        final hunk = lines.firstWhere((l) => l.kind == DiffLineKind.hunk);
        expect(hunk.rawLine, startsWith('@@ -10,4 +10,5 @@'));
        expect(hunk.isCommentable, isTrue);

        final ctx1 = lines.firstWhere(
          (l) => l.rawLine.contains('final String title;'),
        );
        expect(
          (ctx1.kind, ctx1.oldLineNumber, ctx1.newLineNumber),
          (DiffLineKind.context, 10, 10),
        );

        final removed = lines.firstWhere((l) => l.kind == DiffLineKind.removed);
        expect(
          (
            removed.oldLineNumber,
            removed.newLineNumber,
            removed.primaryLineNumber,
          ),
          (11, null, 11),
        );

        final added = lines
            .where((l) => l.kind == DiffLineKind.added)
            .toList(growable: false);
        expect(added.length, 2);
        expect(
          (
            added[0].oldLineNumber,
            added[0].newLineNumber,
            added[1].newLineNumber,
          ),
          (null, 11, 12),
        );

        final ctx2 = lines.firstWhere((l) => l.rawLine.contains('void run()'));
        expect((ctx2.oldLineNumber, ctx2.newLineNumber), (12, 13));
      },
    );

    test(
      'findMarkdownHeadingForSelection locates nearest heading outside code fences',
      () {
        const md =
            '# Project Guide\n\nIntro paragraph text.\n\n## Architecture\n\n'
            '```bash\n# not a heading\necho "inside fence"\n```\n\n'
            'The transport layer handles roaming reconnects cleanly.\n\n'
            '### Details\n\nSpecific detail sentence here.\n';
        expect(
          findMarkdownHeadingForSelection(md, 'Intro paragraph'),
          '# Project Guide',
        );
        expect(
          findMarkdownHeadingForSelection(md, 'roaming reconnects'),
          '## Architecture',
        );
        expect(
          findMarkdownHeadingForSelection(md, 'Specific detail'),
          '### Details',
        );
        expect(findMarkdownHeadingForSelection(md, 'not present'), isNull);
      },
    );

    test('findCodeLineNumberForSelection resolves 1-based line numbers', () {
      const code = 'void main() {\n  final x = 42;\n  print(x);\n}\n';
      expect(findCodeLineNumberForSelection(code, 'void main()'), 1);
      expect(findCodeLineNumberForSelection(code, 'final x = 42;'), 2);
      expect(findCodeLineNumberForSelection(code, 'print(x);'), 3);
      expect(findCodeLineNumberForSelection(code, 'missing'), isNull);
    });

    test(
      'formatTerminalViewerCommentsPrompt formats file, diff, staged diff, lines, hunks, quotes, and long snippets',
      () {
        expect(
          formatTerminalViewerCommentsPrompt(
            displayPath: 'lib/app.dart',
            comments: const [],
          ),
          'Inline comments on lib/app.dart: (none)',
        );

        final filePrompt = formatTerminalViewerCommentsPrompt(
          displayPath: 'docs/spec.md',
          comments: [
            _comment(
              'comment-1',
              'docs/spec.md:L12',
              'Make configurable via env',
              lineNumber: 12,
              snippet: 'final   timeout = 15;\n',
            ),
            _comment(
              'comment-2',
              'docs/spec.md:L20',
              'Missing doc comment',
              lineNumber: 20,
            ),
            _comment(
              'comment-3',
              'roaming reconnects',
              'Clarify backoff cap',
              kind: TerminalInlineCommentKind.quote,
              anchor: '## Architecture',
              snippet: 'roaming reconnects',
            ),
            _comment(
              'comment-4',
              'long quote',
              'Trim this paragraph',
              kind: TerminalInlineCommentKind.quote,
              anchor: 'docs/spec.md',
              snippet: 'a' * 140,
            ),
          ],
        );
        expect(
          filePrompt,
          'Inline comments on docs/spec.md:\n'
          '1. [Line 12] "final timeout = 15;": Make configurable via env\n'
          '2. [Line 20]: Missing doc comment\n'
          '3. [## Architecture] "roaming reconnects": Clarify backoff cap\n'
          '4. "${'a' * 120}…": Trim this paragraph',
        );

        expect(
          formatTerminalViewerCommentsPrompt(
            displayPath: 'lib/app.dart',
            isDiff: true,
            comments: [
              _comment(
                'comment-1',
                '@@ -10,4 +10,5 @@ class App {',
                'Split into helper class',
                kind: TerminalInlineCommentKind.hunk,
                anchor: 'lib/app.dart',
              ),
            ],
          ),
          'Inline comments on lib/app.dart (diff):\n'
          '1. [Hunk @@ -10,4 +10,5 @@ class App {]: Split into helper class',
        );

        expect(
          formatTerminalViewerCommentsPrompt(
            displayPath: 'lib/app.dart',
            isDiff: true,
            staged: true,
            comments: [
              _comment(
                'comment-1',
                'lib/app.dart:L11',
                'Use Duration instead of int',
                lineNumber: 11,
                snippet: 'final int timeout = 15;',
              ),
            ],
          ),
          'Inline comments on lib/app.dart (staged diff):\n'
          '1. [Line 11] "final int timeout = 15;": Use Duration instead of int',
        );
      },
    );
  });

  group('Shared inline comment tray & composer widgets', () {
    testWidgets(
      'supports edit, delete, clear all, and send in TerminalInlineCommentsReviewTray',
      (tester) async {
        TerminalInlineComment? edited;
        String? removedId;
        var cleared = false;
        var sent = false;

        await pumpTerminalApp(
          tester,
          Align(
            alignment: Alignment.bottomCenter,
            child: TerminalInlineCommentsReviewTray(
              comments: [
                _comment(
                  'comment-1',
                  'lib/app.dart:L11',
                  'Use Duration',
                  lineNumber: 11,
                  snippet: 'final timeout = 15;',
                ),
                _comment(
                  'comment-2',
                  'roaming reconnects',
                  'Explain retry limit',
                  kind: TerminalInlineCommentKind.quote,
                  anchor: '## Architecture',
                  snippet: 'roaming reconnects',
                ),
              ],
              palette: _palette,
              brightness: Brightness.dark,
              sending: false,
              onCollapse: () {},
              onRemoveComment: (id) => removedId = id,
              onEditComment: (item) => edited = item,
              onClearAll: () => cleared = true,
              onSendComments: () => sent = true,
              clearAllKey: const Key('clear_all'),
              sendButtonKey: const Key('send_all'),
              editKeyFor: (id) => Key('edit_$id'),
              removeKeyFor: (id) => Key('remove_$id'),
            ),
          ),
        );

        expect(find.text('2 inline comments'), findsOneWidget);
        expect(find.text('L11'), findsOneWidget);
        expect(find.text('Quote'), findsOneWidget);
        expect(find.text('Send 2 to agent'), findsOneWidget);

        await tester.tap(find.byKey(const Key('edit_comment-1')));
        expect(edited?.id, 'comment-1');
        await tester.tap(find.byKey(const Key('remove_comment-2')));
        expect(removedId, 'comment-2');
        await tester.tap(find.byKey(const Key('clear_all')));
        expect(cleared, isTrue);
        await tester.tap(find.byKey(const Key('send_all')));
        expect(sent, isTrue);
      },
    );

    testWidgets(
      'TerminalInlineCommentPopover labels save button Save when editing',
      (tester) async {
        final controller = TextEditingController(text: 'Existing comment');
        addTearDown(controller.dispose);
        var saved = false;

        await pumpTerminalApp(
          tester,
          TerminalInlineCommentPopover(
            draft: const TerminalInlineCommentDraft(
              kind: TerminalInlineCommentKind.line,
              targetLabel: 'lib/app.dart:L11',
              anchor: 'lib/app.dart:L11',
              initialText: 'Existing comment',
              editingCommentId: 'comment-1',
              lineNumber: 11,
              snippet: 'final timeout = 15;',
            ),
            controller: controller,
            palette: _palette,
            brightness: Brightness.dark,
            sending: false,
            onCancel: () {},
            onSaveComment: () => saved = true,
            onSendToAgent: () {},
            submitKey: const Key('save_btn'),
          ),
        );

        expect(find.text('Save'), findsOneWidget);
        expect(find.text('Add comment'), findsNothing);
        await tester.tap(find.byKey(const Key('save_btn')));
        expect(saved, isTrue);
      },
    );
  });

  group('TerminalDiffView inline comments', () {
    testWidgets(
      'tap added/removed/context lines and hunk header, edit in tray, and send formatted prompt',
      (tester) async {
        String? sentPrompt;
        int? sentCount;
        final parsed = parseUnifiedDiffLines(_sampleDiff);
        final hunkLine = parsed.firstWhere((l) => l.kind == DiffLineKind.hunk);
        final removedLine = parsed.firstWhere(
          (l) => l.kind == DiffLineKind.removed,
        );
        final addedLine = parsed.firstWhere(
          (l) => l.kind == DiffLineKind.added,
        );

        await _pumpDiffView(
          tester,
          path: '/repo/lib/app.dart',
          displayPath: 'lib/app.dart',
          name: 'app.dart',
          subtitle: 'Diff · ~/repo/lib',
          text: _sampleDiff,
          viewportSize: const Size(390, 844),
          onSendComments: (prompt, count) {
            sentPrompt = prompt;
            sentCount = count;
            return true;
          },
        );

        await _addDiffComment(
          tester,
          addedLine.rawIndex,
          'Use Duration instead of int',
        );
        expect(
          find.byKey(
            TerminalDiffView.diffLineCommentIndicatorKeyFor(addedLine.rawIndex),
          ),
          findsOneWidget,
        );
        expect(find.text('1 comment'), findsOneWidget);

        await _addDiffComment(
          tester,
          removedLine.rawIndex,
          'Keep legacy default for v1',
        );
        await _addDiffComment(tester, hunkLine.rawIndex, 'Split config fields');
        expect(find.text('3 comments'), findsOneWidget);

        // Open tray, edit first comment, then send all.
        await _tapT(
          tester,
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
        );
        expect(find.byKey(TerminalDiffView.commentsTrayKey), findsOneWidget);

        await _tapT(
          tester,
          find.byKey(TerminalDiffView.commentEditKeyFor('comment-1')),
        );
        await tester.enterText(
          find.byKey(TerminalDiffView.inlineCommentInputKey),
          'Use Duration(seconds: 15)',
        );
        await _tapT(
          tester,
          find.byKey(TerminalDiffView.inlineCommentSubmitKey),
        );

        await _tapT(
          tester,
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
        );
        await _tapT(tester, find.byKey(TerminalDiffView.sendCommentsButtonKey));

        expect(sentCount, 3);
        expect(sentPrompt, contains('Inline comments on lib/app.dart (diff):'));
        expect(
          sentPrompt,
          contains(
            '1. [Line 11] "+ final int timeout = 15;": Use Duration(seconds: 15)',
          ),
        );
        expect(
          sentPrompt,
          contains(
            '2. [Line 11] "- final int timeout = 5;": Keep legacy default for v1',
          ),
        );
        expect(
          sentPrompt,
          contains(
            '3. [Hunk @@ -10,4 +10,5 @@ class App {]: Split config fields',
          ),
        );
        expect(
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
          findsNothing,
        );
      },
    );

    String longDiff(String filePath, {String prefix = 'line', int lines = 80}) {
      final buf = StringBuffer()
        ..writeln('diff --git a/$filePath b/$filePath')
        ..writeln('index 1111111..2222222 100644')
        ..writeln('--- a/$filePath')
        ..writeln('+++ b/$filePath')
        ..writeln('@@ -1,2 +1,${lines + 2} @@');
      for (var i = 1; i <= lines; i++) {
        buf.writeln('+  final ${prefix}_$i = $i;');
      }
      return buf.toString();
    }

    ScrollController diffListController(WidgetTester tester) => tester
        .widget<ListView>(
          find.descendant(
            of: find.descendant(
              of: find.byType(TerminalDiffView),
              matching: find.byType(SingleChildScrollView),
            ),
            matching: find.byType(ListView),
          ),
        )
        .controller!;

    testWidgets(
      'path swap clears comments, open draft/tray, badges, and resets scroll across text:null loading',
      (tester) async {
        final diffA = longDiff('lib/a.dart', prefix: 'alpha');
        final diffB = longDiff('lib/b.dart', prefix: 'beta');
        final diffC = longDiff('lib/c.dart', prefix: 'gamma');
        final addedA = parseUnifiedDiffLines(
          diffA,
        ).firstWhere((l) => l.kind == DiffLineKind.added);
        final addedB = parseUnifiedDiffLines(
          diffB,
        ).where((l) => l.kind == DiffLineKind.added).elementAt(10);
        final addedC = parseUnifiedDiffLines(
          diffC,
        ).firstWhere((l) => l.kind == DiffLineKind.added);

        final changedCounts = <int>[];
        final props =
            ValueNotifier<
              ({
                String path,
                String name,
                bool staged,
                String? text,
                double initialScrollOffset,
                List<TerminalInlineComment> initialComments,
                bool initialTrayOpen,
              })
            >((
              path: '/repo/lib/a.dart',
              name: 'a.dart',
              staged: false,
              text: diffA,
              initialScrollOffset: 0,
              initialComments: const [],
              initialTrayOpen: false,
            ));
        addTearDown(props.dispose);

        await pumpTerminalApp(
          tester,
          ValueListenableBuilder(
            valueListenable: props,
            builder: (context, p, _) => TerminalDiffView(
              path: p.path,
              displayPath: p.name,
              name: p.name,
              subtitle: 'Diff · ~/repo/lib',
              staged: p.staged,
              text: p.text,
              palette: _palette,
              brightness: Brightness.dark,
              initialScrollOffset: p.initialScrollOffset,
              initialComments: p.initialComments,
              initialCommentsTrayOpen: p.initialTrayOpen,
              onBack: () {},
              onInsert: (_) {},
              onCommentsChanged: (comments) =>
                  changedCounts.add(comments.length),
            ),
          ),
          scaffold: false,
          viewportSize: const Size(390, 400),
        );
        await pumpTransition(tester);

        // Queue a comment, open the review tray, and scroll down on File A.
        await _addDiffComment(tester, addedA.rawIndex, 'File A comment');
        expect(
          find.byKey(
            TerminalDiffView.diffLineCommentIndicatorKeyFor(addedA.rawIndex),
          ),
          findsOneWidget,
        );
        await _tapT(
          tester,
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
        );
        expect(find.byKey(TerminalDiffView.commentsTrayKey), findsOneWidget);
        diffListController(tester).jumpTo(220);
        await tester.pump();
        expect(diffListController(tester).offset, 220);
        final callbacksBeforeSwap = changedCounts.length;

        // Swap to File B in loading state (text: null) with target scroll offset 120.
        props.value = (
          path: '/repo/lib/b.dart',
          name: 'b.dart',
          staged: false,
          text: null,
          initialScrollOffset: 120,
          initialComments: const [],
          initialTrayOpen: false,
        );
        await tester.pump();
        expect(
          find.byKey(const ValueKey('terminal-diff-loading')),
          findsOneWidget,
        );
        expect(find.byKey(TerminalDiffView.commentsTrayKey), findsNothing);
        expect(
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
          findsNothing,
        );
        expect(changedCounts.length, callbacksBeforeSwap);

        // Deliver File B diff text after loading and verify pending scroll applies
        // and no stale badges from File A bleed over.
        props.value = (
          path: '/repo/lib/b.dart',
          name: 'b.dart',
          staged: false,
          text: diffB,
          initialScrollOffset: 120,
          initialComments: const [],
          initialTrayOpen: false,
        );
        await tester.pump();
        await tester.pump();
        expect(
          find.byWidgetPredicate(
            (w) =>
                w.key is ValueKey<String> &&
                (w.key! as ValueKey<String>).value.startsWith(
                  'terminal_diff_viewer_line_indicator_',
                ),
          ),
          findsNothing,
        );
        expect(
          find.byKey(
            TerminalDiffView.diffLineCommentIndicatorKeyFor(addedA.rawIndex),
          ),
          findsNothing,
        );
        expect(
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
          findsNothing,
        );
        expect(diffListController(tester).offset, 120);

        // Open a draft popover on File B and scroll further down.
        await _tapT(
          tester,
          find.byKey(TerminalDiffView.diffLineKeyFor(addedB.rawIndex)),
        );
        expect(
          find.byKey(TerminalDiffView.inlineCommentPopoverKey),
          findsOneWidget,
        );
        await tester.enterText(
          find.byKey(TerminalDiffView.inlineCommentInputKey),
          'Unsaved draft on B',
        );
        diffListController(tester).jumpTo(260);
        await tester.pump();
        expect(diffListController(tester).offset, 260);

        // Swap to File C with seeded initialComments, tray open, and scroll offset 40.
        final seededC = TerminalInlineComment(
          id: 'comment-9',
          kind: TerminalInlineCommentKind.line,
          targetLabel: 'c.dart:L1',
          anchor: 'c.dart:L1',
          lineNumber: 1,
          diffLineIndex: addedC.rawIndex,
          comment: 'Seeded C comment',
        );
        props.value = (
          path: '/repo/lib/c.dart',
          name: 'c.dart',
          staged: false,
          text: diffC,
          initialScrollOffset: 40,
          initialComments: [seededC],
          initialTrayOpen: true,
        );
        await tester.pump();
        await tester.pump();
        expect(
          find.byKey(TerminalDiffView.inlineCommentPopoverKey),
          findsNothing,
        );
        expect(find.byKey(TerminalDiffView.commentsTrayKey), findsOneWidget);
        expect(find.text('Seeded C comment'), findsOneWidget);
        expect(find.text('File A comment'), findsNothing);
        expect(
          find.byKey(
            TerminalDiffView.diffLineCommentIndicatorKeyFor(addedC.rawIndex),
          ),
          findsOneWidget,
        );
        expect(diffListController(tester).offset, 40);
        expect(changedCounts.length, callbacksBeforeSwap);
      },
    );

    testWidgets(
      'staged toggle resets comments, open draft, line badges, and scroll to initialScrollOffset',
      (tester) async {
        final unstagedDiff = longDiff('lib/app.dart', prefix: 'unstaged');
        final stagedDiff = longDiff('lib/app.dart', prefix: 'staged');
        final addedLines = parseUnifiedDiffLines(
          unstagedDiff,
        ).where((l) => l.kind == DiffLineKind.added).toList();

        final changedCounts = <int>[];
        final props =
            ValueNotifier<({bool staged, String? text, double offset})>((
              staged: false,
              text: unstagedDiff,
              offset: 0,
            ));
        addTearDown(props.dispose);

        await pumpTerminalApp(
          tester,
          ValueListenableBuilder(
            valueListenable: props,
            builder: (context, p, _) => TerminalDiffView(
              path: '/repo/lib/app.dart',
              displayPath: 'lib/app.dart',
              name: 'app.dart',
              subtitle: 'Diff · ~/repo/lib',
              staged: p.staged,
              text: p.text,
              palette: _palette,
              brightness: Brightness.dark,
              initialScrollOffset: p.offset,
              onBack: () {},
              onInsert: (_) {},
              onCommentsChanged: (comments) =>
                  changedCounts.add(comments.length),
            ),
          ),
          scaffold: false,
          viewportSize: const Size(390, 400),
        );
        await pumpTransition(tester);

        await _addDiffComment(tester, addedLines[0].rawIndex, 'Unstaged note');
        expect(
          find.byKey(
            TerminalDiffView.diffLineCommentIndicatorKeyFor(
              addedLines[0].rawIndex,
            ),
          ),
          findsOneWidget,
        );
        await _tapT(
          tester,
          find.byKey(TerminalDiffView.diffLineKeyFor(addedLines[1].rawIndex)),
        );
        expect(
          find.byKey(TerminalDiffView.inlineCommentPopoverKey),
          findsOneWidget,
        );
        diffListController(tester).jumpTo(200);
        await tester.pump();
        expect(diffListController(tester).offset, 200);
        final callbacksBeforeToggle = changedCounts.length;

        props.value = (staged: true, text: stagedDiff, offset: 0);
        await tester.pump();
        await tester.pump();

        expect(
          find.byKey(TerminalDiffView.inlineCommentPopoverKey),
          findsNothing,
        );
        expect(
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
          findsNothing,
        );
        expect(find.byKey(TerminalDiffView.commentsTrayKey), findsNothing);
        expect(
          find.byKey(
            TerminalDiffView.diffLineCommentIndicatorKeyFor(
              addedLines[0].rawIndex,
            ),
          ),
          findsNothing,
        );
        expect(diffListController(tester).offset, 0);
        expect(changedCounts.length, callbacksBeforeToggle);
      },
    );

    testWidgets(
      'same-target text refresh preserves queued comments and reading scroll position',
      (tester) async {
        final diffV1 = longDiff('lib/app.dart', prefix: 'v1');
        final diffV2 = longDiff('lib/app.dart', prefix: 'v2');
        final shortDiff = longDiff('lib/app.dart', prefix: 'short', lines: 3);
        final addedLine = parseUnifiedDiffLines(
          diffV1,
        ).firstWhere((l) => l.kind == DiffLineKind.added);

        final diffText = ValueNotifier<String>(diffV1);
        addTearDown(diffText.dispose);

        await pumpTerminalApp(
          tester,
          ValueListenableBuilder<String>(
            valueListenable: diffText,
            builder: (context, text, _) => TerminalDiffView(
              path: '/repo/lib/app.dart',
              displayPath: 'lib/app.dart',
              name: 'app.dart',
              subtitle: 'Diff · ~/repo/lib',
              text: text,
              palette: _palette,
              brightness: Brightness.dark,
              onBack: () {},
              onInsert: (_) {},
            ),
          ),
          scaffold: false,
          viewportSize: const Size(390, 400),
        );
        await pumpTransition(tester);

        await _addDiffComment(tester, addedLine.rawIndex, 'Keep on refresh');
        diffListController(tester).jumpTo(180);
        await tester.pump();
        expect(diffListController(tester).offset, 180);

        // Same path + same staged value: preserve comments and scroll offset.
        diffText.value = diffV2;
        await tester.pump();
        await tester.pump();
        expect(
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
          findsOneWidget,
        );
        expect(find.text('1 comment'), findsOneWidget);
        expect(diffListController(tester).offset, 180);

        // Shorter refresh still preserves comments while clamping scroll extent.
        diffText.value = shortDiff;
        await tester.pump();
        await tester.pump();
        expect(
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
          findsOneWidget,
        );
        expect(
          find.byKey(
            TerminalDiffView.diffLineCommentIndicatorKeyFor(addedLine.rawIndex),
          ),
          findsOneWidget,
        );
        expect(
          diffListController(tester).offset,
          lessThanOrEqualTo(
            diffListController(tester).position.maxScrollExtent,
          ),
        );
      },
    );
  });

  group('TerminalFileViewer inline comments (Code & Markdown)', () {
    testWidgets(
      'code viewer: tap line gutter -> inline indicator -> selection Comment -> Send to agent',
      (tester) async {
        String? sentPrompt;
        int? sentCount;
        await _pumpFileViewer(
          tester,
          path: '/repo/lib/main.dart',
          displayPath: '~/repo/lib/main.dart',
          name: 'main.dart',
          subtitle: '~/repo/lib',
          cachedText:
              'void main() {\n  final retries = 3;\n  connect(retries);\n}\n',
          viewportSize: const Size(390, 844),
          onSendComments: (prompt, count) {
            sentPrompt = prompt;
            sentCount = count;
            return true;
          },
        );

        await _addFileLineComment(
          tester,
          2,
          'Make retries configurable',
          expectedTargetLabel: '~/repo/lib/main.dart:L2',
        );
        expect(
          find.byKey(TerminalFileViewer.codeLineCommentIndicatorKeyFor(2)),
          findsOneWidget,
        );
        expect(find.text('1 comment'), findsOneWidget);

        final line3Rect = tester.getRect(find.text('  connect(retries);'));
        await tester.longPressAt(
          Offset(line3Rect.left + 32, line3Rect.center.dy),
        );
        await pumpTransition(tester);

        expect(find.text('Comment'), findsOneWidget);
        await _tapT(tester, find.text('Comment'));
        expect(
          find.byKey(TerminalFileViewer.inlineCommentPopoverKey),
          findsOneWidget,
        );
        expect(find.text('~/repo/lib/main.dart:L3'), findsOneWidget);
        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Log retry attempts',
        );
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.inlineCommentSubmitKey),
        );
        expect(find.text('2 comments'), findsOneWidget);

        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.commentsTrayTriggerKey),
        );
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.sendCommentsButtonKey),
        );

        expect(sentCount, 2);
        expect(
          sentPrompt,
          contains('Inline comments on ~/repo/lib/main.dart:'),
        );
        expect(
          sentPrompt,
          contains(
            '1. [Line 2] "final retries = 3;": Make retries configurable',
          ),
        );
        expect(sentPrompt, contains('2. [Line 3]'));
        expect(sentPrompt, contains('Log retry attempts'));
      },
    );

    testWidgets(
      'markdown viewer: selection context menu Comment resolves heading and sends to agent',
      (tester) async {
        String? sentPrompt;
        int? sentCount;
        await _pumpFileViewer(
          tester,
          path: '/repo/README.md',
          displayPath: '~/repo/README.md',
          name: 'README.md',
          subtitle: '~/repo',
          cachedText:
              '# Overview\n\n## Transport\n\nRoaming reconnects seamlessly.\n',
          viewportSize: const Size(390, 844),
          onSendComments: (prompt, count) {
            sentPrompt = prompt;
            sentCount = count;
            return true;
          },
        );

        final selectionArea = tester.widget<SelectionArea>(
          find.byType(SelectionArea),
        );
        expect(selectionArea.onSelectionChanged, isNotNull);
        expect(selectionArea.contextMenuBuilder, isNotNull);

        final mdBox = tester.getRect(find.byType(SelectionArea));
        await tester.longPressAt(Offset(mdBox.left + 40, mdBox.bottom - 84));
        await pumpTransition(tester);

        expect(find.text('Comment'), findsOneWidget);
        await _tapT(tester, find.text('Comment'));
        expect(
          find.byKey(TerminalFileViewer.inlineCommentPopoverKey),
          findsOneWidget,
        );
        expect(find.text('## Transport'), findsOneWidget);
        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Mention backoff ceiling',
        );
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.sendCommentsButtonKey),
        );

        expect(sentCount, 1);
        expect(sentPrompt, contains('Inline comments on ~/repo/README.md:'));
        expect(sentPrompt, contains('[## Transport]'));
        expect(sentPrompt, contains('Mention backoff ceiling'));
      },
    );
  });

  group('Float/restore persistence & TerminalPage end-to-end', () {
    setUp(() => addTearDown(installNoopWakelock()));

    Future<void> pumpPage(
      WidgetTester tester, {
      required SshTerminalSession session,
    }) async {
      await pumpTerminalPage(
        tester,
        session: session,
        host: buildHost('node-a'),
        viewportSize: const Size(390, 844),
      );
    }

    testWidgets(
      'float/restore persists comments on File & Diff, shows PiP comment badge, '
      'preserves unique IDs after delete+add, and sends to agent end-to-end',
      (tester) async {
        final aux = _buildRepoSession();
        await pumpPage(tester, session: aux);

        await _tapT(tester, find.byTooltip('Files'));
        await _tapT(tester, find.text('main.dart'));
        await _addFileLineComment(tester, 2, 'Rename a');
        await _addFileLineComment(tester, 3, 'Rename b');

        await _tapT(
          tester,
          find.byKey(const ValueKey('terminal-file-viewer-minimize')),
        );
        expect(find.byType(TerminalFilesPanel), findsNothing);

        await _tapT(tester, find.byKey(TerminalFloatingDock.edgeHandleKey));
        final fileItemId = TerminalFloatingItem.idFor('$_testRepo/main.dart');
        final badgeFinder = find.byKey(
          TerminalFloatingDock.cardCommentBadgeKeyFor(fileItemId),
        );
        expect(badgeFinder, findsOneWidget);
        expect(
          find.descendant(of: badgeFinder, matching: find.text('2')),
          findsOneWidget,
        );

        // Restore -> delete comment-1 -> add new comment -> IDs stay unique (comment-2, comment-3).
        await _tapT(
          tester,
          find.byKey(TerminalFloatingDock.cardKeyFor(fileItemId)),
        );
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.text('2 comments'), findsOneWidget);

        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.commentsTrayTriggerKey),
        );
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.commentRemoveKeyFor('comment-1')),
        );
        await _tapT(tester, find.byTooltip('Collapse comments'));
        await _addFileLineComment(tester, 1, 'Add return type');

        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.commentsTrayTriggerKey),
        );
        expect(
          find.byKey(TerminalFileViewer.commentRemoveKeyFor('comment-2')),
          findsOneWidget,
        );
        expect(
          find.byKey(TerminalFileViewer.commentRemoveKeyFor('comment-3')),
          findsOneWidget,
        );

        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.sendCommentsButtonKey),
        );
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byType(TerminalFileViewer), findsNothing);
        final sentText = aux.sent.map(utf8.decode).join();
        expect(sentText, contains('Inline comments on ~/repo/main.dart:'));
        expect(sentText, contains('Rename b'));
        expect(sentText, contains('Add return type'));

        // Persisted floated card has 0 comments (no stale badge) on re-open.
        await _tapT(tester, find.byKey(TerminalFloatingDock.edgeHandleKey));
        expect(badgeFinder, findsNothing);
        await _tapT(
          tester,
          find.byKey(TerminalFloatingDock.cardKeyFor(fileItemId)),
        );
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(
          find.byKey(TerminalFileViewer.commentsTrayTriggerKey),
          findsNothing,
        );
      },
    );

    testWidgets(
      'float/restore persists comments on Git Diff, shows PiP comment badge, '
      'and sends formatted diff prompt to agent end-to-end',
      (tester) async {
        final aux = _buildRepoSession(includeFiles: false);
        final addedLine = parseUnifiedDiffLines(
          _sampleDiff,
        ).firstWhere((l) => l.kind == DiffLineKind.added);
        await pumpPage(tester, session: aux);

        await _tapT(tester, find.byTooltip('Files'));
        await _tapT(tester, find.text('Changes'));
        await _tapT(tester, find.text('app.dart'));
        expect(find.byType(TerminalDiffView), findsOneWidget);

        await _addDiffComment(tester, addedLine.rawIndex, 'Use Duration here');
        await _tapT(
          tester,
          find.byKey(const ValueKey('terminal-diff-viewer-minimize')),
        );
        expect(find.byType(TerminalFilesPanel), findsNothing);

        await _tapT(tester, find.byKey(TerminalFloatingDock.edgeHandleKey));
        final diffItemId = TerminalFloatingItem.idForDiff(
          '$_testRepo/lib/app.dart',
          staged: false,
        );
        final badgeFinder = find.byKey(
          TerminalFloatingDock.cardCommentBadgeKeyFor(diffItemId),
        );
        expect(badgeFinder, findsOneWidget);
        expect(
          find.descendant(of: badgeFinder, matching: find.text('1')),
          findsOneWidget,
        );

        await _tapT(
          tester,
          find.byKey(TerminalFloatingDock.cardKeyFor(diffItemId)),
        );
        expect(find.byType(TerminalDiffView), findsOneWidget);
        expect(find.text('1 comment'), findsOneWidget);

        await _tapT(
          tester,
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
        );
        await _tapT(tester, find.byKey(TerminalDiffView.sendCommentsButtonKey));
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byType(TerminalDiffView), findsNothing);
        final sentText = aux.sent.map(utf8.decode).join();
        expect(sentText, contains('Inline comments on lib/app.dart (diff):'));
        expect(sentText, contains('Use Duration here'));

        await _tapT(tester, find.byKey(TerminalFloatingDock.edgeHandleKey));
        expect(badgeFinder, findsNothing);
        await _tapT(
          tester,
          find.byKey(TerminalFloatingDock.cardKeyFor(diffItemId)),
        );
        expect(find.byType(TerminalDiffView), findsOneWidget);
        expect(
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
          findsNothing,
        );
      },
    );

    testWidgets(
      'restored floated File and Diff sync added/edited/deleted comments on Back',
      (tester) async {
        final aux = _buildRepoSession();
        final parsed = parseUnifiedDiffLines(_sampleDiff);
        final addedLine = parsed.firstWhere(
          (l) => l.kind == DiffLineKind.added,
        );
        final removedLine = parsed.firstWhere(
          (l) => l.kind == DiffLineKind.removed,
        );
        await pumpPage(tester, session: aux);

        // Float main.dart with 1 comment.
        await _tapT(tester, find.byTooltip('Files'));
        await _tapT(tester, find.text('main.dart'));
        await _addFileLineComment(tester, 2, 'Initial file comment');
        await _tapT(
          tester,
          find.byKey(const ValueKey('terminal-file-viewer-minimize')),
        );
        expect(find.byType(TerminalFilesPanel), findsNothing);

        // Float lib/app.dart diff with 1 comment.
        await _tapT(tester, find.byTooltip('Files'));
        await _tapT(tester, find.text('Changes'));
        await _tapT(tester, find.text('app.dart'));
        await _addDiffComment(
          tester,
          addedLine.rawIndex,
          'Initial diff comment',
        );
        await _tapT(
          tester,
          find.byKey(const ValueKey('terminal-diff-viewer-minimize')),
        );
        expect(find.byType(TerminalFilesPanel), findsNothing);

        final fileItemId = TerminalFloatingItem.idFor('$_testRepo/main.dart');
        final diffItemId = TerminalFloatingItem.idForDiff(
          '$_testRepo/lib/app.dart',
          staged: false,
        );

        // Restore floated File, edit 1st comment, add 2nd, tap Back.
        await _tapT(tester, find.byKey(TerminalFloatingDock.edgeHandleKey));
        await _tapT(
          tester,
          find.byKey(TerminalFloatingDock.cardKeyFor(fileItemId)),
        );
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.commentsTrayTriggerKey),
        );
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.commentEditKeyFor('comment-1')),
        );
        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Edited file comment',
        );
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.inlineCommentSubmitKey),
        );
        await _addFileLineComment(tester, 3, 'Second file comment');
        await _tapT(tester, find.byTooltip('Back'));

        await _tapT(tester, find.byKey(TerminalFloatingDock.edgeHandleKey));
        expect(
          find.descendant(
            of: find.byKey(
              TerminalFloatingDock.cardCommentBadgeKeyFor(fileItemId),
            ),
            matching: find.text('2'),
          ),
          findsOneWidget,
        );

        // Restore floated Diff, add 2nd comment, delete 1st, tap Back.
        await _tapT(
          tester,
          find.byKey(TerminalFloatingDock.cardKeyFor(diffItemId)),
        );
        await _addDiffComment(
          tester,
          removedLine.rawIndex,
          'Second diff comment',
        );
        await _tapT(
          tester,
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
        );
        await _tapT(
          tester,
          find.byKey(TerminalDiffView.commentRemoveKeyFor('comment-1')),
        );
        await _tapT(tester, find.byTooltip('Collapse comments'));
        await _tapT(tester, find.byTooltip('Back'));

        await _tapT(tester, find.byKey(TerminalFloatingDock.edgeHandleKey));
        expect(
          find.descendant(
            of: find.byKey(
              TerminalFloatingDock.cardCommentBadgeKeyFor(diffItemId),
            ),
            matching: find.text('1'),
          ),
          findsOneWidget,
        );
        await _tapT(
          tester,
          find.byKey(TerminalFloatingDock.cardKeyFor(diffItemId)),
        );
        await _tapT(
          tester,
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
        );
        expect(find.text('Second diff comment'), findsOneWidget);
        expect(find.text('Initial diff comment'), findsNothing);
      },
    );

    testWidgets(
      'File Viewer and Diff Viewer wrap inline comments in DEC Mode 2004 bracketed paste + 120ms Enter',
      (tester) async {
        final aux = _buildRepoSession();
        final harness = await pumpTerminalPage(
          tester,
          session: aux,
          host: buildHost('node-a'),
          viewportSize: const Size(390, 844),
        );
        harness.controller.writeTerminal('\x1b[?2004h');
        await tester.pump();

        // 1. File Viewer
        await _tapT(tester, find.byTooltip('Files'));
        await _tapT(tester, find.text('main.dart'));
        await _addFileLineComment(tester, 2, 'Rename a');
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.commentsTrayTriggerKey),
        );

        aux.sent.clear();
        await tester.tap(find.byKey(TerminalFileViewer.sendCommentsButtonKey));
        await tester.pump();

        final fileChunksBeforeEnter = aux.sent.map(utf8.decode).toList();
        expect(fileChunksBeforeEnter, hasLength(1));
        expect(fileChunksBeforeEnter.single, startsWith('\x1b[200~'));
        expect(fileChunksBeforeEnter.single, endsWith('\x1b[201~'));
        expect(
          fileChunksBeforeEnter.single,
          contains(
            'Inline comments on ~/repo/main.dart:\n1. [Line 2] "final a = 1;": Rename a',
          ),
        );

        await tester.pump(const Duration(milliseconds: 100));
        expect(aux.sent, hasLength(1));
        await tester.pump(const Duration(milliseconds: 30));
        expect(aux.sent.map(utf8.decode).toList(), [
          fileChunksBeforeEnter.single,
          '\r',
        ]);
        await pumpTransition(tester);

        // 2. Diff Viewer
        final addedLine = parseUnifiedDiffLines(
          _sampleDiff,
        ).firstWhere((l) => l.kind == DiffLineKind.added);
        await _tapT(tester, find.byTooltip('Files'));
        await _tapT(tester, find.text('Changes'));
        await _tapT(tester, find.text('app.dart'));
        await _addDiffComment(tester, addedLine.rawIndex, 'Use Duration here');
        await _tapT(
          tester,
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
        );

        aux.sent.clear();
        await tester.tap(find.byKey(TerminalDiffView.sendCommentsButtonKey));
        await tester.pump();

        final diffChunksBeforeEnter = aux.sent.map(utf8.decode).toList();
        expect(diffChunksBeforeEnter, hasLength(1));
        expect(diffChunksBeforeEnter.single, startsWith('\x1b[200~'));
        expect(diffChunksBeforeEnter.single, endsWith('\x1b[201~'));
        expect(
          diffChunksBeforeEnter.single,
          contains('Inline comments on lib/app.dart (diff):\n'),
        );
        expect(diffChunksBeforeEnter.single, contains('Use Duration here'));

        await tester.pump(const Duration(milliseconds: 100));
        expect(aux.sent, hasLength(1));
        await tester.pump(const Duration(milliseconds: 30));
        expect(aux.sent.map(utf8.decode).toList(), [
          diffChunksBeforeEnter.single,
          '\r',
        ]);
        await pumpTransition(tester);
      },
    );

    testWidgets(
      'standalone TerminalFileViewerPage fallback uses bracketed paste and still submits 120ms Enter after popping',
      (tester) async {
        final aux = _buildRepoSession();
        final controller = await connectTerminalController(
          session: aux,
          waitInitialPoll: false,
        );
        controller.writeTerminal('\x1b[?2004h');

        final navKey = GlobalKey<NavigatorState>();
        await pumpTerminalApp(
          tester,
          Navigator(
            key: navKey,
            onGenerateRoute: (_) => MaterialPageRoute<void>(
              builder: (_) => const SizedBox.expand(),
            ),
          ),
          scaffold: false,
          viewportSize: const Size(390, 844),
        );

        // Push with zero-duration reverse transition so _pop unmounts the page
        // before the 120ms delayed Enter timer fires.
        unawaited(
          navKey.currentState!.push<bool>(
            PageRouteBuilder<bool>(
              transitionDuration: Duration.zero,
              reverseTransitionDuration: Duration.zero,
              pageBuilder: (_, _, _) => TerminalFileViewerPage(
                session: controller,
                palette: _palette,
                brightness: Brightness.dark,
                path: '$_testRepo/main.dart',
              ),
            ),
          ),
        );
        await pumpTransition(tester);
        expect(find.byType(TerminalFileViewerPage), findsOneWidget);
        await pumpUntilCondition(
          tester,
          () => find
              .byKey(TerminalFileViewer.codeLineGutterKeyFor(2))
              .evaluate()
              .isNotEmpty,
        );

        await _addFileLineComment(tester, 2, 'Keep this final');
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.commentsTrayTriggerKey),
        );

        aux.sent.clear();
        await tester.tap(find.byKey(TerminalFileViewer.sendCommentsButtonKey));
        await tester.pump();

        // Page popped and unmounted immediately, while Enter is still pending.
        expect(find.byType(TerminalFileViewerPage), findsNothing);
        final chunks = aux.sent.map(utf8.decode).toList();
        expect(chunks, hasLength(1));
        expect(chunks.single, startsWith('\x1b[200~'));
        expect(chunks.single, endsWith('\x1b[201~'));
        expect(
          chunks.single,
          contains(
            'Inline comments on ~/repo/main.dart:\n1. [Line 2] "final a = 1;": Keep this final',
          ),
        );

        await tester.pump(const Duration(milliseconds: 100));
        expect(aux.sent, hasLength(1));
        await tester.pump(const Duration(milliseconds: 30));
        expect(aux.sent.map(utf8.decode).toList(), [chunks.single, '\r']);
      },
    );
  });

  group('TUI inline comments', () {
    Future<
      ({
        TerminalWorkspaceController workspace,
        ControllableAuxSession session,
        ThemeController themeController,
      })
    >
    pumpCommentTerminalPage(
      WidgetTester tester, {
      TermState? initialState,
      String output = 'ERROR: connection refused on :8080\r\nretrying in 2s...',
    }) async {
      final session = ControllableAuxSession(state: initialState);
      final harness = await pumpTerminalPage(
        tester,
        session: session,
        hostName: 'node-1',
        viewportSize: const Size(420, 844),
      );
      session.emitStdout(output);
      await tester.pump();
      return (
        workspace: harness.workspace,
        session: session,
        themeController: harness.themeController,
      );
    }

    Future<void> selectFirstRowAndTapComment(WidgetTester tester) async {
      final vtState = tester.state<VtTerminalViewState>(
        find.byType(VtTerminalView),
      );
      vtState.setSelection(
        const GridPoint.viewport(0, 0),
        const GridPoint.viewport(24, 0),
      );
      await tester.pump(const Duration(milliseconds: 200));

      final toolbar = tester.widget<AdaptiveTextSelectionToolbar>(
        find.byType(AdaptiveTextSelectionToolbar),
      );
      expect(toolbar.buttonItems, hasLength(3));
      expect(toolbar.buttonItems![0].type, ContextMenuButtonType.copy);
      expect(toolbar.buttonItems![1].type, ContextMenuButtonType.selectAll);
      expect(toolbar.buttonItems![2].label, 'Comment');

      await _tapT(tester, find.text('Comment'));
    }

    group('domain prompt formatting with summary', () {
      test(
        'formatTerminalViewerCommentsPrompt, Output, and WebPage prompts append trimmed summary',
        () {
          final viewerComments = [
            _comment(
              'comment-1',
              'lib/app.dart:L12',
              'Rename x to count',
              lineNumber: 12,
              snippet: 'final x = 1;',
            ),
          ];
          expect(
            formatTerminalViewerCommentsPrompt(
              displayPath: 'lib/app.dart',
              comments: viewerComments,
              summary: '   Please keep tests green.  ',
            ),
            'Inline comments on lib/app.dart:\n1. [Line 12] "final x = 1;": Rename x to count\n\nPlease keep tests green.',
          );
          expect(
            formatTerminalViewerCommentsPrompt(
              displayPath: 'lib/app.dart',
              comments: viewerComments,
              isDiff: true,
              summary: '   ',
            ),
            'Inline comments on lib/app.dart (diff):\n1. [Line 12] "final x = 1;": Rename x to count',
          );

          expect(
            formatTerminalOutputCommentsPrompt(comments: const []),
            'Inline comments on terminal output: (none)',
          );
          expect(
            formatTerminalOutputCommentsPrompt(
              comments: [
                _comment(
                  'comment-1',
                  'ERROR: connection refused',
                  'Check why port 8080 is down',
                  kind: TerminalInlineCommentKind.quote,
                  anchor: 'Terminal output',
                  snippet: 'ERROR: connection refused\n  on :8080',
                ),
                _comment(
                  'comment-2',
                  'retrying in 2s',
                  'Add exponential backoff',
                  kind: TerminalInlineCommentKind.quote,
                  anchor: 'Terminal output',
                  snippet: 'retrying in 2s',
                ),
              ],
              summary: 'Fix both before retrying.',
            ),
            'Inline comments on terminal output:\n'
            '1. "ERROR: connection refused on :8080": Check why port 8080 is down\n'
            '2. "retrying in 2s": Add exponential backoff\n\nFix both before retrying.',
          );

          expect(
            formatWebPageCommentsPrompt(
              url: 'http://workstation-a.tunn:5173/dashboard',
              comments: [
                _comment(
                  'comment-1',
                  'ACTIVE TUNNELS',
                  'Shorten to TUNNELS',
                  kind: TerminalInlineCommentKind.text,
                  anchor: '.kpi .label',
                ),
              ],
              summary: 'Match mobile spacing',
            ),
            'Inline UI comments on http://workstation-a.tunn:5173/dashboard:\n'
            '1. [Text] "ACTIVE TUNNELS" (.kpi .label): Shorten to TUNNELS\n\nMatch mobile spacing',
          );
        },
      );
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

          await pumpTerminalApp(
            tester,
            TerminalComposeInputBar(
              palette: _tuiPalette,
              brightness: Brightness.dark,
              controller: controller,
              onSend: sent.add,
              onInsert: inserted.add,
              modifiersArmed: () => false,
              onModifierChord: (_) {},
              queuedCommentCount: 2,
              onOpenComments: () => openedComments++,
            ),
          );

          expect(find.byType(Badge), findsOneWidget);
          expect(find.text('2'), findsOneWidget);
          expect(
            tester
                .widget<IconButton>(
                  find.widgetWithIcon(IconButton, Icons.send_rounded),
                )
                .onPressed,
            isNotNull,
          );

          await tester.tap(find.byTooltip('Send'));
          await tester.pump();
          expect(openedComments, 1);
          expect(sent, isEmpty);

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

          await tester.tap(find.byTooltip('Insert without Enter'));
          await tester.pump();
          expect(inserted, ['Overall summary']);
          expect(controller.text, isEmpty);
        },
      );
    });

    group('TerminalInlineCommentsReviewTray summary input', () {
      testWidgets(
        'renders unfocused summary field with clear button and zero overflow under phone keyboard viewInsets',
        (tester) async {
          final summaryController = TextEditingController();
          addTearDown(summaryController.dispose);
          const summaryKey = Key('tray_summary_field');
          const sendButtonKey = Key('review-send-button');

          await pumpTerminalApp(
            tester,
            MediaQuery(
              data: const MediaQueryData(
                size: Size(390, 844),
                viewInsets: EdgeInsets.only(bottom: 336),
                padding: EdgeInsets.only(bottom: 34),
              ),
              child: Material(
                child: Align(
                  alignment: Alignment.bottomCenter,
                  child: TerminalInlineCommentsReviewTray(
                    comments: [
                      _comment(
                        'comment-1',
                        'retry backoff starts at 200ms',
                        'Start at 500ms instead.',
                        kind: TerminalInlineCommentKind.quote,
                        anchor: 'Terminal output',
                        snippet: 'retry backoff starts at 200ms',
                      ),
                    ],
                    palette: _tuiPalette,
                    brightness: Brightness.dark,
                    sending: false,
                    onCollapse: () {},
                    onRemoveComment: (_) {},
                    onSendComments: () {},
                    summaryController: summaryController,
                    summaryFieldKey: summaryKey,
                    sendButtonKey: sendButtonKey,
                  ),
                ),
              ),
            ),
            scaffold: false,
            viewportSize: const Size(390, 844),
          );
          await pumpTransition(tester);

          expect(tester.takeException(), isNull);
          expect(find.byKey(summaryKey), findsOneWidget);
          expect(find.byKey(sendButtonKey), findsOneWidget);
          final editable = tester.widget<EditableText>(
            find.descendant(
              of: find.byKey(summaryKey),
              matching: find.byType(EditableText),
            ),
          );
          expect(editable.focusNode.hasFocus, isFalse);
          expect(find.byTooltip('Clear summary'), findsNothing);

          await tester.enterText(
            find.byKey(summaryKey),
            'Keep existing tests green',
          );
          await tester.pump();
          expect(tester.takeException(), isNull);
          expect(find.byTooltip('Clear summary'), findsOneWidget);

          await tester.tap(find.byTooltip('Clear summary'));
          await tester.pump();
          expect(summaryController.text, isEmpty);
          expect(find.byTooltip('Clear summary'), findsNothing);
        },
      );
    });

    group('File Viewer & Diff Viewer summary wiring', () {
      testWidgets('File Viewer includes summary on send', (tester) async {
        String? lastPrompt;
        await _pumpFileViewer(
          tester,
          path: '/repo/main.dart',
          displayPath: 'main.dart',
          name: 'main.dart',
          subtitle: '/repo',
          cachedText: 'void main() {}\n',
          palette: _tuiPalette,
          comments: [
            _comment(
              'comment-1',
              'main.dart:L1',
              'Add args',
              lineNumber: 1,
              snippet: 'void main() {}',
            ),
          ],
          initialTrayOpen: true,
          onSendComments: (prompt, _) {
            lastPrompt = prompt;
            return true;
          },
        );

        await tester.enterText(
          find.byKey(TerminalFileViewer.commentsSummaryFieldKey),
          'Ship this today',
        );
        await tester.pump();
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.sendCommentsButtonKey),
        );

        expect(
          lastPrompt,
          'Inline comments on main.dart:\n1. [Line 1] "void main() {}": Add args\n\nShip this today',
        );
      });

      testWidgets('Diff Viewer includes summary on send and clears it on send', (
        tester,
      ) async {
        String? lastPrompt;
        await _pumpDiffView(
          tester,
          path: '/repo/app.dart',
          displayPath: 'app.dart',
          name: 'app.dart',
          subtitle: 'Unstaged',
          text: '@@ -1,1 +1,1 @@\n-old\n+new\n',
          palette: _tuiPalette,
          initialComments: [
            _comment(
              'comment-1',
              'app.dart:L1',
              'Check nullability',
              lineNumber: 1,
              snippet: '+ new',
            ),
          ],
          initialTrayOpen: true,
          onSendComments: (prompt, _) {
            lastPrompt = prompt;
            return true;
          },
        );

        await tester.enterText(
          find.byKey(TerminalDiffView.commentsSummaryFieldKey),
          'Needs unit tests',
        );
        await tester.pump();
        await _tapT(tester, find.byKey(TerminalDiffView.sendCommentsButtonKey));

        expect(
          lastPrompt,
          'Inline comments on app.dart (diff):\n1. [Line 1] "+ new": Check nullability\n\nNeeds unit tests',
        );
      });
    });

    group('TerminalPage TUI select-comment flow', () {
      testWidgets(
        'direct Send to agent sends single comment without queueing or auto-opening Compose Bar',
        (tester) async {
          final h = await pumpCommentTerminalPage(tester);
          expect(find.byType(TerminalComposeInputBar), findsNothing);
          expect(h.themeController.terminalInputLineMode, isFalse);

          await selectFirstRowAndTapComment(tester);
          expect(find.byKey(TerminalPage.tuiCommentPopoverKey), findsOneWidget);
          expect(find.text('Terminal output'), findsOneWidget);

          await tester.enterText(
            find.byKey(TerminalPage.tuiCommentInputKey),
            'Why is port 8080 refused?',
          );
          await _tapT(tester, find.byKey(TerminalPage.tuiCommentSendButtonKey));
          await tester.pump(const Duration(milliseconds: 150));

          expect(find.byKey(TerminalPage.tuiCommentPopoverKey), findsNothing);
          expect(find.byType(TerminalComposeInputBar), findsNothing);
          expect(
            h.session.sent.map(utf8.decode).join(),
            contains(
              'Inline comments on terminal output:\n1. "ERROR: connection refused": Why is port 8080 refused?',
            ),
          );
        },
      );

      testWidgets(
        'Add comment auto-opens Compose Bar unfocused, isolates per tab, and ReviewTray sends comments + summary',
        (tester) async {
          final h = await pumpCommentTerminalPage(
            tester,
            initialState: _twoTabState(),
          );
          expect(find.byType(TerminalComposeInputBar), findsNothing);
          expect(h.themeController.terminalInputLineMode, isFalse);

          await selectFirstRowAndTapComment(tester);
          await tester.enterText(
            find.byKey(TerminalPage.tuiCommentInputKey),
            'Check server logs',
          );
          await _tapT(tester, find.byKey(TerminalPage.tuiCommentSubmitKey));

          expect(find.byType(TerminalComposeInputBar), findsOneWidget);
          expect(h.themeController.terminalInputLineMode, isFalse);
          final composeField = tester.widget<TextField>(
            _inCompose(find.byType(TextField)),
          );
          expect(composeField.focusNode?.hasFocus ?? false, isFalse);
          expect(_inCompose(find.byType(Badge)), findsOneWidget);
          expect(_inCompose(find.text('1')), findsOneWidget);

          // Per-tab isolation: switch to tab-2 and back to tab-1.
          await h.workspace.activeSession!.selectTab('tab-2');
          await pumpTransition(tester);
          expect(_inCompose(find.byType(Badge)), findsNothing);

          await h.workspace.activeSession!.selectTab('tab-1');
          await pumpTransition(tester);
          expect(_inCompose(find.byType(Badge)), findsOneWidget);

          await tester.enterText(
            _inCompose(find.byType(TextField)),
            'Please fix urgently',
          );
          await tester.pump();
          await _tapT(tester, _inCompose(find.byTooltip('Send')));

          expect(find.byKey(TerminalPage.tuiCommentsTrayKey), findsOneWidget);
          expect(
            tester
                .widget<TextField>(
                  find.byKey(TerminalPage.tuiCommentsSummaryFieldKey),
                )
                .controller
                ?.text,
            'Please fix urgently',
          );

          await _tapT(
            tester,
            find.byKey(TerminalPage.tuiCommentsTraySendButtonKey),
          );
          await tester.pump(const Duration(milliseconds: 150));

          expect(find.byKey(TerminalPage.tuiCommentsTrayKey), findsNothing);
          expect(_inCompose(find.byType(Badge)), findsNothing);
          expect(composeField.controller?.text, isEmpty);
          expect(
            h.session.sent.map(utf8.decode).join(),
            contains(
              'Inline comments on terminal output:\n1. "ERROR: connection refused": Check server logs\n\nPlease fix urgently',
            ),
          );
        },
      );

      testWidgets(
        'editing a queued comment and tapping Send to agent sends updated queue + summary and clears both',
        (tester) async {
          final h = await pumpCommentTerminalPage(
            tester,
            initialState: _twoTabState(),
          );

          await selectFirstRowAndTapComment(tester);
          await tester.enterText(
            find.byKey(TerminalPage.tuiCommentInputKey),
            'Initial note',
          );
          await _tapT(tester, find.byKey(TerminalPage.tuiCommentSubmitKey));

          await tester.enterText(
            _inCompose(find.byType(TextField)),
            'Summary text',
          );
          await tester.pump();
          await _tapT(tester, _inCompose(find.byTooltip('Send')));
          await _tapT(
            tester,
            find.byKey(TerminalPage.tuiCommentEditKeyFor('comment-1')),
          );

          expect(find.byKey(TerminalPage.tuiCommentPopoverKey), findsOneWidget);
          await tester.enterText(
            find.byKey(TerminalPage.tuiCommentInputKey),
            'Updated note',
          );
          await _tapT(tester, find.byKey(TerminalPage.tuiCommentSendButtonKey));
          await tester.pump(const Duration(milliseconds: 150));

          expect(find.byKey(TerminalPage.tuiCommentPopoverKey), findsNothing);
          expect(find.byKey(TerminalPage.tuiCommentsTrayKey), findsNothing);
          expect(_inCompose(find.byType(Badge)), findsNothing);
          expect(
            h.session.sent.map(utf8.decode).join(),
            contains(
              'Inline comments on terminal output:\n1. "ERROR: connection refused": Updated note\n\nSummary text',
            ),
          );
        },
      );

      testWidgets(
        'wraps terminal output inline comments in DEC Mode 2004 bracketed paste + 120ms Enter',
        (tester) async {
          final h = await pumpCommentTerminalPage(tester);
          h.workspace.activeSession!.writeTerminal('\x1b[?2004h');
          await tester.pump();

          await selectFirstRowAndTapComment(tester);
          await tester.enterText(
            find.byKey(TerminalPage.tuiCommentInputKey),
            'Check listener port',
          );

          h.session.sent.clear();
          await tester.tap(find.byKey(TerminalPage.tuiCommentSendButtonKey));
          await tester.pump();

          final chunksBeforeEnter = h.session.sent.map(utf8.decode).toList();
          expect(chunksBeforeEnter, hasLength(1));
          expect(chunksBeforeEnter.single, startsWith('\x1b[200~'));
          expect(chunksBeforeEnter.single, endsWith('\x1b[201~'));
          expect(
            chunksBeforeEnter.single,
            contains(
              'Inline comments on terminal output:\n1. "ERROR: connection refused": Check listener port',
            ),
          );

          await tester.pump(const Duration(milliseconds: 100));
          expect(h.session.sent, hasLength(1));
          await tester.pump(const Duration(milliseconds: 30));
          expect(h.session.sent.map(utf8.decode).toList(), [
            chunksBeforeEnter.single,
            '\r',
          ]);
        },
      );
    });
  });

  group('buildTerminalInlineCommentsOverlayLayers', () {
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

    Future<void> pumpLayers(
      WidgetTester tester, {
      List<TerminalInlineComment> comments = const [sampleComment],
      TerminalInlineCommentDraft? activeDraft,
      bool showTray = false,
      bool showTrayTrigger = false,
      bool wrapPopoverInSafeArea = false,
      VoidCallback? onOpenTray,
      VoidCallback? onCloseTray,
      VoidCallback? onSendComments,
      VoidCallback? onSaveComment,
      VoidCallback? onSendDraftToAgent,
    }) async {
      final commentCtrl = TextEditingController();
      final summaryCtrl = TextEditingController();
      addTearDown(() {
        commentCtrl.dispose();
        summaryCtrl.dispose();
      });
      await pumpTerminalApp(
        tester,
        Builder(
          builder: (context) => Stack(
            fit: StackFit.expand,
            children: [
              const SizedBox.expand(),
              ...buildTerminalInlineCommentsOverlayLayers(
                context: context,
                comments: comments,
                activeDraft: activeDraft,
                showTray: showTray,
                sending: false,
                palette: AppPalette.tunn,
                brightness: Brightness.dark,
                commentController: commentCtrl,
                summaryController: summaryCtrl,
                showTrayTrigger: showTrayTrigger,
                wrapPopoverInSafeArea: wrapPopoverInSafeArea,
                onOpenTray: onOpenTray,
                onCloseTray: onCloseTray ?? () {},
                onRemoveComment: (_) {},
                onEditComment: (_) {},
                onClearAll: () {},
                onSendComments: onSendComments ?? () {},
                onCancelDraft: () {},
                onSaveComment: onSaveComment ?? () {},
                onSendDraftToAgent: onSendDraftToAgent ?? () {},
                keys: testKeys,
              ),
            ],
          ),
        ),
      );
    }

    testWidgets(
      'renders tray trigger, tray with scrim dismiss, and SafeArea popover',
      (tester) async {
        var opened = 0;
        await pumpLayers(
          tester,
          showTrayTrigger: true,
          onOpenTray: () => opened += 1,
        );
        expect(find.byKey(const ValueKey('overlay-trigger')), findsOneWidget);
        await tester.tap(find.byKey(const ValueKey('overlay-trigger')));
        expect(opened, 1);

        var closed = 0, sent = 0;
        await pumpLayers(
          tester,
          showTray: true,
          onCloseTray: () => closed += 1,
          onSendComments: () => sent += 1,
        );
        expect(find.byKey(const ValueKey('overlay-tray')), findsOneWidget);
        await tester.tap(find.byKey(const ValueKey('overlay-tray-send')));
        expect(sent, 1);
        await tester.tapAt(const Offset(10, 10));
        expect(closed, 1);

        var saved = 0, sentDraft = 0;
        await pumpLayers(
          tester,
          comments: const [],
          activeDraft: sampleDraft,
          wrapPopoverInSafeArea: true,
          onSaveComment: () => saved += 1,
          onSendDraftToAgent: () => sentDraft += 1,
        );
        expect(find.byKey(const ValueKey('overlay-popover')), findsOneWidget);
        expect(
          find.ancestor(
            of: find.byKey(const ValueKey('overlay-popover')),
            matching: find.byType(SafeArea),
          ),
          findsOneWidget,
        );
        await tester.enterText(
          find.byKey(const ValueKey('overlay-input')),
          'Looks good',
        );
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('overlay-submit')));
        expect(saved, 1);
        await tester.tap(find.byKey(const ValueKey('overlay-popover-send')));
        expect(sentDraft, 1);
      },
    );

    testWidgets(
      'Windows File and Diff viewers format inline comment displayPath via formatRemotePathForAgentPrompt (never /D:/... or PowerShell quotes)',
      (tester) async {
        final sftp = FakeSftpSession(
          home: '/C:/Users/Alice Smith',
          tree: {
            '/D:/repo/lib': [sftpFile('/D:/repo/lib/app.dart', 'app.dart')],
          },
          files: {
            '/D:/repo/lib/app.dart': Uint8List.fromList(
              utf8.encode('void main() {\n  final x = 1;\n}\n'),
            ),
          },
          listMissingAsEmpty: true,
        );
        final aux = ControllableAuxSession(
          state: const TermState(cwd: '/D:/repo'),
          sftpSession: sftp,
          gitDiffs: {
            ('/D:/repo', '', false): const NodeGitDiff(diff: _sampleDiff),
          },
        );

        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(aux),
        );
        addTearDown(workspace.dispose);
        final session = workspace.open(
          buildHost('win-box', platform: 'windows/amd64'),
        );
        await session.connect();

        // 1. File Viewer on non-home Windows drive /D:/repo/lib/app.dart.
        final filePrompts = <String>[];
        await pumpTerminalApp(
          tester,
          TerminalFileViewerPage(
            session: session,
            palette: _palette,
            brightness: Brightness.dark,
            path: '/D:/repo/lib/app.dart',
            onSendComments: (prompt, count) {
              filePrompts.add(prompt);
              return true;
            },
          ),
          scaffold: false,
        );
        await pumpTransition(tester);
        await _addFileLineComment(tester, 2, 'Rename x');
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.commentsTrayTriggerKey),
        );
        await _tapT(
          tester,
          find.byKey(TerminalFileViewer.sendCommentsButtonKey),
        );

        expect(filePrompts, hasLength(1));
        expect(
          filePrompts.single,
          contains('Inline comments on D:/repo/lib/app.dart:'),
        );
        expect(filePrompts.single, isNot(contains('/D:/repo/lib/app.dart')));
        expect(filePrompts.single, isNot(contains("'D:/repo/lib/app.dart'")));

        // 2. Diff Viewer with empty relativePath falls back to formatted D:/... (never /D:/...).
        final diffPrompts = <String>[];
        await pumpTerminalApp(
          tester,
          TerminalDiffViewerPage(
            session: session,
            palette: _palette,
            brightness: Brightness.dark,
            path: '/D:/repo/lib/app.dart',
            repo: '/D:/repo',
            relativePath: '',
            onSendComments: (prompt, count) {
              diffPrompts.add(prompt);
              return true;
            },
          ),
          scaffold: false,
        );
        await pumpTransition(tester);
        final addedIndex = parseUnifiedDiffLines(
          _sampleDiff,
        ).firstWhere((l) => l.kind == DiffLineKind.added).rawIndex;
        await _addDiffComment(tester, addedIndex, 'Check timeout');
        await _tapT(
          tester,
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
        );
        await _tapT(tester, find.byKey(TerminalDiffView.sendCommentsButtonKey));

        expect(diffPrompts, hasLength(1));
        expect(
          diffPrompts.single,
          contains('Inline comments on D:/repo/lib/app.dart (diff):'),
        );
        expect(diffPrompts.single, isNot(contains('/D:/repo/lib/app.dart')));
      },
    );
  });
}
