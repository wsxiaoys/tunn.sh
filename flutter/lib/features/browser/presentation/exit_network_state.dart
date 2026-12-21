import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';

/// Connection status of the Browser's selected exit node.
enum BrowserExitStatus {
  off,
  connecting,
  direct,
  directWan,
  peerRelay,
  udpBlocked;

  /// Compact user-facing label for this exit status.
  String get label {
    switch (this) {
      case BrowserExitStatus.off:
        return 'Off';
      case BrowserExitStatus.connecting:
        return 'connecting…';
      case BrowserExitStatus.direct:
        return 'direct';
      case BrowserExitStatus.directWan:
        return 'direct-wan';
      case BrowserExitStatus.peerRelay:
        return 'peer-relay';
      case BrowserExitStatus.udpBlocked:
        return 'UDP blocked';
    }
  }

  /// Maps a Go `exit.Status` string returned by `tunn_socks_set_exit` to a
  /// [BrowserExitStatus].
  static BrowserExitStatus fromBridgeStatus(
    String raw, {
    required bool hasNode,
  }) {
    switch (raw.trim().toLowerCase()) {
      case 'direct':
        return BrowserExitStatus.direct;
      case 'direct-wan':
        return BrowserExitStatus.directWan;
      case 'peer-relay':
        return BrowserExitStatus.peerRelay;
      case 'udp blocked':
        return BrowserExitStatus.udpBlocked;
      case 'idle':
      case '':
        return hasNode ? BrowserExitStatus.connecting : BrowserExitStatus.off;
      default:
        return hasNode ? BrowserExitStatus.directWan : BrowserExitStatus.off;
    }
  }
}

const Object _sentinel = Object();

/// Normalizes a raw exit route string (`""` or `"all"` -> `""`).
String normalizeExitRoute(String raw) {
  final trimmed = raw.trim();
  if (trimmed.isEmpty || trimmed.toLowerCase() == 'all') {
    return '';
  }
  return trimmed;
}

/// Normalizes a raw exit node name (empty/whitespace -> `null`).
String? normalizeExitNode(String? raw) {
  final trimmed = raw?.trim();
  if (trimmed == null || trimmed.isEmpty) {
    return null;
  }
  return trimmed;
}

/// Case-insensitive comparison of two optional exit node names.
bool sameExitNode(String? a, String? b) {
  if (a == null && b == null) {
    return true;
  }
  if (a == null || b == null) {
    return false;
  }
  return a.toLowerCase() == b.toLowerCase();
}

/// Maps a [SystemVpnSnapshot] to the corresponding [BrowserExitStatus] when an
/// exit node is selected.
BrowserExitStatus resolveExitStatusFromVpnSnapshot(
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

/// Desired network routing state for the room's Browser & System VPN.
///
/// Only mutated by user actions, persisted hydration, explicit teardown
/// (`stopSystemVpn`), room node eviction, and explicit external OS events while
/// the reconciler is idle.
@immutable
class NetworkIntent {
  const NetworkIntent({
    this.vpnEnabled = false,
    this.exitNode,
    this.exitRoute = '',
    this.selectedExitHostKey,
  });

  static const NetworkIntent initial = NetworkIntent();

  /// Whether System VPN (TUN) mode is desired.
  final bool vpnEnabled;

  /// Desired exit node name, or `null` for Direct (Off).
  final String? exitNode;

  /// Canonical exit routing policy (`""` for all, `"bypass:<code>"`, or
  /// `"only:<code>"`).
  final String exitRoute;

  /// Pinned SSH host key of [exitNode] when selected from the room roster.
  final String? selectedExitHostKey;

  NetworkIntent copyWith({
    bool? vpnEnabled,
    Object? exitNode = _sentinel,
    String? exitRoute,
    Object? selectedExitHostKey = _sentinel,
  }) {
    return NetworkIntent(
      vpnEnabled: vpnEnabled ?? this.vpnEnabled,
      exitNode: identical(exitNode, _sentinel)
          ? this.exitNode
          : exitNode as String?,
      exitRoute: exitRoute ?? this.exitRoute,
      selectedExitHostKey: identical(selectedExitHostKey, _sentinel)
          ? this.selectedExitHostKey
          : selectedExitHostKey as String?,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is NetworkIntent &&
      other.vpnEnabled == vpnEnabled &&
      other.exitNode == exitNode &&
      other.exitRoute == exitRoute &&
      other.selectedExitHostKey == selectedExitHostKey;

  @override
  int get hashCode =>
      Object.hash(vpnEnabled, exitNode, exitRoute, selectedExitHostKey);

  @override
  String toString() =>
      'NetworkIntent(vpnEnabled: $vpnEnabled, exitNode: $exitNode, '
      'exitRoute: "$exitRoute", selectedExitHostKey: $selectedExitHostKey)';
}

/// Actual runtime state observed from `SystemVpnService` and
/// `BrowserSocksProxy`.
///
/// Only mutated by native/service callbacks, snapshots, and completed service
/// operations; user taps never fabricate observed state.
@immutable
class NetworkObserved {
  const NetworkObserved({
    this.vpnHydrated = false,
    this.vpnProfileInstalled = false,
    this.vpnStatus = SystemVpnStatus.disconnected,
    this.vpnActiveExit,
    this.vpnExitStatus = BrowserExitStatus.off,
    this.vpnRoutePolicy = '',
    this.vpnLastError,
    this.vpnPermissionDenied = false,
    this.rewriteHostsSyncedForVpn = false,
    this.socksStatus = BrowserProxyStatus.idle,
    this.socksEndpoint,
    this.socksError,
    this.socksActiveExit,
    this.socksExitStatus = BrowserExitStatus.off,
  });

  static const NetworkObserved initial = NetworkObserved();

  /// Whether the initial `SystemVpnService.getState()` hydration has completed.
  final bool vpnHydrated;

  /// Whether the OS VPN profile is currently installed.
  final bool vpnProfileInstalled;

  /// Current OS-level System VPN tunnel status.
  final SystemVpnStatus vpnStatus;

  /// Exit node currently active on the System VPN tunnel, or `null` for Direct.
  final String? vpnActiveExit;

  /// Connection status of [vpnActiveExit] reported by the tunnel.
  final BrowserExitStatus vpnExitStatus;

  /// Route policy currently applied to the running System VPN tunnel.
  final String vpnRoutePolicy;

  /// Last System VPN startup or disconnect error, or `null`.
  final String? vpnLastError;

  /// Whether the user explicitly denied the OS VPN profile install prompt.
  final bool vpnPermissionDenied;

  /// Whether the current effective rewrite-host origins have been pushed to the
  /// connected System VPN tunnel.
  final bool rewriteHostsSyncedForVpn;

  /// Startup lifecycle status of the room's loopback SOCKS5 proxy.
  final BrowserProxyStatus socksStatus;

  /// Running SOCKS5 proxy loopback endpoint, or `null` until ready.
  final TunnSocksEndpoint? socksEndpoint;

  /// Last SOCKS5 proxy startup error, or `null`.
  final String? socksError;

  /// Exit node currently active on the SOCKS5 proxy, or `null` for Direct.
  final String? socksActiveExit;

  /// Connection status of [socksActiveExit] reported by the SOCKS5 proxy.
  final BrowserExitStatus socksExitStatus;

  /// Whether the System VPN tunnel is currently connecting or connected.
  bool get isVpnRunning => vpnStatus.isActive;

  /// Whether the System VPN tunnel is fully connected.
  bool get isVpnConnected => vpnStatus == SystemVpnStatus.connected;

  NetworkObserved copyWith({
    bool? vpnHydrated,
    bool? vpnProfileInstalled,
    SystemVpnStatus? vpnStatus,
    Object? vpnActiveExit = _sentinel,
    BrowserExitStatus? vpnExitStatus,
    String? vpnRoutePolicy,
    Object? vpnLastError = _sentinel,
    bool? vpnPermissionDenied,
    bool? rewriteHostsSyncedForVpn,
    BrowserProxyStatus? socksStatus,
    Object? socksEndpoint = _sentinel,
    Object? socksError = _sentinel,
    Object? socksActiveExit = _sentinel,
    BrowserExitStatus? socksExitStatus,
  }) {
    return NetworkObserved(
      vpnHydrated: vpnHydrated ?? this.vpnHydrated,
      vpnProfileInstalled: vpnProfileInstalled ?? this.vpnProfileInstalled,
      vpnStatus: vpnStatus ?? this.vpnStatus,
      vpnActiveExit: identical(vpnActiveExit, _sentinel)
          ? this.vpnActiveExit
          : vpnActiveExit as String?,
      vpnExitStatus: vpnExitStatus ?? this.vpnExitStatus,
      vpnRoutePolicy: vpnRoutePolicy ?? this.vpnRoutePolicy,
      vpnLastError: identical(vpnLastError, _sentinel)
          ? this.vpnLastError
          : vpnLastError as String?,
      vpnPermissionDenied: vpnPermissionDenied ?? this.vpnPermissionDenied,
      rewriteHostsSyncedForVpn:
          rewriteHostsSyncedForVpn ?? this.rewriteHostsSyncedForVpn,
      socksStatus: socksStatus ?? this.socksStatus,
      socksEndpoint: identical(socksEndpoint, _sentinel)
          ? this.socksEndpoint
          : socksEndpoint as TunnSocksEndpoint?,
      socksError: identical(socksError, _sentinel)
          ? this.socksError
          : socksError as String?,
      socksActiveExit: identical(socksActiveExit, _sentinel)
          ? this.socksActiveExit
          : socksActiveExit as String?,
      socksExitStatus: socksExitStatus ?? this.socksExitStatus,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is NetworkObserved &&
      other.vpnHydrated == vpnHydrated &&
      other.vpnProfileInstalled == vpnProfileInstalled &&
      other.vpnStatus == vpnStatus &&
      other.vpnActiveExit == vpnActiveExit &&
      other.vpnExitStatus == vpnExitStatus &&
      other.vpnRoutePolicy == vpnRoutePolicy &&
      other.vpnLastError == vpnLastError &&
      other.vpnPermissionDenied == vpnPermissionDenied &&
      other.rewriteHostsSyncedForVpn == rewriteHostsSyncedForVpn &&
      other.socksStatus == socksStatus &&
      other.socksEndpoint == socksEndpoint &&
      other.socksError == socksError &&
      other.socksActiveExit == socksActiveExit &&
      other.socksExitStatus == socksExitStatus;

  @override
  int get hashCode => Object.hash(
    vpnHydrated,
    vpnProfileInstalled,
    vpnStatus,
    vpnActiveExit,
    vpnExitStatus,
    vpnRoutePolicy,
    vpnLastError,
    vpnPermissionDenied,
    rewriteHostsSyncedForVpn,
    socksStatus,
    socksEndpoint,
    socksError,
    socksActiveExit,
    socksExitStatus,
  );

  @override
  String toString() =>
      'NetworkObserved(vpnHydrated: $vpnHydrated, '
      'vpnProfileInstalled: $vpnProfileInstalled, vpnStatus: $vpnStatus, '
      'vpnActiveExit: $vpnActiveExit, vpnExitStatus: $vpnExitStatus, '
      'vpnRoutePolicy: "$vpnRoutePolicy", vpnLastError: $vpnLastError, '
      'vpnPermissionDenied: $vpnPermissionDenied, '
      'rewriteHostsSyncedForVpn: $rewriteHostsSyncedForVpn, '
      'socksStatus: $socksStatus, socksEndpoint: $socksEndpoint, '
      'socksError: $socksError, socksActiveExit: $socksActiveExit, '
      'socksExitStatus: $socksExitStatus)';
}
