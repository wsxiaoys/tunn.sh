import Foundation
import NetworkExtension
import Security
import XCTest

// MARK: - Test Doubles for TunnVpnBridge

private final class FakeVpnSession: TunnVpnManagerSession {
  var status: NEVPNStatus = .disconnected
  var canSendProviderMessages: Bool = true
  var startOptionsHistory: [[String: NSObject]?] = []
  var startError: Error?
  var keepDisconnectedOnStart: Bool = false
  var stopCount: Int = 0
  var sentRequests: [TunnVpnIpcRequest] = []
  var ipcHandler: ((TunnVpnIpcRequest, @escaping (Data?) -> Void) -> Void)?
  var sendProviderMessageError: Error?
  var pendingDisconnectErrorCallbacks: [((Error?) -> Void)] = []
  var immediateDisconnectError: Error?
  var deferDisconnectErrorCallback: Bool = false

  func startVPNTunnel(options: [String: NSObject]?) throws {
    if let err = startError {
      throw err
    }
    startOptionsHistory.append(options)
    if !keepDisconnectedOnStart {
      status = .connecting
    }
  }

  func stopVPNTunnel() {
    stopCount += 1
    status = .disconnecting
  }

  func sendProviderMessage(_ messageData: Data, responseHandler: ((Data?) -> Void)?) throws {
    if let err = sendProviderMessageError {
      throw err
    }
    let req = try JSONDecoder().decode(TunnVpnIpcRequest.self, from: messageData)
    sentRequests.append(req)
    if let handler = ipcHandler {
      handler(req) { data in
        responseHandler?(data)
      }
    } else {
      let data = try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true))
      responseHandler?(data)
    }
  }

  func fetchLastDisconnectError(completionHandler: @escaping (Error?) -> Void) {
    if deferDisconnectErrorCallback {
      pendingDisconnectErrorCallbacks.append(completionHandler)
    } else {
      completionHandler(immediateDisconnectError)
    }
  }
}

private final class FakeVpnManager: TunnVpnManagerHandle {
  var isEnabled: Bool = true
  let fakeSession = FakeVpnSession()
  var session: TunnVpnManagerSession { fakeSession }

  var saveError: Error?
  var reloadError: Error?
  var saveCount: Int = 0
  var reloadCount: Int = 0
  var deferSave: Bool = false
  var pendingSaveCallbacks: [((Error?) -> Void)] = []
  var deferReload: Bool = false
  var pendingReloadCallbacks: [((Error?) -> Void)] = []
  var matchedConnection: NEVPNConnection?

  func matches(connection: NEVPNConnection) -> Bool {
    matchedConnection === connection
  }

  func saveToPreferences(completionHandler: @escaping (Error?) -> Void) {
    saveCount += 1
    if deferSave {
      pendingSaveCallbacks.append(completionHandler)
    } else {
      completionHandler(saveError)
    }
  }

  func loadFromPreferences(completionHandler: @escaping (Error?) -> Void) {
    reloadCount += 1
    if deferReload {
      pendingReloadCallbacks.append(completionHandler)
    } else {
      completionHandler(reloadError)
    }
  }
}

private final class FakeVpnManagerStore: TunnVpnManagerStore {
  var manager: FakeVpnManager?
  var loadError: Error?
  var newManagerFactory: () -> FakeVpnManager = { FakeVpnManager() }
  var deferLoad: Bool = false
  var pendingLoadCallbacks: [((TunnVpnManagerHandle?, Error?) -> Void)] = []

  func loadManager(completion: @escaping (TunnVpnManagerHandle?, Error?) -> Void) {
    if deferLoad {
      pendingLoadCallbacks.append(completion)
    } else {
      completion(manager, loadError)
    }
  }

  func makeNewManager() -> TunnVpnManagerHandle {
    newManagerFactory()
  }
}

// MARK: - Test Double for TunnPacketTunnelController

private final class FakePacketTunnelEngine: TunnPacketTunnelEngine {
  struct Call: Equatable {
    let method: String
    let tunID: String
    let arg: String
  }

  var calls: [Call] = []
  var networkConfigReply = #"{"ok":true,"mtu":4064,"local_address":"198.18.0.2","prefix_length":15,"subnet_mask":"255.254.0.0","dns_address":"198.18.0.1","excluded_ipv4_cidrs":["10.0.0.0/8","172.16.0.0/12","192.168.0.0/16","127.0.0.0/8","169.254.0.0/16"]}"#
  var startJSONReply = #"{"ok":true,"id":"tun-1","node":"tokyo","status":"direct-wan","policy":"bypass:86"}"#
  var setExitReply = #"{"ok":true,"node":"london","status":"peer-relay"}"#
  var setRoutePolicyReply = #"{"ok":true,"policy":"bypass:86"}"#
  var setRewriteHostsReply = #"{"ok":true}"#
  var updateNodesReply = #"{"ok":true}"#
  var statusReply = #"{"ok":true,"node":"tokyo","status":"direct-wan","policy":"all"}"#
  var startJSONHistory: [(fd: Int32, keyPEM: String, configJSON: String)] = []
  var onStartJSON: (() -> Void)?
  var upstreamDNSHistory: [(String, String)] = []
  var defaultInterfaceHistory: [(String, UInt32)] = []
  var notifyNetworkChangeHistory: [String] = []
  var platformInterfacesHistory: [String] = []
  var platformNAT64PrefixHistory: [String] = []
  var roamEvents: [String] = []
  var debugLogConfigHistory: [(String, Bool)] = []
  var clearDebugLogCount: Int = 0

  func networkConfig() -> String {
    calls.append(Call(method: "networkConfig", tunID: "", arg: ""))
    return networkConfigReply
  }

  func startJSON(fd: Int32, keyPEM: String, configJSON: String) -> String {
    onStartJSON?()
    startJSONHistory.append((fd: fd, keyPEM: keyPEM, configJSON: configJSON))
    calls.append(Call(method: "startJSON", tunID: "", arg: configJSON))
    return startJSONReply
  }

  func setExit(tunID: String, nodeName: String) -> String {
    calls.append(Call(method: "setExit", tunID: tunID, arg: nodeName))
    return setExitReply
  }

  func setRoutePolicy(tunID: String, policy: String) -> String {
    calls.append(Call(method: "setRoutePolicy", tunID: tunID, arg: policy))
    return setRoutePolicyReply
  }

  func setRewriteHosts(tunID: String, originsJSON: String) -> String {
    calls.append(Call(method: "setRewriteHosts", tunID: tunID, arg: originsJSON))
    return setRewriteHostsReply
  }

  func updateNodes(tunID: String, nodesJSON: String) -> String {
    calls.append(Call(method: "updateNodes", tunID: tunID, arg: nodesJSON))
    return updateNodesReply
  }

  func status(tunID: String) -> String {
    calls.append(Call(method: "status", tunID: tunID, arg: ""))
    return statusReply
  }

  func setUpstreamDNS(tunID: String, upstreamDNS: String) -> String {
    upstreamDNSHistory.append((tunID, upstreamDNS))
    roamEvents.append("setUpstreamDNS:\(tunID):\(upstreamDNS)")
    return #"{"ok":true}"#
  }

  func setDefaultInterface(tunID: String, ifIndex: UInt32) -> String {
    defaultInterfaceHistory.append((tunID, ifIndex))
    roamEvents.append("setDefaultInterface:\(tunID):\(ifIndex)")
    return #"{"ok":true}"#
  }

  func notifyNetworkChange(tunID: String) -> String {
    notifyNetworkChangeHistory.append(tunID)
    roamEvents.append("notifyNetworkChange:\(tunID)")
    return #"{"ok":true}"#
  }

  func setPlatformInterfaces(json: String) -> String {
    platformInterfacesHistory.append(json)
    return #"{"ok":true}"#
  }

  func setPlatformNAT64Prefix(prefix: String) -> String {
    platformNAT64PrefixHistory.append(prefix)
    return #"{"ok":true}"#
  }

  func configureDebugLog(dirPath: String, enabled: Bool) -> String {
    debugLogConfigHistory.append((dirPath, enabled))
    return #"{"ok":true}"#
  }

  func clearDebugLog() -> String {
    clearDebugLogCount += 1
    return #"{"ok":true}"#
  }
}

// MARK: - TunnVpnBridge & PacketTunnelController Tests

final class TunnVpnBridgeTests: XCTestCase {
  private var tempDir: URL!

  private final class BridgeFixture {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    var events: [BridgeVpnSnapshot] = []
    var writtenKeys: [(String, String)] = []
    lazy var bridge: TunnVpnBridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { [weak self] pem, launchID in
        self?.writtenKeys.append((pem, launchID))
        return errSecSuccess
      },
      onStateChanged: { [weak self] in self?.events.append($0) }
    )

    var session: FakeVpnSession { manager.fakeSession }

    init(
      installed: Bool = true,
      status: NEVPNStatus = .disconnected,
      deferLoad: Bool = false
    ) {
      manager.fakeSession.status = status
      if installed {
        store.manager = manager
      }
      store.deferLoad = deferLoad
    }
  }

  override func setUpWithError() throws {
    try super.setUpWithError()
    tempDir = FileManager.default.temporaryDirectory
      .appendingPathComponent("tunn-vpn-bridge-tests-\(UUID().uuidString)", isDirectory: true)
    try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
    TunnVpnShared.appGroupContainerURLResolver = { [weak self] in
      self?.tempDir
    }
  }

  override func tearDownWithError() throws {
    TunnVpnShared.resetTestSeamsForTesting()
    if let tempDir = tempDir {
      try? FileManager.default.removeItem(at: tempDir)
    }
    try super.tearDownWithError()
  }

  private func makeStartConfig(
    keyPem: String = "TEST-PEM-KEY",
    exitNode: String = "tokyo",
    routePolicy: String = "bypass:86",
    rewriteHosts: [String] = ["laptop.tunn:22879"]
  ) -> BridgeVpnStartConfig {
    BridgeVpnStartConfig(
      relay: "tunn.sh:22",
      keyPem: keyPem,
      hostKeyLine: "ssh-ed25519 AAAA",
      nodes: [BridgeVpnNode(name: "tokyo", hostKey: "ssh-ed25519 BBBB")],
      exitNode: exitNode,
      routePolicy: routePolicy,
      rewriteHosts: rewriteHosts
    )
  }

  // MARK: - Install Profile

  @MainActor
  func testInstallProfileAlreadyInstalledNewAndDenied() async throws {
    let f = BridgeFixture(installed: false)

    // 1. Denied by user when saveToPreferences returns configurationReadWriteFailed.
    let deniedManager = FakeVpnManager()
    deniedManager.saveError = NSError(
      domain: NEVPNErrorDomain,
      code: NEVPNError.configurationReadWriteFailed.rawValue,
      userInfo: [NSLocalizedDescriptionKey: "User denied"]
    )
    f.store.newManagerFactory = { deniedManager }
    let deniedResult = try await f.bridge.installProfile()
    XCTAssertEqual(deniedResult, .denied)
    XCTAssertEqual(deniedManager.saveCount, 1)
    XCTAssertEqual(deniedManager.reloadCount, 0)

    // 2. Installed cleanly: saves, reloads, and emits state.
    let freshManager = FakeVpnManager()
    f.store.newManagerFactory = { freshManager }
    let installedResult = try await f.bridge.installProfile()
    XCTAssertEqual(installedResult, .installed)
    XCTAssertEqual(freshManager.saveCount, 1)
    XCTAssertEqual(freshManager.reloadCount, 1)
    XCTAssertEqual(f.events.last?.profileInstalled, true)

    // 3. Already installed when loadManager returns existing profile.
    f.store.manager = freshManager
    let existingResult = try await f.bridge.installProfile()
    XCTAssertEqual(existingResult, .alreadyInstalled)
  }

  // MARK: - Start / Stop & Command Generation Races

  @MainActor
  func testStartValidationAndDisabledProfileAutoEnable() async throws {
    let f = BridgeFixture(installed: false)

    // Missing SSH key -> bad_args.
    do {
      _ = try await f.bridge.start(config: makeStartConfig(keyPem: ""))
      XCTFail("Expected bad_args error")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "bad_args")
    }

    // No profile installed -> not_installed.
    do {
      _ = try await f.bridge.start(config: makeStartConfig())
      XCTFail("Expected not_installed error")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "not_installed")
    }

    // Disabled profile is re-enabled, saved, reloaded, and started.
    f.manager.isEnabled = false
    f.store.manager = f.manager

    let snap = try await f.bridge.start(config: makeStartConfig())
    XCTAssertTrue(f.manager.isEnabled)
    XCTAssertEqual(f.manager.saveCount, 1)
    XCTAssertEqual(f.manager.reloadCount, 1)
    XCTAssertEqual(f.session.startOptionsHistory.count, 1)
    XCTAssertEqual(snap.status, .connecting)
    XCTAssertEqual(snap.exitNode, "tokyo")
    XCTAssertEqual(snap.routePolicy, "bypass:86")
    XCTAssertEqual(f.writtenKeys.count, 1)

    let persisted = try XCTUnwrap(TunnVpnShared.readStartConfig())
    XCTAssertEqual(persisted.launchID, f.writtenKeys[0].1)
    XCTAssertEqual(persisted.exitNode, "tokyo")
    XCTAssertEqual(persisted.rewriteHosts, ["laptop.tunn:22879"])
  }

  @MainActor
  func testStartSupersededByStopBeforeLoadManagerCompletes() async throws {
    let f = BridgeFixture(status: .disconnected, deferLoad: true)

    // Launch start (cmdGen = 1); suspended waiting on loadManager.
    let startTask = Task { @MainActor in
      try await f.bridge.start(config: makeStartConfig())
    }
    await Task.yield()
    XCTAssertEqual(f.store.pendingLoadCallbacks.count, 1)

    // Launch stop (cmdGen = 2) before start's loadManager resolves.
    let stopTask = Task { @MainActor in
      try await f.bridge.stop()
    }
    await Task.yield()
    XCTAssertEqual(f.store.pendingLoadCallbacks.count, 2)

    // Resolve start's stale loadManager callback first: must NOT start tunnel or write config.
    f.store.pendingLoadCallbacks.removeFirst()(f.manager, nil)
    f.store.pendingLoadCallbacks.removeFirst()(f.manager, nil)

    _ = try await startTask.value
    try await stopTask.value

    XCTAssertTrue(f.session.startOptionsHistory.isEmpty)
    XCTAssertNil(TunnVpnShared.readStartConfig())
  }

  @MainActor
  func testStartSupersededByNewerStartDuringSaveToPreferencesCleansUpLaunchState() async throws {
    let f = BridgeFixture()
    f.manager.isEnabled = false
    f.manager.deferSave = true

    // First start (cmdGen = 1) pauses inside saveToPreferences.
    let start1 = Task { @MainActor in
      try await f.bridge.start(config: makeStartConfig(exitNode: "tokyo"))
    }
    await Task.yield()
    XCTAssertEqual(f.manager.pendingSaveCallbacks.count, 1)

    // Second start (cmdGen = 2) arrives while manager is now enabled; completes immediately.
    f.manager.deferSave = false
    let snap2 = try await f.bridge.start(config: makeStartConfig(exitNode: "london"))
    XCTAssertEqual(snap2.exitNode, "london")
    XCTAssertEqual(f.session.startOptionsHistory.count, 1)

    // Resolve first start's stale save callback: must NOT start a second tunnel
    // and must NOT clobber the second start's persisted config.
    f.manager.pendingSaveCallbacks.removeFirst()(nil)

    _ = try await start1.value
    XCTAssertEqual(f.session.startOptionsHistory.count, 1)
    XCTAssertEqual(TunnVpnShared.readStartConfig()?.exitNode, "london")
  }

  // MARK: - Direct <-> Exit Mode Reconciliation & IPC Round-Trips

  @MainActor
  func testGetStateClearsStaleExitNodeWhenTunnelIsDirect() async throws {
    let f = BridgeFixture()

    // Start in exit mode ("tokyo").
    _ = try await f.bridge.start(config: makeStartConfig(exitNode: "tokyo", routePolicy: "bypass:86"))
    f.session.status = .connected

    // PacketTunnel reports Direct mode (empty node & status).
    f.session.ipcHandler = { req, reply in
      XCTAssertEqual(req.cmd, .status)
      let resp = TunnVpnIpcResponse(ok: true, node: "", status: "", policy: "")
      reply(try? JSONEncoder().encode(resp))
    }

    let directSnap = try await f.bridge.getState()
    XCTAssertEqual(directSnap.status, .connected)
    XCTAssertTrue(directSnap.profileInstalled)
    XCTAssertNil(directSnap.exitNode)
    XCTAssertEqual(directSnap.exitStatus, "")
    XCTAssertEqual(directSnap.routePolicy, "")
  }

  @MainActor
  func testIpcCommandsUpdateCacheAndPropagateErrors() async throws {
    let f = BridgeFixture(status: .connected)

    // setExit -> Exit mode, then Direct mode.
    f.session.ipcHandler = { req, reply in
      switch req.cmd {
      case .setExit:
        let node = req.node ?? ""
        let resp = TunnVpnIpcResponse(
          ok: true,
          node: node,
          status: node.isEmpty ? "" : "peer-relay"
        )
        reply(try? JSONEncoder().encode(resp))
      default:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
      }
    }

    let exitSnap = try await f.bridge.setExit(nodeName: "london")
    XCTAssertEqual(exitSnap.exitNode, "london")
    XCTAssertEqual(exitSnap.exitStatus, "peer-relay")

    let directSnap = try await f.bridge.setExit(nodeName: "")
    XCTAssertNil(directSnap.exitNode)
    XCTAssertEqual(directSnap.exitStatus, "")

    // updateNodes, setRoutePolicy, setRewriteHosts round-trips.
    try await f.bridge.updateNodes(nodes: [BridgeVpnNode(name: "paris", hostKey: "ssh-ed25519 CCCC")])
    try await f.bridge.setRoutePolicy(policy: "only:86")
    try await f.bridge.setRewriteHosts(origins: ["mac.tunn:5173", "laptop.tunn:22879"])

    let cmds = f.session.sentRequests.map(\.cmd)
    XCTAssertEqual(cmds, [.setExit, .setExit, .updateNodes, .setRoutePolicy, .setRewriteHosts])
    XCTAssertEqual(f.session.sentRequests[3].policy, "only:86")
    XCTAssertEqual(
      f.session.sentRequests[4].rewriteHostsJSON,
      #"["mac.tunn:5173","laptop.tunn:22879"]"#
    )
    XCTAssertEqual(f.bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "only:86")

    // Error propagation for all 4 IPC commands.
    f.session.ipcHandler = { _, reply in
      reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "boom")))
    }

    do {
      _ = try await f.bridge.setExit(nodeName: "tokyo")
      XCTFail("Expected set_exit_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_exit_failed")
      XCTAssertEqual(err.message, "boom")
    }

    do {
      try await f.bridge.setRoutePolicy(policy: "bad")
      XCTFail("Expected set_route_policy_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_route_policy_failed")
    }

    do {
      try await f.bridge.setRewriteHosts(origins: ["bad"])
      XCTFail("Expected set_rewrite_hosts_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_rewrite_hosts_failed")
    }

    do {
      try await f.bridge.updateNodes(nodes: [])
      XCTFail("Expected update_nodes_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "update_nodes_failed")
    }

    // Disconnected session rejects IPC with not_running.
    f.session.status = .disconnected
    do {
      _ = try await f.bridge.setExit(nodeName: "tokyo")
      XCTFail("Expected not_running")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "not_running")
    }
  }

  @MainActor
  func testIpcNilResponseThrowsAndSetRoutePolicyOnlyMutatesOnSuccess() async throws {
    let f = BridgeFixture(status: .connected)

    // Seed an initial routePolicy via a successful response with explicit policy.
    f.session.ipcHandler = { _, reply in
      reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, policy: "initial:1")))
    }
    try await f.bridge.setRoutePolicy(policy: "requested:1")
    XCTAssertEqual(f.bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "initial:1")

    // Go canonicalizes "all" to "" in its response; an explicit empty policy must be honored.
    f.session.ipcHandler = { _, reply in
      reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, policy: "")))
    }
    try await f.bridge.setRoutePolicy(policy: "all")
    XCTAssertEqual(f.bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "")

    // Re-seed to verify failure paths preserve the cached routePolicy.
    f.session.ipcHandler = { _, reply in
      reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, policy: "initial:1")))
    }
    try await f.bridge.setRoutePolicy(policy: "requested:1")
    XCTAssertEqual(f.bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "initial:1")

    // Nil IPC reply must throw for updateNodes, setRoutePolicy, and setRewriteHosts,
    // and must NOT mutate cached routePolicy.
    f.session.ipcHandler = { _, reply in reply(nil) }

    do {
      try await f.bridge.updateNodes(nodes: [BridgeVpnNode(name: "tokyo", hostKey: "k")])
      XCTFail("Expected update_nodes_failed on nil reply")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "update_nodes_failed")
    }

    do {
      try await f.bridge.setRoutePolicy(policy: "nil-reply")
      XCTFail("Expected set_route_policy_failed on nil reply")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_route_policy_failed")
    }
    XCTAssertEqual(f.bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "initial:1")

    do {
      try await f.bridge.setRewriteHosts(origins: ["mac.tunn:5173"])
      XCTFail("Expected set_rewrite_hosts_failed on nil reply")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_rewrite_hosts_failed")
    }

    // Error response must also preserve cached routePolicy.
    f.session.ipcHandler = { _, reply in
      reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "bad policy")))
    }
    do {
      try await f.bridge.setRoutePolicy(policy: "bad")
      XCTFail("Expected set_route_policy_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_route_policy_failed")
    }
    XCTAssertEqual(f.bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "initial:1")

    // Disconnected session must reject with not_running without mutating routePolicy.
    f.session.status = .disconnected
    do {
      try await f.bridge.setRoutePolicy(policy: "while-disconnected")
      XCTFail("Expected not_running")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "not_running")
    }
    XCTAssertEqual(f.bridge.snapshot(status: .disconnected, profileInstalled: true).routePolicy, "initial:1")

    // Stale setRoutePolicy response after status generation changes must not mutate cache.
    f.session.status = .connected
    var pendingReply: ((Data?) -> Void)?
    f.session.ipcHandler = { _, reply in pendingReply = reply }
    let inflight = Task { @MainActor in
      try await f.bridge.setRoutePolicy(policy: "stale-policy")
    }
    await Task.yield()
    XCTAssertNotNil(pendingReply)
    // Simulate a status change bumping statusGeneration before the IPC reply arrives.
    f.bridge.handleStatusChange(session: f.session, profileInstalled: true)
    pendingReply?(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, policy: "stale-policy")))
    try await inflight.value
    XCTAssertEqual(f.bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "initial:1")
  }

  // MARK: - Status Notification & statusGeneration Race

  @MainActor
  func testStatusGenerationSuppressesStaleDisconnectErrorAfterReconnect() async throws {
    let f = BridgeFixture(status: .disconnected)
    f.session.deferDisconnectErrorCallback = true

    // 1. Disconnected notification triggers async fetchLastDisconnectError (statusGen = 1).
    f.bridge.handleStatusChange(session: f.session, profileInstalled: true)
    XCTAssertEqual(f.session.pendingDisconnectErrorCallbacks.count, 1)
    XCTAssertTrue(f.events.isEmpty)

    // 2. Before fetchLastDisconnectError returns, tunnel transitions to .connected (statusGen = 2).
    f.session.status = .connected
    f.bridge.handleStatusChange(session: f.session, profileInstalled: true)
    XCTAssertEqual(f.events.count, 1)
    XCTAssertEqual(f.events.last?.status, .connected)
    XCTAssertNil(f.events.last?.lastError)

    // 3. Stale disconnect error arrives late; must be ignored completely.
    let staleErr = NSError(
      domain: "test",
      code: 1,
      userInfo: [NSLocalizedDescriptionKey: "stale disconnect error"]
    )
    f.session.pendingDisconnectErrorCallbacks.removeFirst()(staleErr)
    try await Task.sleep(nanoseconds: 20_000_000)

    XCTAssertEqual(f.events.count, 1)
    XCTAssertNil(f.bridge.snapshot(status: .connected, profileInstalled: true).lastError)
  }

  @MainActor
  func testQueuedConnectingAfterStopDoesNotEraseStopRequested() async throws {
    let f = BridgeFixture(status: .connected)

    // Explicit stop sets stopRequested = true.
    try await f.bridge.stop()
    TunnVpnShared.writeLastError("should be suppressed on user stop")

    // A queued .connecting notification arrives before .disconnected.
    f.session.status = .connecting
    f.bridge.handleStatusChange(session: f.session, profileInstalled: true)

    // Resulting .disconnected must still see stopRequested == true and suppress lastError.
    f.session.status = .disconnected
    f.bridge.handleStatusChange(session: f.session, profileInstalled: true)

    XCTAssertEqual(f.events.last?.status, .disconnected)
    XCTAssertNil(f.events.last?.lastError)
    XCTAssertNil(TunnVpnShared.readLastError())
  }

  @MainActor
  func testHandleStatusChangeWhenProfileNotInstalledResetsStateAndSkipsSideEffects() async throws {
    let f = BridgeFixture(status: .connected)
    f.session.deferDisconnectErrorCallback = true

    // Seed exit metadata via connected setExit.
    f.session.ipcHandler = { _, reply in
      reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, node: "tokyo", status: "peer-relay")))
    }
    let seededExit = try await f.bridge.setExit(nodeName: "tokyo")
    XCTAssertEqual(seededExit.exitNode, "tokyo")
    XCTAssertEqual(seededExit.exitStatus, "peer-relay")

    // 1. Connected notification with profileInstalled == false must reset exit state
    // and must NOT adopt vpn_live_status.json.
    TunnVpnShared.writeLiveStatus(
      TunnVpnLiveStatus(
        launchID: "launch-uninstalled",
        tunID: "tun-1",
        seq: 1,
        node: "london",
        status: "direct-wan"
      )
    )
    f.events.removeAll()
    f.bridge.handleStatusChange(session: f.session, profileInstalled: false)

    XCTAssertEqual(f.events.count, 1)
    XCTAssertFalse(f.events[0].profileInstalled)
    XCTAssertEqual(f.events[0].status, .connected)
    XCTAssertNil(f.events[0].exitNode)
    XCTAssertEqual(f.events[0].exitStatus, "")
    XCTAssertNil(f.events[0].lastError)
    XCTAssertTrue(f.session.pendingDisconnectErrorCallbacks.isEmpty)

    // 2. Disconnected notification with profileInstalled == false and a shared error
    // must clear existing/shared lastError and must NOT invoke fetchLastDisconnectError.
    TunnVpnShared.writeLastError("prior sticky error")
    f.bridge.reconcileStateForGetState(status: .disconnected, profileInstalled: true)
    XCTAssertEqual(f.bridge.snapshot(status: .disconnected, profileInstalled: true).lastError, "prior sticky error")

    TunnVpnShared.writeLastError("uninstalled error")
    f.session.status = .disconnected
    f.events.removeAll()
    f.bridge.handleStatusChange(session: f.session, profileInstalled: false)

    XCTAssertTrue(f.session.pendingDisconnectErrorCallbacks.isEmpty)
    XCTAssertNil(TunnVpnShared.readLastError())
    XCTAssertEqual(f.events.count, 1)
    XCTAssertFalse(f.events[0].profileInstalled)
    XCTAssertEqual(f.events[0].status, .disconnected)
    XCTAssertNil(f.events[0].lastError)
    XCTAssertNil(f.events[0].exitNode)
    XCTAssertEqual(f.events[0].exitStatus, "")

    // 3. Disconnected notification with profileInstalled == false and NO shared error
    // must still NOT invoke fetchLastDisconnectError.
    f.events.removeAll()
    f.bridge.handleStatusChange(session: f.session, profileInstalled: false)

    XCTAssertTrue(f.session.pendingDisconnectErrorCallbacks.isEmpty)
    XCTAssertEqual(f.events.count, 1)
    XCTAssertFalse(f.events[0].profileInstalled)
    XCTAssertEqual(f.events[0].status, .disconnected)
    XCTAssertNil(f.events[0].lastError)
  }

  // MARK: - PacketTunnelController IPC & Interface Dedup

  func testPacketTunnelControllerRejectsMalformedAndInactiveTunnelMessages() throws {
    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)

    // Malformed JSON payload.
    let badResp = controller.handleAppMessageData(Data("not-json".utf8))
    XCTAssertFalse(badResp.ok)
    XCTAssertEqual(badResp.error, "Invalid IPC request payload.")

    // Tunnel not active: status / setExit / setRoutePolicy / setRewriteHosts / updateNodes fail.
    for cmd in [
      TunnVpnIpcCommandType.status,
      .setExit,
      .setRoutePolicy,
      .setRewriteHosts,
      .updateNodes,
    ] {
      let payload = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: cmd))
      let resp = controller.handleAppMessageData(payload)
      XCTAssertFalse(resp.ok)
      XCTAssertEqual(resp.error, "Tunnel engine is not running.")
    }
    XCTAssertTrue(engine.calls.isEmpty)

    // Debug log commands succeed even while tunnel is inactive (enable, disable, clear).
    var debugCallbacks: [Bool] = []
    controller.onDebugLogStateChanged = { debugCallbacks.append($0) }

    let enablePayload = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .setDebugLog, enabled: true))
    XCTAssertTrue(controller.handleAppMessageData(enablePayload).ok)
    XCTAssertTrue(controller.debugLogEnabled)
    XCTAssertEqual(debugCallbacks, [true])
    XCTAssertEqual(engine.debugLogConfigHistory.count, 1)
    XCTAssertEqual(engine.debugLogConfigHistory[0].1, true)

    let disablePayload = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .setDebugLog, enabled: false))
    XCTAssertTrue(controller.handleAppMessageData(disablePayload).ok)
    XCTAssertFalse(controller.debugLogEnabled)
    XCTAssertEqual(debugCallbacks, [true, false])
    XCTAssertEqual(engine.debugLogConfigHistory.count, 2)
    XCTAssertEqual(engine.debugLogConfigHistory[1].0, "")
    XCTAssertEqual(engine.debugLogConfigHistory[1].1, false)

    let clearPayload = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .clearDebugLog))
    XCTAssertTrue(controller.handleAppMessageData(clearPayload).ok)
    XCTAssertEqual(engine.clearDebugLogCount, 1)
  }

  func testPacketTunnelControllerDispatchesIpcAndDeduplicatesDefaultInterface() throws {
    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)
    var debugCallbacks: [Bool] = []
    controller.onDebugLogStateChanged = { debugCallbacks.append($0) }

    // Interface change before activation is ignored.
    XCTAssertFalse(controller.handleInterfaceChange(5))
    XCTAssertTrue(engine.defaultInterfaceHistory.isEmpty)

    // Activate with initial interface index 5: records lastBoundInterfaceIndex
    // without re-invoking setDefaultInterface (already bound via initial_if_index
    // inside tunn_tun_start_json) and notifies debug-log state observer.
    controller.activateTunnel(id: "tun-42", initialInterfaceIndex: 5)
    XCTAssertEqual(controller.tunID, "tun-42")
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 5)
    XCTAssertEqual(debugCallbacks, [false])
    XCTAssertTrue(engine.defaultInterfaceHistory.isEmpty)

    // Duplicate index (e.g. NWPathMonitor first event), nil, and 0 are ignored.
    XCTAssertFalse(controller.handleInterfaceChange(5))
    XCTAssertFalse(controller.handleInterfaceChange(nil))
    XCTAssertFalse(controller.handleInterfaceChange(0))
    XCTAssertTrue(engine.defaultInterfaceHistory.isEmpty)

    // New physical interface index 9 triggers FFI update.
    XCTAssertTrue(controller.handleInterfaceChange(9))
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 9)
    XCTAssertEqual(engine.defaultInterfaceHistory.count, 1)
    XCTAssertEqual(engine.defaultInterfaceHistory[0].0, "tun-42")
    XCTAssertEqual(engine.defaultInterfaceHistory[0].1, 9)


    // Dispatch all active tunnel IPC commands.
    let statusResp = controller.handleAppMessageData(
      try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .status))
    )
    XCTAssertTrue(statusResp.ok)
    XCTAssertEqual(statusResp.node, "tokyo")
    XCTAssertEqual(statusResp.status, "direct-wan")
    XCTAssertEqual(statusResp.policy, "all")

    let exitResp = controller.handleAppMessageData(
      try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .setExit, node: "london"))
    )
    XCTAssertTrue(exitResp.ok)
    XCTAssertEqual(exitResp.node, "london")
    XCTAssertEqual(exitResp.status, "peer-relay")

    let policyResp = controller.handleAppMessageData(
      try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .setRoutePolicy, policy: "bypass:86"))
    )
    XCTAssertTrue(policyResp.ok)
    XCTAssertEqual(policyResp.policy, "bypass:86")

    let rewriteResp = controller.handleAppMessageData(
      try JSONEncoder().encode(
        TunnVpnIpcRequest(cmd: .setRewriteHosts, rewriteHostsJSON: #"["mac.tunn:5173"]"#)
      )
    )
    XCTAssertTrue(rewriteResp.ok)

    let nodesResp = controller.handleAppMessageData(
      try JSONEncoder().encode(
        TunnVpnIpcRequest(cmd: .updateNodes, nodesJSON: #"[{"name":"tokyo"}]"#)
      )
    )
    XCTAssertTrue(nodesResp.ok)

    // Engine error JSON propagates cleanly.
    engine.setExitReply = #"{"error":"exit node unreachable"}"#
    let errResp = controller.handleAppMessageData(
      try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .setExit, node: "missing"))
    )
    XCTAssertFalse(errResp.ok)
    XCTAssertEqual(errResp.error, "exit node unreachable")

    // Deactivating resets tunID and interface binding and notifies debug-log observer.
    XCTAssertEqual(controller.deactivateTunnel(), "tun-42")
    XCTAssertNil(controller.tunID)
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 0)
    XCTAssertEqual(debugCallbacks, [false, false])
    XCTAssertFalse(controller.handleInterfaceChange(9))
  }

  func testPacketTunnelControllerStartGenerationInvalidatesOnDeactivateAndSupersede() {
    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)

    XCTAssertEqual(controller.startGeneration, 0)

    // Pre-activation stopTunnel (tunID == nil) invalidates the in-flight start generation.
    let gen1 = controller.beginStart()
    XCTAssertEqual(gen1, 1)
    XCTAssertTrue(controller.isStartGenerationCurrent(gen1))
    XCTAssertNil(controller.deactivateTunnel())
    XCTAssertFalse(controller.isStartGenerationCurrent(gen1))
    XCTAssertGreaterThan(controller.startGeneration, gen1)

    // Active-tunnel deactivation invalidates the generation and resets lastBoundInterfaceIndex,
    // while initial activation preserves interface dedup without a redundant FFI call until deactivation.
    let gen2 = controller.beginStart()
    XCTAssertTrue(controller.isStartGenerationCurrent(gen2))
    controller.activateTunnel(id: "tun-100", initialInterfaceIndex: 7)
    XCTAssertTrue(controller.isStartGenerationCurrent(gen2))
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 7)
    XCTAssertFalse(controller.handleInterfaceChange(7))
    XCTAssertTrue(engine.defaultInterfaceHistory.isEmpty)
    XCTAssertEqual(controller.deactivateTunnel(), "tun-100")
    XCTAssertFalse(controller.isStartGenerationCurrent(gen2))
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 0)

    // A superseding beginStart() invalidates the prior generation while the new one stays current.
    let gen3 = controller.beginStart()
    XCTAssertTrue(controller.isStartGenerationCurrent(gen3))
    let gen4 = controller.beginStart()
    XCTAssertNotEqual(gen3, gen4)
    XCTAssertFalse(controller.isStartGenerationCurrent(gen3))
    XCTAssertTrue(controller.isStartGenerationCurrent(gen4))
  }

  func testPacketTunnelControllerStartJSONRegistersLiveStatusBeforeStartAndClearsOnError() throws {
    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)
    var events: [String] = []
    controller.onRegisterLiveStatusCallback = { events.append("registerLiveStatus") }
    controller.onClearLiveStatusCallback = { events.append("clearLiveStatus") }
    engine.onStartJSON = { events.append("startJSON") }

    // 1. Success path: registerLiveStatus MUST precede startJSON, clearLiveStatus is NOT called,
    // and lastBoundInterfaceIndex is recorded without a redundant setDefaultInterface FFI call.
    let keyPEM = "-----BEGIN OPENSSH PRIVATE KEY-----\nsecret\n-----END OPENSSH PRIVATE KEY-----\n"
    let cfgJSON = #"{"mtu":4064,"relay":"tunn.sh","initial_if_index":7}"#
    let okResp = controller.startJSON(
      fd: 12,
      keyPEM: keyPEM,
      configJSON: cfgJSON,
      initialInterfaceIndex: 7
    )
    XCTAssertTrue(okResp.ok)
    XCTAssertEqual(okResp.id, "tun-1")
    XCTAssertEqual(okResp.node, "tokyo")
    XCTAssertEqual(okResp.status, "direct-wan")
    XCTAssertEqual(okResp.policy, "bypass:86")
    XCTAssertEqual(events, ["registerLiveStatus", "startJSON"])
    XCTAssertEqual(controller.tunID, "tun-1")
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 7)
    XCTAssertTrue(engine.defaultInterfaceHistory.isEmpty)
    XCTAssertEqual(engine.startJSONHistory.count, 1)
    XCTAssertEqual(engine.startJSONHistory[0].fd, 12)
    XCTAssertEqual(engine.startJSONHistory[0].keyPEM, keyPEM)
    XCTAssertEqual(engine.startJSONHistory[0].configJSON, cfgJSON)
    XCTAssertFalse(controller.handleInterfaceChange(7))
    XCTAssertTrue(controller.handleInterfaceChange(11))
    XCTAssertEqual(engine.defaultInterfaceHistory.count, 1)
    XCTAssertEqual(engine.defaultInterfaceHistory[0].1, 11)

    _ = controller.deactivateTunnel()

    // 2. Engine error path: clearLiveStatus MUST run after failed startJSON.
    events.removeAll()
    engine.startJSONReply = #"{"error":"exit: UDP blocked"}"#
    let errResp = controller.startJSON(
      fd: 13,
      keyPEM: keyPEM,
      configJSON: cfgJSON,
      initialInterfaceIndex: 7
    )
    XCTAssertFalse(errResp.ok)
    XCTAssertEqual(errResp.error, "exit: UDP blocked")
    XCTAssertEqual(events, ["registerLiveStatus", "startJSON", "clearLiveStatus"])
    XCTAssertNil(controller.tunID)
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 0)

    // 3. Missing/empty id and malformed replies also clear live status and fail closed.
    for badReply in [#"{"ok":true}"#, #"{"ok":true,"id":""}"#, "{bad"] {
      events.removeAll()
      engine.startJSONReply = badReply
      let resp = controller.startJSON(fd: 14, keyPEM: keyPEM, configJSON: cfgJSON)
      XCTAssertFalse(resp.ok, "must fail closed for \(badReply)")
      XCTAssertFalse((resp.error ?? "").isEmpty)
      XCTAssertEqual(
        events,
        ["registerLiveStatus", "startJSON", "clearLiveStatus"],
        "must clear live status callback on error for \(badReply)"
      )
      XCTAssertNil(controller.tunID)
    }
  }


  // MARK: - Network Roam State Machine & Link Signature Hygiene

  func testPacketTunnelControllerNetworkRoamStateMachine() {
    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)

    // Inactive tunnel ignores all path updates.
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(
        isSatisfied: true,
        ifIndex: 5,
        linkSignature: "5|192.168.1.10|192.168.1.1"
      ),
      .none
    )
    XCTAssertTrue(engine.defaultInterfaceHistory.isEmpty)
    XCTAssertTrue(engine.notifyNetworkChangeHistory.isEmpty)

    // Activate with initialInterfaceIndex = 5.
    controller.activateTunnel(id: "tun-roam", initialInterfaceIndex: 5)
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 5)
    XCTAssertNil(controller.lastLinkSignature)
    XCTAssertFalse(controller.lostConnectivitySinceLastActive)

    // 1. Initial NWPathMonitor callback with matching initialInterfaceIndex adopts
    // baseline signature silently without firing setDefaultInterface or notifyNetworkChange.
    let wifiA = "5|192.168.1.10|192.168.1.1"
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: wifiA),
      .none
    )
    XCTAssertEqual(controller.lastLinkSignature, wifiA)
    XCTAssertTrue(engine.defaultInterfaceHistory.isEmpty)
    XCTAssertTrue(engine.notifyNetworkChangeHistory.isEmpty)

    // 2. Unchanged signature or transient empty signature on same interface is a no-op.
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: wifiA),
      .none
    )
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: nil),
      .none
    )
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: "   "),
      .none
    )
    XCTAssertEqual(controller.lastLinkSignature, wifiA)
    XCTAssertTrue(engine.defaultInterfaceHistory.isEmpty)
    XCTAssertTrue(engine.notifyNetworkChangeHistory.isEmpty)

    // 3. Same interface with changed linkSignature (Wi-Fi A -> Wi-Fi B / DHCP change)
    // fires notifyNetworkChange ONLY (not setDefaultInterface).
    let wifiB = "5|10.0.0.23|10.0.0.1"
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: wifiB),
      .notifiedNetworkChange
    )
    XCTAssertEqual(controller.lastLinkSignature, wifiB)
    XCTAssertTrue(engine.defaultInterfaceHistory.isEmpty)
    XCTAssertEqual(engine.notifyNetworkChangeHistory, ["tun-roam"])

    // Repeat of wifiB does not re-fire.
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: wifiB),
      .none
    )
    XCTAssertEqual(engine.notifyNetworkChangeHistory, ["tun-roam"])

    // 4. Offline (.unsatisfied) -> back online on same ifIndex fires notifyNetworkChange
    // even when the restored linkSignature matches the pre-offline signature.
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: false, ifIndex: 5, linkSignature: nil),
      .none
    )
    XCTAssertTrue(controller.lostConnectivitySinceLastActive)
    XCTAssertNil(controller.lastLinkSignature)
    // Repeated offline callback stays latched without firing.
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: false, ifIndex: nil, linkSignature: nil),
      .none
    )
    XCTAssertEqual(engine.notifyNetworkChangeHistory, ["tun-roam"])

    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: wifiB),
      .notifiedNetworkChange
    )
    XCTAssertFalse(controller.lostConnectivitySinceLastActive)
    XCTAssertEqual(controller.lastLinkSignature, wifiB)
    XCTAssertTrue(engine.defaultInterfaceHistory.isEmpty)
    XCTAssertEqual(engine.notifyNetworkChangeHistory, ["tun-roam", "tun-roam"])

    // Next unchanged callback after recovery is a no-op.
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: wifiB),
      .none
    )
    XCTAssertEqual(engine.notifyNetworkChangeHistory.count, 2)

    // 5. Interface index switch (Wi-Fi 5 -> Cellular 9) calls setDefaultInterface ONLY
    // and NEVER double-fires notifyNetworkChange (Go SetDefaultInterface resets already).
    let cell = "9|100.64.0.42|"
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 9, linkSignature: cell),
      .boundInterfaceChanged(9)
    )
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 9)
    XCTAssertEqual(controller.lastLinkSignature, cell)
    XCTAssertFalse(controller.lostConnectivitySinceLastActive)
    XCTAssertEqual(engine.defaultInterfaceHistory.count, 1)
    XCTAssertEqual(engine.defaultInterfaceHistory[0].0, "tun-roam")
    XCTAssertEqual(engine.defaultInterfaceHistory[0].1, 9)
    XCTAssertEqual(engine.notifyNetworkChangeHistory.count, 2)

    // 6. Offline -> back online on a DIFFERENT interface index also calls setDefaultInterface ONLY.
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: false, ifIndex: nil, linkSignature: nil),
      .none
    )
    XCTAssertTrue(controller.lostConnectivitySinceLastActive)
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: wifiA),
      .boundInterfaceChanged(5)
    )
    XCTAssertFalse(controller.lostConnectivitySinceLastActive)
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 5)
    XCTAssertEqual(controller.lastLinkSignature, wifiA)
    XCTAssertEqual(engine.defaultInterfaceHistory.count, 2)
    XCTAssertEqual(engine.defaultInterfaceHistory[1].1, 5)
    XCTAssertEqual(engine.notifyNetworkChangeHistory.count, 2)

    // 7. Deactivation resets roam state; startup with nil initialInterfaceIndex handles
    // initial offline cleanly without spurious notifyNetworkChange.
    _ = controller.deactivateTunnel()
    XCTAssertNil(controller.lastLinkSignature)
    XCTAssertFalse(controller.lostConnectivitySinceLastActive)

    controller.activateTunnel(id: "tun-roam-2", initialInterfaceIndex: nil)
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: false, ifIndex: nil, linkSignature: nil),
      .none
    )
    XCTAssertFalse(controller.lostConnectivitySinceLastActive)
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 7, linkSignature: "7|192.168.2.5|192.168.2.1"),
      .boundInterfaceChanged(7)
    )
    XCTAssertEqual(engine.defaultInterfaceHistory.count, 3)
    XCTAssertEqual(engine.defaultInterfaceHistory[2].1, 7)
    XCTAssertEqual(engine.notifyNetworkChangeHistory.count, 2)
    // Verify startup OS DNS clearing: cleared ONLY on actual network changes
    // (step 3 wifiA->wifiB, step 5 ifIndex 5->9, step 6 ifIndex 9->5), NEVER on
    // initial baseline, same-network offline->online recovery (step 4), or
    // initial interface bind from nil (step 7).
    XCTAssertEqual(
      engine.roamEvents,
      [
        "setUpstreamDNS:tun-roam:",
        "notifyNetworkChange:tun-roam",
        "notifyNetworkChange:tun-roam",
        "setUpstreamDNS:tun-roam:",
        "setDefaultInterface:tun-roam:9",
        "setUpstreamDNS:tun-roam:",
        "setDefaultInterface:tun-roam:5",
        "setDefaultInterface:tun-roam-2:7",
      ]
    )
  }

  func testPacketTunnelControllerRoamClearsUpstreamDNSAcrossOfflineNetworkSwitch() {
    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)
    controller.activateTunnel(id: "tun-dns", initialInterfaceIndex: 5)

    let wifiA = "5|192.168.1.10|192.168.1.1"
    let wifiB = "5|10.20.0.15|10.20.0.1"

    // Adopt baseline Wi-Fi A.
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: wifiA),
      .none
    )
    XCTAssertTrue(engine.roamEvents.isEmpty)

    // Brief same-network offline -> online with nil signature preserves startup OS DNS.
    _ = controller.handleNetworkPathUpdate(isSatisfied: false, ifIndex: 5, linkSignature: nil)
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: nil),
      .notifiedNetworkChange
    )
    XCTAssertEqual(engine.roamEvents, ["notifyNetworkChange:tun-dns"])
    // Subsequent identical Wi-Fi A signature is adopted silently (no DNS clear, no second roam).
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: wifiA),
      .none
    )
    XCTAssertEqual(engine.roamEvents, ["notifyNetworkChange:tun-dns"])

    // Offline on Wi-Fi A -> online directly on Wi-Fi B (same en0 ifIndex, distinct signature)
    // clears stale startup OS DNS BEFORE notifyNetworkChange.
    engine.roamEvents.removeAll()
    _ = controller.handleNetworkPathUpdate(isSatisfied: false, ifIndex: nil, linkSignature: nil)
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: wifiB),
      .notifiedNetworkChange
    )
    XCTAssertEqual(
      engine.roamEvents,
      [
        "setUpstreamDNS:tun-dns:",
        "notifyNetworkChange:tun-dns",
      ]
    )

    // Offline on Wi-Fi B -> online with nil signature first, then Wi-Fi A signature arrives:
    // clears stale startup OS DNS BEFORE notifyNetworkChange once distinct signature is observed.
    engine.roamEvents.removeAll()
    _ = controller.handleNetworkPathUpdate(isSatisfied: false, ifIndex: nil, linkSignature: nil)
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: nil),
      .notifiedNetworkChange
    )
    XCTAssertEqual(engine.roamEvents, ["notifyNetworkChange:tun-dns"])
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 5, linkSignature: wifiA),
      .notifiedNetworkChange
    )
    XCTAssertEqual(
      engine.roamEvents,
      [
        "notifyNetworkChange:tun-dns",
        "setUpstreamDNS:tun-dns:",
        "notifyNetworkChange:tun-dns",
      ]
    )
  }

  func testPacketTunnelControllerLinkSignatureFilteringAndCanonicalization() {
    // Physical interface exclusion list.
    for ignored in ["", "utun0", "utun12", "lo0", "awdl0", "llw0"] {
      XCTAssertTrue(
        TunnPacketTunnelController.isIgnoredPhysicalInterfaceName(ignored),
        "expected \(ignored) to be ignored"
      )
    }
    for physical in ["en0", "en1", "pdp_ip0", "pdp_ip1"] {
      XCTAssertFalse(
        TunnPacketTunnelController.isIgnoredPhysicalInterfaceName(physical),
        "expected \(physical) to be kept"
      )
    }

    // Zero ifIndex or link-local-only inputs return nil.
    XCTAssertNil(
      TunnPacketTunnelController.buildLinkSignature(
        ifIndex: 0,
        addresses: ["192.168.1.10"],
        gateways: ["192.168.1.1"]
      )
    )
    XCTAssertNil(
      TunnPacketTunnelController.buildLinkSignature(
        ifIndex: 5,
        addresses: ["fe80::1", "fe80::abcd%en0", "febf::1", "169.254.10.2", "0.0.0.0", "::", "ff02::1"],
        gateways: ["[fe80::1%en0]:0", "fe80::2%en0", "169.254.0.1:0", "::"]
      )
    )

    // Benign link-local churn and input reordering produce identical canonical signatures.
    let baseline = TunnPacketTunnelController.buildLinkSignature(
      ifIndex: 5,
      addresses: ["192.168.1.10", "2001:DB8::42"],
      gateways: ["192.168.1.1"]
    )
    let withChurn = TunnPacketTunnelController.buildLinkSignature(
      ifIndex: 5,
      addresses: ["fe80::1234%en0", "2001:db8::42", "169.254.1.9", "192.168.1.10", "192.168.1.10"],
      gateways: ["[fe80::1%en0]:0", "192.168.1.1", "ff02::2", "192.168.1.1"]
    )
    XCTAssertEqual(baseline, "5|192.168.1.10,2001:db8::42|192.168.1.1")
    XCTAssertEqual(withChurn, baseline)

    // Distinct address or gateway produces a distinct signature.
    let changedAddr = TunnPacketTunnelController.buildLinkSignature(
      ifIndex: 5,
      addresses: ["192.168.1.25", "2001:db8::42"],
      gateways: ["192.168.1.1"]
    )
    let changedGw = TunnPacketTunnelController.buildLinkSignature(
      ifIndex: 5,
      addresses: ["192.168.1.10", "2001:db8::42"],
      gateways: ["192.168.1.254"]
    )
    XCTAssertNotEqual(changedAddr, baseline)
    XCTAssertNotEqual(changedGw, baseline)
  }

  func testPacketTunnelControllerSelectPhysicalInterfacePreservesIOSPriorityOrder() {
    let indices: [String: UInt32] = [
      "lo0": 1,
      "en0": 5,
      "en5": 6,
      "pdp_ip0": 9,
      "utun0": 12,
      "awdl0": 14,
      "llw0": 15,
    ]
    let resolve: (String) -> UInt32 = { indices[$0] ?? 0 }

    // Wi-Fi Assist: iOS places .cellular ahead of degraded .wifi.
    let wifiAssist = TunnPacketTunnelController.selectPhysicalInterface(
      from: [
        .init(name: "pdp_ip0", kind: .cellular),
        .init(name: "en0", kind: .wifi),
      ],
      resolveIfIndex: resolve
    )
    XCTAssertEqual(wifiAssist?.index, 9)
    XCTAssertEqual(wifiAssist?.name, "pdp_ip0")

    // Wired Ethernet ahead of Wi-Fi: iOS priority order is respected.
    let wired = TunnPacketTunnelController.selectPhysicalInterface(
      from: [
        .init(name: "en5", kind: .wiredEthernet),
        .init(name: "en0", kind: .wifi),
      ],
      resolveIfIndex: resolve
    )
    XCTAssertEqual(wired?.index, 6)
    XCTAssertEqual(wired?.name, "en5")

    // Loopback, ignored virtual/tunnel/P2P interfaces, and vanished (ifIndex == 0)
    // interfaces are skipped while preserving order of remaining interfaces.
    let filtered = TunnPacketTunnelController.selectPhysicalInterface(
      from: [
        .init(name: "lo0", kind: .loopback),
        .init(name: "custom_lo", kind: .loopback),
        .init(name: "utun0", kind: .other),
        .init(name: "awdl0", kind: .wifi),
        .init(name: "llw0", kind: .wifi),
        .init(name: "en99", kind: .wifi),
        .init(name: "pdp_ip0", kind: .cellular),
        .init(name: "en0", kind: .wifi),
      ],
      resolveIfIndex: resolve
    )
    XCTAssertEqual(filtered?.index, 9)
    XCTAssertEqual(filtered?.name, "pdp_ip0")

    // Completely offline startup returns nil -> initial_if_index encodes as 0.
    let offline = TunnPacketTunnelController.selectPhysicalInterface(
      from: [],
      resolveIfIndex: resolve
    )
    XCTAssertNil(offline)
    let startCfg = TunnVpnStartConfig(
      launchID: "launch-offline",
      relay: "relay.example.com",
      hostKeyLine: "relay.example.com ssh-ed25519 AAAA",
      nodesJSON: "[]",
      exitNode: "",
      routePolicy: "all",
      rewriteHosts: []
    )
    let encoded = TunnPacketTunnelController.encodeStartConfigJSON(
      config: startCfg,
      mtu: 1400,
      upstreamDNS: "",
      initialInterfaceIndex: offline?.index
    )
    let dict = encoded.flatMap { TunnPacketTunnelController.parseJSONDict($0) }
    XCTAssertEqual(dict?["initial_if_index"] as? Int, 0)
  }

  func testPacketTunnelControllerSelectFallbackPhysicalInterfaceFiltersLinkLocalAndPrefersCellularWhenExpensive() {
    let indices: [String: UInt32] = [
      "lo0": 1,
      "en0": 5,
      "en1": 6,
      "pdp_ip0": 9,
      "utun0": 12,
      "awdl0": 14,
      "llw0": 15,
      "bridge100": 20,
    ]
    let resolve: (String) -> UInt32 = { indices[$0] ?? 0 }

    // Cellular with Wi-Fi toggled on (unassociated) & Continuity en1 holding link-local only:
    // en0/en1 fe80:: and 169.254.* MUST be rejected so pdp_ip0 (10.x.x.x) is chosen.
    let cellularWithLinkLocalEn = TunnPacketTunnelController.selectFallbackPhysicalInterfaceIndex(
      from: [
        .init(name: "en0", address: "fe80::1"),
        .init(name: "en0", address: "fe80:5::abcd:1234"),
        .init(name: "en1", address: "169.254.10.2"),
        .init(name: "en1", address: "febf::1"),
        .init(name: "en1", address: "0.0.0.0"),
        .init(name: "en1", address: "::"),
        .init(name: "en1", address: "ff02::1"),
        .init(name: "pdp_ip0", address: "10.42.0.5"),
      ],
      preferCellular: false,
      resolveIfIndex: resolve
    )
    XCTAssertEqual(cellularWithLinkLocalEn, 9)

    // IPv6-only cellular with link-local en0 selects pdp_ip0.
    let cellularIPv6 = TunnPacketTunnelController.selectFallbackPhysicalInterfaceIndex(
      from: [
        .init(name: "en0", address: "fe80::1234"),
        .init(name: "pdp_ip0", address: "2607:fb90:1234::1"),
      ],
      preferCellular: false,
      resolveIfIndex: resolve
    )
    XCTAssertEqual(cellularIPv6, 9)

    // Both en0 and pdp_ip0 have routable addresses:
    // preferCellular == true (defaultPath?.isExpensive == true) selects pdp_ip0;
    // preferCellular == false selects en0.
    let dualActive: [TunnPacketTunnelController.InterfaceAddressEntry] = [
      .init(name: "en0", address: "192.168.1.10"),
      .init(name: "pdp_ip0", address: "10.42.0.5"),
    ]
    XCTAssertEqual(
      TunnPacketTunnelController.selectFallbackPhysicalInterfaceIndex(
        from: dualActive,
        preferCellular: true,
        resolveIfIndex: resolve
      ),
      9
    )
    XCTAssertEqual(
      TunnPacketTunnelController.selectFallbackPhysicalInterfaceIndex(
        from: dualActive,
        preferCellular: false,
        resolveIfIndex: resolve
      ),
      5
    )

    // Personal Hotspot over Wi-Fi (isExpensive == true, only en0 routable) falls back to en0.
    XCTAssertEqual(
      TunnPacketTunnelController.selectFallbackPhysicalInterfaceIndex(
        from: [.init(name: "en0", address: "172.20.10.2")],
        preferCellular: true,
        resolveIfIndex: resolve
      ),
      5
    )

    // Ignored interfaces (utun/awdl/llw/lo) with routable addresses are skipped;
    // pdp_ip0 is preferred over non-en/non-cellular interfaces like bridge100.
    XCTAssertEqual(
      TunnPacketTunnelController.selectFallbackPhysicalInterfaceIndex(
        from: [
          .init(name: "lo0", address: "127.0.0.1"),
          .init(name: "utun0", address: "100.64.0.1"),
          .init(name: "awdl0", address: "192.168.50.1"),
          .init(name: "llw0", address: "192.168.51.1"),
          .init(name: "bridge100", address: "192.168.2.1"),
          .init(name: "pdp_ip0", address: "10.42.0.5"),
        ],
        preferCellular: false,
        resolveIfIndex: resolve
      ),
      9
    )

    // Completely offline (no entries or only link-local/ignored entries) returns nil (0).
    XCTAssertNil(
      TunnPacketTunnelController.selectFallbackPhysicalInterfaceIndex(
        from: [],
        preferCellular: false,
        resolveIfIndex: resolve
      )
    )
    XCTAssertNil(
      TunnPacketTunnelController.selectFallbackPhysicalInterfaceIndex(
        from: [
          .init(name: "en0", address: "fe80::1"),
          .init(name: "en1", address: "169.254.1.2"),
          .init(name: "utun0", address: "100.64.0.1"),
        ],
        preferCellular: true,
        resolveIfIndex: resolve
      )
    )
  }

  func testPacketTunnelControllerStartJSONSeedsBaselineSignatureWithoutSpuriousReset() {
    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)
    let cellSig = "9|10.42.0.5|"

    let resp = controller.startJSON(
      fd: 15,
      keyPEM: "dummy-key",
      configJSON: #"{"mtu":1400,"initial_if_index":9}"#,
      initialInterfaceIndex: 9,
      initialLinkSignature: cellSig
    )
    XCTAssertTrue(resp.ok)
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 9)
    XCTAssertEqual(controller.lastLinkSignature, cellSig)
    XCTAssertTrue(engine.roamEvents.isEmpty)

    // Matching post-start NWPathMonitor event MUST NOT trigger setDefaultInterface,
    // setUpstreamDNS, or notifyNetworkChange.
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 9, linkSignature: cellSig),
      .none
    )
    XCTAssertTrue(engine.roamEvents.isEmpty)

    // Distinct signature on same interface DOES detect the network change.
    let newCellSig = "9|10.99.0.1|"
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 9, linkSignature: newCellSig),
      .notifiedNetworkChange
    )
    XCTAssertEqual(
      engine.roamEvents,
      [
        "setUpstreamDNS:tun-1:",
        "notifyNetworkChange:tun-1",
      ]
    )

    // Offline startup (initialInterfaceIndex: nil) ignores any stray signature and
    // binds cleanly once connectivity arrives.
    _ = controller.deactivateTunnel()
    engine.roamEvents.removeAll()
    let offlineResp = controller.startJSON(
      fd: 16,
      keyPEM: "dummy-key",
      configJSON: #"{"mtu":1400,"initial_if_index":0}"#,
      initialInterfaceIndex: nil,
      initialLinkSignature: "0|invalid|"
    )
    XCTAssertTrue(offlineResp.ok)
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 0)
    XCTAssertNil(controller.lastLinkSignature)
    XCTAssertTrue(engine.roamEvents.isEmpty)
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: false, ifIndex: nil, linkSignature: nil),
      .none
    )
    XCTAssertEqual(
      controller.handleNetworkPathUpdate(isSatisfied: true, ifIndex: 9, linkSignature: cellSig),
      .boundInterfaceChanged(9)
    )
    XCTAssertEqual(engine.roamEvents, ["setDefaultInterface:tun-1:9"])
  }

  func testPathPrimeSessionCompletesOnFirstPathTimeoutAndCancelWithoutDeadlock() {
    let serialQueue = DispatchQueue(label: "sh.tunn.test.path-prime")

    // 1. First path arrives before timeout: advances asynchronously on serialQueue
    //    without deadlock, cancels timeout, and routes subsequent updates to roam handling.
    let primedExp = expectation(description: "primed on first path")
    var primedResults: [String] = []
    var subsequentPaths: [String] = []
    serialQueue.async {
      let session = TunnPathPrimeSession<String>(
        queue: serialQueue,
        timeout: .milliseconds(250)
      ) { result in
        switch result {
        case .primed(let value):
          primedResults.append("primed:\(value)")
        case .timedOut:
          primedResults.append("timedOut")
        case .cancelled:
          primedResults.append("cancelled")
        }
        primedExp.fulfill()
      }
      serialQueue.async {
        if !session.receivePath("pdp_ip0") {
          subsequentPaths.append("pdp_ip0")
        }
        if !session.receivePath("en0") {
          subsequentPaths.append("en0")
        }
      }
    }
    wait(for: [primedExp], timeout: 1.0)
    serialQueue.sync {}
    XCTAssertEqual(primedResults, ["primed:pdp_ip0"])
    XCTAssertEqual(subsequentPaths, ["en0"])

    // 2. Timeout fires before any path arrives: completes once with .timedOut,
    //    and a late path is forwarded to roam handling (returns false).
    let timeoutExp = expectation(description: "timed out cleanly")
    var timeoutResults: [String] = []
    var lateSession: TunnPathPrimeSession<String>?
    serialQueue.async {
      lateSession = TunnPathPrimeSession<String>(
        queue: serialQueue,
        timeout: .milliseconds(40)
      ) { result in
        switch result {
        case .primed(let value):
          timeoutResults.append("primed:\(value)")
        case .timedOut:
          timeoutResults.append("timedOut")
        case .cancelled:
          timeoutResults.append("cancelled")
        }
        timeoutExp.fulfill()
      }
    }
    wait(for: [timeoutExp], timeout: 1.0)
    var lateConsumed = true
    serialQueue.sync {
      lateConsumed = lateSession?.receivePath("pdp_ip0") ?? true
    }
    XCTAssertFalse(lateConsumed)
    XCTAssertEqual(timeoutResults, ["timedOut"])

    // 3. Explicit cancel before path or timeout invokes .cancelled once immediately
    //    and suppresses later path and timeout callbacks.
    let cancelExp = expectation(description: "cancelled cleanly")
    var cancelResults: [String] = []
    var cancelledSession: TunnPathPrimeSession<String>?
    serialQueue.async {
      let session = TunnPathPrimeSession<String>(
        queue: serialQueue,
        timeout: .milliseconds(50)
      ) { result in
        switch result {
        case .primed(let value):
          cancelResults.append("primed:\(value)")
        case .timedOut:
          cancelResults.append("timedOut")
        case .cancelled:
          cancelResults.append("cancelled")
        }
        cancelExp.fulfill()
      }
      cancelledSession = session
      session.cancel()
      // Second cancel and late path must both be ignored.
      session.cancel()
      XCTAssertFalse(session.receivePath("en0"))
    }
    wait(for: [cancelExp], timeout: 1.0)
    // Wait briefly past the 50ms timeout window to confirm timeout does not fire again.
    let settleExp = expectation(description: "timeout suppressed after cancel")
    serialQueue.asyncAfter(deadline: .now() + .milliseconds(80)) {
      _ = cancelledSession
      settleExp.fulfill()
    }
    wait(for: [settleExp], timeout: 1.0)
    XCTAssertEqual(cancelResults, ["cancelled"])
  }

  // MARK: - setExit Failure Reconciliation

  @MainActor
  func testSetExitFailureReconcilesViaStatusIpcAndRethrowsOriginalError() async throws {
    let f = BridgeFixture(status: .connected)

    // Seed active exit node "tokyo" and routePolicy "bypass:86".
    f.session.ipcHandler = { req, reply in
      switch req.cmd {
      case .status:
        reply(try? JSONEncoder().encode(
          TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan", policy: "bypass:86")
        ))
      default:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
      }
    }
    let seeded = try await f.bridge.getState()
    XCTAssertEqual(seeded.exitNode, "tokyo")
    XCTAssertEqual(seeded.exitStatus, "direct-wan")
    XCTAssertEqual(seeded.routePolicy, "bypass:86")
    f.events.removeAll()

    // 1. Mid-switch failure: Go dropped back to Direct ("", "idle"); .status reconciles,
    // emits one snapshot, and rethrows original set_exit_failed error.
    f.session.ipcHandler = { req, reply in
      switch req.cmd {
      case .setExit:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "dial timeout")))
      case .status:
        reply(try? JSONEncoder().encode(
          TunnVpnIpcResponse(ok: true, node: "", status: "idle", policy: "bypass:86")
        ))
      default:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
      }
    }

    do {
      _ = try await f.bridge.setExit(nodeName: "london")
      XCTFail("Expected set_exit_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_exit_failed")
      XCTAssertEqual(err.message, "dial timeout")
    }
    let afterDrop = f.bridge.snapshot(status: .connected, profileInstalled: true)
    XCTAssertNil(afterDrop.exitNode)
    XCTAssertEqual(afterDrop.exitStatus, "idle")
    XCTAssertEqual(afterDrop.routePolicy, "bypass:86")
    XCTAssertEqual(f.events.count, 1)
    XCTAssertNil(f.events[0].exitNode)
    XCTAssertEqual(f.events[0].exitStatus, "idle")

    // 2. Pre-dial validation failure where previous exit stays active: .status matches
    // cached state, so no snapshot is pushed and original error is rethrown.
    f.session.ipcHandler = { req, reply in
      switch req.cmd {
      case .setExit:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan")))
      default:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
      }
    }
    _ = try await f.bridge.setExit(nodeName: "tokyo")
    f.events.removeAll()

    f.session.ipcHandler = { req, reply in
      switch req.cmd {
      case .setExit:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "unknown node")))
      case .status:
        reply(try? JSONEncoder().encode(
          TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan", policy: "bypass:86")
        ))
      default:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
      }
    }
    do {
      _ = try await f.bridge.setExit(nodeName: "missing")
      XCTFail("Expected set_exit_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_exit_failed")
      XCTAssertEqual(err.message, "unknown node")
    }
    XCTAssertEqual(f.bridge.snapshot(status: .connected, profileInstalled: true).exitNode, "tokyo")
    XCTAssertEqual(f.bridge.snapshot(status: .connected, profileInstalled: true).exitStatus, "direct-wan")
    XCTAssertTrue(f.events.isEmpty)

    // 3. Fallback clear when .status also fails for a non-empty target node:
    // clears exitNode/exitStatus, emits snapshot, and preserves original setExit error.
    f.session.ipcHandler = { req, reply in
      switch req.cmd {
      case .setExit:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "udp blocked")))
      case .status:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "status ipc failed")))
      default:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
      }
    }
    do {
      _ = try await f.bridge.setExit(nodeName: "london")
      XCTFail("Expected set_exit_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_exit_failed")
      XCTAssertEqual(err.message, "udp blocked")
    }
    let afterFallback = f.bridge.snapshot(status: .connected, profileInstalled: true)
    XCTAssertNil(afterFallback.exitNode)
    XCTAssertEqual(afterFallback.exitStatus, "")
    XCTAssertEqual(f.events.count, 1)
    XCTAssertNil(f.events[0].exitNode)
    XCTAssertEqual(f.events[0].exitStatus, "")

    // 4. Switching to Direct ("") fails and .status also fails: does NOT fallback-clear
    // cached exit node or emit a snapshot.
    f.session.ipcHandler = { req, reply in
      switch req.cmd {
      case .setExit:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan")))
      default:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
      }
    }
    _ = try await f.bridge.setExit(nodeName: "tokyo")
    f.events.removeAll()

    f.session.ipcHandler = { req, reply in
      switch req.cmd {
      case .setExit:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "clear failed")))
      case .status:
        reply(nil)
      default:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
      }
    }
    do {
      _ = try await f.bridge.setExit(nodeName: "")
      XCTFail("Expected set_exit_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_exit_failed")
      XCTAssertEqual(err.message, "clear failed")
    }
    XCTAssertEqual(f.bridge.snapshot(status: .connected, profileInstalled: true).exitNode, "tokyo")
    XCTAssertTrue(f.events.isEmpty)
  }

  @MainActor
  func testSetExitFailureReconciliationRespectsGenerationAndStatusGuards() async throws {
    // A. Status generation advances while follow-up .status IPC is in flight -> ignored.
    do {
      let f = BridgeFixture(status: .connected)
      f.session.ipcHandler = { req, reply in
        if req.cmd == .setExit {
          reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan")))
        } else {
          reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
        }
      }
      _ = try await f.bridge.setExit(nodeName: "tokyo")
      f.events.removeAll()

      var pendingStatusReply: ((Data?) -> Void)?
      f.session.ipcHandler = { req, reply in
        switch req.cmd {
        case .setExit:
          reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "switch failed")))
        case .status:
          pendingStatusReply = reply
        default:
          reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
        }
      }

      let task = Task { @MainActor in
        try await f.bridge.setExit(nodeName: "london")
      }
      for _ in 0..<10 where pendingStatusReply == nil {
        await Task.yield()
        try await Task.sleep(nanoseconds: 5_000_000)
      }
      XCTAssertNotNil(pendingStatusReply)

      // Bump statusGeneration via handleStatusChange before .status resolves.
      f.bridge.handleStatusChange(session: f.session, profileInstalled: true)
      let eventCountBeforeStatus = f.events.count

      pendingStatusReply?(try? JSONEncoder().encode(
        TunnVpnIpcResponse(ok: true, node: "osaka", status: "peer-relay", policy: "all")
      ))

      do {
        _ = try await task.value
        XCTFail("Expected set_exit_failed")
      } catch let err as VpnBridgeError {
        XCTAssertEqual(err.code, "set_exit_failed")
        XCTAssertEqual(err.message, "switch failed")
      }

      XCTAssertEqual(f.bridge.snapshot(status: .connected, profileInstalled: true).exitNode, "tokyo")
      XCTAssertEqual(f.events.count, eventCountBeforeStatus)
    }

    // B. Command generation advances via stop() while .status is in flight -> does not resurrect.
    do {
      let f = BridgeFixture(status: .connected)
      f.session.ipcHandler = { req, reply in
        if req.cmd == .setExit {
          reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan")))
        } else {
          reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
        }
      }
      _ = try await f.bridge.setExit(nodeName: "tokyo")
      f.events.removeAll()

      var pendingStatusReply: ((Data?) -> Void)?
      f.session.ipcHandler = { req, reply in
        switch req.cmd {
        case .setExit:
          reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "switch failed")))
        case .status:
          pendingStatusReply = reply
        default:
          reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
        }
      }

      let task = Task { @MainActor in
        try await f.bridge.setExit(nodeName: "london")
      }
      for _ in 0..<10 where pendingStatusReply == nil {
        await Task.yield()
        try await Task.sleep(nanoseconds: 5_000_000)
      }
      XCTAssertNotNil(pendingStatusReply)

      try await f.bridge.stop()
      f.session.status = .disconnected
      f.bridge.handleStatusChange(session: f.session, profileInstalled: true)
      let eventCountAfterStop = f.events.count

      pendingStatusReply?(try? JSONEncoder().encode(
        TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan", policy: "all")
      ))

      do {
        _ = try await task.value
        XCTFail("Expected set_exit_failed")
      } catch let err as VpnBridgeError {
        XCTAssertEqual(err.code, "set_exit_failed")
        XCTAssertEqual(err.message, "switch failed")
      }

      let snap = f.bridge.snapshot(status: .disconnected, profileInstalled: true)
      XCTAssertNil(snap.exitNode)
      XCTAssertEqual(snap.exitStatus, "")
      XCTAssertEqual(f.events.count, eventCountAfterStop)
    }

    // C. setExit failing while session is .connecting (not .connected) skips .status IPC
    // and rethrows original error without mutating state or pushing a snapshot.
    do {
      let f = BridgeFixture(status: .connecting)
      f.session.ipcHandler = { _, reply in
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "not ready")))
      }
      do {
        _ = try await f.bridge.setExit(nodeName: "london")
        XCTFail("Expected set_exit_failed")
      } catch let err as VpnBridgeError {
        XCTAssertEqual(err.code, "set_exit_failed")
        XCTAssertEqual(err.message, "not ready")
      }
      XCTAssertEqual(f.session.sentRequests.map(\.cmd), [.setExit])
      XCTAssertTrue(f.events.isEmpty)
    }
  }

  // MARK: - Live status Darwin notification & cold-connect read

  @MainActor
  func testBridgeDarwinLiveStatusUpdatesConnectedSnapshotAndIgnoresStaleSeq() async throws {
    let f = BridgeFixture(status: .connected)
    f.session.ipcHandler = { _, reply in
      let data = try? JSONEncoder().encode(
        TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan", policy: "all")
      )
      reply(data)
    }

    // Prime activeManager via getState().
    let initial = try await f.bridge.getState()
    XCTAssertEqual(initial.status, .connected)
    XCTAssertEqual(initial.exitNode, "tokyo")
    XCTAssertEqual(initial.exitStatus, "direct-wan")
    f.events.removeAll()

    // Extension writes live status (direct-wan -> peer-relay) and notifies.
    TunnVpnShared.writeLiveStatus(
      TunnVpnLiveStatus(
        launchID: "launch-a",
        tunID: "tun-1",
        seq: 1,
        node: "tokyo",
        status: "peer-relay"
      )
    )
    f.bridge.handleDarwinLiveStatusNotification()
    XCTAssertEqual(f.events.count, 1)
    XCTAssertEqual(f.events[0].exitNode, "tokyo")
    XCTAssertEqual(f.events[0].exitStatus, "peer-relay")

    // Re-reading the same seq does not re-emit.
    f.bridge.handleDarwinLiveStatusNotification()
    XCTAssertEqual(f.events.count, 1)

    // Disconnected session ignores live status notifications.
    f.session.status = .disconnected
    TunnVpnShared.writeLiveStatus(
      TunnVpnLiveStatus(
        launchID: "launch-a",
        tunID: "tun-1",
        seq: 2,
        node: "tokyo",
        status: "direct"
      )
    )
    f.bridge.handleDarwinLiveStatusNotification()
    XCTAssertEqual(f.events.count, 1)

    // Cold-connect reads the persisted live status file on .connected transition.
    f.session.status = .connected
    f.bridge.handleStatusChange(session: f.session, profileInstalled: true)
    XCTAssertEqual(f.events.count, 2)
    XCTAssertEqual(f.events[1].exitNode, "tokyo")
    XCTAssertEqual(f.events[1].exitStatus, "direct")
  }

  @MainActor
  func testStartInDirectModeClearsStaleLiveStatusBeforeConnected() async throws {
    let f = BridgeFixture(status: .disconnected)

    // Simulate a stale live-status file left behind by a crashed/superseded session.
    TunnVpnShared.writeLiveStatus(
      TunnVpnLiveStatus(
        launchID: "stale-launch",
        tunID: "stale-tun",
        seq: 3,
        node: "tokyo",
        status: "direct-wan"
      )
    )
    XCTAssertNotNil(TunnVpnShared.readLiveStatus())

    // Start a fresh session in Direct mode (exitNode == "").
    let startSnap = try await f.bridge.start(config: makeStartConfig(exitNode: ""))
    XCTAssertNil(startSnap.exitNode)
    XCTAssertEqual(startSnap.exitStatus, "")
    XCTAssertNil(TunnVpnShared.readLiveStatus())

    // When the tunnel reaches .connected in Direct mode, Go does not emit
    // OnExitStatus; the bridge must stay in Direct mode rather than adopting
    // the stale file.
    f.session.status = .connected
    f.bridge.handleStatusChange(session: f.session, profileInstalled: true)
    XCTAssertEqual(f.events.count, 1)
    XCTAssertEqual(f.events[0].status, .connected)
    XCTAssertNil(f.events[0].exitNode)
    XCTAssertEqual(f.events[0].exitStatus, "")
  }

  @MainActor
  func testStartReportsConnectingWhenSessionRemainsDisconnectedAndStillSurfacesLaterError() async throws {
    let f = BridgeFixture(status: .disconnected)
    f.session.keepDisconnectedOnStart = true

    // Real iOS NEVPNConnection.startVPNTunnel returns asynchronously before
    // session.status flips from .disconnected to .connecting.
    let startSnap = try await f.bridge.start(config: makeStartConfig(exitNode: "tokyo"))
    XCTAssertEqual(f.session.status, .disconnected)
    XCTAssertEqual(startSnap.status, .connecting)
    XCTAssertEqual(startSnap.exitNode, "tokyo")
    XCTAssertNil(startSnap.lastError)

    // If startup genuinely fails afterward, the subsequent .disconnected
    // status notification still surfaces the extension's error.
    TunnVpnShared.writeLastError("relay handshake failed")
    f.bridge.handleStatusChange(session: f.session, profileInstalled: true)
    XCTAssertEqual(f.events.count, 1)
    XCTAssertEqual(f.events[0].status, .disconnected)
    XCTAssertEqual(f.events[0].lastError, "relay handshake failed")
  }

  @MainActor
  func testStopWhileStartPendingCallsStopAndSuppressesStartupError() async throws {
    let f = BridgeFixture(status: .disconnected)
    f.session.keepDisconnectedOnStart = true

    // start() returns synthetic .connecting while NEVPNConnection.status is
    // still .disconnected.
    let startSnap = try await f.bridge.start(config: makeStartConfig(exitNode: "tokyo"))
    XCTAssertEqual(startSnap.status, .connecting)
    XCTAssertEqual(f.session.status, .disconnected)

    // Immediate stop() before status flips must still call stopVPNTunnel()
    // and keep stopRequested == true.
    try await f.bridge.stop()
    XCTAssertEqual(f.session.stopCount, 1)

    // If PacketTunnelProvider raced and wrote a startup error after
    // clearAllStartState(), the resulting .disconnected notification must
    // suppress it.
    TunnVpnShared.writeLastError("Missing tunn.sh VPN start configuration.")
    f.session.status = .disconnected
    f.bridge.handleStatusChange(session: f.session, profileInstalled: true)
    XCTAssertEqual(f.events.count, 1)
    XCTAssertEqual(f.events[0].status, .disconnected)
    XCTAssertNil(f.events[0].lastError)
    XCTAssertNil(TunnVpnShared.readLastError())
  }

  @MainActor
  func testRefreshLiveStatusSyncsWhenConnectedAndSkipsWhenUnchangedOrDisconnected() async throws {
    let f = BridgeFixture(status: .connected)
    f.session.ipcHandler = { _, reply in
      let data = try? JSONEncoder().encode(
        TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan", policy: "all")
      )
      reply(data)
    }

    // Prime activeManager via getState().
    let initial = try await f.bridge.getState()
    XCTAssertEqual(initial.status, .connected)
    XCTAssertEqual(initial.exitNode, "tokyo")
    XCTAssertEqual(initial.exitStatus, "direct-wan")
    f.events.removeAll()

    // Newer live status written while app was suspended -> refresh pushes update.
    TunnVpnShared.writeLiveStatus(
      TunnVpnLiveStatus(
        launchID: "launch-fg",
        tunID: "tun-1",
        seq: 1,
        node: "tokyo",
        status: "peer-relay"
      )
    )
    f.bridge.refreshLiveStatus()
    XCTAssertEqual(f.events.count, 1)
    XCTAssertEqual(f.events[0].status, .connected)
    XCTAssertEqual(f.events[0].exitNode, "tokyo")
    XCTAssertEqual(f.events[0].exitStatus, "peer-relay")

    // Calling refreshLiveStatus again with no change does not re-push.
    f.bridge.refreshLiveStatus()
    XCTAssertEqual(f.events.count, 1)

    // Newer seq with the same (node, status) also does not re-push.
    TunnVpnShared.writeLiveStatus(
      TunnVpnLiveStatus(
        launchID: "launch-fg",
        tunID: "tun-1",
        seq: 2,
        node: "tokyo",
        status: "peer-relay"
      )
    )
    f.bridge.refreshLiveStatus()
    XCTAssertEqual(f.events.count, 1)

    // Disconnected session is a no-op even when a newer file exists.
    f.session.status = .disconnected
    TunnVpnShared.writeLiveStatus(
      TunnVpnLiveStatus(
        launchID: "launch-fg",
        tunID: "tun-1",
        seq: 3,
        node: "london",
        status: "direct"
      )
    )
    f.bridge.refreshLiveStatus()
    XCTAssertEqual(f.events.count, 1)
  }

  // MARK: - Stale IPC Resurrection & Failed Start Cleanup Regressions

  @MainActor
  func testLateStatusAndSetExitIpcRepliesAfterStopDoNotResurrectExitState() async throws {
    func verifyLateReplyDoesNotResurrect(
      expectedCmd: TunnVpnIpcCommandType,
      ipcReply: TunnVpnIpcResponse,
      launch: @escaping @MainActor (TunnVpnBridge) async throws -> BridgeVpnSnapshot
    ) async throws {
      let f = BridgeFixture(status: .connected)
      var pendingReply: (() -> Void)?
      f.session.ipcHandler = { req, reply in
        XCTAssertEqual(req.cmd, expectedCmd)
        let data = try? JSONEncoder().encode(ipcReply)
        pendingReply = { reply(data) }
      }

      let inflightTask = Task { @MainActor in
        try await launch(f.bridge)
      }
      await Task.yield()
      XCTAssertNotNil(pendingReply, "expected \(expectedCmd.rawValue) IPC in flight")

      try await f.bridge.stop()
      f.session.status = .disconnected
      f.bridge.handleStatusChange(session: f.session, profileInstalled: true)

      pendingReply?()
      let snap = try await inflightTask.value
      XCTAssertEqual(snap.status, .disconnected)
      XCTAssertTrue(snap.profileInstalled)
      XCTAssertNil(snap.exitNode)
      XCTAssertEqual(snap.exitStatus, "")

      let currentSnap = f.bridge.snapshot(status: .disconnected, profileInstalled: true)
      XCTAssertNil(currentSnap.exitNode)
      XCTAssertEqual(currentSnap.exitStatus, "")
    }

    try await verifyLateReplyDoesNotResurrect(
      expectedCmd: .status,
      ipcReply: TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan", policy: "all"),
      launch: { try await $0.getState() }
    )
    try await verifyLateReplyDoesNotResurrect(
      expectedCmd: .setExit,
      ipcReply: TunnVpnIpcResponse(ok: true, node: "london", status: "peer-relay"),
      launch: { try await $0.setExit(nodeName: "london") }
    )
  }

  @MainActor
  func testFailedStartClearsStaleExitNode() async throws {
    let f = BridgeFixture(status: .disconnected)
    f.session.startError = NSError(
      domain: "test",
      code: 42,
      userInfo: [NSLocalizedDescriptionKey: "tunnel launch failed"]
    )

    do {
      _ = try await f.bridge.start(config: makeStartConfig(exitNode: "tokyo"))
      XCTFail("Expected start_failed error")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "start_failed")
    }

    let snapAfterStartFail = f.bridge.snapshot(status: .disconnected, profileInstalled: true)
    XCTAssertNil(snapAfterStartFail.exitNode)
    XCTAssertEqual(snapAfterStartFail.exitStatus, "")

    // Also verify enable_failed clears stale exitNode.
    f.session.startError = nil
    f.manager.isEnabled = false
    f.manager.saveError = NSError(
      domain: "test",
      code: 43,
      userInfo: [NSLocalizedDescriptionKey: "save failed"]
    )
    do {
      _ = try await f.bridge.start(config: makeStartConfig(exitNode: "london"))
      XCTFail("Expected enable_failed error")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "enable_failed")
    }

    let snapAfterEnableFail = f.bridge.snapshot(status: .disconnected, profileInstalled: true)
    XCTAssertNil(snapAfterEnableFail.exitNode)
    XCTAssertEqual(snapAfterEnableFail.exitStatus, "")
  }

  // MARK: - Bridge State Machine Deterministic Edge Cases

  func testBridgeStateReconciliationAndSnapshotInvariants() {
    var state = TunnVpnBridgeState()

    // Generation counters advance monotonically; beginCommand bumps both.
    XCTAssertEqual(state.beginCommand(), 1)
    XCTAssertEqual(state.commandGeneration, 1)
    XCTAssertEqual(state.statusGeneration, 1)
    XCTAssertEqual(state.nextStatusGeneration(), 2)
    XCTAssertEqual(state.commandGeneration, 1)

    // applyStatusIpcResponse ignores ok=false and trims whitespace on ok=true.
    state.applyStatusIpcResponse(
      TunnVpnIpcResponse(ok: true, node: "  tokyo  ", status: "direct-wan", policy: "bypass:86")
    )
    XCTAssertEqual(state.lastExitNode, "tokyo")
    XCTAssertEqual(state.lastExitStatus, "direct-wan")
    XCTAssertEqual(state.lastRoutePolicy, "bypass:86")

    state.applyStatusIpcResponse(
      TunnVpnIpcResponse(ok: false, node: "bad", status: "err", policy: "bad")
    )
    XCTAssertEqual(state.lastExitNode, "tokyo")
    XCTAssertEqual(state.lastExitStatus, "direct-wan")
    XCTAssertEqual(state.lastRoutePolicy, "bypass:86")

    // applySetExitResponse falls back to requestedNode and trims whitespace to nil when empty.
    state.applySetExitResponse(TunnVpnIpcResponse(ok: true, node: nil, status: "peer-relay"), requestedNode: "  london ")
    XCTAssertEqual(state.lastExitNode, "london")
    XCTAssertEqual(state.lastExitStatus, "peer-relay")
    state.applySetExitResponse(TunnVpnIpcResponse(ok: true, node: "   ", status: nil), requestedNode: "london")
    XCTAssertNil(state.lastExitNode)
    XCTAssertEqual(state.lastExitStatus, "")

    // Connecting/reasserting clear startPending & lastError while preserving stopRequested.
    state.stopRequested = true
    state.startPending = true
    state.lastError = "stale"
    state.reconcile(status: .reasserting, profileInstalled: true)
    XCTAssertFalse(state.startPending)
    XCTAssertNil(state.lastError)
    XCTAssertTrue(state.stopRequested)

    // Disconnecting leaves state intact; disconnected consumes stopRequested & suppresses shared error.
    state.startPending = true
    XCTAssertFalse(state.reconcile(status: .disconnecting, profileInstalled: true))
    XCTAssertTrue(state.stopRequested)
    XCTAssertTrue(state.startPending)
    TunnVpnShared.writeLastError("suppressed")
    XCTAssertFalse(state.reconcile(status: .disconnected, profileInstalled: true))
    XCTAssertFalse(state.stopRequested)
    XCTAssertTrue(state.startPending)
    XCTAssertNil(state.lastError)
    XCTAssertNil(TunnVpnShared.readLastError())

    // Disconnected without stopRequested or shared error requests disconnect error fetch
    // while still preserving startPending for getState() polling.
    XCTAssertTrue(state.reconcile(status: .disconnected, profileInstalled: true))
    XCTAssertTrue(state.startPending)

    // Uninstalled profile resets startPending and never requests disconnect error fetch.
    XCTAssertFalse(state.reconcile(status: .disconnected, profileInstalled: false))
    XCTAssertFalse(state.startPending)

    // snapshot suppresses lastError for active statuses and normalizes empty strings to nil.
    state.lastExitNode = ""
    state.lastError = "boom"
    for active in [NEVPNStatus.connecting, .connected, .reasserting] {
      let snap = state.snapshot(status: active, profileInstalled: true)
      XCTAssertNil(snap.lastError)
      XCTAssertNil(snap.exitNode)
    }
    XCTAssertEqual(state.snapshot(status: .disconnected, profileInstalled: true).lastError, "boom")
    state.lastError = ""
    XCTAssertNil(state.snapshot(status: .disconnected, profileInstalled: true).lastError)
  }

  // MARK: - Async Interleaving Stateful PBT

  private struct SplitMix64 {
    var state: UInt64

    init(seed: UInt64) {
      self.state = seed == 0 ? 0x9E37_79B9_7F4A_7C15 : seed
    }

    mutating func next() -> UInt64 {
      state &+= 0x9E37_79B9_7F4A_7C15
      var z = state
      z = (z ^ (z >> 30)) &* 0xBF58_476D_1CE4_E5B9
      z = (z ^ (z >> 27)) &* 0x94D0_49BB_1331_11EB
      return z ^ (z >> 31)
    }

    mutating func nextInt(_ upperBound: Int) -> Int {
      precondition(upperBound > 0)
      return Int(next() % UInt64(upperBound))
    }

    mutating func nextBool() -> Bool {
      (next() & 1) == 1
    }
  }

  @MainActor
  func testBridgeAsyncInterleavingsStatefulPbt() async throws {
    let allStatuses: [NEVPNStatus] = [
      .invalid, .disconnected, .connecting, .connected, .reasserting, .disconnecting,
    ]
    let nodes = ["", "tokyo", "london"]
    let exitStatuses = ["", "direct-wan", "peer-relay", "UDP blocked"]
    let launchIDs = ["launch-1", "launch-2"]

    for seed in UInt64(1)...UInt64(20) {
      var rng = SplitMix64(seed: seed)
      TunnVpnShared.clearAllStartState()
      TunnVpnShared.clearLastError()

      let f = BridgeFixture(deferLoad: true)
      f.manager.deferSave = true
      f.manager.deferReload = true
      f.session.deferDisconnectErrorCallback = true

      var deferIpcReplies = true
      var pendingIpcReplies: [(() -> Void)] = []
      f.session.ipcHandler = { req, reply in
        let resp: TunnVpnIpcResponse
        switch req.cmd {
        case .status:
          resp = TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan", policy: "all")
        case .setExit:
          let n = req.node ?? ""
          resp = TunnVpnIpcResponse(ok: true, node: n, status: n.isEmpty ? "" : "peer-relay")
        default:
          resp = TunnVpnIpcResponse(ok: true)
        }
        let encoded = try? JSONEncoder().encode(resp)
        if deferIpcReplies {
          pendingIpcReplies.append { reply(encoded) }
        } else {
          reply(encoded)
        }
      }

      var launchedTasks: [Task<Void, Never>] = []
      var completedCount = 0

      for step in 0..<40 {
        switch rng.nextInt(12) {
        case 0:
          f.manager.isEnabled = rng.nextBool()
          f.session.keepDisconnectedOnStart = rng.nextBool()
          f.session.startError = rng.nextInt(5) == 0
            ? NSError(domain: "test", code: 1, userInfo: [NSLocalizedDescriptionKey: "start err"])
            : nil
          let exitNode = nodes[rng.nextInt(nodes.count)]
          let keyPem = rng.nextInt(8) == 0 ? "" : "TEST-PEM-\(seed)-\(step)"
          launchedTasks.append(Task { @MainActor in
            _ = try? await f.bridge.start(config: self.makeStartConfig(keyPem: keyPem, exitNode: exitNode))
            completedCount += 1
          })
          await Task.yield()

        case 1:
          launchedTasks.append(Task { @MainActor in
            try? await f.bridge.stop()
            completedCount += 1
          })
          await Task.yield()

        case 2:
          launchedTasks.append(Task { @MainActor in
            _ = try? await f.bridge.getState()
            completedCount += 1
          })
          await Task.yield()

        case 3:
          let exitNode = nodes[rng.nextInt(nodes.count)]
          launchedTasks.append(Task { @MainActor in
            _ = try? await f.bridge.setExit(nodeName: exitNode)
            completedCount += 1
          })
          await Task.yield()

        case 4:
          f.session.status = allStatuses[rng.nextInt(allStatuses.count)]
          if rng.nextBool() {
            TunnVpnShared.writeLastError("ext-err-\(step)")
          }
          f.bridge.handleStatusChange(session: f.session, profileInstalled: f.store.manager != nil)

        case 5:
          TunnVpnShared.writeLiveStatus(
            TunnVpnLiveStatus(
              launchID: launchIDs[rng.nextInt(launchIDs.count)],
              tunID: "tun-1",
              seq: UInt64(rng.nextInt(6)),
              node: nodes[rng.nextInt(nodes.count)],
              status: exitStatuses[rng.nextInt(exitStatuses.count)]
            )
          )
          f.bridge.handleDarwinLiveStatusNotification()

        case 6 where !f.store.pendingLoadCallbacks.isEmpty:
          let cb = f.store.pendingLoadCallbacks.remove(at: rng.nextInt(f.store.pendingLoadCallbacks.count))
          cb(rng.nextInt(6) == 0 ? nil : f.manager, nil)
          await Task.yield()

        case 7 where !f.manager.pendingSaveCallbacks.isEmpty:
          let cb = f.manager.pendingSaveCallbacks.remove(at: rng.nextInt(f.manager.pendingSaveCallbacks.count))
          cb(rng.nextInt(5) == 0 ? NSError(domain: "test", code: 2) : nil)
          await Task.yield()

        case 8 where !f.manager.pendingReloadCallbacks.isEmpty:
          let cb = f.manager.pendingReloadCallbacks.remove(at: rng.nextInt(f.manager.pendingReloadCallbacks.count))
          cb(rng.nextInt(5) == 0 ? NSError(domain: "test", code: 3) : nil)
          await Task.yield()

        case 9 where !pendingIpcReplies.isEmpty:
          pendingIpcReplies.remove(at: rng.nextInt(pendingIpcReplies.count))()
          await Task.yield()

        case 10 where !f.session.pendingDisconnectErrorCallbacks.isEmpty:
          let cb = f.session.pendingDisconnectErrorCallbacks.remove(
            at: rng.nextInt(f.session.pendingDisconnectErrorCallbacks.count)
          )
          cb(rng.nextBool() ? NSError(domain: "test", code: 4, userInfo: [NSLocalizedDescriptionKey: "disc \(step)"]) : nil)
          await Task.yield()

        default:
          f.store.manager = rng.nextInt(5) == 0 ? nil : f.manager
        }
      }

      // Switch to immediate delivery and drain all remaining callbacks + main queue turns.
      f.store.deferLoad = false
      f.manager.deferSave = false
      f.manager.deferReload = false
      f.session.deferDisconnectErrorCallback = false
      deferIpcReplies = false

      let drainDeadline = Date().addingTimeInterval(10.0)
      while Date() < drainDeadline {
        while !f.store.pendingLoadCallbacks.isEmpty { f.store.pendingLoadCallbacks.removeFirst()(f.manager, nil) }
        while !f.manager.pendingSaveCallbacks.isEmpty { f.manager.pendingSaveCallbacks.removeFirst()(nil) }
        while !f.manager.pendingReloadCallbacks.isEmpty { f.manager.pendingReloadCallbacks.removeFirst()(nil) }
        while !pendingIpcReplies.isEmpty { pendingIpcReplies.removeFirst()() }
        while !f.session.pendingDisconnectErrorCallbacks.isEmpty {
          f.session.pendingDisconnectErrorCallbacks.removeFirst()(nil)
        }
        await withCheckedContinuation { (cont: CheckedContinuation<Void, Never>) in
          DispatchQueue.main.async { cont.resume() }
        }
        await Task.yield()
        let queuesEmpty =
          f.store.pendingLoadCallbacks.isEmpty &&
          f.manager.pendingSaveCallbacks.isEmpty &&
          f.manager.pendingReloadCallbacks.isEmpty &&
          pendingIpcReplies.isEmpty &&
          f.session.pendingDisconnectErrorCallbacks.isEmpty
        if queuesEmpty && completedCount == launchedTasks.count {
          break
        }
      }

      // Invariant 1: every launched async command completes (no leaked continuations / deadlocks).
      XCTAssertEqual(completedCount, launchedTasks.count, "seed=\(seed) leaked async continuation")
      for task in launchedTasks {
        if completedCount == launchedTasks.count { await task.value } else { task.cancel() }
      }

      // Final disconnect must clear stale exit metadata.
      f.session.status = .disconnected
      f.bridge.handleStatusChange(session: f.session, profileInstalled: true)
      while !f.session.pendingDisconnectErrorCallbacks.isEmpty {
        f.session.pendingDisconnectErrorCallbacks.removeFirst()(nil)
      }
      await withCheckedContinuation { (cont: CheckedContinuation<Void, Never>) in
        DispatchQueue.main.async { cont.resume() }
      }
      await Task.yield()

      let finalSnap = f.bridge.snapshot(status: .disconnected, profileInstalled: true)
      XCTAssertNil(finalSnap.exitNode, "seed=\(seed) disconnected must clear exitNode")
      XCTAssertEqual(finalSnap.exitStatus, "", "seed=\(seed) disconnected must clear exitStatus")

      // Invariant 2: every pushed snapshot obeys active-error suppression and non-empty string normalization.
      XCTAssertFalse(f.events.isEmpty, "seed=\(seed) expected pushed snapshots")
      for snap in f.events {
        if snap.status == .connecting || snap.status == .connected || snap.status == .reasserting {
          XCTAssertNil(snap.lastError, "seed=\(seed) active tunnel must never push lastError")
        }
        XCTAssertNotEqual(snap.exitNode, "", "seed=\(seed) pushed exitNode must not be empty string")
        XCTAssertNotEqual(snap.lastError, "", "seed=\(seed) pushed lastError must not be empty string")
      }
    }
  }

  func testPacketTunnelControllerFailsClosedOnEmptyMalformedOrUnconfirmedEngineReplies() throws {
    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)
    controller.activateTunnel(id: "tun-fail-closed", initialInterfaceIndex: nil)

    let badReplies = [
      "",
      "   ",
      "not-json",
      "{bad",
      "[]",
      "null",
      "true",
      "{}",
      #"{"ok":false}"#,
      #"{"ok":"true"}"#,
      #"{"node":"tokyo","status":"direct-wan"}"#,
    ]

    for bad in badReplies {
      XCTAssertEqual(
        TunnPacketTunnelController.decodeEngineResponse(bad).ok,
        false,
        "decodeEngineResponse must fail closed for \(bad)"
      )
      XCTAssertNotNil(
        TunnPacketTunnelController.decodeEngineResponse(bad).error,
        "decodeEngineResponse must include error for \(bad)"
      )

      engine.statusReply = bad
      engine.setExitReply = bad
      engine.setRoutePolicyReply = bad
      engine.setRewriteHostsReply = bad
      engine.updateNodesReply = bad

      for cmd in [
        TunnVpnIpcCommandType.status,
        .setExit,
        .setRoutePolicy,
        .setRewriteHosts,
        .updateNodes,
      ] {
        let req = TunnVpnIpcRequest(
          cmd: cmd,
          node: "tokyo",
          policy: "all",
          nodesJSON: "[]",
          rewriteHostsJSON: "[]"
        )
        let resp = controller.handleAppMessageData(try JSONEncoder().encode(req))
        XCTAssertFalse(resp.ok, "cmd=\(cmd.rawValue) must fail closed for reply \(bad)")
        XCTAssertFalse((resp.error ?? "").isEmpty, "cmd=\(cmd.rawValue) must report error for reply \(bad)")
      }
    }

    // parseJSONDict returns nil for empty/malformed/non-object JSON.
    XCTAssertNil(TunnPacketTunnelController.parseJSONDict(""))
    XCTAssertNil(TunnPacketTunnelController.parseJSONDict("{bad"))
    XCTAssertNil(TunnPacketTunnelController.parseJSONDict("[]"))
    XCTAssertNotNil(TunnPacketTunnelController.parseJSONDict(#"{"ok":true}"#))
  }

  // MARK: - Go FFI Golden Contract (testdata/contracts/tun_ffi.json)

  private func tunFFIContractURL() -> URL {
    let testFileURL = URL(fileURLWithPath: #filePath)
    return testFileURL
      .deletingLastPathComponent() // RunnerTests
      .deletingLastPathComponent() // ios
      .deletingLastPathComponent() // flutter
      .deletingLastPathComponent() // repo root
      .appendingPathComponent("testdata/contracts/tun_ffi.json")
  }

  func testTunFfiGoldenContractMatchesPacketTunnelController() throws {
    let data = try Data(contentsOf: tunFFIContractURL())
    let doc = try XCTUnwrap(
      JSONSerialization.jsonObject(with: data) as? [String: Any],
      "testdata/contracts/tun_ffi.json must decode as a JSON object"
    )
    XCTAssertEqual(doc["contract"] as? String, "tun_ffi")

    let validStatuses = Set(try XCTUnwrap(doc["valid_exit_statuses"] as? [String]))
    XCTAssertTrue(validStatuses.contains("direct-wan"))
    XCTAssertTrue(validStatuses.contains("peer-relay"))
    XCTAssertTrue(validStatuses.contains("direct"))
    XCTAssertTrue(validStatuses.contains("idle"))
    XCTAssertTrue(validStatuses.contains("UDP blocked"))

    func wireJSONString(_ row: [String: Any]) throws -> (String, [String: Any]) {
      let wireObj = try XCTUnwrap(row["wire"] as? [String: Any])
      let wireData = try JSONSerialization.data(withJSONObject: wireObj)
      let wireStr = try XCTUnwrap(String(data: wireData, encoding: .utf8))
      return (wireStr, wireObj)
    }

    // 0a. network_config golden replies (decoded by TunnPacketTunnelController.decodeNetworkConfig)
    let netCfgRows = try XCTUnwrap(doc["network_config"] as? [[String: Any]])
    XCTAssertGreaterThanOrEqual(netCfgRows.count, 2)
    for row in netCfgRows {
      let name = row["name"] as? String ?? ""
      let expectOK = try XCTUnwrap(row["expect_ok"] as? Bool)
      let (wireStr, wireObj) = try wireJSONString(row)
      let parsed = TunnPacketTunnelController.decodeNetworkConfig(wireStr)
      if expectOK {
        let cfg = try XCTUnwrap(parsed, "network_config/\(name)")
        XCTAssertEqual(Int(cfg.mtu), wireObj["mtu"] as? Int, "network_config/\(name) mtu")
        XCTAssertEqual(cfg.localAddress, wireObj["local_address"] as? String, "network_config/\(name)")
        XCTAssertEqual(cfg.prefixLength, wireObj["prefix_length"] as? Int, "network_config/\(name)")
        XCTAssertEqual(cfg.subnetMask, wireObj["subnet_mask"] as? String, "network_config/\(name)")
        XCTAssertEqual(cfg.dnsAddress, wireObj["dns_address"] as? String, "network_config/\(name)")
        XCTAssertEqual(
          cfg.excludedIPv4CIDRs,
          wireObj["excluded_ipv4_cidrs"] as? [String],
          "network_config/\(name) excluded_ipv4_cidrs"
        )
        let settings = TunnPacketTunnelController.buildNetworkSettings(from: cfg)
        XCTAssertEqual(settings.mtu?.intValue, wireObj["mtu"] as? Int, "network_config/\(name) settings.mtu")
        XCTAssertEqual(settings.ipv4Settings?.addresses, [cfg.localAddress])
        XCTAssertEqual(settings.ipv4Settings?.subnetMasks, [cfg.subnetMask])
        XCTAssertEqual(settings.dnsSettings?.servers, [cfg.dnsAddress])
        XCTAssertEqual(settings.ipv4Settings?.excludedRoutes?.count, cfg.excludedIPv4CIDRs.count)
      } else {
        XCTAssertNil(parsed, "network_config/\(name)")
      }
    }

    // 0b. start_config_json golden input contract (encoded by TunnPacketTunnelController.encodeStartConfigJSON)
    let startCfgRows = try XCTUnwrap(doc["start_config_json"] as? [[String: Any]])
    XCTAssertGreaterThanOrEqual(startCfgRows.count, 1)
    for row in startCfgRows {
      let name = row["name"] as? String ?? ""
      let inputObj = try XCTUnwrap(row["config"] as? [String: Any], "start_config_json/\(name)")
      let expectedWire = try XCTUnwrap(row["wire"] as? [String: Any], "start_config_json/\(name)")
      let rawNodes = try XCTUnwrap(inputObj["nodes"] as? [[String: String]], "start_config_json/\(name)")
      let nodesData = try JSONSerialization.data(withJSONObject: rawNodes)
      let nodesJSON = try XCTUnwrap(String(data: nodesData, encoding: .utf8))
      let startCfg = TunnVpnStartConfig(
        relay: inputObj["relay"] as? String ?? "",
        hostKeyLine: inputObj["host_key"] as? String ?? "",
        nodesJSON: nodesJSON,
        exitNode: inputObj["exit_node"] as? String ?? "",
        routePolicy: inputObj["route_policy"] as? String ?? "",
        rewriteHosts: inputObj["rewrite_hosts"] as? [String] ?? []
      )
      let mtu = Int32(try XCTUnwrap(inputObj["mtu"] as? Int))
      let ifIdx = UInt32(try XCTUnwrap(inputObj["initial_if_index"] as? Int))
      let encoded = try XCTUnwrap(
        TunnPacketTunnelController.encodeStartConfigJSON(
          config: startCfg,
          mtu: mtu,
          upstreamDNS: inputObj["upstream_dns"] as? String ?? "",
          initialInterfaceIndex: ifIdx
        ),
        "start_config_json/\(name)"
      )
      let gotObj = try XCTUnwrap(TunnPacketTunnelController.parseJSONDict(encoded))
      XCTAssertEqual(Set(gotObj.keys), Set(expectedWire.keys), "start_config_json/\(name) keys")
      XCTAssertEqual(gotObj["mtu"] as? Int, expectedWire["mtu"] as? Int)
      XCTAssertEqual(gotObj["relay"] as? String, expectedWire["relay"] as? String)
      XCTAssertEqual(gotObj["host_key"] as? String, expectedWire["host_key"] as? String)
      XCTAssertEqual(gotObj["nodes"] as? [[String: String]], expectedWire["nodes"] as? [[String: String]])
      XCTAssertEqual(gotObj["exit_node"] as? String, expectedWire["exit_node"] as? String)
      XCTAssertEqual(gotObj["route_policy"] as? String, expectedWire["route_policy"] as? String)
      XCTAssertEqual(gotObj["upstream_dns"] as? String, expectedWire["upstream_dns"] as? String)
      XCTAssertEqual(gotObj["initial_if_index"] as? Int, expectedWire["initial_if_index"] as? Int)
      XCTAssertEqual(gotObj["rewrite_hosts"] as? [String], expectedWire["rewrite_hosts"] as? [String])
    }

    // 0c. start replies (decoded via unified decodeEngineResponse inside controller.startJSON)
    let startRows = try XCTUnwrap(doc["start"] as? [[String: Any]])
    XCTAssertGreaterThanOrEqual(startRows.count, 3)
    for row in startRows {
      let name = row["name"] as? String ?? ""
      let expectOK = try XCTUnwrap(row["expect_ok"] as? Bool)
      let (wireStr, wireObj) = try wireJSONString(row)
      let startEngine = FakePacketTunnelEngine()
      startEngine.startJSONReply = wireStr
      let startController = TunnPacketTunnelController(engine: startEngine)
      let resp = startController.startJSON(fd: 9, keyPEM: "k", configJSON: "{}")
      XCTAssertEqual(resp.ok, expectOK, "start/\(name)")
      if expectOK {
        XCTAssertEqual(resp.id, wireObj["id"] as? String, "start/\(name) id")
        XCTAssertEqual(startController.tunID, wireObj["id"] as? String, "start/\(name) tunID")
        XCTAssertEqual(resp.node, wireObj["node"] as? String, "start/\(name) node")
        let status = try XCTUnwrap(resp.status, "start/\(name) status")
        XCTAssertEqual(status, wireObj["status"] as? String, "start/\(name) status")
        XCTAssertTrue(validStatuses.contains(status), "start/\(name) status \(status)")
        XCTAssertEqual(resp.policy, wireObj["policy"] as? String, "start/\(name) policy")
        XCTAssertNil(resp.error, "start/\(name)")
      } else {
        XCTAssertEqual(resp.error, wireObj["error"] as? String, "start/\(name) error")
        XCTAssertNil(startController.tunID, "start/\(name) tunID must stay nil")
      }
    }

    // 1. nodes_json input contract (encoded by TunnVpnBridgeState.encodeNodesJSON)
    let nodesRows = try XCTUnwrap(doc["nodes_json"] as? [[String: Any]])
    XCTAssertGreaterThanOrEqual(nodesRows.count, 2)
    for row in nodesRows {
      let name = row["name"] as? String ?? ""
      let rawNodes = try XCTUnwrap(row["nodes"] as? [[String: String]], "nodes_json/\(name)")
      let expectedWire = try XCTUnwrap(row["wire"] as? [[String: String]], "nodes_json/\(name)")
      let bridgeNodes = rawNodes.map { item in
        BridgeVpnNode(name: item["name"] ?? "", hostKey: item["host_key"] ?? "")
      }
      let encoded = TunnVpnBridgeState.encodeNodesJSON(bridgeNodes)
      let decoded = try XCTUnwrap(
        JSONSerialization.jsonObject(with: Data(encoded.utf8)) as? [[String: String]],
        "nodes_json/\(name) encoded output must be JSON array of objects"
      )
      XCTAssertEqual(decoded.count, expectedWire.count, "nodes_json/\(name)")
      for (idx, gotObj) in decoded.enumerated() {
        XCTAssertEqual(Set(gotObj.keys), Set(["name", "host_key"]), "nodes_json/\(name)[\(idx)] keys")
        XCTAssertEqual(gotObj, expectedWire[idx], "nodes_json/\(name)[\(idx)]")
      }
    }

    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)
    controller.activateTunnel(id: "tun-contract", initialInterfaceIndex: nil)

    // 2. set_exit replies
    let setExitRows = try XCTUnwrap(doc["set_exit"] as? [[String: Any]])
    XCTAssertGreaterThanOrEqual(setExitRows.count, 3)
    for row in setExitRows {
      let name = row["name"] as? String ?? ""
      let expectOK = try XCTUnwrap(row["expect_ok"] as? Bool)
      let (wireStr, wireObj) = try wireJSONString(row)
      engine.setExitReply = wireStr
      let reqData = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .setExit, node: "london"))
      let resp = controller.handleAppMessageData(reqData)
      XCTAssertEqual(resp.ok, expectOK, "set_exit/\(name)")
      if expectOK {
        XCTAssertEqual(resp.node, wireObj["node"] as? String, "set_exit/\(name)")
        let status = try XCTUnwrap(resp.status, "set_exit/\(name)")
        XCTAssertEqual(status, wireObj["status"] as? String, "set_exit/\(name)")
        XCTAssertTrue(validStatuses.contains(status), "set_exit/\(name) status \(status)")
        XCTAssertNil(resp.error, "set_exit/\(name)")
      } else {
        XCTAssertEqual(resp.error, wireObj["error"] as? String, "set_exit/\(name)")
      }
    }

    // 3. set_route_policy replies
    let policyRows = try XCTUnwrap(doc["set_route_policy"] as? [[String: Any]])
    XCTAssertGreaterThanOrEqual(policyRows.count, 2)
    for row in policyRows {
      let name = row["name"] as? String ?? ""
      let expectOK = try XCTUnwrap(row["expect_ok"] as? Bool)
      let (wireStr, wireObj) = try wireJSONString(row)
      engine.setRoutePolicyReply = wireStr
      let reqData = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .setRoutePolicy, policy: "bypass:86"))
      let resp = controller.handleAppMessageData(reqData)
      XCTAssertEqual(resp.ok, expectOK, "set_route_policy/\(name)")
      if expectOK {
        XCTAssertEqual(resp.policy, wireObj["policy"] as? String, "set_route_policy/\(name)")
        XCTAssertNil(resp.error, "set_route_policy/\(name)")
      } else {
        XCTAssertEqual(resp.error, wireObj["error"] as? String, "set_route_policy/\(name)")
      }
    }

    // 4. status replies
    let statusRows = try XCTUnwrap(doc["status"] as? [[String: Any]])
    XCTAssertGreaterThanOrEqual(statusRows.count, 3)
    for row in statusRows {
      let name = row["name"] as? String ?? ""
      let expectOK = try XCTUnwrap(row["expect_ok"] as? Bool)
      let (wireStr, wireObj) = try wireJSONString(row)
      engine.statusReply = wireStr
      let reqData = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .status))
      let resp = controller.handleAppMessageData(reqData)
      XCTAssertEqual(resp.ok, expectOK, "status/\(name)")
      if expectOK {
        XCTAssertEqual(resp.node, wireObj["node"] as? String, "status/\(name)")
        let status = try XCTUnwrap(resp.status, "status/\(name)")
        XCTAssertEqual(status, wireObj["status"] as? String, "status/\(name)")
        XCTAssertTrue(validStatuses.contains(status), "status/\(name) status \(status)")
        XCTAssertEqual(resp.policy, wireObj["policy"] as? String, "status/\(name)")
        XCTAssertNil(resp.error, "status/\(name)")
      } else {
        XCTAssertEqual(resp.error, wireObj["error"] as? String, "status/\(name)")
      }
    }

    // 5. ok / error replies
    let okRows = try XCTUnwrap(doc["ok"] as? [[String: Any]])
    XCTAssertGreaterThanOrEqual(okRows.count, 2)
    for row in okRows {
      let name = row["name"] as? String ?? ""
      let expectOK = try XCTUnwrap(row["expect_ok"] as? Bool)
      let (wireStr, wireObj) = try wireJSONString(row)
      engine.updateNodesReply = wireStr
      let reqData = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .updateNodes, nodesJSON: "[]"))
      let resp = controller.handleAppMessageData(reqData)
      XCTAssertEqual(resp.ok, expectOK, "ok/\(name)")
      if expectOK {
        XCTAssertNil(resp.error, "ok/\(name)")
      } else {
        XCTAssertEqual(resp.error, wireObj["error"] as? String, "ok/\(name)")
      }
    }
  }

  // MARK: - Profile Deletion, Configuration Change & Startup Race

  @MainActor
  func testStartNotInstalledClearsActiveManagerAndEmitsProfileNotInstalledSnapshot() async throws {
    let f = BridgeFixture(status: .disconnected)

    // Prime activeManager with an installed profile.
    let initial = try await f.bridge.getState()
    XCTAssertTrue(initial.profileInstalled)
    f.events.removeAll()

    // User deletes the VPN profile in iOS Settings while tunnel is OFF.
    f.store.manager = nil
    do {
      _ = try await f.bridge.start(config: makeStartConfig())
      XCTFail("Expected not_installed error")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "not_installed")
    }

    // Must emit profileInstalled: false and clear activeManager.
    XCTAssertEqual(f.events.count, 1)
    XCTAssertEqual(f.events[0].status, .invalid)
    XCTAssertFalse(f.events[0].profileInstalled)

    // Verify activeManager was cleared: refreshLiveStatus on a connected fake session is a no-op.
    f.session.status = .connected
    TunnVpnShared.writeLiveStatus(
      TunnVpnLiveStatus(
        launchID: "launch-deleted",
        tunID: "tun-1",
        seq: 1,
        node: "tokyo",
        status: "direct-wan"
      )
    )
    f.bridge.refreshLiveStatus()
    XCTAssertEqual(f.events.count, 1)
  }

  @MainActor
  func testConfigurationChangeReloadsManagerAndEmitsProfileDeletedWithoutClobberingStartPending() async throws {
    let f = BridgeFixture(status: .disconnected)
    f.bridge.startObservingStatus()
    defer { f.bridge.stopObservingStatus() }

    // Prime activeManager via getState().
    let initial = try await f.bridge.getState()
    XCTAssertTrue(initial.profileInstalled)
    f.events.removeAll()

    // 1. Settings deletes profile -> .NEVPNConfigurationChange reloads nil and pushes profileInstalled: false.
    f.store.manager = nil
    NotificationCenter.default.post(name: .NEVPNConfigurationChange, object: nil)
    await withCheckedContinuation { (cont: CheckedContinuation<Void, Never>) in
      DispatchQueue.main.async { cont.resume() }
    }

    XCTAssertEqual(f.events.count, 1)
    XCTAssertEqual(f.events[0].status, .invalid)
    XCTAssertFalse(f.events[0].profileInstalled)

    // 2. While startPending is true (session still .disconnected after startVPNTunnel),
    // a .NEVPNConfigurationChange from saveToPreferences must NOT push a spurious .disconnected snapshot.
    f.store.manager = f.manager
    f.session.status = .disconnected
    f.session.keepDisconnectedOnStart = true
    let startSnap = try await f.bridge.start(config: makeStartConfig())
    XCTAssertEqual(startSnap.status, .connecting)
    f.events.removeAll()

    f.bridge.handleConfigurationChange()
    XCTAssertTrue(f.events.isEmpty)

    // 3. If profile is actually deleted while startPending is true, still emit profileInstalled: false.
    f.store.manager = nil
    f.bridge.handleConfigurationChange()
    XCTAssertEqual(f.events.count, 1)
    XCTAssertEqual(f.events[0].status, .invalid)
    XCTAssertFalse(f.events[0].profileInstalled)
  }

  @MainActor
  func testStartupRaceStatusNotificationBeforeActiveManagerLoadsReloadsInsteadOfEmittingFalse() async throws {
    let f = BridgeFixture(status: .connected, deferLoad: true)
    let connection = NETunnelProviderManager().connection
    f.manager.matchedConnection = connection

    // Cold-start race: activeManager is nil, .NEVPNStatusDidChange fires before loadManager finishes.
    f.bridge.handleStatusNotification(connection: connection)
    XCTAssertTrue(f.events.isEmpty, "Must not blindly emit profileInstalled: false before loadManager completes")
    XCTAssertEqual(f.store.pendingLoadCallbacks.count, 1)

    // Resolve loadManager with the installed matching manager -> emits profileInstalled: true.
    f.store.pendingLoadCallbacks.removeFirst()(f.manager, nil)
    XCTAssertEqual(f.events.count, 1)
    XCTAssertTrue(f.events[0].profileInstalled)
    XCTAssertEqual(f.events[0].status, .connected)

    // Unrelated NEVPNConnection when activeManager is nil must not emit after loadManager returns our manager.
    let f2 = BridgeFixture(status: .disconnected, deferLoad: true)
    let otherConnection = NETunnelProviderManager().connection
    f2.manager.matchedConnection = nil
    f2.bridge.handleStatusNotification(connection: otherConnection)
    XCTAssertTrue(f2.events.isEmpty)
    XCTAssertEqual(f2.store.pendingLoadCallbacks.count, 1)
    f2.store.pendingLoadCallbacks.removeFirst()(f2.manager, nil)
    XCTAssertTrue(f2.events.isEmpty)

    // Confirmed missing profile (loadManager returns nil, no error) emits profileInstalled: false.
    let f3 = BridgeFixture(installed: false, deferLoad: true)
    f3.bridge.handleStatusNotification(connection: otherConnection)
    XCTAssertTrue(f3.events.isEmpty)
    XCTAssertEqual(f3.store.pendingLoadCallbacks.count, 1)
    f3.store.pendingLoadCallbacks.removeFirst()(nil, nil)
    XCTAssertEqual(f3.events.count, 1)
    XCTAssertFalse(f3.events[0].profileInstalled)
    XCTAssertEqual(f3.events[0].status, .invalid)
  }

  @MainActor
  func testHandleStatusChangeInvalidClearsActiveManagerAndReportsProfileNotInstalled() async throws {
    let f = BridgeFixture(status: .connected)
    let initial = try await f.bridge.getState()
    XCTAssertTrue(initial.profileInstalled)
    f.events.removeAll()

    // Session transitions to .invalid -> must clear activeManager and report profileInstalled: false.
    f.session.status = .invalid
    f.bridge.handleStatusChange(session: f.session, profileInstalled: true)
    XCTAssertEqual(f.events.count, 1)
    XCTAssertEqual(f.events[0].status, .invalid)
    XCTAssertFalse(f.events[0].profileInstalled)

    // Subsequent refreshLiveStatus on a connected session is a no-op because activeManager was cleared.
    f.session.status = .connected
    TunnVpnShared.writeLiveStatus(
      TunnVpnLiveStatus(
        launchID: "launch-invalid",
        tunID: "tun-1",
        seq: 1,
        node: "tokyo",
        status: "direct-wan"
      )
    )
    f.bridge.refreshLiveStatus()
    XCTAssertEqual(f.events.count, 1)
  }

  // MARK: - Platform Interface Snapshot & NAT64 Prefix Lifecycle

  func testPacketTunnelControllerSyncPlatformInterfacesAndNAT64Lifecycle() throws {
    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)
    var beforeMutateCount = 0
    controller.onBeforePlatformInterfacesMutate = {
      beforeMutateCount += 1
    }

    // 1. IPv6-only cellular (pdp_ip0) plus ignored utun/lo/link-local/Fake-IP entries:
    // pushes only pdp_ip0 with its global IPv6 address and requests NAT64 probing.
    let cellularSnapshots: [TunnPacketTunnelController.PlatformInterfaceSnapshot] = [
      .init(
        name: "utun3",
        addrs: ["198.18.0.2/15"],
        isDefault: false,
        isUp: true,
        isLoopback: false,
        isPointToPoint: true
      ),
      .init(
        name: "lo0",
        addrs: ["127.0.0.1/8", "::1/128"],
        isDefault: false,
        isUp: true,
        isLoopback: true,
        isPointToPoint: false
      ),
      .init(
        name: "pdp_ip0",
        addrs: ["fe80::1/64", "2001:db8:c001::5/64", "198.18.0.99/32"],
        isDefault: true,
        isUp: true,
        isLoopback: false,
        isPointToPoint: true
      ),
    ]
    let res1 = controller.syncPlatformInterfaces(cellularSnapshots)
    XCTAssertEqual(res1, .updated(hasIPv4: false, needsNAT64Probe: true))
    XCTAssertEqual(beforeMutateCount, 1)
    XCTAssertEqual(engine.platformInterfacesHistory.count, 1)
    XCTAssertEqual(engine.platformNAT64PrefixHistory, [""])

    let pushedData = try XCTUnwrap(engine.platformInterfacesHistory.last?.data(using: .utf8))
    let pushedArr = try XCTUnwrap(try JSONSerialization.jsonObject(with: pushedData) as? [[String: Any]])
    XCTAssertEqual(pushedArr.count, 1)
    XCTAssertEqual(pushedArr[0]["name"] as? String, "pdp_ip0")
    XCTAssertEqual(pushedArr[0]["addrs"] as? [String], ["2001:db8:c001::5/64"])
    XCTAssertEqual(pushedArr[0]["is_default"] as? Bool, true)
    XCTAssertEqual(pushedArr[0]["is_point_to_point"] as? Bool, true)

    // 2. Apply discovered custom Apple Review NAT64 synthesized IPv6 address.
    XCTAssertTrue(controller.applyProbedNAT64Prefix("2001:2:0:aab1::c000:aa"))
    XCTAssertEqual(engine.platformNAT64PrefixHistory, ["", "2001:2:0:aab1::c000:aa"])

    // 3. Duplicate benign path update for identical snapshot is deduplicated (does NOT
    // re-push interfaces, clear NAT64 prefix, or trigger onBeforePlatformInterfacesMutate).
    let resDup = controller.syncPlatformInterfaces(cellularSnapshots)
    XCTAssertEqual(resDup, .unchanged)
    XCTAssertEqual(beforeMutateCount, 1)
    XCTAssertEqual(engine.platformInterfacesHistory.count, 1)
    XCTAssertEqual(engine.platformNAT64PrefixHistory, ["", "2001:2:0:aab1::c000:aa"])

    // 4. Switch to dual-stack Wi-Fi (en0): clears NAT64 prefix, needsNAT64Probe == false,
    // and rejects late stale NAT64 probe results.
    let wifiSnapshots: [TunnPacketTunnelController.PlatformInterfaceSnapshot] = [
      .init(
        name: "en0",
        addrs: ["192.168.1.42/24", "2001:db8:f1f1::42/64", "fe80::2/64"],
        isDefault: true,
        isUp: true,
        isLoopback: false,
        isPointToPoint: false
      ),
    ]
    let resWifi = controller.syncPlatformInterfaces(wifiSnapshots)
    XCTAssertEqual(resWifi, .updated(hasIPv4: true, needsNAT64Probe: false))
    XCTAssertEqual(beforeMutateCount, 2)
    XCTAssertEqual(engine.platformInterfacesHistory.count, 2)
    XCTAssertEqual(engine.platformNAT64PrefixHistory, ["", "2001:2:0:aab1::c000:aa", ""])
    XCTAssertFalse(controller.applyProbedNAT64Prefix("64:ff9b::c000:aa"))
    XCTAssertEqual(engine.platformNAT64PrefixHistory.count, 3)

    // 5. Offline (empty interfaces) pushes "[]" (not "") so Go stays in offline snapshot mode
    // instead of falling back to OS enumeration / utunN.
    let resOffline = controller.syncPlatformInterfaces([])
    XCTAssertEqual(resOffline, .updated(hasIPv4: false, needsNAT64Probe: false))
    XCTAssertEqual(engine.platformInterfacesHistory.last, "[]")
    XCTAssertFalse(controller.applyProbedNAT64Prefix("64:ff9b::c000:aa"))

    // 6. Tunnel teardown via deactivateTunnel() clears both NAT64 prefix and platform
    // interfaces back to "" (OS enumeration).
    controller.activateTunnel(id: "tun-99", initialInterfaceIndex: 5)
    let stoppedID = controller.deactivateTunnel()
    XCTAssertEqual(stoppedID, "tun-99")
    XCTAssertEqual(engine.platformInterfacesHistory.last, "")
    XCTAssertEqual(engine.platformNAT64PrefixHistory.last, "")
    XCTAssertNil(controller.lastPlatformInterfacesJSON)
    XCTAssertNil(controller.lastPlatformHasIPv4)
  }

  func testPacketTunnelControllerCGNATCellularCountsAsIPv4AndSkipsNAT64Probe() {
    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)
    let res = controller.syncPlatformInterfaces([
      .init(
        name: "pdp_ip0",
        addrs: ["100.64.5.6/10", "2001:db8:c001::8/64"],
        isDefault: true,
        isUp: true,
        isLoopback: false,
        isPointToPoint: true
      ),
    ])
    XCTAssertEqual(res, .updated(hasIPv4: true, needsNAT64Probe: false))
  }
}
