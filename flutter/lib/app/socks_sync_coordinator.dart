import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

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
    if (proxyChanged && !_disposed) {
      _endpointNotifier.value = socksProxy?.endpoint;
    }
  }

  String get _effectiveRelayHostKey => _relayHostKey.isNotEmpty
      ? _relayHostKey
      : _roomController.relay.hostKey;

  /// Keeps the running proxy's node list in step with the room, and stops it
  /// when the room is re-enrolled (a new identity invalidates the key it holds).
  void sync() {
    if (_disposed) return;
    if (_roomController.status == RoomStatus.needsSetup) {
      // Disconnected or re-enrolled: tear the proxy and any active System VPN
      // down and drop every tab, even when this build has no embedded engine
      // (socksProxy == null).
      _socksProxy?.stop();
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
    final relay = _roomController.relay;
    final keyPem = _roomController.identity?.privateKeyPem ?? '';
    final nodes = _socksNodes();
    final endpoint = proxy.start(
      relay: _relayAddress(relay),
      user: 'tunn.sh',
      keyPem: keyPem,
      relayHostKey: _effectiveRelayHostKey,
      nodes: nodes,
    );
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
    _socksNodesSynced = null;
    if (!_disposed) {
      _endpointNotifier.value = null;
    }
    _browserWorkspace.resetProxy();
  }

  void dispose() {
    _disposed = true;
    _socksProxy?.stop();
    _socksNodesSynced = null;
    _endpointNotifier.dispose();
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
