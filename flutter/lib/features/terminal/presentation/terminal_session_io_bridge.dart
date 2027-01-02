import 'dart:async';
import 'dart:convert';
import 'dart:math' as math;

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/attach_reset_preamble_detector.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/terminal_string_sequence_filter.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_controller.dart';
import 'package:vt/vt.dart';

/// Default wide column count used when terminal auto-resize is disabled so
/// remote multiplexers / TUIs are not squished to a narrow phone width.
const int defaultLockedTerminalColumns = 120;

/// Normalizes a working directory string emitted by `ghostty_dart`
/// (`VtTerminal.onPwdChanged`) from OSC 7 (`file://host/encoded-path`),
/// OSC 9 `CurrentDir`, or OSC 1337 `CurrentDir` into a canonical remote path
/// (`/...` or `/C:/...`), or returns `null` when empty, relative, or invalid.
String? parseTerminalPwd(String raw) {
  final trimmed = raw.trim();
  if (trimmed.isEmpty) {
    return null;
  }
  String candidate = trimmed;
  if (trimmed.toLowerCase().startsWith('file://')) {
    final uri = Uri.tryParse(trimmed);
    if (uri == null || uri.scheme.toLowerCase() != 'file') {
      return null;
    }
    try {
      candidate = Uri.decodeComponent(uri.path);
    } on ArgumentError {
      return null;
    }
  }
  final normalized = normalizeFolderPath(candidate);
  return normalized.isEmpty ? null : normalized;
}

/// Bridges a [VtTerminal] and [TerminalKeyboardController] with an active
/// [SshTerminalSession]: keyboard/text input, enter-sequence normalization,
/// iOS duplicate-enter suppression, debounced PTY resize with cell metrics,
/// stdout filtering, and silent-reconnect attach preamble reset handling.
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
    this._onTerminalChanged,
    this._onPwdChanged,
    this._enterSequence = TerminalEnterSequence.cr,
    this._autoResize = true,
    this.resizeHold,
    this.localEcho,
  }) : _lockedColumns = math.max(
         terminal.isDisposed ? defaultLockedTerminalColumns : terminal.cols,
         defaultLockedTerminalColumns,
       );

  final String hostName;
  final VtTerminal terminal;
  final TerminalKeyboardController keyboard;
  final TerminalResizeHoldController? resizeHold;
  final LocalEchoEngine? localEcho;
  final SshTerminalSession? Function() _getSession;
  final bool Function() _isConnected;
  final bool Function() _hadMuxer;
  final VoidCallback _onNotifyStatus;
  final void Function(String data) _onTerminalOutput;
  final void Function(Object error, [StackTrace? stackTrace]) _onStreamError;
  final VoidCallback? _onFilteredStdout;
  final VoidCallback? _onTerminalChanged;
  final void Function(String? path)? _onPwdChanged;

  final _outputFilter = TerminalStringSequenceFilter();
  final _attachPreambleDetector = AttachResetPreambleDetector();
  final Stopwatch _inputClock = Stopwatch()..start();

  static const _iosDuplicateEnterWindow = Duration(milliseconds: 80);

  TerminalEnterSequence _enterSequence;
  bool _autoResize;
  int _lockedColumns;
  int? _lastIosEnterOutputMs;
  // Latches the one-shot "input had nowhere to go" notice, so a keystroke
  // typed with no live session is reported once instead of spamming the buffer.
  bool _warnedNoLiveSession = false;
  int _pixelWidth = 0;
  int _pixelHeight = 0;
  int _lastViewportColumns = 0;
  int _lastViewportRows = 0;
  int _lastViewportPixelWidth = 0;
  int _lastViewportPixelHeight = 0;
  bool _flushNextResizeImmediately = false;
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
  bool _isWritingTerminal = false;

  /// Whether [writeTerminal] is currently executing [VtTerminal.write]. Used
  /// to suppress mid-chunk `onRenderHold(false)` callbacks when a single stdout
  /// chunk exits and immediately re-enters DEC Mode 2026 (`?2026l` followed by
  /// `?2026h`).
  bool get isWritingTerminal => _isWritingTerminal;

  TerminalEnterSequence get enterSequence => _enterSequence;

  bool get autoResize => _autoResize;

  int get lockedColumns => _lockedColumns;

  /// Columns to request in the initial SSH `pty-req`. When [autoResize] is
  /// disabled, ensures the local VT buffer and initial PTY request are at least
  /// [_lockedColumns] wide so a narrow mobile viewport never shrinks a desktop
  /// multiplexer on attach.
  int get connectColumns {
    if (_autoResize) {
      return terminal.cols;
    }
    final cols = math.max(
      _lockedColumns,
      math.max(
        terminal.isDisposed ? defaultLockedTerminalColumns : terminal.cols,
        defaultLockedTerminalColumns,
      ),
    );
    _lockedColumns = cols;
    if (!terminal.isDisposed && terminal.cols < cols) {
      terminal.resize(cols, terminal.rows);
      _onTerminalChanged?.call();
    }
    return cols;
  }

  /// Rows to request in the initial SSH `pty-req`.
  int get connectRows => terminal.rows;

  bool setEnterSequence(TerminalEnterSequence sequence) {
    if (_enterSequence == sequence) {
      return false;
    }
    _enterSequence = sequence;
    return true;
  }

  bool setAutoResize(bool enabled) {
    if (_autoResize == enabled) {
      return false;
    }
    _autoResize = enabled;
    if (!enabled) {
      _flushNextResizeImmediately = false;
      cancelPendingResize();
      _pendingColumns = 0;
      _pendingRows = 0;
      resizeHold?.releaseResizeHold();
      _lockedColumns = math.max(
        terminal.isDisposed ? defaultLockedTerminalColumns : terminal.cols,
        defaultLockedTerminalColumns,
      );
      if (!terminal.isDisposed && terminal.cols < _lockedColumns) {
        terminal.resize(_lockedColumns, terminal.rows);
        _onTerminalChanged?.call();
      }
      return true;
    }

    _clearLastSentResize();
    _flushNextResizeImmediately = true;
    if (_lastViewportColumns > 0 && _lastViewportRows > 0) {
      _applyEngineViewportResize(
        _lastViewportColumns,
        _lastViewportRows,
        _lastViewportPixelWidth,
        _lastViewportPixelHeight,
      );
      _pixelWidth = _lastViewportPixelWidth;
      _pixelHeight = _lastViewportPixelHeight;
      _pendingColumns = _lastViewportColumns;
      _pendingRows = _lastViewportRows;
      if (_getSession() != null && _isConnected()) {
        forceResize();
      }
    } else if (_getSession() != null && _isConnected()) {
      forceResize();
    }
    return true;
  }

  /// Aligns the local VT buffer and locked pan width to the remote terminal's
  /// actual [cols] x [rows] reported by `TermState`, without sending any SSH
  /// resize. Ignored in fit mode ([autoResize] == true). Returns true when
  /// locked columns or local VT dimensions changed.
  bool applyRemoteGeometry(int cols, int rows) {
    if (_autoResize || cols <= 0 || rows <= 0) {
      return false;
    }
    var changed = false;
    if (_lockedColumns != cols) {
      _lockedColumns = cols;
      changed = true;
    }
    if (!terminal.isDisposed &&
        (terminal.cols != cols || terminal.rows != rows)) {
      localEcho?.clear();
      terminal.resize(cols, rows);
      _onTerminalChanged?.call();
      changed = true;
    }
    return changed;
  }

  void configureTerminal() {
    if (!terminal.isDisposed) {
      terminal.onWritePty = _handlePtyWrite;
      terminal.onPwdChanged = _handlePwdChanged;
      terminal.onReset = _handleTerminalReset;
    }
  }

  void _handlePwdChanged(String rawPwd) {
    final onPwdChanged = _onPwdChanged;
    if (onPwdChanged == null) {
      return;
    }
    if (rawPwd.trim().isEmpty) {
      onPwdChanged(null);
      return;
    }
    final parsed = parseTerminalPwd(rawPwd);
    if (parsed != null) {
      onPwdChanged(parsed);
    }
  }

  void _handleTerminalReset() {
    _onPwdChanged?.call(null);
  }

  /// Handles a viewport resize from [VtTerminalView.onResize] (or a direct
  /// caller): updates the engine with derived cell pixel metrics when pixel
  /// dimensions are known, then debounces remote PTY resize dispatch by 250 ms.
  void handleViewportResize(
    int columns,
    int rows,
    int pixelWidth,
    int pixelHeight,
  ) {
    if (columns <= 0 || rows <= 0) {
      return;
    }
    _lastViewportColumns = columns;
    _lastViewportRows = rows;
    _lastViewportPixelWidth = pixelWidth;
    _lastViewportPixelHeight = pixelHeight;

    if (!_autoResize && columns != _lockedColumns) {
      cancelPendingResize();
      resizeHold?.releaseResizeHold();
      return;
    }

    final targetColumns = _autoResize ? columns : _lockedColumns;
    _applyEngineViewportResize(targetColumns, rows, pixelWidth, pixelHeight);

    _pixelWidth = pixelWidth;
    _pixelHeight = pixelHeight;
    _pendingColumns = targetColumns;
    _pendingRows = rows;
    _resizeTimer?.cancel();
    if (_getSession() == null) {
      resizeHold?.releaseResizeHold();
      return;
    }
    if (_flushNextResizeImmediately) {
      _flushNextResizeImmediately = false;
      flushResize();
    } else {
      _resizeTimer = Timer(const Duration(milliseconds: 250), flushResize);
    }
  }

  void _applyEngineViewportResize(
    int columns,
    int rows,
    int pixelWidth,
    int pixelHeight,
  ) {
    final int? cellWidthPx = pixelWidth > 0
        ? (pixelWidth / columns).round().clamp(1, 0xFFFF)
        : null;
    final int? cellHeightPx = pixelHeight > 0
        ? (pixelHeight / rows).round().clamp(1, 0xFFFF)
        : null;

    if (!terminal.isDisposed) {
      final expectedWidthPx = cellWidthPx != null
          ? columns * cellWidthPx
          : null;
      final expectedHeightPx = cellHeightPx != null
          ? rows * cellHeightPx
          : null;
      final needsEngineResize =
          terminal.cols != columns ||
          terminal.rows != rows ||
          (expectedWidthPx != null && terminal.widthPx != expectedWidthPx) ||
          (expectedHeightPx != null && terminal.heightPx != expectedHeightPx);
      if (needsEngineResize) {
        localEcho?.clear();
        terminal.resize(
          columns,
          rows,
          cellWidthPx: cellWidthPx,
          cellHeightPx: cellHeightPx,
        );
        _onTerminalChanged?.call();
      }
    }
  }

  void sendKey(VtKey key, {bool shift = false}) {
    resizeHold?.releaseResizeHold();
    final bytes = keyboard.encodeKey(key, shift: shift);
    if (bytes.isNotEmpty) {
      _sendUserInputBytes(bytes);
    }
  }

  void sendText(String text) {
    resizeHold?.releaseResizeHold();
    keyboard.clearModifiers();
    if (text.isNotEmpty) {
      _sendUserInputString(text);
    }
  }

  void sendControl(VtKey key) {
    resizeHold?.releaseResizeHold();
    final bytes = keyboard.encodeKey(key, ctrl: true);
    if (bytes.isNotEmpty) {
      _sendUserInputBytes(bytes);
    }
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
    final bytes = keyboard.encodeModifierChord(char);
    if (bytes.isNotEmpty) {
      _sendUserInputBytes(bytes);
    }
  }

  /// Sends pre-encoded user input bytes (e.g. from [VtTerminalView.onInput] or
  /// [TerminalKeyboardController.encodeKeyEvent]) through enter normalization
  /// and iOS duplicate-enter suppression.
  void sendInputBytes(Uint8List bytes) {
    if (bytes.isEmpty) {
      return;
    }
    resizeHold?.releaseResizeHold();
    _sendUserInputBytes(bytes);
  }

  void paste(String text) {
    resizeHold?.releaseResizeHold();
    localEcho?.recordNonEchoInput(isEnter: false);
    keyboard.paste(text);
  }

  void releaseResizeHold() {
    resizeHold?.releaseResizeHold();
  }

  void resetForConnect() {
    resizeHold?.releaseResizeHold();
    localEcho?.clear(resetMute: true);
    _outputFilter.reset();
    if (!terminal.isDisposed && !terminal.isVtGround) {
      // Abort any partial escape sequence left in the parser without clearing
      // the screen or modes.
      terminal.write(Uint8List.fromList(const [0x18]));
    }
    disarmSilentReconnectReset();
    _clearLastSentResize();
  }

  void onSessionConnected(
    SshTerminalSession session, {
    required bool silentReconnect,
  }) {
    resizeHold?.releaseResizeHold();
    localEcho?.clear(resetMute: true);
    _warnedNoLiveSession = false;
    if (!silentReconnect) {
      disarmSilentReconnectReset();
      resetTerminal();
    } else {
      armSilentReconnectReset();
    }
    sendInitialResize(session);
  }

  void sendInitialResize(SshTerminalSession session) {
    if (!_autoResize) {
      return;
    }
    final cols = terminal.cols;
    final rows = terminal.rows;
    if (kDebugMode) {
      debugPrint('[term $hostName] connect size -> ${cols}x$rows');
    }
    _sendResize(session, cols, rows, _pixelWidth, _pixelHeight);
  }

  void forceResize() {
    if (!_autoResize &&
        (_pendingColumns != _lockedColumns || _pendingRows <= 0)) {
      cancelPendingResize();
      resizeHold?.releaseResizeHold();
      return;
    }
    final session = _getSession();
    if (session == null || !_isConnected()) {
      return;
    }
    _pendingColumns = _autoResize ? terminal.cols : _lockedColumns;
    _pendingRows = terminal.rows;
    _resizeTimer?.cancel();
    if (kDebugMode) {
      debugPrint('[term $hostName] -> server ${_pendingColumns}x$_pendingRows');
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
    if (!_autoResize &&
        (_pendingColumns != _lockedColumns || _pendingRows <= 0)) {
      cancelPendingResize();
      resizeHold?.releaseResizeHold();
      return;
    }
    final session = _getSession();
    if (session == null) {
      resizeHold?.releaseResizeHold();
      return;
    }
    final columns = _autoResize ? _pendingColumns : _lockedColumns;
    if (columns == _lastSentColumns &&
        _pendingRows == _lastSentRows &&
        _pixelWidth == _lastSentPixelWidth &&
        _pixelHeight == _lastSentPixelHeight) {
      resizeHold?.releaseResizeHold();
      return;
    }
    if (kDebugMode) {
      debugPrint('[term $hostName] -> server ${columns}x$_pendingRows');
    }
    _sendResize(session, columns, _pendingRows, _pixelWidth, _pixelHeight);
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
    var filtered = _outputFilter.process(chunk);
    if (filtered.isEmpty) {
      return;
    }
    _onFilteredStdout?.call();
    var didSilentReconnectReset = false;
    if (_pendingSilentReconnectReset) {
      if (!_wrotePreambleChunk && (_resetOnFirstStdout || _hadMuxer())) {
        disarmSilentReconnectReset();
        didSilentReconnectReset = true;
        if (!terminal.isDisposed) {
          terminal.reset();
        }
      } else {
        final shouldReset = _attachPreambleDetector.inspect(filtered);
        if (shouldReset) {
          final wroteEarlierChunk = _wrotePreambleChunk;
          final markerEnd = _attachPreambleDetector.resetMarkerEnd;
          disarmSilentReconnectReset();
          didSilentReconnectReset = true;
          if (wroteEarlierChunk) {
            // An earlier control-only chunk of this preamble was already fed
            // to `terminal.write` (e.g. `?1049h` or `?2004h` before a split
            // `\x1b[2J`). Feed through the marker's completion byte first so
            // the VT parser returns to ground state (the injected ESC must not
            // abort a pending sequence) and the incoming `CSI 2 J` / `ESC c`
            // clears the active viewport, then inject clear bytes for stale
            // pre-reconnect scrollback/primary buffer.
            if (markerEnd > 0 && markerEnd <= filtered.length) {
              writeTerminalOutput(filtered.substring(0, markerEnd));
              if (!terminal.isDisposed) {
                if (terminal.activeScreen == TerminalScreen.alternate) {
                  terminal.write(
                    Uint8List.fromList(
                      utf8.encode('\x1b[?47l\x1b[2J\x1b[3J\x1b[H\x1b[?47h'),
                    ),
                  );
                } else {
                  terminal.write(Uint8List.fromList(utf8.encode('\x1b[3J')));
                }
              }
              filtered = filtered.substring(markerEnd);
            }
          } else if (!terminal.isDisposed) {
            terminal.reset();
          }
        } else if (_attachPreambleDetector.isDone) {
          final wroteEarlierChunk = _wrotePreambleChunk;
          disarmSilentReconnectReset();
          if (wroteEarlierChunk && _hadMuxer()) {
            // Control-only chunk 1 arrived before `fetchState()` resolved a
            // muxer (e.g. `hc` emitting an OSC title before raw history without
            // `CSI 2 J`). Clear the active screen, scrollback, and home cursor
            // without clobbering chunk 1's modes/alt-screen; guard with
            // `isVtGround` so the injected ESC never aborts a pending sequence.
            didSilentReconnectReset = true;
            if (!terminal.isDisposed && terminal.isVtGround) {
              terminal.write(
                Uint8List.fromList(utf8.encode('\x1b[2J\x1b[3J\x1b[H')),
              );
            }
          }
        } else {
          _wrotePreambleChunk = true;
        }
      }
    }
    if (didSilentReconnectReset) {
      localEcho?.clear(resetMute: true);
      writeTerminalOutput(filtered);
      return;
    }
    final before = localEcho != null ? _snapshotTerminalState() : null;
    writeTerminalOutput(filtered);
    final after = localEcho != null ? _snapshotTerminalState() : null;
    if (before != null && after != null) {
      localEcho!.onServerOutput(
        before: before,
        after: after,
        filteredOutput: filtered,
        readCellText: _readActiveCellText,
      );
    }
  }

  /// Writes [data] directly to the terminal emulator and notifies listeners
  /// without firing [_onTerminalOutput].
  void writeTerminal(String data) {
    if (terminal.isDisposed || data.isEmpty) {
      return;
    }
    _isWritingTerminal = true;
    try {
      terminal.write(Uint8List.fromList(utf8.encode(data)));
    } finally {
      _isWritingTerminal = false;
    }
    _onTerminalChanged?.call();
  }

  /// Performs a full terminal reset (RIS) and notifies listeners.
  void resetTerminal() {
    localEcho?.clear(resetMute: true);
    if (terminal.isDisposed) {
      return;
    }
    terminal.reset();
    _onTerminalChanged?.call();
  }

  void writeTerminalOutput(String data) {
    writeTerminal(data);
    _onTerminalOutput(data);
  }

  /// Handles synchronous PTY writes initiated by `VtTerminal` itself (protocol
  /// replies such as DA1 / DSR / OSC 10-11, and [VtKeyboard.paste]).
  void _handlePtyWrite(Uint8List bytes) {
    if (bytes.isEmpty) {
      return;
    }
    final session = _getSession();
    if (session == null) {
      if (!_warnedNoLiveSession) {
        _warnedNoLiveSession = true;
        // Schedule outside the native callback because VtTerminal.write is not
        // reentrant from inside onWritePty.
        scheduleMicrotask(() {
          writeTerminal('\r\n[no live session: input was not sent]\r\n');
          _onNotifyStatus();
        });
      }
      return;
    }
    unawaited(session.send(bytes).catchError(_onStreamError));
  }

  void _sendUserInputBytes(Uint8List bytes) {
    if (_isEnterBytes(bytes)) {
      _sendUserInputString(utf8.decode(bytes));
      return;
    }
    _lastIosEnterOutputMs = null;
    final session = _getSession();
    if (session == null) {
      _reportNoLiveSession();
      return;
    }
    if (_isConnected()) {
      _recordLocalEchoBytes(bytes);
    }
    unawaited(session.send(bytes).catchError(_onStreamError));
  }

  void _sendUserInputString(String data) {
    final normalized = _normalizeEnterOutput(data);
    if (_shouldSuppressDuplicateIosEnter(normalized)) {
      return;
    }

    final session = _getSession();
    if (session == null) {
      _reportNoLiveSession();
      return;
    }

    if (_isConnected()) {
      _recordLocalEchoString(normalized);
    }
    unawaited(session.send(utf8.encode(normalized)).catchError(_onStreamError));
  }

  LocalEchoTerminalState? _snapshotTerminalState() {
    if (terminal.isDisposed) return null;
    return LocalEchoTerminalState(
      cursorX: terminal.cursorX,
      cursorY: terminal.cursorY,
      cols: terminal.cols,
      rows: terminal.rows,
      isAltScreen: terminal.activeScreen == TerminalScreen.alternate,
      isCursorVisible: terminal.isModeEnabled(TerminalMode.cursorVisible),
      isVtGround: terminal.isVtGround,
    );
  }

  String? _readActiveCellText(int col, int row) {
    if (terminal.isDisposed) return null;
    if (col < 0 || col >= terminal.cols || row < 0 || row >= terminal.rows) {
      return null;
    }
    return terminal.gridRef(GridPoint.active(col, row))?.text;
  }

  void _recordLocalEchoBytes(Uint8List bytes) {
    final echo = localEcho;
    if (echo == null || bytes.isEmpty) return;
    if (bytes.length == 1 && (bytes[0] == 0x7F || bytes[0] == 0x08)) {
      final state = _snapshotTerminalState();
      if (state != null) {
        echo.recordBackspace(state);
      }
      return;
    }
    if (_isPrintableAsciiBytes(bytes)) {
      final state = _snapshotTerminalState();
      if (state != null) {
        echo.recordPrintable(String.fromCharCodes(bytes), state);
      }
      return;
    }
    echo.recordNonEchoInput(isEnter: false);
  }

  void _recordLocalEchoString(String data) {
    final echo = localEcho;
    if (echo == null || data.isEmpty) return;
    if (_isEnterOutput(data)) {
      echo.recordNonEchoInput(isEnter: true);
      return;
    }
    if (data.length == 1 &&
        (data.codeUnitAt(0) == 0x7F || data.codeUnitAt(0) == 0x08)) {
      final state = _snapshotTerminalState();
      if (state != null) {
        echo.recordBackspace(state);
      }
      return;
    }
    if (_isPrintableAsciiString(data)) {
      final state = _snapshotTerminalState();
      if (state != null) {
        echo.recordPrintable(data, state);
      }
      return;
    }
    echo.recordNonEchoInput(
      isEnter: data.contains('\r') || data.contains('\n'),
    );
  }

  static bool _isPrintableAsciiBytes(Uint8List bytes) {
    for (var i = 0; i < bytes.length; i++) {
      final b = bytes[i];
      if (b < 0x20 || b > 0x7E) return false;
    }
    return true;
  }

  static bool _isPrintableAsciiString(String data) {
    for (var i = 0; i < data.length; i++) {
      final cu = data.codeUnitAt(i);
      if (cu < 0x20 || cu > 0x7E) return false;
    }
    return true;
  }

  void _reportNoLiveSession() {
    // No live session to carry the keystroke. Say so once instead of dropping
    // it in silence: a terminal that accepts input and does nothing with it is
    // exactly the "frozen" feel this controller must never produce. A session
    // that is merely reconnecting still holds its live SSH socket (the bridge
    // buffers and replays), so input never lands here while the link is down.
    if (!_warnedNoLiveSession) {
      _warnedNoLiveSession = true;
      writeTerminal('\r\n[no live session: input was not sent]\r\n');
      _onNotifyStatus();
    }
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

  bool _isEnterBytes(Uint8List bytes) {
    if (bytes.length == 1) {
      return bytes[0] == 0x0D || bytes[0] == 0x0A;
    }
    if (bytes.length == 2) {
      return bytes[0] == 0x0D && bytes[1] == 0x0A;
    }
    return false;
  }

  bool _isEnterOutput(String data) {
    return data == '\r' || data == '\n' || data == '\r\n';
  }

  String _normalizeEnterOutput(String data) {
    return _isEnterOutput(data) ? _enterSequence.value : data;
  }

  void dispose() {
    localEcho?.clear();
    resizeHold?.releaseResizeHold();
    disarmSilentReconnectReset();
    cancelPendingResize();
    if (!terminal.isDisposed) {
      terminal.onWritePty = null;
      terminal.onPwdChanged = null;
      terminal.onReset = null;
    }
  }
}
