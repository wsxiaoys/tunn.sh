import 'package:pigeon/pigeon.dart';

@ConfigurePigeon(
  PigeonOptions(
    dartOut: 'lib/core/platform/network_bridge.g.dart',
    swiftOut: 'shared/NetworkBridge.g.swift',
    swiftOptions: SwiftOptions(errorClassName: 'NetworkBridgeError'),
    kotlinOut: 'android/app/src/main/kotlin/sh/tunn/app/NetworkBridge.g.kt',
    kotlinOptions: KotlinOptions(
      package: 'sh.tunn.app',
      errorClassName: 'NetworkBridgeError',
    ),
    dartPackageName: 'tunn_app',
  ),
)
enum BridgeNetworkPathStatus {
  satisfied,
  unsatisfied,
  lost,
}

class BridgeNetworkPathSnapshot {
  const BridgeNetworkPathSnapshot({
    required this.status,
    this.networkHandle,
    this.primaryInterface,
    this.interfaces = const <String>[],
    this.gateways = const <String>[],
    this.linkAddresses = const <String>[],
    this.routes = const <String>[],
    this.capabilities = const <String>[],
    this.isExpensive,
    this.isConstrained,
    this.interfacesSnapshot,
  });

  final BridgeNetworkPathStatus status;
  final int? networkHandle;
  final String? primaryInterface;
  final List<String> interfaces;
  final List<String> gateways;
  final List<String> linkAddresses;
  final List<String> routes;
  final List<String> capabilities;
  final bool? isExpensive;
  final bool? isConstrained;
  final BridgeNetworkInterfacesSnapshot? interfacesSnapshot;
}

class BridgeNetworkInterface {
  const BridgeNetworkInterface({
    required this.name,
    required this.addrs,
    required this.isDefault,
    required this.isUp,
    required this.isLoopback,
    required this.isPointToPoint,
  });

  final String name;
  final List<String> addrs;
  final bool isDefault;
  final bool isUp;
  final bool isLoopback;
  final bool isPointToPoint;
}

class BridgeNetworkInterfacesSnapshot {
  const BridgeNetworkInterfacesSnapshot({
    required this.interfaces,
    this.nat64Prefix,
  });

  final List<BridgeNetworkInterface> interfaces;

  /// Optional RFC 6052 NAT64 prefix reported by Android API 30+
  /// `LinkProperties.getNat64Prefix()` for the active default physical
  /// network (e.g. `64:ff9b::/96`), or null when unavailable.
  final String? nat64Prefix;
}

@EventChannelApi()
abstract class TunnNetworkEventApi {
  BridgeNetworkPathSnapshot networkPathEvents();

  /// Android-only interface snapshot stream (used on Android 11+ where SELinux
  /// blocks Go's `net.Interfaces()`). Dart gates subscriptions to Android.
  BridgeNetworkInterfacesSnapshot networkInterfacesEvents();
}
