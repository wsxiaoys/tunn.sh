import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/code/code_syntax_highlighter.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/presentation/remote_git_branch_resolver.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';

import '../../support/terminal_doubles.dart';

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
group('statusCmd', () {
    test('reads the root and the status in one exec', () {
      final cmd = statusCmd('/repo');
      expect(cmd, startsWith('r=\$('));
      expect(cmd, contains(gitCmd('/repo', 'rev-parse --show-toplevel')));
      expect(cmd, contains(gitCmd('/repo', 'status --porcelain=v1 -z -b')));
      expect(cmd, contains("printf '%s\\0' \"\$r\""));
    });

    test('emits PowerShell 5.1/7-safe command on Windows', () {
      final cmd = statusCmd("/C:/Users/O'Connor/repo", isWindows: true);
      expect(
        cmd,
        r"$env:GIT_TERMINAL_PROMPT='0'; $env:GIT_PAGER='cat'; "
        r'$r = (& git --no-pager --no-optional-locks --literal-pathspecs '
        r"-c 'core.fsmonitor=' -C 'C:/Users/O''Connor/repo' "
        r'rev-parse --show-toplevel); '
        r'if ($? -and $LASTEXITCODE -eq 0 -and $r) { '
        r'[Console]::Out.Write((($r -join "`n").TrimEnd("`r", "`n")) + [char]0); '
        r'[Console]::Out.Flush(); '
        r'& git --no-pager --no-optional-locks --literal-pathspecs '
        r"-c 'core.fsmonitor=' -C 'C:/Users/O''Connor/repo' "
        r'status --porcelain=v1 -z -b '
        r'} else { if ($LASTEXITCODE) { exit $LASTEXITCODE } else { exit 1 } }',
      );
      expect(cmd, isNot(contains('&&')));
    });

    test('normalizes Windows drive root /C: to C:/ in statusCmd', () {
      final cmd = statusCmd('/C:', isWindows: true);
      expect(cmd, contains("-C 'C:/' rev-parse --show-toplevel"));
      expect(cmd, contains("-C 'C:/' status --porcelain=v1 -z -b"));
      expect(cmd, isNot(contains("-C 'C:' ")));
    });
  });

  group('parseStatus', () {
    test('splits the repo root from the porcelain status', () {
      final parsed = parseStatus('/repo\u0000## main\u0000 M a.txt\u0000');
      expect(parsed, isNotNull);
      expect(parsed!.repo, '/repo');
      expect(parsed.status, '## main\u0000 M a.txt\u0000');
    });

    test('normalizes Windows git root to canonical SFTP path when isWindows', () {
      final parsed = parseStatus(
        'c:/users/a\u0000## main\u0000 M a.txt\u0000',
        isWindows: true,
      );
      expect(parsed, isNotNull);
      expect(parsed!.repo, '/C:/users/a');
      expect(parsed.status, '## main\u0000 M a.txt\u0000');

      final backslash = parseStatus(
        r'C:\Users\Alice\repo' '\u0000## main\u0000',
        isWindows: true,
      );
      expect(backslash!.repo, '/C:/Users/Alice/repo');

      final driveRoot = parseStatus(
        'C:/\u0000## main\u0000',
        isWindows: true,
      );
      expect(driveRoot!.repo, '/C:/');
    });

    test('returns null without the NUL separator', () {
      expect(parseStatus('fatal: not a git repository'), isNull);
    });
  });

  group('parseBranch', () {
    test('a plain branch has no upstream', () {
      final branch = parseBranch('## main\u0000');
      expect(branch, isNotNull);
      expect(branch!.name, 'main');
      expect(branch.upstream, isNull);
      expect(branch.ahead, 0);
      expect(branch.behind, 0);
      expect(branch.detached, isFalse);
      expect(branch.unborn, isFalse);
    });

    test('parses upstream, ahead and behind', () {
      final branch = parseBranch('## main...origin/main [ahead 2, behind 1]\u0000');
      expect(branch!.name, 'main');
      expect(branch.upstream, 'origin/main');
      expect(branch.ahead, 2);
      expect(branch.behind, 1);
    });

    test('parses ahead without behind', () {
      final branch = parseBranch('## feat...origin/feat [ahead 3]\u0000');
      expect(branch!.upstream, 'origin/feat');
      expect(branch.ahead, 3);
      expect(branch.behind, 0);
    });

    test('detects a detached HEAD', () {
      final branch = parseBranch('## HEAD (no branch)\u0000');
      expect(branch!.name, 'HEAD');
      expect(branch.detached, isTrue);
    });

    test('detects an unborn branch', () {
      final branch = parseBranch('## No commits yet on main\u0000');
      expect(branch!.name, 'main');
      expect(branch.unborn, isTrue);
    });

    test('returns null without a header', () {
      expect(parseBranch(' M a.txt\u0000'), isNull);
    });
  });

  group('parseChanges', () {
    test('reads a modified work-tree file', () {
      final changes = parseChanges(' M a.txt\u0000');
      expect(changes, hasLength(1));
      expect(changes.single.x, ' ');
      expect(changes.single.y, 'M');
      expect(changes.single.path, 'a.txt');
      expect(changes.single.from, isNull);
    });

    test('reads a staged and unstaged file', () {
      final changes = parseChanges('MM b.txt\u0000');
      expect(changes.single.x, 'M');
      expect(changes.single.y, 'M');
      expect(changes.single.path, 'b.txt');
    });

    test('reads an added file', () {
      final changes = parseChanges('A  c.txt\u0000');
      expect(changes.single.x, 'A');
      expect(changes.single.y, ' ');
      expect(changes.single.path, 'c.txt');
    });

    test('reads a rename NUL pair', () {
      final changes = parseChanges('R  new.txt\u0000old.txt\u0000');
      expect(changes, hasLength(1));
      expect(changes.single.x, 'R');
      expect(changes.single.path, 'new.txt');
      expect(changes.single.from, 'old.txt');
    });

    test('reads a copy NUL pair', () {
      final changes = parseChanges('C  copy.txt\u0000src.txt\u0000');
      expect(changes.single.x, 'C');
      expect(changes.single.path, 'copy.txt');
      expect(changes.single.from, 'src.txt');
    });

    test('reads an untracked file and skips the branch header', () {
      final changes = parseChanges('## main\u0000?? u.txt\u0000');
      expect(changes, hasLength(1));
      expect(changes.single.x, '?');
      expect(changes.single.y, '?');
      expect(changes.single.path, 'u.txt');
    });

    test('caps a huge repository at maxChanges', () {
      final buffer = StringBuffer();
      for (var i = 0; i < maxChanges + 500; i++) {
        buffer.write(' M f$i.txt\u0000');
      }
      expect(parseChanges(buffer.toString()), hasLength(maxChanges));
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

  group('diffCmd', () {
    test('staged diff reads the index against HEAD', () {
      const change = GitChange(x: 'M', y: ' ', path: 'a b.txt');
      expect(
        diffCmd('/repo', change, staged: true),
        gitCmd('/repo', "diff --cached --no-color -- 'a b.txt'"),
      );
    });

    test('unstaged diff reads the work tree against the index', () {
      const change = GitChange(x: ' ', y: 'M', path: 'a.txt');
      expect(
        diffCmd('/repo', change, staged: false),
        gitCmd('/repo', 'diff --no-color -- a.txt'),
      );
    });

    test('Windows diffCmd quotes -- and paths with psQuote', () {
      const stagedChange = GitChange(
        x: 'M',
        y: ' ',
        path: "-it's,a@b%c.txt",
      );
      expect(
        diffCmd(
          '/C:/Users/Alice/repo',
          stagedChange,
          staged: true,
          isWindows: true,
        ),
        gitCmd(
          '/C:/Users/Alice/repo',
          "diff --cached --no-color '--' '-it''s,a@b%c.txt'",
          isWindows: true,
        ),
      );

      const unstagedChange = GitChange(x: ' ', y: 'M', path: 'src/a.txt');
      expect(
        diffCmd('/C:', unstagedChange, staged: false, isWindows: true),
        gitCmd(
          '/C:',
          "diff --no-color '--' 'src/a.txt'",
          isWindows: true,
        ),
      );
    });
  });
  });

  group('remote git branch resolver', () {
test('resolves named branch and notifies once on change', () async {
    var notifications = 0;
    final resolver = RemoteGitBranchResolver(
      onBranchChanged: () => notifications += 1,
    );
    final aux = ControllableAuxSession(
      onExec: (_) async =>
          const ExecOutput(exitCode: 0, stdout: 'main\n', stderr: ''),
    );

    await resolver.resolve(aux, '/repo');
    expect(resolver.gitBranch, 'main');
    expect(notifications, 1);

    // Identical result does not notify again.
    await resolver.resolve(aux, '/repo');
    expect(resolver.gitBranch, 'main');
    expect(notifications, 1);

    resolver.dispose();
  });

  test('falls back to short commit SHA on detached HEAD', () async {
    var notifications = 0;
    final resolver = RemoteGitBranchResolver(
      onBranchChanged: () => notifications += 1,
    );
    final aux = ControllableAuxSession(
      onExec: (cmd) async {
        if (cmd.contains('--abbrev-ref')) {
          return const ExecOutput(exitCode: 0, stdout: 'HEAD\n', stderr: '');
        }
        return const ExecOutput(exitCode: 0, stdout: 'abc1234\n', stderr: '');
      },
    );

    await resolver.resolve(aux, '/repo');
    expect(resolver.gitBranch, 'abc1234');
    expect(notifications, 1);
    expect(aux.commands.length, 2);

    resolver.dispose();
  });

  test('falls back to literal HEAD when detached short SHA fails', () async {
    final resolver = RemoteGitBranchResolver(onBranchChanged: () {});
    final aux = ControllableAuxSession(
      onExec: (cmd) async {
        if (cmd.contains('--abbrev-ref')) {
          return const ExecOutput(exitCode: 0, stdout: 'HEAD\n', stderr: '');
        }
        return const ExecOutput(exitCode: 128, stdout: '', stderr: 'fatal');
      },
    );

    await resolver.resolve(aux, '/repo');
    expect(resolver.gitBranch, 'HEAD');
    resolver.dispose();
  });

  test('ignores stale in-flight resolution after reset or newer resolve', () async {
    var notifications = 0;
    final resolver = RemoteGitBranchResolver(
      onBranchChanged: () => notifications += 1,
    );
    final firstCompleter = Completer<ExecOutput>();
    var call = 0;
    final aux = ControllableAuxSession(
      onExec: (_) {
        call += 1;
        if (call == 1) {
          return firstCompleter.future;
        }
        return Future.value(
          const ExecOutput(exitCode: 0, stdout: 'feature\n', stderr: ''),
        );
      },
    );

    final firstFuture = resolver.resolve(aux, '/repo-a');
    await resolver.resolve(aux, '/repo-b');
    expect(resolver.gitBranch, 'feature');
    expect(notifications, 1);

    // Late completion of first lookup must not overwrite 'feature'.
    firstCompleter.complete(
      const ExecOutput(exitCode: 0, stdout: 'stale\n', stderr: ''),
    );
    await firstFuture;
    expect(resolver.gitBranch, 'feature');
    expect(notifications, 1);

    // Reset clears branch and invalidates any subsequent late completion.
    resolver.reset();
    expect(resolver.gitBranch, isNull);
    resolver.dispose();
  });

  test('respects isCurrent predicate', () async {
    var current = true;
    final resolver = RemoteGitBranchResolver(onBranchChanged: () {});
    final completer = Completer<ExecOutput>();
    final aux = ControllableAuxSession(onExec: (_) => completer.future);

    final future = resolver.resolve(aux, '/repo', isCurrent: () => current);
    current = false;
    completer.complete(
      const ExecOutput(exitCode: 0, stdout: 'main\n', stderr: ''),
    );
    await future;

    expect(resolver.gitBranch, isNull);
    resolver.dispose();
  });

  test(
    'dispose aborts in-flight resolution without mutating state or issuing follow-up exec',
    () async {
      var notifications = 0;
      final resolver = RemoteGitBranchResolver(
        onBranchChanged: () => notifications += 1,
      );
      final completer = Completer<ExecOutput>();
      final aux = ControllableAuxSession(
        onExec: (cmd) {
          if (cmd.contains('--abbrev-ref')) {
            return completer.future;
          }
          return Future.value(
            const ExecOutput(exitCode: 0, stdout: 'abc1234\n', stderr: ''),
          );
        },
      );

      final future = resolver.resolve(aux, '/repo');
      resolver.dispose();
      completer.complete(
        const ExecOutput(exitCode: 0, stdout: 'HEAD\n', stderr: ''),
      );
      await future;

      expect(resolver.gitBranch, isNull);
      expect(notifications, 0);
      expect(aux.commands.length, 1);
    },
  );

  test('uses PowerShell gitCmd on Windows nodes (including detached HEAD)', () async {
    var notifications = 0;
    final resolver = RemoteGitBranchResolver(
      onBranchChanged: () => notifications += 1,
      nodePlatform: 'windows/amd64',
    );
    final aux = ControllableAuxSession(
      onExec: (cmd) async {
        if (cmd.contains('--abbrev-ref')) {
          return const ExecOutput(exitCode: 0, stdout: 'HEAD\r\n', stderr: '');
        }
        return const ExecOutput(exitCode: 0, stdout: 'deadbee\r\n', stderr: '');
      },
    );

    await resolver.resolve(aux, '/C:/Users/Alice/repo');
    expect(resolver.gitBranch, 'deadbee');
    expect(notifications, 1);
    expect(aux.commands, [
      gitCmd('/C:/Users/Alice/repo', 'rev-parse --abbrev-ref HEAD', isWindows: true),
      gitCmd('/C:/Users/Alice/repo', 'rev-parse --short HEAD', isWindows: true),
    ]);

    // Also verifies windows/arm64 and drive-root /C: -> C:/.
    final armResolver = RemoteGitBranchResolver(
      onBranchChanged: () {},
      nodePlatform: 'windows/arm64',
    );
    final armAux = ControllableAuxSession(
      onExec: (_) async =>
          const ExecOutput(exitCode: 0, stdout: 'main\r\n', stderr: ''),
    );
    await armResolver.resolve(armAux, '/C:');
    expect(armResolver.gitBranch, 'main');
    expect(armAux.commands, [
      gitCmd('/C:', 'rev-parse --abbrev-ref HEAD', isWindows: true),
    ]);
    expect(armAux.commands.single, contains("-C 'C:/'"));

    resolver.dispose();
    armResolver.dispose();
  });
  });

  group('syntax & diff highlight', () {
const palette = AppPalette.tokyoNight;

  group('Monospace font constants and fallbacks', () {
    test('TerminalFontOption exposes Menlo / Courier New / monospace fallback', () {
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
    });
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
        final lines = List<String>.generate(
          340,
          (i) => 'final item$i = $i;',
        );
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
        final plainWidget = tester.widget<Text>(find.text('final item0 = 0;'));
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
