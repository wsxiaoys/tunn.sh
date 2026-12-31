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
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

part 'exit_network_socks.dart';

/// Single runtime owner of [BrowserSocksProxy] and [SystemVpnService] lifecycle:
/// startup, room target & node synchronization, Host-rewrite propagation,
/// exit-node selection, OS-level System VPN (TUN) transitions, resume reset,
/// and room disconnect teardown.
///
/// Driven by an explicit Intent / Observed model ([NetworkIntent] &
/// [NetworkObserved]) and a single-flight serialized reconciliation loop backed
/// by the pure [planNextNetworkAction] planner.
class ExitNetworkCoordinator {
  ExitNetworkCoordinator({
    required this.proxyState,
    required this.tabState,
    required this.libraryState,
    RoomController? roomController,
    String relayHostKey = '',
    BrowserStorage? storage,
    BrowserSocksProxy? socksProxy,
    SystemVpnService? systemVpn,
    Future<TunnSocksEndpoint> Function()? startProxy,
    SystemVpnStartConfig? Function(String exitNode)? buildVpnStartConfig,
  }) : _roomController = roomController,
       _relayHostKey = relayHostKey,
       _storage = storage,
       _socksProxy = socksProxy,
       _systemVpn = systemVpn,
       _startProxyOverride = startProxy,
       _buildVpnStartConfigOverride = buildVpnStartConfig {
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
  RoomController? _roomController;
  String _relayHostKey;
  final BrowserStorage? _storage;
  BrowserSocksProxy? _socksProxy;
  final SystemVpnService? _systemVpn;
  final Future<TunnSocksEndpoint> Function()? _startProxyOverride;
  final SystemVpnStartConfig? Function(String exitNode)?
  _buildVpnStartConfigOverride;

  static const Duration _idleDegradeHoldDuration = Duration(seconds: 1);
  static const int _maxConsecutiveActionFailures = 3;

  static bool _isActiveExitStatus(BrowserExitStatus status) =>
      status == BrowserExitStatus.direct ||
      status == BrowserExitStatus.directWan ||
      status == BrowserExitStatus.peerRelay;

  static List<SocksNode> _socksNodesFromRoomNodes(
    List<RoomNode> nodes,
  ) => <SocksNode>[
    for (final node in nodes) SocksNode(name: node.name, hostKey: node.hostKey),
  ];

  static List<SocksNode> _socksNodesFromWireNodes(
    List<Map<String, String>> nodes,
  ) => <SocksNode>[
    for (final node in nodes)
      SocksNode(name: node['name'] ?? '', hostKey: node['host_key'] ?? ''),
  ];

  StreamSubscription<SystemVpnSnapshot>? _vpnSubscription;
  Timer? _idleHoldTimer;
  String? _idleHoldNode;
  bool _reconciling = false;
  int _intentVersion = 0;
  int? _vpnInstallAttemptedVersion;
  int _rewriteHostsVersion = 0;
  int _proxyGeneration = 0;
  Future<void>? _ensureProxyFuture;
  _SocksProxyTarget? _startedTarget;
  _SocksProxyTarget? _startedVpnTarget;
  List<SocksNode>? _socksNodesSynced;
  List<SocksNode>? _vpnNodesSynced;
  bool _exitRouteMutated = false;
  String? _lastClearedExitHostKey;
  Completer<void>? _socksPreemptCompleter;
  Completer<String?>? _activeWaiter;
  int _activeWaiterVersion = 0;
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
    if (_disposed) return;
    final normalizedRoute = BrowserProxyState.normalizeExitRoute(exitRoute);
    final hasLiveIntent = _reconciling || _intentVersion > 0;
    final bool nextVpnEnabled;
    if (hasLiveIntent) {
      nextVpnEnabled = _intent.vpnEnabled;
    } else if (_systemVpn != null && _observed.vpnHydrated) {
      nextVpnEnabled = _observed.isVpnRunning;
      if (!nextVpnEnabled && vpnModeEnabled) _persistVpnEnabled(false);
    } else {
      nextVpnEnabled = vpnModeEnabled;
    }
    final nextExitRoute = _exitRouteMutated
        ? _intent.exitRoute
        : normalizedRoute;
    final nextIntent = _intent.copyWith(
      exitRoute: nextExitRoute,
      vpnEnabled: nextVpnEnabled,
    );
    if (_reconciling && _intentVersion == 0 && nextIntent != _intent) {
      _advanceIntentVersion();
    }
    proxyState.updateState(intent: nextIntent);
    _syncProxySettings();
  }

  /// Propagates room node refreshes to an active System VPN and clears the
  /// selected exit node if it was removed from the room or its pinned host key
  /// rotated/emptied (matching Go's `socks.Server.UpdateNodes` and
  /// `tunsession.UpdateNodes`, which keep TUN active in Direct mode).
  void onNodesUpdated(List<RoomNode> nodes) {
    if (_disposed) return;
    if (_intent.vpnEnabled &&
        _systemVpn != null &&
        _observed.isVpnRunning &&
        !_needsVpnTargetRestart) {
      final nextNodes = _socksNodesFromRoomNodes(nodes);
      if (!ExitNetworkSocksLifecycle._sameSocksNodes(
        nextNodes,
        _vpnNodesSynced,
      )) {
        _vpnNodesSynced = nextNodes;
        final wireNodes = <Map<String, String>>[
          for (final node in nextNodes)
            <String, String>{'name': node.name, 'host_key': node.hostKey},
        ];
        unawaited(
          _systemVpn.updateNodes(wireNodes).catchError((_) {
            if (!_disposed && identical(_vpnNodesSynced, nextNodes)) {
              _vpnNodesSynced = null;
            }
          }),
        );
      }
    }
    final selected = _intent.exitNode;
    if (selected == null) return;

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
    if (_intent.vpnEnabled && _systemVpn != null) _cancelIdleHold();
    proxyState.updateState(
      intent: _intent.copyWith(exitNode: null, selectedExitHostKey: null),
    );
    unawaited(_scheduleReconcile());
  }

  /// Updates the System VPN mode flag synchronously (used by UI-only tests).
  void setVpnModeEnabled(bool enabled) {
    if (proxyState.setVpnModeEnabled(enabled)) {
      _persistVpnEnabled(enabled);
    }
  }

  /// Toggles System VPN (TUN) mode ON or OFF, installing the OS VPN profile if
  /// needed, switching active exit routing between SOCKS and System VPN, and
  /// persisting the preference.
  Future<String?> toggleVpnMode(bool enabled) async {
    if (_disposed) return null;
    final nextObserved = _observed.copyWith(
      vpnPermissionDenied: false,
      vpnLastError: null,
    );
    if (_systemVpn == null) {
      proxyState.updateState(
        intent: _intent.copyWith(vpnEnabled: enabled),
        observed: nextObserved,
      );
      _persistVpnEnabled(enabled);
      if (!enabled) _restoreSocksProxyOnTabs();
      return null;
    }

    final version = _advanceIntentVersion();
    proxyState.updateState(
      intent: _intent.copyWith(vpnEnabled: enabled),
      observed: nextObserved,
      vpnBusy: true,
    );
    if (!enabled || _observed.vpnProfileInstalled) {
      _persistVpnEnabled(enabled);
    }
    return _reconcileForVersion(version);
  }

  /// Stops any active System VPN tunnel (e.g. on room disconnect or re-enroll).
  Future<void> stopSystemVpn() async {
    if (_disposed) return;
    final alreadyStopped =
        !_intent.vpnEnabled &&
        _intent.exitNode == null &&
        _intent.selectedExitHostKey == null &&
        !_observed.isVpnRunning &&
        !_reconciling;
    if (alreadyStopped) {
      return;
    }
    final version = _advanceIntentVersion();
    proxyState.updateState(
      intent: _intent.copyWith(
        vpnEnabled: false,
        exitNode: null,
        selectedExitHostKey: null,
      ),
      observed: _observed.copyWith(vpnLastError: null),
    );
    _persistVpnEnabled(false);
    if (_systemVpn != null && (_observed.isVpnRunning || _reconciling)) {
      await _reconcileForVersion(version);
    } else {
      _restoreSocksProxyOnTabs();
    }
  }

  /// Updates the exit routing policy, pushes it to the running SOCKS5 proxy
  /// and/or active System VPN, and persists it to storage.
  void setExitRoute(String route) {
    _exitRouteMutated = true;
    final normalized = BrowserProxyState.normalizeExitRoute(route);
    if (!proxyState.setExitRoute(normalized)) return;
    syncExitRouteToProxy();
    if (_intent.vpnEnabled && _systemVpn != null && _observed.isVpnRunning) {
      unawaited(_scheduleReconcile());
    }
    final storage = _storage;
    if (storage != null) unawaited(storage.saveExitRoute(normalized));
  }

  /// Selects an exit node by [nodeName], or clears the exit node when
  /// [nodeName] is null or empty.
  Future<String?> selectExitNode(String? nodeName) async {
    if (_disposed) return null;
    final nextName = normalizeExitNode(nodeName);
    final usingVpn = _intent.vpnEnabled && _systemVpn != null;

    if (!usingVpn && _socksProxy == null) {
      proxyState.updateState(
        intent: _intent.copyWith(
          exitNode: nextName,
          selectedExitHostKey: _lookupHostKey(nextName),
        ),
      );
      return null;
    }

    var nextObserved = usingVpn
        ? _observed.copyWith(vpnLastError: null)
        : _observed;
    if (nextName != null &&
        proxyState.exitStatus == BrowserExitStatus.udpBlocked) {
      if (usingVpn && sameExitNode(nextName, _observed.vpnActiveExit)) {
        nextObserved = nextObserved.copyWith(
          vpnActiveExit: null,
          vpnExitStatus: BrowserExitStatus.off,
        );
      } else if (!usingVpn &&
          sameExitNode(nextName, _observed.socksActiveExit)) {
        nextObserved = nextObserved.copyWith(
          socksActiveExit: null,
          socksExitStatus: BrowserExitStatus.off,
        );
      }
    }

    final nextIntent = _intent.copyWith(
      exitNode: nextName,
      selectedExitHostKey: _lookupHostKey(nextName),
    );
    final planned = planNextNetworkAction(
      intent: nextIntent,
      observed: nextObserved,
      hasSystemVpn: _systemVpn != null,
      hasSocksProxy: _socksProxy != null,
      isSocksRunning: _socksProxy != null && _socksProxy!.isRunning,
    );
    if (nextIntent == _intent &&
        nextObserved == _observed &&
        planned is NetworkNoopAction) {
      return null;
    }

    if (nextName == null) _lastClearedExitHostKey = _intent.selectedExitHostKey;
    final version = _advanceIntentVersion();
    proxyState.updateState(intent: nextIntent, observed: nextObserved);
    return _reconcileForVersion(version);
  }

  /// Pushes the effective Host-rewrite origin list to the running SOCKS5 proxy
  /// and active System VPN.
  void syncRewriteHostsToProxy() {
    if (_disposed) return;
    final origins = tabState.effectiveRewriteHostOrigins;
    final proxy = _socksProxy;
    if (proxy != null && proxy.isRunning) {
      try {
        proxy.setRewriteHosts(origins);
      } catch (_) {}
    }
    if (_systemVpn != null) {
      _rewriteHostsVersion += 1;
      proxyState.updateState(
        observed: _observed.copyWith(rewriteHostsSyncedForVpn: false),
      );
      if (_intent.vpnEnabled && _observed.isVpnRunning) {
        unawaited(_scheduleReconcile());
      }
    }
  }

  /// Pushes the active exit routing policy to the running SOCKS5 proxy.
  void syncExitRouteToProxy() {
    final proxy = _socksProxy;
    if (_disposed || proxy == null || !proxy.isRunning) return;
    try {
      proxy.setExitRoute(_intent.exitRoute);
    } catch (_) {}
  }

  void _syncProxySettings() {
    syncRewriteHostsToProxy();
    if (_intent.exitRoute.isNotEmpty) syncExitRouteToProxy();
  }

  /// Clears any selected exit node and its cached host key back to Off.
  void clearExitSelection() {
    if (_disposed) return;
    _advanceIntentVersion();
    final clearingVpn = _intent.vpnEnabled && _systemVpn != null;
    if (clearingVpn) _cancelIdleHold();
    final nextObserved = clearingVpn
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

  /// Re-applies the currently selected exit node to the running SOCKS5 proxy
  /// (e.g. after a proxy restart), clearing the selection to Off if applying
  /// fails.
  Future<String?> syncExitNodeToProxy() async {
    final proxy = _socksProxy;
    if (_disposed || proxy == null || !proxy.isRunning) return null;
    if (_intent.exitNode == null) return null;
    final version = _advanceIntentVersion();
    proxyState.updateState(
      observed: _observed.copyWith(
        socksActiveExit: null,
        socksExitStatus: BrowserExitStatus.off,
      ),
    );
    return _reconcileForVersion(version);
  }

  String? _lookupHostKey(String? name) {
    if (name == null) return null;
    final lower = name.toLowerCase();
    for (final node in libraryState.nodes) {
      if (node.name.toLowerCase() == lower) return node.hostKey;
    }
    return null;
  }

  int _advanceIntentVersion() {
    _intentVersion += 1;
    _completeActiveWaiter(null);
    final preempt = _socksPreemptCompleter;
    if (preempt != null && !preempt.isCompleted) preempt.complete();
    return _intentVersion;
  }

  Future<String?> _reconcileForVersion(int version) {
    final completer = Completer<String?>();
    _activeWaiter = completer;
    _activeWaiterVersion = version;
    unawaited(_scheduleReconcile());
    return completer.future;
  }

  void _completeActiveWaiter(String? error, {int? maxVersion}) {
    final waiter = _activeWaiter;
    if (waiter == null) return;
    if (maxVersion != null && _activeWaiterVersion > maxVersion) return;
    _activeWaiter = null;
    if (!waiter.isCompleted) waiter.complete(error);
  }

  Future<void> _scheduleReconcile() async {
    if (_disposed || _reconciling) return;
    await _reconcileLoop();
  }

  Future<void> _reconcileLoop() async {
    _reconciling = true;
    NetworkReconcileAction? lastFailedAction;
    var consecutiveActionFailures = 0;
    try {
      while (!_disposed) {
        final version = _intentVersion;
        final socksProxy = _socksProxy;
        final action = planNextNetworkAction(
          intent: _intent,
          observed: _observed,
          hasSystemVpn: _systemVpn != null,
          hasSocksProxy: socksProxy != null,
          isSocksRunning: socksProxy != null && socksProxy.isRunning,
          needsVpnRestart: _needsVpnTargetRestart,
        );
        if (action is NetworkNoopAction) {
          _completeActiveWaiter(null, maxVersion: version);
          break;
        }
        final err = await _executeAction(
          action,
          version: version,
          socksProxy: socksProxy,
        );
        if (_disposed) return;
        if (err != null) {
          _completeActiveWaiter(
            _intentVersion == version ? err : null,
            maxVersion: version,
          );
          if (_intentVersion == version) {
            if (action == lastFailedAction) {
              consecutiveActionFailures += 1;
            } else {
              lastFailedAction = action;
              consecutiveActionFailures = 1;
            }
            if (consecutiveActionFailures >= _maxConsecutiveActionFailures) {
              break;
            }
          } else {
            lastFailedAction = null;
            consecutiveActionFailures = 0;
          }
        } else {
          lastFailedAction = null;
          consecutiveActionFailures = 0;
          if (_intentVersion != version) {
            _completeActiveWaiter(null, maxVersion: version);
          }
        }
      }
    } finally {
      _reconciling = false;
      if (!_disposed) {
        proxyState.updateState(vpnBusy: false, vpnStarting: false);
      }
      _completeActiveWaiter(null);
    }
  }

  Future<String?> _executeAction(
    NetworkReconcileAction action, {
    required int version,
    required BrowserSocksProxy? socksProxy,
  }) => switch (action) {
    NetworkNoopAction() => Future<String?>.value(),
    InstallVpnProfileAction() => _executeInstallVpnProfile(version),
    StartSystemVpnAction() => _executeStartSystemVpn(
      action,
      version,
      socksProxy,
    ),
    StopSystemVpnAction() => _executeStopSystemVpn(),
    SetVpnExitAction() => _executeSetVpnExit(action, version),
    SetVpnRoutePolicyAction() => _executeSetVpnRoutePolicy(action, version),
    SyncVpnRewriteHostsAction() => _executeSyncVpnRewriteHosts(version),
    EnsureSocksProxyAction() => _executeEnsureSocksProxy(version),
    SetSocksExitAction() => _executeSetSocksExit(action, version, socksProxy!),
  };

  Future<String?> _executeInstallVpnProfile(int version) async {
    _vpnInstallAttemptedVersion = version;
    proxyState.updateState(vpnBusy: true);
    try {
      final result = await _systemVpn!.installProfile();
      if (_disposed) return null;
      if (result == SystemVpnInstallResult.denied) {
        proxyState.updateState(
          intent: _intent.copyWith(vpnEnabled: false),
          observed: _observed.copyWith(vpnPermissionDenied: true),
        );
        _persistVpnEnabled(false);
        _restoreSocksProxyOnTabs();
        return null;
      }
      if (result == SystemVpnInstallResult.unavailable) {
        const msg = 'System VPN is not available on this device.';
        proxyState.updateState(
          intent: _intent.copyWith(vpnEnabled: false),
          observed: _observed.copyWith(vpnLastError: msg),
        );
        _persistVpnEnabled(false);
        _restoreSocksProxyOnTabs();
        return msg;
      }
      proxyState.updateState(
        observed: _observed.copyWith(
          vpnProfileInstalled: true,
          vpnPermissionDenied: false,
        ),
      );
      if (_intent.vpnEnabled) _persistVpnEnabled(true);
      return null;
    } catch (error) {
      if (_disposed) return null;
      final errMsg = _formatError(error);
      if (_intentVersion == version) {
        proxyState.updateState(
          intent: _intent.copyWith(vpnEnabled: false),
          observed: _observed.copyWith(vpnLastError: errMsg),
        );
        _persistVpnEnabled(false);
        _restoreSocksProxyOnTabs();
      }
      return errMsg;
    }
  }

  Future<String?> _executeStartSystemVpn(
    StartSystemVpnAction action,
    int version,
    BrowserSocksProxy? socksProxy,
  ) async {
    final targetNode = normalizeExitNode(action.exitNode);

    proxyState.updateState(
      observed: _observed.copyWith(vpnLastError: null),
      vpnBusy: true,
    );

    if (action.clearSocksExit && socksProxy != null && socksProxy.isRunning) {
      var clearedSocks = false;
      try {
        await socksProxy.setExitAsync('');
        clearedSocks = true;
      } catch (_) {}
      if (_disposed) return null;
      if (clearedSocks) {
        proxyState.updateState(
          observed: _observed.copyWith(
            socksActiveExit: null,
            socksExitStatus: BrowserExitStatus.off,
          ),
        );
      }
      if (_intentVersion != version || !_intent.vpnEnabled) return null;
    }

    unawaited(tabState.clearProxyOnTabs());
    proxyState.updateState(vpnStarting: true);

    final startRoutePolicy = _intent.exitRoute;
    final startTarget = _currentRoomTarget();
    final config = buildVpnStartConfig(action.exitNode);
    if (config == null) {
      const errMsg = 'Room credentials unavailable.';
      _rollbackVpnDisconnect(version: version, errMsg: errMsg);
      return errMsg;
    }

    try {
      final snapshot = await _systemVpn!.start(config);
      if (_disposed) return null;
      if (!snapshot.status.isActive) {
        final errMsg = snapshot.lastError ?? 'System VPN failed to start.';
        _rollbackVpnDisconnect(
          version: version,
          errMsg: errMsg,
          profileInstalled: snapshot.profileInstalled,
        );
        return errMsg;
      }
      if (startTarget != null && startTarget.identityKey.isNotEmpty) {
        _startedVpnTarget = startTarget;
      }
      _vpnNodesSynced = _socksNodesFromWireNodes(config.nodes);
      _applyActiveVpnSnapshot(
        snapshot,
        targetNode: targetNode,
        version: version,
        routePolicy: startRoutePolicy,
        resetRewriteSync: true,
      );
      return null;
    } on SystemVpnProfileNotInstalledException catch (error) {
      if (_disposed) return null;
      if (_intentVersion == version &&
          _intent.vpnEnabled &&
          _vpnInstallAttemptedVersion != version) {
        _vpnInstallAttemptedVersion = version;
        _cancelIdleHold();
        _startedVpnTarget = null;
        _vpnNodesSynced = null;
        proxyState.updateState(
          observed: _disconnectedVpnObserved(
            profileInstalled: false,
          ).copyWith(vpnLastError: null),
          vpnStarting: false,
        );
        return null;
      }
      final errMsg = _formatError(error);
      _rollbackVpnDisconnect(
        version: version,
        errMsg: errMsg,
        profileInstalled: false,
      );
      return errMsg;
    } catch (error) {
      if (_disposed) return null;
      final errMsg = _formatError(error);
      _rollbackVpnDisconnect(version: version, errMsg: errMsg);
      return errMsg;
    }
  }

  void _applyActiveVpnSnapshot(
    SystemVpnSnapshot snapshot, {
    required String? targetNode,
    required int version,
    String? routePolicy,
    bool resetRewriteSync = false,
  }) {
    _cancelIdleHold();
    final activeExit = targetNode == null
        ? null
        : (snapshot.exitNodeName ?? targetNode);
    final exitStatus = activeExit == null
        ? BrowserExitStatus.off
        : net_state.resolveExitStatusFromVpnSnapshot(snapshot);
    proxyState.updateState(
      intent: (targetNode == null && _intentVersion == version)
          ? _intent.copyWith(selectedExitHostKey: null)
          : null,
      observed: _observed.copyWith(
        vpnProfileInstalled:
            snapshot.profileInstalled || _observed.vpnProfileInstalled,
        vpnStatus: snapshot.status,
        vpnActiveExit: activeExit,
        vpnExitStatus: exitStatus,
        vpnRoutePolicy: routePolicy ?? _observed.vpnRoutePolicy,
        vpnLastError: null,
        rewriteHostsSyncedForVpn: resetRewriteSync
            ? false
            : _observed.rewriteHostsSyncedForVpn,
      ),
      vpnStarting: false,
    );
  }

  NetworkObserved _disconnectedVpnObserved({
    String? lastError,
    bool? profileInstalled,
  }) => _observed.copyWith(
    vpnProfileInstalled: profileInstalled ?? _observed.vpnProfileInstalled,
    vpnStatus: SystemVpnStatus.disconnected,
    vpnActiveExit: null,
    vpnExitStatus: BrowserExitStatus.off,
    vpnRoutePolicy: '',
    vpnLastError: lastError ?? _observed.vpnLastError,
    rewriteHostsSyncedForVpn: false,
  );

  void _rollbackVpnDisconnect({
    required int version,
    String? errMsg,
    bool? profileInstalled,
  }) {
    _cancelIdleHold();
    _startedVpnTarget = null;
    _vpnNodesSynced = null;
    final currentVersion = _intentVersion == version;
    proxyState.updateState(
      intent: currentVersion
          ? _intent.copyWith(
              vpnEnabled: false,
              exitNode: null,
              selectedExitHostKey: null,
            )
          : null,
      observed: _disconnectedVpnObserved(
        lastError: currentVersion ? errMsg : null,
        profileInstalled: profileInstalled,
      ),
      vpnStarting: false,
    );
    if (currentVersion) {
      _persistVpnEnabled(false);
    }
    if (currentVersion || !_intent.vpnEnabled) {
      _restoreSocksProxyOnTabs();
    }
  }

  Future<String?> _executeStopSystemVpn() async {
    _cancelIdleHold();
    proxyState.updateState(vpnBusy: true, vpnStarting: false);
    try {
      await _systemVpn!.stop();
    } catch (_) {}
    if (_disposed) return null;
    _startedVpnTarget = null;
    _vpnNodesSynced = null;
    proxyState.updateState(observed: _disconnectedVpnObserved());
    if (!_intent.vpnEnabled) _restoreSocksProxyOnTabs();
    return null;
  }

  Future<String?> _executeSetVpnExit(
    SetVpnExitAction action,
    int version,
  ) async {
    final targetNode = normalizeExitNode(action.nodeName);
    final prevObservedExit = _observed.vpnActiveExit;
    proxyState.updateState(observed: _observed.copyWith(vpnLastError: null));
    try {
      final snapshot = await _systemVpn!.setExit(action.nodeName);
      if (_disposed) return null;
      if (!snapshot.status.isActive) {
        final errMsg = snapshot.lastError ?? 'System VPN disconnected.';
        _rollbackVpnDisconnect(
          version: version,
          errMsg: errMsg,
          profileInstalled: snapshot.profileInstalled,
        );
        return errMsg;
      }
      _applyActiveVpnSnapshot(
        snapshot,
        targetNode: targetNode,
        version: version,
      );
      return null;
    } catch (error) {
      if (_disposed) return null;
      final errMsg = _formatError(error);
      if (_intentVersion != version) return null;
      if (!_observed.isVpnRunning) {
        _rollbackVpnDisconnect(version: version, errMsg: errMsg);
        return errMsg;
      }
      if (targetNode == null) {
        // Clearing exit failed: restore previous exit node instead of Direct.
        proxyState.updateState(
          intent: _intent.copyWith(
            exitNode: prevObservedExit,
            selectedExitHostKey:
                _lookupHostKey(prevObservedExit) ?? _lastClearedExitHostKey,
          ),
        );
        return errMsg;
      }
      // Go's tunsession.SetExit keeps TUN active in Direct mode on error.
      _cancelIdleHold();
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

  Future<String?> _runVpnConnectedSideEffect({
    required int version,
    required String label,
    required Future<void> Function() run,
    required void Function() onSuccess,
  }) async {
    Object? caughtError;
    try {
      await run();
    } catch (error) {
      caughtError = error;
    }
    if (_disposed) return null;
    if (!_observed.isVpnRunning) {
      if (_intentVersion == version && _intent.vpnEnabled) {
        _rollbackVpnDisconnect(
          version: version,
          errMsg:
              _observed.vpnLastError ??
              (caughtError == null ? null : _formatError(caughtError)),
        );
      }
      return null;
    }
    if (caughtError != null) {
      final errMsg = _formatError(caughtError);
      debugPrint('tunn.sh: VPN $label failed: $errMsg');
      return errMsg;
    }
    onSuccess();
    return null;
  }

  Future<String?> _executeSetVpnRoutePolicy(
    SetVpnRoutePolicyAction action,
    int version,
  ) => _runVpnConnectedSideEffect(
    version: version,
    label: 'setRoutePolicy',
    run: () => _systemVpn!.setRoutePolicy(action.routePolicy),
    onSuccess: () {
      proxyState.updateState(
        observed: _observed.copyWith(vpnRoutePolicy: action.routePolicy),
      );
    },
  );

  Future<String?> _executeSyncVpnRewriteHosts(int version) {
    final rewriteVersion = _rewriteHostsVersion;
    return _runVpnConnectedSideEffect(
      version: version,
      label: 'setRewriteHosts',
      run: () =>
          _systemVpn!.setRewriteHosts(tabState.effectiveRewriteHostOrigins),
      onSuccess: () {
        if (_rewriteHostsVersion == rewriteVersion) {
          proxyState.updateState(
            observed: _observed.copyWith(rewriteHostsSyncedForVpn: true),
          );
        }
      },
    );
  }

  Future<String?> _executeEnsureSocksProxy(int version) async {
    await _ensureSocksProxyStarted();
    if (_disposed || _intentVersion != version || _intent.vpnEnabled) {
      return null;
    }
    final socksProxy = _socksProxy;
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
    final proxyEndpoint = proxy.endpoint;
    final preempt = Completer<void>();
    _socksPreemptCompleter = preempt;

    final resultCompleter = Completer<({String? rawStatus, Object? error})>();
    unawaited(
      proxy
          .setExitAsync(action.nodeName)
          .then(
            (raw) {
              if (!resultCompleter.isCompleted) {
                resultCompleter.complete((rawStatus: raw, error: null));
              }
            },
            onError: (Object err) {
              if (!resultCompleter.isCompleted) {
                resultCompleter.complete((rawStatus: null, error: err));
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
    if (_disposed) return null;
    if (_intentVersion != version) {
      _trackPreemptedSocksExit(
        resultCompleter.future,
        targetNode,
        proxy: proxy,
        expectedEndpoint: proxyEndpoint,
      );
      return null;
    }

    final outcome = await resultCompleter.future;
    if (_disposed) return null;
    if (_intentVersion != version) {
      _handleLateSocksExitOutcome(
        outcome,
        targetNode,
        proxy: proxy,
        expectedEndpoint: proxyEndpoint,
      );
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

    proxyState.updateState(
      observed: _observed.copyWith(
        socksActiveExit: targetNode,
        socksExitStatus: BrowserExitStatus.fromBridgeStatus(
          outcome.rawStatus ?? '',
          hasNode: targetNode != null,
        ),
      ),
    );
    return null;
  }

  void _trackPreemptedSocksExit(
    Future<({String? rawStatus, Object? error})> future,
    String? targetNode, {
    required BrowserSocksProxy proxy,
    required TunnSocksEndpoint? expectedEndpoint,
  }) {
    unawaited(
      future.then(
        (outcome) => _handleLateSocksExitOutcome(
          outcome,
          targetNode,
          proxy: proxy,
          expectedEndpoint: expectedEndpoint,
        ),
      ),
    );
  }

  void _handleLateSocksExitOutcome(
    ({String? rawStatus, Object? error}) outcome,
    String? targetNode, {
    required BrowserSocksProxy proxy,
    required TunnSocksEndpoint? expectedEndpoint,
  }) {
    if (_disposed || outcome.error != null) return;
    if (!proxy.isRunning || proxy.endpoint != expectedEndpoint) return;
    final nextStatus = BrowserExitStatus.fromBridgeStatus(
      outcome.rawStatus ?? '',
      hasNode: targetNode != null,
    );
    if (!sameExitNode(_observed.socksActiveExit, targetNode) ||
        _observed.socksExitStatus != nextStatus) {
      proxyState.updateState(
        observed: _observed.copyWith(
          socksActiveExit: targetNode,
          socksExitStatus: nextStatus,
        ),
      );
    }
    if (!_intent.vpnEnabled && !sameExitNode(_intent.exitNode, targetNode)) {
      unawaited(_scheduleReconcile());
    }
  }

  Future<void> _hydrateVpnState() async {
    final vpn = _systemVpn;
    if (vpn == null || _disposed) return;
    final SystemVpnSnapshot snapshot;
    try {
      snapshot = await vpn.getState();
    } catch (_) {
      if (!_disposed) {
        proxyState.updateState(observed: _observed.copyWith(vpnHydrated: true));
      }
      return;
    }
    if (_disposed) return;
    if (_reconciling || _intentVersion > 0) {
      proxyState.updateState(
        observed: _observed.copyWith(
          vpnHydrated: true,
          vpnProfileInstalled:
              snapshot.profileInstalled || _observed.vpnProfileInstalled,
        ),
      );
      return;
    }

    _cancelIdleHold();
    final activeExit = snapshot.status.isActive ? snapshot.exitNodeName : null;
    final nextObserved = _observed.copyWith(
      vpnHydrated: true,
      vpnProfileInstalled: snapshot.profileInstalled,
      vpnStatus: snapshot.status,
      vpnActiveExit: activeExit,
      vpnExitStatus: activeExit != null
          ? net_state.resolveExitStatusFromVpnSnapshot(snapshot)
          : BrowserExitStatus.off,
      vpnRoutePolicy: snapshot.routePolicy,
      rewriteHostsSyncedForVpn: false,
    );

    if (snapshot.status.isActive) {
      _adoptActiveVpnSnapshot(
        snapshot,
        observed: nextObserved,
        adoptEnabledAndClearTabs: true,
        persistWhenEnabled: false,
      );
      if (snapshot.status == SystemVpnStatus.connected) {
        unawaited(_scheduleReconcile());
      }
    } else {
      _vpnNodesSynced = null;
      final wasEnabled = _intent.vpnEnabled;
      proxyState.updateState(
        intent: _intent.copyWith(vpnEnabled: false),
        observed: nextObserved,
      );
      if (wasEnabled) _persistVpnEnabled(false);
    }
  }

  void _handleVpnSnapshot(SystemVpnSnapshot snapshot) {
    if (_disposed) return;
    final wasRunning = _observed.isVpnRunning;
    final wasConnected = _observed.isVpnConnected;
    final isDisconnected =
        snapshot.status == SystemVpnStatus.disconnected ||
        snapshot.status == SystemVpnStatus.invalid;
    final isConnected = snapshot.status == SystemVpnStatus.connected;

    String? nextActiveExit = _observed.vpnActiveExit;
    BrowserExitStatus nextExitStatus = _observed.vpnExitStatus;
    if (isDisconnected) {
      _startedVpnTarget = null;
      _vpnNodesSynced = null;
      nextActiveExit = null;
      nextExitStatus = BrowserExitStatus.off;
    } else if (snapshot.exitNodeName != null) {
      nextActiveExit = snapshot.exitNodeName;
      nextExitStatus = net_state.resolveExitStatusFromVpnSnapshot(snapshot);
    } else if (isConnected) {
      final keepCurrent =
          _intent.vpnEnabled &&
          _intent.exitNode != null &&
          sameExitNode(_intent.exitNode, _observed.vpnActiveExit);
      nextActiveExit = keepCurrent ? _observed.vpnActiveExit : null;
      nextExitStatus = keepCurrent
          ? net_state.resolveExitStatusFromVpnSnapshot(snapshot)
          : BrowserExitStatus.off;
    }

    final isRawIdle = snapshot.exitStatus.trim().toLowerCase() == 'idle';
    final shouldHoldActiveLabel =
        isConnected &&
        !isDisconnected &&
        isRawIdle &&
        nextActiveExit != null &&
        sameExitNode(nextActiveExit, _observed.vpnActiveExit) &&
        _isActiveExitStatus(_observed.vpnExitStatus);
    if (shouldHoldActiveLabel) {
      nextExitStatus = _observed.vpnExitStatus;
      if (_idleHoldTimer == null ||
          !sameExitNode(_idleHoldNode, nextActiveExit)) {
        _cancelIdleHold();
        _idleHoldNode = nextActiveExit;
        _idleHoldTimer = Timer(_idleDegradeHoldDuration, () {
          final heldNode = _idleHoldNode;
          _idleHoldTimer = null;
          _idleHoldNode = null;
          if (_disposed) return;
          if (_observed.isVpnConnected &&
              heldNode != null &&
              sameExitNode(_observed.vpnActiveExit, heldNode) &&
              _isActiveExitStatus(_observed.vpnExitStatus)) {
            proxyState.updateState(
              observed: _observed.copyWith(
                vpnExitStatus: BrowserExitStatus.connecting,
              ),
            );
          }
        });
      }
    } else {
      _cancelIdleHold();
    }

    String? nextLastError = _observed.vpnLastError;
    if (isConnected) {
      nextLastError = null;
    } else if (isDisconnected) {
      final err = snapshot.lastError?.trim();
      if (err != null && err.isNotEmpty) nextLastError = err;
    }

    final nextObserved = _observed.copyWith(
      vpnProfileInstalled: snapshot.profileInstalled,
      vpnStatus: snapshot.status,
      vpnActiveExit: nextActiveExit,
      vpnExitStatus: nextExitStatus,
      vpnRoutePolicy: isDisconnected
          ? ''
          : isConnected
          ? snapshot.routePolicy
          : (snapshot.routePolicy.isNotEmpty
                ? snapshot.routePolicy
                : _observed.vpnRoutePolicy),
      vpnLastError: nextLastError,
      rewriteHostsSyncedForVpn: isConnected && wasConnected
          ? _observed.rewriteHostsSyncedForVpn
          : false,
    );

    if (_reconciling) {
      proxyState.updateState(observed: nextObserved);
      return;
    }

    if (isDisconnected) {
      if (_intent.vpnEnabled || wasRunning) {
        proxyState.updateState(
          intent: _intent.copyWith(
            vpnEnabled: false,
            exitNode: null,
            selectedExitHostKey: null,
          ),
          observed: nextObserved,
        );
        _persistVpnEnabled(false);
        _restoreSocksProxyOnTabs();
      } else {
        proxyState.updateState(observed: nextObserved);
      }
      return;
    }

    final NetworkIntent nextIntent;
    if (snapshot.status.isActive) {
      nextIntent = _adoptActiveVpnSnapshot(
        snapshot,
        observed: nextObserved,
        adoptEnabledAndClearTabs: !wasRunning || (isConnected && !wasConnected),
        persistWhenEnabled: true,
      );
    } else {
      nextIntent = _intent;
      proxyState.updateState(intent: nextIntent, observed: nextObserved);
    }
    if (isConnected &&
        nextIntent.vpnEnabled &&
        (!nextObserved.rewriteHostsSyncedForVpn ||
            nextObserved.vpnRoutePolicy != nextIntent.exitRoute)) {
      unawaited(_scheduleReconcile());
    }
  }

  NetworkIntent _adoptActiveVpnSnapshot(
    SystemVpnSnapshot snapshot, {
    required NetworkObserved observed,
    required bool adoptEnabledAndClearTabs,
    required bool persistWhenEnabled,
  }) {
    final target = _currentRoomTarget();
    if (target != null && target.identityKey.isNotEmpty) {
      _startedVpnTarget ??= target;
    }
    var nextIntent = _intent;
    var shouldPersistVpn = false;
    if (adoptEnabledAndClearTabs && !nextIntent.vpnEnabled) {
      nextIntent = nextIntent.copyWith(vpnEnabled: true);
      shouldPersistVpn = persistWhenEnabled;
    }
    if (snapshot.exitNodeName != null && nextIntent.exitNode == null) {
      nextIntent = nextIntent.copyWith(exitNode: snapshot.exitNodeName);
    }
    proxyState.updateState(intent: nextIntent, observed: observed);
    if (shouldPersistVpn) _persistVpnEnabled(true);
    if (adoptEnabledAndClearTabs) unawaited(tabState.clearProxyOnTabs());
    return nextIntent;
  }

  void _persistVpnEnabled(bool enabled) {
    final storage = _storage;
    if (storage != null) unawaited(storage.saveVpnModeEnabled(enabled));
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

  void _cancelIdleHold() {
    _idleHoldTimer?.cancel();
    _idleHoldTimer = null;
    _idleHoldNode = null;
  }

  void dispose() {
    _disposed = true;
    _cancelIdleHold();
    unawaited(_vpnSubscription?.cancel());
    _vpnSubscription = null;
    final proxy = _socksProxy;
    if (proxy != null && proxy.isRunning) {
      proxy.stop();
    }
    _startedTarget = null;
    _startedVpnTarget = null;
    _socksNodesSynced = null;
    _vpnNodesSynced = null;
    final preempt = _socksPreemptCompleter;
    if (preempt != null && !preempt.isCompleted) preempt.complete();
    _completeActiveWaiter(null);
  }
}
