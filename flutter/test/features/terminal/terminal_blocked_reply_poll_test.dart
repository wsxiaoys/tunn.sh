import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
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

import '../../app/app_shell_test_support.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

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
  group('TerminalSessionController blocked reply poll', () {
    test(
      'single prompt reply stays blocked at t=0, confirms working on +250ms poll, and cancels +750ms follow-up',
      () {
        fakeAsync((async) {
          final aux = ControllableAuxSession(state: _blockedState());
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(aux),
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(hours: 1),
              cpuWarmupDelay: Duration(hours: 1),
            ),
          );
          addTearDown(controller.dispose);

          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(controller.isActiveTabBlocked, isTrue);
          final pollsBefore = aux.fetchStateCalls;

          var notifications = 0;
          controller.addListener(() => notifications += 1);

          // Node transitions to working before the +250ms poll lands.
          aux.state = _blockedState(status: _workingT1);
          controller.notifyBlockedReplySent();

          // No optimistic mutation at t=0.
          expect(controller.isActiveTabBlocked, isTrue);
          expect(controller.activeTab?.status, _blockedT1);
          expect(notifications, 0);

          // Just before +250ms: still waiting.
          async.elapse(const Duration(milliseconds: 249));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsBefore);
          expect(controller.isActiveTabBlocked, isTrue);

          // At +250ms: first fast poll confirms working and cancels follow-up.
          async.elapse(const Duration(milliseconds: 1));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsBefore + 1);
          expect(controller.isActiveTabBlocked, isFalse);
          expect(controller.activeTab?.status, _workingT1);
          expect(notifications, 1);

          // Past +750ms: follow-up poll was canceled, so no extra fetchState.
          async.elapse(const Duration(milliseconds: 1000));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsBefore + 1);
        });
      },
    );

    test(
      'slow unblock stays blocked on +250ms poll and unblocks cleanly on +750ms follow-up',
      () {
        fakeAsync((async) {
          final aux = ControllableAuxSession(state: _blockedState());
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(aux),
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(hours: 1),
              cpuWarmupDelay: Duration(hours: 1),
            ),
          );
          addTearDown(controller.dispose);

          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(controller.isActiveTabBlocked, isTrue);
          final pollsBefore = aux.fetchStateCalls;

          controller.notifyBlockedReplySent();

          // First poll at +250ms still returns blocked -> stays blocked.
          async.elapse(const Duration(milliseconds: 250));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsBefore + 1);
          expect(controller.isActiveTabBlocked, isTrue);
          expect(controller.activeTab?.status, _blockedT1);

          // Agent finishes processing before +750ms follow-up.
          aux.state = _blockedState(status: _workingT1);
          async.elapse(const Duration(milliseconds: 500));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsBefore + 2);
          expect(controller.isActiveTabBlocked, isFalse);
          expect(controller.activeTab?.status, _workingT1);
        });
      },
    );

    test(
      'multi-question prompt stays blocked across Q1 (same since) and Q2 (newer since), resets timers on rapid replies, and unblocks on final answer',
      () {
        fakeAsync((async) {
          final aux = ControllableAuxSession(state: _blockedState());
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(aux),
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(hours: 1),
              cpuWarmupDelay: Duration(hours: 1),
            ),
          );
          addTearDown(controller.dispose);

          unawaited(controller.connect());
          async.flushMicrotasks();
          final pollsBefore = aux.fetchStateCalls;

          var everUnblocked = false;
          controller.addListener(() {
            if (!controller.isActiveTabBlocked) {
              everUnblocked = true;
            }
          });

          // Q1 answered at t=0; remote stays blocked with the SAME `since`.
          controller.notifyBlockedReplySent();
          expect(controller.isActiveTabBlocked, isTrue);

          // +250ms poll still sees blocked (same `since`).
          async.elapse(const Duration(milliseconds: 250));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsBefore + 1);
          expect(controller.isActiveTabBlocked, isTrue);
          expect(everUnblocked, isFalse);

          // Q2 answered at t=400ms; remote moves to newer `blockedSince`.
          // Calling notifyBlockedReplySent() cancels Q1's +750ms follow-up
          // and schedules fresh +250ms (t=650ms) and +750ms (t=1150ms) polls.
          async.elapse(const Duration(milliseconds: 150));
          aux.state = _blockedState(status: _blockedT1Newer);
          controller.notifyBlockedReplySent();

          // t=650ms (+250ms from Q2): poll runs and sees newer blockedSince.
          async.elapse(const Duration(milliseconds: 250));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsBefore + 2);
          expect(controller.isActiveTabBlocked, isTrue);
          expect(controller.activeTab?.status, _blockedT1Newer);
          expect(everUnblocked, isFalse);

          // t=750ms (when Q1's canceled follow-up would have fired): no poll.
          async.elapse(const Duration(milliseconds: 100));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsBefore + 2);

          // Final answer at t=800ms; remote transitions to working.
          async.elapse(const Duration(milliseconds: 50));
          aux.state = _blockedState(status: _workingT1);
          controller.notifyBlockedReplySent();
          expect(controller.isActiveTabBlocked, isTrue);

          // +250ms from final answer -> unblocks cleanly and cancels follow-up.
          async.elapse(const Duration(milliseconds: 250));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsBefore + 3);
          expect(controller.isActiveTabBlocked, isFalse);
          expect(controller.activeTab?.status, _workingT1);

          // No further polls after unblock.
          async.elapse(const Duration(seconds: 2));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsBefore + 3);
        });
      },
    );

    test(
      'is a no-op when tab is not blocked and deduplicates or ignores non-positive reply-poll delays',
      () {
        fakeAsync((async) {
          final aux = ControllableAuxSession(
            state: _blockedState(status: _workingT1),
          );
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(aux),
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(hours: 1),
              cpuWarmupDelay: Duration(hours: 1),
              blockedReplyPollDelays: [
                Duration.zero,
                Duration(milliseconds: -50),
                Duration(milliseconds: 250),
                Duration(milliseconds: 250),
              ],
            ),
          );
          addTearDown(controller.dispose);

          unawaited(controller.connect());
          async.flushMicrotasks();
          final pollsBefore = aux.fetchStateCalls;

          // Active tab is working -> notifyBlockedReplySent is a no-op.
          controller.notifyBlockedReplySent();
          async.elapse(const Duration(seconds: 2));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsBefore);

          // Now become blocked; duplicate / non-positive delays schedule only
          // one timer at +250ms.
          aux.state = _blockedState();
          controller.refreshState();
          async.flushMicrotasks();
          final pollsWhileBlocked = aux.fetchStateCalls;

          controller.notifyBlockedReplySent();
          async.elapse(const Duration(seconds: 2));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, pollsWhileBlocked + 1);
        });
      },
    );

    test('disconnect cancels pending reply-poll timers', () {
      fakeAsync((async) {
        final aux = ControllableAuxSession(state: _blockedState());
        final controller = TerminalSessionController(
          host: buildHost('laptop'),
          repository: FakeTerminalRepository.immediate(aux),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        addTearDown(controller.dispose);

        unawaited(controller.connect());
        async.flushMicrotasks();
        final pollsBefore = aux.fetchStateCalls;

        controller.notifyBlockedReplySent();
        unawaited(controller.disconnect());
        async.flushMicrotasks();

        async.elapse(const Duration(seconds: 2));
        async.flushMicrotasks();
        expect(aux.fetchStateCalls, pollsBefore);
      });
    });

    test('dispose cancels pending reply-poll timers', () {
      fakeAsync((async) {
        final aux = ControllableAuxSession(state: _blockedState());
        final controller = TerminalSessionController(
          host: buildHost('laptop'),
          repository: FakeTerminalRepository.immediate(aux),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );

        unawaited(controller.connect());
        async.flushMicrotasks();
        final pollsBefore = aux.fetchStateCalls;

        controller.notifyBlockedReplySent();
        controller.dispose();

        async.elapse(const Duration(seconds: 2));
        async.flushMicrotasks();
        expect(aux.fetchStateCalls, pollsBefore);
      });
    });

    test('tab switch cancels pending reply-poll timers', () {
      fakeAsync((async) {
        final aux = ControllableAuxSession(state: _blockedState());
        final controller = TerminalSessionController(
          host: buildHost('laptop'),
          repository: FakeTerminalRepository.immediate(aux),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        addTearDown(controller.dispose);

        unawaited(controller.connect());
        async.flushMicrotasks();
        final pollsBefore = aux.fetchStateCalls;

        controller.notifyBlockedReplySent();
        unawaited(controller.selectTab('t2'));
        async.flushMicrotasks();

        async.elapse(const Duration(seconds: 2));
        async.flushMicrotasks();
        expect(aux.fetchStateCalls, pollsBefore);
      });
    });

    test(
      'keeps expectedBlockedTabId intact on reply until live TermState confirms',
      () {
        fakeAsync((async) {
          final firstPoll = Completer<TermState?>();
          final fallbackAux = ControllableAuxSession(
            state: _blockedState(status: _workingT1),
          );
          final aux = _QueuedFirstPollAux(firstPoll.future, fallbackAux);
          final controller = TerminalSessionController(
            host: buildHost('laptop'),
            repository: FakeTerminalRepository.immediate(aux),
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(hours: 1),
              cpuWarmupDelay: Duration(hours: 1),
            ),
          );
          addTearDown(controller.dispose);

          controller.expectBlockedTab('t1');
          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(controller.isActiveTabBlocked, isTrue);
          expect(controller.isExpectedBlockedTab, isTrue);

          // Reply before first live TermState lands: does NOT optimistically
          // clear expectedBlockedTabId, and schedules a queued repoll.
          controller.notifyBlockedReplySent();
          expect(controller.isExpectedBlockedTab, isTrue);
          expect(controller.isActiveTabBlocked, isTrue);

          // +250ms timer fires while first poll is still in flight -> queues a
          // repoll behind it.
          async.elapse(const Duration(milliseconds: 250));
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 1);

          // First live poll arrives showing t1 still blocked; queued repoll
          // immediately runs and receives working, confirming unblock.
          firstPoll.complete(_blockedState());
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 2);
          expect(controller.isExpectedBlockedTab, isFalse);
          expect(controller.isActiveTabBlocked, isFalse);
          expect(controller.activeTab?.status, _workingT1);
        });
      },
    );
  });

  group('TerminalBlockedKeypad reply poll key matrix', () {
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
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(hours: 1),
          cpuWarmupDelay: Duration(hours: 1),
        ),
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
      'Tab, Space, Up, Down, Show keyboard, and Standard keys do NOT trigger fast reply poll',
      (tester) async {
        var dismissed = 0;
        final env = await pumpKeypad(tester, onDismiss: () => dismissed += 1);
        final pollsBefore = env.aux.fetchStateCalls;

        final nonReplyKeys = <Finder>[
          find.text('Tab'),
          find.text('Space'),
          find.byIcon(Icons.keyboard_arrow_up_rounded),
          find.byIcon(Icons.keyboard_arrow_down_rounded),
          find.byKey(keyboardBarShowKeyboardKey),
          find.byKey(keyboardBarExitBlockedKey),
        ];

        for (final finder in nonReplyKeys) {
          await tester.tap(finder);
          await tester.pump(const Duration(seconds: 1));
          expect(
            env.aux.fetchStateCalls,
            pollsBefore,
            reason: '$finder must not trigger blocked reply poll',
          );
          expect(env.controller.isActiveTabBlocked, isTrue);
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
        '${entry.name} sends input, stays blocked at t=0, and unblocks on +250ms poll',
        (tester) async {
          final env = await pumpKeypad(tester);
          final pollsBefore = env.aux.fetchStateCalls;

          env.aux.state = _blockedState(status: _workingT1);
          await tester.tap(entry.finder);
          await tester.pump();

          expect(env.aux.sent.map(String.fromCharCodes), [entry.expectedByte]);
          expect(env.controller.isActiveTabBlocked, isTrue);
          expect(env.aux.fetchStateCalls, pollsBefore);

          await tester.pump(const Duration(milliseconds: 250));
          expect(env.aux.fetchStateCalls, pollsBefore + 1);
          expect(env.controller.isActiveTabBlocked, isFalse);
          expect(env.controller.activeTab?.status, _workingT1);
        },
      );
    }
  });

  group('TerminalPage & AppShell blocked reply poll integration', () {
    testWidgets(
      'tapping y on TerminalBlockedKeypad collapses keypad on +250ms confirmation and shows timed post-unblock Next blocked pill',
      (tester) async {
        tester.view.physicalSize = const Size(360, 800);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();

        final aux = ControllableAuxSession(state: _blockedState());
        final blockedTargets = ValueNotifier<List<BlockedAgentTarget>>(const [
          BlockedAgentTarget(
            nodeName: 'laptop',
            tab: 't2',
            title: 'run-migrations',
            since: '2026-12-11T10:01:00Z',
          ),
        ]);
        addTearDown(blockedTargets.dispose);

        final (
          :workspace,
          controller: _,
          themeController: _,
        ) = await pumpTerminalPage(
          tester,
          session: aux,
          hostName: 'laptop',
          themeController: themeController,
          deps: TerminalPageDeps(
            blockedTargets: blockedTargets,
            onSelectBlockedTarget: (_) {},
          ),
        );

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

        // Tap `y`: keypad stays visible at t=0 until live state confirms working.
        aux.state = _blockedState(status: _workingT1);
        await tester.tap(find.text('y'));
        await tester.pump();

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(workspace.activeSession!.isActiveTabBlocked, isTrue);

        // +250ms poll confirms working -> keypad collapses, post-unblock pill stays visible.
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pumpAndSettle();

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);
        expect(workspace.activeSession!.isActiveTabBlocked, isFalse);

        // Still visible before nextBlockedPillDuration (10s) elapses.
        await tester.pump(const Duration(seconds: 9));
        expect(find.byKey(terminalNextBlockedPillKey), findsOneWidget);

        // Advance past nextBlockedPillDuration (10s) -> post-unblock pill auto-dismisses.
        await tester.pump(const Duration(seconds: 1));
        await tester.pump();
        expect(find.byKey(terminalNextBlockedPillKey), findsNothing);
      },
    );

    testWidgets(
      'multi-question prompt keeps TerminalBlockedKeypad visible until final answer confirms working',
      (tester) async {
        final aux = ControllableAuxSession(state: _blockedState());
        final (
          :workspace,
          controller: _,
          themeController: _,
        ) = await pumpTerminalPage(
          tester,
          session: aux,
          hostName: 'laptop',
          viewportSize: const Size(390, 844),
        );

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        // Q1 answered; remote remains blocked with same since -> keypad never disappears.
        await tester.tap(find.text('1'));
        await tester.pump();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        await tester.pump(const Duration(milliseconds: 250));
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(workspace.activeSession!.isActiveTabBlocked, isTrue);

        // Q2 answered; remote transitions to working -> keypad collapses at +250ms.
        aux.state = _blockedState(status: _workingT1);
        await tester.tap(find.text('2'));
        await tester.pump();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        await tester.pump(const Duration(milliseconds: 250));
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(workspace.activeSession!.isActiveTabBlocked, isFalse);
      },
    );

    testWidgets(
      'sending compose text on a blocked tab triggers fast poll and unblocks once live state confirms working',
      (tester) async {
        final aux = ControllableAuxSession(state: _blockedState());
        final (
          :workspace,
          controller: _,
          themeController: _,
        ) = await pumpTerminalPage(
          tester,
          session: aux,
          hostName: 'laptop',
          viewportSize: const Size(390, 844),
        );

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        // Toggle compose input line while blocked using the header Input line toggle.
        await tester.tap(find.byTooltip('Input line'));
        await tester.pump();
        expect(find.byType(TextField), findsOneWidget);
        expect(workspace.activeSession!.isActiveTabBlocked, isTrue);

        aux.state = _blockedState(status: _workingT1);
        await tester.enterText(find.byType(TextField), 'proceed');
        await tester.pump();
        await tester.tap(find.byTooltip('Send'));
        await tester.pump();

        // Still blocked at t=0.
        expect(workspace.activeSession!.isActiveTabBlocked, isTrue);

        // At +250ms, delayed Enter (120ms) has fired, but the +250ms reply
        // poll (scheduled after Enter at t=120ms -> t=370ms) has not fired yet.
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();
        expect(workspace.activeSession!.isActiveTabBlocked, isTrue);

        // At +370ms (120ms delayed Enter + 250ms reply poll), live state
        // confirms working and unblocks the tab.
        await tester.pump(const Duration(milliseconds: 120));
        await tester.pump();

        expect(workspace.activeSession!.isActiveTabBlocked, isFalse);
        expect(
          workspace.activeSession!.activeTab?.status?.state,
          AgentState.working,
        );
      },
    );

    testWidgets(
      'tapping Enter on TerminalBlockedKeypad in AppShell collapses keypad and updates RoomController on +250ms confirmation',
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
              status: NodeStatus.online,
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

        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspace,
          inboxRepository: KvInboxRepository(MemoryKvStore()),
          clock: () => DateTime.utc(2026, 12, 11, 12),
          frames: 15,
        );

        // Open Terminal via Room tab -> approve-pr.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester, frames: 10);
        await tester.tap(find.text('Agents'));
        await settleAppShell(tester, frames: 5);
        await tester.tap(find.text('approve-pr'));
        await settleAppShell(tester, frames: 15);

        expect(find.byType(TerminalPage), findsOneWidget);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(
          roomController.room!.nodes.single.agents.single.status.state,
          AgentState.blocked,
        );

        // Remote transitions to working; tap Enter on the blocked keypad.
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
        await tester.tap(find.byKey(keyboardBarBlockedEnterKey));
        await tester.pump();

        // Still blocked at t=0 before live confirmation.
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(
          roomController.room!.nodes.single.agents.single.status.state,
          AgentState.blocked,
        );

        // +250ms poll confirms working -> keypad collapses and RoomController updates.
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pumpAndSettle();

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(
          roomController.room!.nodes.single.agents.single.status.state,
          AgentState.working,
        );
      },
    );
  });
}

class _QueuedFirstPollAux extends ControllableAuxSession {
  _QueuedFirstPollAux(this._firstPoll, ControllableAuxSession fallback)
    : _fallback = fallback,
      super(state: fallback.state);

  final Future<TermState?> _firstPoll;
  final ControllableAuxSession _fallback;
  bool _usedFirst = false;

  @override
  Future<TermState?> fetchState({
    Duration timeout = const Duration(seconds: 4),
  }) {
    fetchStateCalls += 1;
    if (!_usedFirst) {
      _usedFirst = true;
      return _firstPoll;
    }
    return _fallback.fetchState();
  }
}
