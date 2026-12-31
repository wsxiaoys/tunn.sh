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

VtTerminal _termWithRows(int cols, List<String> rows, {int height = 10}) {
  final t = _createTerminal(cols: cols, rows: height);
  for (var i = 0; i < rows.length; i++) {
    t.writeText('\x1b[${i + 1};1H${rows[i]}');
  }
  return t;
}

String? _extractUrlAt(VtTerminal t, int x, int y, {VtFrame? frame}) =>
    switch (extractTerminalTapTargetAt(t, VtCellOffset(x, y), frame: frame)) {
      TerminalUrlTarget(:final url) => url,
      _ => null,
    };

void _expectUrl(VtTerminal t, int x, int y, Object? expected, {String? reason}) =>
    expect(_extractUrlAt(t, x, y), expected, reason: reason);

void _expectTarget(VtTerminal t, int x, int y, Object? expected, {String? reason}) =>
    expect(extractTerminalTapTargetAt(t, VtCellOffset(x, y)), expected, reason: reason);

TerminalFilePathTarget _file(String rawPath, {bool fromOsc8 = false, int? line, int? column}) =>
    TerminalFilePathTarget(rawPath: rawPath, fromOsc8: fromOsc8, line: line, column: column);

String _osc8(String uri, String label, {String params = ''}) =>
    '\x1b]8;$params;$uri\x1b\\$label\x1b]8;;\x1b\\';

void main() {
  group('extractTerminalTapTargetAt (URLs)', () {
    test('extracts single-line URLs, trims punctuation, handles CJK/emoji/IPv6, and rejects misses', () {
      const cases = [
        (80, 'Server running at http://localhost:5173/app\r\n', [(20, 0, 'http://localhost:5173/app')], <(int, int)>[]),
        (80, 'nothing to see http://x.test here\r\n', <(int, int, String)>[], [(0, 0), (5, 0), (30, 0)]),
        (80, 'see (http://localhost:3000).\r\n', [(10, 0, 'http://localhost:3000')], <(int, int)>[]),
        (80, 'http://[::1]:8080\r\n', [(8, 0, 'http://[::1]:8080')], <(int, int)>[]),
        (80, 'http://localhost:5173\r\n', <(int, int, String)>[], [(0, 9999), (9999, 0)]),
        (80, 'http://127.0.0.1:8080/a%20b\r\n', [(15, 0, 'http://127.0.0.1:8080/a%20b')], <(int, int)>[]),
        (40, '🔗 http://localhost:5173/app\r\n', [(3, 0, 'http://localhost:5173/app'), (27, 0, 'http://localhost:5173/app')], [(0, 0), (1, 0)]),
        (80, 'link [https://example.com/foo] done\r\n', [(10, 0, 'https://example.com/foo')], <(int, int)>[]),
        (80, 'http://[::1]:8080 and http://[::1]\r\n', [(8, 0, 'http://[::1]:8080'), (25, 0, 'http://[::1]')], <(int, int)>[]),
        (80, 'bare https:// and http:/// and https://.\r\n', <(int, int, String)>[], [(6, 0), (20, 0), (33, 0)]),
      ];
      for (final (cols, text, hits, misses) in cases) {
        final t = _createTerminal(cols: cols)..writeText(text);
        for (final (x, y, expected) in hits) {
          _expectUrl(t, x, y, expected, reason: 'hit ($x,$y) in "$text"');
        }
        for (final (x, y) in misses) {
          _expectUrl(t, x, y, isNull, reason: 'miss ($x,$y) in "$text"');
        }
      }

      final cjk = _createTerminal()
        ..writeText('http://127.0.0.1:8080/（绑定 0.0.0.0, 局域网内可用本机 IP 访问）\r\n');
      final url = _extractUrlAt(cjk, 15, 0);
      expect(url, 'http://127.0.0.1:8080/');
      expect(rewriteLoopbackForNode(url!, 'laptop'), 'http://laptop.tunn:8080/');
    });

    test('rejoins soft-wrapped URLs across EL 0, wide CJK, multi-row OAuth, and stray │ prompts', () {
      const oauth =
          'https://accounts.google.com/o/oauth2/v2/auth?response_type=code&client_id=1234567890'
          '&scope=openid+https://www.googleapis.com/auth/userinfo.email&redirect_uri=http://localhost:8080/cb';
      const strayUrl = 'https://accounts.google.com/o/oauth2/v2/auth?id=1';

      const softCases = [
        (20, 24, 'http://localhost:5173/some/long/path', [1], [(5, 0), (5, 1)], <(int, int)>[], 'http://localhost:5173/some/long/path'),
        (24, 10, 'https://example.com/some/very/long/path\x1b[K\r\n', [1], [(4, 0), (4, 1)], <(int, int)>[], 'https://example.com/some/very/long/path'),
        (40, 10, '打开这个链接https://example.com/long/path/after-cjk\r\n', <int>[], [(39, 0), (12, 0), (3, 1)], [(10, 0), (11, 0)], 'https://example.com/long/path/after-cjk'),
        (44, 10, '$oauth\r\n', [1, 2, 3], [(2, 0), (2, 1), (2, 2), (2, 3), (2, 4)], <(int, int)>[], oauth),
        (36, 10, '│ \$ curl $strayUrl\r\n', [1], [(12, 0), (4, 1)], [(0, 0)], strayUrl),
        (36, 10, 'INFO │ boot complete\r\nINFO │ $strayUrl\r\n', [2], [(12, 1), (4, 2)], <(int, int)>[], strayUrl),
      ];
      for (final (cols, rows, text, wrappedRows, hits, misses, expected) in softCases) {
        final t = _createTerminal(cols: cols, rows: rows)..writeText(text);
        final frameRows = t.captureFrame().viewportRows;
        for (final r in wrappedRows) {
          expect(frameRows[r].isWrapped, isTrue, reason: 'row $r wrapped');
        }
        for (final (x, y) in hits) {
          _expectUrl(t, x, y, expected, reason: 'hit ($x,$y)');
        }
        for (final (x, y) in misses) {
          _expectUrl(t, x, y, isNull, reason: 'miss ($x,$y)');
        }
      }
    });

    test('rejoins hard-wrapped, TUI-margined, boxed, quoted, indented, scrollbar, and OAuth URLs', () {
      const oauthShort = 'https://accounts.google.com/o/oauth2/v2/auth?client_id=1234567890&scope=openid';
      const r76_0 = 'https://accounts.google.com/o/oauth2/v2/auth?response_type=code&client_id=12';
      const r76_1 = '34567890-abcdefg.apps.googleusercontent.com&redirect_uri=http://localhost:80';
      const r76_2 = '80/callback&scope=openid+https://www.googleapis.com/auth/userinfo.email&stat';
      const r76_3 = 'e=xyz12345';
      expect([r76_0.length, r76_1.length, r76_2.length], [76, 76, 76]);

      const cases = [
        // (cols, rows, hits, misses, expected, checkNotWrapped)
        (30, ['See https://github.com/wsxiaoy', 's/tunn.sh/pull/384/files?w=1'], [(6, 0), (29, 0), (0, 1), (20, 1)], [(1, 0), (29, 1)], 'https://github.com/wsxiaoys/tunn.sh/pull/384/files?w=1', true),
        (24, ['https://accounts.example', '.com/o/oauth2/v2/auth?cl', 'ient_id=1234567890&scope', '=openid done.'], [(3, 0), (3, 1), (3, 2), (3, 3)], [(10, 3)], 'https://accounts.example.com/o/oauth2/v2/auth?client_id=1234567890&scope=openid', false),
        (30, ['https://example.com/a/very/lo', 'ng/path/to/resource'], [(5, 0), (5, 1)], <(int, int)>[], 'https://example.com/a/very/long/path/to/resource', false),
        (32, ['- https://example.com/some/lon', '  g/indented/path?a=1'], [(8, 0), (6, 1)], [(0, 1)], 'https://example.com/some/long/indented/path?a=1', false),
        (32, ['│ https://example.com/a/long │', '│ /boxed/url?x=1             │'], [(5, 0), (5, 1)], [(0, 0), (29, 0)], 'https://example.com/a/long/boxed/url?x=1', false),
        (30, ['┌────────────────────────────┐', '│ https://example.com/a/long │', '│ /boxed/url?x=1             │', '└────────────────────────────┘'], [(5, 1), (5, 2)], [(0, 1), (29, 1), (29, 2)], 'https://example.com/a/long/boxed/url?x=1', false),
        (40, ['https://example.com/left│right-pane', '/pane/path              │other-text'], [(4, 0), (4, 1)], [(24, 0), (26, 0)], 'https://example.com/left/pane/path', false),
        (30, ['https://auth.example/go?next=', 'https://app.example/done'], [(5, 0), (5, 1)], <(int, int)>[], 'https://auth.example/go?next=https://app.example/done', false),
        (52, ['https://accounts.google.com/o/oauth2/v2/auth?scope=', 'openid+https://www.googleapis.com/auth/cloud-plat+', 'https://www.googleapis.com/auth/userinfo.email%20', 'https://www.googleapis.com/auth/userinfo.profile'], [(4, 0), (4, 1), (4, 2), (4, 3)], <(int, int)>[], 'https://accounts.google.com/o/oauth2/v2/auth?scope=openid+https://www.googleapis.com/auth/cloud-plat+https://www.googleapis.com/auth/userinfo.email%20https://www.googleapis.com/auth/userinfo.profile', false),
        (48, ['https://auth.example.com/authorize?scope=openid,', 'https://www.googleapis.com/auth/userinfo.email'], [(5, 0), (5, 1)], <(int, int)>[], 'https://auth.example.com/authorize?scope=openid,https://www.googleapis.com/auth/userinfo.email', false),
        (60, ['https://accounts.google.', 'com/o/oauth2/v2/auth-endpoint-for-google-', 'cloud-sdk-authentication/', 'authorize-interactive-browser-session?', 'client_id=1234567890-abcdef&', 'redirect_uri=http://localhost:8080/cb'], [(4, 0), (4, 1), (4, 2), (4, 3), (4, 4), (4, 5)], <(int, int)>[], 'https://accounts.google.com/o/oauth2/v2/auth-endpoint-for-google-cloud-sdk-authentication/authorize-interactive-browser-session?client_id=1234567890-abcdef&redirect_uri=http://localhost:8080/cb', false),
        (56, ['┌────────────────────────────────────────────────────┐', '│  https://accounts.google.com/o/oauth2/v2/auth      │', '│  ?client_id=1234567890-abcdefg                     │', '│  &redirect_uri=http://localhost:8080/oauth2/cb     │', '│  /callback/complete                                │', '└────────────────────────────────────────────────────┘'], [(5, 1), (5, 2), (5, 3), (5, 4)], [(0, 1), (53, 1)], 'https://accounts.google.com/o/oauth2/v2/auth?client_id=1234567890-abcdefg&redirect_uri=http://localhost:8080/oauth2/cb/callback/complete', false),
        (56, ['  ⎿  https://accounts.google.com/o/oauth2/v2/auth?respo', '     nse_type=code&client_id=1234567890&scope=openid'], [(8, 0), (8, 1)], [(2, 0), (2, 1)], 'https://accounts.google.com/o/oauth2/v2/auth?response_type=code&client_id=1234567890&scope=openid', false),
        (56, ['  ⎿  Go to the following link in your browser:', '         https://accounts.google.com/o/oauth2/v2/auth?', '     client_id=1234567890&redirect_uri=http://localhos', '     t:8080/callback&scope=openid'], [(12, 1), (10, 2), (10, 3)], <(int, int)>[], 'https://accounts.google.com/o/oauth2/v2/auth?client_id=1234567890&redirect_uri=http://localhost:8080/callback&scope=openid', false),
        (120, [r76_0, r76_1, r76_2, r76_3], [(3, 0), (3, 1), (3, 2), (3, 3)], <(int, int)>[], '$r76_0$r76_1$r76_2$r76_3', false),
        (48, ['  ▎ https://accounts.google.com/o/oauth2/v2/au', '  ▎ th?client_id=1234567890&scope=openid'], [(6, 0), (6, 1)], [(2, 0)], oauthShort, false),
        (46, ['> https://accounts.google.com/o/oauth2/v2/au', '> th?client_id=1234567890&scope=openid'], [(5, 0), (5, 1)], [(0, 0)], oauthShort, false),
        (50, ['+----------------------------------------------+', '| https://accounts.google.com/o/oauth2/v2/au   |', '| th?client_id=1234567890&scope=openid         |', '+----------------------------------------------+'], [(5, 1), (5, 2)], [(0, 1), (47, 1)], oauthShort, false),
        (40, ['https://accounts.google.com/o/oauth2/v2█', '/auth?client_id=1234567890&scope=openid│', '+https://www.googleapis.com/auth/email  ', '&state=xyz123                           '], [(4, 0), (4, 1), (4, 2), (4, 3)], [(39, 0), (39, 1)], 'https://accounts.google.com/o/oauth2/v2/auth?client_id=1234567890&scope=openid+https://www.googleapis.com/auth/email&state=xyz123', false),
        (52, ['            https://accounts.google.com/o/oauth2/v2/', '            auth?client_id=1234567890&scope=openid'], [(15, 0), (15, 1)], [(4, 1)], 'https://accounts.google.com/o/oauth2/v2/auth?client_id=1234567890&scope=openid', false),
        (52, ['  Preview: https://accounts.google.com/o/oauth2/v2/', '           auth?client_id=1234567890&scope=openid'], [(14, 0), (14, 1)], [(4, 0), (4, 1)], 'https://accounts.google.com/o/oauth2/v2/auth?client_id=1234567890&scope=openid', false),
        (40, ['See http:/', '/localhost:8085/very/long/callback/path'], [(5, 0), (5, 1)], <(int, int)>[], 'http://localhost:8085/very/long/callback/path', false),
        (56, ['https://accounts.google.com/o/oauth2/v2/auth?client_id=', '6qr4p6gpi6hn506pt8ejuq83di341hur.apps.', 'googleusercontent.com&scope=openid'], [(5, 0), (5, 1), (5, 2)], <(int, int)>[], 'https://accounts.google.com/o/oauth2/v2/auth?client_id=6qr4p6gpi6hn506pt8ejuq83di341hur.apps.googleusercontent.com&scope=openid', false),
      ];

      for (final (cols, rows, hits, misses, expected, checkNotWrapped) in cases) {
        final t = _termWithRows(cols, rows, height: rows.length + 4);
        if (checkNotWrapped) {
          expect(t.captureFrame().viewportRows[1].isWrapped, isFalse);
        }
        for (final (x, y) in hits) {
          _expectUrl(t, x, y, expected, reason: 'hit ($x,$y) for $expected');
        }
        for (final (x, y) in misses) {
          _expectUrl(t, x, y, isNull, reason: 'miss ($x,$y) for $expected');
        }
      }
    });

    test('does not over-join stacked URLs, prose, closed delimiters, labels, bullets, prompts, or route/path logs', () {
      const stackedCases = [
        (30, ['https://example.com/first-link', 'https://example.com/second-url'], (5, 0), 'https://example.com/first-link', (5, 1), 'https://example.com/second-url', <(int, int)>[]),
        (31, ['https://example.com/first-link,', 'https://example.com/second-url'], (5, 0), 'https://example.com/first-link', (5, 1), 'https://example.com/second-url', <(int, int)>[]),
        (30, ['https://example.com/dir-one/  ', 'https://example.com/dir-two/  '], (5, 0), 'https://example.com/dir-one/', (5, 1), 'https://example.com/dir-two/', <(int, int)>[]),
        (36, ['  Local:   http://localhost:5173/', '  Network: http://192.168.1.5:5173/'], (15, 0), 'http://localhost:5173/', (15, 1), 'http://192.168.1.5:5173/', <(int, int)>[]),
        (40, ['  Local:   http://localhost:5173/', '  Network: http://192.168.1.5:5173/'], (15, 0), 'http://localhost:5173/', (15, 1), 'http://192.168.1.5:5173/', <(int, int)>[]),
        (32, ['- https://example.com/first-link', '- https://example.com/second-url'], (6, 0), 'https://example.com/first-link', (6, 1), 'https://example.com/second-url', [(0, 1)]),
        (34, ['  - https://example.com/first-link', '  - https://example.com/second-url'], (8, 0), 'https://example.com/first-link', (8, 1), 'https://example.com/second-url', [(2, 1)]),
        (33, ['1. https://example.com/first-link', '2. https://example.com/second-url'], (8, 0), 'https://example.com/first-link', (8, 1), 'https://example.com/second-url', [(0, 1)]),
      ];
      for (final (cols, rows, hit0, exp0, hit1, exp1, misses) in stackedCases) {
        final t = _termWithRows(cols, rows);
        _expectUrl(t, hit0.$1, hit0.$2, exp0);
        _expectUrl(t, hit1.$1, hit1.$2, exp1);
        for (final (mx, my) in misses) {
          _expectUrl(t, mx, my, isNull);
        }
      }

      const noJoinCases = [
        (40, ['https://example.com/short', 'continuation-looking-word'], (5, 0), 'https://example.com/short', (5, 1)),
        (32, ['https://example.com/auth/sign-in', 'Then open your browser to finish'], (5, 0), 'https://example.com/auth/sign-in', (2, 1)),
        (30, ['See https://example.com/guide.', 'Run make test'], (8, 0), 'https://example.com/guide', (1, 1)),
        (30, ['See https://example.com/guide.', 'Done!'], (8, 0), 'https://example.com/guide', (1, 1)),
        (32, ['(https://example.com/auth/login)', 'Done!'], (5, 0), 'https://example.com/auth/login', (1, 1)),
        (32, ['[https://example.com/auth/login]', 'next-token'], (5, 0), 'https://example.com/auth/login', (1, 1)),
        (32, ["'https://example.com/auth/login'", 'next-token'], (5, 0), 'https://example.com/auth/login', (1, 1)),
        (32, ['https://example.com/auth/sign-in', 'Status: 200 OK'], (5, 0), 'https://example.com/auth/sign-in', (2, 1)),
        (24, ['https://example.com/api/', 'Status: 200 OK'], (5, 0), 'https://example.com/api/', (2, 1)),
        (25, ['https://example.com/auth/', 'Then open your browser'], (5, 0), 'https://example.com/auth/', (2, 1)),
        (32, ['\$ curl https://example.com/paths', '\$ ls -la'], (12, 0), 'https://example.com/paths', (0, 1)),
        (40, ['Listening on http://localhost:5173', '/api/v1/health -> 200 OK'], (16, 0), 'http://localhost:5173', (2, 1)),
        (80, ['Serving at http://127.0.0.1:8080/', '/Users/dev/my-long-project-name/packages/web/dist/index.html'], (15, 0), 'http://127.0.0.1:8080/', (5, 1)),
        (40, ['Visit https://example.com/docs.', 'configuration-file-path is /etc/tunn'], (10, 0), 'https://example.com/docs', (5, 1)),
        (120, ['Here is the status dashboard link you requested for the east production run:', 'https://example.com/deployments/2026/04/status-dashboard-production-east-1', 'make sure you are signed into VPN before opening this dashboard link.'], (10, 1), 'https://example.com/deployments/2026/04/status-dashboard-production-east-1', (2, 2)),
      ];
      for (final (cols, rows, hit, expected, miss) in noJoinCases) {
        final t = _termWithRows(cols, rows);
        _expectUrl(t, hit.$1, hit.$2, expected);
        _expectUrl(t, miss.$1, miss.$2, isNull);
      }
    });
  });

  group('rewriteLoopbackForNode & isLoopbackUrl', () {
    test('rewrites loopback hosts and checks loopback classification', () {
      const rewrites = [
        ('http://localhost:5173/app?a=1#top', 'box', 'http://box.tunn:5173/app?a=1#top'),
        ('http://127.0.0.1:8080', 'box', 'http://box.tunn:8080'),
        ('https://0.0.0.0:9000/x', 'box', 'https://box.tunn:9000/x'),
        ('http://[::1]:3000/y', 'box', 'http://box.tunn:3000/y'),
        ('http://localhost', 'box', 'http://box.tunn'),
        ('https://example.com:8443/x', 'box', 'https://example.com:8443/x'),
        ('http://gpu.tunn:8080', 'box', 'http://gpu.tunn:8080'),
        ('http://localhost:5173', '  ', 'http://localhost:5173'),
      ];
      for (final (url, node, expected) in rewrites) {
        expect(rewriteLoopbackForNode(url, node), expected);
      }

      const loopbacks = [
        ('http://localhost:5173/x', true),
        ('http://127.0.0.1:8080', true),
        ('http://0.0.0.0:3000', true),
        ('http://[::1]:5173', true),
        ('https://github.com/x', false),
        ('http://box.tunn:5173', false),
      ];
      for (final (url, expected) in loopbacks) {
        expect(isLoopbackUrl(url), expected, reason: url);
      }
    });
  });

  group('OSC 8 hyperlinks', () {
    const pr = 'https://github.com/wsxiaoys/tunn.sh/pull/376';

    test('resolves OSC 8 hyperlinks, respects boundaries/params/SGR/wrapping, and rejects invalid targets', () {
      final label = _createTerminal()..writeText('see ${_osc8(pr, '#376')} now\r\n');
      expect(label.captureFrame().viewportRows[0].text, 'see #376 now');
      for (var x = 4; x < 8; x++) {
        _expectUrl(label, x, 0, pr);
      }
      for (final (x, y) in const [(3, 0), (8, 0), (-1, 0), (0, 9999), (9999, 0)]) {
        _expectTarget(label, x, y, isNull);
      }

      const semiUri = 'https://example.com/a;b=1?x=2';
      final huge = 'https://example.com/${'a' * 10000}';
      final cases = [
        ('see #376 now\r\n', 5, null, null),
        ('\x1b]8;id=pr376;$pr\x07#376\x1b]8;;\x07\r\n', 1, pr, null),
        ('${_osc8(semiUri, 'link')}\r\n', 0, semiUri, null),
        ('${_osc8(pr, 'https://example.com/other')}\r\n', 10, pr, null),
        ('${_osc8(pr, '#376')} http://localhost:5173/app\r\n', 10, 'http://localhost:5173/app', null),
        ('\x1b]8;;$pr\x1b\\\x1b[1m#3\x1b[0m76\x1b]8;;\x1b\\\r\n', 3, pr, null),
        ('${_osc8('mailto:a@example.com', 'mail')}\r\n', 0, null, null),
        ('${_osc8('file:///etc/passwd', 'file')}\r\n', 0, null, null),
        ('${_osc8(huge, '#1')}\r\n', 0, null, '#1'),
      ];
      for (final (input, x, expected, expectedRowText) in cases) {
        final t = _createTerminal()..writeText(input);
        if (expectedRowText != null) {
          expect(t.captureFrame().viewportRows[0].text, expectedRowText);
        }
        _expectUrl(t, x, 0, expected);
      }

      final marked = _createTerminal()..writeText('a${_osc8(pr, 'a')}\r\n');
      final row = marked.captureFrame().viewportRows[0];
      expect(row.cells[0], row.cells[1]);
      expect(row.hasHyperlinkAt(0), isFalse);
      expect(row.hasHyperlinkAt(1), isTrue);

      final wrapped = _createTerminal(cols: 20, rows: 10)
        ..writeText('${_osc8(pr, 'https://github.com/wsxiaoys/tunn.sh')}\r\n');
      _expectUrl(wrapped, 4, 0, pr);
      _expectUrl(wrapped, 4, 1, pr);
    });
  });

  group('extractTerminalTapTargetAt (file paths)', () {
    test('parses valid OSC 8 file:// URIs and rejects degenerate ones', () {
      final t = _createTerminal();
      const valid = [
        ('file:///etc/hosts', 'hosts', '/etc/hosts', null, null),
        ('file://localhost/tmp/my%20file.png', 'img', '/tmp/my file.png', null, null),
        ('file://workstation-a/home/dev/a.md#L10-L20', 'doc', '/home/dev/a.md', 10, null),
        ('file://~/foo.png', 'home', '~/foo.png', null, null),
        ('file:///home/dev/main.dart:42:7', 'src', '/home/dev/main.dart', 42, 7),
        ('file:///tmp/100%ZZ/a.txt', 'badpct', '/tmp/100%ZZ/a.txt', null, null),
      ];
      const invalid = [
        ('file://', 'e'), ('file://workstation-a', 'f'), ('file://#a/b', 'g'),
        ('file://?a=/b', 'h'), ('file:relative', 'i'), ('javascript:alert(1)', 'j'), ('data:text/plain,hi', 'k'),
      ];
      for (final (uri, label, _, _, _) in valid) {
        t.writeText('${_osc8(uri, label)}\r\n');
      }
      for (final (uri, label) in invalid) {
        t.writeText('${_osc8(uri, label)}\r\n');
      }
      for (var r = 0; r < valid.length; r++) {
        final (_, _, path, line, col) = valid[r];
        _expectTarget(t, 1, r, _file(path, fromOsc8: true, line: line, column: col));
      }
      for (var r = valid.length; r < valid.length + invalid.length; r++) {
        _expectTarget(t, 0, r, isNull);
      }
      _expectUrl(t, 1, 0, isNull);
    });

    test('matches home, absolute, relative, bare paths, punctuation boundaries, and line anchors', () {
      final t = _createTerminal(cols: 120);
      for (final line in const [
        'home ~/docs/notes.md here',
        'abs /etc/hosts and /var/log/',
        'rel ./scripts/build.sh and ../shared/config.yaml',
        'bare flutter/lib/features/terminal/presentation/widgets/terminal_switching_overlay.dart',
        'doc docs/dev/BACKLOG.md',
        'see (docs/dev/BACKLOG.md#L10-L20).',
        'err:lib/main.dart:42:7, next',
        'fn(/tmp/a.txt) and pages/[id]/page.tsx and img/mock(1).png',
        '已保存：~/brain/mock_1.png（查看）',
      ]) {
        t.writeText('$line\r\n');
      }

      for (final (x, y, target) in <(int, int, Object?)>[
        (8, 0, _file('~/docs/notes.md')),
        (6, 1, _file('/etc/hosts')),
        (22, 1, _file('/var/log/')),
        (8, 2, _file('./scripts/build.sh')),
        (32, 2, _file('../shared/config.yaml')),
        (20, 3, _file('flutter/lib/features/terminal/presentation/widgets/terminal_switching_overlay.dart')),
        (10, 4, _file('docs/dev/BACKLOG.md')),
        (10, 5, _file('docs/dev/BACKLOG.md', line: 10)),
        (26, 5, _file('docs/dev/BACKLOG.md', line: 10)),
        (32, 5, isNull),
        (33, 5, isNull),
        (19, 6, _file('lib/main.dart', line: 42, column: 7)),
        (6, 7, _file('/tmp/a.txt')),
        (25, 7, _file('pages/[id]/page.tsx')),
        (48, 7, _file('img/mock(1).png')),
        (10, 8, _file('~/brain/mock_1.png')),
        (26, 8, isNull),
      ]) {
        _expectTarget(t, x, y, target, reason: 'cell ($x,$y)');
      }
    });

    test('rejoins hard-wrapped file paths across dashes, mid-extension, CJK prefixes, and indents', () {
      const uuidPath = '~/.gemini/antigravity-cli/brain/12345678-1234-4123-8123-1234567890ab/mock_1.png';
      const cases = [
        (60, ['~/.gemini/antigravity-cli/brain/12345678-1234-4123-', '8123-1234567890ab/mock_1.png'], [(10, 0), (5, 1)], uuidPath, null),
        (60, ['~/.gemini/antigravity-cli/brain/12345678', '-1234-4123-8123-1234567890ab/mock_1.png'], [(10, 0), (5, 1)], uuidPath, null),
        (54, ['截图：~/.gemini/antigravity-cli/brain/mock_2b_inbox.pn', 'g'], [(12, 0), (0, 1)], '~/.gemini/antigravity-cli/brain/mock_2b_inbox.png', null),
        (60, ['     flutter/lib/features/terminal/presentation/widgets/ter', '     minal_switching_overlay.dart'], [(10, 0), (10, 1)], 'flutter/lib/features/terminal/presentation/widgets/terminal_switching_overlay.dart', (2, 1)),
      ];
      for (final (cols, rows, hits, expected, miss) in cases) {
        final t = _termWithRows(cols, rows);
        for (final (x, y) in hits) {
          _expectTarget(t, x, y, _file(expected));
        }
        if (miss != null) _expectTarget(t, miss.$1, miss.$2, isNull);
      }
    });

    test('URLs take priority over file paths, non-paths are rejected, and stacked paths/flags stay separate', () {
      final t = _createTerminal()
        ..writeText('url https://example.com/a/b/c and file /home/dev/notes.md\r\n')
        ..writeText('other ftp://foo/bar ftp://host:21/dir/file.txt ssh://workstation-a/tmp/a\r\n')
        ..writeText('dates 2026/12/07 and 1/2 and /1/2/3 and /proc/1234\r\n')
        ..writeText('degenerate / //foo/bar ~/ ./ ../ foo/ README.md\r\n');

      _expectTarget(t, 22, 0, const TerminalUrlTarget('https://example.com/a/b/c'));
      _expectTarget(t, 44, 0, _file('/home/dev/notes.md'));
      for (final (x, y) in const [
        (13, 1), (33, 1), (64, 1),
        (8, 2), (22, 2), (31, 2),
        (11, 3), (15, 3), (23, 3), (26, 3), (29, 3), (34, 3), (41, 3),
      ]) {
        _expectTarget(t, x, y, isNull, reason: 'miss ($x,$y)');
      }
      _expectTarget(t, 44, 2, _file('/proc/1234'));

      final stacked = _termWithRows(34, const ['~/.config/tunn/first_config_file.y', '~/other/second_file.yaml']);
      _expectTarget(stacked, 4, 0, _file('~/.config/tunn/first_config_file.y'));
      _expectTarget(stacked, 4, 1, _file('~/other/second_file.yaml'));

      final flags = _termWithRows(40, const ['open docs/dev/guide.md', '--very-long-command-line-flag-option']);
      _expectTarget(flags, 10, 0, _file('docs/dev/guide.md'));
      _expectTarget(flags, 5, 1, isNull);
    });

    test('extractPlainTextFilePathAt and isRemotePathShapedToken handle upload paths and TUI tokens', () {
      const token = '~/.cache/tunn.sh/uploads/2026-12-10/IMG_6340.png';
      expect(extractPlainTextFilePathAt('check $token please', 16), _file(token));

      for (final (input, expected) in const [
        ('/help', false), ('y/n', false), ('foo/bar', false), ('file.txt', false),
        ('~/', false), ('//foo/bar', false), ('/tmp/a.txt', true), ('~/.cache/x/a.png', true),
        (r'C:\dir\file.go', true), ('C:/dir/file.go', true), (r'~\docs\a.png', true),
        (r'C:\', false), (r'src\main.go', false), (r'\\server\share\a.go', false), (r'\\?\C:\a.go', false),
      ]) {
        expect(isRemotePathShapedToken(input), expected, reason: input);
      }
    });

    test('extracts Windows drive and backslash paths with line/col, preserves error:/foo/bar.go:10, and rejects UNC/device paths', () {
      final t = _createTerminal(cols: 120);
      for (final line in const [
        r'abs C:\dir\file.go:12:4 and C:/dir/file.go:12 and (C:\dir\doc.md#L10-L20).',
        r'rel .\src\main.go and ..\shared\config.yaml and src\main.go:42:7',
        r'home ~\docs\notes.md and prefixed err:C:\foo\bar.go:9',
        'posix error:/foo/bar.go:10 here',
        r'unc \\server\share\file.go and \\server\share and //server/share/file.go',
        r'dev \\?\C:\dir\file.go and \\.\pipe\foo and \??\C:\dir\file.go',
        r'degenerate C:\ C:/ .\ ..\ foo\ 2026\12\07',
      ]) {
        t.writeText('$line\r\n');
      }

      for (final (x, y, target) in <(int, int, Object?)>[
        (8, 0, _file(r'C:\dir\file.go', line: 12, column: 4)),
        (32, 0, _file('C:/dir/file.go', line: 12)),
        (56, 0, _file(r'C:\dir\doc.md', line: 10)),
        (8, 1, _file(r'.\src\main.go')),
        (28, 1, _file(r'..\shared\config.yaml')),
        (52, 1, _file(r'src\main.go', line: 42, column: 7)),
        (10, 2, _file(r'~\docs\notes.md')),
        (44, 2, _file(r'C:\foo\bar.go', line: 9)),
        (16, 3, _file('/foo/bar.go', line: 10)),
        // UNC & Win32/NT device paths must never match.
        (6, 4, isNull),
        (15, 4, isNull),
        (34, 4, isNull),
        (55, 4, isNull),
        (6, 5, isNull),
        (12, 5, isNull),
        (30, 5, isNull),
        (46, 5, isNull),
        (54, 5, isNull),
        // Degenerate / date-like backslash tokens must not match.
        (12, 6, isNull),
        (16, 6, isNull),
        (20, 6, isNull),
        (24, 6, isNull),
        (28, 6, isNull),
        (36, 6, isNull),
      ]) {
        _expectTarget(t, x, y, target, reason: 'cell ($x,$y)');
      }

      // OSC 8 Windows drive path works and never strips C:; UNC OSC 8 is rejected.
      final oscTerm = _createTerminal()
        ..writeText('${_osc8('file:///C:/dir/file.go:12:4', 'winfile')}\r\n')
        ..writeText('${_osc8('file:////server/share/file.go', 'uncfile')}\r\n');
      _expectTarget(oscTerm, 1, 0, _file('/C:/dir/file.go', fromOsc8: true, line: 12, column: 4));
      _expectTarget(oscTerm, 1, 1, isNull);
    });
  });
}
