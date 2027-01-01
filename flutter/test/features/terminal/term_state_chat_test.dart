import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

void main() {
  group(
    'TermState.chatPort and TerminalTab.chat parsing & value semantics',
    () {
      test(
        'parses valid chat_port range 1..65535 and rejects invalid values',
        () {
          expect(TermState.fromJson(const {}).chatPort, 0);
          expect(TermState.fromJson(const {'chat_port': null}).chatPort, 0);
          expect(TermState.fromJson(const {'chat_port': 0}).chatPort, 0);
          expect(TermState.fromJson(const {'chat_port': -1}).chatPort, 0);
          expect(TermState.fromJson(const {'chat_port': 1}).chatPort, 1);
          expect(TermState.fromJson(const {'chat_port': 7318}).chatPort, 7318);
          expect(
            TermState.fromJson(const {'chat_port': 65535}).chatPort,
            65535,
          );
          expect(TermState.fromJson(const {'chat_port': 65536}).chatPort, 0);
          expect(TermState.fromJson(const {'chat_port': '7318'}).chatPort, 0);
          expect(TermState.fromJson(const {'chat_port': 7318.5}).chatPort, 0);
          expect(TermState.fromJson(const {'chat_port': true}).chatPort, 0);
        },
      );

      test('parses TerminalTab.chat strictly from boolean true', () {
        expect(
          TerminalTab.fromJson(const {'id': 'p1', 'title': 'claude'})!.chat,
          isFalse,
        );
        expect(
          TerminalTab.fromJson(const {
            'id': 'p1',
            'title': 'claude',
            'chat': true,
          })!.chat,
          isTrue,
        );
        expect(
          TerminalTab.fromJson(const {
            'id': 'p1',
            'title': 'claude',
            'chat': false,
          })!.chat,
          isFalse,
        );
        expect(
          TerminalTab.fromJson(const {
            'id': 'p1',
            'title': 'claude',
            'chat': 'true',
          })!.chat,
          isFalse,
        );
        expect(
          TerminalTab.fromJson(const {
            'id': 'p1',
            'title': 'claude',
            'chat': 1,
          })!.chat,
          isFalse,
        );
      });

      test(
        'TerminalTab copyWith, equality, hashCode, and toString include chat',
        () {
          const base = TerminalTab(id: 'p1', title: 'claude', app: 'claude');
          final withChat = base.copyWith(chat: true);
          final preserved = withChat.copyWith(active: true);

          expect(base.chat, isFalse);
          expect(withChat.chat, isTrue);
          expect(preserved.chat, isTrue);
          expect(preserved.active, isTrue);
          expect(withChat, isNot(equals(base)));
          expect(
            withChat,
            equals(
              const TerminalTab(
                id: 'p1',
                title: 'claude',
                app: 'claude',
                chat: true,
              ),
            ),
          );
          expect(
            withChat.hashCode,
            equals(
              const TerminalTab(
                id: 'p1',
                title: 'claude',
                app: 'claude',
                chat: true,
              ).hashCode,
            ),
          );
          expect(withChat.toString(), contains('chat: true'));
        },
      );

      test(
        'TermState copyWith, equality, hashCode, and toString include chatPort',
        () {
          const base = TermState(
            cwd: '/repo',
            stats: NodeStats(cpu: 10, mem: 20, disk: 30),
            muxer: 'hc',
            cols: 120,
            rows: 40,
          );
          final withChat = base.copyWith(chatPort: 7318);
          final updatedCwd = withChat.copyWith(cwd: '/repo/sub');

          expect(base.chatPort, 0);
          expect(withChat.chatPort, 7318);
          expect(updatedCwd.chatPort, 7318);
          expect(updatedCwd.cwd, '/repo/sub');
          expect(withChat, isNot(equals(base)));
          expect(
            withChat,
            equals(
              const TermState(
                cwd: '/repo',
                stats: NodeStats(cpu: 10, mem: 20, disk: 30),
                muxer: 'hc',
                cols: 120,
                rows: 40,
                chatPort: 7318,
              ),
            ),
          );
          expect(
            withChat.hashCode,
            equals(
              const TermState(
                cwd: '/repo',
                stats: NodeStats(cpu: 10, mem: 20, disk: 30),
                muxer: 'hc',
                cols: 120,
                rows: 40,
                chatPort: 7318,
              ).hashCode,
            ),
          );
          expect(withChat.toString(), contains('chatPort: 7318'));
        },
      );
    },
  );

  group('TermState.resolveChatUrl', () {
    const chatTab = TerminalTab(id: 'pane-1', title: 'claude', chat: true);
    const shellTab = TerminalTab(id: 'pane-2', title: 'zsh');
    const liveState = TermState(
      muxer: 'hc',
      chatPort: 7318,
      tabs: [chatTab, shellTab],
    );

    test('builds embedded dark and light URLs', () {
      expect(
        liveState.resolveChatUrl(
          nodeName: 'workstation-a',
          tab: chatTab,
          dark: true,
        ),
        'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark',
      );
      expect(
        liveState.resolveChatUrl(
          nodeName: 'workstation-a',
          tab: chatTab,
          dark: false,
        ),
        'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=light',
      );
    });

    test('omits embed=1 when embed is false', () {
      expect(
        liveState.resolveChatUrl(
          nodeName: 'workstation-a',
          tab: chatTab,
          dark: true,
          embed: false,
        ),
        'http://workstation-a.tunn:7318/pane/pane-1?theme=dark',
      );
      expect(
        liveState.resolveChatUrl(
          nodeName: 'workstation-a',
          tab: chatTab,
          dark: false,
          embed: false,
        ),
        'http://workstation-a.tunn:7318/pane/pane-1?theme=light',
      );
    });

    test(
      'normalizes nodeName whitespace and casing and percent-encodes tab.id',
      () {
        const specialTab = TerminalTab(
          id: 'w1:p1/2?x=1&y=2#frag',
          title: 'codex',
          chat: true,
        );
        expect(
          liveState.resolveChatUrl(
            nodeName: '  WorkStation-A  ',
            tab: specialTab,
            dark: true,
          ),
          'http://workstation-a.tunn:7318/?embed=1#/pane/w1%3Ap1%2F2%3Fx%3D1%26y%3D2%23frag?theme=dark',
        );
      },
    );

    test(
      'accepts boundary single-label DNS lengths (1, 2, 63 chars) and rejects 64',
      () {
        final label63 = 'a${'b' * 61}c';
        final label64 = 'a${'b' * 62}c';

        expect(
          liveState.resolveChatUrl(nodeName: 'a', tab: chatTab, dark: true),
          'http://a.tunn:7318/?embed=1#/pane/pane-1?theme=dark',
        );
        expect(
          liveState.resolveChatUrl(nodeName: '09', tab: chatTab, dark: true),
          'http://09.tunn:7318/?embed=1#/pane/pane-1?theme=dark',
        );
        expect(
          liveState.resolveChatUrl(nodeName: label63, tab: chatTab, dark: true),
          'http://$label63.tunn:7318/?embed=1#/pane/pane-1?theme=dark',
        );
        expect(
          liveState.resolveChatUrl(nodeName: label64, tab: chatTab, dark: true),
          isNull,
        );
      },
    );

    test(
      'returns null for invalid chatPort, non-chat tab, or empty tab.id',
      () {
        for (final badPort in const [0, -1, 65536]) {
          final st = TermState(
            muxer: 'hc',
            chatPort: badPort,
            tabs: const [chatTab],
          );
          expect(
            st.resolveChatUrl(
              nodeName: 'workstation-a',
              tab: chatTab,
              dark: true,
            ),
            isNull,
            reason: 'port=$badPort should return null',
          );
        }
        expect(
          liveState.resolveChatUrl(
            nodeName: 'workstation-a',
            tab: shellTab,
            dark: true,
          ),
          isNull,
        );
        expect(
          liveState.resolveChatUrl(
            nodeName: 'workstation-a',
            tab: const TerminalTab(id: '', title: 'claude', chat: true),
            dark: true,
          ),
          isNull,
        );
      },
    );

    test('rejects invalid or multi-label nodeName values', () {
      const invalidNames = [
        '',
        '   ',
        '-leading',
        'trailing-',
        '-',
        'node.tunn',
        'a.b',
        'node_1',
        'node:8080',
        'node/evil',
        'node?a=1',
        'node#frag',
        'node@host',
        'node name',
      ];
      for (final badName in invalidNames) {
        expect(
          liveState.resolveChatUrl(nodeName: badName, tab: chatTab, dark: true),
          isNull,
          reason: 'nodeName="$badName" must be rejected',
        );
      }
    });

    test(
      'appends lowercase 6-hex palette params inside # fragment when embed is true',
      () {
        const palette = TerminalChatPalette(
          bg: '0F0F18',
          panel: '181825',
          raised: '1e1E2e',
          line: '313244',
          fg: 'CDD6F4',
          dim: '9399b2',
        );

        expect(
          liveState.resolveChatUrl(
            nodeName: 'workstation-a',
            tab: chatTab,
            dark: true,
            palette: palette,
          ),
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '&bg=0f0f18&panel=181825&raised=1e1e2e&line=313244&fg=cdd6f4&dim=9399b2',
        );
        expect(
          liveState.resolveChatUrl(
            nodeName: 'workstation-a',
            tab: chatTab,
            dark: false,
            palette: palette,
          ),
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=light'
          '&bg=0f0f18&panel=181825&raised=1e1e2e&line=313244&fg=cdd6f4&dim=9399b2',
        );
      },
    );

    test(
      'safely omits invalid hex palette fields while keeping valid ones',
      () {
        const mixed = TerminalChatPalette(
          bg: '#161616',
          panel: '1C1C1C',
          raised: '232',
          line: '2c2c2c',
          fg: 'ffE4E4E4',
          dim: '8a8a8a&evil=1',
        );
        expect(
          liveState.resolveChatUrl(
            nodeName: 'workstation-a',
            tab: chatTab,
            dark: true,
            palette: mixed,
          ),
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '&panel=1c1c1c&line=2c2c2c',
        );

        const allInvalid = TerminalChatPalette(
          bg: '',
          panel: ' 1c1c1c',
          raised: 'gggggg',
          line: '12345',
          fg: '1234567',
          dim: '123456\n',
        );
        expect(
          liveState.resolveChatUrl(
            nodeName: 'workstation-a',
            tab: chatTab,
            dark: true,
            palette: allInvalid,
          ),
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark',
        );
      },
    );

    test('omits palette params when palette is null or embed is false', () {
      const palette = TerminalChatPalette(
        bg: '161616',
        panel: '1c1c1c',
        raised: '232323',
        line: '2c2c2c',
        fg: 'e4e4e4',
        dim: '8a8a8a',
      );
      const TerminalChatPalette? absentPalette = null;
      expect(
        liveState.resolveChatUrl(
          nodeName: 'workstation-a',
          tab: chatTab,
          dark: true,
          palette: absentPalette,
        ),
        'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark',
      );
      expect(
        liveState.resolveChatUrl(
          nodeName: 'workstation-a',
          tab: chatTab,
          dark: true,
          embed: false,
          palette: palette,
        ),
        'http://workstation-a.tunn:7318/pane/pane-1?theme=dark',
      );
    });

    test(
      'appends &tabs=N inside # fragment only when embed is true and tabCount >= 0',
      () {
        const palette = TerminalChatPalette(
          bg: '161616',
          panel: '1c1c1c',
          raised: '232323',
          line: '2c2c2c',
          fg: 'e4e4e4',
          dim: '8a8a8a',
        );

        expect(
          liveState.resolveChatUrl(
            nodeName: 'workstation-a',
            tab: chatTab,
            dark: true,
            tabCount: 3,
          ),
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark&tabs=3',
        );
        expect(
          liveState.resolveChatUrl(
            nodeName: 'workstation-a',
            tab: chatTab,
            dark: false,
            palette: palette,
            tabCount: 3,
          ),
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=light'
          '&bg=161616&panel=1c1c1c&raised=232323&line=2c2c2c&fg=e4e4e4&dim=8a8a8a&tabs=3',
        );
        expect(
          liveState.resolveChatUrl(
            nodeName: 'workstation-a',
            tab: chatTab,
            dark: true,
            tabCount: 0,
          ),
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark&tabs=0',
        );
        expect(
          liveState.resolveChatUrl(
            nodeName: 'workstation-a',
            tab: chatTab,
            dark: true,
            tabCount: -1,
          ),
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark',
        );
        expect(
          liveState.resolveChatUrl(
            nodeName: 'workstation-a',
            tab: chatTab,
            dark: true,
            embed: false,
            tabCount: 3,
          ),
          'http://workstation-a.tunn:7318/pane/pane-1?theme=dark',
        );
      },
    );
  });

  group('TerminalChatPalette', () {
    test('validates strict 6-hex RGB strings via normalizeHex', () {
      expect(TerminalChatPalette.normalizeHex('000000'), '000000');
      expect(TerminalChatPalette.normalizeHex('AbCdEf'), 'abcdef');
      expect(TerminalChatPalette.normalizeHex('012345'), '012345');

      const invalid = [
        '',
        '#161616',
        'fff',
        '12345',
        '1234567',
        'ff161616',
        ' 161616',
        '161616 ',
        '161616\n',
        'zzzzzz',
        '161616&x=1',
      ];
      for (final value in invalid) {
        expect(
          TerminalChatPalette.normalizeHex(value),
          isNull,
          reason: 'value="$value" must be rejected',
        );
      }
    });

    test('supports value equality, hashCode, and toString', () {
      const a = TerminalChatPalette(
        bg: '161616',
        panel: '1c1c1c',
        raised: '232323',
        line: '2c2c2c',
        fg: 'e4e4e4',
        dim: '8a8a8a',
      );
      const b = TerminalChatPalette(
        bg: '161616',
        panel: '1c1c1c',
        raised: '232323',
        line: '2c2c2c',
        fg: 'e4e4e4',
        dim: '8a8a8a',
      );
      const c = TerminalChatPalette(
        bg: '0f0f18',
        panel: '1c1c1c',
        raised: '232323',
        line: '2c2c2c',
        fg: 'e4e4e4',
        dim: '8a8a8a',
      );

      expect(a, equals(b));
      expect(a.hashCode, equals(b.hashCode));
      expect(a, isNot(equals(c)));
      expect(
        a.toString(),
        'TerminalChatPalette(bg: 161616, panel: 1c1c1c, raised: 232323, '
        'line: 2c2c2c, fg: e4e4e4, dim: 8a8a8a)',
      );
      expect(a.toQueryParameters().keys.toList(), const [
        'bg',
        'panel',
        'raised',
        'line',
        'fg',
        'dim',
      ]);
    });
  });
}
