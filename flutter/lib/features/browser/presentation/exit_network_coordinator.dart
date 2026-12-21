import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_library_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab_state.dart';
import 'package:tunn_app/features/browser/presentation/exit_network_reconciler.dart';
import 'package:tunn_app/features/browser/presentation/exit_network_state.dart'
    as net_state;
import 'package:tunn_app/features/room/domain/room_info.dart';

class _ReconcileWaiter {
  _ReconcileWaiter(this.version);

  final int version;
  final Completer<String?> completer = Completer<String?>();
}

/// Coordinates exit-node selection, SOCKS5 proxy synchronization, Host-rewrite
/// propagation, and OS-level System VPN (TUN) transitions on behalf of
/// [BrowserWorkspaceController].
///
/// Driven by an explicit Intent / Observed model (`NetworkIntent` &
/// `NetworkObserved`) and a single-flight serialized reconciliation loop backed
/// by the pure [planNextNetworkAction] planner.
class ExitNetworkCoordinator {
  ExitNetworkCoordinator({
    required this.proxyState,
    required this.tabState,
    required this.libraryState,
    this._storage,
    BrowserSocksProxy? socksProxy,
    SystemVpnService? systemVpn,
    this._buildVpnStartConfig,
  }) : _socksProxy = socksProxy,
       _systemVpn = systemVpn {
    proxyState.configureCapabilities(
      hasSystemVpn: systemVpn != null,
      hasSocksProxy: socksProxy != null,
    );
    if (systemVpn != null) {
      _vpnSubscription = systemVpn.stateStream.listen(
        _handleVpnSnapshot,
        onError: (_) {},
      );
      unawaited(_hydrateVpnState());
    }
  }

  final BrowserProxyState proxyState;
  final BrowserTabState tabState;
  final BrowserLibraryState libraryState;
  final BrowserStorage? _storage;
  final BrowserSocksProxy? _socksProxy;
  final SystemVpnService? _systemVpn;
  final SystemVpnStartConfig? Function(String exitNode)? _buildVpnStartConfig;

  StreamSubscription<SystemVpnSnapshot>? _vpnSubscription;
  bool _reconciling = false;
  bool _reconcileDirty = false;
  bool _forceVpnExit = false;
  bool _forceSocksExit = false;
  bool _forceStopVpn = false;
  int _intentVersion = 0;
  String? _lastClearedExitHostKey;
  BrowserSocksProxy? _overrideSocksProxy;
  Completer<void>? _socksPreemptCompleter;
  final List<_ReconcileWaiter> _waiters = <_ReconcileWaiter>[];
  bool _disposed = false;

  NetworkIntent get _intent => proxyState.intent;
  NetworkObserved get _observed => proxyState.observed;

  /// Maps a [SystemVpnSnapshot] to the corresponding [BrowserExitStatus] when
  /// an exit node is selected.
  static BrowserExitStatus resolveExitStatusFromVpnSnapshot(
    SystemVpnSnapshot snapshot,
  ) => net_state.resolveExitStatusFromVpnSnapshot(snapshot);

  /// Applies persisted exit-route and VPN-mode preferences and syncs them to
  /// any already-running proxy or active System VPN.
  void hydratePersisted({
    required String exitRoute,
    required bool vpnModeEnabled,
  }) {
    if (_disposed) {
      return;
    }
    final normalizedRoute = BrowserProxyState.normalizeExitRoute(exitRoute);
    final bool nextVpnEnabled;
    if (_systemVpn != null && _observed.vpnHydrated) {
      if (_observed.isVpnRunning) {
        nextVpnEnabled = true;
      } else {
        nextVpnEnabled = false;
        if (vpnModeEnabled && _storage != null) {
          unawaited(_storage.saveVpnModeEnabled(false));
        }
      }
    } else {
      nextVpnEnabled = vpnModeEnabled;
    }
    proxyState.updateState(
      intent: _intent.copyWith(
        exitRoute: normalizedRoute,
        vpnEnabled: nextVpnEnabled,
      ),
    );
    _syncProxySettings();
  }

  /// Propagates room node refreshes to an active System VPN and clears the
  /// selected exit node if it was removed from the room or its pinned host key
  /// rotated/emptied (matching Go's `socks.Server.UpdateNodes` and
  /// `tunsession.UpdateNodes`, which keep TUN active in Direct mode).
  void onNodesUpdated(List<RoomNode> nodes) {
    if (_disposed) {
      return;
    }
    if (_intent.vpnEnabled && _systemVpn != null && _observed.isVpnRunning) {
      final wireNodes = <Map<String, String>>[
        for (final node in nodes)
          <String, String>{'name': node.name, 'host_key': node.hostKey},
      ];
      unawaited(_systemVpn.updateNodes(wireNodes).catchError((_) {}));
    }
    final selected = _intent.exitNode;
    if (selected == null) {
      return;
    }
    final lower = selected.toLowerCase();
    RoomNode? match;
    for (final node in nodes) {
      if (node.name.toLowerCase() == lower) {
        match = node;
        break;
      }
    }
    if (match == null) {
      _evictSelectedExitNode();
      return;
    }
    final pinned = _intent.selectedExitHostKey;
    if (pinned == null) {
      proxyState.updateState(
        intent: _intent.copyWith(selectedExitHostKey: match.hostKey),
      );
    } else if (pinned.isNotEmpty &&
        (match.hostKey.trim().isEmpty || match.hostKey != pinned)) {
      _evictSelectedExitNode();
    }
  }

  void _evictSelectedExitNode() {
    final nextObserved = _intent.vpnEnabled && _systemVpn != null
        ? _observed.copyWith(
            vpnActiveExit: null,
            vpnExitStatus: BrowserExitStatus.off,
          )
        : _observed.copyWith(
            socksActiveExit: null,
            socksExitStatus: BrowserExitStatus.off,
          );
    proxyState.updateState(
      intent: _intent.copyWith(exitNode: null, selectedExitHostKey: null),
      observed: nextObserved,
    );
  }

  /// Updates the System VPN mode flag synchronously (used by UI-only tests).
  void setVpnModeEnabled(bool enabled) {
    if (!proxyState.setVpnModeEnabled(enabled)) {
      return;
    }
    final storage = _storage;
    if (storage != null) {
      unawaited(storage.saveVpnModeEnabled(enabled));
    }
  }

  /// Toggles System VPN (TUN) mode ON or OFF, installing the OS VPN profile if
  /// needed, switching active exit routing between SOCKS and System VPN, and
  /// persisting the preference.
  Future<String?> toggleVpnMode(bool enabled) async {
    if (_disposed) {
      return null;
    }
    final storage = _storage;
    if (!enabled) {
      final version = _advanceIntentVersion();
      proxyState.updateState(
        intent: _intent.copyWith(vpnEnabled: false),
        observed: _observed.copyWith(
          vpnPermissionDenied: false,
          vpnLastError: null,
        ),
        vpnBusy: _systemVpn != null,
      );
      if (storage != null) {
        unawaited(storage.saveVpnModeEnabled(false));
      }
      if (_systemVpn == null) {
        _restoreSocksProxyOnTabs();
      }
      return _reconcileForVersion(version);
    }

    if (_systemVpn == null) {
      proxyState.updateState(
        intent: _intent.copyWith(vpnEnabled: true),
        observed: _observed.copyWith(
          vpnPermissionDenied: false,
          vpnLastError: null,
        ),
      );
      if (storage != null) {
        unawaited(storage.saveVpnModeEnabled(true));
      }
      return null;
    }

    final version = _advanceIntentVersion();
    proxyState.updateState(
      intent: _intent.copyWith(vpnEnabled: true),
      observed: _observed.copyWith(
        vpnPermissionDenied: false,
        vpnLastError: null,
      ),
      vpnBusy: true,
    );
    if (_observed.vpnProfileInstalled && storage != null) {
      unawaited(storage.saveVpnModeEnabled(true));
    }
    return _reconcileForVersion(version);
  }

  /// Stops any active System VPN tunnel (e.g. on room disconnect or re-enroll).
  Future<void> stopSystemVpn() async {
    if (_disposed) {
      return;
    }
    final version = _advanceIntentVersion();
    proxyState.updateState(
      intent: _intent.copyWith(
        vpnEnabled: false,
        exitNode: null,
        selectedExitHostKey: null,
      ),
      observed: _observed.copyWith(
        vpnStatus: SystemVpnStatus.disconnected,
        vpnActiveExit: null,
        vpnExitStatus: BrowserExitStatus.off,
        vpnRoutePolicy: '',
        vpnLastError: null,
        rewriteHostsSyncedForVpn: false,
      ),
    );
    final storage = _storage;
    if (storage != null) {
      unawaited(storage.saveVpnModeEnabled(false));
    }
    if (_systemVpn != null) {
      _forceStopVpn = true;
      await _reconcileForVersion(version);
    } else {
      _restoreSocksProxyOnTabs();
    }
  }

  /// Updates the exit routing policy, pushes it to the running SOCKS5 proxy
  /// and/or active System VPN, and persists it to storage.
  void setExitRoute(String route) {
    final normalized = BrowserProxyState.normalizeExitRoute(route);
    if (!proxyState.setExitRoute(normalized)) {
      return;
    }
    syncExitRouteToProxy();
    if (_intent.vpnEnabled && _systemVpn != null && _observed.isVpnRunning) {
      unawaited(_scheduleReconcile());
    }
    final storage = _storage;
    if (storage != null) {
      unawaited(storage.saveExitRoute(normalized));
    }
  }

  /// Selects an exit node by [nodeName], or clears the exit node when
  /// [nodeName] is null or empty.
  Future<String?> selectExitNode(String? nodeName) async {
    if (_disposed) {
      return null;
    }
    final nextName = normalizeExitNode(nodeName);
    final prevName = _intent.exitNode;
    final prevStatus = proxyState.exitStatus;

    // Headless / UI-only mode: no VPN and no SOCKS proxy wired.
    if (_systemVpn == null && _socksProxy == null) {
      proxyState.updateState(
        intent: _intent.copyWith(
          exitNode: nextName,
          selectedExitHostKey: _lookupHostKey(nextName),
        ),
      );
      return null;
    }

    if (_intent.vpnEnabled && _systemVpn != null) {
      if (nextName == null &&
          prevName == null &&
          prevStatus == BrowserExitStatus.off &&
          _observed.isVpnRunning) {
        return null;
      }
      if (nextName != null &&
          sameExitNode(nextName, prevName) &&
          prevStatus != BrowserExitStatus.off &&
          prevStatus != BrowserExitStatus.udpBlocked &&
          _observed.isVpnRunning) {
        return null;
      }
      if (nextName == null) {
        _lastClearedExitHostKey = _intent.selectedExitHostKey;
      }
      final version = _advanceIntentVersion();
      if (nextName != null &&
          sameExitNode(nextName, _observed.vpnActiveExit) &&
          prevStatus == BrowserExitStatus.udpBlocked) {
        _forceVpnExit = true;
      }
      proxyState.updateState(
        intent: _intent.copyWith(
          exitNode: nextName,
          selectedExitHostKey: _lookupHostKey(nextName),
        ),
        observed: _observed.copyWith(vpnLastError: null),
      );
      return _reconcileForVersion(version);
    }

    // SOCKS5 mode (or VPN disabled).
    final proxy = _socksProxy;
    if (proxy == null) {
      proxyState.updateState(
        intent: _intent.copyWith(
          exitNode: nextName,
          selectedExitHostKey: _lookupHostKey(nextName),
        ),
      );
      return null;
    }

    if (sameExitNode(nextName, prevName) &&
        ((nextName == null && prevStatus == BrowserExitStatus.off) ||
            (nextName != null &&
                prevStatus != BrowserExitStatus.off &&
                prevStatus != BrowserExitStatus.udpBlocked))) {
      return null;
    }

    final version = _advanceIntentVersion();
    if (nextName != null &&
        sameExitNode(nextName, _observed.socksActiveExit) &&
        prevStatus == BrowserExitStatus.udpBlocked) {
      _forceSocksExit = true;
    }
    proxyState.updateState(
      intent: _intent.copyWith(
        exitNode: nextName,
        selectedExitHostKey: _lookupHostKey(nextName),
      ),
    );
    return _reconcileForVersion(version);
  }

  /// Starts the room's SOCKS5 proxy (once), pushes the effective Host-rewrite
  /// origin set and exit route, and applies any selected exit node to the
  /// running proxy.
  Future<void> ensureProxy() async {
    final wasReady = proxyState.status == BrowserProxyStatus.ready;
    await proxyState.ensureProxy();
    if (_disposed) {
      return;
    }
    _syncProxySettings();
    if (!wasReady &&
        !_reconciling &&
        proxyState.exitStatus != BrowserExitStatus.connecting &&
        !_intent.vpnEnabled) {
      await syncExitNodeToProxy();
    }
  }

  /// Pushes the effective Host-rewrite origin list to the running SOCKS5 proxy
  /// and active System VPN.
  void syncRewriteHostsToProxy() {
    if (_disposed) {
      return;
    }
    final origins = tabState.effectiveRewriteHostOrigins;
    final proxy = _socksProxy;
    if (proxy != null && proxy.isRunning) {
      try {
        proxy.setRewriteHosts(origins);
      } catch (_) {
        // Best-effort sync; the next proxy start or toggle retries.
      }
    }
    if (_systemVpn != null) {
      proxyState.updateState(
        observed: _observed.copyWith(rewriteHostsSyncedForVpn: false),
      );
      if (_intent.vpnEnabled && _observed.isVpnRunning) {
        if (_observed.isVpnConnected && !_reconciling) {
          unawaited(_scheduleReconcile());
        } else if (!_observed.isVpnConnected) {
          // Best-effort push while connecting; will also sync once connected.
          unawaited(_systemVpn.setRewriteHosts(origins).catchError((_) {}));
        }
      }
    }
  }

  /// Pushes the active exit routing policy to the running SOCKS5 proxy.
  void syncExitRouteToProxy() {
    final proxy = _socksProxy;
    if (_disposed || proxy == null || !proxy.isRunning) {
      return;
    }
    try {
      proxy.setExitRoute(_intent.exitRoute);
    } catch (_) {
      // Best-effort sync; the next proxy start or policy change retries.
    }
  }

  void _syncProxySettings() {
    syncRewriteHostsToProxy();
    if (_intent.exitRoute.isNotEmpty) {
      syncExitRouteToProxy();
    }
  }

  /// Clears any selected exit node and its cached host key back to Off.
  void clearExitSelection() {
    if (_disposed) {
      return;
    }
    _evictSelectedExitNode();
  }

  /// Re-applies the currently selected exit node to the running SOCKS5 proxy
  /// (e.g. after a proxy restart), clearing the selection to Off if applying
  /// fails.
  Future<String?> syncExitNodeToProxy({BrowserSocksProxy? socksProxy}) async {
    final proxy = socksProxy ?? _socksProxy;
    if (_disposed || proxy == null || !proxy.isRunning) {
      return null;
    }
    final selected = _intent.exitNode;
    if (selected == null) {
      return null;
    }
    final version = _advanceIntentVersion();
    _overrideSocksProxy = socksProxy;
    _forceSocksExit = true;
    proxyState.updateState(
      observed: _observed.copyWith(
        socksActiveExit: null,
        socksExitStatus: BrowserExitStatus.off,
      ),
    );
    return _reconcileForVersion(version);
  }

  String? _lookupHostKey(String? name) {
    if (name == null) {
      return null;
    }
    final lower = name.toLowerCase();
    for (final node in libraryState.nodes) {
      if (node.name.toLowerCase() == lower) {
        return node.hostKey;
      }
    }
    return null;
  }

  int _advanceIntentVersion() {
    _intentVersion += 1;
    _reconcileDirty = true;
    // Supersede older waiters immediately so stale errors never surface and
    // superseded callers never deadlock waiting on newer transitions.
    _completeWaitersBefore(_intentVersion, null);
    final preempt = _socksPreemptCompleter;
    if (preempt != null && !preempt.isCompleted) {
      preempt.complete();
    }
    return _intentVersion;
  }

  Future<String?> _reconcileForVersion(int version) {
    final waiter = _ReconcileWaiter(version);
    _waiters.add(waiter);
    unawaited(_scheduleReconcile());
    return waiter.completer.future;
  }

  void _completeWaitersBefore(int version, String? error) {
    _waiters.removeWhere((waiter) {
      if (waiter.version < version) {
        if (!waiter.completer.isCompleted) {
          waiter.completer.complete(error);
        }
        return true;
      }
      return false;
    });
  }

  void _completeWaitersUpTo(int version, String? error) {
    _waiters.removeWhere((waiter) {
      if (waiter.version <= version) {
        if (!waiter.completer.isCompleted) {
          waiter.completer.complete(error);
        }
        return true;
      }
      return false;
    });
  }

  void _completeAllWaiters(String? error) {
    for (final waiter in _waiters) {
      if (!waiter.completer.isCompleted) {
        waiter.completer.complete(error);
      }
    }
    _waiters.clear();
  }

  Future<void> _scheduleReconcile() async {
    if (_disposed) {
      return;
    }
    if (_reconciling) {
      _reconcileDirty = true;
      return;
    }
    await _reconcileLoop();
  }

  Future<void> _reconcileLoop() async {
    _reconciling = true;
    try {
      while (!_disposed) {
        _reconcileDirty = false;
        final version = _intentVersion;
        final socksProxy = _overrideSocksProxy ?? _socksProxy;
        final forceStop = _forceStopVpn;
        final forceVpnExit = _forceVpnExit;
        final forceSocksExit = _forceSocksExit;
        _forceStopVpn = false;
        _forceVpnExit = false;
        _forceSocksExit = false;

        final action = forceStop && _systemVpn != null
            ? const StopSystemVpnAction()
            : planNextNetworkAction(
                intent: _intent,
                observed: _observed,
                hasSystemVpn: _systemVpn != null,
                hasSocksProxy: socksProxy != null,
                isSocksRunning: socksProxy != null && socksProxy.isRunning,
                forceVpnExit: forceVpnExit,
                forceSocksExit: forceSocksExit,
              );

        if (action is NetworkNoopAction) {
          if (!_reconcileDirty && _intentVersion == version) {
            _completeWaitersUpTo(version, null);
            break;
          }
          continue;
        }

        final err = await _executeAction(
          action,
          version: version,
          socksProxy: socksProxy,
        );
        if (_disposed) {
          _completeAllWaiters(null);
          return;
        }
        if (err != null) {
          if (_intentVersion == version) {
            _completeWaitersUpTo(version, err);
          } else {
            _completeWaitersUpTo(version, null);
          }
        } else if (_intentVersion != version) {
          _completeWaitersUpTo(version, null);
        }
      }
    } finally {
      _overrideSocksProxy = null;
      _reconciling = false;
      if (!_disposed) {
        proxyState.updateState(vpnBusy: false, vpnStarting: false);
      }
      _completeAllWaiters(null);
    }
  }

  Future<String?> _executeAction(
    NetworkReconcileAction action, {
    required int version,
    required BrowserSocksProxy? socksProxy,
  }) async {
    switch (action) {
      case NetworkNoopAction():
        return null;
      case InstallVpnProfileAction():
        return _executeInstallVpnProfile(version);
      case StartSystemVpnAction():
        return _executeStartSystemVpn(action, version, socksProxy);
      case StopSystemVpnAction():
        return _executeStopSystemVpn();
      case SetVpnExitAction():
        return _executeSetVpnExit(action, version);
      case SetVpnRoutePolicyAction():
        return _executeSetVpnRoutePolicy(action);
      case SyncVpnRewriteHostsAction():
        return _executeSyncVpnRewriteHosts();
      case EnsureSocksProxyAction():
        return _executeEnsureSocksProxy(version, socksProxy);
      case SetSocksExitAction():
        return _executeSetSocksExit(action, version, socksProxy!);
    }
  }

  Future<String?> _executeInstallVpnProfile(int version) async {
    final vpn = _systemVpn!;
    proxyState.updateState(vpnBusy: true);
    try {
      final result = await vpn.installProfile();
      if (_disposed) {
        return null;
      }
      if (result == SystemVpnInstallResult.denied) {
        proxyState.updateState(
          intent: _intent.copyWith(vpnEnabled: false),
          observed: _observed.copyWith(vpnPermissionDenied: true),
        );
        if (_storage != null) {
          unawaited(_storage.saveVpnModeEnabled(false));
        }
        return null;
      }
      if (result == SystemVpnInstallResult.unavailable) {
        const unavailableMsg = 'System VPN is not available on this device.';
        proxyState.updateState(
          intent: _intent.copyWith(vpnEnabled: false),
          observed: _observed.copyWith(vpnLastError: unavailableMsg),
        );
        if (_storage != null) {
          unawaited(_storage.saveVpnModeEnabled(false));
        }
        return unavailableMsg;
      }
      proxyState.updateState(
        observed: _observed.copyWith(
          vpnProfileInstalled: true,
          vpnPermissionDenied: false,
        ),
      );
      if (_intent.vpnEnabled && _storage != null) {
        unawaited(_storage.saveVpnModeEnabled(true));
      }
      return null;
    } catch (error) {
      if (_disposed) {
        return null;
      }
      final errMsg = _formatError(error);
      if (_intentVersion == version) {
        proxyState.updateState(
          intent: _intent.copyWith(vpnEnabled: false),
          observed: _observed.copyWith(vpnLastError: errMsg),
        );
        if (_storage != null) {
          unawaited(_storage.saveVpnModeEnabled(false));
        }
      }
      return errMsg;
    }
  }

  Future<String?> _executeStartSystemVpn(
    StartSystemVpnAction action,
    int version,
    BrowserSocksProxy? socksProxy,
  ) async {
    final vpn = _systemVpn!;
    final targetNode = normalizeExitNode(action.exitNode);
    final startRoutePolicy = _intent.exitRoute;

    proxyState.updateState(
      observed: _observed.copyWith(vpnLastError: null),
      vpnBusy: true,
    );

    if (action.clearSocksExit && socksProxy != null && socksProxy.isRunning) {
      try {
        await socksProxy.setExitAsync('');
      } catch (_) {
        // Best-effort clear of SOCKS exit before starting System VPN.
      }
      if (_disposed) {
        return null;
      }
      proxyState.updateState(
        observed: _observed.copyWith(
          socksActiveExit: null,
          socksExitStatus: BrowserExitStatus.off,
        ),
      );
      if (_intentVersion != version || !_intent.vpnEnabled) {
        return null;
      }
    }

    unawaited(tabState.clearProxyOnTabs());
    proxyState.updateState(vpnStarting: true);

    final config = _buildVpnStartConfig?.call(action.exitNode);
    if (config == null) {
      const errMsg = 'Room credentials unavailable.';
      _rollbackFailedVpnStart(version: version, errMsg: errMsg);
      return errMsg;
    }

    try {
      final snapshot = await vpn.start(config);
      if (_disposed) {
        return null;
      }
      final activeExit = targetNode == null
          ? null
          : (snapshot.exitNodeName ?? targetNode);
      final exitStatus = activeExit == null
          ? BrowserExitStatus.off
          : resolveExitStatusFromVpnSnapshot(snapshot);
      proxyState.updateState(
        observed: _observed.copyWith(
          vpnProfileInstalled:
              snapshot.profileInstalled || _observed.vpnProfileInstalled,
          vpnStatus: snapshot.status,
          vpnActiveExit: activeExit,
          vpnExitStatus: exitStatus,
          vpnRoutePolicy: startRoutePolicy,
          vpnLastError: null,
          rewriteHostsSyncedForVpn: false,
        ),
        vpnStarting: false,
      );
      if (targetNode == null && _intentVersion == version) {
        proxyState.updateState(
          intent: _intent.copyWith(selectedExitHostKey: null),
        );
      }
      return null;
    } catch (error) {
      if (_disposed) {
        return null;
      }
      final errMsg = _formatError(error);
      _rollbackFailedVpnStart(version: version, errMsg: errMsg);
      return errMsg;
    }
  }

  void _rollbackFailedVpnStart({required int version, required String errMsg}) {
    final nextObserved = _observed.copyWith(
      vpnStatus: SystemVpnStatus.disconnected,
      vpnActiveExit: null,
      vpnExitStatus: BrowserExitStatus.off,
      vpnRoutePolicy: '',
      vpnLastError: _intentVersion == version ? errMsg : _observed.vpnLastError,
      rewriteHostsSyncedForVpn: false,
    );
    if (_intentVersion == version) {
      proxyState.updateState(
        intent: _intent.copyWith(
          vpnEnabled: false,
          exitNode: null,
          selectedExitHostKey: null,
        ),
        observed: nextObserved,
        vpnStarting: false,
      );
      if (_storage != null) {
        unawaited(_storage.saveVpnModeEnabled(false));
      }
      _restoreSocksProxyOnTabs();
    } else {
      proxyState.updateState(observed: nextObserved, vpnStarting: false);
    }
  }

  Future<String?> _executeStopSystemVpn() async {
    final vpn = _systemVpn!;
    proxyState.updateState(vpnBusy: true, vpnStarting: false);
    try {
      await vpn.stop();
    } catch (_) {
      // Best-effort stop.
    }
    if (_disposed) {
      return null;
    }
    proxyState.updateState(
      observed: _observed.copyWith(
        vpnStatus: SystemVpnStatus.disconnected,
        vpnActiveExit: null,
        vpnExitStatus: BrowserExitStatus.off,
        vpnRoutePolicy: '',
        rewriteHostsSyncedForVpn: false,
      ),
    );
    if (!_intent.vpnEnabled) {
      _restoreSocksProxyOnTabs();
    }
    return null;
  }

  Future<String?> _executeSetVpnExit(
    SetVpnExitAction action,
    int version,
  ) async {
    final vpn = _systemVpn!;
    final targetNode = normalizeExitNode(action.nodeName);
    final prevObservedExit = _observed.vpnActiveExit;
    proxyState.updateState(observed: _observed.copyWith(vpnLastError: null));
    try {
      final snapshot = await vpn.setExit(action.nodeName);
      if (_disposed) {
        return null;
      }
      final activeExit = targetNode == null
          ? null
          : (snapshot.exitNodeName ?? targetNode);
      final exitStatus = activeExit == null
          ? BrowserExitStatus.off
          : resolveExitStatusFromVpnSnapshot(snapshot);
      proxyState.updateState(
        observed: _observed.copyWith(
          vpnProfileInstalled:
              snapshot.profileInstalled || _observed.vpnProfileInstalled,
          vpnStatus: snapshot.status,
          vpnActiveExit: activeExit,
          vpnExitStatus: exitStatus,
        ),
      );
      if (targetNode == null && _intentVersion == version) {
        proxyState.updateState(
          intent: _intent.copyWith(selectedExitHostKey: null),
        );
      }
      return null;
    } catch (error) {
      if (_disposed) {
        return null;
      }
      final errMsg = _formatError(error);
      if (_intentVersion != version) {
        return null;
      }
      if (targetNode == null) {
        // Clearing exit via vpn.setExit('') failed; restore the previous exit
        // node in intent rather than falsely showing Direct (Off).
        final restoredHostKey =
            _lookupHostKey(prevObservedExit) ?? _lastClearedExitHostKey;
        proxyState.updateState(
          intent: _intent.copyWith(
            exitNode: prevObservedExit,
            selectedExitHostKey: restoredHostKey,
          ),
        );
        return errMsg;
      }
      // Go's tunsession.SetExit clears the failed exit while keeping TUN active
      // in Direct mode; mirror that state without tearing down VPN.
      proxyState.updateState(
        intent: _intent.copyWith(exitNode: null, selectedExitHostKey: null),
        observed: _observed.copyWith(
          vpnActiveExit: null,
          vpnExitStatus: BrowserExitStatus.off,
        ),
      );
      return errMsg;
    }
  }

  Future<String?> _executeSetVpnRoutePolicy(
    SetVpnRoutePolicyAction action,
  ) async {
    final vpn = _systemVpn!;
    try {
      await vpn.setRoutePolicy(action.routePolicy);
    } catch (_) {
      // Best-effort policy sync; mark applied so we do not retry-loop.
    }
    if (!_disposed) {
      proxyState.updateState(
        observed: _observed.copyWith(vpnRoutePolicy: action.routePolicy),
      );
    }
    return null;
  }

  Future<String?> _executeSyncVpnRewriteHosts() async {
    final vpn = _systemVpn!;
    final origins = tabState.effectiveRewriteHostOrigins;
    try {
      await vpn.setRewriteHosts(origins);
    } catch (_) {
      // Best-effort sync; mark synced so we do not retry-loop.
    }
    if (!_disposed) {
      proxyState.updateState(
        observed: _observed.copyWith(rewriteHostsSyncedForVpn: true),
      );
    }
    return null;
  }

  Future<String?> _executeEnsureSocksProxy(
    int version,
    BrowserSocksProxy? socksProxy,
  ) async {
    await proxyState.ensureProxy();
    if (_disposed || _intentVersion != version || _intent.vpnEnabled) {
      return null;
    }
    _syncProxySettings();
    if (socksProxy == null || !socksProxy.isRunning) {
      proxyState.updateState(
        intent: _intent.copyWith(exitNode: null, selectedExitHostKey: null),
        observed: _observed.copyWith(
          socksActiveExit: null,
          socksExitStatus: BrowserExitStatus.off,
        ),
      );
      return proxyState.proxyError ?? 'Proxy unavailable';
    }
    _restoreSocksProxyOnTabs();
    return null;
  }

  Future<String?> _executeSetSocksExit(
    SetSocksExitAction action,
    int version,
    BrowserSocksProxy proxy,
  ) async {
    final targetNode = normalizeExitNode(action.nodeName);
    final preempt = Completer<void>();
    _socksPreemptCompleter = preempt;

    final setExitFuture = proxy.setExitAsync(action.nodeName);
    // Attach a completion handler so a preempted/superseded future never causes
    // an unhandled asynchronous error.
    final resultCompleter = Completer<({String? rawStatus, Object? error})>();
    unawaited(
      setExitFuture.then(
        (rawStatus) {
          if (!resultCompleter.isCompleted) {
            resultCompleter.complete((rawStatus: rawStatus, error: null));
          }
        },
        onError: (Object error) {
          if (!resultCompleter.isCompleted) {
            resultCompleter.complete((rawStatus: null, error: error));
          }
        },
      ),
    );

    await Future.any<void>(<Future<void>>[
      resultCompleter.future.then((_) {}),
      preempt.future,
    ]);

    if (identical(_socksPreemptCompleter, preempt)) {
      _socksPreemptCompleter = null;
    }

    if (_disposed || _intentVersion != version) {
      return null;
    }

    final outcome = await resultCompleter.future;
    if (_disposed || _intentVersion != version) {
      return null;
    }

    if (outcome.error != null) {
      debugPrint('tunn.sh: SOCKS setExitAsync failed: ${outcome.error}');
      proxyState.updateState(
        intent: _intent.copyWith(exitNode: null, selectedExitHostKey: null),
        observed: _observed.copyWith(
          socksActiveExit: null,
          socksExitStatus: BrowserExitStatus.off,
        ),
      );
      return _formatError(outcome.error!);
    }

    final resolved = BrowserExitStatus.fromBridgeStatus(
      outcome.rawStatus ?? '',
      hasNode: targetNode != null,
    );
    proxyState.updateState(
      observed: _observed.copyWith(
        socksActiveExit: targetNode,
        socksExitStatus: resolved,
      ),
    );
    return null;
  }

  Future<void> _hydrateVpnState() async {
    final vpn = _systemVpn;
    if (vpn == null || _disposed) {
      return;
    }
    final snapshot = await vpn.getState();
    if (_disposed) {
      return;
    }
    if (_reconciling) {
      proxyState.updateState(
        observed: _observed.copyWith(
          vpnHydrated: true,
          vpnProfileInstalled:
              snapshot.profileInstalled || _observed.vpnProfileInstalled,
        ),
      );
      return;
    }

    final activeExit = snapshot.status.isActive ? snapshot.exitNodeName : null;
    final exitStatus = activeExit != null
        ? resolveExitStatusFromVpnSnapshot(snapshot)
        : BrowserExitStatus.off;
    final nextObserved = _observed.copyWith(
      vpnHydrated: true,
      vpnProfileInstalled: snapshot.profileInstalled,
      vpnStatus: snapshot.status,
      vpnActiveExit: activeExit,
      vpnExitStatus: exitStatus,
      vpnRoutePolicy: snapshot.routePolicy,
      rewriteHostsSyncedForVpn: false,
    );

    if (snapshot.status.isActive) {
      final nextIntent = _intent.copyWith(
        vpnEnabled: true,
        exitNode: _intent.exitNode ?? snapshot.exitNodeName,
      );
      proxyState.updateState(intent: nextIntent, observed: nextObserved);
      unawaited(tabState.clearProxyOnTabs());
      if (snapshot.status == SystemVpnStatus.connected) {
        unawaited(_scheduleReconcile());
      }
    } else {
      final wasEnabled = _intent.vpnEnabled;
      proxyState.updateState(
        intent: _intent.copyWith(vpnEnabled: false),
        observed: nextObserved,
      );
      if (wasEnabled && _storage != null) {
        unawaited(_storage.saveVpnModeEnabled(false));
      }
    }
  }

  void _handleVpnSnapshot(SystemVpnSnapshot snapshot) {
    if (_disposed) {
      return;
    }
    final wasRunning = _observed.isVpnRunning;
    final wasConnected = _observed.isVpnConnected;
    final isDisconnected =
        snapshot.status == SystemVpnStatus.disconnected ||
        snapshot.status == SystemVpnStatus.invalid;
    final isConnected = snapshot.status == SystemVpnStatus.connected;

    String? nextActiveExit = _observed.vpnActiveExit;
    BrowserExitStatus nextExitStatus = _observed.vpnExitStatus;
    if (isDisconnected) {
      nextActiveExit = null;
      nextExitStatus = BrowserExitStatus.off;
    } else if (snapshot.exitNodeName != null) {
      nextActiveExit = snapshot.exitNodeName;
      nextExitStatus = resolveExitStatusFromVpnSnapshot(snapshot);
    } else if (isConnected) {
      if (_intent.vpnEnabled &&
          _intent.exitNode != null &&
          sameExitNode(_intent.exitNode, _observed.vpnActiveExit)) {
        nextActiveExit = _observed.vpnActiveExit;
        nextExitStatus = resolveExitStatusFromVpnSnapshot(snapshot);
      } else {
        nextActiveExit = null;
        nextExitStatus = BrowserExitStatus.off;
      }
    }

    final nextRewriteSynced = isConnected
        ? (wasConnected ? _observed.rewriteHostsSyncedForVpn : false)
        : false;

    String? nextLastError = _observed.vpnLastError;
    if (isConnected) {
      nextLastError = null;
    } else if (isDisconnected && !_reconciling) {
      final err = snapshot.lastError?.trim();
      if (err != null && err.isNotEmpty) {
        nextLastError = err;
      }
    }

    final nextObserved = _observed.copyWith(
      vpnProfileInstalled:
          snapshot.profileInstalled || _observed.vpnProfileInstalled,
      vpnStatus: snapshot.status,
      vpnActiveExit: nextActiveExit,
      vpnExitStatus: nextExitStatus,
      vpnRoutePolicy: isDisconnected
          ? ''
          : (snapshot.routePolicy.isNotEmpty
                ? snapshot.routePolicy
                : _observed.vpnRoutePolicy),
      vpnLastError: nextLastError,
      rewriteHostsSyncedForVpn: nextRewriteSynced,
    );

    if (_reconciling) {
      proxyState.updateState(observed: nextObserved);
      return;
    }

    if (isDisconnected) {
      final hadActiveState =
          _intent.vpnEnabled || _intent.exitNode != null || wasRunning;
      if (hadActiveState) {
        proxyState.updateState(
          intent: _intent.copyWith(
            vpnEnabled: false,
            exitNode: null,
            selectedExitHostKey: null,
          ),
          observed: nextObserved,
        );
        if (_storage != null) {
          unawaited(_storage.saveVpnModeEnabled(false));
        }
        _restoreSocksProxyOnTabs();
      } else {
        proxyState.updateState(observed: nextObserved);
      }
      return;
    }

    NetworkIntent nextIntent = _intent;
    var shouldClearTabProxy = false;
    var shouldPersistVpnEnabled = false;

    if (snapshot.status.isActive) {
      if (!wasRunning) {
        if (!nextIntent.vpnEnabled) {
          nextIntent = nextIntent.copyWith(vpnEnabled: true);
          shouldPersistVpnEnabled = true;
        }
        shouldClearTabProxy = true;
      }
      if (snapshot.exitNodeName != null && nextIntent.exitNode == null) {
        nextIntent = nextIntent.copyWith(exitNode: snapshot.exitNodeName);
      }
    }

    if (isConnected && !wasConnected) {
      if (!nextIntent.vpnEnabled) {
        nextIntent = nextIntent.copyWith(vpnEnabled: true);
        shouldPersistVpnEnabled = true;
      }
      shouldClearTabProxy = true;
    }

    proxyState.updateState(intent: nextIntent, observed: nextObserved);

    if (shouldPersistVpnEnabled && _storage != null) {
      unawaited(_storage.saveVpnModeEnabled(true));
    }
    if (shouldClearTabProxy) {
      unawaited(tabState.clearProxyOnTabs());
    }
    if (isConnected &&
        nextIntent.vpnEnabled &&
        !nextObserved.rewriteHostsSyncedForVpn) {
      unawaited(_scheduleReconcile());
    }
  }

  void _restoreSocksProxyOnTabs() {
    final endpoint = proxyState.endpoint;
    if (!_disposed && endpoint != null) {
      unawaited(tabState.updateProxyOnTabs(endpoint));
    }
  }

  static String _formatError(Object error) => error is AppFailure
      ? (error.cause?.toString() ?? error.message)
      : '$error';

  void dispose() {
    _disposed = true;
    unawaited(_vpnSubscription?.cancel());
    _vpnSubscription = null;
    final preempt = _socksPreemptCompleter;
    if (preempt != null && !preempt.isCompleted) {
      preempt.complete();
    }
    _completeAllWaiters(null);
  }
}
