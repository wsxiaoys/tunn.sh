import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/roaming_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_ctrl_coordinator.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_recovery_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

class _RoamingAux extends ControllableAuxSession
    implements RoamingTerminalSession {
  _RoamingAux({super.state, super.route});
  int rehomeCalls = 0;
  @override
  Future<void> rehome() async => rehomeCalls += 1;
}

const _sampleAgents = <RoomAgent>[
  RoomAgent(
    tab: 'pane-1',
    title: 'claude · backend',
    workspace: 'api',
    workspaceLabel: 'API',
    status: AgentStatus(
      state: AgentState.blocked,
      kind: AgentBlockedKind.permission,
    ),
  ),
  // Duplicate tab id must be deduplicated cleanly.
  RoomAgent(
    tab: 'pane-1',
    title: 'duplicate',
    status: AgentStatus(state: AgentState.working),
  ),
  RoomAgent(
    tab: 'pane-2',
    title: 'codex · tests',
    workspace: 'api',
    workspaceLabel: 'API',
    status: AgentStatus(state: AgentState.working),
  ),
];

const _workingTab = TerminalTab(
  id: 't1',
  title: 'claude',
  active: true,
  status: AgentStatus(state: AgentState.working),
);
const _blockedTab = TerminalTab(
  id: 't1',
  title: 'claude',
  active: true,
  status: AgentStatus(
    state: AgentState.blocked,
    kind: AgentBlockedKind.permission,
  ),
);
const _liveSingleTab = TermState(
  cwd: '/repo/app',
  muxer: 'herdr',
  tabs: [TerminalTab(id: 'pane-1', title: 'claude', active: true)],
);

Future<void> _flush() => Future<void>.delayed(Duration.zero);

void _tick(FakeAsync async, int ms) {
  async.elapse(Duration(milliseconds: ms));
  async.flushMicrotasks();
}

ControllableAuxSession _ctrlAux({TermState? state}) => ControllableAuxSession(
  state: state,
  onFetchGitStatus: (cwd) => NodeGitStatus(
    isRepo: true,
    gitAvailable: true,
    repo: cwd,
    branch: const GitBranch(name: 'main'),
  ),
);

TermState _pollState(TerminalTab tab, {String cwd = ''}) => TermState(
  cwd: cwd,
  muxer: 'herdr',
  stats: const NodeStats(cpu: 12, mem: 40, disk: 50),
  tabs: [tab],
);

Future<TerminalPageHarness> _pumpCtrlPage(
  WidgetTester tester, {
  required SshTerminalRepository repository,
  List<RoomNode>? roomNodes,
  bool useRoomNodeHost = false,
  bool connectBeforePump = false,
  Duration? postPumpDuration,
}) async {
  addTearDown(installNoopWakelock());
  final workspace = TerminalWorkspaceController(repository);
  addTearDown(workspace.dispose);
  if (roomNodes != null) workspace.syncRoomNodes(roomNodes);
  final theme = ThemeController(InMemoryThemePreferences());
  await theme.load();
  addTearDown(theme.dispose);
  final harness = await pumpTerminalPage(
    tester,
    workspace: workspace,
    host: useRoomNodeHost
        ? buildHost(roomNodeHostId('workstation-a'), name: 'workstation-a')
        : buildHost('workstation-a'),
    themeController: theme,
    connectSynchronously: connectBeforePump,
    settleDuration: postPumpDuration ?? Duration.zero,
  );
  if (postPumpDuration == null) await tester.pump();
  return harness;
}

Future<void> _pumpKeyboardBar(
  WidgetTester tester,
  TerminalSessionController controller, {
  AppPalette palette = AppPalette.catppuccin,
  Brightness brightness = Brightness.dark,
  bool withTabSheet = false,
}) async {
  final focusNode = FocusNode();
  addTearDown(focusNode.dispose);
  await pumpTerminalApp(
    tester,
    Builder(
      builder: (context) => Column(
        children: [
          const Spacer(),
          TerminalKeyboardBar(
            controller: controller,
            focusNode: focusNode,
            palette: palette,
            brightness: brightness,
            rows: defaultTerminalKeyboardRows,
            onOpenTabs: withTabSheet
                ? () => showTerminalTabSelector(
                    context: context,
                    session: controller,
                    palette: palette,
                    brightness: brightness,
                  )
                : () {},
          ),
        ],
      ),
    ),
  );
}

({Color text, Color border}) _badgeColors(WidgetTester tester, String label) {
  final textFinder = find.descendant(
    of: find.byType(TerminalTabBadge),
    matching: find.text(label),
  );
  final container = tester.widget<Container>(
    find.ancestor(of: textFinder, matching: find.byType(Container)).first,
  );
  return (
    text: tester.widget<Text>(textFinder).style!.color!,
    border: (container.decoration! as BoxDecoration).border!.top.color,
  );
}

Future<TerminalCtrlCoordinator> _coordinator(
  ControllableAuxSession aux, {
  bool start = true,
  Duration switchRedrawGrace = const Duration(milliseconds: 50),
  List<RoomAgent> snapshotAgents = const [],
  ValueChanged<String>? onCwdChanged,
  List<String>? events,
}) async {
  final c = TerminalCtrlCoordinator(
    pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
      Duration(minutes: 5),
      cpuWarmupDelay: Duration(minutes: 5),
    ),
    switchRedrawGrace: switchRedrawGrace,
    loadGitStatus: (cwd, {bool force = false}) async {
      final status = await aux.fetchGitStatus(cwd);
      return CachedGitStatus(
        isRepo: status?.isRepo ?? false,
        repo: status?.repo ?? cwd,
        branch: status?.branch,
        changes: status?.changes ?? const [],
        message: null,
        fetchedAt: DateTime.now(),
      );
    },
    isConnected: () => true,
    getAux: () => aux,
    onNotifyStatus: () {},
    onCwdChanged: onCwdChanged ?? (_) {},
    emitEvent: (kind, _) => events?.add(kind),
    snapshotAgents: snapshotAgents,
  );
  addTearDown(c.dispose);
  if (start) {
    c.prepareForConnected();
    c.startPolling();
    await pumpEventQueue();
  }
  return c;
}

TerminalSessionController _fakePollingController(
  FakeAsync async,
  ControllableAuxSession aux, {
  String host = 'laptop',
  bool focus = false,
}) {
  final c = TerminalSessionController(
    host: buildHost(host),
    repository: FakeTerminalRepository.immediate(aux),
    clock: async.getClock(DateTime.utc(2026)).now,
  );
  addTearDown(c.dispose);
  if (focus) c.notifyFocus();
  unawaited(c.connect());
  async.flushMicrotasks();
  return c;
}

void main() {
  group('ctrl fallback', () {
    group('[N] tab button snapshot fallback & degraded UX', () {
      testWidgets(
        'ctrl dead + snapshot agents renders [N], opens sheet with degraded notice, and surfaces failure on select/new/close',
        (tester) async {
          final aux = ControllableAuxSession();
          final controller = await connectTerminalController(
            session: aux,
            snapshotAgents: _sampleAgents,
            waitInitialPoll: false,
          );
          await tester.pump();

          expect(controller.isCtrlDegraded, isTrue);
          expect(controller.isUsingSnapshotTabs, isTrue);
          expect(controller.hasMuxer, isTrue);
          expect(controller.tabs.map((t) => t.id), ['pane-1', 'pane-2']);
          expect(controller.tabs.every((t) => !t.active), isTrue);
          expect(controller.activeTab, isNull);
          expect(
            terminalGridText(controller.terminal),
            isNot(contains('control channel unavailable')),
          );

          await _pumpKeyboardBar(tester, controller, withTabSheet: true);

          final tabButton = find.byKey(terminalTabCountButtonKey);
          expect(
            find.descendant(of: tabButton, matching: find.text('2')),
            findsOneWidget,
          );
          expect(find.byKey(terminalTabAlertDotKey), findsOneWidget);

          await tester.tap(tabButton);
          await pumpTransition(tester);
          expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
          expect(find.byKey(terminalTabRowKey('pane-1')), findsOneWidget);
          expect(find.byKey(terminalTabRowKey('pane-2')), findsOneWidget);

          // 1) Close while ctrl is down -> retries ctrl, stays in list, inline error.
          await tester.tap(find.byKey(terminalTabCloseKey('pane-2')));
          await pumpTransition(tester);
          expect(aux.tabCalls.last, (
            TerminalTabAction.close,
            'pane-2',
            null,
            null,
          ));
          expect(find.byKey(terminalTabActionErrorKey), findsOneWidget);
          expect(
            find.text('Could not close tab: control channel unavailable'),
            findsOneWidget,
          );
          expect(find.byKey(terminalTabRowKey('pane-2')), findsOneWidget);
          expect(
            terminalGridText(controller.terminal),
            isNot(contains('[close tab failed')),
          );

          // 2) Select while ctrl is down -> closes sheet, SnackBar error.
          await tester.tap(find.byKey(terminalTabRowKey('pane-1')));
          await pumpTransition(tester);
          expect(aux.tabCalls.last, (
            TerminalTabAction.select,
            'pane-1',
            null,
            null,
          ));
          expect(
            find.text('Could not switch tab: control channel unavailable'),
            findsOneWidget,
          );
          expect(
            terminalGridText(controller.terminal),
            isNot(contains('[tab switch failed')),
          );

          // 3) Reopen sheet and test New tab failure.
          ScaffoldMessenger.of(
            tester.element(find.byType(Scaffold)),
          ).clearSnackBars();
          await pumpTransition(tester);
          await tester.tap(tabButton);
          await pumpTransition(tester);
          await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
          await pumpTransition(tester);
          final shellChip = find.byKey(terminalNewTabHarnessKey(''));
          await tester.ensureVisible(shellChip);
          await tester.pump();
          await tester.tap(shellChip);
          await tester.pump();
          await tester.tap(find.byKey(terminalNewTabSubmitKey));
          await pumpTransition(tester);

          expect(aux.tabCalls.last, (TerminalTabAction.newTab, null, null, ''));
          expect(
            find.text('Could not create tab: control channel unavailable'),
            findsOneWidget,
          );
          final vt = terminalGridText(controller.terminal);
          expect(vt, isNot(contains('[new tab failed')));
          expect(vt, isNot(contains('control channel unavailable')));
        },
      );

      testWidgets(
        'plain shell (no live muxer and empty snapshot) still hides [N] button',
        (tester) async {
          final controller = await connectTerminalController(
            hostName: 'plain-shell',
            session: ControllableAuxSession(
              state: const TermState(cwd: '/home/dev'),
            ),
            waitInitialPoll: false,
          );
          await tester.pump();

          expect(controller.hasMuxer, isFalse);
          expect(controller.isUsingSnapshotTabs, isFalse);
          await _pumpKeyboardBar(tester, controller);
          expect(find.byKey(terminalTabCountButtonKey), findsNothing);
        },
      );

      test(
        'live TermState supersedes snapshot tabs and rolls back optimistic mutation when ctrl degrades later',
        () async {
          final aux = ControllableAuxSession();
          final controller = await connectTerminalController(
            hostName: 'workstation-b',
            session: aux,
            snapshotAgents: _sampleAgents,
          );

          expect(controller.isUsingSnapshotTabs, isTrue);
          expect(controller.isCtrlDegraded, isTrue);
          expect(controller.tabs, hasLength(2));

          aux.state = const TermState(
            cwd: '/repo/app',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'pane-1', title: 'live-1', active: true),
              TerminalTab(id: 'pane-2', title: 'live-2'),
              TerminalTab(id: 'pane-3', title: 'shell'),
            ],
          );
          controller.refreshState();
          await _flush();

          expect(controller.isUsingSnapshotTabs, isFalse);
          expect(controller.isCtrlDegraded, isFalse);
          expect(controller.muxer, 'herdr');
          expect(controller.tabs, hasLength(3));
          expect(controller.activeTab?.id, 'pane-1');

          aux.state = null;
          aux.refuseTabActions = true;
          expect(await controller.newTab(harness: 'claude'), isFalse);
          await _flush();

          expect(controller.tabs.map((t) => t.id), [
            'pane-1',
            'pane-2',
            'pane-3',
          ]);
          expect(controller.activeTab?.id, 'pane-1');
          expect(controller.isCtrlDegraded, isTrue);
          expect(controller.tabActionFailure, isNotNull);
          expect(
            terminalGridText(controller.terminal),
            isNot(contains('control channel unavailable')),
          );
        },
      );

      test(
        'TerminalWorkspaceController.syncRoomNodes updates open sessions',
        () async {
          final workspace = TerminalWorkspaceController(
            FakeTerminalRepository.immediate(ControllableAuxSession()),
          );
          addTearDown(workspace.dispose);

          workspace.syncRoomNodes(const [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: _sampleAgents,
            ),
          ]);
          final session = workspace.open(
            buildHost(roomNodeHostId('workstation-a'), name: 'workstation-a'),
          );
          await session.connect();
          await _flush();

          expect(session.hasMuxer, isTrue);
          expect(session.tabs, hasLength(2));

          workspace.syncRoomNodes([
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [_sampleAgents.first],
            ),
          ]);
          expect(session.tabs.map((t) => t.id), ['pane-1']);
        },
      );

      testWidgets(
        'ctrl degrade on live TUI stays quiet on main pane, tints [N] badge with warning color, and recovers cleanly',
        (tester) async {
          const liveState = TermState(
            cwd: '/repo/app',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'pane-1', title: 'claude', active: true),
              TerminalTab(
                id: 'pane-2',
                title: 'shell',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  msg: 'Approve edit?',
                ),
              ),
            ],
          );
          final aux = ControllableAuxSession(state: liveState);
          final (
            controller: session,
            themeController: theme,
            workspace: _,
          ) = await _pumpCtrlPage(
            tester,
            repository: FakeTerminalRepository.immediate(aux),
          );

          aux.emitStdout('\x1b[?1049h\x1b[2J\x1b[1;1HClaude Code TUI Screen');
          await tester.pump();
          await tester.pump();

          final brightness = Theme.of(
            tester.element(find.byType(TerminalPage)),
          ).brightness;
          final healthy = theme.palette.foregroundFor(brightness);
          final warning = theme.palette.warningFor(brightness);

          final bufferBefore = terminalGridText(session.terminal).trim();
          expect(bufferBefore, 'Claude Code TUI Screen');
          expect(
            resolveTerminalOverlayState(session),
            isA<TerminalOverlayLive>(),
          );
          expect(_badgeColors(tester, '2'), (text: healthy, border: healthy));

          aux.state = null;
          session.refreshState();
          await tester.pump();
          await tester.pump();

          expect(session.isCtrlDegraded, isTrue);
          expect(session.hasBackgroundBlockedTab, isTrue);
          expect(find.byKey(terminalTabAlertDotKey), findsOneWidget);
          expect(
            resolveTerminalOverlayState(session),
            isA<TerminalOverlayLive>(),
          );
          expect(find.text('Control channel unavailable'), findsNothing);
          expect(terminalGridText(session.terminal).trim(), bufferBefore);
          expect(_badgeColors(tester, '2'), (text: warning, border: warning));

          aux.state = liveState;
          session.refreshState();
          await tester.pump();
          await tester.pump();

          expect(session.isCtrlDegraded, isFalse);
          expect(
            resolveTerminalOverlayState(session),
            isA<TerminalOverlayLive>(),
          );
          expect(_badgeColors(tester, '2'), (text: healthy, border: healthy));
          expect(terminalGridText(session.terminal).trim(), bufferBefore);
        },
      );

      testWidgets(
        'when linkDown is true, header shows Resuming and [N] badge stays normal (no double-yellow) even if ctrl is degraded',
        (tester) async {
          final route = ValueNotifier<TunnelRoute?>(
            const TunnelRoute(
              kind: TunnelRouteKind.relay,
              rtt: Duration(milliseconds: 120),
              link: TunnelLink.down,
            ),
          );
          addTearDown(route.dispose);
          final (
            controller: session,
            themeController: theme,
            workspace: _,
          ) = await _pumpCtrlPage(
            tester,
            repository: FakeTerminalRepository.immediate(
              ControllableAuxSession(route: route),
            ),
            roomNodes: const [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: _sampleAgents,
              ),
            ],
            useRoomNodeHost: true,
            postPumpDuration: const Duration(milliseconds: 1600),
          );

          expect(session.linkReconnecting, isTrue);
          expect(session.isCtrlDegraded, isTrue);
          expect(
            resolveTerminalOverlayState(session),
            isA<TerminalOverlayLive>(),
          );
          expect(
            find.descendant(
              of: find.byType(TunnelRouteChip),
              matching: find.text('Resuming'),
            ),
            findsOneWidget,
          );

          final brightness = Theme.of(
            tester.element(find.byType(TerminalPage)),
          ).brightness;
          final healthy = theme.palette.foregroundFor(brightness);
          expect(_badgeColors(tester, '2'), (text: healthy, border: healthy));
        },
      );

      testWidgets(
        'swiping TerminalTabSwipeDetector when ctrl is down shows SnackBar toast without writing to terminal buffer',
        (tester) async {
          final aux = ControllableAuxSession(
            state: const TermState(
              cwd: '/repo/app',
              muxer: 'herdr',
              tabs: [
                TerminalTab(id: 'pane-1', title: 'claude', active: true),
                TerminalTab(id: 'pane-2', title: 'shell'),
              ],
            ),
          );
          final (
            controller: session,
            themeController: _,
            workspace: _,
          ) = await _pumpCtrlPage(
            tester,
            repository: FakeTerminalRepository.immediate(aux),
          );

          aux.emitStdout('\x1b[?1049h\x1b[2J\x1b[1;1HTUI Intact');
          await tester.pump();
          await tester.pump();

          aux.state = null;
          aux.refuseTabActions = true;
          session.refreshState();
          await tester.pump();
          await tester.pump();
          expect(session.isCtrlDegraded, isTrue);

          await tester.fling(
            find.byType(TerminalTabSwipeDetector),
            const Offset(-200, 0),
            1000,
          );
          await pumpTransition(tester);

          expect(aux.tabCalls.last, (
            TerminalTabAction.select,
            'pane-2',
            null,
            null,
          ));
          expect(
            find.text('Could not switch tab: control channel unavailable'),
            findsOneWidget,
          );
          expect(terminalGridText(session.terminal).trim(), 'TUI Intact');
        },
      );
    });

    group('Dynamic focus / blur signaling', () {
      test(
        'controller guards redundant focus/blur and re-sends focus after reconnect',
        () async {
          final first = ControllableAuxSession(
            state: const TermState(cwd: '/repo', muxer: 'herdr'),
          );
          final second = ControllableAuxSession(
            state: const TermState(cwd: '/repo', muxer: 'herdr'),
          );
          final controller = await connectTerminalController(
            repository: FakeTerminalRepository.counting(
              (c) => c == 0 ? first : second,
            ),
          );

          controller.notifyFocus();
          controller.notifyFocus();
          await _flush();
          expect(first.focusCalls, 1);
          expect(first.blurCalls, 0);

          controller.notifyFocus(force: true);
          await _flush();
          expect(first.focusCalls, 2);

          controller.notifyFocus();
          await _flush();
          expect(first.focusCalls, 2);

          controller.handleAppPaused();
          controller.notifyBlur();
          await _flush();
          expect(first.blurCalls, 1);

          await controller.handleAppResumed();
          await _flush();
          expect(first.focusCalls, 3);

          first.alive = false;
          await controller.handleAppResumed();
          await _flush();
          expect(second.focusCalls, 1);
        },
      );

      test(
        'workspace switching blurs previous session and focuses active session',
        () async {
          final sessionA = ControllableAuxSession(
            state: const TermState(cwd: '/a'),
          );
          final sessionB = ControllableAuxSession(
            state: const TermState(cwd: '/b'),
          );
          final workspace = TerminalWorkspaceController(
            FakeTerminalRepository.counting(
              (c) => c == 0 ? sessionA : sessionB,
            ),
          );
          addTearDown(workspace.dispose);

          final ctrlA = workspace.open(buildHost('workstation-a'));
          await ctrlA.connect();
          await _flush();
          expect((sessionA.focusCalls, sessionA.blurCalls), (1, 0));

          final ctrlB = workspace.open(buildHost('workstation-b'));
          await ctrlB.connect();
          await _flush();
          expect((sessionA.blurCalls, sessionB.focusCalls), (1, 1));

          workspace.activate(ctrlA);
          await _flush();
          expect((sessionB.blurCalls, sessionA.focusCalls), (1, 2));
        },
      );

      test(
        'AppResumeCoordinator wires inactive/paused -> blur and resumed -> focus',
        () async {
          final aux = ControllableAuxSession(
            state: const TermState(cwd: '/repo'),
          );
          final workspace = TerminalWorkspaceController(
            FakeTerminalRepository.immediate(aux),
          );
          addTearDown(workspace.dispose);
          await workspace.open(buildHost('workstation-a')).connect();
          await _flush();
          expect((aux.focusCalls, aux.blurCalls), (1, 0));

          final roomController = RoomController(
            InMemoryRoomRepository(paired: true),
            FakeRoomClient(),
          );
          addTearDown(roomController.dispose);
          final coordinator = AppResumeCoordinator(
            roomController: roomController,
            workspaceController: workspace,
            initialState: AppLifecycleState.resumed,
          );
          addTearDown(coordinator.dispose);

          coordinator.handleLifecycleState(AppLifecycleState.inactive);
          await _flush();
          expect(aux.blurCalls, 1);

          coordinator.handleLifecycleState(AppLifecycleState.resumed);
          await _flush();
          expect(aux.focusCalls, 2);

          // Full iOS background sequence sends exactly one blur and one focus.
          coordinator.handleLifecycleState(AppLifecycleState.inactive);
          coordinator.handleLifecycleState(AppLifecycleState.paused);
          coordinator.handleLifecycleState(AppLifecycleState.inactive);
          await _flush();
          expect(aux.blurCalls, 2);

          coordinator.handleLifecycleState(AppLifecycleState.resumed);
          await _flush();
          expect(aux.focusCalls, 3);
        },
      );

      testWidgets('tapping the terminal surface triggers notifyFocus', (
        tester,
      ) async {
        final aux = ControllableAuxSession(
          state: const TermState(cwd: '/repo'),
        );
        final (
          controller: session,
          themeController: _,
          workspace: _,
        ) = await _pumpCtrlPage(
          tester,
          repository: FakeTerminalRepository.immediate(aux),
          connectBeforePump: true,
          postPumpDuration: const Duration(milliseconds: 350),
        );

        final focusWhileFocused = aux.focusCalls;
        await tester.tap(find.byType(TerminalSurface));
        await tester.pump(const Duration(milliseconds: 350));
        expect(aux.focusCalls, greaterThan(focusWhileFocused));

        session.notifyBlur();
        await tester.pump();
        final focusBefore = aux.focusCalls;
        await tester.tap(find.byType(TerminalSurface));
        await tester.pump(const Duration(milliseconds: 350));
        expect(aux.focusCalls, greaterThan(focusBefore));
      });

      Future<({ValueNotifier<TunnelRoute?> route, ControllableAuxSession aux})>
      verifyRouteRecovery({
        required TunnelLink initialLink,
        required String expectedCwd,
      }) async {
        final route = ValueNotifier<TunnelRoute?>(
          TunnelRoute(
            kind: TunnelRouteKind.relay,
            rtt: const Duration(milliseconds: 80),
            link: initialLink,
          ),
        );
        addTearDown(route.dispose);
        final aux = ControllableAuxSession(route: route);
        final controller = await connectTerminalController(
          session: aux,
          snapshotAgents: _sampleAgents,
        );

        expect(controller.isCtrlDegraded, isTrue);
        final fetchesBefore = aux.fetchStateCalls;

        aux.state = TermState(
          cwd: expectedCwd,
          muxer: 'rex',
          tabs: const [TerminalTab(id: '1', title: 'main', active: true)],
        );
        route.value = const TunnelRoute(
          kind: TunnelRouteKind.direct,
          rtt: Duration(milliseconds: 12),
          link: TunnelLink.up,
        );
        await _flush();

        expect(aux.fetchStateCalls, greaterThan(fetchesBefore));
        expect(controller.isCtrlDegraded, isFalse);
        expect(controller.cwd, expectedCwd);
        expect(controller.muxer, 'rex');
        return (route: route, aux: aux);
      }

      test(
        'linkDown -> linkUp immediately polls to recover degraded ctrl',
        () => verifyRouteRecovery(
          initialLink: TunnelLink.down,
          expectedCwd: '/repo/recovered',
        ),
      );

      test(
        'relay -> direct route upgrade while ctrl is degraded immediately polls to recover',
        () async {
          final (:route, :aux) = await verifyRouteRecovery(
            initialLink: TunnelLink.up,
            expectedCwd: '/repo/upgraded',
          );
          final fetchesAfterRecovery = aux.fetchStateCalls;
          // RTT-only update on same route kind must not trigger an extra poll.
          route.value = const TunnelRoute(
            kind: TunnelRouteKind.direct,
            rtt: Duration(milliseconds: 15),
            link: TunnelLink.up,
          );
          await _flush();
          expect(aux.fetchStateCalls, fetchesAfterRecovery);
        },
      );

      test(
        'ctrl degradation probes roaming link once per transition and stays quiet on plain hosts',
        () async {
          final roaming = _RoamingAux(state: _liveSingleTab);
          final controller = await connectTerminalController(session: roaming);
          expect((controller.isCtrlDegraded, roaming.rehomeCalls), (false, 0));

          roaming.state = null;
          controller.refreshState();
          await _flush();
          expect((controller.isCtrlDegraded, roaming.rehomeCalls), (true, 1));

          // Already degraded: do not spam rehome().
          controller.refreshState();
          await _flush();
          expect(roaming.rehomeCalls, 1);

          // Recover then degrade again -> probes once on the new transition.
          roaming.state = _liveSingleTab;
          controller.refreshState();
          await _flush();
          expect((controller.isCtrlDegraded, roaming.rehomeCalls), (false, 1));

          roaming.state = null;
          controller.refreshState();
          await _flush();
          expect((controller.isCtrlDegraded, roaming.rehomeCalls), (true, 2));

          // Plain SSH host without muxer or snapshot tabs does not probe.
          final plain = _RoamingAux();
          final plainCtrl = await connectTerminalController(
            hostName: 'plain-ssh',
            session: plain,
          );
          expect((plainCtrl.isCtrlDegraded, plain.rehomeCalls), (true, 0));

          // Detached link (linkDown == true) does not invoke rehome().
          final downRoute = ValueNotifier<TunnelRoute?>(
            const TunnelRoute(
              kind: TunnelRouteKind.direct,
              rtt: Duration(milliseconds: 20),
              link: TunnelLink.down,
            ),
          );
          addTearDown(downRoute.dispose);
          final detached = _RoamingAux(route: downRoute);
          final detachedCtrl = await connectTerminalController(
            hostName: 'detached-node',
            session: detached,
            snapshotAgents: _sampleAgents,
          );
          expect(
            (detachedCtrl.isCtrlDegraded, detached.rehomeCalls),
            (true, 0),
          );
        },
      );

      testWidgets(
        'tapping yellow [N] when linkDown is false and ctrl is degraded opens unified recovery sheet and Reconnect recovers session',
        (tester) async {
          final first = ControllableAuxSession(state: _liveSingleTab);
          final second = ControllableAuxSession(state: _liveSingleTab);
          final repo = FakeTerminalRepository.counting(
            (c) => c == 0 ? first : second,
          );
          final (controller: session, themeController: _, workspace: _) =
              await _pumpCtrlPage(tester, repository: repo);
          expect(repo.connectCount, 1);

          first.state = null;
          session.refreshState();
          await tester.pump();
          await tester.pump();
          expect(session.isCtrlDegraded, isTrue);

          await tester.tap(find.byKey(terminalTabCountButtonKey));
          await pumpTransition(tester);

          expect(find.byKey(terminalTabSelectorKey), findsNothing);
          expect(find.byKey(terminalRecoverySheetKey), findsOneWidget);
          expect(find.text('Control channel unavailable'), findsOneWidget);
          expect(
            find.text(
              'The terminal is still live, but tab and status sync is retrying.',
            ),
            findsOneWidget,
          );
          expect(find.byKey(terminalRecoveryDiagnosticsKey), findsNothing);

          final reconnectButton = find.byKey(terminalRecoveryReconnectKey);
          expect(
            find.descendant(
              of: reconnectButton,
              matching: find.text('Reconnect'),
            ),
            findsOneWidget,
          );

          // Control channel recovers -> sheet auto-dismisses cleanly.
          first.state = _liveSingleTab;
          session.refreshState();
          await pumpTransition(tester);
          expect(session.isCtrlDegraded, isFalse);
          expect(find.byKey(terminalRecoverySheetKey), findsNothing);

          // Re-degrade ctrl, reopen recovery sheet, and tap Reconnect.
          first.state = null;
          session.refreshState();
          await tester.pump();
          await tester.pump();
          await tester.tap(find.byKey(terminalTabCountButtonKey));
          await pumpTransition(tester);
          expect(find.byKey(terminalRecoverySheetKey), findsOneWidget);

          await tester.tap(reconnectButton);
          await tester.runAsync(_flush);
          await pumpTransition(tester);

          expect(find.byKey(terminalRecoverySheetKey), findsNothing);
          expect(repo.connectCount, 2);
          expect(first.alive, isFalse);
          expect(session.isConnected, isTrue);
          expect(session.isCtrlDegraded, isFalse);
        },
      );

      testWidgets(
        'degraded tab button tints empty Tabs label and light-mode badge with warning color',
        (tester) async {
          final aux = ControllableAuxSession(
            state: const TermState(cwd: '/repo/app', muxer: 'herdr'),
          );
          final controller = await connectTerminalController(
            session: aux,
            waitInitialPoll: false,
          );
          await tester.pump();
          aux.state = null;
          controller.refreshState();
          await tester.pump();
          expect(
            (
              controller.isCtrlDegraded,
              controller.hasMuxer,
              controller.tabs.isEmpty,
            ),
            (true, true, true),
          );

          await _pumpKeyboardBar(
            tester,
            controller,
            palette: AppPalette.tunn,
            brightness: Brightness.light,
          );

          final tabsText = tester.widget<Text>(
            find.descendant(
              of: find.byKey(terminalTabCountButtonKey),
              matching: find.text('Tabs'),
            ),
          );
          expect(
            tabsText.style?.color,
            AppPalette.tunn.warningFor(Brightness.light),
          );
          final tooltip = tester.widget<Tooltip>(
            find.ancestor(
              of: find.byKey(terminalTabCountButtonKey),
              matching: find.byType(Tooltip),
            ),
          );
          expect(tooltip.message, 'Tabs · control channel unavailable');
        },
      );
    });
  });

  group('ctrl coordinator', () {
    test(
      'falls back to snapshot agents when ctrl is degraded and transitions to live state',
      () async {
        final aux = _ctrlAux();
        final events = <String>[];
        final coordinator = await _coordinator(
          aux,
          start: false,
          events: events,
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

        aux.state = null;
        coordinator.prepareForConnected();
        coordinator.startPolling();
        await pumpEventQueue();
        expect(
          (coordinator.isCtrlDegraded, coordinator.isUsingSnapshotTabs),
          (true, true),
        );

        aux.state = const TermState(
          cwd: '/work',
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'live-1', title: 'shell', active: true)],
        );
        coordinator.refreshState();
        await pumpEventQueue();

        expect(
          (coordinator.isCtrlDegraded, coordinator.isUsingSnapshotTabs),
          (false, false),
        );
        expect(coordinator.muxer, 'herdr');
        expect(coordinator.tabs.map((t) => t.id), ['live-1']);
        expect(coordinator.cwd, '/work');
        expect(events, contains('state_applied'));
      },
    );

    test(
      'isCtrlDegraded transitions false -> true -> false around live ctrl outage and recovery',
      () async {
        const liveState = TermState(
          cwd: '/work',
          muxer: 'herdr',
          tabs: [TerminalTab(id: '1', title: 'claude', active: true)],
        );
        final aux = _ctrlAux(state: liveState);
        final coordinator = await _coordinator(aux);
        expect(coordinator.isCtrlDegraded, isFalse);

        aux.state = null;
        coordinator.refreshState();
        await pumpEventQueue();
        expect(coordinator.isCtrlDegraded, isTrue);

        aux.state = liveState;
        coordinator.refreshState();
        await pumpEventQueue();
        expect(coordinator.isCtrlDegraded, isFalse);
      },
    );

    test(
      'tab switch scrim clears on terminal output after selectTab reply',
      () async {
        final aux = _ctrlAux(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: '1', title: 'first', active: true),
              TerminalTab(id: '2', title: 'second'),
            ],
          ),
        );
        aux.onTabAction = (action, {id, cwd, harness, prompt}) async =>
            const TermState(
              muxer: 'herdr',
              tabs: [
                TerminalTab(id: '1', title: 'first'),
                TerminalTab(id: '2', title: 'second', active: true),
              ],
            );

        final coordinator = await _coordinator(
          aux,
          switchRedrawGrace: const Duration(seconds: 5),
        );
        expect(await coordinator.selectTab('2'), isTrue);
        expect(
          (coordinator.isSwitchingTab, coordinator.switchingTabId),
          (true, '2'),
        );

        coordinator.onTerminalOutput('prompt\$ ');
        expect(coordinator.isSwitchingTab, isFalse);
      },
    );

    test(
      'expected blocked tab hint clears when live state confirms active tab',
      () async {
        final aux = _ctrlAux(
          state: const TermState(
            muxer: 'herdr',
            tabs: [TerminalTab(id: 'b1', title: 'blocked', active: true)],
          ),
        );
        final coordinator = await _coordinator(aux, start: false);

        coordinator.expectBlockedTab('b1');
        expect(
          (coordinator.isActiveTabBlocked, coordinator.effectiveActiveTabId),
          (true, 'b1'),
        );

        coordinator.prepareForConnected();
        coordinator.startPolling();
        await pumpEventQueue();
        expect(
          (coordinator.expectedBlockedTabId, coordinator.isActiveTabBlocked),
          (null, false),
        );
      },
    );

    test(
      'hadMuxer persists across clearStatus and clears only on live plain-shell state',
      () async {
        final aux = _ctrlAux(
          state: const TermState(
            muxer: 'rex',
            tabs: [TerminalTab(id: 'b1', title: 'shell', active: true)],
          ),
        );
        final coordinator = await _coordinator(aux, start: false);
        expect(coordinator.hadMuxer, isFalse);

        coordinator.prepareForConnected();
        coordinator.startPolling();
        await pumpEventQueue();
        expect((coordinator.muxer, coordinator.hadMuxer), ('rex', true));

        coordinator.stopPolling();
        coordinator.clearStatus();
        expect((coordinator.muxer, coordinator.hadMuxer), ('', true));

        aux.state = const TermState(cwd: '/tmp');
        coordinator.prepareForConnected();
        coordinator.startPolling();
        await pumpEventQueue();
        expect(coordinator.hadMuxer, isFalse);
      },
    );

    test(
      'onCwdChanged fires once live cwd confirms optimistic newTab and never fires for ~ placeholder',
      () async {
        final aux = _ctrlAux(
          state: const TermState(
            cwd: '/work/old',
            muxer: 'herdr',
            tabs: [TerminalTab(id: '1', title: 'old', active: true)],
          ),
        );
        final cwds = <String>[];
        final coordinator = await _coordinator(aux, onCwdChanged: cwds.add);
        expect(cwds, ['/work/old']);

        aux.onTabAction = (action, {id, cwd, harness, prompt}) async =>
            const TermState(
              muxer: 'herdr',
              tabs: [
                TerminalTab(id: '1', title: 'old'),
                TerminalTab(id: '2', title: 'new', active: true),
              ],
            );
        expect(await coordinator.newTab(), isTrue);
        expect((coordinator.cwd, coordinator.cwdPlaceholder), (null, '~'));
        expect(cwds, ['/work/old']);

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
        expect(
          (coordinator.cwd, coordinator.cwdPlaceholder),
          ('/work/api', null),
        );
        expect(cwds, ['/work/old', '/work/api']);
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
        for (final f in [true, false]) {
          for (final b in [true, false]) {
            expect(
              policy.intervalFor(isFocused: f, isActiveTabBlocked: b),
              const Duration(minutes: 5),
            );
          }
        }
        expect(policy.cpuWarmupDelay, const Duration(seconds: 10));
        expect(policy.gitBranchRefreshInterval, const Duration(seconds: 30));
        expect(policy.blockedReplyPollDelays, const [
          Duration(milliseconds: 100),
        ]);
      });
    });

    group('focus-aware and lifecycle-aware polling', () {
      test(
        'switches cadence across focused non-blocked (1500ms) -> focused blocked (1000ms) -> focused non-blocked (1500ms) -> unfocused (8000ms)',
        () {
          fakeAsync((async) {
            final aux = _ctrlAux(state: _pollState(_workingTab));
            final c = _fakePollingController(async, aux, focus: true);
            expect(aux.fetchStateCalls, 1);

            _tick(async, 1499);
            expect(aux.fetchStateCalls, 1);
            _tick(async, 1);
            expect(aux.fetchStateCalls, 2);

            aux.state = _pollState(_blockedTab);
            _tick(async, 1500);
            expect((aux.fetchStateCalls, c.isActiveTabBlocked), (3, true));

            _tick(async, 999);
            expect(aux.fetchStateCalls, 3);
            _tick(async, 1);
            expect(aux.fetchStateCalls, 4);

            aux.state = _pollState(_workingTab);
            _tick(async, 1000);
            expect((aux.fetchStateCalls, c.isActiveTabBlocked), (5, false));

            _tick(async, 1499);
            expect(aux.fetchStateCalls, 5);
            _tick(async, 1);
            expect(aux.fetchStateCalls, 6);

            c.notifyBlur();
            _tick(async, 7999);
            expect(aux.fetchStateCalls, 6);
            _tick(async, 1);
            expect(aux.fetchStateCalls, 7);
          });
        },
      );

      test(
        'triggers immediate refreshState on unfocused -> focused transition and avoids spurious repoll when already focused',
        () {
          fakeAsync((async) {
            final aux = _ctrlAux(state: _pollState(_workingTab));
            final c = _fakePollingController(async, aux);
            expect(aux.fetchStateCalls, 1);

            c.notifyFocus();
            async.flushMicrotasks();
            expect(aux.fetchStateCalls, 2);

            c.notifyFocus();
            c.notifyFocus(force: true);
            async.flushMicrotasks();
            expect(aux.fetchStateCalls, 2);

            c.notifyBlur();
            c.notifyFocus();
            async.flushMicrotasks();
            expect(aux.fetchStateCalls, 3);
          });
        },
      );

      test(
        'periodic git branch refresh runs on gitBranchRefreshInterval only while focused and never while unfocused',
        () {
          fakeAsync((async) {
            final aux = _ctrlAux(
              state: _pollState(_workingTab, cwd: '/work/repo'),
            );
            final c = _fakePollingController(async, aux, focus: true);
            int gitCalls() => aux.gitStatusCalls.length;

            expect(gitCalls(), 1);
            _tick(async, 8999);
            expect(gitCalls(), 1);
            _tick(async, 1);
            expect(gitCalls(), 2);

            c.notifyBlur();
            _tick(async, 25000);
            expect(gitCalls(), 2);

            c.notifyFocus();
            async.flushMicrotasks();
            expect(gitCalls(), 3);
          });
        },
      );

      test(
        'handleAppPaused stops periodic and blocked-reply timers for focused and unfocused sessions, and resume restores them',
        () {
          fakeAsync((async) {
            final focusedAux = _ctrlAux(state: _pollState(_blockedTab));
            final unfocusedAux = _ctrlAux(state: _pollState(_workingTab));
            final focused = _fakePollingController(
              async,
              focusedAux,
              host: 'focused',
              focus: true,
            );
            final unfocused = _fakePollingController(
              async,
              unfocusedAux,
              host: 'unfocused',
            );

            focused.notifyBlockedReplySent();
            focused.handleAppPaused();
            unfocused.handleAppPaused();
            async.flushMicrotasks();

            _tick(async, 30000);
            expect(
              (focusedAux.fetchStateCalls, unfocusedAux.fetchStateCalls),
              (1, 1),
            );

            unfocused.handleAppResumedFromInactive();
            _tick(async, 7999);
            expect(unfocusedAux.fetchStateCalls, 1);
            _tick(async, 1);
            expect(unfocusedAux.fetchStateCalls, 2);

            unawaited(focused.handleAppResumed());
            async.flushMicrotasks();
            expect(focusedAux.fetchStateCalls, 2);
            _tick(async, 1000);
            expect(focusedAux.fetchStateCalls, 3);
          });
        },
      );

      test(
        'AppResumeCoordinator transient inactive -> resumed restores polling on both active and unfocused workspace sessions',
        () {
          fakeAsync((async) {
            final auxA = _ctrlAux(state: _pollState(_workingTab));
            final auxB = _ctrlAux(state: _pollState(_workingTab));
            final workspace = TerminalWorkspaceController(
              FakeTerminalRepository.counting((i) => i == 0 ? auxA : auxB),
            );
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

            unawaited(workspace.open(buildHost('node-a')).connect());
            unawaited(workspace.open(buildHost('node-b')).connect());
            async.flushMicrotasks();
            expect((auxA.fetchStateCalls, auxB.fetchStateCalls), (1, 1));

            coordinator.handleLifecycleState(AppLifecycleState.inactive);
            _tick(async, 20000);
            expect((auxA.fetchStateCalls, auxB.fetchStateCalls), (1, 1));

            coordinator.handleLifecycleState(AppLifecycleState.resumed);
            async.flushMicrotasks();
            expect((auxB.fetchStateCalls, auxA.fetchStateCalls), (2, 1));

            _tick(async, 1500);
            expect((auxB.fetchStateCalls, auxA.fetchStateCalls), (3, 1));

            _tick(async, 6500);
            expect(auxA.fetchStateCalls, 2);
          });
        },
      );

      test(
        'hasLiveState stays false until first live TermState applies (notifying even for empty plain-shell TermState) and resets on disconnect',
        () async {
          final fetchGate = Completer<void>();
          final aux = ControllableAuxSession(
            fetchStateGate: fetchGate,
            state: const TermState(),
          );
          final controller = TerminalSessionController(
            host: buildHost('workstation-a'),
            repository: FakeTerminalRepository.immediate(aux),
          );
          addTearDown(controller.dispose);

          expect(controller.hasLiveState, isFalse);

          await controller.connect();
          expect(controller.isConnected, isTrue);
          expect(controller.hasLiveState, isFalse);
          expect(controller.isCtrlDegraded, isFalse);

          var notifications = 0;
          controller.addListener(() => notifications += 1);

          fetchGate.complete();
          await _flush();
          await _flush();

          expect(controller.hasLiveState, isTrue);
          expect(notifications, greaterThanOrEqualTo(1));

          await controller.disconnect();
          expect(controller.hasLiveState, isFalse);
        },
      );
    });
  });
}
