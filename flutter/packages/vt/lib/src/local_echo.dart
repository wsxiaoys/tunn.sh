import 'dart:async';
import 'dart:collection';
import 'dart:math' as math;

/// A single speculatively echoed cell rendered over the authoritative terminal
/// grid at `(col, overlay.row)`.
final class LocalEchoCell {
  const LocalEchoCell({
    required this.col,
    required this.text,
    this.isErase = false,
  });

  /// 0-based column index on the active row.
  final int col;

  /// Character to draw (`' '` when [isErase] is `true`).
  final String text;

  /// Whether this cell represents a speculative backspace erasing an
  /// already-confirmed character.
  final bool isErase;

  @override
  bool operator ==(Object other) {
    if (identical(this, other)) return true;
    return other is LocalEchoCell &&
        other.col == col &&
        other.text == text &&
        other.isErase == isErase;
  }

  @override
  int get hashCode => Object.hash(col, text, isErase);

  @override
  String toString() =>
      'LocalEchoCell(col: $col, text: "$text", isErase: $isErase)';
}

/// Immutable render snapshot of all currently visible speculative local echo
/// predictions and the projected cursor position.
final class LocalEchoOverlay {
  LocalEchoOverlay({
    required this.row,
    required List<LocalEchoCell> cells,
    required this.cursorCol,
    required this.cursorRow,
  }) : cells = List<LocalEchoCell>.unmodifiable(cells);

  /// 0-based active viewport row containing the predicted cells.
  final int row;

  /// Predicted cells ordered by ascending [LocalEchoCell.col].
  final List<LocalEchoCell> cells;

  /// 0-based projected cursor column.
  final int cursorCol;

  /// 0-based projected cursor row.
  final int cursorRow;

  /// Whether there are no predicted cells to render.
  bool get isEmpty => cells.isEmpty;

  /// Whether there is at least one predicted cell to render.
  bool get isNotEmpty => cells.isNotEmpty;

  @override
  bool operator ==(Object other) {
    if (identical(this, other)) return true;
    if (other is! LocalEchoOverlay ||
        other.row != row ||
        other.cursorCol != cursorCol ||
        other.cursorRow != cursorRow ||
        other.cells.length != cells.length) {
      return false;
    }
    for (var i = 0; i < cells.length; i++) {
      if (other.cells[i] != cells[i]) return false;
    }
    return true;
  }

  @override
  int get hashCode => Object.hash(row, cursorCol, cursorRow, Object.hashAll(cells));

  @override
  String toString() =>
      'LocalEchoOverlay(row: $row, cells: $cells, cursor: ($cursorCol, $cursorRow))';
}

/// Lightweight snapshot of the terminal state needed by [LocalEchoEngine] to
/// anchor predictions and reconcile server output.
final class LocalEchoTerminalState {
  const LocalEchoTerminalState({
    required this.cursorX,
    required this.cursorY,
    required this.cols,
    required this.rows,
    required this.isAltScreen,
    required this.isCursorVisible,
    this.isVtGround = true,
  });

  final int cursorX;
  final int cursorY;
  final int cols;
  final int rows;
  final bool isAltScreen;
  final bool isCursorVisible;
  final bool isVtGround;
}

enum _OpKind { insert, backspace }

final class _PendingOp {
  const _PendingOp.insert(this.char, this.sentAt) : kind = _OpKind.insert;

  const _PendingOp.backspace(this.sentAt)
    : kind = _OpKind.backspace,
      char = '';

  final _OpKind kind;
  final String char;
  final DateTime sentAt;

  bool get isInsert => kind == _OpKind.insert;
  bool get isBackspace => kind == _OpKind.backspace;
}

enum _TokenKind { char, bs, el0, dch }

final class _EchoToken {
  const _EchoToken.char(this.char) : kind = _TokenKind.char, count = 1;
  const _EchoToken.bs() : kind = _TokenKind.bs, char = '', count = 1;
  const _EchoToken.el0() : kind = _TokenKind.el0, char = '', count = 1;
  const _EchoToken.dch(this.count) : kind = _TokenKind.dch, char = '';

  final _TokenKind kind;
  final String char;
  final int count;
}

/// Mosh-style speculative local echo state machine.
///
/// Predicts printable ASCII insertions and single-line backspaces on high-RTT
/// links, reconciles predictions against server stdout and terminal cursor
/// state, and automatically rolls back and mutes on password/no-echo prompts,
/// alternate-screen TUIs, hidden cursors, or mismatched server output.
class LocalEchoEngine {
  LocalEchoEngine({
    this.activationRttThreshold = const Duration(milliseconds: 80),
    this.deactivationRttThreshold = const Duration(milliseconds: 50),
    this.pendingRevealDelay = const Duration(milliseconds: 100),
    this.noEchoTimeout = const Duration(milliseconds: 1000),
    DateTime Function()? clock,
    void Function()? onChanged,
  }) : _clock = clock ?? DateTime.now,
       _onChanged = onChanged;

  /// Effective RTT at or above which immediate local echo activates.
  final Duration activationRttThreshold;

  /// Hysteresis RTT at or below which immediate local echo deactivates.
  final Duration deactivationRttThreshold;

  /// Delay after which an unconfirmed keystroke is revealed even when RTT was
  /// previously low.
  final Duration pendingRevealDelay;

  /// Base timeout before assuming a no-echo prompt (e.g. password entry) and
  /// rolling back into muted backoff.
  final Duration noEchoTimeout;

  final DateTime Function() _clock;
  void Function()? _onChanged;

  final Queue<_PendingOp> _pending = Queue<_PendingOp>();

  LocalEchoOverlay? _overlay;
  Duration? _srtt;
  Duration? _routeRtt;
  bool _rttActive = false;
  bool _revealTriggered = false;
  bool _muted = false;
  bool _disposed = false;
  bool _lineOverflowed = false;
  bool _expectingBackspaceEraseTail = false;

  int _anchorX = 0;
  int _anchorY = 0;
  int _cols = 0;
  int _rows = 0;

  Timer? _revealTimer;
  Timer? _noEchoTimer;

  /// Current visual overlay to paint, or `null` when nothing should be drawn.
  LocalEchoOverlay? get overlay => _overlay;

  /// Whether immediate local echo is currently active based on RTT hysteresis
  /// or the pending reveal timer.
  bool get isActive => _rttActive || _revealTriggered;

  /// Whether predictions are currently suppressed due to a no-echo timeout or
  /// server mismatch.
  bool get isMuted => _muted;

  /// Measured smoothed round-trip time from confirmed keystroke echoes, if any.
  Duration? get srtt => _srtt;

  /// External transport RTT hint supplied via [updateRouteRtt].
  Duration? get routeRtt => _routeRtt;

  /// Number of unconfirmed operations waiting for server echo.
  int get pendingCount => _pending.length;

  Duration? get _effectiveRtt => _srtt ?? _routeRtt;

  bool get _shouldShowOverlay =>
      _pending.isNotEmpty && !_muted && (_rttActive || _revealTriggered);

  Duration get _effectiveNoEchoTimeout {
    final baseMs = noEchoTimeout.inMilliseconds;
    final rtt = _effectiveRtt;
    final rttBasedMs = rtt != null ? rtt.inMilliseconds * 3 : 0;
    final upperMs = math.max(baseMs, 3000);
    final ms = math.max(baseMs, rttBasedMs).clamp(baseMs, upperMs);
    return Duration(milliseconds: ms);
  }

  /// Updates the external transport RTT hint (e.g. from tunnel route probes).
  ///
  /// Measured [srtt] is preferred once available; [routeRtt] allows high-RTT
  /// links to activate immediately from the very first keystroke while keeping
  /// low-RTT LAN links inactive.
  void updateRouteRtt(Duration? rtt) {
    if (_disposed) return;
    _routeRtt = (rtt != null && rtt > Duration.zero) ? rtt : null;
    _updateActiveFromRtt();
    if (_pending.isNotEmpty && !_muted) {
      _ensureTimers();
      _recomputeOverlayAndNotify();
    }
  }

  /// Records printable user input for speculative prediction.
  void recordPrintable(String text, LocalEchoTerminalState state) {
    if (_disposed || text.isEmpty) return;

    if (!_isPredictableState(state)) {
      clear();
      return;
    }

    if (!_isPrintableAscii(text)) {
      clear(resetMute: text.contains('\r') || text.contains('\n'));
      return;
    }

    if (_muted) {
      return;
    }

    _prepareAnchor(state);
    if (_lineOverflowed) {
      return;
    }

    var col = _projectedCursorCol();
    final now = _clock();
    var added = false;

    for (var i = 0; i < text.length; i++) {
      if (col >= _cols - 1) {
        _lineOverflowed = true;
        break;
      }
      _pending.addLast(_PendingOp.insert(text[i], now));
      col += 1;
      added = true;
    }

    if (added) {
      _ensureTimers();
      _recomputeOverlayAndNotify();
    }
  }

  /// Records a Backspace keystroke for speculative prediction.
  void recordBackspace(LocalEchoTerminalState state) {
    if (_disposed) return;

    if (!_isPredictableState(state)) {
      clear();
      return;
    }

    if (_muted) {
      return;
    }

    _prepareAnchor(state);
    if (_lineOverflowed) {
      return;
    }

    final col = _projectedCursorCol();
    if (col <= 0) {
      return;
    }

    _pending.addLast(_PendingOp.backspace(_clock()));
    _ensureTimers();
    _recomputeOverlayAndNotify();
  }

  /// Records non-echoing or structural input (Enter, Ctrl chords, Tab, arrows,
  /// escape sequences, paste, etc.).
  ///
  /// Clears pending predictions immediately. When [isEnter] is `true`, resets
  /// any muted backoff so the next command prompt can predict again.
  void recordNonEchoInput({bool isEnter = false}) {
    if (_disposed) return;
    clear(resetMute: isEnter);
  }

  /// Reconciles a chunk of server stdout and the resulting terminal state
  /// transition against pending speculative predictions.
  void onServerOutput({
    required LocalEchoTerminalState before,
    required LocalEchoTerminalState after,
    required String filteredOutput,
    String? Function(int col, int row)? readCellText,
  }) {
    if (_disposed) return;

    if (after.isAltScreen || !after.isCursorVisible) {
      clear();
      return;
    }

    if (_pending.isEmpty) {
      return;
    }

    if (before.cols != after.cols || before.rows != after.rows) {
      clear();
      return;
    }

    if (before.cursorY != after.cursorY || !after.isVtGround) {
      _rollbackAndMute();
      return;
    }

    final now = _clock();
    final tokens = _tokenizeEchoOutput(filteredOutput);
    int? confirmedCount;
    var nextExpectingTail = false;

    if (tokens != null) {
      final tokenResult = _tryReconcileTokens(
        tokens: tokens,
        before: before,
        after: after,
        readCellText: readCellText,
      );
      if (tokenResult != null) {
        confirmedCount = tokenResult.confirmedCount;
        nextExpectingTail = tokenResult.expectingTail;
      }
    }

    if (confirmedCount == null) {
      final gridCount = _tryReconcileFromGrid(
        before: before,
        after: after,
        filteredOutput: filteredOutput,
        readCellText: readCellText,
        tokensFailed: tokens != null,
      );
      if (gridCount == null) {
        _rollbackAndMute();
        return;
      }
      if (gridCount == 0) {
        // Benign TUI redraw (e.g. status bar/spinner) with unchanged cursor;
        // keep pending predictions and existing no-echo timer intact.
        return;
      }
      confirmedCount = gridCount;
      nextExpectingTail = false;
    }

    for (var i = 0; i < confirmedCount; i++) {
      _confirmFrontOp(now);
    }
    _expectingBackspaceEraseTail = nextExpectingTail;

    if (_pending.isEmpty) {
      _cancelTimers();
      _revealTriggered = false;
      _lineOverflowed = false;
      _expectingBackspaceEraseTail = false;
      _setOverlay(null);
      return;
    }

    // Re-anchor remaining pending ops to the new authoritative cursor.
    _anchorX = after.cursorX;
    _anchorY = after.cursorY;
    _cols = after.cols;
    _rows = after.rows;
    _rescheduleNoEchoTimer(now);
    _recomputeOverlayAndNotify();
  }

  ({int confirmedCount, bool expectingTail})? _tryReconcileTokens({
    required List<_EchoToken> tokens,
    required LocalEchoTerminalState before,
    required LocalEchoTerminalState after,
    required String? Function(int col, int row)? readCellText,
  }) {
    final ops = _pending.toList(growable: false);
    var pendingIdx = 0;
    var tokenIndex = 0;
    var simX = before.cursorX;
    var expectingTail = _expectingBackspaceEraseTail;
    final verifiedInserts = <int, String>{};

    if (expectingTail) {
      if (tokenIndex + 1 < tokens.length &&
          tokens[tokenIndex].kind == _TokenKind.char &&
          tokens[tokenIndex].char == ' ' &&
          tokens[tokenIndex + 1].kind == _TokenKind.bs) {
        tokenIndex += 2;
      } else if (tokenIndex < tokens.length &&
          (tokens[tokenIndex].kind == _TokenKind.el0 ||
              (tokens[tokenIndex].kind == _TokenKind.dch &&
                  tokens[tokenIndex].count == 1))) {
        tokenIndex += 1;
      }
      expectingTail = false;
    }

    while (tokenIndex < tokens.length && pendingIdx < ops.length) {
      final op = ops[pendingIdx];
      final token = tokens[tokenIndex];

      if (op.isInsert) {
        if (token.kind == _TokenKind.char && token.char == op.char) {
          tokenIndex += 1;
          verifiedInserts[simX] = op.char;
          simX += 1;
          pendingIdx += 1;
        } else {
          return null;
        }
      } else {
        // Backspace op.
        if (token.kind == _TokenKind.bs) {
          // Check for batched backspace erase: k BS + k spaces + k BS.
          final batchLen = _matchBatchedBackspaceErase(tokens, tokenIndex);
          if (batchLen > 1 && _hasLeadingBackspacesIn(ops, pendingIdx, batchLen)) {
            tokenIndex += batchLen * 3;
            for (var b = 0; b < batchLen; b++) {
              simX -= 1;
              verifiedInserts.remove(simX);
              pendingIdx += 1;
            }
            continue;
          }

          tokenIndex += 1;
          simX -= 1;
          verifiedInserts.remove(simX);

          // Consume optional inline erase tail (` \b`, `\x1b[K`, `\x1b[P`).
          if (tokenIndex + 1 < tokens.length &&
              tokens[tokenIndex].kind == _TokenKind.char &&
              tokens[tokenIndex].char == ' ' &&
              tokens[tokenIndex + 1].kind == _TokenKind.bs) {
            tokenIndex += 2;
          } else if (tokenIndex < tokens.length &&
              (tokens[tokenIndex].kind == _TokenKind.el0 ||
                  (tokens[tokenIndex].kind == _TokenKind.dch &&
                      tokens[tokenIndex].count == 1))) {
            tokenIndex += 1;
          } else if (tokenIndex == tokens.length) {
            expectingTail = true;
          }

          pendingIdx += 1;
        } else {
          return null;
        }
      }
    }

    // If pending ops remain, cursor must land exactly where simulated.
    if (pendingIdx < ops.length && simX != after.cursorX) {
      return null;
    }

    // When all tokens were consumed by confirmed ops, verify cursor and cell
    // contents against the terminal buffer.
    if (tokenIndex == tokens.length) {
      if (simX != after.cursorX) {
        return null;
      }
      if (readCellText != null && verifiedInserts.isNotEmpty) {
        for (final entry in verifiedInserts.entries) {
          final actual = readCellText(entry.key, after.cursorY);
          if (actual == null) continue;
          final expected = entry.value;
          final matches =
              actual == expected || (expected == ' ' && actual.isEmpty);
          if (!matches) {
            return null;
          }
        }
      }
    }

    return (confirmedCount: pendingIdx, expectingTail: expectingTail);
  }

  /// Grid-based fallback reconciliation for TUIs that emit full-screen cursor
  /// positioning, status-bar updates, or borders alongside echoed input.
  ///
  /// Requires [readCellText] so every confirmed cell is verified against the
  /// authoritative terminal buffer.
  int? _tryReconcileFromGrid({
    required LocalEchoTerminalState before,
    required LocalEchoTerminalState after,
    required String filteredOutput,
    required String? Function(int col, int row)? readCellText,
    required bool tokensFailed,
  }) {
    if (readCellText == null) {
      return null;
    }

    final deltaX = after.cursorX - before.cursorX;
    if (deltaX == 0) {
      // Allow a complex TUI redraw chunk (where tokenization returned null)
      // that did not move the cursor and did not emit BEL (rejection bell).
      if (!tokensFailed && !filteredOutput.contains('\x07')) {
        return 0;
      }
      return null;
    }

    if (deltaX > 0) {
      if (_pending.length < deltaX) {
        return null;
      }
      var i = 0;
      for (final op in _pending) {
        if (!op.isInsert) return null;
        final actual = readCellText(before.cursorX + i, after.cursorY);
        if (actual == null) return null;
        final expected = op.char;
        final matches =
            actual == expected || (expected == ' ' && actual.isEmpty);
        if (!matches) return null;
        i += 1;
        if (i == deltaX) break;
      }
      return deltaX;
    }

    // deltaX < 0: verify leading backspaces erased the cells.
    final k = -deltaX;
    if (_pending.length < k) {
      return null;
    }
    var i = 0;
    for (final op in _pending) {
      if (!op.isBackspace) return null;
      final actual = readCellText(after.cursorX + i, after.cursorY);
      if (actual == null) return null;
      if (actual.isNotEmpty && actual != ' ') return null;
      i += 1;
      if (i == k) break;
    }
    return k;
  }

  /// Clears all pending predictions and the rendered overlay.
  void clear({bool resetMute = false}) {
    _pending.clear();
    _cancelTimers();
    _revealTriggered = false;
    _lineOverflowed = false;
    _expectingBackspaceEraseTail = false;
    if (resetMute) {
      _muted = false;
    }
    _setOverlay(null);
  }

  /// Cancels all timers and releases callbacks.
  void dispose() {
    _disposed = true;
    _cancelTimers();
    _pending.clear();
    _overlay = null;
    _onChanged = null;
  }

  bool _isPredictableState(LocalEchoTerminalState state) {
    return !state.isAltScreen &&
        state.isCursorVisible &&
        state.isVtGround &&
        state.cols > 1 &&
        state.rows > 0 &&
        state.cursorX >= 0 &&
        state.cursorX < state.cols &&
        state.cursorY >= 0 &&
        state.cursorY < state.rows;
  }

  void _prepareAnchor(LocalEchoTerminalState state) {
    if (_pending.isEmpty) {
      _anchorX = state.cursorX;
      _anchorY = state.cursorY;
      _cols = state.cols;
      _rows = state.rows;
      _lineOverflowed = false;
    } else if (state.cursorX != _anchorX ||
        state.cursorY != _anchorY ||
        state.cols != _cols ||
        state.rows != _rows) {
      clear();
      _anchorX = state.cursorX;
      _anchorY = state.cursorY;
      _cols = state.cols;
      _rows = state.rows;
      _lineOverflowed = false;
    }
  }

  int _projectedCursorCol() {
    var col = _anchorX;
    for (final op in _pending) {
      if (op.isInsert) {
        col += 1;
      } else {
        col = math.max(0, col - 1);
      }
    }
    return col;
  }

  void _confirmFrontOp(DateTime now) {
    final op = _pending.removeFirst();
    final sample = now.difference(op.sentAt);
    if (!sample.isNegative) {
      _recordRttSample(sample);
    }
  }

  void _recordRttSample(Duration sample) {
    if (_srtt == null) {
      _srtt = sample;
    } else {
      final blendedUs = (_srtt!.inMicroseconds * 3 + sample.inMicroseconds) ~/ 4;
      _srtt = Duration(microseconds: blendedUs);
    }
    _updateActiveFromRtt();
  }

  void _updateActiveFromRtt() {
    final effective = _effectiveRtt;
    if (effective == null) {
      _rttActive = false;
      return;
    }
    if (!_rttActive && effective >= activationRttThreshold) {
      _rttActive = true;
    } else if (_rttActive && effective <= deactivationRttThreshold) {
      _rttActive = false;
    }
  }

  void _ensureTimers() {
    if (!_rttActive && !_revealTriggered) {
      _revealTimer ??= Timer(pendingRevealDelay, _onRevealTimer);
    }
    _noEchoTimer ??= Timer(_effectiveNoEchoTimeout, _onNoEchoTimeout);
  }

  void _rescheduleNoEchoTimer(DateTime now) {
    _noEchoTimer?.cancel();
    _noEchoTimer = null;
    if (_pending.isEmpty) return;
    final elapsed = now.difference(_pending.first.sentAt);
    final remaining = _effectiveNoEchoTimeout - elapsed;
    if (remaining <= Duration.zero) {
      _rollbackAndMute();
      return;
    }
    _noEchoTimer = Timer(remaining, _onNoEchoTimeout);
  }

  void _cancelTimers() {
    _revealTimer?.cancel();
    _revealTimer = null;
    _noEchoTimer?.cancel();
    _noEchoTimer = null;
  }

  void _onRevealTimer() {
    _revealTimer = null;
    if (_disposed || _pending.isEmpty || _muted) return;
    _revealTriggered = true;
    _recomputeOverlayAndNotify();
  }

  void _onNoEchoTimeout() {
    _noEchoTimer = null;
    if (_disposed || _pending.isEmpty) return;
    _rollbackAndMute();
  }

  void _rollbackAndMute() {
    _muted = true;
    clear();
  }

  void _recomputeOverlayAndNotify() {
    if (!_shouldShowOverlay) {
      _setOverlay(null);
      return;
    }

    final cellMap = <int, LocalEchoCell>{};
    var col = _anchorX;
    for (final op in _pending) {
      if (op.isInsert) {
        if (col >= 0 && col < _cols) {
          cellMap[col] = LocalEchoCell(col: col, text: op.char);
        }
        col += 1;
      } else {
        if (col > 0) {
          col -= 1;
          if (col >= _anchorX) {
            cellMap.remove(col);
          } else {
            cellMap[col] = LocalEchoCell(col: col, text: ' ', isErase: true);
          }
        }
      }
    }

    if (cellMap.isEmpty) {
      _setOverlay(null);
      return;
    }

    final sortedCols = cellMap.keys.toList()..sort();
    final cells = [for (final c in sortedCols) cellMap[c]!];
    final clampedCursorCol = math.min(math.max(col, 0), math.max(0, _cols - 1));
    _setOverlay(
      LocalEchoOverlay(
        row: _anchorY,
        cells: cells,
        cursorCol: clampedCursorCol,
        cursorRow: _anchorY,
      ),
    );
  }

  void _setOverlay(LocalEchoOverlay? next) {
    if (_overlay == next) return;
    _overlay = next;
    _onChanged?.call();
  }

  bool _hasLeadingBackspacesIn(List<_PendingOp> ops, int start, int count) {
    if (ops.length - start < count) return false;
    for (var i = 0; i < count; i++) {
      if (!ops[start + i].isBackspace) return false;
    }
    return true;
  }

  int _matchBatchedBackspaceErase(List<_EchoToken> tokens, int start) {
    var k = 0;
    while (start + k < tokens.length &&
        tokens[start + k].kind == _TokenKind.bs) {
      k += 1;
    }
    if (k <= 1 || start + k * 3 > tokens.length) {
      return 0;
    }
    for (var i = 0; i < k; i++) {
      final spaceTok = tokens[start + k + i];
      final bsTok = tokens[start + k * 2 + i];
      if (spaceTok.kind != _TokenKind.char ||
          spaceTok.char != ' ' ||
          bsTok.kind != _TokenKind.bs) {
        return 0;
      }
    }
    return k;
  }

  static bool _isPrintableAscii(String text) {
    for (var i = 0; i < text.length; i++) {
      final cu = text.codeUnitAt(i);
      if (cu < 0x20 || cu > 0x7E) {
        return false;
      }
    }
    return true;
  }

  /// Upper bound on CSI `D` (`CUB`) repeat counts accepted by
  /// [_tokenizeEchoOutput]; larger values fall back to grid reconciliation
  /// rather than allocating an unbounded list of backspace tokens.
  static const int _maxCubRepeatCount = 256;

  /// Parses [output] into echo tokens, returning `null` if any unexpected
  /// control character or escape sequence is encountered.
  static List<_EchoToken>? _tokenizeEchoOutput(String output) {
    final tokens = <_EchoToken>[];
    var i = 0;
    final len = output.length;

    while (i < len) {
      final cu = output.codeUnitAt(i);

      // Printable ASCII.
      if (cu >= 0x20 && cu <= 0x7E) {
        tokens.add(_EchoToken.char(output[i]));
        i += 1;
        continue;
      }

      // Backspace.
      if (cu == 0x08) {
        tokens.add(const _EchoToken.bs());
        i += 1;
        continue;
      }

      // Escape sequence: only allow benign CSI sequences (SGR `m`, EL `K`/`0K`,
      // CUB `D`, DCH `P`, synchronized output `?2026h`/`?2026l`, and cursor
      // visibility `?25h`/`?25l`).
      if (cu == 0x1B) {
        if (i + 1 >= len || output.codeUnitAt(i + 1) != 0x5B) {
          return null;
        }
        var j = i + 2;
        while (j < len) {
          final b = output.codeUnitAt(j);
          if (b >= 0x40 && b <= 0x7E) {
            break;
          }
          // Parameter bytes (0x30-0x3F) and intermediate bytes (0x20-0x2F).
          if (b < 0x20 || b > 0x3F) {
            return null;
          }
          j += 1;
        }
        if (j >= len) {
          return null;
        }
        final finalByte = output.codeUnitAt(j);
        final params = output.substring(i + 2, j);
        i = j + 1;

        if (finalByte == 0x6D) {
          // SGR (`m`): styling only, skip.
          if (!_isValidSgrParams(params)) return null;
          continue;
        }
        if (finalByte == 0x4B) {
          // EL (`K` or `0K`): erase to end of line.
          if (params.isEmpty || params == '0') {
            tokens.add(const _EchoToken.el0());
            continue;
          }
          return null;
        }
        if (finalByte == 0x44) {
          // CUB (`D` or `<n>D`): cursor backward.
          final n = params.isEmpty ? 1 : int.tryParse(params);
          if (n == null || n <= 0 || n > _maxCubRepeatCount) return null;
          for (var c = 0; c < n; c++) {
            tokens.add(const _EchoToken.bs());
          }
          continue;
        }
        if (finalByte == 0x50) {
          // DCH (`P` or `<n>P`): delete character.
          final n = params.isEmpty ? 1 : int.tryParse(params);
          if (n == null || n <= 0) return null;
          tokens.add(_EchoToken.dch(n));
          continue;
        }
        if ((finalByte == 0x68 || finalByte == 0x6C) &&
            (params == '?2026' || params == '?25')) {
          // Synchronized output (?2026) and cursor visibility (?25) markers:
          // benign when the final state still has a visible cursor.
          continue;
        }
        return null;
      }

      // Any other control character or non-ASCII output.
      return null;
    }

    return tokens;
  }

  static bool _isValidSgrParams(String params) {
    for (var i = 0; i < params.length; i++) {
      final cu = params.codeUnitAt(i);
      final isDigit = cu >= 0x30 && cu <= 0x39;
      if (!isDigit && cu != 0x3B && cu != 0x3A) {
        return false;
      }
    }
    return true;
  }
}
