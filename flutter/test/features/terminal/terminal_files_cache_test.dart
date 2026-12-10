import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import '../../support/test_doubles.dart';

const String _cwd = '/home/u/project';

SftpEntry _file(String path, String name) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.file);

/// A session double whose cwd, commands and SFTP session the test controls.
class _FakeAuxSession implements SshTerminalSession, SshSessionAux {
  _FakeAuxSession(this.sftp);

  final _FakeSftp sftp;
  String? cwdValue;
  final Map<String, ExecOutput> execResults = {};
  final List<String> commands = <String>[];
  final Completer<void> _done = Completer<void>();

  @override
  Stream<List<int>> get stdout => const Stream.empty();

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => !_done.isCompleted;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> send(List<int> data) async {}

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> close() async {
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  Future<TermState?> fetchState() async => TermState(cwd: cwdValue ?? '');

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async => null;

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async {
    commands.add(command);
    return execResults[command] ??
        const ExecOutput(stdout: '', stderr: '', exitCode: 1);
  }

  @override
  Future<SftpSession> openSftp() async => sftp;

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  void resetCtrlBackoff() {}
}

class _FakeSftp implements SftpSession {
  _FakeSftp({required this.home, required this.tree});

  final String home;
  final Map<String, List<SftpEntry>> tree;
  final Map<String, int> listCalls = {};
  int resolveCalls = 0;
  int closeCount = 0;
  bool failList = false;

  @override
  Future<List<SftpEntry>> list(String path) async {
    listCalls[path] = (listCalls[path] ?? 0) + 1;
    if (failList) {
      throw StateError('list failed: $path');
    }
    final entries = tree[path];
    if (entries == null) {
      throw StateError('No such directory: $path');
    }
    return List.of(entries);
  }

  @override
  Future<SftpEntry?> stat(String path) async {
    if (tree.containsKey(path)) {
      return SftpEntry(
        name: path == '/' ? '/' : path.split('/').last,
        path: path,
        kind: SftpEntryKind.directory,
      );
    }
    for (final entries in tree.values) {
      for (final entry in entries) {
        if (entry.path == path) {
          return entry;
        }
      }
    }
    return null;
  }

  @override
  Future<String> resolve(String path) async {
    resolveCalls += 1;
    return path == '.' ? home : path;
  }

  @override
  Future<Uint8List> read(
    String path, {
    void Function(int bytesRead, int? total)? onProgress,
  }) async {
    return Uint8List(0);
  }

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
  Future<void> rename(String from, String to) async {}

  @override
  Future<void> delete(SftpEntry entry) async {}

  @override
  Future<void> close() async {
    closeCount += 1;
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
          _cwd: [_file('$_cwd/a.md', 'a.md')],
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
      'reset prevents stale in-flight openSftp, loadEntries, and loadGitStatus from polluting cache',
      () async {
        final staleSftpGate = Completer<SftpSession>();
        final staleExecGate = Completer<ExecOutput>();
        final freshSftp = _FakeSftp(
          home: '/home/fresh',
          tree: {
            _cwd: [_file('$_cwd/fresh.txt', 'fresh.txt')],
          },
        );
        final staleSftp = _FakeSftp(
          home: '/home/stale',
          tree: {
            _cwd: [_file('$_cwd/stale.txt', 'stale.txt')],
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
          sub: [_file('$sub/local.md', 'local.md')],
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
            _file('$root/a.md', 'a.md'),
            _file('$root/b.txt', 'b.txt'),
            const SftpEntry(
              name: 'deep',
              path: '$root/deep',
              kind: SftpEntryKind.directory,
            ),
          ],
          '$root/deep': [_file('$root/deep/c.markdown', 'c.markdown')],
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
            _file('$root/README.md', 'README.md'),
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
          '$root/Desktop': [_file('$root/Desktop/desk.md', 'desk.md')],
          '$root/Documents': [_file('$root/Documents/doc.md', 'doc.md')],
          '$root/Downloads': [_file('$root/Downloads/dl.md', 'dl.md')],
          '$root/notes': [_file('$root/notes/ok.md', 'ok.md')],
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
              _file('$root/README.md', 'README.md'),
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
            '$root/Desktop': [_file('$root/Desktop/desk.md', 'desk.md')],
            '$root/Documents': [_file('$root/Documents/doc.md', 'doc.md')],
            '$root/Downloads': [_file('$root/Downloads/dl.md', 'dl.md')],
            '$root/notes': [_file('$root/notes/ok.md', 'ok.md')],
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

  group('TerminalSessionController prefetch', () {
    test('a cwd change triggers a debounced prefetch', () async {
      final sftp = _FakeSftp(home: '/home/u', tree: {'/repo': []});
      final session = _FakeAuxSession(sftp)..cwdValue = '/repo';
      session.execResults[statusCmd('/repo')] = const ExecOutput(
        stdout: '/repo\u0000## main\u0000',
        stderr: '',
        exitCode: 0,
      );
      final controller = _controllerFor(
        session,
        debounce: const Duration(milliseconds: 30),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(const Duration(milliseconds: 120));

      expect(controller.cwd, '/repo');
      expect(
        session.commands.where((c) => c == statusCmd('/repo')),
        hasLength(1),
      );
      expect(sftp.listCalls['/repo'], isNotNull);
    });

    test('rapid cwd changes debounce to the final folder', () async {
      final sftp = _FakeSftp(home: '/home/u', tree: {'/a': [], '/b': []});
      final session = _FakeAuxSession(sftp)..cwdValue = '/a';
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
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(const Duration(milliseconds: 20));
      session.cwdValue = '/b';
      await Future<void>.delayed(const Duration(milliseconds: 20));
      await Future<void>.delayed(const Duration(milliseconds: 140));

      expect(session.commands.contains(statusCmd('/a')), isFalse);
      expect(session.commands.contains(statusCmd('/b')), isTrue);
    });

    test('disconnect closes the shared sftp and clears the cache', () async {
      final sftp = _FakeSftp(home: '/home/u', tree: {'/repo': []});
      final session = _FakeAuxSession(sftp)..cwdValue = '/repo';
      session.execResults[statusCmd('/repo')] = const ExecOutput(
        stdout: '/repo\u0000## main\u0000',
        stderr: '',
        exitCode: 0,
      );
      final controller = _controllerFor(
        session,
        debounce: const Duration(milliseconds: 20),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(const Duration(milliseconds: 80));
      expect(controller.filesCache.peekGitStatus('/repo'), isNotNull);
      expect(sftp.closeCount, 0);

      await controller.disconnect();
      expect(sftp.closeCount, 1);
      expect(controller.filesCache.peekGitStatus('/repo'), isNull);
      expect(controller.filesCache.peekEntries('/repo'), isNull);
    });

    test('a pending prefetch is dropped on disconnect', () async {
      final sftp = _FakeSftp(home: '/home/u', tree: {'/repo': []});
      final session = _FakeAuxSession(sftp)..cwdValue = '/repo';
      session.execResults[statusCmd('/repo')] = const ExecOutput(
        stdout: '/repo\u0000## main\u0000',
        stderr: '',
        exitCode: 0,
      );
      final controller = _controllerFor(
        session,
        debounce: const Duration(milliseconds: 60),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(const Duration(milliseconds: 20));
      await controller.disconnect();
      await Future<void>.delayed(const Duration(milliseconds: 120));

      expect(session.commands.contains(statusCmd('/repo')), isFalse);
    });
  });
}

TerminalSessionController _controllerFor(
  _FakeAuxSession session, {
  Duration debounce = const Duration(milliseconds: 1200),
}) {
  return TerminalSessionController(
    host: buildHost('files'),
    repository: ImmediateTerminalRepository(session),
    statePollInterval: const Duration(milliseconds: 10),
    cpuWarmupDelay: const Duration(seconds: 30),
    prefetchDebounce: debounce,
  );
}
