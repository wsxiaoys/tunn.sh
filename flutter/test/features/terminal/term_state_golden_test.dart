import 'dart:convert';
import 'dart:io';

import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  final fixtureFile = File('../internal/proto/testdata/term_state.json');

  test('TermState.fromJson decodes golden fixture (term_state.json)', () {
    final json =
        jsonDecode(fixtureFile.readAsStringSync()) as Map<String, dynamic>;
    final state = TermState.fromJson(json);

    expect(state.cwd, '/home/dev/workspace/app');
    expect(state.stats, const NodeStats(cpu: 24, mem: 61, disk: 48));
    expect(state.muxer, 'herdr');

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

    expect(state.harnesses, const [
      TermHarness(id: 'claude', label: 'Claude Code'),
      TermHarness(id: 'codex', label: 'Codex'),
    ]);
  });
}
