import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_dev_preview_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_inline_comments.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}

class _FakeSftp implements SftpSession {
  _FakeSftp({required this.home, required this.tree, required this.files});

  final String home;
  final Map<String, List<SftpEntry>> tree;
  final Map<String, Uint8List> files;

  @override
  Future<String> resolve(String path) async => path == '.' ? home : path;

  @override
  Future<List<SftpEntry>> list(String path) async =>
      tree[path] ?? const <SftpEntry>[];

  @override
  Future<Uint8List> read(
    String path, {
    void Function(int bytesRead, int? total)? onProgress,
  }) async {
    final bytes = files[path];
    if (bytes == null) {
      throw StateError('Missing file: $path');
    }
    return bytes;
  }

  @override
  Future<SftpEntry?> stat(String path) async => null;

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {}

  @override
  Future<void> makeDirectory(String path) async {}

  @override
  Future<void> delete(SftpEntry entry) async {}

  @override
  Future<void> rename(String from, String to) async {}

  @override
  Future<void> close() async {}
}

class _AuxTerminalSession extends TrackableTerminalSession
    implements SshSessionAux {
  _AuxTerminalSession({
    required this.sftp,
    required this.cwd,
    this.execResults = const {},
  });

  final SftpSession sftp;
  final String cwd;
  final Map<String, ExecOutput> execResults;

  @override
  Future<TermState?> fetchState() async => TermState(cwd: cwd);

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async => TermState(cwd: this.cwd);

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  void resetCtrlBackoff() {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async {
    return execResults[command] ??
        const ExecOutput(stdout: '', stderr: '', exitCode: 0);
  }

  @override
  Future<SftpSession> openSftp() async => sftp;
}

class _MapTerminalRepository implements SshTerminalRepository {
  _MapTerminalRepository(this._sessionsByHostId);

  final Map<String, SshTerminalSession> _sessionsByHostId;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) async {
    return _sessionsByHostId[host.id] ?? TrackableTerminalSession();
  }
}

SftpEntry _fileEntry(String path, String name, {int size = 100}) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.file, size: size);

class _TestDevPreviewBridge implements TerminalDevPreviewWebViewBridge {
  _TestDevPreviewBridge({required this.initialUrl});

  final String initialUrl;

  @override
  Widget buildView(BuildContext context) {
    return ColoredBox(
      color: const Color(0xFF101418),
      child: Center(child: Text('Preview: $initialUrl')),
    );
  }

  @override
  Future<void> loadUrl(String url) async {}

  @override
  Future<void> reload() async {}

  @override
  Future<Uint8List?> takeSnapshot() async => null;

  @override
  Future<TerminalDevPreviewSelection?> readTextSelection() async => null;

  @override
  Future<void> setElementPickerEnabled(bool enabled) async {}

  @override
  Future<TerminalDevPreviewSelection?> consumePickedElement() async => null;

  @override
  Future<void> dispose() async {}
}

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

void main() {
  const palette = AppPalette.tokyoNight;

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

        final context1 = lines.firstWhere(
          (l) => l.rawLine.contains('final String title;'),
        );
        expect(context1.kind, DiffLineKind.context);
        expect(context1.oldLineNumber, 10);
        expect(context1.newLineNumber, 10);

        final removed = lines.firstWhere((l) => l.kind == DiffLineKind.removed);
        expect(removed.oldLineNumber, 11);
        expect(removed.newLineNumber, isNull);
        expect(removed.primaryLineNumber, 11);

        final added = lines
            .where((l) => l.kind == DiffLineKind.added)
            .toList(growable: false);
        expect(added.length, 2);
        expect(added[0].newLineNumber, 11);
        expect(added[0].oldLineNumber, isNull);
        expect(added[1].newLineNumber, 12);

        final context2 = lines.firstWhere(
          (l) => l.rawLine.contains('void run()'),
        );
        expect(context2.oldLineNumber, 12);
        expect(context2.newLineNumber, 13);
      },
    );

    test('findMarkdownHeadingForSelection locates nearest heading outside '
        'code fences', () {
      const md = '''# Project Guide

Intro paragraph text.

## Architecture

```bash
# not a heading
echo "inside fence"
```

The transport layer handles roaming reconnects cleanly.

### Details

Specific detail sentence here.
''';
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
    });

    test('findCodeLineNumberForSelection resolves 1-based line numbers', () {
      const code = 'void main() {\n  final x = 42;\n  print(x);\n}\n';
      expect(findCodeLineNumberForSelection(code, 'void main()'), 1);
      expect(findCodeLineNumberForSelection(code, 'final x = 42;'), 2);
      expect(findCodeLineNumberForSelection(code, 'print(x);'), 3);
      expect(findCodeLineNumberForSelection(code, 'missing'), isNull);
    });

    test('formatTerminalViewerCommentsPrompt formats file, diff, staged diff, '
        'lines, hunks, quotes, and long snippets', () {
      expect(
        formatTerminalViewerCommentsPrompt(
          displayPath: 'lib/app.dart',
          comments: const <TerminalInlineComment>[],
        ),
        'Inline comments on lib/app.dart: (none)',
      );

      final longSnippet = 'a' * 140;
      final filePrompt = formatTerminalViewerCommentsPrompt(
        displayPath: 'docs/spec.md',
        comments: [
          const TerminalInlineComment(
            id: 'comment-1',
            kind: TerminalInlineCommentKind.line,
            targetLabel: 'docs/spec.md:L12',
            anchor: 'docs/spec.md:L12',
            lineNumber: 12,
            snippet: 'final   timeout = 15;\n',
            comment: 'Make configurable via env',
          ),
          const TerminalInlineComment(
            id: 'comment-2',
            kind: TerminalInlineCommentKind.line,
            targetLabel: 'docs/spec.md:L20',
            anchor: 'docs/spec.md:L20',
            lineNumber: 20,
            comment: 'Missing doc comment',
          ),
          const TerminalInlineComment(
            id: 'comment-3',
            kind: TerminalInlineCommentKind.quote,
            targetLabel: 'roaming reconnects',
            anchor: '## Architecture',
            snippet: 'roaming reconnects',
            comment: 'Clarify backoff cap',
          ),
          TerminalInlineComment(
            id: 'comment-4',
            kind: TerminalInlineCommentKind.quote,
            targetLabel: 'long quote',
            anchor: 'docs/spec.md',
            snippet: longSnippet,
            comment: 'Trim this paragraph',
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

      final diffPrompt = formatTerminalViewerCommentsPrompt(
        displayPath: 'lib/app.dart',
        isDiff: true,
        comments: const [
          TerminalInlineComment(
            id: 'comment-1',
            kind: TerminalInlineCommentKind.hunk,
            targetLabel: '@@ -10,4 +10,5 @@ class App {',
            anchor: 'lib/app.dart',
            comment: 'Split into helper class',
          ),
        ],
      );
      expect(
        diffPrompt,
        'Inline comments on lib/app.dart (diff):\n'
        '1. [Hunk @@ -10,4 +10,5 @@ class App {]: Split into helper class',
      );

      final stagedPrompt = formatTerminalViewerCommentsPrompt(
        displayPath: 'lib/app.dart',
        isDiff: true,
        staged: true,
        comments: const [
          TerminalInlineComment(
            id: 'comment-1',
            kind: TerminalInlineCommentKind.line,
            targetLabel: 'lib/app.dart:L11',
            anchor: 'lib/app.dart:L11',
            lineNumber: 11,
            snippet: 'final int timeout = 15;',
            comment: 'Use Duration instead of int',
          ),
        ],
      );
      expect(
        stagedPrompt,
        'Inline comments on lib/app.dart (staged diff):\n'
        '1. [Line 11] "final int timeout = 15;": Use Duration instead of int',
      );
    });
  });

  group('Shared inline comment tray & composer widgets', () {
    testWidgets(
      'supports edit, delete, clear all, and send in TerminalInlineCommentsReviewTray',
      (tester) async {
        TerminalInlineComment? edited;
        String? removedId;
        var cleared = false;
        var sent = false;

        const comments = [
          TerminalInlineComment(
            id: 'comment-1',
            kind: TerminalInlineCommentKind.line,
            targetLabel: 'lib/app.dart:L11',
            anchor: 'lib/app.dart:L11',
            lineNumber: 11,
            snippet: 'final timeout = 15;',
            comment: 'Use Duration',
          ),
          TerminalInlineComment(
            id: 'comment-2',
            kind: TerminalInlineCommentKind.quote,
            targetLabel: 'roaming reconnects',
            anchor: '## Architecture',
            snippet: 'roaming reconnects',
            comment: 'Explain retry limit',
          ),
        ];

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Align(
                alignment: Alignment.bottomCenter,
                child: TerminalInlineCommentsReviewTray(
                  comments: comments,
                  palette: palette,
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

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalInlineCommentPopover(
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
                palette: palette,
                brightness: Brightness.dark,
                sending: false,
                onCancel: () {},
                onSaveComment: () => saved = true,
                onSendToAgent: () {},
                submitKey: const Key('save_btn'),
              ),
            ),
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
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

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

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDiffView(
              path: '/repo/lib/app.dart',
              displayPath: 'lib/app.dart',
              name: 'app.dart',
              subtitle: 'Diff · ~/repo/lib',
              text: _sampleDiff,
              palette: palette,
              brightness: Brightness.dark,
              onBack: () {},
              onInsert: (_) {},
              onSendComments: (prompt, count) {
                sentPrompt = prompt;
                sentCount = count;
                return true;
              },
            ),
          ),
        );
        await tester.pumpAndSettle();

        // Tap added line -> add comment.
        await tester.tap(
          find.byKey(TerminalDiffView.diffLineKeyFor(addedLine.rawIndex)),
        );
        await tester.pumpAndSettle();
        expect(
          find.byKey(TerminalDiffView.inlineCommentPopoverKey),
          findsOneWidget,
        );
        await tester.enterText(
          find.byKey(TerminalDiffView.inlineCommentInputKey),
          'Use Duration instead of int',
        );
        await tester.tap(find.byKey(TerminalDiffView.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        // Inline comment indicator appears on that diff line and tray trigger shows 1 comment.
        expect(
          find.byKey(
            TerminalDiffView.diffLineCommentIndicatorKeyFor(addedLine.rawIndex),
          ),
          findsOneWidget,
        );
        expect(find.text('1 comment'), findsOneWidget);

        // Tap removed line -> add comment.
        await tester.tap(
          find.byKey(TerminalDiffView.diffLineKeyFor(removedLine.rawIndex)),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalDiffView.inlineCommentInputKey),
          'Keep legacy default for v1',
        );
        await tester.tap(find.byKey(TerminalDiffView.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        // Tap hunk header -> add hunk comment.
        await tester.tap(
          find.byKey(TerminalDiffView.diffLineKeyFor(hunkLine.rawIndex)),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalDiffView.inlineCommentInputKey),
          'Split config fields',
        );
        await tester.tap(find.byKey(TerminalDiffView.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        expect(find.text('3 comments'), findsOneWidget);

        // Open tray, edit first comment, then send all.
        await tester.tap(find.byKey(TerminalDiffView.commentsTrayTriggerKey));
        await tester.pumpAndSettle();
        expect(find.byKey(TerminalDiffView.commentsTrayKey), findsOneWidget);

        await tester.tap(
          find.byKey(TerminalDiffView.commentEditKeyFor('comment-1')),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalDiffView.inlineCommentInputKey),
          'Use Duration(seconds: 15)',
        );
        await tester.tap(find.byKey(TerminalDiffView.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(TerminalDiffView.commentsTrayTriggerKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(TerminalDiffView.sendCommentsButtonKey));
        await tester.pumpAndSettle();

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

        // Cleared after successful send.
        expect(
          find.byKey(TerminalDiffView.commentsTrayTriggerKey),
          findsNothing,
        );
      },
    );
  });

  group('TerminalFileViewer inline comments (Code & Markdown)', () {
    testWidgets(
      'code viewer: tap line gutter -> inline indicator -> selection Comment -> Send to agent',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        String? sentPrompt;
        int? sentCount;
        const code =
            'void main() {\n  final retries = 3;\n  connect(retries);\n}\n';

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalFileViewer(
              sftp: null,
              path: '/repo/lib/main.dart',
              displayPath: '~/repo/lib/main.dart',
              name: 'main.dart',
              subtitle: '~/repo/lib',
              initialText: code,
              palette: palette,
              brightness: Brightness.dark,
              onBack: () {},
              onInsert: (_) {},
              onSendComments: (prompt, count) {
                sentPrompt = prompt;
                sentCount = count;
                return true;
              },
            ),
          ),
        );
        await tester.pumpAndSettle();

        // Tap line 2 gutter number.
        await tester.tap(
          find.byKey(TerminalFileViewer.codeLineGutterKeyFor(2)),
        );
        await tester.pumpAndSettle();
        expect(
          find.byKey(TerminalFileViewer.inlineCommentPopoverKey),
          findsOneWidget,
        );
        expect(find.text('~/repo/lib/main.dart:L2'), findsOneWidget);

        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Make retries configurable',
        );
        await tester.tap(find.byKey(TerminalFileViewer.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        expect(
          find.byKey(TerminalFileViewer.codeLineCommentIndicatorKeyFor(2)),
          findsOneWidget,
        );
        expect(find.text('1 comment'), findsOneWidget);

        // Select text on line 3 via long-press directly on the token to open context menu.
        final line3Finder = find.text('  connect(retries);');
        final line3Rect = tester.getRect(line3Finder);
        await tester.longPressAt(
          Offset(line3Rect.left + 32, line3Rect.center.dy),
        );
        await tester.pumpAndSettle();

        expect(find.text('Comment'), findsOneWidget);
        await tester.tap(find.text('Comment'));
        await tester.pumpAndSettle();
        expect(
          find.byKey(TerminalFileViewer.inlineCommentPopoverKey),
          findsOneWidget,
        );
        expect(find.text('~/repo/lib/main.dart:L3'), findsOneWidget);
        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Log retry attempts',
        );
        await tester.tap(find.byKey(TerminalFileViewer.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        expect(find.text('2 comments'), findsOneWidget);

        // Open tray and send both comments.
        await tester.tap(find.byKey(TerminalFileViewer.commentsTrayTriggerKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(TerminalFileViewer.sendCommentsButtonKey));
        await tester.pumpAndSettle();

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
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        String? sentPrompt;
        int? sentCount;
        const markdown =
            '# Overview\n\n## Transport\n\nRoaming reconnects seamlessly.\n';

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalFileViewer(
              sftp: null,
              path: '/repo/README.md',
              displayPath: '~/repo/README.md',
              name: 'README.md',
              subtitle: '~/repo',
              initialText: markdown,
              palette: palette,
              brightness: Brightness.dark,
              onBack: () {},
              onInsert: (_) {},
              onSendComments: (prompt, count) {
                sentPrompt = prompt;
                sentCount = count;
                return true;
              },
            ),
          ),
        );
        await tester.pumpAndSettle();

        // Trigger SelectionArea's context menu on rendered markdown text.
        final selectionArea = tester.widget<SelectionArea>(
          find.byType(SelectionArea),
        );
        expect(selectionArea.onSelectionChanged, isNotNull);
        expect(selectionArea.contextMenuBuilder, isNotNull);

        // Long-press directly on the rendered paragraph under "## Transport" to
        // open the SelectionArea context menu and tap Comment.
        final mdBox = tester.getRect(find.byType(SelectionArea));
        await tester.longPressAt(Offset(mdBox.left + 40, mdBox.bottom - 84));
        await tester.pumpAndSettle();

        expect(find.text('Comment'), findsOneWidget);
        await tester.tap(find.text('Comment'));
        await tester.pumpAndSettle();
        expect(
          find.byKey(TerminalFileViewer.inlineCommentPopoverKey),
          findsOneWidget,
        );
        expect(find.text('## Transport'), findsOneWidget);
        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Mention backoff ceiling',
        );
        await tester.tap(find.byKey(TerminalFileViewer.sendCommentsButtonKey));
        await tester.pumpAndSettle();

        expect(sentCount, 1);
        expect(sentPrompt, contains('Inline comments on ~/repo/README.md:'));
        expect(sentPrompt, contains('[## Transport]'));
        expect(sentPrompt, contains('Mention backoff ceiling'));
      },
    );
  });

  group('Float/restore persistence & TerminalPage end-to-end', () {
    late WakelockPlusPlatformInterface prevWakelock;

    setUp(() {
      prevWakelock = WakelockPlusPlatformInterface.instance;
      WakelockPlusPlatformInterface.instance = _NoopWakelock();
    });

    tearDown(() {
      WakelockPlusPlatformInterface.instance = prevWakelock;
    });

    Future<
      ({TerminalWorkspaceController workspace, ThemeController themeController})
    >
    pumpPage(
      WidgetTester tester, {
      required Map<String, SshTerminalSession> sessions,
      String initialHostId = 'node-a',
      Size size = const Size(390, 844),
      TerminalDevPreviewBridgeFactory? devPreviewBridgeFactory,
    }) async {
      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();
      final workspace = TerminalWorkspaceController(
        _MapTerminalRepository(sessions),
      );
      addTearDown(workspace.dispose);
      workspace.open(buildHost(initialHostId));

      tester.view.physicalSize = size;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(() {
        tester.view.resetPhysicalSize();
        tester.view.resetDevicePixelRatio();
      });

      await tester.pumpWidget(
        MediaQuery(
          data: MediaQueryData(size: size),
          child: MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
              devPreviewBridgeFactory: devPreviewBridgeFactory,
            ),
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));
      return (workspace: workspace, themeController: themeController);
    }

    testWidgets(
      'float/restore persists comments on File & Diff, shows PiP comment badge, '
      'preserves unique IDs after delete+add, and sends to agent end-to-end',
      (tester) async {
        const repo = '/home/u/repo';
        const change = GitChange(x: ' ', y: 'M', path: 'lib/app.dart');
        final sftp = _FakeSftp(
          home: '/home/u',
          tree: {
            repo: [_fileEntry('$repo/main.dart', 'main.dart')],
          },
          files: {
            '$repo/main.dart': Uint8List.fromList(
              utf8.encode('void main() {\n  final a = 1;\n  final b = 2;\n}\n'),
            ),
          },
        );
        final aux = _AuxTerminalSession(
          sftp: sftp,
          cwd: repo,
          execResults: {
            statusCmd(repo): const ExecOutput(
              stdout: '$repo\x00 M lib/app.dart\x00',
              stderr: '',
              exitCode: 0,
            ),
            diffCmd(repo, change, staged: false): const ExecOutput(
              stdout: _sampleDiff,
              stderr: '',
              exitCode: 0,
            ),
          },
        );

        await pumpPage(tester, sessions: {'node-a': aux});

        // 1) Open Files -> main.dart, add 2 comments on lines 2 & 3, float it.
        await tester.tap(find.byTooltip('Files'));
        await tester.pumpAndSettle();
        await tester.tap(find.text('main.dart'));
        await tester.pumpAndSettle();

        await tester.tap(
          find.byKey(TerminalFileViewer.codeLineGutterKeyFor(2)),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Rename a',
        );
        await tester.tap(find.byKey(TerminalFileViewer.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        await tester.tap(
          find.byKey(TerminalFileViewer.codeLineGutterKeyFor(3)),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Rename b',
        );
        await tester.tap(find.byKey(TerminalFileViewer.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        // Float file viewer.
        await tester.tap(
          find.byKey(const ValueKey('terminal-file-viewer-minimize')),
        );
        await tester.pumpAndSettle();

        // Dismiss Files panel to inspect floating dock.
        await tester.tap(
          find.descendant(
            of: find.byType(TerminalFilesPanel),
            matching: find.byTooltip('Close'),
          ),
        );
        await tester.pumpAndSettle();

        // Expand edge handle -> PiP card displays comment count badge "2".
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();

        final fileItemId = TerminalFloatingItem.idFor('$repo/main.dart');
        final badgeFinder = find.byKey(
          TerminalFloatingDock.cardCommentBadgeKeyFor(fileItemId),
        );
        expect(badgeFinder, findsOneWidget);
        expect(
          find.descendant(of: badgeFinder, matching: find.text('2')),
          findsOneWidget,
        );

        // Restore floated file -> 2 comments preserved -> delete comment-1 -> add new comment -> IDs stay unique.
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(fileItemId)),
        );
        await tester.pumpAndSettle();
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.text('2 comments'), findsOneWidget);

        await tester.tap(find.byKey(TerminalFileViewer.commentsTrayTriggerKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalFileViewer.commentRemoveKeyFor('comment-1')),
        );
        await tester.pumpAndSettle();
        // Close tray and add a new comment on line 1 (should get comment-3, not collide with comment-2).
        await tester.tap(find.byTooltip('Collapse comments'));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalFileViewer.codeLineGutterKeyFor(1)),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Add return type',
        );
        await tester.tap(find.byKey(TerminalFileViewer.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        // Open tray and verify both comment-2 and comment-3 exist with unique remove keys.
        await tester.tap(find.byKey(TerminalFileViewer.commentsTrayTriggerKey));
        await tester.pumpAndSettle();
        expect(
          find.byKey(TerminalFileViewer.commentRemoveKeyFor('comment-2')),
          findsOneWidget,
        );
        expect(
          find.byKey(TerminalFileViewer.commentRemoveKeyFor('comment-3')),
          findsOneWidget,
        );

        // Send 2 comments to agent end-to-end!
        await tester.tap(find.byKey(TerminalFileViewer.sendCommentsButtonKey));
        await tester.pumpAndSettle();
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byType(TerminalFileViewer), findsNothing);
        final sentText = aux.sent.map(utf8.decode).join();
        expect(sentText, contains('Inline comments on ~/repo/main.dart:'));
        expect(sentText, contains('Rename b'));
        expect(sentText, contains('Add return type'));

        // Persisted floated File card must now have 0 comments (no stale badge)
        // and re-opening it must show 0 comments.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        expect(badgeFinder, findsNothing);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(fileItemId)),
        );
        await tester.pumpAndSettle();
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
        const repo = '/home/u/repo';
        const change = GitChange(x: ' ', y: 'M', path: 'lib/app.dart');
        final sftp = _FakeSftp(home: '/home/u', tree: {}, files: {});
        final aux = _AuxTerminalSession(
          sftp: sftp,
          cwd: repo,
          execResults: {
            statusCmd(repo): const ExecOutput(
              stdout: '$repo\x00 M lib/app.dart\x00',
              stderr: '',
              exitCode: 0,
            ),
            diffCmd(repo, change, staged: false): const ExecOutput(
              stdout: _sampleDiff,
              stderr: '',
              exitCode: 0,
            ),
          },
        );
        final parsed = parseUnifiedDiffLines(_sampleDiff);
        final addedLine = parsed.firstWhere(
          (l) => l.kind == DiffLineKind.added,
        );

        await pumpPage(tester, sessions: {'node-a': aux});

        // Open Files -> Changes -> lib/app.dart diff.
        await tester.tap(find.byTooltip('Files'));
        await tester.pumpAndSettle();
        await tester.tap(find.text('Changes'));
        await tester.pumpAndSettle();
        await tester.tap(find.text('app.dart'));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalDiffView), findsOneWidget);

        // Add comment on added line, then float diff viewer.
        await tester.tap(
          find.byKey(TerminalDiffView.diffLineKeyFor(addedLine.rawIndex)),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalDiffView.inlineCommentInputKey),
          'Use Duration here',
        );
        await tester.tap(find.byKey(TerminalDiffView.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        await tester.tap(
          find.byKey(const ValueKey('terminal-diff-viewer-minimize')),
        );
        await tester.pumpAndSettle();

        // Dismiss Files panel, expand dock -> verify PiP comment badge "1".
        await tester.tap(
          find.descendant(
            of: find.byType(TerminalFilesPanel),
            matching: find.byTooltip('Close'),
          ),
        );
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();

        final diffItemId = TerminalFloatingItem.idForDiff(
          '$repo/lib/app.dart',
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

        // Restore diff -> comment preserved -> Send 1 to agent -> delivered to session.
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(diffItemId)),
        );
        await tester.pumpAndSettle();
        expect(find.byType(TerminalDiffView), findsOneWidget);
        expect(find.text('1 comment'), findsOneWidget);

        await tester.tap(find.byKey(TerminalDiffView.commentsTrayTriggerKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(TerminalDiffView.sendCommentsButtonKey));
        await tester.pumpAndSettle();
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byType(TerminalDiffView), findsNothing);
        final sentText = aux.sent.map(utf8.decode).join();
        expect(sentText, contains('Inline comments on lib/app.dart (diff):'));
        expect(sentText, contains('Use Duration here'));

        // Persisted floated Diff card must now have 0 comments (no stale badge)
        // and re-opening it must show 0 comments.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        expect(badgeFinder, findsNothing);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(diffItemId)),
        );
        await tester.pumpAndSettle();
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
        const repo = '/home/u/repo';
        const change = GitChange(x: ' ', y: 'M', path: 'lib/app.dart');
        final sftp = _FakeSftp(
          home: '/home/u',
          tree: {
            repo: [_fileEntry('$repo/main.dart', 'main.dart')],
          },
          files: {
            '$repo/main.dart': Uint8List.fromList(
              utf8.encode('void main() {\n  final a = 1;\n  final b = 2;\n}\n'),
            ),
          },
        );
        final aux = _AuxTerminalSession(
          sftp: sftp,
          cwd: repo,
          execResults: {
            statusCmd(repo): const ExecOutput(
              stdout: '$repo\x00 M lib/app.dart\x00',
              stderr: '',
              exitCode: 0,
            ),
            diffCmd(repo, change, staged: false): const ExecOutput(
              stdout: _sampleDiff,
              stderr: '',
              exitCode: 0,
            ),
          },
        );
        final parsed = parseUnifiedDiffLines(_sampleDiff);
        final addedLine = parsed.firstWhere(
          (l) => l.kind == DiffLineKind.added,
        );
        final removedLine = parsed.firstWhere(
          (l) => l.kind == DiffLineKind.removed,
        );

        await pumpPage(tester, sessions: {'node-a': aux});

        // Float main.dart with 1 comment.
        await tester.tap(find.byTooltip('Files'));
        await tester.pumpAndSettle();
        await tester.tap(find.text('main.dart'));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalFileViewer.codeLineGutterKeyFor(2)),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Initial file comment',
        );
        await tester.tap(find.byKey(TerminalFileViewer.inlineCommentSubmitKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('terminal-file-viewer-minimize')),
        );
        await tester.pumpAndSettle();

        // Also float lib/app.dart diff with 1 comment.
        await tester.tap(find.text('Changes'));
        await tester.pumpAndSettle();
        await tester.tap(find.text('app.dart'));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalDiffView.diffLineKeyFor(addedLine.rawIndex)),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalDiffView.inlineCommentInputKey),
          'Initial diff comment',
        );
        await tester.tap(find.byKey(TerminalDiffView.inlineCommentSubmitKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('terminal-diff-viewer-minimize')),
        );
        await tester.pumpAndSettle();

        // Close Files panel.
        await tester.tap(
          find.descendant(
            of: find.byType(TerminalFilesPanel),
            matching: find.byTooltip('Close'),
          ),
        );
        await tester.pumpAndSettle();

        final fileItemId = TerminalFloatingItem.idFor('$repo/main.dart');
        final diffItemId = TerminalFloatingItem.idForDiff(
          '$repo/lib/app.dart',
          staged: false,
        );

        // Restore floated File, add a 2nd comment + edit 1st, then tap Back.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(fileItemId)),
        );
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(TerminalFileViewer.commentsTrayTriggerKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalFileViewer.commentEditKeyFor('comment-1')),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Edited file comment',
        );
        await tester.tap(find.byKey(TerminalFileViewer.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        await tester.tap(
          find.byKey(TerminalFileViewer.codeLineGutterKeyFor(3)),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalFileViewer.inlineCommentInputKey),
          'Second file comment',
        );
        await tester.tap(find.byKey(TerminalFileViewer.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        await tester.tap(find.byTooltip('Back'));
        await tester.pumpAndSettle();

        // Expand dock -> File badge updated to "2", re-opening shows edited text.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        final fileBadge = find.byKey(
          TerminalFloatingDock.cardCommentBadgeKeyFor(fileItemId),
        );
        expect(
          find.descendant(of: fileBadge, matching: find.text('2')),
          findsOneWidget,
        );

        // Restore floated Diff, add a 2nd comment, delete the 1st, then tap Back.
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(diffItemId)),
        );
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalDiffView.diffLineKeyFor(removedLine.rawIndex)),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalDiffView.inlineCommentInputKey),
          'Second diff comment',
        );
        await tester.tap(find.byKey(TerminalDiffView.inlineCommentSubmitKey));
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(TerminalDiffView.commentsTrayTriggerKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalDiffView.commentRemoveKeyFor('comment-1')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.byTooltip('Collapse comments'));
        await tester.pumpAndSettle();

        await tester.tap(find.byTooltip('Back'));
        await tester.pumpAndSettle();

        // Expand dock -> Diff badge shows "1"; restore -> shows "Second diff comment".
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        final diffBadge = find.byKey(
          TerminalFloatingDock.cardCommentBadgeKeyFor(diffItemId),
        );
        expect(
          find.descendant(of: diffBadge, matching: find.text('1')),
          findsOneWidget,
        );
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(diffItemId)),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(TerminalDiffView.commentsTrayTriggerKey));
        await tester.pumpAndSettle();
        expect(find.text('Second diff comment'), findsOneWidget);
        expect(find.text('Initial diff comment'), findsNothing);
      },
    );

    testWidgets(
      'restored floated Dev Preview syncs PiP comment badge on Back and Send to Agent',
      (tester) async {
        final sftp = _FakeSftp(home: '/home/u', tree: {}, files: {});
        final aux = _AuxTerminalSession(sftp: sftp, cwd: '/home/u');

        final (:workspace, themeController: _) = await pumpPage(
          tester,
          sessions: {'node-a': aux},
          devPreviewBridgeFactory:
              ({required initialUrl, required onUrlChanged}) =>
                  _TestDevPreviewBridge(initialUrl: initialUrl),
        );

        // Float a Dev Preview item directly (simulating a minimized preview) and restore it.
        const previewHost = 'node-a.tunn:5173';
        const previewUrl = 'http://$previewHost/dashboard';
        final previewId = TerminalFloatingItem.idForDevPreview(previewHost);
        workspace.floatingWindows.floatItem(
          TerminalFloatingItem(
            id: previewId,
            nodeId: 'node-a',
            path: previewUrl,
            title: ':5173 · node-a',
            subtitle: previewUrl,
            kind: TerminalFloatingItemKind.devPreview,
            previewUrl: previewUrl,
            hmrConnected: true,
            floatedAt: DateTime.now(),
          ),
        );
        await tester.pumpAndSettle();

        // Restore floated Dev Preview, add 1 comment, press Back -> PiP badge shows "1".
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(previewId)),
        );
        await tester.pumpAndSettle();
        expect(find.byType(TerminalDevPreviewOverlay), findsOneWidget);

        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.commentButtonKey),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentInputKey),
          'Tighten header spacing',
        );
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.inlineCommentSubmitKey),
        );
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(TerminalDevPreviewOverlay.backButtonKey));
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        final previewBadge = find.byKey(
          TerminalFloatingDock.cardCommentBadgeKeyFor(previewId),
        );
        expect(previewBadge, findsOneWidget);
        expect(
          find.descendant(of: previewBadge, matching: find.text('1')),
          findsOneWidget,
        );

        // Restore again, Send 1 to agent -> PiP badge clears to 0!
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(previewId)),
        );
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.commentsTrayTriggerKey),
        );
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.sendCommentsPillKey),
        );
        await tester.pumpAndSettle();
        await tester.pump(const Duration(milliseconds: 200));

        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await tester.pumpAndSettle();
        expect(previewBadge, findsNothing);
      },
    );
  });
}
