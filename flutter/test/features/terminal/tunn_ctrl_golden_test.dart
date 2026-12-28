import 'dart:async';
import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/data/tunn_ctrl_client.dart';
import 'package:tunn_app/features/terminal/domain/share_to_agent_model.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';

import '../../support/golden_vectors.dart';

class _CapturingCtrlTransport implements TunnCtrlTransport {
  final StreamController<List<int>> _incoming = StreamController<List<int>>();
  final List<Map<String, Object?>> sentRequests = <Map<String, Object?>>[];
  String nextReply = '{}';

  @override
  Stream<List<int>> get incoming => _incoming.stream;

  @override
  void send(List<int> data) {
    final line = utf8.decode(data).trim();
    sentRequests.add(
      (jsonDecode(line) as Map<Object?, Object?>).cast<String, Object?>(),
    );
    _incoming.add(utf8.encode('$nextReply\n'));
  }

  @override
  Future<void> close() => _incoming.close();
}

void main() {
  final doc = loadGoldenContractDoc('tunn_ctrl');
  final requests = indexGoldenVectors(doc['requests']);

  group('tunn_ctrl.json contract vectors', () {
    test('envelope metadata and request inventory match expected vectors', () {
      expect(doc['version'], 1);
      expect(doc['contract'], 'tunn_ctrl');
      expect(requests.keys.toList(), const [
        'state',
        'tab_select',
        'tab_new_plain',
        'tab_new_full',
        'tab_close',
        'focus',
        'blur',
        'release_size',
      ]);
    });

    test('TunnCtrlClient emits exact wire frames for every contract request', () async {
      final transport = _CapturingCtrlTransport();
      final client = TunnCtrlClient(transport);
      addTearDown(client.close);

      transport.nextReply = jsonEncode({
        'cwd': '/home/dev/workspace/app',
        'stats': {'cpu': 10, 'mem': 20, 'disk': 30},
        'muxer': 'rex',
      });

      final st = await client.fetchState();
      expect(st, isNotNull);
      expect(transport.sentRequests.last, requests['state']);

      await client.tabAction(TerminalTabAction.select, id: 'pane-2');
      expect(transport.sentRequests.last, requests['tab_select']);

      await client.tabAction(TerminalTabAction.newTab);
      expect(transport.sentRequests.last, requests['tab_new_plain']);

      await client.tabAction(
        TerminalTabAction.newTab,
        cwd: '~/workspace/app',
        workspace: 'ws-1',
        harness: 'claude',
        prompt: '  Review PR #42  ',
      );
      expect(transport.sentRequests.last, requests['tab_new_full']);

      await client.tabAction(TerminalTabAction.close, id: 'pane-2');
      expect(transport.sentRequests.last, requests['tab_close']);

      transport.nextReply = jsonEncode(doc['empty_ack']);
      await client.focus();
      expect(transport.sentRequests.last, requests['focus']);

      await client.blur();
      expect(transport.sentRequests.last, requests['blur']);

      await client.releaseSize();
      expect(transport.sentRequests.last, requests['release_size']);

      // Error responses resolve fetchState / tabAction to null cleanly.
      final errors = (doc['error_responses']! as Map<Object?, Object?>)
          .cast<String, Object?>();
      for (final entry in errors.entries) {
        transport.nextReply = jsonEncode(entry.value);
        final res = await client.tabAction(TerminalTabAction.newTab);
        expect(res, isNull, reason: 'error_responses[${entry.key}]');
      }
    });

    test('VT protoSwitchReset marker and reset-on-switch muxers match Go', () {
      final vt = (doc['vt_switch_reset']! as Map<Object?, Object?>)
          .cast<String, Object?>();
      final marker = vt['marker']! as String;
      final sequenceCount = vt['sequence_count']! as int;
      final resetMuxers = (vt['reset_on_switch_muxers']! as List<Object?>)
          .cast<String>();
      final nonResetMuxers = (vt['non_reset_muxers']! as List<Object?>)
          .cast<String>();

      expect(terminalSwitchResetMarker, marker);
      expect(sequenceCount, 21);
      expect(
        RegExp('\x1b\\[').allMatches(terminalSwitchResetMarker).length,
        sequenceCount,
      );

      for (final muxer in resetMuxers) {
        expect(
          muxerEmitsSwitchReset(muxer),
          isTrue,
          reason: '$muxer must be a reset-on-switch muxer',
        );
        expect(
          muxerEmitsSwitchReset(' ${muxer.toUpperCase()} '),
          isTrue,
          reason: '$muxer check must be case-insensitive and trimmed',
        );
      }
      for (final muxer in nonResetMuxers) {
        expect(
          muxerEmitsSwitchReset(muxer),
          isFalse,
          reason: '$muxer must not be a reset-on-switch muxer',
        );
      }
    });

    test('canonical coding-agent harness IDs, order, and labels match Go', () {
      final harnesses = (doc['harnesses']! as List<Object?>)
          .map((e) => (e! as Map<Object?, Object?>).cast<String, Object?>())
          .toList();

      expect(harnesses, hasLength(5));
      expect(
        defaultShareToAgentHarnesses,
        harnesses.map((h) => h['id']! as String).toList(),
      );
      for (final h in harnesses) {
        final id = h['id']! as String;
        final label = h['label']! as String;
        expect(
          shareToAgentHarnessLabel(id),
          label,
          reason: 'label mismatch for harness "$id"',
        );
      }
    });
  });
}
