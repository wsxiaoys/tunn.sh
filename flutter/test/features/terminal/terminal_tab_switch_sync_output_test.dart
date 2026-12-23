import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_pane.dart';
import 'package:vt/vt.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

void main() {
  group('TerminalTabSwitchTracker synchronized output awareness', () {
    test(
      'keeps scrim up while synchronized output is active and dismisses immediately when it ends',
      () {
        fakeAsync((async) {
          var syncActive = false;
          var notifyCount = 0;
          String? readyTabId;
          String? readyReason;

          final tracker = TerminalTabSwitchTracker(
            switchRedrawGrace: const Duration(milliseconds: 400),
            onNotifyStatus: () => notifyCount++,
            onTabSwitchReady: (tabId, reason, _) {
              readyTabId = tabId;
              readyReason = reason;
            },
            isSynchronizedOutputActive: () => syncActive,
          );
          addTearDown(tracker.dispose);

          tracker.startSelect('tab2', tabTitle: 'worker');
          tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);
          expect(tracker.isSwitchingTab, isTrue);

          // Chunk 1: reset marker + ?2026h + partial replay.
          syncActive = true;
          tracker.onTerminalOutput(
            '$terminalSwitchResetMarker\x1b[?2026hchunk1\r\n',
          );
          expect(tracker.isSwitchingTab, isTrue);
          expect(readyReason, isNull);

          // Holds past switchRedrawGrace (400ms) while ?2026h is active.
          async.elapse(const Duration(milliseconds: 600));
          expect(tracker.isSwitchingTab, isTrue);

          // Chunk 2 arrives still inside sync output.
          tracker.onTerminalOutput('chunk2\r\n');
          expect(tracker.isSwitchingTab, isTrue);

          // Sync output ends (?2026l processed by VtTerminal).
          syncActive = false;
          tracker.onSynchronizedOutputEnded();
          expect(tracker.isSwitchingTab, isFalse);
          expect(readyTabId, 'tab2');
          expect(readyReason, 'redraw');
          expect(notifyCount, 1);
        });
      },
    );

    test(
      'holds scrim when post-reset sync chunk arrives before armPostSelectRedraw',
      () {
        fakeAsync((async) {
          var syncActive = false;
          String? readyReason;

          final tracker = TerminalTabSwitchTracker(
            switchRedrawGrace: const Duration(milliseconds: 400),
            onNotifyStatus: () {},
            onTabSwitchReady: (_, reason, _) => readyReason = reason,
            isSynchronizedOutputActive: () => syncActive,
          );
          addTearDown(tracker.dispose);

          tracker.startSelect('tab2', tabTitle: 'worker');
          syncActive = true;
          tracker.onTerminalOutput(
            '$terminalSwitchResetMarker\x1b[?2026hchunk1\r\n',
          );

          // RPC reply lands while sync output is still active.
          tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);
          expect(tracker.isSwitchingTab, isTrue);
          expect(readyReason, isNull);

          // Holds past switchRedrawGrace (400ms).
          async.elapse(const Duration(milliseconds: 500));
          expect(tracker.isSwitchingTab, isTrue);

          // Sync output ends -> scrim dismisses immediately.
          syncActive = false;
          tracker.onSynchronizedOutputEnded();
          expect(tracker.isSwitchingTab, isFalse);
          expect(readyReason, 'redraw');
        });
      },
    );

    test(
      'switchSyncOutputGrace holds past switchRedrawGrace and falls back if synchronized output never ends (and subsequent chunks do not reset deadline)',
      () {
        fakeAsync((async) {
          var syncActive = false;
          String? readyReason;

          final tracker = TerminalTabSwitchTracker(
            switchRedrawGrace: const Duration(milliseconds: 400),
            onNotifyStatus: () {},
            onTabSwitchReady: (_, reason, _) => readyReason = reason,
            isSynchronizedOutputActive: () => syncActive,
          );
          addTearDown(tracker.dispose);

          tracker.startSelect('tab2', tabTitle: 'worker');
          tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);

          syncActive = true;
          tracker.onTerminalOutput(
            '$terminalSwitchResetMarker\x1b[?2026hchunk1\r\n',
          );
          expect(tracker.isSwitchingTab, isTrue);

          // Past switchRedrawGrace (400ms), scrim must still be held.
          async.elapse(const Duration(milliseconds: 600));
          expect(tracker.isSwitchingTab, isTrue);

          // Additional chunks inside ?2026h must NOT push out the deadline.
          tracker.onTerminalOutput('chunk2\r\n');
          async.elapse(const Duration(milliseconds: 599));
          expect(tracker.isSwitchingTab, isTrue);

          // At 1200ms total from arming switchSyncOutputGrace, fallback fires.
          async.elapse(const Duration(milliseconds: 1));
          expect(tracker.isSwitchingTab, isFalse);
          expect(readyReason, 'grace_timeout');
        });
      },
    );

    test(
      'switchSyncOutputGrace applies when expectSwitchReset is false and in armInitialRedraw',
      () {
        fakeAsync((async) {
          var syncActive = false;
          String? readyReason;

          final tracker = TerminalTabSwitchTracker(
            switchRedrawGrace: const Duration(milliseconds: 400),
            onNotifyStatus: () {},
            onTabSwitchReady: (_, reason, _) => readyReason = reason,
            isSynchronizedOutputActive: () => syncActive,
          );
          addTearDown(tracker.dispose);

          // Case 1: expectSwitchReset == false (e.g. herdr/zellij).
          tracker.startSelect('tab2', tabTitle: 'worker');
          tracker.armPostSelectRedraw('tab2');

          syncActive = true;
          tracker.onTerminalOutput('\x1b[?2026hframe1\r\n');
          async.elapse(const Duration(milliseconds: 600));
          expect(tracker.isSwitchingTab, isTrue);

          // Subsequent chunk inside ?2026h does not reset the deadline.
          tracker.onTerminalOutput('frame2\r\n');
          async.elapse(const Duration(milliseconds: 599));
          expect(tracker.isSwitchingTab, isTrue);
          async.elapse(const Duration(milliseconds: 1));
          expect(tracker.isSwitchingTab, isFalse);
          expect(readyReason, 'grace_timeout');

          // Case 2: armInitialRedraw while syncActive is already true.
          readyReason = null;
          tracker.begin('tab3', resolvedTitle: 'initial');
          tracker.armInitialRedraw('tab3');
          expect(tracker.isSwitchingTab, isTrue);

          async.elapse(const Duration(milliseconds: 600));
          expect(tracker.isSwitchingTab, isTrue);

          tracker.onTerminalOutput('initial-chunk\r\n');
          syncActive = false;
          tracker.onSynchronizedOutputEnded();
          expect(tracker.isSwitchingTab, isFalse);
          expect(readyReason, 'initial_tab_redraw');

          // Case 3: armInitialRedraw starts with syncActive false, then enters
          // ?2026h on first chunk and never closes -> falls back at 1200ms.
          readyReason = null;
          tracker.begin('tab4', resolvedTitle: 'initial-unclosed');
          tracker.armInitialRedraw('tab4');
          async.elapse(const Duration(milliseconds: 100));
          syncActive = true;
          tracker.onTerminalOutput('\x1b[?2026hunclosed\r\n');

          async.elapse(const Duration(milliseconds: 1199));
          expect(tracker.isSwitchingTab, isTrue);
          async.elapse(const Duration(milliseconds: 1));
          expect(tracker.isSwitchingTab, isFalse);
          expect(readyReason, 'grace_timeout');
        });
      },
    );

    test(
      'onSynchronizedOutputEnded ignores stale callback when sync output is active again',
      () {
        fakeAsync((async) {
          const syncActive = true;
          String? readyReason;

          final tracker = TerminalTabSwitchTracker(
            switchRedrawGrace: const Duration(milliseconds: 400),
            onNotifyStatus: () {},
            onTabSwitchReady: (_, reason, _) => readyReason = reason,
            isSynchronizedOutputActive: () => syncActive,
          );
          addTearDown(tracker.dispose);

          tracker.startSelect('tab2', tabTitle: 'worker');
          tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);
          tracker.onTerminalOutput(
            '$terminalSwitchResetMarker\x1b[?2026hchunk1\r\n',
          );

          // If sync output is still active, onSynchronizedOutputEnded must not
          // dismiss the scrim.
          tracker.onSynchronizedOutputEnded();
          expect(tracker.isSwitchingTab, isTrue);
          expect(readyReason, isNull);
        });
      },
    );

    test(
      'holds scrim when parser is not in VT ground state after switch reset',
      () {
        fakeAsync((async) {
          var syncActive = false;
          var vtGround = true;
          String? readyReason;

          final tracker = TerminalTabSwitchTracker(
            switchRedrawGrace: const Duration(milliseconds: 400),
            onNotifyStatus: () {},
            onTabSwitchReady: (_, reason, _) => readyReason = reason,
            isSynchronizedOutputActive: () => syncActive,
            isVtGround: () => vtGround,
          );
          addTearDown(tracker.dispose);

          tracker.startSelect('tab2', tabTitle: 'worker');
          tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);

          // Chunk splits across `\x1b[?2026` | `h`: parser is mid-CSI.
          vtGround = false;
          tracker.onTerminalOutput('$terminalSwitchResetMarker\x1b[?2026');
          expect(tracker.isSwitchingTab, isTrue);
          expect(readyReason, isNull);

          // Next chunk completes `?2026h`: parser returns to ground, syncActive
          // is now true -> scrim stays up and arms switchSyncOutputGrace.
          vtGround = true;
          syncActive = true;
          tracker.onTerminalOutput('hchunk1\r\n');
          expect(tracker.isSwitchingTab, isTrue);

          async.elapse(const Duration(milliseconds: 600));
          expect(tracker.isSwitchingTab, isTrue);

          // Sync ends -> dismisses immediately.
          syncActive = false;
          tracker.onTerminalOutput('chunk2\x1b[?2026l');
          expect(tracker.isSwitchingTab, isFalse);
          expect(readyReason, 'redraw');
        });
      },
    );

    test(
      'without synchronized output, existing immediate-dismiss behavior is unchanged',
      () {
        fakeAsync((async) {
          String? readyReason;

          final tracker = TerminalTabSwitchTracker(
            switchRedrawGrace: const Duration(milliseconds: 400),
            onNotifyStatus: () {},
            onTabSwitchReady: (_, reason, _) => readyReason = reason,
            isSynchronizedOutputActive: () => false,
          );
          addTearDown(tracker.dispose);

          tracker.startSelect('tab2', tabTitle: 'worker');
          tracker.armPostSelectRedraw('tab2', expectSwitchReset: true);
          tracker.onTerminalOutput('${terminalSwitchResetMarker}hello\r\n');

          expect(tracker.isSwitchingTab, isFalse);
          expect(readyReason, 'redraw');
        });
      },
    );
  });

  group('TerminalSessionController synchronized output tab-switch scrim', () {
    test(
      'keeps scrim up across ?2026h..chunk1..chunk2 and clears immediately on ?2026l',
      () async {
        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
            ],
          ),
          cwdForSelectedTab: (id) => '/repo/$id',
          defaultExecOutput: const ExecOutput(
            exitCode: 1,
            stdout: '',
            stderr: '',
          ),
        );
        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: FakeTerminalRepository.immediate(session),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(Duration.zero);

        expect(await controller.selectTab('tab2'), isTrue);
        expect(controller.isSwitchingTab, isTrue);

        // Emit reset + ?2026h + chunk 1 -> scrim must stay up.
        session.emitStdout('$terminalSwitchResetMarker\x1b[?2026hchunk1\r\n');
        await Future<void>.delayed(Duration.zero);
        expect(controller.isSwitchingTab, isTrue);

        // Emit chunk 2 still inside ?2026h -> scrim must stay up.
        session.emitStdout('chunk2\r\n');
        await Future<void>.delayed(Duration.zero);
        expect(controller.isSwitchingTab, isTrue);

        // Emit chunk 3 + ?2026l -> scrim must dismiss immediately.
        session.emitStdout('chunk3\r\n\x1b[?2026l');
        await Future<void>.delayed(Duration.zero);
        expect(controller.isSwitchingTab, isFalse);
      },
    );

    test(
      'switchSyncOutputGrace holds scrim past switchRedrawGrace and dismisses if ?2026l never arrives',
      () {
        fakeAsync((async) {
          final session = ControllableAuxSession(
            state: const TermState(
              cwd: '/repo/tab1',
              muxer: 'hc',
              tabs: [
                TerminalTab(id: 'tab1', title: 'one', active: true),
                TerminalTab(id: 'tab2', title: 'two'),
              ],
            ),
            cwdForSelectedTab: (id) => '/repo/$id',
            defaultExecOutput: const ExecOutput(
              exitCode: 1,
              stdout: '',
              stderr: '',
            ),
          );
          final controller = TerminalSessionController(
            host: buildHost('box'),
            repository: FakeTerminalRepository.immediate(session),
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(hours: 1),
              cpuWarmupDelay: Duration(hours: 1),
            ),
          );
          try {
            unawaited(controller.connect());
            async.flushMicrotasks();

            unawaited(controller.selectTab('tab2'));
            async.flushMicrotasks();
            expect(controller.isSwitchingTab, isTrue);

            session.emitStdout(
              '$terminalSwitchResetMarker\x1b[?2026hunclosed\r\n',
            );
            async.flushMicrotasks();
            expect(controller.isSwitchingTab, isTrue);

            // Must stay up past switchRedrawGrace (400ms).
            async.elapse(const Duration(milliseconds: 500));
            expect(controller.isSwitchingTab, isTrue);

            async.elapse(const Duration(milliseconds: 699));
            expect(controller.isSwitchingTab, isTrue);

            // Dismisses at switchSyncOutputGrace (1200ms).
            async.elapse(const Duration(milliseconds: 1));
            expect(controller.isSwitchingTab, isFalse);
          } finally {
            controller.dispose();
          }
        });
      },
    );

    test(
      'coalesced ?2026l?2026h chunk does not dismiss scrim mid-chunk; waits for live frame ?2026l',
      () async {
        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
            ],
          ),
          cwdForSelectedTab: (id) => '/repo/$id',
          defaultExecOutput: const ExecOutput(
            exitCode: 1,
            stdout: '',
            stderr: '',
          ),
        );
        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: FakeTerminalRepository.immediate(session),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(Duration.zero);

        expect(await controller.selectTab('tab2'), isTrue);
        expect(controller.isSwitchingTab, isTrue);

        // Replay begins in synchronized output.
        session.emitStdout(
          '$terminalSwitchResetMarker\x1b[?2026hreplay_part1\r\n',
        );
        await Future<void>.delayed(Duration.zero);
        expect(controller.isSwitchingTab, isTrue);

        // Coalesced chunk ends replay (?2026l) and immediately starts live TUI
        // frame (?2026h): mid-chunk onRenderHold(false) must NOT dismiss scrim.
        session.emitStdout(
          'replay_part2\x1b[?2026l\x1b[?2026hlive_part1\r\n',
        );
        await Future<void>.delayed(Duration.zero);
        expect(
          controller.terminal.isModeEnabled(TerminalMode.synchronizedOutput),
          isTrue,
        );
        expect(controller.isSwitchingTab, isTrue);

        // Live frame closes (?2026l) -> scrim dismisses cleanly.
        session.emitStdout('live_part2\r\n\x1b[?2026l');
        await Future<void>.delayed(Duration.zero);
        expect(controller.isSwitchingTab, isFalse);
      },
    );

    test(
      'split ?2026h right after terminalSwitchResetMarker does not prematurely dismiss scrim',
      () async {
        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
            ],
          ),
          cwdForSelectedTab: (id) => '/repo/$id',
          defaultExecOutput: const ExecOutput(
            exitCode: 1,
            stdout: '',
            stderr: '',
          ),
        );
        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: FakeTerminalRepository.immediate(session),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(Duration.zero);

        expect(await controller.selectTab('tab2'), isTrue);
        expect(controller.isSwitchingTab, isTrue);

        // Chunk ends mid-CSI `\x1b[?2026` right after protoSwitchReset.
        session.emitStdout('$terminalSwitchResetMarker\x1b[?2026');
        await Future<void>.delayed(Duration.zero);
        expect(controller.terminal.isVtGround, isFalse);
        expect(controller.isSwitchingTab, isTrue);

        // Next chunk completes `h` + partial body -> still in ?2026h, scrim up.
        session.emitStdout('htab2_part1\r\n');
        await Future<void>.delayed(Duration.zero);
        expect(
          controller.terminal.isModeEnabled(TerminalMode.synchronizedOutput),
          isTrue,
        );
        expect(controller.isSwitchingTab, isTrue);

        // Final chunk closes ?2026l -> scrim dismisses.
        session.emitStdout('tab2_part2\r\n\x1b[?2026l');
        await Future<void>.delayed(Duration.zero);
        expect(controller.isSwitchingTab, isFalse);
      },
    );

    test(
      'bare CSI 2J 3J H clear + output from previous tab does not dismiss scrim',
      () async {
        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
            ],
          ),
          cwdForSelectedTab: (id) => '/repo/$id',
          defaultExecOutput: const ExecOutput(
            exitCode: 1,
            stdout: '',
            stderr: '',
          ),
        );
        final controller = TerminalSessionController(
          host: buildHost('box'),
          repository: FakeTerminalRepository.immediate(session),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await Future<void>.delayed(Duration.zero);

        expect(await controller.selectTab('tab2'), isTrue);
        expect(controller.isSwitchingTab, isTrue);

        // Previous tab runs `clear` / Ink full redraw -> must NOT dismiss scrim.
        session.emitStdout('\x1b[2J\x1b[3J\x1b[Hprevious tab clear\r\n');
        await Future<void>.delayed(Duration.zero);
        expect(controller.isSwitchingTab, isTrue);

        // Full protoSwitchReset + new tab replay dismisses immediately.
        session.emitStdout('${terminalSwitchResetMarker}tab2 ready\r\n');
        await Future<void>.delayed(Duration.zero);
        expect(controller.isSwitchingTab, isFalse);
      },
    );
  });

  group('TerminalPane + VtTerminalView tab-switch sync overlay widget', () {
    testWidgets(
      'overlay stays visible while VtTerminalView holds sync output across multi-chunk and coalesced ?2026l?2026h frames and lifts only after refresh',
      (tester) async {
        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/repo/tab1',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab1', title: 'one', active: true),
              TerminalTab(id: 'tab2', title: 'two'),
            ],
          ),
          cwdForSelectedTab: (id) => '/repo/$id',
          defaultExecOutput: const ExecOutput(
            exitCode: 1,
            stdout: '',
            stderr: '',
          ),
        );

        final harness = await pumpTerminalPage(
          tester,
          session: session,
          host: buildHost('box'),
          loadTheme: false,
          settleDuration: const Duration(milliseconds: 100),
        );
        final controller = harness.controller;

        // Render tab1 content into VtTerminalView.
        session.emitStdout('TAB1_CONTENT\r\n');
        await tester.pump();
        expect(find.byType(TerminalPane), findsOneWidget);
        expect(find.byType(VtTerminalView), findsOneWidget);
        final viewState = tester.state<VtTerminalViewState>(
          find.byType(VtTerminalView),
        );
        expect(viewState.isHoldingSyncOutput, isFalse);
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsNothing,
        );

        // Switch to tab2: overlay covers tab1.
        final selected = controller.selectTab('tab2');
        await tester.pump();
        expect(await selected, isTrue);
        await tester.pump();
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );

        // Previous tab emits bare CSI 2J 3J H: overlay must stay up.
        session.emitStdout('\x1b[2J\x1b[3J\x1b[HTAB1_CLEAR_REDRAW\r\n');
        await tester.pump();
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );

        // Node emits protoSwitchReset + ?2026h + replay part 1.
        session.emitStdout(
          '$terminalSwitchResetMarker\x1b[?2026hTAB2_REPLAY_1\r\n',
        );
        await tester.pump();
        expect(viewState.isHoldingSyncOutput, isTrue);
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );

        // Advance past switchRedrawGrace (400ms) while still within
        // VtTerminalView.synchronizedOutputTimeout (1000ms) and
        // switchSyncOutputGrace (1200ms): overlay MUST remain visible while
        // VtTerminalView is still holding the previous frame.
        await tester.pump(const Duration(milliseconds: 500));
        expect(viewState.isHoldingSyncOutput, isTrue);
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );

        // Coalesced chunk ends replay (?2026l) and immediately starts live TUI
        // sync frame (?2026h): VtTerminalView stays holding and overlay stays
        // visible.
        session.emitStdout(
          'TAB2_REPLAY_2\x1b[?2026l\x1b[?2026hTAB2_LIVE_1\r\n',
        );
        await tester.pump();
        expect(viewState.isHoldingSyncOutput, isTrue);
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsOneWidget,
        );

        // Live frame closes (?2026l): VtTerminalView releases sync hold and
        // refreshes to tab2, and the switching overlay disappears.
        session.emitStdout('TAB2_LIVE_2\r\n\x1b[?2026l');
        await tester.pump();
        expect(viewState.isHoldingSyncOutput, isFalse);
        expect(
          find.byKey(const ValueKey('terminal-switching-overlay')),
          findsNothing,
        );

        // Verify the terminal buffer has tab2's content and not tab1's.
        final row0 = _readRowText(controller.terminal, 0);
        final row1 = _readRowText(controller.terminal, 1);
        final row2 = _readRowText(controller.terminal, 2);
        final allRows = '$row0\n$row1\n$row2';
        expect(allRows, contains('TAB2_LIVE_2'));
        expect(allRows, isNot(contains('TAB1_CONTENT')));
      },
    );
  });
}

String _readRowText(VtTerminal terminal, int row) {
  final buffer = StringBuffer();
  for (var col = 0; col < terminal.cols; col++) {
    final text = terminal.gridRef(GridPoint.active(col, row))?.text;
    buffer.write(text == null || text.isEmpty ? ' ' : text);
  }
  return buffer.toString().trimRight();
}
