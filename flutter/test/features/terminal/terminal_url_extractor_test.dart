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
}
