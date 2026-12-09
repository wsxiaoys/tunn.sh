import 'dart:convert';
import 'dart:typed_data';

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

    test('dispose detaches onWritePty and cancels pending resize timer', () async {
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
      await Future<void>.delayed(const Duration(milliseconds: 300));
      expect(session.resizes, isEmpty);
      expect(session.sent, isEmpty);
    });
  });

  group('TerminalSessionIoBridge engine reply ownership gate', () {
    test('an unfocused client stays quiet on a terminal query; the focused '
        'one answers', () {
      final session = TrackableTerminalSession();
      final terminal = VtTerminal(cols: 20, rows: 4);
      final vtKeyboard = VtKeyboard(terminal);
      final keyboard = TerminalKeyboardController(vtKeyboard);
      var focused = false;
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
        isFocused: () => focused,
        onNotifyStatus: () {},
        onTerminalOutput: (_) {},
        onStreamError: (_, [_]) {},
      )..configureTerminal();
      addTearDown(bridge.dispose);

      // A DA1 query makes the engine answer through onWritePty. The muxer hands
      // the shared terminal's size to whichever client writes, so an unfocused
      // client's answer would resize the session out from under the client the
      // user is on.
      terminal.write(Uint8List.fromList(utf8.encode('\x1b[c')));
      expect(
        session.sent,
        isEmpty,
        reason: 'an unfocused client must not answer a query',
      );

      focused = true;
      terminal.write(Uint8List.fromList(utf8.encode('\x1b[c')));
      expect(
        session.sent,
        isNotEmpty,
        reason: 'the focused client answers the query',
      );
    });

    test('a paste is forwarded even while unfocused', () {
      final session = TrackableTerminalSession();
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
        isFocused: () => false,
        onNotifyStatus: () {},
        onTerminalOutput: (_) {},
        onStreamError: (_, [_]) {},
      )..configureTerminal();
      addTearDown(bridge.dispose);

      bridge.paste('ls\n');
      expect(
        session.sent,
        isNotEmpty,
        reason: 'paste is user input, not a query answer',
      );
    });
  });
}
