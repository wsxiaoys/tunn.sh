import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

void main() {
  test(
    'unexpected disconnect auto-reconnect passes lastKnownActiveTabId as initialTabId without arming tab-switch scrim',
    () async {
      late ControllableAuxSession firstSession;
      late ControllableAuxSession secondSession;
      final reconnected = Completer<void>();

      final repo = FakeTerminalRepository.callback((_, initialTabId, attempt) {
        if (attempt == 0) {
          firstSession = ControllableAuxSession(
            state: const TermState(
              muxer: 'hc',
              tabs: [
                TerminalTab(id: 't1', title: 'one'),
                TerminalTab(id: 't2', title: 'two', active: true),
                TerminalTab(id: 't3', title: 'three'),
              ],
            ),
          );
          return firstSession;
        }
        secondSession = ControllableAuxSession(
          initialTabAccepted: initialTabId == 't2',
          state: TermState(
            muxer: 'hc',
            tabs: [
              const TerminalTab(id: 't1', title: 'one'),
              TerminalTab(id: 't2', title: 'two', active: initialTabId == 't2'),
              const TerminalTab(id: 't3', title: 'three'),
            ],
          ),
        );
        if (!reconnected.isCompleted) {
          reconnected.complete();
        }
        return secondSession;
      });

      final controller = TerminalSessionController(
        host: buildHost('l2-reconnect-tab'),
        repository: repo,
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(minutes: 5),
        ),
        maxAutoReconnectAttempts: 3,
        reconnectInitialDelay: const Duration(milliseconds: 10),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(Duration.zero);

      expect(repo.connects.map((c) => c.initialTabId), <String?>[null]);
      expect(controller.activeTab?.id, 't2');
      expect(controller.isSwitchingTab, isFalse);

      // Simulate unexpected L1/stream error (`stream_error`).
      firstSession.emitStdoutError(Exception('stream reset'));
      await reconnected.future.timeout(const Duration(seconds: 2));
      await Future<void>.delayed(Duration.zero);

      // Auto-reconnect must request previously active tab `t2` without arming
      // the tab-switch scrim.
      expect(repo.connects.map((c) => c.initialTabId), <String?>[null, 't2']);
      expect(controller.isConnected, isTrue);
      expect(controller.activeTab?.id, 't2');
      expect(controller.isSwitchingTab, isFalse);
      expect(controller.isAwaitingSwitchRedraw, isFalse);

      await secondSession.close();
    },
  );
}
