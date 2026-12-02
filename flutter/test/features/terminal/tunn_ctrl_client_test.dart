import 'dart:async';
import 'dart:convert';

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
