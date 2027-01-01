import 'dart:async';

import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';

/// Configurable [SystemVpnService] test double shared across app and browser
/// tests.
class FakeSystemVpnService implements SystemVpnService {
  FakeSystemVpnService({
    this.currentState = SystemVpnSnapshot.disconnected,
    this.installResult = SystemVpnInstallResult.installed,
  });

  SystemVpnSnapshot currentState;
  SystemVpnInstallResult installResult;

  Object? getStateError;
  Object? installError;
  Object? startError;
  Object? setExitError;

  Completer<SystemVpnSnapshot>? pendingGetState;
  Completer<SystemVpnSnapshot>? pendingStart;
  Completer<SystemVpnSnapshot>? pendingSetExit;
  Completer<void>? pendingSetRoutePolicy;
  Completer<void>? pendingStop;

  Future<SystemVpnSnapshot> Function(SystemVpnStartConfig config)? onStart;
  Future<SystemVpnSnapshot> Function(String nodeName)? onSetExit;
  Future<void> Function(List<Map<String, String>> nodes)? onUpdateNodes;
  Future<void> Function(String policy)? onSetRoutePolicy;
  Future<void> Function(List<String> origins)? onSetRewriteHosts;

  int getStateCalls = 0;
  int installCalls = 0;
  int stopCalls = 0;
  final List<SystemVpnStartConfig> startCalls = <SystemVpnStartConfig>[];
  final List<String> setExitCalls = <String>[];
  final List<List<Map<String, String>>> updateNodesCalls =
      <List<Map<String, String>>>[];
  final List<String> setRoutePolicyCalls = <String>[];
  final List<List<String>> setRewriteHostsCalls = <List<String>>[];

  final StreamController<SystemVpnSnapshot> _controller =
      StreamController<SystemVpnSnapshot>.broadcast();

  void emit(SystemVpnSnapshot snapshot) {
    currentState = snapshot;
    _controller.add(snapshot);
  }

  Future<void> close() => _controller.close();

  @override
  Future<SystemVpnSnapshot> getState() async {
    getStateCalls += 1;
    final err = getStateError;
    if (err != null) {
      throw err;
    }
    final pending = pendingGetState;
    if (pending != null) {
      currentState = await pending.future;
    }
    return currentState;
  }

  @override
  Future<SystemVpnInstallResult> installProfile() async {
    installCalls += 1;
    final err = installError;
    if (err != null) {
      throw err;
    }
    if (installResult.isAllowed) {
      currentState = SystemVpnSnapshot(
        status: currentState.status,
        profileInstalled: true,
        exitNodeName: currentState.exitNodeName,
        exitStatus: currentState.exitStatus,
      );
    }
    return installResult;
  }

  @override
  Future<SystemVpnSnapshot> start(SystemVpnStartConfig config) async {
    startCalls.add(config);
    final err = startError;
    if (err != null) {
      throw err;
    }
    final handler = onStart;
    if (handler != null) {
      currentState = await handler(config);
      return currentState;
    }
    final pending = pendingStart;
    if (pending != null) {
      currentState = await pending.future;
      return currentState;
    }
    final hasNode = config.exitNode.isNotEmpty;
    currentState = SystemVpnSnapshot(
      status: SystemVpnStatus.connected,
      profileInstalled: true,
      exitNodeName: hasNode ? config.exitNode : null,
      exitStatus: hasNode ? 'direct-wan' : '',
      routePolicy: config.routePolicy,
    );
    return currentState;
  }

  @override
  Future<void> stop() async {
    stopCalls += 1;
    final pending = pendingStop;
    if (pending != null) {
      await pending.future;
    }
    currentState = SystemVpnSnapshot(
      status: SystemVpnStatus.disconnected,
      profileInstalled: currentState.profileInstalled,
    );
  }

  @override
  Future<void> updateNodes(List<Map<String, String>> nodes) async {
    updateNodesCalls.add(nodes);
    final handler = onUpdateNodes;
    if (handler != null) {
      await handler(nodes);
    }
  }

  @override
  Future<SystemVpnSnapshot> setExit(String nodeName) async {
    setExitCalls.add(nodeName);
    final err = setExitError;
    if (err != null) {
      throw err;
    }
    final handler = onSetExit;
    if (handler != null) {
      currentState = await handler(nodeName);
      return currentState;
    }
    final pending = pendingSetExit;
    if (pending != null) {
      currentState = await pending.future;
      return currentState;
    }
    final hasNode = nodeName.isNotEmpty;
    currentState = SystemVpnSnapshot(
      status: SystemVpnStatus.connected,
      profileInstalled: true,
      exitNodeName: hasNode ? nodeName : null,
      exitStatus: hasNode ? 'direct' : '',
    );
    return currentState;
  }

  @override
  Future<void> setRoutePolicy(String policy) async {
    setRoutePolicyCalls.add(policy);
    final handler = onSetRoutePolicy;
    if (handler != null) {
      await handler(policy);
      return;
    }
    final pending = pendingSetRoutePolicy;
    if (pending != null) {
      await pending.future;
    }
  }

  @override
  Future<void> setRewriteHosts(List<String> origins) async {
    final copy = List<String>.of(origins);
    setRewriteHostsCalls.add(copy);
    final handler = onSetRewriteHosts;
    if (handler != null) {
      await handler(copy);
    }
  }

  @override
  Future<String?> configureTunnelDebugLog({required bool enabled}) async =>
      null;

  @override
  Future<void> clearTunnelDebugLog() async {}

  @override
  Stream<SystemVpnSnapshot> get stateStream => _controller.stream;
}

/// Configurable [BrowserSocksProxy] test double shared across browser sync and
/// exit coordinator tests.
class FakeSocksProxy implements BrowserSocksProxy {
  FakeSocksProxy({
    TunnSocksEndpoint? initialEndpoint,
    this.onResetAsync,
    this.onResumeAsync,
    this.onSetExitAsync,
  }) : _endpoint = initialEndpoint;

  TunnSocksEndpoint? _endpoint;
  Future<TunnSocksEndpoint> Function()? onResetAsync;
  Future<TunnSocksEndpoint> Function()? onResumeAsync;
  Future<String> Function(String nodeName)? onSetExitAsync;

  int startCalls = 0;
  int stopCalls = 0;
  int resetCalls = 0;
  int resumeCalls = 0;
  final List<List<SocksNode>> updatedNodes = <List<SocksNode>>[];
  final List<List<String>> rewriteHostUpdates = <List<String>>[];
  final List<({String relay, String relayHostKey, String keyPem})> startArgs =
      <({String relay, String relayHostKey, String keyPem})>[];
  final List<String> exitUpdates = <String>[];
  final List<String> exitRouteUpdates = <String>[];

  Object? startError;
  Object? setExitError;
  String? lastRelay;
  String? lastRelayHostKey;
  String? lastKeyPem;

  @override
  TunnSocksEndpoint? get endpoint => _endpoint;

  @override
  bool get isRunning => _endpoint != null;

  @override
  TunnSocksEndpoint start({
    required String relay,
    required String keyPem,
    String relayHostKey = '',
    List<SocksNode> nodes = const [],
  }) {
    startCalls += 1;
    lastRelay = relay;
    lastRelayHostKey = relayHostKey;
    lastKeyPem = keyPem;
    startArgs.add((relay: relay, relayHostKey: relayHostKey, keyPem: keyPem));
    final error = startError;
    if (error != null) {
      throw error;
    }
    updatedNodes.add(List<SocksNode>.of(nodes));
    _endpoint = TunnSocksEndpoint(addr: '127.0.0.1:${41000 + startCalls}');
    return _endpoint!;
  }

  @override
  void updateNodes(List<SocksNode> nodes) {
    updatedNodes.add(List<SocksNode>.of(nodes));
  }

  @override
  void setRewriteHosts(List<String> origins) {
    rewriteHostUpdates.add(List<String>.of(origins));
  }

  @override
  Future<String> setExitAsync(String nodeName) async {
    exitUpdates.add(nodeName);
    final error = setExitError;
    if (error != null) {
      throw error;
    }
    final handler = onSetExitAsync;
    if (handler != null) {
      return handler(nodeName);
    }
    return nodeName.isEmpty ? 'idle' : 'direct-wan';
  }

  @override
  void setExitRoute(String route) {
    exitRouteUpdates.add(route);
  }

  @override
  TunnSocksEndpoint reset() => _endpoint!;

  @override
  Future<TunnSocksEndpoint> resetAsync() async {
    resetCalls += 1;
    final handler = onResetAsync;
    if (handler != null) {
      final next = await handler();
      _endpoint = next;
      return next;
    }
    return _endpoint!;
  }

  @override
  Future<TunnSocksEndpoint> resumeAsync() async {
    resumeCalls += 1;
    final handler = onResumeAsync;
    if (handler != null) {
      final next = await handler();
      _endpoint = next;
      return next;
    }
    return _endpoint!;
  }

  @override
  void stop() {
    stopCalls += 1;
    _endpoint = null;
  }
}
