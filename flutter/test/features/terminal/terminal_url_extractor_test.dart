import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/domain/terminal_url_extractor.dart';
import 'package:vt/vt.dart';


extension _VtTestHelpers on VtTerminal {
  void writeText(String s) => write(Uint8List.fromList(utf8.encode(s)));
  VtFrame captureFrame() {
    final vp = VtViewport(terminal: this);
    try {
      return vp.update();
    } finally {
      vp.dispose();
    }
  }
}

VtTerminal _createTerminal({int cols = 80, int rows = 24}) {
  final t = VtTerminal(cols: cols, rows: rows);
  addTearDown(t.dispose);
  return t;
}

void main() {
  group('extractTerminalUrlAt', () {
    late VtTerminal terminal;

    setUp(() {
      terminal = _createTerminal();
    });

    test('finds a URL on a single line under the tapped cell', () {
      terminal.writeText('Server running at http://localhost:5173/app\r\n');

      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(20, 0)),
        'http://localhost:5173/app',
      );
    });

    test('returns null when the tapped cell is not on a URL', () {
      terminal.writeText('nothing to see http://x.test here\r\n');

      // Inside the leading words, and on the word that follows the URL.
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(30, 0)), isNull);
    });

    test('rejoins a URL wrapped across two rows', () {
      terminal.resize(20, 24);
      terminal.writeText('http://localhost:5173/some/long/path');

      // The URL continues onto the second row; a tap there still resolves it.
      expect(terminal.captureFrame().viewportRows[1].isWrapped, isTrue);
      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(5, 1)),
        'http://localhost:5173/some/long/path',
      );
      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(5, 0)),
        'http://localhost:5173/some/long/path',
      );
    });

    test('strips punctuation that trails the link', () {
      terminal.writeText('see (http://localhost:3000).\r\n');

      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(10, 0)),
        'http://localhost:3000',
      );
    });

    test('keeps the brackets of an IPv6 loopback URL', () {
      terminal.writeText('http://[::1]:8080\r\n');

      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(8, 0)),
        'http://[::1]:8080',
      );
    });

    test('is safe past the ends of the buffer', () {
      terminal.writeText('http://localhost:5173\r\n');

      expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 9999)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(9999, 0)), isNull);
    });

    test('stops at a full-width character beside trailing CJK prose', () {
      terminal.writeText(
        'http://127.0.0.1:8080/（绑定 0.0.0.0, 局域网内可用本机 IP 访问）\r\n',
      );

      final url = extractTerminalUrlAt(terminal, const VtCellOffset(15, 0));
      expect(url, 'http://127.0.0.1:8080/');
      expect(rewriteLoopbackForNode(url!, 'laptop'), 'http://laptop.tunn:8080/');
    });

    test('keeps a percent-encoded path whole', () {
      terminal.writeText('http://127.0.0.1:8080/a%20b\r\n');

      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(15, 0)),
        'http://127.0.0.1:8080/a%20b',
      );
    });

    test('preserves soft-wrap across EL 0 (erase to end of line)', () {
      terminal.resize(24, 10);
      // Shells, tmux, and TUIs commonly emit ESC[K after writing a line.
      terminal.writeText('https://example.com/some/very/long/path\x1b[K\r\n');

      expect(terminal.captureFrame().viewportRows[1].isWrapped, isTrue);
      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(4, 0)),
        'https://example.com/some/very/long/path',
      );
      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(4, 1)),
        'https://example.com/some/very/long/path',
      );
    });

    test('rejoins a URL hard-wrapped by tmux/CUP without isWrapped', () {
      terminal.resize(30, 10);
      // Explicit cursor positioning (tmux redraw style): isWrapped is false.
      terminal.writeText('\x1b[1;1HSee https://github.com/wsxiaoy');
      terminal.writeText('\x1b[2;1Hs/tunn.sh/pull/384/files?w=1');

      expect(terminal.captureFrame().viewportRows[1].isWrapped, isFalse);
      const expected = 'https://github.com/wsxiaoys/tunn.sh/pull/384/files?w=1';
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(6, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(29, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 1)), expected);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(20, 1)), expected);
      // Leading prose and trailing blank cells are not part of the link.
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(1, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(29, 1)), isNull);
    });

    test('rejoins a multi-row (4-row) hard-wrapped URL from any row', () {
      terminal.resize(24, 10);
      terminal.writeText('\x1b[1;1Hhttps://accounts.example');
      terminal.writeText('\x1b[2;1H.com/o/oauth2/v2/auth?cl');
      terminal.writeText('\x1b[3;1Hient_id=1234567890&scope');
      terminal.writeText('\x1b[4;1H=openid done.');

      const expected =
          'https://accounts.example.com/o/oauth2/v2/auth?client_id=1234567890&scope=openid';
      for (var row = 0; row < 4; row++) {
        expect(
          extractTerminalUrlAt(terminal, VtCellOffset(3, row)),
          expected,
          reason: 'tap on row $row should resolve the full URL',
        );
      }
      // Prose after the URL on the last row is not a link.
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(10, 3)), isNull);
    });

    test('rejoins a TUI-wrapped URL leaving a 1-cell right margin', () {
      terminal.resize(30, 10);
      // Many TUIs wrap at viewWidth - 1 (29 chars) to avoid VT100 auto-wrap.
      terminal.writeText('\x1b[1;1Hhttps://example.com/a/very/lo');
      terminal.writeText('\x1b[2;1Hng/path/to/resource');

      const expected = 'https://example.com/a/very/long/path/to/resource';
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 1)), expected);
    });

    test('rejoins an indented and bulleted TUI-wrapped URL', () {
      terminal.resize(32, 10);
      terminal.writeText('\x1b[1;1H- https://example.com/some/lon');
      terminal.writeText('\x1b[2;1H  g/indented/path?a=1');

      const expected = 'https://example.com/some/long/indented/path?a=1';
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(8, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(6, 1)), expected);
      // Tapping the leading indent spaces on row 1 is not on the URL.
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 1)), isNull);
    });

    test('rejoins a wrapped URL inside a box-bordered TUI frame', () {
      terminal.resize(32, 10);
      terminal.writeText('\x1b[1;1H│ https://example.com/a/long │');
      terminal.writeText('\x1b[2;1H│ /boxed/url?x=1             │');

      const expected = 'https://example.com/a/long/boxed/url?x=1';
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 1)), expected);
      // Border cells themselves never resolve to a URL.
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(29, 0)), isNull);
    });

    test('rejoins a wrapped URL inside a tmux vertical split pane', () {
      terminal.resize(40, 10);
      terminal.writeText('\x1b[1;1Hhttps://example.com/left│right-pane');
      terminal.writeText('\x1b[2;1H/pane/path              │other-text');

      const expected = 'https://example.com/left/pane/path';
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(4, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(4, 1)), expected);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(24, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(26, 0)), isNull);
    });

    test('maps cell columns accurately after wide CJK and emoji characters', () {
      terminal.resize(40, 10);
      // 6 CJK chars = 12 cells, 6 UTF-16 code units; URL occupies cells 12..39
      // and wraps onto row 1.
      terminal.writeText('打开这个链接https://example.com/long/pat');
      terminal.writeText('h/after-cjk\r\n');

      const expected = 'https://example.com/long/path/after-cjk';
      // Tap the very last cell of row 0 (cell 39) — previously out of range!
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(39, 0)), expected);
      // Tap the start of the URL (cell 12) and the wrapped continuation.
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(12, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(3, 1)), expected);
      // Tapping the CJK text before the URL returns null.
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(10, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(11, 0)), isNull);
    });

    test('maps cell columns accurately after surrogate-pair emoji', () {
      terminal.resize(40, 10);
      // 🔗 is 2 cells wide and 2 UTF-16 code units.
      terminal.writeText('🔗 http://localhost:5173/app\r\n');

      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(3, 0)),
        'http://localhost:5173/app',
      );
      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(27, 0)),
        'http://localhost:5173/app',
      );
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(1, 0)), isNull);
    });

    test('does not merge two separate full-width URLs on consecutive rows', () {
      terminal.resize(30, 10);
      terminal.writeText('\x1b[1;1Hhttps://example.com/first-link');
      terminal.writeText('\x1b[2;1Hhttps://example.com/second-url');

      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(5, 0)),
        'https://example.com/first-link',
      );
      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(5, 1)),
        'https://example.com/second-url',
      );
    });

    test('merges a nested scheme when the upper row breaks right after =', () {
      terminal.resize(30, 10);
      terminal.writeText('\x1b[1;1Hhttps://auth.example/go?next=');
      terminal.writeText('\x1b[2;1Hhttps://app.example/done');

      const expected = 'https://auth.example/go?next=https://app.example/done';
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 0)), expected);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 1)), expected);
    });

    test('does not merge a short URL with unrelated text on the next row', () {
      terminal.resize(40, 10);
      terminal.writeText('https://example.com/short\r\n');
      terminal.writeText('continuation-looking-word\r\n');

      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(5, 0)),
        'https://example.com/short',
      );
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 1)), isNull);
    });

    test('rejoins a 4-row soft-wrapped Google OAuth URL from every row', () {
      terminal.resize(44, 10);
      const expected =
          'https://accounts.google.com/o/oauth2/v2/auth'
          '?response_type=code&client_id=1234567890'
          '&scope=openid+https://www.googleapis.com/auth/userinfo.email'
          '&redirect_uri=http://localhost:8080/cb';
      terminal.writeText('$expected\r\n');

      expect(terminal.captureFrame().viewportRows[1].isWrapped, isTrue);
      expect(terminal.captureFrame().viewportRows[2].isWrapped, isTrue);
      expect(terminal.captureFrame().viewportRows[3].isWrapped, isTrue);
      for (var row = 0; row < 5; row++) {
        expect(
          extractTerminalUrlAt(terminal, VtCellOffset(2, row)),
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
        terminal.writeText(
          '\x1b[1;1Hhttps://accounts.google.com/o/oauth2/v2/auth?scope=',
        );
        terminal.writeText(
          '\x1b[2;1Hopenid+https://www.googleapis.com/auth/cloud-plat+',
        );
        terminal.writeText(
          '\x1b[3;1Hhttps://www.googleapis.com/auth/userinfo.email%20',
        );
        terminal.writeText(
          '\x1b[4;1Hhttps://www.googleapis.com/auth/userinfo.profile',
        );

        const expected =
            'https://accounts.google.com/o/oauth2/v2/auth?scope='
            'openid+https://www.googleapis.com/auth/cloud-plat+'
            'https://www.googleapis.com/auth/userinfo.email%20'
            'https://www.googleapis.com/auth/userinfo.profile';
        for (var row = 0; row < 4; row++) {
          expect(
            extractTerminalUrlAt(terminal, VtCellOffset(4, row)),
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
        terminal.writeText(
          '\x1b[1;1Hhttps://auth.example.com/authorize?scope=openid,',
        );
        terminal.writeText(
          '\x1b[2;1Hhttps://www.googleapis.com/auth/userinfo.email',
        );

        const expected =
            'https://auth.example.com/authorize?scope=openid,'
            'https://www.googleapis.com/auth/userinfo.email';
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 0)), expected);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 1)), expected);

        // Outside a query string, comma-separated stacked URLs stay separate.
        final other = _createTerminal()..resize(31, 10);
        other.writeText('\x1b[1;1Hhttps://example.com/first-link,');
        other.writeText('\x1b[2;1Hhttps://example.com/second-url');
        expect(
          extractTerminalUrlAt(other, const VtCellOffset(5, 0)),
          'https://example.com/first-link',
        );
        expect(
          extractTerminalUrlAt(other, const VtCellOffset(5, 1)),
          'https://example.com/second-url',
        );
      },
    );

    test('rejoins a Google OAuth URL word-wrapped at -, /, ?, &, and .', () {
      terminal.resize(60, 12);
      // Each row breaks early at a delimiter with a large rightGap, while the
      // next row's token could not fit in the remaining space.
      terminal.writeText(
        '\x1b[1;1Hhttps://accounts.google.',
      ); // len 24, rightGap 35
      terminal.writeText(
        '\x1b[2;1Hcom/o/oauth2/v2/auth-endpoint-for-google-',
      ); // len 41 > 35, rightGap 18
      terminal.writeText(
        '\x1b[3;1Hcloud-sdk-authentication/',
      ); // len 25 > 18, rightGap 34
      terminal.writeText(
        '\x1b[4;1Hauthorize-interactive-browser-session?',
      ); // len 38 > 34, rightGap 21
      terminal.writeText(
        '\x1b[5;1Hclient_id=1234567890-abcdef&',
      ); // len 28 > 21, rightGap 31
      terminal.writeText(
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
          extractTerminalUrlAt(terminal, VtCellOffset(4, row)),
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
        terminal.writeText(
          '\x1b[1;1H┌────────────────────────────────────────────────────┐',
        );
        terminal.writeText(
          '\x1b[2;1H│  https://accounts.google.com/o/oauth2/v2/auth      │',
        );
        terminal.writeText(
          '\x1b[3;1H│  ?client_id=1234567890-abcdefg                     │',
        );
        terminal.writeText(
          '\x1b[4;1H│  &redirect_uri=http://localhost:8080/oauth2/cb     │',
        );
        terminal.writeText(
          '\x1b[5;1H│  /callback/complete                                │',
        );
        terminal.writeText(
          '\x1b[6;1H└────────────────────────────────────────────────────┘',
        );

        const expected =
            'https://accounts.google.com/o/oauth2/v2/auth'
            '?client_id=1234567890-abcdefg'
            '&redirect_uri=http://localhost:8080/oauth2/cb'
            '/callback/complete';
        for (var row = 1; row <= 4; row++) {
          expect(
            extractTerminalUrlAt(terminal, VtCellOffset(5, row)),
            expected,
            reason: 'tap on boxed row $row should resolve full URL',
          );
        }
        // Border cells return null.
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 1)), isNull);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(53, 1)), isNull);
      },
    );

    test(
      'rejoins Claude Code tool output (indent 2 -> 5) and gcloud indent (9 -> 5)',
      () {
        terminal.resize(56, 10);
        // Case A: Claude Code `  ⎿  ` tool output (indent 2 -> 5).
        terminal.writeText(
          '\x1b[1;1H  ⎿  https://accounts.google.com/o/oauth2/v2/auth?respo',
        );
        terminal.writeText(
          '\x1b[2;1H     nse_type=code&client_id=1234567890&scope=openid',
        );

        const expectedA =
            'https://accounts.google.com/o/oauth2/v2/auth?response_type=code'
            '&client_id=1234567890&scope=openid';
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(8, 0)), expectedA);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(8, 1)), expectedA);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(2, 0)), isNull);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(2, 1)), isNull);

        // Case B: gcloud 4-space indent inside Claude Code's 5-space tool
        // output margin (indent 9 -> 5).
        terminal.writeText('\x1b[4;1H  ⎿  Go to the following link in your browser:');
        terminal.writeText(
          '\x1b[5;1H         https://accounts.google.com/o/oauth2/v2/auth?',
        );
        terminal.writeText(
          '\x1b[6;1H     client_id=1234567890&redirect_uri=http://localhos',
        );
        terminal.writeText(
          '\x1b[7;1H     t:8080/callback&scope=openid',
        );

        const expectedB =
            'https://accounts.google.com/o/oauth2/v2/auth?'
            'client_id=1234567890&redirect_uri=http://localhost:8080/callback'
            '&scope=openid';
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(12, 4)), expectedB);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(10, 5)), expectedB);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(10, 6)), expectedB);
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

        terminal.writeText('\x1b[1;1H$r0');
        terminal.writeText('\x1b[2;1H$r1');
        terminal.writeText('\x1b[3;1H$r2');
        terminal.writeText('\x1b[4;1H$r3');

        const expected = '$r0$r1$r2$r3';
        for (var row = 0; row < 4; row++) {
          expect(
            extractTerminalUrlAt(terminal, VtCellOffset(3, row)),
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
        final quoteBar = _createTerminal()..resize(48, 10);
        quoteBar.writeText(
          '\x1b[1;1H  ▎ https://accounts.google.com/o/oauth2/v2/au',
        );
        quoteBar.writeText(
          '\x1b[2;1H  ▎ th?client_id=1234567890&scope=openid',
        );
        const expected =
            'https://accounts.google.com/o/oauth2/v2/auth'
            '?client_id=1234567890&scope=openid';
        expect(extractTerminalUrlAt(quoteBar, const VtCellOffset(6, 0)), expected);
        expect(extractTerminalUrlAt(quoteBar, const VtCellOffset(6, 1)), expected);
        expect(extractTerminalUrlAt(quoteBar, const VtCellOffset(2, 0)), isNull);

        // 2) Markdown blockquote `>`
        final blockquote = _createTerminal()..resize(46, 10);
        blockquote.writeText(
          '\x1b[1;1H> https://accounts.google.com/o/oauth2/v2/au',
        );
        blockquote.writeText(
          '\x1b[2;1H> th?client_id=1234567890&scope=openid',
        );
        expect(
          extractTerminalUrlAt(blockquote, const VtCellOffset(5, 0)),
          expected,
        );
        expect(
          extractTerminalUrlAt(blockquote, const VtCellOffset(5, 1)),
          expected,
        );
        expect(
          extractTerminalUrlAt(blockquote, const VtCellOffset(0, 0)),
          isNull,
        );

        // 3) ASCII table `| ... |`
        final table = _createTerminal()..resize(50, 10);
        table.writeText('\x1b[1;1H+----------------------------------------------+');
        table.writeText('\x1b[2;1H| https://accounts.google.com/o/oauth2/v2/au   |');
        table.writeText('\x1b[3;1H| th?client_id=1234567890&scope=openid         |');
        table.writeText('\x1b[4;1H+----------------------------------------------+');
        expect(extractTerminalUrlAt(table, const VtCellOffset(5, 1)), expected);
        expect(extractTerminalUrlAt(table, const VtCellOffset(5, 2)), expected);
        expect(extractTerminalUrlAt(table, const VtCellOffset(0, 1)), isNull);
        expect(extractTerminalUrlAt(table, const VtCellOffset(47, 1)), isNull);
      },
    );

    test(
      'rejoins a wrapped URL next to a right-edge scrollbar alternating █/│/space',
      () {
        terminal.resize(40, 10);
        // Column 39 (0-indexed) is a TUI scrollbar alternating █, │, and space.
        terminal.writeText('\x1b[1;1Hhttps://accounts.google.com/o/oauth2/v2█');
        terminal.writeText('\x1b[2;1H/auth?client_id=1234567890&scope=openid│');
        terminal.writeText('\x1b[3;1H+https://www.googleapis.com/auth/email  ');
        terminal.writeText('\x1b[4;1H&state=xyz123                           ');

        const expected =
            'https://accounts.google.com/o/oauth2/v2'
            '/auth?client_id=1234567890&scope=openid'
            '+https://www.googleapis.com/auth/email'
            '&state=xyz123';
        for (var row = 0; row < 4; row++) {
          expect(
            extractTerminalUrlAt(terminal, VtCellOffset(4, row)),
            expected,
            reason: 'tap on scrollbar row $row should resolve full URL',
          );
        }
        // Tapping directly on scrollbar cells returns null.
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(39, 0)), isNull);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(39, 1)), isNull);
      },
    );

    test(
      'rejoins deeply indented (>8 spaces) and label-aligned wrapped URLs',
      () {
        // Deeply indented (12 spaces)
        final deep = _createTerminal()..resize(52, 10);
        deep.writeText('\x1b[1;1H            https://accounts.google.com/o/oauth2/v2/');
        deep.writeText('\x1b[2;1H            auth?client_id=1234567890&scope=openid');
        const expected =
            'https://accounts.google.com/o/oauth2/v2/'
            'auth?client_id=1234567890&scope=openid';
        expect(extractTerminalUrlAt(deep, const VtCellOffset(15, 0)), expected);
        expect(extractTerminalUrlAt(deep, const VtCellOffset(15, 1)), expected);
        expect(extractTerminalUrlAt(deep, const VtCellOffset(4, 1)), isNull);

        // Label-aligned (`  Preview: https://...`)
        final labeled = _createTerminal()..resize(52, 10);
        labeled.writeText(
          '\x1b[1;1H  Preview: https://accounts.google.com/o/oauth2/v2/',
        );
        labeled.writeText(
          '\x1b[2;1H           auth?client_id=1234567890&scope=openid',
        );
        expect(extractTerminalUrlAt(labeled, const VtCellOffset(14, 0)), expected);
        expect(extractTerminalUrlAt(labeled, const VtCellOffset(14, 1)), expected);
        expect(extractTerminalUrlAt(labeled, const VtCellOffset(4, 0)), isNull);
        expect(extractTerminalUrlAt(labeled, const VtCellOffset(4, 1)), isNull);
      },
    );

    test(
      'ignores stray │ in shell prompt or log so soft-wrapped URLs stay whole',
      () {
        terminal.resize(36, 10);
        terminal.writeText(
          '│ \$ curl https://accounts.google.com/o/oauth2/v2/auth?id=1\r\n',
        );

        const expected =
            'https://accounts.google.com/o/oauth2/v2/auth?id=1';
        expect(terminal.captureFrame().viewportRows[1].isWrapped, isTrue);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(12, 0)), expected);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(4, 1)), expected);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 0)), isNull);

        // Even when an earlier log line also had `│` at the same column.
        final logTerm = _createTerminal()..resize(36, 10);
        logTerm.writeText('INFO │ boot complete\r\n');
        logTerm.writeText(
          'INFO │ https://accounts.google.com/o/oauth2/v2/auth?id=1\r\n',
        );
        expect(logTerm.captureFrame().viewportRows[2].isWrapped, isTrue);
        expect(extractTerminalUrlAt(logTerm, const VtCellOffset(12, 1)), expected);
        expect(extractTerminalUrlAt(logTerm, const VtCellOffset(4, 2)), expected);
      },
    );

    test('does not merge stacked URLs ending with /', () {
      terminal.resize(30, 10);
      terminal.writeText('\x1b[1;1Hhttps://example.com/dir-one/  ');
      terminal.writeText('\x1b[2;1Hhttps://example.com/dir-two/  ');

      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(5, 0)),
        'https://example.com/dir-one/',
      );
      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(5, 1)),
        'https://example.com/dir-two/',
      );
    });

    test(
      'does not over-join full-width URLs with prose sentences, closed '
      'delimiters, or Key: labels',
      () {
        // 1) Full-width URL followed by Title-case prose sentence
        final prose = _createTerminal()..resize(32, 10);
        prose.writeText('\x1b[1;1Hhttps://example.com/auth/sign-in');
        prose.writeText('\x1b[2;1HThen open your browser to finish');
        expect(
          extractTerminalUrlAt(prose, const VtCellOffset(5, 0)),
          'https://example.com/auth/sign-in',
        );
        expect(extractTerminalUrlAt(prose, const VtCellOffset(2, 1)), isNull);

        // 2) Sentence-punctuated URL followed by `Run make test` or `Done!`
        final sentence = _createTerminal()..resize(30, 10);
        sentence.writeText('\x1b[1;1HSee https://example.com/guide.');
        sentence.writeText('\x1b[2;1HRun make test');
        expect(
          extractTerminalUrlAt(sentence, const VtCellOffset(8, 0)),
          'https://example.com/guide',
        );
        expect(extractTerminalUrlAt(sentence, const VtCellOffset(1, 1)), isNull);

        final exclaim = _createTerminal()..resize(30, 10);
        exclaim.writeText('\x1b[1;1HSee https://example.com/guide.');
        exclaim.writeText('\x1b[2;1HDone!');
        expect(
          extractTerminalUrlAt(exclaim, const VtCellOffset(8, 0)),
          'https://example.com/guide',
        );
        expect(extractTerminalUrlAt(exclaim, const VtCellOffset(1, 1)), isNull);

        // 3) Closed paren `(https://...)` followed by `Done!`
        final paren = _createTerminal()..resize(32, 10);
        paren.writeText('\x1b[1;1H(https://example.com/auth/login)');
        paren.writeText('\x1b[2;1HDone!');
        expect(
          extractTerminalUrlAt(paren, const VtCellOffset(5, 0)),
          'https://example.com/auth/login',
        );
        expect(extractTerminalUrlAt(paren, const VtCellOffset(1, 1)), isNull);

        // 4) Closed bracket `[https://...]` and single-quoted `'https://...'`
        final bracket = _createTerminal()..resize(32, 10);
        bracket.writeText('\x1b[1;1H[https://example.com/auth/login]');
        bracket.writeText('\x1b[2;1Hnext-token');
        expect(
          extractTerminalUrlAt(bracket, const VtCellOffset(5, 0)),
          'https://example.com/auth/login',
        );
        expect(extractTerminalUrlAt(bracket, const VtCellOffset(1, 1)), isNull);

        final quoted = _createTerminal()..resize(32, 10);
        quoted.writeText("\x1b[1;1H'https://example.com/auth/login'");
        quoted.writeText('\x1b[2;1Hnext-token');
        expect(
          extractTerminalUrlAt(quoted, const VtCellOffset(5, 0)),
          'https://example.com/auth/login',
        );
        expect(extractTerminalUrlAt(quoted, const VtCellOffset(1, 1)), isNull);

        // 5) `Key: ` label after full-width URL
        final label = _createTerminal()..resize(32, 10);
        label.writeText('\x1b[1;1Hhttps://example.com/auth/sign-in');
        label.writeText('\x1b[2;1HStatus: 200 OK');
        expect(
          extractTerminalUrlAt(label, const VtCellOffset(5, 0)),
          'https://example.com/auth/sign-in',
        );
        expect(extractTerminalUrlAt(label, const VtCellOffset(2, 1)), isNull);
      },
    );

    test('strips unmatched trailing ] while keeping IPv6 brackets intact', () {
      terminal.writeText('link [https://example.com/foo] done\r\n');
      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(10, 0)),
        'https://example.com/foo',
      );

      final ipv6 = _createTerminal();
      ipv6.writeText('http://[::1]:8080 and http://[::1]\r\n');
      expect(
        extractTerminalUrlAt(ipv6, const VtCellOffset(8, 0)),
        'http://[::1]:8080',
      );
      expect(
        extractTerminalUrlAt(ipv6, const VtCellOffset(25, 0)),
        'http://[::1]',
      );
    });

    test('rejects degenerate scheme-only URLs with no host', () {
      terminal.writeText('bare https:// and http:/// and https://.\r\n');
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(6, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(20, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(33, 0)), isNull);
    });

    test(
      'does not glue Key: labels or prose onto URLs ending with /',
      () {
        // Vite/Next.js dev-server banner at widths 36 and 40.
        for (final width in [36, 40]) {
          final banner = _createTerminal()..resize(width, 10);
          banner.writeText('\x1b[1;1H  Local:   http://localhost:5173/');
          banner.writeText('\x1b[2;1H  Network: http://192.168.1.5:5173/');

          expect(
            extractTerminalUrlAt(banner, const VtCellOffset(15, 0)),
            'http://localhost:5173/',
            reason: 'Local URL at width $width must not swallow Network:',
          );
          expect(
            extractTerminalUrlAt(banner, const VtCellOffset(15, 1)),
            'http://192.168.1.5:5173/',
            reason: 'Network URL at width $width must stay intact',
          );
        }

        // URL ending in `/` followed by `Status: 200 OK`
        final statusTerm = _createTerminal()..resize(24, 10);
        statusTerm.writeText('\x1b[1;1Hhttps://example.com/api/');
        statusTerm.writeText('\x1b[2;1HStatus: 200 OK');
        expect(
          extractTerminalUrlAt(statusTerm, const VtCellOffset(5, 0)),
          'https://example.com/api/',
        );
        expect(extractTerminalUrlAt(statusTerm, const VtCellOffset(2, 1)), isNull);

        // URL ending in `/` followed by Title-case prose
        final proseTerm = _createTerminal()..resize(25, 10);
        proseTerm.writeText('\x1b[1;1Hhttps://example.com/auth/');
        proseTerm.writeText('\x1b[2;1HThen open your browser');
        expect(
          extractTerminalUrlAt(proseTerm, const VtCellOffset(5, 0)),
          'https://example.com/auth/',
        );
        expect(extractTerminalUrlAt(proseTerm, const VtCellOffset(2, 1)), isNull);
      },
    );

    test(
      'does not glue list bullets, numbered items, or shell prompts onto URLs',
      () {
        // Stacked bulleted URLs at width 32 (and indented)
        for (final indent in ['', '  ']) {
          final bullets = _createTerminal()..resize(32 + indent.length, 10);
          bullets.writeText('\x1b[1;1H$indent- https://example.com/first-link');
          bullets.writeText('\x1b[2;1H$indent- https://example.com/second-url');
          expect(
            extractTerminalUrlAt(
              bullets,
              VtCellOffset(indent.length + 6, 0),
            ),
            'https://example.com/first-link',
          );
          expect(
            extractTerminalUrlAt(
              bullets,
              VtCellOffset(indent.length + 6, 1),
            ),
            'https://example.com/second-url',
          );
          expect(
            extractTerminalUrlAt(bullets, VtCellOffset(indent.length, 1)),
            isNull,
          );
        }

        // Stacked numbered URLs at width 33
        final numbered = _createTerminal()..resize(33, 10);
        numbered.writeText('\x1b[1;1H1. https://example.com/first-link');
        numbered.writeText('\x1b[2;1H2. https://example.com/second-url');
        expect(
          extractTerminalUrlAt(numbered, const VtCellOffset(8, 0)),
          'https://example.com/first-link',
        );
        expect(
          extractTerminalUrlAt(numbered, const VtCellOffset(8, 1)),
          'https://example.com/second-url',
        );
        expect(extractTerminalUrlAt(numbered, const VtCellOffset(0, 1)), isNull);

        // Shell transcript at width 32
        final shell = _createTerminal()..resize(32, 10);
        shell.writeText('\x1b[1;1H\$ curl https://example.com/paths');
        shell.writeText('\x1b[2;1H\$ ls -la');
        expect(
          extractTerminalUrlAt(shell, const VtCellOffset(12, 0)),
          'https://example.com/paths',
        );
        expect(extractTerminalUrlAt(shell, const VtCellOffset(0, 1)), isNull);
      },
    );

    test(
      'does not glue HTTP route logs, filesystem paths, or sentence-period '
      'prose onto URLs while keeping http:/ + /host and wrapped host dots',
      () {
        // HTTP route log (width 40)
        final routeLog = _createTerminal()..resize(40, 10);
        routeLog.writeText('\x1b[1;1HListening on http://localhost:5173');
        routeLog.writeText('\x1b[2;1H/api/v1/health -> 200 OK');
        expect(
          extractTerminalUrlAt(routeLog, const VtCellOffset(16, 0)),
          'http://localhost:5173',
        );
        expect(extractTerminalUrlAt(routeLog, const VtCellOffset(2, 1)), isNull);

        // Filesystem path after trailing `/` (width 80)
        final fsPath = _createTerminal()..resize(80, 10);
        fsPath.writeText('\x1b[1;1HServing at http://127.0.0.1:8080/');
        fsPath.writeText(
          '\x1b[2;1H/Users/dev/my-long-project-name/packages/web/dist/index.html',
        );
        expect(
          extractTerminalUrlAt(fsPath, const VtCellOffset(15, 0)),
          'http://127.0.0.1:8080/',
        );
        expect(extractTerminalUrlAt(fsPath, const VtCellOffset(5, 1)), isNull);

        // Sentence-ending period + lowercase line (width 40)
        final periodProse = _createTerminal()..resize(40, 10);
        periodProse.writeText('\x1b[1;1HVisit https://example.com/docs.');
        periodProse.writeText('\x1b[2;1Hconfiguration-file-path is /etc/tunn');
        expect(
          extractTerminalUrlAt(periodProse, const VtCellOffset(10, 0)),
          'https://example.com/docs',
        );
        expect(
          extractTerminalUrlAt(periodProse, const VtCellOffset(5, 1)),
          isNull,
        );

        // Split inside `://` (`http:/` + `/localhost:8085`) still joins cleanly
        final splitScheme = _createTerminal()..resize(40, 10);
        splitScheme.writeText('\x1b[1;1HSee http:/');
        splitScheme.writeText(
          '\x1b[2;1H/localhost:8085/very/long/callback/path',
        );
        const expectedSplit = 'http://localhost:8085/very/long/callback/path';
        expect(
          extractTerminalUrlAt(splitScheme, const VtCellOffset(5, 0)),
          expectedSplit,
        );
        expect(
          extractTerminalUrlAt(splitScheme, const VtCellOffset(5, 1)),
          expectedSplit,
        );

        // Continuation row ending with `.` inside a wrapped host still joins
        final hostDot = _createTerminal()..resize(56, 10);
        hostDot.writeText(
          '\x1b[1;1Hhttps://accounts.google.com/o/oauth2/v2/auth?client_id=',
        );
        hostDot.writeText('\x1b[2;1H6qr4p6gpi6hn506pt8ejuq83di341hur.apps.');
        hostDot.writeText('\x1b[3;1Hgoogleusercontent.com&scope=openid');
        const expectedHostDot =
            'https://accounts.google.com/o/oauth2/v2/auth?client_id='
            '6qr4p6gpi6hn506pt8ejuq83di341hur.apps.'
            'googleusercontent.com&scope=openid';
        for (var row = 0; row < 3; row++) {
          expect(
            extractTerminalUrlAt(hostDot, VtCellOffset(5, row)),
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
        terminal.writeText(
          '\x1b[1;1HHere is the status dashboard link you requested for the east production run:',
        );
        terminal.writeText(
          '\x1b[2;1Hhttps://example.com/deployments/2026/04/status-dashboard-production-east-1',
        );
        terminal.writeText(
          '\x1b[3;1Hmake sure you are signed into VPN before opening this dashboard link.',
        );

        expect(
          extractTerminalUrlAt(terminal, const VtCellOffset(10, 1)),
          'https://example.com/deployments/2026/04/status-dashboard-production-east-1',
        );
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(2, 2)), isNull);
      },
    );

    test(
      'rejoins a wrapped URL inside a full-width box whose right │ is at '
      'viewWidth - 1',
      () {
        terminal.resize(30, 10);
        terminal.writeText('\x1b[1;1H┌────────────────────────────┐');
        terminal.writeText('\x1b[2;1H│ https://example.com/a/long │');
        terminal.writeText('\x1b[3;1H│ /boxed/url?x=1             │');
        terminal.writeText('\x1b[4;1H└────────────────────────────┘');

        const expected = 'https://example.com/a/long/boxed/url?x=1';
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 1)), expected);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 2)), expected);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 1)), isNull);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(29, 1)), isNull);
        expect(extractTerminalUrlAt(terminal, const VtCellOffset(29, 2)), isNull);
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

    late VtTerminal terminal;

    setUp(() {
      terminal = _createTerminal();
    });

    test('a label-only link resolves to the URI under its cell', () {
      terminal.writeText('see ${osc8(pr, '#376')} now\r\n');

      expect(terminal.captureFrame().viewportRows[0].text, 'see #376 now');
      for (var x = 4; x < 8; x++) {
        expect(extractTerminalUrlAt(terminal, VtCellOffset(x, 0)), pr);
      }
      // The cells either side of the label are not part of the link.
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(3, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(8, 0)), isNull);
    });

    test('the same label without OSC 8 still returns null', () {
      terminal.writeText('see #376 now\r\n');

      expect(extractTerminalUrlAt(terminal, const VtCellOffset(5, 0)), isNull);
    });

    test('BEL-terminated OSC 8 with params also resolves', () {
      terminal.writeText('\x1b]8;id=pr376;$pr\x07#376\x1b]8;;\x07\r\n');

      expect(extractTerminalUrlAt(terminal, const VtCellOffset(1, 0)), pr);
    });

    test('a URI containing `;` is kept whole', () {
      const uri = 'https://example.com/a;b=1?x=2';
      terminal.writeText('${osc8(uri, 'link')}\r\n');

      expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 0)), uri);
    });

    test('the OSC 8 target wins over URL-shaped label text', () {
      terminal.writeText('${osc8(pr, 'https://example.com/other')}\r\n');

      expect(extractTerminalUrlAt(terminal, const VtCellOffset(10, 0)), pr);
    });

    test('a plain-text URL keeps resolving next to an OSC 8 link', () {
      terminal.writeText('${osc8(pr, '#376')} http://localhost:5173/app\r\n');

      expect(
        extractTerminalUrlAt(terminal, const VtCellOffset(10, 0)),
        'http://localhost:5173/app',
      );
    });

    test('SGR reset inside a link does not close it', () {
      terminal.writeText('\x1b]8;;$pr\x1b\\\x1b[1m#3\x1b[0m76\x1b]8;;\x1b\\\r\n');

      expect(extractTerminalUrlAt(terminal, const VtCellOffset(3, 0)), pr);
    });

    test('a non-http OSC 8 target is not tappable', () {
      terminal.writeText('${osc8('mailto:a@example.com', 'mail')}\r\n');
      terminal.writeText('${osc8('file:///etc/passwd', 'file')}\r\n');

      expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 0)), isNull);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 1)), isNull);
    });

    test('the link marks the frame cell so the cell distinguishes linked text', () {
      terminal.writeText('a${osc8(pr, 'a')}\r\n');
      final row = terminal.captureFrame().viewportRows[0];

      expect(row.cells[0], row.cells[1]);
      expect(row.hasHyperlinkAt(0), isFalse);
      expect(row.hasHyperlinkAt(1), isTrue);
    });

    test('an oversized URI degrades to plain text', () {
      final huge = 'https://example.com/${'a' * 10000}';
      terminal.writeText('${osc8(huge, '#1')}\r\n');

      expect(terminal.captureFrame().viewportRows[0].text, '#1');
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(0, 0)), isNull);
    });

    test('an out-of-range offset returns null', () {
      terminal.writeText('${osc8(pr, '#376')}\r\n');

      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(-1, 0)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 9999)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(9999, 0)), isNull);
    });

    test('a wrapped OSC 8 hyperlink resolves from both rows', () {
      terminal.resize(20, 10);
      terminal.writeText('${osc8(pr, 'https://github.com/wsxiaoys/tunn.sh')}\r\n');

      expect(extractTerminalUrlAt(terminal, const VtCellOffset(4, 0)), pr);
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(4, 1)), pr);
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

    late VtTerminal terminal;

    setUp(() {
      terminal = _createTerminal();
    });

    test('extractTerminalTapTargetAt accepts valid file:// URIs and rejects degenerate ones', () {
      terminal.writeText('${osc8('file:///etc/hosts', 'a')}\r\n');
      terminal.writeText('${osc8('file://localhost/tmp/a.png', 'b')}\r\n');
      terminal.writeText(
        '${osc8('file://workstation-a/home/dev/a.md#L10-L20', 'c')}\r\n',
      );
      terminal.writeText('${osc8('file://~/foo.png', 'd')}\r\n');
      terminal.writeText('${osc8('file://', 'e')}\r\n');
      terminal.writeText('${osc8('file://workstation-a', 'f')}\r\n');
      terminal.writeText('${osc8('file://#a/b', 'g')}\r\n');
      terminal.writeText('${osc8('file://?a=/b', 'h')}\r\n');
      terminal.writeText('${osc8('file:relative', 'i')}\r\n');
      terminal.writeText('${osc8('javascript:alert(1)', 'j')}\r\n');
      terminal.writeText('${osc8('data:text/plain,hi', 'k')}\r\n');

      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 0)),
        const TerminalFilePathTarget(rawPath: '/etc/hosts', fromOsc8: true),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 1)),
        const TerminalFilePathTarget(rawPath: '/tmp/a.png', fromOsc8: true),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 2)),
        const TerminalFilePathTarget(
          rawPath: '/home/dev/a.md',
          fromOsc8: true,
          line: 10,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 3)),
        const TerminalFilePathTarget(rawPath: '~/foo.png', fromOsc8: true),
      );
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 4)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 5)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 6)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 7)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 8)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 9)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(0, 10)), isNull);
    });

    test('parses OSC 8 file:// URIs with decoding, tilde host, and line anchors', () {
      terminal.writeText('${osc8('file:///etc/hosts', 'hosts')}\r\n');
      terminal.writeText('${osc8('file://localhost/tmp/my%20file.png', 'img')}\r\n');
      terminal.writeText(
        '${osc8('file://workstation-a/home/dev/a.md#L10-L20', 'doc')}\r\n',
      );
      terminal.writeText('${osc8('file://~/foo.png', 'home')}\r\n');
      terminal.writeText('${osc8('file:///home/dev/main.dart:42:7', 'src')}\r\n');
      terminal.writeText('${osc8('file:///tmp/100%ZZ/a.txt', 'badpct')}\r\n');

      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(1, 0)),
        const TerminalFilePathTarget(rawPath: '/etc/hosts', fromOsc8: true),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(1, 1)),
        const TerminalFilePathTarget(
          rawPath: '/tmp/my file.png',
          fromOsc8: true,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(1, 2)),
        const TerminalFilePathTarget(
          rawPath: '/home/dev/a.md',
          fromOsc8: true,
          line: 10,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(1, 3)),
        const TerminalFilePathTarget(rawPath: '~/foo.png', fromOsc8: true),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(1, 4)),
        const TerminalFilePathTarget(
          rawPath: '/home/dev/main.dart',
          fromOsc8: true,
          line: 42,
          column: 7,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(1, 5)),
        const TerminalFilePathTarget(
          rawPath: '/tmp/100%ZZ/a.txt',
          fromOsc8: true,
        ),
      );
      // extractTerminalUrlAt still excludes file:// links.
      expect(extractTerminalUrlAt(terminal, const VtCellOffset(1, 0)), isNull);
    });

    test('matches home, absolute, explicit relative, and bare multi-segment paths', () {
      terminal.resize(120, 24);
      terminal.writeText('home ~/docs/notes.md here\r\n');
      terminal.writeText('abs /etc/hosts and /var/log/\r\n');
      terminal.writeText('rel ./scripts/build.sh and ../shared/config.yaml\r\n');
      terminal.writeText(
        'bare flutter/lib/features/terminal/presentation/widgets/terminal_switching_overlay.dart\r\n',
      );
      terminal.writeText('doc docs/dev/BACKLOG.md\r\n');

      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(8, 0)),
        const TerminalFilePathTarget(
          rawPath: '~/docs/notes.md',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(6, 1)),
        const TerminalFilePathTarget(rawPath: '/etc/hosts', fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(22, 1)),
        const TerminalFilePathTarget(rawPath: '/var/log/', fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(8, 2)),
        const TerminalFilePathTarget(
          rawPath: './scripts/build.sh',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(32, 2)),
        const TerminalFilePathTarget(
          rawPath: '../shared/config.yaml',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(20, 3)),
        const TerminalFilePathTarget(
          rawPath:
              'flutter/lib/features/terminal/presentation/widgets/terminal_switching_overlay.dart',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(10, 4)),
        const TerminalFilePathTarget(
          rawPath: 'docs/dev/BACKLOG.md',
          fromOsc8: false,
        ),
      );
    });

    test('handles punctuation boundaries, balanced parens/brackets, and line anchors', () {
      terminal.writeText('see (docs/dev/BACKLOG.md#L10-L20).\r\n');
      terminal.writeText('err:lib/main.dart:42:7, next\r\n');
      terminal.writeText('fn(/tmp/a.txt) and pages/[id]/page.tsx and img/mock(1).png\r\n');
      terminal.writeText('已保存：~/brain/mock_1.png（查看）\r\n');

      // Tap inside path and inside #L10-L20 anchor.
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(10, 0)),
        const TerminalFilePathTarget(
          rawPath: 'docs/dev/BACKLOG.md',
          fromOsc8: false,
          line: 10,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(26, 0)),
        const TerminalFilePathTarget(
          rawPath: 'docs/dev/BACKLOG.md',
          fromOsc8: false,
          line: 10,
        ),
      );
      // Tapping trailing ). returns null.
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(32, 0)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(33, 0)), isNull);

      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(19, 1)),
        const TerminalFilePathTarget(
          rawPath: 'lib/main.dart',
          fromOsc8: false,
          line: 42,
          column: 7,
        ),
      );

      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(6, 2)),
        const TerminalFilePathTarget(rawPath: '/tmp/a.txt', fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(25, 2)),
        const TerminalFilePathTarget(
          rawPath: 'pages/[id]/page.tsx',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(48, 2)),
        const TerminalFilePathTarget(
          rawPath: 'img/mock(1).png',
          fromOsc8: false,
        ),
      );

      // After CJK full-width colon (4 wide chars = 8 cells).
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(10, 3)),
        const TerminalFilePathTarget(
          rawPath: '~/brain/mock_1.png',
          fromOsc8: false,
        ),
      );
      // Tapping trailing full-width paren returns null.
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(26, 3)), isNull);
    });

    test('rejoins hard-wrapped file paths across dashes, mid-extension, CJK prefixes, and indents', () {
      // 1) Break after `-` with word-wrap gap
      final dashAfter = _createTerminal()..resize(60, 10);
      dashAfter.writeText(
        '\x1b[1;1H~/.gemini/antigravity-cli/brain/12345678-1234-4123-',
      );
      dashAfter.writeText('\x1b[2;1H8123-1234567890ab/mock_1.png');
      const expected1 =
          '~/.gemini/antigravity-cli/brain/12345678-1234-4123-8123-1234567890ab/mock_1.png';
      expect(
        extractTerminalTapTargetAt(dashAfter, const VtCellOffset(10, 0)),
        const TerminalFilePathTarget(rawPath: expected1, fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(dashAfter, const VtCellOffset(5, 1)),
        const TerminalFilePathTarget(rawPath: expected1, fromOsc8: false),
      );

      // 2) Break before `-` (`...12345678` + `-1234-...`)
      final dashBefore = _createTerminal()..resize(60, 10);
      dashBefore.writeText('\x1b[1;1H~/.gemini/antigravity-cli/brain/12345678');
      dashBefore.writeText('\x1b[2;1H-1234-4123-8123-1234567890ab/mock_1.png');
      expect(
        extractTerminalTapTargetAt(dashBefore, const VtCellOffset(10, 0)),
        const TerminalFilePathTarget(rawPath: expected1, fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(dashBefore, const VtCellOffset(5, 1)),
        const TerminalFilePathTarget(rawPath: expected1, fromOsc8: false),
      );

      // 3) CJK prefix + mid-extension wrap (`.pn` + `g`)
      final cjkWrap = _createTerminal()..resize(54, 10);
      cjkWrap.writeText(
        '\x1b[1;1H截图：~/.gemini/antigravity-cli/brain/mock_2b_inbox.pn',
      );
      cjkWrap.writeText('\x1b[2;1Hg');
      const expected3 = '~/.gemini/antigravity-cli/brain/mock_2b_inbox.png';
      expect(
        extractTerminalTapTargetAt(cjkWrap, const VtCellOffset(12, 0)),
        const TerminalFilePathTarget(rawPath: expected3, fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(cjkWrap, const VtCellOffset(0, 1)),
        const TerminalFilePathTarget(rawPath: expected3, fromOsc8: false),
      );

      // 4) Indented wrapped relative path
      final indented = _createTerminal()..resize(60, 10);
      indented.writeText(
        '\x1b[1;1H     flutter/lib/features/terminal/presentation/widgets/ter',
      );
      indented.writeText('\x1b[2;1H     minal_switching_overlay.dart');
      const expected4 =
          'flutter/lib/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
      expect(
        extractTerminalTapTargetAt(indented, const VtCellOffset(10, 0)),
        const TerminalFilePathTarget(rawPath: expected4, fromOsc8: false),
      );
      expect(
        extractTerminalTapTargetAt(indented, const VtCellOffset(10, 1)),
        const TerminalFilePathTarget(rawPath: expected4, fromOsc8: false),
      );
      // Tapping the leading indent spaces on row 1 returns null.
      expect(extractTerminalTapTargetAt(indented, const VtCellOffset(2, 1)), isNull);
    });

    test('URLs always take priority over file paths and non-paths are rejected', () {
      terminal.writeText(
        'url https://example.com/a/b/c and file /home/dev/notes.md\r\n',
      );
      terminal.writeText(
        'other ftp://foo/bar ftp://host:21/dir/file.txt ssh://workstation-a/tmp/a\r\n',
      );
      terminal.writeText('dates 2026/12/07 and 1/2 and /1/2/3 and /proc/1234\r\n');
      terminal.writeText('degenerate / //foo/bar ~/ ./ ../ foo/ README.md\r\n');

      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(22, 0)),
        const TerminalUrlTarget('https://example.com/a/b/c'),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(44, 0)),
        const TerminalFilePathTarget(
          rawPath: '/home/dev/notes.md',
          fromOsc8: false,
        ),
      );

      // Non-http URI schemes never match as file paths.
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(13, 1)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(33, 1)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(64, 1)), isNull);

      // All-numeric dates/fractions are rejected, while /proc/1234 is kept.
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(8, 2)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(22, 2)), isNull);
      expect(extractTerminalTapTargetAt(terminal, const VtCellOffset(31, 2)), isNull);
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(44, 2)),
        const TerminalFilePathTarget(rawPath: '/proc/1234', fromOsc8: false),
      );

      // Degenerate tokens are rejected.
      for (final x in [11, 15, 23, 26, 29, 34, 41]) {
        expect(
          extractTerminalTapTargetAt(terminal, VtCellOffset(x, 3)),
          isNull,
          reason: 'cell $x on degenerate row should return null',
        );
      }
    });

    test('does not glue stacked home paths or CLI flags onto a path', () {
      terminal.resize(34, 10);
      terminal.writeText('\x1b[1;1H~/.config/tunn/first_config_file.y');
      terminal.writeText('\x1b[2;1H~/other/second_file.yaml');

      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(4, 0)),
        const TerminalFilePathTarget(
          rawPath: '~/.config/tunn/first_config_file.y',
          fromOsc8: false,
        ),
      );
      expect(
        extractTerminalTapTargetAt(terminal, const VtCellOffset(4, 1)),
        const TerminalFilePathTarget(
          rawPath: '~/other/second_file.yaml',
          fromOsc8: false,
        ),
      );

      final flags = _createTerminal()..resize(40, 10);
      flags.writeText('\x1b[1;1Hopen docs/dev/guide.md');
      flags.writeText('\x1b[2;1H--very-long-command-line-flag-option');
      expect(
        extractTerminalTapTargetAt(flags, const VtCellOffset(10, 0)),
        const TerminalFilePathTarget(
          rawPath: 'docs/dev/guide.md',
          fromOsc8: false,
        ),
      );
      expect(extractTerminalTapTargetAt(flags, const VtCellOffset(5, 1)), isNull);
    });

    test('extractPlainTextFilePathAt recognises an inserted upload path', () {
      const token = '~/.cache/tunn.sh/uploads/2026-12-10/IMG_6340.png';
      expect(
        extractPlainTextFilePathAt('check $token please', 16),
        const TerminalFilePathTarget(rawPath: token, fromOsc8: false),
      );
    });

    test('isRemotePathShapedToken distinguishes remote paths from TUI tokens', () {
      expect(isRemotePathShapedToken('/help'), isFalse);
      expect(isRemotePathShapedToken('y/n'), isFalse);
      expect(isRemotePathShapedToken('foo/bar'), isFalse);
      expect(isRemotePathShapedToken('file.txt'), isFalse);
      expect(isRemotePathShapedToken('~/'), isFalse);
      expect(isRemotePathShapedToken('//foo/bar'), isFalse);
      expect(isRemotePathShapedToken('/tmp/a.txt'), isTrue);
      expect(isRemotePathShapedToken('~/.cache/x/a.png'), isTrue);
    });
  });
}
