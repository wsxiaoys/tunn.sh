import 'dart:async';
import 'dart:convert';

import 'package:conduit/features/terminal/data/tunn_ctrl_client.dart';
import 'package:conduit/features/terminal/domain/conversation.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:flutter_test/flutter_test.dart';

/// The fetch reply pinned verbatim by PRD #333's wire contract.
const _contractFetch = '''
{
  "available": true,
  "tab_id": "w1:t1",
  "harness": "claude",
  "session_id": "00000000-0000-4000-8000-000000000001",
  "model": "claude-opus-4-6",
  "status": { "state": "idle" },
  "cursor": "18432",
  "reset": true,
  "messages": [
    { "id": "m1", "role": "user", "text": "Fix the test", "ts": 1733100000 },
    { "id": "m2", "role": "assistant", "text": "Fixed in foo_test.go.", "thinking": "Checked line 42...", "ts": 1733100012 }
  ]
}''';

String _line(String json) => '${jsonEncode(jsonDecode(json))}\n';

void main() {
  group('TermState harness', () {
    test('parses on tabs and on the plain shell', () {
      final muxed = TermState.fromJson(
        jsonDecode(
              '{"muxer":"herdr","tabs":[{"id":"w1:t1","title":"agents",'
              '"active":true,"harness":"claude"},{"id":"w1:t2",'
              '"title":"shell"}]}',
            )
            as Map<String, dynamic>,
      );
      expect(muxed.tabs.first.harness, 'claude');
      expect(muxed.tabs.last.harness, isEmpty);
      expect(muxed.harness, isEmpty);

      final plain = TermState.fromJson(
        jsonDecode('{"cwd":"/r","harness":"codex"}') as Map<String, dynamic>,
      );
      expect(plain.harness, 'codex');
    });

    test('a missing or mistyped harness is empty', () {
      final state = TermState.fromJson(
        jsonDecode(
              '{"harness":7,"muxer":"zellij","tabs":[{"id":"1","title":"x",'
              '"harness":null}]}',
            )
            as Map<String, dynamic>,
      );
      expect(state.harness, isEmpty);
      expect(state.tabs.single.harness, isEmpty);
    });

    test('takes part in equality and survives copyWith', () {
      const a = TerminalTab(id: '1', title: 't', harness: 'pi');
      expect(a, isNot(const TerminalTab(id: '1', title: 't')));
      expect(a.copyWith(active: true).harness, 'pi');
      expect(const TermState(harness: 'opencode'), isNot(const TermState()));
      expect(
        const TermState(harness: 'opencode').hashCode,
        const TermState(harness: 'opencode').hashCode,
      );
    });
  });

  group('ConversationSnapshot', () {
    test('parses the pinned contract reply', () {
      final snapshot = ConversationSnapshot.fromJson(
        jsonDecode(_contractFetch) as Map<String, dynamic>,
      );
      expect(
        snapshot,
        const ConversationSnapshot(
          available: true,
          tabId: 'w1:t1',
          harness: 'claude',
          sessionId: '00000000-0000-4000-8000-000000000001',
          model: 'claude-opus-4-6',
          status: AgentStatus(state: AgentState.idle),
          cursor: '18432',
          reset: true,
          messages: [
            ConversationMessage(
              id: 'm1',
              role: ConversationRole.user,
              text: 'Fix the test',
              ts: 1733100000,
            ),
            ConversationMessage(
              id: 'm2',
              role: ConversationRole.assistant,
              text: 'Fixed in foo_test.go.',
              thinking: 'Checked line 42...',
              ts: 1733100012,
            ),
          ],
        ),
      );
    });

    test('reads a step\'s tool-call count and labels it', () {
      ConversationMessage parse(String calls) => ConversationMessage.fromJson(
        jsonDecode(
          '{"id":"a","role":"assistant","text":"Found it."$calls}',
        ),
      )!;
      final message = parse(',"toolCalls":3');
      expect(message.toolCalls, 3);
      expect(message.toolSummary, '3 tool calls');
      final one = parse(',"toolCalls":1');
      expect(one.toolSummary, '1 tool call');
      // Absent, zero, negative or malformed: no calls, and no summary. The
      // old wire's name list is not read at all.
      for (final bad in [
        '',
        ',"toolCalls":0',
        ',"toolCalls":-2',
        ',"toolCalls":"3"',
        ',"tools":["Read","Bash"]',
      ]) {
        final bare = parse(bad);
        expect(bare.toolCalls, 0, reason: bad);
        expect(bare.toolSummary, isEmpty, reason: bad);
      }
      // The count takes part in equality, so a poll that adds a call
      // re-renders.
      expect(
        message ==
            const ConversationMessage(
              id: 'a',
              role: ConversationRole.assistant,
              text: 'Found it.',
            ),
        isFalse,
      );
    });

    test('available:false (or absent) is unavailable', () {
      expect(
        ConversationSnapshot.fromJson(const {'available': false}),
        ConversationSnapshot.unavailable,
      );
      expect(
        ConversationSnapshot.fromJson(const {'harness': 'claude'}),
        ConversationSnapshot.unavailable,
      );
    });

    test('drops messages without an id or with an unknown role', () {
      final snapshot = ConversationSnapshot.fromJson(
        jsonDecode(
              '{"available":true,"messages":[{"id":"a","role":"user",'
              '"text":"hi"},{"role":"user","text":"no id"},{"id":"b",'
              '"role":"tool","text":"x"},{"id":"c","role":"system"},'
              '"junk",{"id":"d","role":"assistant"}]}',
            )
            as Map<String, dynamic>,
      );
      expect(snapshot.messages.map((m) => m.id), ['a', 'd']);
      expect(snapshot.messages.last.text, isEmpty);
      expect(snapshot.messages.last.thinking, isEmpty);
      expect(snapshot.messages.last.ts, 0);
    });

    test('a reset replaces the list', () {
      const old = [
        ConversationMessage(id: 'x', role: ConversationRole.user, text: 'x'),
      ];
      const reply = ConversationSnapshot(
        available: true,
        reset: true,
        messages: [
          ConversationMessage(id: 'y', role: ConversationRole.user, text: 'y'),
        ],
      );
      expect(reply.mergeInto(old).map((m) => m.id), ['y']);
      expect(
        const ConversationSnapshot(available: true, reset: true).mergeInto(old),
        isEmpty,
      );
    });

    test('an increment updates by id and appends new messages', () {
      const old = [
        ConversationMessage(id: 'm1', role: ConversationRole.user, text: 'a'),
        ConversationMessage(
          id: 'm2',
          role: ConversationRole.assistant,
          text: 'partial',
        ),
      ];
      const reply = ConversationSnapshot(
        available: true,
        messages: [
          ConversationMessage(
            id: 'm2',
            role: ConversationRole.assistant,
            text: 'complete',
          ),
          ConversationMessage(id: 'm3', role: ConversationRole.user, text: 'c'),
        ],
      );
      final merged = reply.mergeInto(old);
      expect(merged.map((m) => m.id), ['m1', 'm2', 'm3']);
      expect(merged[1].text, 'complete');
      // An empty increment keeps the very same list.
      expect(
        identical(
          const ConversationSnapshot(available: true).mergeInto(old),
          old,
        ),
        isTrue,
      );
    });

    test('send results', () {
      expect(
        ConversationSendResult.fromJson(const {'ok': true}),
        const ConversationSendResult.ok(),
      );
      expect(
        ConversationSendResult.fromJson(const {
          'ok': false,
          'error': 'agent is waiting in terminal',
        }),
        const ConversationSendResult.refused('agent is waiting in terminal'),
      );
      expect(
        ConversationSendResult.fromJson(const {'error': 'unknown op'}).ok,
        isFalse,
      );
      expect(ConversationSendResult.fromJson(null).ok, isFalse);
      expect(
        ConversationSendResult.fromJson(const {'ok': false}).error,
        isNotEmpty,
      );
    });
  });

  group('TunnCtrlClient conversation', () {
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

    test('fetch sends the pinned request and parses the reply', () async {
      final future = client.fetchConversation(
        tabId: 'w1:t1',
        cursor: '0',
        sessionId: '',
      );
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({
          'op': 'conversation',
          'action': 'fetch',
          'tab_id': 'w1:t1',
          'cursor': '0',
          'session_id': '',
        }),
      ]);
      transport.respond(_line(_contractFetch));
      final snapshot = await future;
      expect(snapshot!.available, isTrue);
      expect(snapshot.reset, isTrue);
      expect(snapshot.cursor, '18432');
      expect(snapshot.messages, hasLength(2));
    });

    test('an incremental poll echoes the cursor and session id', () async {
      final future = client.fetchConversation(
        tabId: 'w1:t1',
        cursor: '18432',
        sessionId: '00000000-0000-4000-8000-000000000001',
      );
      await pumpEventQueue();
      final sent = jsonDecode(transport.sentLines.single) as Map;
      expect(sent['cursor'], '18432');
      expect(sent['session_id'], '00000000-0000-4000-8000-000000000001');
      transport.respond(
        '{"available":true,"tab_id":"w1:t1","harness":"claude",'
        '"session_id":"00000000-0000-4000-8000-000000000001",'
        '"cursor":"19000","reset":false,"messages":[{"id":"m3",'
        '"role":"user","text":"Run the tests too"}]}\n',
      );
      final snapshot = await future;
      expect(snapshot!.reset, isFalse);
      expect(snapshot.cursor, '19000');
      expect(snapshot.messages.single.text, 'Run the tests too');
    });

    test('defaults send empty fields for the plain shell', () async {
      final future = client.fetchConversation();
      await pumpEventQueue();
      expect(jsonDecode(transport.sentLines.single), {
        'op': 'conversation',
        'action': 'fetch',
        'tab_id': '',
        'cursor': '',
        'session_id': '',
      });
      transport.respond('{"available":false}\n');
      expect(await future, ConversationSnapshot.unavailable);
    });

    test('an error reply (an older node) resolves null', () async {
      final future = client.fetchConversation();
      await pumpEventQueue();
      transport.respond('{"error":"unknown op"}\n');
      expect(await future, isNull);
    });

    test('send ok', () async {
      final future = client.sendConversationPrompt(
        'Run the tests too',
        tabId: 'w1:t1',
      );
      await pumpEventQueue();
      expect(transport.sentLines, [
        jsonEncode({
          'op': 'conversation',
          'action': 'send',
          'tab_id': 'w1:t1',
          'text': 'Run the tests too',
        }),
      ]);
      transport.respond('{"ok":true}\n');
      expect(await future, const ConversationSendResult.ok());
    });

    test('send refused keeps the node reason', () async {
      final future = client.sendConversationPrompt('hi');
      await pumpEventQueue();
      transport.respond(
        '{"ok":false,"error":"agent is waiting in terminal"}\n',
      );
      final result = await future;
      expect(result.ok, isFalse);
      expect(result.error, 'agent is waiting in terminal');
    });

    test('a send that times out is a refusal, not a throw', () async {
      final result = await client.sendConversationPrompt('hi');
      expect(result.ok, isFalse);
    });
  });
}

class _FakeTransport implements TunnCtrlTransport {
  final StreamController<List<int>> _incoming = StreamController<List<int>>();
  final List<int> _raw = [];
  final List<String> sentLines = [];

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
    unawaited(_incoming.close());
  }

  void respond(String text) => _incoming.add(utf8.encode(text));
}
