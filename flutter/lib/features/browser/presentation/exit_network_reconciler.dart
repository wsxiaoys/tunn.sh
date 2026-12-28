import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/browser/presentation/exit_network_state.dart';

/// A single reconciliation step planned by [planNextNetworkAction] to move
/// [NetworkObserved] toward [NetworkIntent].
@immutable
sealed class NetworkReconcileAction {
  const NetworkReconcileAction();
}

/// Desired and observed network states have converged; no action needed.
final class NetworkNoopAction extends NetworkReconcileAction {
  const NetworkNoopAction();

  @override
  bool operator ==(Object other) => other is NetworkNoopAction;

  @override
  int get hashCode => runtimeType.hashCode;

  @override
  String toString() => 'NetworkNoopAction()';
}

/// Prompts the OS to install the System VPN profile before starting the tunnel.
final class InstallVpnProfileAction extends NetworkReconcileAction {
  const InstallVpnProfileAction();

  @override
  bool operator ==(Object other) => other is InstallVpnProfileAction;

  @override
  int get hashCode => runtimeType.hashCode;

  @override
  String toString() => 'InstallVpnProfileAction()';
}

/// Starts the System VPN tunnel for [exitNode] (`""` for Direct mode),
/// optionally clearing any running SOCKS5 exit node first.
final class StartSystemVpnAction extends NetworkReconcileAction {
  const StartSystemVpnAction({
    required this.exitNode,
    required this.clearSocksExit,
  });

  final String exitNode;
  final bool clearSocksExit;

  @override
  bool operator ==(Object other) =>
      other is StartSystemVpnAction &&
      other.exitNode == exitNode &&
      other.clearSocksExit == clearSocksExit;

  @override
  int get hashCode => Object.hash(runtimeType, exitNode, clearSocksExit);

  @override
  String toString() =>
      'StartSystemVpnAction(exitNode: "$exitNode", '
      'clearSocksExit: $clearSocksExit)';
}

/// Stops the running System VPN tunnel and restores the browser SOCKS5 proxy.
final class StopSystemVpnAction extends NetworkReconcileAction {
  const StopSystemVpnAction();

  @override
  bool operator ==(Object other) => other is StopSystemVpnAction;

  @override
  int get hashCode => runtimeType.hashCode;

  @override
  String toString() => 'StopSystemVpnAction()';
}

/// Switches (or clears when empty) the exit node on the running System VPN.
final class SetVpnExitAction extends NetworkReconcileAction {
  const SetVpnExitAction(this.nodeName);

  final String nodeName;

  @override
  bool operator ==(Object other) =>
      other is SetVpnExitAction && other.nodeName == nodeName;

  @override
  int get hashCode => Object.hash(runtimeType, nodeName);

  @override
  String toString() => 'SetVpnExitAction("$nodeName")';
}

/// Pushes [routePolicy] to the running System VPN tunnel.
final class SetVpnRoutePolicyAction extends NetworkReconcileAction {
  const SetVpnRoutePolicyAction(this.routePolicy);

  final String routePolicy;

  @override
  bool operator ==(Object other) =>
      other is SetVpnRoutePolicyAction && other.routePolicy == routePolicy;

  @override
  int get hashCode => Object.hash(runtimeType, routePolicy);

  @override
  String toString() => 'SetVpnRoutePolicyAction("$routePolicy")';
}

/// Pushes the effective Host-rewrite origin list to the connected System VPN.
final class SyncVpnRewriteHostsAction extends NetworkReconcileAction {
  const SyncVpnRewriteHostsAction();

  @override
  bool operator ==(Object other) => other is SyncVpnRewriteHostsAction;

  @override
  int get hashCode => runtimeType.hashCode;

  @override
  String toString() => 'SyncVpnRewriteHostsAction()';
}

/// Starts the local SOCKS5 proxy on demand before dialing a SOCKS exit node.
final class EnsureSocksProxyAction extends NetworkReconcileAction {
  const EnsureSocksProxyAction();

  @override
  bool operator ==(Object other) => other is EnsureSocksProxyAction;

  @override
  int get hashCode => runtimeType.hashCode;

  @override
  String toString() => 'EnsureSocksProxyAction()';
}

/// Sets (or clears when empty) the exit node on the running SOCKS5 proxy.
final class SetSocksExitAction extends NetworkReconcileAction {
  const SetSocksExitAction(this.nodeName);

  final String nodeName;

  @override
  bool operator ==(Object other) =>
      other is SetSocksExitAction && other.nodeName == nodeName;

  @override
  int get hashCode => Object.hash(runtimeType, nodeName);

  @override
  String toString() => 'SetSocksExitAction("$nodeName")';
}

/// Pure reconciliation planner: given desired [intent], runtime [observed],
/// and wired service capabilities, returns the single next
/// [NetworkReconcileAction] required to converge observed state toward intent.
NetworkReconcileAction planNextNetworkAction({
  required NetworkIntent intent,
  required NetworkObserved observed,
  required bool hasSystemVpn,
  required bool hasSocksProxy,
  required bool isSocksRunning,
  bool needsVpnRestart = false,
}) {
  if (intent.vpnEnabled && hasSystemVpn) {
    if (!observed.vpnProfileInstalled) {
      return const InstallVpnProfileAction();
    }
    if (needsVpnRestart && observed.isVpnRunning) {
      return const StopSystemVpnAction();
    }
    if (!observed.isVpnRunning) {
      return StartSystemVpnAction(
        exitNode: intent.exitNode ?? '',
        clearSocksExit: hasSocksProxy && isSocksRunning,
      );
    }
    if (!sameExitNode(intent.exitNode, observed.vpnActiveExit)) {
      return SetVpnExitAction(intent.exitNode ?? '');
    }
    if (observed.vpnRoutePolicy != intent.exitRoute) {
      return SetVpnRoutePolicyAction(intent.exitRoute);
    }
    if (observed.isVpnConnected && !observed.rewriteHostsSyncedForVpn) {
      return const SyncVpnRewriteHostsAction();
    }
    return const NetworkNoopAction();
  }

  if (hasSystemVpn && observed.isVpnRunning) {
    return const StopSystemVpnAction();
  }

  if (!hasSocksProxy) {
    return const NetworkNoopAction();
  }

  final desiredExit = intent.exitNode;
  if (desiredExit != null) {
    if (!isSocksRunning) {
      return const EnsureSocksProxyAction();
    }
    if (!sameExitNode(desiredExit, observed.socksActiveExit)) {
      return SetSocksExitAction(desiredExit);
    }
    return const NetworkNoopAction();
  }

  if (isSocksRunning && observed.socksActiveExit != null) {
    return const SetSocksExitAction('');
  }

  return const NetworkNoopAction();
}
