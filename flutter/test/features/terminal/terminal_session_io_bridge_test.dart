import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_io_bridge.dart';

import '../../support/test_doubles.dart';

class _RecordingResizeSession extends TrackableTerminalSession {
  final List<(int, int, int, int)> resizes = <(int, int, int, int)>[];

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {
    resizes.add((columns, rows, pixelWidth, pixelHeight));
  }
}

void main() {
  group('TerminalSessionIoBridge resize deduplication and dispose', () {
    test('flushResize skips unchanged dimensions and sends on change', () {
      final session = _RecordingResizeSession();
      final terminal = Terminal(maxLines: 100)..resize(80, 24, 10, 20);
      final keyboard = TerminalKeyboardController(defaultInputHandler);
      addTearDown(keyboard.dispose);

      final bridge = TerminalSessionIoBridge(
        hostName: 'workstation-a',
        terminal: terminal,
        keyboard: keyboard,
        getSession: () => session,
        isConnected: () => true,
        hadMuxer: () => false,
        onNotifyStatus: () {},
        onTerminalOutput: (_) {},
        onStreamError: (_, [_]) {},
      )..configureTerminal();
      addTearDown(bridge.dispose);

      bridge.sendInitialResize(session);
      expect(session.resizes, [(80, 24, 0, 0)]);

      // Transient resize away and back within the 250ms debounce window settles
      // on (80, 24) again -> flushResize must skip the redundant resize.
      terminal.resize(80, 18, 0, 0);
      terminal.resize(80, 24, 0, 0);
      bridge.cancelPendingResize();
      bridge.flushResize();
      expect(session.resizes, [(80, 24, 0, 0)]);

      // Changing rows triggers a real resize.
      terminal.resize(80, 18, 0, 0);
      bridge.cancelPendingResize();
      bridge.flushResize();
      expect(session.resizes, [(80, 24, 0, 0), (80, 18, 0, 0)]);

      // Repeating the same dimensions is deduplicated.
      bridge.flushResize();
      expect(session.resizes, [(80, 24, 0, 0), (80, 18, 0, 0)]);

      // Changing pixel dimensions sends even when cols/rows match.
      terminal.resize(80, 18, 12, 24);
      bridge.cancelPendingResize();
      bridge.flushResize();
      expect(session.resizes, [
        (80, 24, 0, 0),
        (80, 18, 0, 0),
        (80, 18, 12, 24),
      ]);

      // forceResize always sends even when dimensions are unchanged.
      bridge.forceResize();
      expect(session.resizes, [
        (80, 24, 0, 0),
        (80, 18, 0, 0),
        (80, 18, 12, 24),
        (80, 18, 12, 24),
      ]);

      // resetForConnect clears last-sent state so subsequent flushResize sends.
      bridge.resetForConnect();
      bridge.flushResize();
      expect(session.resizes, [
        (80, 24, 0, 0),
        (80, 18, 0, 0),
        (80, 18, 12, 24),
        (80, 18, 12, 24),
        (80, 18, 12, 24),
      ]);
    });

    test('dispose cancels an active Terminal sync-output safety timer', () async {
      final terminal = Terminal(
        maxLines: 100,
        syncOutputTimeout: const Duration(milliseconds: 25),
      )..resize(20, 4);
      final keyboard = TerminalKeyboardController(defaultInputHandler);
      addTearDown(keyboard.dispose);

      var notifications = 0;
      terminal.addListener(() => notifications++);

      final bridge = TerminalSessionIoBridge(
        hostName: 'workstation-a',
        terminal: terminal,
        keyboard: keyboard,
        getSession: () => null,
        isConnected: () => false,
        hadMuxer: () => false,
        onNotifyStatus: () {},
        onTerminalOutput: (_) {},
        onStreamError: (_, [_]) {},
      )..configureTerminal();

      terminal.write('\x1b[?2026hpending');
      expect(terminal.synchronizedOutputMode, isTrue);

      bridge.dispose();
      expect(terminal.synchronizedOutputMode, isFalse);

      await Future<void>.delayed(const Duration(milliseconds: 60));
      expect(notifications, 0);
    });
  });
}
