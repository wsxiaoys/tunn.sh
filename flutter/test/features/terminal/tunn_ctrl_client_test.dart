import 'dart:async';
import 'dart:convert';

import 'package:conduit/features/alerts/domain/alert_prefs.dart';
import 'package:conduit/features/terminal/data/tunn_ctrl_client.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  group('TunnCtrlClient', () {
    late _FakeTransport transport;
    late TunnCtrlClient client;

    setUp(() {
      transport = _FakeTransport();
      client = TunnCtrlClient(
        transport,
        requestTimeout: const Duration(milliseconds: 200),
      );
    });

    tearDown(() => client.close());

    test('fetchState sends {"op":"state"} and parses the snapshot', () async {
      final future = client.fetchState();
      await pumpEventQueue();
      expect(transport.sentLines, [jsonEncode({'op': 'state'})]);

      transport.respond(
        '{"cwd":"/repo/webapp","stats":{"cpu":3,"mem":41,"disk":72},'
        '"muxer":"herdr","tabs":[{"id":"1","title":"agents",'
        '"workspace":"webapp","active":true},{"id":"2","title":"logs",'
        '"workspace":"webapp","active":false}]}\n',
      );

      expect(
        await future,
        const TermState(
          cwd: '/repo/webapp',
          stats: NodeStats(cpu: 3, mem: 41, disk: 72),
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: '1',
              title: 'agents',
              workspace: 'webapp',
              active: true,
            ),
            TerminalTab(id: '2', title: 'logs', workspace: 'webapp'),
          ],
        ),
      );
    });

    test('a plain-shell state omits muxer and tabs', () async {
      final future = client.fetchState();
      await pumpEventQueue();
      transport.respond('{"cwd":"/home/u","stats":{"cpu":-1,"mem":2,"disk":3}}\n');
      final state = await future;
      expect(state, isNotNull);
      expect(state!.cwd, '/home/u');
      expect(state.stats, const NodeStats(cpu: -1, mem: 2, disk: 3));
      expect(state.muxer, isEmpty);
      expect(state.tabs, isEmpty);
    });

    test('an empty object is an all-unknown state', () async {
      final future = client.fetchState();
      await pumpEventQueue();
      transport.respond('{}\n');
      expect(await future, const TermState());
    });

    test('tab select sends the action and id and returns the new state', () async {
      final future = client.tabAction(TerminalTabAction.select, id: '@3');
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({'op': 'tab', 'action': 'select', 'id': '@3'}),
      ]);
      transport.respond(
        '{"muxer":"tmux","tabs":[{"id":"@1","title":"vim","active":false},'
        '{"id":"@3","title":"zsh","active":true}]}\n',
      );
      final state = await future;
      expect(state!.muxer, 'tmux');
      expect(state.tabs.map((tab) => (tab.id, tab.active)), [
        ('@1', false),
        ('@3', true),
      ]);
    });

    test('tab new sends "new" with the workspace and no id', () async {
      final future = client.tabAction(
        TerminalTabAction.newTab,
        workspace: 'webapp',
      );
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({'op': 'tab', 'action': 'new', 'workspace': 'webapp'}),
      ]);
      transport.respond('{"muxer":"herdr","tabs":[]}\n');
      expect(await future, const TermState(muxer: 'herdr'));
    });

    test('tab new sends the harness when one is picked', () async {
      final future = client.tabAction(
        TerminalTabAction.newTab,
        workspace: 'webapp',
        harness: 'codex',
      );
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({
          'op': 'tab',
          'action': 'new',
          'workspace': 'webapp',
          'harness': 'codex',
        }),
      ]);
      transport.respond('{"muxer":"herdr","tabs":[]}\n');
      expect(await future, const TermState(muxer: 'herdr'));
    });

    test('an empty harness is omitted from the wire', () async {
      final future = client.tabAction(TerminalTabAction.newTab, harness: '');
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({'op': 'tab', 'action': 'new'}),
      ]);
      transport.respond('{"muxer":"herdr","tabs":[]}\n');
      expect(await future, const TermState(muxer: 'herdr'));
    });

    test('tab close sends the id; an error reply resolves with null', () async {
      final future = client.tabAction(TerminalTabAction.close, id: '7');
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({'op': 'tab', 'action': 'close', 'id': '7'}),
      ]);
      transport.respond('{"error":"no muxer"}\n');
      expect(await future, isNull);
    });

    test('serializes concurrent requests one at a time', () async {
      final first = client.fetchState();
      final second = client.tabAction(TerminalTabAction.select, id: '2');
      await pumpEventQueue();

      // Only the first request is on the wire until its reply arrives.
      expect(transport.sentLines, [jsonEncode({'op': 'state'})]);

      transport.respond('{"cwd":"/a"}\n');
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({'op': 'state'}),
        jsonEncode({'op': 'tab', 'action': 'select', 'id': '2'}),
      ]);

      transport.respond('{"cwd":"/b"}\n');

      expect((await first)!.cwd, '/a');
      expect((await second)!.cwd, '/b');
    });

    test('reassembles a response split across TCP frames', () async {
      final future = client.fetchState();
      await pumpEventQueue();

      transport.respond('{"cw');
      transport.respond('d":"/srv/app"}');
      transport.respond('\n');

      expect((await future)!.cwd, '/srv/app');
    });

    test('an error reply resolves with null', () async {
      final future = client.fetchState();
      await pumpEventQueue();
      transport.respond('{"error":"unknown op"}\n');
      expect(await future, isNull);
    });

    test('malformed JSON resolves with null', () async {
      final future = client.fetchState();
      await pumpEventQueue();
      transport.respond('this is not json\n');
      expect(await future, isNull);
    });

    test('EOF resolves a pending request with null', () async {
      final future = client.fetchState();
      await pumpEventQueue();
      await transport.eof();
      expect(await future, isNull);
    });

    test('a stalled request times out and the next one is answered', () async {
      final stalled = client.fetchState();
      await pumpEventQueue();
      await Future<void>.delayed(const Duration(milliseconds: 300));
      expect(await stalled, isNull);

      final next = client.fetchState();
      await pumpEventQueue();
      // The late reply is dropped, so it cannot answer the next request.
      transport.respond('{"cwd":"/stale"}\n');
      transport.respond('{"cwd":"/tmp"}\n');

      expect((await next)!.cwd, '/tmp');
    });

    test('a request after close resolves with null', () async {
      await client.close();
      expect(await client.fetchState(), isNull);
      expect(transport.closeCount, 1);
    });

    test('registerPush sends the exact {token, prefs} contract over tunn.ctrl', () async {
      const prefs = AlertPrefs(
        error: false,
        muted: ['w1:t2'],
      );
      final future = client.registerPush('deadbeef01', prefs);
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({
          'op': 'push',
          'token': 'deadbeef01',
          'prefs': {
            'input': true,
            'done': 'long',
            'permission': true,
            'error': false,
            'muted': ['w1:t2'],
          },
        }),
      ]);
      transport.respond('{"ok":true}\n');
      expect(await future, isTrue);
    });

    test('sendHeartbeat sends {watching, visible} with string or null', () async {
      final first = client.sendHeartbeat(watching: 'w1:t1', visible: true);
      await pumpEventQueue();
      expect(transport.sentLines.last, jsonEncode({
        'op': 'heartbeat',
        'watching': 'w1:t1',
        'visible': true,
      }));
      transport.respond('{"ok":true}\n');
      expect(await first, isTrue);

      final second = client.sendHeartbeat(watching: null, visible: false);
      await pumpEventQueue();
      expect(transport.sentLines.last, jsonEncode({
        'op': 'heartbeat',
        'watching': null,
        'visible': false,
      }));
      transport.respond('{"ok":true}\n');
      expect(await second, isTrue);
    });
  });

  group('TermState', () {
    test('drops tabs without an id and tolerates wrong types', () {
      final state = TermState.fromJson({
        'cwd': 5,
        'stats': 'x',
        'muxer': 'zellij',
        'tabs': [
          {'id': '', 'title': 'nope'},
          {'title': 'no id'},
          'junk',
          {'id': '0', 'title': 7, 'active': 'yes'},
        ],
      });
      expect(state.cwd, isEmpty);
      expect(state.stats, isNull);
      expect(state.muxer, 'zellij');
      expect(state.tabs, const [TerminalTab(id: '0', title: '')]);
    });

    test('parses the pinned PRD #333 wire contract', () {
      final state = TermState.fromJson(
        jsonDecode('''
{
  "cwd": "/repo/webapp",
  "stats": { "cpu": 3, "mem": 41, "disk": 72 },
  "muxer": "herdr",
  "status": { "state": "blocked", "kind": "permission", "msg": "Allow git push?" },
  "tabs": [
    {
      "id": "w1:t1",
      "title": "agents",
      "workspace": "webapp",
      "active": true,
      "status": { "state": "blocked", "kind": "permission", "msg": "Allow git push?" }
    },
    { "id": "w1:t2", "title": "shell", "workspace": "webapp" }
  ]
}
''')
            as Map<String, dynamic>,
      );
      const blocked = AgentStatus(
        state: AgentState.blocked,
        kind: AgentBlockedKind.permission,
        msg: 'Allow git push?',
      );
      expect(state.status, blocked);
      expect(state.tabs.first.status, blocked);
      expect(state.tabs.last.status, isNull);
      expect(
        state,
        const TermState(
          cwd: '/repo/webapp',
          stats: NodeStats(cpu: 3, mem: 41, disk: 72),
          muxer: 'herdr',
          status: blocked,
          tabs: [
            TerminalTab(
              id: 'w1:t1',
              title: 'agents',
              workspace: 'webapp',
              active: true,
              status: blocked,
            ),
            TerminalTab(id: 'w1:t2', title: 'shell', workspace: 'webapp'),
          ],
        ),
      );
    });

    test('an omitted or null status parses as null', () {
      expect(TermState.fromJson(const {}).status, isNull);
      expect(TermState.fromJson(const {'status': null}).status, isNull);
      expect(
        TerminalTab.fromJson(const {'id': '1', 'status': null})!.status,
        isNull,
      );
    });

    test('a workspace label parses, and is empty when absent or mistyped', () {
      const labelled = {'id': '1', 'title': 'a', 'workspace_label': 'webapp'};
      expect(TerminalTab.fromJson(labelled)!.workspaceLabel, 'webapp');
      expect(
        TerminalTab.fromJson(const {'id': '1', 'title': 'a'})!.workspaceLabel,
        isEmpty,
      );
      expect(
        TerminalTab.fromJson(const {
          'id': '1',
          'workspace_label': 7,
        })!.workspaceLabel,
        isEmpty,
      );
      expect(
        const TerminalTab(id: '1', title: 'a').copyWith(active: true),
        const TerminalTab(id: '1', title: 'a', active: true),
      );
      expect(
        const TerminalTab(id: '1', title: 'a', workspaceLabel: 'webapp'),
        isNot(const TerminalTab(id: '1', title: 'a')),
      );
    });

    test('a status differing only in state breaks equality', () {
      const working = TermState(status: AgentStatus(state: AgentState.working));
      const done = TermState(status: AgentStatus(state: AgentState.done));
      expect(working == done, isFalse);
      expect(
        working,
        const TermState(status: AgentStatus(state: AgentState.working)),
      );
      expect(
        const TerminalTab(id: '1', title: 'a').copyWith(active: true),
        const TerminalTab(id: '1', title: 'a', active: true),
      );
      const tab = TerminalTab(
        id: '1',
        title: 'a',
        status: AgentStatus(state: AgentState.done),
      );
      expect(tab.copyWith(active: true).status, tab.status);
    });
  });

  group('AgentStatus.fromJson', () {
    test('parses every known state', () {
      for (final state in AgentState.values) {
        expect(
          AgentStatus.fromJson({'state': state.name}),
          AgentStatus(state: state),
        );
      }
    });

    test('an unknown, missing or mistyped state is ignored', () {
      expect(AgentStatus.fromJson(const {'state': 'thinking'}), isNull);
      expect(AgentStatus.fromJson(const {'msg': 'hi'}), isNull);
      expect(AgentStatus.fromJson(const {'state': 3}), isNull);
      expect(AgentStatus.fromJson('blocked'), isNull);
      expect(AgentStatus.fromJson(null), isNull);
      // An unknown tab status never drops the tab itself.
      final tab = TerminalTab.fromJson(const {
        'id': '1',
        'title': 'a',
        'status': {'state': 'thinking'},
      });
      expect(tab, const TerminalTab(id: '1', title: 'a'));
    });

    test('reads each blocked kind; an unknown kind is null', () {
      for (final kind in AgentBlockedKind.values) {
        expect(
          AgentStatus.fromJson({'state': 'blocked', 'kind': kind.name}),
          AgentStatus(state: AgentState.blocked, kind: kind),
        );
      }
      expect(
        AgentStatus.fromJson(const {'state': 'blocked', 'kind': 'sudo'}),
        const AgentStatus(state: AgentState.blocked),
      );
    });

    test('keeps kind only while blocked and trims msg', () {
      expect(
        AgentStatus.fromJson(const {
          'state': 'working',
          'kind': 'permission',
          'msg': '  Running tests  ',
        }),
        const AgentStatus(state: AgentState.working, msg: 'Running tests'),
      );
      expect(
        AgentStatus.fromJson(const {'state': 'done', 'msg': 42}),
        const AgentStatus(state: AgentState.done),
      );
    });
  });

  group('node status helpers', () {
    test('shellQuote leaves plain words alone and quotes the rest', () {
      expect(shellQuote('/home/user/project'), '/home/user/project');
      expect(shellQuote('a b'), "'a b'");
      expect(shellQuote("it's"), r"'it'\''s'");
    });

    test('gitCmd builds the read-only, non-prompting command line', () {
      expect(
        gitCmd('/srv/my app', 'status'),
        'GIT_TERMINAL_PROMPT=0 GIT_PAGER=cat git --no-pager --no-optional-locks '
        "--literal-pathspecs -c core.fsmonitor= -C '/srv/my app' status",
      );
    });

    test('NodeStats.fromJson reads ints and defaults the rest to -1', () {
      expect(
        NodeStats.fromJson({'cpu': 10, 'mem': 20, 'disk': 30}),
        const NodeStats(cpu: 10, mem: 20, disk: 30),
      );
      expect(NodeStats.fromJson({'cpu': 10}).hasAny, isTrue);
      expect(NodeStats.fromJson({}).hasAny, isFalse);
      expect(NodeStats.fromJson({'cpu': 'x'}).cpu, -1);
    });

    test('hasAny is true when any metric is non-negative', () {
      expect(const NodeStats(cpu: -1, mem: -1, disk: 0).hasAny, isTrue);
      expect(const NodeStats(cpu: -1, mem: -1, disk: -1).hasAny, isFalse);
    });
  });
}

class _FakeTransport implements TunnCtrlTransport {
  final StreamController<List<int>> _incoming = StreamController<List<int>>();
  final List<int> _raw = <int>[];
  final List<String> sentLines = <String>[];
  int closeCount = 0;

  @override
  Stream<List<int>> get incoming => _incoming.stream;

  @override
  void send(List<int> data) {
    _raw.addAll(data);
    while (true) {
      final newline = _raw.indexOf(0x0a);
      if (newline == -1) {
        return;
      }
      sentLines.add(utf8.decode(_raw.sublist(0, newline)));
      _raw.removeRange(0, newline + 1);
    }
  }

  @override
  Future<void> close() async {
    closeCount += 1;
    // A single-subscription controller's close future only completes once the
    // stream is consumed; the client may have already cancelled its listener,
    // so do not await it here.
    unawaited(_incoming.close());
  }

  void respond(String text) => _incoming.add(utf8.encode(text));

  Future<void> eof() => _incoming.close();
}
