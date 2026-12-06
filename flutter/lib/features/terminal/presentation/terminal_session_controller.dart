import 'dart:async';
import 'dart:convert';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/network_connectivity.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/roaming_terminal_session.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/domain/terminal_event.dart';
import 'package:conduit/features/terminal/domain/terminal_string_sequence_filter.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/terminal_files_cache.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_controller.dart';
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
    TerminalEnterSequence enterSequence = TerminalEnterSequence.cr,
    List<RoomAgent> snapshotAgents = const [],
    this.eventSink,
  }) : keyboard = TerminalKeyboardController(defaultInputHandler),
       terminal = Terminal(maxLines: 10000) {
    _enterSequence = enterSequence;
    _snapshotTabs = _snapshotTabsFromAgents(snapshotAgents);
    _configureTerminal();
  }

  final RoomTarget host;
  final SshTerminalRepository repository;
  final NetworkConnectivity? connectivity;
  final TerminalEventSink? eventSink;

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
  final Stopwatch _inputClock = Stopwatch()..start();

  TerminalConnectionStatus _status = TerminalConnectionStatus.idle;
  SshTerminalSession? _session;
  ValueListenable<TunnelRoute?>? _tunnelRouteListenable;
  TunnelRoute? _tunnelRoute;
  StreamSubscription<String>? _stdoutSubscription;
  StreamSubscription<String>? _stderrSubscription;
  StreamSubscription<void>? _doneSubscription;
  StreamSubscription<void>? _connectivitySubscription;
  int _pixelWidth = 0;
  int _pixelHeight = 0;
  Timer? _resizeTimer;
  int _pendingColumns = 0;
  int _pendingRows = 0;
  bool _disconnecting = false;
  bool _userDisconnected = false;
  bool _silentReconnect = false;
  bool _disposed = false;
  // Latches the one-shot "input had nowhere to go" notice, so a keystroke
  // typed with no live session is reported once instead of spamming the buffer.
  bool _warnedNoLiveSession = false;
  Timer? _reconnectTimer;
  int _reconnectAttempt = 0;
  TerminalEnterSequence _enterSequence = TerminalEnterSequence.cr;
  int _connectionGeneration = 0;
  int? _lastIosEnterOutputMs;

  String? _cwd;
  String? _gitBranch;
  NodeStats? _nodeStats;
  String _muxer = '';
  List<TerminalTab> _tabs = const [];
  List<TerminalTab> _snapshotTabs = const [];
  List<TermHarness> _harnesses = const [];
  bool _hasLiveState = false;
  bool _ctrlDegraded = false;
  bool _warnedCtrlDegraded = false;
  String? _tabActionFailure;
  List<TerminalTab>? _preOptimisticTabs;
  bool _focused = false;
  bool _focusSentForConnection = false;
  Timer? _stateTimer;
  Timer? _cpuWarmupTimer;
  Timer? _prefetchTimer;
  bool _pollingState = false;
  int _statePollCount = 0;
  // Bumped whenever polling stops, so an in-flight poll that resolves after a
  // disconnect cannot repopulate the cleared status.
  int _statusEpoch = 0;
  // Re-run the state poll once the in-flight one settles: a refused tab action
  // asked for a reconcile while a (stale) poll was already on the wire.
  bool _repollQueued = false;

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
  // Keeps the terminal surface covered and suppresses stale cwd/branch so the
  // previous tab's content is never mistaken for the target tab.
  String? _switchingTabId;
  String? _switchingTabTitle;
  bool _awaitingSwitchRedraw = false;
  Timer? _switchRedrawTimer;

  static const _iosDuplicateEnterWindow = Duration(milliseconds: 80);

  TerminalConnectionStatus get status => _status;
  String get title => host.name;

  /// The live tunnel route for the active session, when the embedded dial
  /// bridge reports one; null for ordinary transports and until the first
  /// winner. It updates in place on a background path upgrade.
  TunnelRoute? get tunnelRoute => _tunnelRoute;
  bool get isConnected => _status == TerminalConnectionStatus.connected;

  /// Whether the embedded dial bridge reports the resume link detached and
  /// redialing while the session itself is still up. The SSH socket over the
  /// loopback bridge never errors on a transport drop — the resume engine holds
  /// the session, buffers the app's bytes and replays them on reattach — so
  /// this is a "reconnecting" state, not a disconnect: the shell is intact and
  /// only the engine can recover it. The UI shows a non-destructive notice and
  /// must not tear the session down.
  bool get linkReconnecting =>
      _status == TerminalConnectionStatus.connected &&
      (_tunnelRoute?.linkDown ?? false);

  /// Whether an automatic or foreground-resume reconnect is in flight or
  /// pending. The disconnect overlay uses it to decide between "Reconnecting…"
  /// and offering a manual Retry (once automatic reconnect has given up).
  bool get isReconnecting => _silentReconnect || _reconnectTimer != null;

  TerminalEnterSequence get enterSequence => _enterSequence;

  /// The active shell's working directory, or null when the node does not
  /// report one (an older node, or no interactive shell).
  String? get cwd => _cwd;

  /// The git branch at [cwd], or null outside a repository / without git.
  String? get gitBranch => _gitBranch;

  /// The node's latest cpu/mem/disk sample, or null when unavailable.
  NodeStats? get nodeStats => _nodeStats;

  /// The multiplexer the active shell is attached to (`herdr`, `zellij`), or
  /// empty for a plain shell / an unreachable node.
  String get muxer => _muxer;

  /// Whether the controller is currently exposing fallback tabs derived from
  /// the room's already-decrypted [RoomNode.agents] snapshot because live
  /// `tunn.ctrl:0` has not reported a multiplexer.
  bool get isUsingSnapshotTabs =>
      _muxer.isEmpty &&
      _snapshotTabs.isNotEmpty &&
      (_ctrlDegraded || !_hasLiveState);

  /// Whether the `tunn.ctrl:0` control channel is currently degraded or
  /// unavailable on the active connection.
  bool get isCtrlDegraded =>
      _ctrlDegraded || (isConnected && _aux == null && muxer.isEmpty);

  /// The latest user-facing tab action failure message, or null when the last
  /// tab action succeeded (or was cleared).
  String? get tabActionFailure => _tabActionFailure;

  /// Clears [tabActionFailure] (for example when opening a fresh tab selector
  /// sheet).
  void clearTabActionFailure() {
    if (_tabActionFailure == null) {
      return;
    }
    _tabActionFailure = null;
    _notifyStatus();
  }

  /// The tabs of the attached muxer session, in the muxer's order; falls back
  /// to deduplicated [RoomNode.agents] entries when `tunn.ctrl:0` is
  /// unavailable/degraded. Empty for a plain shell.
  List<TerminalTab> get tabs => isUsingSnapshotTabs ? _snapshotTabs : _tabs;

  /// The coding-agent harnesses installed on this node, in display order;
  /// empty for a plain shell or an older node that omits `harnesses`.
  List<TermHarness> get availableHarnesses => _harnesses;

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
  void updateSnapshotAgents(List<RoomAgent> agents) {
    final next = _snapshotTabsFromAgents(agents);
    if (listEquals(next, _snapshotTabs)) {
      return;
    }
    final wasUsing = isUsingSnapshotTabs;
    _snapshotTabs = next;
    if (_ctrlDegraded && _snapshotTabs.isNotEmpty) {
      _maybeWarnCtrlDegraded();
    }
    if (isUsingSnapshotTabs) {
      _emitStateApplied();
    }
    if (wasUsing || isUsingSnapshotTabs) {
      _notifyStatus();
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
      final status =
          agent.status.since.isEmpty && agent.since.isNotEmpty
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
          cwdLabel: agent.cwdLabel,
          status: status,
        ),
      );
    }
    return List<TerminalTab>.unmodifiable(result);
  }

  /// Whether the focused tab (or a pending jump to a known-blocked tab) is
  /// waiting on user input.
  bool get isActiveTabBlocked =>
      (activeTab?.status?.isBlocked ?? false) ||
      _expectedBlockedTabId != null;

  /// The focused tab id, falling back to a pending blocked-tab jump while the
  /// first TermState snapshot or tab switch is still in flight.
  String? get effectiveActiveTabId => _expectedBlockedTabId ?? activeTab?.id;

  /// Hints that [tabId] is being opened in a blocked state (e.g. tapped from a
  /// blocked agent row on the Room page), so the quick-reply keypad renders on
  /// frame 1 without flashing the compose/standard bar first. Cleared as soon
  /// as live [TermState] confirms [tabId] as active (or absent), another tab
  /// is selected, or [clearExpectedBlockedTab] is called.
  void expectBlockedTab(String tabId) {
    if (tabId.isEmpty || _expectedBlockedTabId == tabId) {
      return;
    }
    _expectedBlockedTabId = tabId;
    _notifyStatus();
  }

  /// Drops any pending blocked-tab hint (for example when a tab-jump timer
  /// expires or the terminal page closes).
  void clearExpectedBlockedTab() {
    if (_expectedBlockedTabId == null) {
      return;
    }
    _expectedBlockedTabId = null;
    _notifyStatus();
  }

  /// Whether a tab switch is in progress (in-flight `selectTab` or awaiting
  /// the target tab's redraw bytes).
  bool get isSwitchingTab => _switchingTabId != null;

  /// The target tab id of the in-progress switch, or null when idle.
  String? get switchingTabId => _switchingTabId;

  /// Display title of the tab being switched to, when known.
  String? get switchingTabTitle => _switchingTabTitle;

  String? _tabTitleFor(String id) {
    for (final tab in tabs) {
      if (tab.id == id && tab.title.isNotEmpty) {
        return tab.title;
      }
    }
    return null;
  }

  /// Marks a jump to [tabId] as in progress before the terminal page renders
  /// (e.g. when tapping an agent row on the Room or Inbox screen), so the
  /// previous tab's buffer and header metadata never flash before [tabId]
  /// draws. No-op when already connected and focused on [tabId].
  void beginTabSwitch(String tabId, {String? title}) {
    if (tabId.isEmpty) {
      return;
    }
    if (isConnected &&
        activeTab?.id == tabId &&
        _switchingTabId == null &&
        _inFlightTabActions == 0) {
      return;
    }
    final resolvedTitle =
        (title != null && title.isNotEmpty) ? title : _tabTitleFor(tabId);
    final changed =
        _switchingTabId != tabId ||
        _switchingTabTitle != resolvedTitle ||
        _awaitingSwitchRedraw;
    _switchingTabId = tabId;
    _switchingTabTitle = resolvedTitle;
    _awaitingSwitchRedraw = false;
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = null;
    if (changed) {
      _notifyStatus();
    }
  }

  /// Clears any in-progress tab switch indicator (for example when a pending
  /// Room jump times out, the terminal closes, or the node is already on the
  /// target tab after connect).
  void cancelTabSwitch() {
    _clearTabSwitch(notify: true);
  }

  void _clearTabSwitch({required bool notify}) {
    final hadSwitch =
        _switchingTabId != null ||
        _switchingTabTitle != null ||
        _awaitingSwitchRedraw ||
        _switchRedrawTimer != null;
    _switchingTabId = null;
    _switchingTabTitle = null;
    _awaitingSwitchRedraw = false;
    _switchRedrawTimer?.cancel();
    _switchRedrawTimer = null;
    if (notify && hadSwitch) {
      _notifyStatus();
    }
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

    if (!_silentReconnect) {
      _userDisconnected = false;
      _cancelAutoReconnect();
    }

    final generation = ++_connectionGeneration;
    _outputFilter.reset();
    _setStatus(
      TerminalConnectionStatus.connecting,
      reason: _silentReconnect ? 'reconnect' : 'connect',
    );
    if (!_silentReconnect) {
      terminal.write('Connecting to ${host.endpoint}...\r\n');
    }
    notifyListeners();

    try {
      final session = await repository.connect(
        host,
        columns: terminal.viewWidth,
        rows: terminal.viewHeight,
      );
      if (_disposed || generation != _connectionGeneration || _disconnecting) {
        unawaited(session.close());
        return;
      }
      _session = session;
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

      if (!_silentReconnect) {
        terminal.buffer.clear();
        terminal.buffer.setCursor(0, 0);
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
          .listen(
            (chunk) => _writeTerminalOutput(_outputFilter.process(chunk)),
            onError: _handleStreamError,
          );
      _stderrSubscription = session.stderr
          .cast<List<int>>()
          .transform(const Utf8Decoder(allowMalformed: true))
          .listen(_writeTerminalOutput, onError: _handleStreamError);
      _doneSubscription = session.done.asStream().listen((_) {
        if (_status == TerminalConnectionStatus.connected &&
            !_userDisconnected &&
            !_disconnecting) {
          _setStatus(
            TerminalConnectionStatus.disconnected,
            reason: 'stream_closed',
          );
          _stopStatusPolling();
          _clearNodeStatus();
          unawaited(_resetFilesCache());
          _scheduleAutoReconnect();
          notifyListeners();
        }
      }, onError: _handleStreamError);

      if (session is RoamingTerminalSession) {
        _connectivitySubscription = connectivity?.onNetworkChanged.listen(
          (_) => _rehome(),
        );
      }

      _setStatus(
        TerminalConnectionStatus.connected,
        reason: _silentReconnect ? 'reconnect' : 'connect',
      );
      _hasLiveState = false;
      _ctrlDegraded = _aux == null;
      _warnedCtrlDegraded = false;
      _tabActionFailure = null;
      _focusSentForConnection = false;
      _cancelAutoReconnect();
      if (_ctrlDegraded && _snapshotTabs.isNotEmpty) {
        _maybeWarnCtrlDegraded();
        if (isUsingSnapshotTabs) {
          _emitStateApplied();
        }
      }
      notifyListeners();
      _startStatusPolling();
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
    _userDisconnected = true;
    _focused = false;
    _focusSentForConnection = false;
    _cancelAutoReconnect();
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
    if (!_silentReconnect && !_disposed) {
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

    // Stop reporting a live session before the awaited work, so no listener can
    // observe "connected" with the session already gone.
    _setStatus(TerminalConnectionStatus.disconnected, reason: reason);
    _notifyStatus();

    _stopStatusPolling();
    _clearNodeStatus();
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
    await _cancelQuietly(() => _connectivitySubscription?.cancel());
    _stdoutSubscription = null;
    _stderrSubscription = null;
    _doneSubscription = null;
    _connectivitySubscription = null;

    _tunnelRouteListenable?.removeListener(_handleTunnelRouteChanged);
    _tunnelRouteListenable = null;
    _tunnelRoute = null;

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
  /// a fresh connection or reconnect re-asserts focus once connected.
  void notifyFocus() {
    if (_disposed) {
      return;
    }
    final transitioned = !_focused;
    _focused = true;
    if (transitioned || !_focusSentForConnection) {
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

  void _sendFocusIfConnected() {
    final aux = _aux;
    if (_disposed || aux == null || !isConnected || _focusSentForConnection) {
      return;
    }
    _focusSentForConnection = true;
    unawaited(aux.focus().catchError((Object _) {}));
  }

  /// Called when the app moves to the background or becomes inactive.
  void handleAppPaused() {
    notifyBlur();
  }

  /// Called when the app returns to the foreground. On iOS the OS suspends
  /// sockets while backgrounded, so a session that was connected may have
  /// quietly died. If it is still alive, re-assert the pty size, clear any
  /// control-channel retry backoff, and re-assert focus when [isActive]; if it
  /// dropped, reconnect silently — keeping the on-screen buffer (the
  /// reconnect does not clear it), showing no "Connecting…"/"Disconnected"
  /// banner, and re-sending nothing the user had already typed.
  Future<void> handleAppResumed({bool isActive = true}) async {
    if (_disposed ||
        _userDisconnected ||
        _status == TerminalConnectionStatus.idle ||
        _status == TerminalConnectionStatus.connecting) {
      return;
    }
    if (_status == TerminalConnectionStatus.connected &&
        (_session?.isAlive ?? false)) {
      _aux?.resetCtrlBackoff();
      forceResize();
      if (_ctrlDegraded || !_hasLiveState) {
        unawaited(_pollState());
      }
      if (isActive) {
        notifyFocus();
      }
      return;
    }
    if (isActive) {
      _focused = true;
    }
    _cancelAutoReconnect();
    await _reconnectSilently();
    if (!_disposed &&
        !_userDisconnected &&
        _status != TerminalConnectionStatus.connected) {
      _scheduleAutoReconnect();
    }
  }

  void _cancelAutoReconnect() {
    _reconnectTimer?.cancel();
    _reconnectTimer = null;
    _reconnectAttempt = 0;
  }

  void _scheduleAutoReconnect() {
    if (_disposed || _userDisconnected || _reconnectTimer != null) {
      return;
    }
    if (_reconnectAttempt >= maxAutoReconnectAttempts) {
      terminal.write('\r\nConnection closed.\r\n');
      notifyListeners();
      return;
    }
    final shift = _reconnectAttempt.clamp(0, 10);
    final rawDelay = reconnectInitialDelay * (1 << shift);
    final delay = rawDelay > reconnectMaxDelay ? reconnectMaxDelay : rawDelay;
    _reconnectAttempt += 1;
    _reconnectTimer = Timer(delay, () => unawaited(_attemptAutoReconnect()));
  }

  Future<void> _attemptAutoReconnect() async {
    _reconnectTimer = null;
    if (_disposed ||
        _userDisconnected ||
        _status == TerminalConnectionStatus.connected ||
        _status == TerminalConnectionStatus.connecting) {
      return;
    }
    await _reconnectSilently();
    if (!_disposed &&
        !_userDisconnected &&
        _status != TerminalConnectionStatus.connected) {
      _scheduleAutoReconnect();
    }
  }

  Future<void> _reconnectSilently() async {
    if (_disposed) return;
    _silentReconnect = true;
    try {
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
      if (_disposed) {
        return;
      }
      _setStatus(TerminalConnectionStatus.disconnected, reason: 'reconnect');
      notifyListeners();
      await connect();
    } finally {
      _silentReconnect = false;
    }
  }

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

  void _writeTerminalOutput(String data) {
    terminal.write(data);
    if (_awaitingSwitchRedraw && data.isNotEmpty) {
      _clearTabSwitch(notify: true);
    }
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
    _stopStatusPolling();
    _clearNodeStatus();
    unawaited(_resetFilesCache());
    _setStatus(TerminalConnectionStatus.failed, reason: 'stream_error');
    if (_userDisconnected) {
      terminal.write('\r\n$error\r\n');
      notifyListeners();
      return;
    }
    notifyListeners();
    _scheduleAutoReconnect();
  }

  /// Begins polling the terminal state for a session that exposes
  /// [SshSessionAux]. A session without those capabilities polls nothing.
  void _startStatusPolling() {
    _stopStatusPolling();
    if (_aux == null) {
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

  void _stopStatusPolling() {
    _statusEpoch += 1;
    _resetTabMutations();
    _repollQueued = false;
    _stateTimer?.cancel();
    _cpuWarmupTimer?.cancel();
    _stateTimer = null;
    _cpuWarmupTimer = null;
    _pollingState = false;
    _statePollCount = 0;
  }

  /// Forgets every outstanding tab action, so a disconnect / reconnect starts
  /// from the node's tab list rather than a stale optimistic one.
  void _resetTabMutations() {
    _tabMutationEpoch += 1;
    _inFlightTabActions = 0;
  }

  void _clearNodeStatus() {
    _resetTabMutations();
    _clearTabSwitch(notify: false);
    _expectedBlockedTabId = null;
    _cwd = null;
    _gitBranch = null;
    _nodeStats = null;
    _muxer = '';
    _tabs = const [];
    _harnesses = const [];
    _hasLiveState = false;
    _ctrlDegraded = false;
    _warnedCtrlDegraded = false;
    _tabActionFailure = null;
    _preOptimisticTabs = null;
  }

  void _markCtrlDegraded() {
    final wasDegraded = _ctrlDegraded;
    final wasUsingSnapshot = isUsingSnapshotTabs;
    _ctrlDegraded = true;
    _maybeWarnCtrlDegraded();
    if (!wasUsingSnapshot && isUsingSnapshotTabs) {
      _emitStateApplied();
    }
    if (!wasDegraded) {
      _notifyStatus();
    }
  }

  void _maybeWarnCtrlDegraded() {
    if (_warnedCtrlDegraded || _disposed) {
      return;
    }
    if (_hasLiveState || _snapshotTabs.isNotEmpty || _muxer.isNotEmpty) {
      _warnedCtrlDegraded = true;
      terminal.write(
        '\r\n[control channel unavailable: tab controls degraded; retrying]\r\n',
      );
    }
  }

  void _reportTabActionFailure(
    TerminalTabAction action, {
    required bool ctrlUnavailable,
  }) {
    if (_disposed) {
      return;
    }
    final (phrase, verb) = switch (action) {
      TerminalTabAction.select => ('Could not switch tab', 'tab switch'),
      TerminalTabAction.newTab => ('Could not create tab', 'new tab'),
      TerminalTabAction.close => ('Could not close tab', 'close tab'),
    };
    _tabActionFailure = ctrlUnavailable
        ? '$phrase: control channel unavailable'
        : '$phrase.';
    final line = ctrlUnavailable
        ? '\r\n[$verb failed: control channel unavailable]\r\n'
        : '\r\n[$verb failed]\r\n';
    terminal.write(line);
    _notifyStatus();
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

  Future<void> _pollState() async {
    if (_disposed || !isConnected || _pollingState) {
      return;
    }
    final aux = _aux;
    if (aux == null) {
      return;
    }
    _pollingState = true;
    final epoch = _statusEpoch;
    final tabEpoch = _tabMutationEpoch;
    try {
      final state = await aux.fetchState();
      if (_disposed || !isConnected || epoch != _statusEpoch) {
        return;
      }
      if (state == null) {
        // Keep the last live snapshot (or fall back to room snapshot agents)
        // and surface degraded state rather than failing silently.
        _markCtrlDegraded();
        return;
      }
      // A snapshot taken before a tab mutation, or while a tab action is still
      // unanswered, would put the old tab list back: keep the optimistic one
      // and take everything else.
      _applyState(
        state,
        applyTabs: _inFlightTabActions == 0 && tabEpoch == _tabMutationEpoch,
      );
      _statePollCount += 1;
      // `git checkout` does not move the folder, so refresh the branch every
      // few polls as well as on a folder change.
      final current = _cwd;
      if (current != null && _statePollCount % 3 == 0) {
        unawaited(_resolveBranch(current));
      }
    } catch (_) {
      if (!_disposed && isConnected && epoch == _statusEpoch) {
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
    if (!isConnected || _aux == null) {
      return;
    }
    _reconcileTabs();
  }

  /// Re-reads the node's state to roll a refused optimistic tab mutation back.
  /// A poll already on the wire left before the mutation, so its tab list is
  /// discarded; queue a fresh one behind it instead of dropping the request.
  void _reconcileTabs() {
    if (_pollingState) {
      _repollQueued = true;
      return;
    }
    unawaited(_pollState());
  }

  /// Folds one [TermState] snapshot (a poll, or a tab action's reply) into
  /// the controller and notifies once if anything visible changed.
  ///
  /// With [applyTabs] false the snapshot's tab list is ignored and the current
  /// (optimistic) one kept: a stale poll, or the reply to a tab action that a
  /// later one has already superseded.
  void _applyState(TermState state, {bool applyTabs = true}) {
    var changed = false;
    final wasUsingSnapshot = isUsingSnapshotTabs;
    if (!_hasLiveState) {
      _hasLiveState = true;
    }
    if (_ctrlDegraded) {
      _ctrlDegraded = false;
      _warnedCtrlDegraded = false;
      changed = true;
    }
    if (_tabActionFailure != null) {
      _tabActionFailure = null;
      changed = true;
    }
    final cwd = state.cwd;
    if (cwd.isNotEmpty) {
      if (cwd != _cwd) {
        _cwd = cwd;
        _gitBranch = null;
        changed = true;
        unawaited(_resolveBranch(cwd));
        _schedulePrefetch(cwd);
      }
    } else if (_cwd != null) {
      _cwd = null;
      _gitBranch = null;
      changed = true;
    }
    // A snapshot without a stats sample keeps the last one rather than
    // blanking the meta row.
    final stats = state.stats;
    if (stats != null && stats != _nodeStats) {
      _nodeStats = stats;
      changed = true;
    }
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
      _notifyStatus();
    }
  }

  /// Whether [id] is the local placeholder of a new tab the node has not
  /// confirmed yet. It has no muxer id, so no tab action can address it.
  static bool isPendingTabId(String id) => id.startsWith(_pendingTabIdPrefix);

  /// Swaps in an optimistic tab list: shown at once, guarded from stale polls
  /// until the tab action that motivated it is answered.
  void _setOptimisticTabs(List<TerminalTab> tabs) {
    if (_inFlightTabActions == 0) {
      _preOptimisticTabs = _tabs;
    }
    _tabMutationEpoch += 1;
    _tabs = List.unmodifiable(tabs);
    _notifyStatus();
  }

  /// Focuses tab [id] on the attached muxer.
  Future<bool> selectTab(String id) async {
    if (!isConnected || isPendingTabId(id)) {
      if (_switchingTabId == id) {
        _clearTabSwitch(notify: true);
      }
      _emitTabAction(TerminalTabAction.select, id: id, ok: false);
      return false;
    }
    if (_aux == null) {
      if (_switchingTabId == id) {
        _clearTabSwitch(notify: false);
      }
      _reportTabActionFailure(TerminalTabAction.select, ctrlUnavailable: true);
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
      final preservedTitle =
          _switchingTabId == id ? _switchingTabTitle : null;
      _switchingTabId = id;
      _switchingTabTitle = _tabTitleFor(id) ?? preservedTitle;
      _awaitingSwitchRedraw = false;
      _switchRedrawTimer?.cancel();
      _switchRedrawTimer = null;
    }
    // Optimistically move the highlight so a swipe or tap feels instant; the
    // node's reply (or the next poll) is the source of truth.
    if (_tabs.any((tab) => tab.id == id)) {
      _setOptimisticTabs([
        for (final tab in _tabs) tab.copyWith(active: tab.id == id),
      ]);
    } else if (!alreadyActive) {
      _notifyStatus();
    }
    return _runTabAction(TerminalTabAction.select, id: id);
  }

  /// Opens a new tab; [workspace] scopes it to a native workspace (`herdr` /
  /// `tuios`), [cwd] sets the starting directory, and [harness] starts a coding
  /// agent in it (`claude` / `codex` / `opencode` / `pi` / `antigravity`),
  /// empty for a plain shell.
  ///
  /// A focused placeholder tab appears at once (after the last tab of its
  /// workspace/folder group) so the `[N]` count and the tab list move on the
  /// tap; the node's reply replaces it with the real tab, a refusal re-polls
  /// it away.
  Future<bool> newTab({
    String? workspace,
    String? cwd,
    String? harness,
    String? prompt,
  }) async {
    if (!isConnected) {
      _emitTabAction(TerminalTabAction.newTab, ok: false);
      return false;
    }
    if (_aux == null) {
      _reportTabActionFailure(TerminalTabAction.newTab, ctrlUnavailable: true);
      _emitTabAction(TerminalTabAction.newTab, ok: false);
      return false;
    }
    _expectedBlockedTabId = null;
    _clearTabSwitch(notify: false);
    if (_muxer.isNotEmpty) {
      final space = (workspace != null && workspace.isNotEmpty)
          ? workspace
          : (cwd ?? '');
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
    }
    return _runTabAction(
      TerminalTabAction.newTab,
      workspace: workspace,
      cwd: cwd,
      harness: harness,
      prompt: prompt,
    );
  }

  /// Closes tab [id] on the attached muxer.
  ///
  /// The row leaves the list at once — a swiped-away `Dismissible` must not
  /// survive the next frame — and focus moves to its neighbour when it was the
  /// focused tab; a refusal re-polls the tab back.
  Future<bool> closeTab(String id) async {
    if (!isConnected || isPendingTabId(id)) {
      _emitTabAction(TerminalTabAction.close, id: id, ok: false);
      return false;
    }
    if (_aux == null) {
      _reportTabActionFailure(TerminalTabAction.close, ctrlUnavailable: true);
      _emitTabAction(TerminalTabAction.close, id: id, ok: false);
      return false;
    }
    if (_expectedBlockedTabId == id) {
      _expectedBlockedTabId = null;
    }
    _clearTabSwitch(notify: false);
    final index = _tabs.indexWhere((tab) => tab.id == id);
    if (index >= 0) {
      final closed = _tabs[index];
      final remaining = [
        for (final tab in _tabs)
          if (tab.id != id) tab,
      ];
      if (closed.active && remaining.isNotEmpty) {
        final next = index < remaining.length ? index : remaining.length - 1;
        remaining[next] = remaining[next].copyWith(active: true);
      }
      _setOptimisticTabs(remaining);
    }
    return _runTabAction(TerminalTabAction.close, id: id);
  }

  /// Focuses the tab [offset] places from the active one (−1 previous, +1
  /// next), clamped to the ends: a header swipe past the last tab is a no-op.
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

  /// Runs one tab action and applies the node's updated state immediately.
  /// Returns whether the node accepted it; a refusal rolls back any optimistic
  /// mutation, surfaces a visible failure notice, and re-polls so live state
  /// reconciles when reachable.
  Future<bool> _runTabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? cwd,
    String? harness,
    String? prompt,
  }) async {
    final aux = _aux;
    if (aux == null || !isConnected) {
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
        workspace: workspace,
        cwd: cwd,
        harness: harness,
        prompt: prompt,
      );
    } catch (_) {
      state = null;
      threw = true;
    }
    if (_disposed || !isConnected || epoch != _statusEpoch) {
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
        final rollback = _preOptimisticTabs;
        _preOptimisticTabs = null;
        if (rollback != null) {
          _tabs = rollback;
        }
        _reportTabActionFailure(
          action,
          ctrlUnavailable: _ctrlDegraded || isUsingSnapshotTabs || threw,
        );
        _reconcileTabs();
      }
      _emitTabAction(action, id: id, ok: false);
      return false;
    }
    if (last) {
      _preOptimisticTabs = null;
    }
    _applyState(state, applyTabs: last);
    if (last && action == TerminalTabAction.select && _switchingTabId == id) {
      // The node accepted the switch and queued the muxer retarget; hold the
      // scrim until the target tab's redraw bytes land on stdout (or the short
      // grace timer expires for quiet/already-drawn tabs).
      _awaitingSwitchRedraw = true;
      _switchRedrawTimer?.cancel();
      _switchRedrawTimer = Timer(
        switchRedrawGrace,
        () => _clearTabSwitch(notify: true),
      );
    }
    _emitTabAction(action, id: id, ok: true);
    return true;
  }

  Future<void> _resolveBranch(String cwd) async {
    final aux = _aux;
    if (aux == null) {
      return;
    }
    final epoch = _statusEpoch;
    String? branch;
    try {
      final result = await aux.exec(gitCmd(cwd, 'rev-parse --abbrev-ref HEAD'));
      if (result.exitCode == 0) {
        final name = result.stdout.trim();
        if (name.isNotEmpty) {
          final head = name.split('\n').first.trim();
          branch = head == 'HEAD' ? await _detachedHead(aux, cwd) : head;
        }
      }
    } catch (_) {
      // git missing or the folder is not a repository: no branch.
      branch = null;
    }
    if (_disposed || !isConnected || epoch != _statusEpoch || cwd != _cwd) {
      return;
    }
    _setGitBranch(branch);
  }

  /// A detached HEAD's short commit id, or the literal `HEAD` when git cannot
  /// resolve one.
  Future<String?> _detachedHead(SshSessionAux aux, String cwd) async {
    try {
      final result = await aux.exec(gitCmd(cwd, 'rev-parse --short HEAD'));
      if (result.exitCode == 0) {
        final sha = result.stdout.trim();
        if (sha.isNotEmpty) {
          return sha.split('\n').first.trim();
        }
      }
    } catch (_) {
      // Fall through to the literal label.
    }
    return 'HEAD';
  }

  void _setGitBranch(String? branch) {
    if (branch == _gitBranch) {
      return;
    }
    _gitBranch = branch;
    _notifyStatus();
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
    _emit('status', {
      'from': prev.name,
      'to': next.name,
      'reason': reason,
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

  void _emitTabAction(
    TerminalTabAction action, {
    String? id,
    required bool ok,
  }) {
    _emit('tab_action', {
      'action': action.wireName,
      'id': id,
      'ok': ok,
      'active_after': activeTab?.id,
      'count_after': tabs.length,
    });
  }

  void _emitStateApplied() {
    _emit('state_applied', {
      'muxer': _muxer,
      'tab_count': tabs.length,
      'active_tab': activeTab?.id,
      'source': isUsingSnapshotTabs ? 'room_fallback' : 'ctrl',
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
    notifyListeners();
  }

  void _fail(String message) {
    if (_disposed) {
      return;
    }
    _clearTabSwitch(notify: false);
    _setStatus(TerminalConnectionStatus.failed, reason: 'failure');
    if (!_silentReconnect) {
      terminal.write('\r\n$message\r\n');
    }
    notifyListeners();
  }

  @override
  void dispose() {
    _disposed = true;
    _cancelAutoReconnect();
    _connectionGeneration += 1;
    _stopStatusPolling();
    _clearNodeStatus();
    unawaited(_resetFilesCache());
    _tunnelRouteListenable?.removeListener(_handleTunnelRouteChanged);
    _tunnelRouteListenable = null;
    _resizeTimer?.cancel();
    unawaited(_stdoutSubscription?.cancel());
    unawaited(_stderrSubscription?.cancel());
    unawaited(_doneSubscription?.cancel());
    unawaited(_connectivitySubscription?.cancel());
    final session = _session;
    _session = null;
    if (session != null) {
      unawaited(session.close());
    }
    keyboard.dispose();
    super.dispose();
  }
}
