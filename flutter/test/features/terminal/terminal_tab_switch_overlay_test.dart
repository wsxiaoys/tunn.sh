import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';

import '../../support/test_doubles.dart';

ControllableAuxSession _switchableSession({required TermState state}) =>
    ControllableAuxSession(
      state: state,
      cwdForSelectedTab: (id) => '/repo/$id',
      defaultExecOutput: const ExecOutput(exitCode: 1, stdout: '', stderr: ''),
    );

void main() {
  Future<void> settle(WidgetTester tester) async {
    for (var i = 0; i < 15; i++) {
      await tester.pump(const Duration(milliseconds: 20));
    }
  }

  group('TerminalSessionController tab-switch state', () {
    test('holds switching state until selectTab completes and stdout redraws', () async {
      final session = _switchableSession(
        state: const TermState(
          cwd: '/repo/tab1',
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'tab1', title: 'api', active: true),
            TerminalTab(id: 'tab3', title: 'deploy'),
          ],
        ),
      );
      final controller = TerminalSessionController(
        host: buildHost('box'),
        repository: ImmediateTerminalRepository(session),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
        switchRedrawGrace: const Duration(milliseconds: 200),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(Duration.zero);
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
      await Future<void>.delayed(Duration.zero);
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
      await Future<void>.delayed(Duration.zero);
      expect(controller.isSwitchingTab, isFalse);
      expect(controller.switchingTabTitle, isNull);
    });

    test('clears switching state after switchRedrawGrace for a quiet tab', () {
      fakeAsync((async) {
        final session = _switchableSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'zellij',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
              TerminalTab(id: 'tab3', title: 'quiet'),
            ],
          ),
        );
        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: ImmediateTerminalRepository(session),
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
          switchRedrawGrace: const Duration(milliseconds: 60),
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

    test('clears switching state immediately when selectTab is refused', () async {
      final session = _switchableSession(
        state: const TermState(
          cwd: '/repo/tab1',
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'tab1', title: 'api', active: true),
            TerminalTab(id: 'tab3', title: 'deploy'),
          ],
        ),
      );
      final controller = TerminalSessionController(
        host: buildHost('box'),
        repository: ImmediateTerminalRepository(session),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(Duration.zero);

      session.refuseTabActions = true;
      expect(await controller.selectTab('tab3'), isFalse);
      expect(controller.isSwitchingTab, isFalse);
    });

    test('rapid double switch keeps scrim until the final switch finishes', () async {
      final session = _switchableSession(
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
      final controller = TerminalSessionController(
        host: buildHost('box'),
        repository: ImmediateTerminalRepository(session),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
        switchRedrawGrace: const Duration(milliseconds: 200),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(Duration.zero);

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
      await Future<void>.delayed(Duration.zero);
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
      await Future<void>.delayed(Duration.zero);
      expect(controller.isSwitchingTab, isFalse);
    });

    test('beginTabSwitch while connecting preserves target dir across wrong-tab initial poll and resolves branch after connect', () async {
      final session = _switchableSession(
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
            TerminalTab(
              id: 'tab3',
              title: 'deploy',
              workspace: '/repo/tab3',
            ),
          ],
        ),
      );
      session.execResults[gitCmd('/repo/tab3', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(exitCode: 0, stdout: 'release\n', stderr: '');

      final controller = TerminalSessionController(
        host: buildHost('box'),
        repository: ImmediateTerminalRepository(session),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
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
      addTearDown(controller.dispose);

      // Jump starts before connect: shows target tab3's path immediately.
      controller.beginTabSwitch('tab3', title: 'deploy');
      expect(controller.isSwitchingTab, isTrue);
      expect(controller.cwd, '/repo/tab3');
      expect(controller.cwdPlaceholder, isNull);
      expect(controller.gitBranch, isNull);

      // Connect completes and initial poll reports tab1 active: must NOT
      // overwrite target tab3's header directory with /repo/tab1.
      await controller.connect();
      await Future<void>.delayed(Duration.zero);
      expect(controller.cwd, '/repo/tab3');
      expect(controller.activeTab?.id, 'tab1');

      // Now selectTab('tab3') runs -> starts branch resolution in parallel
      // even though _cwd was already '/repo/tab3' from pre-connect switch.
      session.holdTabActions = true;
      final done = controller.selectTab('tab3');
      await Future<void>.delayed(Duration.zero);
      expect(
        session.commands,
        [gitCmd('/repo/tab3', 'rev-parse --abbrev-ref HEAD')],
      );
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
    });

    test('beginTabSwitch when initial poll already has target tab active keeps cwd on cancelTabSwitch', () async {
      final session = _switchableSession(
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
      );
      session.execResults[gitCmd('/repo/tab3', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(exitCode: 0, stdout: 'main\n', stderr: '');

      final controller = TerminalSessionController(
        host: buildHost('box'),
        repository: ImmediateTerminalRepository(session),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
        snapshotAgents: const [
          RoomAgent(
            tab: 'tab3',
            title: 'deploy',
            workspace: '/repo/tab3',
            status: AgentStatus(state: AgentState.working),
          ),
        ],
      );
      addTearDown(controller.dispose);

      controller.beginTabSwitch('tab3', title: 'deploy');
      await controller.connect();
      await Future<void>.delayed(Duration.zero);

      expect(controller.activeTab?.id, 'tab3');
      expect(controller.cwd, '/repo/tab3');
      expect(controller.gitBranch, 'main');

      // ShellNavigationCoordinator cancels the switch because tab3 is already active.
      controller.cancelTabSwitch();
      expect(controller.isSwitchingTab, isFalse);
      expect(controller.cwd, '/repo/tab3');
      expect(controller.gitBranch, 'main');
    });

    test('cancelTabSwitch restores previous cwd and branch when switch never completed', () async {
      final session = _switchableSession(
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
            TerminalTab(
              id: 'tab3',
              title: 'deploy',
              cwdLabel: 'deploy-dir',
            ),
          ],
        ),
      );
      session.execResults[gitCmd('/repo/tab1', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(exitCode: 0, stdout: 'main\n', stderr: '');

      final controller = TerminalSessionController(
        host: buildHost('box'),
        repository: ImmediateTerminalRepository(session),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(Duration.zero);
      expect(controller.cwd, '/repo/tab1');
      expect(controller.gitBranch, 'main');

      controller.beginTabSwitch('tab3', title: 'deploy');
      expect(controller.cwd, isNull);
      expect(controller.cwdPlaceholder, 'deploy-dir');
      expect(controller.gitBranch, isNull);

      controller.cancelTabSwitch();
      await Future<void>.delayed(Duration.zero);
      expect(controller.isSwitchingTab, isFalse);
      expect(controller.cwd, '/repo/tab1');
      expect(controller.cwdPlaceholder, isNull);
      expect(controller.gitBranch, 'main');
    });

    test('connection failure clears pre-connect beginTabSwitch cwd and placeholder', () async {
      final controller = TerminalSessionController(
        host: buildHost('box'),
        repository: NoNetworkTerminalRepository(),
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
    });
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
                online: true,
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
        final repo = ImmediateTerminalRepository(fakeSession);
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: AppShell(
              roomController: controller,
              terminalRepository: repo,
              workspaceController: workspace,
              themeController: ThemeController(InMemoryThemePreferences()),
              lockController: AppLockController(AlwaysAuthenticates()),
              sftpRepository: NoNetworkSftpRepository(),
              browserStorage: BrowserStorageRepository(MemoryKvStore()),
            ),
          ),
        );
        await settle(tester);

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
        expect(find.text('tab1-dir'), findsNothing);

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

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalSwitchingOverlay(
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                tabTitle: 'fix-auth',
                blocker: TerminalSwitchBlocker.connecting,
                previewSnippet: snippet,
                previewTimestamp: '2026-12-05T11:58:00Z',
                previewAlertState: AgentState.blocked,
                clock: () => fixedNow,
              ),
            ),
          ),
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

        // Without previewSnippet, the preview card is omitted.
        await tester.pumpWidget(
          const MaterialApp(
            home: Scaffold(
              body: TerminalSwitchingOverlay(
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                tabTitle: 'fix-auth',
                blocker: TerminalSwitchBlocker.connecting,
              ),
            ),
          ),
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
        final repo = ImmediateTerminalRepository(fakeSession);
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
        final session = _switchableSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
            ],
          ),
        );
        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: ImmediateTerminalRepository(session),
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
          switchRedrawGrace: const Duration(milliseconds: 200),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(Duration.zero);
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
        await Future<void>.delayed(Duration.zero);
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
        await Future<void>.delayed(Duration.zero);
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
          final session = _switchableSession(
            state: const TermState(
              cwd: '/repo/tab1',
              muxer: 'zellij',
              tabs: [
                TerminalTab(id: 'tab1', title: 'api', active: true),
              ],
            ),
          );
          final controller = TerminalSessionController(
            host: buildHost('box'),
            repository: ImmediateTerminalRepository(session),
            statePollInterval: const Duration(hours: 1),
            cpuWarmupDelay: const Duration(hours: 1),
            switchRedrawGrace: const Duration(milliseconds: 60),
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
        final session = _switchableSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
            ],
          ),
        );
        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: ImmediateTerminalRepository(session),
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(Duration.zero);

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
        final session = _switchableSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
              TerminalTab(id: 'tab2', title: 'worker'),
            ],
          ),
        );
        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: ImmediateTerminalRepository(session),
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
          switchRedrawGrace: const Duration(milliseconds: 200),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(Duration.zero);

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
        await Future<void>.delayed(Duration.zero);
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
        await Future<void>.delayed(Duration.zero);
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);
      },
    );

    test(
      'non-muxer fallback newTab engages overlay, applies live cwd, and lifts on stdout',
      () async {
        final session = _switchableSession(
          state: const TermState(cwd: '/repo/old'),
        );
        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: ImmediateTerminalRepository(session),
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
          switchRedrawGrace: const Duration(milliseconds: 200),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(Duration.zero);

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
        await Future<void>.delayed(Duration.zero);
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);
      },
    );

    testWidgets(
      'TerminalSwitchingOverlay renders Opening copy when isCreating is true',
      (tester) async {
        await tester.pumpWidget(
          const MaterialApp(
            home: Scaffold(
              body: TerminalSwitchingOverlay(
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                tabTitle: 'claude',
                isCreating: true,
              ),
            ),
          ),
        );
        expect(find.text('Opening claude…'), findsOneWidget);

        await tester.pumpWidget(
          const MaterialApp(
            home: Scaffold(
              body: TerminalSwitchingOverlay(
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                isCreating: true,
              ),
            ),
          ),
        );
        expect(find.text('Opening new tab…'), findsOneWidget);

        await tester.pumpWidget(
          const MaterialApp(
            home: Scaffold(
              body: TerminalSwitchingOverlay(
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                tabTitle: 'claude',
                blocker: TerminalSwitchBlocker.linkReconnecting,
                isCreating: true,
              ),
            ),
          ),
        );
        expect(find.text('Reconnecting…'), findsOneWidget);
        expect(
          find.text('Will open claude once the link returns.'),
          findsOneWidget,
        );

        await tester.pumpWidget(
          const MaterialApp(
            home: Scaffold(
              body: TerminalSwitchingOverlay(
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                blocker: TerminalSwitchBlocker.linkReconnecting,
                isCreating: true,
              ),
            ),
          ),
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
        final repo = ImmediateTerminalRepository(fakeSession);
        final workspace = TerminalWorkspaceController(repo);
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(() {
          workspace.dispose();
          themeController.dispose();
        });

        final controller = workspace.open(buildHost('workstation'));
        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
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
        final session = _switchableSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
            ],
          ),
        );
        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: ImmediateTerminalRepository(session),
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(Duration.zero);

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
        await Future<void>.delayed(Duration.zero);
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);
      },
    );

    test(
      'silent reconnect while newTab is in flight clears pending placeholder instead of sending it as initialTabId',
      () async {
        final firstSession = _switchableSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
            ],
          ),
        );
        final secondSession = _switchableSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api', active: true),
            ],
          ),
        );
        final requestedInitialTabs = <String?>[];
        var connects = 0;
        final repo = _RecordingConnectRepository((
          host, {
          required int columns,
          required int rows,
          String? initialTabId,
          bool keepSize = false,
        }) async {
          requestedInitialTabs.add(initialTabId);
          connects += 1;
          return connects == 1 ? firstSession : secondSession;
        });

        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: repo,
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(Duration.zero);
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
        await Future<void>.delayed(Duration.zero);

        expect(controller.isConnected, isTrue);
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isCreatingTab, isFalse);
        // Must fall back to lastKnownActiveTabId ('tab1'), never a pending id.
        expect(requestedInitialTabs, [null, 'tab1']);

        // Settling the aborted newTab future after reconnect is a clean no-op.
        firstSession.releaseNextTabAction(refuse: true);
        expect(await created, isFalse);
      },
    );
  });
}

class _RecordingConnectRepository implements SshTerminalRepository {
  _RecordingConnectRepository(this._connect);

  final Future<SshTerminalSession> Function(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize,
  })
  _connect;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  }) => _connect(
    host,
    columns: columns,
    rows: rows,
    initialTabId: initialTabId,
    keepSize: keepSize,
  );
}
