import 'package:conduit/features/terminal/domain/terminal_url_extractor.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter_test/flutter_test.dart';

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
}
