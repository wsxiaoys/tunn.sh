import 'dart:async';

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar_layout.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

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
    TerminalTab(
      id: 'tab-2',
      title: 'claude',
      active: activeId == 'tab-2',
      status: tab2Status,
    ),
  ],
);

Widget _buildKeyboardBarHarness(
  TerminalSessionController controller,
  FocusNode focusNode,
) {
  return MaterialApp(
    home: Scaffold(
      body: Focus(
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
    ),
  );
}

List<double> _keypadOpacities(WidgetTester tester) => tester
    .widgetList<AnimatedOpacity>(
      find.descendant(
        of: find.byKey(keyboardBarBlockedKeypadKey),
        matching: find.byType(AnimatedOpacity),
      ),
    )
    .map((w) => w.opacity)
    .toList();

void main() {
  group('TerminalSessionController.isBlockedKeypadReady & keypad gate', () {
    testWidgets(
      'cold start: keypad renders dimmed/disabled while disconnected or connecting, ignores input taps without unblocking, and enables after initial redraw',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final connectGate = Completer<ControllableAuxSession>();
        final aux = ControllableAuxSession(
          state: _twoTabState(activeId: 'tab-2'),
          initialTabAccepted: true,
        );
        final controller = TerminalSessionController(
          host: buildHost('gpu'),
          repository: FakeTerminalRepository.callback(
            (_, _, _) => connectGate.future,
          ),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
          switchRedrawGrace: const Duration(seconds: 10),
        );
        addTearDown(controller.dispose);
        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);

        // Speculative cold-start push entry: keypad is expected immediately,
        // before SSH connect finishes.
        controller.expectBlockedTab('tab-2');
        controller.beginTabSwitch(
          'tab-2',
          title: 'claude',
          previewSnippet: 'Allow Bash(rm -rf build)? [1/2]',
        );
        unawaited(controller.connect());

        await tester.pumpWidget(
          _buildKeyboardBarHarness(controller, focusNode),
        );
        await tester.pump();

        expect(controller.isConnected, isFalse);
        expect(controller.isSessionAlive, isFalse);
        expect(controller.isBlockedKeypadReady, isFalse);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(_keypadOpacities(tester), everyElement(lessThan(1.0)));

        // Tapping input keys while disconnected/connecting sends nothing and
        // does NOT optimistically unblock or hide the keypad.
        for (final finder in <Finder>[
          find.text('1'),
          find.text('y'),
          find.text('Esc'),
          find.text('Tab'),
          find.text('Space'),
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
        expect(controller.isActiveTabBlocked, isTrue);
        expect(controller.isExpectedBlockedTab, isTrue);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        // Chrome button ("Show keyboard") stays interactive while disabled.
        await tester.tap(find.byKey(keyboardBarShowKeyboardKey));
        await tester.pump();
        expect(focusNode.hasFocus, isTrue);
        focusNode.unfocus();
        await tester.pump();

        // Connect completes with TUNN_INITIAL_TAB accepted, arming initial
        // redraw wait: still not ready until first stdout arrives.
        connectGate.complete(aux);
        await tester.pump();
        await tester.pump();

        expect(controller.isConnected, isTrue);
        expect(controller.isSessionAlive, isTrue);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isBlockedKeypadReady, isFalse);

        await tester.tap(find.text('1'));
        await tester.pump();
        expect(aux.sent, isEmpty);
        expect(controller.isActiveTabBlocked, isTrue);

        // First stdout clears the initial redraw wait -> keypad becomes ready.
        aux.emitStdout('Allow Bash(rm -rf build)?');
        await tester.pumpAndSettle();

        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isBlockedKeypadReady, isTrue);
        expect(_keypadOpacities(tester), everyElement(1.0));

        // Tapping '1' now sends '1' and schedules a confirmed reply poll.
        aux.state = _twoTabState(
          activeId: 'tab-2',
          tab2Status: const AgentStatus(state: AgentState.working),
        );
        await tester.tap(find.text('1'));
        await tester.pump();

        expect(aux.sent.map(String.fromCharCodes), ['1']);
        expect(controller.isActiveTabBlocked, isTrue);

        // Once the fast reply poll confirms working, the keypad collapses.
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pumpAndSettle();

        expect(controller.isActiveTabBlocked, isFalse);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
      },
    );

    testWidgets(
      'warm resume cross-tab jump: keypad stays disabled while selectTab and redraw are in flight, preventing input into the previous tab',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final selectGate = Completer<void>();
        final aux = ControllableAuxSession(
          state: _twoTabState(activeId: 'tab-1'),
          selectGate: selectGate,
        );
        final controller = TerminalSessionController(
          host: buildHost('laptop'),
          repository: FakeTerminalRepository.immediate(aux),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
          switchRedrawGrace: const Duration(seconds: 10),
          switchResetGrace: const Duration(seconds: 10),
        );
        addTearDown(controller.dispose);
        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);

        await controller.connect();
        await tester.pumpWidget(
          _buildKeyboardBarHarness(controller, focusNode),
        );
        await tester.pump();

        expect(controller.activeTab?.id, 'tab-1');
        expect(controller.isActiveTabBlocked, isFalse);

        // User taps push notification for blocked tab-2 on an already-connected
        // session focused on tab-1.
        controller.beginTabSwitch('tab-2', title: 'claude');
        controller.expectBlockedTab('tab-2');
        final selectFuture = controller.selectTab('tab-2');
        // Let AnimatedSize finish expanding from 1-row bar to 2-row keypad so
        // the disabled keys are fully visible and hit-testable.
        await tester.pumpAndSettle();

        expect(controller.isConnected, isTrue);
        expect(controller.isSessionAlive, isTrue);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.hasInFlightTabActions, isTrue);
        expect(controller.isBlockedKeypadReady, isFalse);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(_keypadOpacities(tester), everyElement(lessThan(1.0)));

        // Tapping keys during in-flight selectTab must NOT send bytes into
        // tab-1 and must NOT optimistically unblock tab-2.
        await tester.tap(find.text('1'));
        await tester.pump();
        await tester.tap(find.text('Esc'));
        await tester.pump();
        await tester.tap(find.byKey(keyboardBarBlockedEnterKey));
        await tester.pump();

        expect(aux.sent, isEmpty);
        expect(controller.isActiveTabBlocked, isTrue);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        // selectTab RPC completes, but rex reset+redraw is still pending.
        selectGate.complete();
        expect(await selectFuture, isTrue);
        await tester.pump();

        expect(controller.hasInFlightTabActions, isFalse);
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isBlockedKeypadReady, isFalse);

        await tester.tap(find.text('1'));
        await tester.pump();
        expect(aux.sent, isEmpty);

        // Target tab reset + redraw bytes arrive -> switch completes -> ready.
        aux.emitStdout('${terminalSwitchResetMarker}Allow tool?');
        await tester.pumpAndSettle();

        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isBlockedKeypadReady, isTrue);
        expect(_keypadOpacities(tester), everyElement(1.0));

        // Now tapping '1' delivers to tab-2 and schedules a confirmed reply poll.
        aux.state = _twoTabState(
          activeId: 'tab-2',
          tab2Status: const AgentStatus(state: AgentState.working),
        );
        await tester.tap(find.text('1'));
        await tester.pump();

        expect(aux.sent.map(String.fromCharCodes), ['1']);
        expect(controller.isActiveTabBlocked, isTrue);

        // Once the fast reply poll confirms working, the tab unblocks.
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pumpAndSettle();

        expect(controller.isActiveTabBlocked, isFalse);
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
        final controller = TerminalSessionController(
          host: buildHost('laptop'),
          repository: FakeTerminalRepository.immediate(aux),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.value();

        expect(controller.isConnected, isTrue);
        expect(controller.isSessionAlive, isTrue);
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.hasInFlightTabActions, isFalse);
        expect(controller.isBlockedKeypadReady, isTrue);

        final readySnapshots = <bool>[];
        controller.addListener(
          () => readySnapshots.add(controller.isBlockedKeypadReady),
        );

        // Selecting the already-active tab does not set isSwitchingTab, but
        // still has an in-flight tab action.
        final selectFuture = controller.selectTab('tab-2');
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.hasInFlightTabActions, isTrue);
        expect(controller.isBlockedKeypadReady, isFalse);
        expect(readySnapshots, contains(false));

        // Completing with identical state still notifies listeners so the
        // keypad re-enables immediately.
        readySnapshots.clear();
        aux.pendingTabActions.single.complete(_twoTabState(activeId: 'tab-2'));
        expect(await selectFuture, isTrue);

        expect(controller.hasInFlightTabActions, isFalse);
        expect(controller.isBlockedKeypadReady, isTrue);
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
        final controller = TerminalSessionController(
          host: buildHost('degraded-node'),
          repository: FakeTerminalRepository.immediate(aux),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
          snapshotAgents: const [
            RoomAgent(
              tab: 'tab-2',
              title: 'claude',
              status: AgentStatus(state: AgentState.blocked),
            ),
          ],
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.value();

        // Degraded ctrl with snapshot tabs must not permanently wedge the
        // keypad disabled when the shell session is live and idle.
        expect(controller.isConnected, isTrue);
        expect(controller.isSessionAlive, isTrue);
        expect(controller.isCtrlDegraded, isTrue);
        expect(controller.isUsingSnapshotTabs, isTrue);
        expect(controller.isBlockedKeypadReady, isTrue);

        // If the underlying session dies (e.g. OS suspended socket), ready
        // flips false immediately.
        aux.alive = false;
        expect(controller.isSessionAlive, isFalse);
        expect(controller.isBlockedKeypadReady, isFalse);
      },
    );

    testWidgets(
      'disabling keypad mid-hold cancels repeating arrow and Tab long-press timers',
      (tester) async {
        final aux = ControllableAuxSession(
          state: _twoTabState(activeId: 'tab-2'),
          holdTabActions: true,
        );
        final controller = TerminalSessionController(
          host: buildHost('hold-node'),
          repository: FakeTerminalRepository.immediate(aux),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        final focusNode = FocusNode();
        addTearDown(() {
          focusNode.dispose();
          controller.dispose();
        });

        await controller.connect();
        await tester.pumpWidget(
          _buildKeyboardBarHarness(controller, focusNode),
        );
        await tester.pump();
        expect(controller.isBlockedKeypadReady, isTrue);

        // 1. Start holding the repeating arrow-up key until repeat fires once.
        final upCenter = tester.getCenter(
          find.byIcon(Icons.keyboard_arrow_up_rounded),
        );
        final upGesture = await tester.startGesture(upCenter);
        await tester.pump(
          terminalKeyboardRepeatInitialDelay + const Duration(milliseconds: 10),
        );
        final sentBeforeDisable = aux.sent.length;
        expect(sentBeforeDisable, greaterThan(0));

        // Transition enabled true -> false mid-hold via an in-flight selectTab.
        final select1 = controller.selectTab('tab-2');
        await tester.pump();
        expect(controller.isBlockedKeypadReady, isFalse);

        // Advancing time across multiple repeat intervals must not fire any
        // further arrow keystrokes, nor leak active timers when lifting.
        await tester.pump(terminalKeyboardRepeatInterval * 5);
        await upGesture.up();
        await tester.pump(terminalKeyboardRepeatInterval * 5);
        expect(aux.sent.length, sentBeforeDisable);

        // Finish the in-flight action so the keypad is ready again.
        aux.pendingTabActions.single.complete(_twoTabState(activeId: 'tab-2'));
        expect(await select1, isTrue);
        await tester.pump();
        expect(controller.isBlockedKeypadReady, isTrue);

        // 2. Start long-pressing Tab, then disable before kLongPressTimeout.
        final tabCenter = tester.getCenter(find.text('Tab'));
        final tabGesture = await tester.startGesture(tabCenter);
        await tester.pump(const Duration(milliseconds: 100));

        final select2 = controller.selectTab('tab-2');
        await tester.pump();
        expect(controller.isBlockedKeypadReady, isFalse);

        // Advancing past kLongPressTimeout must not fire Shift+Tab.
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
}
