import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

typedef _SocksProxyTarget = ({
  String relayAddress,
  String identityKey,
  String relayHostKey,
});

/// Coordinates the room's SOCKS5 proxy lifecycle, endpoint updates, and
/// `RoomNode -> SocksNode` synchronization between [RoomController] and
/// [BrowserWorkspaceController].
class SocksSyncCoordinator {
  SocksSyncCoordinator({
    required RoomController roomController,
    required BrowserWorkspaceController browserWorkspace,
    BrowserSocksProxy? socksProxy,
    String relayHostKey = '',
  }) : _roomController = roomController,
       _browserWorkspace = browserWorkspace,
       _socksProxy = socksProxy,
       _relayHostKey = relayHostKey,
       _endpointNotifier = ValueNotifier<TunnSocksEndpoint?>(
         socksProxy?.endpoint,
       );

  RoomController _roomController;
  BrowserWorkspaceController _browserWorkspace;
  BrowserSocksProxy? _socksProxy;
  String _relayHostKey;
  final ValueNotifier<TunnSocksEndpoint?> _endpointNotifier;

  /// Broadcasts the active loopback SOCKS5 endpoint whenever the proxy starts,
  /// re-binds on foreground resume, or stops.
  ValueListenable<TunnSocksEndpoint?> get endpointListenable =>
      _endpointNotifier;

  /// The target tuple `(relayAddress, identityKey, effectiveRelayHostKey)`
  /// last used by `proxy.start(...)`.
  _SocksProxyTarget? _startedTarget;

  /// The node list last pushed to the running proxy, so an unchanged refresh
  /// does not re-send it.
  List<SocksNode>? _socksNodesSynced;
  bool _disposed = false;

  void update({
    required RoomController roomController,
    required BrowserWorkspaceController browserWorkspace,
    BrowserSocksProxy? socksProxy,
    String relayHostKey = '',
  }) {
    final proxyChanged = _socksProxy != socksProxy;
    _roomController = roomController;
    _browserWorkspace = browserWorkspace;
    _socksProxy = socksProxy;
    _relayHostKey = relayHostKey;
    if (proxyChanged) {
      _startedTarget = null;
      _socksNodesSynced = null;
      if (!_disposed) {
        _endpointNotifier.value = socksProxy?.endpoint;
      }
    }
  }

  String get _effectiveRelayHostKey => _relayHostKey.isNotEmpty
      ? _relayHostKey
      : _roomController.relay.hostKey;

  _SocksProxyTarget _currentTarget() => (
    relayAddress: _relayAddress(_roomController.relay),
    identityKey: _roomController.identity?.publicKeyOpenSsh ?? '',
    relayHostKey: _effectiveRelayHostKey,
  );

  /// Starts [proxy] against the current room target, pushes startup rewrite
  /// hosts and exit route, and records the started target and node baseline.
  TunnSocksEndpoint _startProxy(BrowserSocksProxy proxy) {
    final target = _currentTarget();
    final keyPem = _roomController.identity?.privateKeyPem ?? '';
    final nodes = _socksNodes();
    final endpoint = proxy.start(
      relay: target.relayAddress,
      user: 'tunn.sh',
      keyPem: keyPem,
      relayHostKey: target.relayHostKey,
      nodes: nodes,
    );
    _startedTarget = target;
    _socksNodesSynced = nodes;
    final rewriteHosts = _browserWorkspace.effectiveRewriteHostOrigins;
    if (rewriteHosts.isNotEmpty) {
      try {
        proxy.setRewriteHosts(rewriteHosts);
      } catch (_) {
        // Best-effort sync on startup.
      }
    }
    final exitRoute = _browserWorkspace.exitRoute;
    if (exitRoute.isNotEmpty) {
      try {
        proxy.setExitRoute(exitRoute);
      } catch (_) {
        // Best-effort sync on startup.
      }
    }
    return endpoint;
  }

  /// Keeps the running proxy's target and node list in step with the room,
  /// restarting it when the relay, host-key pin, or identity changes, and
  /// stopping it when the room is re-enrolled.
  void sync() {
    if (_disposed) return;
    if (_roomController.status == RoomStatus.needsSetup) {
      // Disconnected or re-enrolled: tear the proxy and any active System VPN
      // down and drop every tab, even when this build has no embedded engine
      // (socksProxy == null).
      _socksProxy?.stop();
      _startedTarget = null;
      _socksNodesSynced = null;
      _endpointNotifier.value = null;
      _browserWorkspace.resetProxy();
      unawaited(_browserWorkspace.stopSystemVpn());
      unawaited(_browserWorkspace.closeAllTabs(includeEphemeral: true));
      return;
    }
    final proxy = _socksProxy;
    if (proxy == null || !proxy.isRunning) {
      return;
    }
    final target = _currentTarget();
    final previousTarget = _startedTarget;
    if (previousTarget != target) {
      proxy.stop();
      _startedTarget = null;
      _socksNodesSynced = null;
      _endpointNotifier.value = null;
      try {
        final endpoint = _startProxy(proxy);
        handleEndpointChanged(endpoint);
        _reconcileSocksExitAfterRestart(
          proxy: proxy,
          previousTarget: previousTarget,
          nextTarget: target,
        );
      } catch (_) {
        if (proxy.isRunning) {
          proxy.stop();
        }
        _startedTarget = null;
        _socksNodesSynced = null;
        _endpointNotifier.value = null;
        _browserWorkspace.resetProxy();
        if (!_browserWorkspace.vpnModeEnabled &&
            _browserWorkspace.exitNodeName != null) {
          _browserWorkspace.clearExitSelection();
        }
      }
      return;
    }
    if (_roomController.room == null) {
      return;
    }
    final nodes = _socksNodes();
    if (_sameNodes(nodes, _socksNodesSynced)) {
      return;
    }
    try {
      proxy.updateNodes(nodes);
      _socksNodesSynced = nodes;
    } catch (_) {
      // Leave the previous list in place; the next refresh retries.
    }
  }

  /// Lazily starts the room's SOCKS5 proxy (once) and returns its endpoint.
  /// Throws [AppFailure] when the native engine is missing or the bridge
  /// refuses to start, which the Browser renders as its unavailable state.
  Future<TunnSocksEndpoint> ensureProxy() async {
    final proxy = _socksProxy;
    if (proxy == null) {
      throw const AppFailure(
        'Browsing needs the embedded tunn.sh engine, which is missing from '
        'this build.',
      );
    }
    final running = proxy.endpoint;
    if (running != null) {
      if (!_disposed) {
        _endpointNotifier.value = running;
      }
      return running;
    }
    final endpoint = _startProxy(proxy);
    if (!_disposed) {
      _endpointNotifier.value = endpoint;
    }
    return endpoint;
  }

  /// Builds the [SystemVpnStartConfig] for starting the OS System VPN tunnel
  /// against the current room's relay, identity, nodes, and routing policy.
  /// Returns `null` when room credentials are not available.
  SystemVpnStartConfig? buildVpnStartConfig(String exitNode) {
    final keyPem = _roomController.identity?.privateKeyPem ?? '';
    if (keyPem.trim().isEmpty) {
      return null;
    }
    final relay = _roomController.relay;
    final nodes = <Map<String, String>>[
      for (final node in _roomController.room?.nodes ?? const <RoomNode>[])
        <String, String>{'name': node.name, 'host_key': node.hostKey},
    ];
    return SystemVpnStartConfig(
      relay: _relayAddress(relay),
      user: 'tunn.sh',
      keyPem: keyPem,
      relayHostKey: _effectiveRelayHostKey,
      nodes: nodes,
      exitNode: exitNode,
      routePolicy: _browserWorkspace.exitRoute,
      rewriteHosts: _browserWorkspace.effectiveRewriteHostOrigins,
    );
  }

  /// Propagates a rebound loopback proxy endpoint to open browser tabs.
  void handleEndpointChanged(TunnSocksEndpoint endpoint) {
    if (_disposed) return;
    _endpointNotifier.value = endpoint;
    unawaited(_browserWorkspace.updateProxyEndpoint(endpoint));
  }

  /// Stops the proxy (if running), clears the synced node cache, and resets
  /// [BrowserWorkspaceController]'s cached proxy state so a future open
  /// restarts the listener cleanly.
  void stopProxy() {
    final proxy = _socksProxy;
    if (proxy != null && proxy.isRunning) {
      proxy.stop();
    }
    _startedTarget = null;
    _socksNodesSynced = null;
    if (!_disposed) {
      _endpointNotifier.value = null;
    }
    _browserWorkspace.resetProxy();
  }

  void dispose() {
    _disposed = true;
    _socksProxy?.stop();
    _startedTarget = null;
    _socksNodesSynced = null;
    _endpointNotifier.dispose();
  }

  void _reconcileSocksExitAfterRestart({
    required BrowserSocksProxy proxy,
    required _SocksProxyTarget? previousTarget,
    required _SocksProxyTarget nextTarget,
  }) {
    if (_browserWorkspace.vpnModeEnabled ||
        _browserWorkspace.exitNodeName == null) {
      return;
    }
    final relayOrIdentityChanged =
        previousTarget != null &&
        (previousTarget.relayAddress != nextTarget.relayAddress ||
            previousTarget.identityKey != nextTarget.identityKey);
    if (relayOrIdentityChanged) {
      _browserWorkspace.clearExitSelection();
      return;
    }
    unawaited(_browserWorkspace.syncExitNodeToProxy(socksProxy: proxy));
  }

  List<SocksNode> _socksNodes() => [
    for (final node in _roomController.room?.nodes ?? const <RoomNode>[])
      SocksNode(name: node.name, hostKey: node.hostKey),
  ];

  static bool _sameNodes(List<SocksNode> a, List<SocksNode>? b) {
    if (b == null || a.length != b.length) {
      return false;
    }
    for (var i = 0; i < a.length; i++) {
      if (a[i] != b[i]) {
        return false;
      }
    }
    return true;
  }

  /// The relay host the C API dials: `host`, unless the port is not the default.
  static String _relayAddress(RelayConfig relay) {
    final host = relay.host.trim();
    if (relay.port == RelayConfig.defaultPort || relay.port <= 0) {
      return host;
    }
    return '$host:${relay.port}';
  }
}
