import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar_layout.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_blocked_keypad.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_next_blocked_pill.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';
import 'package:vt/vt.dart';

import '../../app/app_shell_test_support.dart';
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
const _workingT1 = AgentStatus(state: AgentState.working, since: '2026-12-11T10:00:02Z');
const _blockedT2 = AgentStatus(
  state: AgentState.blocked,
  kind: AgentBlockedKind.permission,
  since: '2026-12-11T10:01:00Z',
);
const _blockedStatus = AgentStatus(
  state: AgentState.blocked,
  kind: AgentBlockedKind.permission,
  since: '2026-12-10T10:00:00Z',
);
const _workingStatus = AgentStatus(state: AgentState.working, since: '2026-12-10T10:01:00Z');

const _quietPolling = TerminalCtrlPollingPolicy.fixed(
  Duration(hours: 1),
  cpuWarmupDelay: Duration(hours: 1),
);

Finder get _pillFinder => find.byKey(terminalNextBlockedPillKey);
Finder get _keypadFinder => find.byKey(keyboardBarBlockedKeypadKey);
Finder _pillText(String text) => find.descendant(of: _pillFinder, matching: find.text(text));

void _tick(FakeAsync async, int ms) {
  async.elapse(Duration(milliseconds: ms));
  async.flushMicrotasks();
}

TermState _herdr(List<TerminalTab> tabs) => TermState(muxer: 'herdr', tabs: tabs);

TermState _blockedState({AgentStatus status = _blockedT1}) => _herdr([
  TerminalTab(id: 't1', title: 'approve-pr', app: 'claude', active: true, status: status),
  const TerminalTab(id: 't2', title: 'run-migrations', app: 'claude', status: _blockedT2),
]);

TermState _twoTabState({
  required String activeId,
  AgentStatus tab2Status = const AgentStatus(
    state: AgentState.blocked,
    kind: AgentBlockedKind.permission,
  ),
}) => TermState(
  muxer: 'rex',
  tabs: [
    TerminalTab(
      id: 'tab-1',
      title: 'shell',
      active: activeId == 'tab-1',
      status: const AgentStatus(state: AgentState.working),
    ),
    TerminalTab(id: 'tab-2', title: 'claude', active: activeId == 'tab-2', status: tab2Status),
  ],
);

({TerminalSessionController controller, ControllableAuxSession aux}) _blockedSession(
  FakeAsync async, {
  ControllableAuxSession? aux,
  AgentStatus status = _blockedT1,
  TerminalCtrlPollingPolicy pollingPolicy = _quietPolling,
  bool autoDispose = true,
  bool connect = true,
}) {
  final session = aux ?? ControllableAuxSession(state: _blockedState(status: status));
  final controller = TerminalSessionController(
    host: buildHost('laptop'),
    repository: FakeTerminalRepository.immediate(session),
    pollingPolicy: pollingPolicy,
  );
  if (autoDispose) addTearDown(controller.dispose);
  if (connect) {
    unawaited(controller.connect());
    async.flushMicrotasks();
  }
  return (controller: controller, aux: session);
}

Future<FocusNode> _pumpKeyboardBar(
  WidgetTester tester,
  TerminalSessionController controller, {
  Size? viewportSize = const Size(390, 844),
}) async {
  final focusNode = FocusNode();
  addTearDown(focusNode.dispose);
  await pumpTerminalApp(
    tester,
    Focus(
      focusNode: focusNode,
      child: Align(
        alignment: Alignment.bottomCenter,
        child: TerminalKeyboardBar(
          controller: controller,
          focusNode: focusNode,
          palette: AppPalette.catppuccin,
          brightness: Brightness.dark,
          rows: defaultTerminalKeyboardRows,
        ),
      ),
    ),
    viewportSize: viewportSize,
  );
  return focusNode;
}

List<double> _keypadOpacities(WidgetTester tester) => tester
    .widgetList<AnimatedOpacity>(
      find.descendant(of: _keypadFinder, matching: find.byType(AnimatedOpacity)),
    )
    .map((w) => w.opacity)
    .toList();

void main() {
  group('blocked reply poll', () {
    group('TerminalSessionController blocked reply poll', () {
      test(
        'single prompt reply stays blocked at t=0, confirms working on +250ms poll, and cancels +750ms follow-up',
        () {
          fakeAsync((async) {
            final (:controller, :aux) = _blockedSession(async);
            expect(controller.isActiveTabBlocked, isTrue);
            final pollsBefore = aux.fetchStateCalls;

            var notifications = 0;
            controller.addListener(() => notifications += 1);

            aux.state = _blockedState(status: _workingT1);
            controller.notifyBlockedReplySent();
            expect((controller.isActiveTabBlocked, controller.activeTab?.status, notifications), (true, _blockedT1, 0));

            _tick(async, 249);
            expect((aux.fetchStateCalls, controller.isActiveTabBlocked), (pollsBefore, true));

            _tick(async, 1);
            expect(aux.fetchStateCalls, pollsBefore + 1);
            expect(controller.isActiveTabBlocked, isFalse);
            expect(controller.activeTab?.status, _workingT1);
            expect(notifications, 1);

            _tick(async, 1000);
            expect(aux.fetchStateCalls, pollsBefore + 1);
          });
        },
      );

      test('slow unblock stays blocked on +250ms poll and unblocks cleanly on +750ms follow-up', () {
        fakeAsync((async) {
          final (:controller, :aux) = _blockedSession(async);
          final pollsBefore = aux.fetchStateCalls;

          controller.notifyBlockedReplySent();

          _tick(async, 250);
          expect(aux.fetchStateCalls, pollsBefore + 1);
          expect(controller.isActiveTabBlocked, isTrue);
          expect(controller.activeTab?.status, _blockedT1);

          aux.state = _blockedState(status: _workingT1);
          _tick(async, 500);
          expect(aux.fetchStateCalls, pollsBefore + 2);
          expect(controller.isActiveTabBlocked, isFalse);
          expect(controller.activeTab?.status, _workingT1);
        });
      });

      test(
        'multi-question prompt stays blocked across Q1 (same since) and Q2 (newer since), resets timers on rapid replies, and unblocks on final answer',
        () {
          fakeAsync((async) {
            final (:controller, :aux) = _blockedSession(async);
            final pollsBefore = aux.fetchStateCalls;
            var everUnblocked = false;
            controller.addListener(() {
              if (!controller.isActiveTabBlocked) everUnblocked = true;
            });

            // Q1 at t=0: stays blocked with same `since`.
            controller.notifyBlockedReplySent();
            _tick(async, 250);
            expect((aux.fetchStateCalls, controller.isActiveTabBlocked, everUnblocked), (pollsBefore + 1, true, false));

            // Q2 at t=400ms cancels Q1's +750ms follow-up and schedules fresh polls.
            async.elapse(const Duration(milliseconds: 150));
            aux.state = _blockedState(status: _blockedT1Newer);
            controller.notifyBlockedReplySent();

            _tick(async, 250);
            expect(aux.fetchStateCalls, pollsBefore + 2);
            expect(controller.activeTab?.status, _blockedT1Newer);
            expect(everUnblocked, isFalse);

            // At t=750ms (Q1's canceled follow-up): no poll.
            _tick(async, 100);
            expect(aux.fetchStateCalls, pollsBefore + 2);

            // Final answer at t=800ms -> unblocks at +250ms, no further polls.
            async.elapse(const Duration(milliseconds: 50));
            aux.state = _blockedState(status: _workingT1);
            controller.notifyBlockedReplySent();
            expect(controller.isActiveTabBlocked, isTrue);

            _tick(async, 250);
            expect((aux.fetchStateCalls, controller.isActiveTabBlocked, controller.activeTab?.status), (pollsBefore + 3, false, _workingT1));

            _tick(async, 2000);
            expect(aux.fetchStateCalls, pollsBefore + 3);
          });
        },
      );

      test(
        'is a no-op when tab is not blocked and deduplicates or ignores non-positive reply-poll delays',
        () {
          fakeAsync((async) {
            final (:controller, :aux) = _blockedSession(
              async,
              status: _workingT1,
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
            final pollsBefore = aux.fetchStateCalls;

            controller.notifyBlockedReplySent();
            _tick(async, 2000);
            expect(aux.fetchStateCalls, pollsBefore);

            aux.state = _blockedState();
            controller.refreshState();
            async.flushMicrotasks();
            final pollsWhileBlocked = aux.fetchStateCalls;

            controller.notifyBlockedReplySent();
            _tick(async, 2000);
            expect(aux.fetchStateCalls, pollsWhileBlocked + 1);
          });
        },
      );

      for (final cancelCase in [
        (name: 'disconnect', autoDispose: true, cancel: (TerminalSessionController c) => unawaited(c.disconnect())),
        (name: 'dispose', autoDispose: false, cancel: (TerminalSessionController c) => c.dispose()),
        (name: 'tab switch', autoDispose: true, cancel: (TerminalSessionController c) => unawaited(c.selectTab('t2'))),
      ]) {
        test('${cancelCase.name} cancels pending reply-poll timers', () {
          fakeAsync((async) {
            final (:controller, :aux) = _blockedSession(async, autoDispose: cancelCase.autoDispose);
            final pollsBefore = aux.fetchStateCalls;
            controller.notifyBlockedReplySent();
            cancelCase.cancel(controller);
            async.flushMicrotasks();
            _tick(async, 2000);
            expect(aux.fetchStateCalls, pollsBefore);
          });
        });
      }

      test('keeps expectedBlockedTabId intact on reply until live TermState confirms', () {
        fakeAsync((async) {
          final firstPoll = Completer<TermState?>();
          var usedFirst = false;
          final aux = ControllableAuxSession(
            onFetchState: () {
              if (!usedFirst) {
                usedFirst = true;
                return firstPoll.future;
              }
              return _blockedState(status: _workingT1);
            },
          );
          final (:controller, aux: _) = _blockedSession(async, aux: aux, connect: false);

          controller.expectBlockedTab('t1');
          unawaited(controller.connect());
          async.flushMicrotasks();
          expect((controller.isActiveTabBlocked, controller.isExpectedBlockedTab), (true, true));

          controller.notifyBlockedReplySent();
          expect((controller.isActiveTabBlocked, controller.isExpectedBlockedTab), (true, true));

          _tick(async, 250);
          expect(aux.fetchStateCalls, 1);

          firstPoll.complete(_blockedState());
          async.flushMicrotasks();
          expect(aux.fetchStateCalls, 2);
          expect((controller.isExpectedBlockedTab, controller.isActiveTabBlocked, controller.activeTab?.status), (false, false, _workingT1));
        });
      });
    });

    group('TerminalBlockedKeypad reply poll key matrix', () {
      Future<({TerminalSessionController controller, ControllableAuxSession aux})> pumpKeypad(
        WidgetTester tester, {
        VoidCallback? onDismiss,
      }) async {
        final aux = ControllableAuxSession(state: _blockedState());
        final controller = await connectTerminalController(
          hostName: 'laptop',
          session: aux,
          pollingPolicy: _quietPolling,
          waitInitialPoll: false,
        );
        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);
        await tester.pump();
        expect(controller.isActiveTabBlocked, isTrue);

        await pumpTerminalApp(
          tester,
          TerminalBlockedKeypad(
            controller: controller,
            focusNode: focusNode,
            palette: AppPalette.catppuccin,
            brightness: Brightness.dark,
            safePadding: EdgeInsets.zero,
            onDismiss: onDismiss ?? () {},
          ),
          viewportSize: const Size(390, 844),
        );
        return (controller: controller, aux: aux);
      }

      testWidgets(
        'Tab, Space, Up, Down, Show keyboard, and Standard keys do NOT trigger fast reply poll',
        (tester) async {
          var dismissed = 0;
          final env = await pumpKeypad(tester, onDismiss: () => dismissed += 1);
          final pollsBefore = env.aux.fetchStateCalls;

          for (final finder in [
            find.text('Tab'), find.text('Space'),
            find.byIcon(Icons.keyboard_arrow_up_rounded),
            find.byIcon(Icons.keyboard_arrow_down_rounded),
            find.byKey(keyboardBarShowKeyboardKey),
            find.byKey(keyboardBarExitBlockedKey),
          ]) {
            await tester.tap(finder);
            await tester.pump(const Duration(seconds: 1));
            expect(env.aux.fetchStateCalls, pollsBefore, reason: '$finder must not trigger reply poll');
            expect(env.controller.isActiveTabBlocked, isTrue);
          }
          expect(dismissed, 1);
        },
      );

      for (final entry in <({String name, Finder finder, String expectedByte})>[
        for (final ch in const ['1', '2', '3', '4', '5', 'y', 'n'])
          (name: ch, finder: find.text(ch), expectedByte: ch),
        (name: 'Esc', finder: find.text('Esc'), expectedByte: '\x1b'),
        (name: 'Enter', finder: find.byKey(keyboardBarBlockedEnterKey), expectedByte: '\r'),
      ]) {
        testWidgets('${entry.name} sends input, stays blocked at t=0, and unblocks on +250ms poll', (tester) async {
          final env = await pumpKeypad(tester);
          final pollsBefore = env.aux.fetchStateCalls;
          env.aux.state = _blockedState(status: _workingT1);
          await tester.tap(entry.finder);
          await tester.pump();
          expect(env.aux.sent.map(String.fromCharCodes), [entry.expectedByte]);
          expect((env.controller.isActiveTabBlocked, env.aux.fetchStateCalls), (true, pollsBefore));
          await tester.pump(const Duration(milliseconds: 250));
          expect((env.aux.fetchStateCalls, env.controller.isActiveTabBlocked, env.controller.activeTab?.status), (pollsBefore + 1, false, _workingT1));
        });
      }
    });

    group('TerminalPage & AppShell blocked reply poll integration', () {
      Future<({TerminalWorkspaceController workspace, ControllableAuxSession aux})>
      pumpLaptopPage(
        WidgetTester tester, {
        Size viewportSize = const Size(390, 844),
        ValueNotifier<List<BlockedAgentTarget>>? blockedTargets,
      }) async {
        final aux = ControllableAuxSession(state: _blockedState());
        final (:workspace, controller: _, themeController: _) = await pumpTerminalPage(
          tester,
          session: aux,
          hostName: 'laptop',
          viewportSize: viewportSize,
          deps: blockedTargets != null
              ? TerminalPageDeps(blockedTargets: blockedTargets, onSelectBlockedTarget: (_) {})
              : const TerminalPageDeps(),
        );
        return (workspace: workspace, aux: aux);
      }

      testWidgets(
        'tapping y on TerminalBlockedKeypad collapses keypad on +250ms confirmation and shows timed post-unblock Next blocked pill',
        (tester) async {
          final blockedTargets = ValueNotifier<List<BlockedAgentTarget>>(const [
            BlockedAgentTarget(
              nodeName: 'laptop',
              tab: 't2',
              title: 'run-migrations',
              since: '2026-12-11T10:01:00Z',
            ),
          ]);
          addTearDown(blockedTargets.dispose);
          final (:workspace, :aux) = await pumpLaptopPage(
            tester,
            viewportSize: const Size(360, 800),
            blockedTargets: blockedTargets,
          );

          expect(_keypadFinder, findsOneWidget);
          expect(_pillFinder, findsOneWidget);

          aux.state = _blockedState(status: _workingT1);
          await tester.tap(find.text('y'));
          await tester.pump();
          expect(_keypadFinder, findsOneWidget);
          expect(workspace.activeSession!.isActiveTabBlocked, isTrue);

          await tester.pump(const Duration(milliseconds: 250));
          await pumpTransition(tester);
          expect(_keypadFinder, findsNothing);
          expect(_pillFinder, findsOneWidget);
          expect(workspace.activeSession!.isActiveTabBlocked, isFalse);

          await tester.pump(const Duration(seconds: 9));
          expect(_pillFinder, findsOneWidget);
          await tester.pump(const Duration(seconds: 1));
          await tester.pump();
          expect(_pillFinder, findsNothing);
        },
      );

      testWidgets(
        'multi-question prompt keeps TerminalBlockedKeypad visible until final answer confirms working',
        (tester) async {
          final (:workspace, :aux) = await pumpLaptopPage(tester);

          expect(_keypadFinder, findsOneWidget);
          await tester.tap(find.text('1'));
          await tester.pump();
          await tester.pump(const Duration(milliseconds: 250));
          expect(_keypadFinder, findsOneWidget);
          expect(workspace.activeSession!.isActiveTabBlocked, isTrue);

          aux.state = _blockedState(status: _workingT1);
          await tester.tap(find.text('2'));
          await tester.pump();
          expect(_keypadFinder, findsOneWidget);

          await tester.pump(const Duration(milliseconds: 250));
          await pumpTransition(tester);
          expect(_keypadFinder, findsNothing);
          expect(workspace.activeSession!.isActiveTabBlocked, isFalse);
        },
      );

      testWidgets(
        'sending compose text on a blocked tab triggers fast poll and unblocks once live state confirms working',
        (tester) async {
          final (:workspace, :aux) = await pumpLaptopPage(tester);

          await tester.tap(find.byTooltip('Input line'));
          await tester.pump();
          expect(find.byType(TextField), findsOneWidget);

          aux.state = _blockedState(status: _workingT1);
          await tester.enterText(find.byType(TextField), 'proceed');
          await tester.pump();
          await tester.tap(find.byTooltip('Send'));
          await tester.pump();
          expect(workspace.activeSession!.isActiveTabBlocked, isTrue);

          // At +250ms delayed Enter (120ms) fired, reply poll (+370ms) has not.
          await tester.pump(const Duration(milliseconds: 250));
          await tester.pump();
          expect(workspace.activeSession!.isActiveTabBlocked, isTrue);

          await tester.pump(const Duration(milliseconds: 120));
          await tester.pump();
          expect(workspace.activeSession!.isActiveTabBlocked, isFalse);
          expect(workspace.activeSession!.activeTab?.status?.state, AgentState.working);
        },
      );

      testWidgets(
        'tapping Enter on TerminalBlockedKeypad in AppShell collapses keypad and updates RoomController on +250ms confirmation',
        (tester) async {
          setTestViewport(tester, const Size(800, 1400));

          const blockedStatus = AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.permission,
            since: '2026-12-11T11:50:00Z',
          );
          final auxSession = ControllableAuxSession(
            state: _herdr(const [
              TerminalTab(id: 'p-blk', title: 'approve-pr', app: 'claude', active: true, status: blockedStatus),
            ]),
          );
          final terminalRepo = FakeTerminalRepository.immediate(auxSession);
          final workspace = TerminalWorkspaceController(terminalRepo);
          addTearDown(workspace.dispose);
          final roomController = RoomController(
            InMemoryRoomRepository(paired: true),
            FakeRoomClient(
              info: const RoomInfo(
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
                        status: blockedStatus,
                        since: '2026-12-11T11:50:00Z',
                      ),
                    ],
                  ),
                ],
              ),
            ),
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

          await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
          await settleAppShell(tester, frames: 10);
          await tester.tap(find.text('approve-pr'));
          await settleAppShell(tester, frames: 15);

          AgentState roomAgentState() => roomController.room!.nodes.single.agents.single.status.state;
          expect(find.byType(TerminalPage), findsOneWidget);
          expect(_keypadFinder, findsOneWidget);
          expect(roomAgentState(), AgentState.blocked);

          auxSession.state = _herdr(const [
            TerminalTab(
              id: 'p-blk',
              title: 'approve-pr',
              app: 'claude',
              active: true,
              status: AgentStatus(state: AgentState.working, since: '2026-12-11T11:51:00Z'),
            ),
          ]);
          await tester.tap(find.byKey(keyboardBarBlockedEnterKey));
          await tester.pump();
          expect(_keypadFinder, findsOneWidget);
          expect(roomAgentState(), AgentState.blocked);

          await tester.pump(const Duration(milliseconds: 250));
          await pumpTransition(tester);
          expect(_keypadFinder, findsNothing);
          expect(roomAgentState(), AgentState.working);
        },
      );
    });
  });

  group('next blocked pill', () {
    const defaultTargets = <BlockedAgentTarget>[
      BlockedAgentTarget(nodeName: 'laptop', tab: 't2', title: 'run-migrations', since: '2026-12-10T10:01:00Z'),
      BlockedAgentTarget(nodeName: 'server', tab: 's1', title: 'deploy-prod', since: '2026-12-10T10:02:00Z'),
    ];

    Future<({
      TerminalWorkspaceController workspace,
      ControllableAuxSession laptopAux,
      ControllableAuxSession serverAux,
      ValueNotifier<List<BlockedAgentTarget>> blockedTargets,
      List<BlockedAgentTarget> selected,
    })> pumpBlockedPillPage(
      WidgetTester tester, {
      Duration? pillDuration,
      Brightness brightness = Brightness.dark,
      double viewInsetsBottom = 0,
      ValueListenable<double>? viewInsetsBottomListenable,
      bool? inputLineMode,
      List<BlockedAgentTarget> initialTargets = defaultTargets,
    }) async {
      final laptopAux = ControllableAuxSession(
        state: _herdr(const [
          TerminalTab(id: 't1', title: 'approve-pr', active: true, status: _blockedStatus),
          TerminalTab(id: 't2', title: 'run-migrations', status: _blockedStatus),
        ]),
      );
      final serverAux = ControllableAuxSession(
        state: _herdr(const [TerminalTab(id: 's1', title: 'deploy-prod', active: true, status: _blockedStatus)]),
      );
      final blockedTargets = ValueNotifier<List<BlockedAgentTarget>>(initialTargets);
      addTearDown(blockedTargets.dispose);
      final selected = <BlockedAgentTarget>[];

      final harness = await pumpTerminalPage(
        tester,
        repository: FakeTerminalRepository.mapped({'laptop': laptopAux, 'server': serverAux}, byName: true),
        host: buildHost('room-node-laptop', name: 'laptop'),
        inputLineMode: inputLineMode,
        viewportSize: const Size(360, 800),
        deps: TerminalPageDeps(
          blockedTargets: blockedTargets,
          onSelectBlockedTarget: selected.add,
          nextBlockedPillDuration: pillDuration ?? const Duration(seconds: 10),
        ),
        wrapApp: (page) {
          Widget mq(double b) => MediaQuery(
            data: MediaQueryData(size: const Size(360, 800), viewInsets: EdgeInsets.only(bottom: b)),
            child: page,
          );
          return MaterialApp(
            theme: ThemeData(brightness: brightness),
            home: viewInsetsBottomListenable != null
                ? ValueListenableBuilder<double>(valueListenable: viewInsetsBottomListenable, builder: (_, b, _) => mq(b))
                : mq(viewInsetsBottom),
          );
        },
      );
      return (workspace: harness.workspace, laptopAux: laptopAux, serverAux: serverAux, blockedTargets: blockedTargets, selected: selected);
    }

    Future<void> refreshTabs(
      WidgetTester tester,
      TerminalWorkspaceController workspace,
      ControllableAuxSession aux,
      List<TerminalTab> tabs,
    ) async {
      aux.state = _herdr(tabs);
      workspace.activeSession!.refreshState();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
    }

    Future<void> setActiveTabState(
      WidgetTester tester,
      TerminalWorkspaceController workspace,
      ControllableAuxSession aux, {
      AgentState nextState = AgentState.working,
    }) => refreshTabs(tester, workspace, aux, [
      TerminalTab(id: 't1', title: 'approve-pr', active: true, status: AgentStatus(state: nextState)),
      const TerminalTab(id: 't2', title: 'run-migrations', status: _blockedStatus),
    ]);

    group('Unified floating Next blocked pill while active tab is blocked', () {
      testWidgets(
        'hidden when blockedTargets is empty; floats above fixed-height '
        'TerminalBlockedKeypad without changing keypad height when non-empty',
        (tester) async {
          final env = await pumpBlockedPillPage(tester, initialTargets: const []);

          expect(_keypadFinder, findsOneWidget);
          expect(_pillFinder, findsNothing);
          final heightWithoutPill = tester.getSize(find.byType(TerminalKeyboardBar)).height;

          const nextTarget = BlockedAgentTarget(nodeName: 'laptop', tab: 't2', title: 'run-migrations');
          env.blockedTargets.value = const [nextTarget];
          await tester.pump();

          expect(_keypadFinder, findsOneWidget);
          expect(_pillFinder, findsOneWidget);
          expect(find.text('run-migrations'), findsOneWidget);
          expect(tester.getSize(find.byType(TerminalKeyboardBar)).height, heightWithoutPill);
          expect(
            tester.getRect(_pillFinder).bottom,
            lessThanOrEqualTo(tester.getRect(find.byType(TerminalKeyboardBar)).top),
          );

          await tester.tap(find.byKey(terminalNextBlockedPillTapKey));
          await tester.pump();
          expect(env.selected, const [nextTarget]);
        },
      );

      testWidgets('stays visible past 10s (no auto-dismiss while blocked)', (tester) async {
        await pumpBlockedPillPage(tester);
        expect(_keypadFinder, findsOneWidget);
        expect(_pillFinder, findsOneWidget);
        await tester.pump(const Duration(seconds: 15));
        expect(_pillFinder, findsOneWidget);
      });

      testWidgets(
        'dismissing with × hides pill for current blocked tab only and resets '
        'on tab switch or unblock',
        (tester) async {
          final env = await pumpBlockedPillPage(tester);
          expect(_pillFinder, findsOneWidget);

          await tester.tap(find.byKey(terminalNextBlockedPillDismissKey));
          await tester.pump();
          expect(_pillFinder, findsNothing);
          expect(env.selected, isEmpty);

          await refreshTabs(tester, env.workspace, env.laptopAux, const [
            TerminalTab(id: 't1', title: 'approve-pr', status: _blockedStatus),
            TerminalTab(id: 't2', title: 'run-migrations', active: true, status: _blockedStatus),
          ]);
          expect(_pillFinder, findsOneWidget);

          await tester.tap(find.byKey(terminalNextBlockedPillDismissKey));
          await tester.pump();
          expect(_pillFinder, findsNothing);

          await refreshTabs(tester, env.workspace, env.laptopAux, const [
            TerminalTab(id: 't1', title: 'approve-pr', status: _blockedStatus),
            TerminalTab(id: 't2', title: 'run-migrations', active: true, status: _workingStatus),
          ]);
          expect(_pillFinder, findsOneWidget);
        },
      );

      testWidgets(
        'renders cleanly on 360px narrow screen with long cross-node labels in '
        'dark and light themes (while blocked and post-unblock)',
        (tester) async {
          const longTargets = [
            BlockedAgentTarget(
              nodeName: 'production-gpu-cluster-east-01',
              tab: 't-long',
              title: 'refactor-authentication-middleware-and-migrations',
            ),
            BlockedAgentTarget(nodeName: 'laptop', tab: 't-other', title: 'fix-tests'),
          ];

          for (final brightness in Brightness.values) {
            final env = await pumpBlockedPillPage(
              tester,
              brightness: brightness,
              initialTargets: longTargets,
            );
            expect(_pillFinder, findsOneWidget);
            expect(_pillText('2'), findsOneWidget);
            expect(tester.takeException(), isNull);

            await setActiveTabState(tester, env.workspace, env.laptopAux);
            expect(_pillFinder, findsOneWidget);
            expect(tester.takeException(), isNull);
          }
        },
      );
    });

    group('Post-unblock Next blocked pill in TerminalPage', () {
      testWidgets(
        'remains visible in same spot when active blocked tab unblocks, updates '
        'dynamically, and tapping jumps and dismisses',
        (tester) async {
          final env = await pumpBlockedPillPage(tester);
          expect(_keypadFinder, findsOneWidget);
          expect(_pillFinder, findsOneWidget);

          await tester.tap(find.text('y'));
          await tester.pump();
          await setActiveTabState(tester, env.workspace, env.laptopAux);

          expect(_keypadFinder, findsNothing);
          expect(_pillFinder, findsOneWidget);
          expect(find.text('run-migrations'), findsOneWidget);
          expect(_pillText('2'), findsOneWidget);

          env.blockedTargets.value = const [
            BlockedAgentTarget(nodeName: 'server', tab: 's1', title: 'deploy-prod'),
          ];
          await tester.pump();
          expect(_pillFinder, findsOneWidget);
          expect(find.text('server'), findsOneWidget);
          expect(_pillText('2'), findsNothing);

          await tester.tap(find.byKey(terminalNextBlockedPillTapKey));
          await tester.pump();
          expect(env.selected, hasLength(1));
          expect((env.selected.single.nodeName, env.selected.single.tab), ('server', 's1'));
          expect(_pillFinder, findsNothing);
        },
      );

      testWidgets('auto-dismisses after default (10s) and configured timeouts', (tester) async {
        expect(const TerminalPageDeps().nextBlockedPillDuration, const Duration(seconds: 10));
        for (final entry in [(duration: null, waitSec: 9), (duration: const Duration(seconds: 3), waitSec: 2)]) {
          final env = await pumpBlockedPillPage(tester, pillDuration: entry.duration);
          await setActiveTabState(tester, env.workspace, env.laptopAux);
          expect(_pillFinder, findsOneWidget);
          await tester.pump(Duration(seconds: entry.waitSec));
          expect(_pillFinder, findsOneWidget);
          await tester.pump(const Duration(seconds: 1));
          await tester.pump();
          expect(_pillFinder, findsNothing);
        }
      });

      testWidgets('dismisses on dismiss button tap, compose bar typing, and soft keyboard open', (tester) async {
        // 1) Dismiss button tap.
        final env1 = await pumpBlockedPillPage(tester);
        await setActiveTabState(tester, env1.workspace, env1.laptopAux);
        expect(_pillFinder, findsOneWidget);
        await tester.tap(find.byKey(terminalNextBlockedPillDismissKey));
        await tester.pump();
        expect(_pillFinder, findsNothing);
        expect(env1.selected, isEmpty);

        // 2) Compose bar typing.
        final env2 = await pumpBlockedPillPage(tester, inputLineMode: true);
        await setActiveTabState(tester, env2.workspace, env2.laptopAux);
        expect(_pillFinder, findsOneWidget);
        await tester.enterText(find.byType(TextField), 'git status');
        await tester.pump();
        expect(_pillFinder, findsNothing);

        // 3) Soft keyboard opens (and closing does not resurrect pill).
        final insets = ValueNotifier<double>(0);
        addTearDown(insets.dispose);
        final env3 = await pumpBlockedPillPage(
          tester,
          viewInsetsBottomListenable: insets,
          initialTargets: const [BlockedAgentTarget(nodeName: 'server', tab: 's1', title: 'deploy')],
        );
        await setActiveTabState(tester, env3.workspace, env3.laptopAux);
        expect(_pillFinder, findsOneWidget);
        insets.value = 300;
        await tester.pump();
        expect(_pillFinder, findsNothing);
        insets.value = 0;
        await tester.pump();
        expect(_pillFinder, findsNothing);
      });

      testWidgets(
        'dismisses when blocked queue empties and transitions cleanly back to '
        'while-blocked pill when tab re-blocks',
        (tester) async {
          final env = await pumpBlockedPillPage(tester, pillDuration: const Duration(seconds: 3));
          await setActiveTabState(tester, env.workspace, env.laptopAux);
          expect(_pillFinder, findsOneWidget);

          env.blockedTargets.value = const [];
          await tester.pump();
          expect(_pillFinder, findsNothing);

          env.blockedTargets.value = const [
            BlockedAgentTarget(nodeName: 'server', tab: 's1', title: 'deploy'),
          ];
          await setActiveTabState(tester, env.workspace, env.laptopAux, nextState: AgentState.blocked);
          expect(_pillFinder, findsOneWidget);

          await tester.pump(const Duration(seconds: 5));
          expect(_pillFinder, findsOneWidget);
        },
      );

      testWidgets(
        'does NOT appear when switching away from a blocked tab or session '
        'to a non-blocked tab without unblocking it',
        (tester) async {
          final env = await pumpBlockedPillPage(tester);
          expect(_keypadFinder, findsOneWidget);

          await refreshTabs(tester, env.workspace, env.laptopAux, const [
            TerminalTab(id: 't1', title: 'approve-pr', status: _blockedStatus),
            TerminalTab(id: 't3', title: 'other-working-tab', active: true, status: _workingStatus),
          ]);
          expect(_pillFinder, findsNothing);

          await refreshTabs(tester, env.workspace, env.laptopAux, const [
            TerminalTab(id: 't1', title: 'approve-pr', active: true, status: _blockedStatus),
          ]);

          env.serverAux.state = _herdr(const [
            TerminalTab(id: 's-work', title: 'working-on-server', active: true, status: _workingStatus),
          ]);
          env.workspace.open(buildHost('room-node-server', name: 'server'));
          await tester.pump();
          await tester.pump(const Duration(milliseconds: 300));
          expect(_pillFinder, findsNothing);
        },
      );

      testWidgets(
        'co-visible with TerminalScrollToBottomButton on 360px viewport '
        'without overflow or overlap',
        (tester) async {
          final env = await pumpBlockedPillPage(tester);

          final lines = StringBuffer();
          for (var i = 0; i < 120; i++) {
            lines.write('output line $i\r\n');
          }
          env.laptopAux.emitStdout(lines.toString());
          await tester.pump();
          await tester.pump(const Duration(milliseconds: 50));

          final scrollable = find.descendant(
            of: find.byType(VtTerminalView),
            matching: find.byType(Scrollable),
          );
          final position = tester.state<ScrollableState>(scrollable).position;
          expect(position.maxScrollExtent, greaterThan(120));
          position.jumpTo(position.maxScrollExtent - 200);
          await pumpTransition(tester);

          env.blockedTargets.value = const [
            BlockedAgentTarget(
              nodeName: 'production-gpu-cluster-east-01',
              tab: 's1',
              title: 'refactor-authentication-middleware-and-migrations',
            ),
          ];
          await setActiveTabState(tester, env.workspace, env.laptopAux);
          await pumpTransition(tester);

          final scrollButtonFinder = find.byKey(TerminalScrollToBottomButton.buttonKey);
          expect(_pillFinder, findsOneWidget);
          expect(scrollButtonFinder, findsOneWidget);
          expect(
            tester.widget<TerminalScrollToBottomButton>(find.byType(TerminalScrollToBottomButton)).visible,
            isTrue,
          );

          final pillRect = tester.getRect(_pillFinder);
          final scrollRect = tester.getRect(scrollButtonFinder);
          expect(pillRect.overlaps(scrollRect), isFalse);
          expect(pillRect.right, lessThanOrEqualTo(scrollRect.left));
          expect(tester.takeException(), isNull);
        },
      );
    });
  });

  group('blocked keypad readiness', () {
    group('TerminalSessionController.isBlockedKeypadReady & keypad gate', () {
      Future<void> tap1AndConfirmUnblock(
        WidgetTester tester,
        TerminalSessionController controller,
        ControllableAuxSession aux,
      ) async {
        aux.state = _twoTabState(
          activeId: 'tab-2',
          tab2Status: const AgentStatus(state: AgentState.working),
        );
        await tester.tap(find.text('1'));
        await tester.pump();
        expect(aux.sent.map(String.fromCharCodes), ['1']);
        expect(controller.isActiveTabBlocked, isTrue);

        await tester.pump(const Duration(milliseconds: 250));
        await pumpTransition(tester);
        expect(controller.isActiveTabBlocked, isFalse);
      }

      testWidgets(
        'cold start: keypad renders dimmed/disabled while disconnected or connecting, ignores input taps without unblocking, and enables after initial redraw',
        (tester) async {
          final connectGate = Completer<ControllableAuxSession>();
          final aux = ControllableAuxSession(
            state: _twoTabState(activeId: 'tab-2'),
            initialTabAccepted: true,
          );
          final controller = TerminalSessionController(
            host: buildHost('gpu'),
            repository: FakeTerminalRepository.callback((_, _, _) => connectGate.future),
            pollingPolicy: _quietPolling,
            switchRedrawGrace: const Duration(seconds: 10),
          );
          addTearDown(controller.dispose);

          controller.expectBlockedTab('tab-2');
          controller.beginTabSwitch('tab-2', title: 'claude', previewSnippet: 'Allow Bash(rm -rf build)? [1/2]');
          unawaited(controller.connect());

          final focusNode = await _pumpKeyboardBar(tester, controller);
          expect((controller.isConnected, controller.isSessionAlive, controller.isBlockedKeypadReady), (false, false, false));
          expect(_keypadFinder, findsOneWidget);
          expect(_keypadOpacities(tester), everyElement(lessThan(1.0)));

          for (final finder in [
            find.text('1'), find.text('y'), find.text('Esc'), find.text('Tab'), find.text('Space'),
            find.byIcon(Icons.keyboard_arrow_up_rounded),
            find.byIcon(Icons.keyboard_arrow_down_rounded),
            find.byKey(keyboardBarBlockedEnterKey),
          ]) {
            await tester.tap(finder);
            await tester.pump();
          }
          await tester.longPress(find.text('Tab'));
          await tester.pump();
          expect(aux.sent, isEmpty);
          expect((controller.isActiveTabBlocked, controller.isExpectedBlockedTab), (true, true));

          // Chrome button ("Show keyboard") stays interactive while disabled.
          await tester.tap(find.byKey(keyboardBarShowKeyboardKey));
          await tester.pump();
          expect(focusNode.hasFocus, isTrue);
          focusNode.unfocus();
          await tester.pump();

          connectGate.complete(aux);
          await tester.pump();
          await tester.pump();
          expect((controller.isConnected, controller.isSessionAlive, controller.isSwitchingTab, controller.isBlockedKeypadReady), (true, true, true, false));

          await tester.tap(find.text('1'));
          await tester.pump();
          expect((aux.sent.isEmpty, controller.isActiveTabBlocked), (true, true));

          aux.emitStdout('Allow Bash(rm -rf build)?');
          await pumpTransition(tester);
          expect((controller.isSwitchingTab, controller.isBlockedKeypadReady), (false, true));
          expect(_keypadOpacities(tester), everyElement(1.0));

          await tap1AndConfirmUnblock(tester, controller, aux);
          expect(_keypadFinder, findsNothing);
        },
      );

      testWidgets(
        'warm resume cross-tab jump: keypad stays disabled while selectTab and redraw are in flight, preventing input into the previous tab',
        (tester) async {
          final selectGate = Completer<void>();
          final aux = ControllableAuxSession(
            state: _twoTabState(activeId: 'tab-1'),
            selectGate: selectGate,
          );
          final controller = await connectTerminalController(
            hostName: 'laptop',
            session: aux,
            pollingPolicy: _quietPolling,
            switchRedrawGrace: const Duration(seconds: 10),
            switchResetGrace: const Duration(seconds: 10),
            waitInitialPoll: false,
          );

          await _pumpKeyboardBar(tester, controller);
          expect((controller.activeTab?.id, controller.isActiveTabBlocked), ('tab-1', false));

          controller.beginTabSwitch('tab-2', title: 'claude');
          controller.expectBlockedTab('tab-2');
          final selectFuture = controller.selectTab('tab-2');
          await pumpTransition(tester);

          expect(
            (controller.isConnected, controller.isSessionAlive, controller.isSwitchingTab, controller.hasInFlightTabActions, controller.isBlockedKeypadReady),
            (true, true, true, true, false),
          );
          expect(_keypadFinder, findsOneWidget);
          expect(_keypadOpacities(tester), everyElement(lessThan(1.0)));

          for (final finder in [find.text('1'), find.text('Esc'), find.byKey(keyboardBarBlockedEnterKey)]) {
            await tester.tap(finder);
            await tester.pump();
          }
          expect((aux.sent.isEmpty, controller.isActiveTabBlocked), (true, true));

          selectGate.complete();
          expect(await selectFuture, isTrue);
          await tester.pump();
          expect((controller.hasInFlightTabActions, controller.isSwitchingTab, controller.isBlockedKeypadReady), (false, true, false));

          await tester.tap(find.text('1'));
          await tester.pump();
          expect(aux.sent, isEmpty);

          aux.emitStdout('${terminalSwitchResetMarker}Allow tool?');
          await pumpTransition(tester);
          expect((controller.isSwitchingTab, controller.isBlockedKeypadReady), (false, true));
          expect(_keypadOpacities(tester), everyElement(1.0));

          await tap1AndConfirmUnblock(tester, controller, aux);
          expect(controller.activeTab?.status?.state, AgentState.working);
        },
      );

      test(
        'isBlockedKeypadReady tracks hasInFlightTabActions even when isSwitchingTab is false and notifies listeners on both edges',
        () async {
          final aux = ControllableAuxSession(
            state: _twoTabState(activeId: 'tab-2'),
            holdTabActions: true,
          );
          final controller = await connectTerminalController(
            hostName: 'laptop',
            session: aux,
            pollingPolicy: _quietPolling,
          );
          expect((controller.isConnected, controller.isSessionAlive, controller.isSwitchingTab, controller.hasInFlightTabActions, controller.isBlockedKeypadReady), (true, true, false, false, true));

          final readySnapshots = <bool>[];
          controller.addListener(() => readySnapshots.add(controller.isBlockedKeypadReady));

          final selectFuture = controller.selectTab('tab-2');
          expect((controller.isSwitchingTab, controller.hasInFlightTabActions, controller.isBlockedKeypadReady), (false, true, false));
          expect(readySnapshots, contains(false));

          readySnapshots.clear();
          aux.pendingTabActions.single.complete(_twoTabState(activeId: 'tab-2'));
          expect(await selectFuture, isTrue);
          expect((controller.hasInFlightTabActions, controller.isBlockedKeypadReady), (false, true));
          expect(readySnapshots, contains(true));
        },
      );

      test(
        'isBlockedKeypadReady is false when session dies and true on a live connected session with degraded ctrl',
        () async {
          final aux = ControllableAuxSession(
            state: _twoTabState(activeId: 'tab-2'),
            failFetchState: true,
          );
          final controller = await connectTerminalController(
            hostName: 'degraded-node',
            session: aux,
            pollingPolicy: _quietPolling,
            snapshotAgents: const [
              RoomAgent(tab: 'tab-2', title: 'claude', status: AgentStatus(state: AgentState.blocked)),
            ],
          );

          expect((controller.isConnected, controller.isSessionAlive, controller.isCtrlDegraded, controller.isUsingSnapshotTabs, controller.isBlockedKeypadReady), (true, true, true, true, true));

          aux.alive = false;
          expect((controller.isSessionAlive, controller.isBlockedKeypadReady), (false, false));
        },
      );

      testWidgets(
        'disabling keypad mid-hold cancels repeating arrow and Tab long-press timers',
        (tester) async {
          final aux = ControllableAuxSession(
            state: _twoTabState(activeId: 'tab-2'),
            holdTabActions: true,
          );
          final controller = await connectTerminalController(
            hostName: 'hold-node',
            session: aux,
            pollingPolicy: _quietPolling,
            waitInitialPoll: false,
          );

          await _pumpKeyboardBar(tester, controller, viewportSize: null);
          expect(controller.isBlockedKeypadReady, isTrue);

          // 1. Hold repeating arrow-up until repeat fires, then disable mid-hold.
          final upGesture = await tester.startGesture(
            tester.getCenter(find.byIcon(Icons.keyboard_arrow_up_rounded)),
          );
          await tester.pump(terminalKeyboardRepeatInitialDelay + const Duration(milliseconds: 10));
          final sentBeforeDisable = aux.sent.length;
          expect(sentBeforeDisable, greaterThan(0));

          final select1 = controller.selectTab('tab-2');
          await tester.pump();
          expect(controller.isBlockedKeypadReady, isFalse);

          await tester.pump(terminalKeyboardRepeatInterval * 5);
          await upGesture.up();
          await tester.pump(terminalKeyboardRepeatInterval * 5);
          expect(aux.sent.length, sentBeforeDisable);

          aux.pendingTabActions.single.complete(_twoTabState(activeId: 'tab-2'));
          expect(await select1, isTrue);
          await tester.pump();
          expect(controller.isBlockedKeypadReady, isTrue);

          // 2. Long-press Tab, then disable before kLongPressTimeout.
          final tabGesture = await tester.startGesture(tester.getCenter(find.text('Tab')));
          await tester.pump(const Duration(milliseconds: 100));

          final select2 = controller.selectTab('tab-2');
          await tester.pump();
          expect(controller.isBlockedKeypadReady, isFalse);

          await tester.pump(kLongPressTimeout + const Duration(milliseconds: 50));
          await tabGesture.up();
          await tester.pump();
          expect(aux.sent.length, sentBeforeDisable);

          aux.pendingTabActions.last.complete(_twoTabState(activeId: 'tab-2'));
          expect(await select2, isTrue);
          await tester.pump();
        },
      );
    });
  });
}
