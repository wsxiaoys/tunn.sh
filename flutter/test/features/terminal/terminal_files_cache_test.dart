import 'dart:async';
import 'dart:io';
import 'dart:typed_data';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/tunn_ssh_exception.dart';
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
        expect(cache.peekSftp, isNotNull);
        expect(await cache.sharedSftp(), same(cache.peekSftp));
        expect(await cache.peekSftp!.resolve('.'), '/home/fresh');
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

  group('TerminalFilesCache dead-channel self-healing', () {
    test(
      'evicts dead shared SFTP channel on session_closed and heals stat, loadEntries, isDirectory, loadDocs, and direct sharedSftp ops on 1st retry',
      () async {
        const filePath = '/home/u/project/brief.md';
        final tree = <String, List<SftpEntry>>{
          '/home/u': [sftpDir('/home/u/project', 'project')],
          '/home/u/project': [
            sftpFile(filePath, 'brief.md'),
            sftpDir('/home/u/project/sub', 'sub'),
          ],
          '/home/u/project/sub': [
            sftpFile('/home/u/project/sub/doc.md', 'doc.md'),
          ],
        };
        final files = <String, Uint8List>{
          filePath: Uint8List.fromList([72, 105]),
        };

        final deadSftp = _KillableSftp(
          home: '/home/u',
          tree: tree,
          files: files,
          closeThrows: true,
        );
        final freshSftp = _KillableSftp(
          home: '/home/u',
          tree: tree,
          files: files,
        );

        var opens = 0;
        final cache = TerminalFilesCache(
          openSftp: () async {
            opens += 1;
            return opens == 1 ? deadSftp : freshSftp;
          },
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
          browseTtl: Duration.zero,
          docsTtl: Duration.zero,
        );

        // Warm home + stat on sftp1.
        expect(await cache.resolveHome(), '/home/u');
        expect((await cache.stat(filePath))?.name, 'brief.md');
        final proxyBefore = cache.peekSftp;
        expect(proxyBefore, isNotNull);
        expect(opens, 1);

        // Simulate server-side 30s SFTP disconnect grace abort while SSH stays live.
        deadSftp.kill();

        // 1) stat() heals automatically on the first call, preserving _home.
        final statEntry = await cache.stat(filePath);
        expect(statEntry?.path, filePath);
        expect(opens, 2);
        expect(deadSftp.closeCount, 1);
        expect(cache.peekHome, '/home/u');
        expect(deadSftp.resolveCalls, 1);
        expect(freshSftp.resolveCalls, 0);
        // Same generation proxy stays valid for consumers holding peekSftp.
        expect(cache.peekSftp, same(proxyBefore));

        // 2) Verify loadEntries, isDirectory, loadDocs, and direct proxy ops
        // (read, makeDirectory, rename, delete) each heal cleanly.
        final sftp3 = _KillableSftp(home: '/home/u', tree: tree, files: files);
        final sftp4 = _KillableSftp(home: '/home/u', tree: tree, files: files);
        final sftp5 = _KillableSftp(home: '/home/u', tree: tree, files: files);
        final sftp6 = _KillableSftp(home: '/home/u', tree: tree, files: files);
        final sessions = <SftpSession>[
          deadSftp,
          freshSftp,
          sftp3,
          sftp4,
          sftp5,
          sftp6,
        ];
        var seq = 0;
        final cache2 = TerminalFilesCache(
          openSftp: () async => sessions[seq++],
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
          browseTtl: Duration.zero,
          docsTtl: Duration.zero,
        );

        deadSftp.revive();
        expect(await cache2.resolveHome(), '/home/u');
        final directSftp = await cache2.sharedSftp();

        // Kill sftp1 -> loadEntries heals to sftp2 (freshSftp).
        deadSftp.kill();
        final listed = await cache2.loadEntries('/home/u/project');
        expect(listed.entries.map((e) => e.name), contains('brief.md'));
        expect(seq, 2);

        // Kill sftp2 -> isDirectory heals to sftp3.
        freshSftp.kill();
        expect(await cache2.isDirectory('/home/u/project/sub'), isTrue);
        expect(seq, 3);

        // Kill sftp3 -> loadDocs (non-git walk) heals to sftp4.
        sftp3.kill();
        final docs = await cache2.loadDocs('/home/u/project');
        expect(
          docs.docs.map((d) => d.path),
          ['/home/u/project/brief.md', '/home/u/project/sub/doc.md'],
        );
        expect(seq, 4);

        // Kill sftp4 -> direct sharedSftp().read() heals to sftp5.
        sftp4.kill();
        final bytes = await directSftp.read(filePath);
        expect(bytes, [72, 105]);
        expect(seq, 5);

        // Kill sftp5 -> direct makeDirectory / rename / delete heal to sftp6.
        sftp5.kill();
        await directSftp.makeDirectory('/home/u/project/newdir');
        await directSftp.rename(
          '/home/u/project/newdir',
          '/home/u/project/moved',
        );
        await directSftp.delete(sftpDir('/home/u/project/moved', 'moved'));
        expect(sftp6.madeDirectories, ['/home/u/project/newdir']);
        expect(sftp6.deletedPaths, ['/home/u/project/moved']);
        expect(seq, 6);
      },
    );

    test('heals dead cached SFTP during resolveHome on 1st retry', () async {
      final sftp1 = _KillableSftp(home: '/home/u', tree: const {});
      final sftp2 = _KillableSftp(home: '/home/u', tree: const {});
      var opens = 0;
      final cache = TerminalFilesCache(
        openSftp: () async {
          opens += 1;
          return opens == 1 ? sftp1 : sftp2;
        },
        exec: (_) async =>
            const ExecOutput(stdout: '', stderr: '', exitCode: 1),
      );

      // Open raw sftp1 without resolving home yet, then kill sftp1.
      await cache.sharedSftp();
      expect(opens, 1);
      sftp1.kill();

      expect(await cache.resolveHome(), '/home/u');
      expect(opens, 2);
      expect(sftp1.closeCount, 1);
      expect(sftp2.resolveCalls, 1);
    });

    test(
      'concurrent callers hitting a dead SFTP share ONE reopened channel and late errors never clobber fresh handle',
      () async {
        const fileA = '/home/u/project/a.txt';
        const fileB = '/home/u/project/b.txt';
        final tree = <String, List<SftpEntry>>{
          '/home/u/project': [
            sftpFile(fileA, 'a.txt'),
            sftpFile(fileB, 'b.txt'),
          ],
        };
        final files = <String, Uint8List>{
          fileA: Uint8List.fromList([1, 2, 3]),
          fileB: Uint8List.fromList([4, 5, 6]),
        };

        final lateStatGate = Completer<SftpEntry?>();
        final sftp1StatGate = Completer<SftpEntry?>();
        final sftp1ListGate = Completer<List<SftpEntry>>();
        final sftp1ReadGate = Completer<Uint8List>();
        final reopenGate = Completer<SftpSession>();

        final sftp1 = _KillableSftp(
          home: '/home/u',
          tree: tree,
          files: files,
          customOnStat: (path) {
            if (path == fileA) return sftp1StatGate.future;
            if (path == fileB) return lateStatGate.future;
            return Future.value();
          },
          customOnList: (_) => sftp1ListGate.future,
          customOnRead: (_, {maxBytes, onProgress}) => sftp1ReadGate.future,
        );
        final sftp2 = _KillableSftp(home: '/home/u', tree: tree, files: files);

        var opens = 0;
        final cache = TerminalFilesCache(
          openSftp: () {
            opens += 1;
            if (opens == 1) return Future.value(sftp1);
            return reopenGate.future;
          },
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
        );

        // Warm sftp1.
        final directSftp = await cache.sharedSftp();
        expect(opens, 1);

        // Launch 4 concurrent operations that all acquire dead sftp1.
        final statAFuture = cache.stat(fileA);
        final listFuture = cache.loadEntries('/home/u/project');
        final readFuture = directSftp.read(fileA);
        final lateStatBFuture = cache.stat(fileB);

        // First 3 fail concurrently with session_closed while reopen is pending.
        const deadErr = TunnSshException(
          code: 'session_closed',
          message: 'sftp aborted',
        );
        sftp1StatGate.completeError(deadErr);
        sftp1ListGate.completeError(deadErr);
        sftp1ReadGate.completeError(deadErr);
        await Future<void>.microtask(() {});

        // Only ONE reopen was started and sftp1 was closed once.
        expect(opens, 2);
        expect(sftp1.closeCount, 1);

        // Complete the single reopen -> all 3 retry on sftp2 and succeed.
        reopenGate.complete(sftp2);
        final (statA, entries, bytes) = await (
          statAFuture,
          listFuture,
          readFuture,
        ).wait;
        expect(statA?.path, fileA);
        expect(entries.entries.map((e) => e.name), ['a.txt', 'b.txt']);
        expect(bytes, [1, 2, 3]);
        expect(opens, 2);

        // Late 4th caller on sftp1 fails AFTER sftp2 is already active.
        // It must NOT evict or close sftp2, and must retry on sftp2 cleanly.
        lateStatGate.completeError(deadErr);
        final statB = await lateStatBFuture;
        expect(statB?.path, fileB);
        expect(opens, 2);
        expect(sftp1.closeCount, 1);
        expect(sftp2.closeCount, 0);

        // Direct eviction of stale sftp1 must be a no-op now that sftp2 is active.
        cache.evictDeadSftp(sftp1);
        expect(sftp2.closeCount, 0);
        expect(cache.peekSftp, isNotNull);
      },
    );

    test(
      'propagates reopen failure and retry failure cleanly without infinite recursion or caching dead handle',
      () async {
        // Case 1: reopen itself fails.
        final sftp1 = _KillableSftp(home: '/home/u', tree: const {});
        var opens = 0;
        final cache1 = TerminalFilesCache(
          openSftp: () async {
            opens += 1;
            if (opens == 1) return sftp1;
            throw const AppFailure('Not connected to a node.');
          },
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
        );
        await cache1.sharedSftp();
        sftp1.kill();

        await expectLater(
          cache1.stat('/home/u/a.txt'),
          throwsA(
            isA<AppFailure>().having(
              (e) => e.message,
              'message',
              'Not connected to a node.',
            ),
          ),
        );
        expect(opens, 2);
        expect(sftp1.closeCount, 1);
        expect(cache1.peekSftp, isNull);

        // Case 2: reopen succeeds with sftpB, but retry also throws session_closed.
        final sftpA = _KillableSftp(home: '/home/u', tree: const {});
        final sftpB = _KillableSftp(home: '/home/u', tree: const {})..kill();
        var opens2 = 0;
        final cache2 = TerminalFilesCache(
          openSftp: () async {
            opens2 += 1;
            return opens2 == 1 ? sftpA : sftpB;
          },
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
        );
        await cache2.sharedSftp();
        sftpA.kill();

        await expectLater(
          cache2.stat('/home/u/a.txt'),
          throwsA(
            isA<TunnSshException>().having(
              (e) => e.code,
              'code',
              'session_closed',
            ),
          ),
        );
        expect(opens2, 2);
        expect(sftpA.closeCount, 1);
        expect(sftpB.closeCount, 1);
        expect(cache2.peekSftp, isNull);

        // Case 3: loadDocs does not swallow unrecoverable dead-channel failure into an empty cache.
        final sftpC = _KillableSftp(home: '/home/u', tree: const {})..kill();
        final sftpD = _KillableSftp(home: '/home/u', tree: const {})..kill();
        var opens3 = 0;
        final cache3 = TerminalFilesCache(
          openSftp: () async {
            opens3 += 1;
            return opens3 == 1 ? sftpC : sftpD;
          },
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
        );
        await expectLater(
          cache3.loadDocs('/home/u'),
          throwsA(
            isA<TunnSshException>().having(
              (e) => e.code,
              'code',
              'session_closed',
            ),
          ),
        );
        expect(cache3.peekDocs('/home/u'), isNull);
        expect(cache3.peekSftp, isNull);
        expect(opens3, 2);
      },
    );

    test(
      'non-recoverable errors (no_such_file, permission_denied, timeout) never close healthy SFTP or retry',
      () async {
        const filePath = '/home/u/project/ok.txt';
        final sftp = _KillableSftp(
          home: '/home/u',
          tree: {
            '/home/u/project': [sftpFile(filePath, 'ok.txt')],
          },
          files: {
            filePath: Uint8List.fromList([9, 8, 7]),
          },
        );
        var opens = 0;
        final cache = TerminalFilesCache(
          openSftp: () async {
            opens += 1;
            return sftp;
          },
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
        );

        final direct = await cache.sharedSftp();
        expect(opens, 1);

        for (final code in ['no_such_file', 'permission_denied', 'timeout']) {
          sftp.nextError = TunnSshException(code: code, message: 'err:$code');
          await expectLater(
            cache.stat(filePath),
            throwsA(
              isA<TunnSshException>().having((e) => e.code, 'code', code),
            ),
          );
          sftp.nextError = TunnSshException(code: code, message: 'err:$code');
          await expectLater(
            cache.loadEntries('/home/u/project'),
            throwsA(
              isA<TunnSshException>().having((e) => e.code, 'code', code),
            ),
          );
          sftp.nextError = TunnSshException(code: code, message: 'err:$code');
          await expectLater(
            direct.read(filePath),
            throwsA(
              isA<TunnSshException>().having((e) => e.code, 'code', code),
            ),
          );
        }

        // Healthy channel was never closed or reopened.
        expect(opens, 1);
        expect(sftp.closeCount, 0);
        expect(cache.peekSftp, isNotNull);
        expect((await cache.stat(filePath))?.name, 'ok.txt');
        expect(opens, 1);
      },
    );

    test(
      'streaming transfers retry only before bytes are committed or stream is consumed, and always evict dead handle',
      () async {
        final tempDir = Directory.systemTemp.createTempSync('tunn_sftp_heal_');
        addTearDown(() => tempDir.deleteSync(recursive: true));
        final dlPath = '${tempDir.path}/dl.bin';
        final ulPath = '${tempDir.path}/ul.bin';
        File(ulPath).writeAsBytesSync([10, 20, 30]);

        // 1) readToFile: fails before bytes committed -> heals and succeeds on 1st call.
        final r1 = _KillableSftp(
          home: '/home/u',
          files: {'/remote.bin': Uint8List.fromList([1, 2, 3, 4])},
        )..kill();
        final r2 = _KillableSftp(
          home: '/home/u',
          files: {'/remote.bin': Uint8List.fromList([1, 2, 3, 4])},
        );
        var rOpens = 0;
        final rCache = TerminalFilesCache(
          openSftp: () async => (++rOpens == 1) ? r1 : r2,
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
        );
        final rProxy = await rCache.sharedSftp();
        final downloaded = await rProxy.readToFile('/remote.bin', dlPath);
        expect(downloaded, 4);
        expect(rOpens, 2);
        expect(r1.closeCount, 1);

        // 2) readToFile: fails AFTER bytes committed -> does NOT retry, DOES evict dead handle.
        final midDead = _KillableSftp(
          home: '/home/u',
          files: {'/remote.bin': Uint8List.fromList([5, 6])},
          failReadToFileAfterProgress: true,
        );
        final midFresh = _KillableSftp(
          home: '/home/u',
          files: {'/remote.bin': Uint8List.fromList([5, 6])},
        );
        var midOpens = 0;
        final midCache = TerminalFilesCache(
          openSftp: () async => (++midOpens == 1) ? midDead : midFresh,
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
        );
        final midProxy = await midCache.sharedSftp();
        await expectLater(
          midProxy.readToFile('/remote.bin', dlPath),
          throwsA(
            isA<TunnSshException>().having(
              (e) => e.code,
              'code',
              'session_closed',
            ),
          ),
        );
        expect(midOpens, 1);
        expect(midDead.closeCount, 1);
        expect(midCache.peekSftp, isNull);
        // Next call starts cleanly on fresh handle.
        expect(await midProxy.readToFile('/remote.bin', dlPath), 2);
        expect(midOpens, 2);

        // 3) writeFile: fails before bytes committed -> heals and succeeds.
        final wf1 = _KillableUploadSftp(home: '/home/u')..kill();
        final wf2 = _KillableUploadSftp(home: '/home/u');
        var wfOpens = 0;
        final wfCache = TerminalFilesCache(
          openSftp: () async => (++wfOpens == 1) ? wf1 : wf2,
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
        );
        final wfProxy =
            await wfCache.sharedSftp() as LocalFileUploadSftpSession;
        await wfProxy.writeFile('/remote_ul.bin', ulPath, 3);
        expect(wfOpens, 2);
        expect(wf1.closeCount, 1);
        expect(wf2.uploadedFiles['/remote_ul.bin'], ulPath);

        // 4) write(Stream): fails before listening -> heals and succeeds;
        // fails AFTER listening -> evicts dead handle without double-listening.
        final w1 = _KillableSftp(home: '/home/u')..kill();
        final w2 = _KillableSftp(home: '/home/u');
        final w3 = _KillableSftp(home: '/home/u')
          ..failWriteAfterConsuming = true;
        final w4 = _KillableSftp(home: '/home/u');
        final wSessions = [w1, w2, w3, w4];
        var wOpens = 0;
        final wCache = TerminalFilesCache(
          openSftp: () async => wSessions[wOpens++],
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
        );
        final wProxy = await wCache.sharedSftp();
        await wProxy.write(
          '/stream1.bin',
          Stream.value(Uint8List.fromList([7, 8])),
          2,
        );
        expect(wOpens, 2);
        expect(w2.writtenFiles['/stream1.bin'], [7, 8]);

        // Evict w2 so next write uses w3 (which drains stream then throws session_closed).
        wCache.evictDeadSftp(w2);
        await expectLater(
          wProxy.write(
            '/stream2.bin',
            Stream.value(Uint8List.fromList([9, 10])),
            2,
          ),
          throwsA(
            isA<TunnSshException>().having(
              (e) => e.code,
              'code',
              'session_closed',
            ),
          ),
        );
        expect(wOpens, 3);
        expect(w3.closeCount, 1);
        expect(wCache.peekSftp, isNull);
        // Subsequent write opens w4 cleanly.
        await wProxy.write(
          '/stream2.bin',
          Stream.value(Uint8List.fromList([9, 10])),
          2,
        );
        expect(wOpens, 4);
        expect(w4.writtenFiles['/stream2.bin'], [9, 10]);
      },
    );

    test(
      'reset prevents stale generation proxy or in-flight dead-channel error from reopening SFTP',
      () async {
        final statGate = Completer<SftpEntry?>();
        final sftp1 = _KillableSftp(
          home: '/home/u',
          tree: const {},
          customOnStat: (_) => statGate.future,
        );
        final sftp2 = _KillableSftp(home: '/home/u', tree: const {});
        var opens = 0;
        final cache = TerminalFilesCache(
          openSftp: () async {
            opens += 1;
            return opens == 1 ? sftp1 : sftp2;
          },
          exec: (_) async =>
              const ExecOutput(stdout: '', stderr: '', exitCode: 1),
        );

        final oldProxy = await cache.sharedSftp();
        final inFlight = cache.stat('/home/u/a.txt');
        await Future<void>.microtask(() {});

        await cache.reset();
        expect(cache.peekSftp, isNull);

        // Complete the old in-flight stat with session_closed after reset().
        statGate.completeError(
          const TunnSshException(code: 'session_closed', message: 'reset'),
        );
        await expectLater(
          inFlight,
          throwsA(
            isA<TunnSshException>().having(
              (e) => e.code,
              'code',
              'session_closed',
            ),
          ),
        );
        // Must NOT have reopened SFTP after reset.
        expect(opens, 1);

        // Calling through the old-generation proxy also fails without reopening.
        await expectLater(
          oldProxy.stat('/home/u/a.txt'),
          throwsA(
            isA<TunnSshException>().having(
              (e) => e.code,
              'code',
              'session_closed',
            ),
          ),
        );
        expect(opens, 1);
      },
    );
  });
}

class _KillableSftp extends FakeSftpSession {
  _KillableSftp({
    required super.home,
    super.tree,
    super.files,
    this.closeThrows = false,
    this.customOnStat,
    this.customOnList,
    this.customOnRead,
    this.failReadToFileAfterProgress = false,
  });

  final bool closeThrows;
  final Future<SftpEntry?> Function(String path)? customOnStat;
  final Future<List<SftpEntry>> Function(String path)? customOnList;
  final Future<Uint8List> Function(
    String path, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
  })? customOnRead;
  final bool failReadToFileAfterProgress;
  bool failWriteAfterConsuming = false;

  bool _dead = false;
  Object? nextError;
  int resolveCalls = 0;

  void kill() => _dead = true;
  void revive() => _dead = false;

  void _checkAlive() {
    final err = nextError;
    if (err != null) {
      nextError = null;
      throw err;
    }
    if (_dead) {
      throw const TunnSshException(
        code: 'session_closed',
        message: 'SFTP subsystem channel closed',
      );
    }
  }

  @override
  Future<SftpEntry?> stat(String path) async {
    _checkAlive();
    if (customOnStat != null) return customOnStat!(path);
    return super.stat(path);
  }

  @override
  Future<List<SftpEntry>> list(String path) async {
    _checkAlive();
    if (customOnList != null) return customOnList!(path);
    return super.list(path);
  }

  @override
  Future<String> resolve(String path) async {
    _checkAlive();
    resolveCalls += 1;
    return super.resolve(path);
  }

  @override
  Future<Uint8List> read(
    String path, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
  }) async {
    _checkAlive();
    if (customOnRead != null) {
      return customOnRead!(path, maxBytes: maxBytes, onProgress: onProgress);
    }
    return super.read(path, maxBytes: maxBytes, onProgress: onProgress);
  }

  @override
  Future<int> readToFile(
    String path,
    String localPath, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
    Future<void>? cancel,
  }) async {
    if (failReadToFileAfterProgress) {
      onProgress?.call(1, 2);
      throw const TunnSshException(
        code: 'session_closed',
        message: 'dropped mid-transfer',
      );
    }
    _checkAlive();
    return super.readToFile(
      path,
      localPath,
      maxBytes: maxBytes,
      onProgress: onProgress,
      cancel: cancel,
    );
  }

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {
    if (failWriteAfterConsuming) {
      await for (final _ in data) {}
      throw const TunnSshException(
        code: 'session_closed',
        message: 'dropped after draining stream',
      );
    }
    _checkAlive();
    return super.write(path, data, length, onProgress: onProgress);
  }

  @override
  Future<void> makeDirectory(String path) async {
    _checkAlive();
    return super.makeDirectory(path);
  }

  @override
  Future<void> rename(String from, String to) async {
    _checkAlive();
    return super.rename(from, to);
  }

  @override
  Future<void> delete(SftpEntry entry) async {
    _checkAlive();
    return super.delete(entry);
  }

  @override
  Future<void> close() async {
    closeCount += 1;
    if (closeThrows) {
      throw StateError('already closed');
    }
  }
}

class _KillableUploadSftp extends _KillableSftp
    implements LocalFileUploadSftpSession {
  _KillableUploadSftp({required super.home});

  final Map<String, String> uploadedFiles = {};

  @override
  Future<void> writeFile(
    String path,
    String localPath,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {
    _checkAlive();
    uploadedFiles[path] = localPath;
    onProgress?.call(length);
  }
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
