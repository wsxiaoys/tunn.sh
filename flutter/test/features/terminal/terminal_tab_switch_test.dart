import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_pane.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
import 'package:vt/vt.dart';

import '../../app/app_shell_test_support.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

const _overlayKey = ValueKey('terminal-switching-overlay');
const _previewKey = ValueKey('terminal-switching-preview');
Finder get _overlayFinder => find.byKey(_overlayKey);
Finder get _previewFinder => find.byKey(_previewKey);
Finder _metaText(String text) => find.descendant(
  of: find.byType(TerminalMetaRow),
  matching: find.text(text),
);

TerminalTab _tab(
  String id,
  String title, {
  String ws = '',
  String cwdLabel = '',
  bool active = false,
  AgentStatus? status,
}) => TerminalTab(
  id: id,
  title: title,
  workspace: ws,
  cwdLabel: cwdLabel,
  active: active,
  status: status,
);

TermState _state(
  String muxer,
  List<TerminalTab> tabs, {
  String? activeId,
  String? cwd,
}) {
  final effectiveActive = activeId ?? (tabs.isEmpty ? null : tabs.first.id);
  return TermState(
    cwd: cwd ?? (effectiveActive == null ? '/repo' : '/repo/$effectiveActive'),
    muxer: muxer,
    tabs: [
      for (final t in tabs)
        t.copyWith(active: effectiveActive != null && t.id == effectiveActive),
    ],
  );
}

List<TerminalTab> _pair([String t1 = 'one', String t2 = 'two']) => [
  _tab('tab1', t1),
  _tab('tab2', t2),
];

List<TerminalTab> _triple() => [
  _tab('tab1', 'one'),
  _tab('tab2', 'two'),
  _tab('tab3', 'three'),
];

void _setBranch(ControllableAuxSession session, String dir, String branch) {
  session.gitStatuses[dir] = NodeGitStatus(
    isRepo: true,
    gitAvailable: true,
    repo: dir,
    branch: GitBranch(name: branch),
  );
}

ControllableAuxSession _switchableSession({required TermState state}) =>
    ControllableAuxSession(
      state: state,
      cwdForSelectedTab: (id) => '/repo/$id',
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
  if (registerTearDown) addTearDown(controller.dispose);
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

void _runSwitchFake(
  void Function(FakeAsync, ControllableAuxSession, TerminalSessionController)
  body, {
  required TermState state,
  Duration? switchRedrawGrace,
  Duration? switchResetGrace,
}) {
  fakeAsync((async) {
    final (session, controller) = _createSwitchController(
      state: state,
      switchRedrawGrace: switchRedrawGrace,
      switchResetGrace: switchResetGrace,
      registerTearDown: false,
    );
    try {
      unawaited(controller.connect());
      async.flushMicrotasks();
      body(async, session, controller);
    } finally {
      controller.dispose();
    }
  });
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
}) => pumpTerminalApp(
  tester,
  TerminalSwitchingOverlay(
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
);

class _SyncTrackerHarness {
  _SyncTrackerHarness({
    bool initialSyncActive = false,
    bool initialVtGround = true,
  }) : syncActive = initialSyncActive,
       vtGround = initialVtGround {
    tracker = TerminalTabSwitchTracker(
      switchRedrawGrace: const Duration(milliseconds: 400),
      onNotifyStatus: () => notifyCount++,
      onTabSwitchReady: (tabId, reason, _) {
        readyTabId = tabId;
        readyReason = reason;
      },
      isSynchronizedOutputActive: () => syncActive,
      isVtGround: () => vtGround,
    );
    addTearDown(tracker.dispose);
  }

  late final TerminalTabSwitchTracker tracker;
  bool syncActive;
  bool vtGround;
  int notifyCount = 0;
  String? readyTabId;
  String? readyReason;
}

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
        final tabs = [_tab('tab1', 'api'), _tab('tab3', 'deploy')];
        final (session, c) = await _connectSwitchController(
          state: _state('herdr', tabs),
        );
        expect(c.activeTab?.id, 'tab1');
        expect(c.isSwitchingTab, isFalse);

        session.holdTabActions = true;
        final done = c.selectTab('tab3');
        expect(c.isSwitchingTab, isTrue);
        expect(c.switchingTabId, 'tab3');
        expect(c.switchingTabTitle, 'deploy');

        // Stale tab1 output while in flight does not lift scrim.
        session.emitStdout('stale output from tab1\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);

        session.releaseNextTabAction(
          overrideState: _state('herdr', tabs, activeId: 'tab3'),
        );
        expect(await done, isTrue);
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('\x1b[2Jtab3 screen ready\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
        expect(c.switchingTabTitle, isNull);
      },
    );

    test('clears switching state after switchRedrawGrace for a quiet tab', () {
      _runSwitchFake(
        (async, _, c) {
          bool? selected;
          unawaited(c.selectTab('tab3').then((v) => selected = v));
          async.flushMicrotasks();
          expect(selected, isTrue);
          expect(c.isSwitchingTab, isTrue);

          async.elapse(const Duration(milliseconds: 59));
          expect(c.isSwitchingTab, isTrue);
          async.elapse(const Duration(milliseconds: 31));
          expect(c.isSwitchingTab, isFalse);
        },
        state: _state('zellij', [_tab('tab1', 'api'), _tab('tab3', 'quiet')]),
        switchRedrawGrace: const Duration(milliseconds: 60),
      );
    });

    test(
      'clears switching state immediately when selectTab is refused',
      () async {
        final (session, c) = await _connectSwitchController(
          state: _state('herdr', [_tab('tab1', 'api'), _tab('tab3', 'deploy')]),
        );
        session.refuseTabActions = true;
        expect(await c.selectTab('tab3'), isFalse);
        expect(c.isSwitchingTab, isFalse);
      },
    );

    test(
      'rapid double switch keeps scrim until the final switch finishes',
      () async {
        final tabs = _triple();
        final (session, c) = await _connectSwitchController(
          state: _state('herdr', tabs),
        );

        session.holdTabActions = true;
        final first = c.selectTab('tab2');
        final second = c.selectTab('tab3');
        expect(c.switchingTabId, 'tab3');
        expect(c.switchingTabTitle, 'three');

        session.releaseNextTabAction(
          overrideState: _state('herdr', tabs, activeId: 'tab2'),
        );
        expect(await first, isTrue);
        session.emitStdout('tab2 frame\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);
        expect(c.switchingTabId, 'tab3');

        session.releaseNextTabAction(
          overrideState: _state('herdr', tabs, activeId: 'tab3'),
        );
        expect(await second, isTrue);
        expect(c.isSwitchingTab, isTrue);
        session.emitStdout('tab3 frame\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
      },
    );

    test(
      'beginTabSwitch while connecting preserves target dir across wrong-tab initial poll and resolves branch after connect',
      () async {
        final tabs = [
          _tab('tab1', 'api', ws: '/repo/tab1'),
          _tab('tab3', 'deploy', ws: '/repo/tab3'),
        ];
        final (session, c) = _createSwitchController(
          state: _state('herdr', tabs),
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
        _setBranch(session, '/repo/tab3', 'release');

        c.beginTabSwitch('tab3', title: 'deploy');
        expect(c.isSwitchingTab, isTrue);
        expect(c.cwd, '/repo/tab3');
        expect(c.cwdPlaceholder, isNull);
        expect(c.gitBranch, isNull);

        await c.connect();
        await pumpEventQueue();
        expect(c.cwd, '/repo/tab3');
        expect(c.activeTab?.id, 'tab1');

        session.holdTabActions = true;
        final done = c.selectTab('tab3');
        await pumpEventQueue();
        expect(session.gitStatusCalls, ['/repo/tab3']);
        expect(c.gitBranch, 'release');

        session.releaseNextTabAction(
          overrideState: _state('herdr', tabs, activeId: 'tab3'),
        );
        expect(await done, isTrue);
        expect(c.cwd, '/repo/tab3');
        expect(c.gitBranch, 'release');
        expect(session.gitStatusCalls, hasLength(1));
      },
    );

    test(
      'beginTabSwitch when initial poll already has target tab active keeps cwd on cancelTabSwitch',
      () async {
        final (session, c) = _createSwitchController(
          state: _state('herdr', [
            _tab('tab1', 'api'),
            _tab('tab3', 'deploy', ws: '/repo/tab3'),
          ], activeId: 'tab3'),
          snapshotAgents: const [
            RoomAgent(
              tab: 'tab3',
              title: 'deploy',
              workspace: '/repo/tab3',
              status: AgentStatus(state: AgentState.working),
            ),
          ],
        );
        _setBranch(session, '/repo/tab3', 'main');

        c.beginTabSwitch('tab3', title: 'deploy');
        await c.connect();
        await pumpEventQueue();
        expect(c.activeTab?.id, 'tab3');
        expect(c.cwd, '/repo/tab3');
        expect(c.gitBranch, 'main');

        c.cancelTabSwitch();
        expect(c.isSwitchingTab, isFalse);
        expect(c.cwd, '/repo/tab3');
        expect(c.gitBranch, 'main');
      },
    );

    test(
      'cancelTabSwitch restores previous cwd and branch when switch never completed',
      () async {
        final (session, c) = _createSwitchController(
          state: _state('herdr', [
            _tab('tab1', 'api', ws: '/repo/tab1'),
            _tab('tab3', 'deploy', cwdLabel: 'deploy-dir'),
          ]),
        );
        _setBranch(session, '/repo/tab1', 'main');

        await c.connect();
        await pumpEventQueue();
        expect(c.cwd, '/repo/tab1');
        expect(c.gitBranch, 'main');

        c.beginTabSwitch('tab3', title: 'deploy');
        expect(c.cwd, isNull);
        expect(c.cwdPlaceholder, 'deploy-dir');
        expect(c.gitBranch, isNull);

        c.cancelTabSwitch();
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
        expect(c.cwd, '/repo/tab1');
        expect(c.cwdPlaceholder, isNull);
        expect(c.gitBranch, 'main');
      },
    );

    test(
      'connection failure clears pre-connect beginTabSwitch cwd and placeholder',
      () async {
        final c = TerminalSessionController(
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
        addTearDown(c.dispose);

        c.beginTabSwitch('tab3', title: 'deploy');
        expect(c.cwdPlaceholder, 'deploy-dir');
        expect(c.isSwitchingTab, isTrue);

        await c.connect();
        expect(c.status, TerminalConnectionStatus.failed);
        expect(c.isSwitchingTab, isFalse);
        expect(c.cwd, isNull);
        expect(c.cwdPlaceholder, isNull);
        expect(c.gitBranch, isNull);
      },
    );
  });

  group('AppShell -> TerminalPage tab-switch UX', () {
    testWidgets(
      'returning from tab1 to Room and tapping another tab hides stale screen/cwd for unknown cwdLabel, shows known cwdLabel immediately, and skips scrim for already-active tab',
      (tester) async {
        setTestViewport(tester, const Size(800, 1400));
        const working = AgentStatus(state: AgentState.working);
        final tabs = [
          _tab('tab1', 'api-server', cwdLabel: 'tab1-dir', status: working),
          _tab('tab2', 'worker-job', status: working),
          _tab('tab3', 'deploy-job', cwdLabel: 'deploy-dir', status: working),
        ];
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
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
                      status: working,
                    ),
                    RoomAgent(
                      tab: 'tab2',
                      title: 'worker-job',
                      status: working,
                    ),
                    RoomAgent(
                      tab: 'tab3',
                      title: 'deploy-job',
                      cwdLabel: 'deploy-dir',
                      status: working,
                    ),
                  ],
                ),
              ],
            ),
          ),
        );
        final fakeSession = _switchableSession(
          state: _state(
            'herdr',
            tabs,
            activeId: 'tab1',
            cwd: '/workspace/tab1-dir',
          ),
        );
        final repo = FakeTerminalRepository.immediate(fakeSession);
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        Future<void> popTerminal() async {
          Navigator.of(tester.element(find.byType(TerminalPage))).pop();
          await tester.pump();
          await tester.pump(const Duration(milliseconds: 500));
        }

        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: repo,
          workspaceController: workspace,
          frames: 15,
        );
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settle(tester);

        // Open tab1 first.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation:tab1')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(_metaText('tab1-dir'), findsOneWidget);
        expect(_overlayFinder, findsNothing);

        await popTerminal();
        expect(find.byType(TerminalPage), findsNothing);
        fakeSession.holdTabActions = true;

        // 1) Tap tab2 (no cwdLabel): scrim covers frame 1, stale cwd hidden.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation:tab2')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(_overlayFinder, findsOneWidget);
        expect(find.text('Switching to worker-job…'), findsOneWidget);
        expect(
          find.descendant(
            of: find.byType(TerminalPage),
            matching: find.text('tab1-dir'),
          ),
          findsNothing,
        );

        fakeSession.releaseNextTabAction(
          overrideState: _state(
            'herdr',
            tabs,
            activeId: 'tab2',
            cwd: '/workspace/tab2-dir',
          ),
        );
        await tester.pump();
        expect(_overlayFinder, findsOneWidget);

        fakeSession.emitStdout('\x1b[2Jworker-job output\r\n');
        await tester.pump();
        expect(_overlayFinder, findsNothing);
        expect(find.text('tab2-dir'), findsOneWidget);

        // 2) Tap tab3 (known cwdLabel): target folder shown immediately while switching.
        await popTerminal();
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation:tab3')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));
        expect(_overlayFinder, findsOneWidget);
        expect(_metaText('deploy-dir'), findsOneWidget);
        expect(_metaText('tab2-dir'), findsNothing);
        expect(_metaText('tab1-dir'), findsNothing);

        fakeSession.releaseNextTabAction(
          overrideState: _state(
            'herdr',
            tabs,
            activeId: 'tab3',
            cwd: '/workspace/deploy-dir',
          ),
        );
        await tester.pump();
        fakeSession.emitStdout('ready\r\n');
        await tester.pump();
        expect(_overlayFinder, findsNothing);
        expect(_metaText('deploy-dir'), findsOneWidget);

        // 3) Tap tab3 again (already active): no scrim shown.
        await popTerminal();
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation:tab3')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));
        expect(_overlayFinder, findsNothing);
        expect(_metaText('deploy-dir'), findsOneWidget);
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
        expect(_overlayFinder, findsOneWidget);
        expect(_previewFinder, findsOneWidget);
        expect(
          find.descendant(
            of: _previewFinder,
            matching: find.text('Last snapshot'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(of: _previewFinder, matching: find.text('2m')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: _previewFinder, matching: find.text(snippet)),
          findsOneWidget,
        );

        // Done alert state uses muted success dot color.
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
            of: _previewFinder,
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
            of: _previewFinder,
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
        expect(_previewFinder, findsNothing);
      },
    );

    test(
      'previewSnippet survives beginTabSwitch -> selectTab and clears when switch finishes',
      () async {
        final tabs = [_tab('tab1', 'api-server'), _tab('tab2', 'fix-auth')];
        final (session, c) = await _connectSwitchController(
          state: _state('herdr', tabs),
        );

        const preview = 'Bash: git push\n❯ 1. Yes\n2. No';
        session.holdTabActions = true;
        c.beginTabSwitch(
          'tab2',
          title: 'fix-auth',
          previewSnippet: preview,
          previewTimestamp: '2026-12-05T11:58:00Z',
          previewAlertState: AgentState.blocked,
        );
        expect(c.switchingPreviewSnippet, preview);

        final selectFuture = c.selectTab('tab2');
        expect(c.switchingPreviewSnippet, preview);
        final overlayState = resolveTerminalOverlayState(c);
        expect(overlayState, isA<TerminalOverlaySwitching>());
        expect(
          (overlayState as TerminalOverlaySwitching).previewSnippet,
          preview,
        );

        session.releaseNextTabAction(
          overrideState: _state('herdr', tabs, activeId: 'tab2'),
        );
        await selectFuture;
        session.emitStdout('redrawn\r\n');
        await pumpEventQueue();

        expect(c.isSwitchingTab, isFalse);
        expect(c.switchingPreviewSnippet, isNull);
        expect(c.switchingPreviewTimestamp, isNull);
        expect(c.switchingPreviewAlertState, isNull);
      },
    );
  });

  group('newTab switching overlay lifecycle', () {
    test(
      'newTab sets isSwitchingTab and isCreatingTab, resolves created tab id and live cwd, and dismisses on first stdout',
      () async {
        final (session, c) = await _connectSwitchController(
          state: _state('herdr', [_tab('tab1', 'api')]),
        );
        expect(c.isSwitchingTab, isFalse);
        expect(c.isCreatingTab, isFalse);

        session.holdTabActions = true;
        final done = c.newTab(cwd: '/repo/new-app', harness: 'claude');
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isTrue);
        expect(c.isAwaitingSwitchRedraw, isFalse);
        expect(c.switchingTabTitle, 'claude');
        expect(
          TerminalSessionController.isPendingTabId(c.switchingTabId!),
          isTrue,
        );

        session.emitStdout('stale previous tab bytes\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isTrue);

        session.releaseNextTabAction(
          overrideState: _state(
            'herdr',
            _pair('api', 'claude'),
            activeId: 'tab2',
            cwd: '/repo/new-app-live',
          ),
        );
        expect(await done, isTrue);
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isTrue);
        expect(c.isAwaitingSwitchRedraw, isTrue);
        expect(c.switchingTabId, 'tab2');
        expect(c.cwd, '/repo/new-app-live');

        session.emitStdout('\x1b[2Jclaude ready\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
        expect(c.isCreatingTab, isFalse);
        expect(c.isAwaitingSwitchRedraw, isFalse);
        expect(c.switchingTabId, isNull);
        expect(c.switchingTabTitle, isNull);
      },
    );

    test(
      'plain-shell newTab leaves switchingTabTitle null and clears after switchRedrawGrace when quiet',
      () {
        _runSwitchFake(
          (async, session, c) {
            session.holdTabActions = true;
            bool? created;
            unawaited(c.newTab().then((v) => created = v));
            expect(c.isSwitchingTab, isTrue);
            expect(c.isCreatingTab, isTrue);
            expect(c.switchingTabTitle, isNull);

            session.releaseNextTabAction(
              overrideState: _state(
                'zellij',
                _pair('api', 'zsh'),
                activeId: 'tab2',
                cwd: '/home/dev',
              ),
            );
            async.flushMicrotasks();
            expect(created, isTrue);
            expect(c.isSwitchingTab, isTrue);
            expect(c.isCreatingTab, isTrue);
            expect(c.isAwaitingSwitchRedraw, isTrue);
            expect(c.switchingTabId, 'tab2');
            expect(c.cwd, '/home/dev');

            async.elapse(const Duration(milliseconds: 59));
            expect(c.isSwitchingTab, isTrue);
            expect(c.isCreatingTab, isTrue);
            async.elapse(const Duration(milliseconds: 10));
            expect(c.isSwitchingTab, isFalse);
            expect(c.isCreatingTab, isFalse);
            expect(c.isAwaitingSwitchRedraw, isFalse);
          },
          state: _state('zellij', [_tab('tab1', 'api')]),
          switchRedrawGrace: const Duration(milliseconds: 60),
        );
      },
    );

    test(
      'refused newTab clears overlay immediately along with tab and cwd rollback',
      () async {
        final (session, c) = await _connectSwitchController(
          state: _state('herdr', [_tab('tab1', 'api')]),
        );
        session.holdTabActions = true;
        final done = c.newTab(cwd: '/repo/other', harness: 'codex');
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isTrue);
        expect(c.tabs, hasLength(2));
        expect(c.cwd, '/repo/other');

        session.releaseNextTabAction(refuse: true);
        expect(await done, isFalse);
        expect(c.isSwitchingTab, isFalse);
        expect(c.isCreatingTab, isFalse);
        expect(c.tabs.map((t) => t.id), ['tab1']);
        expect(c.cwd, '/repo/tab1');
      },
    );

    test(
      'pipelined newTab followed by selectTab hands overlay cleanly to selectTab',
      () async {
        final three = [
          _tab('tab1', 'api'),
          _tab('tab2', 'worker'),
          _tab('tab3', 'claude'),
        ];
        final (session, c) = await _connectSwitchController(
          state: _state('herdr', _pair('api', 'worker')),
        );

        session.holdTabActions = true;
        final created = c.newTab(harness: 'claude');
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isTrue);
        expect(c.switchingTabTitle, 'claude');

        final selected = c.selectTab('tab2');
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isFalse);
        expect(c.switchingTabId, 'tab2');
        expect(c.switchingTabTitle, 'worker');

        session.releaseNextTabAction(
          overrideState: _state(
            'herdr',
            three,
            activeId: 'tab3',
            cwd: '/repo/new',
          ),
        );
        expect(await created, isTrue);
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isFalse);
        expect(c.switchingTabId, 'tab2');
        expect(c.isAwaitingSwitchRedraw, isFalse);

        session.emitStdout('tab3 noise\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);

        session.releaseNextTabAction(
          overrideState: _state('herdr', three, activeId: 'tab2'),
        );
        expect(await selected, isTrue);
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isFalse);
        expect(c.isAwaitingSwitchRedraw, isTrue);
        expect(c.switchingTabId, 'tab2');

        session.emitStdout('\x1b[2Jworker ready\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
        expect(c.isCreatingTab, isFalse);
      },
    );

    test(
      'non-muxer fallback newTab engages overlay, applies live cwd, and lifts on stdout',
      () async {
        final (session, c) = await _connectSwitchController(
          state: const TermState(cwd: '/repo/old'),
        );
        session.holdTabActions = true;
        final done = c.newTab(harness: 'pi');
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isTrue);
        expect(c.switchingTabTitle, 'pi');

        session.releaseNextTabAction(
          overrideState: const TermState(cwd: '/repo/pi-session'),
        );
        expect(await done, isTrue);
        expect(c.isSwitchingTab, isTrue);
        expect(c.isAwaitingSwitchRedraw, isTrue);
        expect(c.cwd, '/repo/pi-session');

        session.emitStdout('pi prompt\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
        expect(c.isCreatingTab, isFalse);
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
        final session = _switchableSession(
          state: _state('herdr', [
            _tab('tab1', 'shell', cwdLabel: 'app'),
          ], cwd: '/workspace/app'),
        );
        final harness = await pumpTerminalPage(
          tester,
          session: session,
          host: buildHost('workstation'),
          loadTheme: false,
          settleDuration: Duration.zero,
        );
        await settle(tester);
        expect(_overlayFinder, findsNothing);

        session.holdTabActions = true;
        final created = harness.controller.newTab(
          cwd: '/workspace/api',
          harness: 'claude',
        );
        await tester.pump();
        expect(_overlayFinder, findsOneWidget);
        expect(find.text('Opening claude…'), findsOneWidget);

        session.releaseNextTabAction(
          overrideState: _state(
            'herdr',
            [
              _tab('tab1', 'shell', cwdLabel: 'app'),
              _tab('tab2', 'claude', cwdLabel: 'api'),
            ],
            activeId: 'tab2',
            cwd: '/workspace/api',
          ),
        );
        expect(await created, isTrue);
        await tester.pump();
        expect(_overlayFinder, findsOneWidget);

        session.emitStdout('\x1b[2Jclaude started\r\n');
        await tester.pump();
        expect(_overlayFinder, findsNothing);
      },
    );

    test(
      'selectTab on pending tab id while newTab is in flight returns false without cancelling newTab overlay',
      () async {
        final (session, c) = await _connectSwitchController(
          state: _state('herdr', [_tab('tab1', 'api')]),
        );
        session.holdTabActions = true;
        final created = c.newTab(harness: 'claude');
        final pendingId = c.switchingTabId!;
        expect(TerminalSessionController.isPendingTabId(pendingId), isTrue);
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isTrue);

        expect(await c.selectTab(pendingId), isFalse);
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isTrue);
        expect(c.switchingTabId, pendingId);

        session.releaseNextTabAction(
          overrideState: _state(
            'herdr',
            _pair('api', 'claude'),
            activeId: 'tab2',
          ),
        );
        expect(await created, isTrue);
        expect(c.isSwitchingTab, isTrue);
        expect(c.isAwaitingSwitchRedraw, isTrue);
        expect(c.switchingTabId, 'tab2');

        session.emitStdout('ready\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
        expect(c.isCreatingTab, isFalse);
      },
    );

    test(
      'silent reconnect while newTab is in flight clears pending placeholder instead of sending it as initialTabId',
      () async {
        final initialState = _state('herdr', [_tab('tab1', 'api')]);
        final first = _switchableSession(state: initialState);
        final second = _switchableSession(state: initialState);
        final repo = FakeTerminalRepository.callback(
          (_, _, i) => i == 0 ? first : second,
        );
        final (_, c) = await _connectSwitchController(
          state: initialState,
          repository: repo,
        );
        expect(c.activeTab?.id, 'tab1');

        first.holdTabActions = true;
        final created = c.newTab(harness: 'claude');
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isTrue);
        expect(
          TerminalSessionController.isPendingTabId(c.switchingTabId!),
          isTrue,
        );

        first.alive = false;
        await c.handleAppResumed();
        await pumpEventQueue();

        expect(c.isConnected, isTrue);
        expect(c.isSwitchingTab, isFalse);
        expect(c.isCreatingTab, isFalse);
        expect(repo.connects.map((x) => x.initialTabId), [null, 'tab1']);

        first.releaseNextTabAction(refuse: true);
        expect(await created, isFalse);
      },
    );
  });

  group('Reset-on-switch muxer redraw boundary', () {
    test('muxerEmitsSwitchReset identifies rex, hc, and tuios only', () {
      for (final m in const ['rex', 'hc', 'tuios', ' REX ']) {
        expect(muxerEmitsSwitchReset(m), isTrue);
      }
      for (final m in const ['herdr', 'zellij', '']) {
        expect(muxerEmitsSwitchReset(m), isFalse);
      }
    });

    for (final muxer in const ['rex', 'hc', 'tuios']) {
      test(
        '$muxer: ignores stale pre-reset stdout past switchRedrawGrace and dismisses on reset + new tab output',
        () {
          final tabs = _pair();
          _runSwitchFake(
            (async, session, c) {
              session.holdTabActions = true;
              bool? selected;
              unawaited(c.selectTab('tab2').then((v) => selected = v));
              expect(c.isSwitchingTab, isTrue);

              session.emitStdout('old tab in-flight stdout\r\n');
              async.flushMicrotasks();
              expect(c.isSwitchingTab, isTrue);

              session.releaseNextTabAction(
                overrideState: _state(muxer, tabs, activeId: 'tab2'),
              );
              async.flushMicrotasks();
              expect(selected, isTrue);
              expect(c.isSwitchingTab, isTrue);
              expect(c.isAwaitingSwitchRedraw, isTrue);

              session.emitStdout('stale trailing output from tab1\r\n');
              async.flushMicrotasks();
              expect(c.isSwitchingTab, isTrue);

              async.elapse(const Duration(milliseconds: 1000));
              expect(c.isSwitchingTab, isTrue);

              session.emitStdout(
                '\x1b[?1049l\x1b[0m${terminalSwitchResetMarker}tab2 prompt\$ ',
              );
              async.flushMicrotasks();
              expect(c.isSwitchingTab, isFalse);
              expect(c.isAwaitingSwitchRedraw, isFalse);
            },
            state: _state(muxer, tabs),
            switchRedrawGrace: const Duration(milliseconds: 400),
            switchResetGrace: const Duration(milliseconds: 2500),
          );
        },
      );
    }

    test(
      'matches switch reset marker split across consecutive stdout chunks',
      () async {
        final (session, c) = await _connectSwitchController(
          state: _state('rex', _pair()),
        );
        expect(await c.selectTab('tab2'), isTrue);
        expect(c.isSwitchingTab, isTrue);

        const splitAt = terminalSwitchResetMarker.length - 5;
        session.emitStdout(
          'old noise${terminalSwitchResetMarker.substring(0, splitAt)}',
        );
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout(
          '${terminalSwitchResetMarker.substring(splitAt)}new tab content',
        );
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
      },
    );

    test(
      'bare CSI 2J 3J H clear from previous tab does not dismiss overlay on rex',
      () async {
        final (session, c) = await _connectSwitchController(
          state: _state('rex', _pair()),
        );
        expect(await c.selectTab('tab2'), isTrue);
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('\x1b[2J\x1b[3J\x1b[Hprevious tab redraw\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('${terminalSwitchResetMarker}tab2 content\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
      },
    );

    test('reset-only chunk waits for post-reset output before dismissing', () {
      _runSwitchFake((async, session, c) {
        bool? selected;
        unawaited(c.selectTab('tab2').then((v) => selected = v));
        async.flushMicrotasks();
        expect(selected, isTrue);
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('\x1b[0m$terminalSwitchResetMarker');
        async.flushMicrotasks();
        expect(c.isSwitchingTab, isTrue);

        async.elapse(const Duration(milliseconds: 50));
        expect(c.isSwitchingTab, isTrue);
        session.emitStdout('hc tab2 content\r\n');
        async.flushMicrotasks();
        expect(c.isSwitchingTab, isFalse);
      }, state: _state('hc', _pair()));
    });

    test(
      'reset-only chunk on genuinely blank tab clears after switchRedrawGrace',
      () {
        _runSwitchFake((async, session, c) {
          unawaited(c.selectTab('tab2'));
          async.flushMicrotasks();
          expect(c.isSwitchingTab, isTrue);

          async.elapse(const Duration(milliseconds: 600));
          expect(c.isSwitchingTab, isTrue);

          session.emitStdout(terminalSwitchResetMarker);
          async.flushMicrotasks();
          expect(c.isSwitchingTab, isTrue);

          async.elapse(const Duration(milliseconds: 199));
          expect(c.isSwitchingTab, isTrue);
          async.elapse(const Duration(milliseconds: 2));
          expect(c.isSwitchingTab, isFalse);
        }, state: _state('tuios', _pair('one', 'blank')));
      },
    );

    test(
      'early arrival race: reset + replay during in-flight selectTab dismisses immediately on reply',
      () async {
        final tabs = _pair();
        final (session, c) = await _connectSwitchController(
          state: _state('rex', tabs),
        );
        session.holdTabActions = true;
        final done = c.selectTab('tab2');
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('${terminalSwitchResetMarker}tab2 replay\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);

        session.releaseNextTabAction(
          overrideState: _state('rex', tabs, activeId: 'tab2'),
        );
        expect(await done, isTrue);
        expect(c.isSwitchingTab, isFalse);
      },
    );

    test(
      'rapid double switch on rex ignores earlier tab reset arriving while second switch is in flight',
      () async {
        final tabs = _triple();
        final (session, c) = await _connectSwitchController(
          state: _state('rex', tabs),
        );

        session.holdTabActions = true;
        final first = c.selectTab('tab2');
        final second = c.selectTab('tab3');
        expect(c.switchingTabId, 'tab3');

        session.releaseNextTabAction(
          overrideState: _state('rex', tabs, activeId: 'tab2'),
        );
        expect(await first, isTrue);

        session.emitStdout('${terminalSwitchResetMarker}tab2 replay\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);
        expect(c.switchingTabId, 'tab3');

        session.releaseNextTabAction(
          overrideState: _state('rex', tabs, activeId: 'tab3'),
        );
        expect(await second, isTrue);
        expect(c.isSwitchingTab, isTrue);
        expect(c.isAwaitingSwitchRedraw, isTrue);

        session.emitStdout('${terminalSwitchResetMarker}tab3 replay\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
      },
    );

    test(
      'newTab on rex ignores stale pre-reset bytes and dismisses on reset + new tab output',
      () async {
        final (session, c) = await _connectSwitchController(
          state: _state('rex', [_tab('tab1', 'api')]),
        );
        session.holdTabActions = true;
        final created = c.newTab(cwd: '/repo/new', harness: 'claude');
        expect(c.isSwitchingTab, isTrue);
        expect(c.isCreatingTab, isTrue);

        session.releaseNextTabAction(
          overrideState: _state(
            'rex',
            _pair('api', 'claude'),
            activeId: 'tab2',
            cwd: '/repo/new',
          ),
        );
        expect(await created, isTrue);
        expect(c.isSwitchingTab, isTrue);
        expect(c.switchingTabId, 'tab2');

        session.emitStdout('stale tab1 output\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('${terminalSwitchResetMarker}claude ready\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
        expect(c.isCreatingTab, isFalse);
      },
    );

    test(
      'switchResetGrace timeout fallback clears overlay if reset never arrives',
      () {
        _runSwitchFake(
          (async, session, c) {
            unawaited(c.selectTab('tab2'));
            async.flushMicrotasks();
            expect(c.isSwitchingTab, isTrue);

            session.emitStdout('stale bytes without reset\r\n');
            async.flushMicrotasks();
            expect(c.isSwitchingTab, isTrue);

            async.elapse(const Duration(milliseconds: 1199));
            expect(c.isSwitchingTab, isTrue);
            async.elapse(const Duration(milliseconds: 2));
            expect(c.isSwitchingTab, isFalse);
          },
          state: _state('rex', _pair()),
          switchResetGrace: const Duration(milliseconds: 1200),
        );
      },
    );

    test(
      'second switch during post-reply redraw wait ignores prior tab reset on rex',
      () async {
        final tabs = _triple();
        final (session, c) = await _connectSwitchController(
          state: _state('rex', tabs),
        );

        expect(await c.selectTab('tab2'), isTrue);
        expect(c.isSwitchingTab, isTrue);
        expect(c.isAwaitingSwitchRedraw, isTrue);
        expect(c.switchingTabId, 'tab2');

        session.holdTabActions = true;
        c.beginTabSwitch('tab3', title: 'three');
        final third = c.selectTab('tab3');
        expect(c.isSwitchingTab, isTrue);
        expect(c.switchingTabId, 'tab3');

        session.emitStdout('${terminalSwitchResetMarker}tab2 replay\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);

        session.releaseNextTabAction(
          overrideState: _state('rex', tabs, activeId: 'tab3'),
        );
        expect(await third, isTrue);
        expect(c.isSwitchingTab, isTrue);
        expect(c.switchingTabId, 'tab3');

        session.emitStdout('${terminalSwitchResetMarker}tab3 replay\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
      },
    );
  });

  group('TerminalSwitchingOverlay linkReconnecting hard-timeout exit', () {
    Future<TerminalSessionController> enterLinkReconnectingSwitch(
      WidgetTester tester, {
      required FakeTerminalRepository repo,
      required ValueNotifier<TunnelRoute?> firstRoute,
      required String hostName,
      Future<void> Function()? resetRelay,
    }) async {
      final workspace = TerminalWorkspaceController(
        repo,
        resetRelay: resetRelay,
      );
      addTearDown(workspace.dispose);
      final harness = await pumpTerminalPage(
        tester,
        workspace: workspace,
        host: buildHost(hostName),
      );
      firstRoute.value = const TunnelRoute(
        kind: TunnelRouteKind.peerRelay,
        rtt: Duration(milliseconds: 12),
        link: TunnelLink.down,
      );
      await tester.pump(const Duration(milliseconds: 1600));
      harness.controller.beginTabSwitch('tab2', title: 'deploy');
      await tester.pump();
      expect(
        resolveTerminalOverlayState(harness.controller),
        isA<TerminalOverlaySwitching>().having(
          (s) => s.blocker,
          'blocker',
          TerminalSwitchBlocker.linkReconnecting,
        ),
      );
      return harness.controller;
    }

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
        final first = ControllableAuxSession(
          route: route,
          state: _state('herdr', _pair('api', 'deploy')),
        );
        var relayResets = 0;
        final repo = FakeTerminalRepository.callback(
          (_, _, i) => i == 0 ? first : throw const AppFailure('Offline'),
        );

        final c = await enterLinkReconnectingSwitch(
          tester,
          repo: repo,
          firstRoute: route,
          hostName: 'stuck-switch-fail',
          resetRelay: () async => relayResets += 1,
        );
        expect(_overlayFinder, findsOneWidget);
        expect(
          find.text('Will switch to deploy once the link returns.'),
          findsOneWidget,
        );

        await tester.pump(const Duration(milliseconds: 6500));
        await tester.runAsync(pumpEventQueue);
        await tester.pump();

        expect(relayResets, 1);
        expect(repo.connectCalls, hasLength(2));
        expect(repo.connectCalls[1].initialTabId, 'tab2');
        expect(c.status, TerminalConnectionStatus.failed);
        expect(c.isSwitchingTab, isFalse);
        expect(c.isReconnecting, isFalse);
        expect(_overlayFinder, findsNothing);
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

        final tabs = _pair('api', 'deploy');
        final first = ControllableAuxSession(
          route: firstRoute,
          state: _state('herdr', tabs),
        );
        final second = ControllableAuxSession(
          route: secondRoute,
          initialTabAccepted: true,
          state: _state('herdr', tabs, activeId: 'tab2'),
        );
        final repo = FakeTerminalRepository.callback(
          (_, _, i) => i == 0 ? first : second,
        );

        final c = await enterLinkReconnectingSwitch(
          tester,
          repo: repo,
          firstRoute: firstRoute,
          hostName: 'stuck-switch-ok',
        );

        await tester.pump(const Duration(milliseconds: 6500));
        await tester.runAsync(pumpEventQueue);
        await tester.pump();

        expect(repo.connectCalls, hasLength(2));
        expect(repo.connectCalls[1].initialTabId, 'tab2');
        expect(c.status, TerminalConnectionStatus.connected);
        expect(c.linkReconnecting, isFalse);

        second.emitStdout('tab2 ready\r\n');
        await tester.pump();
        expect(c.isSwitchingTab, isFalse);
        expect(resolveTerminalOverlayState(c), isA<TerminalOverlayLive>());
        expect(_overlayFinder, findsNothing);
      },
    );
  });

  group('TerminalTabSwitchTracker synchronized output awareness', () {
    test(
      'keeps scrim up while synchronized output is active and dismisses immediately when it ends',
      () {
        fakeAsync((async) {
          final h = _SyncTrackerHarness();
          h.tracker.startSelect('tab2', tabTitle: 'worker');
          h.tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);
          expect(h.tracker.isSwitchingTab, isTrue);

          h.syncActive = true;
          h.tracker.onTerminalOutput(
            '$terminalSwitchResetMarker\x1b[?2026hchunk1\r\n',
          );
          expect(h.tracker.isSwitchingTab, isTrue);
          expect(h.readyReason, isNull);

          async.elapse(const Duration(milliseconds: 600));
          expect(h.tracker.isSwitchingTab, isTrue);

          h.tracker.onTerminalOutput('chunk2\r\n');
          expect(h.tracker.isSwitchingTab, isTrue);

          h.syncActive = false;
          h.tracker.onSynchronizedOutputEnded();
          expect(h.tracker.isSwitchingTab, isFalse);
          expect(h.readyTabId, 'tab2');
          expect(h.readyReason, 'redraw');
          expect(h.notifyCount, 1);
        });
      },
    );

    test(
      'holds scrim when post-reset sync chunk arrives before armPostSelectRedraw',
      () {
        fakeAsync((async) {
          final h = _SyncTrackerHarness();
          h.tracker.startSelect('tab2', tabTitle: 'worker');
          h.syncActive = true;
          h.tracker.onTerminalOutput(
            '$terminalSwitchResetMarker\x1b[?2026hchunk1\r\n',
          );

          h.tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);
          expect(h.tracker.isSwitchingTab, isTrue);
          expect(h.readyReason, isNull);

          async.elapse(const Duration(milliseconds: 500));
          expect(h.tracker.isSwitchingTab, isTrue);

          h.syncActive = false;
          h.tracker.onSynchronizedOutputEnded();
          expect(h.tracker.isSwitchingTab, isFalse);
          expect(h.readyReason, 'redraw');
        });
      },
    );

    test(
      'switchSyncOutputGrace holds past switchRedrawGrace and falls back if synchronized output never ends (and subsequent chunks do not reset deadline)',
      () {
        fakeAsync((async) {
          final h = _SyncTrackerHarness();
          h.tracker.startSelect('tab2', tabTitle: 'worker');
          h.tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);

          h.syncActive = true;
          h.tracker.onTerminalOutput(
            '$terminalSwitchResetMarker\x1b[?2026hchunk1\r\n',
          );
          expect(h.tracker.isSwitchingTab, isTrue);

          async.elapse(const Duration(milliseconds: 600));
          expect(h.tracker.isSwitchingTab, isTrue);

          h.tracker.onTerminalOutput('chunk2\r\n');
          async.elapse(const Duration(milliseconds: 599));
          expect(h.tracker.isSwitchingTab, isTrue);

          async.elapse(const Duration(milliseconds: 1));
          expect(h.tracker.isSwitchingTab, isFalse);
          expect(h.readyReason, 'grace_timeout');
        });
      },
    );

    test(
      'switchSyncOutputGrace applies when expectSwitchReset is false and in armInitialRedraw',
      () {
        fakeAsync((async) {
          final h = _SyncTrackerHarness();

          // Case 1: expectSwitchReset == false (e.g. herdr/zellij).
          h.tracker.startSelect('tab2', tabTitle: 'worker');
          h.tracker.armPostSelectRedraw('tab2');
          h.syncActive = true;
          h.tracker.onTerminalOutput('\x1b[?2026hframe1\r\n');
          async.elapse(const Duration(milliseconds: 600));
          expect(h.tracker.isSwitchingTab, isTrue);
          h.tracker.onTerminalOutput('frame2\r\n');
          async.elapse(const Duration(milliseconds: 599));
          expect(h.tracker.isSwitchingTab, isTrue);
          async.elapse(const Duration(milliseconds: 1));
          expect(h.tracker.isSwitchingTab, isFalse);
          expect(h.readyReason, 'grace_timeout');

          // Case 2: armInitialRedraw while syncActive is already true.
          h.readyReason = null;
          h.tracker.begin('tab3', resolvedTitle: 'initial');
          h.tracker.armInitialRedraw('tab3');
          expect(h.tracker.isSwitchingTab, isTrue);
          async.elapse(const Duration(milliseconds: 600));
          expect(h.tracker.isSwitchingTab, isTrue);
          h.tracker.onTerminalOutput('initial-chunk\r\n');
          h.syncActive = false;
          h.tracker.onSynchronizedOutputEnded();
          expect(h.tracker.isSwitchingTab, isFalse);
          expect(h.readyReason, 'initial_tab_redraw');

          // Case 3: armInitialRedraw enters ?2026h on first chunk and never closes.
          h.readyReason = null;
          h.tracker.begin('tab4', resolvedTitle: 'initial-unclosed');
          h.tracker.armInitialRedraw('tab4');
          async.elapse(const Duration(milliseconds: 100));
          h.syncActive = true;
          h.tracker.onTerminalOutput('\x1b[?2026hunclosed\r\n');
          async.elapse(const Duration(milliseconds: 1199));
          expect(h.tracker.isSwitchingTab, isTrue);
          async.elapse(const Duration(milliseconds: 1));
          expect(h.tracker.isSwitchingTab, isFalse);
          expect(h.readyReason, 'grace_timeout');
        });
      },
    );

    test(
      'onSynchronizedOutputEnded ignores stale callback when sync output is active again, and immediate dismiss works without sync output',
      () {
        fakeAsync((_) {
          final h = _SyncTrackerHarness(initialSyncActive: true);
          h.tracker.startSelect('tab2', tabTitle: 'worker');
          h.tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);
          h.tracker.onTerminalOutput(
            '$terminalSwitchResetMarker\x1b[?2026hchunk1\r\n',
          );

          h.tracker.onSynchronizedOutputEnded();
          expect(h.tracker.isSwitchingTab, isTrue);
          expect(h.readyReason, isNull);

          // Without synchronized output, existing immediate-dismiss behavior is unchanged.
          final plain = _SyncTrackerHarness();
          plain.tracker.startSelect('tab2', tabTitle: 'worker');
          plain.tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);
          plain.tracker.onTerminalOutput(
            '${terminalSwitchResetMarker}hello\r\n',
          );
          expect(plain.tracker.isSwitchingTab, isFalse);
          expect(plain.readyReason, 'redraw');
        });
      },
    );

    test(
      'holds scrim when parser is not in VT ground state after switch reset',
      () {
        fakeAsync((async) {
          final h = _SyncTrackerHarness();
          h.tracker.startSelect('tab2', tabTitle: 'worker');
          h.tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);

          h.vtGround = false;
          h.tracker.onTerminalOutput('$terminalSwitchResetMarker\x1b[?2026');
          expect(h.tracker.isSwitchingTab, isTrue);
          expect(h.readyReason, isNull);

          h.vtGround = true;
          h.syncActive = true;
          h.tracker.onTerminalOutput('hchunk1\r\n');
          expect(h.tracker.isSwitchingTab, isTrue);
          async.elapse(const Duration(milliseconds: 600));
          expect(h.tracker.isSwitchingTab, isTrue);

          h.syncActive = false;
          h.tracker.onTerminalOutput('chunk2\x1b[?2026l');
          expect(h.tracker.isSwitchingTab, isFalse);
          expect(h.readyReason, 'redraw');
        });
      },
    );

    test(
      'onTerminalOutput and switch mutations after dispose do not arm timers or fire callbacks',
      () {
        fakeAsync((async) {
          var notifyCount = 0;
          var clearedCount = 0;
          final readyCalls = <String>[];
          final tracker = TerminalTabSwitchTracker(
            switchRedrawGrace: const Duration(milliseconds: 400),
            onNotifyStatus: () => notifyCount++,
            onTabSwitchReady: (tabId, reason, _) =>
                readyCalls.add('$tabId:$reason'),
            onCleared: () => clearedCount++,
          );

          tracker.startSelect('tab2', tabTitle: 'worker');
          tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);
          expect(tracker.isSwitchingTab, isTrue);
          expect(tracker.isAwaitingSwitchRedraw, isTrue);
          expect(async.pendingTimers, hasLength(1));

          tracker.dispose();
          expect(tracker.isSwitchingTab, isFalse);
          expect(tracker.switchingTabId, isNull);
          expect(tracker.isAwaitingSwitchRedraw, isFalse);
          expect(async.pendingTimers, isEmpty);
          expect(notifyCount, 0);
          expect(clearedCount, 0);
          expect(readyCalls, isEmpty);

          // Trailing reset marker and post-reset bytes after dispose must not
          // re-arm a grace timer or fire status/readiness callbacks.
          tracker.onTerminalOutput(terminalSwitchResetMarker);
          expect(async.pendingTimers, isEmpty);
          tracker.onTerminalOutput('post-reset-output\r\n');
          expect(async.pendingTimers, isEmpty);

          // Post-dispose mutations are no-ops.
          expect(tracker.begin('tab3'), isFalse);
          tracker.startSelect('tab3', tabTitle: 'other');
          tracker.startNewTab('pending-1', tabTitle: 'new');
          expect(tracker.isSwitchingTab, isFalse);
          expect(tracker.switchingTabId, isNull);
          expect(async.pendingTimers, isEmpty);

          async.elapse(const Duration(seconds: 5));
          expect(notifyCount, 0);
          expect(clearedCount, 0);
          expect(readyCalls, isEmpty);
        });
      },
    );
  });

  group('TerminalSessionController synchronized output tab-switch scrim', () {
    test(
      'keeps scrim up across ?2026h..chunk1..chunk2 and clears immediately on ?2026l',
      () async {
        final (session, c) = await _connectSwitchController(
          state: _state('rex', _pair()),
        );
        expect(await c.selectTab('tab2'), isTrue);
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('$terminalSwitchResetMarker\x1b[?2026hchunk1\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('chunk2\r\n');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('chunk3\r\n\x1b[?2026l');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
      },
    );

    test(
      'switchSyncOutputGrace holds scrim past switchRedrawGrace and dismisses if ?2026l never arrives',
      () {
        _runSwitchFake(
          (async, session, c) {
            unawaited(c.selectTab('tab2'));
            async.flushMicrotasks();
            expect(c.isSwitchingTab, isTrue);

            session.emitStdout(
              '$terminalSwitchResetMarker\x1b[?2026hunclosed\r\n',
            );
            async.flushMicrotasks();
            expect(c.isSwitchingTab, isTrue);

            async.elapse(const Duration(milliseconds: 500));
            expect(c.isSwitchingTab, isTrue);
            async.elapse(const Duration(milliseconds: 699));
            expect(c.isSwitchingTab, isTrue);
            async.elapse(const Duration(milliseconds: 1));
            expect(c.isSwitchingTab, isFalse);
          },
          state: _state('hc', _pair()),
          switchRedrawGrace: const Duration(milliseconds: 400),
        );
      },
    );

    test(
      'coalesced ?2026l?2026h chunk does not dismiss scrim mid-chunk; waits for live frame ?2026l',
      () async {
        final (session, c) = await _connectSwitchController(
          state: _state('rex', _pair()),
        );
        expect(await c.selectTab('tab2'), isTrue);
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout(
          '$terminalSwitchResetMarker\x1b[?2026hreplay_part1\r\n',
        );
        await pumpEventQueue();
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('replay_part2\x1b[?2026l\x1b[?2026hlive_part1\r\n');
        await pumpEventQueue();
        expect(
          c.terminal.isModeEnabled(TerminalMode.synchronizedOutput),
          isTrue,
        );
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('live_part2\r\n\x1b[?2026l');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
      },
    );

    test(
      'split ?2026h right after terminalSwitchResetMarker does not prematurely dismiss scrim',
      () async {
        final (session, c) = await _connectSwitchController(
          state: _state('rex', _pair()),
        );
        expect(await c.selectTab('tab2'), isTrue);
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('$terminalSwitchResetMarker\x1b[?2026');
        await pumpEventQueue();
        expect(c.terminal.isVtGround, isFalse);
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('htab2_part1\r\n');
        await pumpEventQueue();
        expect(
          c.terminal.isModeEnabled(TerminalMode.synchronizedOutput),
          isTrue,
        );
        expect(c.isSwitchingTab, isTrue);

        session.emitStdout('tab2_part2\r\n\x1b[?2026l');
        await pumpEventQueue();
        expect(c.isSwitchingTab, isFalse);
      },
    );
  });

  group('TerminalPane + VtTerminalView tab-switch sync overlay widget', () {
    testWidgets(
      'overlay stays visible while VtTerminalView holds sync output across multi-chunk and coalesced ?2026l?2026h frames and lifts only after refresh',
      (tester) async {
        final session = _switchableSession(state: _state('rex', _pair()));
        final harness = await pumpTerminalPage(
          tester,
          session: session,
          host: buildHost('box'),
          loadTheme: false,
          settleDuration: const Duration(milliseconds: 100),
        );
        final c = harness.controller;

        session.emitStdout('TAB1_CONTENT\r\n');
        await tester.pump();
        expect(find.byType(TerminalPane), findsOneWidget);
        final viewState = tester.state<VtTerminalViewState>(
          find.byType(VtTerminalView),
        );
        expect(viewState.isHoldingSyncOutput, isFalse);
        expect(_overlayFinder, findsNothing);

        final selected = c.selectTab('tab2');
        await tester.pump();
        expect(await selected, isTrue);
        await tester.pump();
        expect(_overlayFinder, findsOneWidget);

        // Bare CSI 2J 3J H must not dismiss overlay.
        session.emitStdout('\x1b[2J\x1b[3J\x1b[HTAB1_CLEAR_REDRAW\r\n');
        await tester.pump();
        expect(_overlayFinder, findsOneWidget);

        // protoSwitchReset + ?2026h + replay part 1 holds sync output.
        session.emitStdout(
          '$terminalSwitchResetMarker\x1b[?2026hTAB2_REPLAY_1\r\n',
        );
        await tester.pump();
        expect(viewState.isHoldingSyncOutput, isTrue);
        expect(_overlayFinder, findsOneWidget);

        // Past switchRedrawGrace (400ms), overlay remains while VtTerminalView holds.
        await tester.pump(const Duration(milliseconds: 500));
        expect(viewState.isHoldingSyncOutput, isTrue);
        expect(_overlayFinder, findsOneWidget);

        // Coalesced ?2026l?2026h keeps holding and overlay visible.
        session.emitStdout(
          'TAB2_REPLAY_2\x1b[?2026l\x1b[?2026hTAB2_LIVE_1\r\n',
        );
        await tester.pump();
        expect(viewState.isHoldingSyncOutput, isTrue);
        expect(_overlayFinder, findsOneWidget);

        // Live frame closes (?2026l): hold releases and overlay disappears.
        session.emitStdout('TAB2_LIVE_2\r\n\x1b[?2026l');
        await tester.pump();
        expect(viewState.isHoldingSyncOutput, isFalse);
        expect(_overlayFinder, findsNothing);

        final grid = terminalGridText(c.terminal);
        expect(grid, contains('TAB2_LIVE_2'));
        expect(grid, isNot(contains('TAB1_CONTENT')));
      },
    );
  });
}
