import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

const String _cwd = '/home/u/project';

class _FakeSftp extends FakeSftpSession {
  _FakeSftp({required super.home, required super.tree});

  int resolveCalls = 0;
  bool failList = false;

  @override
  Future<List<SftpEntry>> list(String path) async {
    if (failList) {
      listCalls[path] = (listCalls[path] ?? 0) + 1;
      throw StateError('list failed: $path');
    }
    return super.list(path);
  }

  @override
  Future<String> resolve(String path) async {
    resolveCalls += 1;
    return super.resolve(path);
  }
}

/// A cache over a fake session, with counters for the calls it makes.
class _Harness {
  _Harness({
    Map<String, List<SftpEntry>>? tree,
    Duration browseTtl = const Duration(seconds: 10),
    Duration gitTtl = const Duration(seconds: 10),
    Duration docsTtl = const Duration(seconds: 60),
    String platform = '',
  }) : sftp = _FakeSftp(home: '/home/u', tree: tree ?? const {'/home/u': []}) {
    cache = TerminalFilesCache(
      openSftp: () {
        opens += 1;
        return Future.value(sftp);
      },
      exec: (command) {
        execCalls[command] = (execCalls[command] ?? 0) + 1;
        return Future.value(
          execResults[command] ??
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
        );
      },
      browseTtl: browseTtl,
      gitTtl: gitTtl,
      docsTtl: docsTtl,
      nodePlatform: platform,
    );
  }

  final _FakeSftp sftp;
  late final TerminalFilesCache cache;
  int opens = 0;
  final Map<String, ExecOutput> execResults = {};
  final Map<String, int> execCalls = {};

  int callsFor(String command) => execCalls[command] ?? 0;
}

void main() {
  group('TerminalFilesCache shared SFTP', () {
    test('opens the session once and reuses it across callers', () async {
      final h = _Harness(tree: {_cwd: []});
      await h.cache.prefetch(_cwd);
      expect(h.opens, 1);

      await h.cache.sharedSftp();
      await h.cache.resolveHome();
      await h.cache.loadEntries(_cwd);
      expect(h.opens, 1);

      await h.cache.reset();
      expect(h.sftp.closeCount, 1);
    });

    test('resolves the home directory once per session', () async {
      final h = _Harness(tree: {_cwd: []});
      expect(await h.cache.resolveHome(), '/home/u');
      expect(await h.cache.resolveHome(), '/home/u');
      expect(h.sftp.resolveCalls, 1);

      await h.cache.reset();
      expect(await h.cache.resolveHome(), '/home/u');
      expect(h.sftp.resolveCalls, 2);
    });

    test('reset clears every cache and closes the shared session', () async {
      final h = _Harness(
        tree: {
          _cwd: [sftpFile('$_cwd/a.md', 'a.md')],
        },
      );
      h.execResults[statusCmd(_cwd)] = const ExecOutput(
        stdout: '$_cwd\u0000## main\u0000',
        stderr: '',
        exitCode: 0,
      );
      await h.cache.prefetch(_cwd);
      expect(h.cache.peekEntries(_cwd), isNotNull);
      expect(h.cache.peekGitStatus(_cwd), isNotNull);
      expect(h.cache.peekDocs(_cwd), isNotNull);

      await h.cache.reset();
      expect(h.cache.peekEntries(_cwd), isNull);
      expect(h.cache.peekGitStatus(_cwd), isNull);
      expect(h.cache.peekDocs(_cwd), isNull);
      expect(h.sftp.closeCount, 1);
    });

    test(
      'loadGitStatus does not cache transient exec exceptions so later calls succeed without force',
      () async {
        var shouldThrow = true;
        var execCount = 0;
        final sftp = _FakeSftp(home: '/home/u', tree: {_cwd: []});
        final cache = TerminalFilesCache(
          openSftp: () async => sftp,
          exec: (command) async {
            execCount += 1;
            if (shouldThrow) {
              throw StateError('not connected');
            }
            return const ExecOutput(
              stdout: '$_cwd\u0000## main\u0000 M a.txt\u0000',
              stderr: '',
              exitCode: 0,
            );
          },
        );

        final first = await cache.loadGitStatus(_cwd);
        expect(first.isRepo, isFalse);
        expect(first.message, 'Git is unavailable on this node');
        expect(cache.peekGitStatus(_cwd), isNull);
        expect(execCount, 1);

        // Once connected, a subsequent load without force: true fetches real status.
        shouldThrow = false;
        final second = await cache.loadGitStatus(_cwd);
        expect(second.isRepo, isTrue);
        expect(second.branch?.name, 'main');
        expect(second.changes, hasLength(1));
        expect(cache.peekGitStatus(_cwd)?.isRepo, isTrue);
        expect(execCount, 2);
      },
    );

    test(
      'synchronous throws from openSftp and exec do not poison in-flight slots',
      () async {
        var connected = false;
        var openCalls = 0;
        var execCalls = 0;
        final sftp = _FakeSftp(
          home: '/home/u',
          tree: {
            _cwd: [sftpFile('$_cwd/README.md', 'README.md')],
          },
        );
        final cache = TerminalFilesCache(
          // Intentionally non-async so throws happen synchronously before any
          // await suspends, matching a Future-returning callback that throws
          // directly.
          openSftp: () {
            openCalls += 1;
            if (!connected) {
              throw const AppFailure('Not connected to a node.');
            }
            return Future.value(sftp);
          },
          exec: (command) {
            execCalls += 1;
            if (!connected) {
              throw const AppFailure('Not connected to a node.');
            }
            return Future.value(
              const ExecOutput(
                stdout: '$_cwd\u0000## main\u0000 M README.md\u0000',
                stderr: '',
                exitCode: 0,
              ),
            );
          },
        );

        await expectLater(
          cache.resolveHome(),
          throwsA(
            isA<AppFailure>().having(
              (e) => e.message,
              'message',
              'Not connected to a node.',
            ),
          ),
        );
        final failedGit = await cache.loadGitStatus(_cwd);
        expect(failedGit.isRepo, isFalse);
        expect(openCalls, 1);
        expect(execCalls, 1);

        // Once connected, neither _sftpOpening nor _statusFetches is poisoned.
        connected = true;
        expect(await cache.resolveHome(), '/home/u');
        final entries = await cache.loadEntries(_cwd);
        expect(entries.entries.map((e) => e.name), ['README.md']);
        final git = await cache.loadGitStatus(_cwd);
        expect(git.isRepo, isTrue);
        expect(git.branch?.name, 'main');
        expect(openCalls, 2);
        expect(execCalls, 2);
      },
    );

    test(
      'reset prevents stale in-flight openSftp, loadEntries, and loadGitStatus from polluting cache',
      () async {
        final staleSftpGate = Completer<SftpSession>();
        final staleExecGate = Completer<ExecOutput>();
        final freshSftp = _FakeSftp(
          home: '/home/fresh',
          tree: {
            _cwd: [sftpFile('$_cwd/fresh.txt', 'fresh.txt')],
          },
        );
        final staleSftp = _FakeSftp(
          home: '/home/stale',
          tree: {
            _cwd: [sftpFile('$_cwd/stale.txt', 'stale.txt')],
          },
        );
        var openCalls = 0;
        var execCalls = 0;
        final cache = TerminalFilesCache(
          openSftp: () {
            openCalls += 1;
            if (openCalls == 1) {
              return staleSftpGate.future;
            }
            return Future.value(freshSftp);
          },
          exec: (command) {
            execCalls += 1;
            if (execCalls == 1) {
              return staleExecGate.future;
            }
            return Future.value(
              const ExecOutput(
                stdout: '$_cwd\u0000## fresh-branch\u0000',
                stderr: '',
                exitCode: 0,
              ),
            );
          },
        );

        // Start in-flight operations before reset().
        final staleEntriesFuture = cache.loadEntries(_cwd);
        final staleGitFuture = cache.loadGitStatus(_cwd);

        // Reset invalidates the generation before stale operations finish.
        await cache.reset();

        // Resolve stale operations after reset.
        staleSftpGate.complete(staleSftp);
        staleExecGate.complete(
          const ExecOutput(
            stdout: '$_cwd\u0000## stale-branch\u0000',
            stderr: '',
            exitCode: 0,
          ),
        );
        await Future.wait([staleEntriesFuture, staleGitFuture]);

        // Stale results must NOT have populated the cache, and the orphaned
        // SftpSession must be closed to avoid leaking it.
        expect(staleSftp.closeCount, 1);
        expect(cache.peekSftp, isNull);
        expect(cache.peekEntries(_cwd), isNull);
        expect(cache.peekGitStatus(_cwd), isNull);

        // Fresh loads after reset use the new generation cleanly.
        final freshEntries = await cache.loadEntries(_cwd);
        final freshGit = await cache.loadGitStatus(_cwd);
        expect(freshEntries.entries.map((e) => e.name), ['fresh.txt']);
        expect(freshGit.branch?.name, 'fresh-branch');
        expect(cache.peekSftp, same(freshSftp));
      },
    );
  });

  group('TerminalFilesCache deduplication', () {
    test('concurrent browse loads share one listing', () async {
      final h = _Harness(tree: {_cwd: []});
      await Future.wait([h.cache.loadEntries(_cwd), h.cache.loadEntries(_cwd)]);
      expect(h.sftp.listCalls[_cwd], 1);
    });

    test('concurrent git loads share one exec', () async {
      final h = _Harness(tree: {_cwd: []});
      h.execResults[statusCmd(_cwd)] = const ExecOutput(
        stdout: '$_cwd\u0000## main\u0000',
        stderr: '',
        exitCode: 0,
      );
      await Future.wait([
        h.cache.loadGitStatus(_cwd),
        h.cache.loadGitStatus(_cwd),
      ]);
      expect(h.callsFor(statusCmd(_cwd)), 1);
    });

    test('concurrent docs loads share one scan', () async {
      final h = _Harness(tree: {_cwd: []});
      await Future.wait([h.cache.loadDocs(_cwd), h.cache.loadDocs(_cwd)]);
      expect(h.sftp.listCalls[_cwd], 1);
    });

    test('a prefetch and a panel-style load share one git exec', () async {
      final h = _Harness(tree: {_cwd: []});
      h.execResults[statusCmd(_cwd)] = const ExecOutput(
        stdout: '$_cwd\u0000## main\u0000',
        stderr: '',
        exitCode: 0,
      );
      await Future.wait([h.cache.prefetch(_cwd), h.cache.loadGitStatus(_cwd)]);
      expect(h.callsFor(statusCmd(_cwd)), 1);
    });
  });

  group('TerminalFilesCache TTL', () {
    test('a fresh listing is reused without refetching', () async {
      final h = _Harness(tree: {_cwd: []});
      await h.cache.loadEntries(_cwd);
      await h.cache.loadEntries(_cwd);
      expect(h.sftp.listCalls[_cwd], 1);
    });

    test('a stale listing is refetched', () async {
      final h = _Harness(tree: {_cwd: []}, browseTtl: Duration.zero);
      await h.cache.loadEntries(_cwd);
      await h.cache.loadEntries(_cwd);
      expect(h.sftp.listCalls[_cwd], 2);
    });

    test('force bypasses a fresh listing', () async {
      final h = _Harness(tree: {_cwd: []});
      await h.cache.loadEntries(_cwd);
      await h.cache.loadEntries(_cwd, force: true);
      expect(h.sftp.listCalls[_cwd], 2);
    });

    test('a fresh git status is reused without refetching', () async {
      final h = _Harness(tree: {_cwd: []});
      h.execResults[statusCmd(_cwd)] = const ExecOutput(
        stdout: '$_cwd\u0000## main\u0000',
        stderr: '',
        exitCode: 0,
      );
      await h.cache.loadGitStatus(_cwd);
      await h.cache.loadGitStatus(_cwd);
      expect(h.callsFor(statusCmd(_cwd)), 1);

      await h.cache.loadGitStatus(_cwd, force: true);
      expect(h.callsFor(statusCmd(_cwd)), 2);
    });

    test('a stale git status is refetched', () async {
      final h = _Harness(tree: {_cwd: []}, gitTtl: Duration.zero);
      h.execResults[statusCmd(_cwd)] = const ExecOutput(
        stdout: '$_cwd\u0000## main\u0000',
        stderr: '',
        exitCode: 0,
      );
      await h.cache.loadGitStatus(_cwd);
      await h.cache.loadGitStatus(_cwd);
      expect(h.callsFor(statusCmd(_cwd)), 2);
    });

    test('a fresh docs scan is reused without rescanning', () async {
      final h = _Harness(tree: {_cwd: []});
      await h.cache.loadDocs(_cwd);
      await h.cache.loadDocs(_cwd);
      expect(h.sftp.listCalls[_cwd], 1);

      await h.cache.loadDocs(_cwd, force: true);
      expect(h.sftp.listCalls[_cwd], 2);
    });
  });

  group('TerminalFilesCache prefetch', () {
    test('warms git, browse and docs for the folder', () async {
      final h = _Harness(tree: {_cwd: []});
      h.execResults[statusCmd(_cwd)] = const ExecOutput(
        stdout: '$_cwd\u0000## main\u0000',
        stderr: '',
        exitCode: 0,
      );
      await h.cache.prefetch(_cwd);
      expect(h.cache.peekGitStatus(_cwd), isNotNull);
      expect(h.cache.peekEntries(_cwd), isNotNull);
      expect(h.cache.peekDocs(_cwd), isNotNull);
    });

    test('swallows a failing git exec', () async {
      final h = _Harness(tree: {_cwd: []});
      h.execResults.remove(statusCmd(_cwd)); // falls back to exit code 1
      await expectLater(h.cache.prefetch(_cwd), completes);
      expect(h.cache.peekGitStatus(_cwd)?.isRepo, isFalse);
    });

    test('swallows a failing listing', () async {
      final h = _Harness(tree: {_cwd: []});
      h.sftp.failList = true;
      await expectLater(h.cache.prefetch(_cwd), completes);
      expect(h.cache.peekEntries(_cwd), isNull);
    });

    test('swallows a failing open', () async {
      var attempts = 0;
      final cache = TerminalFilesCache(
        openSftp: () async {
          attempts += 1;
          throw StateError('no sftp');
        },
        exec: (_) async =>
            const ExecOutput(stdout: '', stderr: '', exitCode: 1),
      );
      await expectLater(cache.prefetch(_cwd), completes);
      expect(attempts, greaterThanOrEqualTo(1));
    });

    test('skips a folder already fresh', () async {
      final h = _Harness(tree: {_cwd: []});
      await h.cache.loadEntries(_cwd);
      final calls = h.sftp.listCalls[_cwd];
      await h.cache.prefetch(_cwd);
      // The docs scan still lists the folder, but the fresh browse listing is
      // not fetched again: one browse + one docs scan before and after.
      expect(h.sftp.listCalls[_cwd], calls! + 1);
    });
  });

  group('TerminalFilesCache docs scan', () {
    const repo = '/home/u/project';
    final lsFiles = gitCmd(repo, 'ls-files -z -co --exclude-standard');

    ExecOutput repoStatus(String root) =>
        ExecOutput(stdout: '$root\u0000## main\u0000', stderr: '', exitCode: 0);

    test('answers a repository from git, rooted at its top level', () async {
      const sub = '/home/u/project/docs';
      final h = _Harness(
        tree: {
          sub: [sftpFile('$sub/local.md', 'local.md')],
        },
      );
      h.execResults[statusCmd(sub)] = repoStatus(repo);
      h.execResults[lsFiles] = const ExecOutput(
        // A repository answer carries every file git does not ignore, not just
        // the ones under the folder the panel opened in.
        stdout: 'README.md\u0000docs/guide.md\u0000notes.txt\u0000',
        stderr: '',
        exitCode: 0,
      );

      final docs = await h.cache.loadDocs(sub);

      // Sorted by path, so the subfolder's document comes first.
      expect(docs.docs.map((d) => d.path), [
        '/home/u/project/docs/guide.md',
        '/home/u/project/README.md',
      ]);
      // Markdown only: the same folder's note is not a document.
      expect(docs.docs.map((d) => d.name), ['guide.md', 'README.md']);
      expect(docs.partial, isFalse);
      // git answered, so nothing was walked.
      expect(h.sftp.listCalls[sub], isNull);
    });

    test(
      'sends git no pathspec, which --literal-pathspecs would neutralise',
      () async {
        final h = _Harness(tree: {repo: []});
        h.execResults[statusCmd(repo)] = repoStatus(repo);
        h.execResults[lsFiles] = const ExecOutput(
          stdout: 'README.md\u0000',
          stderr: '',
          exitCode: 0,
        );

        await h.cache.loadDocs(repo);

        expect(h.callsFor(lsFiles), 1);
        expect(h.execCalls.keys.where((c) => c.contains(' -- ')), isEmpty);
      },
    );

    test('walks a folder git does not answer for, folder by folder', () async {
      const root = '/home/u/notes';
      final h = _Harness(
        tree: {
          root: [
            sftpFile('$root/a.md', 'a.md'),
            sftpFile('$root/b.txt', 'b.txt'),
            const SftpEntry(
              name: 'deep',
              path: '$root/deep',
              kind: SftpEntryKind.directory,
            ),
          ],
          '$root/deep': [sftpFile('$root/deep/c.markdown', 'c.markdown')],
        },
      );

      final docs = await h.cache.loadDocs(root);

      expect(docs.docs.map((d) => d.name), ['a.md', 'c.markdown']);
      expect(docs.partial, isFalse);
      expect(h.sftp.listCalls['$root/deep'], 1);
    });

    test('skips Desktop, Documents and Downloads on a darwin node', () async {
      const root = '/Users/u';
      final h = _Harness(
        platform: 'darwin/arm64',
        tree: {
          root: [
            sftpFile('$root/README.md', 'README.md'),
            const SftpEntry(
              name: 'Desktop',
              path: '$root/Desktop',
              kind: SftpEntryKind.directory,
            ),
            const SftpEntry(
              name: 'Documents',
              path: '$root/Documents',
              kind: SftpEntryKind.directory,
            ),
            const SftpEntry(
              name: 'Downloads',
              path: '$root/Downloads',
              kind: SftpEntryKind.directory,
            ),
            const SftpEntry(
              name: 'notes',
              path: '$root/notes',
              kind: SftpEntryKind.directory,
            ),
          ],
          '$root/Desktop': [sftpFile('$root/Desktop/desk.md', 'desk.md')],
          '$root/Documents': [sftpFile('$root/Documents/doc.md', 'doc.md')],
          '$root/Downloads': [sftpFile('$root/Downloads/dl.md', 'dl.md')],
          '$root/notes': [sftpFile('$root/notes/ok.md', 'ok.md')],
        },
      );

      final docs = await h.cache.loadDocs(root);

      expect(docs.docs.map((d) => d.path), [
        '$root/notes/ok.md',
        '$root/README.md',
      ]);
      expect(docs.partial, isFalse);
      expect(h.sftp.listCalls['$root/notes'], 1);
      expect(h.sftp.listCalls.containsKey('$root/Desktop'), isFalse);
      expect(h.sftp.listCalls.containsKey('$root/Documents'), isFalse);
      expect(h.sftp.listCalls.containsKey('$root/Downloads'), isFalse);
    });

    test(
      'lists Desktop, Documents and Downloads on a non-darwin node',
      () async {
        const root = '/home/u';
        final h = _Harness(
          platform: 'linux/amd64',
          tree: {
            root: [
              sftpFile('$root/README.md', 'README.md'),
              const SftpEntry(
                name: 'Desktop',
                path: '$root/Desktop',
                kind: SftpEntryKind.directory,
              ),
              const SftpEntry(
                name: 'Documents',
                path: '$root/Documents',
                kind: SftpEntryKind.directory,
              ),
              const SftpEntry(
                name: 'Downloads',
                path: '$root/Downloads',
                kind: SftpEntryKind.directory,
              ),
              const SftpEntry(
                name: 'notes',
                path: '$root/notes',
                kind: SftpEntryKind.directory,
              ),
            ],
            '$root/Desktop': [sftpFile('$root/Desktop/desk.md', 'desk.md')],
            '$root/Documents': [sftpFile('$root/Documents/doc.md', 'doc.md')],
            '$root/Downloads': [sftpFile('$root/Downloads/dl.md', 'dl.md')],
            '$root/notes': [sftpFile('$root/notes/ok.md', 'ok.md')],
          },
        );

        final docs = await h.cache.loadDocs(root);

        expect(docs.docs.map((d) => d.path), [
          '$root/Desktop/desk.md',
          '$root/Documents/doc.md',
          '$root/Downloads/dl.md',
          '$root/notes/ok.md',
          '$root/README.md',
        ]);
        expect(docs.partial, isFalse);
        expect(h.sftp.listCalls['$root/Desktop'], 1);
        expect(h.sftp.listCalls['$root/Documents'], 1);
        expect(h.sftp.listCalls['$root/Downloads'], 1);
      },
    );

    test('marks a scan partial when the document limit cuts it', () async {
      final h = _Harness(tree: {repo: []});
      h.execResults[statusCmd(repo)] = repoStatus(repo);
      h.execResults[lsFiles] = ExecOutput(
        stdout: List.generate(600, (i) => 'doc$i.md').join('\u0000'),
        stderr: '',
        exitCode: 0,
      );

      final docs = await h.cache.loadDocs(repo);

      expect(docs.docs.length, 500);
      expect(docs.partial, isTrue);
    });
  });

  group('TerminalFilesCache Windows PowerShell git integration', () {
    const winHome = '/C:/Users/Alice';
    const winRepo = '/C:/Users/Alice/repo';
    const winSub = '/C:/Users/Alice/repo/docs';

    test('normalizes Windows repo root to canonical SFTP path and runs PowerShell status/diff/ls-files', () async {
      final h = _Harness(
        platform: 'windows/amd64',
        tree: {
          winRepo: [sftpFile('$winRepo/README.md', 'README.md')],
          winSub: [sftpFile('$winSub/guide.md', 'guide.md')],
        },
      );
      final winStatus = statusCmd(winSub, isWindows: true);
      final winLsFiles = gitCmd(
        winRepo,
        'ls-files -z -co --exclude-standard',
        isWindows: true,
      );
      final winDiff = diffCmd(
        winRepo,
        const GitChange(x: ' ', y: 'M', path: "-it's.txt"),
        staged: true,
        isWindows: true,
      );

      h.execResults[winStatus] = const ExecOutput(
        stdout: 'c:/Users/Alice/repo\u0000## main\u0000 M README.md\u0000',
        stderr: '',
        exitCode: 0,
      );
      h.execResults[winLsFiles] = const ExecOutput(
        stdout: 'README.md\u0000docs/guide.md\u0000',
        stderr: '',
        exitCode: 0,
      );
      h.execResults[winDiff] = const ExecOutput(
        stdout: "diff --git a/-it's.txt b/-it's.txt",
        stderr: '',
        exitCode: 0,
      );

      await h.cache.loadEntries(winRepo);
      final status = await h.cache.loadGitStatus(winSub);
      expect(status.isRepo, isTrue);
      expect(status.repo, winRepo);
      expect(status.branch?.name, 'main');
      expect(tildePath(status.repo, winHome), '~/repo');
      expect(
        h.cache.peekFreshEntry(joinPath(status.repo, 'README.md'))?.name,
        'README.md',
      );
      expect(h.callsFor(winStatus), 1);

      final docs = await h.cache.loadDocs(winSub);
      expect(docs.docs.map((d) => d.path), [
        '$winRepo/docs/guide.md',
        '$winRepo/README.md',
      ]);
      expect(h.callsFor(winLsFiles), 1);

      final diffText = await h.cache.diff(
        status.repo,
        "-it's.txt",
        staged: true,
      );
      expect(diffText, contains('diff --git'));
      expect(h.callsFor(winDiff), 1);
    });

    test('maps PowerShell missing-git error to Git is unavailable on this node', () async {
      final h = _Harness(platform: 'windows/arm64');
      h.execResults[statusCmd(winRepo, isWindows: true)] = const ExecOutput(
        stdout: '',
        stderr:
            "git : The term 'git' is not recognized as the name of a cmdlet, "
            'function, script file, or operable program.',
        exitCode: 1,
      );

      final status = await h.cache.loadGitStatus(winRepo);
      expect(status.isRepo, isFalse);
      expect(status.message, 'Git is unavailable on this node');
    });

    test('maps non-repo Windows git error to Not a git repository', () async {
      final h = _Harness(platform: 'windows/amd64');
      h.execResults[statusCmd(winHome, isWindows: true)] = const ExecOutput(
        stdout: '',
        stderr: 'fatal: not a git repository (or any of the parent directories): .git',
        exitCode: 128,
      );

      final status = await h.cache.loadGitStatus(winHome);
      expect(status.isRepo, isFalse);
      expect(status.message, 'Not a git repository');
    });
  });

  group('TerminalSessionController prefetch', () {
    ControllableAuxSession auxSession(_FakeSftp sftp, String cwd) =>
        ControllableAuxSession(
          state: TermState(cwd: cwd),
          sftpSession: sftp,
          defaultExecOutput: const ExecOutput(
            stdout: '',
            stderr: '',
            exitCode: 1,
          ),
        );

    test('a cwd change triggers a debounced prefetch', () {
      fakeAsync((async) {
        final sftp = _FakeSftp(home: '/home/u', tree: {'/repo': []});
        final session = auxSession(sftp, '/repo');
        session.execResults[statusCmd('/repo')] = const ExecOutput(
          stdout: '/repo\u0000## main\u0000',
          stderr: '',
          exitCode: 0,
        );
        final controller = _controllerFor(
          session,
          debounce: const Duration(milliseconds: 30),
        );
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();
          async.elapse(const Duration(milliseconds: 120));
          async.flushMicrotasks();

          expect(controller.cwd, '/repo');
          expect(
            session.commands.where((c) => c == statusCmd('/repo')),
            hasLength(1),
          );
          expect(sftp.listCalls['/repo'], isNotNull);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('rapid cwd changes debounce to the final folder', () {
      fakeAsync((async) {
        final sftp = _FakeSftp(home: '/home/u', tree: {'/a': [], '/b': []});
        final session = auxSession(sftp, '/a');
        for (final dir in ['/a', '/b']) {
          session.execResults[statusCmd(dir)] = ExecOutput(
            stdout: '$dir\u0000## main\u0000',
            stderr: '',
            exitCode: 0,
          );
        }
        final controller = _controllerFor(
          session,
          debounce: const Duration(milliseconds: 40),
        );
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();
          async.elapse(const Duration(milliseconds: 20));
          session.state = const TermState(cwd: '/b');
          async.elapse(const Duration(milliseconds: 20));
          async.elapse(const Duration(milliseconds: 140));
          async.flushMicrotasks();

          expect(session.commands.contains(statusCmd('/a')), isFalse);
          expect(session.commands.contains(statusCmd('/b')), isTrue);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('disconnect closes the shared sftp and clears the cache', () {
      fakeAsync((async) {
        final sftp = _FakeSftp(home: '/home/u', tree: {'/repo': []});
        final session = auxSession(sftp, '/repo');
        session.execResults[statusCmd('/repo')] = const ExecOutput(
          stdout: '/repo\u0000## main\u0000',
          stderr: '',
          exitCode: 0,
        );
        final controller = _controllerFor(
          session,
          debounce: const Duration(milliseconds: 20),
        );
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();
          async.elapse(const Duration(milliseconds: 80));
          async.flushMicrotasks();
          expect(controller.filesCache.peekGitStatus('/repo'), isNotNull);
          expect(sftp.closeCount, 0);

          unawaited(controller.disconnect());
          async.flushMicrotasks();
          expect(sftp.closeCount, 1);
          expect(controller.filesCache.peekGitStatus('/repo'), isNull);
          expect(controller.filesCache.peekEntries('/repo'), isNull);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('a pending prefetch is dropped on disconnect', () {
      fakeAsync((async) {
        final sftp = _FakeSftp(home: '/home/u', tree: {'/repo': []});
        final session = auxSession(sftp, '/repo');
        session.execResults[statusCmd('/repo')] = const ExecOutput(
          stdout: '/repo\u0000## main\u0000',
          stderr: '',
          exitCode: 0,
        );
        final controller = _controllerFor(
          session,
          debounce: const Duration(milliseconds: 60),
        );
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();
          async.elapse(const Duration(milliseconds: 20));
          unawaited(controller.disconnect());
          async.flushMicrotasks();
          async.elapse(const Duration(milliseconds: 120));
          async.flushMicrotasks();

          expect(session.commands.contains(statusCmd('/repo')), isFalse);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });
    test(
      'filesCache recovers after pre-connect openSftp and exec failures on a real session',
      () async {
        final sftp = _FakeSftp(
          home: '/home/u',
          tree: {
            '/repo': [sftpFile('/repo/README.md', 'README.md')],
          },
        );
        final session = auxSession(sftp, '/repo');
        session.execResults[statusCmd('/repo')] = const ExecOutput(
          stdout: '/repo\u0000## main\u0000',
          stderr: '',
          exitCode: 0,
        );
        final controller = _controllerFor(session);
        addTearDown(controller.dispose);

        // Before connect(), openSftp and exec fail asynchronously without
        // throwing synchronously or poisoning filesCache.
        await expectLater(
          controller.filesCache.resolveHome(),
          throwsA(
            isA<AppFailure>().having(
              (e) => e.message,
              'message',
              'Not connected to a node.',
            ),
          ),
        );
        final preGit = await controller.filesCache.loadGitStatus('/repo');
        expect(preGit.isRepo, isFalse);

        await controller.connect();

        expect(await controller.filesCache.resolveHome(), '/home/u');
        final entries = await controller.filesCache.loadEntries('/repo');
        expect(entries.entries.map((e) => e.name), ['README.md']);
        final git = await controller.filesCache.loadGitStatus('/repo');
        expect(git.isRepo, isTrue);
        expect(git.branch?.name, 'main');
      },
    );

    test(
      'wires Windows host.platform into both filesCache and RemoteGitBranchResolver',
      () {
        fakeAsync((async) {
          const winRepo = '/C:/Users/Alice/repo';
          final sftp = _FakeSftp(
            home: '/C:/Users/Alice',
            tree: {winRepo: []},
          );
          final session = auxSession(sftp, winRepo);
          final winStatus = statusCmd(winRepo, isWindows: true);
          final winBranch = gitCmd(
            winRepo,
            'rev-parse --abbrev-ref HEAD',
            isWindows: true,
          );
          session.execResults[winStatus] = const ExecOutput(
            stdout: 'C:/Users/Alice/repo\u0000## feat-win\u0000',
            stderr: '',
            exitCode: 0,
          );
          session.execResults[winBranch] = const ExecOutput(
            stdout: 'feat-win\r\n',
            stderr: '',
            exitCode: 0,
          );
          final controller = _controllerFor(
            session,
            debounce: const Duration(milliseconds: 30),
            platform: 'windows/amd64',
          );
          try {
            unawaited(controller.connect());
            async.flushMicrotasks();
            async.elapse(const Duration(milliseconds: 120));
            async.flushMicrotasks();

            expect(controller.gitBranch, 'feat-win');
            expect(session.commands, contains(winBranch));
            expect(session.commands, contains(winStatus));
            expect(
              controller.filesCache.peekGitStatus(winRepo)?.repo,
              winRepo,
            );
          } finally {
            controller.dispose();
            async.flushMicrotasks();
          }
        });
      },
    );

    test(
      'native Windows TermState cwd prefetches under canonical /C:/... so all peeks and peekFreshEntry hit with zero duplicate RPCs',
      () {
        fakeAsync((async) {
          const nativeCwd = r'C:\Users\Alice\repo';
          const canonicalCwd = '/C:/Users/Alice/repo';
          final sftp = _FakeSftp(
            home: '/C:/Users/Alice',
            tree: {
              canonicalCwd: [
                sftpFile('$canonicalCwd/README.md', 'README.md'),
              ],
            },
          );
          final session = auxSession(sftp, nativeCwd);
          final winStatus = statusCmd(canonicalCwd, isWindows: true);
          final winLsFiles = gitCmd(
            canonicalCwd,
            'ls-files -z -co --exclude-standard',
            isWindows: true,
          );
          final winBranch = gitCmd(
            canonicalCwd,
            'rev-parse --abbrev-ref HEAD',
            isWindows: true,
          );
          session.execResults[winStatus] = const ExecOutput(
            stdout: 'C:/Users/Alice/repo\u0000## main\u0000 M README.md\u0000',
            stderr: '',
            exitCode: 0,
          );
          session.execResults[winLsFiles] = const ExecOutput(
            stdout: 'README.md\u0000',
            stderr: '',
            exitCode: 0,
          );
          session.execResults[winBranch] = const ExecOutput(
            stdout: 'main\r\n',
            stderr: '',
            exitCode: 0,
          );
          final controller = _controllerFor(
            session,
            debounce: const Duration(milliseconds: 30),
            platform: 'windows/amd64',
          );
          try {
            unawaited(controller.connect());
            async.flushMicrotasks();
            async.elapse(const Duration(milliseconds: 120));
            async.flushMicrotasks();

            // Live cwd normalized to canonical SFTP form.
            expect(controller.cwd, canonicalCwd);
            expect(sftp.listCalls[canonicalCwd], 1);
            expect(sftp.listCalls[nativeCwd], isNull);

            // All peeks hit under both canonical and native Windows keys.
            final cache = controller.filesCache;
            expect(cache.peekEntries(canonicalCwd)?.entries.single.name, 'README.md');
            expect(cache.peekEntries(nativeCwd)?.entries.single.name, 'README.md');
            expect(cache.peekGitStatus(canonicalCwd)?.repo, canonicalCwd);
            expect(cache.peekGitStatus(nativeCwd)?.repo, canonicalCwd);
            expect(cache.peekDocs(canonicalCwd)?.docs.single.name, 'README.md');
            expect(cache.peekDocs(nativeCwd)?.docs.single.name, 'README.md');
            expect(
              cache.peekFreshEntry('$canonicalCwd/README.md')?.name,
              'README.md',
            );
            expect(
              cache.peekFreshEntry(r'C:\Users\Alice\repo\README.md')?.name,
              'README.md',
            );

            // Subsequent panel loads hit the fresh cache with zero duplicate RPCs.
            final statusBefore = session.commands
                .where((c) => c == winStatus)
                .length;
            final lsFilesBefore = session.commands
                .where((c) => c == winLsFiles)
                .length;
            unawaited(cache.loadEntries(canonicalCwd));
            unawaited(cache.loadGitStatus(canonicalCwd));
            unawaited(cache.loadDocs(canonicalCwd));
            unawaited(cache.isDirectory(nativeCwd));
            async.flushMicrotasks();

            expect(sftp.listCalls[canonicalCwd], 1);
            expect(
              session.commands.where((c) => c == winStatus).length,
              statusBefore,
            );
            expect(
              session.commands.where((c) => c == winLsFiles).length,
              lsFilesBefore,
            );

            // Disallowed UNC paths never touch SFTP or git exec.
            unawaited(cache.prefetch(r'\\server\share'));
            async.flushMicrotasks();
            expect(sftp.listCalls[r'\\server\share'], isNull);
          } finally {
            controller.dispose();
            async.flushMicrotasks();
          }
        });
      },
    );
  });
}

TerminalSessionController _controllerFor(
  ControllableAuxSession session, {
  Duration debounce = const Duration(milliseconds: 1200),
  String platform = '',
}) {
  return TerminalSessionController(
    host: buildHost('files', platform: platform),
    repository: FakeTerminalRepository.immediate(session),
    pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
      Duration(milliseconds: 10),
      cpuWarmupDelay: Duration(seconds: 30),
    ),
    prefetchDebounce: debounce,
  );
}
