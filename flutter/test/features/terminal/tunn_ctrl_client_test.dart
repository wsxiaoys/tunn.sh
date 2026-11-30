import 'dart:async';
import 'dart:convert';

import 'package:conduit/features/terminal/data/tunn_ctrl_client.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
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

    test('fetchStats parses a sample', () async {
      final future = client.fetchStats();
      await pumpEventQueue();
      expect(transport.sentLines, [jsonEncode({'op': 'stats'})]);

      transport.respond('{"cpu":23,"mem":61,"disk":44}\n');

      expect(await future, const NodeStats(cpu: 23, mem: 61, disk: 44));
    });

    test('fetchCwd parses a path', () async {
      final future = client.fetchCwd();
      await pumpEventQueue();
      expect(transport.sentLines, [jsonEncode({'op': 'cwd'})]);

      transport.respond('{"cwd":"/home/user/project"}\n');

      expect(await future, '/home/user/project');
    });

    test('an empty cwd resolves with null', () async {
      final future = client.fetchCwd();
      await pumpEventQueue();
      transport.respond('{"cwd":""}\n');
      expect(await future, isNull);
    });

    test('serializes concurrent requests one at a time', () async {
      final statsFuture = client.fetchStats();
      final cwdFuture = client.fetchCwd();
      await pumpEventQueue();

      // Only the first request is on the wire until its reply arrives.
      expect(transport.sentLines, [jsonEncode({'op': 'stats'})]);

      transport.respond('{"cpu":1,"mem":2,"disk":3}\n');
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({'op': 'stats'}),
        jsonEncode({'op': 'cwd'}),
      ]);

      transport.respond('{"cwd":"/home/u"}\n');

      expect(await statsFuture, const NodeStats(cpu: 1, mem: 2, disk: 3));
      expect(await cwdFuture, '/home/u');
    });

    test('reassembles a response split across TCP frames', () async {
      final future = client.fetchCwd();
      await pumpEventQueue();

      transport.respond('{"cw');
      transport.respond('d":"/srv/app"}');
      transport.respond('\n');

      expect(await future, '/srv/app');
    });

    test('an error reply resolves with null', () async {
      final future = client.fetchStats();
      await pumpEventQueue();
      transport.respond('{"error":"unknown op"}\n');
      expect(await future, isNull);
    });

    test('malformed JSON resolves with null', () async {
      final future = client.fetchCwd();
      await pumpEventQueue();
      transport.respond('this is not json\n');
      expect(await future, isNull);
    });

    test('EOF resolves a pending request with null', () async {
      final future = client.fetchStats();
      await pumpEventQueue();
      await transport.eof();
      expect(await future, isNull);
    });

    test('a stalled request times out and the next one is answered', () async {
      final stalled = client.fetchStats();
      await pumpEventQueue();
      await Future<void>.delayed(const Duration(milliseconds: 300));
      expect(await stalled, isNull);

      final next = client.fetchCwd();
      await pumpEventQueue();
      // The late stats reply is dropped, so it cannot answer the cwd request.
      transport.respond('{"cpu":9,"mem":9,"disk":9}\n');
      transport.respond('{"cwd":"/tmp"}\n');

      expect(await next, '/tmp');
    });

    test('a request after close resolves with null', () async {
      await client.close();
      expect(await client.fetchStats(), isNull);
      expect(transport.closeCount, 1);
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
