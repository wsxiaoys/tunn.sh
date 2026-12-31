import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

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

  group('formatBrowserDisplayUrl', () {
    test('strips the http:// and https:// scheme', () {
      expect(
        formatBrowserDisplayUrl('http://grafana.tunn:3000'),
        'grafana.tunn:3000',
      );
      expect(
        formatBrowserDisplayUrl('https://example.com/x'),
        'example.com/x',
      );
    });

    test('strips a lone trailing slash after the authority', () {
      expect(
        formatBrowserDisplayUrl('http://grafana.tunn:3000/'),
        'grafana.tunn:3000',
      );
      expect(formatBrowserDisplayUrl('https://example.com/'), 'example.com');
    });

    test('keeps a trailing slash that closes a real path', () {
      expect(
        formatBrowserDisplayUrl('http://grafana.tunn:3000/dashboards/'),
        'grafana.tunn:3000/dashboards/',
      );
    });

    test('preserves ports, paths, queries and fragments', () {
      expect(
        formatBrowserDisplayUrl('http://grafana.tunn:3000/dashboards'),
        'grafana.tunn:3000/dashboards',
      );
      expect(
        formatBrowserDisplayUrl('http://laptop.tunn:3000/app?q=1'),
        'laptop.tunn:3000/app?q=1',
      );
      expect(
        formatBrowserDisplayUrl('https://example.com/a#frag'),
        'example.com/a#frag',
      );
      expect(
        formatBrowserDisplayUrl('http://host:8080/?q=1'),
        'host:8080/?q=1',
      );
    });

    test('is case-insensitive about the scheme', () {
      expect(
        formatBrowserDisplayUrl('HTTPS://Example.com/Path'),
        'Example.com/Path',
      );
    });

    test('returns empty for blank input', () {
      expect(formatBrowserDisplayUrl(''), '');
      expect(formatBrowserDisplayUrl('   '), '');
    });

    test('leaves a non-HTTP input untouched', () {
      expect(formatBrowserDisplayUrl('laptop:8080'), 'laptop:8080');
      expect(formatBrowserDisplayUrl('ftp://host/x'), 'ftp://host/x');
      expect(formatBrowserDisplayUrl('about:blank'), 'about:blank');
    });
  });

  group('browserLoadErrorHint', () {
    const offline = [
      RoomNode(name: 'gpu', status: NodeStatus.offline),
      RoomNode(name: 'laptop', status: NodeStatus.online),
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

    test('points at the port for Android WebView ERROR_CONNECT (-6)', () {
      final hint = browserLoadErrorHint(
        const BrowserLoadError(
          url: 'http://laptop.tunn:8080',
          code: browserAndroidCannotConnectErrorCode,
          message: 'net::ERR_CONNECTION_REFUSED',
        ),
        offline,
      );
      expect(hint, contains('Nothing answered on laptop.tunn'));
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

    test('uses the fallback URL when the failure carries none', () {
      // A provisional failure arrives with an empty URL; the tab's own address
      // stands in, so the hint still names the node the user asked for.
      final hint = browserLoadErrorHint(
        const BrowserLoadError(
          url: '',
          code: browserCannotConnectToHostErrorCode,
          message: 'Could not connect to the server.',
        ),
        offline,
        fallbackUrl: 'http://gpu.tunn:3000',
      );
      expect(hint, contains('gpu'));
      expect(hint, contains('offline'));
    });

    test('still gives no hint without a URL or a fallback', () {
      expect(
        browserLoadErrorHint(
          const BrowserLoadError(
            url: '',
            code: browserCannotConnectToHostErrorCode,
            message: 'x',
          ),
          offline,
        ),
        isNull,
      );
    });
  });

  group('browserLoadErrorTitle', () {
    const nodes = [
      RoomNode(name: 'gpu', status: NodeStatus.offline),
      RoomNode(name: 'laptop', status: NodeStatus.online),
    ];

    test('names a room node the room reports as offline', () {
      expect(
        browserLoadErrorTitle(
          const BrowserLoadError(
            url: 'http://gpu.tunn:3000',
            code: browserCannotConnectToHostErrorCode,
            message: 'Could not connect to the server.',
          ),
          nodes,
        ),
        'gpu is offline',
      );
    });

    test('names an unknown node as offline too', () {
      expect(
        browserLoadErrorTitle(
          const BrowserLoadError(
            url: 'http://ghost.tunn:3000',
            code: browserCannotConnectToHostErrorCode,
            message: 'x',
          ),
          nodes,
        ),
        'ghost is offline',
      );
    });

    test('falls back to the tab URL when the failure carries none', () {
      expect(
        browserLoadErrorTitle(
          const BrowserLoadError(
            url: '',
            code: browserCannotConnectToHostErrorCode,
            message: 'x',
          ),
          nodes,
          fallbackUrl: 'http://gpu.tunn:3000',
        ),
        'gpu is offline',
      );
    });

    test('reaches the host for a plain host', () {
      expect(
        browserLoadErrorTitle(
          const BrowserLoadError(
            url: 'http://example.com:9999',
            code: browserCannotConnectToHostErrorCode,
            message: 'x',
          ),
          nodes,
        ),
        "Can't reach example.com",
      );
    });

    test('reaches the host for an online node that refused', () {
      expect(
        browserLoadErrorTitle(
          const BrowserLoadError(
            url: 'http://laptop.tunn:8080',
            code: browserCannotConnectToHostErrorCode,
            message: 'x',
          ),
          nodes,
        ),
        "Can't reach laptop.tunn",
      );
    });

    test('is generic when no host can be extracted', () {
      expect(
        browserLoadErrorTitle(
          const BrowserLoadError(url: '', code: -1004, message: 'x'),
          nodes,
        ),
        "Can't load this page",
      );
    });

    test('distinguishes a sleeping node from an offline node', () {
      const mixedNodes = [
        RoomNode(name: 'sandbox', status: NodeStatus.sleeping),
        RoomNode(name: 'gpu', status: NodeStatus.offline),
        RoomNode(name: 'laptop', status: NodeStatus.online),
      ];
      const err = BrowserLoadError(
        url: 'http://sandbox.tunn:3000',
        code: browserCannotConnectToHostErrorCode,
        message: 'Could not connect to the server.',
      );

      expect(
        browserOfflineNodeName('http://sandbox.tunn:3000', mixedNodes),
        isNull,
      );
      expect(
        browserSleepingNodeName('http://sandbox.tunn:3000', mixedNodes),
        'sandbox',
      );
      expect(
        browserSleepingNodeName('http://gpu.tunn:3000', mixedNodes),
        isNull,
      );
      expect(
        browserSleepingNodeName('http://laptop.tunn:3000', mixedNodes),
        isNull,
      );
      expect(browserLoadErrorTitle(err, mixedNodes), 'sandbox is sleeping');
      expect(
        browserLoadErrorHint(err, mixedNodes),
        '`sandbox` is sleeping — retry to wake it, or open it from the Room screen.',
      );
    });
  });

  group('parseTunnNodeName', () {
    test('extracts single-label *.tunn node names case-insensitively', () {
      expect(parseTunnNodeName('http://laptop.tunn:5173'), 'laptop');
      expect(parseTunnNodeName('https://LAPTOP.TUNN:5173/app'), 'laptop');
      expect(parseTunnNodeName('HTTP://Workstation-A.TuNn/'), 'workstation-a');
    });

    test('rejects bare .tunn, multi-label hosts, and non-.tunn URLs', () {
      expect(parseTunnNodeName('http://.tunn:5173'), isNull);
      expect(parseTunnNodeName('http://..tunn:5173'), isNull);
      expect(parseTunnNodeName('http://a.b.tunn:5173'), isNull);
      expect(parseTunnNodeName('http://A.B.TUNN:5173'), isNull);
      expect(parseTunnNodeName('https://example.com'), isNull);
      expect(parseTunnNodeName(''), isNull);
    });
  });

  group('browserOfflineNodeName', () {
    const nodes = [
      RoomNode(name: 'gpu', status: NodeStatus.offline),
      RoomNode(name: 'laptop', status: NodeStatus.online),
      RoomNode(name: 'sandbox', status: NodeStatus.sleeping),
    ];

    test('is null for an online node, a non-node host, invalid .tunn hosts, and a blank URL', () {
      expect(browserOfflineNodeName('http://laptop.tunn:8080', nodes), isNull);
      expect(browserOfflineNodeName('http://LAPTOP.TUNN:8080', nodes), isNull);
      expect(browserOfflineNodeName('http://.tunn:8080', nodes), isNull);
      expect(browserOfflineNodeName('http://a.b.tunn:8080', nodes), isNull);
      expect(browserOfflineNodeName('http://example.com', nodes), isNull);
      expect(browserOfflineNodeName('', nodes), isNull);
    });

    test('names an offline, unknown, or sleeping node case-insensitively', () {
      expect(browserOfflineNodeName('http://gpu.tunn:3000', nodes), 'gpu');
      expect(browserOfflineNodeName('http://GPU.TUNN:3000', nodes), 'gpu');
      expect(browserOfflineNodeName('http://GHOST.TUNN:3000', nodes), 'ghost');
      expect(browserSleepingNodeName('http://SANDBOX.TUNN:3000', nodes), 'sandbox');
      expect(browserSleepingNodeName('http://a.b.tunn:3000', nodes), isNull);
    });
  });

  group('rewrite Host to localhost helpers', () {
    test('isTunnHostUrl matches single-label *.tunn hosts case-insensitively', () {
      expect(isTunnHostUrl('http://laptop.tunn:5173'), isTrue);
      expect(isTunnHostUrl('https://laptop.tunn:5173'), isTrue);
      expect(isTunnHostUrl('http://LAPTOP.TUNN/app'), isTrue);
      expect(isTunnHostUrl('https://example.com'), isFalse);
      expect(isTunnHostUrl('http://.tunn:5173'), isFalse);
      expect(isTunnHostUrl('http://..tunn:5173'), isFalse);
      expect(isTunnHostUrl('http://a.b.tunn:5173'), isFalse);
      expect(isTunnHostUrl(''), isFalse);
    });

    test('isRewriteHostSupportedUrl allows http://*.tunn only', () {
      expect(isRewriteHostSupportedUrl('http://laptop.tunn:5173'), isTrue);
      expect(isRewriteHostSupportedUrl('HTTP://LAPTOP.TUNN'), isTrue);
      expect(isRewriteHostSupportedUrl('https://laptop.tunn:5173'), isFalse);
      expect(isRewriteHostSupportedUrl('http://example.com:5173'), isFalse);
      expect(isRewriteHostSupportedUrl('https://example.com'), isFalse);
      expect(isRewriteHostSupportedUrl(''), isFalse);
    });

    test('rewriteHostOriginKey normalizes host case and defaults port to 80', () {
      expect(
        rewriteHostOriginKey('http://laptop.tunn:5173/dashboard?a=1'),
        'laptop.tunn:5173',
      );
      expect(
        rewriteHostOriginKey('http://LAPTOP.TUNN:5173/other'),
        'laptop.tunn:5173',
      );
      expect(rewriteHostOriginKey('http://laptop.tunn/path'), 'laptop.tunn:80');
      expect(rewriteHostOriginKey('http://laptop.tunn:80'), 'laptop.tunn:80');
      expect(rewriteHostOriginKey('https://laptop.tunn:5173'), isNull);
      expect(rewriteHostOriginKey('https://example.com'), isNull);
    });

    test('rewriteHostLocalhostTarget formats localhost[:port]', () {
      expect(
        rewriteHostLocalhostTarget('http://laptop.tunn:5173'),
        'localhost:5173',
      );
      expect(rewriteHostLocalhostTarget('http://laptop.tunn'), 'localhost');
      expect(rewriteHostLocalhostTarget('http://laptop.tunn:80'), 'localhost');
      expect(rewriteHostLocalhostTarget('https://laptop.tunn:5173'), isNull);
      expect(rewriteHostLocalhostTarget('https://example.com'), isNull);
    });
  });
}
