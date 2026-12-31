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
  });
}
