import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/code/code_syntax_highlighter.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';

void _collectLeafSpans(InlineSpan span, List<TextSpan> out) {
  if (span is TextSpan) {
    if (span.text != null && span.text!.isNotEmpty) {
      out.add(span);
    }
    final children = span.children;
    if (children != null) {
      for (final child in children) {
        _collectLeafSpans(child, out);
      }
    }
  }
}

List<TextSpan> _leafSpansOf(Text widget) {
  final out = <TextSpan>[];
  final root = widget.textSpan;
  if (root != null) {
    _collectLeafSpans(root, out);
  }
  return out;
}

void main() {
  group('git changes', () {
    group('GitBranch.fromJson & GitChange.fromJson', () {
      test('decodes named, detached, unborn, and upstream branches', () {
        expect(
          GitBranch.fromJson({
            'name': 'feat',
            'detached': false,
            'unborn': false,
            'upstream': 'origin/feat',
            'ahead': 3,
            'behind': 1,
          }),
          const GitBranch(
            name: 'feat',
            upstream: 'origin/feat',
            ahead: 3,
            behind: 1,
          ),
        );
        expect(
          GitBranch.fromJson({'name': 'abc1234', 'detached': true}),
          const GitBranch(name: 'abc1234', detached: true),
        );
        expect(
          GitBranch.fromJson({'name': 'main', 'unborn': true}),
          const GitBranch(name: 'main', unborn: true),
        );
        expect(GitBranch.fromJson({'name': ''}), isNull);
        expect(GitBranch.fromJson(null), isNull);
      });

      test('decodes GitChange entries including renames with orig_path', () {
        expect(
          GitChange.fromJson({
            'x': ' ',
            'y': 'M',
            'path': 'a.txt',
            'orig_path': '',
          }),
          const GitChange(x: ' ', y: 'M', path: 'a.txt'),
        );
        expect(
          GitChange.fromJson({
            'x': 'R',
            'y': ' ',
            'path': 'new.txt',
            'orig_path': 'old.txt',
          }),
          const GitChange(x: 'R', y: ' ', path: 'new.txt', from: 'old.txt'),
        );
        expect(GitChange.fromJson({'x': ' ', 'y': 'M', 'path': ''}), isNull);
      });

      test('decodes NodeGitStatus, NodeGitDiff, and NodeGitDocs', () {
        final status = NodeGitStatus.fromJson({
          'is_repo': true,
          'git_available': true,
          'repo': '/home/dev/repo',
          'branch': {'name': 'main', 'unborn': true},
          'changes': [
            {'x': '?', 'y': '?', 'path': 'u.txt', 'orig_path': ''},
          ],
        });
        expect(status, isNotNull);
        expect(status!.isRepo, isTrue);
        expect(status.gitAvailable, isTrue);
        expect(status.branch?.unborn, isTrue);
        expect(status.changes.single.path, 'u.txt');

        final diff = NodeGitDiff.fromJson({
          'diff': '@@ -1 +1 @@',
          'truncated': true,
        });
        expect(diff?.diff, '@@ -1 +1 @@');
        expect(diff?.truncated, isTrue);

        final docs = NodeGitDocs.fromJson({
          'docs': [
            {'path': '/repo/README.md', 'name': 'README.md', 'dir': '/repo'},
          ],
          'partial': true,
        });
        expect(docs?.partial, isTrue);
        expect(docs?.docs.single.name, 'README.md');
      });
    });

    group('changeMark', () {
      GitChange change(String x, String y) => GitChange(x: x, y: y, path: 'p');

      test('maps each status letter', () {
        expect(changeMark(change('?', '?')), '?');
        expect(changeMark(change('U', 'U')), 'U');
        expect(changeMark(change('D', ' ')), 'D');
        expect(changeMark(change('R', ' ')), 'R');
        expect(changeMark(change('C', ' ')), 'C');
        expect(changeMark(change('A', ' ')), 'A');
        expect(changeMark(change('T', ' ')), 'T');
        expect(changeMark(change('M', 'M')), 'M');
        expect(changeMark(change(' ', 'M')), 'M');
      });
    });

    group('groupChanges', () {
      test('splits staged, work-tree and untracked', () {
        final groups = groupChanges([
          const GitChange(x: 'A', y: ' ', path: 'added.txt'),
          const GitChange(x: ' ', y: 'M', path: 'modified.txt'),
          const GitChange(x: '?', y: '?', path: 'untracked.txt'),
        ]);
        expect(groups.staged.map((c) => c.path), ['added.txt']);
        expect(groups.changes.map((c) => c.path), ['modified.txt']);
        expect(groups.untracked.map((c) => c.path), ['untracked.txt']);
      });

      test('a file with both index and work-tree changes is in both', () {
        final groups = groupChanges([
          const GitChange(x: 'M', y: 'M', path: 'both.txt'),
        ]);
        expect(groups.staged.map((c) => c.path), ['both.txt']);
        expect(groups.changes.map((c) => c.path), ['both.txt']);
        expect(groups.untracked, isEmpty);
      });
    });
  });

  group('syntax & diff highlight', () {
    const palette = AppPalette.tokyoNight;

    group('Monospace font constants and fallbacks', () {
      test(
        'TerminalFontOption exposes Menlo / Courier New / monospace fallback',
        () {
          expect(kMonospaceFontFamily, 'IoskeleyMonoTermNerdFontMono');
          expect(kMonospaceFontFallback, const <String>[
            'Menlo',
            'Courier New',
            'monospace',
          ]);
          expect(
            TerminalFontOption.systemMonospace.fontFamilyFallback,
            kMonospaceFontFallback,
          );
          expect(
            TerminalFontOption.ioskeleyNerdFont.fontFamilyFallback,
            kMonospaceFontFallback,
          );
          expect(
            TerminalFontOption.ioskeleyNerdFont.fontFamily,
            kMonospaceFontFamily,
          );
        },
      );
    });

    group('TerminalFileViewer syntax highlighting & monospace rendering', () {
      testWidgets(
        'renders Dart syntax colors immediately on frame 1 with monospace font and tabular line numbers',
        (tester) async {
          const source = '''void main() {
  // greeting
  final count = 42;
  print('hello');
}
''';
          await tester.pumpWidget(
            MaterialApp(
              home: TerminalFileViewer(
                sftp: null,
                file: const TerminalFileViewerTarget(
                  path: '/repo/lib/main.dart',
                  name: 'main.dart',
                  subtitle: '~/repo/lib',
                ),
                palette: palette,
                brightness: Brightness.dark,
                initialSnapshot: const TerminalFileViewerSnapshot(
                  cachedText: source,
                ),
                actions: TerminalFileViewerActions(
                  onBack: () {},
                  onInsert: (_) {},
                ),
              ),
            ),
          );

          // No pumpAndSettle needed: <= 300 lines highlights synchronously on frame 1.
          final syntaxTheme = CodeSyntaxTheme.fromPalette(
            palette,
            Brightness.dark,
          );

          // Verify line number gutter uses bundled monospace + fallback + tabularFigures.
          final line1GutterText = tester.widget<Text>(
            find.descendant(
              of: find.byKey(TerminalFileViewer.codeLineGutterKeyFor(1)),
              matching: find.text('1'),
            ),
          );
          expect(line1GutterText.style?.fontFamily, kMonospaceFontFamily);
          expect(
            line1GutterText.style?.fontFamilyFallback,
            kMonospaceFontFallback,
          );
          expect(
            line1GutterText.style?.fontFeatures,
            contains(const FontFeature.tabularFigures()),
          );

          // Verify code line 3 (`  final count = 42;`) is syntax-highlighted.
          final line3Widget = tester.widget<Text>(
            find.text('  final count = 42;'),
          );
          final spans = _leafSpansOf(line3Widget);
          expect(spans, isNotEmpty);

          final kwSpan = spans.firstWhere((s) => s.text == 'final');
          expect(kwSpan.style?.color, syntaxTheme.keyword);
          expect(kwSpan.style?.fontFamily, kMonospaceFontFamily);
          expect(kwSpan.style?.fontFamilyFallback, kMonospaceFontFallback);

          final numSpan = spans.firstWhere((s) => s.text == '42');
          expect(numSpan.style?.color, syntaxTheme.number);

          // Verify comment line 2 is italic muted foreground.
          final line2Widget = tester.widget<Text>(find.text('  // greeting'));
          final commentSpans = _leafSpansOf(line2Widget);
          expect(
            commentSpans.any(
              (s) =>
                  s.text!.contains('// greeting') &&
                  s.style?.color == syntaxTheme.comment &&
                  s.style?.fontStyle == FontStyle.italic,
            ),
            isTrue,
          );
        },
      );

      testWidgets(
        'large file (> 300 lines) renders plain text immediately then upgrades asynchronously',
        (tester) async {
          final lines = List<String>.generate(340, (i) => 'final item$i = $i;');
          final source = '${lines.join('\n')}\n';

          await tester.pumpWidget(
            MaterialApp(
              home: TerminalFileViewer(
                sftp: null,
                file: const TerminalFileViewerTarget(
                  path: '/repo/lib/large.dart',
                  name: 'large.dart',
                  subtitle: '~/repo/lib',
                ),
                palette: palette,
                brightness: Brightness.light,
                initialSnapshot: TerminalFileViewerSnapshot(cachedText: source),
                actions: TerminalFileViewerActions(
                  onBack: () {},
                  onInsert: (_) {},
                ),
              ),
            ),
          );

          // Frame 1: immediate plain text (no rich textSpan yet).
          final plainWidget = tester.widget<Text>(
            find.text('final item0 = 0;'),
          );
          expect(plainWidget.textSpan, isNull);
          expect(plainWidget.style?.fontFamily, kMonospaceFontFamily);
          expect(plainWidget.style?.fontFamilyFallback, kMonospaceFontFallback);

          // Wait for background compute() highlight to complete.
          final deadline = DateTime.now().add(const Duration(seconds: 5));
          while (tester.widget<Text>(find.text('final item0 = 0;')).textSpan ==
              null) {
            if (DateTime.now().isAfter(deadline)) {
              fail('Timed out waiting for async syntax highlighting');
            }
            await tester.runAsync(
              () => Future<void>.delayed(const Duration(milliseconds: 5)),
            );
            await tester.pump();
          }

          final syntaxTheme = CodeSyntaxTheme.fromPalette(
            palette,
            Brightness.light,
          );
          final highlightedWidget = tester.widget<Text>(
            find.text('final item0 = 0;'),
          );
          final spans = _leafSpansOf(highlightedWidget);
          expect(spans, isNotEmpty);
          final kwSpan = spans.firstWhere((s) => s.text == 'final');
          expect(kwSpan.style?.color, syntaxTheme.keyword);
        },
      );
    });

    group('TerminalDiffView 3-layer diff highlighting & monospace rendering', () {
      const sampleDiff = '''diff --git a/lib/app.dart b/lib/app.dart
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

      testWidgets(
        'renders Layer 1 (dual tabular line numbers + sign + hunk split), Layer 2 (syntax), and Layer 3 (intraline diff)',
        (tester) async {
          await tester.pumpWidget(
            MaterialApp(
              home: TerminalDiffView(
                path: '/repo/lib/app.dart',
                name: 'app.dart',
                subtitle: '~/repo/lib',
                text: sampleDiff,
                palette: palette,
                brightness: Brightness.dark,
                onBack: () {},
                onInsert: (_) {},
              ),
            ),
          );

          final syntaxTheme = CodeSyntaxTheme.fromPalette(
            palette,
            Brightness.dark,
          );

          // Layer 1: hunk header visually splits @@ range and trailing function context.
          final hunkRow = find.byKey(TerminalDiffView.diffLineKeyFor(4));
          expect(hunkRow, findsOneWidget);
          final hunkText = tester.widget<Text>(
            find.descendant(
              of: hunkRow,
              matching: find.text('@@ -10,4 +10,5 @@ class App {'),
            ),
          );
          final hunkSpans = _leafSpansOf(hunkText);
          expect(hunkSpans.length, 2);
          expect(hunkSpans[0].text, '@@ -10,4 +10,5 @@');
          expect(hunkSpans[1].text, ' class App {');
          expect(hunkSpans[1].style?.fontWeight, FontWeight.w500);

          // Layer 1: removed line has old line number 11 with tabularFigures and '-' sign.
          final removedRow = find.byKey(TerminalDiffView.diffLineKeyFor(6));
          final oldNumWidget = tester.widget<Text>(
            find.descendant(of: removedRow, matching: find.text('11')),
          );
          expect(oldNumWidget.style?.fontFamily, kMonospaceFontFamily);
          expect(
            oldNumWidget.style?.fontFamilyFallback,
            kMonospaceFontFallback,
          );
          expect(
            oldNumWidget.style?.fontFeatures,
            contains(const FontFeature.tabularFigures()),
          );
          final minusSign = tester.widget<Text>(
            find.descendant(of: removedRow, matching: find.text('-')),
          );
          expect(minusSign.style?.color, palette.dangerFor(Brightness.dark));

          // Layer 2 + Layer 3 on added line (`  final int timeout = 15;`):
          final addedRow = find.byKey(TerminalDiffView.diffLineKeyFor(7));
          final plusSign = tester.widget<Text>(
            find.descendant(of: addedRow, matching: find.text('+')),
          );
          expect(plusSign.style?.color, palette.success);

          final addedCodeText = tester.widget<Text>(
            find.descendant(
              of: addedRow,
              matching: find.text('  final int timeout = 15;'),
            ),
          );
          final addedSpans = _leafSpansOf(addedCodeText);
          final kwSpan = addedSpans.firstWhere((s) => s.text == 'final');
          expect(kwSpan.style?.color, syntaxTheme.keyword);
          expect(kwSpan.style?.backgroundColor, isNull);
          expect(kwSpan.style?.fontFamily, kMonospaceFontFamily);
          expect(kwSpan.style?.fontFamilyFallback, kMonospaceFontFallback);

          final changedNumSpan = addedSpans.firstWhere((s) => s.text == '15');
          expect(changedNumSpan.style?.color, syntaxTheme.number);
          expect(changedNumSpan.style?.backgroundColor, isNotNull);
        },
      );

      testWidgets(
        'large diff (> 300 lines) renders plain text immediately then upgrades asynchronously',
        (tester) async {
          const palette = AppPalette.tunn;
          final syntaxTheme = CodeSyntaxTheme.fromPalette(
            palette,
            Brightness.dark,
          );
          final buf = StringBuffer()
            ..writeln('diff --git a/lib/big.dart b/lib/big.dart')
            ..writeln('--- a/lib/big.dart')
            ..writeln('+++ b/lib/big.dart')
            ..writeln('@@ -1,2 +1,321 @@ void main() {')
            ..writeln('-final int v0 = 0;')
            ..writeln('+final int v0 = 1;')
            ..writeln(' ');
          for (var i = 1; i < 320; i++) {
            buf.writeln('+final int v$i = $i;');
          }

          await tester.pumpWidget(
            MaterialApp(
              home: TerminalDiffView(
                path: '/repo/lib/big.dart',
                name: 'big.dart',
                subtitle: 'lib',
                text: buf.toString(),
                palette: palette,
                brightness: Brightness.dark,
                onBack: () {},
                onInsert: (_) {},
              ),
            ),
          );

          // Frame 1: plain text renders immediately without blocking.
          final addedRow = find.byKey(TerminalDiffView.diffLineKeyFor(5));
          final lineBefore = tester.widget<Text>(
            find.descendant(
              of: addedRow,
              matching: find.text('final int v0 = 1;'),
            ),
          );
          expect(lineBefore.data, 'final int v0 = 1;');
          expect(lineBefore.textSpan, isNull);

          // Wait for async compute() to finish and repaint with syntax + intraline.
          final addedLineFinder = find.descendant(
            of: addedRow,
            matching: find.text('final int v0 = 1;'),
          );
          final deadline = DateTime.now().add(const Duration(seconds: 5));
          while (tester.widget<Text>(addedLineFinder).textSpan == null) {
            if (DateTime.now().isAfter(deadline)) {
              fail('Timed out waiting for async diff highlighting');
            }
            await tester.runAsync(
              () => Future<void>.delayed(const Duration(milliseconds: 5)),
            );
            await tester.pump();
          }

          final lineAfter = tester.widget<Text>(addedLineFinder);
          expect(lineAfter.textSpan, isNotNull);
          final spans = _leafSpansOf(lineAfter);
          final kwSpan = spans.firstWhere((s) => s.text == 'final');
          expect(kwSpan.style?.color, syntaxTheme.keyword);
          final numSpan = spans.firstWhere((s) => s.text == '1');
          expect(numSpan.style?.backgroundColor, isNotNull);
        },
      );
    });
  });
}
