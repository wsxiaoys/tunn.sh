import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_file_path_resolver.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';

import '../../support/test_doubles.dart';

SftpEntry _file(String path, String name, {int size = 12}) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.file, size: size);

SftpEntry _dir(String path, String name) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.directory);

void main() {
  group('resolveTerminalFilePath', () {
    test('expands tilde paths via home, normalizes .., and formats displayPath', () async {
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/home/dev': [_dir('/home/dev/docs', 'docs')],
          '/home/dev/docs': [_file('/home/dev/docs/notes.md', 'notes.md')],
        },
      );
      final cache = TerminalFilesCache(
        openSftp: () async => sftp,
        exec: (_) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1),
      );

      final resolved = await resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: '~/other/../docs/./notes.md',
          fromOsc8: false,
          line: 14,
          column: 3,
        ),
        filesCache: cache,
      );

      expect(resolved, isNotNull);
      expect(resolved!.entry.path, '/home/dev/docs/notes.md');
      expect(resolved.displayPath, '~/docs/notes.md');
      expect(resolved.line, 14);
      expect(resolved.column, 3);
      expect(sftp.statCalls, ['/home/dev/docs/notes.md']);
    });

    test('normalizes absolute paths directly without resolving home first', () async {
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/etc': [_file('/etc/hosts', 'hosts')],
        },
      );
      final cache = TerminalFilesCache(
        openSftp: () async => sftp,
        exec: (_) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1),
      );

      final resolved = await resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: '/etc/sub/../hosts',
          fromOsc8: true,
        ),
        filesCache: cache,
      );

      expect(resolved, isNotNull);
      expect(resolved!.entry.path, '/etc/hosts');
      expect(resolved.displayPath, '/etc/hosts');
    });

    test('resolves relative paths from cwd and falls back to cached git repo root', () async {
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/home/dev/repo': [_dir('/home/dev/repo/flutter', 'flutter')],
          '/home/dev/repo/flutter': [
            _file('/home/dev/repo/flutter/pubspec.yaml', 'pubspec.yaml'),
          ],
          '/home/dev/repo/docs': [
            _file('/home/dev/repo/docs/guide.md', 'guide.md'),
          ],
        },
      );
      final cache = TerminalFilesCache(
        openSftp: () async => sftp,
        exec: (_) async => const ExecOutput(
          stdout: '/home/dev/repo\u0000## main\u0000',
          stderr: '',
          exitCode: 0,
        ),
      );
      // Warm home and git status for the subdirectory cwd.
      await cache.resolveHome();
      await cache.loadGitStatus('/home/dev/repo/flutter');

      // 1) Found directly under cwd.
      final inCwd = await resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: './pubspec.yaml',
          fromOsc8: false,
        ),
        filesCache: cache,
        cwd: '/home/dev/repo/flutter',
      );
      expect(inCwd?.entry.path, '/home/dev/repo/flutter/pubspec.yaml');
      expect(inCwd?.displayPath, '~/repo/flutter/pubspec.yaml');

      // 2) Missed under cwd, found via cached repo root.
      sftp.statCalls.clear();
      final inRepo = await resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: 'docs/guide.md',
          fromOsc8: false,
        ),
        filesCache: cache,
        cwd: '/home/dev/repo/flutter',
      );
      expect(inRepo?.entry.path, '/home/dev/repo/docs/guide.md');
      expect(inRepo?.displayPath, '~/repo/docs/guide.md');
      expect(sftp.statCalls, [
        '/home/dev/repo/flutter/docs/guide.md',
        '/home/dev/repo/docs/guide.md',
      ]);
    });

    test('falls back to home for relative paths when cwd is unavailable', () async {
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/home/dev/notes': [_file('/home/dev/notes/todo.md', 'todo.md')],
        },
      );
      final cache = TerminalFilesCache(
        openSftp: () async => sftp,
        exec: (_) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1),
      );

      final resolved = await resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: 'notes/todo.md',
          fromOsc8: false,
        ),
        filesCache: cache,
      );

      expect(resolved?.entry.path, '/home/dev/notes/todo.md');
      expect(resolved?.displayPath, '~/notes/todo.md');
    });

    test('never caches negative stat hits so newly created files are found', () async {
      final tree = <String, List<SftpEntry>>{'/tmp': []};
      final sftp = FakeSftpSession(home: '/home/dev', tree: tree);
      final cache = TerminalFilesCache(
        openSftp: () async => sftp,
        exec: (_) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1),
      );

      final first = await resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: '/tmp/fresh.png',
          fromOsc8: false,
        ),
        filesCache: cache,
      );
      expect(first, isNull);

      tree['/tmp']!.add(_file('/tmp/fresh.png', 'fresh.png'));
      final second = await resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: '/tmp/fresh.png',
          fromOsc8: false,
        ),
        filesCache: cache,
      );
      expect(second?.entry.path, '/tmp/fresh.png');
    });

    test('rejects special files (SftpEntryKind.other) and unresolved symlinks', () async {
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/dev': [
            const SftpEntry(
              name: 'null',
              path: '/dev/null',
              kind: SftpEntryKind.other,
            ),
            const SftpEntry(
              name: 'dangling',
              path: '/dev/dangling',
              kind: SftpEntryKind.symlink,
            ),
          ],
        },
      );
      final cache = TerminalFilesCache(
        openSftp: () async => sftp,
        exec: (_) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1),
      );
      await cache.loadEntries('/dev');

      expect(
        peekResolvedTerminalFilePath(
          target: const TerminalFilePathTarget(
            rawPath: '/dev/null',
            fromOsc8: false,
          ),
          filesCache: cache,
        ),
        isNull,
      );
      expect(
        await resolveTerminalFilePath(
          target: const TerminalFilePathTarget(
            rawPath: '/dev/null',
            fromOsc8: false,
          ),
          filesCache: cache,
        ),
        isNull,
      );
      expect(
        await resolveTerminalFilePath(
          target: const TerminalFilePathTarget(
            rawPath: '/dev/dangling',
            fromOsc8: false,
          ),
          filesCache: cache,
        ),
        isNull,
      );
    });

    test('uses 0-RTT positive browse cache hit with zero stat calls and still stats misses', () async {
      final tree = <String, List<SftpEntry>>{
        '/home/dev/docs': [_file('/home/dev/docs/guide.md', 'guide.md')],
      };
      final sftp = FakeSftpSession(home: '/home/dev', tree: tree);
      final cache = TerminalFilesCache(
        openSftp: () async => sftp,
        exec: (_) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1),
      );
      await cache.resolveHome();
      await cache.loadEntries('/home/dev/docs');
      sftp.statCalls.clear();

      // Positive cache hit -> 0 stat calls!
      final peeked = peekResolvedTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: '~/docs/guide.md',
          fromOsc8: false,
        ),
        filesCache: cache,
      );
      expect(peeked?.entry.path, '/home/dev/docs/guide.md');
      expect(peeked?.displayPath, '~/docs/guide.md');

      final resolved = await resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: '~/docs/guide.md',
          fromOsc8: false,
        ),
        filesCache: cache,
      );
      expect(resolved?.entry.path, '/home/dev/docs/guide.md');
      expect(sftp.statCalls, isEmpty);

      // Negative cache miss (file created after directory was cached) still
      // falls through to stat and finds the new file.
      tree['/home/dev/docs']!.add(_file('/home/dev/docs/new.md', 'new.md'));
      final created = await resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: '~/docs/new.md',
          fromOsc8: false,
        ),
        filesCache: cache,
      );
      expect(created?.entry.path, '/home/dev/docs/new.md');
      expect(sftp.statCalls, ['/home/dev/docs/new.md']);
    });

    test('dispatches cwd and repo candidate stat calls in parallel and prefers cwd', () async {
      final cwdCompleter = Completer<SftpEntry?>();
      final repoCompleter = Completer<SftpEntry?>();
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: const {},
        onStat: (path) {
          if (path == '/home/dev/repo/flutter/docs/guide.md') {
            return cwdCompleter.future;
          }
          if (path == '/home/dev/repo/docs/guide.md') {
            return repoCompleter.future;
          }
          return Future.value();
        },
      );
      final cache = TerminalFilesCache(
        openSftp: () async => sftp,
        exec: (_) async => const ExecOutput(
          stdout: '/home/dev/repo\u0000## main\u0000',
          stderr: '',
          exitCode: 0,
        ),
      );
      await cache.resolveHome();
      await cache.loadGitStatus('/home/dev/repo/flutter');
      sftp.statCalls.clear();

      final future = resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: 'docs/guide.md',
          fromOsc8: false,
        ),
        filesCache: cache,
        cwd: '/home/dev/repo/flutter',
      );
      // Wait a microtask so sharedSftp() resolves and stat() calls launch.
      await Future<void>.delayed(Duration.zero);

      // Both candidates must already be in flight concurrently!
      expect(sftp.statCalls, [
        '/home/dev/repo/flutter/docs/guide.md',
        '/home/dev/repo/docs/guide.md',
      ]);

      // Even if repo completes first, cwd still wins because it has higher priority.
      repoCompleter.complete(_file('/home/dev/repo/docs/guide.md', 'guide.md'));
      cwdCompleter.complete(
        _file('/home/dev/repo/flutter/docs/guide.md', 'guide.md'),
      );
      final resolved = await future;
      expect(resolved?.entry.path, '/home/dev/repo/flutter/docs/guide.md');
    });

    test('cached repo hit does not shadow uncached cwd file', () async {
      final tree = <String, List<SftpEntry>>{
        '/home/dev/repo/docs': [_file('/home/dev/repo/docs/guide.md', 'guide.md')],
        '/home/dev/repo/flutter/docs': [
          _file('/home/dev/repo/flutter/docs/guide.md', 'guide.md'),
        ],
      };
      final sftp = FakeSftpSession(home: '/home/dev', tree: tree);
      final cache = TerminalFilesCache(
        openSftp: () async => sftp,
        exec: (_) async => const ExecOutput(
          stdout: '/home/dev/repo\u0000## main\u0000',
          stderr: '',
          exitCode: 0,
        ),
      );
      await cache.resolveHome();
      await cache.loadGitStatus('/home/dev/repo/flutter');
      // Only cache the repo-root docs folder; leave cwd's docs folder uncached.
      await cache.loadEntries('/home/dev/repo/docs');
      sftp.statCalls.clear();

      // Synchronous peek must NOT return the lower-priority cached repo hit.
      expect(
        peekResolvedTerminalFilePath(
          target: const TerminalFilePathTarget(
            rawPath: 'docs/guide.md',
            fromOsc8: false,
          ),
          filesCache: cache,
          cwd: '/home/dev/repo/flutter',
        ),
        isNull,
      );

      // Async resolution stats cwd (reusing cached repo without re-stating it)
      // and returns cwd's file.
      final resolved = await resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: 'docs/guide.md',
          fromOsc8: false,
        ),
        filesCache: cache,
        cwd: '/home/dev/repo/flutter',
      );
      expect(resolved?.entry.path, '/home/dev/repo/flutter/docs/guide.md');
      expect(sftp.statCalls, ['/home/dev/repo/flutter/docs/guide.md']);

      // When cwd's file does not exist, it falls back to the cached repo hit
      // without issuing a second stat for the cached repo path.
      tree.remove('/home/dev/repo/flutter/docs');
      sftp.statCalls.clear();
      final fallback = await resolveTerminalFilePath(
        target: const TerminalFilePathTarget(
          rawPath: 'docs/guide.md',
          fromOsc8: false,
        ),
        filesCache: cache,
        cwd: '/home/dev/repo/flutter',
      );
      expect(fallback?.entry.path, '/home/dev/repo/docs/guide.md');
      expect(sftp.statCalls, ['/home/dev/repo/flutter/docs/guide.md']);
    });

    test('round-trips an extracted tilde-relative upload token to the absolute file', () async {
      const uploadDir = '/home/dev/.cache/tunn.sh/uploads/2026-12-10';
      const uploadAbsPath = '$uploadDir/IMG_6340.png';
      const inserted = '~/.cache/tunn.sh/uploads/2026-12-10/IMG_6340.png';
      final target = extractPlainTextFilePathAt('see $inserted now', 14);
      expect(
        target,
        const TerminalFilePathTarget(rawPath: inserted, fromOsc8: false),
      );

      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          uploadDir: [_file(uploadAbsPath, 'IMG_6340.png')],
        },
      );
      final cache = TerminalFilesCache(
        openSftp: () async => sftp,
        exec: (_) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1),
      );

      final resolved = await resolveTerminalFilePath(
        target: target!,
        filesCache: cache,
      );

      expect(resolved, isNotNull);
      expect(resolved!.entry.path, uploadAbsPath);
      expect(resolved.displayPath, inserted);
    });
  });
}
