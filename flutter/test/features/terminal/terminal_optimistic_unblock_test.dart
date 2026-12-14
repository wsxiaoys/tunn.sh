import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_blocked_keypad.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_next_blocked_pill.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';

const _blockedT1 = AgentStatus(
  state: AgentState.blocked,
  kind: AgentBlockedKind.permission,
  msg: 'Run rm -rf?',
  since: '2026-12-11T10:00:00Z',
);

const _blockedT1Newer = AgentStatus(
  state: AgentState.blocked,
  kind: AgentBlockedKind.question,
  msg: 'Confirm deploy?',
  since: '2026-12-11T10:00:05Z',
);

const _workingT1 = AgentStatus(
  state: AgentState.working,
  since: '2026-12-11T10:00:02Z',
);

const _blockedT2 = AgentStatus(
  state: AgentState.blocked,
  kind: AgentBlockedKind.permission,
  since: '2026-12-11T10:01:00Z',
);

TermState _blockedState({AgentStatus status = _blockedT1}) => TermState(
  muxer: 'herdr',
  tabs: [
    TerminalTab(
      id: 't1',
      title: 'approve-pr',
      app: 'claude',
      active: true,
      status: status,
    ),
    const TerminalTab(
      id: 't2',
      title: 'run-migrations',
      app: 'claude',
      status: _blockedT2,
    ),
  ],
);

void main() {
  group('TerminalSessionController optimistic unblock', () {
    test(
      'immediately flips isActiveTabBlocked to false, projects activeTab as working, and triggers accelerated reconcile poll',
      () {
        fakeAsync((async) {
          final baseTime = DateTime.utc(2026, 12, 11, 10, 0, 1);
          final aux = ControllableAuxSession(state: _blockedState());
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(aux),
            statePollInterval: const Duration(hours: 1),
            cpuWarmupDelay: const Duration(hours: 1),
            optimisticUnblockReconcileDelay: const Duration(milliseconds: 40),
            clock: () => async.getClock(baseTime).now(),
          );
          addTearDown(controller.dispose);

          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(controller.isActiveTabBlocked, isTrue);
          expect(controller.activeTab?.status?.state, AgentState.blocked);
          final pollsBefore = aux.fetchStateCalls;

          var notifications = 0;
          controller.addListener(() => notifications += 1);

          // Node will confirm working on the accelerated reconcile poll.
          aux.state = _blockedState(status: _workingT1);
          controller.markActiveTabOptimisticallyUnblocked();

          // Immediate optimistic projection.
          expect(controller.isActiveTabBlocked, isFalse);
          expect(controller.activeTab?.status?.state, AgentState.working);
          expect(controller.activeTab?.status?.since, isEmpty);
          expect(notifications, 1);

          // Accelerated reconcile fires without waiting for statePollInterval.
          async.elapse(const Duration(milliseconds: 40));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, greaterThan(pollsBefore));
          expect(controller.isActiveTabBlocked, isFalse);
          expect(controller.activeTab?.status, _workingT1);
        });
      },
    );

    test(
      'early poll returning the same blockedSince does not flicker back to blocked, and TTL expiry rolls back to blocked',
      () {
        fakeAsync((async) {
          final baseTime = DateTime.utc(2026, 12, 11, 10, 0, 1);
          final aux = ControllableAuxSession(state: _blockedState());
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(aux),
            statePollInterval: const Duration(hours: 1),
            cpuWarmupDelay: const Duration(hours: 1),
            optimisticUnblockTtl: const Duration(milliseconds: 80),
            optimisticUnblockReconcileDelay: const Duration(milliseconds: 20),
            clock: () => async.getClock(baseTime).now(),
          );
          addTearDown(controller.dispose);

          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(controller.isActiveTabBlocked, isTrue);

          controller.markActiveTabOptimisticallyUnblocked();
          expect(controller.isActiveTabBlocked, isFalse);

          // Early poll at +25ms returns the SAME blockedSince: must stay working.
          async.elapse(const Duration(milliseconds: 25));
          async.flushMicrotasks();
          expect(controller.isActiveTabBlocked, isFalse);
          expect(controller.activeTab?.status?.state, AgentState.working);

          // Advance clock past TTL and let the expiry timer fire: rolls back!
          var notificationsAfterTtl = 0;
          controller.addListener(() => notificationsAfterTtl += 1);
          async.elapse(const Duration(milliseconds: 60));
          async.flushMicrotasks();

          expect(controller.isActiveTabBlocked, isTrue);
          expect(controller.activeTab?.status, _blockedT1);
          expect(notificationsAfterTtl, greaterThanOrEqualTo(1));
        });
      },
    );

    test(
      'poll returning a newer blockedSince immediately clears optimistic unblock and surfaces blocked again',
      () {
        fakeAsync((async) {
          final baseTime = DateTime.utc(2026, 12, 11, 10, 0, 1);
          final aux = ControllableAuxSession(state: _blockedState());
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(aux),
            statePollInterval: const Duration(hours: 1),
            cpuWarmupDelay: const Duration(hours: 1),
            optimisticUnblockTtl: const Duration(seconds: 30),
            optimisticUnblockReconcileDelay: const Duration(hours: 1),
            clock: () => async.getClock(baseTime).now(),
          );
          addTearDown(controller.dispose);

          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(controller.isActiveTabBlocked, isTrue);

          controller.markActiveTabOptimisticallyUnblocked();
          expect(controller.isActiveTabBlocked, isFalse);

          var notifications = 0;
          controller.addListener(() => notifications += 1);

          // A brand-new blocked prompt arrives with a different `since`.
          aux.state = _blockedState(status: _blockedT1Newer);
          controller.refreshState();
          async.flushMicrotasks();

          expect(controller.isActiveTabBlocked, isTrue);
          expect(controller.activeTab?.status, _blockedT1Newer);
          expect(notifications, greaterThanOrEqualTo(1));
        });
      },
    );

    test(
      'clears expectedBlockedTabId before live state arrives and protects against immediate stale blocked poll',
      () {
        fakeAsync((async) {
          final baseTime = DateTime.utc(2026, 12, 11, 10, 0, 1);
          final completer = Completer<TermState?>();
          final aux = ControllableAuxSession(state: _blockedState());
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(
              _PendingFirstPollAux(completer.future, aux),
            ),
            statePollInterval: const Duration(hours: 1),
            cpuWarmupDelay: const Duration(hours: 1),
            optimisticUnblockTtl: const Duration(seconds: 5),
            optimisticUnblockReconcileDelay: const Duration(hours: 1),
            clock: () => async.getClock(baseTime).now(),
          );
          addTearDown(controller.dispose);

          controller.expectBlockedTab('t1');
          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(controller.isActiveTabBlocked, isTrue);
          expect(controller.isExpectedBlockedTab, isTrue);

          controller.markActiveTabOptimisticallyUnblocked();
          expect(controller.isExpectedBlockedTab, isFalse);
          expect(controller.isActiveTabBlocked, isFalse);

          // First live poll arrives still showing t1 blocked -> stays projected working.
          completer.complete(_blockedState());
          async.flushMicrotasks();
          expect(controller.isActiveTabBlocked, isFalse);
          expect(controller.activeTab?.status?.state, AgentState.working);
        });
      },
    );
  });

  group('TerminalBlockedKeypad optimistic unblock key matrix', () {
    Future<
      ({
        TerminalSessionController controller,
        ControllableAuxSession aux,
        FocusNode focusNode,
      })
    >
    pumpKeypad(WidgetTester tester, {VoidCallback? onDismiss}) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final aux = ControllableAuxSession(state: _blockedState());
      final controller = TerminalSessionController(
        host: buildHost('laptop'),
        repository: FakeTerminalRepository.immediate(aux),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
        optimisticUnblockTtl: const Duration(seconds: 30),
        optimisticUnblockReconcileDelay: const Duration(hours: 1),
      );
      addTearDown(controller.dispose);
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);

      await controller.connect();
      await tester.pump();
      expect(controller.isActiveTabBlocked, isTrue);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalBlockedKeypad(
              controller: controller,
              focusNode: focusNode,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              safePadding: EdgeInsets.zero,
              onDismiss: onDismiss ?? () {},
            ),
          ),
        ),
      );
      return (controller: controller, aux: aux, focusNode: focusNode);
    }

    testWidgets(
      'Tab, Space, Up, Down, Show keyboard, and Standard keys do NOT trigger optimistic unblock',
      (tester) async {
        var dismissed = 0;
        final env = await pumpKeypad(tester, onDismiss: () => dismissed += 1);

        final nonUnblockingKeys = <Finder>[
          find.text('Tab'),
          find.text('Space'),
          find.byIcon(Icons.keyboard_arrow_up_rounded),
          find.byIcon(Icons.keyboard_arrow_down_rounded),
          find.byKey(keyboardBarShowKeyboardKey),
          find.byKey(keyboardBarExitBlockedKey),
        ];

        for (final finder in nonUnblockingKeys) {
          await tester.tap(finder);
          await tester.pump();
          expect(
            env.controller.isActiveTabBlocked,
            isTrue,
            reason: '$finder must not trigger optimistic unblock',
          );
        }
        expect(dismissed, 1);
      },
    );

    for (final entry in <({String name, Finder finder, String expectedByte})>[
      for (final ch in const ['1', '2', '3', '4', '5', 'y', 'n'])
        (name: ch, finder: find.text(ch), expectedByte: ch),
      (name: 'Esc', finder: find.text('Esc'), expectedByte: '\x1b'),
      (
        name: 'Enter',
        finder: find.byKey(keyboardBarBlockedEnterKey),
        expectedByte: '\r',
      ),
    ]) {
      testWidgets(
        '${entry.name} sends input and triggers optimistic unblock immediately',
        (tester) async {
          final env = await pumpKeypad(tester);

          await tester.tap(entry.finder);
          await tester.pump();

          expect(env.aux.sent.map(String.fromCharCodes), [entry.expectedByte]);
          expect(env.controller.isActiveTabBlocked, isFalse);
          expect(env.controller.activeTab?.status?.state, AgentState.working);
        },
      );
    }
  });

  group('TerminalPage & AppShell optimistic unblock integration', () {
    testWidgets(
      'tapping y on TerminalBlockedKeypad immediately dismisses keypad and shows post-unblock Next blocked pill',
      (tester) async {
        tester.view.physicalSize = const Size(360, 800);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();

        final aux = ControllableAuxSession(state: _blockedState());
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(aux),
        );
        addTearDown(workspace.dispose);
        workspace.open(buildHost('laptop'));

        final blockedTargets = ValueNotifier<List<BlockedAgentTarget>>(const [
          BlockedAgentTarget(
            nodeName: 'laptop',
            tab: 't2',
            title: 'run-migrations',
            since: '2026-12-11T10:01:00Z',
          ),
        ]);
        addTearDown(blockedTargets.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
              deps: TerminalPageDeps(
                blockedTargets: blockedTargets,
                onSelectBlockedTarget: (_) {},
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

        // Tap `y` on the blocked keypad: keypad collapses immediately and the
        // post-unblock Next blocked pill stays visible without waiting for a poll.
        await tester.tap(find.text('y'));
        await tester.pump();

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
        expect(workspace.activeSession!.isActiveTabBlocked, isFalse);

        // Advance past nextBlockedPillDuration (7s) -> post-unblock pill auto-dismisses
        // (proving it transitioned from the sticky while-blocked pill to the
        // timed post-unblock pill).
        aux.state = _blockedState(status: _workingT1);
        await tester.pump(const Duration(seconds: 8));
        expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
      },
    );

    testWidgets(
      'sending compose text on a blocked tab immediately triggers optimistic unblock',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();

        final aux = ControllableAuxSession(state: _blockedState());
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(aux),
        );
        addTearDown(workspace.dispose);
        workspace.open(buildHost('laptop'));

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        // Toggle compose input line while blocked using the header Input line toggle.
        await tester.tap(find.byTooltip('Input line'));
        await tester.pump();
        expect(find.byType(TextField), findsOneWidget);
        expect(workspace.activeSession!.isActiveTabBlocked, isTrue);

        await tester.enterText(find.byType(TextField), 'proceed');
        await tester.pump();
        await tester.tap(find.byTooltip('Send'));
        await tester.pump();

        expect(workspace.activeSession!.isActiveTabBlocked, isFalse);
        expect(
          workspace.activeSession!.activeTab?.status?.state,
          AgentState.working,
        );

        // Flush the 120ms delayed Enter timer cleanly.
        aux.state = _blockedState(status: _workingT1);
        await tester.pump(const Duration(milliseconds: 500));
      },
    );

    testWidgets(
      'tapping Enter on TerminalBlockedKeypad in AppShell immediately propagates working to RoomController and clears Inbox badge',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        const initialRoom = RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'laptop',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'p-blk',
                  title: 'approve-pr',
                  app: 'claude',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                    since: '2026-12-11T11:50:00Z',
                  ),
                  since: '2026-12-11T11:50:00Z',
                ),
              ],
            ),
          ],
        );

        final auxSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'p-blk',
                title: 'approve-pr',
                app: 'claude',
                active: true,
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-11T11:50:00Z',
                ),
              ),
            ],
          ),
        );
        final terminalRepo = FakeTerminalRepository.immediate(auxSession);
        final workspace = TerminalWorkspaceController(terminalRepo);
        addTearDown(workspace.dispose);

        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(info: initialRoom),
        );
        addTearDown(roomController.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: AppShell(
              roomController: roomController,
              terminalRepository: terminalRepo,
              workspaceController: workspace,
              themeController: ThemeController(InMemoryThemePreferences()),
              sftpRepository: NoNetworkSftpRepository(),
              browserStorage: BrowserStorageRepository(MemoryKvStore()),
              deps: AppShellDeps(
                inboxRepository: KvInboxRepository(MemoryKvStore()),
                clock: () => DateTime.utc(2026, 12, 11, 12),
              ),
            ),
          ),
        );
        for (var i = 0; i < 15; i++) {
          await tester.pump(const Duration(milliseconds: 20));
        }

        // Open Terminal via Room tab -> approve-pr.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        for (var i = 0; i < 10; i++) {
          await tester.pump(const Duration(milliseconds: 20));
        }
        await tester.tap(find.text('approve-pr'));
        for (var i = 0; i < 15; i++) {
          await tester.pump(const Duration(milliseconds: 20));
        }

        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(
          roomController.room!.nodes.single.agents.single.status.state,
          AgentState.blocked,
        );

        // Tap Enter on the blocked keypad.
        await tester.tap(find.byKey(keyboardBarBlockedEnterKey));
        await tester.pump();

        // Immediately: blocked keypad collapses AND RoomController reflects `working`!
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(
          roomController.room!.nodes.single.agents.single.status.state,
          AgentState.working,
        );

        // Settle timers cleanly before teardown.
        auxSession.state = const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 'p-blk',
              title: 'approve-pr',
              app: 'claude',
              active: true,
              status: AgentStatus(
                state: AgentState.working,
                since: '2026-12-11T11:51:00Z',
              ),
            ),
          ],
        );
        await tester.pump(const Duration(milliseconds: 500));
      },
    );
  });
}

class _PendingFirstPollAux extends ControllableAuxSession {
  _PendingFirstPollAux(this._firstPoll, ControllableAuxSession fallback)
    : _fallback = fallback,
      super(state: fallback.state);

  final Future<TermState?> _firstPoll;
  final ControllableAuxSession _fallback;
  bool _usedFirst = false;

  @override
  Future<TermState?> fetchState({
    Duration timeout = const Duration(seconds: 4),
  }) {
    if (!_usedFirst) {
      _usedFirst = true;
      return _firstPoll;
    }
    return _fallback.fetchState();
  }
}
