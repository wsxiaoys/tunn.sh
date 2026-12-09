import 'dart:async';
import 'dart:convert';

import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/attach_reset_preamble_detector.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/terminal_string_sequence_filter.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_controller.dart';

/// Bridges a [Terminal] and [TerminalKeyboardController] with an active
/// [SshTerminalSession]: keyboard/text input, enter-sequence normalization,
/// iOS duplicate-enter suppression, debounced PTY resize, stdout filtering,
/// and silent-reconnect attach preamble reset handling.
class TerminalSessionIoBridge {
  TerminalSessionIoBridge({
    required this.hostName,
    required this.terminal,
    required this.keyboard,
    required this._getSession,
    required this._isConnected,
    required this._hadMuxer,
    required this._onNotifyStatus,
    required this._onTerminalOutput,
    required this._onStreamError,
    this._onFilteredStdout,
    this._enterSequence = TerminalEnterSequence.cr,
    this.resizeHold,
  });

  final String hostName;
  final Terminal terminal;
  final TerminalKeyboardController keyboard;
  final TerminalResizeHoldController? resizeHold;
  final SshTerminalSession? Function() _getSession;
  final bool Function() _isConnected;
  final bool Function() _hadMuxer;
  final VoidCallback _onNotifyStatus;
  final void Function(String data) _onTerminalOutput;
  final void Function(Object error, [StackTrace? stackTrace]) _onStreamError;
  final VoidCallback? _onFilteredStdout;

  final _outputFilter = TerminalStringSequenceFilter();
  final _attachPreambleDetector = AttachResetPreambleDetector();
  final Stopwatch _inputClock = Stopwatch()..start();

  static const _iosDuplicateEnterWindow = Duration(milliseconds: 80);

  TerminalEnterSequence _enterSequence;
  int? _lastIosEnterOutputMs;
  // Latches the one-shot "input had nowhere to go" notice, so a keystroke
  // typed with no live session is reported once instead of spamming the buffer.
  bool _warnedNoLiveSession = false;
  int _pixelWidth = 0;
  int _pixelHeight = 0;
  Timer? _resizeTimer;
  int _pendingColumns = 0;
  int _pendingRows = 0;
  int? _lastSentColumns;
  int? _lastSentRows;
  int? _lastSentPixelWidth;
  int? _lastSentPixelHeight;
  bool _pendingSilentReconnectReset = false;
  bool _resetOnFirstStdout = false;
  bool _wrotePreambleChunk = false;

  TerminalEnterSequence get enterSequence => _enterSequence;

  bool setEnterSequence(TerminalEnterSequence sequence) {
    if (_enterSequence == sequence) {
      return false;
    }
    _enterSequence = sequence;
    return true;
  }

  void configureTerminal() {
    terminal.inputHandler = keyboard;
    terminal.onResize = (columns, rows, pixelWidth, pixelHeight) {
      _pixelWidth = pixelWidth;
      _pixelHeight = pixelHeight;
      _pendingColumns = columns;
      _pendingRows = rows;
      _resizeTimer?.cancel();
      if (_getSession() == null) {
        resizeHold?.releaseResizeHold();
        return;
      }
      _resizeTimer = Timer(const Duration(milliseconds: 250), flushResize);
    };
    terminal.onOutput = _sendTerminalOutput;
  }

  void sendKey(TerminalKey key, {bool shift = false}) {
    resizeHold?.releaseResizeHold();
    terminal.keyInput(
      key,
      shift: shift,
      ctrl: keyboard.ctrl,
      alt: keyboard.alt,
    );
    keyboard.clearModifiers();
  }

  void sendText(String text) {
    resizeHold?.releaseResizeHold();
    terminal.textInput(text);
    keyboard.clearModifiers();
  }

  void sendControl(TerminalKey key) {
    resizeHold?.releaseResizeHold();
    terminal.keyInput(key, ctrl: true);
    keyboard.clearModifiers();
  }

  /// Sends [char] as a key with the latched Ctrl/Alt applied and consumes those
  /// modifiers — the input line's armed-modifier path (Web mobile's
  /// `onBeforeInput` chord): with Ctrl or Alt toggled, the next typed character
  /// becomes a chord for the shell instead of text. Falls back to plain text
  /// for a character the terminal cannot encode as a chord.
  void sendModifierChord(String char) {
    if (char.isEmpty) {
      return;
    }
    resizeHold?.releaseResizeHold();
    final handled = terminal.charInput(
      char.codeUnitAt(0),
      ctrl: keyboard.ctrl,
      alt: keyboard.alt,
    );
    if (!handled) {
      terminal.textInput(char);
    }
    keyboard.clearModifiers();
  }

  void paste(String text) {
    resizeHold?.releaseResizeHold();
    terminal.paste(text);
    keyboard.clearModifiers();
  }

  void releaseResizeHold() {
    resizeHold?.releaseResizeHold();
  }

  void resetForConnect() {
    resizeHold?.releaseResizeHold();
    _outputFilter.reset();
    terminal.resetParser();
    disarmSilentReconnectReset();
    _clearLastSentResize();
  }

  void onSessionConnected(
    SshTerminalSession session, {
    required bool silentReconnect,
  }) {
    resizeHold?.releaseResizeHold();
    _warnedNoLiveSession = false;
    if (!silentReconnect) {
      disarmSilentReconnectReset();
      terminal.fullReset();
    } else {
      armSilentReconnectReset();
    }
    sendInitialResize(session);
  }

  void sendInitialResize(SshTerminalSession session) {
    if (kDebugMode) {
      debugPrint(
        '[term $hostName] connect size -> '
        '${terminal.viewWidth}x${terminal.viewHeight}',
      );
    }
    _sendResize(
      session,
      terminal.viewWidth,
      terminal.viewHeight,
      _pixelWidth,
      _pixelHeight,
    );
  }

  void forceResize() {
    final session = _getSession();
    if (session == null || !_isConnected()) {
      return;
    }
    _pendingColumns = terminal.viewWidth;
    _pendingRows = terminal.viewHeight;
    _resizeTimer?.cancel();
    if (kDebugMode) {
      debugPrint(
        '[term $hostName] -> server ${_pendingColumns}x$_pendingRows',
      );
    }
    _sendResize(
      session,
      _pendingColumns,
      _pendingRows,
      _pixelWidth,
      _pixelHeight,
    );
  }

  void flushResize() {
    final session = _getSession();
    if (session == null) {
      resizeHold?.releaseResizeHold();
      return;
    }
    if (_pendingColumns == _lastSentColumns &&
        _pendingRows == _lastSentRows &&
        _pixelWidth == _lastSentPixelWidth &&
        _pixelHeight == _lastSentPixelHeight) {
      resizeHold?.releaseResizeHold();
      return;
    }
    if (kDebugMode) {
      debugPrint(
        '[term $hostName] -> server ${_pendingColumns}x$_pendingRows',
      );
    }
    _sendResize(
      session,
      _pendingColumns,
      _pendingRows,
      _pixelWidth,
      _pixelHeight,
    );
  }

  void _sendResize(
    SshTerminalSession session,
    int columns,
    int rows,
    int pixelWidth,
    int pixelHeight,
  ) {
    _lastSentColumns = columns;
    _lastSentRows = rows;
    _lastSentPixelWidth = pixelWidth;
    _lastSentPixelHeight = pixelHeight;
    session.resize(columns, rows, pixelWidth, pixelHeight);
    resizeHold?.notifyRemoteResizeSent();
  }

  void _clearLastSentResize() {
    _lastSentColumns = null;
    _lastSentRows = null;
    _lastSentPixelWidth = null;
    _lastSentPixelHeight = null;
  }

  void cancelPendingResize() {
    _resizeTimer?.cancel();
    _resizeTimer = null;
  }

  void armSilentReconnectReset() {
    _pendingSilentReconnectReset = true;
    _resetOnFirstStdout = _hadMuxer();
    _wrotePreambleChunk = false;
    _attachPreambleDetector.reset();
  }

  void disarmSilentReconnectReset() {
    _pendingSilentReconnectReset = false;
    _resetOnFirstStdout = false;
    _wrotePreambleChunk = false;
    _attachPreambleDetector.reset();
  }

  void handleStdout(String chunk) {
    final filtered = _outputFilter.process(chunk);
    if (filtered.isEmpty) {
      return;
    }
    _onFilteredStdout?.call();
    if (_pendingSilentReconnectReset) {
      if (!_wrotePreambleChunk && (_resetOnFirstStdout || _hadMuxer())) {
        disarmSilentReconnectReset();
        terminal.fullReset();
      } else {
        final shouldReset = _attachPreambleDetector.inspect(filtered);
        if (shouldReset) {
          final wroteEarlierChunk = _wrotePreambleChunk;
          disarmSilentReconnectReset();
          if (wroteEarlierChunk) {
            // An earlier control-only chunk of this preamble was already fed
            // to `terminal.write` (e.g. `?1049h` or `?2004h` before a split
            // `\x1b[2J`). Preserve modes/alt-screen/parser queue from that
            // chunk and only clear stale pre-reconnect buffer state; the
            // incoming `CSI 2 J` / `ESC c` clears the active viewport.
            if (terminal.isUsingAltBuffer) {
              terminal.mainBuffer.clear();
              terminal.mainBuffer.setCursor(0, 0);
            } else {
              terminal.mainBuffer.clearScrollback();
              terminal.altBuffer.clear();
              terminal.altBuffer.setCursor(0, 0);
            }
          } else {
            terminal.fullReset();
          }
        } else if (_attachPreambleDetector.isDone) {
          final wroteEarlierChunk = _wrotePreambleChunk;
          disarmSilentReconnectReset();
          if (wroteEarlierChunk && _hadMuxer()) {
            // Control-only chunk 1 arrived before `fetchState()` resolved a
            // muxer (e.g. `hc` emitting an OSC title before raw history without
            // `CSI 2 J`). Clear both buffers and home cursors without resetting
            // the VT parser or clobbering chunk 1's modes/alt-screen.
            terminal.mainBuffer.clear();
            terminal.mainBuffer.setCursor(0, 0);
            terminal.altBuffer.clear();
            terminal.altBuffer.setCursor(0, 0);
          }
        } else {
          _wrotePreambleChunk = true;
        }
      }
    }
    writeTerminalOutput(filtered);
  }

  void writeTerminalOutput(String data) {
    terminal.write(data);
    _onTerminalOutput(data);
  }

  void _sendTerminalOutput(String data) {
    final normalized = _normalizeEnterOutput(data);
    if (_shouldSuppressDuplicateIosEnter(normalized)) {
      return;
    }

    final session = _getSession();
    if (session == null) {
      // No live session to carry the keystroke. Say so once instead of dropping
      // it in silence: a terminal that accepts input and does nothing with it is
      // exactly the "frozen" feel this controller must never produce. A session
      // that is merely reconnecting still holds its live SSH socket (the bridge
      // buffers and replays), so input never lands here while the link is down.
      if (!_warnedNoLiveSession) {
        _warnedNoLiveSession = true;
        terminal.write('\r\n[no live session: input was not sent]\r\n');
        _onNotifyStatus();
      }
      return;
    }

    unawaited(session.send(utf8.encode(normalized)).catchError(_onStreamError));
  }

  bool _shouldSuppressDuplicateIosEnter(String data) {
    if (defaultTargetPlatform != TargetPlatform.iOS || !_isEnterOutput(data)) {
      if (data.isNotEmpty && !_isEnterOutput(data)) {
        _lastIosEnterOutputMs = null;
      }
      return false;
    }

    final now = _inputClock.elapsedMilliseconds;
    final last = _lastIosEnterOutputMs;
    _lastIosEnterOutputMs = now;

    return last != null &&
        now - last <= _iosDuplicateEnterWindow.inMilliseconds;
  }

  bool _isEnterOutput(String data) {
    return data == '\r' || data == '\n' || data == '\r\n';
  }

  String _normalizeEnterOutput(String data) {
    return _isEnterOutput(data) ? _enterSequence.value : data;
  }

  void dispose() {
    resizeHold?.releaseResizeHold();
    disarmSilentReconnectReset();
    cancelPendingResize();
    terminal.resetParser();
  }
}
