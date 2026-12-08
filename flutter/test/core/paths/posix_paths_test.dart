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
  });
}
