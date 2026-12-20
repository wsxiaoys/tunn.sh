import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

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

          // Sync output ends -> scrim dismisses immediately.
          syncActive = false;
          tracker.onSynchronizedOutputEnded();
          expect(tracker.isSwitchingTab, isFalse);
          expect(readyReason, 'redraw');
        });
      },
    );

    test(
      'grace timer still dismisses scrim if synchronized output never ends',
      () {
        fakeAsync((async) {
          var syncActive = false;
          String? readyReason;

          final tracker = TerminalTabSwitchTracker(
            switchRedrawGrace: const Duration(milliseconds: 200),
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

          async.elapse(const Duration(milliseconds: 199));
          expect(tracker.isSwitchingTab, isTrue);

          async.elapse(const Duration(milliseconds: 1));
          expect(tracker.isSwitchingTab, isFalse);
          expect(readyReason, 'grace_timeout');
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

    test('grace timer dismisses scrim if ?2026l never arrives', () {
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
          switchRedrawGrace: const Duration(milliseconds: 200),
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

          async.elapse(const Duration(milliseconds: 199));
          expect(controller.isSwitchingTab, isTrue);

          async.elapse(const Duration(milliseconds: 1));
          expect(controller.isSwitchingTab, isFalse);
        } finally {
          controller.dispose();
        }
      });
    });
  });
}
