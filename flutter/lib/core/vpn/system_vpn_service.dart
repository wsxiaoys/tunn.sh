import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/platform/vpn_bridge.g.dart';

/// Lifecycle status of the OS-level System VPN (iOS NEPacketTunnelProvider /
/// Android VpnService).
enum SystemVpnStatus {
  disconnected,
  connecting,
  connected,
  disconnecting,
  invalid,
  unavailable;

  bool get isActive =>
      this == SystemVpnStatus.connecting || this == SystemVpnStatus.connected;

  static SystemVpnStatus fromBridge(BridgeVpnStatus status) {
    return switch (status) {
      BridgeVpnStatus.disconnected => SystemVpnStatus.disconnected,
      BridgeVpnStatus.connecting ||
      BridgeVpnStatus.reasserting => SystemVpnStatus.connecting,
      BridgeVpnStatus.connected => SystemVpnStatus.connected,
      BridgeVpnStatus.disconnecting => SystemVpnStatus.disconnecting,
      BridgeVpnStatus.invalid => SystemVpnStatus.invalid,
      BridgeVpnStatus.unavailable => SystemVpnStatus.unavailable,
    };
  }
}

/// Result of requesting the OS VPN profile installation permission.
enum SystemVpnInstallResult {
  installed,
  alreadyInstalled,
  denied,
  unavailable;

  bool get isAllowed =>
      this == SystemVpnInstallResult.installed ||
      this == SystemVpnInstallResult.alreadyInstalled;

  static SystemVpnInstallResult fromBridge(BridgeVpnInstallResult result) {
    return switch (result) {
      BridgeVpnInstallResult.installed => SystemVpnInstallResult.installed,
      BridgeVpnInstallResult.alreadyInstalled =>
        SystemVpnInstallResult.alreadyInstalled,
      BridgeVpnInstallResult.denied => SystemVpnInstallResult.denied,
      BridgeVpnInstallResult.unavailable => SystemVpnInstallResult.unavailable,
    };
  }
}

/// Immutable snapshot of the System VPN state reported by the native bridge.
@immutable
class SystemVpnSnapshot {
  const SystemVpnSnapshot({
    required this.status,
    required this.profileInstalled,
    this.exitNodeName,
    this.exitStatus = '',
    this.routePolicy = '',
    this.lastError,
  });

  static const SystemVpnSnapshot unavailable = SystemVpnSnapshot(
    status: SystemVpnStatus.unavailable,
    profileInstalled: false,
  );

  static const SystemVpnSnapshot disconnected = SystemVpnSnapshot(
    status: SystemVpnStatus.disconnected,
    profileInstalled: false,
  );

  final SystemVpnStatus status;
  final bool profileInstalled;
  final String? exitNodeName;
  final String exitStatus;
  final String routePolicy;
  final String? lastError;

  factory SystemVpnSnapshot.fromBridge(BridgeVpnSnapshot snapshot) {
    final trimmedNode = snapshot.exitNode?.trim();
    final trimmedError = snapshot.lastError?.trim();
    return SystemVpnSnapshot(
      status: SystemVpnStatus.fromBridge(snapshot.status),
      profileInstalled: snapshot.profileInstalled,
      exitNodeName:
          (trimmedNode == null || trimmedNode.isEmpty) ? null : trimmedNode,
      exitStatus: snapshot.exitStatus.trim(),
      routePolicy: snapshot.routePolicy.trim(),
      lastError:
          (trimmedError == null || trimmedError.isEmpty) ? null : trimmedError,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is SystemVpnSnapshot &&
      other.status == status &&
      other.profileInstalled == profileInstalled &&
      other.exitNodeName == exitNodeName &&
      other.exitStatus == exitStatus &&
      other.routePolicy == routePolicy &&
      other.lastError == lastError;

  @override
  int get hashCode => Object.hash(
    status,
    profileInstalled,
    exitNodeName,
    exitStatus,
    routePolicy,
    lastError,
  );

  @override
  String toString() =>
      'SystemVpnSnapshot(status: $status, installed: $profileInstalled, '
      'exitNode: $exitNodeName, exitStatus: $exitStatus)';
}

/// Configuration payload passed to the native System VPN tunnel when starting.
@immutable
class SystemVpnStartConfig {
  const SystemVpnStartConfig({
    required this.relay,
    required this.user,
    required this.keyPem,
    required this.relayHostKey,
    required this.nodes,
    required this.exitNode,
    this.routePolicy = '',
    this.upstreamDns = '',
    this.rewriteHosts = const <String>[],
  });

  final String relay;
  final String user;
  final String keyPem;
  final String relayHostKey;
  final List<Map<String, String>> nodes;
  final String exitNode;
  final String routePolicy;
  final String upstreamDns;
  final List<String> rewriteHosts;

  BridgeVpnStartConfig toBridge() => BridgeVpnStartConfig(
    relay: relay,
    user: user,
    keyPem: keyPem,
    hostKeyLine: relayHostKey,
    nodes: nodes
        .map(
          (node) => BridgeVpnNode(
            name: node['name'] ?? '',
            hostKey: node['host_key'] ?? '',
          ),
        )
        .toList(growable: false),
    exitNode: exitNode,
    routePolicy: routePolicy,
    upstreamDns: upstreamDns,
    rewriteHosts: rewriteHosts,
  );
}

/// Platform-agnostic contract for controlling the device-wide System VPN (TUN).
abstract interface class SystemVpnService {
  /// Returns the current VPN profile & tunnel status snapshot.
  Future<SystemVpnSnapshot> getState();

  /// Prompts the OS to install/save the tunn.sh VPN profile if not installed.
  Future<SystemVpnInstallResult> installProfile();

  /// Starts the System VPN tunnel with [config] and returns the resulting state.
  Future<SystemVpnSnapshot> start(SystemVpnStartConfig config);

  /// Stops the System VPN tunnel if running.
  Future<void> stop();

  /// Replaces the room's node list on the running tunnel.
  Future<void> updateNodes(List<Map<String, String>> nodes);

  /// Switches (or clears when empty) the exit node on the running tunnel.
  Future<SystemVpnSnapshot> setExit(String nodeName);

  /// Updates the exit routing policy (`""`, `"bypass:86"`, `"only:86"`) on the
  /// running tunnel.
  Future<void> setRoutePolicy(String policy);

  /// Replaces the set of `<node>.tunn:<port>` origins whose HTTP
  /// Host/Origin/Referer/Location headers are rewritten to `localhost` on the
  /// running tunnel.
  Future<void> setRewriteHosts(List<String> origins);

  /// Configures rolling debug logging in the System VPN tunnel extension (e.g.
  /// iOS `PacketTunnel`) and returns the shared log directory path when
  /// available, or `null` on platforms that share the main process logger or
  /// do not support System VPN.
  Future<String?> configureTunnelDebugLog({required bool enabled});

  /// Clears rolling debug log files owned by the System VPN tunnel extension.
  Future<void> clearTunnelDebugLog();

  /// Broadcast stream of native VPN status changes (including external
  /// disconnects from OS Settings or preemption by another VPN).
  Stream<SystemVpnSnapshot> get stateStream;
}

/// Pigeon-backed implementation of [SystemVpnService] targeting
/// `TunnVpnHostApi` and `TunnVpnFlutterApi` on iOS (`TunnVpnBridge.swift`) and
/// Android (`TunnVpnBridge.kt`).
///
/// Degrades gracefully on unsupported platforms (e.g. desktop / headless tests)
/// where `MissingPluginException` or Pigeon's `channel-error` is raised.
class PigeonSystemVpnService implements SystemVpnService {
  PigeonSystemVpnService({
    TunnVpnHostApi? hostApi,
    BinaryMessenger? binaryMessenger,
    String messageChannelSuffix = '',
  }) : _binaryMessenger = binaryMessenger,
       _messageChannelSuffix = messageChannelSuffix,
       _hostApi =
           hostApi ??
           TunnVpnHostApi(
             binaryMessenger: binaryMessenger,
             messageChannelSuffix: messageChannelSuffix,
           ) {
    TunnVpnFlutterApi.setUp(
      _PigeonVpnFlutterApiHandler(this),
      binaryMessenger: binaryMessenger,
      messageChannelSuffix: messageChannelSuffix,
    );
  }

  final BinaryMessenger? _binaryMessenger;
  final String _messageChannelSuffix;
  final TunnVpnHostApi _hostApi;
  final StreamController<SystemVpnSnapshot> _stateController =
      StreamController<SystemVpnSnapshot>.broadcast();
  bool _disposed = false;

  void _handleStateChanged(BridgeVpnSnapshot snapshot) {
    if (_disposed || _stateController.isClosed) return;
    _stateController.add(SystemVpnSnapshot.fromBridge(snapshot));
  }

  @override
  Future<SystemVpnSnapshot> getState() async {
    try {
      final result = await _hostApi.getState();
      return SystemVpnSnapshot.fromBridge(result);
    } on MissingPluginException {
      return SystemVpnSnapshot.unavailable;
    } on UnsupportedError {
      return SystemVpnSnapshot.unavailable;
    } on PlatformException {
      return SystemVpnSnapshot.unavailable;
    }
  }

  @override
  Future<SystemVpnInstallResult> installProfile() async {
    try {
      final result = await _hostApi.installProfile();
      return SystemVpnInstallResult.fromBridge(result);
    } on MissingPluginException {
      return SystemVpnInstallResult.unavailable;
    } on UnsupportedError {
      return SystemVpnInstallResult.unavailable;
    } on PlatformException catch (error) {
      final code = error.code.trim().toLowerCase();
      if (code == 'denied' || code == 'permission_denied') {
        return SystemVpnInstallResult.denied;
      }
      if (code == 'unavailable' || code == 'channel-error') {
        return SystemVpnInstallResult.unavailable;
      }
      throw AppFailure(
        error.message ?? 'Could not install VPN profile.',
        error.message ?? error.code,
      );
    }
  }

  @override
  Future<SystemVpnSnapshot> start(SystemVpnStartConfig config) async {
    try {
      final result = await _hostApi.start(config.toBridge());
      return SystemVpnSnapshot.fromBridge(result);
    } on MissingPluginException {
      throw const AppFailure('System VPN is not available on this platform.');
    } on UnsupportedError {
      throw const AppFailure('System VPN is not available on this platform.');
    } on PlatformException catch (error) {
      if (error.code == 'channel-error') {
        throw const AppFailure('System VPN is not available on this platform.');
      }
      throw AppFailure(
        error.message ?? 'System VPN failed to start.',
        error.message ?? error.code,
      );
    }
  }

  @override
  Future<void> stop() async {
    try {
      await _hostApi.stop();
    } on MissingPluginException {
      // Unsupported platform; no-op.
    } on UnsupportedError {
      // Unsupported platform; no-op.
    } on PlatformException {
      // Best-effort stop.
    }
  }

  @override
  Future<void> updateNodes(List<Map<String, String>> nodes) async {
    try {
      final bridgeNodes = nodes
          .map(
            (node) => BridgeVpnNode(
              name: node['name'] ?? '',
              hostKey: node['host_key'] ?? '',
            ),
          )
          .toList(growable: false);
      await _hostApi.updateNodes(bridgeNodes);
    } on MissingPluginException {
      // Unsupported platform; no-op.
    } on UnsupportedError {
      // Unsupported platform; no-op.
    } on PlatformException {
      // Best-effort update.
    }
  }

  @override
  Future<SystemVpnSnapshot> setExit(String nodeName) async {
    try {
      final result = await _hostApi.setExit(nodeName);
      return SystemVpnSnapshot.fromBridge(result);
    } on MissingPluginException {
      throw const AppFailure('System VPN is not available on this platform.');
    } on UnsupportedError {
      throw const AppFailure('System VPN is not available on this platform.');
    } on PlatformException catch (error) {
      if (error.code == 'channel-error') {
        throw const AppFailure('System VPN is not available on this platform.');
      }
      throw AppFailure(
        error.message ?? 'System VPN exit switch failed.',
        error.message ?? error.code,
      );
    }
  }

  @override
  Future<void> setRoutePolicy(String policy) async {
    try {
      await _hostApi.setRoutePolicy(policy);
    } on MissingPluginException {
      // Unsupported platform; no-op.
    } on UnsupportedError {
      // Unsupported platform; no-op.
    } on PlatformException {
      // Best-effort policy update.
    }
  }

  @override
  Future<String?> configureTunnelDebugLog({required bool enabled}) async {
    try {
      final path = await _hostApi.configureDebugLog(enabled);
      final trimmed = path?.trim();
      return (trimmed == null || trimmed.isEmpty) ? null : trimmed;
    } on MissingPluginException {
      return null;
    } on UnsupportedError {
      return null;
    } on PlatformException {
      return null;
    }
  }

  @override
  Future<void> clearTunnelDebugLog() async {
    try {
      await _hostApi.clearDebugLog();
    } on MissingPluginException {
      // Unsupported platform; no-op.
    } on UnsupportedError {
      // Unsupported platform; no-op.
    } on PlatformException {
      // Best-effort clear.
    }
  }

  @override
  Future<void> setRewriteHosts(List<String> origins) async {
    try {
      await _hostApi.setRewriteHosts(origins);
    } on MissingPluginException {
      // Unsupported platform; no-op.
    } on UnsupportedError {
      // Unsupported platform; no-op.
    } on PlatformException {
      // Best-effort rewrite-hosts update.
    }
  }

  @override
  Stream<SystemVpnSnapshot> get stateStream => _stateController.stream;

  void dispose() {
    if (_disposed) return;
    _disposed = true;
    TunnVpnFlutterApi.setUp(
      null,
      binaryMessenger: _binaryMessenger,
      messageChannelSuffix: _messageChannelSuffix,
    );
    unawaited(_stateController.close());
  }
}

class _PigeonVpnFlutterApiHandler implements TunnVpnFlutterApi {
  _PigeonVpnFlutterApiHandler(this._service);

  final PigeonSystemVpnService _service;

  @override
  void onStateChanged(BridgeVpnSnapshot snapshot) {
    _service._handleStateChanged(snapshot);
  }
}
