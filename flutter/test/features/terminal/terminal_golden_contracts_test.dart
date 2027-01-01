import 'dart:async';
import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/terminal/data/tunn_ctrl_client.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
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
  group('tunn_ctrl golden', () {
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
  });

  group('term_state golden', () {
final doc = loadGoldenContractDoc('term_state');
  final cases = indexGoldenVectors(doc['cases']);
  final edgeCases = indexGoldenVectors(doc['edge_cases']);

  group('term_state.json contract vectors', () {
    test('envelope metadata and case inventory match expected vectors', () {
      expect(doc['version'], 1);
      expect(doc['contract'], 'term_state');
      expect(cases.keys.toList(), const [
        'full_muxer_state',
        'plain_shell_minimal',
        'all_agent_states_and_blocked_kinds',
        'unknown_enum_and_edge_status_values',
        'empty_zero_term_state',
      ]);
      expect(edgeCases.keys.toList(), const [
        'null_optional_fields_and_malformed_entries',
        'ctrl_error_response',
        'chat_port_out_of_range_low',
        'chat_port_out_of_range_high',
        'chat_port_wrong_type',
      ]);
    });

    test('full_muxer_state', () {
      final state = TermState.fromJson(cases['full_muxer_state']!);

      expect(state.cwd, '/home/dev/workspace/app');
      expect(state.stats, const NodeStats(cpu: 24, mem: 61, disk: 48));
      expect(state.muxer, 'herdr');
      expect(state.cols, 180);
      expect(state.rows, 48);
      expect(state.chatPort, 7318);
      expect(state.tabs, hasLength(2));

      final t0 = state.tabs[0];
      expect(t0.id, 'pane-1');
      expect(t0.title, 'Review PR');
      expect(t0.app, 'claude');
      expect(t0.workspace, 'ws-1');
      expect(t0.workspaceLabel, 'backend');
      expect(t0.cwd, '~/workspace/app');
      expect(t0.cwdLabel, 'app');
      expect(t0.active, isTrue);
      expect(t0.chat, isTrue);
      expect(
        t0.status,
        const AgentStatus(
          state: AgentState.blocked,
          kind: AgentBlockedKind.permission,
          msg: 'Waiting for approval',
          prevMsg: true,
          progress: 60,
          since: '2026-12-06T10:00:00Z',
        ),
      );

      final t1 = state.tabs[1];
      expect(t1.id, 'pane-2');
      expect(t1.title, 'zsh');
      expect(t1.app, isEmpty);
      expect(t1.workspace, isEmpty);
      expect(t1.workspaceLabel, isEmpty);
      expect(t1.cwd, isEmpty);
      expect(t1.cwdLabel, isEmpty);
      expect(t1.active, isFalse);
      expect(t1.status, isNull);
      expect(t1.chat, isFalse);

      expect(state.harnesses, const [
        TermHarness(id: 'claude', label: 'Claude Code'),
        TermHarness(id: 'antigravity', label: 'Antigravity'),
        TermHarness(id: 'codex', label: 'Codex'),
        TermHarness(id: 'opencode', label: 'OpenCode'),
        TermHarness(id: 'pi', label: 'Pi'),
      ]);
    });

    test('plain_shell_minimal', () {
      final state = TermState.fromJson(cases['plain_shell_minimal']!);

      expect(state.cwd, '/home/dev');
      expect(state.stats, const NodeStats(cpu: -1, mem: -1, disk: -1));
      expect(state.stats!.hasAny, isFalse);
      expect(state.muxer, isEmpty);
      expect(state.cols, isNull);
      expect(state.rows, isNull);
      expect(state.chatPort, 0);
      expect(state.tabs, isEmpty);
      expect(state.harnesses, isEmpty);
    });

    test('all_agent_states_and_blocked_kinds', () {
      final state = TermState.fromJson(
        cases['all_agent_states_and_blocked_kinds']!,
      );

      expect(state.cwd, '/home/dev/workspace/app');
      expect(state.stats, const NodeStats(cpu: 12, mem: 45, disk: 70));
      expect(state.muxer, 'herdr');
      expect(state.harnesses, isEmpty);
      expect(state.tabs, hasLength(7));

      expect(
        state.tabs[0],
        const TerminalTab(
          id: 't-idle',
          title: 'Idle shell',
          status: AgentStatus(state: AgentState.idle),
        ),
      );
      expect(
        state.tabs[1],
        const TerminalTab(
          id: 't-working',
          title: 'Index repo',
          app: 'codex',
          active: true,
          status: AgentStatus(
            state: AgentState.working,
            msg: 'Indexing repository',
            progress: 0,
            since: '2026-12-06T10:01:00Z',
          ),
        ),
      );
      expect(
        state.tabs[2],
        const TerminalTab(
          id: 't-blocked-perm',
          title: 'Run command',
          app: 'claude',
          status: AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.permission,
            msg: 'Allow bash command?',
            since: '2026-12-06T10:02:00Z',
          ),
        ),
      );
      expect(
        state.tabs[3],
        const TerminalTab(
          id: 't-blocked-question',
          title: 'Schema migration',
          app: 'antigravity',
          status: AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.question,
            msg: 'Pick migration strategy',
            since: '2026-12-06T10:03:00Z',
          ),
        ),
      );
      expect(
        state.tabs[4],
        const TerminalTab(
          id: 't-blocked-auth',
          title: 'Deploy staging',
          app: 'opencode',
          status: AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.auth,
            msg: 'Re-authenticate SSO',
            since: '2026-12-06T10:04:00Z',
          ),
        ),
      );
      expect(
        state.tabs[5],
        const TerminalTab(
          id: 't-done',
          title: 'Run tests',
          app: 'pi',
          status: AgentStatus(
            state: AgentState.done,
            msg: 'All checks passed',
            progress: 100,
            since: '2026-12-06T10:05:00Z',
          ),
        ),
      );
      expect(
        state.tabs[6],
        const TerminalTab(
          id: 't-error',
          title: 'Build image',
          app: 'codex',
          status: AgentStatus(
            state: AgentState.error,
            msg: 'Command exited with status 1',
            since: '2026-12-06T10:06:00Z',
          ),
        ),
      );
    });

    test('unknown_enum_and_edge_status_values', () {
      final state = TermState.fromJson(
        cases['unknown_enum_and_edge_status_values']!,
      );

      expect(state.cwd, '/home/dev/workspace/app');
      expect(state.stats, const NodeStats(cpu: 5, mem: 30, disk: 50));
      expect(state.muxer, 'zellij');
      expect(state.tabs, hasLength(3));

      // Unknown state ("paused") parses as null status.
      expect(
        state.tabs[0],
        const TerminalTab(id: 't-unknown-state', title: 'Future state'),
      );
      // Blocked with unknown kind ("captcha") keeps state=blocked with kind=null.
      expect(
        state.tabs[1],
        const TerminalTab(
          id: 't-unknown-kind',
          title: 'Future kind',
          status: AgentStatus(
            state: AgentState.blocked,
            msg: 'Verify challenge',
          ),
        ),
      );
      // Non-blocked drops kind; empty msg forces prevMsg=false; progress > 100 -> null.
      expect(
        state.tabs[2],
        const TerminalTab(
          id: 't-nonblocked-edge',
          title: 'Working edge',
          active: true,
          status: AgentStatus(state: AgentState.working),
        ),
      );
      // Empty harness label falls back to harness id.
      expect(state.harnesses, const [TermHarness(id: 'pi', label: 'pi')]);
    });

    test('empty_zero_term_state', () {
      final state = TermState.fromJson(cases['empty_zero_term_state']!);

      expect(state.cwd, isEmpty);
      expect(state.stats, const NodeStats(cpu: 0, mem: 0, disk: 0));
      expect(state.stats!.hasAny, isTrue);
      expect(state.muxer, isEmpty);
      expect(state.cols, isNull);
      expect(state.rows, isNull);
      expect(state.chatPort, 0);
      expect(state.tabs, isEmpty);
      expect(state.harnesses, isEmpty);
    });

    test('edge: null_optional_fields_and_malformed_entries', () {
      final state = TermState.fromJson(
        edgeCases['null_optional_fields_and_malformed_entries']!,
      );

      expect(state.cwd, isEmpty);
      expect(state.stats, isNull);
      expect(state.muxer, isEmpty);
      expect(state.chatPort, 0);
      expect(state.tabs, const [
        TerminalTab(
          id: 'pane-valid',
          title: 'shell',
          app: 'claude',
          cwd: '~/workspace/app',
          cwdLabel: 'app',
        ),
      ]);
      expect(state.harnesses, const [
        TermHarness(id: 'codex', label: 'codex'),
      ]);
    });

    test('edge: ctrl_error_response', () {
      final wire = edgeCases['ctrl_error_response']!;
      expect(wire['error'], 'no active shell');

      // Direct TermState.fromJson degrades cleanly without throwing when fed
      // an error map (TunnCtrlClient checks containsKey('error') before calling it).
      final state = TermState.fromJson(wire);
      expect(state, const TermState());
    });

    test('edge: chat_port_out_of_range_low', () {
      final state = TermState.fromJson(
        edgeCases['chat_port_out_of_range_low']!,
      );
      expect(state.chatPort, 0);
      expect(state.tabs, const [
        TerminalTab(id: 'pane-1', title: 'claude', chat: true),
      ]);
      expect(
        state.resolveChatUrl(
          nodeName: 'workstation-a',
          tab: state.tabs.first,
          dark: true,
        ),
        isNull,
      );
    });

    test('edge: chat_port_out_of_range_high', () {
      final state = TermState.fromJson(
        edgeCases['chat_port_out_of_range_high']!,
      );
      expect(state.chatPort, 0);
      expect(state.tabs, const [
        TerminalTab(id: 'pane-1', title: 'claude'),
      ]);
    });

    test('edge: chat_port_wrong_type', () {
      final state = TermState.fromJson(edgeCases['chat_port_wrong_type']!);
      expect(state.chatPort, 0);
      expect(state.tabs, isEmpty);
    });
  });
  });

  group('node_stats golden', () {
final doc = loadGoldenContractDoc('node_stats');
  final cases = indexGoldenVectors(doc['cases']);
  final edgeCases = indexGoldenVectors(doc['edge_cases']);

  group('node_stats.json contract vectors', () {
    test('envelope metadata and case inventory match expected vectors', () {
      expect(doc['version'], 1);
      expect(doc['contract'], 'node_stats');
      expect(cases.keys.toList(), const [
        'typical_sample',
        'all_unavailable',
        'partial_metrics',
        'zero_boundaries',
        'max_boundaries',
      ]);
      expect(edgeCases.keys.toList(), const [
        'missing_all_fields',
        'null_and_wrong_types',
        'partial_missing_fields',
      ]);
    });

    test('typical_sample', () {
      final stats = NodeStats.fromJson(cases['typical_sample']!);
      expect(stats, const NodeStats(cpu: 24, mem: 61, disk: 48));
      expect(stats.hasAny, isTrue);
    });

    test('all_unavailable', () {
      final stats = NodeStats.fromJson(cases['all_unavailable']!);
      expect(stats, const NodeStats(cpu: -1, mem: -1, disk: -1));
      expect(stats.hasAny, isFalse);
    });

    test('partial_metrics', () {
      final stats = NodeStats.fromJson(cases['partial_metrics']!);
      expect(stats, const NodeStats(cpu: -1, mem: 42, disk: -1));
      expect(stats.hasAny, isTrue);
    });

    test('zero_boundaries', () {
      final stats = NodeStats.fromJson(cases['zero_boundaries']!);
      expect(stats, const NodeStats(cpu: 0, mem: 0, disk: 0));
      expect(stats.hasAny, isTrue);
    });

    test('max_boundaries', () {
      final stats = NodeStats.fromJson(cases['max_boundaries']!);
      expect(stats, const NodeStats(cpu: 100, mem: 100, disk: 100));
      expect(stats.hasAny, isTrue);
    });

    test('edge: missing_all_fields', () {
      final stats = NodeStats.fromJson(edgeCases['missing_all_fields']!);
      expect(stats, const NodeStats(cpu: -1, mem: -1, disk: -1));
      expect(stats.hasAny, isFalse);
    });

    test('edge: null_and_wrong_types', () {
      final stats = NodeStats.fromJson(edgeCases['null_and_wrong_types']!);
      expect(stats, const NodeStats(cpu: -1, mem: -1, disk: -1));
      expect(stats.hasAny, isFalse);
    });

    test('edge: partial_missing_fields', () {
      final stats = NodeStats.fromJson(edgeCases['partial_missing_fields']!);
      expect(stats, const NodeStats(cpu: 0, mem: -1, disk: -1));
      expect(stats.hasAny, isTrue);
    });
  });
  });
}
