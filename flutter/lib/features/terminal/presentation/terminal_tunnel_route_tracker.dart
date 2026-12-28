import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';

/// Tracks the embedded dial bridge's live [TunnelRoute], manages the
/// grace-delayed [linkReconnectNoticeVisible] notice state, and enforces the
/// foreground-only resume hard-timeout while a session is connected with its
/// underlying resume link detached.
class TerminalTunnelRouteTracker {
  TerminalTunnelRouteTracker({
    required this.noticeDelay,
    this.hardTimeout,
    required this._isDisposed,
    required this._isConnected,
    required this._onNotifyStatus,
    required this._emitEvent,
    required this._onLinkRestored,
    this._onHardTimeout,
    this._onRouteRttChanged,
  });

  final Duration noticeDelay;
  final Duration? hardTimeout;
  final bool Function() _isDisposed;
  final bool Function() _isConnected;
  final VoidCallback _onNotifyStatus;
  final void Function(String kind, Map<String, Object?> fields) _emitEvent;
  final VoidCallback _onLinkRestored;
  final VoidCallback? _onHardTimeout;
  final void Function(Duration? rtt)? _onRouteRttChanged;

  ValueListenable<TunnelRoute?>? _listenable;
  TunnelRoute? _route;
  bool _linkReconnectNoticeVisible = false;
  Timer? _linkReconnectTimer;
  bool _appPaused = false;
  Timer? _hardTimeoutTimer;
  bool _hardTimeoutFiredForCurrentLinkDown = false;

  TunnelRoute? get tunnelRoute => _route;

  bool get linkReconnectNoticeVisible => _linkReconnectNoticeVisible;

  void attach(SshTerminalSession session) {
    _listenable?.removeListener(_handleTunnelRouteChanged);
    _listenable = session.tunnelRoute;
    final nextRoute = _listenable?.value;
    if (nextRoute != _route) {
      _route = nextRoute;
      _onRouteRttChanged?.call(nextRoute?.rtt);
      if (nextRoute != null) {
        _emitLink(nextRoute);
      }
    }
    _hardTimeoutFiredForCurrentLinkDown = false;
    _cancelHardTimeout();
    _listenable?.addListener(_handleTunnelRouteChanged);
    syncNotice();
  }

  void detach() {
    _listenable?.removeListener(_handleTunnelRouteChanged);
    _listenable = null;
    _route = null;
    _onRouteRttChanged?.call(null);
    syncNotice();
  }

  /// Pauses/cancels any running foreground resume hard-timeout timer while the
  /// app is inactive or backgrounded so suspended sessions preserve Go's
  /// background `GraceTTL`.
  void onAppPaused() {
    _appPaused = true;
    _cancelHardTimeout();
  }

  /// Marks the app foregrounded again and starts a fresh resume hard-timeout
  /// countdown if the session is still connected with `linkDown == true`.
  void onAppResumed() {
    _appPaused = false;
    _syncHardTimeout();
  }

  void syncNotice() {
    _syncHardTimeout();
    final shouldShow =
        !_isDisposed() && _isConnected() && (_route?.linkDown ?? false);
    if (!shouldShow) {
      _linkReconnectTimer?.cancel();
      _linkReconnectTimer = null;
      _linkReconnectNoticeVisible = false;
      return;
    }
    if (noticeDelay <= Duration.zero) {
      _linkReconnectTimer?.cancel();
      _linkReconnectTimer = null;
      _linkReconnectNoticeVisible = true;
      return;
    }
    if (_linkReconnectNoticeVisible || _linkReconnectTimer != null) {
      return;
    }
    _linkReconnectTimer = Timer(noticeDelay, () {
      _linkReconnectTimer = null;
      if (_isDisposed() || !_isConnected() || !(_route?.linkDown ?? false)) {
        return;
      }
      _linkReconnectNoticeVisible = true;
      _onNotifyStatus();
    });
  }

  void _cancelHardTimeout() {
    _hardTimeoutTimer?.cancel();
    _hardTimeoutTimer = null;
  }

  void _syncHardTimeout() {
    final linkDown = _route?.linkDown ?? false;
    if (!linkDown) {
      _hardTimeoutFiredForCurrentLinkDown = false;
      _cancelHardTimeout();
      return;
    }
    final timeout = hardTimeout;
    final shouldRun =
        !_isDisposed() &&
        _isConnected() &&
        !_appPaused &&
        timeout != null &&
        _onHardTimeout != null &&
        !_hardTimeoutFiredForCurrentLinkDown;
    if (!shouldRun) {
      _cancelHardTimeout();
      return;
    }
    if (_hardTimeoutTimer != null) {
      return;
    }
    _hardTimeoutTimer = Timer(
      timeout <= Duration.zero ? Duration.zero : timeout,
      _fireHardTimeout,
    );
  }

  void _fireHardTimeout() {
    _hardTimeoutTimer = null;
    if (_isDisposed() ||
        !_isConnected() ||
        _appPaused ||
        !(_route?.linkDown ?? false) ||
        _hardTimeoutFiredForCurrentLinkDown) {
      return;
    }
    _hardTimeoutFiredForCurrentLinkDown = true;
    _onHardTimeout?.call();
  }

  void _emitLink(TunnelRoute route) {
    final rttMs = route.rtt.inMilliseconds;
    _emitEvent('link', {
      'route': route.kind,
      if (route.amp) 'amp': true,
      'rtt_ms': rttMs > 0 ? rttMs : null,
      'down': route.linkDown,
    });
  }

  /// Repaints the header when the engine's live route changes (a background
  /// upgrade moves the session off the relay without any session event).
  void _handleTunnelRouteChanged() {
    final next = _listenable?.value;
    if (next == _route) {
      return;
    }
    final wasLinkDown = _route?.linkDown ?? false;
    final prevKind = _route?.kind;
    _route = next;
    _onRouteRttChanged?.call(next?.rtt);
    if (next != null) {
      _emitLink(next);
    }
    syncNotice();
    if (next != null &&
        !next.linkDown &&
        _isConnected() &&
        (wasLinkDown || (prevKind != null && next.kind != prevKind))) {
      _onLinkRestored();
    }
    _onNotifyStatus();
  }

  void dispose() {
    _listenable?.removeListener(_handleTunnelRouteChanged);
    _listenable = null;
    _linkReconnectTimer?.cancel();
    _linkReconnectTimer = null;
    _linkReconnectNoticeVisible = false;
    _cancelHardTimeout();
    _hardTimeoutFiredForCurrentLinkDown = false;
  }
}
