import 'dart:async';
import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/roaming_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_recovery_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:vt/vt.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}

class _ControllableAuxSession implements SshTerminalSession, SshSessionAux {
  _ControllableAuxSession({this.state, this.route});

  TermState? state;
  final ValueListenable<TunnelRoute?>? route;
  bool failTabActions = false;
  bool alive = true;
  int fetchCalls = 0;
  int resetBackoffCalls = 0;
  int focusCalls = 0;
  int blurCalls = 0;
  final List<(TerminalTabAction, String?, String?, String?)> tabCalls = [];
  final Completer<void> _done = Completer<void>();
  final StreamController<List<int>> _stdout =
      StreamController<List<int>>.broadcast();

  void emitStdout(String text) {
    if (!_stdout.isClosed) {
      _stdout.add(utf8.encode(text));
    }
  }

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => route;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  Stream<List<int>> get stdout => _stdout.stream;

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Future<void> get done => _done.future;

  @override
  Future<void> send(List<int> data) async {}

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> close() async {
    alive = false;
    if (!_stdout.isClosed) {
      await _stdout.close();
    }
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  Future<TermState?> fetchState() async {
    fetchCalls += 1;
    return state;
  }

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async {
    tabCalls.add((action, id, cwd, harness));
    if (failTabActions || state == null) {
      return null;
    }
    return state;
  }

  @override
  Future<void> focus() async {
    focusCalls += 1;
  }

  @override
  Future<void> blur() async {
    blurCalls += 1;
  }

  @override
  void resetCtrlBackoff() {
    resetBackoffCalls += 1;
  }

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1);

  @override
  Future<SftpSession> openSftp() async => throw UnimplementedError();
}

class _RoamingControllableAuxSession extends _ControllableAuxSession
    implements RoamingTerminalSession {
  _RoamingControllableAuxSession({super.state, super.route});

  int rehomeCalls = 0;

  @override
  Future<void> rehome() async {
    rehomeCalls += 1;
  }
}

String _terminalText(VtTerminal terminal) {
  final viewport = VtViewport(terminal: terminal);
  try {
    final frame = viewport.update();
    final lines = <String>[];
    for (final row in frame.viewportRows) {
      final text = row.text.trimRight();
      if (text.isNotEmpty) {
        lines.add(text);
      }
    }
    return lines.join('\n');
  } finally {
    viewport.dispose();
  }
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

void main() {
  const palette = AppPalette.catppuccin;
  const brightness = Brightness.dark;

  group('[N] tab button snapshot fallback & degraded UX', () {
    testWidgets(
      'ctrl dead + snapshot agents renders [N], opens sheet with degraded notice, and surfaces failure on select/new/close',
      (tester) async {
        final auxSession = _ControllableAuxSession();
        final controller = TerminalSessionController(
          host: buildHost('workstation-a'),
          repository: ImmediateTerminalRepository(auxSession),
          statePollInterval: const Duration(minutes: 5),
          snapshotAgents: _sampleAgents,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );

        // Control channel returned null, so controller falls back to
        // deduplicated snapshot agents (2 unique tabs, active: false) and
        // surfaces the degraded state via the [N] badge and tab sheet — NEVER
        // writing into the live terminal VT buffer.
        expect(controller.isCtrlDegraded, isTrue);
        expect(controller.isUsingSnapshotTabs, isTrue);
        expect(controller.hasMuxer, isTrue);
        expect(controller.tabs, hasLength(2));
        expect(controller.tabs.map((t) => t.id), ['pane-1', 'pane-2']);
        expect(controller.tabs.every((t) => !t.active), isTrue);
        expect(controller.activeTab, isNull);
        expect(
          _terminalText(controller.terminal),
          isNot(contains('control channel unavailable')),
        );

        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => Column(
                  children: [
                    const Spacer(),
                    TerminalKeyboardBar(
                      controller: controller,
                      focusNode: focusNode,
                      palette: palette,
                      brightness: brightness,
                      rows: defaultTerminalKeyboardRows,
                      onOpenTabs: () => showTerminalTabSelector(
                        context: context,
                        session: controller,
                        palette: palette,
                        brightness: brightness,
                      ),
                    ),
                  ],
                ),
              ),
            ),
          ),
        );

        // [2] button renders with blocked alert dot.
        final tabButton = find.byKey(terminalTabCountButtonKey);
        expect(tabButton, findsOneWidget);
        expect(
          find.descendant(of: tabButton, matching: find.text('2')),
          findsOneWidget,
        );
        expect(find.byKey(terminalTabAlertDotKey), findsOneWidget);

        // Open sheet: both snapshot tabs render without a degraded banner.
        await tester.tap(tabButton);
        await tester.pumpAndSettle();

        expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
        expect(find.byKey(terminalTabRowKey('pane-1')), findsOneWidget);
        expect(find.byKey(terminalTabRowKey('pane-2')), findsOneWidget);

        // 1) Tap close while ctrl is down -> retries ctrl (resets backoff),
        // stays in list, shows inline failure banner without writing to VT buffer.
        await tester.tap(find.byKey(terminalTabCloseKey('pane-2')));
        await tester.pumpAndSettle();
        expect(auxSession.resetBackoffCalls, greaterThanOrEqualTo(1));
        expect(
          auxSession.tabCalls.last,
          (TerminalTabAction.close, 'pane-2', null, null),
        );
        expect(find.byKey(terminalTabActionErrorKey), findsOneWidget);
        expect(
          find.text('Could not close tab: control channel unavailable'),
          findsOneWidget,
        );
        expect(find.byKey(terminalTabRowKey('pane-2')), findsOneWidget);
        expect(
          _terminalText(controller.terminal),
          isNot(contains('[close tab failed')),
        );

        // 2) Tap select while ctrl is down -> closes sheet, retries ctrl,
        // reports visible SnackBar without writing to VT buffer.
        await tester.tap(find.byKey(terminalTabRowKey('pane-1')));
        await tester.pumpAndSettle();
        expect(
          auxSession.tabCalls.last,
          (TerminalTabAction.select, 'pane-1', null, null),
        );
        expect(
          find.text('Could not switch tab: control channel unavailable'),
          findsOneWidget,
        );
        expect(
          _terminalText(controller.terminal),
          isNot(contains('[tab switch failed')),
        );

        // Dismiss the SnackBar and reopen sheet to test New tab.
        ScaffoldMessenger.of(
          tester.element(find.byType(Scaffold)),
        ).clearSnackBars();
        await tester.pumpAndSettle();

        await tester.tap(tabButton);
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorGroupNewTabKey('api')));
        await tester.pumpAndSettle();
        final shellChip = find.byKey(terminalNewTabHarnessKey(''));
        await tester.ensureVisible(shellChip);
        await tester.pumpAndSettle();
        await tester.tap(shellChip);
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();

        expect(
          auxSession.tabCalls.last,
          (TerminalTabAction.newTab, null, null, ''),
        );
        expect(
          find.text('Could not create tab: control channel unavailable'),
          findsOneWidget,
        );
        expect(
          _terminalText(controller.terminal),
          isNot(contains('[new tab failed')),
        );
        expect(
          _terminalText(controller.terminal),
          isNot(contains('control channel unavailable')),
        );
      },
    );

    testWidgets(
      'plain shell (no live muxer and empty snapshot) still hides [N] button',
      (tester) async {
        final auxSession = _ControllableAuxSession(
          state: const TermState(cwd: '/home/dev'),
        );
        final controller = TerminalSessionController(
          host: buildHost('plain-shell'),
          repository: ImmediateTerminalRepository(auxSession),
          statePollInterval: const Duration(minutes: 5),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );

        expect(controller.hasMuxer, isFalse);
        expect(controller.isUsingSnapshotTabs, isFalse);

        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalKeyboardBar(
                controller: controller,
                focusNode: focusNode,
                palette: palette,
                brightness: brightness,
                rows: defaultTerminalKeyboardRows,
                onOpenTabs: () {},
              ),
            ),
          ),
        );

        expect(find.byKey(terminalTabCountButtonKey), findsNothing);
      },
    );

    test(
      'live TermState supersedes snapshot tabs and rolls back optimistic mutation when ctrl degrades later',
      () async {
        final auxSession = _ControllableAuxSession();
        final controller = TerminalSessionController(
          host: buildHost('workstation-b'),
          repository: ImmediateTerminalRepository(auxSession),
          statePollInterval: const Duration(minutes: 5),
          snapshotAgents: _sampleAgents,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(controller.isUsingSnapshotTabs, isTrue);
        expect(controller.isCtrlDegraded, isTrue);
        expect(controller.tabs, hasLength(2));

        // Control channel recovers with live TermState -> authoritative.
        auxSession.state = const TermState(
          cwd: '/repo/app',
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-1', title: 'live-1', active: true),
            TerminalTab(id: 'pane-2', title: 'live-2'),
            TerminalTab(id: 'pane-3', title: 'shell'),
          ],
        );
        controller.refreshState();
        await Future<void>.delayed(const Duration(milliseconds: 20));

        expect(controller.isUsingSnapshotTabs, isFalse);
        expect(controller.isCtrlDegraded, isFalse);
        expect(controller.muxer, 'herdr');
        expect(controller.tabs, hasLength(3));
        expect(controller.activeTab?.id, 'pane-1');

        // Control channel degrades later -> optimistic newTab rolls back cleanly.
        auxSession.state = null;
        auxSession.failTabActions = true;
        final created = await controller.newTab(harness: 'claude');
        await Future<void>.delayed(const Duration(milliseconds: 20));

        expect(created, isFalse);
        expect(controller.tabs.map((t) => t.id), ['pane-1', 'pane-2', 'pane-3']);
        expect(controller.activeTab?.id, 'pane-1');
        expect(controller.isCtrlDegraded, isTrue);
        expect(controller.tabActionFailure, isNotNull);
        expect(
          _terminalText(controller.terminal),
          isNot(contains('control channel unavailable')),
        );
      },
    );

    test('TerminalWorkspaceController.syncRoomNodes updates open sessions', () async {
      final auxSession = _ControllableAuxSession();
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(auxSession),
      );
      addTearDown(workspace.dispose);

      workspace.syncRoomNodes([
        const RoomNode(
          name: 'workstation-a',
          online: true,
          agents: _sampleAgents,
        ),
      ]);

      final session = workspace.open(
        buildHost('workstation-a').copyWith(
          id: roomNodeHostId('workstation-a'),
          name: 'workstation-a',
        ),
      );
      await session.connect();
      await Future<void>.delayed(const Duration(milliseconds: 20));

      expect(session.hasMuxer, isTrue);
      expect(session.tabs, hasLength(2));

      // Live room update shrinks to 1 agent -> reflected immediately.
      workspace.syncRoomNodes([
        RoomNode(
          name: 'workstation-a',
          online: true,
          agents: [_sampleAgents.first],
        ),
      ]);
      expect(session.tabs, hasLength(1));
      expect(session.tabs.single.id, 'pane-1');
    });

    testWidgets(
      'ctrl degrade on live TUI stays quiet on main pane, tints [N] badge with warning color, and recovers cleanly',
      (tester) async {
        final previousWakelock = WakelockPlusPlatformInterface.instance;
        WakelockPlusPlatformInterface.instance = _NoopWakelock();
        addTearDown(
          () => WakelockPlusPlatformInterface.instance = previousWakelock,
        );

        const liveState = TermState(
          cwd: '/repo/app',
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-1', title: 'claude', active: true),
            TerminalTab(id: 'pane-2', title: 'shell'),
          ],
        );
        final aux = _ControllableAuxSession(state: liveState);
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(aux),
        );
        addTearDown(workspace.dispose);
        final session = workspace.open(buildHost('workstation-a'));

        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();
        addTearDown(theme.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: theme,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();

        // Simulate a full-screen TUI on the alternate screen buffer.
        aux.emitStdout('\x1b[?1049h\x1b[2J\x1b[1;1HClaude Code TUI Screen');
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();

        final palette = theme.palette;
        final brightness = Theme.of(
          tester.element(find.byType(TerminalPage)),
        ).brightness;
        final healthyColor = palette.foregroundFor(brightness);
        final warningColor = palette.warningFor(brightness);

        Color badgeTextColor() =>
            tester
                .widget<Text>(
                  find.descendant(
                    of: find.byType(TerminalTabBadge),
                    matching: find.text('2'),
                  ),
                )
                .style!
                .color!;

        Color badgeBorderColor() =>
            (tester
                    .widget<Container>(
                      find.descendant(
                        of: find.byType(TerminalTabBadge),
                        matching: find.byType(Container),
                      ),
                    )
                    .decoration!
                as BoxDecoration)
                .border!
                .top
                .color;

        final bufferBefore = _terminalText(session.terminal);
        expect(bufferBefore, 'Claude Code TUI Screen');
        expect(resolveTerminalOverlayState(session), isA<TerminalOverlayLive>());
        expect(badgeTextColor(), healthyColor);
        expect(badgeBorderColor(), healthyColor);

        // Control channel degrades -> no overlay banner on main pane, VT buffer
        // stays intact, and [N] badge switches to warning tint.
        aux.state = null;
        session.refreshState();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();

        expect(session.isCtrlDegraded, isTrue);
        expect(resolveTerminalOverlayState(session), isA<TerminalOverlayLive>());
        expect(find.text('Control channel unavailable'), findsNothing);
        expect(_terminalText(session.terminal), bufferBefore);
        expect(badgeTextColor(), warningColor);
        expect(badgeBorderColor(), warningColor);

        // Control channel recovers -> [N] badge returns to normal foreground.
        aux.state = liveState;
        session.refreshState();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();

        expect(session.isCtrlDegraded, isFalse);
        expect(resolveTerminalOverlayState(session), isA<TerminalOverlayLive>());
        expect(badgeTextColor(), healthyColor);
        expect(badgeBorderColor(), healthyColor);
        expect(_terminalText(session.terminal), bufferBefore);
      },
    );

    testWidgets(
      '[N] tab badge preserves blocked corner alert dot alongside degraded warning tint',
      (tester) async {
        final previousWakelock = WakelockPlusPlatformInterface.instance;
        WakelockPlusPlatformInterface.instance = _NoopWakelock();
        addTearDown(
          () => WakelockPlusPlatformInterface.instance = previousWakelock,
        );

        const blockedState = TermState(
          cwd: '/repo/app',
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-1', title: 'shell', active: true),
            TerminalTab(
              id: 'pane-2',
              title: 'claude',
              app: 'claude',
              status: AgentStatus(
                state: AgentState.blocked,
                msg: 'Approve edit?',
              ),
            ),
          ],
        );
        final aux = _ControllableAuxSession(state: blockedState);
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(aux),
        );
        addTearDown(workspace.dispose);
        final session = workspace.open(buildHost('workstation-a'));

        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();
        addTearDown(theme.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: theme,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();

        // Degrade ctrl while a background tab is blocked.
        aux.state = null;
        session.refreshState();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();

        final brightness = Theme.of(
          tester.element(find.byType(TerminalPage)),
        ).brightness;
        final warningColor = theme.palette.warningFor(brightness);

        expect(session.isCtrlDegraded, isTrue);
        expect(session.hasBackgroundBlockedTab, isTrue);
        expect(find.byKey(terminalTabAlertDotKey), findsOneWidget);
        final badgeText = tester.widget<Text>(
          find.descendant(
            of: find.byType(TerminalTabBadge),
            matching: find.text('2'),
          ),
        );
        expect(badgeText.style?.color, warningColor);
      },
    );

    testWidgets(
      'when linkDown is true, header shows Resuming and [N] badge stays normal (no double-yellow) even if ctrl is degraded',
      (tester) async {
        final previousWakelock = WakelockPlusPlatformInterface.instance;
        WakelockPlusPlatformInterface.instance = _NoopWakelock();
        addTearDown(
          () => WakelockPlusPlatformInterface.instance = previousWakelock,
        );

        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.relay,
            rtt: Duration(milliseconds: 120),
            link: TunnelLink.down,
          ),
        );
        addTearDown(route.dispose);
        final aux = _ControllableAuxSession(route: route);
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(aux),
        );
        addTearDown(workspace.dispose);
        workspace.syncRoomNodes(const [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: _sampleAgents,
          ),
        ]);
        final session = workspace.open(
          buildHost('workstation-a').copyWith(
            id: roomNodeHostId('workstation-a'),
            name: 'workstation-a',
          ),
        );

        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();
        addTearDown(theme.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: theme,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump(const Duration(milliseconds: 1600));

        expect(session.linkReconnecting, isTrue);
        expect(session.isCtrlDegraded, isTrue);
        expect(resolveTerminalOverlayState(session), isA<TerminalOverlayLive>());
        expect(
          find.descendant(
            of: find.byType(TunnelRouteChip),
            matching: find.text('Resuming'),
          ),
          findsOneWidget,
        );

        // No double-yellow: [N] badge keeps normal foreground color while
        // linkDown == true.
        final brightness = Theme.of(
          tester.element(find.byType(TerminalPage)),
        ).brightness;
        final healthyColor = theme.palette.foregroundFor(brightness);
        final badgeText = tester.widget<Text>(
          find.descendant(
            of: find.byType(TerminalTabBadge),
            matching: find.text('2'),
          ),
        );
        expect(badgeText.style?.color, healthyColor);
        final badgeContainer = tester.widget<Container>(
          find
              .ancestor(
                of: find.descendant(
                  of: find.byType(TerminalTabBadge),
                  matching: find.text('2'),
                ),
                matching: find.byType(Container),
              )
              .first,
        );
        expect(
          (badgeContainer.decoration! as BoxDecoration).border!.top.color,
          healthyColor,
        );
      },
    );

    testWidgets(
      'swiping TerminalTabSwipeDetector when ctrl is down shows SnackBar toast without writing to terminal buffer',
      (tester) async {
        final previousWakelock = WakelockPlusPlatformInterface.instance;
        WakelockPlusPlatformInterface.instance = _NoopWakelock();
        addTearDown(
          () => WakelockPlusPlatformInterface.instance = previousWakelock,
        );

        final aux = _ControllableAuxSession(
          state: const TermState(
            cwd: '/repo/app',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'pane-1', title: 'claude', active: true),
              TerminalTab(id: 'pane-2', title: 'shell'),
            ],
          ),
        );
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(aux),
        );
        addTearDown(workspace.dispose);
        final session = workspace.open(buildHost('workstation-a'));

        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();
        addTearDown(theme.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: theme,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();

        aux.emitStdout('\x1b[?1049h\x1b[2J\x1b[1;1HTUI Intact');
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();

        // Degrade ctrl so swiping to the next tab fails.
        aux.state = null;
        aux.failTabActions = true;
        session.refreshState();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();
        expect(session.isCtrlDegraded, isTrue);

        await tester.fling(
          find.byType(TerminalTabSwipeDetector),
          const Offset(-200, 0),
          1000,
        );
        await tester.pumpAndSettle();

        expect(
          aux.tabCalls.last,
          (TerminalTabAction.select, 'pane-2', null, null),
        );
        expect(
          find.text('Could not switch tab: control channel unavailable'),
          findsOneWidget,
        );
        expect(_terminalText(session.terminal), 'TUI Intact');
      },
    );
  });

  group('Dynamic focus / blur signaling', () {
    test('controller guards redundant focus/blur and re-sends focus after reconnect', () async {
      final first = _ControllableAuxSession(
        state: const TermState(cwd: '/repo', muxer: 'herdr'),
      );
      final second = _ControllableAuxSession(
        state: const TermState(cwd: '/repo', muxer: 'herdr'),
      );
      var connectCount = 0;
      final repo = CountingTerminalRepository((_) {
        connectCount += 1;
        return connectCount == 1 ? first : second;
      });
      final controller = TerminalSessionController(
        host: buildHost('workstation-a'),
        repository: repo,
        statePollInterval: const Duration(minutes: 5),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(const Duration(milliseconds: 20));

      // First focus sends once; repeated focus is a no-op; forced focus re-sends.
      controller.notifyFocus();
      controller.notifyFocus();
      await Future<void>.delayed(const Duration(milliseconds: 10));
      expect(first.focusCalls, 1);
      expect(first.blurCalls, 0);

      controller.notifyFocus(force: true);
      await Future<void>.delayed(const Duration(milliseconds: 10));
      expect(first.focusCalls, 2);

      // Non-forced focus still deduplicates after a forced focus.
      controller.notifyFocus();
      await Future<void>.delayed(const Duration(milliseconds: 10));
      expect(first.focusCalls, 2);

      // Pause/blur sends once; repeated blur is a no-op.
      controller.handleAppPaused();
      controller.notifyBlur();
      await Future<void>.delayed(const Duration(milliseconds: 10));
      expect(first.blurCalls, 1);

      // Resume while alive resets ctrl backoff and sends focus once.
      await controller.handleAppResumed();
      await Future<void>.delayed(const Duration(milliseconds: 10));
      expect(first.resetBackoffCalls, 1);
      expect(first.focusCalls, 3);

      // Simulate silent reconnect on resume after drop -> re-sends focus on new session.
      first.alive = false;
      await controller.handleAppResumed();
      await Future<void>.delayed(const Duration(milliseconds: 20));
      expect(second.focusCalls, 1);
    });

    test('workspace switching blurs previous session and focuses active session', () async {
      final sessionA = _ControllableAuxSession(
        state: const TermState(cwd: '/a'),
      );
      final sessionB = _ControllableAuxSession(
        state: const TermState(cwd: '/b'),
      );
      final repo = CountingTerminalRepository(
        (count) => count == 0 ? sessionA : sessionB,
      );
      final workspace = TerminalWorkspaceController(repo);
      addTearDown(workspace.dispose);

      final ctrlA = workspace.open(buildHost('workstation-a'));
      await ctrlA.connect();
      await Future<void>.delayed(const Duration(milliseconds: 20));
      expect(sessionA.focusCalls, 1);
      expect(sessionA.blurCalls, 0);

      final ctrlB = workspace.open(buildHost('workstation-b'));
      await ctrlB.connect();
      await Future<void>.delayed(const Duration(milliseconds: 20));
      expect(sessionA.blurCalls, 1);
      expect(sessionB.focusCalls, 1);

      workspace.activate(ctrlA);
      await Future<void>.delayed(const Duration(milliseconds: 10));
      expect(sessionB.blurCalls, 1);
      expect(sessionA.focusCalls, 2);
    });

    test('AppResumeCoordinator wires inactive/paused -> blur and resumed -> focus', () async {
      final aux = _ControllableAuxSession(state: const TermState(cwd: '/repo'));
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(aux),
      );
      addTearDown(workspace.dispose);

      final session = workspace.open(buildHost('workstation-a'));
      await session.connect();
      await Future<void>.delayed(const Duration(milliseconds: 20));
      expect(aux.focusCalls, 1);
      expect(aux.blurCalls, 0);

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(),
      );
      final coordinator = AppResumeCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        initialState: AppLifecycleState.resumed,
      );
      addTearDown(coordinator.dispose);

      // Transient inactive -> blurs once; resumed -> focuses once.
      coordinator.handleLifecycleState(AppLifecycleState.inactive);
      await Future<void>.delayed(const Duration(milliseconds: 10));
      expect(aux.blurCalls, 1);

      coordinator.handleLifecycleState(AppLifecycleState.resumed);
      await Future<void>.delayed(const Duration(milliseconds: 10));
      expect(aux.focusCalls, 2);

      // Full iOS background sequence: inactive -> paused -> inactive -> resumed
      // sends exactly one blur and one focus.
      coordinator.handleLifecycleState(AppLifecycleState.inactive);
      coordinator.handleLifecycleState(AppLifecycleState.paused);
      coordinator.handleLifecycleState(AppLifecycleState.inactive);
      await Future<void>.delayed(const Duration(milliseconds: 10));
      expect(aux.blurCalls, 2);

      coordinator.handleLifecycleState(AppLifecycleState.resumed);
      await Future<void>.delayed(const Duration(milliseconds: 30));
      expect(aux.focusCalls, 3);
      expect(aux.resetBackoffCalls, 1);
    });

    testWidgets('tapping the terminal surface triggers notifyFocus', (tester) async {
      final previousWakelock = WakelockPlusPlatformInterface.instance;
      WakelockPlusPlatformInterface.instance = _NoopWakelock();
      addTearDown(
        () => WakelockPlusPlatformInterface.instance = previousWakelock,
      );

      final aux = _ControllableAuxSession(state: const TermState(cwd: '/repo'));
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(aux),
      );
      addTearDown(workspace.dispose);
      final session = workspace.open(buildHost('workstation-a'));
      await session.connect();

      final theme = ThemeController(InMemoryThemePreferences());
      addTearDown(theme.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: theme,
            sftpRepository: NoNetworkSftpRepository(),
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));

      // Tapping while already focused still forces aux.focus() so mobile can
      // reclaim ownership after desktop took focus without backgrounding.
      final focusWhileFocused = aux.focusCalls;
      await tester.tap(find.byType(TerminalSurface));
      await tester.pump(const Duration(milliseconds: 350));
      expect(aux.focusCalls, greaterThan(focusWhileFocused));

      // Blur externally, then tap the terminal surface to regain focus.
      session.notifyBlur();
      await tester.pump();
      final focusBefore = aux.focusCalls;

      await tester.tap(find.byType(TerminalSurface));
      await tester.pump(const Duration(milliseconds: 350));

      expect(aux.focusCalls, greaterThan(focusBefore));
    });

    test(
      'linkDown -> linkUp resets ctrl backoff and immediately polls to recover degraded ctrl',
      () async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.relay,
            rtt: Duration(milliseconds: 80),
            link: TunnelLink.down,
          ),
        );
        addTearDown(route.dispose);
        final aux = _ControllableAuxSession(route: route);
        final controller = TerminalSessionController(
          host: buildHost('workstation-a'),
          repository: ImmediateTerminalRepository(aux),
          statePollInterval: const Duration(minutes: 5),
          snapshotAgents: _sampleAgents,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(controller.isCtrlDegraded, isTrue);
        final resetsBefore = aux.resetBackoffCalls;
        final fetchesBefore = aux.fetchCalls;

        // Control channel is now healthy on the node; link comes back up.
        aux.state = const TermState(
          cwd: '/repo/recovered',
          muxer: 'rex',
          tabs: [TerminalTab(id: '1', title: 'main', active: true)],
        );
        route.value = const TunnelRoute(
          kind: TunnelRouteKind.direct,
          rtt: Duration(milliseconds: 12),
          link: TunnelLink.up,
        );
        await Future<void>.delayed(const Duration(milliseconds: 20));

        expect(aux.resetBackoffCalls, resetsBefore + 1);
        expect(aux.fetchCalls, greaterThan(fetchesBefore));
        expect(controller.isCtrlDegraded, isFalse);
        expect(controller.cwd, '/repo/recovered');
        expect(controller.muxer, 'rex');
      },
    );

    test(
      'relay -> direct route upgrade while ctrl is degraded resets ctrl backoff and immediately polls to recover',
      () async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.relay,
            rtt: Duration(milliseconds: 80),
            link: TunnelLink.up,
          ),
        );
        addTearDown(route.dispose);
        final aux = _ControllableAuxSession(route: route);
        final controller = TerminalSessionController(
          host: buildHost('workstation-a'),
          repository: ImmediateTerminalRepository(aux),
          statePollInterval: const Duration(minutes: 5),
          snapshotAgents: _sampleAgents,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(controller.isCtrlDegraded, isTrue);
        final resetsBefore = aux.resetBackoffCalls;
        final fetchesBefore = aux.fetchCalls;

        // Control channel is healthy once traffic moves onto the upgraded
        // direct path (link stayed up throughout, only route kind changed).
        aux.state = const TermState(
          cwd: '/repo/upgraded',
          muxer: 'rex',
          tabs: [TerminalTab(id: '1', title: 'main', active: true)],
        );
        route.value = const TunnelRoute(
          kind: TunnelRouteKind.direct,
          rtt: Duration(milliseconds: 12),
          link: TunnelLink.up,
        );
        await Future<void>.delayed(const Duration(milliseconds: 20));

        expect(aux.resetBackoffCalls, resetsBefore + 1);
        expect(aux.fetchCalls, greaterThan(fetchesBefore));
        expect(controller.isCtrlDegraded, isFalse);
        expect(controller.cwd, '/repo/upgraded');
        expect(controller.muxer, 'rex');

        // An RTT-only update on the same route kind must not spuriously reset
        // ctrl backoff again.
        route.value = const TunnelRoute(
          kind: TunnelRouteKind.direct,
          rtt: Duration(milliseconds: 15),
          link: TunnelLink.up,
        );
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(aux.resetBackoffCalls, resetsBefore + 1);
      },
    );

    test(
      'ctrl degradation probes roaming link once per transition and stays quiet on plain hosts',
      () async {
        const liveState = TermState(
          cwd: '/repo/app',
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'pane-1', title: 'claude', active: true)],
        );
        final roaming = _RoamingControllableAuxSession(state: liveState);
        final controller = TerminalSessionController(
          host: buildHost('workstation-a'),
          repository: ImmediateTerminalRepository(roaming),
          statePollInterval: const Duration(minutes: 5),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(controller.isCtrlDegraded, isFalse);
        expect(roaming.rehomeCalls, 0);

        // Transition non-degraded -> degraded triggers exactly one rehome probe.
        roaming.state = null;
        controller.refreshState();
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(controller.isCtrlDegraded, isTrue);
        expect(roaming.rehomeCalls, 1);

        // Subsequent polls while already degraded do not spam rehome().
        controller.refreshState();
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(controller.isCtrlDegraded, isTrue);
        expect(roaming.rehomeCalls, 1);

        // Recover then degrade again -> probes once on the new transition.
        roaming.state = liveState;
        controller.refreshState();
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(controller.isCtrlDegraded, isFalse);
        expect(roaming.rehomeCalls, 1);

        roaming.state = null;
        controller.refreshState();
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(controller.isCtrlDegraded, isTrue);
        expect(roaming.rehomeCalls, 2);

        // Plain SSH host without live state, muxer, or snapshot tabs does not
        // probe when ctrl is unavailable.
        final plainRoaming = _RoamingControllableAuxSession();
        final plainController = TerminalSessionController(
          host: buildHost('plain-ssh'),
          repository: ImmediateTerminalRepository(plainRoaming),
          statePollInterval: const Duration(minutes: 5),
        );
        addTearDown(plainController.dispose);

        await plainController.connect();
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(plainController.isCtrlDegraded, isTrue);
        expect(plainRoaming.rehomeCalls, 0);

        // When the resume link is already detached (linkDown == true), ctrl
        // degradation does not invoke rehome() (avoiding resetting resume
        // reconnect backoff while redial is already underway).
        final downRoute = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.direct,
            rtt: Duration(milliseconds: 20),
            link: TunnelLink.down,
          ),
        );
        addTearDown(downRoute.dispose);
        final detachedRoaming = _RoamingControllableAuxSession(route: downRoute);
        final detachedController = TerminalSessionController(
          host: buildHost('detached-node'),
          repository: ImmediateTerminalRepository(detachedRoaming),
          statePollInterval: const Duration(minutes: 5),
          snapshotAgents: _sampleAgents,
        );
        addTearDown(detachedController.dispose);

        await detachedController.connect();
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(detachedController.isCtrlDegraded, isTrue);
        expect(detachedRoaming.rehomeCalls, 0);
      },
    );

    testWidgets(
      'tapping yellow [N] when linkDown is false and ctrl is degraded opens unified recovery sheet and Reconnect recovers session',
      (tester) async {
        final previousWakelock = WakelockPlusPlatformInterface.instance;
        WakelockPlusPlatformInterface.instance = _NoopWakelock();
        addTearDown(
          () => WakelockPlusPlatformInterface.instance = previousWakelock,
        );

        const liveState = TermState(
          cwd: '/repo/app',
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'pane-1', title: 'claude', active: true)],
        );
        final first = _ControllableAuxSession(state: liveState);
        final second = _ControllableAuxSession(state: liveState);
        var connectCount = 0;
        final repo = CountingTerminalRepository((_) {
          connectCount += 1;
          return connectCount == 1 ? first : second;
        });
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);
        final session = workspace.open(buildHost('workstation-a'));

        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();
        addTearDown(theme.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: theme,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();

        expect(connectCount, 1);

        // Degrade ctrl while link is healthy -> tapping [N] opens the unified
        // recovery sheet in ctrlDegraded mode instead of the tab selector.
        first.state = null;
        session.refreshState();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();

        expect(session.isCtrlDegraded, isTrue);

        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();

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
        expect(reconnectButton, findsOneWidget);
        expect(
          find.descendant(
            of: reconnectButton,
            matching: find.text('Reconnect'),
          ),
          findsOneWidget,
        );

        // Tapping Reconnect pops the sheet, tears down the degraded session,
        // and connects fresh.
        await tester.tap(reconnectButton);
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 40)),
        );
        await tester.pumpAndSettle();

        expect(find.byKey(terminalRecoverySheetKey), findsNothing);
        expect(connectCount, 2);
        expect(first.alive, isFalse);
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);
      },
    );

    testWidgets(
      'unified recovery sheet in ctrlDegraded mode auto-dismisses when ctrl recovers',
      (tester) async {
        final previousWakelock = WakelockPlusPlatformInterface.instance;
        WakelockPlusPlatformInterface.instance = _NoopWakelock();
        addTearDown(
          () => WakelockPlusPlatformInterface.instance = previousWakelock,
        );

        const liveState = TermState(
          cwd: '/repo/app',
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-1', title: 'claude', active: true),
            TerminalTab(id: 'pane-2', title: 'shell'),
          ],
        );
        final aux = _ControllableAuxSession(state: liveState);
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(aux),
        );
        addTearDown(workspace.dispose);
        final session = workspace.open(buildHost('workstation-a'));

        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();
        addTearDown(theme.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: theme,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();

        // Degrade ctrl and tap [N] to open the recovery sheet.
        aux.state = null;
        session.refreshState();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pump();
        expect(session.isCtrlDegraded, isTrue);

        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalRecoverySheetKey), findsOneWidget);

        // Control channel recovers -> sheet auto-dismisses cleanly.
        aux.state = liveState;
        session.refreshState();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        await tester.pumpAndSettle();

        expect(session.isCtrlDegraded, isFalse);
        expect(find.byKey(terminalRecoverySheetKey), findsNothing);
      },
    );

    testWidgets(
      'degraded tab button tints empty Tabs label and light-mode badge with warning color',
      (tester) async {
        const emptyMuxerState = TermState(
          cwd: '/repo/app',
          muxer: 'herdr',
        );
        final aux = _ControllableAuxSession(state: emptyMuxerState);
        final controller = TerminalSessionController(
          host: buildHost('workstation-a'),
          repository: ImmediateTerminalRepository(aux),
          statePollInterval: const Duration(minutes: 5),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        aux.state = null;
        controller.refreshState();
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 20)),
        );
        expect(controller.isCtrlDegraded, isTrue);
        expect(controller.hasMuxer, isTrue);
        expect(controller.tabs, isEmpty);

        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Column(
                children: [
                  const Spacer(),
                  TerminalKeyboardBar(
                    controller: controller,
                    focusNode: focusNode,
                    palette: AppPalette.tunn,
                    brightness: Brightness.light,
                    rows: defaultTerminalKeyboardRows,
                    onOpenTabs: () {},
                  ),
                ],
              ),
            ),
          ),
        );
        await tester.pump();

        final expectedWarning = AppPalette.tunn.warningFor(Brightness.light);
        final tabsText = tester.widget<Text>(
          find.descendant(
            of: find.byKey(terminalTabCountButtonKey),
            matching: find.text('Tabs'),
          ),
        );
        expect(tabsText.style?.color, expectedWarning);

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
}
