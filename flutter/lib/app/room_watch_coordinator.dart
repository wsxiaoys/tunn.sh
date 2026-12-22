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
    this._staleTimeout = const Duration(minutes: 5),
    this._watchdogInterval = const Duration(seconds: 30),
    DateTime Function()? now,
    this._onStaleWatch,
  }) : _now = now ?? DateTime.now;

  RoomController _roomController;
  final bool Function() _canWatch;
  RoomWatchSource? _source;
  String _relayHostKey;
  final Duration _baseDelay;
  final Duration _maxDelay;
  final Duration _staleTimeout;
  final Duration _watchdogInterval;
  final DateTime Function() _now;
  final Future<void> Function()? _onStaleWatch;

  RoomWatchHandle? _watchHandle;
  StreamSubscription<String>? _watchSubscription;
  RoomWatchSource? _watchedSource;
  RelayConfig? _watchedRelay;
  String? _watchedIdentityKey;
  String? _watchedRelayHostKey;
  Timer? _watchReconnectTimer;
  Timer? _watchdogTimer;
  DateTime? _lastActivityAt;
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
    _lastActivityAt = _now();
    _startWatchdog();
    _watchSubscription = handle.lines.listen(
      (line) {
        if (_disposed || !identical(_watchHandle, handle)) return;
        _lastActivityAt = _now();
        final parsed = RoomInfo.tryParse(line);
        if (parsed != null) {
          _watchReconnectAttempt = 0;
          _roomController.applyWatchedRoom(parsed);
        }
      },
      onError: (Object _, StackTrace _) {
        // Tear down the failed stream and reconnect with backoff. Never enter
        // RoomStatus.error or wipe the room: the cached snapshot stays visible
        // until the next healthy watch line arrives.
        if (_disposed || !identical(_watchHandle, handle)) return;
        _stopWatchdog();
        _lastActivityAt = null;
        final sub = _watchSubscription;
        _watchSubscription = null;
        _watchHandle = null;
        if (sub != null) {
          unawaited(sub.cancel());
        }
        handle.stop();
        _scheduleReconnect();
      },
      onDone: () {
        if (!_disposed && identical(_watchHandle, handle)) {
          _stopWatchdog();
          _lastActivityAt = null;
          _watchSubscription = null;
          _watchHandle = null;
          _scheduleReconnect();
        }
      },
    );
  }

  void _startWatchdog() {
    if (_disposed || _watchdogTimer != null) return;
    _watchdogTimer = Timer.periodic(
      _watchdogInterval,
      (_) => _onWatchdogTick(),
    );
  }

  void _stopWatchdog() {
    _watchdogTimer?.cancel();
    _watchdogTimer = null;
  }

  void _onWatchdogTick() {
    if (_disposed) {
      _stopWatchdog();
      return;
    }
    final lastActivity = _lastActivityAt;
    if (_watchHandle == null || lastActivity == null) {
      return;
    }
    if (_now().difference(lastActivity) < _staleTimeout) {
      return;
    }
    // A live subscription that has gone silent is likely a blackholed stream
    // (e.g. after sleep or a network roam): tear it down and resubscribe.
    restart();
    final onStaleWatch = _onStaleWatch;
    if (isWatching && onStaleWatch != null) {
      unawaited(
        onStaleWatch().catchError((Object _) {
          // A failed recovery refresh must not break the watchdog loop.
        }),
      );
    }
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
    _stopWatchdog();
    _lastActivityAt = null;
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
