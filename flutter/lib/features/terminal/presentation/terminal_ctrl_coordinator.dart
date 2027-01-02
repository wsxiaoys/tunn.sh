import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_ctrl_polling_policy.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_optimistic_cwd_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_action_deps.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_action_runner.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';

bool _defaultIsFocused() => true;

/// Owns node daemon HTTP status polling, node/muxer metadata, snapshot tab
/// fallback, optimistic tab mutations, in-flight mutation reconciliation,
/// blocked-tab hints, and tab-switch overlay state.
class TerminalCtrlCoordinator {
  TerminalCtrlCoordinator({
    this.pollingPolicy = const TerminalCtrlPollingPolicy(),
    required this.switchRedrawGrace,
    this.switchResetGrace = const Duration(milliseconds: 2500),
    this.switchSyncOutputGrace = const Duration(milliseconds: 1200),
    required Future<CachedGitStatus> Function(String cwd, {bool force})
    loadGitStatus,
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
    bool Function()? isVtGround,
    this._isFocused = _defaultIsFocused,
    this._clock = DateTime.now,
    this.nodePlatform = '',
    List<RoomAgent> snapshotAgents = const [],
  }) {
    _snapshotTabs = snapshotTabsFromRoomAgents(snapshotAgents);
    _cwdTracker = TerminalOptimisticCwdTracker(
      loadGitStatus: loadGitStatus,
      onBranchChanged: _onNotifyStatus,
      isConnected: _isConnected,
      getAux: _getAux,
      getStatusEpoch: () => _statusEpoch,
      isDisposed: () => _disposed,
      onCwdChanged: _onCwdChanged,
    );
    _switchTracker = TerminalTabSwitchTracker(
      switchRedrawGrace: switchRedrawGrace,
      switchResetGrace: switchResetGrace,
      switchSyncOutputGrace: switchSyncOutputGrace,
      onNotifyStatus: _onNotifyStatus,
      onTabSwitchReady: _onTabSwitchReady,
      onCleared: _cwdTracker.clearPreSwitchCwd,
      isSynchronizedOutputActive: isSynchronizedOutputActive,
      isVtGround: isVtGround,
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
          isWindows: () => isWindowsPlatform(nodePlatform),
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

  final TerminalCtrlPollingPolicy pollingPolicy;
  final Duration switchRedrawGrace;
  final Duration switchResetGrace;
  final Duration switchSyncOutputGrace;
  final String nodePlatform;

  final bool Function() _isConnected;
  final SshSessionAux? Function() _getAux;
  final bool Function() _isFocused;
  final DateTime Function() _clock;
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
  int _chatPort = 0;
  // Remembers whether live node control state reported a multiplexer across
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
  bool _pollingActive = false;
  bool _appPaused = false;
  Duration? _activePollInterval;
  DateTime? _lastBranchRefreshAt;
  Timer? _stateTimer;
  Timer? _cpuWarmupTimer;
  bool _pollingState = false;
  // Bumped whenever polling stops, so an in-flight poll that resolves after a
  // disconnect cannot repopulate the cleared status.
  int _statusEpoch = 0;
  // Re-run the state poll once the in-flight one settles: a refused tab action
  // asked for a reconcile while a (stale) poll was already on the wire.
  bool _repollQueued = false;

  // Tab id opened from a blocked agent row on the Room screen; holds the
  // blocked keypad immediately while the session connects or switches tabs
  // until a live TermState snapshot confirms that tab's real status.
  String? _expectedBlockedTabId;

  // Short-lived accelerated state-poll timers scheduled after the user submits
  // a reply to a blocked prompt, so live node control state confirms whether
  // the agent left `blocked` (or moved to a follow-up question) without
  // waiting for the regular periodic poll interval.
  final List<Timer> _blockedReplyPollTimers = [];

  bool _disposed = false;

  /// Whether [id] is the local placeholder of a new tab the node has not
  /// confirmed yet. It has no muxer id, so no tab action can address it.
  static bool isPendingTabId(String id) => isPendingTerminalTabId(id);

  String? get cwd => _cwdTracker.cwd;
  String? get cwdPlaceholder => _cwdTracker.cwdPlaceholder;
  String? get gitBranch => _cwdTracker.gitBranch;
  NodeStats? get nodeStats => _nodeStats;
  String get muxer => _muxer;
  int get chatPort => _chatPort;
  bool get hasLiveState => _hasLiveState;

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
    return _tabs;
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

  /// The last confirmed active tab ID from live node control state, preserved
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

  String? get launchingHarnessTabId => _tabActions.launchingHarnessTabId;

  bool get isCreatingTab => _switchTracker.isCreatingTab;

  void clearLaunchingHarnessTab() {
    if (_tabActions.clearLaunchingHarnessTab()) {
      _onNotifyStatus();
    }
  }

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
  /// live node control has not provided muxer state.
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
      _syncPollCadence();
      _onNotifyStatus();
    }
  }

  void expectBlockedTab(String tabId) {
    if (tabId.isEmpty || _expectedBlockedTabId == tabId) {
      return;
    }
    _expectedBlockedTabId = tabId;
    _syncPollCadence();
    _onNotifyStatus();
  }

  void clearExpectedBlockedTab() {
    if (_expectedBlockedTabId == null) {
      return;
    }
    _expectedBlockedTabId = null;
    _syncPollCadence();
    _onNotifyStatus();
  }

  /// Schedules accelerated node control state polls after the user submits a
  /// reply to a blocked prompt.
  ///
  /// Does not mutate tab state optimistically: [isActiveTabBlocked] stays true
  /// until live `TermState` confirms the prompt left `blocked`, avoiding
  /// keypad flicker on consecutive multi-question prompts.
  void notifyBlockedReplySent() {
    if (_disposed ||
        !_isConnected() ||
        _getAux() == null ||
        !isActiveTabBlocked ||
        _appPaused) {
      return;
    }
    _cancelBlockedReplyPolls();
    final seen = <Duration>{};
    for (final delay in pollingPolicy.blockedReplyPollDelays) {
      if (delay <= Duration.zero || !seen.add(delay)) {
        continue;
      }
      late final Timer timer;
      timer = Timer(delay, () {
        _blockedReplyPollTimers.remove(timer);
        if (_disposed || _appPaused || !_isConnected() || _getAux() == null) {
          return;
        }
        _reconcileTabs();
      });
      _blockedReplyPollTimers.add(timer);
    }
  }

  void _cancelBlockedReplyPolls() {
    for (final timer in _blockedReplyPollTimers) {
      timer.cancel();
    }
    _blockedReplyPollTimers.clear();
  }

  void _syncPollCadence() {
    if (_disposed || !_pollingActive || _appPaused || !_isConnected()) {
      _stateTimer?.cancel();
      _stateTimer = null;
      _activePollInterval = null;
      return;
    }
    final desired = pollingPolicy.intervalFor(
      isFocused: _isFocused(),
      isActiveTabBlocked: isActiveTabBlocked,
    );
    if (desired <= Duration.zero) {
      _stateTimer?.cancel();
      _stateTimer = null;
      _activePollInterval = null;
      return;
    }
    if (_stateTimer != null && _activePollInterval == desired) {
      return;
    }
    _stateTimer?.cancel();
    _activePollInterval = desired;
    _stateTimer = Timer.periodic(desired, (_) => unawaited(_pollState()));
  }

  /// Adjusts periodic polling cadence when session focus changes, and triggers
  /// an immediate state refresh when gaining focus on a connected session.
  void onFocusChanged(bool focused) {
    if (_disposed) {
      return;
    }
    if (focused) {
      _appPaused = false;
      _syncPollCadence();
      if (_pollingActive && _isConnected() && _getAux() != null) {
        refreshState();
      }
    } else {
      _syncPollCadence();
    }
  }

  /// Suspends all periodic and follow-up polling timers while the app is
  /// inactive or backgrounded.
  void onAppPaused() {
    if (_disposed) {
      return;
    }
    _appPaused = true;
    _stateTimer?.cancel();
    _stateTimer = null;
    _activePollInterval = null;
    _cpuWarmupTimer?.cancel();
    _cpuWarmupTimer = null;
    _cancelBlockedReplyPolls();
  }

  /// Restores periodic polling cadence after a transient `inactive -> resumed`
  /// transition without triggering a full reconnect.
  void onAppResumedFromInactive() {
    if (_disposed || !_appPaused) {
      return;
    }
    _appPaused = false;
    _syncPollCadence();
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
    if (_tabActions.launchingHarnessTabId != null &&
        _tabActions.launchingHarnessTabId != tabId) {
      _tabActions.clearLaunchingHarnessTab();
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
      _syncPollCadence();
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

  /// Applies a bare-shell working directory reported by `ghostty_dart`
  /// (`terminal.onPwdChanged` / `terminal.onReset`). Ignored while a muxer is
  /// active so muxer tabs keep authoritative per-tab CWD.
  void onShellPwdChanged(String? normalizedPath) {
    if (_disposed || _muxer.isNotEmpty) {
      return;
    }
    if (_cwdTracker.applyBareShellCwd(normalizedPath)) {
      _lastBranchRefreshAt = normalizedPath != null && normalizedPath.isNotEmpty
          ? _clock()
          : null;
      _onNotifyStatus();
    }
  }

  /// Resumes polling and re-polls if degraded when returning to the foreground
  /// with a live session.
  void onResumeAliveSession() {
    _appPaused = false;
    _syncPollCadence();
    if (_ctrlDegraded || !_hasLiveState) {
      if (_pollingState) {
        _repollQueued = true;
      } else {
        unawaited(_pollState());
      }
    }
  }

  /// Triggers a fresh state poll when the underlying tunnel link recovers from
  /// a detached (`linkDown`) state.
  void onLinkRestored() {
    if (_pollingState) {
      _repollQueued = true;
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
    _pollingActive = true;
    if (!_appPaused) {
      unawaited(_pollState());
      if (pollingPolicy.cpuWarmupDelay > Duration.zero) {
        _cpuWarmupTimer = Timer(pollingPolicy.cpuWarmupDelay, () {
          _cpuWarmupTimer = null;
          if (_disposed || _appPaused) {
            return;
          }
          if (_nodeStats == null || _nodeStats!.cpu < 0) {
            unawaited(_pollState());
          }
        });
      }
    }
    _syncPollCadence();
  }

  void stopPolling() {
    _statusEpoch += 1;
    _pollingActive = false;
    _tabActions.resetMutations();
    _repollQueued = false;
    _stateTimer?.cancel();
    _cpuWarmupTimer?.cancel();
    _stateTimer = null;
    _cpuWarmupTimer = null;
    _activePollInterval = null;
    _lastBranchRefreshAt = null;
    _cancelBlockedReplyPolls();
    _pollingState = false;
  }

  void clearStatus({bool preservePendingNavigation = false}) {
    _cancelBlockedReplyPolls();
    _lastBranchRefreshAt = null;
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
    _chatPort = 0;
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
      _syncPollCadence();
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
      // `git checkout` does not move the folder, so refresh the branch
      // periodically while focused (as well as on any folder change).
      final current = _cwdTracker.cwd;
      if (applyTabs &&
          _isFocused() &&
          current != null &&
          pollingPolicy.gitBranchRefreshInterval > Duration.zero) {
        final now = _clock();
        if (_lastBranchRefreshAt == null ||
            now.difference(_lastBranchRefreshAt!) >=
                pollingPolicy.gitBranchRefreshInterval) {
          _lastBranchRefreshAt = now;
          _cwdTracker.resolveBranchFor(current, force: true);
        }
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
      changed = true;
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
      if (_cwdTracker.applyLiveCwd(
        state.cwd,
        hasMuxer: state.muxer.isNotEmpty,
      )) {
        _lastBranchRefreshAt = state.cwd.isNotEmpty ? _clock() : null;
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
    final launchingId = _tabActions.launchingHarnessTabId;
    if (applyTabs && launchingId != null && !isPendingTabId(launchingId)) {
      TerminalTab? launchingTab;
      for (final tab in state.tabs) {
        if (tab.id == launchingId) {
          launchingTab = tab;
          break;
        }
      }
      if (launchingTab == null ||
          launchingTab.chat ||
          stateActiveTab?.id != launchingId) {
        if (_tabActions.clearLaunchingHarnessTab()) {
          changed = true;
        }
      }
    }
    if (applyTabs && !isActiveTabBlocked) {
      _cancelBlockedReplyPolls();
    }
    _syncPollCadence();
    if (!listEquals(state.harnesses, _harnesses)) {
      _harnesses = state.harnesses;
      changed = true;
    }
    if (state.chatPort != _chatPort) {
      _chatPort = state.chatPort;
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

  Future<bool> selectTab(String id, {bool silentFailure = false}) {
    _cancelBlockedReplyPolls();
    return _tabActions.selectTab(id, silentFailure: silentFailure);
  }

  Future<bool> newTab({
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) {
    _cancelBlockedReplyPolls();
    return _tabActions.newTab(
      cwd: cwd,
      harness: harness,
      prompt: prompt,
      workspace: workspace,
    );
  }

  Future<bool> closeTab(String id) {
    _cancelBlockedReplyPolls();
    return _tabActions.closeTab(id);
  }

  Future<bool> selectAdjacentTab(int offset) {
    _cancelBlockedReplyPolls();
    return _tabActions.selectAdjacentTab(offset);
  }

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
  }
}
