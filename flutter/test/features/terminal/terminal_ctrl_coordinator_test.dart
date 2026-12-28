import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/remote_git_branch_resolver.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_ctrl_coordinator.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/room_doubles.dart';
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
  test(
    'falls back to snapshot agents when ctrl is degraded and transitions to live state',
    () async {
      final aux = _newCtrlAux();
      var notifications = 0;
      final events = <String>[];
      final branchResolver = RemoteGitBranchResolver(
        onBranchChanged: () => notifications += 1,
      );
      final coordinator = TerminalCtrlCoordinator(
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(minutes: 5),
          cpuWarmupDelay: Duration(minutes: 5),
        ),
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
        tabs: [TerminalTab(id: 'live-1', title: 'shell', active: true)],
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
    },
  );

  test(
    'isCtrlDegraded transitions false -> true -> false around live ctrl outage and recovery',
    () async {
      final aux = _newCtrlAux()
        ..state = const TermState(
          cwd: '/work',
          muxer: 'herdr',
          tabs: [TerminalTab(id: '1', title: 'claude', active: true)],
        );
      final coordinator = TerminalCtrlCoordinator(
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(minutes: 5),
          cpuWarmupDelay: Duration(minutes: 5),
        ),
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
    },
  );

  test(
    'tab switch scrim clears on terminal output after selectTab reply',
    () async {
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
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(minutes: 5),
          cpuWarmupDelay: Duration(minutes: 5),
        ),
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
    },
  );

  test(
    'expected blocked tab hint clears when live state confirms active tab',
    () async {
      final aux = _newCtrlAux()
        ..state = const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'b1', title: 'blocked', active: true)],
        );

      final coordinator = TerminalCtrlCoordinator(
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(minutes: 5),
          cpuWarmupDelay: Duration(minutes: 5),
        ),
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
    },
  );

  test(
    'hadMuxer persists across clearStatus and clears only on live plain-shell state',
    () async {
      final aux = _newCtrlAux()
        ..state = const TermState(
          muxer: 'rex',
          tabs: [TerminalTab(id: 'b1', title: 'shell', active: true)],
        );

      final coordinator = TerminalCtrlCoordinator(
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(minutes: 5),
          cpuWarmupDelay: Duration(minutes: 5),
        ),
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
    },
  );

  test(
    'onCwdChanged fires once live cwd confirms optimistic newTab and never fires for ~ placeholder',
    () async {
      final aux = _newCtrlAux()
        ..state = const TermState(
          cwd: '/work/old',
          muxer: 'herdr',
          tabs: [TerminalTab(id: '1', title: 'old', active: true)],
        );
      final notifiedCwds = <String>[];
      final coordinator = TerminalCtrlCoordinator(
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(minutes: 5),
          cpuWarmupDelay: Duration(minutes: 5),
        ),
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
      aux.onTabAction = (action, {id, cwd, harness, prompt}) async =>
          const TermState(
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
      aux.onTabAction = (action, {id, cwd, harness, prompt}) async =>
          const TermState(
            cwd: '/work/api',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: '1', title: 'old'),
              TerminalTab(id: '2', title: 'new'),
              TerminalTab(
                id: '3',
                title: 'api',
                workspace: '/work/api',
                active: true,
              ),
            ],
          );
      expect(await coordinator.newTab(cwd: '/work/api'), isTrue);
      expect(coordinator.cwd, '/work/api');
      expect(coordinator.cwdPlaceholder, isNull);
      expect(notifiedCwds, ['/work/old', '/work/api']);

      coordinator.dispose();
    },
  );

  group('TerminalCtrlPollingPolicy', () {
    test(
      'intervalFor selects focused, focused-blocked, and unfocused intervals',
      () {
        const policy = TerminalCtrlPollingPolicy();
        expect(
          policy.intervalFor(isFocused: true, isActiveTabBlocked: false),
          const Duration(milliseconds: 1500),
        );
        expect(
          policy.intervalFor(isFocused: true, isActiveTabBlocked: true),
          const Duration(seconds: 1),
        );
        expect(
          policy.intervalFor(isFocused: false, isActiveTabBlocked: false),
          const Duration(seconds: 8),
        );
        expect(
          policy.intervalFor(isFocused: false, isActiveTabBlocked: true),
          const Duration(seconds: 8),
        );
      },
    );

    test('fixed constructor applies uniform interval to all states', () {
      const policy = TerminalCtrlPollingPolicy.fixed(
        Duration(minutes: 5),
        cpuWarmupDelay: Duration(seconds: 10),
        gitBranchRefreshInterval: Duration(seconds: 30),
        blockedReplyPollDelays: [Duration(milliseconds: 100)],
      );
      expect(
        policy.intervalFor(isFocused: true, isActiveTabBlocked: false),
        const Duration(minutes: 5),
      );
      expect(
        policy.intervalFor(isFocused: true, isActiveTabBlocked: true),
        const Duration(minutes: 5),
      );
      expect(
        policy.intervalFor(isFocused: false, isActiveTabBlocked: false),
        const Duration(minutes: 5),
      );
      expect(
        policy.intervalFor(isFocused: false, isActiveTabBlocked: true),
        const Duration(minutes: 5),
      );
      expect(policy.cpuWarmupDelay, const Duration(seconds: 10));
      expect(policy.gitBranchRefreshInterval, const Duration(seconds: 30));
      expect(policy.blockedReplyPollDelays, const [
        Duration(milliseconds: 100),
      ]);
    });
  });

  group('focus-aware and lifecycle-aware polling', () {
    const workingTab = TerminalTab(
      id: 't1',
      title: 'claude',
      active: true,
      status: AgentStatus(state: AgentState.working),
    );
    const blockedTab = TerminalTab(
      id: 't1',
      title: 'claude',
      active: true,
      status: AgentStatus(
        state: AgentState.blocked,
        kind: AgentBlockedKind.permission,
      ),
    );

    test(
      'switches cadence across focused non-blocked (1500ms) -> focused blocked (1000ms) -> focused non-blocked (1500ms) -> unfocused (8000ms)',
      () {
        fakeAsync((async) {
          final aux = _newCtrlAux(
            state: const TermState(
              muxer: 'herdr',
              stats: NodeStats(cpu: 12, mem: 40, disk: 50),
              tabs: [workingTab],
            ),
          );
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(aux),
            clock: async.getClock(DateTime.utc(2026)).now,
          );
          addTearDown(controller.dispose);

          controller.notifyFocus();
          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 1);

          // Focused non-blocked: 1500ms cadence.
          async.elapse(const Duration(milliseconds: 1499));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 1);

          async.elapse(const Duration(milliseconds: 1));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 2);

          // Transition to blocked on the next poll -> switches to 1000ms.
          aux.state = const TermState(
            muxer: 'herdr',
            stats: NodeStats(cpu: 12, mem: 40, disk: 50),
            tabs: [blockedTab],
          );
          async.elapse(const Duration(milliseconds: 1500));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 3);
          expect(controller.isActiveTabBlocked, isTrue);

          // Now at 1000ms cadence while focused + blocked.
          async.elapse(const Duration(milliseconds: 999));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 3);

          async.elapse(const Duration(milliseconds: 1));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 4);

          // Leave blocked -> switches back to 1500ms.
          aux.state = const TermState(
            muxer: 'herdr',
            stats: NodeStats(cpu: 12, mem: 40, disk: 50),
            tabs: [workingTab],
          );
          async.elapse(const Duration(seconds: 1));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 5);
          expect(controller.isActiveTabBlocked, isFalse);

          async.elapse(const Duration(milliseconds: 1499));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 5);

          async.elapse(const Duration(milliseconds: 1));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 6);

          // Blur -> downgrades to 8000ms unfocused cadence.
          controller.notifyBlur();
          async.elapse(const Duration(milliseconds: 7999));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 6);

          async.elapse(const Duration(milliseconds: 1));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 7);
        });
      },
    );

    test(
      'triggers immediate refreshState on unfocused -> focused transition and avoids spurious repoll when already focused',
      () {
        fakeAsync((async) {
          final aux = _newCtrlAux(
            state: const TermState(
              muxer: 'herdr',
              stats: NodeStats(cpu: 12, mem: 40, disk: 50),
              tabs: [workingTab],
            ),
          );
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(aux),
            clock: async.getClock(DateTime.utc(2026)).now,
          );
          addTearDown(controller.dispose);

          // Connect while unfocused.
          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 1);

          // Transition unfocused -> focused triggers an immediate poll.
          controller.notifyFocus();
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 2);

          // Repeated notifyFocus while already focused does NOT trigger extra poll.
          controller.notifyFocus();
          controller.notifyFocus(force: true);
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 2);

          // Blur then re-focus triggers another immediate poll.
          controller.notifyBlur();
          controller.notifyFocus();
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 3);
        });
      },
    );

    test(
      'periodic git branch refresh runs on gitBranchRefreshInterval only while focused and never while unfocused',
      () {
        fakeAsync((async) {
          final aux = _newCtrlAux(
            state: const TermState(
              cwd: '/work/repo',
              muxer: 'herdr',
              stats: NodeStats(cpu: 12, mem: 40, disk: 50),
              tabs: [workingTab],
            ),
          );
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(aux),
            clock: async.getClock(DateTime.utc(2026)).now,
          );
          addTearDown(controller.dispose);

          int gitBranchCalls() => aux.commands
              .where((cmd) => cmd.contains('rev-parse --abbrev-ref HEAD'))
              .length;

          controller.notifyFocus();
          unawaited(controller.connect());
          async.flushMicrotasks();
          // Initial cwd change resolves git branch once (not double-run).
          expect(gitBranchCalls(), 1);

          // Before 9s elapses (polls at 1.5s, 3.0s, 4.5s, 6.0s, 7.5s): no extra git exec.
          async.elapse(const Duration(milliseconds: 8999));
          async.flushMicrotasks();
          expect(gitBranchCalls(), 1);

          // At 9.0s poll while focused: refreshes git branch.
          async.elapse(const Duration(milliseconds: 1));
          async.flushMicrotasks();
          expect(gitBranchCalls(), 2);

          // Blur: even across multiple unfocused polls (8s, 16s, 24s), git branch
          // is NEVER periodically refreshed while unfocused.
          controller.notifyBlur();
          async.elapse(const Duration(seconds: 25));
          async.flushMicrotasks();
          expect(gitBranchCalls(), 2);

          // Re-focus: immediate poll sees >9s elapsed since last refresh -> refreshes once.
          controller.notifyFocus();
          async.flushMicrotasks();
          expect(gitBranchCalls(), 3);
        });
      },
    );

    test(
      'handleAppPaused stops periodic and blocked-reply timers for focused and unfocused sessions, and resume restores them',
      () {
        fakeAsync((async) {
          final focusedAux = _newCtrlAux(
            state: const TermState(
              muxer: 'herdr',
              stats: NodeStats(cpu: 10, mem: 20, disk: 30),
              tabs: [blockedTab],
            ),
          );
          final unfocusedAux = _newCtrlAux(
            state: const TermState(
              muxer: 'herdr',
              stats: NodeStats(cpu: 10, mem: 20, disk: 30),
              tabs: [workingTab],
            ),
          );
          final focusedCtrl = TerminalSessionController(
            host: buildHost('focused'),
            repository: FakeTerminalRepository.immediate(focusedAux),
            clock: async.getClock(DateTime.utc(2026)).now,
          );
          final unfocusedCtrl = TerminalSessionController(
            host: buildHost('unfocused'),
            repository: FakeTerminalRepository.immediate(unfocusedAux),
            clock: async.getClock(DateTime.utc(2026)).now,
          );
          addTearDown(() {
            focusedCtrl.dispose();
            unfocusedCtrl.dispose();
          });

          focusedCtrl.notifyFocus();
          unawaited(focusedCtrl.connect());
          unawaited(unfocusedCtrl.connect());
          async.flushMicrotasks();
          expect(focusedAux.fetchStateCalls, 1);
          expect(unfocusedAux.fetchStateCalls, 1);

          // Arm blocked-reply poll timers on focused session, then pause app.
          focusedCtrl.notifyBlockedReplySent();
          focusedCtrl.handleAppPaused();
          unfocusedCtrl.handleAppPaused();
          async.flushMicrotasks();

          // While paused, NO periodic or reply-poll timers fire for either session.
          async.elapse(const Duration(seconds: 30));
          async.flushMicrotasks();
          expect(focusedAux.fetchStateCalls, 1);
          expect(unfocusedAux.fetchStateCalls, 1);

          // Transient inactive -> resumed restores unfocused session's 8s cadence.
          unfocusedCtrl.handleAppResumedFromInactive();
          async.elapse(const Duration(milliseconds: 7999));
          async.flushMicrotasks();
          expect(unfocusedAux.fetchStateCalls, 1);
          async.elapse(const Duration(milliseconds: 1));
          async.flushMicrotasks();
          expect(unfocusedAux.fetchStateCalls, 2);

          // Full handleAppResumed restores focused session with immediate poll + 1s blocked cadence.
          unawaited(focusedCtrl.handleAppResumed());
          async.flushMicrotasks();
          expect(focusedAux.fetchStateCalls, 2);

          async.elapse(const Duration(seconds: 1));
          async.flushMicrotasks();
          expect(focusedAux.fetchStateCalls, 3);
        });
      },
    );

    test(
      'AppResumeCoordinator transient inactive -> resumed restores polling on both active and unfocused workspace sessions',
      () {
        fakeAsync((async) {
          final auxA = _newCtrlAux(
            state: const TermState(
              muxer: 'herdr',
              stats: NodeStats(cpu: 10, mem: 20, disk: 30),
              tabs: [workingTab],
            ),
          );
          final auxB = _newCtrlAux(
            state: const TermState(
              muxer: 'herdr',
              stats: NodeStats(cpu: 10, mem: 20, disk: 30),
              tabs: [workingTab],
            ),
          );
          var connectIndex = 0;
          final repo = FakeTerminalRepository.counting((_) {
            connectIndex += 1;
            return connectIndex == 1 ? auxA : auxB;
          });
          final workspace = TerminalWorkspaceController(repo);
          addTearDown(workspace.dispose);

          final roomController = RoomController(
            InMemoryRoomRepository(paired: true),
            FakeRoomClient(
              info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
            ),
          );
          addTearDown(roomController.dispose);

          final coordinator = AppResumeCoordinator(
            roomController: roomController,
            workspaceController: workspace,
            initialState: AppLifecycleState.resumed,
          );
          addTearDown(coordinator.dispose);

          final sessionA = workspace.open(buildHost('node-a'));
          final sessionB = workspace.open(buildHost('node-b'));
          unawaited(sessionA.connect());
          unawaited(sessionB.connect());
          async.flushMicrotasks();
          // sessionB is active (focused), sessionA is unfocused.
          expect(auxA.fetchStateCalls, 1);
          expect(auxB.fetchStateCalls, 1);

          // Transient inactive pauses both sessions.
          coordinator.handleLifecycleState(AppLifecycleState.inactive);
          async.elapse(const Duration(seconds: 20));
          async.flushMicrotasks();
          expect(auxA.fetchStateCalls, 1);
          expect(auxB.fetchStateCalls, 1);

          // Resumed without backgrounding: active sessionB polls immediately
          // and resumes 1.5s cadence; unfocused sessionA resumes 8s cadence.
          coordinator.handleLifecycleState(AppLifecycleState.resumed);
          async.flushMicrotasks();
          expect(auxB.fetchStateCalls, 2);
          expect(auxA.fetchStateCalls, 1);

          async.elapse(const Duration(milliseconds: 1500));
          async.flushMicrotasks();
          expect(auxB.fetchStateCalls, 3);
          expect(auxA.fetchStateCalls, 1);

          async.elapse(const Duration(milliseconds: 6500));
          async.flushMicrotasks();
          expect(auxA.fetchStateCalls, 2);
        });
      },
    );
  });
}
