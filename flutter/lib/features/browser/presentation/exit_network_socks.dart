part of 'exit_network_coordinator.dart';

typedef _SocksProxyTarget = ({
  String relayAddress,
  String identityKey,
  String keySpec,
  String relayHostKey,
});

/// Single runtime owner of [BrowserSocksProxy] lifecycle, room-target sync,
/// disconnect teardown, background resume reset, and [SystemVpnStartConfig]
/// construction on [ExitNetworkCoordinator].
extension ExitNetworkSocksLifecycle on ExitNetworkCoordinator {
  String get _effectiveRelayHostKey => _relayHostKey.isNotEmpty
      ? _relayHostKey
      : (_roomController?.relay.hostKey ?? '');

  _SocksProxyTarget? _currentRoomTarget() {
    final room = _roomController;
    if (room == null) return null;
    return (
      relayAddress: _formatRelayAddress(room.relay),
      identityKey: room.identity?.publicKeyOpenSsh ?? '',
      keySpec: room.identity?.libtunnKeySpec ?? '',
      relayHostKey: _effectiveRelayHostKey,
    );
  }

  bool get _needsVpnTargetRestart {
    if (_systemVpn == null || !_intent.vpnEnabled || !_observed.isVpnRunning) {
      return false;
    }
    final started = _startedVpnTarget;
    final current = _currentRoomTarget();
    if (started == null || current == null || current.identityKey.isEmpty) {
      return false;
    }
    return started != current;
  }

  void _baselineStartedVpnTargetIfNeeded() {
    if (_systemVpn == null ||
        !_observed.isVpnRunning ||
        _reconciling ||
        _startedVpnTarget != null) {
      return;
    }
    final target = _currentRoomTarget();
    if (target != null && target.identityKey.isNotEmpty) {
      _startedVpnTarget = target;
    }
  }

  void _syncSystemVpnTarget() {
    if (_systemVpn == null ||
        (!_observed.isVpnRunning && !_intent.vpnEnabled)) {
      return;
    }
    final target = _currentRoomTarget();
    if (target == null || target.identityKey.isEmpty) {
      return;
    }
    final previous = _startedVpnTarget;
    if (previous == null) {
      if (_observed.isVpnRunning && !_reconciling) {
        _startedVpnTarget = target;
      }
      return;
    }
    if (previous == target) {
      return;
    }
    if (previous.relayAddress != target.relayAddress &&
        _intent.exitNode != null) {
      _cancelIdleHold();
      proxyState.updateState(
        intent: _intent.copyWith(exitNode: null, selectedExitHostKey: null),
      );
    }
    if (_intent.vpnEnabled && _observed.isVpnRunning) {
      unawaited(_scheduleReconcile());
    }
  }

  /// Updates the room controller, SOCKS5 proxy, or relay host-key override
  /// without tearing down this coordinator.
  void updateNetworkConfig({
    RoomController? roomController,
    BrowserSocksProxy? socksProxy,
    bool updateSocksProxy = false,
    String? relayHostKey,
  }) {
    if (roomController != null) {
      _roomController = roomController;
    }
    if (updateSocksProxy && !identical(_socksProxy, socksProxy)) {
      _proxyGeneration += 1;
      _socksProxy = socksProxy;
      _startedTarget = null;
      _socksNodesSynced = null;
      proxyState.configureCapabilities(
        hasSystemVpn: _systemVpn != null,
        hasSocksProxy: _socksProxy != null,
      );
    }
    if (relayHostKey != null) {
      _relayHostKey = relayHostKey;
    }
  }

  /// Builds the [SystemVpnStartConfig] for starting the OS System VPN tunnel
  /// against the current room's relay, identity, nodes, and routing policy.
  /// Returns `null` when room credentials are not available.
  SystemVpnStartConfig? buildVpnStartConfig(String exitNode) {
    final customBuilder = _buildVpnStartConfigOverride;
    if (customBuilder != null) {
      return customBuilder(exitNode);
    }
    final room = _roomController;
    if (room == null) return null;
    final keyPem = room.identity?.libtunnKeySpec ?? '';
    if (keyPem.trim().isEmpty) {
      return null;
    }
    final nodes = <Map<String, String>>[
      for (final node in room.room?.nodes ?? const <RoomNode>[])
        <String, String>{'name': node.name, 'host_key': node.hostKey},
    ];
    return SystemVpnStartConfig(
      relay: _formatRelayAddress(room.relay),
      keyPem: keyPem,
      relayHostKey: _effectiveRelayHostKey,
      nodes: nodes,
      exitNode: exitNode,
      routePolicy: _intent.exitRoute,
      rewriteHosts: tabState.effectiveRewriteHostOrigins,
    );
  }

  /// Starts the room's SOCKS5 proxy (once), records its endpoint, pushes the
  /// effective Host-rewrite origin set and exit route once, and applies any
  /// selected exit node to the running proxy.
  Future<void> ensureProxy() async {
    final wasReady = proxyState.status == BrowserProxyStatus.ready;
    await _ensureSocksProxyStarted();
    if (_disposed) return;
    if (!wasReady &&
        !_reconciling &&
        proxyState.exitStatus != BrowserExitStatus.connecting &&
        !_intent.vpnEnabled &&
        _intent.exitNode != null) {
      await syncExitNodeToProxy();
    }
  }

  /// Starts [proxy] against the current room target, pushes startup rewrite
  /// hosts and exit route exactly once, and records the target/node baseline.
  TunnSocksEndpoint _startOwnedSocksProxy(BrowserSocksProxy proxy) {
    final room = _roomController;
    final target = _currentRoomTarget();
    final keyPem = room?.identity?.libtunnKeySpec ?? '';
    final nodes = _currentSocksNodes();
    final endpoint = proxy.start(
      relay: target?.relayAddress ?? '',
      keyPem: keyPem,
      relayHostKey: target?.relayHostKey ?? _relayHostKey,
      nodes: nodes,
    );
    _startedTarget = target;
    _socksNodesSynced = nodes;
    _pushSocksStartupSettings(proxy);
    return endpoint;
  }

  void _pushSocksStartupSettings(BrowserSocksProxy proxy) {
    final rewriteHosts = tabState.effectiveRewriteHostOrigins;
    if (rewriteHosts.isNotEmpty) {
      try {
        proxy.setRewriteHosts(rewriteHosts);
      } catch (_) {
        // Best-effort sync on startup.
      }
    }
    final exitRoute = _intent.exitRoute;
    if (exitRoute.isNotEmpty) {
      try {
        proxy.setExitRoute(exitRoute);
      } catch (_) {
        // Best-effort sync on startup.
      }
    }
  }

  TunnSocksEndpoint _ensureOwnedSocksProxyStarted() {
    final proxy = _socksProxy;
    if (proxy == null) {
      throw const AppFailure(
        'Browsing needs the embedded tunn.sh engine, which is missing from '
        'this build.',
      );
    }
    final running = proxy.endpoint;
    if (running != null) {
      if (_startedTarget == null) {
        _pushSocksStartupSettings(proxy);
      }
      return running;
    }
    return _startOwnedSocksProxy(proxy);
  }

  Future<void> _ensureSocksProxyStarted() {
    if (_disposed || proxyState.status == BrowserProxyStatus.ready) {
      return Future<void>.value();
    }
    if (proxyState.status == BrowserProxyStatus.starting &&
        _ensureProxyFuture != null) {
      return _ensureProxyFuture!;
    }
    final generation = ++_proxyGeneration;
    proxyState.updateState(
      observed: _observed.copyWith(
        socksStatus: BrowserProxyStatus.starting,
        socksError: null,
      ),
    );
    final future = () async {
      try {
        final TunnSocksEndpoint endpoint;
        final startOverride = _startProxyOverride;
        if (startOverride != null) {
          endpoint = await startOverride();
          if (_disposed || _proxyGeneration != generation) {
            return;
          }
          _syncProxySettings();
        } else {
          endpoint = _ensureOwnedSocksProxyStarted();
        }
        if (_disposed || _proxyGeneration != generation) {
          return;
        }
        proxyState.updateState(
          observed: _observed.copyWith(
            socksEndpoint: endpoint,
            socksStatus: BrowserProxyStatus.ready,
            socksError: null,
          ),
        );
      } catch (error) {
        if (_disposed || _proxyGeneration != generation) {
          return;
        }
        proxyState.updateState(
          observed: _observed.copyWith(
            socksEndpoint: null,
            socksError: error is AppFailure ? error.toString() : '$error',
            socksStatus: BrowserProxyStatus.unavailable,
          ),
        );
      } finally {
        if (_proxyGeneration == generation) {
          _ensureProxyFuture = null;
        }
      }
    }();
    if (proxyState.status == BrowserProxyStatus.starting &&
        _proxyGeneration == generation) {
      _ensureProxyFuture = future;
    }
    return future;
  }

  /// Re-points the running proxy's endpoint after a foreground resume or
  /// restart rebound its loopback listener on a new port.
  Future<void> updateProxyEndpoint(TunnSocksEndpoint endpoint) async {
    if (!proxyState.updateEndpoint(endpoint)) {
      return;
    }
    if (proxyState.isSystemVpnActive) {
      return;
    }
    await tabState.updateProxyOnTabs(endpoint);
  }

  /// Triggers an off-UI-thread probe-first SOCKS5 proxy resume if the proxy is
  /// running, returning `true` iff a background resume was launched.
  ///
  /// Preserves healthy loopback streams and pooled node SSH connections; only
  /// updates [proxyState] and open browser tabs if the loopback port rebound
  /// while [isStillCurrent] returns `true`.
  bool resumeSocksProxyInBackground({
    required bool Function() isStillCurrent,
  }) => _launchBackgroundSocksOp(
    op: (proxy) => proxy.resumeAsync(),
    isStillCurrent: isStillCurrent,
  );

  /// Triggers an off-UI-thread hard SOCKS5 proxy reset if the proxy is running,
  /// returning `true` iff a background reset was launched.
  ///
  /// When the loopback port rebinds while [isStillCurrent] returns `true`,
  /// updates [proxyState] and open browser tabs directly.
  bool resetSocksProxyInBackground({required bool Function() isStillCurrent}) =>
      _launchBackgroundSocksOp(
        op: (proxy) => proxy.resetAsync(),
        isStillCurrent: isStillCurrent,
      );

  bool _launchBackgroundSocksOp({
    required Future<TunnSocksEndpoint> Function(BrowserSocksProxy proxy) op,
    required bool Function() isStillCurrent,
  }) {
    final proxy = _socksProxy;
    if (_disposed || proxy == null || !proxy.isRunning) {
      return false;
    }
    final beforeAddr = proxy.endpoint?.addr;
    final generation = _proxyGeneration;
    unawaited(
      _runBackgroundSocksOp(
        proxy: proxy,
        op: op,
        beforeAddr: beforeAddr,
        generation: generation,
        isStillCurrent: isStillCurrent,
      ),
    );
    return true;
  }

  Future<void> _runBackgroundSocksOp({
    required BrowserSocksProxy proxy,
    required Future<TunnSocksEndpoint> Function(BrowserSocksProxy proxy) op,
    required String? beforeAddr,
    required int generation,
    required bool Function() isStillCurrent,
  }) async {
    try {
      final endpoint = await op(proxy);
      if (_disposed ||
          !isStillCurrent() ||
          _proxyGeneration != generation ||
          !identical(_socksProxy, proxy) ||
          !proxy.isRunning) {
        return;
      }
      if (beforeAddr != null && endpoint.addr != beforeAddr) {
        await updateProxyEndpoint(endpoint);
      }
    } catch (_) {
      // Non-fatal: a resume/reset failure must not block room refresh,
      // terminal reconnects, or restarting the watch stream.
    }
  }

  /// Keeps the running SOCKS5 proxy, System VPN nodes, and browser library in
  /// step with the current [RoomController] state.
  ///
  /// Tears down all room network resources on [RoomStatus.needsSetup], restarts
  /// the running proxy when the relay, host-key pin, or identity changes, and
  /// pushes diffed node updates to running SOCKS5 / System VPN sessions.
  void syncRoom() {
    if (_disposed) return;
    final roomController = _roomController;
    if (roomController == null) return;

    if (roomController.status == RoomStatus.needsSetup) {
      teardownRoom();
      return;
    }

    _baselineStartedVpnTargetIfNeeded();

    final room = roomController.room;
    if (room != null) {
      libraryState.updateNodes(room.nodes);
      onNodesUpdated(room.nodes);
    }

    _syncSystemVpnTarget();

    final proxy = _socksProxy;
    if (proxy == null || !proxy.isRunning) {
      return;
    }

    final target = _currentRoomTarget()!;
    final previousTarget = _startedTarget;
    if (previousTarget != target) {
      _proxyGeneration += 1;
      proxy.stop();
      _startedTarget = null;
      _socksNodesSynced = null;
      try {
        final endpoint = _startOwnedSocksProxy(proxy);
        unawaited(updateProxyEndpoint(endpoint));
        _reconcileSocksExitAfterRestart(
          previousTarget: previousTarget,
          nextTarget: target,
        );
      } catch (_) {
        if (proxy.isRunning) {
          proxy.stop();
        }
        _startedTarget = null;
        _socksNodesSynced = null;
        _resetProxyState();
        if (!_intent.vpnEnabled && _intent.exitNode != null) {
          clearExitSelection();
        }
      }
      return;
    }

    if (room == null) {
      return;
    }
    final nodes = _currentSocksNodes();
    if (_sameSocksNodes(nodes, _socksNodesSynced)) {
      return;
    }
    try {
      proxy.updateNodes(nodes);
      _socksNodesSynced = nodes;
    } catch (_) {
      // Leave the previous list in place; the next refresh retries.
    }
  }

  /// Stops the SOCKS5 proxy (if running), clears cached target/node state, and
  /// resets [proxyState] so a future open starts a fresh listener cleanly.
  void stopSocksProxy() {
    final proxy = _socksProxy;
    if (proxy != null && proxy.isRunning) {
      proxy.stop();
    }
    _startedTarget = null;
    _socksNodesSynced = null;
    _resetProxyState();
  }

  /// Single unified teardown when leaving a room (disconnect, re-enroll,
  /// room switch, or transition to [RoomStatus.needsSetup]): stops the SOCKS5
  /// proxy, stops any active System VPN, clears room nodes, and closes all
  /// browser tabs. Safe and idempotent to invoke multiple times.
  void teardownRoom() {
    if (_disposed) return;
    stopSocksProxy();
    libraryState.updateNodes(const <RoomNode>[]);
    unawaited(stopSystemVpn());
    unawaited(tabState.closeAllTabs(includeFloating: true));
  }

  void _resetProxyState() {
    _proxyGeneration += 1;
    _ensureProxyFuture = null;
    proxyState.resetProxy();
  }

  void _reconcileSocksExitAfterRestart({
    required _SocksProxyTarget? previousTarget,
    required _SocksProxyTarget nextTarget,
  }) {
    if (_intent.vpnEnabled || _intent.exitNode == null) {
      return;
    }
    final relayOrIdentityChanged =
        previousTarget != null &&
        (previousTarget.relayAddress != nextTarget.relayAddress ||
            previousTarget.identityKey != nextTarget.identityKey ||
            previousTarget.keySpec != nextTarget.keySpec);
    if (relayOrIdentityChanged) {
      clearExitSelection();
      return;
    }
    unawaited(syncExitNodeToProxy());
  }

  List<SocksNode> _currentSocksNodes() => <SocksNode>[
    for (final node in _roomController?.room?.nodes ?? const <RoomNode>[])
      SocksNode(name: node.name, hostKey: node.hostKey),
  ];

  static bool _sameSocksNodes(List<SocksNode> a, List<SocksNode>? b) {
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
  static String _formatRelayAddress(RelayConfig relay) {
    final host = relay.host.trim();
    if (relay.port == RelayConfig.defaultPort || relay.port <= 0) {
      return host;
    }
    return '$host:${relay.port}';
  }
}
