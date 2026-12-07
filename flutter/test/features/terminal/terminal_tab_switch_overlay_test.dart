import 'dart:async';
import 'dart:convert';

import 'package:conduit/app/app_shell.dart';
import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/core/domain/room_target.dart';
import 'package:conduit/core/ssh/tunn_dial.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

class _SwitchableAuxSession implements SshTerminalSession, SshSessionAux {
  _SwitchableAuxSession({required this.state});

  TermState state;
  bool holdTabActions = false;
  bool refuseTabActions = false;
  final List<Completer<TermState?>> pendingTabActions = [];
  final List<String> selectedTabs = [];
  final Map<String, ExecOutput> execResults = <String, ExecOutput>{};
  final List<String> commands = <String>[];

  final _stdout = StreamController<Uint8List>.broadcast();
  final _stderr = StreamController<Uint8List>.broadcast();
  final _done = Completer<void>();

  void emitStdout(String text) {
    if (!_stdout.isClosed) {
      _stdout.add(Uint8List.fromList(utf8.encode(text)));
    }
  }

  void releaseNextTabAction({TermState? overrideState, bool refuse = false}) {
    final completer = pendingTabActions.removeAt(0);
    if (refuse) {
      completer.complete(null);
      return;
    }
    if (overrideState != null) {
      state = overrideState;
    }
    completer.complete(state);
  }

  @override
  Stream<Uint8List> get stdout => _stdout.stream;

  @override
  Stream<Uint8List> get stderr => _stderr.stream;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => !_done.isCompleted;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> send(List<int> data) async {}

  @override
  void resize(int columns, int rows, [int pixelWidth = 0, int pixelHeight = 0]) {}

  @override
  Future<void> close() async {
    if (!_done.isCompleted) {
      _done.complete();
    }
    await _stdout.close();
    await _stderr.close();
  }

  @override
  Future<TermState?> fetchState() async => state;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) {
    if (action == TerminalTabAction.select && id != null) {
      selectedTabs.add(id);
    }
    if (holdTabActions) {
      final completer = Completer<TermState?>();
      pendingTabActions.add(completer);
      return completer.future;
    }
    if (refuseTabActions) {
      return Future<TermState?>.value();
    }
    if (action == TerminalTabAction.select && id != null) {
      state = TermState(
        cwd: '/repo/$id',
        muxer: state.muxer,
        tabs: [
          for (final tab in state.tabs) tab.copyWith(active: tab.id == id),
        ],
      );
    }
    return Future<TermState?>.value(state);
  }

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  void resetCtrlBackoff() {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async {
    commands.add(command);
    return execResults[command] ??
        const ExecOutput(exitCode: 1, stdout: '', stderr: '');
  }

  @override
  Future<SftpSession> openSftp() =>
      Future.error(UnsupportedError('no sftp in test'));
}

class _SingleSessionRepo implements SshTerminalRepository {
  _SingleSessionRepo(this.session);

  final SshTerminalSession session;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) async => session;
}

void main() {
  Future<void> settle(WidgetTester tester) async {
    for (var i = 0; i < 15; i++) {
      await tester.pump(const Duration(milliseconds: 20));
    }
  }

  group('TerminalSessionController tab-switch state', () {
    test('holds switching state until selectTab completes and stdout redraws', () async {
      final session = _SwitchableAuxSession(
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
        repository: _SingleSessionRepo(session),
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

    test('clears switching state after switchRedrawGrace for a quiet tab', () async {
      final session = _SwitchableAuxSession(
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
        repository: _SingleSessionRepo(session),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
        switchRedrawGrace: const Duration(milliseconds: 60),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(Duration.zero);

      expect(await controller.selectTab('tab3'), isTrue);
      expect(controller.isSwitchingTab, isTrue);

      await Future<void>.delayed(const Duration(milliseconds: 90));
      expect(controller.isSwitchingTab, isFalse);
    });

    test('clears switching state immediately when selectTab is refused', () async {
      final session = _SwitchableAuxSession(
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
        repository: _SingleSessionRepo(session),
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
      final session = _SwitchableAuxSession(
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
        repository: _SingleSessionRepo(session),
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
      final session = _SwitchableAuxSession(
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
        repository: _SingleSessionRepo(session),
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
      final session = _SwitchableAuxSession(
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
        repository: _SingleSessionRepo(session),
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
      final session = _SwitchableAuxSession(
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
        repository: _SingleSessionRepo(session),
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
      'returning from tab1 to Room and tapping tab3 hides stale tab1 screen and cwd until tab3 redraws',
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
                    status: AgentStatus(state: AgentState.working),
                  ),
                  RoomAgent(
                    tab: 'tab3',
                    title: 'deploy-job',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        final controller = RoomController(repository, client);
        final fakeSession = _SwitchableAuxSession(
          state: const TermState(
            cwd: '/workspace/tab1-dir',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api-server', active: true),
              TerminalTab(id: 'tab3', title: 'deploy-job'),
            ],
          ),
        );
        final repo = _SingleSessionRepo(fakeSession);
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
        expect(find.text('tab1-dir'), findsOneWidget);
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

        // Tap tab3 from Room.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation:tab3')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        expect(find.byType(TerminalPage), findsOneWidget);
        // Switching scrim covers stale tab1 buffer on frame 1, and stale tab1
        // cwd is hidden from the header.
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );
        expect(find.text('Switching to deploy-job…'), findsOneWidget);
        expect(find.text('tab1-dir'), findsNothing);

        // Complete selectTab with tab3's TermState: scrim stays until tab3's
        // redraw chunk arrives on stdout.
        fakeSession.releaseNextTabAction(
          overrideState: const TermState(
            cwd: '/workspace/tab3-dir',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api-server'),
              TerminalTab(id: 'tab3', title: 'deploy-job', active: true),
            ],
          ),
        );
        await tester.pump();
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );

        // Deliver tab3's redraw bytes on stdout: scrim lifts and tab3's cwd
        // appears in the header.
        fakeSession.emitStdout('\x1b[2Jdeploy-job output\r\n');
        await tester.pump();
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsNothing,
        );
        expect(find.text('tab3-dir'), findsOneWidget);

        // Return to Room and tap tab3 again (already active): no scrim shown.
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
        expect(find.text('tab3-dir'), findsOneWidget);
      },
    );

    testWidgets(
      'tapping a Room agent row with known cwdLabel shows target folder in header immediately while switching',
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
        final fakeSession = _SwitchableAuxSession(
          state: const TermState(
            cwd: '/workspace/tab1-dir',
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'tab1',
                title: 'api-server',
                cwdLabel: 'tab1-dir',
                active: true,
              ),
              TerminalTab(
                id: 'tab3',
                title: 'deploy-job',
                cwdLabel: 'deploy-dir',
              ),
            ],
          ),
        );
        final repo = _SingleSessionRepo(fakeSession);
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

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settle(tester);

        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation:tab1')),
        );
        await settle(tester);
        expect(
          find.descendant(
            of: find.byType(TerminalMetaRow),
            matching: find.text('tab1-dir'),
          ),
          findsOneWidget,
        );

        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));

        fakeSession.holdTabActions = true;
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation:tab3')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        // Target tab's cwdLabel appears immediately in the header while switching;
        // stale tab1-dir is never shown.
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
              ),
              TerminalTab(
                id: 'tab3',
                title: 'deploy-job',
                cwdLabel: 'deploy-dir',
                active: true,
              ),
            ],
          ),
        );
        await tester.pump();
        fakeSession.emitStdout('ready\r\n');
        await tester.pump();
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
        final fixedNow = DateTime.utc(2026, 12, 5, 12, 0, 0);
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
        final fakeSession = _SwitchableAuxSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'tab1', title: 'api-server', active: true),
              TerminalTab(id: 'tab2', title: 'fix-auth'),
            ],
          ),
        );
        final repo = _SingleSessionRepo(fakeSession);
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
}
