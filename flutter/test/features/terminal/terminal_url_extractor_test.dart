import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/domain/terminal_url_extractor.dart';

void main() {
  group('extractTerminalUrlAt', () {
    late Terminal terminal;

    setUp(() {
      terminal = Terminal();
    });

    test('finds a URL on a single line under the tapped cell', () {
      terminal.write('Server running at http://localhost:5173/app\r\n');

      expect(
        extractTerminalUrlAt(terminal, const CellOffset(20, 0)),
        'http://localhost:5173/app',
      );
    });

    test('returns null when the tapped cell is not on a URL', () {
      terminal.write('nothing to see http://x.test here\r\n');

      // Inside the leading words, and on the word that follows the URL.
      expect(extractTerminalUrlAt(terminal, const CellOffset(0, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(5, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(30, 0)), isNull);
    });

    test('rejoins a URL wrapped across two rows', () {
      terminal.resize(20, 24);
      terminal.write('http://localhost:5173/some/long/path');

      // The URL continues onto the second row; a tap there still resolves it.
      expect(terminal.buffer.lines[1].isWrapped, isTrue);
      expect(
        extractTerminalUrlAt(terminal, const CellOffset(5, 1)),
        'http://localhost:5173/some/long/path',
      );
      expect(
        extractTerminalUrlAt(terminal, const CellOffset(5, 0)),
        'http://localhost:5173/some/long/path',
      );
    });

    test('strips punctuation that trails the link', () {
      terminal.write('see (http://localhost:3000).\r\n');

      expect(
        extractTerminalUrlAt(terminal, const CellOffset(10, 0)),
        'http://localhost:3000',
      );
    });

    test('keeps the brackets of an IPv6 loopback URL', () {
      terminal.write('http://[::1]:8080\r\n');

      expect(
        extractTerminalUrlAt(terminal, const CellOffset(8, 0)),
        'http://[::1]:8080',
      );
    });

    test('is safe past the ends of the buffer', () {
      terminal.write('http://localhost:5173\r\n');

      expect(extractTerminalUrlAt(terminal, const CellOffset(0, 9999)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(9999, 0)), isNull);
    });

    test('stops at a full-width character beside trailing CJK prose', () {
      terminal.write(
        'http://127.0.0.1:8080/（绑定 0.0.0.0, 局域网内可用本机 IP 访问）\r\n',
      );

      final url = extractTerminalUrlAt(terminal, const CellOffset(15, 0));
      expect(url, 'http://127.0.0.1:8080/');
      expect(rewriteLoopbackForNode(url!, 'laptop'), 'http://laptop.tunn:8080/');
    });

    test('keeps a percent-encoded path whole', () {
      terminal.write('http://127.0.0.1:8080/a%20b\r\n');

      expect(
        extractTerminalUrlAt(terminal, const CellOffset(15, 0)),
        'http://127.0.0.1:8080/a%20b',
      );
    });

    test('preserves soft-wrap across EL 0 (erase to end of line)', () {
      terminal.resize(24, 10);
      // Shells, tmux, and TUIs commonly emit ESC[K after writing a line.
      terminal.write('https://example.com/some/very/long/path\x1b[K\r\n');

      expect(terminal.buffer.lines[1].isWrapped, isTrue);
      expect(
        extractTerminalUrlAt(terminal, const CellOffset(4, 0)),
        'https://example.com/some/very/long/path',
      );
      expect(
        extractTerminalUrlAt(terminal, const CellOffset(4, 1)),
        'https://example.com/some/very/long/path',
      );
    });

    test('rejoins a URL hard-wrapped by tmux/CUP without isWrapped', () {
      terminal.resize(30, 10);
      // Explicit cursor positioning (tmux redraw style): isWrapped is false.
      terminal.write('\x1b[1;1HSee https://github.com/wsxiaoy');
      terminal.write('\x1b[2;1Hs/tunn.sh/pull/384/files?w=1');

      expect(terminal.buffer.lines[1].isWrapped, isFalse);
      const expected = 'https://github.com/wsxiaoys/tunn.sh/pull/384/files?w=1';
      expect(extractTerminalUrlAt(terminal, const CellOffset(6, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const CellOffset(29, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const CellOffset(0, 1)), expected);
      expect(extractTerminalUrlAt(terminal, const CellOffset(20, 1)), expected);
      // Leading prose and trailing blank cells are not part of the link.
      expect(extractTerminalUrlAt(terminal, const CellOffset(1, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(29, 1)), isNull);
    });

    test('rejoins a multi-row (4-row) hard-wrapped URL from any row', () {
      terminal.resize(24, 10);
      terminal.write('\x1b[1;1Hhttps://accounts.example');
      terminal.write('\x1b[2;1H.com/o/oauth2/v2/auth?cl');
      terminal.write('\x1b[3;1Hient_id=1234567890&scope');
      terminal.write('\x1b[4;1H=openid done.');

      const expected =
          'https://accounts.example.com/o/oauth2/v2/auth?client_id=1234567890&scope=openid';
      for (var row = 0; row < 4; row++) {
        expect(
          extractTerminalUrlAt(terminal, CellOffset(3, row)),
          expected,
          reason: 'tap on row $row should resolve the full URL',
        );
      }
      // Prose after the URL on the last row is not a link.
      expect(extractTerminalUrlAt(terminal, const CellOffset(10, 3)), isNull);
    });

    test('rejoins a TUI-wrapped URL leaving a 1-cell right margin', () {
      terminal.resize(30, 10);
      // Many TUIs wrap at viewWidth - 1 (29 chars) to avoid VT100 auto-wrap.
      terminal.write('\x1b[1;1Hhttps://example.com/a/very/lo');
      terminal.write('\x1b[2;1Hng/path/to/resource');

      const expected = 'https://example.com/a/very/long/path/to/resource';
      expect(extractTerminalUrlAt(terminal, const CellOffset(5, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const CellOffset(5, 1)), expected);
    });

    test('rejoins an indented and bulleted TUI-wrapped URL', () {
      terminal.resize(32, 10);
      terminal.write('\x1b[1;1H- https://example.com/some/lon');
      terminal.write('\x1b[2;1H  g/indented/path?a=1');

      const expected = 'https://example.com/some/long/indented/path?a=1';
      expect(extractTerminalUrlAt(terminal, const CellOffset(8, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const CellOffset(6, 1)), expected);
      // Tapping the leading indent spaces on row 1 is not on the URL.
      expect(extractTerminalUrlAt(terminal, const CellOffset(0, 1)), isNull);
    });

    test('rejoins a wrapped URL inside a box-bordered TUI frame', () {
      terminal.resize(32, 10);
      terminal.write('\x1b[1;1H│ https://example.com/a/long │');
      terminal.write('\x1b[2;1H│ /boxed/url?x=1             │');

      const expected = 'https://example.com/a/long/boxed/url?x=1';
      expect(extractTerminalUrlAt(terminal, const CellOffset(5, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const CellOffset(5, 1)), expected);
      // Border cells themselves never resolve to a URL.
      expect(extractTerminalUrlAt(terminal, const CellOffset(0, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(29, 0)), isNull);
    });

    test('rejoins a wrapped URL inside a tmux vertical split pane', () {
      terminal.resize(40, 10);
      terminal.write('\x1b[1;1Hhttps://example.com/left│right-pane');
      terminal.write('\x1b[2;1H/pane/path              │other-text');

      const expected = 'https://example.com/left/pane/path';
      expect(extractTerminalUrlAt(terminal, const CellOffset(4, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const CellOffset(4, 1)), expected);
      expect(extractTerminalUrlAt(terminal, const CellOffset(24, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(26, 0)), isNull);
    });

    test('maps cell columns accurately after wide CJK and emoji characters', () {
      terminal.resize(40, 10);
      // 6 CJK chars = 12 cells, 6 UTF-16 code units; URL occupies cells 12..39
      // and wraps onto row 1.
      terminal.write('打开这个链接https://example.com/long/pat');
      terminal.write('h/after-cjk\r\n');

      const expected = 'https://example.com/long/path/after-cjk';
      // Tap the very last cell of row 0 (cell 39) — previously out of range!
      expect(extractTerminalUrlAt(terminal, const CellOffset(39, 0)), expected);
      // Tap the start of the URL (cell 12) and the wrapped continuation.
      expect(extractTerminalUrlAt(terminal, const CellOffset(12, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const CellOffset(3, 1)), expected);
      // Tapping the CJK text before the URL returns null.
      expect(extractTerminalUrlAt(terminal, const CellOffset(10, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(11, 0)), isNull);
    });

    test('maps cell columns accurately after surrogate-pair emoji', () {
      terminal.resize(40, 10);
      // 🔗 is 2 cells wide and 2 UTF-16 code units.
      terminal.write('🔗 http://localhost:5173/app\r\n');

      expect(
        extractTerminalUrlAt(terminal, const CellOffset(3, 0)),
        'http://localhost:5173/app',
      );
      expect(
        extractTerminalUrlAt(terminal, const CellOffset(27, 0)),
        'http://localhost:5173/app',
      );
      expect(extractTerminalUrlAt(terminal, const CellOffset(0, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(1, 0)), isNull);
    });

    test('does not merge two separate full-width URLs on consecutive rows', () {
      terminal.resize(30, 10);
      terminal.write('\x1b[1;1Hhttps://example.com/first-link');
      terminal.write('\x1b[2;1Hhttps://example.com/second-url');

      expect(
        extractTerminalUrlAt(terminal, const CellOffset(5, 0)),
        'https://example.com/first-link',
      );
      expect(
        extractTerminalUrlAt(terminal, const CellOffset(5, 1)),
        'https://example.com/second-url',
      );
    });

    test('merges a nested scheme when the upper row breaks right after =', () {
      terminal.resize(30, 10);
      terminal.write('\x1b[1;1Hhttps://auth.example/go?next=');
      terminal.write('\x1b[2;1Hhttps://app.example/done');

      const expected = 'https://auth.example/go?next=https://app.example/done';
      expect(extractTerminalUrlAt(terminal, const CellOffset(5, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const CellOffset(5, 1)), expected);
    });

    test('does not merge a short URL with unrelated text on the next row', () {
      terminal.resize(40, 10);
      terminal.write('https://example.com/short\r\n');
      terminal.write('continuation-looking-word\r\n');

      expect(
        extractTerminalUrlAt(terminal, const CellOffset(5, 0)),
        'https://example.com/short',
      );
      expect(extractTerminalUrlAt(terminal, const CellOffset(5, 1)), isNull);
    });

    test('rejoins a 4-row soft-wrapped Google OAuth URL from every row', () {
      terminal.resize(44, 10);
      const expected =
          'https://accounts.google.com/o/oauth2/v2/auth'
          '?response_type=code&client_id=1234567890'
          '&scope=openid+https://www.googleapis.com/auth/userinfo.email'
          '&redirect_uri=http://localhost:8080/cb';
      terminal.write('$expected\r\n');

      expect(terminal.buffer.lines[1].isWrapped, isTrue);
      expect(terminal.buffer.lines[2].isWrapped, isTrue);
      expect(terminal.buffer.lines[3].isWrapped, isTrue);
      for (var row = 0; row < 5; row++) {
        expect(
          extractTerminalUrlAt(terminal, CellOffset(2, row)),
          expected,
          reason: 'tap on soft-wrapped row $row should resolve the full URL',
        );
      }
    });

    test(
      'merges nested https:// in Google OAuth scope= after + and %20',
      () {
        terminal.resize(52, 10);
        // Wrap right after `+` and right after `%20` before embedded https://.
        terminal.write(
          '\x1b[1;1Hhttps://accounts.google.com/o/oauth2/v2/auth?scope=',
        );
        terminal.write(
          '\x1b[2;1Hopenid+https://www.googleapis.com/auth/cloud-plat+',
        );
        terminal.write(
          '\x1b[3;1Hhttps://www.googleapis.com/auth/userinfo.email%20',
        );
        terminal.write(
          '\x1b[4;1Hhttps://www.googleapis.com/auth/userinfo.profile',
        );

        const expected =
            'https://accounts.google.com/o/oauth2/v2/auth?scope='
            'openid+https://www.googleapis.com/auth/cloud-plat+'
            'https://www.googleapis.com/auth/userinfo.email%20'
            'https://www.googleapis.com/auth/userinfo.profile';
        for (var row = 0; row < 4; row++) {
          expect(
            extractTerminalUrlAt(terminal, CellOffset(4, row)),
            expected,
            reason: 'tap on row $row should resolve nested OAuth scopes',
          );
        }
      },
    );

    test(
      'merges nested https:// after , inside a query string but not outside',
      () {
        terminal.resize(48, 10);
        terminal.write(
          '\x1b[1;1Hhttps://auth.example.com/authorize?scope=openid,',
        );
        terminal.write(
          '\x1b[2;1Hhttps://www.googleapis.com/auth/userinfo.email',
        );

        const expected =
            'https://auth.example.com/authorize?scope=openid,'
            'https://www.googleapis.com/auth/userinfo.email';
        expect(extractTerminalUrlAt(terminal, const CellOffset(5, 0)), expected);
        expect(extractTerminalUrlAt(terminal, const CellOffset(5, 1)), expected);

        // Outside a query string, comma-separated stacked URLs stay separate.
        final other = Terminal()..resize(31, 10);
        other.write('\x1b[1;1Hhttps://example.com/first-link,');
        other.write('\x1b[2;1Hhttps://example.com/second-url');
        expect(
          extractTerminalUrlAt(other, const CellOffset(5, 0)),
          'https://example.com/first-link',
        );
        expect(
          extractTerminalUrlAt(other, const CellOffset(5, 1)),
          'https://example.com/second-url',
        );
      },
    );

    test('rejoins a Google OAuth URL word-wrapped at -, /, ?, &, and .', () {
      terminal.resize(60, 12);
      // Each row breaks early at a delimiter with a large rightGap, while the
      // next row's token could not fit in the remaining space.
      terminal.write(
        '\x1b[1;1Hhttps://accounts.google.',
      ); // len 24, rightGap 35
      terminal.write(
        '\x1b[2;1Hcom/o/oauth2/v2/auth-endpoint-for-google-',
      ); // len 41 > 35, rightGap 18
      terminal.write(
        '\x1b[3;1Hcloud-sdk-authentication/',
      ); // len 25 > 18, rightGap 34
      terminal.write(
        '\x1b[4;1Hauthorize-interactive-browser-session?',
      ); // len 38 > 34, rightGap 21
      terminal.write(
        '\x1b[5;1Hclient_id=1234567890-abcdef&',
      ); // len 28 > 21, rightGap 31
      terminal.write(
        '\x1b[6;1Hredirect_uri=http://localhost:8080/cb',
      ); // len 37 > 31

      const expected =
          'https://accounts.google.'
          'com/o/oauth2/v2/auth-endpoint-for-google-'
          'cloud-sdk-authentication/'
          'authorize-interactive-browser-session?'
          'client_id=1234567890-abcdef&'
          'redirect_uri=http://localhost:8080/cb';
      for (var row = 0; row < 6; row++) {
        expect(
          extractTerminalUrlAt(terminal, CellOffset(4, row)),
          expected,
          reason: 'tap on word-wrapped row $row should resolve full URL',
        );
      }
    });

    test(
      'rejoins a URL inside a padded box wrapping before & or / with large rightGap',
      () {
        terminal.resize(56, 10);
        // Box inner width = 52 (cols 1..52), leftMargin = 2.
        terminal.write(
          '\x1b[1;1H┌────────────────────────────────────────────────────┐',
        );
        terminal.write(
          '\x1b[2;1H│  https://accounts.google.com/o/oauth2/v2/auth      │',
        );
        terminal.write(
          '\x1b[3;1H│  ?client_id=1234567890-abcdefg                     │',
        );
        terminal.write(
          '\x1b[4;1H│  &redirect_uri=http://localhost:8080/oauth2/cb     │',
        );
        terminal.write(
          '\x1b[5;1H│  /callback/complete                                │',
        );
        terminal.write(
          '\x1b[6;1H└────────────────────────────────────────────────────┘',
        );

        const expected =
            'https://accounts.google.com/o/oauth2/v2/auth'
            '?client_id=1234567890-abcdefg'
            '&redirect_uri=http://localhost:8080/oauth2/cb'
            '/callback/complete';
        for (var row = 1; row <= 4; row++) {
          expect(
            extractTerminalUrlAt(terminal, CellOffset(5, row)),
            expected,
            reason: 'tap on boxed row $row should resolve full URL',
          );
        }
        // Border cells return null.
        expect(extractTerminalUrlAt(terminal, const CellOffset(0, 1)), isNull);
        expect(extractTerminalUrlAt(terminal, const CellOffset(53, 1)), isNull);
      },
    );

    test(
      'rejoins Claude Code tool output (indent 2 -> 5) and gcloud indent (9 -> 5)',
      () {
        terminal.resize(56, 10);
        // Case A: Claude Code `  ⎿  ` tool output (indent 2 -> 5).
        terminal.write(
          '\x1b[1;1H  ⎿  https://accounts.google.com/o/oauth2/v2/auth?respo',
        );
        terminal.write(
          '\x1b[2;1H     nse_type=code&client_id=1234567890&scope=openid',
        );

        const expectedA =
            'https://accounts.google.com/o/oauth2/v2/auth?response_type=code'
            '&client_id=1234567890&scope=openid';
        expect(extractTerminalUrlAt(terminal, const CellOffset(8, 0)), expectedA);
        expect(extractTerminalUrlAt(terminal, const CellOffset(8, 1)), expectedA);
        expect(extractTerminalUrlAt(terminal, const CellOffset(2, 0)), isNull);
        expect(extractTerminalUrlAt(terminal, const CellOffset(2, 1)), isNull);

        // Case B: gcloud 4-space indent inside Claude Code's 5-space tool
        // output margin (indent 9 -> 5).
        terminal.write('\x1b[4;1H  ⎿  Go to the following link in your browser:');
        terminal.write(
          '\x1b[5;1H         https://accounts.google.com/o/oauth2/v2/auth?',
        );
        terminal.write(
          '\x1b[6;1H     client_id=1234567890&redirect_uri=http://localhos',
        );
        terminal.write(
          '\x1b[7;1H     t:8080/callback&scope=openid',
        );

        const expectedB =
            'https://accounts.google.com/o/oauth2/v2/auth?'
            'client_id=1234567890&redirect_uri=http://localhost:8080/callback'
            '&scope=openid';
        expect(extractTerminalUrlAt(terminal, const CellOffset(12, 4)), expectedB);
        expect(extractTerminalUrlAt(terminal, const CellOffset(10, 5)), expectedB);
        expect(extractTerminalUrlAt(terminal, const CellOffset(10, 6)), expectedB);
      },
    );

    test(
      'rejoins a fixed-width 76-col TUI wrap inside a 120-col viewport from any row',
      () {
        terminal.resize(120, 10);
        const r0 =
            'https://accounts.google.com/o/oauth2/v2/auth?response_type=code&client_id=12';
        const r1 =
            '34567890-abcdefg.apps.googleusercontent.com&redirect_uri=http://localhost:80';
        const r2 =
            '80/callback&scope=openid+https://www.googleapis.com/auth/userinfo.email&stat';
        const r3 = 'e=xyz12345';
        expect(r0.length, 76);
        expect(r1.length, 76);
        expect(r2.length, 76);

        terminal.write('\x1b[1;1H$r0');
        terminal.write('\x1b[2;1H$r1');
        terminal.write('\x1b[3;1H$r2');
        terminal.write('\x1b[4;1H$r3');

        const expected = '$r0$r1$r2$r3';
        for (var row = 0; row < 4; row++) {
          expect(
            extractTerminalUrlAt(terminal, CellOffset(3, row)),
            expected,
            reason: 'tap on fixed-width row $row (including short final row) '
                'should resolve full URL',
          );
        }
      },
    );

    test(
      'rejoins wrapped URLs inside ▎ quote bar, > blockquote, and | ASCII table',
      () {
        // 1) Left-bar quote `▎`
        final quoteBar = Terminal()..resize(48, 10);
        quoteBar.write(
          '\x1b[1;1H  ▎ https://accounts.google.com/o/oauth2/v2/au',
        );
        quoteBar.write(
          '\x1b[2;1H  ▎ th?client_id=1234567890&scope=openid',
        );
        const expected =
            'https://accounts.google.com/o/oauth2/v2/auth'
            '?client_id=1234567890&scope=openid';
        expect(extractTerminalUrlAt(quoteBar, const CellOffset(6, 0)), expected);
        expect(extractTerminalUrlAt(quoteBar, const CellOffset(6, 1)), expected);
        expect(extractTerminalUrlAt(quoteBar, const CellOffset(2, 0)), isNull);

        // 2) Markdown blockquote `>`
        final blockquote = Terminal()..resize(46, 10);
        blockquote.write(
          '\x1b[1;1H> https://accounts.google.com/o/oauth2/v2/au',
        );
        blockquote.write(
          '\x1b[2;1H> th?client_id=1234567890&scope=openid',
        );
        expect(
          extractTerminalUrlAt(blockquote, const CellOffset(5, 0)),
          expected,
        );
        expect(
          extractTerminalUrlAt(blockquote, const CellOffset(5, 1)),
          expected,
        );
        expect(
          extractTerminalUrlAt(blockquote, const CellOffset(0, 0)),
          isNull,
        );

        // 3) ASCII table `| ... |`
        final table = Terminal()..resize(50, 10);
        table.write('\x1b[1;1H+----------------------------------------------+');
        table.write('\x1b[2;1H| https://accounts.google.com/o/oauth2/v2/au   |');
        table.write('\x1b[3;1H| th?client_id=1234567890&scope=openid         |');
        table.write('\x1b[4;1H+----------------------------------------------+');
        expect(extractTerminalUrlAt(table, const CellOffset(5, 1)), expected);
        expect(extractTerminalUrlAt(table, const CellOffset(5, 2)), expected);
        expect(extractTerminalUrlAt(table, const CellOffset(0, 1)), isNull);
        expect(extractTerminalUrlAt(table, const CellOffset(47, 1)), isNull);
      },
    );

    test(
      'rejoins a wrapped URL next to a right-edge scrollbar alternating █/│/space',
      () {
        terminal.resize(40, 10);
        // Column 39 (0-indexed) is a TUI scrollbar alternating █, │, and space.
        terminal.write('\x1b[1;1Hhttps://accounts.google.com/o/oauth2/v2█');
        terminal.write('\x1b[2;1H/auth?client_id=1234567890&scope=openid│');
        terminal.write('\x1b[3;1H+https://www.googleapis.com/auth/email  ');
        terminal.write('\x1b[4;1H&state=xyz123                           ');

        const expected =
            'https://accounts.google.com/o/oauth2/v2'
            '/auth?client_id=1234567890&scope=openid'
            '+https://www.googleapis.com/auth/email'
            '&state=xyz123';
        for (var row = 0; row < 4; row++) {
          expect(
            extractTerminalUrlAt(terminal, CellOffset(4, row)),
            expected,
            reason: 'tap on scrollbar row $row should resolve full URL',
          );
        }
        // Tapping directly on scrollbar cells returns null.
        expect(extractTerminalUrlAt(terminal, const CellOffset(39, 0)), isNull);
        expect(extractTerminalUrlAt(terminal, const CellOffset(39, 1)), isNull);
      },
    );

    test(
      'rejoins deeply indented (>8 spaces) and label-aligned wrapped URLs',
      () {
        // Deeply indented (12 spaces)
        final deep = Terminal()..resize(52, 10);
        deep.write('\x1b[1;1H            https://accounts.google.com/o/oauth2/v2/');
        deep.write('\x1b[2;1H            auth?client_id=1234567890&scope=openid');
        const expected =
            'https://accounts.google.com/o/oauth2/v2/'
            'auth?client_id=1234567890&scope=openid';
        expect(extractTerminalUrlAt(deep, const CellOffset(15, 0)), expected);
        expect(extractTerminalUrlAt(deep, const CellOffset(15, 1)), expected);
        expect(extractTerminalUrlAt(deep, const CellOffset(4, 1)), isNull);

        // Label-aligned (`  Preview: https://...`)
        final labeled = Terminal()..resize(52, 10);
        labeled.write(
          '\x1b[1;1H  Preview: https://accounts.google.com/o/oauth2/v2/',
        );
        labeled.write(
          '\x1b[2;1H           auth?client_id=1234567890&scope=openid',
        );
        expect(extractTerminalUrlAt(labeled, const CellOffset(14, 0)), expected);
        expect(extractTerminalUrlAt(labeled, const CellOffset(14, 1)), expected);
        expect(extractTerminalUrlAt(labeled, const CellOffset(4, 0)), isNull);
        expect(extractTerminalUrlAt(labeled, const CellOffset(4, 1)), isNull);
      },
    );

    test(
      'ignores stray │ in shell prompt or log so soft-wrapped URLs stay whole',
      () {
        terminal.resize(36, 10);
        terminal.write(
          '│ \$ curl https://accounts.google.com/o/oauth2/v2/auth?id=1\r\n',
        );

        const expected =
            'https://accounts.google.com/o/oauth2/v2/auth?id=1';
        expect(terminal.buffer.lines[1].isWrapped, isTrue);
        expect(extractTerminalUrlAt(terminal, const CellOffset(12, 0)), expected);
        expect(extractTerminalUrlAt(terminal, const CellOffset(4, 1)), expected);
        expect(extractTerminalUrlAt(terminal, const CellOffset(0, 0)), isNull);

        // Even when an earlier log line also had `│` at the same column.
        final logTerm = Terminal()..resize(36, 10);
        logTerm.write('INFO │ boot complete\r\n');
        logTerm.write(
          'INFO │ https://accounts.google.com/o/oauth2/v2/auth?id=1\r\n',
        );
        expect(logTerm.buffer.lines[2].isWrapped, isTrue);
        expect(extractTerminalUrlAt(logTerm, const CellOffset(12, 1)), expected);
        expect(extractTerminalUrlAt(logTerm, const CellOffset(4, 2)), expected);
      },
    );

    test('does not merge stacked URLs ending with /', () {
      terminal.resize(30, 10);
      terminal.write('\x1b[1;1Hhttps://example.com/dir-one/  ');
      terminal.write('\x1b[2;1Hhttps://example.com/dir-two/  ');

      expect(
        extractTerminalUrlAt(terminal, const CellOffset(5, 0)),
        'https://example.com/dir-one/',
      );
      expect(
        extractTerminalUrlAt(terminal, const CellOffset(5, 1)),
        'https://example.com/dir-two/',
      );
    });

    test(
      'does not over-join full-width URLs with prose sentences, closed '
      'delimiters, or Key: labels',
      () {
        // 1) Full-width URL followed by Title-case prose sentence
        final prose = Terminal()..resize(32, 10);
        prose.write('\x1b[1;1Hhttps://example.com/auth/sign-in');
        prose.write('\x1b[2;1HThen open your browser to finish');
        expect(
          extractTerminalUrlAt(prose, const CellOffset(5, 0)),
          'https://example.com/auth/sign-in',
        );
        expect(extractTerminalUrlAt(prose, const CellOffset(2, 1)), isNull);

        // 2) Sentence-punctuated URL followed by `Run make test` or `Done!`
        final sentence = Terminal()..resize(30, 10);
        sentence.write('\x1b[1;1HSee https://example.com/guide.');
        sentence.write('\x1b[2;1HRun make test');
        expect(
          extractTerminalUrlAt(sentence, const CellOffset(8, 0)),
          'https://example.com/guide',
        );
        expect(extractTerminalUrlAt(sentence, const CellOffset(1, 1)), isNull);

        final exclaim = Terminal()..resize(30, 10);
        exclaim.write('\x1b[1;1HSee https://example.com/guide.');
        exclaim.write('\x1b[2;1HDone!');
        expect(
          extractTerminalUrlAt(exclaim, const CellOffset(8, 0)),
          'https://example.com/guide',
        );
        expect(extractTerminalUrlAt(exclaim, const CellOffset(1, 1)), isNull);

        // 3) Closed paren `(https://...)` followed by `Done!`
        final paren = Terminal()..resize(32, 10);
        paren.write('\x1b[1;1H(https://example.com/auth/login)');
        paren.write('\x1b[2;1HDone!');
        expect(
          extractTerminalUrlAt(paren, const CellOffset(5, 0)),
          'https://example.com/auth/login',
        );
        expect(extractTerminalUrlAt(paren, const CellOffset(1, 1)), isNull);

        // 4) Closed bracket `[https://...]` and single-quoted `'https://...'`
        final bracket = Terminal()..resize(32, 10);
        bracket.write('\x1b[1;1H[https://example.com/auth/login]');
        bracket.write('\x1b[2;1Hnext-token');
        expect(
          extractTerminalUrlAt(bracket, const CellOffset(5, 0)),
          'https://example.com/auth/login',
        );
        expect(extractTerminalUrlAt(bracket, const CellOffset(1, 1)), isNull);

        final quoted = Terminal()..resize(32, 10);
        quoted.write("\x1b[1;1H'https://example.com/auth/login'");
        quoted.write('\x1b[2;1Hnext-token');
        expect(
          extractTerminalUrlAt(quoted, const CellOffset(5, 0)),
          'https://example.com/auth/login',
        );
        expect(extractTerminalUrlAt(quoted, const CellOffset(1, 1)), isNull);

        // 5) `Key: ` label after full-width URL
        final label = Terminal()..resize(32, 10);
        label.write('\x1b[1;1Hhttps://example.com/auth/sign-in');
        label.write('\x1b[2;1HStatus: 200 OK');
        expect(
          extractTerminalUrlAt(label, const CellOffset(5, 0)),
          'https://example.com/auth/sign-in',
        );
        expect(extractTerminalUrlAt(label, const CellOffset(2, 1)), isNull);
      },
    );

    test('strips unmatched trailing ] while keeping IPv6 brackets intact', () {
      terminal.write('link [https://example.com/foo] done\r\n');
      expect(
        extractTerminalUrlAt(terminal, const CellOffset(10, 0)),
        'https://example.com/foo',
      );

      final ipv6 = Terminal();
      ipv6.write('http://[::1]:8080 and http://[::1]\r\n');
      expect(
        extractTerminalUrlAt(ipv6, const CellOffset(8, 0)),
        'http://[::1]:8080',
      );
      expect(
        extractTerminalUrlAt(ipv6, const CellOffset(25, 0)),
        'http://[::1]',
      );
    });

    test('rejects degenerate scheme-only URLs with no host', () {
      terminal.write('bare https:// and http:/// and https://.\r\n');
      expect(extractTerminalUrlAt(terminal, const CellOffset(6, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(20, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(33, 0)), isNull);
    });

    test(
      'does not glue Key: labels or prose onto URLs ending with /',
      () {
        // Vite/Next.js dev-server banner at widths 36 and 40.
        for (final width in [36, 40]) {
          final banner = Terminal()..resize(width, 10);
          banner.write('\x1b[1;1H  Local:   http://localhost:5173/');
          banner.write('\x1b[2;1H  Network: http://192.168.1.5:5173/');

          expect(
            extractTerminalUrlAt(banner, const CellOffset(15, 0)),
            'http://localhost:5173/',
            reason: 'Local URL at width $width must not swallow Network:',
          );
          expect(
            extractTerminalUrlAt(banner, const CellOffset(15, 1)),
            'http://192.168.1.5:5173/',
            reason: 'Network URL at width $width must stay intact',
          );
        }

        // URL ending in `/` followed by `Status: 200 OK`
        final statusTerm = Terminal()..resize(24, 10);
        statusTerm.write('\x1b[1;1Hhttps://example.com/api/');
        statusTerm.write('\x1b[2;1HStatus: 200 OK');
        expect(
          extractTerminalUrlAt(statusTerm, const CellOffset(5, 0)),
          'https://example.com/api/',
        );
        expect(extractTerminalUrlAt(statusTerm, const CellOffset(2, 1)), isNull);

        // URL ending in `/` followed by Title-case prose
        final proseTerm = Terminal()..resize(25, 10);
        proseTerm.write('\x1b[1;1Hhttps://example.com/auth/');
        proseTerm.write('\x1b[2;1HThen open your browser');
        expect(
          extractTerminalUrlAt(proseTerm, const CellOffset(5, 0)),
          'https://example.com/auth/',
        );
        expect(extractTerminalUrlAt(proseTerm, const CellOffset(2, 1)), isNull);
      },
    );

    test(
      'does not glue list bullets, numbered items, or shell prompts onto URLs',
      () {
        // Stacked bulleted URLs at width 32 (and indented)
        for (final indent in ['', '  ']) {
          final bullets = Terminal()..resize(32 + indent.length, 10);
          bullets.write('\x1b[1;1H$indent- https://example.com/first-link');
          bullets.write('\x1b[2;1H$indent- https://example.com/second-url');
          expect(
            extractTerminalUrlAt(
              bullets,
              CellOffset(indent.length + 6, 0),
            ),
            'https://example.com/first-link',
          );
          expect(
            extractTerminalUrlAt(
              bullets,
              CellOffset(indent.length + 6, 1),
            ),
            'https://example.com/second-url',
          );
          expect(
            extractTerminalUrlAt(bullets, CellOffset(indent.length, 1)),
            isNull,
          );
        }

        // Stacked numbered URLs at width 33
        final numbered = Terminal()..resize(33, 10);
        numbered.write('\x1b[1;1H1. https://example.com/first-link');
        numbered.write('\x1b[2;1H2. https://example.com/second-url');
        expect(
          extractTerminalUrlAt(numbered, const CellOffset(8, 0)),
          'https://example.com/first-link',
        );
        expect(
          extractTerminalUrlAt(numbered, const CellOffset(8, 1)),
          'https://example.com/second-url',
        );
        expect(extractTerminalUrlAt(numbered, const CellOffset(0, 1)), isNull);

        // Shell transcript at width 32
        final shell = Terminal()..resize(32, 10);
        shell.write('\x1b[1;1H\$ curl https://example.com/paths');
        shell.write('\x1b[2;1H\$ ls -la');
        expect(
          extractTerminalUrlAt(shell, const CellOffset(12, 0)),
          'https://example.com/paths',
        );
        expect(extractTerminalUrlAt(shell, const CellOffset(0, 1)), isNull);
      },
    );

    test(
      'does not glue HTTP route logs, filesystem paths, or sentence-period '
      'prose onto URLs while keeping http:/ + /host and wrapped host dots',
      () {
        // HTTP route log (width 40)
        final routeLog = Terminal()..resize(40, 10);
        routeLog.write('\x1b[1;1HListening on http://localhost:5173');
        routeLog.write('\x1b[2;1H/api/v1/health -> 200 OK');
        expect(
          extractTerminalUrlAt(routeLog, const CellOffset(16, 0)),
          'http://localhost:5173',
        );
        expect(extractTerminalUrlAt(routeLog, const CellOffset(2, 1)), isNull);

        // Filesystem path after trailing `/` (width 80)
        final fsPath = Terminal()..resize(80, 10);
        fsPath.write('\x1b[1;1HServing at http://127.0.0.1:8080/');
        fsPath.write(
          '\x1b[2;1H/Users/dev/my-long-project-name/packages/web/dist/index.html',
        );
        expect(
          extractTerminalUrlAt(fsPath, const CellOffset(15, 0)),
          'http://127.0.0.1:8080/',
        );
        expect(extractTerminalUrlAt(fsPath, const CellOffset(5, 1)), isNull);

        // Sentence-ending period + lowercase line (width 40)
        final periodProse = Terminal()..resize(40, 10);
        periodProse.write('\x1b[1;1HVisit https://example.com/docs.');
        periodProse.write('\x1b[2;1Hconfiguration-file-path is /etc/tunn');
        expect(
          extractTerminalUrlAt(periodProse, const CellOffset(10, 0)),
          'https://example.com/docs',
        );
        expect(
          extractTerminalUrlAt(periodProse, const CellOffset(5, 1)),
          isNull,
        );

        // Split inside `://` (`http:/` + `/localhost:8085`) still joins cleanly
        final splitScheme = Terminal()..resize(40, 10);
        splitScheme.write('\x1b[1;1HSee http:/');
        splitScheme.write(
          '\x1b[2;1H/localhost:8085/very/long/callback/path',
        );
        const expectedSplit = 'http://localhost:8085/very/long/callback/path';
        expect(
          extractTerminalUrlAt(splitScheme, const CellOffset(5, 0)),
          expectedSplit,
        );
        expect(
          extractTerminalUrlAt(splitScheme, const CellOffset(5, 1)),
          expectedSplit,
        );

        // Continuation row ending with `.` inside a wrapped host still joins
        final hostDot = Terminal()..resize(56, 10);
        hostDot.write(
          '\x1b[1;1Hhttps://accounts.google.com/o/oauth2/v2/auth?client_id=',
        );
        hostDot.write('\x1b[2;1H6qr4p6gpi6hn506pt8ejuq83di341hur.apps.');
        hostDot.write('\x1b[3;1Hgoogleusercontent.com&scope=openid');
        const expectedHostDot =
            'https://accounts.google.com/o/oauth2/v2/auth?client_id='
            '6qr4p6gpi6hn506pt8ejuq83di341hur.apps.'
            'googleusercontent.com&scope=openid';
        for (var row = 0; row < 3; row++) {
          expect(
            extractTerminalUrlAt(hostDot, CellOffset(5, row)),
            expectedHostDot,
            reason: 'row $row should rejoin host dot wrap',
          );
        }
      },
    );

    test(
      'does not let 76-col prose above a 1-line URL force-join prose below on '
      'a 120-col screen',
      () {
        terminal.resize(120, 10);
        terminal.write(
          '\x1b[1;1HHere is the status dashboard link you requested for the east production run:',
        );
        terminal.write(
          '\x1b[2;1Hhttps://example.com/deployments/2026/04/status-dashboard-production-east-1',
        );
        terminal.write(
          '\x1b[3;1Hmake sure you are signed into VPN before opening this dashboard link.',
        );

        expect(
          extractTerminalUrlAt(terminal, const CellOffset(10, 1)),
          'https://example.com/deployments/2026/04/status-dashboard-production-east-1',
        );
        expect(extractTerminalUrlAt(terminal, const CellOffset(2, 2)), isNull);
      },
    );

    test(
      'rejoins a wrapped URL inside a full-width box whose right │ is at '
      'viewWidth - 1',
      () {
        terminal.resize(30, 10);
        terminal.write('\x1b[1;1H┌────────────────────────────┐');
        terminal.write('\x1b[2;1H│ https://example.com/a/long │');
        terminal.write('\x1b[3;1H│ /boxed/url?x=1             │');
        terminal.write('\x1b[4;1H└────────────────────────────┘');

        const expected = 'https://example.com/a/long/boxed/url?x=1';
        expect(extractTerminalUrlAt(terminal, const CellOffset(5, 1)), expected);
        expect(extractTerminalUrlAt(terminal, const CellOffset(5, 2)), expected);
        expect(extractTerminalUrlAt(terminal, const CellOffset(0, 1)), isNull);
        expect(extractTerminalUrlAt(terminal, const CellOffset(29, 1)), isNull);
        expect(extractTerminalUrlAt(terminal, const CellOffset(29, 2)), isNull);
      },
    );
  });

  group('rewriteLoopbackForNode', () {
    test('rewrites every loopback host, preserving the rest of the URL', () {
      expect(
        rewriteLoopbackForNode('http://localhost:5173/app?a=1#top', 'box'),
        'http://box.tunn:5173/app?a=1#top',
      );
      expect(
        rewriteLoopbackForNode('http://127.0.0.1:8080', 'box'),
        'http://box.tunn:8080',
      );
      expect(
        rewriteLoopbackForNode('https://0.0.0.0:9000/x', 'box'),
        'https://box.tunn:9000/x',
      );
      expect(
        rewriteLoopbackForNode('http://[::1]:3000/y', 'box'),
        'http://box.tunn:3000/y',
      );
    });

    test('rewrites a loopback host that carries no port', () {
      expect(
        rewriteLoopbackForNode('http://localhost', 'box'),
        'http://box.tunn',
      );
    });

    test('leaves public and existing *.tunn URLs untouched', () {
      expect(
        rewriteLoopbackForNode('https://example.com:8443/x', 'box'),
        'https://example.com:8443/x',
      );
      expect(
        rewriteLoopbackForNode('http://gpu.tunn:8080', 'box'),
        'http://gpu.tunn:8080',
      );
    });

    test('leaves the URL untouched when there is no node name', () {
      expect(
        rewriteLoopbackForNode('http://localhost:5173', '  '),
        'http://localhost:5173',
      );
    });
  });

  group('OSC 8 hyperlinks', () {
    const pr = 'https://github.com/wsxiaoys/tunn.sh/pull/376';
    String osc8(String uri, String label, {String params = ''}) =>
        '\x1b]8;$params;$uri\x1b\\$label\x1b]8;;\x1b\\';

    late Terminal terminal;

    setUp(() {
      terminal = Terminal();
    });

    test('a label-only link resolves to the URI under its cell', () {
      terminal.write('see ${osc8(pr, '#376')} now\r\n');

      expect(terminal.buffer.lines[0].getText(), 'see #376 now');
      for (var x = 4; x < 8; x++) {
        expect(extractTerminalUrlAt(terminal, CellOffset(x, 0)), pr);
      }
      // The cells either side of the label are not part of the link.
      expect(extractTerminalUrlAt(terminal, const CellOffset(3, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(8, 0)), isNull);
    });

    test('the same label without OSC 8 still returns null', () {
      terminal.write('see #376 now\r\n');

      expect(extractTerminalUrlAt(terminal, const CellOffset(5, 0)), isNull);
    });

    test('BEL-terminated OSC 8 with params also resolves', () {
      terminal.write('\x1b]8;id=pr376;$pr\x07#376\x1b]8;;\x07\r\n');

      expect(extractTerminalUrlAt(terminal, const CellOffset(1, 0)), pr);
    });

    test('a URI containing `;` is kept whole', () {
      const uri = 'https://example.com/a;b=1?x=2';
      terminal.write('${osc8(uri, 'link')}\r\n');

      expect(extractTerminalUrlAt(terminal, const CellOffset(0, 0)), uri);
    });

    test('the OSC 8 target wins over URL-shaped label text', () {
      terminal.write('${osc8(pr, 'https://example.com/other')}\r\n');

      expect(extractTerminalUrlAt(terminal, const CellOffset(10, 0)), pr);
    });

    test('a plain-text URL keeps resolving next to an OSC 8 link', () {
      terminal.write('${osc8(pr, '#376')} http://localhost:5173/app\r\n');

      expect(
        extractTerminalUrlAt(terminal, const CellOffset(10, 0)),
        'http://localhost:5173/app',
      );
    });

    test('SGR reset inside a link does not close it', () {
      terminal.write('\x1b]8;;$pr\x1b\\\x1b[1m#3\x1b[0m76\x1b]8;;\x1b\\\r\n');

      expect(extractTerminalUrlAt(terminal, const CellOffset(3, 0)), pr);
    });

    test('a non-http OSC 8 target is not tappable', () {
      terminal.write('${osc8('mailto:a@example.com', 'mail')}\r\n');
      terminal.write('${osc8('file:///etc/passwd', 'file')}\r\n');

      expect(terminal.linkAt(const CellOffset(0, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(0, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const CellOffset(0, 1)), isNull);
    });

    test('the link changes the cell hash so the cell repaints', () {
      terminal.write('a${osc8(pr, 'a')}\r\n');
      final line = terminal.buffer.lines[0];
      final plain = CellData.empty();
      final linked = CellData.empty();
      line.getCellData(0, plain);
      line.getCellData(1, linked);

      expect(plain.content, linked.content);
      expect(plain.getHash(), isNot(linked.getHash()));
    });

    test('a saturated link table degrades new links to plain text', () {
      final small = TerminalHyperlinks(capacity: 2);
      expect(small.open('https://a.test/'), 1);
      expect(small.open('https://b.test/'), 2);
      // Re-opening a known URI reuses its identity, even when saturated.
      expect(small.open('https://a.test/'), 1);
      expect(small.saturated, isTrue);
      expect(small.open('https://c.test/'), 0);
      expect(small.rejected, 1);
      // Existing identities are never evicted.
      expect(small.uriOf(1), 'https://a.test/');
      expect(small.uriOf(2), 'https://b.test/');
      expect(small.uriOf(3), isNull);
    });

    test('a terminal past its link capacity does not throw and keeps '
        'earlier links', () {
      final capacity = terminal.hyperlinks.capacity;
      for (var i = 0; i < capacity; i++) {
        terminal.write(osc8('https://example.com/$i', 'x'));
      }
      terminal.write('\r\n');
      expect(terminal.hyperlinks.saturated, isTrue);

      terminal.write('${osc8('https://example.com/overflow', '#9')}\r\n');

      // The overflow link is plain text: its label is there, its URI is not.
      final row = terminal.buffer.absoluteCursorY - 1;
      expect(terminal.buffer.lines[row].getText(), '#9');
      expect(extractTerminalUrlAt(terminal, CellOffset(0, row)), isNull);
      expect(terminal.hyperlinks.rejected, 1);
      // An earlier link (the last row of the saturating run) still resolves.
      expect(terminal.linkAt(CellOffset(0, row - 1)), isNotNull);
    });

    test('an oversized URI degrades to plain text', () {
      final huge = 'https://example.com/${'a' * 10000}';
      terminal.write('${osc8(huge, '#1')}\r\n');

      expect(terminal.buffer.lines[0].getText(), '#1');
      expect(extractTerminalUrlAt(terminal, const CellOffset(0, 0)), isNull);
    });

    test('an out-of-range offset returns null', () {
      terminal.write('${osc8(pr, '#376')}\r\n');

      expect(terminal.linkAt(const CellOffset(-1, 0)), isNull);
      expect(terminal.linkAt(const CellOffset(0, 9999)), isNull);
      expect(terminal.linkAt(const CellOffset(9999, 0)), isNull);
    });

    test('DECSC/DECRC carries an open hyperlink across a close', () {
      // A shell that saves the cursor inside a link (`ESC 7`), closes it, and
      // restores (`ESC 8`) keeps writing link cells: the hyperlink is part of
      // the saved style, like the SGR attributes `saveCursor` already copies.
      terminal.write('\x1b]8;;$pr\x1b\\\x1b7');
      terminal.write('\x1b]8;;\x1b\\');
      terminal.write('\x1b8#376\r\n');

      expect(extractTerminalUrlAt(terminal, const CellOffset(2, 0)), pr);
    });

    test('a wrapped OSC 8 hyperlink resolves from both rows', () {
      terminal.resize(20, 10);
      terminal.write('${osc8(pr, 'https://github.com/wsxiaoys/tunn.sh')}\r\n');

      expect(extractTerminalUrlAt(terminal, const CellOffset(4, 0)), pr);
      expect(extractTerminalUrlAt(terminal, const CellOffset(4, 1)), pr);
    });
  });

  group('isLoopbackUrl', () {
    test('matches only loopback http(s) hosts', () {
      expect(isLoopbackUrl('http://localhost:5173/x'), isTrue);
      expect(isLoopbackUrl('http://127.0.0.1:8080'), isTrue);
      expect(isLoopbackUrl('http://0.0.0.0:3000'), isTrue);
      expect(isLoopbackUrl('http://[::1]:5173'), isTrue);
      expect(isLoopbackUrl('https://github.com/x'), isFalse);
      expect(isLoopbackUrl('http://box.tunn:5173'), isFalse);
    });
  });

  group('extractTerminalTapTargetAt', () {
    String osc8(String uri, String label, {String params = ''}) =>
        '\x1b]8;$params;$uri\x1b\\$label\x1b]8;;\x1b\\';

    late Terminal terminal;

    setUp(() {
      terminal = Terminal();
    });

    test('Terminal.linkAt accepts valid file:// URIs and rejects degenerate ones', () {
      terminal.write('${osc8('file:///etc/hosts', 'a')}\r\n');
      terminal.write('${osc8('file://localhost/tmp/a.png', 'b')}\r\n');
      terminal.write(
        '${osc8('file://workstation-a/home/dev/a.md#L10-L20', 'c')}\r\n',
      );
      terminal.write('${osc8('file://~/foo.png', 'd')}\r\n');
      terminal.write('${osc8('file://', 'e')}\r\n');
      terminal.write('${osc8('file://workstation-a', 'f')}\r\n');
      terminal.write('${osc8('file://#a/b', 'g')}\r\n');
      terminal.write('${osc8('file://?a=/b', 'h')}\r\n');
      terminal.write('${osc8('file:relative', 'i')}\r\n');
      terminal.write('${osc8('javascript:alert(1)', 'j')}\r\n');
      terminal.write('${osc8('data:text/plain,hi', 'k')}\r\n');

      expect(terminal.linkAt(const CellOffset(0, 0)), 'file:///etc/hosts');
      expect(
        terminal.linkAt(const CellOffset(0, 1)),
        'file://localhost/tmp/a.png',
      );
      expect(
        terminal.linkAt(const CellOffset(0, 2)),
        'file://workstation-a/home/dev/a.md#L10-L20',
      );
      expect(terminal.linkAt(const CellOffset(0, 3)), 'file://~/foo.png');
      expect(terminal.linkAt(const CellOffset(0, 4)), isNull);
      expect(terminal.linkAt(const CellOffset(0, 5)), isNull);
      expect(terminal.linkAt(const CellOffset(0, 6)), isNull);
      expect(terminal.linkAt(const CellOffset(0, 7)), isNull);
      expect(terminal.linkAt(const CellOffset(0, 8)), isNull);
      expect(terminal.linkAt(const CellOffset(0, 9)), isNull);
      expect(terminal.linkAt(const CellOffset(0, 10)), isNull);
    });

    test('parses OSC 8 file:// URIs with decoding, tilde host, and line anchors', () {
      terminal.write('${osc8('file:///etc/hosts', 'hosts')}\r\n');
      terminal.write('${osc8('file://localhost/tmp/my%20file.png', 'img')}\r\n');
      terminal.write(
        '${osc8('file://workstation-a/home/dev/a.md#L10-L20', 'doc')}\r\n',
      );
      terminal.write('${osc8('file://~/foo.png', 'home')}\r\n');
      terminal.write('${osc8('file:///home/dev/main.dart:42:7', 'src')}\r\n');
      terminal.write('${osc8('file:///tmp/100%ZZ/a.txt', 'badpct')}\r\n');

      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(1, 0)),
        const TerminalFilePathTarget(rawPath: '/etc/hosts', fromOsc8: true),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(1, 1)),
        const TerminalFilePathTarget(
          rawPath: '/tmp/my file.png',
          fromOsc8: true,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(1, 2)),
        const TerminalFilePathTarget(
          rawPath: '/home/dev/a.md',
          fromOsc8: true,
          line: 10,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(1, 3)),
        const TerminalFilePathTarget(rawPath: '~/foo.png', fromOsc8: true),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(1, 4)),
        const TerminalFilePathTarget(
          rawPath: '/home/dev/main.dart',
          fromOsc8: true,
          line: 42,
          column: 7,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(1, 5)),
        const TerminalFilePathTarget(
          rawPath: '/tmp/100%ZZ/a.txt',
          fromOsc8: true,
        ),
      );
      // extractTerminalUrlAt still excludes file:// links.
      expect(extractTerminalUrlAt(terminal, const CellOffset(1, 0)), isNull);
    });

    test('matches home, absolute, explicit relative, and bare multi-segment paths', () {
      terminal.resize(120, 24);
      terminal.write('home ~/docs/notes.md here\r\n');
      terminal.write('abs /etc/hosts and /var/log/\r\n');
      terminal.write('rel ./scripts/build.sh and ../shared/config.yaml\r\n');
      terminal.write(
        'bare flutter/lib/features/terminal/presentation/widgets/terminal_switching_overlay.dart\r\n',
      );
      terminal.write('doc docs/dev/BACKLOG.md\r\n');

      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(8, 0)),
        const TerminalFilePathTarget(
          rawPath: '~/docs/notes.md',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(6, 1)),
        const TerminalFilePathTarget(rawPath: '/etc/hosts', fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(22, 1)),
        const TerminalFilePathTarget(rawPath: '/var/log/', fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(8, 2)),
        const TerminalFilePathTarget(
          rawPath: './scripts/build.sh',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(32, 2)),
        const TerminalFilePathTarget(
          rawPath: '../shared/config.yaml',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(20, 3)),
        const TerminalFilePathTarget(
          rawPath:
              'flutter/lib/features/terminal/presentation/widgets/terminal_switching_overlay.dart',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(10, 4)),
        const TerminalFilePathTarget(
          rawPath: 'docs/dev/BACKLOG.md',
          fromOsc8: false,
        ),
      );
    });

    test('handles punctuation boundaries, balanced parens/brackets, and line anchors', () {
      terminal.write('see (docs/dev/BACKLOG.md#L10-L20).\r\n');
      terminal.write('err:lib/main.dart:42:7, next\r\n');
      terminal.write('fn(/tmp/a.txt) and pages/[id]/page.tsx and img/mock(1).png\r\n');
      terminal.write('已保存：~/brain/mock_1.png（查看）\r\n');

      // Tap inside path and inside #L10-L20 anchor.
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(10, 0)),
        const TerminalFilePathTarget(
          rawPath: 'docs/dev/BACKLOG.md',
          fromOsc8: false,
          line: 10,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(26, 0)),
        const TerminalFilePathTarget(
          rawPath: 'docs/dev/BACKLOG.md',
          fromOsc8: false,
          line: 10,
        ),
      );
      // Tapping trailing ). returns null.
      expect(extractTerminalTapTargetAt(terminal, const CellOffset(32, 0)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const CellOffset(33, 0)), isNull);

      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(19, 1)),
        const TerminalFilePathTarget(
          rawPath: 'lib/main.dart',
          fromOsc8: false,
          line: 42,
          column: 7,
        ),
      );

      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(6, 2)),
        const TerminalFilePathTarget(rawPath: '/tmp/a.txt', fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(25, 2)),
        const TerminalFilePathTarget(
          rawPath: 'pages/[id]/page.tsx',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(48, 2)),
        const TerminalFilePathTarget(
          rawPath: 'img/mock(1).png',
          fromOsc8: false,
        ),
      );

      // After CJK full-width colon (4 wide chars = 8 cells).
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(10, 3)),
        const TerminalFilePathTarget(
          rawPath: '~/brain/mock_1.png',
          fromOsc8: false,
        ),
      );
      // Tapping trailing full-width paren returns null.
      expect(extractTerminalTapTargetAt(terminal, const CellOffset(26, 3)), isNull);
    });

    test('rejoins hard-wrapped file paths across dashes, mid-extension, CJK prefixes, and indents', () {
      // 1) Break after `-` with word-wrap gap
      final dashAfter = Terminal()..resize(60, 10);
      dashAfter.write(
        '\x1b[1;1H~/.gemini/antigravity-cli/brain/12345678-1234-4123-',
      );
      dashAfter.write('\x1b[2;1H8123-1234567890ab/mock_1.png');
      const expected1 =
          '~/.gemini/antigravity-cli/brain/12345678-1234-4123-8123-1234567890ab/mock_1.png';
      expect(
        extractTerminalTapTargetAt(dashAfter, const CellOffset(10, 0)),
        const TerminalFilePathTarget(rawPath: expected1, fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(dashAfter, const CellOffset(5, 1)),
        const TerminalFilePathTarget(rawPath: expected1, fromOsc8: false),
      );

      // 2) Break before `-` (`...12345678` + `-1234-...`)
      final dashBefore = Terminal()..resize(60, 10);
      dashBefore.write('\x1b[1;1H~/.gemini/antigravity-cli/brain/12345678');
      dashBefore.write('\x1b[2;1H-1234-4123-8123-1234567890ab/mock_1.png');
      expect(
        extractTerminalTapTargetAt(dashBefore, const CellOffset(10, 0)),
        const TerminalFilePathTarget(rawPath: expected1, fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(dashBefore, const CellOffset(5, 1)),
        const TerminalFilePathTarget(rawPath: expected1, fromOsc8: false),
      );

      // 3) CJK prefix + mid-extension wrap (`.pn` + `g`)
      final cjkWrap = Terminal()..resize(54, 10);
      cjkWrap.write(
        '\x1b[1;1H截图：~/.gemini/antigravity-cli/brain/mock_2b_inbox.pn',
      );
      cjkWrap.write('\x1b[2;1Hg');
      const expected3 = '~/.gemini/antigravity-cli/brain/mock_2b_inbox.png';
      expect(
        extractTerminalTapTargetAt(cjkWrap, const CellOffset(12, 0)),
        const TerminalFilePathTarget(rawPath: expected3, fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(cjkWrap, const CellOffset(0, 1)),
        const TerminalFilePathTarget(rawPath: expected3, fromOsc8: false),
      );

      // 4) Indented wrapped relative path
      final indented = Terminal()..resize(60, 10);
      indented.write(
        '\x1b[1;1H     flutter/lib/features/terminal/presentation/widgets/ter',
      );
      indented.write('\x1b[2;1H     minal_switching_overlay.dart');
      const expected4 =
          'flutter/lib/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
      expect(
        extractTerminalTapTargetAt(indented, const CellOffset(10, 0)),
        const TerminalFilePathTarget(rawPath: expected4, fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(indented, const CellOffset(10, 1)),
        const TerminalFilePathTarget(rawPath: expected4, fromOsc8: false),
      );
      // Tapping the leading indent spaces on row 1 returns null.
      expect(extractTerminalTapTargetAt(indented, const CellOffset(2, 1)), isNull);
    });

    test('URLs always take priority over file paths and non-paths are rejected', () {
      terminal.write(
        'url https://example.com/a/b/c and file /home/dev/notes.md\r\n',
      );
      terminal.write(
        'other ftp://foo/bar ftp://host:21/dir/file.txt ssh://workstation-a/tmp/a\r\n',
      );
      terminal.write('dates 2026/12/07 and 1/2 and /1/2/3 and /proc/1234\r\n');
      terminal.write('degenerate / //foo/bar ~/ ./ ../ foo/ README.md\r\n');

      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(22, 0)),
        const TerminalUrlTarget('https://example.com/a/b/c'),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(44, 0)),
        const TerminalFilePathTarget(
          rawPath: '/home/dev/notes.md',
          fromOsc8: false,
        ),
      );

      // Non-http URI schemes never match as file paths.
      expect(extractTerminalTapTargetAt(terminal, const CellOffset(13, 1)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const CellOffset(33, 1)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const CellOffset(64, 1)), isNull);

      // All-numeric dates/fractions are rejected, while /proc/1234 is kept.
      expect(extractTerminalTapTargetAt(terminal, const CellOffset(8, 2)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const CellOffset(22, 2)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const CellOffset(31, 2)), isNull);
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(44, 2)),
        const TerminalFilePathTarget(rawPath: '/proc/1234', fromOsc8: false),
      );

      // Degenerate tokens are rejected.
      for (final x in [11, 15, 23, 26, 29, 34, 41]) {
        expect(
          extractTerminalTapTargetAt(terminal, CellOffset(x, 3)),
          isNull,
          reason: 'cell $x on degenerate row should return null',
        );
      }
    });

    test('does not glue stacked home paths or CLI flags onto a path', () {
      terminal.resize(34, 10);
      terminal.write('\x1b[1;1H~/.config/tunn/first_config_file.y');
      terminal.write('\x1b[2;1H~/other/second_file.yaml');

      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(4, 0)),
        const TerminalFilePathTarget(
          rawPath: '~/.config/tunn/first_config_file.y',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const CellOffset(4, 1)),
        const TerminalFilePathTarget(
          rawPath: '~/other/second_file.yaml',
          fromOsc8: false,
        ),
      );

      final flags = Terminal()..resize(40, 10);
      flags.write('\x1b[1;1Hopen docs/dev/guide.md');
      flags.write('\x1b[2;1H--very-long-command-line-flag-option');
      expect(
        extractTerminalTapTargetAt(flags, const CellOffset(10, 0)),
        const TerminalFilePathTarget(
          rawPath: 'docs/dev/guide.md',
          fromOsc8: false,
        ),
      );
      expect(extractTerminalTapTargetAt(flags, const CellOffset(5, 1)), isNull);
    });
  });
}
