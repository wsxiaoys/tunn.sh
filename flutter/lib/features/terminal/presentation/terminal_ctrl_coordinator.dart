import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/remote_git_branch_resolver.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_optimistic_cwd_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_action_deps.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_action_runner.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';

/// Owns `tunn.ctrl:0` status polling, node/muxer metadata, snapshot tab
/// fallback, optimistic tab mutations, in-flight mutation reconciliation,
/// blocked-tab hints, and tab-switch overlay state.
class TerminalCtrlCoordinator {
  TerminalCtrlCoordinator({
    required this.statePollInterval,
    required this.cpuWarmupDelay,
    required this.switchRedrawGrace,
    this.switchResetGrace = const Duration(milliseconds: 2500),
    required this.branchResolver,
    required this._isConnected,
    required this._getAux,
    required this._onNotifyStatus,
    required this._onCwdChanged,
    required this._emitEvent,
    this._onRemoteGeometry,
    this._onTabSwitchReady,
    this._onCtrlDegraded,
    this._onTabCloseStarted,
    this._onTabCloseRolledBack,
    this._onLastTabCloseStarted,
    this._onLastTabCloseRolledBack,
    this._onLastTabClosed,
    bool Function()? isSynchronizedOutputActive,
    this.optimisticUnblockTtl = const Duration(seconds: 3),
    this.optimisticUnblockReconcileDelay = const Duration(milliseconds: 400),
    this.clock = DateTime.now,
    List<RoomAgent> snapshotAgents = const [],
  }) {
    _snapshotTabs = snapshotTabsFromRoomAgents(snapshotAgents);
    _cwdTracker = TerminalOptimisticCwdTracker(
      branchResolver: branchResolver,
      isConnected: _isConnected,
      getAux: _getAux,
      getStatusEpoch: () => _statusEpoch,
      isDisposed: () => _disposed,
      onCwdChanged: _onCwdChanged,
    );
    _switchTracker = TerminalTabSwitchTracker(
      switchRedrawGrace: switchRedrawGrace,
      switchResetGrace: switchResetGrace,
      onNotifyStatus: _onNotifyStatus,
      onTabSwitchReady: _onTabSwitchReady,
      onCleared: _cwdTracker.clearPreSwitchCwd,
      isSynchronizedOutputActive: isSynchronizedOutputActive,
    );
    _tabActions = TerminalTabActionRunner(
      deps: TerminalTabActionDeps(
        cwdTracker: _cwdTracker,
        switchTracker: _switchTracker,
        session: TerminalTabActionSession(
          isConnected: _isConnected,
          isDisposed: () => _disposed,
          getAux: _getAux,
          getStatusEpoch: () => _statusEpoch,
          getMuxer: () => _muxer,
          isCtrlDegraded: () => _ctrlDegraded,
        ),
        tabs: TerminalTabActionTabs(
          isUsingSnapshotTabs: () => isUsingSnapshotTabs,
          getLiveTabs: () => _tabs,
          getMutableTabs: () =>
              _optimisticSnapshotTabs ??
              (isUsingSnapshotTabs ? _snapshotTabs : _tabs),
          getEffectiveTabs: () => tabs,
          getActiveTab: () => activeTab,
          findTab: _findTab,
          setLiveTabs: (next) => _tabs = next,
          setOptimisticSnapshotTabs: (next) => _optimisticSnapshotTabs = next,
          getExpectedBlockedTabId: () => _expectedBlockedTabId,
          setExpectedBlockedTabId: (id) => _expectedBlockedTabId = id,
        ),
        hooks: TerminalTabActionHooks(
          applyState: _applyState,
          onCancelTabSwitch: cancelTabSwitch,
          onReconcileTabs: _reconcileTabs,
          onNotifyStatus: _onNotifyStatus,
          emitEvent: _emitEvent,
          onTabCloseStarted: _onTabCloseStarted,
          onTabCloseRolledBack: _onTabCloseRolledBack,
          onLastTabCloseStarted: _onLastTabCloseStarted,
          onLastTabCloseRolledBack: _onLastTabCloseRolledBack,
          onLastTabClosed: _onLastTabClosed,
        ),
      ),
    );
  }

  final Duration statePollInterval;
  final Duration cpuWarmupDelay;
  final Duration switchRedrawGrace;
  final Duration switchResetGrace;
  final Duration optimisticUnblockTtl;
  final Duration optimisticUnblockReconcileDelay;
  final DateTime Function() clock;
  final RemoteGitBranchResolver branchResolver;

  final bool Function() _isConnected;
  final SshSessionAux? Function() _getAux;
  final VoidCallback _onNotifyStatus;
  final void Function(String cwd) _onCwdChanged;
  final void Function(String kind, Map<String, Object?> fields) _emitEvent;
  final void Function(int cols, int rows)? _onRemoteGeometry;
  final void Function(String tabId, String reason, int elapsedMs)?
  _onTabSwitchReady;
  final VoidCallback? _onCtrlDegraded;
  final void Function(String tabId)? _onTabCloseStarted;
  final void Function(String tabId)? _onTabCloseRolledBack;
  final VoidCallback? _onLastTabCloseStarted;
  final VoidCallback? _onLastTabCloseRolledBack;
  final VoidCallback? _onLastTabClosed;

  late final TerminalOptimisticCwdTracker _cwdTracker;
  late final TerminalTabSwitchTracker _switchTracker;
  late final TerminalTabActionRunner _tabActions;

  NodeStats? _nodeStats;
  String _muxer = '';
  // Remembers whether live `tunn.ctrl:0` state reported a multiplexer across
  // disconnect/reconnect cycles (not cleared by `clearStatus()`), so silent
  // reconnect knows whether the remote node will replay muxer scrollback.
  bool? _lastKnownHasMuxer;
  // Remembers the last confirmed active tab ID across disconnect/reconnect
  // cycles (not cleared by `clearStatus()`), so L2 auto-reconnect reattaches
  // to the same tab instead of snapping back to the muxer's default tab.
  String? _lastKnownActiveTabId;
  List<TerminalTab> _tabs = const [];
  List<TerminalTab> _snapshotTabs = const [];
  List<TerminalTab>? _optimisticSnapshotTabs;
  List<TermHarness> _harnesses = const [];
  bool _hasLiveState = false;
  bool _ctrlDegraded = false;
  Timer? _stateTimer;
  Timer? _cpuWarmupTimer;
  bool _pollingState = false;
  int _statePollCount = 0;
  // Bumped whenever polling stops, so an in-flight poll that resolves after a
  // disconnect cannot repopulate the cleared status.
  int _statusEpoch = 0;
  // Re-run the state poll once the in-flight one settles: a refused tab action
  // asked for a reconcile while a (stale) poll was already on the wire.
  bool _repollQueued = false;
  bool _resetBackoffOnRepoll = false;

  // Tab id opened from a blocked agent row on the Room screen; holds the
  // blocked keypad immediately while the session connects or switches tabs
  // until a live TermState snapshot confirms that tab's real status.
  String? _expectedBlockedTabId;

  // Tabs optimistically projected from `blocked` -> `working` immediately after
  // the user replies, until a live TermState confirms the transition, a newer
  // blocked prompt arrives, or the TTL rolls the projection back.
  final Map<String, ({String blockedSince, DateTime expiresAt})>
  _optimisticUnblocks = <String, ({String blockedSince, DateTime expiresAt})>{};
  Timer? _optimisticUnblockTimer;
  Timer? _optimisticUnblockReconcileTimer;

  bool _disposed = false;

  /// Whether [id] is the local placeholder of a new tab the node has not
  /// confirmed yet. It has no muxer id, so no tab action can address it.
  static bool isPendingTabId(String id) => isPendingTerminalTabId(id);

  String? get cwd => _cwdTracker.cwd;
  String? get cwdPlaceholder => _cwdTracker.cwdPlaceholder;
  String? get gitBranch => _cwdTracker.gitBranch;
  NodeStats? get nodeStats => _nodeStats;
  String get muxer => _muxer;

  bool get isUsingSnapshotTabs =>
      _muxer.isEmpty &&
      _snapshotTabs.isNotEmpty &&
      (_ctrlDegraded || !_hasLiveState);

  bool get ctrlDegraded => _ctrlDegraded;

  bool get isCtrlDegraded =>
      _ctrlDegraded || (_isConnected() && _getAux() == null && muxer.isEmpty);

  String? get tabActionFailure => _tabActions.tabActionFailure;

  List<TerminalTab> get tabs {
    if (_optimisticSnapshotTabs != null) {
      return _optimisticSnapshotTabs!;
    }
    if (isUsingSnapshotTabs) {
      return _snapshotTabs;
    }
    if (_optimisticUnblocks.isEmpty) {
      return _tabs;
    }
    final now = clock();
    List<TerminalTab>? projected;
    for (var i = 0; i < _tabs.length; i++) {
      final tab = _tabs[i];
      if (_isOptimisticallyUnblocked(tab, now)) {
        projected ??= List<TerminalTab>.of(_tabs);
        projected[i] = tab.copyWith(
          status: AgentStatus(
            state: AgentState.working,
            prevMsg: tab.status!.prevMsg,
          ),
        );
      }
    }
    return projected == null
        ? _tabs
        : List<TerminalTab>.unmodifiable(projected);
  }

  List<TermHarness> get availableHarnesses => _harnesses;

  TerminalTab? get activeTab => activeTabIn(tabs);

  bool get hasMuxer =>
      muxer.isNotEmpty ||
      isUsingSnapshotTabs ||
      _optimisticSnapshotTabs != null;

  /// Whether this session is known to be backed by a multiplexer, preserved
  /// across disconnect/reconnect cycles. Prefers the latest live [TermState]
  /// when available, falling back to room snapshot agents before any live
  /// state has been observed.
  bool get hadMuxer => _lastKnownHasMuxer ?? _snapshotTabs.isNotEmpty;

  /// The last confirmed active tab ID from live `tunn.ctrl:0` state, preserved
  /// across disconnect/reconnect cycles so L2 auto-reconnect can reattach to it.
  String? get lastKnownActiveTabId => _lastKnownActiveTabId;

  bool get hasTabs => hasMuxer && tabs.isNotEmpty;

  bool get hasBackgroundBlockedTab =>
      hasTabs &&
      tabs.any((tab) => !tab.active && (tab.status?.isBlocked ?? false));

  String? get expectedBlockedTabId => _expectedBlockedTabId;

  bool get isActiveTabBlocked =>
      (activeTab?.status?.isBlocked ?? false) || _expectedBlockedTabId != null;

  String? get effectiveActiveTabId => _expectedBlockedTabId ?? activeTab?.id;

  bool get isSwitchingTab => _switchTracker.isSwitchingTab;

  bool get hasInFlightTabActions => _tabActions.inFlightCount > 0;

  bool get isClosingLastTab => _tabActions.isClosingLastTab;

  bool get isCreatingTab => _switchTracker.isCreatingTab;

  bool get isAwaitingSwitchRedraw => _switchTracker.isAwaitingSwitchRedraw;

  String? get switchingTabId => _switchTracker.switchingTabId;

  String? get switchingTabTitle => _switchTracker.switchingTabTitle;

  String? get switchingPreviewSnippet => _switchTracker.switchingPreviewSnippet;

  String? get switchingPreviewTimestamp =>
      _switchTracker.switchingPreviewTimestamp;

  AgentState? get switchingPreviewAlertState =>
      _switchTracker.switchingPreviewAlertState;

  void clearTabActionFailure() => _tabActions.clearFailure(notify: true);

  /// Updates the room's already-decrypted [RoomNode.agents] snapshot for this
  /// node. Used as a fallback for the `[N]` tab button and tab sheet whenever
  /// `tunn.ctrl:0` has not provided live muxer state.
  void updateSnapshotAgents(List<RoomAgent> agents) {
    final next = snapshotTabsFromRoomAgents(agents);
    if (listEquals(next, _snapshotTabs)) {
      return;
    }
    final wasUsing = isUsingSnapshotTabs;
    _snapshotTabs = next;
    if (_optimisticSnapshotTabs != null) {
      return;
    }
    if (isUsingSnapshotTabs) {
      _emitStateApplied();
    }
    if (wasUsing || isUsingSnapshotTabs) {
      _onNotifyStatus();
    }
  }

  void expectBlockedTab(String tabId) {
    if (tabId.isEmpty || _expectedBlockedTabId == tabId) {
      return;
    }
    _expectedBlockedTabId = tabId;
    _onNotifyStatus();
  }

  void clearExpectedBlockedTab() {
    if (_expectedBlockedTabId == null) {
      return;
    }
    _expectedBlockedTabId = null;
    _onNotifyStatus();
  }

  /// Optimistically projects the focused blocked tab to [AgentState.working]
  /// after the user submits a reply, and schedules an accelerated state poll
  /// plus a TTL rollback timer if the node still reports the same blocked state.
  void markActiveTabOptimisticallyUnblocked() {
    if (_disposed || !_isConnected()) {
      return;
    }
    final clearedExpectedId = _expectedBlockedTabId;
    if (clearedExpectedId != null) {
      _expectedBlockedTabId = null;
    }
    final active = activeTab;
    String? targetTabId;
    var blockedSince = '';
    if (active != null && (active.status?.isBlocked ?? false)) {
      targetTabId = active.id;
      blockedSince = active.status!.since.trim();
    } else if (clearedExpectedId != null &&
        (active == null || active.id == clearedExpectedId)) {
      targetTabId = clearedExpectedId;
    }
    if (targetTabId != null) {
      _optimisticUnblocks[targetTabId] = (
        blockedSince: blockedSince,
        expiresAt: clock().add(optimisticUnblockTtl),
      );
      _rescheduleOptimisticUnblockTimer();
      _scheduleOptimisticUnblockReconcile();
      _onNotifyStatus();
      return;
    }
    if (clearedExpectedId != null) {
      _onNotifyStatus();
    }
  }

  bool _isOptimisticallyUnblocked(TerminalTab tab, DateTime now) {
    final entry = _optimisticUnblocks[tab.id];
    if (entry == null || !entry.expiresAt.isAfter(now)) {
      return false;
    }
    return tab.status?.isBlocked ?? false;
  }

  void _clearOptimisticUnblocks() {
    _optimisticUnblocks.clear();
    _optimisticUnblockTimer?.cancel();
    _optimisticUnblockTimer = null;
    _optimisticUnblockReconcileTimer?.cancel();
    _optimisticUnblockReconcileTimer = null;
  }

  bool _pruneExpiredOptimisticUnblocks() {
    if (_optimisticUnblocks.isEmpty) {
      return false;
    }
    final now = clock();
    var removed = false;
    _optimisticUnblocks.removeWhere((_, entry) {
      final expired = !entry.expiresAt.isAfter(now);
      if (expired) {
        removed = true;
      }
      return expired;
    });
    return removed;
  }

  void _rescheduleOptimisticUnblockTimer() {
    _optimisticUnblockTimer?.cancel();
    _optimisticUnblockTimer = null;
    if (_disposed || _optimisticUnblocks.isEmpty) {
      _optimisticUnblockReconcileTimer?.cancel();
      _optimisticUnblockReconcileTimer = null;
      return;
    }
    DateTime? earliest;
    for (final entry in _optimisticUnblocks.values) {
      if (earliest == null || entry.expiresAt.isBefore(earliest)) {
        earliest = entry.expiresAt;
      }
    }
    if (earliest == null) {
      return;
    }
    final remaining = earliest.difference(clock());
    final delay = remaining.isNegative ? Duration.zero : remaining;
    _optimisticUnblockTimer = Timer(delay, _handleOptimisticUnblockExpiry);
  }

  void _handleOptimisticUnblockExpiry() {
    _optimisticUnblockTimer = null;
    if (_disposed) {
      return;
    }
    final removed = _pruneExpiredOptimisticUnblocks();
    _rescheduleOptimisticUnblockTimer();
    if (removed) {
      _onNotifyStatus();
    }
  }

  void _scheduleOptimisticUnblockReconcile() {
    if (_disposed || !_isConnected() || _getAux() == null) {
      return;
    }
    if (_optimisticUnblockReconcileTimer != null) {
      return;
    }
    _optimisticUnblockReconcileTimer = Timer(
      optimisticUnblockReconcileDelay,
      () {
        _optimisticUnblockReconcileTimer = null;
        if (_disposed || !_isConnected() || _getAux() == null) {
          return;
        }
        _reconcileTabs();
      },
    );
  }

  bool _reconcileOptimisticUnblocks(List<TerminalTab> liveTabs) {
    if (_optimisticUnblocks.isEmpty) {
      return false;
    }
    var removed = _pruneExpiredOptimisticUnblocks();
    if (_optimisticUnblocks.isNotEmpty) {
      final liveById = <String, TerminalTab>{
        for (final tab in liveTabs) tab.id: tab,
      };
      final toRemove = <String>[];
      for (final entry in _optimisticUnblocks.entries) {
        final liveTab = liveById[entry.key];
        final liveStatus = liveTab?.status;
        if (liveTab == null || liveStatus == null || !liveStatus.isBlocked) {
          toRemove.add(entry.key);
        } else {
          final recordedSince = entry.value.blockedSince;
          final liveSince = liveStatus.since.trim();
          if (recordedSince.isNotEmpty &&
              liveSince.isNotEmpty &&
              liveSince != recordedSince) {
            toRemove.add(entry.key);
          }
        }
      }
      for (final id in toRemove) {
        _optimisticUnblocks.remove(id);
        removed = true;
      }
    }
    if (removed) {
      _rescheduleOptimisticUnblockTimer();
    }
    return removed;
  }

  TerminalTab? _findTab(String id) => findTabById(
    id,
    primary: tabs,
    fallback: isUsingSnapshotTabs ? const [] : _snapshotTabs,
  );

  void beginTabSwitch(
    String tabId, {
    String? title,
    String? previewSnippet,
    String? previewTimestamp,
    AgentState? previewAlertState,
  }) {
    if (tabId.isEmpty) {
      return;
    }
    if (_isConnected() &&
        activeTab?.id == tabId &&
        !_switchTracker.isSwitchingTab &&
        _tabActions.inFlightCount == 0) {
      return;
    }
    _cwdTracker.capturePreSwitchCwd();
    final resolvedTitle = (title != null && title.isNotEmpty)
        ? title
        : tabTitleForId(tabId, tabs);
    final switchChanged = _switchTracker.begin(
      tabId,
      resolvedTitle: resolvedTitle,
      previewSnippet: previewSnippet,
      previewTimestamp: previewTimestamp,
      previewAlertState: previewAlertState,
    );
    final dirChanged = _cwdTracker.applyOptimisticDirectoryForTab(
      tabId,
      _findTab(tabId),
    );
    if (switchChanged || dirChanged) {
      _onNotifyStatus();
    }
  }

  /// Arms the redraw wait immediately after connect when the remote server
  /// accepted `TUNN_INITIAL_TAB`, so the first stdout bytes from the target tab
  /// dismiss the switching scrim without waiting for a `selectTab` round-trip.
  void armInitialTabRedraw(String tabId) {
    if (_disposed) {
      return;
    }
    _switchTracker.armInitialRedraw(tabId);
  }

  /// Handles a silent reconnect that preserved a pending tab switch when the
  /// server did not accept `TUNN_INITIAL_TAB`. Without a control channel,
  /// clears the preserved navigation immediately so the scrim and blocked
  /// keypad hint cannot stay stranded; otherwise leaves live-state polling to
  /// finish or clear the switch in [_applyState].
  void onReconnectWithoutInitialTab(String tabId) {
    if (_disposed) {
      return;
    }
    final cleared = _switchTracker.onReconnectWithoutInitialTab(
      tabId,
      hasAux: _getAux() != null,
    );
    if (cleared && _expectedBlockedTabId == tabId) {
      _expectedBlockedTabId = null;
    }
  }

  void cancelTabSwitch() {
    final switchingId = _switchTracker.switchingTabId;
    final shouldRollback =
        switchingId != null &&
        activeTab?.id != switchingId &&
        _tabActions.inFlightCount == 0;
    var dirChanged = false;
    if (shouldRollback) {
      dirChanged = _cwdTracker.rollbackSwitchCwd();
    }
    final hadSwitch = _switchTracker.clear(notify: false);
    if (hadSwitch || dirChanged) {
      _onNotifyStatus();
    }
    if (shouldRollback && _isConnected() && _getAux() != null) {
      _reconcileTabs();
    }
  }

  /// Prepares control-channel state for a newly established connection.
  void prepareForConnected() {
    _hasLiveState = false;
    _ctrlDegraded = _getAux() == null;
    _tabActions.clearFailure(notify: false);
    if (_ctrlDegraded && _snapshotTabs.isNotEmpty && isUsingSnapshotTabs) {
      _emitStateApplied();
    }
  }

  /// Clears any pending tab-switch scrim when a connection attempt fails.
  void onConnectionFailed() {
    _switchTracker.clear(notify: false);
    _cwdTracker.onConnectionFailed();
  }

  /// Clears the tab-switch scrim once the target tab's redraw bytes arrive.
  void onTerminalOutput(String data) {
    _switchTracker.onTerminalOutput(data);
  }

  /// Dismisses the tab-switch scrim when DEC Mode 2026 synchronized output
  /// ends after redraw output has already arrived.
  void onSynchronizedOutputEnded() {
    _switchTracker.onSynchronizedOutputEnded();
  }

  /// Resets control-channel backoff and re-polls if degraded when returning to
  /// the foreground with a live session.
  void onResumeAliveSession() {
    _getAux()?.resetCtrlBackoff();
    if (_ctrlDegraded || !_hasLiveState) {
      if (_pollingState) {
        _repollQueued = true;
        _resetBackoffOnRepoll = true;
      } else {
        unawaited(_pollState());
      }
    }
  }

  /// Resets control-channel backoff and triggers a fresh state poll when the
  /// underlying tunnel link recovers from a detached (`linkDown`) state.
  void onLinkRestored() {
    _getAux()?.resetCtrlBackoff();
    if (_pollingState) {
      _repollQueued = true;
      _resetBackoffOnRepoll = true;
    } else if (_ctrlDegraded || !_hasLiveState) {
      unawaited(_pollState());
    }
  }

  /// Begins polling the terminal state for a session that exposes
  /// [SshSessionAux]. A session without those capabilities polls nothing.
  void startPolling() {
    stopPolling();
    if (_getAux() == null) {
      return;
    }
    _statePollCount = 0;
    unawaited(_pollState());
    _cpuWarmupTimer = Timer(cpuWarmupDelay, () {
      if (_nodeStats == null || _nodeStats!.cpu < 0) {
        unawaited(_pollState());
      }
    });
    _stateTimer = Timer.periodic(
      statePollInterval,
      (_) => unawaited(_pollState()),
    );
  }

  void stopPolling() {
    _statusEpoch += 1;
    _tabActions.resetMutations();
    _repollQueued = false;
    _resetBackoffOnRepoll = false;
    _stateTimer?.cancel();
    _cpuWarmupTimer?.cancel();
    _stateTimer = null;
    _cpuWarmupTimer = null;
    _clearOptimisticUnblocks();
    _pollingState = false;
    _statePollCount = 0;
  }

  void clearStatus({bool preservePendingNavigation = false}) {
    _clearOptimisticUnblocks();
    _tabActions.resetMutations();
    if (preservePendingNavigation) {
      _switchTracker.prepareForSilentReconnect();
    } else {
      _switchTracker.clear(notify: false);
      _expectedBlockedTabId = null;
    }
    _cwdTracker.clear();
    _nodeStats = null;
    _muxer = '';
    // Intentionally preserve `_lastKnownHasMuxer` and `_lastKnownActiveTabId`
    // across disconnects so a subsequent reconnect still knows whether the
    // session is muxer-backed and which tab was focused before the first live
    // `TermState` poll lands.
    _tabs = const [];
    _harnesses = const [];
    _hasLiveState = false;
    _ctrlDegraded = false;
    _tabActions.clearFailure(notify: false);
  }

  void _markCtrlDegraded() {
    final wasDegraded = _ctrlDegraded;
    final wasUsingSnapshot = isUsingSnapshotTabs;
    final clearedPendingId = _switchTracker.clearReconnectPendingOnDegraded();
    if (clearedPendingId != null && _expectedBlockedTabId == clearedPendingId) {
      _expectedBlockedTabId = null;
    }
    _ctrlDegraded = true;
    if (!wasDegraded &&
        (_hasLiveState || _muxer.isNotEmpty || _snapshotTabs.isNotEmpty)) {
      _onCtrlDegraded?.call();
    }
    if (!wasUsingSnapshot && isUsingSnapshotTabs) {
      _emitStateApplied();
    }
    if (!wasDegraded || clearedPendingId != null) {
      _onNotifyStatus();
    }
  }

  Future<void> _pollState() async {
    if (_disposed || !_isConnected() || _pollingState) {
      return;
    }
    final aux = _getAux();
    if (aux == null) {
      return;
    }
    _pollingState = true;
    final epoch = _statusEpoch;
    final tabEpoch = _tabActions.mutationEpoch;
    try {
      final state = await aux.fetchState();
      if (_disposed || !_isConnected() || epoch != _statusEpoch) {
        return;
      }
      if (state == null) {
        // Keep the last live snapshot (or fall back to room snapshot agents)
        // and surface degraded state rather than failing silently.
        _markCtrlDegraded();
        return;
      }
      // A snapshot taken before a tab mutation, or while a tab action is still
      // unanswered, would put the old tab list (and old tab cwd) back: keep
      // the optimistic ones and take only the non-tab fields.
      final applyTabs =
          _tabActions.inFlightCount == 0 &&
          tabEpoch == _tabActions.mutationEpoch;
      _applyState(state, applyTabs: applyTabs);
      _statePollCount += 1;
      // `git checkout` does not move the folder, so refresh the branch every
      // few polls as well as on a folder change.
      final current = _cwdTracker.cwd;
      if (applyTabs && current != null && _statePollCount % 3 == 0) {
        _cwdTracker.resolveBranchFor(current);
      }
    } catch (_) {
      if (!_disposed && _isConnected() && epoch == _statusEpoch) {
        _markCtrlDegraded();
      }
    } finally {
      _pollingState = false;
      // A refused tab action asked for a reconcile while this (stale) poll was
      // on the wire: read the node's tab list again now.
      if (_repollQueued && epoch == _statusEpoch) {
        _repollQueued = false;
        if (_resetBackoffOnRepoll) {
          _resetBackoffOnRepoll = false;
          _getAux()?.resetCtrlBackoff();
        }
        unawaited(_pollState());
      }
    }
  }

  /// Triggers an immediate state poll when connected (or queues one behind an
  /// in-flight poll), e.g. when jumping to a tab not yet in [tabs].
  void refreshState() {
    if (!_isConnected() || _getAux() == null) {
      return;
    }
    _reconcileTabs();
  }

  void _reconcileTabs() {
    if (_pollingState) {
      _repollQueued = true;
      return;
    }
    unawaited(_pollState());
  }

  void _applyState(TermState state, {bool applyTabs = true}) {
    var changed = false;
    final wasUsingSnapshot = isUsingSnapshotTabs;
    final previousTabs = tabs;
    if (!_hasLiveState) {
      _hasLiveState = true;
    }
    if (_ctrlDegraded) {
      _ctrlDegraded = false;
      changed = true;
    }
    if (_tabActions.tabActionFailure != null) {
      _tabActions.clearFailure(notify: false);
      changed = true;
    }
    final stateActiveTab = activeTabIn(state.tabs);
    if (applyTabs) {
      _cwdTracker.pruneTabCwds(state.tabs.map((tab) => tab.id));
    }
    if (state.cwd.isNotEmpty && stateActiveTab != null) {
      if (applyTabs || _tabs.any((tab) => tab.id == stateActiveTab.id)) {
        _cwdTracker.recordLiveTabCwd(stateActiveTab.id, state.cwd);
      }
    }
    String? reconnectSelectTabId;
    if (applyTabs) {
      final reconnect = _switchTracker.reconcileReconnectPending(
        state.tabs,
        stateActiveTab?.id,
      );
      if (reconnect.cleared) {
        changed = true;
      }
      reconnectSelectTabId = reconnect.selectTabId;
    }
    final switchingToDifferentTab =
        _switchTracker.switchingTabId != null &&
        state.tabs.isNotEmpty &&
        stateActiveTab?.id != _switchTracker.switchingTabId;
    if (applyTabs && !switchingToDifferentTab) {
      if (_cwdTracker.applyLiveCwd(state.cwd)) {
        changed = true;
      }
    }
    // A snapshot without a stats sample keeps the last one rather than
    // blanking the meta row.
    final stats = state.stats;
    if (stats != null && stats != _nodeStats) {
      _nodeStats = stats;
      changed = true;
    }
    _lastKnownHasMuxer = state.muxer.isNotEmpty;
    if (applyTabs) {
      if (stateActiveTab != null && !isPendingTabId(stateActiveTab.id)) {
        _lastKnownActiveTabId = stateActiveTab.id;
      } else if (state.muxer.isEmpty) {
        _lastKnownActiveTabId = null;
      }
    }
    if (state.muxer != _muxer) {
      _muxer = state.muxer;
      changed = true;
    }
    if (applyTabs) {
      _optimisticSnapshotTabs = null;
      if (!listEquals(state.tabs, _tabs)) {
        _tabs = state.tabs;
      }
      if (_reconcileOptimisticUnblocks(state.tabs)) {
        changed = true;
      }
      if (!listEquals(previousTabs, tabs)) {
        changed = true;
      }
    } else if (_optimisticSnapshotTabs != null) {
      // Seed `_tabs` behind the in-flight snapshot overlay so that if a stale
      // poll or earlier pipelined reply flips `isUsingSnapshotTabs` to false
      // and the last action subsequently rolls back (`_optimisticSnapshotTabs`
      // cleared), `tabs` falls back to live `_tabs` instead of `[]`.
      _tabs = state.tabs;
    }
    if (wasUsingSnapshot != isUsingSnapshotTabs) {
      changed = true;
    }
    if (applyTabs && _expectedBlockedTabId != null) {
      final expectedId = _expectedBlockedTabId!;
      final hasExpected = state.tabs.any((tab) => tab.id == expectedId);
      final isExpectedActive = activeTab?.id == expectedId;
      // Clear once live TermState confirms the expected tab is active (so its
      // real status takes over) or proves that tab no longer exists. Keep the
      // hint while the expected tab is present but not yet active (selectTab
      // is still in flight).
      if (!hasExpected || isExpectedActive) {
        _expectedBlockedTabId = null;
        changed = true;
      }
    }
    if (!listEquals(state.harnesses, _harnesses)) {
      _harnesses = state.harnesses;
      changed = true;
    }
    final remoteCols = state.cols;
    final remoteRows = state.rows;
    if (remoteCols != null &&
        remoteRows != null &&
        remoteCols > 0 &&
        remoteRows > 0) {
      _onRemoteGeometry?.call(remoteCols, remoteRows);
    }
    _emitStateApplied();
    if (changed) {
      _onNotifyStatus();
    }
    if (reconnectSelectTabId != null &&
        !_disposed &&
        _isConnected() &&
        _tabActions.inFlightCount == 0 &&
        _switchTracker.switchingTabId == reconnectSelectTabId) {
      unawaited(selectTab(reconnectSelectTabId, silentFailure: true));
    }
  }

  Future<bool> selectTab(String id, {bool silentFailure = false}) =>
      _tabActions.selectTab(id, silentFailure: silentFailure);

  Future<bool> newTab({String? cwd, String? harness, String? prompt}) =>
      _tabActions.newTab(cwd: cwd, harness: harness, prompt: prompt);

  Future<bool> closeTab(String id) {
    if (_optimisticUnblocks.remove(id) != null) {
      _rescheduleOptimisticUnblockTimer();
    }
    return _tabActions.closeTab(id);
  }

  Future<bool> selectAdjacentTab(int offset) =>
      _tabActions.selectAdjacentTab(offset);

  void _emitStateApplied() {
    _emitEvent('state_applied', {
      'muxer': _muxer,
      'tab_count': tabs.length,
      'active_tab': activeTab?.id,
      'source': isUsingSnapshotTabs ? 'room_fallback' : 'ctrl',
    });
  }

  void dispose() {
    _disposed = true;
    stopPolling();
    clearStatus();
    _switchTracker.dispose();
    branchResolver.dispose();
  }
}
