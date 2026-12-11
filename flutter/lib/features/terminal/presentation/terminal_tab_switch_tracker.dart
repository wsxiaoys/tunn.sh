import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';

/// Tracks in-flight tab-switch overlay state, redraw-grace waiting, and
/// silent-reconnect pending tab selection.
class TerminalTabSwitchTracker {
  TerminalTabSwitchTracker({
    required this.switchRedrawGrace,
    required this._onNotifyStatus,
    this._onTabSwitchReady,
    this._onCleared,
  });

  final Duration switchRedrawGrace;
  final VoidCallback _onNotifyStatus;
  final void Function(String tabId, String reason, int elapsedMs)?
  _onTabSwitchReady;
  final VoidCallback? _onCleared;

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
    final trimmedPreview = previewSnippet?.trim() ?? '';
    final resolvedSnippet = trimmedPreview.isEmpty ? null : trimmedPreview;
    final resolvedTimestamp = resolvedSnippet == null ? null : previewTimestamp;
    final resolvedAlertState = resolvedSnippet == null
        ? null
        : previewAlertState;
    final switchChanged =
        _switchingTabId != tabId ||
        _switchingTabTitle != resolvedTitle ||
        _isCreatingTab ||
        _switchingPreviewSnippet != resolvedSnippet ||
        _switchingPreviewTimestamp != resolvedTimestamp ||
        _switchingPreviewAlertState != resolvedAlertState ||
        _awaitingSwitchRedraw;
    if (_switchingTabId != tabId || _switchStopwatch == null) {
      _switchStopwatch = Stopwatch()..start();
    }
    _switchingTabId = tabId;
    _switchingTabTitle = resolvedTitle;
    _isCreatingTab = false;
    _switchingPreviewSnippet = resolvedSnippet;
    _switchingPreviewTimestamp = resolvedTimestamp;
    _switchingPreviewAlertState = resolvedAlertState;
    _awaitingSwitchRedraw = false;
    _initialTabRedraw = false;
    _needsReconnectTabSelect = false;
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = null;
    return switchChanged;
  }

  /// Transitions or starts switch tracking when a `selectTab` RPC is sent.
  void startSelect(String id, {String? tabTitle}) {
    final sameTarget = _switchingTabId == id;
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
    _awaitingSwitchRedraw = false;
    _initialTabRedraw = false;
    _needsReconnectTabSelect = false;
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = null;
  }

  /// Starts switch tracking when a `newTab` RPC is sent, covering the terminal
  /// surface with the switching overlay until the new tab is created and its
  /// first redraw bytes arrive.
  void startNewTab(String pendingTabId, {String? tabTitle}) {
    final trimmedTitle = tabTitle?.trim() ?? '';
    _switchingTabId = pendingTabId;
    _switchingTabTitle = trimmedTitle.isEmpty ? null : trimmedTitle;
    _isCreatingTab = true;
    _switchingPreviewSnippet = null;
    _switchingPreviewTimestamp = null;
    _switchingPreviewAlertState = null;
    _awaitingSwitchRedraw = false;
    _initialTabRedraw = false;
    _needsReconnectTabSelect = false;
    _switchStopwatch = Stopwatch()..start();
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = null;
  }

  /// Arms the redraw wait after a `newTab` reply lands so the scrim stays up
  /// until the created tab's redraw bytes arrive (or the grace timer fires).
  /// When [resolvedTabId] is non-empty, updates [_switchingTabId] so live state
  /// application and switch-readiness metrics track the real created tab ID.
  void armPostNewTabRedraw({
    required String pendingTabId,
    String? resolvedTabId,
  }) {
    if (_disposed || _switchingTabId != pendingTabId) {
      return;
    }
    if (resolvedTabId != null && resolvedTabId.isNotEmpty) {
      _switchingTabId = resolvedTabId;
    }
    _awaitingSwitchRedraw = true;
    _initialTabRedraw = false;
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = Timer(
      switchRedrawGrace,
      () => clear(notify: true, readyReason: 'grace_timeout'),
    );
  }

  /// Arms the redraw wait immediately after connect when the remote server
  /// accepted `TUNN_INITIAL_TAB`, so the first stdout bytes from the target tab
  /// dismiss the switching scrim without waiting for a `selectTab` round-trip.
  void armInitialRedraw(String tabId) {
    if (_disposed || _switchingTabId != tabId) {
      return;
    }
    _switchStopwatch ??= Stopwatch()..start();
    _initialTabRedraw = true;
    _needsReconnectTabSelect = false;
    _awaitingSwitchRedraw = true;
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = Timer(
      switchRedrawGrace,
      () => clear(notify: true, readyReason: 'grace_timeout'),
    );
  }

  /// Arms the redraw wait after a `selectTab` reply lands so the scrim stays up
  /// until the target tab's redraw bytes arrive (or the grace timer fires).
  void armPostSelectRedraw(String tabId) {
    if (_disposed || _switchingTabId != tabId) {
      return;
    }
    _awaitingSwitchRedraw = true;
    _initialTabRedraw = false;
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = Timer(
      switchRedrawGrace,
      () => clear(notify: true, readyReason: 'grace_timeout'),
    );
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
    _awaitingSwitchRedraw = false;
    _initialTabRedraw = false;
    _needsReconnectTabSelect = _switchingTabId != null;
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = null;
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
    if (_awaitingSwitchRedraw && data.isNotEmpty) {
      clear(
        notify: true,
        readyReason: _initialTabRedraw ? 'initial_tab_redraw' : 'redraw',
      );
    }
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
    _awaitingSwitchRedraw = false;
    _initialTabRedraw = false;
    _needsReconnectTabSelect = false;
    _switchStopwatch = null;
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = null;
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
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = null;
  }
}
