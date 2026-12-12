import 'dart:convert';
import 'dart:typed_data';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_io_bridge.dart';
import 'package:vt/vt.dart';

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
        final session = _RecordingResizeSession();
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
      final session = _RecordingResizeSession();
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
          final session = _RecordingResizeSession();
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
}
