import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';

void main() {
  group('fishShortenPath', () {
    test('handles empty, whitespace, root, and home', () {
      expect(fishShortenPath(''), '');
      expect(fishShortenPath('   '), '');
      expect(fishShortenPath('/'), '/');
      expect(fishShortenPath('///'), '/');
      expect(fishShortenPath('~'), '~');
      expect(fishShortenPath('~/'), '~');
      expect(fishShortenPath('~///'), '~');
    });

    test('always abbreviates intermediate segments including short paths', () {
      expect(fishShortenPath('~/Projects/tunn.sh'), '~/P/tunn.sh');
      expect(fishShortenPath('  ~/Projects/tunn.sh/  '), '~/P/tunn.sh');
      expect(fishShortenPath('/var/log/nginx'), '/v/l/nginx');
      expect(fishShortenPath('~/Projects/abcd-efgh-ijk'), '~/P/abcd-efgh-ijk');
      expect(
        fishShortenPath('~/Projects/tunn.sh.worktrees/agent-cwd-fallback'),
        '~/P/t/agent-cwd-fallback',
      );
      expect(
        fishShortenPath('/home/dev/Projects/services/billing-api'),
        '/h/d/P/s/billing-api',
      );
      expect(
        fishShortenPath('/home/dev/Projects/services/billing-api///'),
        '/h/d/P/s/billing-api',
      );
    });

    test('preserves single final segment without intermediate dirs', () {
      expect(fishShortenPath('~/tunn.sh'), '~/tunn.sh');

      const longSingleHome = '~/very-long-single-project-directory-name';
      expect(fishShortenPath(longSingleHome), longSingleHome);

      const longSingleRoot = '/very-long-single-project-directory-name';
      expect(fishShortenPath(longSingleRoot), longSingleRoot);
    });

    test('handles relative paths', () {
      expect(fishShortenPath('a/b/c'), 'a/b/c');
      expect(fishShortenPath('work/svc/api'), 'w/s/api');
      expect(
        fishShortenPath('workspace/services/backend/billing-api'),
        'w/s/b/billing-api',
      );
    });

    test('preserves leading dots on hidden intermediate segments and bare dot dirs', () {
      expect(fishShortenPath('~/.config/foo'), '~/.c/foo');
      expect(
        fishShortenPath('~/.config/herdr/worktrees/agent-cwd-fallback'),
        '~/.c/h/w/agent-cwd-fallback',
      );
      expect(
        fishShortenPath('~/.herdr/..work/./../very-long-branch-name'),
        '~/.h/..w/./../very-long-branch-name',
      );
    });

    test('handles multi-byte and astral Unicode runes safely', () {
      expect(
        fishShortenPath('~/🚀projects/日本語フォルダ/very-long-repo-name'),
        '~/🚀/日/very-long-repo-name',
      );
      expect(
        fishShortenPath('~/.🚀hidden/workspace/very-long-repo-name'),
        '~/.🚀/w/very-long-repo-name',
      );
    });
  });

  group('normalizePosixPath', () {
    test('returns empty string for empty, whitespace, or non-absolute paths', () {
      expect(normalizePosixPath(''), '');
      expect(normalizePosixPath('   '), '');
      expect(normalizePosixPath('foo/bar'), '');
      expect(normalizePosixPath('./foo'), '');
      expect(normalizePosixPath('../foo'), '');
      expect(normalizePosixPath('~/foo'), '');
    });

    test('normalizes root, repeated slashes, and dot segments', () {
      expect(normalizePosixPath('/'), '/');
      expect(normalizePosixPath('///'), '/');
      expect(normalizePosixPath('/././'), '/');
      expect(normalizePosixPath('  /home//dev/./docs/  '), '/home/dev/docs');
    });

    test('resolves parent segments and clamps at root', () {
      expect(
        normalizePosixPath('/home/dev/project/../other/./file.dart/'),
        '/home/dev/other/file.dart',
      );
      expect(normalizePosixPath('/../../etc/hosts'), '/etc/hosts');
      expect(normalizePosixPath('/a/b/../../../..'), '/');
    });

    test('canonicalizes Windows SFTP drive roots and never pops the drive letter', () {
      expect(normalizePosixPath('/C:/a/../../b'), '/C:/b');
      expect(normalizePosixPath('/C:/a/b/../../../..'), '/C:/');
      expect(normalizePosixPath('/C:'), '/C:/');
      expect(normalizePosixPath('/C:/'), '/C:/');
      expect(normalizePosixPath('/C://Users/./Alice/../Bob/'), '/C:/Users/Bob');
    });
  });

  group('Windows SFTP drive root helpers', () {
    test('isRootPath matches POSIX root and canonical/bare Windows SFTP drive roots', () {
      expect(isRootPath('/'), isTrue);
      expect(isRootPath('/C:/'), isTrue);
      expect(isRootPath('/C:'), isTrue);
      expect(isRootPath('/d:/'), isTrue);
      expect(isRootPath('/C:/Users'), isFalse);
      expect(isRootPath('/home'), isFalse);
      expect(isRootPath(''), isFalse);
      expect(isRootPath('C:/'), isFalse);
    });

    test('isWindowsDrivePath and isDisallowedWindowsUncOrDevicePath classify Windows forms', () {
      expect(isWindowsDrivePath(r'C:\Users\Alice'), isTrue);
      expect(isWindowsDrivePath('C:/Users/Alice'), isTrue);
      expect(isWindowsDrivePath('C:'), isTrue);
      expect(isWindowsDrivePath('/C:/'), isTrue);
      expect(isWindowsDrivePath('/C:'), isTrue);
      expect(isWindowsDrivePath('/home/dev'), isFalse);
      expect(isWindowsDrivePath(r'\\server\share'), isFalse);

      expect(isDisallowedWindowsUncOrDevicePath(r'\\server\share'), isTrue);
      expect(isDisallowedWindowsUncOrDevicePath('//server/share'), isTrue);
      expect(isDisallowedWindowsUncOrDevicePath(r'\\?\C:\foo'), isTrue);
      expect(isDisallowedWindowsUncOrDevicePath(r'\\.\pipe\foo'), isTrue);
      expect(isDisallowedWindowsUncOrDevicePath(r'\??\C:\foo'), isTrue);
      expect(isDisallowedWindowsUncOrDevicePath('/??/C:/foo'), isTrue);
      expect(isDisallowedWindowsUncOrDevicePath(r'/\server'), isTrue);
      expect(isDisallowedWindowsUncOrDevicePath(r'\/server'), isTrue);
      expect(isDisallowedWindowsUncOrDevicePath('/C:/Users'), isFalse);
      expect(isDisallowedWindowsUncOrDevicePath(r'C:\Users'), isFalse);
    });

    test('parentPath clamps at /C:/ for Windows drives while keeping POSIX / intact', () {
      expect(parentPath('/C:/Users'), '/C:/');
      expect(parentPath('/C:/Users/'), '/C:/');
      expect(parentPath('/C:/'), '/C:/');
      expect(parentPath('/C:'), '/C:/');
      expect(parentPath('/C:///'), '/C:/');
      expect(parentPath('/C:/Users/Alice'), '/C:/Users');

      expect(parentPath('/'), '/');
      expect(parentPath('/home'), '/');
      expect(parentPath('/home/'), '/');
      expect(parentPath('/home/dev'), '/home');
    });

    test('dirName preserves /C:/ drive root while keeping POSIX behavior unchanged', () {
      expect(dirName('/C:/Users'), '/C:/');
      expect(dirName('/C:/file.txt'), '/C:/');
      expect(dirName('/C:/'), '/C:/');
      expect(dirName('/C:'), '/C:/');
      expect(dirName('/C:/Users/Alice'), '/C:/Users');

      expect(dirName('/'), '/');
      expect(dirName('/foo'), '/');
      expect(dirName('/a/b'), '/a');
      expect(dirName('foo'), '');
    });

    test('normalizeFolderPath canonicalizes /C: and /C:/ to /C:/', () {
      expect(normalizeFolderPath('/C:'), '/C:/');
      expect(normalizeFolderPath('/C:/'), '/C:/');
      expect(normalizeFolderPath('/C:///'), '/C:/');
      expect(normalizeFolderPath('  /C:/  '), '/C:/');
      expect(normalizeFolderPath('/C:/Users/'), '/C:/Users');

      expect(normalizeFolderPath('/'), '/');
      expect(normalizeFolderPath('///'), '/');
      expect(normalizeFolderPath('/home/dev/'), '/home/dev');
      expect(normalizeFolderPath('relative'), '');
    });

    test('tildePath leaves paths unchanged for root home / or /C:/', () {
      expect(tildePath('/C:/Users/Alice/proj', '/C:/Users/Alice'), '~/proj');
      expect(tildePath('/C:/Users', '/C:/'), '/C:/Users');
      expect(tildePath('/home/dev', '/'), '/home/dev');
    });

    test('normalizeFolderPath canonicalizes native Windows drive paths and rejects UNC/device paths', () {
      expect(normalizeFolderPath(r'C:\Users\Alice\repo'), '/C:/Users/Alice/repo');
      expect(normalizeFolderPath(r'c:\Users\Alice\repo\'), '/C:/Users/Alice/repo');
      expect(normalizeFolderPath('C:/Users/Alice/repo/'), '/C:/Users/Alice/repo');
      expect(normalizeFolderPath('C:'), '/C:/');
      expect(normalizeFolderPath('c:/'), '/C:/');
      expect(normalizeFolderPath(r'C:\'), '/C:/');
      expect(normalizeFolderPath('/c:/Users/Alice/repo/'), '/C:/Users/Alice/repo');
      expect(normalizeFolderPath('/C:/Users/Alice/../Bob/'), '/C:/Users/Bob');

      // Disallowed UNC & Win32/NT device namespace paths are rejected.
      expect(normalizeFolderPath(r'\\server\share'), '');
      expect(normalizeFolderPath(r'\\server\share\dir'), '');
      expect(normalizeFolderPath('//server/share'), '');
      expect(normalizeFolderPath(r'\\?\C:\Users\Alice'), '');
      expect(normalizeFolderPath(r'\\.\pipe\demo'), '');
      expect(normalizeFolderPath(r'\??\C:\Users\Alice'), '');
      expect(normalizeFolderPath('/??/C:/Users/Alice'), '');
      expect(normalizeFolderPath(r'/\server\share'), '');
      expect(normalizeFolderPath(r'\/server/share'), '');

      // Drive-relative paths without slash are rejected.
      expect(normalizeFolderPath('C:relative'), '');

      // POSIX pure-root slashes remain preserved.
      expect(normalizeFolderPath('///'), '/');
      expect(normalizeFolderPath('/'), '/');
      expect(normalizeFolderPath('/home/dev/'), '/home/dev');
    });

    test('baseName handles both POSIX / and Windows \\ separators cleanly', () {
      expect(baseName(r'C:\Users\Alice\repo'), 'repo');
      expect(baseName(r'C:\Users\Alice\repo\'), 'repo');
      expect(baseName('C:/Users/Alice/repo/'), 'repo');
      expect(baseName('/C:/Users/Alice/repo'), 'repo');
      expect(baseName('/C:/Users/Alice/repo/'), 'repo');
      expect(baseName(r'~\my-repo'), 'my-repo');
      expect(baseName(r'~\my-repo\'), 'my-repo');
      expect(baseName('~/my-repo/'), 'my-repo');
      expect(baseName('~/'), '~');
      expect(baseName(r'~\'), '~');
      expect(baseName('/C:/'), 'C:');
      expect(baseName('/C:'), 'C:');
      expect(baseName(r'C:\'), 'C:');
      expect(baseName('C:/'), 'C:');
      expect(baseName('C:'), 'C:');
      expect(baseName('/'), '/');
      expect(baseName('~'), '~');
      expect(baseName(''), '');
    });

    test('expandTildePath supports ~\\..., ~/..., ~, native Windows paths, and rejects UNC', () {
      expect(expandTildePath('~', '/C:/Users/Alice'), '/C:/Users/Alice');
      expect(expandTildePath('~/', '/C:/Users/Alice'), '/C:/Users/Alice');
      expect(expandTildePath(r'~\', '/C:/Users/Alice'), '/C:/Users/Alice');
      expect(
        expandTildePath(r'~\work\api\', '/C:/Users/Alice'),
        '/C:/Users/Alice/work/api',
      );
      expect(
        expandTildePath(r'~\work\api', r'C:\Users\Alice'),
        '/C:/Users/Alice/work/api',
      );
      expect(
        expandTildePath('~/work/api', r'C:\Users\Alice'),
        '/C:/Users/Alice/work/api',
      );
      expect(
        expandTildePath(r'D:\work\api\', '/C:/Users/Alice'),
        '/D:/work/api',
      );
      expect(expandTildePath(r'\\server\share', '/C:/Users/Alice'), '');
      expect(expandTildePath('//server/share', '/C:/Users/Alice'), '');
      expect(expandTildePath(r'~\repo', null), r'~\repo');
      expect(expandTildePath('~/repo', '/home/dev'), '/home/dev/repo');
      expect(expandTildePath('///', '/home/dev'), '/');
    });

    test('collectRecentFolderSuggestions normalizes Windows paths and expands tilde with home', () {
      final result = collectRecentFolderSuggestions(
        const [
          r'C:\Users\Alice\my-repo',
          r'~\my-repo',
          '/C:/Users/Alice/my-repo/',
          r'~\work\api',
          '~/docs',
          r'D:\scratch\tool',
          r'C:\Users\Alice\.herdr\worktrees\feat',
          r'\\server\share\dir',
          '/C:/Users/Alice',
        ],
        home: r'C:\Users\Alice',
      );
      expect(result, [
        '/C:/Users/Alice/my-repo',
        '/C:/Users/Alice/work/api',
        '/C:/Users/Alice/docs',
        '/D:/scratch/tool',
        '/C:/Users/Alice',
      ]);

      final posix = collectRecentFolderSuggestions(
        const ['~/proj', '/home/dev/proj/', '/tmp/scratch', '/home/dev'],
        home: '/home/dev',
      );
      expect(posix, ['/home/dev/proj', '/home/dev']);
    });

    test('formatRemotePathForAgentPrompt uses toWindowsGitPath without PowerShell quotes', () {
      expect(
        formatRemotePathForAgentPrompt(
          '/C:/Users/Alice Smith/.cache/tunn.sh/uploads/2026-12-26/screenshot.png',
          isWindows: true,
        ),
        'C:/Users/Alice Smith/.cache/tunn.sh/uploads/2026-12-26/screenshot.png',
      );
      expect(
        formatRemotePathForAgentPrompt(
          '/D:/repo/lib/app.dart',
          isWindows: true,
          home: '/C:/Users/Alice',
        ),
        'D:/repo/lib/app.dart',
      );
      expect(
        formatRemotePathForAgentPrompt(
          '/C:/Users/Alice/my repo/lib/app.dart',
          isWindows: true,
          home: '/C:/Users/Alice',
        ),
        'C:/Users/Alice/my repo/lib/app.dart',
      );
      expect(
        formatRemotePathForAgentPrompt(
          r'~\my repo\lib\app.dart',
          isWindows: true,
          home: '/C:/Users/Alice',
        ),
        'C:/Users/Alice/my repo/lib/app.dart',
      );
      expect(
        formatRemotePathForAgentPrompt(
          'lib/app.dart',
          isWindows: true,
          home: '/C:/Users/Alice',
        ),
        'lib/app.dart',
      );
      // POSIX behavior unchanged.
      expect(
        formatRemotePathForAgentPrompt(
          '/home/u/repo/main.dart',
          isWindows: false,
          home: '/home/u',
        ),
        '~/repo/main.dart',
      );
      expect(
        formatRemotePathForAgentPrompt(
          '/home/u/my repo/screenshot.png',
          isWindows: false,
        ),
        '/home/u/my repo/screenshot.png',
      );
    });

    test('formatRemotePathForDisplayOrCopy never emits /C:/... on Windows', () {
      expect(
        formatRemotePathForDisplayOrCopy(
          '/C:/Users/Alice/repo',
          isWindows: true,
        ),
        'C:/Users/Alice/repo',
      );
      expect(
        formatRemotePathForDisplayOrCopy(
          r'C:\Users\Alice\repo',
          isWindows: true,
        ),
        'C:/Users/Alice/repo',
      );
      expect(
        formatRemotePathForDisplayOrCopy('/C:/', isWindows: true),
        'C:/',
      );
      expect(
        formatRemotePathForDisplayOrCopy(
          '/home/dev/repo',
          isWindows: false,
        ),
        '/home/dev/repo',
      );
    });

    test('formatRemotePathForWireCwd converts /C:/... to C:/... on Windows and leaves POSIX untouched', () {
      expect(
        formatRemotePathForWireCwd('/D:/work/repo', isWindows: true),
        'D:/work/repo',
      );
      expect(
        formatRemotePathForWireCwd('/C:/', isWindows: true),
        'C:/',
      );
      expect(
        formatRemotePathForWireCwd(
          r'C:\Users\Alice\my repo',
          isWindows: true,
        ),
        'C:/Users/Alice/my repo',
      );
      expect(
        formatRemotePathForWireCwd('/home/dev/repo', isWindows: false),
        '/home/dev/repo',
      );
      expect(
        formatRemotePathForWireCwd('~/repo', isWindows: false),
        '~/repo',
      );
    });
  });
}
