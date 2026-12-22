import 'dart:async';

import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

/// Coordinates the live `info --json --watch` subscription for the active room:
/// target diffing, stream subscription lifecycle, exponential-backoff reconnect
/// on stream end, and pause/resume when foreground/lock/demo state changes.
class RoomWatchCoordinator {
  RoomWatchCoordinator({
    required this._roomController,
    required this._canWatch,
    this._source,
    this._relayHostKey = '',
    this._baseDelay = const Duration(seconds: 1),
    this._maxDelay = const Duration(seconds: 30),
  });

  RoomController _roomController;
  final bool Function() _canWatch;
  RoomWatchSource? _source;
  String _relayHostKey;
  final Duration _baseDelay;
  final Duration _maxDelay;

  RoomWatchHandle? _watchHandle;
  StreamSubscription<String>? _watchSubscription;
  RoomWatchSource? _watchedSource;
  RelayConfig? _watchedRelay;
  String? _watchedIdentityKey;
  String? _watchedRelayHostKey;
  Timer? _watchReconnectTimer;
  int _watchReconnectAttempt = 0;
  bool _disposed = false;

  /// Updates dependencies when the owning shell rebuilds with new instances.
  void update({
    required RoomController roomController,
    RoomWatchSource? source,
    String relayHostKey = '',
  }) {
    _roomController = roomController;
    _source = source;
    _relayHostKey = relayHostKey;
  }

  /// Whether a live watch subscription is currently active.
  bool get isWatching => _watchHandle != null;

  /// Whether a reconnect backoff timer is currently scheduled.
  bool get isReconnectPending => _watchReconnectTimer != null;

  bool get _shouldWatch {
    if (_disposed || _source == null || !_canWatch()) {
      return false;
    }
    return _roomController.room != null &&
        _roomController.identity != null &&
        _roomController.status != RoomStatus.needsSetup &&
        _roomController.status != RoomStatus.loading;
  }

  String get _effectiveRelayHostKey => _relayHostKey.isNotEmpty
      ? _relayHostKey
      : _roomController.relay.hostKey;

  /// Keeps the `info --json --watch` stream subscribed whenever the app is
  /// eligible to watch and tears it down otherwise.
  void sync({bool resetBackoff = true, bool allowBypassBackoff = true}) {
    if (!_shouldWatch) {
      stop();
      return;
    }
    final source = _source!;
    final relay = _roomController.relay;
    final identity = _roomController.identity!;
    final idKey = identity.publicKeyOpenSsh;
    final relayHostKey = _effectiveRelayHostKey;
    final sameTarget =
        identical(_watchedSource, source) &&
        _watchedRelay == relay &&
        _watchedIdentityKey == idKey &&
        _watchedRelayHostKey == relayHostKey;
    if (_watchHandle != null && sameTarget) {
      return;
    }
    if (_watchReconnectTimer != null && !allowBypassBackoff && sameTarget) {
      return;
    }
    stop(resetBackoff: resetBackoff);
    final handle = source.start(
      relay: relay,
      identity: identity,
      relayHostKey: relayHostKey,
    );
    _watchHandle = handle;
    _watchedSource = source;
    _watchedRelay = relay;
    _watchedIdentityKey = idKey;
    _watchedRelayHostKey = relayHostKey;
    _watchSubscription = handle.lines.listen(
      (line) {
        if (_disposed || !identical(_watchHandle, handle)) return;
        final parsed = RoomInfo.tryParse(line);
        if (parsed != null) {
          _watchReconnectAttempt = 0;
          _roomController.applyWatchedRoom(parsed);
        }
      },
      onError: (Object _) {
        // Ignore watch stream errors: never enter RoomStatus.error or wipe the
        // room. Exponential-backoff reconnect and resume refresh recover it.
      },
      onDone: () {
        if (!_disposed && identical(_watchHandle, handle)) {
          _watchSubscription = null;
          _watchHandle = null;
          _scheduleReconnect();
        }
      },
    );
  }

  void _scheduleReconnect() {
    if (_disposed || !_shouldWatch || _watchReconnectTimer != null) {
      return;
    }
    final shift = _watchReconnectAttempt.clamp(0, 10);
    final rawMs = _baseDelay.inMilliseconds << shift;
    final cappedMs = rawMs > _maxDelay.inMilliseconds
        ? _maxDelay.inMilliseconds
        : rawMs;
    _watchReconnectAttempt += 1;
    _watchReconnectTimer = Timer(Duration(milliseconds: cappedMs), () {
      _watchReconnectTimer = null;
      if (_disposed || !_shouldWatch) return;
      sync(resetBackoff: false);
    });
  }

  /// Tears down any active watch (even for the same target) and immediately
  /// starts a fresh subscription when eligible. Used after a foreground
  /// network roam resets the relay pool so the watch does not stay pinned to a
  /// stale transport.
  void restart() {
    stop();
    sync();
  }

  /// Stops any active watch and cancels any pending reconnect timer.
  void stop({bool resetBackoff = true}) {
    _watchReconnectTimer?.cancel();
    _watchReconnectTimer = null;
    if (resetBackoff) {
      _watchReconnectAttempt = 0;
    }
    final handle = _watchHandle;
    final sub = _watchSubscription;
    _watchHandle = null;
    _watchSubscription = null;
    _watchedSource = null;
    _watchedRelay = null;
    _watchedIdentityKey = null;
    _watchedRelayHostKey = null;
    if (sub != null) {
      unawaited(sub.cancel());
    }
    handle?.stop();
  }

  void dispose() {
    _disposed = true;
    stop();
  }
}
