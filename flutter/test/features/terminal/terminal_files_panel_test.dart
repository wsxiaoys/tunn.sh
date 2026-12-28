import 'dart:async';
import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/presentation/markdown/tunn_markdown.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_viewer_page.dart';

import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';

SftpEntry _dir(String path, String name) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.directory);

SftpEntry _file(String path, String name, {int? size}) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.file, size: size);

Future<void> _pumpPanel(
  WidgetTester tester, {
  required TerminalSessionController session,
  double width = 400,
  double height = 700,
  TerminalFilesTab tab = TerminalFilesTab.browse,
  String? initialDirectory,
  bool settle = true,
  ValueChanged<String>? onOpenNewTabInDirectory,
  ValueChanged<String>? onInsertPath,
  ValueChanged<TerminalFloatingItem>? onFloatItem,
}) async {
  await tester.pumpWidget(
    MaterialApp(
      home: Scaffold(
        body: Center(
          child: SizedBox(
            width: width,
            height: height,
            child: TerminalFilesPanel(
              key: ValueKey(session),
              session: session,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              initialTab: tab,
              initialDirectory: initialDirectory,
              onOpenNewTabInDirectory: onOpenNewTabInDirectory,
              onInsertPath: onInsertPath,
              onFloatItem: onFloatItem,
            ),
          ),
        ),
      ),
    ),
  );
  if (settle) {
    await tester.pumpAndSettle();
  } else {
    await tester.pump();
  }
}

Future<void> _pumpViewer(
  WidgetTester tester, {
  required FakeSftpSession sftp,
  required String path,
  required String name,
}) async {
  await tester.pumpWidget(
    MaterialApp(
      home: Scaffold(
        body: TerminalFileViewer(
          sftp: sftp,
          file: TerminalFileViewerTarget(
            path: path,
            name: name,
            subtitle: '/f',
          ),
          palette: AppPalette.catppuccin,
          brightness: Brightness.dark,
          actions: TerminalFileViewerActions(onBack: () {}, onInsert: (_) {}),
        ),
      ),
    ),
  );
  await tester.pumpAndSettle();
}

void main() {
  group('Browse tab', () {
    testWidgets('starts at the terminal cwd and navigates in and back up', (
      tester,
    ) async {
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {
          '/home/u': [
            _dir('/home/u/project', 'project'),
            _file('/home/u/notes.txt', 'notes.txt'),
          ],
          '/home/u/project': [
            _dir('/home/u/project/src', 'src'),
            _file('/home/u/project/README.md', 'README.md'),
          ],
          '/home/u/project/src': [
            _file('/home/u/project/src/main.dart', 'main.dart'),
          ],
        },
      );
      final session = _FakeFilesSession(
        sftp: sftp,
        cwdValue: '/home/u/project',
      );
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session);

      expect(find.text('/home/u/project'), findsOneWidget);
      expect(find.text('src'), findsOneWidget);
      expect(find.text('README.md'), findsOneWidget);

      await tester.tap(find.text('src'));
      await tester.pumpAndSettle();
      expect(find.text('main.dart'), findsOneWidget);

      await tester.tap(find.text('..'));
      await tester.pumpAndSettle();
      expect(find.text('README.md'), findsOneWidget);
    });

    testWidgets('toggles hidden dotfiles', (tester) async {
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {
          '/home/u': [
            _file('/home/u/.env', '.env'),
            _file('/home/u/README.md', 'README.md'),
          ],
        },
      );
      final session = _FakeFilesSession(sftp: sftp, cwdValue: '/home/u');
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session);

      expect(find.text('.env'), findsNothing);
      await tester.tap(find.byTooltip('Show hidden files'));
      await tester.pumpAndSettle();
      expect(find.text('.env'), findsOneWidget);
    });

    testWidgets('inserts a shell-quoted path into the terminal', (
      tester,
    ) async {
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {
          '/home/u': [_dir('/home/u/my project', 'my project')],
        },
      );
      final session = _FakeFilesSession(sftp: sftp, cwdValue: '/home/u');
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session);

      await tester.tap(find.byTooltip('Insert path'));
      await tester.pump();

      expect(session.sent, ["'/home/u/my project' "]);
    });

    testWidgets('routes Insert path through onInsertPath when provided', (
      tester,
    ) async {
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {
          '/home/u': [_dir('/home/u/my project', 'my project')],
        },
      );
      final session = _FakeFilesSession(sftp: sftp, cwdValue: '/home/u');
      addTearDown(session.dispose);
      final inserted = <String>[];

      await _pumpPanel(tester, session: session, onInsertPath: inserted.add);

      await tester.tap(find.byTooltip('Insert path'));
      await tester.pump();

      expect(inserted, ["'/home/u/my project'"]);
      expect(session.sent, isEmpty);
    });

    testWidgets(
      'shows + Tab in Browse path bar for cwd-capable muxers and passes current folder',
      (tester) async {
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/home/u',
          tree: {
            '/home/u': [_dir('/home/u/zealt', 'zealt')],
            '/home/u/zealt': [_file('/home/u/zealt/README.md', 'README.md')],
          },
        );
        final rexSession = _FakeFilesSession(
          sftp: sftp,
          cwdValue: '/home/u',
          muxerValue: 'rex',
        );
        addTearDown(rexSession.dispose);

        String? openedDir;
        await _pumpPanel(
          tester,
          session: rexSession,
          onOpenNewTabInDirectory: (dir) => openedDir = dir,
        );

        await tester.tap(find.text('zealt'));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalFilesOpenTabKey), findsOneWidget);

        await tester.tap(find.byKey(terminalFilesOpenTabKey));
        await tester.pumpAndSettle();
        expect(openedDir, '/home/u/zealt');

        // Shown for native-workspace muxers (herdr, tuios) since they also
        // support --cwd orthogonally.
        for (final muxer in const ['herdr', 'tuios']) {
          final muxerSession = _FakeFilesSession(
            sftp: sftp,
            cwdValue: '/home/u',
            muxerValue: muxer,
          );
          addTearDown(muxerSession.dispose);
          String? muxerDir;
          await _pumpPanel(
            tester,
            session: muxerSession,
            onOpenNewTabInDirectory: (dir) => muxerDir = dir,
          );
          expect(find.byKey(terminalFilesOpenTabKey), findsOneWidget);
          await tester.tap(find.byKey(terminalFilesOpenTabKey));
          await tester.pumpAndSettle();
          expect(muxerDir, '/home/u');
        }

        // Shown for any non-empty muxer; hidden for plain shells.
        final otherMuxerSession = _FakeFilesSession(
          sftp: sftp,
          cwdValue: '/home/u',
          muxerValue: 'screen',
        );
        addTearDown(otherMuxerSession.dispose);
        await _pumpPanel(
          tester,
          session: otherMuxerSession,
          onOpenNewTabInDirectory: (_) {},
        );
        expect(find.byKey(terminalFilesOpenTabKey), findsOneWidget);

        final plainSession = _FakeFilesSession(sftp: sftp, cwdValue: '/home/u');
        addTearDown(plainSession.dispose);
        await _pumpPanel(
          tester,
          session: plainSession,
          onOpenNewTabInDirectory: (_) {},
        );
        expect(find.byKey(terminalFilesOpenTabKey), findsNothing);
      },
    );

    testWidgets('the hidden-files toggle lines up with the row actions', (
      tester,
    ) async {
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {
          '/home/u': [_dir('/home/u/project', 'project')],
        },
      );
      final session = _FakeFilesSession(sftp: sftp, cwdValue: '/home/u');
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session);

      final eye = tester.getCenter(find.byIcon(Icons.visibility_off_rounded));
      final insert = tester.getCenter(find.byIcon(Icons.input_rounded).first);
      expect((eye.dx - insert.dx).abs(), lessThan(0.5));
    });

    testWidgets(
      'keeps the shared sftp open across panel opens and closes, and closes it on dispose',
      (tester) async {
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/home/u',
          tree: {
            '/home/u': [_file('/home/u/README.md', 'README.md')],
          },
        );
        final session = _FakeFilesSession(sftp: sftp, cwdValue: '/home/u');
        // No addTearDown: this test disposes the session itself.

        await _pumpPanel(tester, session: session);
        expect(session.sftpOpens, 1);

        await tester.pumpWidget(const SizedBox());
        await tester.pumpAndSettle();
        // The session cache owns the SFTP session; closing the panel leaves it up.
        expect(sftp.closeCount, 0);

        await _pumpPanel(tester, session: session);
        expect(session.sftpOpens, 1); // reused, not reopened
        expect(sftp.closeCount, 0);

        await tester.pumpWidget(const SizedBox());
        await tester.pumpAndSettle();
        session.dispose();
        await tester.pump();
        expect(sftp.closeCount, 1);
      },
    );
  });

  group('warm cache', () {
    testWidgets('navigating into a cached folder never flashes a spinner', (
      tester,
    ) async {
      const cwd = '/home/u';
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: cwd,
        tree: {
          cwd: [_dir('$cwd/src', 'src')],
          '$cwd/src': [_file('$cwd/src/main.dart', 'main.dart')],
        },
      );
      final session = _FakeFilesSession(sftp: sftp, cwdValue: cwd);
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session);
      await session.filesCache.loadEntries('$cwd/src');
      final listed = sftp.listed.length;

      await tester.tap(find.text('src'));
      await tester.pump();

      // The very next frame already shows the cached listing.
      expect(find.byType(CircularProgressIndicator), findsNothing);
      expect(find.text('main.dart'), findsOneWidget);
      await tester.pumpAndSettle();
      expect(find.text('main.dart'), findsOneWidget);
      expect(sftp.listed.length, listed);
    });

    testWidgets('renders Browse immediately from a prefetched cache', (
      tester,
    ) async {
      const cwd = '/home/u';
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: cwd,
        tree: {
          cwd: [_file('$cwd/README.md', 'README.md')],
        },
      );
      final session = _FakeFilesSession(sftp: sftp, cwdValue: cwd);
      addTearDown(session.dispose);

      await session.filesCache.prefetch(cwd);
      final listed = sftp.listed.length;
      final executed = session.execCalls.length;

      await _pumpPanel(tester, session: session);

      expect(find.text('README.md'), findsOneWidget);
      // No extra round-trip: the warm listing is painted as-is.
      expect(sftp.listed.length, listed);
      expect(session.execCalls.length, executed);
    });

    testWidgets('renders Changes immediately from a prefetched cache', (
      tester,
    ) async {
      const cwd = '/repo';
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {cwd: []},
      );
      final session = _FakeFilesSession(
        sftp: sftp,
        cwdValue: cwd,
        execResults: {
          statusCmd(cwd): const ExecOutput(
            stdout: '/repo\u0000## main\u0000 M a.txt\u0000',
            stderr: '',
            exitCode: 0,
          ),
        },
      );
      addTearDown(session.dispose);

      await session.filesCache.prefetch(cwd);
      final executed = session.execCalls.length;

      await _pumpPanel(tester, session: session, tab: TerminalFilesTab.changes);

      expect(find.text('main'), findsOneWidget);
      expect(find.text('a.txt'), findsOneWidget);
      expect(session.execCalls.length, executed);
    });

    testWidgets('renders Docs immediately from a prefetched cache', (
      tester,
    ) async {
      const cwd = '/home/u';
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: cwd,
        tree: {
          cwd: [
            _file('$cwd/README.md', 'README.md'),
            _dir('$cwd/docs', 'docs'),
          ],
          '$cwd/docs': [_file('$cwd/docs/guide.md', 'guide.md')],
        },
      );
      final session = _FakeFilesSession(sftp: sftp, cwdValue: cwd);
      addTearDown(session.dispose);

      await session.filesCache.prefetch(cwd);
      final listed = sftp.listed.length;

      await _pumpPanel(tester, session: session, tab: TerminalFilesTab.docs);

      expect(find.text('README.md'), findsOneWidget);
      expect(find.text('guide.md'), findsOneWidget);
      expect(sftp.listed.length, listed);
    });
  });

  group('Changes tab', () {
    testWidgets('renders the branch, ahead/behind and the three groups', (
      tester,
    ) async {
      const cwd = '/home/u/project';
      const status =
          '/home/u/project\u0000'
          '## main...origin/main [ahead 2, behind 1]\u0000'
          ' M mod.txt\u0000'
          'A  add.txt\u0000'
          '?? new.txt\u0000';
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {cwd: []},
      );
      final session = _FakeFilesSession(
        sftp: sftp,
        cwdValue: cwd,
        execResults: {
          statusCmd(cwd): const ExecOutput(
            stdout: status,
            stderr: '',
            exitCode: 0,
          ),
        },
      );
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session, tab: TerminalFilesTab.changes);

      expect(find.text('main'), findsOneWidget);
      expect(find.text('↑2'), findsOneWidget);
      expect(find.text('↓1'), findsOneWidget);
      expect(find.text('STAGED'), findsOneWidget);
      expect(find.text('CHANGES'), findsOneWidget);
      expect(find.text('UNTRACKED'), findsOneWidget);
      expect(find.text('mod.txt'), findsOneWidget);
      expect(find.text('add.txt'), findsOneWidget);
      expect(find.text('new.txt'), findsOneWidget);
    });

    _FakeFilesSession slowDiffSession(
      GitChange change,
      Completer<ExecOutput> diff,
    ) {
      const cwd = '/repo';
      return _FakeFilesSession(
        sftp: FakeSftpSession(
          throwOnMissingFile: true,
          home: cwd,
          tree: {cwd: []},
        ),
        cwdValue: cwd,
        execResults: {
          statusCmd(cwd): const ExecOutput(
            stdout: '/repo\u0000## main\u0000 M src/a.txt\u0000',
            stderr: '',
            exitCode: 0,
          ),
        },
        pendingExec: {diffCmd(cwd, change, staged: false): diff.future},
      );
    }

    testWidgets('opens the diff view at once with a loader while git runs', (
      tester,
    ) async {
      const change = GitChange(x: ' ', y: 'M', path: 'src/a.txt');
      final diff = Completer<ExecOutput>();
      final session = slowDiffSession(change, diff);
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session, tab: TerminalFilesTab.changes);
      await tester.tap(find.text('a.txt'));
      await tester.pump();
      await tester.pump();

      // Frame 0 after the tap: the diff view's header is up, with a loader,
      // although `git diff` has not answered yet.
      expect(find.byType(TerminalDiffView), findsOneWidget);
      expect(
        find.byKey(const ValueKey('terminal-diff-loading')),
        findsOneWidget,
      );
      expect(find.byTooltip('Back'), findsOneWidget);
      expect(find.text('a.txt'), findsAtLeastNWidgets(1));

      diff.complete(
        const ExecOutput(
          stdout: '@@ -1 +1 @@\n-old\n+new\n',
          stderr: '',
          exitCode: 0,
        ),
      );
      await tester.pumpAndSettle();

      expect(find.byKey(const ValueKey('terminal-diff-loading')), findsNothing);
      // #777 renders the +/- sign in the gutter and the line body without its
      // prefix, so the prefixed line is no longer one Text.
      expect(find.text('@@ -1 +1 @@'), findsOneWidget);
      expect(find.text('old'), findsOneWidget);
      expect(find.text('new'), findsOneWidget);
      expect(find.text('-old'), findsNothing);
      expect(find.text('+new'), findsNothing);
    });

    testWidgets('a diff that lands after Back does not reopen the view', (
      tester,
    ) async {
      const change = GitChange(x: ' ', y: 'M', path: 'src/a.txt');
      final diff = Completer<ExecOutput>();
      final session = slowDiffSession(change, diff);
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session, tab: TerminalFilesTab.changes);
      await tester.tap(find.text('a.txt'));
      await tester.pump();
      await tester.pump();
      expect(find.byType(TerminalDiffView), findsOneWidget);

      await tester.tap(find.byTooltip('Back'));
      await tester.pumpAndSettle();
      expect(find.byType(TerminalDiffView), findsNothing);

      diff.complete(
        const ExecOutput(stdout: '+late\n', stderr: '', exitCode: 0),
      );
      await tester.pumpAndSettle();

      // The stale reply is dropped: still on the Changes list.
      expect(find.byType(TerminalDiffView), findsNothing);
      expect(find.text('+late'), findsNothing);
      expect(find.text('a.txt'), findsOneWidget);
    });

    testWidgets('shows a calm state when the folder is not a repository', (
      tester,
    ) async {
      const cwd = '/tmp';
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/tmp',
        tree: {cwd: []},
      );
      final session = _FakeFilesSession(
        sftp: sftp,
        cwdValue: cwd,
        execResults: {
          statusCmd(cwd): const ExecOutput(
            stdout: '',
            stderr: 'fatal: not a git repository',
            exitCode: 128,
          ),
        },
      );
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session, tab: TerminalFilesTab.changes);

      expect(find.text('Not a git repository'), findsOneWidget);
    });

    testWidgets('shows git unavailable when exec fails', (tester) async {
      const cwd = '/repo';
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/repo',
        tree: {cwd: []},
      );
      final session = _FakeFilesSession(
        sftp: sftp,
        cwdValue: cwd,
        execThrows: true,
      );
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session, tab: TerminalFilesTab.changes);

      expect(find.text('Git is unavailable on this node'), findsOneWidget);
    });

    testWidgets('reports a clean working tree', (tester) async {
      const cwd = '/repo';
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/repo',
        tree: {cwd: []},
      );
      final session = _FakeFilesSession(
        sftp: sftp,
        cwdValue: cwd,
        execResults: {
          statusCmd(cwd): const ExecOutput(
            stdout: '/repo\u0000## main\u0000',
            stderr: '',
            exitCode: 0,
          ),
        },
      );
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session, tab: TerminalFilesTab.changes);

      expect(find.text('Working tree clean'), findsOneWidget);
    });
  });

  group('Docs tab', () {
    testWidgets('lists documents and opens the Markdown preview + source', (
      tester,
    ) async {
      const cwd = '/home/u';
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: cwd,
        tree: {
          cwd: [
            _file('/home/u/README.md', 'README.md'),
            _file('/home/u/notes.txt', 'notes.txt'),
            _dir('/home/u/docs', 'docs'),
          ],
          '/home/u/docs': [_file('/home/u/docs/guide.md', 'guide.md')],
        },
        files: {
          '/home/u/README.md': Uint8List.fromList(
            utf8.encode(
              '# Title\n\nHello **world**\n\n'
              '| hop | transport |\n| --- | --- |\n| relay | ssh -W |\n\n'
              r'Area $\pi r^2$.'
              '\n',
            ),
          ),
        },
      );
      final session = _FakeFilesSession(sftp: sftp, cwdValue: cwd);
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session, tab: TerminalFilesTab.docs);

      expect(find.text('README.md'), findsOneWidget);
      expect(find.text('guide.md'), findsOneWidget);
      // Only Markdown is a document: a note in the same folder is not.
      expect(find.text('notes.txt'), findsNothing);

      await tester.tap(find.text('README.md'));
      await tester.pumpAndSettle();
      // Rendered by the shared Markdown widget: a table, not pipes; TeX, not
      // dollar signs.
      expect(find.byType(TunnMarkdown), findsOneWidget);
      expect(find.text('Title'), findsOneWidget);
      expect(find.text('transport'), findsOneWidget);
      expect(find.text('ssh -W'), findsOneWidget);
      expect(find.textContaining('|'), findsNothing);
      expect(find.textContaining(r'$'), findsNothing);
      expect(tester.takeException(), isNull);

      await tester.tap(find.byTooltip('Source'));
      await tester.pumpAndSettle();
      expect(find.byType(TunnMarkdown), findsNothing);
      expect(find.textContaining('# Title'), findsOneWidget);
    });

    testWidgets('says so when the scan stopped early', (tester) async {
      const cwd = '/home/u/project';
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {cwd: []},
      );
      final session = _FakeFilesSession(
        sftp: sftp,
        cwdValue: cwd,
        execResults: {
          statusCmd(cwd): const ExecOutput(
            stdout: '/home/u/project\u0000## main\u0000',
            stderr: '',
            exitCode: 0,
          ),
          gitCmd(cwd, 'ls-files -z -co --exclude-standard'): ExecOutput(
            stdout: List.generate(600, (i) => 'doc$i.md').join('\u0000'),
            stderr: '',
            exitCode: 0,
          ),
        },
      );
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session, tab: TerminalFilesTab.docs);

      expect(find.text('doc0.md'), findsOneWidget);
      expect(find.textContaining('Stopped early'), findsOneWidget);
    });
  });

  group('TerminalFileViewer', () {
    testWidgets('renders text with line numbers', (tester) async {
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/f',
        tree: {
          '/f': [_file('/f/a.txt', 'a.txt', size: 8)],
        },
        files: {'/f/a.txt': Uint8List.fromList(utf8.encode('one\ntwo\n'))},
      );

      await _pumpViewer(tester, sftp: sftp, path: '/f/a.txt', name: 'a.txt');

      expect(find.text('one'), findsOneWidget);
      expect(find.text('two'), findsOneWidget);
      expect(find.text('1'), findsOneWidget);
      expect(find.text('2'), findsOneWidget);
    });

    testWidgets('notices a binary file', (tester) async {
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/f',
        tree: {
          '/f': [_file('/f/b.bin', 'b.bin', size: 4)],
        },
        files: {
          '/f/b.bin': Uint8List.fromList([1, 0, 2, 3]),
        },
      );

      await _pumpViewer(tester, sftp: sftp, path: '/f/b.bin', name: 'b.bin');

      expect(find.text('Binary file'), findsOneWidget);
    });

    testWidgets('refuses a file larger than the preview limit', (tester) async {
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/f',
        tree: {
          '/f': [_file('/f/big.bin', 'big.bin', size: previewMaxBytes + 1)],
        },
      );

      await _pumpViewer(
        tester,
        sftp: sftp,
        path: '/f/big.bin',
        name: 'big.bin',
      );

      expect(find.text('File too large to preview'), findsOneWidget);
    });

    testWidgets(
      'calls sftp.stat first without listing parent directory when stat returns size',
      (tester) async {
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/f',
          tree: {
            '/f': [_file('/f/big.bin', 'big.bin', size: previewMaxBytes + 1)],
          },
        );

        await _pumpViewer(
          tester,
          sftp: sftp,
          path: '/f/big.bin',
          name: 'big.bin',
        );

        expect(find.text('File too large to preview'), findsOneWidget);
        expect(sftp.statCalls, ['/f/big.bin']);
        expect(sftp.listed, isEmpty);
      },
    );

    testWidgets(
      'falls back to sftp.list(parent) when sftp.stat returns null or throws',
      (tester) async {
        final nullStatSftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/f',
          tree: {
            '/f': [_file('/f/big.bin', 'big.bin', size: previewMaxBytes + 1)],
          },
          onStat: (_) async => null,
        );

        await _pumpViewer(
          tester,
          sftp: nullStatSftp,
          path: '/f/big.bin',
          name: 'big.bin',
        );

        expect(find.text('File too large to preview'), findsOneWidget);
        expect(nullStatSftp.statCalls, ['/f/big.bin']);
        expect(nullStatSftp.listed, ['/f']);

        final throwingStatSftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/f',
          tree: {
            '/f': [_file('/f/big2.bin', 'big2.bin', size: previewMaxBytes + 1)],
          },
          onStat: (_) async => throw StateError('stat unsupported'),
        );

        await _pumpViewer(
          tester,
          sftp: throwingStatSftp,
          path: '/f/big2.bin',
          name: 'big2.bin',
        );

        expect(find.text('File too large to preview'), findsOneWidget);
        expect(throwingStatSftp.statCalls, ['/f/big2.bin']);
        expect(throwingStatSftp.listed, ['/f']);
      },
    );

    testWidgets(
      'copy resets its feedback timer on repeated taps and cancels cleanly on dispose',
      (tester) async {
        String? copied;
        tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
          SystemChannels.platform,
          (call) async {
            if (call.method == 'Clipboard.setData') {
              final args = call.arguments as Map<Object?, Object?>;
              copied = args['text'] as String?;
            }
            return null;
          },
        );
        addTearDown(
          () => tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
            SystemChannels.platform,
            null,
          ),
        );

        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/f',
          tree: {
            '/f': [_file('/f/a.txt', 'a.txt', size: 8)],
          },
          files: {'/f/a.txt': Uint8List.fromList(utf8.encode('one\ntwo\n'))},
        );

        await _pumpViewer(tester, sftp: sftp, path: '/f/a.txt', name: 'a.txt');

        await tester.tap(find.byTooltip('Copy contents'));
        await tester.pump();
        expect(copied, 'one\ntwo\n');
        expect(find.byIcon(Icons.check_rounded), findsOneWidget);

        // Repeated tap before 1500ms resets the timer.
        await tester.pump(const Duration(milliseconds: 1000));
        await tester.tap(find.byTooltip('Copy contents'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 1000));
        expect(find.byIcon(Icons.check_rounded), findsOneWidget);

        // After the refreshed 1500ms window, icon reverts to copy.
        await tester.pump(const Duration(milliseconds: 600));
        expect(find.byIcon(Icons.copy_rounded), findsOneWidget);
        expect(find.byIcon(Icons.check_rounded), findsNothing);

        // Disposing while the copy feedback timer is active must not leave a
        // pending timer behind.
        await tester.tap(find.byTooltip('Copy contents'));
        await tester.pump();
        expect(find.byIcon(Icons.check_rounded), findsOneWidget);
        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pump();
      },
    );
  });

  testWidgets('the header shows a Files button that opens the panel', (
    tester,
  ) async {
    var opened = 0;
    final sftp = FakeSftpSession(
      throwOnMissingFile: true,
      home: '/home/u',
      tree: {'/home/u': []},
    );
    final session = _FakeFilesSession(sftp: sftp, cwdValue: '/home/u');
    addTearDown(session.dispose);

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: TerminalHeader(
            session: session,
            palette: AppPalette.catppuccin,
            brightness: Brightness.dark,
            onBack: () {},
            onOpenFiles: () => opened++,
          ),
        ),
      ),
    );

    expect(find.byIcon(Icons.folder_open_rounded), findsOneWidget);
    await tester.tap(find.byTooltip('Files'));
    expect(opened, 1);
  });

  testWidgets('renders cleanly at a narrow 320px width', (tester) async {
    tester.view.physicalSize = const Size(320 * 3, 640 * 3);
    tester.view.devicePixelRatio = 3.0;
    addTearDown(tester.view.reset);

    final sftp = FakeSftpSession(
      throwOnMissingFile: true,
      home: '/home/u',
      tree: {
        '/home/u': [
          _dir('/home/u/project', 'project'),
          _file('/home/u/.env', '.env'),
          _file('/home/u/README.md', 'README.md'),
        ],
      },
    );
    final session = _FakeFilesSession(sftp: sftp, cwdValue: '/home/u');
    addTearDown(session.dispose);

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: TerminalFilesPanel(
            session: session,
            palette: AppPalette.catppuccin,
            brightness: Brightness.dark,
          ),
        ),
      ),
    );
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    expect(find.text('Browse'), findsOneWidget);
    expect(find.text('Changes'), findsOneWidget);
    expect(find.text('Docs'), findsOneWidget);
  });

  group('recovery from a failed open', () {
    testWidgets('a failed open is retryable from Refresh', (tester) async {
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {
          '/home/u': [_file('/home/u/README.md', 'README.md')],
        },
      );
      final session = _FakeFilesSession(
        sftp: sftp,
        cwdValue: '/home/u',
        openSftpFailures: 1,
      );
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session);

      // ONE failed open used to latch the panel fatal for the rest of its life.
      expect(find.textContaining('Not connected to a node.'), findsOneWidget);
      expect(find.text('README.md'), findsNothing);

      await tester.tap(find.byTooltip('Refresh'));
      await tester.pumpAndSettle();

      expect(find.textContaining('Not connected to a node.'), findsNothing);
      expect(find.text('README.md'), findsOneWidget);
    });

    testWidgets('heals by itself when the session reconnects', (tester) async {
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {
          '/home/u': [_file('/home/u/README.md', 'README.md')],
        },
      );
      final session = _FakeFilesSession(
        sftp: sftp,
        cwdValue: '/home/u',
        connected: false,
        openSftpFailures: 1,
      );
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session);
      expect(find.textContaining('Not connected to a node.'), findsOneWidget);

      // The session comes back; the panel must recover with no user action.
      session.setConnected(true);
      await tester.pumpAndSettle();

      expect(find.textContaining('Not connected to a node.'), findsNothing);
      expect(find.text('README.md'), findsOneWidget);
    });

    testWidgets('a connected session without files says so', (tester) async {
      final session = _NoAuxFilesSession(cwdValue: '/home/u');
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session);

      // Connected, but no `SshSessionAux`: the message must not blame a
      // disconnect the user is not in.
      expect(find.textContaining('does not expose files'), findsOneWidget);
      expect(find.textContaining('Not connected to a node.'), findsNothing);
    });

    testWidgets(
      'auto-refreshes when connection completes while initial _init() is still in-flight',
      (tester) async {
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/home/u',
          tree: {
            '/home/u': [_file('/home/u/README.md', 'README.md')],
          },
        );
        final firstOpenGate = Completer<SftpSession>();
        final session = _FakeFilesSession(
          sftp: sftp,
          cwdValue: '/home/u',
          connected: false,
          openSftpGate: firstOpenGate.future,
        );
        addTearDown(session.dispose);

        await _pumpPanel(tester, session: session, settle: false);
        await tester.pump();

        // Session connects while the first openSftp is still pending.
        session.openSftpGate = null;
        session.setConnected(true);
        await tester.pump();

        // Now the stale pre-connect openSftp fails.
        firstOpenGate.completeError(
          const AppFailure('Not connected to a node.'),
        );
        await tester.pumpAndSettle();

        // The queued pending reinit must have retried and loaded README.md.
        expect(find.textContaining('Not connected to a node.'), findsNothing);
        expect(find.text('README.md'), findsOneWidget);
      },
    );

    testWidgets(
      'Changes tab auto-refreshes from pre-connect exec failure once connected',
      (tester) async {
        const cwd = '/home/u/project';
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/home/u',
          tree: {cwd: []},
        );
        final session = _FakeFilesSession(
          sftp: sftp,
          cwdValue: cwd,
          connected: false,
          execThrows: true,
          execResults: {
            statusCmd(cwd): const ExecOutput(
              stdout: '$cwd\u0000## main\u0000 M app.dart\u0000',
              stderr: '',
              exitCode: 0,
            ),
          },
        );
        addTearDown(session.dispose);

        await _pumpPanel(
          tester,
          session: session,
          tab: TerminalFilesTab.changes,
        );
        expect(find.text('Git is unavailable on this node'), findsOneWidget);

        // Connection establishes and exec starts succeeding.
        session.execThrows = false;
        session.setConnected(true);
        await tester.pumpAndSettle();

        expect(find.text('Git is unavailable on this node'), findsNothing);
        expect(find.text('main'), findsOneWidget);
        expect(find.text('app.dart'), findsOneWidget);
      },
    );

    testWidgets(
      'auto-refreshes when linkReconnecting recovers from true to false while connected',
      (tester) async {
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/home/u',
          tree: {
            '/home/u': [_file('/home/u/README.md', 'README.md')],
          },
        );
        final session = _FakeFilesSession(
          sftp: sftp,
          cwdValue: '/home/u',
          linkReconnectingValue: true,
          openSftpFailures: 1,
        );
        addTearDown(session.dispose);

        await _pumpPanel(tester, session: session);
        expect(find.textContaining('Not connected to a node.'), findsOneWidget);
        expect(find.text('README.md'), findsNothing);

        // Transport link recovers while isConnected remained true.
        session.setLinkReconnecting(false);
        await tester.pumpAndSettle();

        expect(find.textContaining('Not connected to a node.'), findsNothing);
        expect(find.text('README.md'), findsOneWidget);
      },
    );
  });

  group('presentation breakpoint', () {
    testWidgets(
      'a wide compact-layout viewport still opens Files as the 720dp right-side drawer',
      (tester) async {
        tester.view.physicalSize = const Size(900, 700);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/home/u',
          tree: {
            '/home/u': [_file('/home/u/README.md', 'README.md')],
          },
        );
        final session = _FakeFilesSession(sftp: sftp, cwdValue: '/home/u');
        addTearDown(session.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: TextButton(
                    onPressed: () => unawaited(
                      showTerminalFilesPanel(
                        context: context,
                        session: session,
                        palette: AppPalette.catppuccin,
                        brightness: Brightness.dark,
                      ),
                    ),
                    child: const Text('Open Files'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Open Files'));
        await tester.pumpAndSettle();

        expect(find.byType(BottomSheet), findsNothing);
        expect(find.byType(TerminalFilesPanel), findsOneWidget);
        expect(tester.getSize(find.byType(TerminalFilesPanel)).width, 520.0);
      },
    );
  });

  group('initialDirectory and standalone viewers', () {
    testWidgets('initialDirectory overrides session cwd in Browse tab', (
      tester,
    ) async {
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/home/dev',
        tree: {
          '/home/dev': [_dir('/home/dev/project', 'project')],
          '/home/dev/project': [_file('/home/dev/project/a.txt', 'a.txt')],
          '/var/log': [_file('/var/log/app.log', 'app.log')],
        },
      );
      final session = _FakeFilesSession(
        sftp: sftp,
        cwdValue: '/home/dev/project',
      );
      addTearDown(session.dispose);

      await _pumpPanel(tester, session: session, initialDirectory: '/var/log');

      expect(find.text('/var/log'), findsOneWidget);
      expect(find.text('app.log'), findsOneWidget);
      expect(find.text('a.txt'), findsNothing);
    });

    testWidgets(
      'tapping a file pushes standalone viewer; Back and Float return to panel; Insert closes both',
      (tester) async {
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/home/dev',
          tree: {
            '/home/dev/docs': [
              _file('/home/dev/docs/guide.txt', 'guide.txt'),
              _file('/home/dev/docs/other.txt', 'other.txt'),
            ],
          },
          files: {
            '/home/dev/docs/guide.txt': Uint8List.fromList(
              utf8.encode('hello from guide'),
            ),
          },
        );
        final session = _FakeFilesSession(
          sftp: sftp,
          cwdValue: '/home/dev/docs',
        );
        addTearDown(session.dispose);

        final floated = <TerminalFloatingItem>[];
        final inserted = <String>[];

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: TextButton(
                    onPressed: () => unawaited(
                      showTerminalFilesPanel(
                        context: context,
                        session: session,
                        palette: AppPalette.catppuccin,
                        brightness: Brightness.dark,
                        onFloatItem: floated.add,
                        onInsertPath: inserted.add,
                      ),
                    ),
                    child: const Text('Open Files'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Open Files'));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalFilesPanel), findsOneWidget);

        // Tap file -> full-screen TerminalFileViewer pushed above panel.
        await tester.tap(find.text('guide.txt'));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('hello from guide'), findsOneWidget);

        // Back pops only the viewer -> panel still open on the same folder.
        await tester.tap(find.byTooltip('Back'));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalFileViewer), findsNothing);
        expect(find.byType(TerminalFilesPanel), findsOneWidget);
        expect(find.text('other.txt'), findsOneWidget);

        // Reopen and tap Float -> floats item and dismisses both viewer and panel.
        await tester.tap(find.text('guide.txt'));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('terminal-file-viewer-minimize')),
        );
        await tester.pumpAndSettle();
        expect(floated, hasLength(1));
        expect(floated.single.isFile, isTrue);
        expect(floated.single.path, '/home/dev/docs/guide.txt');
        expect(find.byType(TerminalFileViewer), findsNothing);
        expect(find.byType(TerminalFilesPanel), findsNothing);

        // Reopen Files panel and tap Insert path -> closes BOTH viewer and panel.
        await tester.tap(find.text('Open Files'));
        await tester.pumpAndSettle();
        await tester.tap(find.text('guide.txt'));
        await tester.pumpAndSettle();
        await tester.tap(find.byTooltip('Insert path'));
        await tester.pumpAndSettle();
        expect(inserted, ['/home/dev/docs/guide.txt']);
        expect(find.byType(TerminalFileViewer), findsNothing);
        expect(find.byType(TerminalFilesPanel), findsNothing);
      },
    );

    testWidgets(
      'Changes tab floats tracked diff as TerminalFloatingItemKind.diff and returns to panel',
      (tester) async {
        const cwd = '/home/dev/repo';
        const change = GitChange(x: 'M', y: ' ', path: 'src/app.dart');
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/home/dev',
          tree: {cwd: []},
        );
        final session = _FakeFilesSession(
          sftp: sftp,
          cwdValue: cwd,
          execResults: {
            statusCmd(cwd): const ExecOutput(
              stdout: '$cwd\u0000## main\u0000M  src/app.dart\u0000',
              stderr: '',
              exitCode: 0,
            ),
            diffCmd(cwd, change, staged: true): const ExecOutput(
              stdout: '@@ -1 +1 @@\n-old\n+new\n',
              stderr: '',
              exitCode: 0,
            ),
          },
        );
        addTearDown(session.dispose);

        final floated = <TerminalFloatingItem>[];
        await _pumpPanel(
          tester,
          session: session,
          tab: TerminalFilesTab.changes,
          onFloatItem: floated.add,
        );

        await tester.tap(find.text('app.dart'));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalDiffView), findsOneWidget);
        expect(find.textContaining('Staged · ~/repo/src'), findsOneWidget);

        await tester.tap(
          find.byKey(const ValueKey('terminal-diff-viewer-minimize')),
        );
        await tester.pumpAndSettle();

        expect(find.byType(TerminalDiffView), findsNothing);
        expect(find.byType(TerminalFilesPanel), findsOneWidget);
        expect(floated, hasLength(1));
        expect(floated.single.isDiff, isTrue);
        expect(floated.single.diffStaged, isTrue);
        expect(floated.single.diffRepo, cwd);
        expect(
          floated.single.id,
          TerminalFloatingItem.idForDiff(
            '/home/dev/repo/src/app.dart',
            staged: true,
          ),
        );
        expect(floated.single.cachedText, contains('+new'));
      },
    );

    testWidgets(
      'TerminalFileViewerPage renders cached floated content before SFTP opens and silently refreshes',
      (tester) async {
        final gate = Completer<SftpSession>();
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/home/dev',
          tree: {
            '/home/dev/docs': [_file('/home/dev/docs/guide.txt', 'guide.txt')],
          },
          files: {
            '/home/dev/docs/guide.txt': Uint8List.fromList(
              utf8.encode('fresh-after-sftp'),
            ),
          },
        );
        final session = _FakeFilesSession(
          sftp: sftp,
          cwdValue: '/home/dev',
          openSftpGate: gate.future,
        );
        addTearDown(session.dispose);

        final cachedItem = TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/home/dev/docs/guide.txt'),
          nodeId: session.host.id,
          path: '/home/dev/docs/guide.txt',
          title: 'guide.txt',
          subtitle: '~/docs',
          cachedText: 'cached-before-sftp',
          floatedAt: DateTime(2026),
        );

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalFileViewerPage(
              session: session,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              path: cachedItem.path,
              initialFloatingItem: cachedItem,
            ),
          ),
        );
        await tester.pump();

        // Cached content renders immediately before SFTP opens.
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('cached-before-sftp'), findsOneWidget);

        gate.complete(sftp);
        await tester.pumpAndSettle();

        expect(find.textContaining('fresh-after-sftp'), findsOneWidget);
      },
    );

    testWidgets(
      'TerminalFileViewerPage fatal open error shows Back header and heals on reconnect',
      (tester) async {
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/home/dev',
          tree: {
            '/home/dev/docs': [_file('/home/dev/docs/a.txt', 'a.txt')],
          },
          files: {
            '/home/dev/docs/a.txt': Uint8List.fromList(utf8.encode('ok')),
          },
        );
        final session = _FakeFilesSession(
          sftp: sftp,
          cwdValue: '/home/dev',
          connected: false,
          openSftpFailures: 1,
        );
        addTearDown(session.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalFileViewerPage(
              session: session,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              path: '/home/dev/docs/a.txt',
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(find.textContaining('Not connected to a node.'), findsOneWidget);
        expect(find.byTooltip('Back'), findsOneWidget);

        // Reconnect heals automatically and loads the file.
        session.setConnected(true);
        await tester.pumpAndSettle();
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('ok'), findsOneWidget);
      },
    );

    testWidgets(
      'TerminalFileViewerPage recovers on linkReconnecting recovery and in-flight reconnect',
      (tester) async {
        final sftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/home/dev',
          tree: {
            '/home/dev/docs': [_file('/home/dev/docs/a.txt', 'a.txt')],
          },
          files: {
            '/home/dev/docs/a.txt': Uint8List.fromList(
              utf8.encode('recovered-file'),
            ),
          },
        );
        final firstOpenGate = Completer<SftpSession>();
        final session = _FakeFilesSession(
          sftp: sftp,
          cwdValue: '/home/dev',
          linkReconnectingValue: true,
          openSftpGate: firstOpenGate.future,
        );
        addTearDown(session.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalFileViewerPage(
              session: session,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              path: '/home/dev/docs/a.txt',
            ),
          ),
        );
        await tester.pump();

        // Transport link recovers while the initial _init() openSftp is still
        // in-flight.
        session.openSftpGate = null;
        session.setLinkReconnecting(false);
        await tester.pump();

        // Now the stale openSftp fails; _pendingReinit must retry and load.
        firstOpenGate.completeError(
          const AppFailure('Not connected to a node.'),
        );
        await tester.pumpAndSettle();

        expect(find.textContaining('Not connected to a node.'), findsNothing);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('recovered-file'), findsOneWidget);
      },
    );
  });
}

class _FakeFilesSession extends TerminalSessionController {
  _FakeFilesSession({
    required this.sftp,
    this.cwdValue,
    this.muxerValue = '',
    this.execResults = const {},
    this.execThrows = false,
    this.pendingExec = const {},
    this.connected = true,
    this.linkReconnectingValue = false,
    this.openSftpFailures = 0,
    this.openSftpGate,
  }) : super(
         host: buildHost('files'),
         repository: FakeTerminalRepository.noNetwork(),
       );

  final SftpSession sftp;
  Future<SftpSession>? openSftpGate;
  final String? cwdValue;
  final String muxerValue;
  final Map<String, ExecOutput> execResults;
  bool execThrows;

  /// Commands whose reply the test releases itself (a slow `git diff`).
  final Map<String, Future<ExecOutput>> pendingExec;
  final List<String> sent = <String>[];
  final List<String> execCalls = <String>[];
  int sftpOpens = 0;

  /// Whether the session reports itself connected; flip with [setConnected].
  bool connected;

  /// Whether the session reports transport link reconnecting.
  bool linkReconnectingValue;

  /// How many `openSftp()` calls throw before one succeeds (a transient flap).
  int openSftpFailures;

  void setConnected(bool value) {
    if (connected == value) {
      return;
    }
    connected = value;
    notifyListeners();
  }

  void setLinkReconnecting(bool value) {
    if (linkReconnectingValue == value) {
      return;
    }
    linkReconnectingValue = value;
    notifyListeners();
  }

  @override
  bool get isConnected => connected;

  @override
  bool get linkReconnecting => linkReconnectingValue;

  @override
  String get muxer => muxerValue;

  @override
  String? get cwd => cwdValue;

  @override
  Future<SftpSession> openSftp() async {
    sftpOpens += 1;
    if (openSftpFailures > 0) {
      openSftpFailures -= 1;
      throw const AppFailure('Not connected to a node.');
    }
    final gate = openSftpGate;
    if (gate != null) {
      return gate;
    }
    return sftp;
  }

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async {
    execCalls.add(command);
    if (execThrows) {
      throw StateError('exec unavailable');
    }
    final pending = pendingExec[command];
    if (pending != null) {
      return pending;
    }
    return execResults[command] ??
        const ExecOutput(stdout: '', stderr: '', exitCode: 1);
  }

  @override
  void sendText(String text) {
    sent.add(text);
  }
}

/// A session that is connected but carries no `SshSessionAux` (an older node, or
/// a control channel that never opened). The real `openSftp()` runs and must
/// report the missing capability rather than a disconnect.
class _NoAuxFilesSession extends TerminalSessionController {
  _NoAuxFilesSession({this.cwdValue})
    : super(
        host: buildHost('files'),
        repository: FakeTerminalRepository.noNetwork(),
      );

  final String? cwdValue;

  @override
  bool get isConnected => true;

  @override
  String? get cwd => cwdValue;
}
