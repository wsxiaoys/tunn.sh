import 'dart:convert';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/features/terminal/domain/attach_reset_preamble_detector.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_io_bridge.dart';
import 'package:vt/vt.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

void main() {
  group('TerminalSessionIoBridge', () {
group('TerminalSessionIoBridge resize deduplication and dispose', () {
    test('flushResize skips unchanged dimensions and sends on change', () {
      final session = FakeTerminalSession();
      final terminal = VtTerminal(cols: 80, rows: 24);
      final vtKeyboard = VtKeyboard(terminal);
      final keyboard = TerminalKeyboardController(vtKeyboard);
      addTearDown(() {
        keyboard.dispose();
        vtKeyboard.dispose();
        terminal.dispose();
      });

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
      bridge.handleViewportResize(80, 18, 0, 0);
      bridge.handleViewportResize(80, 24, 0, 0);
      bridge.cancelPendingResize();
      bridge.flushResize();
      expect(session.resizes, [(80, 24, 0, 0)]);

      // Changing rows triggers a real resize.
      bridge.handleViewportResize(80, 18, 0, 0);
      bridge.cancelPendingResize();
      bridge.flushResize();
      expect(session.resizes, [(80, 24, 0, 0), (80, 18, 0, 0)]);

      // Repeating the same dimensions is deduplicated.
      bridge.flushResize();
      expect(session.resizes, [(80, 24, 0, 0), (80, 18, 0, 0)]);

      // Changing pixel dimensions sends even when cols/rows match, and feeds
      // non-zero cell metrics into VtTerminal.resize.
      bridge.handleViewportResize(80, 18, 960, 432);
      expect(terminal.cols, 80);
      expect(terminal.rows, 18);
      expect(terminal.widthPx, 960);
      expect(terminal.heightPx, 432);
      bridge.cancelPendingResize();
      bridge.flushResize();
      expect(session.resizes, [
        (80, 24, 0, 0),
        (80, 18, 0, 0),
        (80, 18, 960, 432),
      ]);

      // forceResize always sends even when dimensions are unchanged.
      bridge.forceResize();
      expect(session.resizes, [
        (80, 24, 0, 0),
        (80, 18, 0, 0),
        (80, 18, 960, 432),
        (80, 18, 960, 432),
      ]);

      // resetForConnect clears last-sent state so subsequent flushResize sends.
      bridge.resetForConnect();
      bridge.flushResize();
      expect(session.resizes, [
        (80, 24, 0, 0),
        (80, 18, 0, 0),
        (80, 18, 960, 432),
        (80, 18, 960, 432),
        (80, 18, 960, 432),
      ]);
    });

    test('dispose detaches onWritePty and cancels pending resize timer', () {
      fakeAsync((async) {
        final session = FakeTerminalSession();
        final terminal = VtTerminal(cols: 20, rows: 4);
        final vtKeyboard = VtKeyboard(terminal);
        final keyboard = TerminalKeyboardController(vtKeyboard);
        addTearDown(() {
          keyboard.dispose();
          vtKeyboard.dispose();
          terminal.dispose();
        });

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

        bridge.handleViewportResize(30, 8, 300, 160);
        expect(terminal.onWritePty, isNotNull);

        bridge.dispose();
        expect(terminal.onWritePty, isNull);

        // Sending DA1 after dispose must not write to the session.
        terminal.write(Uint8List.fromList(utf8.encode('\x1b[c')));
        async.elapse(const Duration(milliseconds: 300));
        expect(session.resizes, isEmpty);
        expect(session.sent, isEmpty);
      });
    });

    test('applyRemoteGeometry aligns local VT in non-fit mode without sending SSH resize and ignores in fit mode', () {
      final session = FakeTerminalSession();
      final terminal = VtTerminal(cols: defaultLockedTerminalColumns, rows: 24);
      final vtKeyboard = VtKeyboard(terminal);
      final keyboard = TerminalKeyboardController(vtKeyboard);
      addTearDown(() {
        keyboard.dispose();
        vtKeyboard.dispose();
        terminal.dispose();
      });

      var terminalChangedCount = 0;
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
        onTerminalChanged: () => terminalChangedCount += 1,
        autoResize: false,
      )..configureTerminal();
      addTearDown(bridge.dispose);

      // Applies in non-fit mode with zero SSH resize.
      expect(bridge.applyRemoteGeometry(180, 48), isTrue);
      expect(bridge.lockedColumns, 180);
      expect(terminal.cols, 180);
      expect(terminal.rows, 48);
      expect(session.resizes, isEmpty);
      expect(terminalChangedCount, 1);

      // Idempotent when geometry has not changed.
      expect(bridge.applyRemoteGeometry(180, 48), isFalse);
      expect(terminalChangedCount, 1);

      // Ignored in fit mode (autoResize == true).
      bridge.setAutoResize(true);
      session.resizes.clear();
      expect(bridge.applyRemoteGeometry(200, 50), isFalse);
      expect(terminal.cols, 180);
      expect(terminal.rows, 48);
      expect(session.resizes, isEmpty);
    });

    test(
      'autoResize false sends debounced rows-only resize at lockedColumns and drops column changes',
      () {
        fakeAsync((async) {
          final session = FakeTerminalSession();
          final terminal = VtTerminal(
            cols: defaultLockedTerminalColumns,
            rows: 37,
          );
          final vtKeyboard = VtKeyboard(terminal);
          final keyboard = TerminalKeyboardController(vtKeyboard);
          addTearDown(() {
            keyboard.dispose();
            vtKeyboard.dispose();
            terminal.dispose();
          });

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
            autoResize: false,
          )..configureTerminal();
          addTearDown(bridge.dispose);

          final lockedCols = bridge.lockedColumns;
          expect(lockedCols, defaultLockedTerminalColumns);

          // Rows-only viewport report (columns == lockedColumns) resizes the
          // local engine and reaches session.resize after the 250ms debounce.
          bridge.handleViewportResize(lockedCols, 13, 1920, 416);
          expect(terminal.cols, lockedCols);
          expect(terminal.rows, 13);
          expect(session.resizes, isEmpty);

          async.elapse(const Duration(milliseconds: 250));
          expect(session.resizes, [(lockedCols, 13, 1920, 416)]);

          // Dedupe: identical rows-only report sends nothing further.
          bridge.handleViewportResize(lockedCols, 13, 1920, 416);
          async.elapse(const Duration(milliseconds: 250));
          expect(session.resizes, [(lockedCols, 13, 1920, 416)]);

          // Columns change with autoResize false must still be dropped.
          bridge.handleViewportResize(44, 28, 780, 1200);
          async.elapse(const Duration(milliseconds: 250));
          expect(session.resizes, [(lockedCols, 13, 1920, 416)]);
          expect(terminal.cols, lockedCols);
          expect(terminal.rows, 13);
        });
      },
    );
  });
  });

  group('local echo', () {
group('TerminalSessionController speculative local echo integration', () {
    test(
      'high-RTT route activates local echo on direct keyboard input and confirms seamlessly on server echo',
      () async {
        var now = DateTime(2026, 12, 12, 10, 0, 0);
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: 'relay',
            rtt: Duration(milliseconds: 220),
          ),
        );
        final session = FakeTerminalSession(streaming: true, tunnelRoute: route);
        final controller = TerminalSessionController(
          host: buildHost('node-a'),
          repository: FakeTerminalRepository.immediate(session),
          clock: () => now,
        );
        addTearDown(() async {
          controller.dispose();
          route.dispose();
        });

        await controller.connect();
        session.emitStdout(r'$ ');
        await Future<void>.delayed(Duration.zero);

        var repaintCount = 0;
        controller.terminalRepaint.addListener(() => repaintCount++);

        // Direct keyboard input bytes on high-RTT link -> immediate local echo.
        controller.sendInputBytes(Uint8List.fromList(utf8.encode('l')));
        controller.sendInputBytes(Uint8List.fromList(utf8.encode('s')));
        expect(controller.localEcho.isActive, isTrue);
        expect(
          controller.localEcho.overlay,
          LocalEchoOverlay(
            row: 0,
            cells: const [
              LocalEchoCell(col: 2, text: 'l'),
              LocalEchoCell(col: 3, text: 's'),
            ],
            cursorCol: 4,
            cursorRow: 0,
          ),
        );
        expect(repaintCount, greaterThanOrEqualTo(2));

        // Server echoes 'ls' after 200 ms -> confirmed and overlay cleared seamlessly.
        now = now.add(const Duration(milliseconds: 200));
        session.emitStdout('ls');
        await Future<void>.delayed(Duration.zero);

        expect(controller.localEcho.overlay, isNull);
        expect(controller.localEcho.pendingCount, 0);
        expect(controller.localEcho.isMuted, isFalse);

        // Speculative backspace on confirmed 's' -> erases col 3, cursor -> 3.
        controller.sendKey(VtKey.backspace);
        expect(
          controller.localEcho.overlay,
          LocalEchoOverlay(
            row: 0,
            cells: const [LocalEchoCell(col: 3, text: ' ', isErase: true)],
            cursorCol: 3,
            cursorRow: 0,
          ),
        );

        // Server echoes '\b \b' -> confirmed cleanly.
        session.emitStdout('\b \b');
        await Future<void>.delayed(Duration.zero);
        expect(controller.localEcho.overlay, isNull);
        expect(controller.localEcho.pendingCount, 0);
        expect(controller.localEcho.isMuted, isFalse);
      },
    );

    test(
      'compose input line (sendText + sendKey(enter)) leaves no lingering predictions',
      () async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: 'relay',
            rtt: Duration(milliseconds: 250),
          ),
        );
        final session = FakeTerminalSession(streaming: true, tunnelRoute: route);
        final controller = TerminalSessionController(
          host: buildHost('node-b'),
          repository: FakeTerminalRepository.immediate(session),
        );
        addTearDown(() async {
          controller.dispose();
          route.dispose();
        });

        await controller.connect();
        session.emitStdout(r'$ ');
        await Future<void>.delayed(Duration.zero);

        controller.sendText('git status');
        expect(controller.localEcho.overlay, isNotNull);

        controller.sendKey(VtKey.enter);
        expect(controller.localEcho.overlay, isNull);
        expect(controller.localEcho.pendingCount, 0);
      },
    );

    test(
      'tab switch, resize, paste, alt-screen, and disconnect immediately clear predictions',
      () async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: 'relay',
            rtt: Duration(milliseconds: 250),
          ),
        );
        final session = FakeTerminalSession(streaming: true, tunnelRoute: route);
        final controller = TerminalSessionController(
          host: buildHost('node-c'),
          repository: FakeTerminalRepository.immediate(session),
        );
        addTearDown(() async {
          controller.dispose();
          route.dispose();
        });

        await controller.connect();
        session.emitStdout(r'$ ');
        await Future<void>.delayed(Duration.zero);

        // Tab switch clears predictions.
        controller.sendText('abc');
        expect(controller.localEcho.overlay, isNotNull);
        controller.beginTabSwitch('tab-2');
        expect(controller.localEcho.overlay, isNull);
        controller.cancelTabSwitch();

        // Viewport resize clears predictions.
        controller.sendText('def');
        expect(controller.localEcho.overlay, isNotNull);
        controller.handleViewportResize(100, 30, 0, 0);
        expect(controller.localEcho.overlay, isNull);

        // Paste clears predictions.
        controller.sendText('ghi');
        expect(controller.localEcho.overlay, isNotNull);
        controller.paste('pasted');
        expect(controller.localEcho.overlay, isNull);

        // Alt-screen enter clears predictions and suppresses further typing.
        controller.sendText('vim');
        expect(controller.localEcho.overlay, isNotNull);
        session.emitStdout('\x1b[?1049h');
        await Future<void>.delayed(Duration.zero);
        expect(controller.localEcho.overlay, isNull);
        controller.sendText('j');
        expect(controller.localEcho.overlay, isNull);

        // Leave alt-screen -> predictions work again, disconnect clears them.
        session.emitStdout('\x1b[?1049l');
        await Future<void>.delayed(Duration.zero);
        controller.sendText('ls');
        expect(controller.localEcho.overlay, isNotNull);
        await controller.disconnect();
        expect(controller.localEcho.overlay, isNull);
      },
    );

    test(
      'password mismatch rolls back & mutes, and Enter unmutes for next prompt',
      () async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: 'relay',
            rtt: Duration(milliseconds: 250),
          ),
        );
        final session = FakeTerminalSession(streaming: true, tunnelRoute: route);
        final controller = TerminalSessionController(
          host: buildHost('node-d'),
          repository: FakeTerminalRepository.immediate(session),
        );
        addTearDown(() async {
          controller.dispose();
          route.dispose();
        });

        await controller.connect();
        session.emitStdout('Password: ');
        await Future<void>.delayed(Duration.zero);

        controller.sendInputBytes(Uint8List.fromList(utf8.encode('p')));
        expect(controller.localEcho.overlay, isNotNull);

        // Server echoes '*' instead of 'p' -> immediate rollback & mute.
        session.emitStdout('*');
        await Future<void>.delayed(Duration.zero);
        expect(controller.localEcho.overlay, isNull);
        expect(controller.localEcho.isMuted, isTrue);

        // Further chars suppressed while muted.
        controller.sendInputBytes(Uint8List.fromList(utf8.encode('w')));
        expect(controller.localEcho.overlay, isNull);

        // Enter unmutes for the next command line.
        controller.sendKey(VtKey.enter);
        expect(controller.localEcho.isMuted, isFalse);

        session.emitStdout('\r\n\$ ');
        await Future<void>.delayed(Duration.zero);
        controller.sendInputBytes(Uint8List.fromList(utf8.encode('l')));
        expect(controller.localEcho.overlay?.cells, const [
          LocalEchoCell(col: 2, text: 'l'),
        ]);
      },
    );
  });
  });

  group('AttachResetPreambleDetector', () {
group('AttachResetPreambleDetector', () {
    test('detects CSI 2 J, CSI 3 J, and ESC c in leading control preamble', () {
      for (final seq in const ['\x1b[2J', '\x1b[3J', '\x1bc']) {
        final detector = AttachResetPreambleDetector();
        expect(detector.inspect('\x1b[?1049h$seq'), isTrue);
        expect(detector.isDone, isTrue);
      }
    });

    test('stops once printable output is encountered', () {
      final detector = AttachResetPreambleDetector();
      expect(detector.inspect('hello\x1b[2J'), isFalse);
      expect(detector.isDone, isTrue);
      expect(detector.inspect('\x1b[2J'), isFalse);
    });

    test('detects reset split across chunks and resets cleanly', () {
      final detector = AttachResetPreambleDetector();
      expect(detector.resetMarkerEnd, -1);
      expect(detector.inspect('\x1b[?1049h\x1b['), isFalse);
      expect(detector.isDone, isFalse);
      expect(detector.resetMarkerEnd, -1);
      expect(detector.inspect('2Jtail'), isTrue);
      expect(detector.isDone, isTrue);
      expect(detector.resetMarkerEnd, 2);

      detector.reset();
      expect(detector.isDone, isFalse);
      expect(detector.resetMarkerEnd, -1);
      expect(detector.inspect('\x1b]0;title\x07\x1bcbody'), isTrue);
      expect(detector.resetMarkerEnd, '\x1b]0;title\x07\x1bc'.length);

      // Unterminated OSC aborted by ESC c reports offset past `c`.
      detector.reset();
      expect(detector.inspect('\x1b]0;unterminated\x1bcbody'), isTrue);
      expect(detector.resetMarkerEnd, '\x1b]0;unterminated\x1bc'.length);
    });

    test('stops after exceeding budget', () {
      final detector = AttachResetPreambleDetector();
      final padding = '\r' * 512;
      expect(detector.inspect('$padding\x1b[2J'), isFalse);
      expect(detector.isDone, isTrue);
    });
  });
  });
}
