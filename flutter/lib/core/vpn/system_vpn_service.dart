import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/app_failure.dart';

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

  static SystemVpnStatus fromWire(String? raw) {
    switch (raw?.trim().toLowerCase()) {
      case 'disconnected':
        return SystemVpnStatus.disconnected;
      case 'connecting':
      case 'reasserting':
        return SystemVpnStatus.connecting;
      case 'connected':
        return SystemVpnStatus.connected;
      case 'disconnecting':
        return SystemVpnStatus.disconnecting;
      case 'invalid':
        return SystemVpnStatus.invalid;
      case 'unavailable':
        return SystemVpnStatus.unavailable;
      default:
        return SystemVpnStatus.disconnected;
    }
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

  static SystemVpnInstallResult fromWire(String? raw) {
    switch (raw?.trim().toLowerCase()) {
      case 'installed':
        return SystemVpnInstallResult.installed;
      case 'already_installed':
      case 'alreadyinstalled':
        return SystemVpnInstallResult.alreadyInstalled;
      case 'denied':
      case 'permission_denied':
        return SystemVpnInstallResult.denied;
      case 'unavailable':
        return SystemVpnInstallResult.unavailable;
      default:
        return SystemVpnInstallResult.unavailable;
    }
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

  factory SystemVpnSnapshot.fromMap(Map<Object?, Object?>? map) {
    if (map == null) {
      return SystemVpnSnapshot.disconnected;
    }
    final rawNode = (map['exitNode'] ?? map['node']) as String?;
    final trimmedNode = rawNode?.trim();
    final rawError = map['lastError'] as String?;
    final trimmedError = rawError?.trim();
    return SystemVpnSnapshot(
      status: SystemVpnStatus.fromWire(map['status'] as String?),
      profileInstalled: map['profileInstalled'] == true,
      exitNodeName:
          (trimmedNode == null || trimmedNode.isEmpty) ? null : trimmedNode,
      exitStatus: (map['exitStatus'] as String?)?.trim() ?? '',
      routePolicy: (map['routePolicy'] as String?)?.trim() ?? '',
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

  Map<String, Object?> toMap() => <String, Object?>{
    'relay': relay,
    'user': user,
    'keyPEM': keyPem,
    'hostKeyLine': relayHostKey,
    'nodes': nodes,
    'exitNode': exitNode,
    'routePolicy': routePolicy,
    'upstreamDNS': upstreamDns,
    'rewriteHosts': rewriteHosts,
  };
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

  /// Broadcast stream of native VPN status changes (including external
  /// disconnects from OS Settings or preemption by another VPN).
  Stream<SystemVpnSnapshot> get stateStream;
}

/// Default MethodChannel + EventChannel implementation backed by iOS
/// `TunnVpnBridge.swift` (`tunn.sh/system_vpn` & `tunn.sh/system_vpn/events`).
///
/// Degrades gracefully on unsupported platforms (e.g. desktop / headless tests)
/// where `MissingPluginException` is raised.
class MethodChannelSystemVpnService implements SystemVpnService {
  MethodChannelSystemVpnService({
    MethodChannel? methodChannel,
    EventChannel? eventChannel,
  }) : _methodChannel = methodChannel ?? const MethodChannel(methodChannelName),
       _eventChannel = eventChannel ?? const EventChannel(eventChannelName);

  static const String methodChannelName = 'tunn.sh/system_vpn';
  static const String eventChannelName = 'tunn.sh/system_vpn/events';

  final MethodChannel _methodChannel;
  final EventChannel _eventChannel;
  Stream<SystemVpnSnapshot>? _stateStream;

  @override
  Future<SystemVpnSnapshot> getState() async {
    try {
      final result = await _methodChannel.invokeMapMethod<Object?, Object?>(
        'getState',
      );
      return SystemVpnSnapshot.fromMap(result);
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
      final raw = await _methodChannel.invokeMethod<Object?>('installProfile');
      if (raw is String) {
        return SystemVpnInstallResult.fromWire(raw);
      }
      if (raw is Map) {
        return SystemVpnInstallResult.fromWire(raw['result'] as String?);
      }
      return SystemVpnInstallResult.unavailable;
    } on MissingPluginException {
      return SystemVpnInstallResult.unavailable;
    } on UnsupportedError {
      return SystemVpnInstallResult.unavailable;
    } on PlatformException catch (error) {
      final code = error.code.trim().toLowerCase();
      if (code == 'denied' || code == 'permission_denied') {
        return SystemVpnInstallResult.denied;
      }
      if (code == 'unavailable') {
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
      final result = await _methodChannel.invokeMapMethod<Object?, Object?>(
        'start',
        config.toMap(),
      );
      return SystemVpnSnapshot.fromMap(result);
    } on MissingPluginException {
      throw const AppFailure('System VPN is not available on this platform.');
    } on UnsupportedError {
      throw const AppFailure('System VPN is not available on this platform.');
    } on PlatformException catch (error) {
      throw AppFailure(
        error.message ?? 'System VPN failed to start.',
        error.message ?? error.code,
      );
    }
  }

  @override
  Future<void> stop() async {
    try {
      await _methodChannel.invokeMethod<void>('stop');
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
      await _methodChannel.invokeMethod<void>(
        'updateNodes',
        <String, Object?>{'nodes': nodes},
      );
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
      final result = await _methodChannel.invokeMapMethod<Object?, Object?>(
        'setExit',
        <String, Object?>{'node': nodeName},
      );
      return SystemVpnSnapshot.fromMap(result);
    } on MissingPluginException {
      throw const AppFailure('System VPN is not available on this platform.');
    } on UnsupportedError {
      throw const AppFailure('System VPN is not available on this platform.');
    } on PlatformException catch (error) {
      throw AppFailure(
        error.message ?? 'System VPN exit switch failed.',
        error.message ?? error.code,
      );
    }
  }

  @override
  Future<void> setRoutePolicy(String policy) async {
    try {
      await _methodChannel.invokeMethod<void>(
        'setRoutePolicy',
        <String, Object?>{'policy': policy},
      );
    } on MissingPluginException {
      // Unsupported platform; no-op.
    } on UnsupportedError {
      // Unsupported platform; no-op.
    } on PlatformException {
      // Best-effort policy update.
    }
  }

  /// Configures rolling debug logging in the System VPN tunnel extension (e.g.
  /// iOS `PacketTunnel`) and returns the shared log directory path when
  /// available, or `null` on unsupported platforms.
  Future<String?> configureTunnelDebugLog({required bool enabled}) async {
    try {
      final path = await _methodChannel.invokeMethod<String?>(
        'configureDebugLog',
        <String, Object?>{'enabled': enabled},
      );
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

  /// Clears rolling debug log files owned by the System VPN tunnel extension.
  Future<void> clearTunnelDebugLog() async {
    try {
      await _methodChannel.invokeMethod<void>('clearDebugLog');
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
      await _methodChannel.invokeMethod<void>(
        'setRewriteHosts',
        <String, Object?>{'origins': origins},
      );
    } on MissingPluginException {
      // Unsupported platform; no-op.
    } on UnsupportedError {
      // Unsupported platform; no-op.
    } on PlatformException {
      // Best-effort rewrite-hosts update.
    }
  }

  @override
  Stream<SystemVpnSnapshot> get stateStream {
    return _stateStream ??= _createSafeStateStream();
  }

  Stream<SystemVpnSnapshot> _createSafeStateStream() {
    late StreamController<SystemVpnSnapshot> controller;
    StreamSubscription<dynamic>? sub;
    controller = StreamController<SystemVpnSnapshot>.broadcast(
      onListen: () {
        try {
          sub = _eventChannel.receiveBroadcastStream().listen(
            (event) {
              if (event is Map) {
                controller.add(SystemVpnSnapshot.fromMap(event));
              }
            },
            onError: (Object error, StackTrace stackTrace) {
              if (error is MissingPluginException ||
                  error is UnsupportedError) {
                // Gracefully treat as unavailable on unsupported platforms.
                return;
              }
            },
          );
        } on MissingPluginException {
          // Unsupported platform; leave stream quiet.
        } on UnsupportedError {
          // Unsupported platform; leave stream quiet.
        }
      },
      onCancel: () {
        unawaited(sub?.cancel());
        sub = null;
      },
    );
    return controller.stream;
  }
}
