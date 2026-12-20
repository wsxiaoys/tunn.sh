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
import 'package:tunn_app/features/room/domain/room_info.dart';

/// Coordinates exit-node selection, SOCKS5 proxy synchronization, Host-rewrite
/// propagation, and OS-level System VPN (TUN) transitions on behalf of
/// [BrowserWorkspaceController].
class ExitNetworkCoordinator {
  ExitNetworkCoordinator({
    required this.proxyState,
    required this.tabState,
    required this.libraryState,
    this._storage,
    this._socksProxy,
    SystemVpnService? systemVpn,
    this._buildVpnStartConfig,
  }) : _systemVpn = systemVpn {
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
  bool _vpnHydrated = false;
  bool _vpnRunning = false;
  bool _vpnConnected = false;
  int _vpnTransitionCount = 0;
  String? _selectedExitHostKey;
  bool _disposed = false;

  bool get _vpnTransitionInFlight => _vpnTransitionCount > 0;

  /// Maps a [SystemVpnSnapshot] to the corresponding [BrowserExitStatus] when
  /// an exit node is selected.
  static BrowserExitStatus resolveExitStatusFromVpnSnapshot(
    SystemVpnSnapshot snapshot,
  ) {
    if (snapshot.exitStatus.isNotEmpty) {
      return BrowserExitStatus.fromBridgeStatus(
        snapshot.exitStatus,
        hasNode: true,
      );
    }
    return snapshot.status == SystemVpnStatus.connected
        ? BrowserExitStatus.directWan
        : BrowserExitStatus.connecting;
  }

  /// Applies persisted exit-route and VPN-mode preferences and syncs them to
  /// any already-running proxy.
  void hydratePersisted({
    required String exitRoute,
    required bool vpnModeEnabled,
  }) {
    if (_disposed) {
      return;
    }
    proxyState.setExitRoute(exitRoute);
    if (_systemVpn != null && _vpnHydrated) {
      if (_vpnRunning) {
        proxyState.setVpnModeEnabled(true);
      } else {
        proxyState.setVpnModeEnabled(false);
        if (vpnModeEnabled && _storage != null) {
          unawaited(_storage.saveVpnModeEnabled(false));
        }
      }
    } else {
      proxyState.setVpnModeEnabled(vpnModeEnabled);
    }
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
    if (proxyState.vpnModeEnabled && _systemVpn != null && _vpnRunning) {
      final wireNodes = <Map<String, String>>[
        for (final node in nodes)
          <String, String>{'name': node.name, 'host_key': node.hostKey},
      ];
      unawaited(_systemVpn.updateNodes(wireNodes).catchError((_) {}));
    }
    final selected = proxyState.exitNodeName;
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
      _selectedExitHostKey = null;
      proxyState.clearExitSelection();
      return;
    }
    final pinned = _selectedExitHostKey;
    if (pinned == null) {
      _selectedExitHostKey = match.hostKey;
    } else if (pinned.isNotEmpty &&
        (match.hostKey.trim().isEmpty || match.hostKey != pinned)) {
      _selectedExitHostKey = null;
      proxyState.clearExitSelection();
    }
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
      final exitGen = proxyState.exitGeneration;
      proxyState.setVpnModeEnabled(false);
      proxyState.setVpnPermissionDenied(false);
      proxyState.setVpnLastError(null);
      if (storage != null) {
        unawaited(storage.saveVpnModeEnabled(false));
      }
      proxyState.setVpnBusy(true);
      try {
        if (_systemVpn != null) {
          await _stopVpnAndRestoreProxy();
        } else {
          _restoreSocksProxyOnTabs();
        }
        if (_disposed ||
            proxyState.vpnModeEnabled ||
            proxyState.exitGeneration != exitGen) {
          return null;
        }
        final selected = proxyState.exitNodeName;
        if (selected != null && _socksProxy != null) {
          if (!_socksProxy.isRunning) {
            final ensured = await _ensureRunningSocksProxyForExit(
              generation: exitGen,
              requireVpnDisabled: true,
            );
            if (!ensured.ready) {
              return ensured.error;
            }
          }
          return await syncExitNodeToProxy();
        }
        return null;
      } finally {
        if (!_disposed) {
          proxyState.setVpnBusy(false);
        }
      }
    }

    proxyState.setVpnPermissionDenied(false);
    proxyState.setVpnLastError(null);
    final vpn = _systemVpn;
    if (vpn == null) {
      proxyState.setVpnModeEnabled(true);
      if (storage != null) {
        unawaited(storage.saveVpnModeEnabled(true));
      }
      return null;
    }

    proxyState.setVpnBusy(true);
    try {
      if (!proxyState.vpnProfileInstalled) {
        final result = await vpn.installProfile();
        if (_disposed) {
          return null;
        }
        if (result == SystemVpnInstallResult.denied) {
          proxyState.setVpnModeEnabled(false);
          proxyState.setVpnPermissionDenied(true);
          if (storage != null) {
            unawaited(storage.saveVpnModeEnabled(false));
          }
          return null;
        }
        if (result == SystemVpnInstallResult.unavailable) {
          const unavailableMsg = 'System VPN is not available on this device.';
          proxyState.setVpnModeEnabled(false);
          proxyState.setVpnLastError(unavailableMsg);
          if (storage != null) {
            unawaited(storage.saveVpnModeEnabled(false));
          }
          return unavailableMsg;
        }
        proxyState.markVpnProfileInstalled();
      }

      final proxy = _socksProxy;
      if (proxy != null && proxy.isRunning) {
        try {
          await proxy.setExitAsync('');
        } catch (_) {
          // Best-effort clear of SOCKS exit before starting System VPN.
        }
        if (_disposed) {
          return null;
        }
      }

      proxyState.setVpnModeEnabled(true);
      if (storage != null) {
        unawaited(storage.saveVpnModeEnabled(true));
      }

      unawaited(tabState.clearProxyOnTabs());
      final err = await _startOrSwitchSystemVpn(proxyState.exitNodeName ?? '');
      if (_disposed) {
        return null;
      }
      if (err != null) {
        proxyState.setVpnModeEnabled(false);
        if (storage != null) {
          unawaited(storage.saveVpnModeEnabled(false));
        }
        _restoreSocksProxyOnTabs();
        proxyState.setVpnLastError(err);
        return err;
      }
      return null;
    } catch (error) {
      final errMsg = _formatError(error);
      if (!_disposed) {
        proxyState.setVpnModeEnabled(false);
        if (storage != null) {
          unawaited(storage.saveVpnModeEnabled(false));
        }
        _restoreSocksProxyOnTabs();
        proxyState.setVpnLastError(errMsg);
      }
      return errMsg;
    } finally {
      if (!_disposed) {
        proxyState.setVpnBusy(false);
      }
    }
  }

  /// Stops any active System VPN tunnel (e.g. on room disconnect or re-enroll).
  Future<void> stopSystemVpn() async {
    _selectedExitHostKey = null;
    proxyState.setVpnModeEnabled(false);
    final storage = _storage;
    if (storage != null) {
      unawaited(storage.saveVpnModeEnabled(false));
    }
    proxyState.setVpnStatus(SystemVpnStatus.disconnected);
    proxyState.setVpnLastError(null);
    proxyState.clearExitSelection();
    if (_systemVpn != null) {
      await _stopVpnAndRestoreProxy();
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
    if (proxyState.vpnModeEnabled && _systemVpn != null && _vpnRunning) {
      unawaited(_systemVpn.setRoutePolicy(normalized).catchError((_) {}));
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
    final trimmed = nodeName?.trim();
    final nextName = (trimmed == null || trimmed.isEmpty) ? null : trimmed;
    final prevName = proxyState.exitNodeName;
    final prevStatus = proxyState.exitStatus;

    String? lookupHostKey(String? name) {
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

    if (proxyState.vpnModeEnabled && _systemVpn != null) {
      if (nextName == null) {
        if (_vpnRunning) {
          if (prevName == null && prevStatus == BrowserExitStatus.off) {
            return null;
          }
          return _startOrSwitchSystemVpn('');
        }
        _selectedExitHostKey = null;
        unawaited(tabState.clearProxyOnTabs());
        return _startOrSwitchSystemVpn('');
      }
      if (nextName == prevName &&
          prevStatus != BrowserExitStatus.off &&
          prevStatus != BrowserExitStatus.udpBlocked &&
          _vpnRunning) {
        return null;
      }
      _selectedExitHostKey = lookupHostKey(nextName);
      if (!_vpnRunning) {
        unawaited(tabState.clearProxyOnTabs());
      }
      return _startOrSwitchSystemVpn(nextName);
    }

    final proxy = _socksProxy;
    if (proxy == null) {
      // No native proxy wired (e.g. UI-only tests): update local state directly.
      _selectedExitHostKey = lookupHostKey(nextName);
      proxyState.selectExitNode(nextName);
      return null;
    }

    if (nextName == prevName &&
        ((nextName == null && prevStatus == BrowserExitStatus.off) ||
            (nextName != null &&
                prevStatus != BrowserExitStatus.off &&
                prevStatus != BrowserExitStatus.udpBlocked))) {
      return null;
    }

    _selectedExitHostKey = lookupHostKey(nextName);
    final optimisticStatus = nextName == null
        ? BrowserExitStatus.off
        : BrowserExitStatus.connecting;
    final generation = proxyState.setExitState(
      nodeName: nextName,
      status: optimisticStatus,
    );

    if (!proxy.isRunning) {
      if (nextName == null) {
        return null;
      }
      // Start the local SOCKS5 proxy on demand so selecting an exit node from
      // the Room NetworkSheet (before opening BrowserPage) actually connects
      // instead of staying stuck in connecting.
      final ensured = await _ensureRunningSocksProxyForExit(
        generation: generation,
      );
      if (!ensured.ready) {
        return ensured.error;
      }
    }

    try {
      final rawStatus = await proxy.setExitAsync(nextName ?? '');
      if (_disposed) {
        return null;
      }
      final resolved = BrowserExitStatus.fromBridgeStatus(
        rawStatus,
        hasNode: nextName != null,
      );
      proxyState.completeExitState(
        generation: generation,
        nodeName: nextName,
        status: resolved,
      );
      return null;
    } catch (error) {
      if (_disposed) {
        return null;
      }
      // Go clears the failed exit selection so traffic stays direct; mirror
      // that state (Off) rather than rolling back to a closed previous node or
      // stranding in connecting. If a newer selection already superseded this
      // call, ignore the stale error so no stale toast appears.
      final applied = proxyState.completeExitState(
        generation: generation,
        nodeName: null,
        status: BrowserExitStatus.off,
      );
      if (!applied) {
        return null;
      }
      _selectedExitHostKey = null;
      return _formatError(error);
    }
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
        proxyState.exitStatus != BrowserExitStatus.connecting &&
        !proxyState.vpnModeEnabled) {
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
    if (proxyState.vpnModeEnabled && _systemVpn != null && _vpnRunning) {
      unawaited(_systemVpn.setRewriteHosts(origins).catchError((_) {}));
    }
  }

  /// Pushes the active exit routing policy to the running SOCKS5 proxy.
  void syncExitRouteToProxy() {
    final proxy = _socksProxy;
    if (_disposed || proxy == null || !proxy.isRunning) {
      return;
    }
    try {
      proxy.setExitRoute(proxyState.exitRoute);
    } catch (_) {
      // Best-effort sync; the next proxy start or policy change retries.
    }
  }

  void _syncProxySettings() {
    syncRewriteHostsToProxy();
    if (proxyState.exitRoute.isNotEmpty) {
      syncExitRouteToProxy();
    }
  }

  /// Ensures the local SOCKS5 proxy is started, syncs rewrite hosts and exit
  /// route, and restores the proxy on open tabs. Returns `(ready: true, ...)`
  /// when the proxy is running and still relevant for [generation].
  Future<({bool ready, String? error})> _ensureRunningSocksProxyForExit({
    required int generation,
    bool requireVpnDisabled = false,
  }) async {
    await proxyState.ensureProxy();
    if (_disposed ||
        (requireVpnDisabled && proxyState.vpnModeEnabled) ||
        proxyState.exitGeneration != generation) {
      return (ready: false, error: null);
    }
    _syncProxySettings();
    final proxy = _socksProxy;
    if (proxy == null || !proxy.isRunning) {
      final applied = proxyState.completeExitState(
        generation: generation,
        nodeName: null,
        status: BrowserExitStatus.off,
      );
      if (!applied) {
        return (ready: false, error: null);
      }
      _selectedExitHostKey = null;
      return (ready: false, error: proxyState.proxyError ?? 'Proxy unavailable');
    }
    _restoreSocksProxyOnTabs();
    return (ready: true, error: null);
  }

  /// Clears any selected exit node and its cached host key back to Off.
  void clearExitSelection() {
    if (_disposed) {
      return;
    }
    _selectedExitHostKey = null;
    proxyState.clearExitSelection();
  }

  /// Re-applies the currently selected exit node to the running SOCKS5 proxy
  /// (e.g. after a proxy restart), clearing the selection to Off if applying
  /// fails.
  Future<String?> syncExitNodeToProxy({BrowserSocksProxy? socksProxy}) async {
    final proxy = socksProxy ?? _socksProxy;
    if (_disposed || proxy == null || !proxy.isRunning) {
      return null;
    }
    final selected = proxyState.exitNodeName;
    if (selected == null) {
      return null;
    }
    final generation = proxyState.setExitState(
      nodeName: selected,
      status: BrowserExitStatus.connecting,
    );
    try {
      final rawStatus = await proxy.setExitAsync(selected);
      if (_disposed) {
        return null;
      }
      final resolved = BrowserExitStatus.fromBridgeStatus(
        rawStatus,
        hasNode: true,
      );
      proxyState.completeExitState(
        generation: generation,
        nodeName: selected,
        status: resolved,
      );
      return null;
    } catch (error) {
      if (_disposed) {
        return null;
      }
      debugPrint('tunn.sh: sync exit node to proxy failed: $error');
      final applied = proxyState.completeExitState(
        generation: generation,
        nodeName: null,
        status: BrowserExitStatus.off,
      );
      if (!applied) {
        return null;
      }
      _selectedExitHostKey = null;
      return _formatError(error);
    }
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
    _vpnHydrated = true;
    proxyState.setVpnProfileInstalled(snapshot.profileInstalled);
    if (_vpnTransitionInFlight) {
      return;
    }
    proxyState.setVpnStatus(snapshot.status);
    _vpnRunning = snapshot.status.isActive;
    _vpnConnected = snapshot.status == SystemVpnStatus.connected;
    if (snapshot.status.isActive) {
      proxyState.setVpnModeEnabled(true);
      unawaited(tabState.clearProxyOnTabs());
      if (snapshot.exitNodeName != null && proxyState.exitNodeName == null) {
        proxyState.setExitState(
          nodeName: snapshot.exitNodeName,
          status: resolveExitStatusFromVpnSnapshot(snapshot),
        );
      }
      if (_vpnConnected) {
        unawaited(
          vpn
              .setRewriteHosts(tabState.effectiveRewriteHostOrigins)
              .catchError((_) {}),
        );
      }
    } else {
      if (proxyState.setVpnModeEnabled(false) && _storage != null) {
        unawaited(_storage.saveVpnModeEnabled(false));
      }
    }
  }

  void _handleVpnSnapshot(SystemVpnSnapshot snapshot) {
    if (_disposed) {
      return;
    }
    if (snapshot.profileInstalled) {
      proxyState.setVpnProfileInstalled(true);
    }
    proxyState.setVpnStatus(snapshot.status);
    final wasRunning = _vpnRunning;
    final wasConnected = _vpnConnected;
    _vpnRunning = snapshot.status.isActive;
    _vpnConnected = snapshot.status == SystemVpnStatus.connected;

    if ((snapshot.status == SystemVpnStatus.disconnected ||
            snapshot.status == SystemVpnStatus.invalid) &&
        !_vpnTransitionInFlight) {
      final err = snapshot.lastError?.trim();
      if (err != null && err.isNotEmpty) {
        proxyState.setVpnLastError(err);
      }
      if (proxyState.vpnModeEnabled ||
          proxyState.exitNodeName != null ||
          wasRunning) {
        proxyState.setVpnModeEnabled(false);
        final storage = _storage;
        if (storage != null) {
          unawaited(storage.saveVpnModeEnabled(false));
        }
        _selectedExitHostKey = null;
        proxyState.clearExitSelection();
        _restoreSocksProxyOnTabs();
      }
      return;
    }

    if (snapshot.status.isActive && !_vpnTransitionInFlight) {
      if (!wasRunning) {
        if (!proxyState.vpnModeEnabled) {
          proxyState.setVpnModeEnabled(true);
          final storage = _storage;
          if (storage != null) {
            unawaited(storage.saveVpnModeEnabled(true));
          }
        }
        unawaited(tabState.clearProxyOnTabs());
      }
      if (snapshot.exitNodeName != null && proxyState.exitNodeName == null) {
        proxyState.setExitState(
          nodeName: snapshot.exitNodeName,
          status: resolveExitStatusFromVpnSnapshot(snapshot),
        );
      }
    }

    if (snapshot.status == SystemVpnStatus.connected) {
      proxyState.setVpnLastError(null);
      if (!_vpnTransitionInFlight && !wasConnected) {
        if (!proxyState.vpnModeEnabled) {
          proxyState.setVpnModeEnabled(true);
          final storage = _storage;
          if (storage != null) {
            unawaited(storage.saveVpnModeEnabled(true));
          }
        }
        unawaited(tabState.clearProxyOnTabs());
      }
      if (!wasConnected && proxyState.vpnModeEnabled && _systemVpn != null) {
        unawaited(
          _systemVpn
              .setRewriteHosts(tabState.effectiveRewriteHostOrigins)
              .catchError((_) {}),
        );
      }
      if (proxyState.vpnModeEnabled && proxyState.exitNodeName != null) {
        final current = proxyState.exitNodeName!;
        if (snapshot.exitNodeName == null ||
            snapshot.exitNodeName!.toLowerCase() == current.toLowerCase()) {
          final resolved = resolveExitStatusFromVpnSnapshot(snapshot);
          if (proxyState.exitStatus != resolved) {
            proxyState.setExitState(nodeName: current, status: resolved);
          }
        }
      }
    }
  }

  Future<String?> _startOrSwitchSystemVpn(String nodeName) async {
    final vpn = _systemVpn!;
    final hasNode = nodeName.isNotEmpty;
    final targetNode = hasNode ? nodeName : null;
    final prevName = proxyState.exitNodeName;
    final prevStatus = proxyState.exitStatus;
    final prevHostKey = _selectedExitHostKey;
    proxyState.setVpnLastError(null);
    final generation = proxyState.setExitState(
      nodeName: targetNode,
      status: hasNode ? BrowserExitStatus.connecting : BrowserExitStatus.off,
    );
    _vpnTransitionCount += 1;
    final startingFresh = !_vpnRunning;
    try {
      final SystemVpnSnapshot snapshot;
      if (!startingFresh) {
        snapshot = await vpn.setExit(nodeName);
      } else {
        proxyState.setVpnStatus(SystemVpnStatus.connecting);
        final config = _buildVpnStartConfig?.call(nodeName);
        if (config == null) {
          const errMsg = 'Room credentials unavailable.';
          _vpnRunning = false;
          _vpnConnected = false;
          proxyState.setVpnStatus(SystemVpnStatus.disconnected);
          proxyState.setVpnModeEnabled(false);
          final storage = _storage;
          if (storage != null) {
            unawaited(storage.saveVpnModeEnabled(false));
          }
          final applied = proxyState.completeExitState(
            generation: generation,
            nodeName: null,
            status: BrowserExitStatus.off,
          );
          if (applied) {
            _selectedExitHostKey = null;
            proxyState.setVpnLastError(errMsg);
            _restoreSocksProxyOnTabs();
          }
          return errMsg;
        }
        snapshot = await vpn.start(config);
      }
      if (_disposed) {
        return null;
      }
      _vpnRunning = snapshot.status.isActive;
      _vpnConnected = snapshot.status == SystemVpnStatus.connected;
      proxyState.setVpnStatus(snapshot.status);
      if (!hasNode) {
        _selectedExitHostKey = null;
      }
      if (startingFresh && _vpnConnected) {
        unawaited(
          vpn
              .setRewriteHosts(tabState.effectiveRewriteHostOrigins)
              .catchError((_) {}),
        );
      }
      proxyState.completeExitState(
        generation: generation,
        nodeName: targetNode,
        status: hasNode
            ? resolveExitStatusFromVpnSnapshot(snapshot)
            : BrowserExitStatus.off,
      );
      return null;
    } catch (error) {
      if (_disposed) {
        return null;
      }
      if (!startingFresh) {
        if (!hasNode) {
          // Clearing exit via vpn.setExit('') failed; restore the previous
          // exit state rather than falsely showing Direct (Off).
          final applied = proxyState.completeExitState(
            generation: generation,
            nodeName: prevName,
            status: prevStatus,
          );
          if (!applied) {
            return null;
          }
          _selectedExitHostKey = prevHostKey;
          return _formatError(error);
        }
        // Go's tunsession.SetExit clears the failed exit while keeping TUN
        // active in Direct mode; mirror that state without tearing down VPN.
        final applied = proxyState.completeExitState(
          generation: generation,
          nodeName: null,
          status: BrowserExitStatus.off,
        );
        if (!applied) {
          return null;
        }
        _selectedExitHostKey = null;
        return _formatError(error);
      }
      _vpnRunning = false;
      _vpnConnected = false;
      proxyState.setVpnStatus(SystemVpnStatus.disconnected);
      proxyState.setVpnModeEnabled(false);
      final storage = _storage;
      if (storage != null) {
        unawaited(storage.saveVpnModeEnabled(false));
      }
      final applied = proxyState.completeExitState(
        generation: generation,
        nodeName: null,
        status: BrowserExitStatus.off,
      );
      if (!applied) {
        return null;
      }
      _selectedExitHostKey = null;
      _restoreSocksProxyOnTabs();
      final errMsg = _formatError(error);
      proxyState.setVpnLastError(errMsg);
      return errMsg;
    } finally {
      _vpnTransitionCount -= 1;
    }
  }

  Future<void> _stopVpnAndRestoreProxy() async {
    final vpn = _systemVpn;
    if (vpn != null) {
      _vpnRunning = false;
      _vpnConnected = false;
      _vpnTransitionCount += 1;
      try {
        await vpn.stop();
      } catch (_) {
        // Best-effort stop.
      } finally {
        _vpnTransitionCount -= 1;
        if (!_disposed && !_vpnTransitionInFlight) {
          _vpnRunning = false;
          _vpnConnected = false;
          proxyState.setVpnStatus(SystemVpnStatus.disconnected);
        }
      }
    }
    if (!_disposed && !_vpnTransitionInFlight) {
      _restoreSocksProxyOnTabs();
    }
  }

  void _restoreSocksProxyOnTabs() {
    final endpoint = proxyState.endpoint;
    if (!_disposed && endpoint != null) {
      unawaited(tabState.updateProxyOnTabs(endpoint));
    }
  }

  static String _formatError(Object error) =>
      error is AppFailure ? (error.cause?.toString() ?? error.message) : '$error';

  void dispose() {
    _disposed = true;
    unawaited(_vpnSubscription?.cancel());
    _vpnSubscription = null;
  }
}
