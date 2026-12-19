import 'package:pigeon/pigeon.dart';

@ConfigurePigeon(
  PigeonOptions(
    dartOut: 'lib/core/platform/vpn_bridge.g.dart',
    swiftOut: 'ios/Runner/VpnBridge.g.swift',
    swiftOptions: SwiftOptions(errorClassName: 'VpnBridgeError'),
    kotlinOut: 'android/app/src/main/kotlin/sh/tunn/app/VpnBridge.g.kt',
    kotlinOptions: KotlinOptions(
      package: 'sh.tunn.app',
      errorClassName: 'VpnBridgeError',
    ),
    dartPackageName: 'tunn_app',
  ),
)
enum BridgeVpnStatus {
  invalid,
  disconnected,
  connecting,
  connected,
  reasserting,
  disconnecting,
  unavailable,
}

enum BridgeVpnInstallResult {
  installed,
  alreadyInstalled,
  denied,
  unavailable,
}

class BridgeVpnNode {
  const BridgeVpnNode({
    required this.name,
    required this.hostKey,
  });

  final String name;
  final String hostKey;
}

class BridgeVpnStartConfig {
  const BridgeVpnStartConfig({
    required this.relay,
    required this.user,
    required this.keyPem,
    required this.hostKeyLine,
    required this.nodes,
    required this.exitNode,
    required this.routePolicy,
    required this.upstreamDns,
    required this.rewriteHosts,
  });

  final String relay;
  final String user;
  final String keyPem;
  final String hostKeyLine;
  final List<BridgeVpnNode> nodes;
  final String exitNode;
  final String routePolicy;
  final String upstreamDns;
  final List<String> rewriteHosts;
}

class BridgeVpnSnapshot {
  const BridgeVpnSnapshot({
    required this.status,
    required this.profileInstalled,
    this.exitNode,
    required this.exitStatus,
    required this.routePolicy,
    this.lastError,
  });

  final BridgeVpnStatus status;
  final bool profileInstalled;
  final String? exitNode;
  final String exitStatus;
  final String routePolicy;
  final String? lastError;
}

@HostApi()
abstract class TunnVpnHostApi {
  @async
  BridgeVpnSnapshot getState();

  @async
  BridgeVpnInstallResult installProfile();

  @async
  BridgeVpnSnapshot start(BridgeVpnStartConfig config);

  @async
  void stop();

  @async
  void updateNodes(List<BridgeVpnNode> nodes);

  @async
  BridgeVpnSnapshot setExit(String nodeName);

  @async
  void setRoutePolicy(String policy);

  @async
  void setRewriteHosts(List<String> origins);

  @async
  String? configureDebugLog(bool enabled);

  @async
  void clearDebugLog();
}

@FlutterApi()
abstract class TunnVpnFlutterApi {
  void onStateChanged(BridgeVpnSnapshot snapshot);
}
