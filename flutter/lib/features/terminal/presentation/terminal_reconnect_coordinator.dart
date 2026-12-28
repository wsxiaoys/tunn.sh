import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

/// Owns the terminal's automatic reconnect state machine, exponential backoff,
/// and foreground/background lifecycle transitions.
///
/// Network-change probing is owned solely by `AppResumeCoordinator` (which
/// resets the relay pool and calls `dial.probe(0)` once across all sessions).
class TerminalReconnectCoordinator {
  TerminalReconnectCoordinator({
    required this.initialDelay,
    required this.maxDelay,
    required this.maxAttempts,
    required this._getStatus,
    required this._isSessionAlive,
    required this._closeSessionForReconnect,
    required this._markReconnectDisconnected,
    required this._connect,
    required this._writeTerminal,
    required this._onNotifyListeners,
    required this._onAppPaused,
    required this._onResumeAliveSession,
    required this._onPrepareResumeReconnect,
    Future<void> Function()? resetRelay,
  }) : _resetRelay = resetRelay;

  final Duration initialDelay;
  final Duration maxDelay;
  final int maxAttempts;

  final TerminalConnectionStatus Function() _getStatus;
  final bool Function() _isSessionAlive;
  final Future<void> Function() _closeSessionForReconnect;
  final void Function() _markReconnectDisconnected;
  final Future<void> Function() _connect;
  final void Function(String) _writeTerminal;
  final VoidCallback _onNotifyListeners;
  final VoidCallback _onAppPaused;
  final void Function({required bool isActive}) _onResumeAliveSession;
  final VoidCallback _onPrepareResumeReconnect;
  final Future<void> Function()? _resetRelay;

  Timer? _reconnectTimer;
  int _reconnectAttempt = 0;
  bool _userDisconnected = false;
  bool _silentReconnect = false;
  int _silentReconnectGeneration = 0;
  Future<void>? _silentReconnectFuture;
  bool _disposed = false;

  /// Whether an automatic or foreground-resume reconnect is in flight or
  /// pending.
  bool get isReconnecting =>
      _silentReconnect ||
      _silentReconnectFuture != null ||
      _reconnectTimer != null;

  /// Whether the current connect/teardown cycle is a silent reconnect.
  bool get isSilentReconnect => _silentReconnect;

  /// Whether the user explicitly requested a disconnect.
  bool get userDisconnected => _userDisconnected;

  /// Number of automatic reconnect attempts scheduled since the last reset.
  int get reconnectAttempt => _reconnectAttempt;

  /// Clears user-disconnected state and pending backoff before a manual
  /// connect attempt.
  void onManualConnectStart() {
    if (_silentReconnect) {
      return;
    }
    _userDisconnected = false;
    cancelAutoReconnect();
  }

  /// Resets auto-reconnect state after a session connects successfully.
  void onConnected() {
    cancelAutoReconnect();
  }

  /// Records an explicit user disconnect and stops any pending reconnect.
  void onUserDisconnect() {
    _userDisconnected = true;
    _silentReconnectGeneration += 1;
    cancelAutoReconnect();
  }

  /// Clears a prior user-disconnected flag (for example when an optimistic
  /// last-tab close is rolled back by the node) so automatic reconnect is
  /// re-enabled for future unexpected drops.
  void clearUserDisconnect() {
    _userDisconnected = false;
  }

  /// Called when the app moves to the background or becomes inactive.
  void handleAppPaused() {
    _onAppPaused();
  }

  /// Called when the app returns to the foreground. If the session is still
  /// alive, resumes it in place; otherwise reconnects silently and falls back
  /// to automatic backoff if that attempt does not succeed.
  Future<void> handleAppResumed({bool isActive = true}) async {
    final inFlight = _silentReconnectFuture;
    if (inFlight != null) {
      if (!_disposed && !_userDisconnected && isActive) {
        _onPrepareResumeReconnect();
      }
      await inFlight;
      return;
    }
    final status = _getStatus();
    if (_disposed ||
        _userDisconnected ||
        status == TerminalConnectionStatus.idle ||
        status == TerminalConnectionStatus.connecting) {
      return;
    }
    if (status == TerminalConnectionStatus.connected && _isSessionAlive()) {
      _onResumeAliveSession(isActive: isActive);
      return;
    }
    if (!isActive && status != TerminalConnectionStatus.connected) {
      return;
    }
    if (isActive) {
      _onPrepareResumeReconnect();
    }
    cancelAutoReconnect();
    await _reconnectSilently();
    if (!_disposed &&
        !_userDisconnected &&
        _getStatus() != TerminalConnectionStatus.connected) {
      scheduleAutoReconnect();
    }
  }

  /// Handles a foreground resume hard-timeout when the underlying roaming
  /// transport stays detached (`linkDown`) past the foreground budget.
  ///
  /// Tears down the wedged session cleanly, runs best-effort [_resetRelay],
  /// and attempts one fresh [_connect]. If that connect fails, settles without
  /// starting exponential-backoff auto-reconnect so `TerminalDisconnectedOverlay`
  /// immediately offers the manual Reconnect button.
  Future<void> handleResumeHardTimeout() async {
    final inFlight = _silentReconnectFuture;
    if (inFlight != null) {
      await inFlight;
      return;
    }
    if (_disposed ||
        _userDisconnected ||
        _getStatus() != TerminalConnectionStatus.connected) {
      return;
    }
    cancelAutoReconnect();
    await _reconnectSilently(beforeConnect: _resetRelay);
    if (!_disposed) {
      _onNotifyListeners();
    }
  }

  /// Cancels any pending automatic reconnect timer and resets attempt count.
  void cancelAutoReconnect() {
    _reconnectTimer?.cancel();
    _reconnectTimer = null;
    _reconnectAttempt = 0;
  }

  /// Schedules the next exponential-backoff reconnect attempt, or reports
  /// `Connection closed.` once [maxAttempts] have been exhausted.
  void scheduleAutoReconnect() {
    if (_disposed || _userDisconnected || _reconnectTimer != null) {
      return;
    }
    if (_reconnectAttempt >= maxAttempts) {
      _writeTerminal('\r\nConnection closed.\r\n');
      _onNotifyListeners();
      return;
    }
    final shift = _reconnectAttempt.clamp(0, 10);
    final rawDelay = initialDelay * (1 << shift);
    final delay = rawDelay > maxDelay ? maxDelay : rawDelay;
    _reconnectAttempt += 1;
    _reconnectTimer = Timer(delay, () => unawaited(_attemptAutoReconnect()));
  }

  Future<void> _attemptAutoReconnect() async {
    _reconnectTimer = null;
    final status = _getStatus();
    if (_disposed ||
        _userDisconnected ||
        status == TerminalConnectionStatus.connected ||
        status == TerminalConnectionStatus.connecting) {
      return;
    }
    await _reconnectSilently();
    if (!_disposed &&
        !_userDisconnected &&
        _getStatus() != TerminalConnectionStatus.connected) {
      scheduleAutoReconnect();
    }
  }

  Future<void> _reconnectSilently({
    Future<void> Function()? beforeConnect,
  }) {
    if (_disposed) {
      return Future<void>.value();
    }
    final existing = _silentReconnectFuture;
    if (existing != null) {
      return existing;
    }
    final completer = Completer<void>();
    final future = completer.future;
    _silentReconnectFuture = future;
    unawaited(
      _runReconnectSilently(beforeConnect: beforeConnect).then<void>(
        (_) {
          if (identical(_silentReconnectFuture, future)) {
            _silentReconnectFuture = null;
          }
          if (!completer.isCompleted) {
            completer.complete();
          }
        },
        onError: (Object error, StackTrace stackTrace) {
          if (identical(_silentReconnectFuture, future)) {
            _silentReconnectFuture = null;
          }
          if (!completer.isCompleted) {
            completer.completeError(error, stackTrace);
          }
        },
      ),
    );
    return future;
  }

  Future<void> _runReconnectSilently({
    Future<void> Function()? beforeConnect,
  }) async {
    final generation = _silentReconnectGeneration;
    _silentReconnect = true;
    try {
      await _closeSessionForReconnect();
      if (_disposed ||
          _userDisconnected ||
          generation != _silentReconnectGeneration) {
        return;
      }
      if (beforeConnect != null) {
        await beforeConnect();
        if (_disposed ||
            _userDisconnected ||
            generation != _silentReconnectGeneration) {
          return;
        }
      }
      _markReconnectDisconnected();
      await _connect();
    } finally {
      _silentReconnect = false;
    }
  }

  void dispose() {
    _disposed = true;
    cancelAutoReconnect();
  }
}
