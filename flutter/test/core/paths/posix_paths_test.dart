import 'package:conduit/core/paths/posix_paths.dart';
import 'package:flutter_test/flutter_test.dart';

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

    test('preserves short paths within maxLength unchanged', () {
      expect(fishShortenPath('~/Projects/tunn.sh'), '~/Projects/tunn.sh');
      expect(fishShortenPath('  ~/Projects/tunn.sh/  '), '~/Projects/tunn.sh');
      expect(fishShortenPath('/var/log/nginx'), '/var/log/nginx');
      // Exactly 24 chars stays unchanged.
      const exact24 = '~/Projects/abcd-efgh-ijk';
      expect(exact24.length, 24);
      expect(fishShortenPath(exact24), exact24);
    });

    test('abbreviates intermediate segments for long tilde and absolute paths', () {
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

    test('preserves single long final segment without intermediate dirs', () {
      const longSingleHome = '~/very-long-single-project-directory-name';
      expect(fishShortenPath(longSingleHome), longSingleHome);

      const longSingleRoot = '/very-long-single-project-directory-name';
      expect(fishShortenPath(longSingleRoot), longSingleRoot);
    });

    test('handles relative paths', () {
      expect(
        fishShortenPath('workspace/services/backend/billing-api'),
        'w/s/b/billing-api',
      );
    });

    test('preserves leading dots on hidden intermediate segments and bare dot dirs', () {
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

    test('respects custom maxLength', () {
      expect(
        fishShortenPath('~/Projects/tunn.sh', maxLength: 10),
        '~/P/tunn.sh',
      );
      expect(
        fishShortenPath('~/Projects/tunn.sh.worktrees/feat', maxLength: 40),
        '~/Projects/tunn.sh.worktrees/feat',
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
