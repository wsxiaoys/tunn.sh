import 'dart:async' show Timer;
import 'dart:math' show max;
import 'dart:ui' show Color;

import 'package:conduit_vt/src/base/observable.dart';
import 'package:conduit_vt/src/core/buffer/buffer.dart';
import 'package:conduit_vt/src/core/buffer/cell_offset.dart';
import 'package:conduit_vt/src/core/buffer/line.dart';
import 'package:conduit_vt/src/core/cursor.dart';
import 'package:conduit_vt/src/core/escape/emitter.dart';
import 'package:conduit_vt/src/core/escape/handler.dart';
import 'package:conduit_vt/src/core/escape/parser.dart';
import 'package:conduit_vt/src/core/hyperlinks.dart';
import 'package:conduit_vt/src/core/input/handler.dart';
import 'package:conduit_vt/src/core/input/keys.dart';
import 'package:conduit_vt/src/core/mouse/button.dart';
import 'package:conduit_vt/src/core/mouse/button_state.dart';
import 'package:conduit_vt/src/core/mouse/handler.dart';
import 'package:conduit_vt/src/core/mouse/mode.dart';
import 'package:conduit_vt/src/core/platform.dart';
import 'package:conduit_vt/src/core/state.dart';
import 'package:conduit_vt/src/core/tabs.dart';
import 'package:conduit_vt/src/utils/ascii.dart';
import 'package:conduit_vt/src/utils/circular_buffer.dart';

/// [Terminal] is an interface to interact with command line applications. It
/// translates escape sequences from the application into updates to the
/// [buffer] and events such as [onTitleChange] or [onBell], as well as
/// translating user input into escape sequences that the application can
/// understand.
class Terminal with Observable implements TerminalState, EscapeHandler {
  /// The number of lines that the scrollback buffer can hold. If the buffer
  /// exceeds this size, the lines at the top of the buffer will be removed.
  final int maxLines;

  /// Function that is called when the program requests the terminal to ring
  /// the bell. If not set, the terminal will do nothing.
  void Function()? onBell;

  /// Function that is called when the program requests the terminal to change
  /// the title of the window to [title].
  void Function(String title)? onTitleChange;

  /// Function that is called when the program requests the terminal to change
  /// the icon of the window. [icon] is the name of the icon.
  void Function(String icon)? onIconChange;

  /// Function that is called when the terminal emits data to the underlying
  /// program. This is typically caused by user inputs from [textInput],
  /// [keyInput], [mouseInput], or [paste].
  void Function(String data)? onOutput;

  /// The terminal's foreground color, reported to programs that query it with
  /// OSC 10. Null disables the response.
  Color? foregroundColor;

  /// The terminal's background color, reported to programs that query it with
  /// OSC 11. Null disables the response.
  Color? backgroundColor;

  /// Function that is called when the dimensions of the terminal change.
  void Function(int width, int height, int pixelWidth, int pixelHeight)?
      onResize;

  /// The [TerminalInputHandler] used by this terminal. [defaultInputHandler] is
  /// used when not specified. User of this class can provide their own
  /// implementation of [TerminalInputHandler] or extend [defaultInputHandler]
  /// with [CascadeInputHandler].
  TerminalInputHandler? inputHandler;

  TerminalMouseHandler? mouseHandler;

  /// The callback that is called when the terminal receives a unrecognized
  /// escape sequence.
  void Function(String code, List<String> args)? onPrivateOSC;

  /// Flag to toggle os specific behaviors.
  final TerminalTargetPlatform platform;

  /// Characters that break selection when double clicking. If not set, the
  /// [Buffer.defaultWordSeparators] will be used.
  final Set<int>? wordSeparators;

  /// Safety timeout for DEC Mode 2026 synchronized output blocks so a program
  /// that opens `?2026h` without closing `?2026l` cannot freeze the viewport.
  final Duration syncOutputTimeout;

  /// Coalescing window for bare screen-clear control chunks (such as
  /// `\x1b[2J\x1b[3J\x1b[H`) that immediately precede a redraw or synchronized
  /// output block. Holding a bare clear briefly prevents rendering a blank
  /// frame while the redraw payload is still arriving over the network; if no
  /// further data arrives within this window, the clear flushes normally.
  final Duration clearCoalesceTimeout;

  Terminal({
    this.maxLines = 1000,
    this.onBell,
    this.onTitleChange,
    this.onIconChange,
    this.onOutput,
    this.onResize,
    this.platform = TerminalTargetPlatform.unknown,
    this.inputHandler = defaultInputHandler,
    this.mouseHandler = defaultMouseHandler,
    this.onPrivateOSC,
    this.reflowEnabled = true,
    this.wordSeparators,
    this.syncOutputTimeout = const Duration(milliseconds: 200),
    this.clearCoalesceTimeout = const Duration(milliseconds: 80),
  });

  late final _parser = EscapeParser(this);

  final _emitter = const EscapeEmitter();

  late var _buffer = _mainBuffer;

  late final _mainBuffer = Buffer(
    this,
    maxLines: maxLines,
    isAltBuffer: false,
    wordSeparators: wordSeparators,
  );

  late final _altBuffer = Buffer(
    this,
    maxLines: maxLines,
    isAltBuffer: true,
    wordSeparators: wordSeparators,
  );

  final _tabStops = TabStops();

  /// The last character written to the buffer. Used to implement some escape
  /// sequences that repeat the last character.
  var _precedingCodepoint = 0;

  /* TerminalState */

  int _viewWidth = 80;

  int _viewHeight = 24;

  final _cursorStyle = CursorStyle();

  /// The OSC 8 hyperlink targets cells refer to by index (see [linkAt]).
  final hyperlinks = TerminalHyperlinks();

  bool _insertMode = false;

  bool _lineFeedMode = false;

  bool _cursorKeysMode = false;

  bool _reverseDisplayMode = false;

  bool _originMode = false;

  bool _autoWrapMode = true;

  MouseMode _mouseMode = MouseMode.none;

  MouseReportMode _mouseReportMode = MouseReportMode.normal;

  bool _cursorBlinkMode = false;

  bool _cursorVisibleMode = true;

  bool _appKeypadMode = false;

  bool _reportFocusMode = false;

  bool _altBufferMouseScrollMode = false;

  static const _maxSynchronizedOutputBytes = 256 * 1024;

  static const _maxPendingClearBytes = 256;

  static final _syncStartPattern = RegExp(
    r'\x1b\[\?(?:\d+;)*2026(?:;\d+)*h',
  );

  static final _syncEndPattern = RegExp(
    r'\x1b\[\?(?:\d+;)*2026(?:;\d+)*l|\x1bc',
  );

  static final _bareClearOnlyPattern = RegExp(
    r'^(?:\x1b\[(?:2J|3J|(?:1?;1?|1)?[Hf]|\?25l|0?m))+$',
  );

  static final _clearHomeOrScrollbackPattern = RegExp(
    r'\x1b\[(?:3J|(?:1?;1?|1)?[Hf])',
  );

  bool _bracketedPasteMode = false;

  bool _synchronizedOutputMode = false;

  bool _syncDirty = false;

  int _syncBufferedBytes = 0;

  final StringBuffer _syncBuffer = StringBuffer();

  String _syncScanTail = '';

  Timer? _syncTimeoutTimer;

  String _pendingClear = '';

  Timer? _clearCoalesceTimer;

  bool _inWrite = false;

  /* State getters */

  /// Number of cells in a terminal row.
  @override
  int get viewWidth => _viewWidth;

  /// Number of rows in this terminal.
  @override
  int get viewHeight => _viewHeight;

  /// Horizontal cursor position in the active viewport.
  int get cursorColumn => _buffer.cursorX;

  /// Vertical cursor position in the active viewport.
  int get cursorRow => _buffer.cursorY;

  /// Vertical cursor position in the active buffer, including scrollback.
  int get absoluteCursorRow => _buffer.absoluteCursorY;

  @override
  CursorStyle get cursor => _cursorStyle;

  @override
  bool get insertMode => _insertMode;

  @override
  bool get lineFeedMode => _lineFeedMode;

  @override
  bool get cursorKeysMode => _cursorKeysMode;

  @override
  bool get reverseDisplayMode => _reverseDisplayMode;

  @override
  bool get originMode => _originMode;

  @override
  bool get autoWrapMode => _autoWrapMode;

  @override
  MouseMode get mouseMode => _mouseMode;

  @override
  MouseReportMode get mouseReportMode => _mouseReportMode;

  @override
  bool get cursorBlinkMode => _cursorBlinkMode;

  @override
  bool get cursorVisibleMode => _cursorVisibleMode;

  @override
  bool get appKeypadMode => _appKeypadMode;

  @override
  bool get reportFocusMode => _reportFocusMode;

  @override
  bool get altBufferMouseScrollMode => _altBufferMouseScrollMode;

  @override
  bool get bracketedPasteMode => _bracketedPasteMode;

  @override
  bool get synchronizedOutputMode => _synchronizedOutputMode;

  /// True while the terminal is buffering output inside a DEC Mode 2026
  /// synchronized-output block or a coalesced bare screen-clear chunk.
  bool get hasPendingVisualBatch =>
      _synchronizedOutputMode || _pendingClear.isNotEmpty;

  /// Current active buffer of the terminal. This is initially [mainBuffer] and
  /// can be switched back and forth from [altBuffer] to [mainBuffer] when
  /// the underlying program requests it.
  Buffer get buffer => _buffer;

  Buffer get mainBuffer => _mainBuffer;

  Buffer get altBuffer => _altBuffer;

  bool get isUsingAltBuffer => _buffer == _altBuffer;

  /// Lines of the active buffer.
  IndexAwareCircularBuffer<BufferLine> get lines => _buffer.lines;

  /// Whether the terminal performs reflow when the viewport size changes or
  /// simply truncates lines. true by default.
  @override
  bool reflowEnabled;

  /// Drops any buffered incomplete escape sequence in the VT parser queue and
  /// cancels any pending synchronized-output buffer/timer.
  ///
  /// Call this at transport boundaries (e.g. before a new SSH connection starts
  /// streaming) or on session teardown so a dropped session that ended mid-OSC,
  /// mid-CSI, or mid-sync-frame cannot swallow or corrupt output from the
  /// replacement session or leak timers.
  void resetParser() {
    _cancelSyncTimeout();
    _cancelClearCoalesceTimer();
    _pendingClear = '';
    _syncBuffer.clear();
    _syncScanTail = '';
    _synchronizedOutputMode = false;
    _syncDirty = false;
    _syncBufferedBytes = 0;
    _parser.reset();
  }

  /// Writes the data from the underlying program to the terminal. Calling this
  /// updates the states of the terminal and emits events such as [onBell] or
  /// [onTitleChange] when the escape sequences in [data] request it.
  void write(String data) {
    if (data.isEmpty) {
      return;
    }

    if (_synchronizedOutputMode) {
      _syncBuffer.write(data);
      _syncBufferedBytes = _syncBuffer.length;
      final window = _syncScanTail.isEmpty ? data : '$_syncScanTail$data';
      final hasEnd = _syncEndPattern.hasMatch(window);
      if (!hasEnd && _syncBufferedBytes <= _maxSynchronizedOutputBytes) {
        _syncScanTail = window.length <= 32
            ? window
            : window.substring(window.length - 32);
        return;
      }
      _cancelSyncTimeout();
      final buffered = _syncBuffer.toString();
      _syncBuffer.clear();
      _syncScanTail = '';
      _syncBufferedBytes = 0;
      _synchronizedOutputMode = false;
      if (!hasEnd) {
        // Exceeded byte cap without seeing `?2026l`: flush everything now.
        _parseDirect(buffered);
        _synchronizedOutputMode = false;
        _syncDirty = false;
        notifyListeners();
        return;
      }
      _writeUnlocked(buffered);
      return;
    }

    if (_pendingClear.isNotEmpty) {
      _cancelClearCoalesceTimer();
      data = '$_pendingClear$data';
      _pendingClear = '';
    }

    if (clearCoalesceTimeout > Duration.zero && _isBareScreenClear(data)) {
      _pendingClear = data;
      _armClearCoalesceTimer();
      return;
    }

    _writeUnlocked(data);
  }

  void _writeUnlocked(String data) {
    final openSyncStart = _findUnclosedSyncStart(data);
    if (openSyncStart != null) {
      final prefixIsBareClear =
          openSyncStart > 0 &&
          clearCoalesceTimeout > Duration.zero &&
          _isBareScreenClear(data.substring(0, openSyncStart));
      final syncStart = prefixIsBareClear ? 0 : openSyncStart;
      if (syncStart > 0) {
        _parseDirect(data.substring(0, syncStart));
        if (!_synchronizedOutputMode) {
          _syncDirty = false;
          notifyListeners();
        }
      }
      final tail = data.substring(syncStart);
      if (tail.length > _maxSynchronizedOutputBytes) {
        _parseDirect(tail);
        _synchronizedOutputMode = false;
        _syncDirty = false;
        notifyListeners();
        return;
      }
      _synchronizedOutputMode = true;
      _syncDirty = true;
      _syncBuffer.write(tail);
      _syncBufferedBytes = _syncBuffer.length;
      _syncScanTail = tail.length <= 32
          ? tail
          : tail.substring(tail.length - 32);
      _armSyncTimeout();
      return;
    }

    _parseDirect(data);

    if (_synchronizedOutputMode) {
      // A split `?2026h` completed inside `_parser` across chunk boundaries.
      _syncDirty = true;
      _syncBufferedBytes += data.length;
      _syncScanTail = data.length <= 32
          ? data
          : data.substring(data.length - 32);
      if (_syncBufferedBytes > _maxSynchronizedOutputBytes) {
        _cancelSyncTimeout();
        _syncScanTail = '';
        _synchronizedOutputMode = false;
        _syncDirty = false;
        _syncBufferedBytes = 0;
        notifyListeners();
      } else {
        _armSyncTimeout();
      }
      return;
    }

    _cancelSyncTimeout();
    _syncDirty = false;
    _syncBufferedBytes = 0;
    notifyListeners();
  }

  void _parseDirect(String data) {
    _inWrite = true;
    try {
      _parser.write(data);
    } finally {
      _inWrite = false;
    }
  }

  /// Returns the index in [data] of an unclosed `?2026h` synchronized-output
  /// opener, or `null` if [data] contains no opener or every opener is closed
  /// by a subsequent `?2026l` / `ESC c` within [data].
  int? _findUnclosedSyncStart(String data) {
    if (!data.contains('\x1b[?')) {
      return null;
    }
    var pos = 0;
    while (pos < data.length) {
      final start = _syncStartPattern.allMatches(data, pos).firstOrNull;
      if (start == null) {
        return null;
      }
      final end = _syncEndPattern.allMatches(data, start.end).firstOrNull;
      if (end == null) {
        return start.start;
      }
      pos = end.end;
    }
    return null;
  }

  /// Returns `true` when [data] is a short control-only screen-clear chunk
  /// (contains `CSI 2 J` paired with `CSI 3 J` or cursor-home, and no visible
  /// text or other escape sequences).
  bool _isBareScreenClear(String data) {
    if (data.isEmpty || data.length > _maxPendingClearBytes) {
      return false;
    }
    if (!data.contains('\x1b[2J') ||
        !_clearHomeOrScrollbackPattern.hasMatch(data)) {
      return false;
    }
    return _bareClearOnlyPattern.hasMatch(data);
  }

  void _armClearCoalesceTimer() {
    _clearCoalesceTimer?.cancel();
    if (clearCoalesceTimeout <= Duration.zero) {
      return;
    }
    _clearCoalesceTimer = Timer(clearCoalesceTimeout, _flushPendingClear);
  }

  void _cancelClearCoalesceTimer() {
    _clearCoalesceTimer?.cancel();
    _clearCoalesceTimer = null;
  }

  void _flushPendingClear() {
    _clearCoalesceTimer = null;
    if (_pendingClear.isEmpty) {
      return;
    }
    final pending = _pendingClear;
    _pendingClear = '';
    _parseDirect(pending);
    notifyListeners();
  }

  void _armSyncTimeout() {
    if (_syncTimeoutTimer != null || syncOutputTimeout <= Duration.zero) {
      return;
    }
    _syncTimeoutTimer = Timer(syncOutputTimeout, _flushSyncTimeout);
  }

  void _cancelSyncTimeout() {
    _syncTimeoutTimer?.cancel();
    _syncTimeoutTimer = null;
  }

  void _flushSyncTimeout() {
    _syncTimeoutTimer = null;
    if (!_synchronizedOutputMode) {
      return;
    }
    final pending = _syncBuffer.toString();
    _syncBuffer.clear();
    _syncScanTail = '';
    _syncBufferedBytes = 0;
    _synchronizedOutputMode = false;
    if (pending.isNotEmpty) {
      _parseDirect(pending);
      _synchronizedOutputMode = false;
    }
    if (_syncDirty || pending.isNotEmpty) {
      _syncDirty = false;
      notifyListeners();
    }
  }

  /// Sends a key event to the underlying program.
  ///
  /// See also:
  /// - [charInput]
  /// - [textInput]
  /// - [paste]
  bool keyInput(
    TerminalKey key, {
    bool shift = false,
    bool alt = false,
    bool ctrl = false,
  }) {
    final output = inputHandler?.call(
      TerminalKeyboardEvent(
        key: key,
        shift: shift,
        alt: alt,
        ctrl: ctrl,
        state: this,
        altBuffer: isUsingAltBuffer,
        platform: platform,
      ),
    );

    if (output != null) {
      onOutput?.call(output);
      return true;
    }

    return false;
  }

  /// Similary to [keyInput], but takes a character as input instead of a
  /// [TerminalKey].
  ///
  /// See also:
  /// - [keyInput]
  /// - [textInput]
  /// - [paste]
  bool charInput(int charCode, {bool alt = false, bool ctrl = false}) {
    if (ctrl) {
      // a(97) ~ z(122)
      if (charCode >= Ascii.a && charCode <= Ascii.z) {
        final output = charCode - Ascii.a + 1;
        onOutput?.call(String.fromCharCode(output));
        return true;
      }

      // [(91) ~ _(95)
      if (charCode >= Ascii.openBracket && charCode <= Ascii.underscore) {
        final output = charCode - Ascii.openBracket + 27;
        onOutput?.call(String.fromCharCode(output));
        return true;
      }
    }

    if (alt && platform != TerminalTargetPlatform.macos) {
      if (charCode >= Ascii.a && charCode <= Ascii.z) {
        final code = charCode - Ascii.a + 65;
        final input = [0x1b, code];
        onOutput?.call(String.fromCharCodes(input));
        return true;
      }
    }

    return false;
  }

  /// Sends regular text input to the underlying program.
  ///
  /// See also:
  /// - [keyInput]
  /// - [charInput]
  /// - [paste]
  void textInput(String text) {
    onOutput?.call(text);
  }

  /// Similar to [textInput], except that when the program tells the terminal
  /// that it supports [bracketedPasteMode], the text is wrapped in escape
  /// sequences to indicate that it is a paste operation. Prefer this method
  /// over [textInput] when pasting text.
  ///
  /// See also:
  /// - [textInput]
  void paste(String text) {
    if (_bracketedPasteMode) {
      onOutput?.call(_emitter.bracketedPaste(text));
    } else {
      textInput(text);
    }
  }

  // Handle a mouse event and return true if it was handled.
  bool mouseInput(
    TerminalMouseButton button,
    TerminalMouseButtonState buttonState,
    CellOffset position,
  ) {
    final output = mouseHandler?.call(
      TerminalMouseEvent(
        button: button,
        buttonState: buttonState,
        position: position,
        state: this,
        platform: platform,
      ),
    );
    if (output != null) {
      onOutput?.call(output);
      return true;
    }
    return false;
  }

  /// Resize the terminal screen. [newWidth] and [newHeight] should be greater
  /// than 0. Text reflow is currently not implemented and will be avaliable in
  /// the future.
  @override
  void resize(
    int newWidth,
    int newHeight, [
    int? pixelWidth,
    int? pixelHeight,
  ]) {
    newWidth = max(newWidth, 1);
    newHeight = max(newHeight, 1);

    onResize?.call(newWidth, newHeight, pixelWidth ?? 0, pixelHeight ?? 0);

    if (newWidth == _viewWidth && newHeight == _viewHeight) {
      return;
    }

    //we need to resize both buffers so that they are ready when we switch between them
    _altBuffer.resize(_viewWidth, _viewHeight, newWidth, newHeight);
    _mainBuffer.resize(_viewWidth, _viewHeight, newWidth, newHeight);

    _viewWidth = newWidth;
    _viewHeight = newHeight;

    if (buffer == _altBuffer) {
      buffer.clearScrollback();
    }

    _altBuffer.resetVerticalMargins();
    _mainBuffer.resetVerticalMargins();
  }

  @override
  String toString() {
    return 'Terminal(#$hashCode, $_viewWidth x $_viewHeight, ${_buffer.height} lines)';
  }

  /* Handlers */

  @override
  void writeChar(int char) {
    _precedingCodepoint = char;
    _buffer.writeChar(char);
  }

  /* SBC */

  @override
  void bell() {
    onBell?.call();
  }

  @override
  void backspaceReturn() {
    _buffer.moveCursorX(-1);
  }

  @override
  void tab() {
    final nextStop = _tabStops.find(_buffer.cursorX + 1, _viewWidth);

    if (nextStop != null) {
      _buffer.setCursorX(nextStop);
    } else {
      _buffer.setCursorX(_viewWidth - 1);
    }
  }

  @override
  void lineFeed() {
    _buffer.lineFeed();
  }

  @override
  void carriageReturn() {
    _buffer.setCursorX(0);
  }

  @override
  void shiftOut() {
    _buffer.charset.use(1);
  }

  @override
  void shiftIn() {
    _buffer.charset.use(0);
  }

  @override
  void unknownSBC(int char) {
    // no-op
  }

  /* ANSI sequence */

  @override
  void saveCursor() {
    _buffer.saveCursor();
  }

  @override
  void restoreCursor() {
    _buffer.restoreCursor();
  }

  @override
  void index() {
    _buffer.index();
  }

  @override
  void nextLine() {
    _buffer.index();
    _buffer.setCursorX(0);
  }

  @override
  void setTapStop() {
    _tabStops.setAt(_buffer.cursorX);
  }

  @override
  void reverseIndex() {
    _buffer.reverseIndex();
  }

  @override
  void designateCharset(int charset, int name) {
    _buffer.charset.designate(charset, name);
  }

  @override
  void fullReset() {
    if (!_inWrite) {
      _parser.reset();
    }
    softReset();
    _precedingCodepoint = 0;
    _lineFeedMode = false;
    _cursorBlinkMode = false;
    _mouseMode = MouseMode.none;
    _mouseReportMode = MouseReportMode.normal;
    _reportFocusMode = false;
    _altBufferMouseScrollMode = false;
    _bracketedPasteMode = false;
    _cancelSyncTimeout();
    _cancelClearCoalesceTimer();
    _pendingClear = '';
    _syncBuffer.clear();
    _syncScanTail = '';
    _synchronizedOutputMode = false;
    _syncDirty = false;
    _syncBufferedBytes = 0;
    _tabStops.reset();
    hyperlinks.clear();
    _buffer = _mainBuffer;
    for (final buf in [_mainBuffer, _altBuffer]) {
      buf.clear();
      buf.setCursor(0, 0);
      buf.resetVerticalMargins();
      buf.resetSavedCursor();
      buf.charset.reset();
    }
  }

  @override
  void unkownEscape(int char) {
    // no-op
  }

  /* CSI */

  @override
  void repeatPreviousCharacter(int count) {
    if (_precedingCodepoint == 0) {
      return;
    }

    for (var i = 0; i < count; i++) {
      _buffer.writeChar(_precedingCodepoint);
    }
  }

  @override
  void setCursor(int x, int y) {
    _buffer.setCursor(x, y);
  }

  @override
  void setCursorX(int x) {
    _buffer.setCursorX(x);
  }

  @override
  void setCursorY(int y) {
    _buffer.setCursorY(y);
  }

  @override
  void moveCursorX(int offset) {
    _buffer.moveCursorX(offset);
  }

  @override
  void moveCursorY(int n) {
    _buffer.moveCursorY(n);
  }

  @override
  void clearTabStopUnderCursor() {
    _tabStops.clearAt(_buffer.cursorX);
  }

  @override
  void clearAllTabStops() {
    _tabStops.clearAll();
  }

  @override
  void resetTabStops() {
    _tabStops.reset();
  }

  @override
  void cursorForwardTab(int count) {
    if (count <= 0) {
      count = 1;
    }
    var target = _buffer.cursorX;
    for (var i = 0; i < count; i++) {
      final nextStop = _tabStops.find(target + 1, _viewWidth);
      if (nextStop == null) {
        target = _viewWidth - 1;
        break;
      }
      target = nextStop;
    }
    _buffer.setCursorX(target);
  }

  @override
  void cursorBackwardTab(int count) {
    if (count <= 0) {
      count = 1;
    }
    var target = _buffer.cursorX;
    for (var i = 0; i < count; i++) {
      final prevStop = _tabStops.findBackward(target - 1);
      if (prevStop == null) {
        target = 0;
        break;
      }
      target = prevStop;
      if (target == 0) {
        break;
      }
    }
    _buffer.setCursorX(target);
  }

  @override
  void softReset() {
    _cursorStyle.reset();
    _cursorStyle.link = 0;
    _autoWrapMode = true;
    _originMode = false;
    _insertMode = false;
    _cursorKeysMode = false;
    _appKeypadMode = false;
    _cursorVisibleMode = true;
    _reverseDisplayMode = false;
    _buffer.resetVerticalMargins();
    _buffer.resetSavedCursor();
    _buffer.charset.reset();
  }

  @override
  void sendPrimaryDeviceAttributes() {
    onOutput?.call(_emitter.primaryDeviceAttributes());
  }

  @override
  void sendSecondaryDeviceAttributes() {
    onOutput?.call(_emitter.secondaryDeviceAttributes());
  }

  @override
  void sendTertiaryDeviceAttributes() {
    onOutput?.call(_emitter.tertiaryDeviceAttributes());
  }

  @override
  void sendOperatingStatus() {
    onOutput?.call(_emitter.operatingStatus());
  }

  @override
  void sendCursorPosition() {
    onOutput?.call(_emitter.cursorPosition(_buffer.cursorX, _buffer.cursorY));
  }

  @override
  void setMargins(int top, [int? bottom]) {
    _buffer.setVerticalMargins(top, bottom ?? viewHeight - 1);
  }

  @override
  void cursorNextLine(int amount) {
    _buffer.moveCursorY(amount);
    _buffer.setCursorX(0);
  }

  @override
  void cursorPrecedingLine(int amount) {
    _buffer.moveCursorY(-amount);
    _buffer.setCursorX(0);
  }

  @override
  void eraseDisplayBelow() {
    _buffer.eraseDisplayFromCursor();
  }

  @override
  void eraseDisplayAbove() {
    _buffer.eraseDisplayToCursor();
  }

  @override
  void eraseDisplay() {
    _buffer.eraseDisplay();
  }

  @override
  void eraseScrollbackOnly() {
    _buffer.clearScrollback();
  }

  @override
  void eraseLineRight() {
    _buffer.eraseLineFromCursor();
  }

  @override
  void eraseLineLeft() {
    _buffer.eraseLineToCursor();
  }

  @override
  void eraseLine() {
    _buffer.eraseLine();
  }

  @override
  void insertLines(int amount) {
    _buffer.insertLines(amount);
  }

  @override
  void deleteLines(int amount) {
    _buffer.deleteLines(amount);
  }

  @override
  void deleteChars(int amount) {
    _buffer.deleteChars(amount);
  }

  @override
  void scrollUp(int amount) {
    _buffer.scrollUp(amount);
  }

  @override
  void scrollDown(int amount) {
    _buffer.scrollDown(amount);
  }

  @override
  void eraseChars(int amount) {
    _buffer.eraseChars(amount);
  }

  @override
  void insertBlankChars(int amount) {
    _buffer.insertBlankChars(amount);
  }

  @override
  void sendSize() {
    onOutput?.call(_emitter.size(viewHeight, viewWidth));
  }

  @override
  void unknownCSI(int finalByte) {
    // no-op
  }

  /* Modes */

  @override
  void setInsertMode(bool enabled) {
    _insertMode = enabled;
  }

  @override
  void setLineFeedMode(bool enabled) {
    _lineFeedMode = enabled;
  }

  @override
  void setUnknownMode(int mode, bool enabled) {
    // no-op
  }

  /* DEC Private modes */

  @override
  void setCursorKeysMode(bool enabled) {
    _cursorKeysMode = enabled;
  }

  @override
  void setReverseDisplayMode(bool enabled) {
    _reverseDisplayMode = enabled;
  }

  @override
  void setOriginMode(bool enabled) {
    _originMode = enabled;
  }

  @override
  void setColumnMode(bool enabled) {
    // no-op
  }

  @override
  void setAutoWrapMode(bool enabled) {
    _autoWrapMode = enabled;
  }

  @override
  void setMouseMode(MouseMode mode) {
    _mouseMode = mode;
  }

  @override
  void setCursorBlinkMode(bool enabled) {
    _cursorBlinkMode = enabled;
  }

  @override
  void setCursorVisibleMode(bool enabled) {
    _cursorVisibleMode = enabled;
  }

  @override
  void useAltBuffer() {
    _buffer = _altBuffer;
  }

  @override
  void useMainBuffer() {
    _buffer = _mainBuffer;
  }

  @override
  void clearAltBuffer() {
    _altBuffer.clear();
  }

  @override
  void enterAltBufferAndSaveCursor() {
    if (isUsingAltBuffer) {
      return;
    }
    _mainBuffer.saveCursor();
    _altBuffer.clear();
    _buffer = _altBuffer;
  }

  @override
  void exitAltBufferAndRestoreCursor() {
    if (!isUsingAltBuffer) {
      return;
    }
    _buffer = _mainBuffer;
    _mainBuffer.restoreCursor();
  }

  @override
  void setAppKeypadMode(bool enabled) {
    _appKeypadMode = enabled;
  }

  @override
  void setReportFocusMode(bool enabled) {
    _reportFocusMode = enabled;
  }

  @override
  void setMouseReportMode(MouseReportMode mode) {
    _mouseReportMode = mode;
  }

  @override
  void setAltBufferMouseScrollMode(bool enabled) {
    _altBufferMouseScrollMode = enabled;
  }

  @override
  void setBracketedPasteMode(bool enabled) {
    _bracketedPasteMode = enabled;
  }

  @override
  void setSynchronizedOutputMode(bool enabled) {
    if (enabled) {
      _synchronizedOutputMode = true;
      return;
    }
    if (!_synchronizedOutputMode) {
      return;
    }
    _synchronizedOutputMode = false;
    _syncBufferedBytes = 0;
    if (_syncDirty && !_inWrite) {
      _syncDirty = false;
      notifyListeners();
    }
  }

  @override
  void setUnknownDecMode(int mode, bool enabled) {
    // no-op
  }

  @override
  void requestMode(int mode) {
    final status = switch (mode) {
      4 => _insertMode ? 1 : 2,
      20 => _lineFeedMode ? 1 : 2,
      _ => 0,
    };
    onOutput?.call(_emitter.modeReport(mode, status, isDecPrivate: false));
  }

  @override
  void requestDecMode(int mode) {
    final status = switch (mode) {
      1 => _cursorKeysMode ? 1 : 2,
      5 => _reverseDisplayMode ? 1 : 2,
      6 => _originMode ? 1 : 2,
      7 => _autoWrapMode ? 1 : 2,
      9 => _mouseMode == MouseMode.clickOnly ? 1 : 2,
      12 => _cursorBlinkMode ? 1 : 2,
      25 => _cursorVisibleMode ? 1 : 2,
      47 || 1047 || 1049 => isUsingAltBuffer ? 1 : 2,
      66 => _appKeypadMode ? 1 : 2,
      1000 => _mouseMode == MouseMode.upDownScroll ? 1 : 2,
      1002 => _mouseMode == MouseMode.upDownScrollDrag ? 1 : 2,
      1003 => _mouseMode == MouseMode.upDownScrollMove ? 1 : 2,
      1004 => _reportFocusMode ? 1 : 2,
      1005 => _mouseReportMode == MouseReportMode.utf ? 1 : 2,
      1006 => _mouseReportMode == MouseReportMode.sgr ? 1 : 2,
      1007 => _altBufferMouseScrollMode ? 1 : 2,
      1015 => _mouseReportMode == MouseReportMode.urxvt ? 1 : 2,
      2004 => _bracketedPasteMode ? 1 : 2,
      2026 => _synchronizedOutputMode ? 1 : 2,
      _ => 0,
    };
    onOutput?.call(_emitter.modeReport(mode, status));
  }

  /* Select Graphic Rendition (SGR) */

  @override
  void resetCursorStyle() {
    _cursorStyle.reset();
  }

  @override
  void setCursorBold() {
    _cursorStyle.setBold();
  }

  @override
  void setCursorFaint() {
    _cursorStyle.setFaint();
  }

  @override
  void setCursorItalic() {
    _cursorStyle.setItalic();
  }

  @override
  void setCursorUnderline() {
    _cursorStyle.setUnderline();
  }

  @override
  void setCursorBlink() {
    _cursorStyle.setBlink();
  }

  @override
  void setCursorInverse() {
    _cursorStyle.setInverse();
  }

  @override
  void setCursorInvisible() {
    _cursorStyle.setInvisible();
  }

  @override
  void setCursorStrikethrough() {
    _cursorStyle.setStrikethrough();
  }

  @override
  void unsetCursorBold() {
    _cursorStyle.unsetBold();
  }

  @override
  void unsetCursorFaint() {
    _cursorStyle.unsetFaint();
  }

  @override
  void unsetCursorItalic() {
    _cursorStyle.unsetItalic();
  }

  @override
  void unsetCursorUnderline() {
    _cursorStyle.unsetUnderline();
  }

  @override
  void unsetCursorBlink() {
    _cursorStyle.unsetBlink();
  }

  @override
  void unsetCursorInverse() {
    _cursorStyle.unsetInverse();
  }

  @override
  void unsetCursorInvisible() {
    _cursorStyle.unsetInvisible();
  }

  @override
  void unsetCursorStrikethrough() {
    _cursorStyle.unsetStrikethrough();
  }

  @override
  void setForegroundColor16(int color) {
    _cursorStyle.setForegroundColor16(color);
  }

  @override
  void setForegroundColor256(int index) {
    _cursorStyle.setForegroundColor256(index);
  }

  @override
  void setForegroundColorRgb(int r, int g, int b) {
    _cursorStyle.setForegroundColorRgb(r, g, b);
  }

  @override
  void resetForeground() {
    _cursorStyle.resetForegroundColor();
  }

  @override
  void setBackgroundColor16(int color) {
    _cursorStyle.setBackgroundColor16(color);
  }

  @override
  void setBackgroundColor256(int index) {
    _cursorStyle.setBackgroundColor256(index);
  }

  @override
  void setBackgroundColorRgb(int r, int g, int b) {
    _cursorStyle.setBackgroundColorRgb(r, g, b);
  }

  @override
  void resetBackground() {
    _cursorStyle.resetBackgroundColor();
  }

  @override
  void unsupportedStyle(int param) {
    // no-op
  }

  /* OSC */

  @override
  void setTitle(String name) {
    onTitleChange?.call(name);
  }

  @override
  void setIconName(String name) {
    onIconChange?.call(name);
  }

  @override
  void queryForegroundColor() {
    final color = foregroundColor;
    if (color == null) return;
    final argb = color.toARGB32();
    onOutput?.call(_emitter.colorReport(
      10,
      (argb >> 16) & 0xff,
      (argb >> 8) & 0xff,
      argb & 0xff,
    ));
  }

  @override
  void queryBackgroundColor() {
    final color = backgroundColor;
    if (color == null) return;
    final argb = color.toARGB32();
    onOutput?.call(_emitter.colorReport(
      11,
      (argb >> 16) & 0xff,
      (argb >> 8) & 0xff,
      argb & 0xff,
    ));
  }

  @override
  void setHyperlink(String params, String uri) {
    _cursorStyle.link = uri.isEmpty ? 0 : hyperlinks.open(uri);
  }

  /// The absolute `http://`, `https://`, or `file://` URI of the OSC 8
  /// hyperlink covering the cell at [offset] in the active buffer, or null when
  /// the cell has no hyperlink, its target is another scheme, or [offset] is
  /// out of range.
  String? linkAt(CellOffset offset) {
    final lines = _buffer.lines;
    if (offset.y < 0 || offset.y >= lines.length) return null;
    final line = lines[offset.y];
    if (offset.x < 0 || offset.x >= line.length) return null;
    var x = offset.x;
    // The trailing half of a wide glyph carries no link of its own.
    if (x > 0 && line.getCodePoint(x) == 0 && line.getWidth(x - 1) == 2) {
      x--;
    }
    final uri = hyperlinks.uriOf(line.getLink(x));
    if (uri == null) return null;
    final parsed = Uri.tryParse(uri);
    if (parsed == null) return null;
    switch (parsed.scheme) {
      case 'http' || 'https':
        if (parsed.host.isEmpty) return null;
      case 'file':
        if (parsed.path.isEmpty) return null;
        // Require the hierarchical `file://` form with a path slash after the
        // authority and before any query (`?`) or fragment (`#`), rejecting
        // degenerate `file://`, `file://host`, `file://#a/b`, `file://?a=/b`,
        // and opaque `file:relative`.
        if (uri.length < 8 ||
            uri.substring(0, 7).toLowerCase() != 'file://') {
          return null;
        }
        final queryIdx = uri.indexOf('?', 7);
        final fragIdx = uri.indexOf('#', 7);
        var authorityAndPathEnd = uri.length;
        if (queryIdx >= 0 && queryIdx < authorityAndPathEnd) {
          authorityAndPathEnd = queryIdx;
        }
        if (fragIdx >= 0 && fragIdx < authorityAndPathEnd) {
          authorityAndPathEnd = fragIdx;
        }
        final slashIdx = uri.indexOf('/', 7);
        if (slashIdx < 0 || slashIdx >= authorityAndPathEnd) {
          return null;
        }
      default:
        return null;
    }
    return uri;
  }

  @override
  void unknownOSC(String ps, List<String> pt) {
    onPrivateOSC?.call(ps, pt);
  }
}
