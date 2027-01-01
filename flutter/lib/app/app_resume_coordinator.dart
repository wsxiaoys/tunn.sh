import 'dart:async';

import 'package:flutter/widgets.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_ffi_isolate_ops.dart';
import 'package:tunn_app/core/native/tunn_ssh_backend.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

/// Triggers an off-UI-thread SOCKS5 proxy reset if a proxy is currently
/// running, returning `true` iff a background reset was launched.
///
/// [isStillCurrent] returns `true` while the triggering resume/roam generation
/// is still active so the proxy's runtime owner ignores stale endpoint updates
/// after a subsequent backgrounding or newer network change.
typedef SocksProxyResetter =
    bool Function({required bool Function() isStillCurrent});

/// Returns true for lifecycle states representing an actual backgrounding
/// (as opposed to transient [AppLifecycleState.inactive] overlays such as
/// Control Center, Notification Center, Face ID, or system alerts).
bool isBackgroundedLifecycleState(AppLifecycleState state) =>
    state == AppLifecycleState.paused ||
    state == AppLifecycleState.hidden ||
    state == AppLifecycleState.detached;

/// Coordinates app background/foreground transitions and foreground network
/// changes across the app root and `AppShell` with a single lifecycle observer
/// and strict phase ordering (sole owner of `NetworkConnectivity.onNetworkChanged`,
/// so one OS network-change event triggers exactly one `ssh.probe(0)` across
/// all active sessions):
///
/// - Transient `inactive -> resumed` transitions resume paused terminal
///   control-channel polling (and re-focus/resize only the visible active
///   terminal when `TerminalPage` is topmost) without dropping pooled
///   relay/SOCKS5 sockets or stopping/restarting the room watch.
/// - Real background (`paused`/`hidden`/`detached`) `-> resumed` transitions:
///   1. Reset the pooled relay (`tunn_relay_reset`) off the UI isolate and
///      await completion, while delegating any running SOCKS5 proxy
///      probe-first resume (`tunn_socks_resume`) in parallel to the browser
///      network owner so browser recovery never delays terminal reconnect,
///      room refresh, or watch restart (keeping healthy loopback streams and
///      pooled SSH clients alive; foreground network changes still invoke hard
///      `tunn_socks_reset`).
///   2. Probe all active Eternal Terminal dial sessions (`tunn_ssh_probe(0)`),
///      refresh the room, reconnect dropped terminal sessions, and restart the
///      room watch over the fresh relay connection.
class AppResumeCoordinator with WidgetsBindingObserver {
  AppResumeCoordinator({
    required this.roomController,
    required this.workspaceController,
    this.resumeSocksProxy,
    this.resetSocksProxy,
    this.dialLibrary,
    this.sshLibrary,
    this.resetRelay,
    this.pushController,
    this.liveActivityController,
    this.latencyTracker,
    this.connectivity,
    AppLifecycleState? initialState,
  }) {
    final state = initialState ?? WidgetsBinding.instance.lifecycleState;
    if (state != null && isBackgroundedLifecycleState(state)) {
      _wasBackgrounded = true;
      _isForeground = false;
    }
    _syncConnectivitySubscription();
  }

  RoomController roomController;
  TerminalWorkspaceController workspaceController;
  SocksProxyResetter? resumeSocksProxy;
  SocksProxyResetter? resetSocksProxy;
  TunnDialBackend? dialLibrary;
  TunnSshBackend? sshLibrary;
  Future<void> Function()? resetRelay;
  PushController? pushController;
  LiveActivityController? liveActivityController;
  ResumeLatencyTracker? latencyTracker;
  NetworkConnectivity? connectivity;

  bool _wasBackgrounded = false;
  bool _isForeground = true;
  int _resumeGeneration = 0;
  bool _phase1InFlight = false;
  _PendingPhase1? _pendingPhase1;
  bool _disposed = false;
  int _lifecycleObserverRefs = 0;
  StreamSubscription<void>? _connectivitySub;
  NetworkConnectivity? _subscribedConnectivity;

  VoidCallback? _onBackground;
  VoidCallback? _onResumedAfterReset;
  VoidCallback? _onForegroundNetworkReset;
  bool Function()? _isTerminalVisible;

  bool get _isTerminalCurrentlyVisible => _isTerminalVisible?.call() ?? true;

  TerminalSessionController? _visibleActiveSession() {
    if (!_isTerminalCurrentlyVisible) {
      return null;
    }
    final active = workspaceController.activeSession;
    if (active == null || workspaceController.isBackgroundOnly(active)) {
      return null;
    }
    return active;
  }

  /// Whether the app is currently foregrounded and past any post-background
  /// socket reset, so live room watching may run.
  bool get isForeground => _isForeground;

  /// Registers this coordinator as a single [WidgetsBindingObserver] using a
  /// reference count, so mounting both `TunnApp` and `AppShell` registers
  /// exactly one observer while standalone `AppShell` tests also observe
  /// lifecycle transitions cleanly.
  void startObservingLifecycle() {
    if (_disposed) return;
    if (_lifecycleObserverRefs == 0) {
      WidgetsBinding.instance.addObserver(this);
    }
    _lifecycleObserverRefs += 1;
  }

  /// Releases one lifecycle observer registration acquired via
  /// [startObservingLifecycle].
  void stopObservingLifecycle() {
    if (_lifecycleObserverRefs <= 0) return;
    _lifecycleObserverRefs -= 1;
    if (_lifecycleObserverRefs == 0) {
      WidgetsBinding.instance.removeObserver(this);
    }
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    handleLifecycleState(state);
  }

  /// Updates dependencies when the owning widget rebuilds with new instances.
  void update({
    required RoomController roomController,
    required TerminalWorkspaceController workspaceController,
    SocksProxyResetter? resumeSocksProxy,
    SocksProxyResetter? resetSocksProxy,
    TunnDialBackend? dialLibrary,
    TunnSshBackend? sshLibrary,
    Future<void> Function()? resetRelay,
    PushController? pushController,
    LiveActivityController? liveActivityController,
    ResumeLatencyTracker? latencyTracker,
    NetworkConnectivity? connectivity,
  }) {
    this.roomController = roomController;
    this.workspaceController = workspaceController;
    this.resumeSocksProxy = resumeSocksProxy;
    this.resetSocksProxy = resetSocksProxy;
    this.dialLibrary = dialLibrary;
    this.sshLibrary = sshLibrary;
    this.resetRelay = resetRelay;
    this.pushController = pushController;
    this.liveActivityController = liveActivityController;
    this.latencyTracker = latencyTracker;
    this.connectivity = connectivity;
    _syncConnectivitySubscription();
  }

  void _syncConnectivitySubscription() {
    if (_disposed) return;
    if (identical(_subscribedConnectivity, connectivity)) return;
    unawaited(_connectivitySub?.cancel());
    _connectivitySub = null;
    _subscribedConnectivity = connectivity;
    final conn = connectivity;
    if (conn == null) return;
    _connectivitySub = conn.onNetworkChanged.listen(
      (_) => _onForegroundNetworkChanged(),
      onError: (Object _) {},
    );
  }

  void _onForegroundNetworkChanged() {
    if (_disposed || !_isForeground) {
      return;
    }
    final generation = ++_resumeGeneration;
    _enqueuePhase1(_Phase1TriggerKind.foregroundNetworkChange, generation);
  }

  void _enqueuePhase1(_Phase1TriggerKind kind, int generation) {
    final trigger = _PendingPhase1(kind: kind, generation: generation);
    if (_phase1InFlight) {
      // Single-flight Phase 1: coalesce concurrent triggers into one trailing
      // run after the in-flight resetRelay settles so two resets never overlap
      // or complete out of order relative to Phase 2.
      _pendingPhase1 = trigger;
      return;
    }
    _phase1InFlight = true;
    unawaited(_runPhase1Loop(trigger));
  }

  Future<void> _runPhase1Loop(_PendingPhase1 initial) async {
    _PendingPhase1? current = initial;
    try {
      while (current != null) {
        final trigger = current;
        current = null;

        if (!_shouldRunPhase1(trigger)) {
          current = _takePendingPhase1();
          continue;
        }

        switch (trigger.kind) {
          case _Phase1TriggerKind.foregroundNetworkChange:
            await _handleForegroundNetworkChange(trigger.generation);
          case _Phase1TriggerKind.backgroundResume:
            await _resumeFromBackground(trigger.generation);
        }

        current = _takePendingPhase1();
      }
    } finally {
      _pendingPhase1 = null;
      _phase1InFlight = false;
    }
  }

  bool _shouldRunPhase1(_PendingPhase1 trigger) {
    if (_disposed || _resumeGeneration != trigger.generation) {
      return false;
    }
    if (trigger.kind == _Phase1TriggerKind.foregroundNetworkChange &&
        !_isForeground) {
      return false;
    }
    return true;
  }

  _PendingPhase1? _takePendingPhase1() {
    final next = _pendingPhase1;
    _pendingPhase1 = null;
    return next;
  }

  Future<void> _handleForegroundNetworkChange(int generation) async {
    // Delegate standalone browser SOCKS5 reset to its single owner in parallel
    // so browser teardown never delays relay pool recovery, room refresh, or
    // watch restart during a foreground Wi-Fi <-> 5G roam.
    resetSocksProxy?.call(
      isStillCurrent: () => !_disposed && _resumeGeneration == generation,
    );

    final customResetRelay = resetRelay;
    final dial = dialLibrary;
    if (customResetRelay != null) {
      await _runSafely(customResetRelay);
    } else if (dial != null) {
      await _runSafely(() => resetRelayOffUiThread(dial));
    }

    if (_disposed || !_isForeground || _resumeGeneration != generation) {
      return;
    }

    final ssh = sshLibrary;
    if (ssh != null) {
      try {
        ssh.probe(0);
      } catch (_) {
        // Non-fatal: a probe failure must not block room refresh or watch restart.
      }
    }

    unawaited(roomController.refreshSilently());
    unawaited(
      workspaceController.handleAppResumed(
        isTerminalVisible: _isTerminalCurrentlyVisible,
      ),
    );
    (_onForegroundNetworkReset ?? _onResumedAfterReset)?.call();
  }

  /// Attaches shell hooks so `AppShell` stops its watch on background,
  /// restarts its watch after Phase 1 resets complete, and reports whether
  /// `TerminalPage` is currently visible (topmost).
  void attachShell({
    required VoidCallback onBackground,
    required VoidCallback onResumedAfterReset,
    VoidCallback? onForegroundNetworkReset,
    bool Function()? isTerminalVisible,
  }) {
    _onBackground = onBackground;
    _onResumedAfterReset = onResumedAfterReset;
    _onForegroundNetworkReset = onForegroundNetworkReset;
    _isTerminalVisible = isTerminalVisible;
  }

  void detachShell({
    required VoidCallback onBackground,
    required VoidCallback onResumedAfterReset,
    VoidCallback? onForegroundNetworkReset,
    bool Function()? isTerminalVisible,
  }) {
    final detachingOwner = identical(_onBackground, onBackground);
    if (detachingOwner) {
      _onBackground = null;
    }
    if (identical(_onResumedAfterReset, onResumedAfterReset)) {
      _onResumedAfterReset = null;
    }
    if (identical(_onForegroundNetworkReset, onForegroundNetworkReset)) {
      _onForegroundNetworkReset = null;
    }
    if (identical(_isTerminalVisible, isTerminalVisible) ||
        (isTerminalVisible == null && detachingOwner)) {
      _isTerminalVisible = null;
    }
  }

  void handleLifecycleState(AppLifecycleState state) {
    if (_disposed) return;

    if (state == AppLifecycleState.inactive) {
      workspaceController.handleAppPaused();
      return;
    }

    if (isBackgroundedLifecycleState(state)) {
      _wasBackgrounded = true;
      _isForeground = false;
      _resumeGeneration += 1;
      _pendingPhase1 = null;
      workspaceController.handleAppPaused();
      final liveActivity = liveActivityController;
      if (liveActivity != null) {
        unawaited(liveActivity.handleBackground());
      }
      _onBackground?.call();
      return;
    }

    if (state == AppLifecycleState.resumed) {
      final visibleActive = _visibleActiveSession();
      if (visibleActive != null) {
        visibleActive.forceResize();
      }
      // Track backgrounding with a latch instead of checking the immediately
      // preceding state: on iOS the resume sequence is paused -> inactive ->
      // resumed, so the previous state at resumed is always inactive.
      if (!_wasBackgrounded) {
        visibleActive?.notifyFocus();
        workspaceController.handleAppResumedFromInactive();
        return;
      }
      _wasBackgrounded = false;
      final generation = ++_resumeGeneration;
      latencyTracker?.startForegroundResume(generation: generation);
      _enqueuePhase1(_Phase1TriggerKind.backgroundResume, generation);
    }
  }

  Future<void> _resumeFromBackground(int generation) async {
    // Delegate standalone browser SOCKS5 probe-first resume to its single owner
    // in parallel so it never delays Phase 2 (room refresh, terminal reconnect,
    // and room watch restart) and keeps healthy streams intact.
    final socksOp = resumeSocksProxy ?? resetSocksProxy;
    final socksBackground =
        socksOp?.call(
          isStillCurrent: () => !_disposed && _resumeGeneration == generation,
        ) ??
        false;

    final relayStopwatch = Stopwatch()..start();
    final customResetRelay = resetRelay;
    final dial = dialLibrary;
    if (customResetRelay != null) {
      await _runSafely(customResetRelay);
    } else if (dial != null) {
      await _runSafely(() => resetRelayOffUiThread(dial));
    }
    relayStopwatch.stop();

    if (_disposed || _resumeGeneration != generation) {
      return;
    }

    latencyTracker?.markPhase1Done(
      generation: generation,
      relayResetMs: relayStopwatch.elapsedMilliseconds,
      socksBackground: socksBackground,
    );

    // Probe every live Eternal Terminal session immediately after the relay
    // pool has been refreshed so silently blackholed mobile transports detach
    // within ProbeTimeout (~2s) instead of waiting out DeadTimeout (15s).
    final ssh = sshLibrary;
    if (ssh != null) {
      try {
        ssh.probe(0);
      } catch (_) {
        // Non-fatal: a probe failure must not block foreground resume.
      }
    }

    _isForeground = true;
    unawaited(roomController.refreshSilently());
    unawaited(
      workspaceController.handleAppResumed(
        isTerminalVisible: _isTerminalCurrentlyVisible,
      ),
    );
    final push = pushController;
    if (push != null) {
      unawaited(push.handleForegroundResume());
    }
    final liveActivity = liveActivityController;
    if (liveActivity != null) {
      unawaited(liveActivity.handleForegroundResume());
    }
    _onResumedAfterReset?.call();
  }

  Future<void> _runSafely(Future<void> Function() action) async {
    try {
      await action();
    } catch (_) {
      // Non-fatal: a reset failure must not block room refresh, terminal
      // reconnects, or restarting the watch stream.
    }
  }

  void dispose() {
    _disposed = true;
    _resumeGeneration += 1;
    _pendingPhase1 = null;
    if (_lifecycleObserverRefs > 0) {
      _lifecycleObserverRefs = 0;
      WidgetsBinding.instance.removeObserver(this);
    }
    unawaited(_connectivitySub?.cancel());
    _connectivitySub = null;
    _subscribedConnectivity = null;
    _onBackground = null;
    _onResumedAfterReset = null;
    _onForegroundNetworkReset = null;
    _isTerminalVisible = null;
  }
}

enum _Phase1TriggerKind { foregroundNetworkChange, backgroundResume }

class _PendingPhase1 {
  const _PendingPhase1({required this.kind, required this.generation});

  final _Phase1TriggerKind kind;
  final int generation;
}
