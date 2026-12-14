import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_action_deps.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';

/// Executes optimistic muxer tab actions (`selectTab`, `newTab`, `closeTab`,
/// `selectAdjacentTab`), tracks mutation epochs and in-flight counts so stale
/// polls never overwrite local optimistic state, and rolls back on failure.
class TerminalTabActionRunner {
  TerminalTabActionRunner({required this._deps});

  final TerminalTabActionDeps _deps;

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
      _deps.onNotifyStatus();
    }
  }

  void resetMutations() {
    _tabMutationEpoch += 1;
    _inFlightTabActions = 0;
    _hasOptimisticTabOverride = false;
    _optimisticStartedOnSnapshot = false;
    _preOptimisticTabs = null;
    _deps.setOptimisticSnapshotTabs(null);
    _optimisticClosedTabIds.clear();
    _deps.cwdTracker.clearPreOptimisticCwd();
  }

  void _setOptimisticTabs(List<TerminalTab> nextTabs) {
    if (!_hasOptimisticTabOverride) {
      _hasOptimisticTabOverride = true;
      _optimisticStartedOnSnapshot = _deps.isUsingSnapshotTabs();
      _preOptimisticTabs = _optimisticStartedOnSnapshot
          ? null
          : _deps.getLiveTabs();
    }
    _tabMutationEpoch += 1;
    final immutable = List<TerminalTab>.unmodifiable(nextTabs);
    if (_optimisticStartedOnSnapshot) {
      _deps.setOptimisticSnapshotTabs(immutable);
    } else {
      _deps.setLiveTabs(immutable);
    }
    _deps.onNotifyStatus();
  }

  void _reportFailure(
    TerminalTabAction action, {
    required bool ctrlUnavailable,
  }) {
    if (_deps.isDisposed()) {
      return;
    }
    _tabActionFailure = formatTabActionFailure(
      action,
      ctrlUnavailable: ctrlUnavailable,
    );
    _deps.onNotifyStatus();
  }

  Future<bool> selectTab(String id, {bool silentFailure = false}) async {
    if (!_deps.isConnected() || isPendingTerminalTabId(id)) {
      if (!_deps.isConnected() && _deps.switchTracker.switchingTabId == id) {
        _deps.onCancelTabSwitch();
      }
      _emitTabAction(TerminalTabAction.select, id: id, ok: false);
      return false;
    }
    if (_deps.getAux() == null) {
      if (_deps.switchTracker.switchingTabId == id) {
        _deps.onCancelTabSwitch();
      }
      if (!silentFailure) {
        _reportFailure(TerminalTabAction.select, ctrlUnavailable: true);
      }
      _emitTabAction(TerminalTabAction.select, id: id, ok: false);
      return false;
    }
    final expectedBlocked = _deps.getExpectedBlockedTabId();
    if (expectedBlocked != null && expectedBlocked != id) {
      _deps.setExpectedBlockedTabId(null);
    }
    final alreadyActive =
        _deps.getActiveTab()?.id == id &&
        !_deps.switchTracker.isSwitchingTab &&
        _inFlightTabActions == 0;
    if (!alreadyActive) {
      _deps.cwdTracker.capturePreOptimisticCwd();
      _deps.cwdTracker.clearPreserveOptimisticCwdOnEmpty();
      _deps.switchTracker.startSelect(
        id,
        tabTitle: tabTitleForId(id, _deps.getEffectiveTabs()),
        hasInFlightActions: _inFlightTabActions > 0,
      );
      _deps.cwdTracker.applyOptimisticDirectoryForTab(id, _deps.findTab(id));
    }
    // Optimistically move the highlight so a swipe or tap feels instant; the
    // node's reply (or the next poll) is the source of truth.
    final mutableTabs = _deps.getMutableTabs();
    if (mutableTabs.any((tab) => tab.id == id)) {
      _setOptimisticTabs([
        for (final tab in mutableTabs) tab.copyWith(active: tab.id == id),
      ]);
    } else if (!alreadyActive) {
      _tabMutationEpoch += 1;
      _deps.onNotifyStatus();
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
    if (!_deps.isConnected()) {
      _emitTabAction(TerminalTabAction.newTab, ok: false);
      return false;
    }
    if (_deps.getAux() == null) {
      _reportFailure(TerminalTabAction.newTab, ctrlUnavailable: true);
      _emitTabAction(TerminalTabAction.newTab, ok: false);
      return false;
    }
    _deps.setExpectedBlockedTabId(null);
    _deps.cwdTracker.capturePreOptimisticCwd();
    _deps.cwdTracker.applyOptimisticNewTabCwd(cwd);
    _pendingTabSeq += 1;
    final pendingId = '$pendingTabIdPrefix$_pendingTabSeq';
    final trimmedHarness = harness?.trim() ?? '';
    _deps.switchTracker.startNewTab(
      pendingId,
      tabTitle: trimmedHarness.isEmpty ? null : trimmedHarness,
      hasInFlightActions: _inFlightTabActions > 0,
    );
    if (_deps.getMuxer().isNotEmpty || _deps.isUsingSnapshotTabs()) {
      _setOptimisticTabs(
        buildOptimisticNewTabList(
          _deps.getMutableTabs(),
          pendingTabSeq: _pendingTabSeq,
          cwd: cwd,
          harness: harness,
        ),
      );
    } else {
      _tabMutationEpoch += 1;
      _deps.onNotifyStatus();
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
    if (!_deps.isConnected() || isPendingTerminalTabId(id)) {
      _emitTabAction(TerminalTabAction.close, id: id, ok: false);
      return false;
    }
    if (_deps.getAux() == null) {
      _reportFailure(TerminalTabAction.close, ctrlUnavailable: true);
      _emitTabAction(TerminalTabAction.close, id: id, ok: false);
      return false;
    }
    if (_deps.getExpectedBlockedTabId() == id) {
      _deps.setExpectedBlockedTabId(null);
    }
    final mutableTabs = _deps.getMutableTabs();
    final index = mutableTabs.indexWhere((tab) => tab.id == id);
    if (index >= 0 && mutableTabs[index].active) {
      _deps.cwdTracker.capturePreOptimisticCwd();
    }
    final hadSwitch = _deps.switchTracker.clear(notify: false);
    if (index >= 0) {
      _optimisticClosedTabIds.add(id);
      final result = buildOptimisticCloseTabList(mutableTabs, index);
      if (result.closedWasActive) {
        _deps.cwdTracker.clearPreserveOptimisticCwdOnEmpty();
        final nextActive = result.nextActive;
        if (nextActive != null) {
          _deps.cwdTracker.applyOptimisticDirectoryForTab(nextActive.id, nextActive);
        } else {
          _deps.cwdTracker.clearOptimisticDirectory();
        }
      }
      _setOptimisticTabs(result.remaining);
      _deps.onTabCloseStarted?.call(id);
    } else if (hadSwitch) {
      _deps.onNotifyStatus();
    }
    return _runTabAction(TerminalTabAction.close, id: id);
  }

  Future<bool> selectAdjacentTab(int offset) async {
    final currentTabs = _deps.getEffectiveTabs();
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
    final aux = _deps.getAux();
    if (aux == null || !_deps.isConnected()) {
      _emitTabAction(action, id: wireId, ok: false);
      return false;
    }
    if (_deps.isCtrlDegraded() || _deps.isUsingSnapshotTabs()) {
      // Explicit user action: bypass backoff and attempt control-channel
      // recovery immediately.
      aux.resetCtrlBackoff();
    }
    final epoch = _deps.getStatusEpoch();
    _inFlightTabActions += 1;
    if (_inFlightTabActions == 1) {
      _deps.onNotifyStatus();
    }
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
    if (_deps.isDisposed() || !_deps.isConnected() || epoch != _deps.getStatusEpoch()) {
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
            _deps.switchTracker.switchingTabId == id) {
          _deps.switchTracker.clear(notify: false);
        }
        if (action == TerminalTabAction.select &&
            _deps.getExpectedBlockedTabId() == id) {
          _deps.setExpectedBlockedTabId(null);
        }
        final wasSnapshot = _optimisticStartedOnSnapshot;
        final rollback = _preOptimisticTabs;
        _hasOptimisticTabOverride = false;
        _optimisticStartedOnSnapshot = false;
        _preOptimisticTabs = null;
        if (wasSnapshot) {
          _deps.setOptimisticSnapshotTabs(null);
        } else if (rollback != null) {
          _deps.setLiveTabs(rollback);
        }
        final rolledBackCloses = List<String>.of(_optimisticClosedTabIds);
        _optimisticClosedTabIds.clear();
        for (final closedId in rolledBackCloses) {
          _deps.onTabCloseRolledBack?.call(closedId);
        }
        _deps.cwdTracker.rollbackOptimisticCwd();
        if (!silentFailure) {
          _reportFailure(
            action,
            ctrlUnavailable:
                _deps.isCtrlDegraded() || _deps.isUsingSnapshotTabs() || threw,
          );
        } else {
          _deps.onNotifyStatus();
        }
        _deps.onReconcileTabs();
      }
      _emitTabAction(action, id: wireId, ok: false);
      return false;
    }
    if (last) {
      _hasOptimisticTabOverride = false;
      _optimisticStartedOnSnapshot = false;
      _preOptimisticTabs = null;
      _deps.setOptimisticSnapshotTabs(null);
      final remainingTabIds = <String>{for (final tab in state.tabs) tab.id};
      final survivingCloses = <String>[
        for (final closedId in _optimisticClosedTabIds)
          if (remainingTabIds.contains(closedId)) closedId,
      ];
      _optimisticClosedTabIds.clear();
      for (final closedId in survivingCloses) {
        _deps.onTabCloseRolledBack?.call(closedId);
      }
      _deps.cwdTracker.clearOptimisticSnapshots();
    }
    if (last &&
        action == TerminalTabAction.newTab &&
        id != null &&
        _deps.switchTracker.switchingTabId == id) {
      // Resolve the placeholder switchingTabId to the real created tab ID
      // BEFORE _applyState so _applyState does not treat the reply as a
      // mismatched tab and skip applying the new tab's live cwd.
      _deps.switchTracker.armPostNewTabRedraw(
        pendingTabId: id,
        resolvedTabId: activeTabIn(state.tabs)?.id,
        expectSwitchReset: muxerEmitsSwitchReset(state.muxer),
      );
    }
    _deps.applyState(state, applyTabs: last);
    if (last &&
        action == TerminalTabAction.select &&
        id != null &&
        _deps.switchTracker.switchingTabId == id) {
      // The node accepted the switch and queued the muxer retarget; hold the
      // scrim until the target tab's redraw bytes land on stdout (or the short
      // grace timer expires for quiet/already-drawn tabs).
      _deps.switchTracker.armPostSelectRedraw(
        id,
        expectSwitchReset: muxerEmitsSwitchReset(state.muxer),
      );
    }
    if (last) {
      _deps.onNotifyStatus();
    }
    _emitTabAction(action, id: wireId, ok: true);
    return true;
  }

  void _emitTabAction(
    TerminalTabAction action, {
    String? id,
    required bool ok,
  }) {
    _deps.emitEvent('tab_action', {
      'action': action.wireName,
      'id': id,
      'ok': ok,
      'active_after': _deps.getActiveTab()?.id,
      'count_after': _deps.getEffectiveTabs().length,
    });
  }
}
