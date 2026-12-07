import 'dart:async';

import 'package:conduit/core/paths/posix_paths.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/remote_git_branch_resolver.dart';
import 'package:flutter/foundation.dart';

/// Owns `tunn.ctrl:0` status polling, node/muxer metadata, snapshot tab
/// fallback, optimistic tab mutations, in-flight mutation reconciliation,
/// blocked-tab hints, and tab-switch overlay state.
class TerminalCtrlCoordinator {
  TerminalCtrlCoordinator({
    required this.statePollInterval,
    required this.cpuWarmupDelay,
    required this.switchRedrawGrace,
    required this.branchResolver,
    required this._isConnected,
    required this._getAux,
    required this._onNotifyStatus,
    required this._onCwdChanged,
    required this._emitEvent,
    this._onTabSwitchReady,
    List<RoomAgent> snapshotAgents = const [],
  }) {
    _snapshotTabs = _snapshotTabsFromAgents(snapshotAgents);
  }

  final Duration statePollInterval;
  final Duration cpuWarmupDelay;
  final Duration switchRedrawGrace;
  final RemoteGitBranchResolver branchResolver;

  final bool Function() _isConnected;
  final SshSessionAux? Function() _getAux;
  final VoidCallback _onNotifyStatus;
  final void Function(String cwd) _onCwdChanged;
  final void Function(String kind, Map<String, Object?> fields) _emitEvent;
  final void Function(String tabId, String reason, int elapsedMs)?
  _onTabSwitchReady;

  String? _cwd;
  String? _cwdPlaceholder;
  final Map<String, String> _tabCwds = {};
  String? _branchResolvedForCwd;
  String? _lastNotifiedCwd;
  String? _preOptimisticCwd;
  String? _preOptimisticCwdPlaceholder;
  bool _hasPreOptimisticCwd = false;
  bool _preserveOptimisticCwdOnEmpty = false;
  String? _preSwitchCwd;
  String? _preSwitchCwdPlaceholder;
  bool _hasPreSwitchCwd = false;
  NodeStats? _nodeStats;
  String _muxer = '';
  // Remembers whether live `tunn.ctrl:0` state reported a multiplexer across
  // disconnect/reconnect cycles (not cleared by `clearStatus()`), so silent
  // reconnect knows whether the remote node will replay muxer scrollback.
  bool? _lastKnownHasMuxer;
  List<TerminalTab> _tabs = const [];
  List<TerminalTab> _snapshotTabs = const [];
  List<TermHarness> _harnesses = const [];
  bool _hasLiveState = false;
  bool _ctrlDegraded = false;
  String? _tabActionFailure;
  List<TerminalTab>? _preOptimisticTabs;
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

  // ── Optimistic tab mutations ──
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
  static const _pendingTabIdPrefix = 'tunn-pending-tab:';

  // Tab id opened from a blocked agent row on the Room screen; holds the
  // blocked keypad immediately while the session connects or switches tabs
  // until a live TermState snapshot confirms that tab's real status.
  String? _expectedBlockedTabId;

  // Target tab id while a switch (from Room/Inbox or the in-terminal tab
  // selector) is in flight or waiting for the new tab's first redraw bytes.
  // Keeps the terminal surface covered until the target tab draws; stale
  // previous-tab cwd/branch are replaced immediately by the target tab's known
  // directory (or cleared when unknown).
  String? _switchingTabId;
  String? _switchingTabTitle;
  String? _switchingPreviewSnippet;
  String? _switchingPreviewTimestamp;
  AgentState? _switchingPreviewAlertState;
  bool _awaitingSwitchRedraw = false;
  bool _initialTabRedraw = false;
  bool _needsReconnectTabSelect = false;
  Stopwatch? _switchStopwatch;
  Timer? _switchRedrawTimer;
  bool _disposed = false;

  /// Whether [id] is the local placeholder of a new tab the node has not
  /// confirmed yet. It has no muxer id, so no tab action can address it.
  static bool isPendingTabId(String id) => id.startsWith(_pendingTabIdPrefix);

  String? get cwd => _cwd;
  String? get cwdPlaceholder => _cwdPlaceholder;
  String? get gitBranch => branchResolver.gitBranch;
  NodeStats? get nodeStats => _nodeStats;
  String get muxer => _muxer;

  bool get isUsingSnapshotTabs =>
      _muxer.isEmpty &&
      _snapshotTabs.isNotEmpty &&
      (_ctrlDegraded || !_hasLiveState);

  bool get ctrlDegraded => _ctrlDegraded;

  bool get isCtrlDegraded =>
      _ctrlDegraded || (_isConnected() && _getAux() == null && muxer.isEmpty);

  /// Whether a degraded control channel should be surfaced as a transient
  /// terminal banner. True only while connected and once this session is
  /// known to have control-channel features (live state, a muxer, or room
  /// snapshot tabs), so plain SSH hosts without `tunn.ctrl:0` stay quiet.
  bool get showCtrlDegradedNotice =>
      _isConnected() &&
      isCtrlDegraded &&
      (_hasLiveState || _snapshotTabs.isNotEmpty || _muxer.isNotEmpty);

  String? get tabActionFailure => _tabActionFailure;

  List<TerminalTab> get tabs => isUsingSnapshotTabs ? _snapshotTabs : _tabs;

  List<TermHarness> get availableHarnesses => _harnesses;

  TerminalTab? get activeTab {
    for (final tab in tabs) {
      if (tab.active) {
        return tab;
      }
    }
    return null;
  }

  bool get hasMuxer => muxer.isNotEmpty || isUsingSnapshotTabs;

  /// Whether this session is known to be backed by a multiplexer, preserved
  /// across disconnect/reconnect cycles. Prefers the latest live [TermState]
  /// when available, falling back to room snapshot agents before any live
  /// state has been observed.
  bool get hadMuxer => _lastKnownHasMuxer ?? _snapshotTabs.isNotEmpty;

  bool get hasTabs => hasMuxer && tabs.isNotEmpty;

  bool get hasBackgroundBlockedTab =>
      hasTabs &&
      tabs.any((tab) => !tab.active && (tab.status?.isBlocked ?? false));

  String? get expectedBlockedTabId => _expectedBlockedTabId;

  bool get isActiveTabBlocked =>
      (activeTab?.status?.isBlocked ?? false) || _expectedBlockedTabId != null;

  String? get effectiveActiveTabId => _expectedBlockedTabId ?? activeTab?.id;

  bool get isSwitchingTab => _switchingTabId != null;

  bool get isAwaitingSwitchRedraw => _awaitingSwitchRedraw;

  String? get switchingTabId => _switchingTabId;

  String? get switchingTabTitle => _switchingTabTitle;

  String? get switchingPreviewSnippet => _switchingPreviewSnippet;

  String? get switchingPreviewTimestamp => _switchingPreviewTimestamp;

  AgentState? get switchingPreviewAlertState => _switchingPreviewAlertState;

  void clearTabActionFailure() {
    if (_tabActionFailure == null) {
      return;
    }
    _tabActionFailure = null;
    _onNotifyStatus();
  }

  /// Updates the room's already-decrypted [RoomNode.agents] snapshot for this
  /// node. Used as a fallback for the `[N]` tab button and tab sheet whenever
  /// `tunn.ctrl:0` has not provided live muxer state.
  void updateSnapshotAgents(List<RoomAgent> agents) {
    final next = _snapshotTabsFromAgents(agents);
    if (listEquals(next, _snapshotTabs)) {
      return;
    }
    final wasUsing = isUsingSnapshotTabs;
    final wasShowingNotice = showCtrlDegradedNotice;
    _snapshotTabs = next;
    if (isUsingSnapshotTabs) {
      _emitStateApplied();
    }
    if (wasUsing ||
        isUsingSnapshotTabs ||
        wasShowingNotice != showCtrlDegradedNotice) {
      _onNotifyStatus();
    }
  }

  static List<TerminalTab> _snapshotTabsFromAgents(List<RoomAgent> agents) {
    if (agents.isEmpty) {
      return const [];
    }
    final seen = <String>{};
    final result = <TerminalTab>[];
    for (final agent in agents) {
      if (agent.tab.isEmpty || !seen.add(agent.tab)) {
        continue;
      }
      final status = agent.status.since.isEmpty && agent.since.isNotEmpty
          ? AgentStatus(
              state: agent.status.state,
              kind: agent.status.kind,
              msg: agent.status.msg,
              prevMsg: agent.status.prevMsg,
              progress: agent.status.progress,
              since: agent.since,
            )
          : agent.status;
      result.add(
        TerminalTab(
          id: agent.tab,
          title: agent.title,
          app: agent.app,
          workspace: agent.workspace,
          workspaceLabel: agent.workspaceLabel,
          cwd: agent.cwd,
          cwdLabel: agent.cwdLabel,
          status: status,
        ),
      );
    }
    return List<TerminalTab>.unmodifiable(result);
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

  static String? _normalizeAbsolutePath(String? raw) {
    if (raw == null) {
      return null;
    }
    final normalized = normalizeFolderPath(raw);
    return normalized.isEmpty ? null : normalized;
  }

  static TerminalTab? _activeTabIn(List<TerminalTab> tabList) {
    for (final tab in tabList) {
      if (tab.active) {
        return tab;
      }
    }
    return null;
  }

  TerminalTab? _findTab(String id) {
    for (final tab in tabs) {
      if (tab.id == id) {
        return tab;
      }
    }
    if (!isUsingSnapshotTabs) {
      for (final tab in _snapshotTabs) {
        if (tab.id == id) {
          return tab;
        }
      }
    }
    return null;
  }

  void _resetBranch() {
    _branchResolvedForCwd = null;
    branchResolver.reset();
  }

  void _capturePreOptimisticCwd() {
    if (_hasPreOptimisticCwd) {
      return;
    }
    if (_hasPreSwitchCwd) {
      _preOptimisticCwd = _preSwitchCwd;
      _preOptimisticCwdPlaceholder = _preSwitchCwdPlaceholder;
    } else {
      _preOptimisticCwd = _cwd;
      _preOptimisticCwdPlaceholder = _cwdPlaceholder;
    }
    _hasPreOptimisticCwd = true;
  }

  void _clearPreOptimisticCwd() {
    _hasPreOptimisticCwd = false;
    _preOptimisticCwd = null;
    _preOptimisticCwdPlaceholder = null;
  }

  void _clearPreSwitchCwd() {
    _hasPreSwitchCwd = false;
    _preSwitchCwd = null;
    _preSwitchCwdPlaceholder = null;
  }

  bool _setOptimisticFullCwd(String fullPath) {
    var changed = false;
    if (_cwdPlaceholder != null) {
      _cwdPlaceholder = null;
      changed = true;
    }
    if (fullPath != _cwd) {
      _cwd = fullPath;
      _resetBranch();
      changed = true;
    }
    if (_isConnected() &&
        _getAux() != null &&
        _branchResolvedForCwd != fullPath) {
      _resolveBranchFor(fullPath);
    }
    return changed;
  }

  bool _setOptimisticPlaceholder(String placeholder) {
    final hadBranch = branchResolver.gitBranch != null;
    final changed =
        _cwd != null || _cwdPlaceholder != placeholder || hadBranch;
    _cwd = null;
    _cwdPlaceholder = placeholder;
    _resetBranch();
    return changed;
  }

  bool _clearOptimisticDirectory() {
    final hadBranch = branchResolver.gitBranch != null;
    final changed = _cwd != null || _cwdPlaceholder != null || hadBranch;
    _cwd = null;
    _cwdPlaceholder = null;
    _resetBranch();
    return changed;
  }

  bool _applyOptimisticDirectoryForTab(String tabId) {
    final tab = _findTab(tabId);
    final fullPath =
        _normalizeAbsolutePath(_tabCwds[tabId]) ??
        _normalizeAbsolutePath(tab?.cwd) ??
        _normalizeAbsolutePath(tab?.workspace);
    if (fullPath != null) {
      return _setOptimisticFullCwd(fullPath);
    }
    final label = tab?.cwdLabel.trim() ?? '';
    if (label.isNotEmpty) {
      return _setOptimisticPlaceholder(label);
    }
    final rawCwd = tab?.cwd.trim() ?? '';
    if (rawCwd.isNotEmpty) {
      final base = baseName(rawCwd);
      if (base.isNotEmpty) {
        return _setOptimisticPlaceholder(base);
      }
    }
    return _clearOptimisticDirectory();
  }

  String? _tabTitleFor(String id) {
    for (final tab in tabs) {
      if (tab.id == id && tab.title.isNotEmpty) {
        return tab.title;
      }
    }
    return null;
  }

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
        _switchingTabId == null &&
        _inFlightTabActions == 0) {
      return;
    }
    if (!_hasPreSwitchCwd) {
      _preSwitchCwd = _cwd;
      _preSwitchCwdPlaceholder = _cwdPlaceholder;
      _hasPreSwitchCwd = true;
    }
    _preserveOptimisticCwdOnEmpty = false;
    final resolvedTitle = (title != null && title.isNotEmpty)
        ? title
        : _tabTitleFor(tabId);
    final trimmedPreview = previewSnippet?.trim() ?? '';
    final resolvedSnippet = trimmedPreview.isEmpty ? null : trimmedPreview;
    final resolvedTimestamp = resolvedSnippet == null ? null : previewTimestamp;
    final resolvedAlertState = resolvedSnippet == null
        ? null
        : previewAlertState;
    final switchChanged =
        _switchingTabId != tabId ||
        _switchingTabTitle != resolvedTitle ||
        _switchingPreviewSnippet != resolvedSnippet ||
        _switchingPreviewTimestamp != resolvedTimestamp ||
        _switchingPreviewAlertState != resolvedAlertState ||
        _awaitingSwitchRedraw;
    if (_switchingTabId != tabId || _switchStopwatch == null) {
      _switchStopwatch = Stopwatch()..start();
    }
    _switchingTabId = tabId;
    _switchingTabTitle = resolvedTitle;
    _switchingPreviewSnippet = resolvedSnippet;
    _switchingPreviewTimestamp = resolvedTimestamp;
    _switchingPreviewAlertState = resolvedAlertState;
    _awaitingSwitchRedraw = false;
    _initialTabRedraw = false;
    _needsReconnectTabSelect = false;
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = null;
    final dirChanged = _applyOptimisticDirectoryForTab(tabId);
    if (switchChanged || dirChanged) {
      _onNotifyStatus();
    }
  }

  /// Arms the redraw wait immediately after connect when the remote server
  /// accepted `TUNN_INITIAL_TAB`, so the first stdout bytes from the target tab
  /// dismiss the switching scrim without waiting for a `selectTab` round-trip.
  void armInitialTabRedraw(String tabId) {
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
      () => _clearTabSwitch(notify: true, readyReason: 'grace_timeout'),
    );
  }

  /// Handles a silent reconnect that preserved a pending tab switch when the
  /// server did not accept `TUNN_INITIAL_TAB`. Without a control channel,
  /// clears the preserved navigation immediately so the scrim and blocked
  /// keypad hint cannot stay stranded; otherwise leaves live-state polling to
  /// finish or clear the switch in [_applyState].
  void onReconnectWithoutInitialTab(String tabId) {
    if (_disposed || !_needsReconnectTabSelect || _switchingTabId != tabId) {
      return;
    }
    if (_getAux() == null) {
      _needsReconnectTabSelect = false;
      _clearTabSwitch(notify: false);
      if (_expectedBlockedTabId == tabId) {
        _expectedBlockedTabId = null;
      }
    }
  }

  void cancelTabSwitch() {
    final switchingId = _switchingTabId;
    final shouldRollback =
        switchingId != null &&
        activeTab?.id != switchingId &&
        _inFlightTabActions == 0;
    var dirChanged = false;
    if (shouldRollback) {
      _preserveOptimisticCwdOnEmpty = false;
      if (_hasPreSwitchCwd) {
        final previousCwd = _cwd;
        final previousPlaceholder = _cwdPlaceholder;
        _cwd = _preSwitchCwd;
        _cwdPlaceholder = _preSwitchCwdPlaceholder;
        if (_cwd != previousCwd || _cwdPlaceholder != previousPlaceholder) {
          dirChanged = true;
        }
        if (_cwd != previousCwd) {
          if (branchResolver.gitBranch != null) {
            dirChanged = true;
          }
          _resetBranch();
          if (_cwd != null && _cwd!.isNotEmpty) {
            _resolveBranchFor(_cwd!);
          }
        } else if (_cwd != null &&
            _cwd!.isNotEmpty &&
            _branchResolvedForCwd != _cwd) {
          _resolveBranchFor(_cwd!);
        }
      }
    }
    final hadSwitch = _clearTabSwitch(notify: false);
    if (hadSwitch || dirChanged) {
      _onNotifyStatus();
    }
    if (shouldRollback && _isConnected() && _getAux() != null) {
      _reconcileTabs();
    }
  }

  bool _clearTabSwitch({required bool notify, String? readyReason}) {
    final completedTabId = _switchingTabId;
    final elapsedMs = _switchStopwatch?.elapsedMilliseconds ?? 0;
    final hadSwitch =
        _switchingTabId != null ||
        _switchingTabTitle != null ||
        _switchingPreviewSnippet != null ||
        _switchingPreviewTimestamp != null ||
        _switchingPreviewAlertState != null ||
        _awaitingSwitchRedraw ||
        _switchRedrawTimer != null;
    _switchingTabId = null;
    _switchingTabTitle = null;
    _switchingPreviewSnippet = null;
    _switchingPreviewTimestamp = null;
    _switchingPreviewAlertState = null;
    _awaitingSwitchRedraw = false;
    _initialTabRedraw = false;
    _needsReconnectTabSelect = false;
    _switchStopwatch = null;
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = null;
    _clearPreSwitchCwd();
    if (readyReason != null && completedTabId != null) {
      _onTabSwitchReady?.call(completedTabId, readyReason, elapsedMs);
    }
    if (notify && hadSwitch) {
      _onNotifyStatus();
    }
    return hadSwitch;
  }

  /// Prepares control-channel state for a newly established connection.
  void prepareForConnected() {
    _hasLiveState = false;
    _ctrlDegraded = _getAux() == null;
    _tabActionFailure = null;
    if (_ctrlDegraded && _snapshotTabs.isNotEmpty && isUsingSnapshotTabs) {
      _emitStateApplied();
    }
  }

  /// Clears any pending tab-switch scrim when a connection attempt fails.
  void onConnectionFailed() {
    _clearTabSwitch(notify: false);
    if (!_isConnected()) {
      _preserveOptimisticCwdOnEmpty = false;
      _cwd = null;
      _cwdPlaceholder = null;
      _resetBranch();
    }
  }

  /// Clears the tab-switch scrim once the target tab's redraw bytes arrive.
  void onTerminalOutput(String data) {
    if (_awaitingSwitchRedraw && data.isNotEmpty) {
      _clearTabSwitch(
        notify: true,
        readyReason: _initialTabRedraw ? 'initial_tab_redraw' : 'redraw',
      );
    }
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
    _resetTabMutations();
    _repollQueued = false;
    _resetBackoffOnRepoll = false;
    _stateTimer?.cancel();
    _cpuWarmupTimer?.cancel();
    _stateTimer = null;
    _cpuWarmupTimer = null;
    _pollingState = false;
    _statePollCount = 0;
  }

  void _resetTabMutations() {
    _tabMutationEpoch += 1;
    _inFlightTabActions = 0;
    _preOptimisticTabs = null;
    _clearPreOptimisticCwd();
  }

  void clearStatus({bool preservePendingNavigation = false}) {
    _resetTabMutations();
    if (preservePendingNavigation) {
      _awaitingSwitchRedraw = false;
      _initialTabRedraw = false;
      _needsReconnectTabSelect = _switchingTabId != null;
      _switchRedrawTimer?.cancel();
      _switchRedrawTimer = null;
      _clearPreSwitchCwd();
    } else {
      _clearTabSwitch(notify: false);
      _expectedBlockedTabId = null;
    }
    _cwd = null;
    _cwdPlaceholder = null;
    _tabCwds.clear();
    _lastNotifiedCwd = null;
    _preserveOptimisticCwdOnEmpty = false;
    _resetBranch();
    _nodeStats = null;
    _muxer = '';
    // Intentionally preserve `_lastKnownHasMuxer` across disconnects so a
    // subsequent silent reconnect still knows whether the session is
    // muxer-backed before the first live `TermState` poll lands.
    _tabs = const [];
    _harnesses = const [];
    _hasLiveState = false;
    _ctrlDegraded = false;
    _tabActionFailure = null;
  }

  void _markCtrlDegraded() {
    final wasDegraded = _ctrlDegraded;
    final wasUsingSnapshot = isUsingSnapshotTabs;
    final wasShowingNotice = showCtrlDegradedNotice;
    var clearedPending = false;
    if (_needsReconnectTabSelect && _switchingTabId != null) {
      final pendingId = _switchingTabId;
      _needsReconnectTabSelect = false;
      _clearTabSwitch(notify: false);
      if (_expectedBlockedTabId == pendingId) {
        _expectedBlockedTabId = null;
      }
      clearedPending = true;
    }
    _ctrlDegraded = true;
    if (!wasUsingSnapshot && isUsingSnapshotTabs) {
      _emitStateApplied();
    }
    if (!wasDegraded ||
        wasShowingNotice != showCtrlDegradedNotice ||
        clearedPending) {
      _onNotifyStatus();
    }
  }

  void _reportTabActionFailure(
    TerminalTabAction action, {
    required bool ctrlUnavailable,
  }) {
    if (_disposed) {
      return;
    }
    final phrase = switch (action) {
      TerminalTabAction.select => 'Could not switch tab',
      TerminalTabAction.newTab => 'Could not create tab',
      TerminalTabAction.close => 'Could not close tab',
    };
    _tabActionFailure = ctrlUnavailable
        ? '$phrase: control channel unavailable'
        : '$phrase.';
    _onNotifyStatus();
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
    final tabEpoch = _tabMutationEpoch;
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
          _inFlightTabActions == 0 && tabEpoch == _tabMutationEpoch;
      _applyState(state, applyTabs: applyTabs);
      _statePollCount += 1;
      // `git checkout` does not move the folder, so refresh the branch every
      // few polls as well as on a folder change.
      final current = _cwd;
      if (applyTabs && current != null && _statePollCount % 3 == 0) {
        _resolveBranchFor(current);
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

  void _resolveBranchFor(String cwd) {
    final aux = _getAux();
    if (aux == null || !_isConnected()) {
      return;
    }
    _branchResolvedForCwd = cwd;
    final epoch = _statusEpoch;
    unawaited(
      branchResolver.resolve(
        aux,
        cwd,
        isCurrent: () =>
            !_disposed &&
            _isConnected() &&
            epoch == _statusEpoch &&
            cwd == _cwd,
      ),
    );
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
    if (!_hasLiveState) {
      _hasLiveState = true;
    }
    if (_ctrlDegraded) {
      _ctrlDegraded = false;
      changed = true;
    }
    if (_tabActionFailure != null) {
      _tabActionFailure = null;
      changed = true;
    }
    final stateActiveTab = _activeTabIn(state.tabs);
    if (applyTabs) {
      final liveIds = {for (final tab in state.tabs) tab.id};
      _tabCwds.removeWhere((id, _) => !liveIds.contains(id));
    }
    if (state.cwd.isNotEmpty && stateActiveTab != null) {
      if (applyTabs || _tabs.any((tab) => tab.id == stateActiveTab.id)) {
        _tabCwds[stateActiveTab.id] = state.cwd;
      }
    }
    String? reconnectSelectTabId;
    if (applyTabs && _needsReconnectTabSelect && _switchingTabId != null) {
      final pendingId = _switchingTabId!;
      _needsReconnectTabSelect = false;
      final hasPending = state.tabs.any((tab) => tab.id == pendingId);
      final isPendingActive = stateActiveTab?.id == pendingId;
      if (!hasPending || isPendingActive) {
        _clearTabSwitch(
          notify: false,
          readyReason: isPendingActive ? 'already_active' : null,
        );
        changed = true;
      } else {
        reconnectSelectTabId = pendingId;
      }
    }
    final switchingToDifferentTab =
        _switchingTabId != null &&
        state.tabs.isNotEmpty &&
        stateActiveTab?.id != _switchingTabId;
    if (applyTabs && !switchingToDifferentTab) {
      final cwd = state.cwd;
      if (cwd.isNotEmpty) {
        _preserveOptimisticCwdOnEmpty = false;
        if (_cwdPlaceholder != null) {
          _cwdPlaceholder = null;
          changed = true;
        }
        if (cwd != _cwd) {
          _cwd = cwd;
          _resetBranch();
          changed = true;
        }
        if (_branchResolvedForCwd != cwd) {
          _resolveBranchFor(cwd);
        }
        if (_lastNotifiedCwd != cwd) {
          _lastNotifiedCwd = cwd;
          _onCwdChanged(cwd);
        }
      } else if (!_preserveOptimisticCwdOnEmpty) {
        if (_cwd != null ||
            _cwdPlaceholder != null ||
            branchResolver.gitBranch != null) {
          _cwd = null;
          _cwdPlaceholder = null;
          _resetBranch();
          changed = true;
        }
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
    if (state.muxer != _muxer) {
      _muxer = state.muxer;
      changed = true;
    }
    if (applyTabs && !listEquals(state.tabs, _tabs)) {
      _tabs = state.tabs;
      changed = true;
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
    _emitStateApplied();
    if (changed) {
      _onNotifyStatus();
    }
    if (reconnectSelectTabId != null &&
        !_disposed &&
        _isConnected() &&
        _inFlightTabActions == 0 &&
        _switchingTabId == reconnectSelectTabId) {
      unawaited(selectTab(reconnectSelectTabId, silentFailure: true));
    }
  }

  void _setOptimisticTabs(List<TerminalTab> tabs) {
    if (_inFlightTabActions == 0) {
      _preOptimisticTabs = _tabs;
    }
    _tabMutationEpoch += 1;
    _tabs = List.unmodifiable(tabs);
    _onNotifyStatus();
  }

  Future<bool> selectTab(String id, {bool silentFailure = false}) async {
    if (!_isConnected() || isPendingTabId(id)) {
      if (_switchingTabId == id) {
        cancelTabSwitch();
      }
      _emitTabAction(TerminalTabAction.select, id: id, ok: false);
      return false;
    }
    if (_getAux() == null) {
      if (_switchingTabId == id) {
        cancelTabSwitch();
      }
      if (!silentFailure) {
        _reportTabActionFailure(TerminalTabAction.select, ctrlUnavailable: true);
      }
      _emitTabAction(TerminalTabAction.select, id: id, ok: false);
      return false;
    }
    if (_expectedBlockedTabId != null && _expectedBlockedTabId != id) {
      _expectedBlockedTabId = null;
    }
    final alreadyActive =
        activeTab?.id == id &&
        _switchingTabId == null &&
        _inFlightTabActions == 0;
    if (!alreadyActive) {
      _capturePreOptimisticCwd();
      _preserveOptimisticCwdOnEmpty = false;
      final sameTarget = _switchingTabId == id;
      final preservedTitle = sameTarget ? _switchingTabTitle : null;
      final preservedSnippet = sameTarget ? _switchingPreviewSnippet : null;
      final preservedTimestamp = sameTarget ? _switchingPreviewTimestamp : null;
      final preservedAlertState = sameTarget
          ? _switchingPreviewAlertState
          : null;
      if (!sameTarget || _switchStopwatch == null) {
        _switchStopwatch = Stopwatch()..start();
      }
      _switchingTabId = id;
      _switchingTabTitle = _tabTitleFor(id) ?? preservedTitle;
      _switchingPreviewSnippet = preservedSnippet;
      _switchingPreviewTimestamp = preservedTimestamp;
      _switchingPreviewAlertState = preservedAlertState;
      _awaitingSwitchRedraw = false;
      _initialTabRedraw = false;
      _needsReconnectTabSelect = false;
      _switchRedrawTimer?.cancel();
      _switchRedrawTimer = null;
      _applyOptimisticDirectoryForTab(id);
    }
    // Optimistically move the highlight so a swipe or tap feels instant; the
    // node's reply (or the next poll) is the source of truth.
    if (_tabs.any((tab) => tab.id == id)) {
      _setOptimisticTabs([
        for (final tab in _tabs) tab.copyWith(active: tab.id == id),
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
      _reportTabActionFailure(TerminalTabAction.newTab, ctrlUnavailable: true);
      _emitTabAction(TerminalTabAction.newTab, ok: false);
      return false;
    }
    _expectedBlockedTabId = null;
    _capturePreOptimisticCwd();
    final hadSwitch = _clearTabSwitch(notify: false);
    final normalizedCwd = _normalizeAbsolutePath(cwd);
    _preserveOptimisticCwdOnEmpty = true;
    final dirChanged = normalizedCwd != null
        ? _setOptimisticFullCwd(normalizedCwd)
        : _setOptimisticPlaceholder('~');
    if (_muxer.isNotEmpty) {
      final space = cwd ?? '';
      final agent = harness ?? '';
      var label = '';
      var insertAt = _tabs.length;
      if (space.isNotEmpty) {
        final last = _tabs.lastIndexWhere((tab) => tab.workspace == space);
        if (last >= 0) {
          insertAt = last + 1;
          label = _tabs[last].workspaceLabel;
        }
      }
      _pendingTabSeq += 1;
      final placeholder = TerminalTab(
        id: '$_pendingTabIdPrefix$_pendingTabSeq',
        title: agent.isEmpty ? 'New tab' : agent,
        app: agent,
        workspace: space,
        workspaceLabel: label,
        active: true,
      );
      final tabs = [for (final tab in _tabs) tab.copyWith(active: false)]
        ..insert(insertAt, placeholder);
      _setOptimisticTabs(tabs);
    } else {
      _tabMutationEpoch += 1;
      if (dirChanged || hadSwitch) {
        _onNotifyStatus();
      }
    }
    return _runTabAction(
      TerminalTabAction.newTab,
      cwd: cwd,
      harness: harness,
      prompt: prompt,
    );
  }

  Future<bool> closeTab(String id) async {
    if (!_isConnected() || isPendingTabId(id)) {
      _emitTabAction(TerminalTabAction.close, id: id, ok: false);
      return false;
    }
    if (_getAux() == null) {
      _reportTabActionFailure(TerminalTabAction.close, ctrlUnavailable: true);
      _emitTabAction(TerminalTabAction.close, id: id, ok: false);
      return false;
    }
    if (_expectedBlockedTabId == id) {
      _expectedBlockedTabId = null;
    }
    final index = _tabs.indexWhere((tab) => tab.id == id);
    if (index >= 0 && _tabs[index].active) {
      _capturePreOptimisticCwd();
    }
    final hadSwitch = _clearTabSwitch(notify: false);
    if (index >= 0) {
      final closed = _tabs[index];
      final remaining = [
        for (final tab in _tabs)
          if (tab.id != id) tab,
      ];
      if (closed.active) {
        _preserveOptimisticCwdOnEmpty = false;
        if (remaining.isNotEmpty) {
          final next = index < remaining.length ? index : remaining.length - 1;
          remaining[next] = remaining[next].copyWith(active: true);
          _applyOptimisticDirectoryForTab(remaining[next].id);
        } else {
          _clearOptimisticDirectory();
        }
      }
      _setOptimisticTabs(remaining);
    } else if (hadSwitch) {
      _onNotifyStatus();
    }
    return _runTabAction(TerminalTabAction.close, id: id);
  }

  Future<bool> selectAdjacentTab(int offset) async {
    final currentTabs = tabs;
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
    final aux = _getAux();
    if (aux == null || !_isConnected()) {
      _emitTabAction(action, id: id, ok: false);
      return false;
    }
    if (_ctrlDegraded || isUsingSnapshotTabs) {
      // Explicit user action: bypass backoff and attempt control-channel
      // recovery immediately.
      aux.resetCtrlBackoff();
    }
    final epoch = _statusEpoch;
    _inFlightTabActions += 1;
    TermState? state;
    var threw = false;
    try {
      state = await aux.tabAction(
        action,
        id: id,
        cwd: cwd,
        harness: harness,
        prompt: prompt,
      );
    } catch (_) {
      state = null;
      threw = true;
    }
    if (_disposed || !_isConnected() || epoch != _statusEpoch) {
      _emitTabAction(action, id: id, ok: false);
      return false;
    }
    _inFlightTabActions -= 1;
    // With more tab actions still unanswered, this reply predates their
    // optimistic mutations: its tab list would flicker them back, so only the
    // last reply to land carries the tabs.
    final last = _inFlightTabActions == 0;
    if (state == null) {
      if (last) {
        if (action == TerminalTabAction.select && _switchingTabId == id) {
          _clearTabSwitch(notify: false);
        }
        if (action == TerminalTabAction.select && _expectedBlockedTabId == id) {
          _expectedBlockedTabId = null;
        }
        final rollback = _preOptimisticTabs;
        _preOptimisticTabs = null;
        if (rollback != null) {
          _tabs = rollback;
        }
        if (_hasPreOptimisticCwd) {
          final previousCwd = _cwd;
          _cwd = _preOptimisticCwd;
          _cwdPlaceholder = _preOptimisticCwdPlaceholder;
          _clearPreOptimisticCwd();
          _preserveOptimisticCwdOnEmpty = false;
          if (_cwd != previousCwd) {
            _resetBranch();
            if (_cwd != null && _cwd!.isNotEmpty) {
              _resolveBranchFor(_cwd!);
            }
          } else if (_cwd != null &&
              _cwd!.isNotEmpty &&
              _branchResolvedForCwd != _cwd) {
            _resolveBranchFor(_cwd!);
          }
        }
        _clearPreSwitchCwd();
        if (!silentFailure) {
          _reportTabActionFailure(
            action,
            ctrlUnavailable: _ctrlDegraded || isUsingSnapshotTabs || threw,
          );
        } else {
          _onNotifyStatus();
        }
        _reconcileTabs();
      }
      _emitTabAction(action, id: id, ok: false);
      return false;
    }
    if (last) {
      _preOptimisticTabs = null;
      _clearPreOptimisticCwd();
      _clearPreSwitchCwd();
    }
    _applyState(state, applyTabs: last);
    if (last && action == TerminalTabAction.select && _switchingTabId == id) {
      // The node accepted the switch and queued the muxer retarget; hold the
      // scrim until the target tab's redraw bytes land on stdout (or the short
      // grace timer expires for quiet/already-drawn tabs).
      _awaitingSwitchRedraw = true;
      _initialTabRedraw = false;
      _switchRedrawTimer?.cancel();
      _switchRedrawTimer = Timer(
        switchRedrawGrace,
        () => _clearTabSwitch(notify: true, readyReason: 'grace_timeout'),
      );
    }
    _emitTabAction(action, id: id, ok: true);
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
      'active_after': activeTab?.id,
      'count_after': tabs.length,
    });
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
    branchResolver.dispose();
  }
}
