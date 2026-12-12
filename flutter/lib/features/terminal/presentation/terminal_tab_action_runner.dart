import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_optimistic_cwd_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';

/// Executes optimistic muxer tab actions (`selectTab`, `newTab`, `closeTab`,
/// `selectAdjacentTab`), tracks mutation epochs and in-flight counts so stale
/// polls never overwrite local optimistic state, and rolls back on failure.
class TerminalTabActionRunner {
  TerminalTabActionRunner({
    required this._cwdTracker,
    required this._switchTracker,
    required this._isConnected,
    required this._isDisposed,
    required this._getAux,
    required this._getStatusEpoch,
    required this._getMuxer,
    required this._isCtrlDegraded,
    required this._isUsingSnapshotTabs,
    required this._getLiveTabs,
    required this._getMutableTabs,
    required this._getEffectiveTabs,
    required this._getActiveTab,
    required this._findTab,
    required this._setLiveTabs,
    required this._setOptimisticSnapshotTabs,
    required this._getExpectedBlockedTabId,
    required this._setExpectedBlockedTabId,
    required this._applyState,
    required this._onCancelTabSwitch,
    required this._onReconcileTabs,
    required this._onNotifyStatus,
    required this._emitEvent,
    this._onTabCloseStarted,
    this._onTabCloseRolledBack,
  });

  final TerminalOptimisticCwdTracker _cwdTracker;
  final TerminalTabSwitchTracker _switchTracker;
  final bool Function() _isConnected;
  final bool Function() _isDisposed;
  final SshSessionAux? Function() _getAux;
  final int Function() _getStatusEpoch;
  final String Function() _getMuxer;
  final bool Function() _isCtrlDegraded;
  final bool Function() _isUsingSnapshotTabs;
  final List<TerminalTab> Function() _getLiveTabs;
  final List<TerminalTab> Function() _getMutableTabs;
  final List<TerminalTab> Function() _getEffectiveTabs;
  final TerminalTab? Function() _getActiveTab;
  final TerminalTab? Function(String id) _findTab;
  final void Function(List<TerminalTab> tabs) _setLiveTabs;
  final void Function(List<TerminalTab>? tabs) _setOptimisticSnapshotTabs;
  final String? Function() _getExpectedBlockedTabId;
  final void Function(String? id) _setExpectedBlockedTabId;
  final void Function(TermState state, {required bool applyTabs}) _applyState;
  final VoidCallback _onCancelTabSwitch;
  final VoidCallback _onReconcileTabs;
  final VoidCallback _onNotifyStatus;
  final void Function(String kind, Map<String, Object?> fields) _emitEvent;
  final void Function(String tabId)? _onTabCloseStarted;
  final void Function(String tabId)? _onTabCloseRolledBack;

  // Bumped on every optimistic tab mutation (select / close / new), so a state
  // poll that left before it cannot write the pre-mutation tab list back.
  int _tabMutationEpoch = 0;
  // Tab actions sent and not yet answered. While any is outstanding the tab
  // list shown is the local optimistic one: neither a poll nor an earlier
  // action's reply may overwrite it — only the last action's reply does.
  int _inFlightTabActions = 0;
  // Source of the local ids given to optimistic new tabs until the node's
  // reply replaces them.
  int _pendingTabSeq = 0;
  bool _hasOptimisticTabOverride = false;
  bool _optimisticStartedOnSnapshot = false;
  List<TerminalTab>? _preOptimisticTabs;
  final List<String> _optimisticClosedTabIds = <String>[];
  String? _tabActionFailure;

  int get mutationEpoch => _tabMutationEpoch;

  int get inFlightCount => _inFlightTabActions;

  String? get tabActionFailure => _tabActionFailure;

  void clearFailure({required bool notify}) {
    if (_tabActionFailure == null) {
      return;
    }
    _tabActionFailure = null;
    if (notify) {
      _onNotifyStatus();
    }
  }

  void resetMutations() {
    _tabMutationEpoch += 1;
    _inFlightTabActions = 0;
    _hasOptimisticTabOverride = false;
    _optimisticStartedOnSnapshot = false;
    _preOptimisticTabs = null;
    _setOptimisticSnapshotTabs(null);
    _optimisticClosedTabIds.clear();
    _cwdTracker.clearPreOptimisticCwd();
  }

  void _setOptimisticTabs(List<TerminalTab> nextTabs) {
    if (!_hasOptimisticTabOverride) {
      _hasOptimisticTabOverride = true;
      _optimisticStartedOnSnapshot = _isUsingSnapshotTabs();
      _preOptimisticTabs = _optimisticStartedOnSnapshot
          ? null
          : _getLiveTabs();
    }
    _tabMutationEpoch += 1;
    final immutable = List<TerminalTab>.unmodifiable(nextTabs);
    if (_optimisticStartedOnSnapshot) {
      _setOptimisticSnapshotTabs(immutable);
    } else {
      _setLiveTabs(immutable);
    }
    _onNotifyStatus();
  }

  void _reportFailure(
    TerminalTabAction action, {
    required bool ctrlUnavailable,
  }) {
    if (_isDisposed()) {
      return;
    }
    _tabActionFailure = formatTabActionFailure(
      action,
      ctrlUnavailable: ctrlUnavailable,
    );
    _onNotifyStatus();
  }

  Future<bool> selectTab(String id, {bool silentFailure = false}) async {
    if (!_isConnected() || isPendingTerminalTabId(id)) {
      if (!_isConnected() && _switchTracker.switchingTabId == id) {
        _onCancelTabSwitch();
      }
      _emitTabAction(TerminalTabAction.select, id: id, ok: false);
      return false;
    }
    if (_getAux() == null) {
      if (_switchTracker.switchingTabId == id) {
        _onCancelTabSwitch();
      }
      if (!silentFailure) {
        _reportFailure(TerminalTabAction.select, ctrlUnavailable: true);
      }
      _emitTabAction(TerminalTabAction.select, id: id, ok: false);
      return false;
    }
    final expectedBlocked = _getExpectedBlockedTabId();
    if (expectedBlocked != null && expectedBlocked != id) {
      _setExpectedBlockedTabId(null);
    }
    final alreadyActive =
        _getActiveTab()?.id == id &&
        !_switchTracker.isSwitchingTab &&
        _inFlightTabActions == 0;
    if (!alreadyActive) {
      _cwdTracker.capturePreOptimisticCwd();
      _cwdTracker.clearPreserveOptimisticCwdOnEmpty();
      _switchTracker.startSelect(
        id,
        tabTitle: tabTitleForId(id, _getEffectiveTabs()),
        hasInFlightActions: _inFlightTabActions > 0,
      );
      _cwdTracker.applyOptimisticDirectoryForTab(id, _findTab(id));
    }
    // Optimistically move the highlight so a swipe or tap feels instant; the
    // node's reply (or the next poll) is the source of truth.
    final mutableTabs = _getMutableTabs();
    if (mutableTabs.any((tab) => tab.id == id)) {
      _setOptimisticTabs([
        for (final tab in mutableTabs) tab.copyWith(active: tab.id == id),
      ]);
    } else if (!alreadyActive) {
      _tabMutationEpoch += 1;
      _onNotifyStatus();
    }
    return _runTabAction(
      TerminalTabAction.select,
      id: id,
      silentFailure: silentFailure,
    );
  }

  Future<bool> newTab({
    String? cwd,
    String? harness,
    String? prompt,
  }) async {
    if (!_isConnected()) {
      _emitTabAction(TerminalTabAction.newTab, ok: false);
      return false;
    }
    if (_getAux() == null) {
      _reportFailure(TerminalTabAction.newTab, ctrlUnavailable: true);
      _emitTabAction(TerminalTabAction.newTab, ok: false);
      return false;
    }
    _setExpectedBlockedTabId(null);
    _cwdTracker.capturePreOptimisticCwd();
    _cwdTracker.applyOptimisticNewTabCwd(cwd);
    _pendingTabSeq += 1;
    final pendingId = '$pendingTabIdPrefix$_pendingTabSeq';
    final trimmedHarness = harness?.trim() ?? '';
    _switchTracker.startNewTab(
      pendingId,
      tabTitle: trimmedHarness.isEmpty ? null : trimmedHarness,
      hasInFlightActions: _inFlightTabActions > 0,
    );
    if (_getMuxer().isNotEmpty || _isUsingSnapshotTabs()) {
      _setOptimisticTabs(
        buildOptimisticNewTabList(
          _getMutableTabs(),
          pendingTabSeq: _pendingTabSeq,
          cwd: cwd,
          harness: harness,
        ),
      );
    } else {
      _tabMutationEpoch += 1;
      _onNotifyStatus();
    }
    return _runTabAction(
      TerminalTabAction.newTab,
      id: pendingId,
      cwd: cwd,
      harness: harness,
      prompt: prompt,
    );
  }

  Future<bool> closeTab(String id) async {
    if (!_isConnected() || isPendingTerminalTabId(id)) {
      _emitTabAction(TerminalTabAction.close, id: id, ok: false);
      return false;
    }
    if (_getAux() == null) {
      _reportFailure(TerminalTabAction.close, ctrlUnavailable: true);
      _emitTabAction(TerminalTabAction.close, id: id, ok: false);
      return false;
    }
    if (_getExpectedBlockedTabId() == id) {
      _setExpectedBlockedTabId(null);
    }
    final mutableTabs = _getMutableTabs();
    final index = mutableTabs.indexWhere((tab) => tab.id == id);
    if (index >= 0 && mutableTabs[index].active) {
      _cwdTracker.capturePreOptimisticCwd();
    }
    final hadSwitch = _switchTracker.clear(notify: false);
    if (index >= 0) {
      _optimisticClosedTabIds.add(id);
      final result = buildOptimisticCloseTabList(mutableTabs, index);
      if (result.closedWasActive) {
        _cwdTracker.clearPreserveOptimisticCwdOnEmpty();
        final nextActive = result.nextActive;
        if (nextActive != null) {
          _cwdTracker.applyOptimisticDirectoryForTab(nextActive.id, nextActive);
        } else {
          _cwdTracker.clearOptimisticDirectory();
        }
      }
      _setOptimisticTabs(result.remaining);
      _onTabCloseStarted?.call(id);
    } else if (hadSwitch) {
      _onNotifyStatus();
    }
    return _runTabAction(TerminalTabAction.close, id: id);
  }

  Future<bool> selectAdjacentTab(int offset) async {
    final currentTabs = _getEffectiveTabs();
    if (currentTabs.length < 2) {
      return false;
    }
    final current = currentTabs.indexWhere((tab) => tab.active);
    final from = current < 0 ? 0 : current;
    final target = (from + offset).clamp(0, currentTabs.length - 1);
    if (target == from) {
      return false;
    }
    return selectTab(currentTabs[target].id);
  }

  Future<bool> _runTabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    bool silentFailure = false,
  }) async {
    final wireId = action == TerminalTabAction.newTab ? null : id;
    final aux = _getAux();
    if (aux == null || !_isConnected()) {
      _emitTabAction(action, id: wireId, ok: false);
      return false;
    }
    if (_isCtrlDegraded() || _isUsingSnapshotTabs()) {
      // Explicit user action: bypass backoff and attempt control-channel
      // recovery immediately.
      aux.resetCtrlBackoff();
    }
    final epoch = _getStatusEpoch();
    _inFlightTabActions += 1;
    TermState? state;
    var threw = false;
    try {
      state = await aux.tabAction(
        action,
        id: wireId,
        cwd: cwd,
        harness: harness,
        prompt: prompt,
      );
    } catch (_) {
      state = null;
      threw = true;
    }
    if (_isDisposed() || !_isConnected() || epoch != _getStatusEpoch()) {
      _emitTabAction(action, id: wireId, ok: false);
      return false;
    }
    _inFlightTabActions -= 1;
    // With more tab actions still unanswered, this reply predates their
    // optimistic mutations: its tab list would flicker them back, so only the
    // last reply to land carries the tabs.
    final last = _inFlightTabActions == 0;
    if (state == null) {
      if (last) {
        if ((action == TerminalTabAction.select ||
                action == TerminalTabAction.newTab) &&
            _switchTracker.switchingTabId == id) {
          _switchTracker.clear(notify: false);
        }
        if (action == TerminalTabAction.select &&
            _getExpectedBlockedTabId() == id) {
          _setExpectedBlockedTabId(null);
        }
        final wasSnapshot = _optimisticStartedOnSnapshot;
        final rollback = _preOptimisticTabs;
        _hasOptimisticTabOverride = false;
        _optimisticStartedOnSnapshot = false;
        _preOptimisticTabs = null;
        if (wasSnapshot) {
          _setOptimisticSnapshotTabs(null);
        } else if (rollback != null) {
          _setLiveTabs(rollback);
        }
        final rolledBackCloses = List<String>.of(_optimisticClosedTabIds);
        _optimisticClosedTabIds.clear();
        for (final closedId in rolledBackCloses) {
          _onTabCloseRolledBack?.call(closedId);
        }
        _cwdTracker.rollbackOptimisticCwd();
        if (!silentFailure) {
          _reportFailure(
            action,
            ctrlUnavailable:
                _isCtrlDegraded() || _isUsingSnapshotTabs() || threw,
          );
        } else {
          _onNotifyStatus();
        }
        _onReconcileTabs();
      }
      _emitTabAction(action, id: wireId, ok: false);
      return false;
    }
    if (last) {
      _hasOptimisticTabOverride = false;
      _optimisticStartedOnSnapshot = false;
      _preOptimisticTabs = null;
      _setOptimisticSnapshotTabs(null);
      final remainingTabIds = <String>{for (final tab in state.tabs) tab.id};
      final survivingCloses = <String>[
        for (final closedId in _optimisticClosedTabIds)
          if (remainingTabIds.contains(closedId)) closedId,
      ];
      _optimisticClosedTabIds.clear();
      for (final closedId in survivingCloses) {
        _onTabCloseRolledBack?.call(closedId);
      }
      _cwdTracker.clearOptimisticSnapshots();
    }
    if (last &&
        action == TerminalTabAction.newTab &&
        id != null &&
        _switchTracker.switchingTabId == id) {
      // Resolve the placeholder switchingTabId to the real created tab ID
      // BEFORE _applyState so _applyState does not treat the reply as a
      // mismatched tab and skip applying the new tab's live cwd.
      _switchTracker.armPostNewTabRedraw(
        pendingTabId: id,
        resolvedTabId: activeTabIn(state.tabs)?.id,
        expectSwitchReset: muxerEmitsSwitchReset(state.muxer),
      );
    }
    _applyState(state, applyTabs: last);
    if (last &&
        action == TerminalTabAction.select &&
        id != null &&
        _switchTracker.switchingTabId == id) {
      // The node accepted the switch and queued the muxer retarget; hold the
      // scrim until the target tab's redraw bytes land on stdout (or the short
      // grace timer expires for quiet/already-drawn tabs).
      _switchTracker.armPostSelectRedraw(
        id,
        expectSwitchReset: muxerEmitsSwitchReset(state.muxer),
      );
    }
    _emitTabAction(action, id: wireId, ok: true);
    return true;
  }

  void _emitTabAction(
    TerminalTabAction action, {
    String? id,
    required bool ok,
  }) {
    _emitEvent('tab_action', {
      'action': action.wireName,
      'id': id,
      'ok': ok,
      'active_after': _getActiveTab()?.id,
      'count_after': _getEffectiveTabs().length,
    });
  }
}
