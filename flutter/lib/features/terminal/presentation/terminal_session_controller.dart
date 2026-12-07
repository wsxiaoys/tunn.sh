import 'dart:async';
import 'dart:convert';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/domain/room_target.dart';
import 'package:conduit/core/ssh/tunn_dial.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/network_connectivity.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/resume_latency_tracker.dart';
import 'package:conduit/features/terminal/domain/roaming_terminal_session.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/domain/terminal_event.dart';
import 'package:conduit/features/terminal/domain/terminal_string_sequence_filter.dart';
import 'package:conduit/features/terminal/presentation/remote_git_branch_resolver.dart';
import 'package:conduit/features/terminal/presentation/terminal_ctrl_coordinator.dart';
import 'package:conduit/features/terminal/presentation/terminal_files_cache.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_reconnect_coordinator.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/foundation.dart';

enum TerminalConnectionStatus {
  idle,
  connecting,
  connected,
  disconnected,
  failed,
}

class TerminalSessionController extends ChangeNotifier {
  TerminalSessionController({
    required this.host,
    required this.repository,
    this.connectivity,
    this.statePollInterval = const Duration(seconds: 3),
    this.cpuWarmupDelay = const Duration(milliseconds: 1200),
    this.prefetchDebounce = const Duration(milliseconds: 1200),
    this.reconnectInitialDelay = const Duration(seconds: 1),
    this.reconnectMaxDelay = const Duration(seconds: 15),
    this.maxAutoReconnectAttempts = 6,
    this.switchRedrawGrace = const Duration(milliseconds: 400),
    this.linkReconnectNoticeDelay = const Duration(milliseconds: 1500),
    TerminalEnterSequence enterSequence = TerminalEnterSequence.cr,
    List<RoomAgent> snapshotAgents = const [],
    this.eventSink,
    this.latencyTracker,
  }) : keyboard = TerminalKeyboardController(defaultInputHandler),
       terminal = Terminal(maxLines: 10000) {
    _enterSequence = enterSequence;
    _branchResolver = RemoteGitBranchResolver(onBranchChanged: _notifyStatus);
    _ctrl = TerminalCtrlCoordinator(
      statePollInterval: statePollInterval,
      cpuWarmupDelay: cpuWarmupDelay,
      switchRedrawGrace: switchRedrawGrace,
      branchResolver: _branchResolver,
      isConnected: () => isConnected,
      getAux: () => _aux,
      onNotifyStatus: _notifyStatus,
      onCwdChanged: _schedulePrefetch,
      emitEvent: _emit,
      onTabSwitchReady: _handleTabSwitchReady,
      snapshotAgents: snapshotAgents,
    );
    _reconnect = TerminalReconnectCoordinator(
      connectivity: connectivity,
      initialDelay: reconnectInitialDelay,
      maxDelay: reconnectMaxDelay,
      maxAttempts: maxAutoReconnectAttempts,
      getStatus: () => _status,
      isSessionAlive: () => _session?.isAlive ?? false,
      closeSessionForReconnect: _closeSessionForReconnect,
      markReconnectDisconnected: _markReconnectDisconnected,
      connect: connect,
      writeTerminal: terminal.write,
      onNotifyListeners: _notifyStatus,
      onRehome: _rehome,
      onAppPaused: notifyBlur,
      onResumeAliveSession: _resumeAliveSession,
      onPrepareResumeReconnect: () => _focused = true,
    );
    _configureTerminal();
  }

  final RoomTarget host;
  final SshTerminalRepository repository;
  final NetworkConnectivity? connectivity;
  final TerminalEventSink? eventSink;
  final ResumeLatencyTracker? latencyTracker;

  /// How often the terminal's state (cwd, node stats, muxer tabs) is refreshed
  /// over `tunn.ctrl:0` while connected — one request carries all three.
  final Duration statePollInterval;

  /// A second state read this long after connect, because Linux `/proc/stat`
  /// needs two samples to compute a CPU percentage.
  final Duration cpuWarmupDelay;

  /// How long a new folder must hold still before its files are prefetched,
  /// matching the web client's 1200 ms warm timer (`Terminal.tsx`).
  final Duration prefetchDebounce;

  /// Initial backoff before silently reconnecting after an unexpected drop.
  final Duration reconnectInitialDelay;

  /// Upper bound for exponential backoff between automatic reconnect attempts.
  final Duration reconnectMaxDelay;

  /// Maximum consecutive automatic reconnect attempts after an unexpected drop.
  final int maxAutoReconnectAttempts;

  /// Maximum time to hold the tab-switch scrim after a `selectTab` reply lands
  /// while waiting for the target tab's redraw bytes on stdout.
  final Duration switchRedrawGrace;

  /// Grace period before surfacing [linkReconnecting] (and the non-destructive
  /// `TerminalReconnectingNotice`) after the resume link drops, so sub-second
  /// foreground wake or roam reattaches stay visually seamless.
  final Duration linkReconnectNoticeDelay;

  /// The session's files cache and prefetch coordinator. Created on first use
  /// so it can bind the (overridable) [openSftp] and [exec] of this instance.
  late final TerminalFilesCache filesCache = TerminalFilesCache(
    openSftp: openSftp,
    exec: exec,
    nodePlatform: host.platform,
  );

  final TerminalKeyboardController keyboard;
  final Terminal terminal;
  final _outputFilter = TerminalStringSequenceFilter();
  final _attachPreambleDetector = _AttachResetPreambleDetector();
  final Stopwatch _inputClock = Stopwatch()..start();

  late final RemoteGitBranchResolver _branchResolver;
  late final TerminalCtrlCoordinator _ctrl;
  late final TerminalReconnectCoordinator _reconnect;

  TerminalConnectionStatus _status = TerminalConnectionStatus.idle;
  SshTerminalSession? _session;
  ValueListenable<TunnelRoute?>? _tunnelRouteListenable;
  TunnelRoute? _tunnelRoute;
  bool _linkReconnectNoticeVisible = false;
  Timer? _linkReconnectTimer;
  StreamSubscription<String>? _stdoutSubscription;
  StreamSubscription<String>? _stderrSubscription;
  StreamSubscription<void>? _doneSubscription;
  int _pixelWidth = 0;
  int _pixelHeight = 0;
  Timer? _resizeTimer;
  Timer? _prefetchTimer;
  int _pendingColumns = 0;
  int _pendingRows = 0;
  bool _disconnecting = false;
  bool _disposed = false;
  // Latches the one-shot "input had nowhere to go" notice, so a keystroke
  // typed with no live session is reported once instead of spamming the buffer.
  bool _warnedNoLiveSession = false;
  TerminalEnterSequence _enterSequence = TerminalEnterSequence.cr;
  int _connectionGeneration = 0;
  int? _lastIosEnterOutputMs;
  bool _focused = false;
  bool _focusSentForConnection = false;
  bool _pendingSilentReconnectReset = false;
  bool _resetOnFirstStdout = false;
  bool _wrotePreambleChunk = false;
  bool _firstStdoutRecordedForConnection = false;
  Stopwatch? _sinceConnectedStopwatch;
  int _snapToBottomRevision = 0;

  static const _iosDuplicateEnterWindow = Duration(milliseconds: 80);

  TerminalConnectionStatus get status => _status;
  String get title => host.name;

  /// The live tunnel route for the active session, when the embedded dial
  /// bridge reports one; null for ordinary transports and until the first
  /// winner. It updates in place on a background path upgrade.
  TunnelRoute? get tunnelRoute => _tunnelRoute;
  bool get isConnected => _status == TerminalConnectionStatus.connected;

  /// Whether the underlying SSH transport/shell is still open and usable.
  bool get isSessionAlive => _session?.isAlive ?? false;

  /// Whether the active connection exposes `tunn.ctrl:0` auxiliary controls.
  bool get hasCtrl => _aux != null;

  /// Whether the embedded dial bridge reports the resume link detached and
  /// redialing while the session itself is still up. The SSH socket over the
  /// loopback bridge never errors on a transport drop — the resume engine holds
  /// the session, buffers the app's bytes and replays them on reattach — so
  /// this is a "reconnecting" state, not a disconnect: the shell is intact and
  /// only the engine can recover it. The UI shows a non-destructive notice and
  /// must not tear the session down.
  bool get linkReconnecting =>
      _status == TerminalConnectionStatus.connected &&
      _linkReconnectNoticeVisible;

  /// Whether an automatic or foreground-resume reconnect is in flight or
  /// pending. The disconnect overlay uses it to decide between "Reconnecting…"
  /// and offering a manual Retry (once automatic reconnect has given up).
  bool get isReconnecting => _reconnect.isReconnecting;

  TerminalEnterSequence get enterSequence => _enterSequence;

  /// The active shell's working directory, or null when the node does not
  /// report one (an older node, or no interactive shell).
  String? get cwd => _ctrl.cwd;

  /// A non-path directory label shown in the header while [cwd] is not yet
  /// known (for example `'~'` for a newly created tab without an explicit
  /// absolute folder, or a target tab's `cwdLabel` during a switch).
  String? get cwdPlaceholder => _ctrl.cwdPlaceholder;

  /// The git branch at [cwd], or null outside a repository / without git.
  String? get gitBranch => _ctrl.gitBranch;

  /// The node's latest cpu/mem/disk sample, or null when unavailable.
  NodeStats? get nodeStats => _ctrl.nodeStats;

  /// The multiplexer the active shell is attached to (`herdr`, `zellij`), or
  /// empty for a plain shell / an unreachable node.
  String get muxer => _ctrl.muxer;

  /// Whether the controller is currently exposing fallback tabs derived from
  /// the room's already-decrypted [RoomNode.agents] snapshot because live
  /// `tunn.ctrl:0` has not reported a multiplexer.
  bool get isUsingSnapshotTabs => _ctrl.isUsingSnapshotTabs;

  /// Whether the `tunn.ctrl:0` control channel is currently degraded or
  /// unavailable on the active connection.
  bool get isCtrlDegraded =>
      _ctrl.ctrlDegraded || (isConnected && _aux == null && muxer.isEmpty);

  /// Whether a degraded control channel should be surfaced as a transient
  /// non-destructive banner over the terminal.
  bool get showCtrlDegradedNotice => _ctrl.showCtrlDegradedNotice;

  /// The latest user-facing tab action failure message, or null when the last
  /// tab action succeeded (or was cleared).
  String? get tabActionFailure => _ctrl.tabActionFailure;

  /// Clears [tabActionFailure] (for example when opening a fresh tab selector
  /// sheet).
  void clearTabActionFailure() => _ctrl.clearTabActionFailure();

  /// The tabs of the attached muxer session, in the muxer's order; falls back
  /// to deduplicated [RoomNode.agents] entries when `tunn.ctrl:0` is
  /// unavailable/degraded. Empty for a plain shell.
  List<TerminalTab> get tabs => _ctrl.tabs;

  /// The coding-agent harnesses installed on this node, in display order;
  /// empty for a plain shell or an older node that omits `harnesses`.
  List<TermHarness> get availableHarnesses => _ctrl.availableHarnesses;

  /// The focused tab, or null when there are no tabs (or none is active).
  TerminalTab? get activeTab {
    for (final tab in tabs) {
      if (tab.active) {
        return tab;
      }
    }
    return null;
  }

  /// Whether the active shell has a tab affordance: either attached to a live
  /// multiplexer (even with zero tabs), or carrying non-empty room snapshot
  /// agents while the control channel is unavailable/degraded.
  bool get hasMuxer => muxer.isNotEmpty || isUsingSnapshotTabs;

  /// Updates the room's already-decrypted [RoomNode.agents] snapshot for this
  /// node. Used as a fallback for the `[N]` tab button and tab sheet whenever
  /// `tunn.ctrl:0` has not provided live muxer state.
  void updateSnapshotAgents(List<RoomAgent> agents) =>
      _ctrl.updateSnapshotAgents(agents);

  /// Whether the focused tab (or a pending jump to a known-blocked tab) is
  /// waiting on user input.
  bool get isActiveTabBlocked =>
      (activeTab?.status?.isBlocked ?? false) ||
      _ctrl.expectedBlockedTabId != null;

  /// Whether [isActiveTabBlocked] is currently satisfied by a pre-connect /
  /// pre-state expected blocked-tab hint rather than live `TermState`.
  bool get isExpectedBlockedTab => _ctrl.expectedBlockedTabId != null;

  /// Records that the blocked quick-reply keypad became ready for this session.
  void notifyBlockedKeypadReady({required String source}) {
    latencyTracker?.markBlockedKeypadReady(
      host: host.name,
      tab: effectiveActiveTabId,
      source: source,
    );
  }

  /// The focused tab id, falling back to a pending blocked-tab jump while the
  /// first TermState snapshot or tab switch is still in flight.
  String? get effectiveActiveTabId =>
      _ctrl.expectedBlockedTabId ?? activeTab?.id;

  /// Hints that [tabId] is being opened in a blocked state (e.g. tapped from a
  /// blocked agent row on the Room page), so the quick-reply keypad renders on
  /// frame 1 without flashing the compose/standard bar first. Cleared as soon
  /// as live [TermState] confirms [tabId] as active (or absent), another tab
  /// is selected, or [clearExpectedBlockedTab] is called.
  void expectBlockedTab(String tabId) => _ctrl.expectBlockedTab(tabId);

  /// Drops any pending blocked-tab hint (for example when a tab-jump timer
  /// expires or the terminal page closes).
  void clearExpectedBlockedTab() => _ctrl.clearExpectedBlockedTab();

  /// Whether a tab switch is in progress (in-flight `selectTab` or awaiting
  /// the target tab's redraw bytes).
  bool get isSwitchingTab => _ctrl.isSwitchingTab;

  /// Whether the controller is currently waiting on target-tab redraw bytes to
  /// lift the switching scrim (either after `selectTab` or after an accepted
  /// `TUNN_INITIAL_TAB` connect).
  bool get isAwaitingSwitchRedraw => _ctrl.isAwaitingSwitchRedraw;

  /// The target tab id of the in-progress switch, or null when idle.
  String? get switchingTabId => _ctrl.switchingTabId;

  /// Display title of the tab being switched to, when known.
  String? get switchingTabTitle => _ctrl.switchingTabTitle;

  /// Optional plain-text screen-tail preview shown in the switching overlay
  /// while connecting or switching to an alert target.
  String? get switchingPreviewSnippet => _ctrl.switchingPreviewSnippet;

  /// Optional ISO-8601 timestamp for [switchingPreviewSnippet].
  String? get switchingPreviewTimestamp => _ctrl.switchingPreviewTimestamp;

  /// Optional alert state tint for [switchingPreviewSnippet].
  AgentState? get switchingPreviewAlertState =>
      _ctrl.switchingPreviewAlertState;

  /// Marks a jump to [tabId] as in progress before the terminal page renders
  /// (e.g. when tapping an agent row on the Room or Inbox screen), so the
  /// previous tab's buffer and header metadata never flash before [tabId]
  /// draws. No-op when already connected and focused on [tabId].
  void beginTabSwitch(
    String tabId, {
    String? title,
    String? previewSnippet,
    String? previewTimestamp,
    AgentState? previewAlertState,
  }) => _ctrl.beginTabSwitch(
    tabId,
    title: title,
    previewSnippet: previewSnippet,
    previewTimestamp: previewTimestamp,
    previewAlertState: previewAlertState,
  );

  /// Clears any in-progress tab switch indicator (for example when a pending
  /// Room jump times out, the terminal closes, or the node is already on the
  /// target tab after connect).
  void cancelTabSwitch() => _ctrl.cancelTabSwitch();

  /// Monotonically incremented whenever an external entry (Room card, Inbox
  /// row, alert banner, or push notification tap) targets this session, so
  /// `TerminalPage` snaps to the bottom and re-arms follow even when the
  /// session and active tab are already open.
  int get snapToBottomRevision => _snapToBottomRevision;

  /// Requests that the mounted terminal view land at the bottom on the next
  /// frame and re-arm follow-bottom.
  void requestSnapToBottom() {
    _snapToBottomRevision++;
    notifyListeners();
  }

  /// Whether the tab selector has anything to offer: a muxer (or snapshot
  /// fallback) with tabs.
  bool get hasTabs => hasMuxer && tabs.isNotEmpty;

  /// Whether a tab other than the focused one has an agent blocked on the
  /// user — the `[N]` button's alert dot.
  bool get hasBackgroundBlockedTab =>
      hasTabs &&
      tabs.any((tab) => !tab.active && (tab.status?.isBlocked ?? false));

  /// The auxiliary capabilities of the active session, when it exposes any.
  SshSessionAux? get _aux {
    final session = _session;
    return session is SshSessionAux ? session as SshSessionAux : null;
  }

  /// Opens a files session sharing the active terminal's SSH connection.
  Future<SftpSession> openSftp() {
    final aux = _aux;
    if (!isConnected) {
      throw const AppFailure('Not connected to a node.');
    }
    if (aux == null) {
      // Connected, but this session carries no `SshSessionAux`: an older node,
      // or a control channel that never opened. Say that instead of blaming a
      // disconnect the user is not in.
      throw const AppFailure(
        'This node does not expose files over this session.',
      );
    }
    return aux.openSftp();
  }

  /// Runs one non-interactive command on the active terminal's connection.
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) {
    final aux = _aux;
    if (aux == null || !isConnected) {
      throw const AppFailure('Not connected to a node.');
    }
    return aux.exec(command, timeout: timeout);
  }

  set enterSequence(TerminalEnterSequence sequence) {
    if (_enterSequence == sequence) {
      return;
    }
    _enterSequence = sequence;
    notifyListeners();
  }

  bool get shouldConnect =>
      !_disconnecting &&
      (_status == TerminalConnectionStatus.idle ||
          _status == TerminalConnectionStatus.disconnected ||
          _status == TerminalConnectionStatus.failed);

  Future<void> connect() async {
    if (_status == TerminalConnectionStatus.connecting ||
        _status == TerminalConnectionStatus.connected ||
        _disconnecting ||
        _disposed) {
      return;
    }

    _reconnect.onManualConnectStart();

    final generation = ++_connectionGeneration;
    final silentReconnect = _reconnect.isSilentReconnect;
    final requestedInitialTab = _ctrl.switchingTabId;
    final connectStopwatch = Stopwatch()..start();
    _outputFilter.reset();
    terminal.resetParser();
    _disarmSilentReconnectReset();
    _setStatus(
      TerminalConnectionStatus.connecting,
      reason: silentReconnect ? 'reconnect' : 'connect',
    );
    if (!silentReconnect) {
      terminal.write('Connecting to ${host.endpoint}...\r\n');
    }
    notifyListeners();

    try {
      final session = await repository.connect(
        host,
        columns: terminal.viewWidth,
        rows: terminal.viewHeight,
        initialTabId: requestedInitialTab,
      );
      if (_disposed || generation != _connectionGeneration || _disconnecting) {
        unawaited(session.close());
        return;
      }
      connectStopwatch.stop();
      _session = session;
      _firstStdoutRecordedForConnection = false;
      _sinceConnectedStopwatch = Stopwatch()..start();
      _warnedNoLiveSession = false;
      _tunnelRouteListenable?.removeListener(_handleTunnelRouteChanged);
      _tunnelRouteListenable = session.tunnelRoute;
      final nextRoute = _tunnelRouteListenable?.value;
      if (nextRoute != _tunnelRoute) {
        _tunnelRoute = nextRoute;
        if (nextRoute != null) {
          _emitLink(nextRoute);
        }
      }
      _tunnelRouteListenable?.addListener(_handleTunnelRouteChanged);

      if (!silentReconnect) {
        _disarmSilentReconnectReset();
        terminal.fullReset();
      } else {
        _armSilentReconnectReset();
      }
      if (kDebugMode) {
        debugPrint(
          '[term ${host.name}] connect size -> '
          '${terminal.viewWidth}x${terminal.viewHeight}',
        );
      }
      session.resize(
        terminal.viewWidth,
        terminal.viewHeight,
        _pixelWidth,
        _pixelHeight,
      );

      _stdoutSubscription = session.stdout
          .cast<List<int>>()
          .transform(const Utf8Decoder(allowMalformed: true))
          .listen(_handleStdout, onError: _handleStreamError);
      _stderrSubscription = session.stderr
          .cast<List<int>>()
          .transform(const Utf8Decoder(allowMalformed: true))
          .listen(_writeTerminalOutput, onError: _handleStreamError);
      _doneSubscription = session.done.asStream().listen((_) {
        if (_status == TerminalConnectionStatus.connected &&
            !_reconnect.userDisconnected &&
            !_disconnecting) {
          _disarmSilentReconnectReset();
          _setStatus(
            TerminalConnectionStatus.disconnected,
            reason: 'stream_closed',
          );
          _ctrl.stopPolling();
          _ctrl.clearStatus();
          unawaited(_resetFilesCache());
          _reconnect.scheduleAutoReconnect();
          notifyListeners();
        }
      }, onError: _handleStreamError);

      _reconnect.attachConnectivity(session);

      _setStatus(
        TerminalConnectionStatus.connected,
        reason: silentReconnect ? 'reconnect' : 'connect',
      );
      _focusSentForConnection = false;
      _reconnect.onConnected();
      _ctrl.prepareForConnected();
      final initialTabAccepted =
          requestedInitialTab != null &&
          session is InitialTabAwareSession &&
          (session as InitialTabAwareSession).initialTabAccepted;
      if (initialTabAccepted) {
        _ctrl.armInitialTabRedraw(requestedInitialTab);
      } else if (requestedInitialTab != null) {
        _ctrl.onReconnectWithoutInitialTab(requestedInitialTab);
      }
      latencyTracker?.markSshConnectDone(
        host: host.name,
        connectMs: connectStopwatch.elapsedMilliseconds,
        silentReconnect: silentReconnect,
        initialTabId: requestedInitialTab,
        initialTabAccepted: initialTabAccepted,
        route: _tunnelRoute?.kind,
      );
      notifyListeners();
      _ctrl.startPolling();
      if (_focused) {
        _sendFocusIfConnected();
      }
    } on AppFailure catch (failure) {
      if (_disposed || generation != _connectionGeneration) {
        return;
      }
      _fail(failure.toString());
    } catch (error) {
      if (_disposed || generation != _connectionGeneration) {
        return;
      }
      _fail('Connection failed: $error');
    }
  }

  Future<void> disconnect() async {
    _reconnect.onUserDisconnect();
    _disarmSilentReconnectReset();
    _focused = false;
    _focusSentForConnection = false;
    if (_disconnecting ||
        _status == TerminalConnectionStatus.disconnected ||
        _status == TerminalConnectionStatus.idle) {
      return;
    }
    _disconnecting = true;
    await _closeSession(reason: 'user_disconnect');
    keyboard.clearModifiers();
    _setStatus(
      TerminalConnectionStatus.disconnected,
      reason: 'user_disconnect',
    );
    if (!_reconnect.isSilentReconnect && !_disposed) {
      terminal.write('\r\nDisconnected.\r\n');
      notifyListeners();
    }
    _disconnecting = false;
  }

  /// Tears down the current transport and connects again. Used by the
  /// disconnect overlay's manual Retry — the only way back in once automatic
  /// reconnect has given up. Cancels any pending automatic attempt first.
  Future<void> reconnect() async {
    if (_disposed) {
      return;
    }
    await disconnect();
    await connect();
  }

  Future<void> _closeSessionForReconnect() async {
    _disconnecting = true;
    try {
      await _closeSession(reason: 'reconnect');
    } finally {
      // Unconditional: a throw from the teardown must not leave
      // _disconnecting latched. connect() and disconnect() both early-return
      // on it, so a stuck flag wedges the session permanently — the Reconnect
      // button could never clear it and only "end session" would escape.
      _disconnecting = false;
    }
  }

  void _markReconnectDisconnected() {
    _setStatus(TerminalConnectionStatus.disconnected, reason: 'reconnect');
    _notifyStatus();
  }

  /// Cancels every session subscription and tears down the live session,
  /// leaving the controller ready for a fresh [connect]. Shared by
  /// [disconnect] and the silent foreground-resume reconnect.
  ///
  /// It is exception-safe and reports the teardown first: a slow or throwing
  /// close must neither leave the controller advertising a live session (a
  /// `connected` status with a null `_session` silently swallows input) nor
  /// abort half-way and strand its caller.
  Future<void> _closeSession({String? reason}) async {
    _connectionGeneration += 1;
    _focusSentForConnection = false;
    _disarmSilentReconnectReset();

    // Stop reporting a live session before the awaited work, so no listener can
    // observe "connected" with the session already gone.
    _setStatus(TerminalConnectionStatus.disconnected, reason: reason);
    _notifyStatus();

    _ctrl.stopPolling();
    _ctrl.clearStatus(
      preservePendingNavigation:
          reason == 'reconnect' && _reconnect.isSilentReconnect,
    );
    _firstStdoutRecordedForConnection = false;
    _sinceConnectedStopwatch = null;
    try {
      await _resetFilesCache();
    } on Object {
      // The cache is being discarded; failing to release it must not abort the
      // teardown.
    }
    _resizeTimer?.cancel();
    _resizeTimer = null;
    await _cancelQuietly(() => _stdoutSubscription?.cancel());
    await _cancelQuietly(() => _stderrSubscription?.cancel());
    await _cancelQuietly(() => _doneSubscription?.cancel());
    await _reconnect.detachConnectivity();
    _stdoutSubscription = null;
    _stderrSubscription = null;
    _doneSubscription = null;

    _tunnelRouteListenable?.removeListener(_handleTunnelRouteChanged);
    _tunnelRouteListenable = null;
    _tunnelRoute = null;
    _syncLinkReconnectNotice();

    final session = _session;
    _session = null;
    try {
      await session?.close();
    } on Object {
      // A close failure must not block teardown; the transport is already
      // being discarded.
    }
  }

  /// Awaits one teardown step, swallowing a failure: a subscription that
  /// refuses to cancel must not leave the session half-closed.
  Future<void> _cancelQuietly(Future<void>? Function() cancel) async {
    try {
      await cancel();
    } on Object {
      // Best-effort: the session is being discarded either way.
    }
  }

  /// Signals that this terminal gained user/app focus and sends best-effort
  /// `{"op":"focus"}` over `tunn.ctrl:0`. Guarded by [_focused] and
  /// [_focusSentForConnection] so redundant focus calls never spam RPCs, while
  /// a fresh connection or reconnect re-asserts focus once connected. Passing
  /// [force] true re-sends `focus` even when already focused (for example when
  /// the user explicitly taps the terminal after desktop took ownership).
  void notifyFocus({bool force = false}) {
    if (_disposed) {
      return;
    }
    final transitioned = !_focused;
    _focused = true;
    if (force) {
      _sendFocusIfConnected(force: true);
    } else if (transitioned || !_focusSentForConnection) {
      _sendFocusIfConnected();
    }
  }

  /// Signals that this terminal lost focus and sends best-effort
  /// `{"op":"blur"}` over `tunn.ctrl:0` on a true -> false transition.
  void notifyBlur() {
    if (_disposed || !_focused) {
      return;
    }
    _focused = false;
    final aux = _aux;
    if (aux == null || !isConnected) {
      _focusSentForConnection = false;
      return;
    }
    _focusSentForConnection = false;
    unawaited(aux.blur().catchError((Object _) {}));
  }

  void _sendFocusIfConnected({bool force = false}) {
    final aux = _aux;
    if (_disposed ||
        aux == null ||
        !isConnected ||
        (!force && _focusSentForConnection)) {
      return;
    }
    _focusSentForConnection = true;
    unawaited(aux.focus().catchError((Object _) {}));
  }

  void _resumeAliveSession({required bool isActive}) {
    _ctrl.onResumeAliveSession();
    if (isActive) {
      notifyFocus();
    }
    forceResize();
  }

  /// Called when the app moves to the background or becomes inactive.
  void handleAppPaused() => _reconnect.handleAppPaused();

  /// Called when the app returns to the foreground. On iOS the OS suspends
  /// sockets while backgrounded, so a session that was connected may have
  /// quietly died. If it is still alive, re-assert the pty size, clear any
  /// control-channel retry backoff, and re-assert focus when [isActive]; if it
  /// dropped, reconnect silently — keeping the on-screen buffer (the
  /// reconnect does not clear it), showing no "Connecting…"/"Disconnected"
  /// banner, and re-sending nothing the user had already typed.
  Future<void> handleAppResumed({bool isActive = true}) =>
      _reconnect.handleAppResumed(isActive: isActive);

  void sendKey(TerminalKey key, {bool shift = false}) {
    terminal.keyInput(
      key,
      shift: shift,
      ctrl: keyboard.ctrl,
      alt: keyboard.alt,
    );
    keyboard.clearModifiers();
  }

  void sendText(String text) {
    terminal.textInput(text);
    keyboard.clearModifiers();
  }

  void sendControl(TerminalKey key) {
    terminal.keyInput(key, ctrl: true);
    keyboard.clearModifiers();
  }

  /// Sends [char] as a key with the latched Ctrl/Alt applied and consumes those
  /// modifiers — the input line's armed-modifier path (Web mobile's
  /// `onBeforeInput` chord): with Ctrl or Alt toggled, the next typed character
  /// becomes a chord for the shell instead of text. Falls back to plain text
  /// for a character the terminal cannot encode as a chord.
  void sendModifierChord(String char) {
    if (char.isEmpty) {
      return;
    }
    final handled = terminal.charInput(
      char.codeUnitAt(0),
      ctrl: keyboard.ctrl,
      alt: keyboard.alt,
    );
    if (!handled) {
      terminal.textInput(char);
    }
    keyboard.clearModifiers();
  }

  void paste(String text) {
    terminal.paste(text);
    keyboard.clearModifiers();
  }

  void _configureTerminal() {
    terminal.inputHandler = keyboard;
    terminal.onResize = (columns, rows, pixelWidth, pixelHeight) {
      _pixelWidth = pixelWidth;
      _pixelHeight = pixelHeight;
      _pendingColumns = columns;
      _pendingRows = rows;
      _resizeTimer?.cancel();
      _resizeTimer = Timer(const Duration(milliseconds: 250), _flushResize);
    };
    terminal.onOutput = _sendTerminalOutput;
  }

  void _sendTerminalOutput(String data) {
    final normalized = _normalizeEnterOutput(data);
    if (_shouldSuppressDuplicateIosEnter(normalized)) {
      return;
    }

    final session = _session;
    if (session == null) {
      // No live session to carry the keystroke. Say so once instead of dropping
      // it in silence: a terminal that accepts input and does nothing with it is
      // exactly the "frozen" feel this controller must never produce. A session
      // that is merely reconnecting still holds its live SSH socket (the bridge
      // buffers and replays), so input never lands here while the link is down.
      if (!_warnedNoLiveSession) {
        _warnedNoLiveSession = true;
        terminal.write('\r\n[no live session: input was not sent]\r\n');
        _notifyStatus();
      }
      return;
    }

    unawaited(session.send(utf8.encode(normalized)).catchError(_handleStreamError));
  }

  bool _shouldSuppressDuplicateIosEnter(String data) {
    if (defaultTargetPlatform != TargetPlatform.iOS || !_isEnterOutput(data)) {
      if (data.isNotEmpty && !_isEnterOutput(data)) {
        _lastIosEnterOutputMs = null;
      }
      return false;
    }

    final now = _inputClock.elapsedMilliseconds;
    final last = _lastIosEnterOutputMs;
    _lastIosEnterOutputMs = now;

    return last != null &&
        now - last <= _iosDuplicateEnterWindow.inMilliseconds;
  }

  bool _isEnterOutput(String data) {
    return data == '\r' || data == '\n' || data == '\r\n';
  }

  String _normalizeEnterOutput(String data) {
    return _isEnterOutput(data) ? _enterSequence.value : data;
  }

  void _armSilentReconnectReset() {
    _pendingSilentReconnectReset = true;
    _resetOnFirstStdout = _ctrl.hadMuxer;
    _wrotePreambleChunk = false;
    _attachPreambleDetector.reset();
  }

  void _disarmSilentReconnectReset() {
    _pendingSilentReconnectReset = false;
    _resetOnFirstStdout = false;
    _wrotePreambleChunk = false;
    _attachPreambleDetector.reset();
  }

  void _handleStdout(String chunk) {
    final filtered = _outputFilter.process(chunk);
    if (filtered.isEmpty) {
      return;
    }
    if (!_firstStdoutRecordedForConnection) {
      _firstStdoutRecordedForConnection = true;
      latencyTracker?.markFirstStdout(
        host: host.name,
        tab: effectiveActiveTabId ?? _ctrl.switchingTabId,
        sinceConnectMs: _sinceConnectedStopwatch?.elapsedMilliseconds ?? 0,
      );
    }
    if (_pendingSilentReconnectReset) {
      if (!_wrotePreambleChunk && (_resetOnFirstStdout || _ctrl.hadMuxer)) {
        _disarmSilentReconnectReset();
        terminal.fullReset();
      } else {
        final shouldReset = _attachPreambleDetector.inspect(filtered);
        if (shouldReset) {
          final wroteEarlierChunk = _wrotePreambleChunk;
          _disarmSilentReconnectReset();
          if (wroteEarlierChunk) {
            // An earlier control-only chunk of this preamble was already fed
            // to `terminal.write` (e.g. `?1049h` or `?2004h` before a split
            // `\x1b[2J`). Preserve modes/alt-screen/parser queue from that
            // chunk and only clear stale pre-reconnect buffer state; the
            // incoming `CSI 2 J` / `ESC c` clears the active viewport.
            if (terminal.isUsingAltBuffer) {
              terminal.mainBuffer.clear();
              terminal.mainBuffer.setCursor(0, 0);
            } else {
              terminal.mainBuffer.clearScrollback();
              terminal.altBuffer.clear();
              terminal.altBuffer.setCursor(0, 0);
            }
          } else {
            terminal.fullReset();
          }
        } else if (_attachPreambleDetector.isDone) {
          final wroteEarlierChunk = _wrotePreambleChunk;
          _disarmSilentReconnectReset();
          if (wroteEarlierChunk && _ctrl.hadMuxer) {
            // Control-only chunk 1 arrived before `fetchState()` resolved a
            // muxer (e.g. `hc` emitting an OSC title before raw history without
            // `CSI 2 J`). Clear both buffers and home cursors without resetting
            // the VT parser or clobbering chunk 1's modes/alt-screen.
            terminal.mainBuffer.clear();
            terminal.mainBuffer.setCursor(0, 0);
            terminal.altBuffer.clear();
            terminal.altBuffer.setCursor(0, 0);
          }
        } else {
          _wrotePreambleChunk = true;
        }
      }
    }
    _writeTerminalOutput(filtered);
  }

  void _writeTerminalOutput(String data) {
    terminal.write(data);
    _ctrl.onTerminalOutput(data);
  }

  void _rehome() {
    final session = _session;
    if (session is! RoamingTerminalSession ||
        _status != TerminalConnectionStatus.connected) {
      return;
    }
    final roaming = session as RoamingTerminalSession;
    unawaited(roaming.rehome().catchError(_handleStreamError));
  }

  void forceResize() {
    if (_session == null || _status != TerminalConnectionStatus.connected) {
      return;
    }
    _pendingColumns = terminal.viewWidth;
    _pendingRows = terminal.viewHeight;
    _resizeTimer?.cancel();
    _flushResize();
  }

  void _flushResize() {
    final session = _session;
    if (session == null) return;
    if (kDebugMode) {
      debugPrint(
        '[term ${host.name}] -> server ${_pendingColumns}x$_pendingRows',
      );
    }
    session.resize(_pendingColumns, _pendingRows, _pixelWidth, _pixelHeight);
  }

  void _handleStreamError(Object error, [StackTrace? stackTrace]) {
    if (_disposed || _status != TerminalConnectionStatus.connected) {
      return;
    }
    _disarmSilentReconnectReset();
    _ctrl.stopPolling();
    _ctrl.clearStatus();
    _firstStdoutRecordedForConnection = false;
    _sinceConnectedStopwatch = null;
    unawaited(_resetFilesCache());
    _setStatus(TerminalConnectionStatus.failed, reason: 'stream_error');
    if (_reconnect.userDisconnected) {
      terminal.write('\r\n$error\r\n');
      notifyListeners();
      return;
    }
    notifyListeners();
    _reconnect.scheduleAutoReconnect();
  }

  /// Debounces a files prefetch for a new [cwd], so a shell that walks through
  /// folders warms only the folder it settles on.
  void _schedulePrefetch(String cwd) {
    _prefetchTimer?.cancel();
    _prefetchTimer = Timer(prefetchDebounce, () {
      _prefetchTimer = null;
      if (_disposed || !isConnected) {
        return;
      }
      unawaited(filesCache.prefetch(cwd));
    });
  }

  /// Cancels the pending prefetch and drops the shared SFTP session and every
  /// cached answer; the next connection starts clean.
  Future<void> _resetFilesCache() async {
    _prefetchTimer?.cancel();
    _prefetchTimer = null;
    await filesCache.reset();
  }

  /// Triggers an immediate state poll when connected (or queues one behind an
  /// in-flight poll), e.g. when jumping to a tab not yet in [tabs].
  void refreshState() => _ctrl.refreshState();

  /// Whether [id] is the local placeholder of a new tab the node has not
  /// confirmed yet. It has no muxer id, so no tab action can address it.
  static bool isPendingTabId(String id) =>
      TerminalCtrlCoordinator.isPendingTabId(id);

  /// Focuses tab [id] on the attached muxer.
  Future<bool> selectTab(String id, {bool silentFailure = false}) =>
      _ctrl.selectTab(id, silentFailure: silentFailure);

  /// Opens a new tab; [cwd] sets the starting directory, and [harness] starts a
  /// coding agent in it (`claude` / `codex` / `opencode` / `pi` /
  /// `antigravity`), empty for a plain shell.
  Future<bool> newTab({String? cwd, String? harness, String? prompt}) =>
      _ctrl.newTab(cwd: cwd, harness: harness, prompt: prompt);

  /// Closes tab [id] on the attached muxer.
  Future<bool> closeTab(String id) => _ctrl.closeTab(id);

  /// Focuses the tab [offset] places from the active one (−1 previous, +1
  /// next), clamped to the ends: a header swipe past the last tab is a no-op.
  Future<bool> selectAdjacentTab(int offset) => _ctrl.selectAdjacentTab(offset);

  void _handleTabSwitchReady(String tabId, String reason, int elapsedMs) {
    latencyTracker?.markTabSwitchReady(
      host: host.name,
      tab: tabId,
      reason: reason,
      switchMs: elapsedMs,
    );
  }

  void _notifyStatus() {
    if (_disposed) {
      return;
    }
    notifyListeners();
  }

  void _emit(String kind, Map<String, Object?> fields) {
    final sink = eventSink;
    if (sink == null) return;
    try {
      sink(
        TerminalEvent(
          timestamp: DateTime.now(),
          kind: kind,
          fields: fields,
        ),
      );
    } catch (_) {}
  }

  void _setStatus(TerminalConnectionStatus next, {String? reason}) {
    if (next == _status) {
      return;
    }
    final prev = _status;
    _status = next;
    _syncLinkReconnectNotice();
    _emit('status', {
      'from': prev.name,
      'to': next.name,
      'reason': reason,
    });
  }

  void _syncLinkReconnectNotice() {
    final shouldShow =
        !_disposed &&
        _status == TerminalConnectionStatus.connected &&
        (_tunnelRoute?.linkDown ?? false);
    if (!shouldShow) {
      _linkReconnectTimer?.cancel();
      _linkReconnectTimer = null;
      _linkReconnectNoticeVisible = false;
      return;
    }
    if (linkReconnectNoticeDelay <= Duration.zero) {
      _linkReconnectTimer?.cancel();
      _linkReconnectTimer = null;
      _linkReconnectNoticeVisible = true;
      return;
    }
    if (_linkReconnectNoticeVisible || _linkReconnectTimer != null) {
      return;
    }
    _linkReconnectTimer = Timer(linkReconnectNoticeDelay, () {
      _linkReconnectTimer = null;
      if (_disposed ||
          _status != TerminalConnectionStatus.connected ||
          !(_tunnelRoute?.linkDown ?? false)) {
        return;
      }
      _linkReconnectNoticeVisible = true;
      _notifyStatus();
    });
  }

  void _emitLink(TunnelRoute route) {
    final rttMs = route.rtt.inMilliseconds;
    _emit('link', {
      'route': route.kind,
      'rtt_ms': rttMs > 0 ? rttMs : null,
      'down': route.linkDown,
    });
  }

  /// Repaints the header when the engine's live route changes (a background
  /// upgrade moves the session off the relay without any session event).
  void _handleTunnelRouteChanged() {
    final next = _tunnelRouteListenable?.value;
    if (next == _tunnelRoute) {
      return;
    }
    _tunnelRoute = next;
    if (next != null) {
      _emitLink(next);
    }
    _syncLinkReconnectNotice();
    notifyListeners();
  }

  void _fail(String message) {
    if (_disposed) {
      return;
    }
    _ctrl.onConnectionFailed();
    _setStatus(TerminalConnectionStatus.failed, reason: 'failure');
    if (!_reconnect.isSilentReconnect) {
      terminal.write('\r\n$message\r\n');
    }
    notifyListeners();
  }

  @override
  void dispose() {
    _disposed = true;
    _disarmSilentReconnectReset();
    _reconnect.dispose();
    _connectionGeneration += 1;
    _ctrl.dispose();
    unawaited(_resetFilesCache());
    _tunnelRouteListenable?.removeListener(_handleTunnelRouteChanged);
    _tunnelRouteListenable = null;
    _linkReconnectTimer?.cancel();
    _linkReconnectTimer = null;
    _linkReconnectNoticeVisible = false;
    _resizeTimer?.cancel();
    unawaited(_stdoutSubscription?.cancel());
    unawaited(_stderrSubscription?.cancel());
    unawaited(_doneSubscription?.cancel());
    final session = _session;
    _session = null;
    if (session != null) {
      unawaited(session.close());
    }
    keyboard.dispose();
    super.dispose();
  }
}

/// Inspects the leading control preamble of a silently reconnected stdout
/// stream to detect a muxer attach full-screen reset (`CSI 2 J`, `CSI 3 J`, or
/// `ESC c`) before any printable output appears.
///
/// Bounded to [_maxBudget] code units and stops immediately once any printable
/// character is encountered, so a plain shell's output is never cleared and
/// subsequent in-session `clear` commands are ignored.
class _AttachResetPreambleDetector {
  static const int _maxBudget = 512;

  _PreambleState _state = _PreambleState.ground;
  final StringBuffer _csiParams = StringBuffer();
  bool _csiHasIntermediate = false;
  int _inspectedUnits = 0;
  bool _done = false;

  bool get isDone => _done;

  void reset() {
    _state = _PreambleState.ground;
    _csiParams.clear();
    _csiHasIntermediate = false;
    _inspectedUnits = 0;
    _done = false;
  }

  bool inspect(String chunk) {
    if (_done) {
      return false;
    }
    for (var i = 0; i < chunk.length; i += 1) {
      if (_inspectedUnits >= _maxBudget) {
        _done = true;
        return false;
      }
      _inspectedUnits += 1;
      final code = chunk.codeUnitAt(i);
      switch (_state) {
        case _PreambleState.ground:
          if (code == 0x1b) {
            _state = _PreambleState.sawEsc;
          } else if (code < 0x20 || code == 0x7f) {
            // C0 control or DEL: stay in ground state.
          } else {
            _done = true;
            return false;
          }
        case _PreambleState.sawEsc:
          if (_handleEscNext(code)) {
            return true;
          }
        case _PreambleState.escIntermediate:
          if (code >= 0x20 && code <= 0x2f) {
            // Additional intermediate byte.
          } else if (code == 0x1b) {
            _state = _PreambleState.sawEsc;
          } else if (code < 0x20) {
            if (code == 0x18 || code == 0x1a) {
              _state = _PreambleState.ground;
            }
          } else {
            _state = _PreambleState.ground;
          }
        case _PreambleState.csi:
          if (code >= 0x30 && code <= 0x3f) {
            if (_csiParams.length < 16) {
              _csiParams.writeCharCode(code);
            }
          } else if (code >= 0x20 && code <= 0x2f) {
            _csiHasIntermediate = true;
          } else if (code >= 0x40 && code <= 0x7e) {
            final params = _csiParams.toString();
            final hasIntermediate = _csiHasIntermediate;
            _csiParams.clear();
            _csiHasIntermediate = false;
            _state = _PreambleState.ground;
            if (code == 0x4a /* J */ &&
                !hasIntermediate &&
                (params == '2' || params == '3')) {
              _done = true;
              return true;
            }
          } else if (code == 0x1b) {
            _csiParams.clear();
            _csiHasIntermediate = false;
            _state = _PreambleState.sawEsc;
          } else if (code == 0x18 || code == 0x1a) {
            _csiParams.clear();
            _csiHasIntermediate = false;
            _state = _PreambleState.ground;
          }
        case _PreambleState.osc:
          if (code == 0x07 || code == 0x9c) {
            _state = _PreambleState.ground;
          } else if (code == 0x1b) {
            _state = _PreambleState.oscSawEsc;
          } else if (code == 0x18 || code == 0x1a) {
            _state = _PreambleState.ground;
          }
        case _PreambleState.oscSawEsc:
          if (code == 0x5c /* \ */ || code == 0x07) {
            _state = _PreambleState.ground;
          } else if (code == 0x1b) {
            _state = _PreambleState.oscSawEsc;
          } else if (code == 0x18 || code == 0x1a) {
            _state = _PreambleState.ground;
          } else {
            // Abort the unterminated OSC and process `code` as the next byte
            // after ESC (matching VT500 / EscapeParser._consumeOsc).
            if (_handleEscNext(code)) {
              return true;
            }
          }
        case _PreambleState.stringSeq:
          if (code == 0x9c) {
            _state = _PreambleState.ground;
          } else if (code == 0x1b) {
            _state = _PreambleState.stringSeqSawEsc;
          } else if (code == 0x18 || code == 0x1a) {
            _state = _PreambleState.ground;
          }
        case _PreambleState.stringSeqSawEsc:
          if (code == 0x5c /* \ */) {
            _state = _PreambleState.ground;
          } else if (code == 0x1b) {
            _state = _PreambleState.stringSeqSawEsc;
          } else if (code == 0x18 || code == 0x1a) {
            _state = _PreambleState.ground;
          } else {
            _state = _PreambleState.stringSeq;
          }
      }
    }
    return false;
  }

  bool _handleEscNext(int code) {
    if (code == 0x63 /* c */) {
      _done = true;
      return true;
    } else if (code == 0x5b /* [ */) {
      _csiParams.clear();
      _csiHasIntermediate = false;
      _state = _PreambleState.csi;
    } else if (code == 0x5d /* ] */) {
      _state = _PreambleState.osc;
    } else if (code == 0x50 /* P */ ||
        code == 0x58 /* X */ ||
        code == 0x5e /* ^ */ ||
        code == 0x5f /* _ */) {
      _state = _PreambleState.stringSeq;
    } else if (code >= 0x20 && code <= 0x2f) {
      _state = _PreambleState.escIntermediate;
    } else if (code == 0x1b) {
      _state = _PreambleState.sawEsc;
    } else {
      _state = _PreambleState.ground;
    }
    return false;
  }
}

enum _PreambleState {
  ground,
  sawEsc,
  escIntermediate,
  csi,
  osc,
  oscSawEsc,
  stringSeq,
  stringSeqSawEsc,
}
