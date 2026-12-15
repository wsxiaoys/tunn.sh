import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/remote_git_branch_resolver.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_ctrl_coordinator.dart';

import '../../support/terminal_doubles.dart';

ControllableAuxSession _newCtrlAux({TermState? state}) =>
    ControllableAuxSession(
      state: state,
      defaultExecOutput: const ExecOutput(
        exitCode: 0,
        stdout: 'main\n',
        stderr: '',
      ),
    );

void main() {
  test('falls back to snapshot agents when ctrl is degraded and transitions to live state', () async {
    final aux = _newCtrlAux();
    var notifications = 0;
    final events = <String>[];
    final branchResolver = RemoteGitBranchResolver(
      onBranchChanged: () => notifications += 1,
    );
    final coordinator = TerminalCtrlCoordinator(
      statePollInterval: const Duration(minutes: 5),
      cpuWarmupDelay: const Duration(minutes: 5),
      switchRedrawGrace: const Duration(milliseconds: 50),
      branchResolver: branchResolver,
      isConnected: () => true,
      getAux: () => aux,
      onNotifyStatus: () => notifications += 1,
      onCwdChanged: (_) {},
      emitEvent: (kind, _) => events.add(kind),
      snapshotAgents: const [
        RoomAgent(
          tab: 't1',
          title: 'agent-1',
          app: 'claude',
          status: AgentStatus(state: AgentState.working),
        ),
      ],
    );

    expect(coordinator.isUsingSnapshotTabs, isTrue);
    expect(coordinator.tabs.map((t) => t.id), ['t1']);

    // Poll returns null -> degraded, still using snapshot tabs.
    aux.state = null;
    coordinator.prepareForConnected();
    coordinator.startPolling();
    await pumpEventQueue();

    expect(coordinator.isCtrlDegraded, isTrue);
    expect(coordinator.isUsingSnapshotTabs, isTrue);

    // Live state arrives -> exits degraded and snapshot fallback.
    aux.state = const TermState(
      cwd: '/work',
      muxer: 'herdr',
      tabs: [
        TerminalTab(id: 'live-1', title: 'shell', active: true),
      ],
    );
    coordinator.refreshState();
    await pumpEventQueue();

    expect(coordinator.isCtrlDegraded, isFalse);
    expect(coordinator.isUsingSnapshotTabs, isFalse);
    expect(coordinator.muxer, 'herdr');
    expect(coordinator.tabs.map((t) => t.id), ['live-1']);
    expect(coordinator.cwd, '/work');
    expect(events, contains('state_applied'));

    coordinator.dispose();
  });

  test('isCtrlDegraded transitions false -> true -> false around live ctrl outage and recovery', () async {
    final aux = _newCtrlAux()
      ..state = const TermState(
        cwd: '/work',
        muxer: 'herdr',
        tabs: [TerminalTab(id: '1', title: 'claude', active: true)],
      );
    final coordinator = TerminalCtrlCoordinator(
      statePollInterval: const Duration(minutes: 5),
      cpuWarmupDelay: const Duration(minutes: 5),
      switchRedrawGrace: const Duration(milliseconds: 50),
      branchResolver: RemoteGitBranchResolver(onBranchChanged: () {}),
      isConnected: () => true,
      getAux: () => aux,
      onNotifyStatus: () {},
      onCwdChanged: (_) {},
      emitEvent: (_, _) {},
    );

    coordinator.prepareForConnected();
    coordinator.startPolling();
    await pumpEventQueue();
    expect(coordinator.isCtrlDegraded, isFalse);

    // Control channel poll fails after live state was established -> degraded.
    aux.state = null;
    coordinator.refreshState();
    await pumpEventQueue();
    expect(coordinator.isCtrlDegraded, isTrue);

    // Control channel recovers -> degraded clears automatically.
    aux.state = const TermState(
      cwd: '/work',
      muxer: 'herdr',
      tabs: [TerminalTab(id: '1', title: 'claude', active: true)],
    );
    coordinator.refreshState();
    await pumpEventQueue();
    expect(coordinator.isCtrlDegraded, isFalse);

    coordinator.dispose();
  });

  test('tab switch scrim clears on terminal output after selectTab reply', () async {
    final aux = _newCtrlAux();
    const initialTabs = [
      TerminalTab(id: '1', title: 'first', active: true),
      TerminalTab(id: '2', title: 'second'),
    ];
    const switchedTabs = [
      TerminalTab(id: '1', title: 'first'),
      TerminalTab(id: '2', title: 'second', active: true),
    ];
    aux.state = const TermState(muxer: 'herdr', tabs: initialTabs);
    aux.onTabAction = (action, {id, cwd, harness, prompt}) async =>
        const TermState(muxer: 'herdr', tabs: switchedTabs);

    final coordinator = TerminalCtrlCoordinator(
      statePollInterval: const Duration(minutes: 5),
      cpuWarmupDelay: const Duration(minutes: 5),
      switchRedrawGrace: const Duration(seconds: 5),
      branchResolver: RemoteGitBranchResolver(onBranchChanged: () {}),
      isConnected: () => true,
      getAux: () => aux,
      onNotifyStatus: () {},
      onCwdChanged: (_) {},
      emitEvent: (_, _) {},
    );

    coordinator.prepareForConnected();
    coordinator.startPolling();
    await pumpEventQueue();

    final ok = await coordinator.selectTab('2');
    expect(ok, isTrue);
    expect(coordinator.isSwitchingTab, isTrue);
    expect(coordinator.switchingTabId, '2');

    // Redraw bytes on stdout clear the scrim immediately.
    coordinator.onTerminalOutput('prompt\$ ');
    expect(coordinator.isSwitchingTab, isFalse);

    coordinator.dispose();
  });

  test('expected blocked tab hint clears when live state confirms active tab', () async {
    final aux = _newCtrlAux()
      ..state = const TermState(
        muxer: 'herdr',
        tabs: [TerminalTab(id: 'b1', title: 'blocked', active: true)],
      );

    final coordinator = TerminalCtrlCoordinator(
      statePollInterval: const Duration(minutes: 5),
      cpuWarmupDelay: const Duration(minutes: 5),
      switchRedrawGrace: const Duration(milliseconds: 50),
      branchResolver: RemoteGitBranchResolver(onBranchChanged: () {}),
      isConnected: () => true,
      getAux: () => aux,
      onNotifyStatus: () {},
      onCwdChanged: (_) {},
      emitEvent: (_, _) {},
    );

    coordinator.expectBlockedTab('b1');
    expect(coordinator.isActiveTabBlocked, isTrue);
    expect(coordinator.effectiveActiveTabId, 'b1');

    coordinator.prepareForConnected();
    coordinator.startPolling();
    await pumpEventQueue();

    expect(coordinator.expectedBlockedTabId, isNull);
    expect(coordinator.isActiveTabBlocked, isFalse);

    coordinator.dispose();
  });

  test('hadMuxer persists across clearStatus and clears only on live plain-shell state', () async {
    final aux = _newCtrlAux()
      ..state = const TermState(
        muxer: 'rex',
        tabs: [TerminalTab(id: 'b1', title: 'shell', active: true)],
      );

    final coordinator = TerminalCtrlCoordinator(
      statePollInterval: const Duration(minutes: 5),
      cpuWarmupDelay: const Duration(minutes: 5),
      switchRedrawGrace: const Duration(milliseconds: 50),
      branchResolver: RemoteGitBranchResolver(onBranchChanged: () {}),
      isConnected: () => true,
      getAux: () => aux,
      onNotifyStatus: () {},
      onCwdChanged: (_) {},
      emitEvent: (_, _) {},
    );

    expect(coordinator.hadMuxer, isFalse);

    coordinator.prepareForConnected();
    coordinator.startPolling();
    await pumpEventQueue();
    expect(coordinator.muxer, 'rex');
    expect(coordinator.hadMuxer, isTrue);

    // clearStatus() clears live muxer, but preserves hadMuxer for silent reconnect.
    coordinator.stopPolling();
    coordinator.clearStatus();
    expect(coordinator.muxer, isEmpty);
    expect(coordinator.hadMuxer, isTrue);

    // Only a live TermState with empty muxer clears hadMuxer.
    aux.state = const TermState(cwd: '/tmp');
    coordinator.prepareForConnected();
    coordinator.startPolling();
    await pumpEventQueue();
    expect(coordinator.hadMuxer, isFalse);

    coordinator.dispose();
  });

  test('onCwdChanged fires once live cwd confirms optimistic newTab and never fires for ~ placeholder', () async {
    final aux = _newCtrlAux()
      ..state = const TermState(
        cwd: '/work/old',
        muxer: 'herdr',
        tabs: [TerminalTab(id: '1', title: 'old', active: true)],
      );
    final notifiedCwds = <String>[];
    final coordinator = TerminalCtrlCoordinator(
      statePollInterval: const Duration(minutes: 5),
      cpuWarmupDelay: const Duration(minutes: 5),
      switchRedrawGrace: const Duration(milliseconds: 50),
      branchResolver: RemoteGitBranchResolver(onBranchChanged: () {}),
      isConnected: () => true,
      getAux: () => aux,
      onNotifyStatus: () {},
      onCwdChanged: notifiedCwds.add,
      emitEvent: (_, _) {},
    );

    coordinator.prepareForConnected();
    coordinator.startPolling();
    await pumpEventQueue();
    expect(notifiedCwds, ['/work/old']);

    // newTab without cwd -> '~' placeholder must NOT trigger onCwdChanged.
    aux.onTabAction = (action, {id, cwd, harness, prompt}) async => const TermState(
      muxer: 'herdr',
      tabs: [
        TerminalTab(id: '1', title: 'old'),
        TerminalTab(id: '2', title: 'new', active: true),
      ],
    );
    expect(await coordinator.newTab(), isTrue);
    expect(coordinator.cwd, isNull);
    expect(coordinator.cwdPlaceholder, '~');
    expect(notifiedCwds, ['/work/old']);

    // newTab with explicit '/work/api' -> live confirmation with same cwd still
    // notifies onCwdChanged so files prefetch warms '/work/api'.
    aux.onTabAction = (action, {id, cwd, harness, prompt}) async => const TermState(
      cwd: '/work/api',
      muxer: 'herdr',
      tabs: [
        TerminalTab(id: '1', title: 'old'),
        TerminalTab(id: '2', title: 'new'),
        TerminalTab(id: '3', title: 'api', workspace: '/work/api', active: true),
      ],
    );
    expect(await coordinator.newTab(cwd: '/work/api'), isTrue);
    expect(coordinator.cwd, '/work/api');
    expect(coordinator.cwdPlaceholder, isNull);
    expect(notifiedCwds, ['/work/old', '/work/api']);

    coordinator.dispose();
  });
}
