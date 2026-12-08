import 'dart:async';

import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';

/// Tracks whether the terminal currently has user/app focus and coordinates
/// best-effort `{"op":"focus"}` / `{"op":"blur"}` RPCs over `tunn.ctrl:0`
/// without spamming redundant calls within a single connection.
class TerminalSessionFocusTracker {
  TerminalSessionFocusTracker({
    required this._isDisposed,
    required this._isConnected,
    required this._getAux,
  });

  final bool Function() _isDisposed;
  final bool Function() _isConnected;
  final SshSessionAux? Function() _getAux;

  bool _focused = false;
  bool _focusSentForConnection = false;

  bool get isFocused => _focused;

  /// Signals that this terminal gained user/app focus and sends best-effort
  /// `{"op":"focus"}` over `tunn.ctrl:0`. Passing [force] true re-sends
  /// `focus` even when already focused.
  void notifyFocus({bool force = false}) {
    if (_isDisposed()) {
      return;
    }
    final transitioned = !_focused;
    _focused = true;
    if (force) {
      sendFocusIfConnected(force: true);
    } else if (transitioned || !_focusSentForConnection) {
      sendFocusIfConnected();
    }
  }

  /// Signals that this terminal lost focus and sends best-effort
  /// `{"op":"blur"}` over `tunn.ctrl:0` on a true -> false transition.
  void notifyBlur() {
    if (_isDisposed() || !_focused) {
      return;
    }
    _focused = false;
    final aux = _getAux();
    if (aux == null || !_isConnected()) {
      _focusSentForConnection = false;
      return;
    }
    _focusSentForConnection = false;
    unawaited(aux.blur().catchError((Object _) {}));
  }

  void sendFocusIfConnected({bool force = false}) {
    final aux = _getAux();
    if (_isDisposed() ||
        aux == null ||
        !_isConnected() ||
        (!force && _focusSentForConnection)) {
      return;
    }
    _focusSentForConnection = true;
    unawaited(aux.focus().catchError((Object _) {}));
  }

  void onConnected() {
    _focusSentForConnection = false;
  }

  void onDisconnected() {
    _focusSentForConnection = false;
  }

  void onUserDisconnect() {
    _focused = false;
    _focusSentForConnection = false;
  }

  void prepareForResumeReconnect() {
    _focused = true;
  }
}
