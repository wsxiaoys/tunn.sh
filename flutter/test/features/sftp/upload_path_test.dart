import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/sftp/domain/upload_path.dart';

void main() {
  group('resolveUploadDirectory', () {
    final now = DateTime(2026, 7, 4);

    test('defaults to a dated folder under ~/.cache/tunn.sh/uploads', () {
      expect(
        resolveUploadDirectory(home: '/home/user', now: now),
        '/home/user/.cache/tunn.sh/uploads/2026-07-04',
      );
    });

    test('trims a trailing slash from home', () {
      expect(
        resolveUploadDirectory(home: '/home/user/', now: now),
        '/home/user/.cache/tunn.sh/uploads/2026-07-04',
      );
    });

    test('accepts absolute, tilde-relative, and home-relative overrides', () {
      expect(
        resolveUploadDirectory(home: '/h', now: now, custom: '/srv/drop/'),
        '/srv/drop',
      );
      expect(
        resolveUploadDirectory(home: '/h', now: now, custom: '~/incoming'),
        '/h/incoming',
      );
      expect(
        resolveUploadDirectory(home: '/h', now: now, custom: 'incoming'),
        '/h/incoming',
      );
      expect(resolveUploadDirectory(home: '/h', now: now, custom: '~'), '/h');
    });

    test('treats blank overrides as the default', () {
      expect(
        resolveUploadDirectory(home: '/h', now: now, custom: '   '),
        '/h/.cache/tunn.sh/uploads/2026-07-04',
      );
    });

    test('resolves Windows drive, tilde-backslash, and relative overrides to canonical SFTP paths', () {
      const winHome = '/C:/Users/Alice';
      expect(
        resolveUploadDirectory(home: winHome, now: now, isWindows: true),
        '/C:/Users/Alice/.cache/tunn.sh/uploads/2026-07-04',
      );
      expect(
        resolveUploadDirectory(
          home: winHome,
          now: now,
          custom: r'D:\uploads',
          isWindows: true,
        ),
        '/D:/uploads',
      );
      expect(
        resolveUploadDirectory(
          home: winHome,
          now: now,
          custom: 'C:/temp/',
          isWindows: true,
        ),
        '/C:/temp',
      );
      expect(
        resolveUploadDirectory(
          home: winHome,
          now: now,
          custom: r'~\incoming',
          isWindows: true,
        ),
        '/C:/Users/Alice/incoming',
      );
      expect(
        resolveUploadDirectory(
          home: winHome,
          now: now,
          custom: '~/incoming',
          isWindows: true,
        ),
        '/C:/Users/Alice/incoming',
      );
      expect(
        resolveUploadDirectory(
          home: winHome,
          now: now,
          custom: r'D:\',
          isWindows: true,
        ),
        '/D:/',
      );
      expect(
        resolveUploadDirectory(
          home: r'C:\Users\Alice',
          now: now,
          custom: r'uploads\drop',
        ),
        '/C:/Users/Alice/uploads/drop',
      );
      // Also auto-detects Windows SFTP drive home without explicit isWindows flag.
      expect(
        resolveUploadDirectory(home: winHome, now: now, custom: r'D:\uploads'),
        '/D:/uploads',
      );
      expect(
        resolveUploadDirectory(home: winHome, now: now, custom: r'~\incoming'),
        '/C:/Users/Alice/incoming',
      );
    });
  });

  group('sanitizeUploadFileName', () {
    test('keeps ordinary names, spaces, and unicode intact', () {
      expect(
        sanitizeUploadFileName('Screenshot 2026.png'),
        'Screenshot 2026.png',
      );
      expect(sanitizeUploadFileName('фото ☕.jpg'), 'фото ☕.jpg');
    });

    test('strips directory components from path-like names', () {
      expect(sanitizeUploadFileName('../../etc/passwd'), 'passwd');
      expect(sanitizeUploadFileName(r'C:\Users\me\doc.pdf'), 'doc.pdf');
    });

    test('removes control characters', () {
      expect(sanitizeUploadFileName('bad\x00name\x1f.txt'), 'badname.txt');
    });

    test('falls back for empty or dot names', () {
      expect(sanitizeUploadFileName(''), 'file');
      expect(sanitizeUploadFileName('..'), 'file');
      expect(sanitizeUploadFileName('  '), 'file');
    });
  });

  group('resolveUploadCollision', () {
    final now = DateTime(2026, 7, 4, 14, 35, 2);

    test('keeps a non-colliding name', () {
      expect(resolveUploadCollision('a.jpg', {'b.jpg'}, now), 'a.jpg');
    });

    test('adds a timestamp before the extension on collision', () {
      expect(
        resolveUploadCollision('photo.jpg', {'photo.jpg'}, now),
        'photo-143502.jpg',
      );
    });

    test('adds a counter when the timestamped name also collides', () {
      expect(
        resolveUploadCollision('photo.jpg', {
          'photo.jpg',
          'photo-143502.jpg',
        }, now),
        'photo-143502-2.jpg',
      );
    });

    test('handles extensionless and dotfile names', () {
      expect(resolveUploadCollision('notes', {'notes'}, now), 'notes-143502');
      expect(
        resolveUploadCollision('.envrc', {'.envrc'}, now),
        '.envrc-143502',
      );
    });
  });

  group('posixShellQuote', () {
    test('passes through unambiguously safe values', () {
      expect(posixShellQuote('/home/user/file.txt'), '/home/user/file.txt');
      expect(posixShellQuote('a-b_c.1/d'), 'a-b_c.1/d');
    });

    test('quotes spaces, globs, and metacharacters', () {
      expect(posixShellQuote('my file.txt'), "'my file.txt'");
      expect(posixShellQuote(r'a$(rm -rf).txt'), r"'a$(rm -rf).txt'");
      expect(posixShellQuote('a*b?.txt'), "'a*b?.txt'");
      expect(posixShellQuote('semi;colon'), "'semi;colon'");
      expect(posixShellQuote('(parens).pdf'), "'(parens).pdf'");
    });

    test('escapes embedded single quotes', () {
      expect(posixShellQuote("it's here.txt"), r"'it'\''s here.txt'");
    });

    test('quotes newlines and leading dashes', () {
      expect(posixShellQuote('line\nbreak'), "'line\nbreak'");
      expect(posixShellQuote('-rf'), "'-rf'");
    });

    test('quotes the empty string', () {
      expect(posixShellQuote(''), "''");
    });
  });

  group('posixShellQuotePath', () {
    test('passes through a safe home-relative path bare', () {
      expect(
        posixShellQuotePath('~/.cache/tunn.sh/uploads/2026-12-10/IMG_6340.png'),
        '~/.cache/tunn.sh/uploads/2026-12-10/IMG_6340.png',
      );
    });

    test('quotes only unsafe segments while keeping leading ~/ unquoted', () {
      expect(
        posixShellQuotePath('~/a b/c.png'),
        "~/'a b'/c.png",
      );
      expect(
        posixShellQuotePath('~/.cache/tunn.sh/uploads/2026-12-10/my shot.png'),
        "~/.cache/tunn.sh/uploads/2026-12-10/'my shot.png'",
      );
      expect(
        posixShellQuotePath("~/it's/\$HOME/file.png"),
        r"~/'it'\''s'/'$HOME'/file.png",
      );
    });

    test('falls back to posixShellQuote for non-home paths', () {
      expect(
        posixShellQuotePath('/srv/drop zone/a.txt'),
        "'/srv/drop zone/a.txt'",
      );
      expect(
        posixShellQuotePath('/home/user/file.txt'),
        '/home/user/file.txt',
      );
    });
  });
}
