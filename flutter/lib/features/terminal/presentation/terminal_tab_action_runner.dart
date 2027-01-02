import 'package:tunn_app/core/domain/tunn_ssh_exception.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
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
  bool _closingLastTab = false;
  // Tracks the pending or newly created concrete tab ID of a chat-harness
  // launch so TerminalPage can hold the solid themed canvas until Chat is
  // confirmed (including a bounded fallback window for older nodes).
  String? _launchingHarnessTabId;

  int get mutationEpoch => _tabMutationEpoch;

  int get inFlightCount => _inFlightTabActions;

  String? get tabActionFailure => _tabActionFailure;

  bool get isClosingLastTab => _closingLastTab;

  String? get launchingHarnessTabId => _launchingHarnessTabId;

  bool clearLaunchingHarnessTab() {
    if (_launchingHarnessTabId == null) {
      return false;
    }
    _launchingHarnessTabId = null;
    return true;
  }

  void clearFailure({required bool notify}) {
    if (_tabActionFailure == null) {
      return;
    }
    _tabActionFailure = null;
    if (notify) {
      _deps.hooks.onNotifyStatus();
    }
  }

  void resetMutations() {
    _tabMutationEpoch += 1;
    _inFlightTabActions = 0;
    _closingLastTab = false;
    _launchingHarnessTabId = null;
    _hasOptimisticTabOverride = false;
    _optimisticStartedOnSnapshot = false;
    _preOptimisticTabs = null;
    _deps.tabs.setOptimisticSnapshotTabs(null);
    _optimisticClosedTabIds.clear();
    _deps.cwdTracker.clearPreOptimisticCwd();
  }

  void _setOptimisticTabs(List<TerminalTab> nextTabs) {
    if (!_hasOptimisticTabOverride) {
      _hasOptimisticTabOverride = true;
      _optimisticStartedOnSnapshot = _deps.tabs.isUsingSnapshotTabs();
      _preOptimisticTabs = _optimisticStartedOnSnapshot
          ? null
          : _deps.tabs.getLiveTabs();
    }
    _tabMutationEpoch += 1;
    final immutable = List<TerminalTab>.unmodifiable(nextTabs);
    if (_optimisticStartedOnSnapshot) {
      _deps.tabs.setOptimisticSnapshotTabs(immutable);
    } else {
      _deps.tabs.setLiveTabs(immutable);
    }
    _deps.hooks.onNotifyStatus();
  }

  void _reportFailure(
    TerminalTabAction action, {
    required bool ctrlUnavailable,
  }) {
    if (_deps.session.isDisposed()) {
      return;
    }
    _tabActionFailure = formatTabActionFailure(
      action,
      ctrlUnavailable: ctrlUnavailable,
    );
    _deps.hooks.onNotifyStatus();
  }

  Future<bool> selectTab(String id, {bool silentFailure = false}) async {
    if (!_deps.session.isConnected() || isPendingTerminalTabId(id)) {
      if (!_deps.session.isConnected() &&
          _deps.switchTracker.switchingTabId == id) {
        _deps.hooks.onCancelTabSwitch();
      }
      _emitTabAction(TerminalTabAction.select, id: id, ok: false);
      return false;
    }
    if (_deps.session.getAux() == null) {
      if (_deps.switchTracker.switchingTabId == id) {
        _deps.hooks.onCancelTabSwitch();
      }
      if (!silentFailure) {
        _reportFailure(TerminalTabAction.select, ctrlUnavailable: true);
      }
      _emitTabAction(TerminalTabAction.select, id: id, ok: false);
      return false;
    }
    _closingLastTab = false;
    if (_launchingHarnessTabId != null && _launchingHarnessTabId != id) {
      _launchingHarnessTabId = null;
    }
    final expectedBlocked = _deps.tabs.getExpectedBlockedTabId();
    if (expectedBlocked != null && expectedBlocked != id) {
      _deps.tabs.setExpectedBlockedTabId(null);
    }
    final alreadyActive =
        _deps.tabs.getActiveTab()?.id == id &&
        !_deps.switchTracker.isSwitchingTab &&
        _inFlightTabActions == 0;
    if (!alreadyActive) {
      _deps.cwdTracker.capturePreOptimisticCwd();
      _deps.cwdTracker.clearPreserveOptimisticCwdOnEmpty();
      _deps.switchTracker.startSelect(
        id,
        tabTitle: tabTitleForId(id, _deps.tabs.getEffectiveTabs()),
        hasInFlightActions: _inFlightTabActions > 0,
      );
      _deps.cwdTracker.applyOptimisticDirectoryForTab(
        id,
        _deps.tabs.findTab(id),
      );
    }
    // Optimistically move the highlight so a swipe or tap feels instant; the
    // node's reply (or the next poll) is the source of truth.
    final mutableTabs = _deps.tabs.getMutableTabs();
    if (mutableTabs.any((tab) => tab.id == id)) {
      _setOptimisticTabs([
        for (final tab in mutableTabs) tab.copyWith(active: tab.id == id),
      ]);
    } else if (!alreadyActive) {
      _tabMutationEpoch += 1;
      _deps.hooks.onNotifyStatus();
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
    String? workspace,
  }) async {
    if (!_deps.session.isConnected()) {
      _emitTabAction(TerminalTabAction.newTab, ok: false);
      return false;
    }
    if (_deps.session.getAux() == null) {
      _reportFailure(TerminalTabAction.newTab, ctrlUnavailable: true);
      _emitTabAction(TerminalTabAction.newTab, ok: false);
      return false;
    }
    _closingLastTab = false;
    _deps.tabs.setExpectedBlockedTabId(null);
    _deps.cwdTracker.capturePreOptimisticCwd();
    _deps.cwdTracker.applyOptimisticNewTabCwd(cwd);
    _pendingTabSeq += 1;
    final pendingId = '$pendingTabIdPrefix$_pendingTabSeq';
    final trimmedHarness = harness?.trim() ?? '';
    _launchingHarnessTabId = isChatHarnessLaunch(trimmedHarness)
        ? pendingId
        : null;
    _deps.switchTracker.startNewTab(
      pendingId,
      tabTitle: trimmedHarness.isEmpty ? null : trimmedHarness,
      hasInFlightActions: _inFlightTabActions > 0,
    );
    if (_deps.session.getMuxer().isNotEmpty ||
        _deps.tabs.isUsingSnapshotTabs()) {
      _setOptimisticTabs(
        buildOptimisticNewTabList(
          _deps.tabs.getMutableTabs(),
          pendingTabSeq: _pendingTabSeq,
          cwd: cwd,
          harness: harness,
          workspace: workspace,
        ),
      );
    } else {
      _tabMutationEpoch += 1;
      _deps.hooks.onNotifyStatus();
    }
    return _runTabAction(
      TerminalTabAction.newTab,
      id: pendingId,
      cwd: cwd,
      harness: harness,
      prompt: prompt,
      workspace: workspace,
    );
  }

  Future<bool> closeTab(String id) async {
    if (!_deps.session.isConnected() || isPendingTerminalTabId(id)) {
      _emitTabAction(TerminalTabAction.close, id: id, ok: false);
      return false;
    }
    if (_deps.session.getAux() == null) {
      _reportFailure(TerminalTabAction.close, ctrlUnavailable: true);
      _emitTabAction(TerminalTabAction.close, id: id, ok: false);
      return false;
    }
    if (_deps.tabs.getExpectedBlockedTabId() == id) {
      _deps.tabs.setExpectedBlockedTabId(null);
    }
    if (_launchingHarnessTabId == id) {
      _launchingHarnessTabId = null;
    }
    final mutableTabs = _deps.tabs.getMutableTabs();
    final index = mutableTabs.indexWhere((tab) => tab.id == id);
    if (index >= 0 && mutableTabs[index].active) {
      _deps.cwdTracker.capturePreOptimisticCwd();
    }
    final hadSwitch = _deps.switchTracker.clear(notify: false);
    if (index >= 0) {
      _optimisticClosedTabIds.add(id);
      final result = buildOptimisticCloseTabList(mutableTabs, index);
      final closingLastTab = result.remaining.isEmpty;
      if (closingLastTab) {
        _closingLastTab = true;
      }
      if (result.closedWasActive) {
        _deps.cwdTracker.clearPreserveOptimisticCwdOnEmpty();
        final nextActive = result.nextActive;
        if (nextActive != null) {
          _deps.cwdTracker.applyOptimisticDirectoryForTab(
            nextActive.id,
            nextActive,
          );
        } else {
          _deps.cwdTracker.clearOptimisticDirectory();
        }
      }
      _setOptimisticTabs(result.remaining);
      _deps.hooks.onTabCloseStarted?.call(id);
      if (closingLastTab) {
        _deps.hooks.onLastTabCloseStarted?.call();
      }
    } else if (hadSwitch) {
      _deps.hooks.onNotifyStatus();
    }
    return _runTabAction(TerminalTabAction.close, id: id);
  }

  Future<bool> selectAdjacentTab(int offset) async {
    final scopedTabs = tabsInActiveWorkspace(_deps.tabs.getEffectiveTabs());
    if (scopedTabs.length < 2) {
      return false;
    }
    final current = scopedTabs.indexWhere((tab) => tab.active);
    final from = current < 0 ? 0 : current;
    final target = (from + offset).clamp(0, scopedTabs.length - 1);
    if (target == from) {
      return false;
    }
    return selectTab(scopedTabs[target].id);
  }

  Future<bool> _runTabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
    bool silentFailure = false,
  }) async {
    final wireId = action == TerminalTabAction.newTab ? null : id;
    final aux = _deps.session.getAux();
    if (aux == null || !_deps.session.isConnected()) {
      _emitTabAction(action, id: wireId, ok: false);
      return false;
    }
    final epoch = _deps.session.getStatusEpoch();
    _inFlightTabActions += 1;
    if (_inFlightTabActions == 1) {
      _deps.hooks.onNotifyStatus();
    }
    TermState? state;
    var threw = false;
    final wireCwd = (cwd != null && cwd.isNotEmpty)
        ? formatRemotePathForWireCwd(cwd, isWindows: _deps.session.isWindows())
        : cwd;
    try {
      state = await aux.tabAction(
        action,
        id: wireId,
        cwd: wireCwd,
        harness: harness,
        prompt: prompt,
        workspace: workspace,
      );
    } on TunnSshException catch (error) {
      if (action == TerminalTabAction.close &&
          _closingLastTab &&
          (error.code == 'session_closed' ||
              error.code == 'transport_closed')) {
        state = TermState(muxer: _deps.session.getMuxer());
      } else {
        state = null;
        threw = true;
      }
    } catch (_) {
      state = null;
      threw = true;
    }
    if (_deps.session.isDisposed() ||
        !_deps.session.isConnected() ||
        epoch != _deps.session.getStatusEpoch()) {
      if (action == TerminalTabAction.close &&
          _closingLastTab &&
          !_deps.session.isDisposed()) {
        _inFlightTabActions = _inFlightTabActions > 0
            ? _inFlightTabActions - 1
            : 0;
        _closingLastTab = false;
        _emitTabAction(action, id: wireId, ok: true);
        return true;
      }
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
        final wasClosingLastTab = _closingLastTab;
        _closingLastTab = false;
        if ((action == TerminalTabAction.select ||
                action == TerminalTabAction.newTab) &&
            _deps.switchTracker.switchingTabId == id) {
          _deps.switchTracker.clear(notify: false);
        }
        if (action == TerminalTabAction.newTab &&
            _launchingHarnessTabId == id) {
          _launchingHarnessTabId = null;
        }
        if (action == TerminalTabAction.select &&
            _deps.tabs.getExpectedBlockedTabId() == id) {
          _deps.tabs.setExpectedBlockedTabId(null);
        }
        final wasSnapshot = _optimisticStartedOnSnapshot;
        final rollback = _preOptimisticTabs;
        _hasOptimisticTabOverride = false;
        _optimisticStartedOnSnapshot = false;
        _preOptimisticTabs = null;
        if (wasSnapshot) {
          _deps.tabs.setOptimisticSnapshotTabs(null);
        } else if (rollback != null) {
          _deps.tabs.setLiveTabs(rollback);
        }
        final rolledBackCloses = List<String>.of(_optimisticClosedTabIds);
        _optimisticClosedTabIds.clear();
        for (final closedId in rolledBackCloses) {
          _deps.hooks.onTabCloseRolledBack?.call(closedId);
        }
        _deps.cwdTracker.rollbackOptimisticCwd();
        if (!silentFailure) {
          _reportFailure(
            action,
            ctrlUnavailable:
                _deps.session.isCtrlDegraded() ||
                _deps.tabs.isUsingSnapshotTabs() ||
                threw,
          );
        } else {
          _deps.hooks.onNotifyStatus();
        }
        if (wasClosingLastTab) {
          _deps.hooks.onLastTabCloseRolledBack?.call();
        }
        _deps.hooks.onReconcileTabs();
      }
      _emitTabAction(action, id: wireId, ok: false);
      return false;
    }
    var wasClosingLastTab = false;
    if (last) {
      wasClosingLastTab = _closingLastTab;
      _closingLastTab = false;
      _hasOptimisticTabOverride = false;
      _optimisticStartedOnSnapshot = false;
      _preOptimisticTabs = null;
      _deps.tabs.setOptimisticSnapshotTabs(null);
      final remainingTabIds = <String>{for (final tab in state.tabs) tab.id};
      final survivingCloses = <String>[
        for (final closedId in _optimisticClosedTabIds)
          if (remainingTabIds.contains(closedId)) closedId,
      ];
      _optimisticClosedTabIds.clear();
      for (final closedId in survivingCloses) {
        _deps.hooks.onTabCloseRolledBack?.call(closedId);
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
    if (last &&
        action == TerminalTabAction.newTab &&
        id != null &&
        _launchingHarnessTabId == id) {
      final resolved = activeTabIn(state.tabs);
      _launchingHarnessTabId = (resolved != null && !resolved.chat)
          ? resolved.id
          : null;
    }
    _deps.hooks.applyState(state, applyTabs: last);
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
      _deps.hooks.onNotifyStatus();
    }
    _emitTabAction(action, id: wireId, ok: true);
    if (last &&
        (wasClosingLastTab ||
            (action == TerminalTabAction.close && state.muxer.isNotEmpty)) &&
        state.tabs.isEmpty) {
      _deps.hooks.onLastTabClosed?.call();
    } else if (last && wasClosingLastTab && state.tabs.isNotEmpty) {
      _deps.hooks.onLastTabCloseRolledBack?.call();
    }
    return true;
  }

  void _emitTabAction(
    TerminalTabAction action, {
    String? id,
    required bool ok,
  }) {
    _deps.hooks.emitEvent('tab_action', {
      'action': action.wireName,
      'id': id,
      'ok': ok,
      'active_after': _deps.tabs.getActiveTab()?.id,
      'count_after': _deps.tabs.getEffectiveTabs().length,
    });
  }
}
