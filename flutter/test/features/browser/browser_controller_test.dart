import 'package:conduit/features/browser/presentation/browser_controller.dart';
import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  group('normalizeBrowserUrl', () {
    test('prepends http:// to a bare node host and port', () {
      expect(normalizeBrowserUrl('laptop.tunn:8080'), 'http://laptop.tunn:8080');
    });

    test('keeps an explicit http:// scheme', () {
      expect(
        normalizeBrowserUrl('http://laptop.tunn:8080'),
        'http://laptop.tunn:8080',
      );
    });

    test('keeps an explicit https:// scheme, case-insensitively', () {
      expect(normalizeBrowserUrl('https://x.tunn/a'), 'https://x.tunn/a');
      expect(normalizeBrowserUrl('HTTPS://x.tunn/a'), 'HTTPS://x.tunn/a');
    });

    test('keeps a path and query while adding the missing scheme', () {
      expect(
        normalizeBrowserUrl('laptop.tunn:3000/app?q=1'),
        'http://laptop.tunn:3000/app?q=1',
      );
    });

    test('trims surrounding whitespace', () {
      expect(
        normalizeBrowserUrl('  laptop.tunn:8080  '),
        'http://laptop.tunn:8080',
      );
    });

    test('returns empty for blank input', () {
      expect(normalizeBrowserUrl(''), '');
      expect(normalizeBrowserUrl('   '), '');
    });

    test('auto-qualifies a bare room node name with the .tunn suffix', () {
      expect(
        normalizeBrowserUrl('laptop:8080', knownNodes: const ['laptop', 'gpu']),
        'http://laptop.tunn:8080',
      );
      expect(
        normalizeBrowserUrl('laptop', knownNodes: const ['laptop']),
        'http://laptop.tunn',
      );
      expect(
        normalizeBrowserUrl('laptop:3000/app?q=1', knownNodes: const ['laptop']),
        'http://laptop.tunn:3000/app?q=1',
      );
    });

    test('leaves a bare host that is not a room node alone', () {
      expect(
        normalizeBrowserUrl('example.com', knownNodes: const ['laptop']),
        'http://example.com',
      );
      expect(
        normalizeBrowserUrl('gpu:8080', knownNodes: const ['laptop']),
        'http://gpu:8080',
      );
    });

    test('leaves a dotted host and an explicit scheme untouched', () {
      expect(
        normalizeBrowserUrl('laptop.tunn:8080', knownNodes: const ['laptop']),
        'http://laptop.tunn:8080',
      );
      expect(
        normalizeBrowserUrl(
          'https://laptop.tunn',
          knownNodes: const ['laptop'],
        ),
        'https://laptop.tunn',
      );
    });

    test('does not qualify anything without a known-node list', () {
      expect(normalizeBrowserUrl('laptop:8080'), 'http://laptop:8080');
    });
  });

  group('browserLoadErrorHint', () {
    const offline = [
      RoomNode(name: 'gpu', online: false),
      RoomNode(name: 'laptop', online: true),
    ];

    test('points at the Room screen for an offline node', () {
      final hint = browserLoadErrorHint(
        const BrowserLoadError(
          url: 'http://gpu.tunn:3000',
          code: browserCannotConnectToHostErrorCode,
          message: 'Could not connect to the server.',
        ),
        offline,
      );
      expect(hint, contains('gpu'));
      expect(hint, contains('offline'));
    });

    test('points at the Room screen for an unknown node', () {
      final hint = browserLoadErrorHint(
        const BrowserLoadError(
          url: 'http://ghost.tunn:3000',
          code: browserCannotConnectToHostErrorCode,
          message: 'Could not connect to the server.',
        ),
        offline,
      );
      expect(hint, contains('ghost'));
    });

    test('points at the port for a connection refusal on another host', () {
      final hint = browserLoadErrorHint(
        const BrowserLoadError(
          url: 'http://example.com:9999',
          code: browserCannotConnectToHostErrorCode,
          message: 'Could not connect to the server.',
        ),
        offline,
      );
      expect(hint, contains('example.com'));
    });

    test('points at the port for an online node that refused the connection',
        () {
      final hint = browserLoadErrorHint(
        const BrowserLoadError(
          url: 'http://laptop.tunn:8080',
          code: browserCannotConnectToHostErrorCode,
          message: 'Could not connect to the server.',
        ),
        offline,
      );
      expect(hint, contains('laptop.tunn'));
    });

    test('gives no hint for an unrelated error code', () {
      expect(
        browserLoadErrorHint(
          const BrowserLoadError(
            url: 'http://laptop.tunn:8080',
            code: -1005,
            message: 'nope',
          ),
          offline,
        ),
        isNull,
      );
    });
  });
}
