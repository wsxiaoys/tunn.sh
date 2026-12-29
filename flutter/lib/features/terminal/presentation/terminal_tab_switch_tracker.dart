import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';

/// Terminal reset sequence emitted by the Go node (`protoSwitchReset` in
/// `internal/node/session_proto.go`) before replaying the newly selected tab on
/// reset-on-switch muxers (`rex`, `hc`, `tuios`).
const String terminalSwitchResetMarker =
    '\x1b[?1049l\x1b[?1047l'
    '\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1006l\x1b[?1007l\x1b[?2004l\x1b[?2026l'
    '\x1b[?1l\x1b[?6l\x1b[?7h\x1b[?25h\x1b[?66l\x1b[4l'
    '\x1b[r\x1b[0m'
    '\x1b[2J\x1b[3J\x1b[H';

/// Whether [muxer] retargets the SSH session stream on tab switch by writing
/// `protoSwitchReset` ([terminalSwitchResetMarker]) before replaying the target
/// tab.
bool muxerEmitsSwitchReset(String muxer) {
  switch (muxer.trim().toLowerCase()) {
    case 'rex':
    case 'hc':
    case 'tuios':
      return true;
    default:
      return false;
  }
}

/// Tracks in-flight tab-switch overlay state, redraw-grace waiting, and
/// silent-reconnect pending tab selection.
class TerminalTabSwitchTracker {
  TerminalTabSwitchTracker({
    required this.switchRedrawGrace,
    this.switchResetGrace = const Duration(milliseconds: 2500),
    this.switchSyncOutputGrace = const Duration(milliseconds: 1200),
    required this._onNotifyStatus,
    this._onTabSwitchReady,
    this._onCleared,
    this._isSynchronizedOutputActive,
    this._isVtGround,
  });

  final Duration switchRedrawGrace;
  final Duration switchResetGrace;
  final Duration switchSyncOutputGrace;
  final VoidCallback _onNotifyStatus;
  final void Function(String tabId, String reason, int elapsedMs)?
  _onTabSwitchReady;
  final VoidCallback? _onCleared;
  final bool Function()? _isSynchronizedOutputActive;
  final bool Function()? _isVtGround;

  // Target tab id while a switch (from Room/Inbox or the in-terminal tab
  // selector) is in flight or waiting for the new tab's first redraw bytes.
  // Keeps the terminal surface covered until the target tab draws; stale
  // previous-tab cwd/branch are replaced immediately by the target tab's known
  // directory (or cleared when unknown).
  String? _switchingTabId;
  String? _switchingTabTitle;
  bool _isCreatingTab = false;
  String? _switchingPreviewSnippet;
  String? _switchingPreviewTimestamp;
  AgentState? _switchingPreviewAlertState;
  bool _awaitingSwitchRedraw = false;
  bool _initialTabRedraw = false;
  bool _needsReconnectTabSelect = false;
  bool _expectSwitchReset = false;
  bool _sawSwitchReset = false;
  bool _sawPostResetOutput = false;
  bool _sawSyncOutputRedraw = false;
  bool _armedSyncOutputTimer = false;
  bool _ignoreInFlightReset = false;
  String _resetMarkerTail = '';
  Stopwatch? _switchStopwatch;
  Timer? _switchRedrawTimer;
  bool _disposed = false;

  bool get isSwitchingTab => _switchingTabId != null;

  bool get isCreatingTab => _isCreatingTab;

  bool get isAwaitingSwitchRedraw => _awaitingSwitchRedraw;

  String? get switchingTabId => _switchingTabId;

  String? get switchingTabTitle => _switchingTabTitle;

  String? get switchingPreviewSnippet => _switchingPreviewSnippet;

  String? get switchingPreviewTimestamp => _switchingPreviewTimestamp;

  AgentState? get switchingPreviewAlertState => _switchingPreviewAlertState;

  bool get needsReconnectTabSelect => _needsReconnectTabSelect;

  /// Begins tracking a jump to [tabId], returning whether any switch display
  /// field changed.
  bool begin(
    String tabId, {
    String? resolvedTitle,
    String? previewSnippet,
    String? previewTimestamp,
    AgentState? previewAlertState,
  }) {
    if (_disposed) {
      return false;
    }
    final trimmedPreview = previewSnippet?.trim() ?? '';
    final resolvedSnippet = trimmedPreview.isEmpty ? null : trimmedPreview;
    final resolvedTimestamp = resolvedSnippet == null ? null : previewTimestamp;
    final resolvedAlertState = resolvedSnippet == null
        ? null
        : previewAlertState;
    final sameTarget = _switchingTabId == tabId;
    final ignoreInFlightReset = _hasPendingReset(sameTarget: sameTarget);
    final switchChanged =
        !sameTarget ||
        _switchingTabTitle != resolvedTitle ||
        _isCreatingTab ||
        _switchingPreviewSnippet != resolvedSnippet ||
        _switchingPreviewTimestamp != resolvedTimestamp ||
        _switchingPreviewAlertState != resolvedAlertState ||
        _awaitingSwitchRedraw;
    if (!sameTarget || _switchStopwatch == null) {
      _switchStopwatch = Stopwatch()..start();
    }
    _switchingTabId = tabId;
    _switchingTabTitle = resolvedTitle;
    _isCreatingTab = false;
    _switchingPreviewSnippet = resolvedSnippet;
    _switchingPreviewTimestamp = resolvedTimestamp;
    _switchingPreviewAlertState = resolvedAlertState;
    _resetRedrawState(ignoreInFlightReset: ignoreInFlightReset);
    return switchChanged;
  }

  /// Transitions or starts switch tracking when a `selectTab` RPC is sent.
  void startSelect(
    String id, {
    String? tabTitle,
    bool hasInFlightActions = false,
  }) {
    if (_disposed) {
      return;
    }
    final sameTarget = _switchingTabId == id;
    final hadPendingReset = _hasPendingReset(sameTarget: sameTarget);
    final preservedTitle = sameTarget ? _switchingTabTitle : null;
    final preservedSnippet = sameTarget ? _switchingPreviewSnippet : null;
    final preservedTimestamp = sameTarget ? _switchingPreviewTimestamp : null;
    final preservedAlertState = sameTarget ? _switchingPreviewAlertState : null;
    if (!sameTarget || _switchStopwatch == null) {
      _switchStopwatch = Stopwatch()..start();
    }
    _switchingTabId = id;
    _switchingTabTitle = tabTitle ?? preservedTitle;
    _isCreatingTab = false;
    _switchingPreviewSnippet = preservedSnippet;
    _switchingPreviewTimestamp = preservedTimestamp;
    _switchingPreviewAlertState = preservedAlertState;
    _resetRedrawState(ignoreInFlightReset: hasInFlightActions || hadPendingReset);
  }

  /// Starts switch tracking when a `newTab` RPC is sent, covering the terminal
  /// surface with the switching overlay until the new tab is created and its
  /// first redraw bytes arrive.
  void startNewTab(
    String pendingTabId, {
    String? tabTitle,
    bool hasInFlightActions = false,
  }) {
    if (_disposed) {
      return;
    }
    final trimmedTitle = tabTitle?.trim() ?? '';
    final hadPendingReset = _hasPendingReset(sameTarget: false);
    _switchingTabId = pendingTabId;
    _switchingTabTitle = trimmedTitle.isEmpty ? null : trimmedTitle;
    _isCreatingTab = true;
    _switchingPreviewSnippet = null;
    _switchingPreviewTimestamp = null;
    _switchingPreviewAlertState = null;
    _switchStopwatch = Stopwatch()..start();
    _resetRedrawState(ignoreInFlightReset: hasInFlightActions || hadPendingReset);
  }

  bool _hasPendingReset({required bool sameTarget}) =>
      (_awaitingSwitchRedraw && _expectSwitchReset && !_sawSwitchReset) ||
      (!sameTarget && _switchingTabId != null) ||
      (sameTarget && _ignoreInFlightReset);

  void _resetRedrawState({
    bool ignoreInFlightReset = false,
    bool needsReconnectTabSelect = false,
  }) {
    _awaitingSwitchRedraw = false;
    _initialTabRedraw = false;
    _needsReconnectTabSelect = needsReconnectTabSelect;
    _expectSwitchReset = false;
    _sawSwitchReset = false;
    _sawPostResetOutput = false;
    _sawSyncOutputRedraw = false;
    _armedSyncOutputTimer = false;
    _ignoreInFlightReset = ignoreInFlightReset;
    _resetMarkerTail = '';
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = null;
  }

  void _scheduleGraceTimer(Duration delay) {
    if (_disposed) {
      return;
    }
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = Timer(delay, () {
      if (_disposed) {
        return;
      }
      clear(notify: true, readyReason: 'grace_timeout');
    });
  }

  /// Arms the redraw wait after a `newTab` reply lands so the scrim stays up
  /// until the created tab's redraw bytes arrive (or the grace timer fires).
  /// When [resolvedTabId] is non-empty, updates [_switchingTabId] so live state
  /// application and switch-readiness metrics track the real created tab ID.
  void armPostNewTabRedraw({
    required String pendingTabId,
    String? resolvedTabId,
    bool expectSwitchReset = false,
  }) {
    if (_disposed || _switchingTabId != pendingTabId) {
      return;
    }
    if (resolvedTabId != null && resolvedTabId.isNotEmpty) {
      _switchingTabId = resolvedTabId;
    }
    _armPostActionRedraw(expectSwitchReset: expectSwitchReset);
  }

  /// Arms the redraw wait immediately after connect when the remote server
  /// accepted `TUNN_INITIAL_TAB`, so the first stdout bytes from the target tab
  /// dismiss the switching scrim without waiting for a `selectTab` round-trip.
  void armInitialRedraw(String tabId) {
    if (_disposed || _switchingTabId != tabId) {
      return;
    }
    _switchStopwatch ??= Stopwatch()..start();
    _resetRedrawState();
    _initialTabRedraw = true;
    _awaitingSwitchRedraw = true;
    final syncActive = _isSynchronizedOutputActive?.call() ?? false;
    if (syncActive) {
      _armSyncOutputTimerIfNeeded();
    } else {
      _scheduleGraceTimer(switchRedrawGrace);
    }
  }

  /// Arms the redraw wait after a `selectTab` reply lands so the scrim stays up
  /// until the target tab's redraw bytes arrive (or the grace timer fires).
  void armPostSelectRedraw(String tabId, {bool expectSwitchReset = false}) {
    if (_disposed || _switchingTabId != tabId) {
      return;
    }
    _armPostActionRedraw(expectSwitchReset: expectSwitchReset);
  }

  void _armPostActionRedraw({required bool expectSwitchReset}) {
    _expectSwitchReset = expectSwitchReset;
    _ignoreInFlightReset = false;
    _armedSyncOutputTimer = false;
    final syncActive = _isSynchronizedOutputActive?.call() ?? false;
    final vtGround = _isVtGround?.call() ?? true;
    if (expectSwitchReset && _sawPostResetOutput && !syncActive && vtGround) {
      clear(notify: true, readyReason: 'redraw');
      return;
    }
    _awaitingSwitchRedraw = true;
    _initialTabRedraw = false;
    if (expectSwitchReset && !_sawSwitchReset) {
      _scheduleGraceTimer(switchResetGrace);
    } else if (syncActive) {
      _armSyncOutputTimerIfNeeded();
    } else {
      _scheduleGraceTimer(switchRedrawGrace);
    }
  }

  void _armSyncOutputTimerIfNeeded() {
    if (_disposed || _armedSyncOutputTimer) {
      return;
    }
    _armedSyncOutputTimer = true;
    _scheduleGraceTimer(switchSyncOutputGrace);
  }

  /// Preserves any active switching target across a silent reconnect teardown
  /// so the first live state poll can finish or clear the switch. Pending
  /// local tab-creation placeholders have no muxer id and cannot be reattached
  /// over SSH, so they are cleared instead.
  void prepareForSilentReconnect() {
    if (_switchingTabId != null && isPendingTerminalTabId(_switchingTabId!)) {
      clear(notify: false);
      return;
    }
    _isCreatingTab = false;
    _resetRedrawState(needsReconnectTabSelect: _switchingTabId != null);
    _onCleared?.call();
  }

  /// Handles a silent reconnect that preserved a pending tab switch when the
  /// server did not accept `TUNN_INITIAL_TAB`. Returns true when the preserved
  /// navigation was cleared because no control channel is available.
  bool onReconnectWithoutInitialTab(String tabId, {required bool hasAux}) {
    if (_disposed || !_needsReconnectTabSelect || _switchingTabId != tabId) {
      return false;
    }
    if (!hasAux) {
      _needsReconnectTabSelect = false;
      clear(notify: false);
      return true;
    }
    return false;
  }

  /// Clears a preserved reconnect switch when the control channel degrades,
  /// returning the cleared tab id (or null if none was pending).
  String? clearReconnectPendingOnDegraded() {
    if (!_needsReconnectTabSelect || _switchingTabId == null) {
      return null;
    }
    final pendingId = _switchingTabId;
    _needsReconnectTabSelect = false;
    clear(notify: false);
    return pendingId;
  }

  /// Reconciles a preserved reconnect tab switch against live [stateTabs].
  ({bool cleared, String? selectTabId}) reconcileReconnectPending(
    List<TerminalTab> stateTabs,
    String? stateActiveTabId,
  ) {
    if (!_needsReconnectTabSelect || _switchingTabId == null) {
      return (cleared: false, selectTabId: null);
    }
    final pendingId = _switchingTabId!;
    _needsReconnectTabSelect = false;
    final hasPending = stateTabs.any((tab) => tab.id == pendingId);
    final isPendingActive = stateActiveTabId == pendingId;
    if (!hasPending || isPendingActive) {
      clear(
        notify: false,
        readyReason: isPendingActive ? 'already_active' : null,
      );
      return (cleared: true, selectTabId: null);
    }
    return (cleared: false, selectTabId: pendingId);
  }

  /// Clears the tab-switch scrim once the target tab's redraw bytes arrive.
  void onTerminalOutput(String data) {
    if (_disposed || data.isEmpty) {
      return;
    }
    if (_awaitingSwitchRedraw) {
      final syncActive = _isSynchronizedOutputActive?.call() ?? false;
      if (!_expectSwitchReset) {
        if (syncActive) {
          _sawSyncOutputRedraw = true;
          _armSyncOutputTimerIfNeeded();
          return;
        }
        clear(
          notify: true,
          readyReason: _initialTabRedraw ? 'initial_tab_redraw' : 'redraw',
        );
        return;
      }
      final hadReset = _sawSwitchReset;
      _recordSwitchResetChunk(data);
      final vtGround = _isVtGround?.call() ?? true;
      if (_sawPostResetOutput && !syncActive && vtGround) {
        clear(notify: true, readyReason: 'redraw');
        return;
      }
      if (_sawSwitchReset && syncActive) {
        _armSyncOutputTimerIfNeeded();
      } else if (!hadReset && _sawSwitchReset) {
        _scheduleGraceTimer(switchRedrawGrace);
      }
      return;
    }
    if (_switchingTabId != null && !_ignoreInFlightReset) {
      _recordSwitchResetChunk(data);
    }
  }

  /// Dismisses the tab-switch scrim immediately when DEC Mode 2026
  /// synchronized output ends after post-reset or redraw output was already
  /// observed.
  void onSynchronizedOutputEnded() {
    if (_disposed || !_awaitingSwitchRedraw) {
      return;
    }
    if (_isSynchronizedOutputActive?.call() ?? false) {
      return;
    }
    if (_expectSwitchReset) {
      if (_sawPostResetOutput) {
        clear(notify: true, readyReason: 'redraw');
      }
      return;
    }
    if (_sawSyncOutputRedraw) {
      clear(
        notify: true,
        readyReason: _initialTabRedraw ? 'initial_tab_redraw' : 'redraw',
      );
    }
  }

  void _recordSwitchResetChunk(String data) {
    if (_sawSwitchReset) {
      _sawPostResetOutput = true;
      return;
    }
    final combined = _resetMarkerTail.isEmpty ? data : '$_resetMarkerTail$data';
    final idx = combined.indexOf(terminalSwitchResetMarker);
    if (idx >= 0) {
      _sawSwitchReset = true;
      _resetMarkerTail = '';
      if (idx + terminalSwitchResetMarker.length < combined.length) {
        _sawPostResetOutput = true;
      }
      return;
    }
    const maxTail = terminalSwitchResetMarker.length - 1;
    _resetMarkerTail = combined.length > maxTail
        ? combined.substring(combined.length - maxTail)
        : combined;
  }

  /// Clears all active switch state, optionally reporting readiness and
  /// notifying listeners. Returns whether any switch state was active.
  bool clear({required bool notify, String? readyReason}) {
    final completedTabId = _switchingTabId;
    final elapsedMs = _switchStopwatch?.elapsedMilliseconds ?? 0;
    final hadSwitch =
        _switchingTabId != null ||
        _switchingTabTitle != null ||
        _isCreatingTab ||
        _switchingPreviewSnippet != null ||
        _switchingPreviewTimestamp != null ||
        _switchingPreviewAlertState != null ||
        _awaitingSwitchRedraw ||
        _switchRedrawTimer != null;
    _switchingTabId = null;
    _switchingTabTitle = null;
    _isCreatingTab = false;
    _switchingPreviewSnippet = null;
    _switchingPreviewTimestamp = null;
    _switchingPreviewAlertState = null;
    _switchStopwatch = null;
    _resetRedrawState();
    _onCleared?.call();
    if (readyReason != null && completedTabId != null) {
      _onTabSwitchReady?.call(completedTabId, readyReason, elapsedMs);
    }
    if (notify && hadSwitch) {
      _onNotifyStatus();
    }
    return hadSwitch;
  }

  void dispose() {
    _disposed = true;
    _switchingTabId = null;
    _resetRedrawState();
  }
}
