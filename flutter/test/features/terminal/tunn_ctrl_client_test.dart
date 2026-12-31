import 'dart:async';
import 'dart:convert';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/terminal/data/tunn_ctrl_client.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

import '../../support/terminal_doubles.dart';

void main() {
  group('TunnCtrlClient', () {
    late FakeCtrlTransport transport;
    late TunnCtrlClient client;

    setUp(() {
      transport = FakeCtrlTransport();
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

    test('fetchState parses harnesses and ignores malformed entries', () async {
      final future = client.fetchState();
      await pumpEventQueue();
      transport.respond(
        '{"muxer":"herdr","tabs":[],"harnesses":['
        '{"id":"claude","label":"Claude Code"},'
        '{"id":"codex","label":""},'
        '{"id":"","label":"Bad"},'
        '{"label":"MissingId"},'
        '"not-an-object",'
        '{"id":"pi","label":"Pi"}'
        ']}\n',
      );
      final state = await future;
      expect(
        state,
        const TermState(
          muxer: 'herdr',
          harnesses: [
            TermHarness(id: 'claude', label: 'Claude Code'),
            TermHarness(id: 'codex', label: 'codex'),
            TermHarness(id: 'pi', label: 'Pi'),
          ],
        ),
      );
      expect(
        state!.hashCode,
        const TermState(
          muxer: 'herdr',
          harnesses: [
            TermHarness(id: 'claude', label: 'Claude Code'),
            TermHarness(id: 'codex', label: 'codex'),
            TermHarness(id: 'pi', label: 'Pi'),
          ],
        ).hashCode,
      );
      expect(state, isNot(const TermState(muxer: 'herdr')));
    });

    test('tab select sends the action and id and returns the new state', () async {
      final future = client.tabAction(TerminalTabAction.select, id: '@3');
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({'op': 'tab', 'action': 'select', 'id': '@3'}),
      ]);
      transport.respond(
        '{"muxer":"zellij","tabs":[{"id":"@1","title":"vim","active":false},'
        '{"id":"@3","title":"zsh","active":true}]}\n',
      );
      final state = await future;
      expect(state!.muxer, 'zellij');
      expect(state.tabs.map((tab) => (tab.id, tab.active)), [
        ('@1', false),
        ('@3', true),
      ]);
    });

    test('tab new sends cwd alone', () async {
      final future = client.tabAction(
        TerminalTabAction.newTab,
        cwd: '/work/repo',
      );
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({'op': 'tab', 'action': 'new', 'cwd': '/work/repo'}),
      ]);
      transport.respond('{"muxer":"rex","tabs":[]}\n');
      expect(await future, const TermState(muxer: 'rex'));
    });

    test('tab new converts canonical SFTP Windows /D:/... cwd to D:/... on wire while leaving POSIX untouched', () async {
      final winFuture = client.tabAction(
        TerminalTabAction.newTab,
        cwd: '/D:/work/repo',
      );
      await pumpEventQueue();
      transport.respond('{"muxer":"herdr","tabs":[]}\n');
      await winFuture;

      final posixFuture = client.tabAction(
        TerminalTabAction.newTab,
        cwd: '/home/dev/repo',
      );
      await pumpEventQueue();
      transport.respond('{"muxer":"herdr","tabs":[]}\n');
      await posixFuture;

      expect(transport.sentLines, [
        jsonEncode({'op': 'tab', 'action': 'new', 'cwd': 'D:/work/repo'}),
        jsonEncode({'op': 'tab', 'action': 'new', 'cwd': '/home/dev/repo'}),
      ]);
    });

    test('tab new sends cwd and harness together', () async {
      final future = client.tabAction(
        TerminalTabAction.newTab,
        cwd: '/work/repo',
        harness: 'codex',
      );
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({
          'op': 'tab',
          'action': 'new',
          'cwd': '/work/repo',
          'harness': 'codex',
        }),
      ]);
      transport.respond('{"muxer":"herdr","tabs":[]}\n');
      expect(await future, const TermState(muxer: 'herdr'));
    });

    test('empty optional fields are omitted from the wire', () async {
      final future = client.tabAction(
        TerminalTabAction.newTab,
        cwd: '',
        harness: '',
        prompt: '   \n\t  ',
        workspace: '  \t ',
      );
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({'op': 'tab', 'action': 'new'}),
      ]);
      transport.respond('{"muxer":"herdr","tabs":[]}\n');
      expect(await future, const TermState(muxer: 'herdr'));
    });

    test('tab new sends trimmed workspace alongside cwd and harness', () async {
      final future = client.tabAction(
        TerminalTabAction.newTab,
        cwd: '~/Projects/api',
        harness: 'claude',
        workspace: '  sess-ci  ',
      );
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({
          'op': 'tab',
          'action': 'new',
          'cwd': '~/Projects/api',
          'harness': 'claude',
          'workspace': 'sess-ci',
        }),
      ]);
      transport.respond('{"muxer":"rex","tabs":[]}\n');
      expect(await future, const TermState(muxer: 'rex'));
    });

    test('tab new sends trimmed prompt alongside cwd and harness', () async {
      final future = client.tabAction(
        TerminalTabAction.newTab,
        cwd: '/tmp/work',
        harness: 'claude',
        prompt: '  fix the build\nnow  ',
      );
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({
          'op': 'tab',
          'action': 'new',
          'cwd': '/tmp/work',
          'harness': 'claude',
          'prompt': 'fix the build\nnow',
        }),
      ]);
      transport.respond('{"muxer":"rex","tabs":[]}\n');
      expect(await future, const TermState(muxer: 'rex'));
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

    test('a stalled request times out and the next one is answered', () {
      fakeAsync((async) {
        var stalledCompleted = false;
        TermState? stalled;
        unawaited(
          client.fetchState().then((value) {
            stalledCompleted = true;
            stalled = value;
          }),
        );
        async.flushMicrotasks();

        async.elapse(const Duration(milliseconds: 200));
        async.flushMicrotasks();
        expect(stalledCompleted, isTrue);
        expect(stalled, isNull);

        TermState? next;
        unawaited(client.fetchState().then((value) => next = value));
        async.flushMicrotasks();
        // The late reply is dropped, so it cannot answer the next request.
        transport.respond('{"cwd":"/stale"}\n');
        transport.respond('{"cwd":"/tmp"}\n');
        async.flushMicrotasks();

        expect(next?.cwd, '/tmp');
      });
    });

    test('a request after close resolves with null', () async {
      await client.close();
      expect(await client.fetchState(), isNull);
      expect(transport.closeCount, 1);
    });

    test('focus and blur send wire ops and tolerate unknown op without closing', () async {
      final focusDone = client.focus();
      await pumpEventQueue();
      expect(transport.sentLines, [jsonEncode({'op': 'focus'})]);
      transport.respond('{"error":"unknown op"}\n');
      await focusDone;
      expect(client.isClosed, isFalse);

      final blurDone = client.blur();
      await pumpEventQueue();
      expect(transport.sentLines.last, jsonEncode({'op': 'blur'}));
      transport.respond('{"error":"unknown op"}\n');
      await blurDone;
      expect(client.isClosed, isFalse);

      final releaseDone = client.releaseSize();
      await pumpEventQueue();
      expect(transport.sentLines.last, jsonEncode({'op': 'release_size'}));
      transport.respond('{"error":"unknown op"}\n');
      await releaseDone;
      expect(client.isClosed, isFalse);

      // The channel remains open for subsequent state requests.
      final stateFuture = client.fetchState();
      await pumpEventQueue();
      transport.respond('{"cwd":"/srv/workstation-a"}\n');
      expect((await stateFuture)?.cwd, '/srv/workstation-a');
    });

    test('write error closes the client and notifies onClosed', () async {
      var closedCount = 0;
      final broken = FakeCtrlTransport()..throwOnSend = true;
      final c = TunnCtrlClient(
        broken,
        requestTimeout: const Duration(milliseconds: 200),
        onClosed: () => closedCount += 1,
      );
      addTearDown(c.close);

      expect(await c.fetchState(), isNull);
      expect(c.isClosed, isTrue);
      expect(closedCount, 1);
      expect(broken.closeCount, 1);
    });

    test('stream error closes the client and notifies onClosed', () async {
      var closedCount = 0;
      final failing = FakeCtrlTransport();
      final c = TunnCtrlClient(
        failing,
        requestTimeout: const Duration(milliseconds: 200),
        onClosed: () => closedCount += 1,
      );
      addTearDown(c.close);

      final future = c.fetchState();
      await pumpEventQueue();
      failing.fail(StateError('broken pipe'));
      expect(await future, isNull);
      expect(c.isClosed, isTrue);
      expect(closedCount, 1);
    });

    test('consecutive timeouts close a wedged client and notify onClosed', () async {
      var closedCount = 0;
      final wedged = FakeCtrlTransport();
      final c = TunnCtrlClient(
        wedged,
        requestTimeout: const Duration(milliseconds: 50),
        onClosed: () => closedCount += 1,
      );
      addTearDown(c.close);

      // First timeout keeps the client open for late-reply pairing.
      expect(await c.fetchState(), isNull);
      expect(c.isClosed, isFalse);
      expect(closedCount, 0);

      // Second consecutive timeout with no intervening reply closes and
      // recycles the client and transport.
      expect(await c.fetchState(), isNull);
      expect(c.isClosed, isTrue);
      expect(closedCount, 1);
      expect(wedged.closeCount, 1);
    });

    test('a response resets the consecutive timeout counter', () async {
      final t = FakeCtrlTransport();
      final c = TunnCtrlClient(
        t,
        requestTimeout: const Duration(milliseconds: 60),
      );
      addTearDown(c.close);

      // Timeout #1.
      expect(await c.fetchState(), isNull);
      expect(c.isClosed, isFalse);

      // Late reply + fresh reply resets consecutive timeouts.
      final ok = c.fetchState();
      await pumpEventQueue();
      t.respond('{"cwd":"/late"}\n');
      t.respond('{"cwd":"/ok"}\n');
      expect((await ok)?.cwd, '/ok');
      expect(c.isClosed, isFalse);

      // Another isolated timeout still does not close the client.
      expect(await c.fetchState(), isNull);
      expect(c.isClosed, isFalse);
    });
  });

  group('TunnCtrlChannel', () {
    test('retries failed opens with bounded exponential backoff and recovers', () async {
      var now = DateTime.utc(2026);
      var openAttempts = 0;
      var shouldFail = true;
      late FakeCtrlTransport liveTransport;

      final channel = TunnCtrlChannel(
        openTransport: () async {
          openAttempts += 1;
          if (shouldFail) {
            throw StateError('forwardLocal rejected');
          }
          liveTransport = FakeCtrlTransport();
          return liveTransport;
        },
        clock: () => now,
      );
      addTearDown(channel.close);

      // Expected backoff sequence: 1s, 2s, 4s, 8s, 15s (capped), 15s.
      const expectedDelays = [
        Duration(seconds: 1),
        Duration(seconds: 2),
        Duration(seconds: 4),
        Duration(seconds: 8),
        Duration(seconds: 15),
        Duration(seconds: 15),
      ];
      for (var i = 0; i < expectedDelays.length; i++) {
        expect(await channel.fetchState(), isNull);
        expect(openAttempts, i + 1);
        expect(channel.isBackedOff, isTrue);

        // Just before backoff expires: suppressed, no extra open attempt.
        now = now.add(expectedDelays[i] - const Duration(milliseconds: 1));
        expect(await channel.fetchState(), isNull);
        expect(openAttempts, i + 1);

        // Once backoff expires, the next call retries.
        now = now.add(const Duration(milliseconds: 1));
      }

      // Now the node accepts tunn.ctrl:0 -> recovers cleanly, never latched.
      shouldFail = false;
      final stateFuture = channel.fetchState();
      await pumpEventQueue();
      expect(openAttempts, expectedDelays.length + 1);
      expect(channel.isBackedOff, isFalse);
      liveTransport.respond('{"cwd":"/repo","muxer":"herdr","tabs":[]}\n');
      final state = await stateFuture;
      expect(state?.muxer, 'herdr');
      expect(state?.cwd, '/repo');
    });

    test('resetBackoff allows an immediate retry without waiting', () async {
      final now = DateTime.utc(2026);
      var openAttempts = 0;
      var failFirst = true;
      late FakeCtrlTransport liveTransport;

      final channel = TunnCtrlChannel(
        openTransport: () async {
          openAttempts += 1;
          if (failFirst) {
            failFirst = false;
            throw StateError('transient');
          }
          liveTransport = FakeCtrlTransport();
          return liveTransport;
        },
        clock: () => now,
      );
      addTearDown(channel.close);

      expect(await channel.fetchState(), isNull);
      expect(openAttempts, 1);
      expect(channel.isBackedOff, isTrue);

      channel.resetBackoff();
      expect(channel.isBackedOff, isFalse);

      final future = channel.fetchState();
      await pumpEventQueue();
      expect(openAttempts, 2);
      liveTransport.respond('{"cwd":"/recovered"}\n');
      expect((await future)?.cwd, '/recovered');
    });

    test('re-opens automatically after EOF or write error on an open client', () async {
      final transports = <FakeCtrlTransport>[];
      final channel = TunnCtrlChannel(
        openTransport: () async {
          final t = FakeCtrlTransport();
          transports.add(t);
          return t;
        },
      );
      addTearDown(channel.close);

      // First transport opens and serves one state.
      final f1 = channel.fetchState();
      await pumpEventQueue();
      expect(transports, hasLength(1));
      transports[0].respond('{"cwd":"/first"}\n');
      expect((await f1)?.cwd, '/first');

      // EOF on first transport clears _client.
      await transports[0].eof();
      await pumpEventQueue();

      // Next call automatically opens a second transport.
      final f2 = channel.fetchState();
      await pumpEventQueue();
      expect(transports, hasLength(2));
      transports[1].respond('{"cwd":"/second"}\n');
      expect((await f2)?.cwd, '/second');

      // Write error on second transport clears _client too.
      transports[1].throwOnSend = true;
      expect(await channel.fetchState(), isNull);
      await pumpEventQueue();

      // Next call automatically opens a third transport.
      final f3 = channel.fetchState();
      await pumpEventQueue();
      expect(transports, hasLength(3));
      transports[2].respond('{"cwd":"/third"}\n');
      expect((await f3)?.cwd, '/third');
    });

    test('openTimeout unblocks a hung openTransport and disposes late transport', () async {
      final now = DateTime.utc(2026);
      final lateCompleter = Completer<TunnCtrlTransport>();
      final lateTransport = FakeCtrlTransport();
      late FakeCtrlTransport freshTransport;
      var openAttempts = 0;

      final channel = TunnCtrlChannel(
        openTransport: () {
          openAttempts += 1;
          if (openAttempts == 1) {
            return lateCompleter.future;
          }
          freshTransport = FakeCtrlTransport();
          return Future<TunnCtrlTransport>.value(freshTransport);
        },
        openTimeout: const Duration(milliseconds: 50),
        clock: () => now,
      );
      addTearDown(channel.close);

      // First call times out instead of hanging _opening forever.
      expect(await channel.fetchState(), isNull);
      expect(openAttempts, 1);
      expect(channel.isBackedOff, isTrue);

      // If the hung forwardLocal eventually resolves late, it is closed cleanly.
      lateCompleter.complete(lateTransport);
      await pumpEventQueue();
      expect(lateTransport.closeCount, 1);

      // Resetting backoff opens a fresh transport and recovers.
      channel.resetBackoff();
      final f = channel.fetchState();
      await pumpEventQueue();
      expect(openAttempts, 2);
      freshTransport.respond('{"cwd":"/after-open-timeout"}\n');
      expect((await f)?.cwd, '/after-open-timeout');
    });

    test('consecutive request timeouts recycle a wedged transport automatically', () async {
      final transports = <FakeCtrlTransport>[];
      final channel = TunnCtrlChannel(
        openTransport: () async {
          final t = FakeCtrlTransport();
          transports.add(t);
          return t;
        },
        requestTimeout: const Duration(milliseconds: 50),
      );
      addTearDown(channel.close);

      // Two consecutive timeouts on transport 0 close and discard it.
      expect(await channel.fetchState(), isNull);
      expect(transports, hasLength(1));
      expect(transports[0].closeCount, 0);

      expect(await channel.fetchState(), isNull);
      expect(transports[0].closeCount, 1);

      // Next request opens transport 1 and succeeds.
      final f = channel.fetchState();
      await pumpEventQueue();
      expect(transports, hasLength(2));
      transports[1].respond('{"cwd":"/recycled"}\n');
      expect((await f)?.cwd, '/recycled');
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
      expect(state.cols, isNull);
      expect(state.rows, isNull);
    });

    test('parses positive cols and rows and ignores non-positive or mistyped values', () {
      final valid = TermState.fromJson({'cols': 180, 'rows': 48});
      expect(valid.cols, 180);
      expect(valid.rows, 48);
      expect(valid, const TermState(cols: 180, rows: 48));
      expect(valid, isNot(const TermState(cols: 120, rows: 48)));

      final invalid = TermState.fromJson({'cols': 0, 'rows': -5});
      expect(invalid.cols, isNull);
      expect(invalid.rows, isNull);

      final mistyped = TermState.fromJson({'cols': '180', 'rows': true});
      expect(mistyped.cols, isNull);
      expect(mistyped.rows, isNull);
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
      expect(state.tabs.first.status, blocked);
      expect(state.tabs.last.status, isNull);
      expect(
        state,
        const TermState(
          cwd: '/repo/webapp',
          stats: NodeStats(cpu: 3, mem: 41, disk: 72),
          muxer: 'herdr',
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

    test('an omitted or null tab status parses as null', () {
      expect(TerminalTab.fromJson(const {'id': '1'})!.status, isNull);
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
      const working = TerminalTab(
        id: '1',
        title: 'a',
        status: AgentStatus(state: AgentState.working),
      );
      const done = TerminalTab(
        id: '1',
        title: 'a',
        status: AgentStatus(state: AgentState.done),
      );
      expect(working == done, isFalse);
      expect(
        working,
        const TerminalTab(
          id: '1',
          title: 'a',
          status: AgentStatus(state: AgentState.working),
        ),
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

    test('isWindowsPlatform matches windows os/arch forms', () {
      expect(isWindowsPlatform('windows/amd64'), isTrue);
      expect(isWindowsPlatform('windows/arm64'), isTrue);
      expect(isWindowsPlatform('WINDOWS/AMD64'), isTrue);
      expect(isWindowsPlatform('windows'), isTrue);
      expect(isWindowsPlatform('linux/amd64'), isFalse);
      expect(isWindowsPlatform('darwin/arm64'), isFalse);
      expect(isWindowsPlatform('windows-box/amd64'), isFalse);
      expect(isWindowsPlatform(''), isFalse);
      expect(isWindowsPlatform(null), isFalse);
    });

    test('psQuote wraps every argument in PowerShell single quotes', () {
      expect(psQuote('C:/Users/Alice/repo'), "'C:/Users/Alice/repo'");
      expect(psQuote("it's a,b@c%d"), "'it''s a,b@c%d'");
      expect(psQuote('--'), "'--'");
      expect(psQuote(r'$HOME;rm -rf'), r"'$HOME;rm -rf'");
      expect(psQuote(''), "''");
    });

    test('toWindowsGitPath normalizes SFTP, Win32, and drive-root paths', () {
      expect(
        toWindowsGitPath('/C:/Users/Alice/repo'),
        'C:/Users/Alice/repo',
      );
      expect(
        toWindowsGitPath(r'C:\Users\Alice\repo'),
        'C:/Users/Alice/repo',
      );
      expect(toWindowsGitPath('/c:/users/a'), 'C:/users/a');
      expect(toWindowsGitPath('/C:'), 'C:/');
      expect(toWindowsGitPath('C:'), 'C:/');
      expect(toWindowsGitPath('/C:/'), 'C:/');
      expect(toWindowsGitPath('C:/'), 'C:/');
      expect(toWindowsGitPath(r'c:\'), 'C:/');
      expect(toWindowsGitPath('/home/user/repo'), '/home/user/repo');
    });

    test('toSftpWindowsPath normalizes Windows git roots to canonical SFTP form', () {
      expect(
        toSftpWindowsPath('C:/Users/Alice/repo'),
        '/C:/Users/Alice/repo',
      );
      expect(toSftpWindowsPath('c:/users/a'), '/C:/users/a');
      expect(
        toSftpWindowsPath(r'C:\Users\Alice\repo\'),
        '/C:/Users/Alice/repo',
      );
      expect(toSftpWindowsPath('C:/'), '/C:/');
      expect(toSftpWindowsPath('C:'), '/C:/');
      expect(toSftpWindowsPath('/c:/users/a'), '/C:/users/a');
      expect(toSftpWindowsPath('/C:'), '/C:/');
      expect(
        toSftpWindowsPath('C:/Users/Alice/repo\r\n'),
        '/C:/Users/Alice/repo',
      );
      expect(
        toSftpWindowsPath('C:/Users/Alice/../Bob'),
        '/C:/Users/Bob',
      );
      expect(toSftpWindowsPath('/home/user/repo'), '/home/user/repo');
    });

    test('gitCmd builds the read-only, non-prompting command line', () {
      expect(
        gitCmd('/srv/my app', 'status'),
        'GIT_TERMINAL_PROMPT=0 GIT_PAGER=cat git --no-pager --no-optional-locks '
        "--literal-pathspecs -c core.fsmonitor= -C '/srv/my app' status",
      );
    });

    test('gitCmd emits PowerShell 5.1/7 syntax on Windows', () {
      expect(
        gitCmd("/C:/Users/O'Connor/my repo", 'rev-parse --abbrev-ref HEAD', isWindows: true),
        r"$env:GIT_TERMINAL_PROMPT='0'; $env:GIT_PAGER='cat'; "
        '& git --no-pager --no-optional-locks --literal-pathspecs '
        "-c 'core.fsmonitor=' -C 'C:/Users/O''Connor/my repo' "
        'rev-parse --abbrev-ref HEAD',
      );
      expect(
        gitCmd('/C:', 'status', isWindows: true),
        contains("-C 'C:/' status"),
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
