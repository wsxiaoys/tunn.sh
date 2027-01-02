import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_connection_status.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_ctrl_coordinator.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_ctrl_polling_policy.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_reconnect_coordinator.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_focus_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_io_bridge.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_transport.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tunnel_route_tracker.dart';
import 'package:vt/vt.dart';

export 'package:tunn_app/features/terminal/domain/terminal_connection_status.dart'
    show TerminalConnectionStatus;
export 'package:tunn_app/features/terminal/presentation/terminal_ctrl_polling_policy.dart'
    show TerminalCtrlPollingPolicy;
export 'package:tunn_app/features/terminal/presentation/terminal_session_io_bridge.dart'
    show defaultLockedTerminalColumns;

class TerminalSessionController extends ChangeNotifier {
  static const Duration defaultLinkResumeHardTimeout = Duration(seconds: 8);
  static const Duration defaultResetRelayTimeout = Duration(seconds: 2);

  TerminalSessionController({
    required RoomTarget host,
    required this.repository,
    this.pollingPolicy = const TerminalCtrlPollingPolicy(),
    this.prefetchDebounce = const Duration(milliseconds: 1200),
    this.reconnectInitialDelay = const Duration(seconds: 1),
    this.reconnectMaxDelay = const Duration(seconds: 15),
    this.maxAutoReconnectAttempts = 6,
    this.switchRedrawGrace = const Duration(milliseconds: 400),
    this.switchResetGrace = const Duration(milliseconds: 2500),
    this.switchSyncOutputGrace = const Duration(milliseconds: 1200),
    this.linkReconnectNoticeDelay = const Duration(milliseconds: 1500),
    this.linkResumeHardTimeout = defaultLinkResumeHardTimeout,
    this.resetRelayTimeout = defaultResetRelayTimeout,
    Future<void> Function()? resetRelay,
    this.isActiveSession,
    DateTime Function() clock = DateTime.now,
    TerminalEnterSequence enterSequence = TerminalEnterSequence.cr,
    bool autoResize = true,
    List<RoomAgent> snapshotAgents = const [],
    void Function(String tabId)? onTabCloseStarted,
    void Function(String tabId)? onTabCloseRolledBack,
    this.onLastTabCloseRolledBack,
    this.eventSink,
    this.latencyTracker,
    this.resolveHostKey,
  }) : _host = host,
       _resetRelay = resetRelay,
       terminal =
           VtTerminal(
               cols: autoResize ? 80 : defaultLockedTerminalColumns,
               rows: 24,
             )
             ..scrollbackMaxBytes = null
             ..scrollbackMaxLines = 10000 {
    viewport = VtViewport(terminal: terminal);
    imageLayer = TerminalImageLayer(
      pixelResolver: viewport.imagePixels,
      onImageReady: notifyTerminalChanged,
    );
    localEcho = LocalEchoEngine(clock: clock, onChanged: notifyTerminalChanged);
    vtKeyboard = VtKeyboard(terminal);
    keyboard = TerminalKeyboardController(vtKeyboard);
    _ctrl = TerminalCtrlCoordinator(
      pollingPolicy: pollingPolicy,
      switchRedrawGrace: switchRedrawGrace,
      switchResetGrace: switchResetGrace,
      switchSyncOutputGrace: switchSyncOutputGrace,
      loadGitStatus: (cwd, {bool force = false}) =>
          filesCache.loadGitStatus(cwd, force: force),
      nodePlatform: host.platform,
      isConnected: () => isConnected,
      getAux: () => _aux,
      onNotifyStatus: _notifyStatus,
      onCwdChanged: (cwd) => _transport.schedulePrefetch(cwd),
      emitEvent: _emit,
      onRemoteGeometry: _handleRemoteGeometry,
      onTabSwitchReady: _handleTabSwitchReady,
      onCtrlDegraded: () {
        if (!(_routeTracker.tunnelRoute?.linkDown ?? false)) {
          _transport.rehome();
        }
      },
      onTabCloseStarted: onTabCloseStarted,
      onTabCloseRolledBack: onTabCloseRolledBack,
      onLastTabCloseStarted: _handleLastTabCloseStarted,
      onLastTabCloseRolledBack: _handleLastTabCloseRolledBack,
      onLastTabClosed: _handleLastTabClosed,
      isSynchronizedOutputActive: () =>
          !terminal.isDisposed &&
          terminal.isModeEnabled(TerminalMode.synchronizedOutput),
      isVtGround: () => terminal.isDisposed || terminal.isVtGround,
      isFocused: () => _focus.isFocused,
      clock: clock,
      snapshotAgents: snapshotAgents,
    );
    _focus = TerminalSessionFocusTracker(
      isDisposed: () => _disposed,
      isConnected: () => isConnected,
      getAux: () => _aux,
    );
    _routeTracker = TerminalTunnelRouteTracker(
      noticeDelay: linkReconnectNoticeDelay,
      hardTimeout: linkResumeHardTimeout,
      isDisposed: () => _disposed,
      isConnected: () => isConnected,
      onNotifyStatus: _notifyStatus,
      emitEvent: _emit,
      onLinkRestored: _ctrl.onLinkRestored,
      onHardTimeout: _handleLinkResumeTimeout,
      onRouteRttChanged: localEcho.updateRouteRtt,
    );
    _io = TerminalSessionIoBridge(
      hostName: host.name,
      terminal: terminal,
      keyboard: keyboard,
      getSession: () => _transport.session,
      isConnected: () => isConnected,
      hadMuxer: () => _ctrl.hadMuxer,
      onNotifyStatus: _notifyStatus,
      onTerminalOutput: _ctrl.onTerminalOutput,
      onStreamError: (error, [stackTrace]) =>
          _transport.handleStreamError(error, stackTrace),
      onFilteredStdout: () => _transport.recordFirstStdoutIfNeeded(),
      onTerminalChanged: notifyTerminalChanged,
      onPwdChanged: _ctrl.onShellPwdChanged,
      enterSequence: enterSequence,
      autoResize: autoResize,
      resizeHold: resizeHold,
      localEcho: localEcho,
    );
    _transport = TerminalSessionTransport(
      host: host,
      repository: repository,
      prefetchDebounce: prefetchDebounce,
      keyboard: keyboard,
      terminal: terminal,
      latencyTracker: latencyTracker,
      ctrl: _ctrl,
      focus: _focus,
      routeTracker: _routeTracker,
      io: _io,
      getReconnect: () => _reconnect,
      getFilesCache: () => filesCache,
      getStatus: () => _status,
      setStatus: _setStatus,
      isDisposed: () => _disposed,
      notifyStatus: _notifyStatus,
      onFail: _fail,
      getLatencyTab: () => effectiveActiveTabId ?? _ctrl.switchingTabId,
      onLastTabClosed: _handleLastTabClosed,
    );
    _reconnect = TerminalReconnectCoordinator(
      initialDelay: reconnectInitialDelay,
      maxDelay: reconnectMaxDelay,
      maxAttempts: maxAutoReconnectAttempts,
      getStatus: () => _status,
      isSessionAlive: () => _transport.isSessionAlive,
      closeSessionForReconnect: _transport.closeSessionForReconnect,
      markReconnectDisconnected: _markReconnectDisconnected,
      connect: connect,
      writeTerminal: _io.writeTerminal,
      onNotifyListeners: _notifyStatus,
      onAppPaused: notifyBlur,
      onResumeAliveSession: _resumeAliveSession,
      onPrepareResumeReconnect: _focus.prepareForResumeReconnect,
      resetRelay: _runResetRelay,
    );
    _io.configureTerminal();
    if (!terminal.isDisposed) {
      final previousOnRenderHold = terminal.onRenderHold;
      terminal.onRenderHold = (held) {
        previousOnRenderHold?.call(held);
        if (!held && !_disposed && !_io.isWritingTerminal) {
          _ctrl.onSynchronizedOutputEnded();
        }
      };
    }
  }

  RoomTarget _host;
  RoomTarget get host => _host;
  final String? Function()? resolveHostKey;
  final bool Function()? isActiveSession;
  Future<void> Function()? _resetRelay;
  final SshTerminalRepository repository;
  final TerminalEventSink? eventSink;
  final ResumeLatencyTracker? latencyTracker;
  final VoidCallback? onLastTabCloseRolledBack;

  /// Polling cadence and delay policy for node control status polls, CPU
  /// warmup, periodic git branch refresh, and post-reply blocked confirmation.
  final TerminalCtrlPollingPolicy pollingPolicy;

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

  /// Maximum time to hold the tab-switch scrim after a `selectTab` / `newTab`
  /// reply lands on a reset-on-switch muxer (`rex`, `hc`, `tuios`) while
  /// waiting for the node's `protoSwitchReset` screen-clear boundary.
  final Duration switchResetGrace;

  /// Maximum time to hold the tab-switch scrim while DEC Mode 2026
  /// synchronized output (`?2026h`) is active on the target tab. Strictly
  /// greater than `VtTerminalView.synchronizedOutputTimeout` (1000 ms) so the
  /// scrim never lifts while `VtTerminalView` is still painting the held
  /// previous-tab frame.
  final Duration switchSyncOutputGrace;

  /// Grace period before surfacing [linkReconnecting] (dimmed header meta
  /// row, files link-wait state, and tab-switch link blocker) after the resume
  /// link drops, so sub-second foreground wake or roam reattaches stay visually
  /// seamless.
  final Duration linkReconnectNoticeDelay;

  /// Foreground-only hard budget for a detached resume link (`linkDown == true`)
  /// before flushing pooled relay connections and falling back to a fresh
  /// reconnect (or closing cleanly when inactive). Null disables the fallback.
  final Duration? linkResumeHardTimeout;

  /// Upper bound on best-effort `resetRelay` calls during hard-timeout fallback
  /// and manual reconnect so a slow or hung FFI reset never stalls recovery.
  final Duration resetRelayTimeout;

  /// Wires a best-effort relay-pool reset callback when none was supplied at
  /// construction time.
  void configureResetRelayIfUnset(Future<void> Function() resetRelay) {
    _resetRelay ??= resetRelay;
  }

  /// The session's files cache and prefetch coordinator. Created on first use
  /// so it can bind the (overridable) [openSftp] and node HTTP git/docs helpers
  /// of this instance.
  late final TerminalFilesCache filesCache = TerminalFilesCache(
    openSftp: openSftp,
    fetchGitStatus: (cwd) async {
      final aux = _aux;
      if (aux == null || !isConnected) return null;
      return aux.fetchGitStatus(cwd);
    },
    fetchGitDiff: (repo, path, {bool staged = false}) async {
      final aux = _aux;
      if (aux == null || !isConnected) return null;
      return aux.fetchGitDiff(repo, path, staged: staged);
    },
    fetchGitDocs: (cwd) async {
      final aux = _aux;
      if (aux == null || !isConnected) return null;
      return aux.fetchGitDocs(cwd);
    },
    nodePlatform: host.platform,
  );

  late final TerminalKeyboardController keyboard;
  late final VtKeyboard vtKeyboard;
  final VtTerminal terminal;
  late final VtViewport viewport;
  late final TerminalImageLayer imageLayer;
  late final LocalEchoEngine localEcho;
  final TerminalResizeHoldController resizeHold =
      TerminalResizeHoldController();
  final ChangeNotifier _terminalRepaint = ChangeNotifier();

  /// Notifies [VtTerminalView] whenever [terminal] receives output, resets, or
  /// finishes decoding a Kitty image so it pulls a fresh [VtFrame].
  Listenable get terminalRepaint => _terminalRepaint;

  /// Signals that the terminal buffer or image layer changed and should be
  /// repainted.
  void notifyTerminalChanged() {
    if (_disposed) {
      return;
    }
    _terminalRepaint.notifyListeners();
  }

  late final TerminalCtrlCoordinator _ctrl;
  late final TerminalSessionFocusTracker _focus;
  late final TerminalTunnelRouteTracker _routeTracker;
  late final TerminalSessionIoBridge _io;
  late final TerminalSessionTransport _transport;
  late final TerminalReconnectCoordinator _reconnect;

  TerminalConnectionStatus _status = TerminalConnectionStatus.idle;
  bool _lastTabClosed = false;
  bool _lastTabCloseConfirmed = false;
  bool _disposed = false;
  bool _reconnectOnIntentInFlight = false;
  int _snapToBottomRevision = 0;

  TerminalConnectionStatus get status => _status;
  bool get lastTabClosed => _lastTabClosed;
  bool get isLastTabCloseConfirmed => _lastTabCloseConfirmed;
  String get title => host.name;

  /// The live tunnel route for the active session, when the embedded dial
  /// bridge reports one; null for ordinary transports and until the first
  /// winner. It updates in place on a background path upgrade.
  TunnelRoute? get tunnelRoute => _routeTracker.tunnelRoute;
  bool get isConnected => _status == TerminalConnectionStatus.connected;

  /// Whether the underlying SSH transport/shell is still open and usable.
  bool get isSessionAlive => _transport.isSessionAlive;

  /// Whether the active connection exposes node daemon auxiliary controls.
  bool get hasCtrl => _aux != null;

  /// Whether the embedded dial bridge reports the resume link detached and
  /// redialing while the session itself is still up. The resume engine holds
  /// the session, buffers bytes, and replays them on reattach — so while
  /// within [linkResumeHardTimeout] (and indefinitely while backgrounded) this
  /// stays a non-destructive "resuming" state. If the link remains detached in
  /// the foreground past [linkResumeHardTimeout], the controller runs a clean
  /// hard fallback.
  bool get linkReconnecting =>
      _status == TerminalConnectionStatus.connected &&
      _routeTracker.linkReconnectNoticeVisible;

  /// Whether an automatic or foreground-resume reconnect is in flight or
  /// pending. The disconnect overlay uses it to decide between "Reconnecting…"
  /// and offering a manual Retry (once automatic reconnect has given up).
  bool get isReconnecting => _reconnect.isReconnecting;

  TerminalEnterSequence get enterSequence => _io.enterSequence;

  bool get autoResize => _io.autoResize;

  int get lockedColumns => _io.lockedColumns;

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

  /// Whether at least one live control [TermState] response has been
  /// applied for the current connection.
  bool get hasLiveState => _ctrl.hasLiveState;

  /// Whether the controller is currently exposing fallback tabs derived from
  /// the room's already-decrypted [RoomNode.agents] snapshot because live
  /// live node control has not reported a multiplexer.
  bool get isUsingSnapshotTabs => _ctrl.isUsingSnapshotTabs;

  /// Whether the node control plane is currently degraded or
  /// unavailable on the active connection.
  bool get isCtrlDegraded =>
      _ctrl.ctrlDegraded || (isConnected && _aux == null && muxer.isEmpty);

  /// The latest user-facing tab action failure message, or null when the last
  /// tab action succeeded (or was cleared).
  String? get tabActionFailure => _ctrl.tabActionFailure;

  /// Clears [tabActionFailure] (for example when opening a fresh tab selector
  /// sheet).
  void clearTabActionFailure() => _ctrl.clearTabActionFailure();

  /// The tabs of the attached muxer session, in the muxer's order; falls back
  /// to deduplicated [RoomNode.agents] entries when live control is
  /// unavailable/degraded. Empty for a plain shell.
  List<TerminalTab> get tabs => _ctrl.tabs;

  /// The coding-agent harnesses installed on this node, in display order;
  /// empty for a plain shell or an older node that omits `harnesses`.
  List<TermHarness> get availableHarnesses => _ctrl.availableHarnesses;

  /// The focused tab, or null when there are no tabs (or none is active).
  TerminalTab? get activeTab => _ctrl.activeTab;

  /// Local listening port of a verified live `tunn-sh-chat` server on the node
  /// (1..65535), or `0` when unavailable.
  int get chatPort => _ctrl.chatPort;

  /// Resolves the `tunn-sh-chat` URL for [tab] (defaulting to [activeTab]), or
  /// `null` when chat is unavailable on this node/tab.
  String? resolveChatUrl({
    TerminalTab? tab,
    required bool dark,
    bool embed = true,
    TerminalChatPalette? palette,
    int? tabCount,
  }) {
    final target = tab ?? activeTab;
    if (target == null || chatPort <= 0) {
      return null;
    }
    return TermState(chatPort: chatPort).resolveChatUrl(
      nodeName: host.name,
      tab: target,
      dark: dark,
      embed: embed,
      palette: palette,
      tabCount: tabCount,
    );
  }

  /// Whether the active shell has a tab affordance: either attached to a live
  /// multiplexer (even with zero tabs), or carrying non-empty room snapshot
  /// agents while the control channel is unavailable/degraded.
  bool get hasMuxer => muxer.isNotEmpty || isUsingSnapshotTabs;

  /// Updates the room's already-decrypted [RoomNode.agents] snapshot for this
  /// node. Used as a fallback for the `[N]` tab button and tab sheet whenever
  /// live control has not provided muxer state.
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

  /// Schedules accelerated node control state polls after the user submits a
  /// reply to a blocked prompt, confirming whether the agent left `blocked`
  /// without mutating tab status optimistically.
  void notifyBlockedReplySent() => _ctrl.notifyBlockedReplySent();

  /// Whether a tab switch or new-tab creation is in progress (in-flight
  /// `selectTab`/`newTab` or awaiting the target tab's redraw bytes).
  bool get isSwitchingTab => _ctrl.isSwitchingTab;

  /// Whether any muxer tab action (`selectTab`, `newTab`, `closeTab`) is
  /// currently awaiting a reply from the node.
  bool get hasInFlightTabActions => _ctrl.hasInFlightTabActions;

  /// Whether the blocked quick-reply keypad can safely send input to the
  /// focused tab without dropping keystrokes (cold start) or racing an
  /// in-flight cross-tab switch (`selectTab` / redraw wait).
  bool get isBlockedKeypadReady =>
      isConnected &&
      isSessionAlive &&
      !isSwitchingTab &&
      !hasInFlightTabActions;

  /// Whether the active switching overlay is covering an in-flight `newTab`
  /// creation rather than switching to an existing tab.
  bool get isCreatingTab => _ctrl.isCreatingTab;

  /// Pending or newly created concrete tab ID of an in-flight chat-harness
  /// launch, cleared once `chat: true` is observed, the tab closes, or the
  /// user navigates elsewhere.
  String? get launchingHarnessTabId => _ctrl.launchingHarnessTabId;

  /// Clears any tracked chat-harness launch hint (for example when the user
  /// explicitly switches to Terminal view during the startup grace window).
  void clearLaunchingHarnessTab() => _ctrl.clearLaunchingHarnessTab();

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
  }) {
    localEcho.clear(resetMute: true);
    resizeHold.releaseResizeHold();
    _ctrl.beginTabSwitch(
      tabId,
      title: title,
      previewSnippet: previewSnippet,
      previewTimestamp: previewTimestamp,
      previewAlertState: previewAlertState,
    );
  }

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
  SshSessionAux? get _aux => _transport.aux;

  /// Opens a files session sharing the active terminal's SSH connection.
  Future<SftpSession> openSftp() async {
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

  set enterSequence(TerminalEnterSequence sequence) {
    if (_io.setEnterSequence(sequence)) {
      notifyListeners();
    }
  }

  set autoResize(bool enabled) {
    if (!_io.setAutoResize(enabled)) {
      return;
    }
    if (isConnected) {
      if (!enabled) {
        final aux = _aux;
        if (aux != null) {
          unawaited(aux.releaseSize().catchError((Object _) {}));
        }
      } else if (_focus.isFocused) {
        notifyFocus(force: true);
      }
    }
    notifyListeners();
  }

  void _handleRemoteGeometry(int cols, int rows) {
    if (_io.applyRemoteGeometry(cols, rows)) {
      _notifyStatus();
    }
  }

  bool get shouldConnect =>
      !_lastTabClosed &&
      !_transport.isDisconnecting &&
      (_status == TerminalConnectionStatus.idle ||
          _status == TerminalConnectionStatus.disconnected ||
          _status == TerminalConnectionStatus.failed);

  /// Adopts [hostKey] when this session does not yet have a pinned host key.
  ///
  /// A previously empty host key (for example from a sleeping node whose
  /// presence lease had expired) becoming non-empty is adopted so the next
  /// connect or reconnect can verify the node. An already non-empty host key is
  /// never silently overwritten, so key rotation on an established session
  /// stays a verification failure.
  void updateHostKey(String hostKey) {
    final next = hostKey.trim();
    if (next.isEmpty || _host.hostKey.trim().isNotEmpty) {
      return;
    }
    _host = _host.copyWith(hostKey: next);
    _transport.updateHost(_host);
  }

  void _refreshHostKey() {
    final resolved = resolveHostKey?.call();
    if (resolved != null) {
      updateHostKey(resolved);
    }
  }

  Future<void> connect({
    bool forceKeepSize = false,
    bool awaitInFlight = false,
  }) {
    _refreshHostKey();
    return _transport.connect(
      forceKeepSize: forceKeepSize,
      awaitInFlight: awaitInFlight,
    );
  }

  Future<void> disconnect({
    bool quiet = false,
    String reason = 'user_disconnect',
  }) {
    localEcho.clear(resetMute: true);
    return _transport.disconnect(quiet: quiet, reason: reason);
  }

  /// Triggers an immediate liveness probe (or wakes a detached reconnect
  /// backoff) on the underlying roaming transport, if any.
  void probeLink() => _transport.rehome();

  Future<void> _runResetRelay() {
    final reset = _resetRelay;
    if (reset == null) {
      return Future<void>.value();
    }
    return _runBoundedResetRelay(reset);
  }

  Future<void> _runBoundedResetRelay(Future<void> Function() reset) async {
    try {
      await reset().timeout(resetRelayTimeout);
    } catch (_) {
      // Best-effort: a slow or failing FFI reset must never stall recovery.
    }
  }

  void _handleLinkResumeTimeout() {
    if (_disposed ||
        !isConnected ||
        !(_routeTracker.tunnelRoute?.linkDown ?? false)) {
      return;
    }
    final route = _routeTracker.tunnelRoute;
    final isActive = isActiveSession?.call() ?? true;
    _emit('link_resume_timeout', {
      'timeout_ms': linkResumeHardTimeout?.inMilliseconds,
      'route': route?.kind,
      'phase': route?.reconnect?.phase,
      'attempt': route?.reconnect?.attempt,
      'has_muxer': hasMuxer,
      'is_active': isActive,
      'is_focused': _focus.isFocused,
    });
    if (!isActive) {
      _reconnect.cancelAutoReconnect();
      localEcho.clear(resetMute: true);
      unawaited(
        _transport.closeSessionForReconnect(reason: 'link_resume_timeout'),
      );
      return;
    }
    unawaited(_reconnect.handleResumeHardTimeout());
  }

  /// Tears down the current transport and connects again. Used by the
  /// disconnect overlay's manual Retry — the only way back in once automatic
  /// reconnect has given up. Cancels any pending automatic attempt first.
  Future<void> reconnect() async {
    if (_disposed) {
      return;
    }
    _refreshHostKey();
    final wasFocused = _focus.isFocused;
    await disconnect();
    if (_disposed) {
      return;
    }
    final reset = _resetRelay;
    if (reset != null) {
      await _runBoundedResetRelay(reset);
      if (_disposed) {
        return;
      }
    }
    if (wasFocused) {
      _focus.prepareForResumeReconnect();
    }
    await connect();
  }

  void _markReconnectDisconnected() {
    _setStatus(TerminalConnectionStatus.disconnected, reason: 'reconnect');
    _notifyStatus();
  }

  /// Reconnects once via [reconnect] when this session is parked in
  /// [TerminalConnectionStatus.disconnected] (or
  /// [TerminalConnectionStatus.failed] when [allowFailed] is true) in response
  /// to explicit user intent: tapping the terminal/overlay, tapping Reconnect,
  /// typing/sending input, or focusing/activating the tab.
  ///
  /// Returns `true` when the session was eligible and the user intent was
  /// consumed (either starting a reconnect or coalescing with an in-flight
  /// reconnect-on-intent), and `false` otherwise.
  bool reconnectOnUserIntent({bool allowFailed = false}) {
    if (_disposed ||
        _lastTabClosed ||
        _transport.isDisconnecting ||
        _reconnect.isReconnecting) {
      return false;
    }
    final canReconnect =
        _status == TerminalConnectionStatus.disconnected ||
        (allowFailed && _status == TerminalConnectionStatus.failed);
    if (!canReconnect) {
      return false;
    }
    if (_reconnectOnIntentInFlight) {
      return true;
    }
    _reconnectOnIntentInFlight = true;
    unawaited(
      reconnect().whenComplete(() {
        _reconnectOnIntentInFlight = false;
      }),
    );
    return true;
  }

  /// Signals that this terminal gained user/app focus and sends best-effort
  /// `focus@tunn.sh` over the PTY channel. Passing [force] true re-sends
  /// `focus` even when already focused (for example when the user explicitly
  /// taps the terminal after desktop took ownership).
  void notifyFocus({bool force = false}) {
    final wasFocused = _focus.isFocused;
    _focus.notifyFocus(force: force);
    if (!wasFocused && _focus.isFocused) {
      _ctrl.onFocusChanged(true);
    }
    if (force || !wasFocused) {
      reconnectOnUserIntent();
    }
  }

  /// Signals that this terminal lost focus and sends best-effort
  /// `blur@tunn.sh` over the PTY channel on a true -> false transition.
  void notifyBlur() {
    final wasFocused = _focus.isFocused;
    _focus.notifyBlur();
    if (wasFocused && !_focus.isFocused) {
      _ctrl.onFocusChanged(false);
    }
  }

  void _resumeAliveSession({required bool isActive}) {
    _ctrl.onResumeAliveSession();
    if (isActive) {
      notifyFocus();
      forceResize();
    }
  }

  /// Called when the app moves to the background or becomes inactive.
  void handleAppPaused() {
    _routeTracker.onAppPaused();
    _reconnect.handleAppPaused();
    _ctrl.onAppPaused();
  }

  /// Called when the app returns from a transient [AppLifecycleState.inactive]
  /// transition without having backgrounded, resuming paused polling timers.
  void handleAppResumedFromInactive() {
    _ctrl.onAppResumedFromInactive();
    _routeTracker.onAppResumed();
  }

  /// Called when the app returns to the foreground. On iOS the OS suspends
  /// sockets while backgrounded, so a session that was connected may have
  /// quietly died. If it is still alive, clear any control-channel retry
  /// backoff and, when [isActive], re-assert focus and the pty size; if it
  /// dropped, reconnect silently — keeping the on-screen buffer (the
  /// reconnect does not clear it), showing no "Connecting…"/"Disconnected"
  /// banner, and re-sending nothing the user had already typed.
  Future<void> handleAppResumed({bool isActive = true}) {
    _ctrl.onAppResumedFromInactive();
    _routeTracker.onAppResumed();
    return _reconnect.handleAppResumed(isActive: isActive);
  }

  void sendKey(VtKey key, {bool shift = false}) {
    if (reconnectOnUserIntent()) {
      return;
    }
    _io.sendKey(key, shift: shift);
  }

  void sendText(String text) {
    if (reconnectOnUserIntent()) {
      return;
    }
    _io.sendText(text);
  }

  void sendControl(VtKey key) {
    if (reconnectOnUserIntent()) {
      return;
    }
    _io.sendControl(key);
  }

  /// Sends pre-encoded user input bytes (e.g. from [VtTerminalView.onInput]).
  void sendInputBytes(Uint8List bytes) {
    if (reconnectOnUserIntent()) {
      return;
    }
    _io.sendInputBytes(bytes);
  }

  /// Feeds viewport resize dimensions and pixel geometry into the engine and
  /// debounced remote PTY resize path.
  void handleViewportResize(
    int columns,
    int rows,
    int pixelWidth,
    int pixelHeight,
  ) => _io.handleViewportResize(columns, rows, pixelWidth, pixelHeight);

  /// Writes [data] into the local terminal emulator and triggers a repaint.
  void writeTerminal(String data) => _io.writeTerminal(data);

  /// Sends [char] as a key with the latched Ctrl/Alt applied and consumes those
  /// modifiers — the input line's armed-modifier path (Web mobile's
  /// `onBeforeInput` chord): with Ctrl or Alt toggled, the next typed character
  /// becomes a chord for the shell instead of text. Falls back to plain text
  /// for a character the terminal cannot encode as a chord.
  void sendModifierChord(String char) {
    if (reconnectOnUserIntent()) {
      return;
    }
    _io.sendModifierChord(char);
  }

  void paste(String text) {
    if (reconnectOnUserIntent()) {
      return;
    }
    _io.paste(text);
  }

  void forceResize() => _io.forceResize();

  /// Triggers an immediate state poll when connected (or queues one behind an
  /// in-flight poll), e.g. when jumping to a tab not yet in [tabs].
  void refreshState() => _ctrl.refreshState();

  /// Whether [id] is the local placeholder of a new tab the node has not
  /// confirmed yet. It has no muxer id, so no tab action can address it.
  static bool isPendingTabId(String id) =>
      TerminalCtrlCoordinator.isPendingTabId(id);

  /// Focuses tab [id] on the attached muxer.
  Future<bool> selectTab(String id, {bool silentFailure = false}) {
    localEcho.clear(resetMute: true);
    resizeHold.releaseResizeHold();
    return _ctrl.selectTab(id, silentFailure: silentFailure);
  }

  /// Opens a new tab; [cwd] sets the starting directory, and [harness] starts a
  /// coding agent in it (`claude` / `codex` / `opencode` / `pi` /
  /// `antigravity`), empty for a plain shell.
  Future<bool> newTab({
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) {
    localEcho.clear(resetMute: true);
    resizeHold.releaseResizeHold();
    return _ctrl.newTab(
      cwd: cwd,
      harness: harness,
      prompt: prompt,
      workspace: workspace,
    );
  }

  /// Closes tab [id] on the attached muxer.
  Future<bool> closeTab(String id) {
    localEcho.clear(resetMute: true);
    resizeHold.releaseResizeHold();
    return _ctrl.closeTab(id);
  }

  /// Focuses the tab [offset] places from the active one (−1 previous, +1
  /// next), clamped to the ends: a header swipe past the last tab is a no-op.
  Future<bool> selectAdjacentTab(int offset) {
    localEcho.clear(resetMute: true);
    resizeHold.releaseResizeHold();
    return _ctrl.selectAdjacentTab(offset);
  }

  void _handleTabSwitchReady(String tabId, String reason, int elapsedMs) {
    latencyTracker?.markTabSwitchReady(
      host: host.name,
      tab: tabId,
      reason: reason,
      switchMs: elapsedMs,
    );
  }

  void _handleLastTabCloseStarted() {
    if (_lastTabClosed || _lastTabCloseConfirmed || _disposed) {
      return;
    }
    _lastTabClosed = true;
    _reconnect.onUserDisconnect();
    _notifyStatus();
  }

  void _handleLastTabCloseRolledBack() {
    if (_disposed || _lastTabCloseConfirmed) {
      return;
    }
    if (_lastTabClosed) {
      _lastTabClosed = false;
      _reconnect.clearUserDisconnect();
      _notifyStatus();
    }
    onLastTabCloseRolledBack?.call();
  }

  void _handleLastTabClosed() {
    if (_lastTabCloseConfirmed || _disposed) {
      return;
    }
    _lastTabCloseConfirmed = true;
    _lastTabClosed = true;
    _reconnect.onUserDisconnect();
    _notifyStatus();
    if (_status == TerminalConnectionStatus.connected) {
      unawaited(disconnect(quiet: true, reason: 'last_tab_closed'));
    }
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
        TerminalEvent(timestamp: DateTime.now(), kind: kind, fields: fields),
      );
    } catch (_) {}
  }

  void _setStatus(TerminalConnectionStatus next, {String? reason}) {
    if (next == _status) {
      return;
    }
    final prev = _status;
    _status = next;
    if (next != TerminalConnectionStatus.connected) {
      localEcho.clear(resetMute: true);
    }
    _routeTracker.syncNotice();
    _emit('status', {'from': prev.name, 'to': next.name, 'reason': reason});
  }

  void _fail(String message) {
    if (_disposed) {
      return;
    }
    localEcho.clear(resetMute: true);
    resizeHold.releaseResizeHold();
    _ctrl.onConnectionFailed();
    _setStatus(TerminalConnectionStatus.failed, reason: 'failure');
    if (!_reconnect.isSilentReconnect) {
      _io.writeTerminal('\r\n$message\r\n');
    }
    notifyListeners();
  }

  @override
  void dispose() {
    _disposed = true;
    localEcho.dispose();
    resizeHold.releaseResizeHold();
    _io.dispose();
    _reconnect.dispose();
    _ctrl.dispose();
    _routeTracker.dispose();
    _transport.dispose();
    keyboard.dispose();
    vtKeyboard.dispose();
    imageLayer.dispose();
    viewport.dispose();
    if (!terminal.isDisposed) {
      terminal.onRenderHold = null;
    }
    terminal.dispose();
    _terminalRepaint.dispose();
    super.dispose();
  }
}
