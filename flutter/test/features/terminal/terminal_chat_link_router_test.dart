import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/terminal_chat_link_router.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';

String _chatFileRedirect(
  String fileUri, {
  String scheme = 'http',
  String host = 'workstation-a.tunn',
  int? port = 7318,
  String path = '/__tunn_file',
  String? userInfo,
}) {
  final authority =
      '${userInfo == null ? '' : '$userInfo@'}$host${port == null ? '' : ':$port'}';
  return '$scheme://$authority$path?uri=${Uri.encodeQueryComponent(fileUri)}';
}

String _chatTabsSentinel({
  String scheme = 'http',
  String host = 'workstation-a.tunn',
  int? port = 7318,
  String path = '/__tunn_tabs',
  String? userInfo,
}) {
  final authority =
      '${userInfo == null ? '' : '$userInfo@'}$host${port == null ? '' : ':$port'}';
  return '$scheme://$authority$path';
}

void main() {
  group('resolveTerminalChatLink', () {
    group('chat-origin /__tunn_tabs sentinel', () {
      test(
        'returns TerminalChatTabsAction for exact chat-origin /__tunn_tabs',
        () {
          final action = resolveTerminalChatLink(
            _chatTabsSentinel(),
            nodeName: 'workstation-a',
            chatPort: 7318,
          );
          expect(action, const TerminalChatTabsAction());
          // ignore: prefer_const_constructors
          expect(action, TerminalChatTabsAction());
          expect(action.hashCode, const TerminalChatTabsAction().hashCode);
          expect(action.toString(), 'TerminalChatTabsAction()');

          expect(
            resolveTerminalChatLink(
              _chatTabsSentinel(scheme: 'HTTP', host: 'Workstation-A.TUNN'),
              nodeName: '  Workstation-A  ',
              chatPort: 7318,
            ),
            const TerminalChatTabsAction(),
          );

          expect(
            resolveTerminalChatLink(
              _chatTabsSentinel(port: null),
              nodeName: 'workstation-a',
              chatPort: 80,
            ),
            const TerminalChatTabsAction(),
          );
        },
      );

      test(
        'rejects /__tunn_tabs from spoofed/foreign origin, wrong port, https, userInfo, or extra path segments',
        () {
          final spoofed = <String>[
            _chatTabsSentinel(host: 'other-node.tunn'),
            _chatTabsSentinel(host: 'evil.example'),
            _chatTabsSentinel(port: 9999),
            _chatTabsSentinel(port: null),
            _chatTabsSentinel(scheme: 'https'),
            _chatTabsSentinel(userInfo: 'user'),
            _chatTabsSentinel(userInfo: 'user:pass'),
            _chatTabsSentinel(path: '/__tunn_tabs/'),
            _chatTabsSentinel(path: '/__tunn_tabs/extra'),
          ];

          for (final raw in spoofed) {
            expect(
              resolveTerminalChatLink(
                raw,
                nodeName: 'workstation-a',
                chatPort: 7318,
              ),
              TerminalChatUrlLinkAction(raw),
              reason:
                  'Expected non-chat-origin tabs sentinel to route as URL, never TerminalChatTabsAction: $raw',
            );
          }

          final candidate = _chatTabsSentinel();
          for (final badPort in const [0, -1, 65536]) {
            expect(
              resolveTerminalChatLink(
                candidate,
                nodeName: 'workstation-a',
                chatPort: badPort,
              ),
              TerminalChatUrlLinkAction(candidate),
              reason: 'chatPort=$badPort must not match /__tunn_tabs',
            );
          }
          expect(
            resolveTerminalChatLink(candidate, nodeName: '  ', chatPort: 7318),
            TerminalChatUrlLinkAction(candidate),
          );
        },
      );
    });

    group('chat-origin /__tunn_file redirects', () {
      test('parses POSIX file:// URI with #L10-L20 fragment', () {
        final action = resolveTerminalChatLink(
          _chatFileRedirect('file:///home/dev/docs/guide.md#L10-L20'),
          nodeName: 'workstation-a',
          chatPort: 7318,
        );

        expect(
          action,
          const TerminalChatFileLinkAction(
            TerminalFilePathTarget(
              rawPath: '/home/dev/docs/guide.md',
              fromOsc8: true,
              line: 10,
            ),
          ),
        );
      });

      test('parses file:// URI with :line:col and #Lline:col anchors', () {
        final colonAnchor = resolveTerminalChatLink(
          _chatFileRedirect('file:///home/dev/src/app.dart:42:7'),
          nodeName: 'workstation-a',
          chatPort: 7318,
        );
        expect(
          colonAnchor,
          const TerminalChatFileLinkAction(
            TerminalFilePathTarget(
              rawPath: '/home/dev/src/app.dart',
              fromOsc8: true,
              line: 42,
              column: 7,
            ),
          ),
        );

        final hashAnchor = resolveTerminalChatLink(
          _chatFileRedirect('file://workstation-a/home/dev/src/app.dart#L15:3'),
          nodeName: 'workstation-a',
          chatPort: 7318,
        );
        expect(
          hashAnchor,
          const TerminalChatFileLinkAction(
            TerminalFilePathTarget(
              rawPath: '/home/dev/src/app.dart',
              fromOsc8: true,
              line: 15,
              column: 3,
            ),
          ),
        );
      });

      test('parses tilde, Windows drive, and percent-encoded paths', () {
        expect(
          resolveTerminalChatLink(
            _chatFileRedirect('file://~/notes/my%20plan.md#L3'),
            nodeName: 'workstation-a',
            chatPort: 7318,
          ),
          const TerminalChatFileLinkAction(
            TerminalFilePathTarget(
              rawPath: '~/notes/my plan.md',
              fromOsc8: true,
              line: 3,
            ),
          ),
        );

        expect(
          resolveTerminalChatLink(
            _chatFileRedirect('file:///C:/Users/dev/main.dart:88:2'),
            nodeName: 'workstation-a',
            chatPort: 7318,
          ),
          const TerminalChatFileLinkAction(
            TerminalFilePathTarget(
              rawPath: '/C:/Users/dev/main.dart',
              fromOsc8: true,
              line: 88,
              column: 2,
            ),
          ),
        );
      });

      test(
        'matches host case-insensitively with trimmed nodeName and port 80',
        () {
          expect(
            resolveTerminalChatLink(
              _chatFileRedirect(
                'file:///tmp/out.log',
                scheme: 'HTTP',
                host: 'Workstation-A.TUNN',
              ),
              nodeName: '  Workstation-A  ',
              chatPort: 7318,
            ),
            const TerminalChatFileLinkAction(
              TerminalFilePathTarget(rawPath: '/tmp/out.log', fromOsc8: true),
            ),
          );

          expect(
            resolveTerminalChatLink(
              _chatFileRedirect('file:///tmp/out.log', port: null),
              nodeName: 'workstation-a',
              chatPort: 80,
            ),
            const TerminalChatFileLinkAction(
              TerminalFilePathTarget(rawPath: '/tmp/out.log', fromOsc8: true),
            ),
          );
        },
      );

      test('safely ignores chat-origin /__tunn_file with missing or invalid uri', () {
        const brokenSentinels = <String>[
          'http://workstation-a.tunn:7318/__tunn_file',
          'http://workstation-a.tunn:7318/__tunn_file?uri=',
          'http://workstation-a.tunn:7318/__tunn_file?uri=%20%20',
          'http://workstation-a.tunn:7318/__tunn_file?uri=%ZZ',
          'http://workstation-a.tunn:7318/__tunn_file?uri=https%3A%2F%2Fexample.com',
          'http://workstation-a.tunn:7318/__tunn_file?uri=javascript%3Aalert(1)',
          'http://workstation-a.tunn:7318/__tunn_file?uri=file%3A%2F%2F',
          'http://workstation-a.tunn:7318/__tunn_file?uri=file%3A%2F%2Fworkstation-a',
          'http://workstation-a.tunn:7318/__tunn_file?uri=file%3A%2F%2F~',
          'http://workstation-a.tunn:7318/__tunn_file?uri=file%3A%2Fhome%2Fdev%2Fa.txt',
          'http://workstation-a.tunn:7318/__tunn_file?uri=file%3A%2F%2Fhost%3Fq%3D%2Fetc%2Fpasswd',
          'http://workstation-a.tunn:7318/__tunn_file?uri=file%3A%2F%2F%2F%2Fserver%2Fshare%2Fa.txt',
        ];

        for (final raw in brokenSentinels) {
          expect(
            resolveTerminalChatLink(
              raw,
              nodeName: 'workstation-a',
              chatPort: 7318,
            ),
            isNull,
            reason: 'Expected broken chat sentinel to be ignored: $raw',
          );
        }
      });
    });

    group('origin spoofing & regular HTTP(S) URLs', () {
      test(
        'rejects /__tunn_file from non-matching host, port, scheme, or userInfo as file link',
        () {
          final spoofed = <String>[
            _chatFileRedirect('file:///etc/passwd', host: 'other-node.tunn'),
            _chatFileRedirect('file:///etc/passwd', host: 'evil.example'),
            _chatFileRedirect('file:///etc/passwd', port: 9999),
            _chatFileRedirect('file:///etc/passwd', port: null),
            _chatFileRedirect('file:///etc/passwd', scheme: 'https'),
            _chatFileRedirect('file:///etc/passwd', userInfo: 'user'),
            _chatFileRedirect('file:///etc/passwd', path: '/__tunn_file/extra'),
          ];

          for (final raw in spoofed) {
            expect(
              resolveTerminalChatLink(
                raw,
                nodeName: 'workstation-a',
                chatPort: 7318,
              ),
              TerminalChatUrlLinkAction(raw),
              reason:
                  'Expected non-chat-origin sentinel to route as URL, never local file: $raw',
            );
          }

          // chatPort == 0 or blank nodeName never match chat sentinel.
          final candidate = _chatFileRedirect('file:///etc/passwd');
          expect(
            resolveTerminalChatLink(
              candidate,
              nodeName: 'workstation-a',
              chatPort: 0,
            ),
            TerminalChatUrlLinkAction(candidate),
          );
          expect(
            resolveTerminalChatLink(candidate, nodeName: '  ', chatPort: 7318),
            TerminalChatUrlLinkAction(candidate),
          );
        },
      );

      test(
        'routes external, loopback, and non-sentinel chat URLs as URL actions',
        () {
          const urls = <String>[
            'https://github.com/wsxiaoys/tunn.sh',
            'http://localhost:5173/dashboard?tab=1#top',
            'http://127.0.0.1:3000',
            'http://workstation-a.tunn:7318/other-path',
          ];

          for (final url in urls) {
            expect(
              resolveTerminalChatLink(
                '  $url  ',
                nodeName: 'workstation-a',
                chatPort: 7318,
              ),
              TerminalChatUrlLinkAction(url),
            );
          }
        },
      );

      test('ignores non-HTTP(S) schemes and empty/hostless URLs', () {
        const ignored = <String>[
          '',
          '   ',
          'about:blank',
          'javascript:alert(1)',
          'data:text/html,<h1>hi</h1>',
          'mailto:dev@example.com',
          'file:///etc/passwd',
          'http://',
          'https:///path',
        ];

        for (final raw in ignored) {
          expect(
            resolveTerminalChatLink(
              raw,
              nodeName: 'workstation-a',
              chatPort: 7318,
            ),
            isNull,
            reason: 'Expected non-HTTP(S) / invalid URL to be ignored: $raw',
          );
        }
      });
    });
  });
}
