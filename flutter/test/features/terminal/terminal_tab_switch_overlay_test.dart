import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';

import '../../app/app_shell_test_support.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

ControllableAuxSession _switchableSession({required TermState state}) =>
    ControllableAuxSession(
      state: state,
      cwdForSelectedTab: (id) => '/repo/$id',
      defaultExecOutput: const ExecOutput(exitCode: 1, stdout: '', stderr: ''),
    );

(ControllableAuxSession, TerminalSessionController) _createSwitchController({
  required TermState state,
  Duration? switchRedrawGrace,
  Duration? switchResetGrace,
  List<RoomAgent> snapshotAgents = const [],
  SshTerminalRepository? repository,
  bool registerTearDown = true,
}) {
  final session = _switchableSession(state: state);
  final controller = TerminalSessionController(
    host: buildHost('box'),
    repository: repository ?? FakeTerminalRepository.immediate(session),
    pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
      Duration(hours: 1),
      cpuWarmupDelay: Duration(hours: 1),
    ),
    switchRedrawGrace: switchRedrawGrace ?? const Duration(milliseconds: 200),
    switchResetGrace: switchResetGrace ?? const Duration(milliseconds: 2500),
    snapshotAgents: snapshotAgents,
  );
  if (registerTearDown) {
    addTearDown(controller.dispose);
  }
  return (session, controller);
}

Future<(ControllableAuxSession, TerminalSessionController)>
_connectSwitchController({
  required TermState state,
  Duration? switchRedrawGrace,
  Duration? switchResetGrace,
  List<RoomAgent> snapshotAgents = const [],
  SshTerminalRepository? repository,
}) async {
  final (session, controller) = _createSwitchController(
    state: state,
    switchRedrawGrace: switchRedrawGrace,
    switchResetGrace: switchResetGrace,
    snapshotAgents: snapshotAgents,
    repository: repository,
  );
  await controller.connect();
  await pumpEventQueue();
  return (session, controller);
}

Future<void> _pumpSwitchingOverlay(
  WidgetTester tester, {
  String? tabTitle,
  TerminalSwitchBlocker blocker = TerminalSwitchBlocker.none,
  bool isCreating = false,
  String? previewSnippet,
  String? previewTimestamp,
  AgentState? previewAlertState,
  DateTime Function() clock = DateTime.now,
}) => tester.pumpWidget(
  MaterialApp(
    home: Scaffold(
      body: TerminalSwitchingOverlay(
        palette: AppPalette.catppuccin,
        brightness: Brightness.dark,
        tabTitle: tabTitle,
        blocker: blocker,
        isCreating: isCreating,
        previewSnippet: previewSnippet,
        previewTimestamp: previewTimestamp,
        previewAlertState: previewAlertState,
        clock: clock,
      ),
    ),
  ),
);

void main() {
  setUpAll(installNoopWakelock);

  Future<void> settle(WidgetTester tester) async {
    for (var i = 0; i < 15; i++) {
      await tester.pump(const Duration(milliseconds: 20));
    }
  }

  group('TerminalSessionController tab-switch state', () {
    test(
      'holds switching state until selectTab completes and stdout redraws',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
              TerminalTab(id: 'tab3', title: 'deploy'),
            ],
          ),
        );
        expect(controller.activeTab?.id, 'tab1');
        expect(controller.isSwitchingTab, isFalse);

        session.holdTabActions = true;
        final done = controller.selectTab('tab3');

        expect(controller.isSwitchingTab, isTrue);
        expect(controller.switchingTabId, 'tab3');
        expect(controller.switchingTabTitle, 'deploy');

        // Even if tab1 emits output while selectTab is still in flight, the
        // scrim stays up until selectTab returns AND the new tab redraws.
        session.emitStdout('stale output from tab1\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isTrue);

        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/tab3',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api'),
              TerminalTab(id: 'tab3', title: 'deploy', active: true),
            ],
          ),
        );
        expect(await done, isTrue);

        // Still awaiting tab3's redraw bytes right after tabAction returns.
        expect(controller.isSwitchingTab, isTrue);

        // First stdout chunk after tabAction lifts the scrim immediately.
        session.emitStdout('\x1b[2Jtab3 screen ready\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.switchingTabTitle, isNull);
      },
    );

    test('clears switching state after switchRedrawGrace for a quiet tab', () {
      fakeAsync((async) {
        final (_, controller) = _createSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'zellij',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
              TerminalTab(id: 'tab3', title: 'quiet'),
            ],
          ),
          switchRedrawGrace: const Duration(milliseconds: 60),
          registerTearDown: false,
        );
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          bool? selected;
          unawaited(controller.selectTab('tab3').then((v) => selected = v));
          async.flushMicrotasks();
          expect(selected, isTrue);
          expect(controller.isSwitchingTab, isTrue);

          async.elapse(const Duration(milliseconds: 59));
          expect(controller.isSwitchingTab, isTrue);

          async.elapse(const Duration(milliseconds: 31));
          expect(controller.isSwitchingTab, isFalse);
        } finally {
          controller.dispose();
        }
      });
    });

    test(
      'clears switching state immediately when selectTab is refused',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
              TerminalTab(id: 'tab3', title: 'deploy'),
            ],
          ),
        );

        session.refuseTabActions = true;
        expect(await controller.selectTab('tab3'), isFalse);
        expect(controller.isSwitchingTab, isFalse);
      },
    );

    test(
      'rapid double switch keeps scrim until the final switch finishes',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
              TerminalTab(id: 'tab3', title: 'three'),
            ],
          ),
        );

        session.holdTabActions = true;
        final first = controller.selectTab('tab2');
        final second = controller.selectTab('tab3');
        expect(controller.switchingTabId, 'tab3');
        expect(controller.switchingTabTitle, 'three');

        // First reply lands: second switch is still in flight, so scrim stays up
        // and stdout does not prematurely clear it.
        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/tab2',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one'),
              TerminalTab(id: 'tab2', title: 'two', active: true),
              TerminalTab(id: 'tab3', title: 'three'),
            ],
          ),
        );
        expect(await first, isTrue);
        session.emitStdout('tab2 frame\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.switchingTabId, 'tab3');

        // Second reply lands + tab3 redraws -> scrim lifts.
        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/tab3',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one'),
              TerminalTab(id: 'tab2', title: 'two'),
              TerminalTab(id: 'tab3', title: 'three', active: true),
            ],
          ),
        );
        expect(await second, isTrue);
        expect(controller.isSwitchingTab, isTrue);
        session.emitStdout('tab3 frame\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
      },
    );

    test(
      'beginTabSwitch while connecting preserves target dir across wrong-tab initial poll and resolves branch after connect',
      () async {
        final (session, controller) = _createSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'tab1',
                title: 'api',
                workspace: '/repo/tab1',
                active: true,
              ),
              TerminalTab(id: 'tab3', title: 'deploy', workspace: '/repo/tab3'),
            ],
          ),
          snapshotAgents: const [
            RoomAgent(
              tab: 'tab1',
              title: 'api',
              workspace: '/repo/tab1',
              status: AgentStatus(state: AgentState.working),
            ),
            RoomAgent(
              tab: 'tab3',
              title: 'deploy',
              workspace: '/repo/tab3',
              status: AgentStatus(state: AgentState.working),
            ),
          ],
        );
        session.execResults[gitCmd(
          '/repo/tab3',
          'rev-parse --abbrev-ref HEAD',
        )] = const ExecOutput(
          exitCode: 0,
          stdout: 'release\n',
          stderr: '',
        );

        // Jump starts before connect: shows target tab3's path immediately.
        controller.beginTabSwitch('tab3', title: 'deploy');
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.cwd, '/repo/tab3');
        expect(controller.cwdPlaceholder, isNull);
        expect(controller.gitBranch, isNull);

        // Connect completes and initial poll reports tab1 active: must NOT
        // overwrite target tab3's header directory with /repo/tab1.
        await controller.connect();
        await pumpEventQueue();
        expect(controller.cwd, '/repo/tab3');
        expect(controller.activeTab?.id, 'tab1');

        // Now selectTab('tab3') runs -> starts branch resolution in parallel
        // even though _cwd was already '/repo/tab3' from pre-connect switch.
        session.holdTabActions = true;
        final done = controller.selectTab('tab3');
        await pumpEventQueue();
        expect(session.commands, [
          gitCmd('/repo/tab3', 'rev-parse --abbrev-ref HEAD'),
        ]);
        expect(controller.gitBranch, 'release');

        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/tab3',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', workspace: '/repo/tab1'),
              TerminalTab(
                id: 'tab3',
                title: 'deploy',
                workspace: '/repo/tab3',
                active: true,
              ),
            ],
          ),
        );
        expect(await done, isTrue);
        expect(controller.cwd, '/repo/tab3');
        expect(controller.gitBranch, 'release');
        // Only one git call (not duplicated on reply).
        expect(session.commands, hasLength(1));
      },
    );

    test(
      'beginTabSwitch when initial poll already has target tab active keeps cwd on cancelTabSwitch',
      () async {
        final (session, controller) = _createSwitchController(
          state: const TermState(
            cwd: '/repo/tab3',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api'),
              TerminalTab(
                id: 'tab3',
                title: 'deploy',
                workspace: '/repo/tab3',
                active: true,
              ),
            ],
          ),
          snapshotAgents: const [
            RoomAgent(
              tab: 'tab3',
              title: 'deploy',
              workspace: '/repo/tab3',
              status: AgentStatus(state: AgentState.working),
            ),
          ],
        );
        session.execResults[gitCmd(
          '/repo/tab3',
          'rev-parse --abbrev-ref HEAD',
        )] = const ExecOutput(
          exitCode: 0,
          stdout: 'main\n',
          stderr: '',
        );

        controller.beginTabSwitch('tab3', title: 'deploy');
        await controller.connect();
        await pumpEventQueue();

        expect(controller.activeTab?.id, 'tab3');
        expect(controller.cwd, '/repo/tab3');
        expect(controller.gitBranch, 'main');

        // ShellNavigationCoordinator cancels the switch because tab3 is already active.
        controller.cancelTabSwitch();
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.cwd, '/repo/tab3');
        expect(controller.gitBranch, 'main');
      },
    );

    test(
      'cancelTabSwitch restores previous cwd and branch when switch never completed',
      () async {
        final (session, controller) = _createSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'tab1',
                title: 'api',
                workspace: '/repo/tab1',
                active: true,
              ),
              TerminalTab(id: 'tab3', title: 'deploy', cwdLabel: 'deploy-dir'),
            ],
          ),
        );
        session.execResults[gitCmd(
          '/repo/tab1',
          'rev-parse --abbrev-ref HEAD',
        )] = const ExecOutput(
          exitCode: 0,
          stdout: 'main\n',
          stderr: '',
        );

        await controller.connect();
        await pumpEventQueue();
        expect(controller.cwd, '/repo/tab1');
        expect(controller.gitBranch, 'main');

        controller.beginTabSwitch('tab3', title: 'deploy');
        expect(controller.cwd, isNull);
        expect(controller.cwdPlaceholder, 'deploy-dir');
        expect(controller.gitBranch, isNull);

        controller.cancelTabSwitch();
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.cwd, '/repo/tab1');
        expect(controller.cwdPlaceholder, isNull);
        expect(controller.gitBranch, 'main');
      },
    );

    test(
      'connection failure clears pre-connect beginTabSwitch cwd and placeholder',
      () async {
        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: FakeTerminalRepository.noNetwork(),
          snapshotAgents: const [
            RoomAgent(
              tab: 'tab3',
              title: 'deploy',
              cwdLabel: 'deploy-dir',
              status: AgentStatus(state: AgentState.working),
            ),
          ],
        );
        addTearDown(controller.dispose);

        controller.beginTabSwitch('tab3', title: 'deploy');
        expect(controller.cwdPlaceholder, 'deploy-dir');
        expect(controller.isSwitchingTab, isTrue);

        await controller.connect();
        expect(controller.status, TerminalConnectionStatus.failed);
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.cwd, isNull);
        expect(controller.cwdPlaceholder, isNull);
        expect(controller.gitBranch, isNull);
      },
    );
  });

  group('AppShell -> TerminalPage tab-switch UX', () {
    testWidgets(
      'returning from tab1 to Room and tapping another tab hides stale screen/cwd for unknown cwdLabel, shows known cwdLabel immediately, and skips scrim for already-active tab',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 'tab1',
                    title: 'api-server',
                    cwdLabel: 'tab1-dir',
                    status: AgentStatus(state: AgentState.working),
                  ),
                  RoomAgent(
                    tab: 'tab2',
                    title: 'worker-job',
                    status: AgentStatus(state: AgentState.working),
                  ),
                  RoomAgent(
                    tab: 'tab3',
                    title: 'deploy-job',
                    cwdLabel: 'deploy-dir',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        final controller = RoomController(repository, client);
        final fakeSession = _switchableSession(
          state: const TermState(
            cwd: '/workspace/tab1-dir',
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'tab1',
                title: 'api-server',
                cwdLabel: 'tab1-dir',
                status: AgentStatus(state: AgentState.working),
                active: true,
              ),
              TerminalTab(
                id: 'tab2',
                title: 'worker-job',
                status: AgentStatus(state: AgentState.working),
              ),
              TerminalTab(
                id: 'tab3',
                title: 'deploy-job',
                cwdLabel: 'deploy-dir',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
        );
        final repo = FakeTerminalRepository.immediate(fakeSession);
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        await mountAppShell(
          tester,
          roomController: controller,
          terminalRepository: repo,
          workspaceController: workspace,
          frames: 15,
        );

        // Switch from Inbox to Room tab.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settle(tester);

        // Open tab1 first.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation:tab1')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(
          find.descendant(
            of: find.byType(TerminalMetaRow),
            matching: find.text('tab1-dir'),
          ),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsNothing,
        );

        // Return to Room.
        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        expect(find.byType(TerminalPage), findsNothing);

        // Hold the selectTab RPC to simulate real network / muxer switch delay.
        fakeSession.holdTabActions = true;

        // 1) Tap tab2 (no cwdLabel) from Room: switching scrim covers stale
        // tab1 buffer on frame 1, and stale tab1 cwd is hidden from the header.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation:tab2')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        expect(find.byType(TerminalPage), findsOneWidget);
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );
        expect(find.text('Switching to worker-job…'), findsOneWidget);
        expect(
          find.descendant(
            of: find.byType(TerminalPage),
            matching: find.text('tab1-dir'),
          ),
          findsNothing,
        );

        // Complete selectTab with tab2's TermState: scrim stays until tab2's
        // redraw chunk arrives on stdout.
        fakeSession.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/workspace/tab2-dir',
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'tab1',
                title: 'api-server',
                cwdLabel: 'tab1-dir',
                status: AgentStatus(state: AgentState.working),
              ),
              TerminalTab(
                id: 'tab2',
                title: 'worker-job',
                status: AgentStatus(state: AgentState.working),
                active: true,
              ),
              TerminalTab(
                id: 'tab3',
                title: 'deploy-job',
                cwdLabel: 'deploy-dir',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
        );
        await tester.pump();
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );

        // Deliver tab2's redraw bytes on stdout: scrim lifts and tab2's cwd
        // appears in the header.
        fakeSession.emitStdout('\x1b[2Jworker-job output\r\n');
        await tester.pump();
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsNothing,
        );
        expect(find.text('tab2-dir'), findsOneWidget);

        // 2) Return to Room and tap tab3 (known cwdLabel): target folder
        // appears immediately in the header while switching; stale cwd is never
        // shown.
        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));

        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation:tab3')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: find.byType(TerminalMetaRow),
            matching: find.text('deploy-dir'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: find.byType(TerminalMetaRow),
            matching: find.text('tab2-dir'),
          ),
          findsNothing,
        );
        expect(
          find.descendant(
            of: find.byType(TerminalMetaRow),
            matching: find.text('tab1-dir'),
          ),
          findsNothing,
        );

        fakeSession.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/workspace/deploy-dir',
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'tab1',
                title: 'api-server',
                cwdLabel: 'tab1-dir',
                status: AgentStatus(state: AgentState.working),
              ),
              TerminalTab(
                id: 'tab2',
                title: 'worker-job',
                status: AgentStatus(state: AgentState.working),
              ),
              TerminalTab(
                id: 'tab3',
                title: 'deploy-job',
                cwdLabel: 'deploy-dir',
                status: AgentStatus(state: AgentState.working),
                active: true,
              ),
            ],
          ),
        );
        await tester.pump();
        fakeSession.emitStdout('ready\r\n');
        await tester.pump();
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsNothing,
        );
        expect(
          find.descendant(
            of: find.byType(TerminalMetaRow),
            matching: find.text('deploy-dir'),
          ),
          findsOneWidget,
        );

        // 3) Return to Room and tap tab3 again (already active): no scrim shown.
        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation:tab3')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsNothing,
        );
        expect(
          find.descendant(
            of: find.byType(TerminalMetaRow),
            matching: find.text('deploy-dir'),
          ),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'TerminalSwitchingOverlay renders Last snapshot preview card when provided and hides it when absent',
      (tester) async {
        final fixedNow = DateTime.utc(2026, 12, 5, 12);
        const snippet =
            'Bash: git push origin main\n❯ 1. Yes\n2. Allow during this session';

        await _pumpSwitchingOverlay(
          tester,
          tabTitle: 'fix-auth',
          blocker: TerminalSwitchBlocker.connecting,
          previewSnippet: snippet,
          previewTimestamp: '2026-12-05T11:58:00Z',
          previewAlertState: AgentState.blocked,
          clock: () => fixedNow,
        );

        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );
        final preview = find.byKey(
          const ValueKey('terminal-switching-preview'),
        );
        expect(preview, findsOneWidget);
        expect(
          find.descendant(of: preview, matching: find.text('Last snapshot')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: preview, matching: find.text('2m')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: preview, matching: find.text(snippet)),
          findsOneWidget,
        );

        // Done alert state uses the muted success dot color.
        await _pumpSwitchingOverlay(
          tester,
          tabTitle: 'fix-auth',
          blocker: TerminalSwitchBlocker.connecting,
          previewSnippet: snippet,
          previewAlertState: AgentState.done,
          clock: () => fixedNow,
        );
        final doneDot = tester.widget<AgentStatusDot>(
          find.descendant(
            of: find.byKey(const ValueKey('terminal-switching-preview')),
            matching: find.byType(AgentStatusDot),
          ),
        );
        expect(
          doneDot.color,
          AppPalette.catppuccin.success.withValues(alpha: 0.5),
        );

        // Working state omits the snapshot status dot.
        await _pumpSwitchingOverlay(
          tester,
          tabTitle: 'fix-auth',
          blocker: TerminalSwitchBlocker.connecting,
          previewSnippet: snippet,
          previewAlertState: AgentState.working,
          clock: () => fixedNow,
        );
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('terminal-switching-preview')),
            matching: find.byType(AgentStatusDot),
          ),
          findsNothing,
        );

        // Without previewSnippet, the preview card is omitted.
        await _pumpSwitchingOverlay(
          tester,
          tabTitle: 'fix-auth',
          blocker: TerminalSwitchBlocker.connecting,
        );
        expect(
          find.byKey(const ValueKey('terminal-switching-preview')),
          findsNothing,
        );
      },
    );

    testWidgets(
      'previewSnippet survives beginTabSwitch -> selectTab and clears when switch finishes',
      (tester) async {
        final fakeSession = _switchableSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api-server', active: true),
              TerminalTab(id: 'tab2', title: 'fix-auth'),
            ],
          ),
        );
        final repo = FakeTerminalRepository.immediate(fakeSession);
        final controller = TerminalSessionController(
          host: const RoomTarget(
            id: 'workstation',
            name: 'workstation',
            host: 'workstation.local',
            port: 22,
          ),
          repository: repo,
        );
        addTearDown(controller.dispose);
        await controller.connect();
        await tester.pump();

        const preview = 'Bash: git push\n❯ 1. Yes\n2. No';
        fakeSession.holdTabActions = true;
        controller.beginTabSwitch(
          'tab2',
          title: 'fix-auth',
          previewSnippet: preview,
          previewTimestamp: '2026-12-05T11:58:00Z',
          previewAlertState: AgentState.blocked,
        );
        expect(controller.switchingPreviewSnippet, preview);

        // selectTab for the same target preserves the preview while waiting.
        final selectFuture = controller.selectTab('tab2');
        expect(controller.switchingPreviewSnippet, preview);
        final overlayState = resolveTerminalOverlayState(controller);
        expect(overlayState, isA<TerminalOverlaySwitching>());
        expect(
          (overlayState as TerminalOverlaySwitching).previewSnippet,
          preview,
        );

        fakeSession.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/tab2',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api-server'),
              TerminalTab(id: 'tab2', title: 'fix-auth', active: true),
            ],
          ),
        );
        await selectFuture;
        fakeSession.emitStdout('redrawn\r\n');
        await tester.pump();

        expect(controller.isSwitchingTab, isFalse);
        expect(controller.switchingPreviewSnippet, isNull);
        expect(controller.switchingPreviewTimestamp, isNull);
        expect(controller.switchingPreviewAlertState, isNull);
      },
    );
  });

  group('newTab switching overlay lifecycle', () {
    test(
      'newTab sets isSwitchingTab and isCreatingTab, resolves created tab id and live cwd, and dismisses on first stdout',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 'tab1', title: 'api', active: true)],
          ),
        );
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);

        session.holdTabActions = true;
        final done = controller.newTab(cwd: '/repo/new-app', harness: 'claude');

        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isTrue);
        expect(controller.isAwaitingSwitchRedraw, isFalse);
        expect(controller.switchingTabTitle, 'claude');
        expect(
          TerminalSessionController.isPendingTabId(controller.switchingTabId!),
          isTrue,
        );

        // Stale output from the previous tab while newTab is in flight does not
        // dismiss the overlay.
        session.emitStdout('stale previous tab bytes\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isTrue);

        // Node confirms the new tab with real ID 'tab2' and live cwd.
        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/new-app-live',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api'),
              TerminalTab(id: 'tab2', title: 'claude', active: true),
            ],
          ),
        );
        expect(await done, isTrue);

        // switchingTabId resolved to 'tab2', awaiting redraw, and live cwd was
        // NOT blocked by switchingToDifferentTab.
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isTrue);
        expect(controller.isAwaitingSwitchRedraw, isTrue);
        expect(controller.switchingTabId, 'tab2');
        expect(controller.cwd, '/repo/new-app-live');

        // First stdout chunk after reply lifts the overlay cleanly.
        session.emitStdout('\x1b[2Jclaude ready\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);
        expect(controller.isAwaitingSwitchRedraw, isFalse);
        expect(controller.switchingTabId, isNull);
        expect(controller.switchingTabTitle, isNull);
      },
    );

    test(
      'plain-shell newTab leaves switchingTabTitle null and clears after switchRedrawGrace when quiet',
      () {
        fakeAsync((async) {
          final (session, controller) = _createSwitchController(
            state: const TermState(
              cwd: '/repo/tab1',
              muxer: 'zellij',
              tabs: [TerminalTab(id: 'tab1', title: 'api', active: true)],
            ),
            switchRedrawGrace: const Duration(milliseconds: 60),
            registerTearDown: false,
          );
          try {
            unawaited(controller.connect());
            async.flushMicrotasks();

            session.holdTabActions = true;
            bool? created;
            unawaited(controller.newTab().then((v) => created = v));
            expect(controller.isSwitchingTab, isTrue);
            expect(controller.isCreatingTab, isTrue);
            expect(controller.switchingTabTitle, isNull);

            session.releaseNextTabAction(
              overrideState: const TermState(
                cwd: '/home/dev',
                muxer: 'zellij',
                tabs: [
                  TerminalTab(id: 'tab1', title: 'api'),
                  TerminalTab(id: 'tab2', title: 'zsh', active: true),
                ],
              ),
            );
            async.flushMicrotasks();
            expect(created, isTrue);
            expect(controller.isSwitchingTab, isTrue);
            expect(controller.isCreatingTab, isTrue);
            expect(controller.isAwaitingSwitchRedraw, isTrue);
            expect(controller.switchingTabId, 'tab2');
            expect(controller.cwd, '/home/dev');

            async.elapse(const Duration(milliseconds: 59));
            expect(controller.isSwitchingTab, isTrue);
            expect(controller.isCreatingTab, isTrue);

            async.elapse(const Duration(milliseconds: 10));
            expect(controller.isSwitchingTab, isFalse);
            expect(controller.isCreatingTab, isFalse);
            expect(controller.isAwaitingSwitchRedraw, isFalse);
          } finally {
            controller.dispose();
          }
        });
      },
    );

    test(
      'refused newTab clears overlay immediately along with tab and cwd rollback',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 'tab1', title: 'api', active: true)],
          ),
        );

        session.holdTabActions = true;
        final done = controller.newTab(cwd: '/repo/other', harness: 'codex');
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isTrue);
        expect(controller.tabs, hasLength(2));
        expect(controller.cwd, '/repo/other');

        session.releaseNextTabAction(refuse: true);
        expect(await done, isFalse);
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);
        expect(controller.tabs.map((t) => t.id), ['tab1']);
        expect(controller.cwd, '/repo/tab1');
      },
    );

    test(
      'pipelined newTab followed by selectTab hands overlay cleanly to selectTab',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
              TerminalTab(id: 'tab2', title: 'worker'),
            ],
          ),
        );

        session.holdTabActions = true;
        final created = controller.newTab(harness: 'claude');
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isTrue);
        expect(controller.switchingTabTitle, 'claude');

        // User immediately selects an existing tab before newTab replies.
        final selected = controller.selectTab('tab2');
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isFalse);
        expect(controller.switchingTabId, 'tab2');
        expect(controller.switchingTabTitle, 'worker');

        // newTab reply lands first: must not clear or corrupt selectTab's state.
        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/new',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api'),
              TerminalTab(id: 'tab2', title: 'worker'),
              TerminalTab(id: 'tab3', title: 'claude', active: true),
            ],
          ),
        );
        expect(await created, isTrue);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isFalse);
        expect(controller.switchingTabId, 'tab2');
        expect(controller.isAwaitingSwitchRedraw, isFalse);

        // Stdout while selectTab is still in flight does not dismiss overlay.
        session.emitStdout('tab3 noise\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isTrue);

        // selectTab reply lands + stdout redraws -> overlay dismisses cleanly.
        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/tab2',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api'),
              TerminalTab(id: 'tab2', title: 'worker', active: true),
              TerminalTab(id: 'tab3', title: 'claude'),
            ],
          ),
        );
        expect(await selected, isTrue);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isFalse);
        expect(controller.isAwaitingSwitchRedraw, isTrue);
        expect(controller.switchingTabId, 'tab2');

        session.emitStdout('\x1b[2Jworker ready\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);
      },
    );

    test(
      'non-muxer fallback newTab engages overlay, applies live cwd, and lifts on stdout',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(cwd: '/repo/old'),
        );

        session.holdTabActions = true;
        final done = controller.newTab(harness: 'pi');
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isTrue);
        expect(controller.switchingTabTitle, 'pi');

        session.releaseNextTabAction(
          overrideState: const TermState(cwd: '/repo/pi-session'),
        );
        expect(await done, isTrue);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isAwaitingSwitchRedraw, isTrue);
        expect(controller.cwd, '/repo/pi-session');

        session.emitStdout('pi prompt\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);
      },
    );

    testWidgets(
      'TerminalSwitchingOverlay renders Opening copy when isCreating is true',
      (tester) async {
        await _pumpSwitchingOverlay(
          tester,
          tabTitle: 'claude',
          isCreating: true,
        );
        expect(find.text('Opening claude…'), findsOneWidget);

        await _pumpSwitchingOverlay(tester, isCreating: true);
        expect(find.text('Opening new tab…'), findsOneWidget);

        await _pumpSwitchingOverlay(
          tester,
          tabTitle: 'claude',
          blocker: TerminalSwitchBlocker.linkReconnecting,
          isCreating: true,
        );
        expect(find.text('Reconnecting…'), findsOneWidget);
        expect(
          find.text('Will open claude once the link returns.'),
          findsOneWidget,
        );

        await _pumpSwitchingOverlay(
          tester,
          blocker: TerminalSwitchBlocker.linkReconnecting,
          isCreating: true,
        );
        expect(
          find.text('Will open a new tab once the link returns.'),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'TerminalPage shows Opening overlay while newTab is in flight and dismisses it on redraw',
      (tester) async {
        final fakeSession = _switchableSession(
          state: const TermState(
            cwd: '/workspace/app',
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'tab1',
                title: 'shell',
                cwdLabel: 'app',
                active: true,
              ),
            ],
          ),
        );
        final harness = await pumpTerminalPage(
          tester,
          session: fakeSession,
          host: buildHost('workstation'),
          loadTheme: false,
          settleDuration: Duration.zero,
        );
        final controller = harness.controller;
        await settle(tester);

        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsNothing,
        );

        fakeSession.holdTabActions = true;
        final created = controller.newTab(
          cwd: '/workspace/api',
          harness: 'claude',
        );
        await tester.pump();

        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );
        expect(find.text('Opening claude…'), findsOneWidget);

        fakeSession.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/workspace/api',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'shell', cwdLabel: 'app'),
              TerminalTab(
                id: 'tab2',
                title: 'claude',
                cwdLabel: 'api',
                active: true,
              ),
            ],
          ),
        );
        expect(await created, isTrue);
        await tester.pump();

        // Still covered until first stdout redraw bytes arrive.
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );

        fakeSession.emitStdout('\x1b[2Jclaude started\r\n');
        await tester.pump();

        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsNothing,
        );
      },
    );

    test(
      'selectTab on pending tab id while newTab is in flight returns false without cancelling newTab overlay',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 'tab1', title: 'api', active: true)],
          ),
        );

        session.holdTabActions = true;
        final created = controller.newTab(harness: 'claude');
        final pendingId = controller.switchingTabId!;
        expect(TerminalSessionController.isPendingTabId(pendingId), isTrue);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isTrue);

        // Tapping the pending tab row must be a no-op that preserves the overlay.
        expect(await controller.selectTab(pendingId), isFalse);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isTrue);
        expect(controller.switchingTabId, pendingId);

        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/tab2',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api'),
              TerminalTab(id: 'tab2', title: 'claude', active: true),
            ],
          ),
        );
        expect(await created, isTrue);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isAwaitingSwitchRedraw, isTrue);
        expect(controller.switchingTabId, 'tab2');

        session.emitStdout('ready\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);
      },
    );

    test(
      'silent reconnect while newTab is in flight clears pending placeholder instead of sending it as initialTabId',
      () async {
        const initialState = TermState(
          cwd: '/repo/tab1',
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'tab1', title: 'api', active: true)],
        );
        final firstSession = _switchableSession(state: initialState);
        final secondSession = _switchableSession(state: initialState);
        final repo = FakeTerminalRepository.callback(
          (_, _, callIndex) => callIndex == 0 ? firstSession : secondSession,
        );

        final (_, controller) = await _connectSwitchController(
          state: initialState,
          repository: repo,
        );
        expect(controller.activeTab?.id, 'tab1');

        firstSession.holdTabActions = true;
        final created = controller.newTab(harness: 'claude');
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isTrue);
        expect(
          TerminalSessionController.isPendingTabId(controller.switchingTabId!),
          isTrue,
        );

        // Simulate backgrounding + session death + foreground silent reconnect.
        firstSession.alive = false;
        await controller.handleAppResumed();
        await pumpEventQueue();

        expect(controller.isConnected, isTrue);
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);
        // Must fall back to lastKnownActiveTabId ('tab1'), never a pending id.
        expect(repo.connects.map((c) => c.initialTabId), [null, 'tab1']);

        // Settling the aborted newTab future after reconnect is a clean no-op.
        firstSession.releaseNextTabAction(refuse: true);
        expect(await created, isFalse);
      },
    );
  });

  group('Reset-on-switch muxer redraw boundary', () {
    test('muxerEmitsSwitchReset identifies rex, hc, and tuios only', () {
      expect(muxerEmitsSwitchReset('rex'), isTrue);
      expect(muxerEmitsSwitchReset('hc'), isTrue);
      expect(muxerEmitsSwitchReset('tuios'), isTrue);
      expect(muxerEmitsSwitchReset(' REX '), isTrue);
      expect(muxerEmitsSwitchReset('herdr'), isFalse);
      expect(muxerEmitsSwitchReset('zellij'), isFalse);
      expect(muxerEmitsSwitchReset(''), isFalse);
    });

    for (final muxer in const ['rex', 'hc', 'tuios']) {
      test(
        '$muxer: ignores stale pre-reset stdout past switchRedrawGrace and dismisses on reset + new tab output',
        () {
          fakeAsync((async) {
            final (session, controller) = _createSwitchController(
              state: TermState(
                cwd: '/repo/tab1',
                muxer: muxer,
                tabs: const [
                  TerminalTab(id: 'tab1', title: 'one', active: true),
                  TerminalTab(id: 'tab2', title: 'two'),
                ],
              ),
              switchRedrawGrace: const Duration(milliseconds: 400),
              switchResetGrace: const Duration(milliseconds: 2500),
              registerTearDown: false,
            );
            try {
              unawaited(controller.connect());
              async.flushMicrotasks();

              session.holdTabActions = true;
              bool? selected;
              unawaited(controller.selectTab('tab2').then((v) => selected = v));
              expect(controller.isSwitchingTab, isTrue);

              // Trailing output from old tab while selectTab is in flight.
              session.emitStdout('old tab in-flight stdout\r\n');
              async.flushMicrotasks();
              expect(controller.isSwitchingTab, isTrue);

              session.releaseNextTabAction(
                overrideState: TermState(
                  cwd: '/repo/tab2',
                  muxer: muxer,
                  tabs: const [
                    TerminalTab(id: 'tab1', title: 'one'),
                    TerminalTab(id: 'tab2', title: 'two', active: true),
                  ],
                ),
              );
              async.flushMicrotasks();
              expect(selected, isTrue);
              expect(controller.isSwitchingTab, isTrue);
              expect(controller.isAwaitingSwitchRedraw, isTrue);

              // Stale stdout from old tab arriving after selectTab reply MUST
              // NOT dismiss the overlay.
              session.emitStdout('stale trailing output from tab1\r\n');
              async.flushMicrotasks();
              expect(controller.isSwitchingTab, isTrue);

              // Waiting past switchRedrawGrace (400ms) keeps the overlay up
              // while replay is still in flight.
              async.elapse(const Duration(milliseconds: 1000));
              expect(controller.isSwitchingTab, isTrue);

              // protoSwitchReset + new tab replay dismisses immediately.
              session.emitStdout(
                '\x1b[?1049l\x1b[0m${terminalSwitchResetMarker}tab2 prompt\$ ',
              );
              async.flushMicrotasks();
              expect(controller.isSwitchingTab, isFalse);
              expect(controller.isAwaitingSwitchRedraw, isFalse);
            } finally {
              controller.dispose();
            }
          });
        },
      );
    }

    test(
      'matches switch reset marker split across consecutive stdout chunks',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
            ],
          ),
        );

        expect(await controller.selectTab('tab2'), isTrue);
        expect(controller.isSwitchingTab, isTrue);

        const splitAt = terminalSwitchResetMarker.length - 5;
        final part1 = terminalSwitchResetMarker.substring(0, splitAt);
        final part2 = terminalSwitchResetMarker.substring(splitAt);

        session.emitStdout('old noise$part1');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isTrue);

        session.emitStdout('${part2}new tab content');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
      },
    );

    test(
      'bare CSI 2J 3J H clear from previous tab does not dismiss overlay on rex',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
            ],
          ),
        );

        expect(await controller.selectTab('tab2'), isTrue);
        expect(controller.isSwitchingTab, isTrue);

        // Standard shell `clear` / TUI full redraw from the previous tab must
        // not false-positive as `protoSwitchReset`.
        session.emitStdout('\x1b[2J\x1b[3J\x1b[Hprevious tab redraw\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isTrue);

        // Full protoSwitchReset + new tab output dismisses immediately.
        session.emitStdout('${terminalSwitchResetMarker}tab2 content\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
      },
    );

    test('reset-only chunk waits for post-reset output before dismissing', () {
      fakeAsync((async) {
        final (session, controller) = _createSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'hc',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
            ],
          ),
          switchRedrawGrace: const Duration(milliseconds: 200),
          switchResetGrace: const Duration(milliseconds: 2500),
          registerTearDown: false,
        );
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          bool? selected;
          unawaited(controller.selectTab('tab2').then((v) => selected = v));
          async.flushMicrotasks();
          expect(selected, isTrue);
          expect(controller.isSwitchingTab, isTrue);

          // Reset marker arrives alone (no screen content yet): keep overlay up
          // so we do not flash a blank screen.
          session.emitStdout('\x1b[0m$terminalSwitchResetMarker');
          async.flushMicrotasks();
          expect(controller.isSwitchingTab, isTrue);

          // Next chunk with new tab content dismisses immediately.
          async.elapse(const Duration(milliseconds: 50));
          expect(controller.isSwitchingTab, isTrue);
          session.emitStdout('hc tab2 content\r\n');
          async.flushMicrotasks();
          expect(controller.isSwitchingTab, isFalse);
        } finally {
          controller.dispose();
        }
      });
    });

    test(
      'reset-only chunk on genuinely blank tab clears after switchRedrawGrace',
      () {
        fakeAsync((async) {
          final (session, controller) = _createSwitchController(
            state: const TermState(
              cwd: '/repo/tab1',
              muxer: 'tuios',
              tabs: [
                TerminalTab(id: 'tab1', title: 'one', active: true),
                TerminalTab(id: 'tab2', title: 'blank'),
              ],
            ),
            switchRedrawGrace: const Duration(milliseconds: 200),
            switchResetGrace: const Duration(milliseconds: 2500),
            registerTearDown: false,
          );
          try {
            unawaited(controller.connect());
            async.flushMicrotasks();

            unawaited(controller.selectTab('tab2'));
            async.flushMicrotasks();
            expect(controller.isSwitchingTab, isTrue);

            // Wait 600ms before reset arrives (past switchRedrawGrace, within
            // switchResetGrace).
            async.elapse(const Duration(milliseconds: 600));
            expect(controller.isSwitchingTab, isTrue);

            // Reset-only chunk shortens the remaining timer to switchRedrawGrace.
            session.emitStdout(terminalSwitchResetMarker);
            async.flushMicrotasks();
            expect(controller.isSwitchingTab, isTrue);

            async.elapse(const Duration(milliseconds: 199));
            expect(controller.isSwitchingTab, isTrue);

            async.elapse(const Duration(milliseconds: 2));
            expect(controller.isSwitchingTab, isFalse);
          } finally {
            controller.dispose();
          }
        });
      },
    );

    test(
      'early arrival race: reset + replay during in-flight selectTab dismisses immediately on reply',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
            ],
          ),
        );

        session.holdTabActions = true;
        final done = controller.selectTab('tab2');
        expect(controller.isSwitchingTab, isTrue);

        // Reset + replay lands on stdout BEFORE the tunn.ctrl JSON reply arrives.
        session.emitStdout('${terminalSwitchResetMarker}tab2 replay\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isTrue);

        // Once selectTab reply lands, overlay clears immediately without waiting
        // for a second reset.
        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/tab2',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one'),
              TerminalTab(id: 'tab2', title: 'two', active: true),
            ],
          ),
        );
        expect(await done, isTrue);
        expect(controller.isSwitchingTab, isFalse);
      },
    );

    test(
      'rapid double switch on rex ignores earlier tab reset arriving while second switch is in flight',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
              TerminalTab(id: 'tab3', title: 'three'),
            ],
          ),
        );

        session.holdTabActions = true;
        final first = controller.selectTab('tab2');
        final second = controller.selectTab('tab3');
        expect(controller.switchingTabId, 'tab3');

        // First switch reply lands while second is still in flight.
        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/tab2',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one'),
              TerminalTab(id: 'tab2', title: 'two', active: true),
              TerminalTab(id: 'tab3', title: 'three'),
            ],
          ),
        );
        expect(await first, isTrue);

        // tab2's reset + replay arrives while tab3 is in flight: must NOT spoof
        // tab3's redraw boundary.
        session.emitStdout('${terminalSwitchResetMarker}tab2 replay\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.switchingTabId, 'tab3');

        // tab3 reply lands: overlay must STAY up waiting for tab3's own reset.
        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/tab3',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one'),
              TerminalTab(id: 'tab2', title: 'two'),
              TerminalTab(id: 'tab3', title: 'three', active: true),
            ],
          ),
        );
        expect(await second, isTrue);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isAwaitingSwitchRedraw, isTrue);

        // tab3's reset + replay dismisses the overlay.
        session.emitStdout('${terminalSwitchResetMarker}tab3 replay\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
      },
    );

    test(
      'newTab on rex ignores stale pre-reset bytes and dismisses on reset + new tab output',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'rex',
            tabs: [TerminalTab(id: 'tab1', title: 'api', active: true)],
          ),
        );

        session.holdTabActions = true;
        final created = controller.newTab(cwd: '/repo/new', harness: 'claude');
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isCreatingTab, isTrue);

        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/new',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api'),
              TerminalTab(id: 'tab2', title: 'claude', active: true),
            ],
          ),
        );
        expect(await created, isTrue);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.switchingTabId, 'tab2');

        // Stale output from tab1 must not dismiss the overlay.
        session.emitStdout('stale tab1 output\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isTrue);

        // Reset + new tab output dismisses immediately.
        session.emitStdout('${terminalSwitchResetMarker}claude ready\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);
      },
    );

    test(
      'switchResetGrace timeout fallback clears overlay if reset never arrives',
      () {
        fakeAsync((async) {
          final (session, controller) = _createSwitchController(
            state: const TermState(
              cwd: '/repo/tab1',
              muxer: 'rex',
              tabs: [
                TerminalTab(id: 'tab1', title: 'one', active: true),
                TerminalTab(id: 'tab2', title: 'two'),
              ],
            ),
            switchRedrawGrace: const Duration(milliseconds: 200),
            switchResetGrace: const Duration(milliseconds: 1200),
            registerTearDown: false,
          );
          try {
            unawaited(controller.connect());
            async.flushMicrotasks();

            unawaited(controller.selectTab('tab2'));
            async.flushMicrotasks();
            expect(controller.isSwitchingTab, isTrue);

            session.emitStdout('stale bytes without reset\r\n');
            async.flushMicrotasks();
            expect(controller.isSwitchingTab, isTrue);

            async.elapse(const Duration(milliseconds: 1199));
            expect(controller.isSwitchingTab, isTrue);

            async.elapse(const Duration(milliseconds: 2));
            expect(controller.isSwitchingTab, isFalse);
          } finally {
            controller.dispose();
          }
        });
      },
    );

    test(
      'second switch during post-reply redraw wait ignores prior tab reset on rex',
      () async {
        final (session, controller) = await _connectSwitchController(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
              TerminalTab(id: 'tab3', title: 'three'),
            ],
          ),
        );

        // First switch RPC returns immediately while tab2's protoSwitchReset +
        // replay is still in flight on stdout.
        expect(await controller.selectTab('tab2'), isTrue);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isAwaitingSwitchRedraw, isTrue);
        expect(controller.switchingTabId, 'tab2');

        // User switches to tab3 (via beginTabSwitch + selectTab) before tab2's
        // reset lands.
        session.holdTabActions = true;
        controller.beginTabSwitch('tab3', title: 'three');
        final third = controller.selectTab('tab3');
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.switchingTabId, 'tab3');

        // tab2's queued protoSwitchReset + replay arrives while selectTab(tab3)
        // is in flight: it must NOT satisfy tab3's redraw.
        session.emitStdout('${terminalSwitchResetMarker}tab2 replay\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isTrue);

        session.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/repo/tab3',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one'),
              TerminalTab(id: 'tab2', title: 'two'),
              TerminalTab(id: 'tab3', title: 'three', active: true),
            ],
          ),
        );
        expect(await third, isTrue);

        // Overlay must remain up until tab3's own reset + replay arrives.
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.switchingTabId, 'tab3');

        session.emitStdout('${terminalSwitchResetMarker}tab3 replay\r\n');
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
      },
    );
  });

  group('TerminalSwitchingOverlay linkReconnecting hard-timeout exit', () {
    testWidgets(
      'exits stuck linkReconnecting switching scrim into TerminalDisconnectedOverlay when hard fallback fresh connect fails',
      (tester) async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.peerRelay,
            rtt: Duration(milliseconds: 12),
            link: TunnelLink.up,
          ),
        );
        addTearDown(route.dispose);
        final firstSession = ControllableAuxSession(
          route: route,
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
              TerminalTab(id: 'tab2', title: 'deploy'),
            ],
          ),
        );
        var relayResets = 0;
        final repo = FakeTerminalRepository.callback((host, initialTabId, i) {
          if (i == 0) {
            return firstSession;
          }
          throw const AppFailure('Offline');
        });
        final workspace = TerminalWorkspaceController(
          repo,
          resetRelay: () async => relayResets += 1,
        );
        addTearDown(workspace.dispose);

        final harness = await pumpTerminalPage(
          tester,
          workspace: workspace,
          host: buildHost('stuck-switch-fail'),
        );
        final controller = harness.controller;

        // Link detaches, notice appears after 1.5s, and user starts jumping to tab2.
        route.value = const TunnelRoute(
          kind: TunnelRouteKind.peerRelay,
          rtt: Duration(milliseconds: 12),
          link: TunnelLink.down,
        );
        await tester.pump(const Duration(milliseconds: 1600));
        controller.beginTabSwitch('tab2', title: 'deploy');
        await tester.pump();

        expect(
          resolveTerminalOverlayState(controller),
          isA<TerminalOverlaySwitching>().having(
            (s) => s.blocker,
            'blocker',
            TerminalSwitchBlocker.linkReconnecting,
          ),
        );
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );
        expect(
          find.text('Will switch to deploy once the link returns.'),
          findsOneWidget,
        );

        // Advance past the remaining ~6.4s of the 8s foreground hard timeout.
        await tester.pump(const Duration(milliseconds: 6500));
        await tester.runAsync(pumpEventQueue);
        await tester.pump();

        expect(relayResets, 1);
        expect(repo.connectCalls, hasLength(2));
        expect(repo.connectCalls[1].initialTabId, 'tab2');
        expect(controller.status, TerminalConnectionStatus.failed);
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isReconnecting, isFalse);
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsNothing,
        );
        expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);
        expect(find.widgetWithText(FilledButton, 'Reconnect'), findsOneWidget);
      },
    );

    testWidgets(
      'exits stuck linkReconnecting switching scrim and lands on target tab when hard fallback fresh connect succeeds',
      (tester) async {
        final firstRoute = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.peerRelay,
            rtt: Duration(milliseconds: 12),
            link: TunnelLink.up,
          ),
        );
        final secondRoute = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.direct,
            rtt: Duration(milliseconds: 5),
            link: TunnelLink.up,
          ),
        );
        addTearDown(firstRoute.dispose);
        addTearDown(secondRoute.dispose);

        final firstSession = ControllableAuxSession(
          route: firstRoute,
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
              TerminalTab(id: 'tab2', title: 'deploy'),
            ],
          ),
        );
        final secondSession = ControllableAuxSession(
          route: secondRoute,
          initialTabAccepted: true,
          state: const TermState(
            cwd: '/repo/tab2',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api'),
              TerminalTab(id: 'tab2', title: 'deploy', active: true),
            ],
          ),
        );
        final repo = FakeTerminalRepository.callback((host, initialTabId, i) {
          return i == 0 ? firstSession : secondSession;
        });
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        final harness = await pumpTerminalPage(
          tester,
          workspace: workspace,
          host: buildHost('stuck-switch-ok'),
        );
        final controller = harness.controller;

        firstRoute.value = const TunnelRoute(
          kind: TunnelRouteKind.peerRelay,
          rtt: Duration(milliseconds: 12),
          link: TunnelLink.down,
        );
        await tester.pump(const Duration(milliseconds: 1600));
        controller.beginTabSwitch('tab2', title: 'deploy');
        await tester.pump();
        expect(
          resolveTerminalOverlayState(controller),
          isA<TerminalOverlaySwitching>().having(
            (s) => s.blocker,
            'blocker',
            TerminalSwitchBlocker.linkReconnecting,
          ),
        );

        // Fire 8s foreground hard timeout -> fresh connect with initialTabId: tab2.
        await tester.pump(const Duration(milliseconds: 6500));
        await tester.runAsync(pumpEventQueue);
        await tester.pump();

        expect(repo.connectCalls, hasLength(2));
        expect(repo.connectCalls[1].initialTabId, 'tab2');
        expect(controller.status, TerminalConnectionStatus.connected);
        expect(controller.linkReconnecting, isFalse);

        // Target tab redraw arrives -> switching scrim lifts cleanly.
        secondSession.emitStdout('tab2 ready\r\n');
        await tester.pump();
        expect(controller.isSwitchingTab, isFalse);
        expect(
          resolveTerminalOverlayState(controller),
          isA<TerminalOverlayLive>(),
        );
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsNothing,
        );
      },
    );
  });
}
