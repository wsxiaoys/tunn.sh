import 'dart:ui' show Brightness;

import 'package:flutter/painting.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/code/code_syntax_highlighter.dart';
import 'package:tunn_app/core/presentation/code/diff_highlight.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

void main() {
  group('resolveCodeLanguage', () {
    test('resolves common extensions and full paths', () {
      expect(resolveCodeLanguage('main.go'), 'go');
      expect(resolveCodeLanguage('/repo/flutter/lib/app.dart'), 'dart');
      expect(resolveCodeLanguage('src/index.ts'), 'typescript');
      expect(resolveCodeLanguage('App.tsx'), 'typescript');
      expect(resolveCodeLanguage('module.mts'), 'typescript');
      expect(resolveCodeLanguage('script.js'), 'javascript');
      expect(resolveCodeLanguage('Button.jsx'), 'javascript');
      expect(resolveCodeLanguage('tool.py'), 'python');
      expect(resolveCodeLanguage('lib.rs'), 'rust');
      expect(resolveCodeLanguage('AppDelegate.swift'), 'swift');
      expect(resolveCodeLanguage('MainActivity.kt'), 'kotlin');
      expect(resolveCodeLanguage('build.gradle.kts'), 'kotlin');
      expect(resolveCodeLanguage('Main.java'), 'java');
      expect(resolveCodeLanguage('util.c'), 'c');
      expect(resolveCodeLanguage('util.h'), 'c');
      expect(resolveCodeLanguage('engine.cpp'), 'cpp');
      expect(resolveCodeLanguage('engine.hpp'), 'cpp');
      expect(resolveCodeLanguage('deploy.sh'), 'bash');
      expect(resolveCodeLanguage('init.zsh'), 'bash');
      expect(resolveCodeLanguage('config.json'), 'json');
      expect(resolveCodeLanguage('tsconfig.jsonc'), 'json');
      expect(resolveCodeLanguage('ci.yml'), 'yaml');
      expect(resolveCodeLanguage('pubspec.yaml'), 'yaml');
      expect(resolveCodeLanguage('Cargo.toml'), 'ini');
      expect(resolveCodeLanguage('settings.ini'), 'ini');
      expect(resolveCodeLanguage('README.md'), 'markdown');
      expect(resolveCodeLanguage('schema.sql'), 'sql');
      expect(resolveCodeLanguage('index.html'), 'xml');
      expect(resolveCodeLanguage('Info.plist'), 'xml');
      expect(resolveCodeLanguage('icon.svg'), 'xml');
      expect(resolveCodeLanguage('styles.css'), 'css');
      expect(resolveCodeLanguage('theme.scss'), 'scss');
      expect(resolveCodeLanguage('service.proto'), 'protobuf');
      expect(resolveCodeLanguage('script.rb'), 'ruby');
    });

    test('resolves special basenames case-insensitively', () {
      expect(resolveCodeLanguage('Makefile'), 'makefile');
      expect(resolveCodeLanguage('/project/GNUmakefile'), 'makefile');
      expect(resolveCodeLanguage('Dockerfile'), 'dockerfile');
      expect(resolveCodeLanguage('Dockerfile.prod'), 'dockerfile');
      expect(resolveCodeLanguage('Containerfile'), 'dockerfile');
      expect(resolveCodeLanguage('.zshrc'), 'bash');
      expect(resolveCodeLanguage('/home/user/.bashrc'), 'bash');
      expect(resolveCodeLanguage('.bash_profile'), 'bash');
      expect(resolveCodeLanguage('.profile'), 'bash');
      expect(resolveCodeLanguage('.env'), 'ini');
      expect(resolveCodeLanguage('.env.local'), 'ini');
      expect(resolveCodeLanguage('.env.production'), 'ini');
      expect(resolveCodeLanguage('Gemfile'), 'ruby');
    });

    test('returns null for unknown extensions or extensionless files', () {
      expect(resolveCodeLanguage('LICENSE'), isNull);
      expect(resolveCodeLanguage('notes.txt'), isNull);
      expect(resolveCodeLanguage('archive.bin'), isNull);
      expect(resolveCodeLanguage(''), isNull);
      expect(resolveCodeLanguage('   '), isNull);
    });

    test('registers only curated ~25 languages', () {
      expect(kRegisteredCodeLanguages.length, 25);
    });
  });

  group('CodeSyntaxTheme', () {
    test('maps all token groups for every palette in dark and light modes', () {
      for (final palette in AppPalette.values) {
        for (final brightness in Brightness.values) {
          final theme = CodeSyntaxTheme.fromPalette(palette, brightness);
          final terminal = palette.terminalThemeFor(brightness);
          expect(theme.plain, palette.foregroundFor(brightness));
          expect(theme.comment, palette.mutedForegroundFor(brightness));
          expect(theme.keyword, terminal.magenta);
          expect(theme.string, terminal.green);
          expect(theme.number, terminal.yellow);
          expect(theme.type, terminal.cyan);
          expect(theme.function, terminal.blue);
          expect(theme.meta, terminal.red);

          final commentStyle = theme.styleFor(
            CodeHighlightToken.comment,
            const TextStyle(fontSize: 12),
          );
          expect(commentStyle.fontStyle, FontStyle.italic);
        }
      }
    });
  });

  group('highlightCodeLines', () {
    test('preserves multiline block comments across line breaks', () {
      const code = '''/* line one
   line two
   line three */
final x = 42;
''';
      final lines = highlightCodeLines(code, 'dart');
      expect(lines.length, 4);
      for (var i = 0; i < 3; i++) {
        expect(lines[i], isNotEmpty);
        expect(
          lines[i].every((s) => s.token == CodeHighlightToken.comment),
          isTrue,
          reason: 'Line $i should remain a comment: ${lines[i]}',
        );
      }
      expect(
        lines[3].any(
          (s) => s.token == CodeHighlightToken.keyword && s.text == 'final',
        ),
        isTrue,
      );
      expect(
        lines[3].any(
          (s) => s.token == CodeHighlightToken.number && s.text == '42',
        ),
        isTrue,
      );
    });

    test('preserves multiline raw strings across line breaks in Go', () {
      const code = 'const msg = `hello\nworld\nend`\n';
      final lines = highlightCodeLines(code, 'go');
      expect(lines.length, 3);
      expect(
        lines[0].any((s) => s.token == CodeHighlightToken.string),
        isTrue,
      );
      expect(
        lines[1].every((s) => s.token == CodeHighlightToken.string),
        isTrue,
      );
      expect(
        lines[2].every((s) => s.token == CodeHighlightToken.string),
        isTrue,
      );
      // Round-trip text matches splitCodeLines exactly.
      final expected = splitCodeLines(code);
      for (var i = 0; i < expected.length; i++) {
        expect(lines[i].map((s) => s.text).join(), expected[i]);
      }
    });

    test('returns plain segments for null or unregistered language', () {
      const code = 'hello world\nsecond line';
      final lines = highlightCodeLines(code, null);
      expect(lines.length, 2);
      expect(lines[0], [
        const CodeHighlightSegment('hello world', CodeHighlightToken.plain),
      ]);
      expect(lines[1], [
        const CodeHighlightSegment('second line', CodeHighlightToken.plain),
      ]);
    });

    test('highlightCodeLinesAsync matches synchronous output', () async {
      const code = 'func main() {\n\tprintln("hi")\n}\n';
      final sync = highlightCodeLines(code, 'go');
      final async = await highlightCodeLinesAsync(code, 'go');
      expect(async, sync);
    });
  });

  group('computeIntralineDiff', () {
    test('highlights changed identifier, number, and punctuation tokens', () {
      final result = computeIntralineDiff(
        '  final int timeout = 5;',
        '  final int timeout = 15;',
      );
      expect(result.oldRanges, [const IntralineRange(22, 23)]);
      expect(result.newRanges, [const IntralineRange(22, 24)]);
    });

    test('returns empty ranges for identical lines', () {
      final result = computeIntralineDiff('const a = 1;', 'const a = 1;');
      expect(result.oldRanges, isEmpty);
      expect(result.newRanges, isEmpty);
    });

    test('handles completely different lines', () {
      final result = computeIntralineDiff('alpha', 'beta');
      expect(result.oldRanges, [const IntralineRange(0, 5)]);
      expect(result.newRanges, [const IntralineRange(0, 4)]);
    });

    test('guards against excessively long lines', () {
      final longOld = List<String>.generate(300, (i) => 'a$i').join(' ');
      final longNew = List<String>.generate(300, (i) => 'b$i').join(' ');
      final result = computeIntralineDiff(longOld, longNew);
      expect(result.oldRanges, isEmpty);
      expect(result.newRanges, isEmpty);
    });
  });

  group('highlightDiffLines (3-layer diff engine)', () {
    test(
      '2-stream highlighting preserves multiline comments spanning context and changes',
      () {
        const inputs = <DiffHighlightInputLine>[
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.hunk,
            rawLine: '@@ -1,4 +1,4 @@ void demo() {',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.context,
            rawLine: ' /* start comment',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.removed,
            rawLine: '-   old middle line',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.added,
            rawLine: '+   new middle line',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.context,
            rawLine: '    end comment */',
          ),
        ];

        final result = highlightDiffLines(inputs, 'dart');
        expect(result.length, inputs.length);

        // Context line 1, removed line 2, added line 3, context line 4 are all
        // inside the multiline block comment.
        for (var i = 1; i <= 4; i++) {
          expect(
            result[i].segments.every(
              (s) => s.token == CodeHighlightToken.comment,
            ),
            isTrue,
            reason: 'Diff line $i should stay a comment: ${result[i].segments}',
          );
        }

        // Layer 3 intraline diff highlights only 'old' vs 'new'.
        expect(result[2].intralineRanges, [const IntralineRange(3, 6)]);
        expect(result[3].intralineRanges, [const IntralineRange(3, 6)]);
      },
    );

    test(
      'similarity-guided pairing aligns shifted lines in multi-line blocks',
      () {
        const inputs = <DiffHighlightInputLine>[
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.hunk,
            rawLine: '@@ -1,2 +1,3 @@',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.removed,
            rawLine: '-  final int timeout = 5;',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.removed,
            rawLine: '-  final String host = "old.example";',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.added,
            rawLine: '+  // inserted unrelated comment',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.added,
            rawLine: '+  final int timeout = 15;',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.added,
            rawLine: '+  final String host = "new.example";',
          ),
        ];

        final result = highlightDiffLines(inputs, 'dart');
        // Unrelated inserted comment has no intraline ranges.
        expect(result[3].intralineRanges, isEmpty);
        // Shifted timeout line paired with old timeout line: only 5 vs 15.
        expect(result[1].intralineRanges, [const IntralineRange(22, 23)]);
        expect(result[4].intralineRanges, [const IntralineRange(22, 24)]);
        // Shifted host line paired with old host line: only old vs new.
        expect(result[2].intralineRanges, [const IntralineRange(23, 26)]);
        expect(result[5].intralineRanges, [const IntralineRange(23, 26)]);
      },
    );

    test('splitDiffHunkHeader separates range and trailing context', () {
      final withContext = splitDiffHunkHeader('@@ -10,4 +10,5 @@ class App {');
      expect(withContext.range, '@@ -10,4 +10,5 @@');
      expect(withContext.context, ' class App {');

      final noContext = splitDiffHunkHeader('@@ -1,2 +1,3 @@');
      expect(noContext.range, '@@ -1,2 +1,3 @@');
      expect(noContext.context, '');
    });

    test(
      'buildHighlightedDiffLineSpan intersects syntax foreground and intraline background',
      () {
        final theme = CodeSyntaxTheme.fromPalette(
          AppPalette.tokyoNight,
          Brightness.dark,
        );
        const base = TextStyle(fontSize: 12);
        const intralineBg = Color(0x5500FF00);
        const segments = <CodeHighlightSegment>[
          CodeHighlightSegment('final', CodeHighlightToken.keyword),
          CodeHighlightSegment(' timeout = ', CodeHighlightToken.plain),
          CodeHighlightSegment('15', CodeHighlightToken.number),
          CodeHighlightSegment(';', CodeHighlightToken.plain),
        ];
        // Highlight only '15' at [16, 18).
        final span = buildHighlightedDiffLineSpan(
          segments: segments,
          intralineRanges: const <IntralineRange>[IntralineRange(16, 18)],
          theme: theme,
          baseStyle: base,
          intralineBackground: intralineBg,
        );

        expect(span.toPlainText(), 'final timeout = 15;');
        final children = span.children!.cast<TextSpan>();
        final numSpan = children.firstWhere((s) => s.text == '15');
        expect(numSpan.style?.color, theme.number);
        expect(numSpan.style?.backgroundColor, intralineBg);

        final kwSpan = children.firstWhere((s) => s.text == 'final');
        expect(kwSpan.style?.color, theme.keyword);
        expect(kwSpan.style?.backgroundColor, isNull);
      },
    );

    test(
      'computeIntralineDiff preserves UTF-16 surrogate pairs for astral emoji',
      () {
        const oldLine = 'const icon = "🔥";';
        const newLine = 'const icon = "🚀";';
        final diff = computeIntralineDiff(oldLine, newLine);

        expect(diff.oldRanges, hasLength(1));
        expect(diff.newRanges, hasLength(1));
        expect(
          oldLine.substring(diff.oldRanges.first.start, diff.oldRanges.first.end),
          '🔥',
        );
        expect(
          newLine.substring(diff.newRanges.first.start, diff.newRanges.first.end),
          '🚀',
        );

        final theme = CodeSyntaxTheme.fromPalette(
          AppPalette.tunn,
          Brightness.dark,
        );
        const base = TextStyle(fontSize: 12);
        const bg = Color(0x5500FF00);
        final segments = highlightCodeLines(newLine, 'dart').first;
        final span = buildHighlightedDiffLineSpan(
          segments: segments,
          intralineRanges: diff.newRanges,
          theme: theme,
          baseStyle: base,
          intralineBackground: bg,
        );
        expect(span.toPlainText(), newLine);
        final emojiSpan = span.children!
            .cast<TextSpan>()
            .firstWhere((s) => s.style?.backgroundColor == bg);
        expect(emojiSpan.text, '🚀');
      },
    );

    test(
      'buildHighlightedDiffLineSpan handles empty and overlapping ranges safely',
      () {
        final theme = CodeSyntaxTheme.fromPalette(
          AppPalette.tunn,
          Brightness.light,
        );
        const base = TextStyle(fontSize: 12);
        const bg = Color(0x55FF0000);
        const segments = <CodeHighlightSegment>[
          CodeHighlightSegment('abcdef', CodeHighlightToken.plain),
        ];
        final span = buildHighlightedDiffLineSpan(
          segments: segments,
          intralineRanges: const <IntralineRange>[
            IntralineRange(2, 2), // empty
            IntralineRange(1, 4),
            IntralineRange(2, 3), // nested / overlapping
          ],
          theme: theme,
          baseStyle: base,
          intralineBackground: bg,
        );
        expect(span.toPlainText(), 'abcdef');
      },
    );

    test(
      'highlightDiffLines handles CRLF, empty lines, no-newline markers, and multi-file diffs',
      () {
        const inputs = <DiffHighlightInputLine>[
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.header,
            rawLine: 'diff --git a/a.go b/a.go',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.hunk,
            rawLine: '@@ -1,3 +1,3 @@ func main()',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.context,
            rawLine: ' ',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.removed,
            rawLine: '-const a = 1\r',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.added,
            rawLine: '+const a = 2\r',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.header,
            rawLine: r'\ No newline at end of file',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.header,
            rawLine: 'diff --git a/b.go b/b.go',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.hunk,
            rawLine: '@@ -1,1 +1,1 @@',
          ),
          DiffHighlightInputLine(
            kind: DiffHighlightLineKind.added,
            rawLine: '+return true',
          ),
        ];

        final result = highlightDiffLines(inputs, 'go');
        expect(result.length, inputs.length);
        // Empty context line stays intact.
        expect(result[2].segments.map((s) => s.text).join(), '');
        // Keyword & intraline diff work across CRLF lines.
        expect(
          result[3].segments.any(
            (s) => s.text == 'const' && s.token == CodeHighlightToken.keyword,
          ),
          isTrue,
        );
        expect(result[3].intralineRanges, isNotEmpty);
        expect(result[4].intralineRanges, isNotEmpty);
        // Second file hunk highlights cleanly.
        expect(
          result[8].segments.any(
            (s) => s.text == 'return' && s.token == CodeHighlightToken.keyword,
          ),
          isTrue,
        );
      },
    );
  });
}
