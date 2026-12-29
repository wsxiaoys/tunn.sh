import 'dart:async';
import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/terminal/domain/roaming_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/terminal_connection_status.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_ctrl_coordinator.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_reconnect_coordinator.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_focus_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_io_bridge.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tunnel_route_tracker.dart';
import 'package:vt/vt.dart';

typedef _DetachedTransportSession = ({
  StreamSubscription<String>? stdoutSub,
  StreamSubscription<String>? stderrSub,
  StreamSubscription<void>? doneSub,
  SshTerminalSession? session,
});

/// Owns the live [SshTerminalSession] handle, stdout/stderr/done stream
/// subscriptions, connection/disconnection lifecycle, roaming rehome, stream
/// error teardown, and debounced files-cache prefetching.
class TerminalSessionTransport {
  TerminalSessionTransport({
    required this._host,
    required this.repository,
    required this.prefetchDebounce,
    required this.keyboard,
    required this.terminal,
    required this.latencyTracker,
    required this._ctrl,
    required this._focus,
    required this._routeTracker,
    required this._io,
    required this._getReconnect,
    required this._getFilesCache,
    required this._getStatus,
    required this._setStatus,
    required this._isDisposed,
    required this._notifyStatus,
    required this._onFail,
    required this._getLatencyTab,
    required this._onLastTabClosed,
  });

  RoomTarget _host;
  RoomTarget get host => _host;

  void updateHost(RoomTarget host) {
    _host = host;
  }
  final SshTerminalRepository repository;
  final Duration prefetchDebounce;
  final TerminalKeyboardController keyboard;
  final VtTerminal terminal;
  final ResumeLatencyTracker? latencyTracker;

  final TerminalCtrlCoordinator _ctrl;
  final TerminalSessionFocusTracker _focus;
  final TerminalTunnelRouteTracker _routeTracker;
  final TerminalSessionIoBridge _io;
  final TerminalReconnectCoordinator Function() _getReconnect;
  final TerminalFilesCache Function() _getFilesCache;
  final TerminalConnectionStatus Function() _getStatus;
  final void Function(TerminalConnectionStatus next, {String? reason})
  _setStatus;
  final bool Function() _isDisposed;
  final VoidCallback _notifyStatus;
  final void Function(String message) _onFail;
  final String? Function() _getLatencyTab;
  final VoidCallback _onLastTabClosed;

  SshTerminalSession? _session;
  StreamSubscription<String>? _stdoutSubscription;
  StreamSubscription<String>? _stderrSubscription;
  StreamSubscription<void>? _doneSubscription;
  Timer? _prefetchTimer;
  bool _disconnecting = false;
  int _connectionGeneration = 0;
  Future<void>? _inFlightConnect;
  bool _firstStdoutRecordedForConnection = false;
  Stopwatch? _sinceConnectedStopwatch;

  SshTerminalSession? get session => _session;

  bool get isDisconnecting => _disconnecting;

  bool get isSessionAlive => _session?.isAlive ?? false;

  /// The auxiliary capabilities of the active session, when it exposes any.
  SshSessionAux? get aux {
    final active = _session;
    return active is SshSessionAux ? active as SshSessionAux : null;
  }

  Future<void> connect({
    bool forceKeepSize = false,
    bool awaitInFlight = false,
  }) {
    final status = _getStatus();
    if (status == TerminalConnectionStatus.connecting) {
      if (awaitInFlight && _inFlightConnect != null) {
        return _inFlightConnect!;
      }
      return Future<void>.value();
    }
    if (status == TerminalConnectionStatus.connected ||
        _disconnecting ||
        _isDisposed()) {
      return Future<void>.value();
    }
    late final Future<void> future;
    future = _runConnect(forceKeepSize: forceKeepSize).whenComplete(() {
      if (identical(_inFlightConnect, future)) {
        _inFlightConnect = null;
      }
    });
    _inFlightConnect = future;
    return future;
  }

  Future<void> _runConnect({required bool forceKeepSize}) async {

    final reconnect = _getReconnect();
    reconnect.onManualConnectStart();

    final generation = ++_connectionGeneration;
    final silentReconnect = reconnect.isSilentReconnect;
    final rawSwitchingTab = _ctrl.switchingTabId;
    final explicitSwitchingTab =
        rawSwitchingTab != null &&
            !TerminalCtrlCoordinator.isPendingTabId(rawSwitchingTab)
        ? rawSwitchingTab
        : null;
    final requestedInitialTab =
        explicitSwitchingTab ?? _ctrl.lastKnownActiveTabId;
    final connectStopwatch = Stopwatch()..start();
    _io.resetForConnect();
    _setStatus(
      TerminalConnectionStatus.connecting,
      reason: silentReconnect ? 'reconnect' : 'connect',
    );
    if (!silentReconnect) {
      _io.writeTerminal('Connecting to ${host.endpoint}...\r\n');
    }
    _notifyStatus();

    try {
      final session = await repository.connect(
        host,
        columns: _io.connectColumns,
        rows: _io.connectRows,
        initialTabId: requestedInitialTab,
        keepSize: forceKeepSize || !_io.autoResize,
      );
      if (_isDisposed() ||
          generation != _connectionGeneration ||
          _disconnecting) {
        unawaited(_cancelQuietly(session.close));
        return;
      }
      if (_session != null ||
          _stdoutSubscription != null ||
          _stderrSubscription != null ||
          _doneSubscription != null) {
        unawaited(_closeDetached(_detachActiveSession()));
      }
      connectStopwatch.stop();
      _session = session;
      _firstStdoutRecordedForConnection = false;
      _sinceConnectedStopwatch = Stopwatch()..start();
      _routeTracker.attach(session);
      _io.onSessionConnected(session, silentReconnect: silentReconnect);

      _stdoutSubscription = session.stdout
          .cast<List<int>>()
          .transform(const Utf8Decoder(allowMalformed: true))
          .listen(_io.handleStdout, onError: handleStreamError);
      _stderrSubscription = session.stderr
          .cast<List<int>>()
          .transform(const Utf8Decoder(allowMalformed: true))
          .listen(_io.writeTerminalOutput, onError: handleStreamError);
      _doneSubscription = session.done.asStream().listen((_) {
        if (_isDisposed() ||
            _getStatus() != TerminalConnectionStatus.connected ||
            _disconnecting) {
          return;
        }
        if (!_ctrl.isClosingLastTab && reconnect.userDisconnected) {
          return;
        }
        if (_teardownPassiveDrop(
          status: TerminalConnectionStatus.disconnected,
          reason: 'stream_closed',
        )) {
          return;
        }
        _notifyStatus();
      }, onError: handleStreamError);

      _setStatus(
        TerminalConnectionStatus.connected,
        reason: silentReconnect ? 'reconnect' : 'connect',
      );
      _focus.onConnected();
      reconnect.onConnected();
      _ctrl.prepareForConnected();
      final initialTabAccepted =
          requestedInitialTab != null &&
          session is InitialTabAwareSession &&
          (session as InitialTabAwareSession).initialTabAccepted;
      if (explicitSwitchingTab != null) {
        if (initialTabAccepted) {
          _ctrl.armInitialTabRedraw(explicitSwitchingTab);
        } else {
          _ctrl.onReconnectWithoutInitialTab(explicitSwitchingTab);
        }
      }
      latencyTracker?.markSshConnectDone(
        host: host.name,
        connectMs: connectStopwatch.elapsedMilliseconds,
        silentReconnect: silentReconnect,
        initialTabId: requestedInitialTab,
        initialTabAccepted: initialTabAccepted,
        route: _routeTracker.tunnelRoute?.kind,
      );
      _notifyStatus();
      _ctrl.startPolling();
      if (_focus.isFocused) {
        _focus.sendFocusIfConnected();
      }
    } on AppFailure catch (failure) {
      if (_isDisposed() || generation != _connectionGeneration) {
        return;
      }
      _onFail(failure.toString());
    } catch (error) {
      if (_isDisposed() || generation != _connectionGeneration) {
        return;
      }
      _onFail('Connection failed: $error');
    }
  }

  Future<void> disconnect({
    bool quiet = false,
    String reason = 'user_disconnect',
  }) async {
    final reconnect = _getReconnect();
    reconnect.onUserDisconnect();
    _io.disarmSilentReconnectReset();
    _focus.onUserDisconnect();
    final status = _getStatus();
    if (_disconnecting ||
        status == TerminalConnectionStatus.disconnected ||
        status == TerminalConnectionStatus.idle) {
      return;
    }
    _disconnecting = true;
    await closeSession(reason: reason);
    if (_isDisposed()) {
      _disconnecting = false;
      return;
    }
    keyboard.clearModifiers();
    _setStatus(TerminalConnectionStatus.disconnected, reason: reason);
    if (!quiet && !reconnect.isSilentReconnect && !_isDisposed()) {
      _io.writeTerminal('\r\nDisconnected.\r\n');
      _notifyStatus();
    }
    _disconnecting = false;
  }

  Future<void> closeSessionForReconnect({String reason = 'reconnect'}) async {
    _disconnecting = true;
    try {
      await closeSession(reason: reason);
    } finally {
      // Unconditional: a throw from the teardown must not leave
      // _disconnecting latched. connect() and disconnect() both early-return
      // on it, so a stuck flag wedges the session permanently — the Reconnect
      // button could never clear it and only "end session" would escape.
      _disconnecting = false;
    }
  }

  /// Cancels every session subscription and tears down the live session,
  /// leaving the controller ready for a fresh [connect]. Shared by
  /// [disconnect] and the silent foreground-resume reconnect.
  ///
  /// It is exception-safe and reports the teardown first: a slow or throwing
  /// close must neither leave the controller advertising a live session (a
  /// `connected` status with a null `_session` silently swallows input) nor
  /// abort half-way and strand its caller.
  Future<void> closeSession({String? reason}) async {
    final reconnect = _getReconnect();
    _connectionGeneration += 1;
    final detached = _detachActiveSession();

    // Stop reporting a live session before the awaited work, so no listener can
    // observe "connected" with the session already gone.
    _setStatus(TerminalConnectionStatus.disconnected, reason: reason);
    _ctrl.stopPolling();
    _ctrl.clearStatus(
      preservePendingNavigation:
          reason == 'reconnect' && reconnect.isSilentReconnect,
    );
    _notifyStatus();

    await _cancelQuietly(resetFilesCache);
    await _closeDetached(detached);
  }

  /// Synchronously detaches the active session, its stream subscriptions,
  /// route listener, focus connection state, and pending resize/reset timers,
  /// returning the captured handles for asynchronous cancellation and closure.
  _DetachedTransportSession _detachActiveSession() {
    _focus.onDisconnected();
    _io.releaseResizeHold();
    _io.disarmSilentReconnectReset();
    _io.cancelPendingResize();
    _firstStdoutRecordedForConnection = false;
    _sinceConnectedStopwatch = null;
    _routeTracker.detach();
    final detached = (
      stdoutSub: _stdoutSubscription,
      stderrSub: _stderrSubscription,
      doneSub: _doneSubscription,
      session: _session,
    );
    _stdoutSubscription = null;
    _stderrSubscription = null;
    _doneSubscription = null;
    _session = null;
    return detached;
  }

  Future<void> _closeDetached(_DetachedTransportSession detached) async {
    await _cancelQuietly(() => detached.stdoutSub?.cancel());
    await _cancelQuietly(() => detached.stderrSub?.cancel());
    await _cancelQuietly(() => detached.doneSub?.cancel());
    await _cancelQuietly(() => detached.session?.close());
  }

  /// Awaits one teardown step, swallowing a failure: a subscription that
  /// refuses to cancel must not leave the session half-closed.
  Future<void> _cancelQuietly(Future<void>? Function() cancel) async {
    try {
      final future = cancel();
      if (future != null) {
        await future;
      }
    } on Object {
      // Best-effort: the session is being discarded either way.
    }
  }

  void recordFirstStdoutIfNeeded() {
    if (_firstStdoutRecordedForConnection) {
      return;
    }
    _firstStdoutRecordedForConnection = true;
    latencyTracker?.markFirstStdout(
      host: host.name,
      tab: _getLatencyTab(),
      sinceConnectMs: _sinceConnectedStopwatch?.elapsedMilliseconds ?? 0,
    );
  }

  void rehome() {
    final session = _session;
    if (session is! RoamingTerminalSession ||
        _getStatus() != TerminalConnectionStatus.connected) {
      return;
    }
    final roaming = session as RoamingTerminalSession;
    unawaited(roaming.rehome().catchError(handleStreamError));
  }

  bool _teardownPassiveDrop({
    required TerminalConnectionStatus status,
    required String reason,
  }) {
    final closingLastTab = _ctrl.isClosingLastTab;
    final detached = _detachActiveSession();
    _ctrl.stopPolling();
    _ctrl.clearStatus();
    unawaited(_cancelQuietly(resetFilesCache));
    if (closingLastTab) {
      _getReconnect().onUserDisconnect();
      _setStatus(
        TerminalConnectionStatus.disconnected,
        reason: 'last_tab_closed',
      );
      unawaited(_closeDetached(detached));
      _onLastTabClosed();
      return true;
    }
    _setStatus(status, reason: reason);
    unawaited(_closeDetached(detached));
    return false;
  }

  void handleStreamError(Object error, [StackTrace? stackTrace]) {
    if (_isDisposed() || _getStatus() != TerminalConnectionStatus.connected) {
      return;
    }
    if (_teardownPassiveDrop(
      status: TerminalConnectionStatus.failed,
      reason: 'stream_error',
    )) {
      return;
    }
    final reconnect = _getReconnect();
    if (reconnect.userDisconnected) {
      _io.writeTerminal('\r\n$error\r\n');
      _notifyStatus();
      return;
    }
    _notifyStatus();
    reconnect.scheduleAutoReconnect();
  }

  /// Debounces a files prefetch for a new [cwd], so a shell that walks through
  /// folders warms only the folder it settles on.
  void schedulePrefetch(String cwd) {
    _prefetchTimer?.cancel();
    _prefetchTimer = Timer(prefetchDebounce, () {
      _prefetchTimer = null;
      if (_isDisposed() || _getStatus() != TerminalConnectionStatus.connected) {
        return;
      }
      unawaited(_getFilesCache().prefetch(cwd));
    });
  }

  /// Cancels the pending prefetch and drops the shared SFTP session and every
  /// cached answer; the next connection starts clean.
  Future<void> resetFilesCache() async {
    _prefetchTimer?.cancel();
    _prefetchTimer = null;
    await _getFilesCache().reset();
  }

  void dispose() {
    _connectionGeneration += 1;
    final detached = _detachActiveSession();
    unawaited(_cancelQuietly(resetFilesCache));
    unawaited(_closeDetached(detached));
  }
}
