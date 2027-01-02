import 'dart:async';
import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/tunn_ssh_exception.dart';
import 'package:tunn_app/core/presentation/markdown/tunn_markdown.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_folder_browser_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_viewer_page.dart';

import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

const _kPopDuration = Duration(milliseconds: 550);
const _kNotConnected = 'Not connected to a node.';

typedef _PanelEnv = ({FakeSftpSession sftp, _FakeFilesSession session});

_PanelEnv _panelSession({
  String home = '/home/u',
  String? cwd = '/home/u',
  String platform = '',
  Map<String, List<SftpEntry>>? tree,
  Map<String, String> textFiles = const {},
  String muxer = '',
  Map<String, NodeGitStatus> gitStatuses = const {},
  Map<(String, String, bool), NodeGitDiff> gitDiffs = const {},
  Map<String, NodeGitDocs> gitDocs = const {},
  bool gitThrows = false,
  Map<(String, String, bool), Future<NodeGitDiff?>> pendingDiffs = const {},
  bool connected = true,
  bool linkReconnecting = false,
  int openSftpFailures = 0,
  Future<SftpSession>? openSftpGate,
  bool autoDispose = true,
}) {
  final sftp = FakeSftpSession(
    throwOnMissingFile: true,
    home: home,
    tree: tree ?? {cwd ?? home: const []},
    files: {
      for (final e in textFiles.entries)
        e.key: Uint8List.fromList(utf8.encode(e.value)),
    },
  );
  final session = _FakeFilesSession(
    sftp: sftp,
    cwdValue: cwd,
    platform: platform,
    muxerValue: muxer,
    gitStatuses: gitStatuses,
    gitDiffs: gitDiffs,
    gitDocs: gitDocs,
    gitThrows: gitThrows,
    pendingDiffs: pendingDiffs,
    connected: connected,
    linkReconnectingValue: linkReconnecting,
    openSftpFailures: openSftpFailures,
    openSftpGate: openSftpGate,
  );
  if (autoDispose) addTearDown(session.dispose);
  return (sftp: sftp, session: session);
}

Future<void> _pumpPanel(
  WidgetTester tester,
  TerminalSessionController session, {
  TerminalFilesTab tab = TerminalFilesTab.browse,
  String? initialDirectory,
  bool settle = true,
  ValueChanged<String>? onOpenNewTabInDirectory,
  ValueChanged<String>? onInsertPath,
  ValueChanged<TerminalFloatingItem>? onFloatItem,
}) async {
  await pumpTerminalApp(
    tester,
    TerminalFilesPanel(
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
    boxSize: const Size(400, 700),
  );
  if (settle) await pumpTransition(tester);
}

Future<void> _tapTransition(WidgetTester tester, Finder finder) async {
  await tester.tap(finder);
  await pumpTransition(tester);
}

Future<void> _pumpViewerPage(
  WidgetTester tester,
  TerminalSessionController session,
  String path, {
  TerminalFloatingItem? initialFloatingItem,
  bool settle = true,
}) async {
  await pumpTerminalApp(
    tester,
    TerminalFileViewerPage(
      session: session,
      palette: AppPalette.catppuccin,
      brightness: Brightness.dark,
      path: path,
      initialFloatingItem: initialFloatingItem,
    ),
    scaffold: false,
  );
  await (settle ? pumpTransition(tester) : tester.pump());
}

void main() {
  group('Browse tab', () {
    testWidgets('starts at the terminal cwd and navigates in and back up', (
      tester,
    ) async {
      final env = _panelSession(
        cwd: '/home/u/project',
        tree: {
          '/home/u': [
            sftpDir('/home/u/project', 'project'),
            sftpFile('/home/u/notes.txt', 'notes.txt'),
          ],
          '/home/u/project': [
            sftpDir('/home/u/project/src', 'src'),
            sftpFile('/home/u/project/README.md', 'README.md'),
          ],
          '/home/u/project/src': [
            sftpFile('/home/u/project/src/main.dart', 'main.dart'),
          ],
        },
      );
      await _pumpPanel(tester, env.session);

      expect(find.text('/home/u/project'), findsOneWidget);
      expect(find.text('src'), findsOneWidget);
      expect(find.text('README.md'), findsOneWidget);

      await _tapTransition(tester, find.text('src'));
      expect(find.text('main.dart'), findsOneWidget);

      await _tapTransition(tester, find.text('..'));
      expect(find.text('README.md'), findsOneWidget);
    });

    testWidgets('toggles hidden dotfiles', (tester) async {
      final env = _panelSession(
        tree: {
          '/home/u': [
            sftpFile('/home/u/.env', '.env'),
            sftpFile('/home/u/README.md', 'README.md'),
          ],
        },
      );
      await _pumpPanel(tester, env.session);
      expect(find.text('.env'), findsNothing);
      await _tapTransition(tester, find.byTooltip('Show hidden files'));
      expect(find.text('.env'), findsOneWidget);
    });

    testWidgets('inserts a shell-quoted path into the terminal', (
      tester,
    ) async {
      final env = _panelSession(
        tree: {
          '/home/u': [sftpDir('/home/u/my project', 'my project')],
        },
      );
      await _pumpPanel(tester, env.session);
      await tester.tap(find.byTooltip('Insert path'));
      await tester.pump();
      expect(env.session.sent, ["'/home/u/my project' "]);
    });

    testWidgets('routes Insert path through onInsertPath when provided', (
      tester,
    ) async {
      final inserted = <String>[];
      final env = _panelSession(
        tree: {
          '/home/u': [sftpDir('/home/u/my project', 'my project')],
        },
      );
      await _pumpPanel(tester, env.session, onInsertPath: inserted.add);
      await tester.tap(find.byTooltip('Insert path'));
      await tester.pump();
      expect(inserted, ["'/home/u/my project'"]);
      expect(env.session.sent, isEmpty);
    });

    testWidgets(
      'Windows node normalizes backslash session.cwd, clamps .. at /C:/, and inserts PowerShell-safe paths',
      (tester) async {
        final env = _panelSession(
          platform: 'windows/amd64',
          home: '/C:/Users/Alice',
          cwd: r'C:\Users\Alice',
          tree: {
            '/C:/': [sftpDir('/C:/Users', 'Users')],
            '/C:/Users': [sftpDir('/C:/Users/Alice', 'Alice')],
            '/C:/Users/Alice': [
              sftpDir('/C:/Users/Alice/my project', 'my project'),
              sftpFile('/C:/Users/Alice/README.md', 'README.md'),
            ],
          },
          textFiles: {'/C:/Users/Alice/README.md': '# Windows'},
        );
        await _pumpPanel(tester, env.session);

        // Native backslash session.cwd normalized to canonical SFTP /C:/Users/Alice.
        expect(find.text('/C:/Users/Alice'), findsOneWidget);
        expect(find.text('my project'), findsOneWidget);

        // Insert path in Browse emits PowerShell-safe full Windows path.
        await tester.tap(find.byTooltip('Insert path').first);
        await tester.pump();
        expect(env.session.sent, ["'C:/Users/Alice/my project' "]);

        // Navigate up to /C:/Users then /C:/, where .. is disabled and cannot escape to /.
        await _tapTransition(tester, find.text('..'));
        expect(find.text('/C:/Users'), findsOneWidget);
        await _tapTransition(tester, find.text('..'));
        expect(find.text('/C:/'), findsOneWidget);
        final parentInkWell = tester.widget<InkWell>(
          find.ancestor(of: find.text('..'), matching: find.byType(InkWell)),
        );
        expect(parentInkWell.onTap, isNull);
      },
    );

    testWidgets(
      'TerminalFileViewerPage Insert path emits PowerShell-safe Windows path on Windows hosts',
      (tester) async {
        final env = _panelSession(
          platform: 'windows/amd64',
          home: '/C:/Users/Alice',
          cwd: '/C:/Users/Alice',
          tree: {
            '/C:/Users/Alice': [
              sftpFile("/C:/Users/Alice/it's a note.txt", "it's a note.txt"),
            ],
          },
          textFiles: {"/C:/Users/Alice/it's a note.txt": 'hello windows'},
        );
        await _pumpViewerPage(
          tester,
          env.session,
          "/C:/Users/Alice/it's a note.txt",
        );
        await tester.tap(find.byTooltip('Insert path'));
        await tester.pump();
        expect(env.session.sent, ["'C:/Users/Alice/it''s a note.txt' "]);
      },
    );

    testWidgets(
      'TerminalFolderBrowserView hides .. at Windows drive root /C:/',
      (tester) async {
        final env = _panelSession(
          platform: 'windows/amd64',
          home: '/C:/Users/Alice',
          cwd: '/C:/Users',
          tree: {
            '/C:/': [sftpDir('/C:/Users', 'Users')],
            '/C:/Users': [sftpDir('/C:/Users/Alice', 'Alice')],
          },
        );
        await pumpTerminalApp(
          tester,
          TerminalFolderBrowserView(
            session: env.session,
            palette: AppPalette.catppuccin,
            brightness: Brightness.dark,
            initialPath: r'C:\Users',
            knownHome: '/C:/Users/Alice',
            onBack: () {},
            onSelect: (_) {},
          ),
          boxSize: const Size(400, 700),
        );
        await pumpTransition(tester);

        expect(find.byKey(terminalFolderBrowserParentKey), findsOneWidget);
        await _tapTransition(
          tester,
          find.byKey(terminalFolderBrowserParentKey),
        );
        expect(find.text('/C:/'), findsOneWidget);
        expect(find.byKey(terminalFolderBrowserParentKey), findsNothing);
      },
    );

    testWidgets(
      'shows + Tab in Browse path bar for cwd-capable muxers and passes current folder',
      (tester) async {
        final tree = {
          '/home/u': [sftpDir('/home/u/zealt', 'zealt')],
          '/home/u/zealt': [sftpFile('/home/u/zealt/README.md', 'README.md')],
        };

        String? openedDir;
        await _pumpPanel(
          tester,
          _panelSession(tree: tree, muxer: 'rex').session,
          onOpenNewTabInDirectory: (dir) => openedDir = dir,
        );
        await _tapTransition(tester, find.text('zealt'));
        expect(find.byKey(terminalFilesOpenTabKey), findsOneWidget);
        await _tapTransition(tester, find.byKey(terminalFilesOpenTabKey));
        expect(openedDir, '/home/u/zealt');

        for (final muxer in const ['herdr', 'tuios', 'screen']) {
          String? muxerDir;
          await _pumpPanel(
            tester,
            _panelSession(tree: tree, muxer: muxer).session,
            onOpenNewTabInDirectory: (dir) => muxerDir = dir,
          );
          expect(find.byKey(terminalFilesOpenTabKey), findsOneWidget);
          await _tapTransition(tester, find.byKey(terminalFilesOpenTabKey));
          expect(muxerDir, '/home/u');
        }

        await _pumpPanel(
          tester,
          _panelSession(tree: tree).session,
          onOpenNewTabInDirectory: (_) {},
        );
        expect(find.byKey(terminalFilesOpenTabKey), findsNothing);
      },
    );

    testWidgets('the hidden-files toggle lines up with the row actions', (
      tester,
    ) async {
      await _pumpPanel(
        tester,
        _panelSession(
          tree: {
            '/home/u': [sftpDir('/home/u/project', 'project')],
          },
        ).session,
      );
      final eye = tester.getCenter(find.byIcon(Icons.visibility_off_rounded));
      final insert = tester.getCenter(find.byIcon(Icons.input_rounded).first);
      expect((eye.dx - insert.dx).abs(), lessThan(0.5));
    });

    testWidgets(
      'keeps the shared sftp open across panel opens and closes, and closes it on dispose',
      (tester) async {
        final env = _panelSession(
          tree: {
            '/home/u': [sftpFile('/home/u/README.md', 'README.md')],
          },
          autoDispose: false,
        );
        await _pumpPanel(tester, env.session);
        expect(env.session.sftpOpens, 1);

        await tester.pumpWidget(const SizedBox());
        await pumpTransition(tester);
        expect(env.sftp.closeCount, 0);

        await _pumpPanel(tester, env.session);
        expect(env.session.sftpOpens, 1);
        expect(env.sftp.closeCount, 0);

        await tester.pumpWidget(const SizedBox());
        await pumpTransition(tester);
        env.session.dispose();
        await tester.pump();
        expect(env.sftp.closeCount, 1);
      },
    );
  });

  group('warm cache', () {
    testWidgets('navigating into a cached folder never flashes a spinner', (
      tester,
    ) async {
      const cwd = '/home/u';
      final env = _panelSession(
        tree: {
          cwd: [sftpDir('$cwd/src', 'src')],
          '$cwd/src': [sftpFile('$cwd/src/main.dart', 'main.dart')],
        },
      );
      await _pumpPanel(tester, env.session);
      await env.session.filesCache.loadEntries('$cwd/src');
      final listed = env.sftp.listed.length;

      await tester.tap(find.text('src'));
      await tester.pump();
      expect(find.byType(CircularProgressIndicator), findsNothing);
      expect(find.text('main.dart'), findsOneWidget);
      await pumpTransition(tester);
      expect(find.text('main.dart'), findsOneWidget);
      expect(env.sftp.listed.length, listed);
    });

    testWidgets('renders Browse immediately from a prefetched cache', (
      tester,
    ) async {
      final env = _panelSession(
        tree: {
          '/home/u': [sftpFile('/home/u/README.md', 'README.md')],
        },
      );
      await env.session.filesCache.prefetch('/home/u');
      final listed = env.sftp.listed.length,
          executed = env.session.gitStatusCalls.length;

      await _pumpPanel(tester, env.session);
      expect(find.text('README.md'), findsOneWidget);
      expect(env.sftp.listed.length, listed);
      expect(env.session.gitStatusCalls.length, executed);
    });

    testWidgets('renders Changes immediately from a prefetched cache', (
      tester,
    ) async {
      const cwd = '/repo';
      final env = _panelSession(
        cwd: cwd,
        gitStatuses: {
          cwd: const NodeGitStatus(
            isRepo: true,
            gitAvailable: true,
            repo: '/repo',
            branch: GitBranch(name: 'main'),
            changes: [GitChange(x: ' ', y: 'M', path: 'a.txt')],
          ),
        },
      );
      await env.session.filesCache.prefetch(cwd);
      final executed = env.session.gitStatusCalls.length;

      await _pumpPanel(tester, env.session, tab: TerminalFilesTab.changes);
      expect(find.text('main'), findsOneWidget);
      expect(find.text('a.txt'), findsOneWidget);
      expect(env.session.gitStatusCalls.length, executed);
    });

    testWidgets('renders Docs immediately from a prefetched cache', (
      tester,
    ) async {
      const cwd = '/home/u';
      final env = _panelSession(
        tree: {
          cwd: [
            sftpFile('$cwd/README.md', 'README.md'),
            sftpDir('$cwd/docs', 'docs'),
          ],
          '$cwd/docs': [sftpFile('$cwd/docs/guide.md', 'guide.md')],
        },
        gitDocs: {
          cwd: const NodeGitDocs(
            docs: [
              NodeGitDoc(
                path: '/home/u/README.md',
                name: 'README.md',
                dir: '/home/u',
              ),
              NodeGitDoc(
                path: '/home/u/docs/guide.md',
                name: 'guide.md',
                dir: '/home/u/docs',
              ),
            ],
          ),
        },
      );
      await env.session.filesCache.prefetch(cwd);
      final docsCalls = env.session.gitDocsCalls.length;

      await _pumpPanel(tester, env.session, tab: TerminalFilesTab.docs);
      expect(find.text('README.md'), findsOneWidget);
      expect(find.text('guide.md'), findsOneWidget);
      expect(env.session.gitDocsCalls.length, docsCalls);
    });
  });

  group('Changes tab', () {
    testWidgets('renders the branch, ahead/behind and the three groups', (
      tester,
    ) async {
      const cwd = '/home/u/project';
      await _pumpPanel(
        tester,
        _panelSession(
          cwd: cwd,
          gitStatuses: {
            cwd: const NodeGitStatus(
              isRepo: true,
              gitAvailable: true,
              repo: '/home/u/project',
              branch: GitBranch(
                name: 'main',
                upstream: 'origin/main',
                ahead: 2,
                behind: 1,
              ),
              changes: [
                GitChange(x: ' ', y: 'M', path: 'mod.txt'),
                GitChange(x: 'A', y: ' ', path: 'add.txt'),
                GitChange(x: '?', y: '?', path: 'new.txt'),
              ],
            ),
          },
        ).session,
        tab: TerminalFilesTab.changes,
      );
      for (final label in const [
        'main',
        '↑2',
        '↓1',
        'STAGED',
        'CHANGES',
        'UNTRACKED',
        'mod.txt',
        'add.txt',
        'new.txt',
      ]) {
        expect(find.text(label), findsOneWidget);
      }
    });

    _FakeFilesSession slowDiffSession(
      GitChange change,
      Completer<NodeGitDiff?> diff,
    ) => _panelSession(
      home: '/repo',
      cwd: '/repo',
      gitStatuses: {
        '/repo': const NodeGitStatus(
          isRepo: true,
          gitAvailable: true,
          repo: '/repo',
          branch: GitBranch(name: 'main'),
          changes: [GitChange(x: ' ', y: 'M', path: 'src/a.txt')],
        ),
      },
      pendingDiffs: {('/repo', change.path, false): diff.future},
    ).session;

    testWidgets('opens the diff view at once with a loader while git runs', (
      tester,
    ) async {
      const change = GitChange(x: ' ', y: 'M', path: 'src/a.txt');
      final diff = Completer<NodeGitDiff?>();
      await _pumpPanel(
        tester,
        slowDiffSession(change, diff),
        tab: TerminalFilesTab.changes,
      );

      await tester.tap(find.text('a.txt'));
      await tester.pump();
      await tester.pump();

      expect(find.byType(TerminalDiffView), findsOneWidget);
      expect(
        find.byKey(const ValueKey('terminal-diff-loading')),
        findsOneWidget,
      );
      expect(find.byTooltip('Back'), findsOneWidget);
      expect(find.text('a.txt'), findsAtLeastNWidgets(1));

      diff.complete(const NodeGitDiff(diff: '@@ -1 +1 @@\n-old\n+new\n'));
      await pumpTransition(tester);

      expect(find.byKey(const ValueKey('terminal-diff-loading')), findsNothing);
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
      final diff = Completer<NodeGitDiff?>();
      await _pumpPanel(
        tester,
        slowDiffSession(change, diff),
        tab: TerminalFilesTab.changes,
      );

      await tester.tap(find.text('a.txt'));
      await tester.pump();
      await tester.pump();
      expect(find.byType(TerminalDiffView), findsOneWidget);

      await _tapTransition(tester, find.byTooltip('Back'));
      expect(find.byType(TerminalDiffView), findsNothing);

      diff.complete(const NodeGitDiff(diff: '+late\n'));
      await pumpTransition(tester);
      expect(find.byType(TerminalDiffView), findsNothing);
      expect(find.text('+late'), findsNothing);
      expect(find.text('a.txt'), findsOneWidget);
    });

    testWidgets('shows a calm state when the folder is not a repository', (
      tester,
    ) async {
      await _pumpPanel(
        tester,
        _panelSession(
          home: '/tmp',
          cwd: '/tmp',
          gitStatuses: {
            '/tmp': const NodeGitStatus(isRepo: false, gitAvailable: true),
          },
        ).session,
        tab: TerminalFilesTab.changes,
      );
      expect(find.text('Not a git repository'), findsOneWidget);
    });

    testWidgets('shows git unavailable when git status fails', (tester) async {
      await _pumpPanel(
        tester,
        _panelSession(home: '/repo', cwd: '/repo', gitThrows: true).session,
        tab: TerminalFilesTab.changes,
      );
      expect(find.text('Git is unavailable on this node'), findsOneWidget);
    });

    testWidgets('reports a clean working tree', (tester) async {
      await _pumpPanel(
        tester,
        _panelSession(
          home: '/repo',
          cwd: '/repo',
          gitStatuses: {
            '/repo': const NodeGitStatus(
              isRepo: true,
              gitAvailable: true,
              repo: '/repo',
              branch: GitBranch(name: 'main'),
            ),
          },
        ).session,
        tab: TerminalFilesTab.changes,
      );
      expect(find.text('Working tree clean'), findsOneWidget);
    });
  });

  group('Docs tab', () {
    testWidgets('lists documents and opens the Markdown preview + source', (
      tester,
    ) async {
      await _pumpPanel(
        tester,
        _panelSession(
          tree: {
            '/home/u': [
              sftpFile('/home/u/README.md', 'README.md'),
              sftpFile('/home/u/notes.txt', 'notes.txt'),
              sftpDir('/home/u/docs', 'docs'),
            ],
            '/home/u/docs': [sftpFile('/home/u/docs/guide.md', 'guide.md')],
          },
          gitDocs: {
            '/home/u': const NodeGitDocs(
              docs: [
                NodeGitDoc(
                  path: '/home/u/docs/guide.md',
                  name: 'guide.md',
                  dir: '/home/u/docs',
                ),
                NodeGitDoc(
                  path: '/home/u/README.md',
                  name: 'README.md',
                  dir: '/home/u',
                ),
              ],
            ),
          },
          textFiles: {
            '/home/u/README.md':
                '# Title\n\nHello **world**\n\n'
                '| hop | transport |\n| --- | --- |\n| relay | ssh -W |\n\n'
                r'Area $\pi r^2$.'
                '\n',
          },
        ).session,
        tab: TerminalFilesTab.docs,
      );

      expect(find.text('README.md'), findsOneWidget);
      expect(find.text('guide.md'), findsOneWidget);
      expect(find.text('notes.txt'), findsNothing);

      await _tapTransition(tester, find.text('README.md'));
      expect(find.byType(TunnMarkdown), findsOneWidget);
      expect(find.text('Title'), findsOneWidget);
      expect(find.text('transport'), findsOneWidget);
      expect(find.text('ssh -W'), findsOneWidget);
      expect(find.textContaining('|'), findsNothing);
      expect(find.textContaining(r'$'), findsNothing);
      expect(tester.takeException(), isNull);

      await _tapTransition(tester, find.byTooltip('Source'));
      expect(find.byType(TunnMarkdown), findsNothing);
      expect(find.textContaining('# Title'), findsOneWidget);
    });

    testWidgets('says so when the scan stopped early', (tester) async {
      const cwd = '/home/u/project';
      await _pumpPanel(
        tester,
        _panelSession(
          cwd: cwd,
          gitDocs: {
            cwd: NodeGitDocs(
              docs: List.generate(
                500,
                (i) => NodeGitDoc(
                  path: '/home/u/project/doc$i.md',
                  name: 'doc$i.md',
                  dir: '/home/u/project',
                ),
              ),
              partial: true,
            ),
          },
        ).session,
        tab: TerminalFilesTab.docs,
      );
      expect(find.text('doc0.md'), findsOneWidget);
      expect(find.textContaining('Stopped early'), findsOneWidget);
    });
  });

  group('TerminalFileViewer', () {
    Future<FakeSftpSession> openViewer(
      WidgetTester tester,
      String name, {
      int? size = 8,
      Uint8List? bytes,
      String? text,
      Map<String, List<SftpEntry>>? tree,
      Future<SftpEntry?> Function(String)? onStat,
      Future<Uint8List> Function(
        String path, {
        int? maxBytes,
        void Function(int bytesRead, int? total)? onProgress,
      })?
      onRead,
    }) async {
      final path = '/f/$name';
      final sftp = FakeSftpSession(
        throwOnMissingFile: true,
        home: '/f',
        tree:
            tree ??
            {
              '/f': [sftpFile(path, name, size: size)],
            },
        files: {
          path: ?bytes,
          if (text != null) path: Uint8List.fromList(utf8.encode(text)),
        },
        onStat: onStat,
        onRead: onRead,
      );
      await pumpTerminalApp(
        tester,
        TerminalFileViewer(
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
      );
      await pumpTransition(tester);
      return sftp;
    }

    testWidgets('renders text with line numbers', (tester) async {
      await openViewer(tester, 'a.txt', text: 'one\ntwo\n');
      for (final t in const ['one', 'two', '1', '2']) {
        expect(find.text(t), findsOneWidget);
      }
    });

    testWidgets('notices a binary file', (tester) async {
      await openViewer(
        tester,
        'b.bin',
        size: 4,
        bytes: Uint8List.fromList([1, 0, 2, 3]),
      );
      expect(find.text('Binary file'), findsOneWidget);
    });

    testWidgets('refuses a file larger than the preview limit', (tester) async {
      await openViewer(tester, 'big.bin', size: previewMaxBytes + 1);
      expect(find.text('File too large to preview'), findsOneWidget);
    });

    testWidgets(
      'calls sftp.stat first without listing parent directory when stat returns size',
      (tester) async {
        final sftp = await openViewer(
          tester,
          'big.bin',
          size: previewMaxBytes + 1,
        );
        expect(find.text('File too large to preview'), findsOneWidget);
        expect(sftp.statCalls, ['/f/big.bin']);
        expect(sftp.listed, isEmpty);
      },
    );

    testWidgets(
      'falls back to sftp.list(parent) when sftp.stat returns null or throws',
      (tester) async {
        final nullStat = await openViewer(
          tester,
          'big.bin',
          size: previewMaxBytes + 1,
          onStat: (_) async => null,
        );
        expect(find.text('File too large to preview'), findsOneWidget);
        expect(nullStat.statCalls, ['/f/big.bin']);
        expect(nullStat.listed, ['/f']);

        final throwingStat = await openViewer(
          tester,
          'big2.bin',
          size: previewMaxBytes + 1,
          onStat: (_) async => throw StateError('stat unsupported'),
        );
        expect(find.text('File too large to preview'), findsOneWidget);
        expect(throwingStat.statCalls, ['/f/big2.bin']);
        expect(throwingStat.listed, ['/f']);
      },
    );

    testWidgets(
      'passes maxBytes: previewMaxBytes to sftp.read and shows large notice on SftpFileTooLargeException when stat returns null',
      (tester) async {
        final sftp = await openViewer(
          tester,
          'mystery.log',
          size: null,
          tree: const {},
          onStat: (_) async => null,
          onRead: (path, {maxBytes, onProgress}) async {
            throw SftpFileTooLargeException(
              bytesRead: previewMaxBytes + 1,
              maxBytes: maxBytes ?? 0,
            );
          },
        );
        expect(sftp.readCalls, [
          (path: '/f/mystery.log', maxBytes: previewMaxBytes),
        ]);
        expect(find.text('File too large to preview'), findsOneWidget);
        expect(find.text('17 MB'), findsOneWidget);
      },
    );

    testWidgets(
      'passes maxBytes: previewMaxBytes and transitions to large notice when file grows after stat',
      (tester) async {
        const grownSize = previewMaxBytes + 4096;
        final sftp = await openViewer(
          tester,
          'growing.log',
          size: 128,
          onRead: (path, {maxBytes, onProgress}) async {
            throw SftpFileTooLargeException(
              bytesRead: grownSize,
              maxBytes: maxBytes ?? 0,
            );
          },
        );
        expect(sftp.readCalls, [
          (path: '/f/growing.log', maxBytes: previewMaxBytes),
        ]);
        expect(find.text('File too large to preview'), findsOneWidget);
        expect(find.text('17 MB'), findsOneWidget);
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
              copied =
                  (call.arguments as Map<Object?, Object?>)['text'] as String?;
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

        await openViewer(tester, 'a.txt', text: 'one\ntwo\n');

        await tester.tap(find.byTooltip('Copy contents'));
        await tester.pump();
        expect(copied, 'one\ntwo\n');
        expect(find.byIcon(Icons.check_rounded), findsOneWidget);

        await tester.pump(const Duration(milliseconds: 1000));
        await tester.tap(find.byTooltip('Copy contents'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 1000));
        expect(find.byIcon(Icons.check_rounded), findsOneWidget);

        await tester.pump(const Duration(milliseconds: 600));
        expect(find.byIcon(Icons.copy_rounded), findsOneWidget);
        expect(find.byIcon(Icons.check_rounded), findsNothing);

        await tester.tap(find.byTooltip('Copy contents'));
        await tester.pump();
        expect(find.byIcon(Icons.check_rounded), findsOneWidget);
        await pumpTerminalApp(tester, const SizedBox.shrink(), scaffold: false);
      },
    );

    testWidgets(
      'file.path swap while sftp is null clears stale body/error, seeds new cachedText, and resets scroll',
      (tester) async {
        String longText(String prefix) =>
            List.generate(80, (i) => '${prefix}_line_${i + 1}').join('\n');

        ScrollController codeListController() => tester
            .widget<ListView>(
              find.descendant(
                of: find.byType(TerminalFileViewer),
                matching: find.byType(ListView),
              ),
            )
            .controller!;

        final failingSftp = FakeSftpSession(
          throwOnMissingFile: true,
          home: '/f',
          tree: const {'/f': []},
        );

        final props =
            ValueNotifier<
              ({
                SftpSession? sftp,
                TerminalFileViewerTarget file,
                TerminalFileViewerSnapshot? snapshot,
              })
            >((
              sftp: null,
              file: const TerminalFileViewerTarget(
                path: '/f/a.txt',
                name: 'a.txt',
                subtitle: '/f',
              ),
              snapshot: TerminalFileViewerSnapshot(
                cachedText: longText('alpha'),
                scrollOffset: 0,
              ),
            ));
        addTearDown(props.dispose);

        await pumpTerminalApp(
          tester,
          ValueListenableBuilder(
            valueListenable: props,
            builder: (context, p, _) => TerminalFileViewer(
              sftp: p.sftp,
              file: p.file,
              initialSnapshot: p.snapshot,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              actions: TerminalFileViewerActions(
                onBack: () {},
                onInsert: (_) {},
              ),
            ),
          ),
          boxSize: const Size(400, 400),
        );
        await pumpTransition(tester);

        expect(find.text('a.txt'), findsOneWidget);
        expect(find.text('alpha_line_1'), findsOneWidget);
        codeListController().jumpTo(160);
        await tester.pump();
        expect(codeListController().offset, 160);

        // Swap to File B with sftp == null and no snapshot: File A body must clear.
        props.value = (
          sftp: null,
          file: const TerminalFileViewerTarget(
            path: '/f/b.txt',
            name: 'b.txt',
            subtitle: '/f',
          ),
          snapshot: null,
        );
        await tester.pump();
        expect(find.text('b.txt'), findsOneWidget);
        expect(find.textContaining('alpha_line_'), findsNothing);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);

        // Load a missing file to enter error phase, then swap with sftp == null:
        // stale error must clear rather than render under File D header.
        props.value = (
          sftp: failingSftp,
          file: const TerminalFileViewerTarget(
            path: '/f/missing.txt',
            name: 'missing.txt',
            subtitle: '/f',
          ),
          snapshot: null,
        );
        await pumpTransition(tester);
        expect(find.text('missing.txt'), findsOneWidget);
        expect(find.textContaining('missing.txt'), findsWidgets);

        props.value = (
          sftp: null,
          file: const TerminalFileViewerTarget(
            path: '/f/d.txt',
            name: 'd.txt',
            subtitle: '/f',
          ),
          snapshot: null,
        );
        await tester.pump();
        expect(find.text('d.txt'), findsOneWidget);
        expect(find.textContaining('missing.txt'), findsNothing);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);

        // Swap to File E with sftp == null and cachedText + scrollOffset: renders
        // immediately and applies the snapshot scroll offset.
        props.value = (
          sftp: null,
          file: const TerminalFileViewerTarget(
            path: '/f/e.txt',
            name: 'e.txt',
            subtitle: '/f',
          ),
          snapshot: TerminalFileViewerSnapshot(
            cachedText: longText('echo'),
            scrollOffset: 90,
          ),
        );
        await tester.pump();
        await tester.pump();
        expect(find.text('e.txt'), findsOneWidget);
        expect(find.textContaining('echo_line_'), findsWidgets);
        expect(codeListController().offset, 90);

        // Swap to File F with cachedText and scrollOffset 0: replaces File E and
        // resets scroll back to 0.
        props.value = (
          sftp: null,
          file: const TerminalFileViewerTarget(
            path: '/f/f.txt',
            name: 'f.txt',
            subtitle: '/f',
          ),
          snapshot: TerminalFileViewerSnapshot(
            cachedText: longText('foxtrot'),
            scrollOffset: 0,
          ),
        );
        await tester.pump();
        await tester.pump();
        expect(find.text('f.txt'), findsOneWidget);
        expect(find.text('foxtrot_line_1'), findsOneWidget);
        expect(find.textContaining('echo_line_'), findsNothing);
        expect(codeListController().offset, 0);
      },
    );
  });

  testWidgets('the header shows a Files button that opens the panel', (
    tester,
  ) async {
    var opened = 0;
    await pumpTerminalApp(
      tester,
      TerminalHeader(
        session: _panelSession().session,
        palette: AppPalette.catppuccin,
        brightness: Brightness.dark,
        onBack: () {},
        onOpenFiles: () => opened++,
      ),
    );
    expect(find.byIcon(Icons.folder_open_rounded), findsOneWidget);
    await tester.tap(find.byTooltip('Files'));
    expect(opened, 1);
  });

  testWidgets('renders cleanly at a narrow 320px width', (tester) async {
    final env = _panelSession(
      tree: {
        '/home/u': [
          sftpDir('/home/u/project', 'project'),
          sftpFile('/home/u/.env', '.env'),
          sftpFile('/home/u/README.md', 'README.md'),
        ],
      },
    );
    await pumpTerminalApp(
      tester,
      TerminalFilesPanel(
        session: env.session,
        palette: AppPalette.catppuccin,
        brightness: Brightness.dark,
      ),
      viewportSize: const Size(320 * 3, 640 * 3),
      devicePixelRatio: 3.0,
    );
    await pumpTransition(tester);
    expect(tester.takeException(), isNull);
    for (final tab in const ['Browse', 'Changes', 'Docs']) {
      expect(find.text(tab), findsOneWidget);
    }
  });

  group('recovery from a failed open', () {
    final readmeTree = {
      '/home/u': [sftpFile('/home/u/README.md', 'README.md')],
    };

    testWidgets('a failed open is retryable from Refresh', (tester) async {
      await _pumpPanel(
        tester,
        _panelSession(tree: readmeTree, openSftpFailures: 1).session,
      );
      expect(find.textContaining(_kNotConnected), findsOneWidget);
      expect(find.text('README.md'), findsNothing);

      await _tapTransition(tester, find.byTooltip('Refresh'));
      expect(find.textContaining(_kNotConnected), findsNothing);
      expect(find.text('README.md'), findsOneWidget);
    });

    testWidgets('heals by itself when the session reconnects', (tester) async {
      final env = _panelSession(
        tree: readmeTree,
        connected: false,
        openSftpFailures: 1,
      );
      await _pumpPanel(tester, env.session);
      expect(find.textContaining(_kNotConnected), findsOneWidget);

      env.session.setConnected(true);
      await pumpTransition(tester);
      expect(find.textContaining(_kNotConnected), findsNothing);
      expect(find.text('README.md'), findsOneWidget);
    });

    testWidgets('a connected session without files says so', (tester) async {
      final session = _NoAuxFilesSession(cwdValue: '/home/u');
      addTearDown(session.dispose);
      await _pumpPanel(tester, session);
      expect(find.textContaining('does not expose files'), findsOneWidget);
      expect(find.textContaining(_kNotConnected), findsNothing);
    });

    testWidgets(
      'auto-refreshes when connection completes while initial _init() is still in-flight',
      (tester) async {
        final firstOpenGate = Completer<SftpSession>();
        final env = _panelSession(
          tree: readmeTree,
          connected: false,
          openSftpGate: firstOpenGate.future,
        );
        await _pumpPanel(tester, env.session, settle: false);
        await tester.pump();

        env.session.openSftpGate = null;
        env.session.setConnected(true);
        await tester.pump();

        firstOpenGate.completeError(const AppFailure(_kNotConnected));
        await pumpTransition(tester);
        expect(find.textContaining(_kNotConnected), findsNothing);
        expect(find.text('README.md'), findsOneWidget);
      },
    );

    testWidgets(
      'Changes tab auto-refreshes from pre-connect exec failure once connected',
      (tester) async {
        const cwd = '/home/u/project';
        final env = _panelSession(
          cwd: cwd,
          connected: false,
          gitThrows: true,
          gitStatuses: {
            cwd: const NodeGitStatus(
              isRepo: true,
              gitAvailable: true,
              repo: cwd,
              branch: GitBranch(name: 'main'),
              changes: [GitChange(x: ' ', y: 'M', path: 'app.dart')],
            ),
          },
        );
        await _pumpPanel(tester, env.session, tab: TerminalFilesTab.changes);
        expect(find.text('Git is unavailable on this node'), findsOneWidget);

        env.session.gitThrows = false;
        env.session.setConnected(true);
        await pumpTransition(tester);
        expect(find.text('Git is unavailable on this node'), findsNothing);
        expect(find.text('main'), findsOneWidget);
        expect(find.text('app.dart'), findsOneWidget);
      },
    );

    testWidgets(
      'auto-refreshes when linkReconnecting recovers from true to false while connected',
      (tester) async {
        final env = _panelSession(
          tree: readmeTree,
          linkReconnecting: true,
          openSftpFailures: 1,
        );
        await _pumpPanel(tester, env.session);
        expect(find.textContaining(_kNotConnected), findsOneWidget);
        expect(find.text('README.md'), findsNothing);

        env.session.setLinkReconnecting(false);
        await pumpTransition(tester);
        expect(find.textContaining(_kNotConnected), findsNothing);
        expect(find.text('README.md'), findsOneWidget);
      },
    );
  });

  group('initialDirectory and standalone viewers', () {
    _PanelEnv docSession(
      String name,
      String content, {
      bool connected = true,
      bool linkReconnecting = false,
      int openSftpFailures = 0,
      Future<SftpSession>? openSftpGate,
    }) => _panelSession(
      home: '/home/dev',
      cwd: '/home/dev',
      tree: {
        '/home/dev/docs': [sftpFile('/home/dev/docs/$name', name)],
      },
      textFiles: {'/home/dev/docs/$name': content},
      connected: connected,
      linkReconnecting: linkReconnecting,
      openSftpFailures: openSftpFailures,
      openSftpGate: openSftpGate,
    );

    testWidgets('initialDirectory overrides session cwd in Browse tab', (
      tester,
    ) async {
      final env = _panelSession(
        home: '/home/dev',
        cwd: '/home/dev/project',
        tree: {
          '/home/dev': [sftpDir('/home/dev/project', 'project')],
          '/home/dev/project': [sftpFile('/home/dev/project/a.txt', 'a.txt')],
          '/var/log': [sftpFile('/var/log/app.log', 'app.log')],
        },
      );
      await _pumpPanel(tester, env.session, initialDirectory: '/var/log');
      expect(find.text('/var/log'), findsOneWidget);
      expect(find.text('app.log'), findsOneWidget);
      expect(find.text('a.txt'), findsNothing);
    });

    testWidgets(
      'tapping a file pushes standalone viewer; Back and Float return to panel; Insert closes both',
      (tester) async {
        final env = _panelSession(
          home: '/home/dev',
          cwd: '/home/dev/docs',
          tree: {
            '/home/dev/docs': [
              sftpFile('/home/dev/docs/guide.txt', 'guide.txt'),
              sftpFile('/home/dev/docs/other.txt', 'other.txt'),
            ],
          },
          textFiles: {'/home/dev/docs/guide.txt': 'hello from guide'},
        );
        final floated = <TerminalFloatingItem>[], inserted = <String>[];

        await pumpTerminalApp(
          tester,
          Builder(
            builder: (context) => Center(
              child: TextButton(
                onPressed: () => unawaited(
                  showTerminalFilesPanel(
                    context: context,
                    session: env.session,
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
        );

        await _tapTransition(tester, find.text('Open Files'));
        expect(find.byType(TerminalFilesPanel), findsOneWidget);

        await tester.tap(find.text('guide.txt'));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('hello from guide'), findsOneWidget);

        await tester.tap(find.byTooltip('Back'));
        await pumpTransition(tester, duration: _kPopDuration);
        expect(find.byType(TerminalFileViewer), findsNothing);
        expect(find.byType(TerminalFilesPanel), findsOneWidget);
        expect(find.text('other.txt'), findsOneWidget);

        await tester.tap(find.text('guide.txt'));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('terminal-file-viewer-minimize')),
        );
        await pumpTransition(tester, duration: _kPopDuration);
        expect(floated.single.isFile, isTrue);
        expect(floated.single.path, '/home/dev/docs/guide.txt');
        expect(find.byType(TerminalFileViewer), findsNothing);
        expect(find.byType(TerminalFilesPanel), findsNothing);

        await _tapTransition(tester, find.text('Open Files'));
        await tester.tap(find.text('guide.txt'));
        await tester.pumpAndSettle();
        await tester.tap(find.byTooltip('Insert path'));
        await pumpTransition(tester, duration: _kPopDuration);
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
        final floated = <TerminalFloatingItem>[];

        await _pumpPanel(
          tester,
          _panelSession(
            home: '/home/dev',
            cwd: cwd,
            gitStatuses: {
              cwd: const NodeGitStatus(
                isRepo: true,
                gitAvailable: true,
                repo: cwd,
                branch: GitBranch(name: 'main'),
                changes: [change],
              ),
            },
            gitDiffs: {
              (cwd, 'src/app.dart', true): const NodeGitDiff(
                diff: '@@ -1 +1 @@\n-old\n+new\n',
              ),
            },
          ).session,
          tab: TerminalFilesTab.changes,
          onFloatItem: floated.add,
        );
        await _tapTransition(tester, find.text('app.dart'));
        expect(find.byType(TerminalDiffView), findsOneWidget);
        expect(find.textContaining('Staged · ~/repo/src'), findsOneWidget);

        await _tapTransition(
          tester,
          find.byKey(const ValueKey('terminal-diff-viewer-minimize')),
        );
        expect(find.byType(TerminalDiffView), findsNothing);
        expect(find.byType(TerminalFilesPanel), findsOneWidget);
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
        final env = docSession(
          'guide.txt',
          'fresh-after-sftp',
          openSftpGate: gate.future,
        );
        final cachedItem = TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/home/dev/docs/guide.txt'),
          nodeId: env.session.host.id,
          path: '/home/dev/docs/guide.txt',
          title: 'guide.txt',
          subtitle: '~/docs',
          cachedText: 'cached-before-sftp',
          floatedAt: DateTime(2026),
        );

        await _pumpViewerPage(
          tester,
          env.session,
          cachedItem.path,
          initialFloatingItem: cachedItem,
          settle: false,
        );
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('cached-before-sftp'), findsOneWidget);

        gate.complete(env.sftp);
        await tester.pumpAndSettle();
        expect(find.textContaining('fresh-after-sftp'), findsOneWidget);
      },
    );

    testWidgets(
      'TerminalFileViewerPage fatal open error shows Back header and heals on reconnect',
      (tester) async {
        final env = docSession(
          'a.txt',
          'ok',
          connected: false,
          openSftpFailures: 1,
        );
        await _pumpViewerPage(tester, env.session, '/home/dev/docs/a.txt');
        expect(find.textContaining(_kNotConnected), findsOneWidget);
        expect(find.byTooltip('Back'), findsOneWidget);

        env.session.setConnected(true);
        await pumpTransition(tester);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('ok'), findsOneWidget);
      },
    );

    testWidgets(
      'TerminalFileViewerPage recovers on linkReconnecting recovery and in-flight reconnect',
      (tester) async {
        final firstOpenGate = Completer<SftpSession>();
        final env = docSession(
          'a.txt',
          'recovered-file',
          linkReconnecting: true,
          openSftpGate: firstOpenGate.future,
        );
        await _pumpViewerPage(
          tester,
          env.session,
          '/home/dev/docs/a.txt',
          settle: false,
        );

        env.session.openSftpGate = null;
        env.session.setLinkReconnecting(false);
        await tester.pump();

        firstOpenGate.completeError(const AppFailure(_kNotConnected));
        await pumpTransition(tester);
        expect(find.textContaining(_kNotConnected), findsNothing);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('recovered-file'), findsOneWidget);
      },
    );

    testWidgets(
      'TerminalDiffViewerPage reloads when path, repo, relativePath, or staged changes on the same session',
      (tester) async {
        const repoA = '/home/dev/repo';
        const repoB = '/home/dev/repo-b';
        final staleGate = Completer<NodeGitDiff?>();

        final env = _panelSession(
          home: '/home/dev',
          cwd: repoA,
          pendingDiffs: {(repoA, 'src/a.dart', false): staleGate.future},
          gitDiffs: {
            (repoA, 'src/b.dart', false): const NodeGitDiff(
              diff: '@@ -1 +1 @@\n-old-b\n+fresh-unstaged-b\n',
            ),
            (repoA, 'src/b.dart', true): const NodeGitDiff(
              diff: '@@ -1 +1 @@\n-old-b\n+fresh-staged-b\n',
            ),
            (repoB, 'src/b.dart', true): const NodeGitDiff(
              diff: '@@ -1 +1 @@\n-old-repo-b\n+fresh-repo-b\n',
            ),
          },
        );

        Future<void> pumpDiff({
          required String repo,
          required String relativePath,
          required bool staged,
          bool settle = true,
        }) async {
          await pumpTerminalApp(
            tester,
            TerminalDiffViewerPage(
              session: env.session,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              path: '$repo/$relativePath',
              repo: repo,
              relativePath: relativePath,
              staged: staged,
            ),
            scaffold: false,
          );
          await (settle ? pumpTransition(tester) : tester.pump());
        }

        // Start loading diff A (kept pending to verify stale responses drop).
        await pumpDiff(
          repo: repoA,
          relativePath: 'src/a.dart',
          staged: false,
          settle: false,
        );
        expect(
          find.byKey(const ValueKey('terminal-diff-loading')),
          findsOneWidget,
        );

        // Switch path/relativePath on the same session; fresh diff B loads.
        await pumpDiff(repo: repoA, relativePath: 'src/b.dart', staged: false);
        expect(find.text('b.dart'), findsOneWidget);
        expect(find.textContaining('fresh-unstaged-b'), findsOneWidget);

        // Late completion of diff A must not overwrite diff B.
        staleGate.complete(
          const NodeGitDiff(diff: '@@ -1 +1 @@\n-old-a\n+stale-a\n'),
        );
        await pumpTransition(tester);
        expect(find.textContaining('stale-a'), findsNothing);
        expect(find.textContaining('fresh-unstaged-b'), findsOneWidget);

        // Toggle staged on the same session and file.
        await pumpDiff(repo: repoA, relativePath: 'src/b.dart', staged: true);
        expect(find.textContaining('Staged · ~/repo/src'), findsOneWidget);
        expect(find.textContaining('fresh-staged-b'), findsOneWidget);
        expect(find.textContaining('fresh-unstaged-b'), findsNothing);

        // Switch repo on the same session.
        await pumpDiff(repo: repoB, relativePath: 'src/b.dart', staged: true);
        expect(find.textContaining('Staged · ~/repo-b/src'), findsOneWidget);
        expect(find.textContaining('fresh-repo-b'), findsOneWidget);
        expect(find.textContaining('fresh-staged-b'), findsNothing);
      },
    );

    testWidgets(
      'TerminalFileViewerPage fatal-error header shows Back, name, and subtitle without Insert-path and reloads on recovery',
      (tester) async {
        // Reconnect recovery from fatal error.
        final reconnectEnv = docSession(
          'a.txt',
          'reconnected-body',
          connected: false,
          openSftpFailures: 1,
        );
        await _pumpViewerPage(
          tester,
          reconnectEnv.session,
          '/home/dev/docs/a.txt',
        );
        expect(find.textContaining(_kNotConnected), findsOneWidget);
        expect(find.byTooltip('Back'), findsOneWidget);
        expect(find.text('a.txt'), findsOneWidget);
        expect(find.text('/home/dev/docs'), findsOneWidget);
        expect(find.byTooltip('Insert path'), findsNothing);
        expect(find.byTooltip('Float window'), findsNothing);

        reconnectEnv.session.setConnected(true);
        await pumpTransition(tester);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('reconnected-body'), findsOneWidget);
        expect(find.byTooltip('Insert path'), findsOneWidget);

        // linkReconnecting recovery from fatal error.
        final linkEnv = docSession(
          'b.txt',
          'link-recovered-body',
          linkReconnecting: true,
          openSftpFailures: 1,
        );
        await _pumpViewerPage(tester, linkEnv.session, '/home/dev/docs/b.txt');
        expect(find.textContaining(_kNotConnected), findsOneWidget);
        expect(find.byTooltip('Back'), findsOneWidget);
        expect(find.text('b.txt'), findsOneWidget);
        expect(find.text('/home/dev/docs'), findsOneWidget);
        expect(find.byTooltip('Insert path'), findsNothing);

        linkEnv.session.setLinkReconnecting(false);
        await pumpTransition(tester);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('link-recovered-body'), findsOneWidget);
        expect(find.byTooltip('Insert path'), findsOneWidget);
      },
    );

    testWidgets(
      'TerminalFileViewerPage and TerminalFolderBrowserView self-heal a dead cached SFTP channel on first use without SSH reconnect',
      (tester) async {
        const docPath = '/home/dev/docs/healed.md';
        var dead1 = false;
        final sftp1 = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev/docs': [sftpFile(docPath, 'healed.md')],
          },
          onStat: (path) async {
            if (dead1) {
              throw const TunnSshException(
                code: 'session_closed',
                message: 'sftp aborted',
              );
            }
            return sftpFile(docPath, 'healed.md');
          },
          onRead: (path, {maxBytes, onProgress}) async {
            if (dead1) {
              throw const TunnSshException(
                code: 'session_closed',
                message: 'sftp aborted',
              );
            }
            return Uint8List.fromList(utf8.encode('# Stale'));
          },
        );
        final sftp2 = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev': [sftpDir('/home/dev/docs', 'docs')],
            '/home/dev/docs': [sftpFile(docPath, 'healed.md')],
          },
          files: {
            docPath: Uint8List.fromList(
              utf8.encode('# Recovered Viewer\n\nLoaded on first tap.'),
            ),
          },
        );

        var openCount = 0;
        final session = _FakeFilesSession(
          sftp: sftp1,
          cwdValue: '/home/dev/docs',
          onOpenSftp: () async {
            openCount += 1;
            return openCount == 1 ? sftp1 : sftp2;
          },
        );
        addTearDown(session.dispose);

        // Warm home & shared SFTP (simulating pre-background session).
        expect(await session.filesCache.resolveHome(), '/home/dev');
        expect(session.filesCache.peekSftp, isNotNull);
        expect(openCount, 1);

        // SFTP channel dies while SSH session stays connected.
        dead1 = true;

        // Opening TerminalFileViewerPage immediately uses peekSftp -> heals transparently.
        await _pumpViewerPage(tester, session, docPath);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.text('Recovered Viewer'), findsOneWidget);
        expect(find.textContaining('Loaded on first tap.'), findsOneWidget);
        expect(openCount, 2);
        expect(sftp1.closeCount, 1);

        // Verify TerminalFolderBrowserView mkdir also heals on a dead SFTP handle.
        final sftp3 = FakeSftpSession(
          home: '/home/dev',
          tree: {'/home/dev/docs': const []},
          addCreatedDirsToParent: true,
        );
        var openCount2 = 0;
        var deadMkdir = false;
        final sftpMkdirDead = _MkdirKillableSftp(
          home: '/home/dev',
          tree: {'/home/dev/docs': const []},
          isDead: () => deadMkdir,
        );
        final session2 = _FakeFilesSession(
          sftp: sftpMkdirDead,
          cwdValue: '/home/dev/docs',
          onOpenSftp: () async {
            openCount2 += 1;
            return openCount2 == 1 ? sftpMkdirDead : sftp3;
          },
        );
        addTearDown(session2.dispose);
        await session2.filesCache.resolveHome();
        await session2.filesCache.loadEntries('/home/dev/docs');
        expect(openCount2, 1);

        deadMkdir = true;
        await pumpTerminalApp(
          tester,
          TerminalFolderBrowserView(
            session: session2,
            palette: AppPalette.catppuccin,
            brightness: Brightness.dark,
            initialPath: '/home/dev/docs',
            knownHome: '/home/dev',
            onBack: () {},
            onSelect: (_) {},
          ),
          boxSize: const Size(400, 700),
        );
        await pumpTransition(tester);

        await tester.tap(find.byKey(terminalFolderBrowserMkdirKey));
        await tester.pump();
        await tester.enterText(
          find.byKey(terminalFolderBrowserMkdirFieldKey),
          'fresh-dir',
        );
        await tester.tap(find.byKey(terminalFolderBrowserMkdirConfirmKey));
        await pumpTransition(tester);

        expect(openCount2, 2);
        expect(sftpMkdirDead.closeCount, 1);
        expect(sftp3.madeDirectories, ['/home/dev/docs/fresh-dir']);
      },
    );
  });
}

class _MkdirKillableSftp extends FakeSftpSession {
  _MkdirKillableSftp({
    required super.home,
    required super.tree,
    required this.isDead,
  });

  final bool Function() isDead;

  @override
  Future<void> makeDirectory(String path) async {
    if (isDead()) {
      throw const TunnSshException(
        code: 'session_closed',
        message: 'sftp aborted before mkdir',
      );
    }
    return super.makeDirectory(path);
  }
}

class _FakeFilesSession extends TerminalSessionController {
  _FakeFilesSession({
    required this.sftp,
    this.onOpenSftp,
    this.cwdValue,
    String platform = '',
    this.muxerValue = '',
    this.gitStatuses = const {},
    this.gitDiffs = const {},
    this.gitDocs = const {},
    this.gitThrows = false,
    this.pendingDiffs = const {},
    this.connected = true,
    this.linkReconnectingValue = false,
    this.openSftpFailures = 0,
    this.openSftpGate,
  }) : super(
         host: buildHost('files', platform: platform),
         repository: FakeTerminalRepository.noNetwork(),
       );

  final SftpSession sftp;
  final Future<SftpSession> Function()? onOpenSftp;
  Future<SftpSession>? openSftpGate;
  final String? cwdValue;
  final String muxerValue;
  final Map<String, NodeGitStatus> gitStatuses;
  final Map<(String, String, bool), NodeGitDiff> gitDiffs;
  final Map<String, NodeGitDocs> gitDocs;
  bool gitThrows, connected, linkReconnectingValue;
  final Map<(String, String, bool), Future<NodeGitDiff?>> pendingDiffs;
  final sent = <String>[],
      gitStatusCalls = <String>[],
      gitDocsCalls = <String>[];
  int sftpOpens = 0, openSftpFailures;

  @override
  late final TerminalFilesCache filesCache = TerminalFilesCache(
    openSftp: openSftp,
    fetchGitStatus: (cwd) async {
      gitStatusCalls.add(cwd);
      if (gitThrows) throw StateError('git unavailable');
      return gitStatuses[cwd] ??
          const NodeGitStatus(isRepo: false, gitAvailable: true);
    },
    fetchGitDiff: (repo, path, {bool staged = false}) async {
      if (gitThrows) throw StateError('git unavailable');
      final pending = pendingDiffs[(repo, path, staged)];
      if (pending != null) return pending;
      return gitDiffs[(repo, path, staged)] ?? const NodeGitDiff(diff: '');
    },
    fetchGitDocs: (cwd) async {
      gitDocsCalls.add(cwd);
      if (gitThrows) throw StateError('git unavailable');
      return gitDocs[cwd] ?? const NodeGitDocs();
    },
    nodePlatform: host.platform,
  );

  void setConnected(bool v) {
    if (connected == v) return;
    connected = v;
    notifyListeners();
  }

  void setLinkReconnecting(bool v) {
    if (linkReconnectingValue == v) return;
    linkReconnectingValue = v;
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
      throw const AppFailure(_kNotConnected);
    }
    if (onOpenSftp != null) {
      return onOpenSftp!();
    }
    return openSftpGate ?? sftp;
  }

  @override
  void sendText(String text) => sent.add(text);
}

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
