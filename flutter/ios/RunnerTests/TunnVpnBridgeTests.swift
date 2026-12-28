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

  func matches(connection: NEVPNConnection) -> Bool {
    false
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
  var setExitReply = #"{"ok":true,"node":"london","status":"peer-relay"}"#
  var setRoutePolicyReply = #"{"ok":true,"policy":"bypass:86"}"#
  var setRewriteHostsReply = #"{"ok":true}"#
  var updateNodesReply = #"{"ok":true}"#
  var statusReply = #"{"ok":true,"node":"tokyo","status":"direct-wan","policy":"all"}"#
  var defaultInterfaceHistory: [(String, UInt32)] = []
  var debugLogConfigHistory: [(String, Bool)] = []
  var clearDebugLogCount: Int = 0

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

  func setDefaultInterface(tunID: String, ifIndex: UInt32) -> String {
    defaultInterfaceHistory.append((tunID, ifIndex))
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
    let store = FakeVpnManagerStore()
    var events: [BridgeVpnSnapshot] = []
    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess },
      onStateChanged: { events.append($0) }
    )

    // 1. Denied by user when saveToPreferences returns configurationReadWriteFailed.
    let deniedManager = FakeVpnManager()
    deniedManager.saveError = NSError(
      domain: NEVPNErrorDomain,
      code: NEVPNError.configurationReadWriteFailed.rawValue,
      userInfo: [NSLocalizedDescriptionKey: "User denied"]
    )
    store.newManagerFactory = { deniedManager }
    let deniedResult = try await bridge.installProfile()
    XCTAssertEqual(deniedResult, .denied)
    XCTAssertEqual(deniedManager.saveCount, 1)
    XCTAssertEqual(deniedManager.reloadCount, 0)

    // 2. Installed cleanly: saves, reloads, and emits state.
    let freshManager = FakeVpnManager()
    store.newManagerFactory = { freshManager }
    let installedResult = try await bridge.installProfile()
    XCTAssertEqual(installedResult, .installed)
    XCTAssertEqual(freshManager.saveCount, 1)
    XCTAssertEqual(freshManager.reloadCount, 1)
    XCTAssertEqual(events.last?.profileInstalled, true)

    // 3. Already installed when loadManager returns existing profile.
    store.manager = freshManager
    let existingResult = try await bridge.installProfile()
    XCTAssertEqual(existingResult, .alreadyInstalled)
  }

  // MARK: - Start / Stop & Command Generation Races

  @MainActor
  func testStartValidationAndDisabledProfileAutoEnable() async throws {
    let store = FakeVpnManagerStore()
    var writtenKeys: [(String, String)] = []
    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { pem, launchID in
        writtenKeys.append((pem, launchID))
        return errSecSuccess
      }
    )

    // Missing SSH key -> bad_args.
    do {
      _ = try await bridge.start(config: makeStartConfig(keyPem: ""))
      XCTFail("Expected bad_args error")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "bad_args")
    }

    // No profile installed -> not_installed.
    do {
      _ = try await bridge.start(config: makeStartConfig())
      XCTFail("Expected not_installed error")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "not_installed")
    }

    // Disabled profile is re-enabled, saved, reloaded, and started.
    let manager = FakeVpnManager()
    manager.isEnabled = false
    store.manager = manager

    let snap = try await bridge.start(config: makeStartConfig())
    XCTAssertTrue(manager.isEnabled)
    XCTAssertEqual(manager.saveCount, 1)
    XCTAssertEqual(manager.reloadCount, 1)
    XCTAssertEqual(manager.fakeSession.startOptionsHistory.count, 1)
    XCTAssertEqual(snap.status, .connecting)
    XCTAssertEqual(snap.exitNode, "tokyo")
    XCTAssertEqual(snap.routePolicy, "bypass:86")
    XCTAssertEqual(writtenKeys.count, 1)

    let persisted = try XCTUnwrap(TunnVpnShared.readStartConfig())
    XCTAssertEqual(persisted.launchID, writtenKeys[0].1)
    XCTAssertEqual(persisted.exitNode, "tokyo")
    XCTAssertEqual(persisted.rewriteHosts, ["laptop.tunn:22879"])
  }

  @MainActor
  func testStartSupersededByStopBeforeLoadManagerCompletes() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .disconnected
    store.manager = manager
    store.deferLoad = true

    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess }
    )

    // Launch start (cmdGen = 1); suspended waiting on loadManager.
    let startTask = Task { @MainActor in
      try await bridge.start(config: makeStartConfig())
    }
    await Task.yield()
    XCTAssertEqual(store.pendingLoadCallbacks.count, 1)

    // Launch stop (cmdGen = 2) before start's loadManager resolves.
    let stopTask = Task { @MainActor in
      try await bridge.stop()
    }
    await Task.yield()
    XCTAssertEqual(store.pendingLoadCallbacks.count, 2)

    // Resolve start's stale loadManager callback first: must NOT start tunnel or write config.
    let startLoadCb = store.pendingLoadCallbacks.removeFirst()
    startLoadCb(manager, nil)

    let stopLoadCb = store.pendingLoadCallbacks.removeFirst()
    stopLoadCb(manager, nil)

    _ = try await startTask.value
    try await stopTask.value

    XCTAssertTrue(manager.fakeSession.startOptionsHistory.isEmpty)
    XCTAssertNil(TunnVpnShared.readStartConfig())
  }

  @MainActor
  func testStartSupersededByNewerStartDuringSaveToPreferencesCleansUpLaunchState() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.isEnabled = false
    manager.deferSave = true
    store.manager = manager

    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess }
    )

    // First start (cmdGen = 1) pauses inside saveToPreferences.
    let start1 = Task { @MainActor in
      try await bridge.start(config: makeStartConfig(exitNode: "tokyo"))
    }
    await Task.yield()
    XCTAssertEqual(manager.pendingSaveCallbacks.count, 1)

    // Second start (cmdGen = 2) arrives while manager is now enabled; completes immediately.
    manager.deferSave = false
    let snap2 = try await bridge.start(config: makeStartConfig(exitNode: "london"))
    XCTAssertEqual(snap2.exitNode, "london")
    XCTAssertEqual(manager.fakeSession.startOptionsHistory.count, 1)

    // Resolve first start's stale save callback: must NOT start a second tunnel
    // and must NOT clobber the second start's persisted config.
    let staleSaveCb = manager.pendingSaveCallbacks.removeFirst()
    staleSaveCb(nil)

    _ = try await start1.value
    XCTAssertEqual(manager.fakeSession.startOptionsHistory.count, 1)
    XCTAssertEqual(TunnVpnShared.readStartConfig()?.exitNode, "london")
  }

  // MARK: - Direct <-> Exit Mode Reconciliation & IPC Round-Trips

  @MainActor
  func testGetStateClearsStaleExitNodeWhenTunnelIsDirect() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    store.manager = manager

    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess }
    )

    // Start in exit mode ("tokyo").
    _ = try await bridge.start(config: makeStartConfig(exitNode: "tokyo", routePolicy: "bypass:86"))
    manager.fakeSession.status = .connected

    // PacketTunnel reports Direct mode (empty node & status).
    manager.fakeSession.ipcHandler = { req, reply in
      XCTAssertEqual(req.cmd, .status)
      let resp = TunnVpnIpcResponse(ok: true, node: "", status: "", policy: "")
      reply(try? JSONEncoder().encode(resp))
    }

    let directSnap = try await bridge.getState()
    XCTAssertEqual(directSnap.status, .connected)
    XCTAssertTrue(directSnap.profileInstalled)
    XCTAssertNil(directSnap.exitNode)
    XCTAssertEqual(directSnap.exitStatus, "")
    XCTAssertEqual(directSnap.routePolicy, "")
  }

  @MainActor
  func testIpcCommandsUpdateCacheAndPropagateErrors() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .connected
    store.manager = manager

    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess }
    )

    // setExit -> Exit mode, then Direct mode.
    manager.fakeSession.ipcHandler = { req, reply in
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

    let exitSnap = try await bridge.setExit(nodeName: "london")
    XCTAssertEqual(exitSnap.exitNode, "london")
    XCTAssertEqual(exitSnap.exitStatus, "peer-relay")

    let directSnap = try await bridge.setExit(nodeName: "")
    XCTAssertNil(directSnap.exitNode)
    XCTAssertEqual(directSnap.exitStatus, "")

    // updateNodes, setRoutePolicy, setRewriteHosts round-trips.
    try await bridge.updateNodes(nodes: [BridgeVpnNode(name: "paris", hostKey: "ssh-ed25519 CCCC")])
    try await bridge.setRoutePolicy(policy: "only:86")
    try await bridge.setRewriteHosts(origins: ["mac.tunn:5173", "laptop.tunn:22879"])

    let cmds = manager.fakeSession.sentRequests.map(\.cmd)
    XCTAssertEqual(cmds, [.setExit, .setExit, .updateNodes, .setRoutePolicy, .setRewriteHosts])
    XCTAssertEqual(manager.fakeSession.sentRequests[3].policy, "only:86")
    XCTAssertEqual(
      manager.fakeSession.sentRequests[4].rewriteHostsJSON,
      #"["mac.tunn:5173","laptop.tunn:22879"]"#
    )
    XCTAssertEqual(bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "only:86")

    // Error propagation for all 4 IPC commands.
    manager.fakeSession.ipcHandler = { _, reply in
      reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "boom")))
    }

    do {
      _ = try await bridge.setExit(nodeName: "tokyo")
      XCTFail("Expected set_exit_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_exit_failed")
      XCTAssertEqual(err.message, "boom")
    }

    do {
      try await bridge.setRoutePolicy(policy: "bad")
      XCTFail("Expected set_route_policy_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_route_policy_failed")
    }

    do {
      try await bridge.setRewriteHosts(origins: ["bad"])
      XCTFail("Expected set_rewrite_hosts_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_rewrite_hosts_failed")
    }

    do {
      try await bridge.updateNodes(nodes: [])
      XCTFail("Expected update_nodes_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "update_nodes_failed")
    }

    // Disconnected session rejects IPC with not_running.
    manager.fakeSession.status = .disconnected
    do {
      _ = try await bridge.setExit(nodeName: "tokyo")
      XCTFail("Expected not_running")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "not_running")
    }
  }

  @MainActor
  func testIpcNilResponseThrowsAndSetRoutePolicyOnlyMutatesOnSuccess() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .connected
    store.manager = manager

    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess }
    )

    // Seed an initial routePolicy via a successful response with explicit policy.
    manager.fakeSession.ipcHandler = { _, reply in
      reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, policy: "initial:1")))
    }
    try await bridge.setRoutePolicy(policy: "requested:1")
    XCTAssertEqual(bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "initial:1")

    // Go canonicalizes "all" to "" in its response; an explicit empty policy must be honored.
    manager.fakeSession.ipcHandler = { _, reply in
      reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, policy: "")))
    }
    try await bridge.setRoutePolicy(policy: "all")
    XCTAssertEqual(bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "")

    // Re-seed to verify failure paths preserve the cached routePolicy.
    manager.fakeSession.ipcHandler = { _, reply in
      reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, policy: "initial:1")))
    }
    try await bridge.setRoutePolicy(policy: "requested:1")
    XCTAssertEqual(bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "initial:1")

    // Nil IPC reply must throw for updateNodes, setRoutePolicy, and setRewriteHosts,
    // and must NOT mutate cached routePolicy.
    manager.fakeSession.ipcHandler = { _, reply in
      reply(nil)
    }

    do {
      try await bridge.updateNodes(nodes: [BridgeVpnNode(name: "tokyo", hostKey: "k")])
      XCTFail("Expected update_nodes_failed on nil reply")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "update_nodes_failed")
    }

    do {
      try await bridge.setRoutePolicy(policy: "nil-reply")
      XCTFail("Expected set_route_policy_failed on nil reply")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_route_policy_failed")
    }
    XCTAssertEqual(bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "initial:1")

    do {
      try await bridge.setRewriteHosts(origins: ["mac.tunn:5173"])
      XCTFail("Expected set_rewrite_hosts_failed on nil reply")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_rewrite_hosts_failed")
    }

    // Error response must also preserve cached routePolicy.
    manager.fakeSession.ipcHandler = { _, reply in
      reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: false, error: "bad policy")))
    }
    do {
      try await bridge.setRoutePolicy(policy: "bad")
      XCTFail("Expected set_route_policy_failed")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "set_route_policy_failed")
    }
    XCTAssertEqual(bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "initial:1")

    // Disconnected session must reject with not_running without mutating routePolicy.
    manager.fakeSession.status = .disconnected
    do {
      try await bridge.setRoutePolicy(policy: "while-disconnected")
      XCTFail("Expected not_running")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "not_running")
    }
    XCTAssertEqual(bridge.snapshot(status: .disconnected, profileInstalled: true).routePolicy, "initial:1")

    // Stale setRoutePolicy response after status generation changes must not mutate cache.
    manager.fakeSession.status = .connected
    var pendingReply: ((Data?) -> Void)?
    manager.fakeSession.ipcHandler = { _, reply in
      pendingReply = reply
    }
    let inflight = Task { @MainActor in
      try await bridge.setRoutePolicy(policy: "stale-policy")
    }
    await Task.yield()
    XCTAssertNotNil(pendingReply)
    // Simulate a status change bumping statusGeneration before the IPC reply arrives.
    bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)
    pendingReply?(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true, policy: "stale-policy")))
    try await inflight.value
    XCTAssertEqual(bridge.snapshot(status: .connected, profileInstalled: true).routePolicy, "initial:1")
  }

  // MARK: - Status Notification & statusGeneration Race

  @MainActor
  func testStatusGenerationSuppressesStaleDisconnectErrorAfterReconnect() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .disconnected
    manager.fakeSession.deferDisconnectErrorCallback = true
    store.manager = manager

    var events: [BridgeVpnSnapshot] = []
    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess },
      onStateChanged: { events.append($0) }
    )

    // 1. Disconnected notification triggers async fetchLastDisconnectError (statusGen = 1).
    bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)
    XCTAssertEqual(manager.fakeSession.pendingDisconnectErrorCallbacks.count, 1)
    XCTAssertTrue(events.isEmpty)

    // 2. Before fetchLastDisconnectError returns, tunnel transitions to .connected (statusGen = 2).
    manager.fakeSession.status = .connected
    bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)
    XCTAssertEqual(events.count, 1)
    XCTAssertEqual(events.last?.status, .connected)
    XCTAssertNil(events.last?.lastError)

    // 3. Stale disconnect error arrives late; must be ignored completely.
    let staleErr = NSError(
      domain: "test",
      code: 1,
      userInfo: [NSLocalizedDescriptionKey: "stale disconnect error"]
    )
    manager.fakeSession.pendingDisconnectErrorCallbacks.removeFirst()(staleErr)
    try await Task.sleep(nanoseconds: 20_000_000)

    XCTAssertEqual(events.count, 1)
    XCTAssertNil(bridge.snapshot(status: .connected, profileInstalled: true).lastError)
  }

  @MainActor
  func testQueuedConnectingAfterStopDoesNotEraseStopRequested() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .connected
    store.manager = manager

    var events: [BridgeVpnSnapshot] = []
    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess },
      onStateChanged: { events.append($0) }
    )

    // Explicit stop sets stopRequested = true.
    try await bridge.stop()
    TunnVpnShared.writeLastError("should be suppressed on user stop")

    // A queued .connecting notification arrives before .disconnected.
    manager.fakeSession.status = .connecting
    bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)

    // Resulting .disconnected must still see stopRequested == true and suppress lastError.
    manager.fakeSession.status = .disconnected
    bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)

    XCTAssertEqual(events.last?.status, .disconnected)
    XCTAssertNil(events.last?.lastError)
    XCTAssertNil(TunnVpnShared.readLastError())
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

    // Debug log commands succeed even while tunnel is inactive.
    var debugCallbacks: [Bool] = []
    controller.onDebugLogStateChanged = { debugCallbacks.append($0) }

    let enablePayload = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .setDebugLog, enabled: true))
    let enableResp = controller.handleAppMessageData(enablePayload)
    XCTAssertTrue(enableResp.ok)
    XCTAssertTrue(controller.debugLogEnabled)
    XCTAssertEqual(debugCallbacks, [true])
    XCTAssertEqual(engine.debugLogConfigHistory.count, 1)
    XCTAssertEqual(engine.debugLogConfigHistory[0].1, true)

    let clearPayload = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .clearDebugLog))
    let clearResp = controller.handleAppMessageData(clearPayload)
    XCTAssertTrue(clearResp.ok)
    XCTAssertEqual(engine.clearDebugLogCount, 1)
  }

  func testPacketTunnelControllerDispatchesIpcAndDeduplicatesDefaultInterface() throws {
    let engine = FakePacketTunnelEngine()
    let controller = TunnPacketTunnelController(engine: engine)

    // Interface change before activation is ignored.
    XCTAssertFalse(controller.handleInterfaceChange(5))
    XCTAssertTrue(engine.defaultInterfaceHistory.isEmpty)

    // Activate with initial interface index 5.
    controller.activateTunnel(id: "tun-42", initialInterfaceIndex: 5)
    XCTAssertEqual(controller.tunID, "tun-42")
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 5)
    XCTAssertEqual(engine.defaultInterfaceHistory.count, 1)
    XCTAssertEqual(engine.defaultInterfaceHistory[0].0, "tun-42")
    XCTAssertEqual(engine.defaultInterfaceHistory[0].1, 5)

    // Duplicate index, nil, and 0 are ignored.
    XCTAssertFalse(controller.handleInterfaceChange(5))
    XCTAssertFalse(controller.handleInterfaceChange(nil))
    XCTAssertFalse(controller.handleInterfaceChange(0))
    XCTAssertEqual(engine.defaultInterfaceHistory.count, 1)

    // New physical interface index 9 triggers FFI update.
    XCTAssertTrue(controller.handleInterfaceChange(9))
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 9)
    XCTAssertEqual(engine.defaultInterfaceHistory.count, 2)
    XCTAssertEqual(engine.defaultInterfaceHistory[1].1, 9)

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

    // Deactivating resets tunID and interface binding.
    XCTAssertEqual(controller.deactivateTunnel(), "tun-42")
    XCTAssertNil(controller.tunID)
    XCTAssertEqual(controller.lastBoundInterfaceIndex, 0)
    XCTAssertFalse(controller.handleInterfaceChange(9))
  }

  // MARK: - Live status Darwin notification & cold-connect read

  @MainActor
  func testBridgeDarwinLiveStatusUpdatesConnectedSnapshotAndIgnoresStaleSeq() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .connected
    manager.fakeSession.ipcHandler = { _, reply in
      let data = try? JSONEncoder().encode(
        TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan", policy: "all")
      )
      reply(data)
    }
    store.manager = manager

    var pushed: [BridgeVpnSnapshot] = []
    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess },
      onStateChanged: { pushed.append($0) }
    )

    // Prime activeManager via getState().
    let initial = try await bridge.getState()
    XCTAssertEqual(initial.status, .connected)
    XCTAssertEqual(initial.exitNode, "tokyo")
    XCTAssertEqual(initial.exitStatus, "direct-wan")
    pushed.removeAll()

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
    bridge.handleDarwinLiveStatusNotification()
    XCTAssertEqual(pushed.count, 1)
    XCTAssertEqual(pushed[0].exitNode, "tokyo")
    XCTAssertEqual(pushed[0].exitStatus, "peer-relay")

    // Re-reading the same seq does not re-emit.
    bridge.handleDarwinLiveStatusNotification()
    XCTAssertEqual(pushed.count, 1)

    // Disconnected session ignores live status notifications.
    manager.fakeSession.status = .disconnected
    TunnVpnShared.writeLiveStatus(
      TunnVpnLiveStatus(
        launchID: "launch-a",
        tunID: "tun-1",
        seq: 2,
        node: "tokyo",
        status: "direct"
      )
    )
    bridge.handleDarwinLiveStatusNotification()
    XCTAssertEqual(pushed.count, 1)

    // Cold-connect reads the persisted live status file on .connected transition.
    manager.fakeSession.status = .connected
    bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)
    XCTAssertEqual(pushed.count, 2)
    XCTAssertEqual(pushed[1].exitNode, "tokyo")
    XCTAssertEqual(pushed[1].exitStatus, "direct")
  }

  @MainActor
  func testStartInDirectModeClearsStaleLiveStatusBeforeConnected() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .disconnected
    store.manager = manager

    var pushed: [BridgeVpnSnapshot] = []
    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess },
      onStateChanged: { pushed.append($0) }
    )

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
    let startSnap = try await bridge.start(config: makeStartConfig(exitNode: ""))
    XCTAssertNil(startSnap.exitNode)
    XCTAssertEqual(startSnap.exitStatus, "")
    XCTAssertNil(TunnVpnShared.readLiveStatus())

    // When the tunnel reaches .connected in Direct mode, Go does not emit
    // OnExitStatus; the bridge must stay in Direct mode rather than adopting
    // the stale file.
    manager.fakeSession.status = .connected
    bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)
    XCTAssertEqual(pushed.count, 1)
    XCTAssertEqual(pushed[0].status, .connected)
    XCTAssertNil(pushed[0].exitNode)
    XCTAssertEqual(pushed[0].exitStatus, "")
  }

  @MainActor
  func testStartReportsConnectingWhenSessionRemainsDisconnectedAndStillSurfacesLaterError() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .disconnected
    manager.fakeSession.keepDisconnectedOnStart = true
    store.manager = manager

    var pushed: [BridgeVpnSnapshot] = []
    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess },
      onStateChanged: { pushed.append($0) }
    )

    // Real iOS NEVPNConnection.startVPNTunnel returns asynchronously before
    // session.status flips from .disconnected to .connecting.
    let startSnap = try await bridge.start(config: makeStartConfig(exitNode: "tokyo"))
    XCTAssertEqual(manager.fakeSession.status, .disconnected)
    XCTAssertEqual(startSnap.status, .connecting)
    XCTAssertEqual(startSnap.exitNode, "tokyo")
    XCTAssertNil(startSnap.lastError)

    // If startup genuinely fails afterward, the subsequent .disconnected
    // status notification still surfaces the extension's error.
    TunnVpnShared.writeLastError("relay handshake failed")
    bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)
    XCTAssertEqual(pushed.count, 1)
    XCTAssertEqual(pushed[0].status, .disconnected)
    XCTAssertEqual(pushed[0].lastError, "relay handshake failed")
  }

  @MainActor
  func testStopWhileStartPendingCallsStopAndSuppressesStartupError() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .disconnected
    manager.fakeSession.keepDisconnectedOnStart = true
    store.manager = manager

    var pushed: [BridgeVpnSnapshot] = []
    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess },
      onStateChanged: { pushed.append($0) }
    )

    // start() returns synthetic .connecting while NEVPNConnection.status is
    // still .disconnected.
    let startSnap = try await bridge.start(config: makeStartConfig(exitNode: "tokyo"))
    XCTAssertEqual(startSnap.status, .connecting)
    XCTAssertEqual(manager.fakeSession.status, .disconnected)

    // Immediate stop() before status flips must still call stopVPNTunnel()
    // and keep stopRequested == true.
    try await bridge.stop()
    XCTAssertEqual(manager.fakeSession.stopCount, 1)

    // If PacketTunnelProvider raced and wrote a startup error after
    // clearAllStartState(), the resulting .disconnected notification must
    // suppress it.
    TunnVpnShared.writeLastError("Missing tunn.sh VPN start configuration.")
    manager.fakeSession.status = .disconnected
    bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)
    XCTAssertEqual(pushed.count, 1)
    XCTAssertEqual(pushed[0].status, .disconnected)
    XCTAssertNil(pushed[0].lastError)
    XCTAssertNil(TunnVpnShared.readLastError())
  }

  @MainActor
  func testRefreshLiveStatusSyncsWhenConnectedAndSkipsWhenUnchangedOrDisconnected() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .connected
    manager.fakeSession.ipcHandler = { _, reply in
      let data = try? JSONEncoder().encode(
        TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan", policy: "all")
      )
      reply(data)
    }
    store.manager = manager

    var pushed: [BridgeVpnSnapshot] = []
    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess },
      onStateChanged: { pushed.append($0) }
    )

    // Prime activeManager via getState().
    let initial = try await bridge.getState()
    XCTAssertEqual(initial.status, .connected)
    XCTAssertEqual(initial.exitNode, "tokyo")
    XCTAssertEqual(initial.exitStatus, "direct-wan")
    pushed.removeAll()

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
    bridge.refreshLiveStatus()
    XCTAssertEqual(pushed.count, 1)
    XCTAssertEqual(pushed[0].status, .connected)
    XCTAssertEqual(pushed[0].exitNode, "tokyo")
    XCTAssertEqual(pushed[0].exitStatus, "peer-relay")

    // Calling refreshLiveStatus again with no change does not re-push.
    bridge.refreshLiveStatus()
    XCTAssertEqual(pushed.count, 1)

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
    bridge.refreshLiveStatus()
    XCTAssertEqual(pushed.count, 1)

    // Disconnected session is a no-op even when a newer file exists.
    manager.fakeSession.status = .disconnected
    TunnVpnShared.writeLiveStatus(
      TunnVpnLiveStatus(
        launchID: "launch-fg",
        tunID: "tun-1",
        seq: 3,
        node: "london",
        status: "direct"
      )
    )
    bridge.refreshLiveStatus()
    XCTAssertEqual(pushed.count, 1)
  }

  // MARK: - Stale IPC Resurrection & Failed Start Cleanup Regressions

  @MainActor
  func testLateStatusIpcReplyAfterDisconnectDoesNotResurrectExitState() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .connected
    store.manager = manager

    var pendingStatusReply: (() -> Void)?
    manager.fakeSession.ipcHandler = { req, reply in
      XCTAssertEqual(req.cmd, .status)
      let data = try? JSONEncoder().encode(
        TunnVpnIpcResponse(ok: true, node: "tokyo", status: "direct-wan", policy: "all")
      )
      pendingStatusReply = {
        reply(data)
      }
    }

    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess }
    )

    // Launch getState() while connected; it pauses waiting for the .status IPC reply.
    let getStateTask = Task { @MainActor in
      try await bridge.getState()
    }
    await Task.yield()
    XCTAssertNotNil(pendingStatusReply)

    // Tunnel stops/disconnects while .status IPC is still in flight.
    try await bridge.stop()
    manager.fakeSession.status = .disconnected
    bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)

    // Stale .status reply arrives late: must NOT resurrect lastExitNode/lastExitStatus,
    // and getState() must return the current .disconnected snapshot.
    pendingStatusReply?()
    let snap = try await getStateTask.value
    XCTAssertEqual(snap.status, .disconnected)
    XCTAssertTrue(snap.profileInstalled)
    XCTAssertNil(snap.exitNode)
    XCTAssertEqual(snap.exitStatus, "")

    let currentSnap = bridge.snapshot(status: .disconnected, profileInstalled: true)
    XCTAssertNil(currentSnap.exitNode)
    XCTAssertEqual(currentSnap.exitStatus, "")
  }

  @MainActor
  func testLateSetExitIpcReplyAfterStopDoesNotResurrectExitState() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .connected
    store.manager = manager

    var pendingSetExitReply: (() -> Void)?
    manager.fakeSession.ipcHandler = { req, reply in
      XCTAssertEqual(req.cmd, .setExit)
      let data = try? JSONEncoder().encode(
        TunnVpnIpcResponse(ok: true, node: "london", status: "peer-relay")
      )
      pendingSetExitReply = {
        reply(data)
      }
    }

    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess }
    )

    // Launch setExit() while connected; it pauses waiting for the .setExit IPC reply.
    let setExitTask = Task { @MainActor in
      try await bridge.setExit(nodeName: "london")
    }
    await Task.yield()
    XCTAssertNotNil(pendingSetExitReply)

    // User stops the tunnel and it disconnects before the .setExit reply arrives.
    try await bridge.stop()
    manager.fakeSession.status = .disconnected
    bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)

    // Stale .setExit reply arrives late: must NOT resurrect lastExitNode/lastExitStatus.
    pendingSetExitReply?()
    let snap = try await setExitTask.value
    XCTAssertEqual(snap.status, .disconnected)
    XCTAssertTrue(snap.profileInstalled)
    XCTAssertNil(snap.exitNode)
    XCTAssertEqual(snap.exitStatus, "")

    let currentSnap = bridge.snapshot(status: .disconnected, profileInstalled: true)
    XCTAssertNil(currentSnap.exitNode)
    XCTAssertEqual(currentSnap.exitStatus, "")
  }

  @MainActor
  func testFailedStartClearsStaleExitNode() async throws {
    let store = FakeVpnManagerStore()
    let manager = FakeVpnManager()
    manager.fakeSession.status = .disconnected
    manager.fakeSession.startError = NSError(
      domain: "test",
      code: 42,
      userInfo: [NSLocalizedDescriptionKey: "tunnel launch failed"]
    )
    store.manager = manager

    let bridge = TunnVpnBridge(
      managerStore: store,
      writeKeyPEM: { _, _ in errSecSuccess }
    )

    do {
      _ = try await bridge.start(config: makeStartConfig(exitNode: "tokyo"))
      XCTFail("Expected start_failed error")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "start_failed")
    }

    let snapAfterStartFail = bridge.snapshot(status: .disconnected, profileInstalled: true)
    XCTAssertNil(snapAfterStartFail.exitNode)
    XCTAssertEqual(snapAfterStartFail.exitStatus, "")

    // Also verify enable_failed clears stale exitNode.
    manager.fakeSession.startError = nil
    manager.isEnabled = false
    manager.saveError = NSError(
      domain: "test",
      code: 43,
      userInfo: [NSLocalizedDescriptionKey: "save failed"]
    )
    do {
      _ = try await bridge.start(config: makeStartConfig(exitNode: "london"))
      XCTFail("Expected enable_failed error")
    } catch let err as VpnBridgeError {
      XCTAssertEqual(err.code, "enable_failed")
    }

    let snapAfterEnableFail = bridge.snapshot(status: .disconnected, profileInstalled: true)
    XCTAssertNil(snapAfterEnableFail.exitNode)
    XCTAssertEqual(snapAfterEnableFail.exitStatus, "")
  }

  // MARK: - Stateful PBT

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

  func testBridgeStateMachineStatefulPbt() {
    let allStatuses: [NEVPNStatus] = [
      .invalid, .disconnected, .connecting, .connected, .reasserting, .disconnecting,
    ]
    let nodes = ["", "tokyo", "london", "paris", "  tokyo  "]
    let exitStatuses = ["", "direct", "direct-wan", "peer-relay", "UDP blocked", "idle"]
    let policies = ["", "all", "bypass:86", "only:86"]
    let launchIDs = ["launch-a", "launch-b", "launch-c"]

    for seed in UInt64(1)...UInt64(100) {
      var rng = SplitMix64(seed: seed)
      var state = TunnVpnBridgeState()
      TunnVpnShared.clearLastError()

      var prevStatusGen: UInt64 = 0
      var prevCmdGen: UInt64 = 0
      var trace: [String] = []

      for step in 0..<80 {
        let op = rng.nextInt(8)
        switch op {
        case 0:
          // beginCommand
          let gen = state.beginCommand()
          trace.append("step \(step): beginCommand -> \(gen)")
          XCTAssertEqual(gen, prevCmdGen &+ 1, "seed=\(seed) \(trace)")
          XCTAssertEqual(state.commandGeneration, prevCmdGen &+ 1, "seed=\(seed) \(trace)")
          XCTAssertEqual(state.statusGeneration, prevStatusGen &+ 1, "seed=\(seed) \(trace)")
          prevCmdGen = state.commandGeneration
          prevStatusGen = state.statusGeneration

        case 1:
          // nextStatusGeneration
          let gen = state.nextStatusGeneration()
          trace.append("step \(step): nextStatusGeneration -> \(gen)")
          XCTAssertEqual(gen, prevStatusGen &+ 1, "seed=\(seed) \(trace)")
          prevStatusGen = state.statusGeneration

        case 2:
          // reconcile(status:profileInstalled:)
          let status = allStatuses[rng.nextInt(allStatuses.count)]
          let installed = rng.nextBool()
          let hadStopRequested = state.stopRequested
          if rng.nextBool() {
            TunnVpnShared.writeLastError("shared-err-\(seed)-\(step)")
          }
          let sharedErrBefore = TunnVpnShared.readLastError()
          trace.append("step \(step): reconcile(status=\(status.rawValue), installed=\(installed), stopReq=\(hadStopRequested), sharedErr=\(sharedErrBefore ?? "nil"))")

          state.reconcile(status: status, profileInstalled: installed)

          if !installed {
            XCTAssertFalse(state.stopRequested, "seed=\(seed) \(trace)")
            XCTAssertFalse(state.startPending, "seed=\(seed) \(trace)")
            XCTAssertNil(state.lastError, "seed=\(seed) \(trace)")
            XCTAssertNil(state.lastExitNode, "seed=\(seed) \(trace)")
            XCTAssertEqual(state.lastExitStatus, "", "seed=\(seed) \(trace)")
            XCTAssertNil(state.lastLiveLaunchID, "seed=\(seed) \(trace)")
            XCTAssertEqual(state.lastLiveSeq, 0, "seed=\(seed) \(trace)")
            XCTAssertNil(TunnVpnShared.readLastError(), "seed=\(seed) \(trace)")
          } else if status == .disconnected || status == .invalid {
            XCTAssertNil(state.lastExitNode, "seed=\(seed) \(trace)")
            XCTAssertEqual(state.lastExitStatus, "", "seed=\(seed) \(trace)")
            XCTAssertNil(state.lastLiveLaunchID, "seed=\(seed) \(trace)")
            XCTAssertEqual(state.lastLiveSeq, 0, "seed=\(seed) \(trace)")
            if hadStopRequested {
              XCTAssertFalse(state.stopRequested, "seed=\(seed) \(trace)")
              XCTAssertNil(state.lastError, "seed=\(seed) stopRequested must suppress stale error \(trace)")
              XCTAssertNil(TunnVpnShared.readLastError(), "seed=\(seed) \(trace)")
            } else if let expectedErr = sharedErrBefore {
              XCTAssertEqual(state.lastError, expectedErr, "seed=\(seed) \(trace)")
              XCTAssertNil(TunnVpnShared.readLastError(), "seed=\(seed) shared error must be consumed once \(trace)")
            }
          } else if status == .connected {
            XCTAssertFalse(state.stopRequested, "seed=\(seed) \(trace)")
            XCTAssertFalse(state.startPending, "seed=\(seed) \(trace)")
            XCTAssertNil(state.lastError, "seed=\(seed) \(trace)")
            XCTAssertNil(TunnVpnShared.readLastError(), "seed=\(seed) \(trace)")
          } else if status == .connecting || status == .reasserting {
            XCTAssertFalse(state.startPending, "seed=\(seed) \(trace)")
            XCTAssertNil(state.lastError, "seed=\(seed) \(trace)")
            XCTAssertEqual(state.stopRequested, hadStopRequested, "seed=\(seed) connecting/reasserting must not clear stopRequested \(trace)")
          }

        case 3:
          // applyStatusIpcResponse
          let ok = rng.nextBool()
          let node: String? = rng.nextBool() ? nodes[rng.nextInt(nodes.count)] : nil
          let exitStatus: String? = rng.nextBool() ? exitStatuses[rng.nextInt(exitStatuses.count)] : nil
          let policy: String? = rng.nextBool() ? policies[rng.nextInt(policies.count)] : nil
          let beforeNode = state.lastExitNode
          let beforeStatus = state.lastExitStatus
          let beforePolicy = state.lastRoutePolicy
          trace.append("step \(step): applyStatusIpc(ok=\(ok), node=\(node ?? "nil"), status=\(exitStatus ?? "nil"), policy=\(policy ?? "nil"))")

          state.applyStatusIpcResponse(
            TunnVpnIpcResponse(ok: ok, node: node, status: exitStatus, policy: policy)
          )
          if !ok {
            XCTAssertEqual(state.lastExitNode, beforeNode, "seed=\(seed) \(trace)")
            XCTAssertEqual(state.lastExitStatus, beforeStatus, "seed=\(seed) \(trace)")
            XCTAssertEqual(state.lastRoutePolicy, beforePolicy, "seed=\(seed) \(trace)")
          }

        case 4:
          // applySetExitResponse
          let requested = nodes[rng.nextInt(nodes.count)]
          let respNode: String? = rng.nextBool() ? nodes[rng.nextInt(nodes.count)] : nil
          let respStatus: String? = rng.nextBool() ? exitStatuses[rng.nextInt(exitStatuses.count)] : nil
          trace.append("step \(step): applySetExit(req=\(requested), respNode=\(respNode ?? "nil"), respStatus=\(respStatus ?? "nil"))")

          state.applySetExitResponse(
            TunnVpnIpcResponse(ok: true, node: respNode, status: respStatus),
            requestedNode: requested
          )
          let expectedTrimmed = (respNode ?? requested).trimmingCharacters(in: .whitespacesAndNewlines)
          XCTAssertEqual(state.lastExitNode, expectedTrimmed.isEmpty ? nil : expectedTrimmed, "seed=\(seed) \(trace)")
          XCTAssertEqual(state.lastExitStatus, respStatus ?? "", "seed=\(seed) \(trace)")

        case 5:
          // applyLiveStatus (same or new launchID, in-order or out-of-order seq)
          let launchID = launchIDs[rng.nextInt(launchIDs.count)]
          let seq = UInt64(rng.nextInt(8))
          let node = nodes[rng.nextInt(nodes.count)]
          let exitStatus = exitStatuses[rng.nextInt(exitStatuses.count)]
          let prevLaunch = state.lastLiveLaunchID
          let prevSeq = state.lastLiveSeq
          let prevNode = state.lastExitNode
          let prevExitStatus = state.lastExitStatus
          trace.append("step \(step): applyLiveStatus(launch=\(launchID), seq=\(seq), node=\(node), status=\(exitStatus))")

          let changed = state.applyLiveStatus(
            TunnVpnLiveStatus(
              launchID: launchID,
              tunID: "tun-\(launchID)",
              seq: seq,
              node: node,
              status: exitStatus
            )
          )

          if launchID == prevLaunch && seq <= prevSeq {
            XCTAssertFalse(changed, "seed=\(seed) stale seq must return false \(trace)")
            XCTAssertEqual(state.lastLiveLaunchID, prevLaunch, "seed=\(seed) \(trace)")
            XCTAssertEqual(state.lastLiveSeq, prevSeq, "seed=\(seed) \(trace)")
            XCTAssertEqual(state.lastExitNode, prevNode, "seed=\(seed) stale seq must not regress node \(trace)")
            XCTAssertEqual(state.lastExitStatus, prevExitStatus, "seed=\(seed) stale seq must not regress status \(trace)")
          } else {
            XCTAssertEqual(state.lastLiveLaunchID, launchID, "seed=\(seed) \(trace)")
            XCTAssertEqual(state.lastLiveSeq, seq, "seed=\(seed) \(trace)")
            let trimmed = node.trimmingCharacters(in: .whitespacesAndNewlines)
            let expectedNode: String? = trimmed.isEmpty ? nil : trimmed
            XCTAssertEqual(state.lastExitNode, expectedNode, "seed=\(seed) \(trace)")
            XCTAssertEqual(state.lastExitStatus, exitStatus, "seed=\(seed) \(trace)")
            XCTAssertEqual(changed, expectedNode != prevNode || exitStatus != prevExitStatus, "seed=\(seed) \(trace)")
          }

        case 6:
          // toggle stopRequested / startPending
          state.stopRequested = rng.nextBool()
          state.startPending = rng.nextBool()
          trace.append("step \(step): flags(stopReq=\(state.stopRequested), startPend=\(state.startPending))")

        default:
          // snapshot invariant check across all NEVPNStatus values
          let status = allStatuses[rng.nextInt(allStatuses.count)]
          let installed = rng.nextBool()
          let snap = state.snapshot(status: status, profileInstalled: installed)
          if TunnVpnBridgeState.isTunnelProcessActive(status) {
            XCTAssertNil(snap.lastError, "seed=\(seed) active tunnel must never surface lastError \(trace)")
          }
          if let node = snap.exitNode {
            XCTAssertFalse(node.isEmpty, "seed=\(seed) snapshot exitNode must never be empty string \(trace)")
          }
          if let err = snap.lastError {
            XCTAssertFalse(err.isEmpty, "seed=\(seed) snapshot lastError must never be empty string \(trace)")
          }
        }
      }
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

    for seed in UInt64(1)...UInt64(100) {
      var rng = SplitMix64(seed: seed)
      TunnVpnShared.clearAllStartState()
      TunnVpnShared.clearLastError()

      let store = FakeVpnManagerStore()
      let manager = FakeVpnManager()
      manager.deferSave = true
      manager.deferReload = true
      manager.fakeSession.deferDisconnectErrorCallback = true
      store.manager = manager
      store.deferLoad = true

      var deferIpcReplies = true
      var pendingIpcReplies: [(() -> Void)] = []
      manager.fakeSession.ipcHandler = { req, reply in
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
          pendingIpcReplies.append {
            reply(encoded)
          }
        } else {
          reply(encoded)
        }
      }

      var pushedSnapshots: [BridgeVpnSnapshot] = []
      let bridge = TunnVpnBridge(
        managerStore: store,
        writeKeyPEM: { _, _ in errSecSuccess },
        onStateChanged: { pushedSnapshots.append($0) }
      )

      var launchedTasks: [Task<Void, Never>] = []
      var completedCount = 0
      var trace: [String] = []

      for step in 0..<80 {
        let op = rng.nextInt(12)
        switch op {
        case 0:
          // async start()
          manager.isEnabled = rng.nextBool()
          manager.fakeSession.keepDisconnectedOnStart = rng.nextBool()
          manager.fakeSession.startError = rng.nextInt(5) == 0
            ? NSError(domain: "test", code: 1, userInfo: [NSLocalizedDescriptionKey: "start err"])
            : nil
          let exitNode = nodes[rng.nextInt(nodes.count)]
          let keyPem = rng.nextInt(8) == 0 ? "" : "TEST-PEM-\(seed)-\(step)"
          trace.append("step \(step): start(exit=\(exitNode), enabled=\(manager.isEnabled))")
          let t = Task { @MainActor in
            _ = try? await bridge.start(config: self.makeStartConfig(keyPem: keyPem, exitNode: exitNode))
            completedCount += 1
          }
          launchedTasks.append(t)
          await Task.yield()

        case 1:
          // async stop()
          trace.append("step \(step): stop()")
          let t = Task { @MainActor in
            try? await bridge.stop()
            completedCount += 1
          }
          launchedTasks.append(t)
          await Task.yield()

        case 2:
          // async getState()
          trace.append("step \(step): getState()")
          let t = Task { @MainActor in
            _ = try? await bridge.getState()
            completedCount += 1
          }
          launchedTasks.append(t)
          await Task.yield()

        case 3:
          // async setExit()
          let exitNode = nodes[rng.nextInt(nodes.count)]
          trace.append("step \(step): setExit(\(exitNode))")
          let t = Task { @MainActor in
            _ = try? await bridge.setExit(nodeName: exitNode)
            completedCount += 1
          }
          launchedTasks.append(t)
          await Task.yield()

        case 4:
          // NEVPNStatusDidChange -> handleStatusChange
          let nextStatus = allStatuses[rng.nextInt(allStatuses.count)]
          manager.fakeSession.status = nextStatus
          if rng.nextBool() {
            TunnVpnShared.writeLastError("ext-err-\(step)")
          }
          let installed = store.manager != nil
          trace.append("step \(step): statusChange(\(nextStatus.rawValue), installed=\(installed))")
          bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: installed)

        case 5:
          // Darwin live status notification
          let launchID = launchIDs[rng.nextInt(launchIDs.count)]
          let seq = UInt64(rng.nextInt(6))
          let node = nodes[rng.nextInt(nodes.count)]
          let st = exitStatuses[rng.nextInt(exitStatuses.count)]
          TunnVpnShared.writeLiveStatus(
            TunnVpnLiveStatus(launchID: launchID, tunID: "tun-1", seq: seq, node: node, status: st)
          )
          trace.append("step \(step): darwinLive(launch=\(launchID), seq=\(seq), node=\(node), st=\(st))")
          bridge.handleDarwinLiveStatusNotification()

        case 6:
          // Drain one pending loadManager callback (random index to test out-of-order!)
          if !store.pendingLoadCallbacks.isEmpty {
            let idx = rng.nextInt(store.pendingLoadCallbacks.count)
            let cb = store.pendingLoadCallbacks.remove(at: idx)
            let deliverManager: TunnVpnManagerHandle? = rng.nextInt(6) == 0 ? nil : manager
            trace.append("step \(step): drainLoad(idx=\(idx), mgr=\(deliverManager != nil))")
            cb(deliverManager, nil)
            await Task.yield()
          }

        case 7:
          // Drain one pending saveToPreferences callback
          if !manager.pendingSaveCallbacks.isEmpty {
            let idx = rng.nextInt(manager.pendingSaveCallbacks.count)
            let cb = manager.pendingSaveCallbacks.remove(at: idx)
            let err: Error? = rng.nextInt(5) == 0
              ? NSError(domain: "test", code: 2, userInfo: [NSLocalizedDescriptionKey: "save err"])
              : nil
            trace.append("step \(step): drainSave(idx=\(idx), err=\(err != nil))")
            cb(err)
            await Task.yield()
          }

        case 8:
          // Drain one pending loadFromPreferences callback
          if !manager.pendingReloadCallbacks.isEmpty {
            let idx = rng.nextInt(manager.pendingReloadCallbacks.count)
            let cb = manager.pendingReloadCallbacks.remove(at: idx)
            let err: Error? = rng.nextInt(5) == 0
              ? NSError(domain: "test", code: 3, userInfo: [NSLocalizedDescriptionKey: "reload err"])
              : nil
            trace.append("step \(step): drainReload(idx=\(idx), err=\(err != nil))")
            cb(err)
            await Task.yield()
          }

        case 9:
          // Drain one pending IPC reply (late IPC responses!)
          if !pendingIpcReplies.isEmpty {
            let idx = rng.nextInt(pendingIpcReplies.count)
            let reply = pendingIpcReplies.remove(at: idx)
            trace.append("step \(step): drainIpc(idx=\(idx), status=\(manager.fakeSession.status.rawValue))")
            reply()
            await Task.yield()
          }

        case 10:
          // Drain one pending fetchLastDisconnectError callback
          if !manager.fakeSession.pendingDisconnectErrorCallbacks.isEmpty {
            let idx = rng.nextInt(manager.fakeSession.pendingDisconnectErrorCallbacks.count)
            let cb = manager.fakeSession.pendingDisconnectErrorCallbacks.remove(at: idx)
            let err: Error? = rng.nextBool()
              ? NSError(domain: "test", code: 4, userInfo: [NSLocalizedDescriptionKey: "disc err \(step)"])
              : nil
            trace.append("step \(step): drainDiscErr(idx=\(idx), err=\(err != nil))")
            cb(err)
            await Task.yield()
          }

        default:
          // Toggle manager availability
          store.manager = rng.nextInt(5) == 0 ? nil : manager
          trace.append("step \(step): toggleManager(present=\(store.manager != nil))")
        }
      }

      // Switch test doubles to immediate delivery before draining so callbacks
      // scheduled asynchronously via DispatchQueue.main.async (e.g.
      // saveToPreferences -> loadFromPreferences, activeSession -> sendIpc) can
      // never land in a deferred queue after the drain loop exits.
      store.deferLoad = false
      manager.deferSave = false
      manager.deferReload = false
      manager.fakeSession.deferDisconnectErrorCallback = false
      deferIpcReplies = false

      // Drain all remaining deferred callbacks and flush DispatchQueue.main
      // turns until every launched async command has completed.
      let drainDeadline = Date().addingTimeInterval(10.0)
      while Date() < drainDeadline {
        while !store.pendingLoadCallbacks.isEmpty {
          let cb = store.pendingLoadCallbacks.removeFirst()
          cb(manager, nil)
        }
        while !manager.pendingSaveCallbacks.isEmpty {
          let cb = manager.pendingSaveCallbacks.removeFirst()
          cb(nil)
        }
        while !manager.pendingReloadCallbacks.isEmpty {
          let cb = manager.pendingReloadCallbacks.removeFirst()
          cb(nil)
        }
        while !pendingIpcReplies.isEmpty {
          let reply = pendingIpcReplies.removeFirst()
          reply()
        }
        while !manager.fakeSession.pendingDisconnectErrorCallbacks.isEmpty {
          let cb = manager.fakeSession.pendingDisconnectErrorCallbacks.removeFirst()
          cb(nil)
        }
        await withCheckedContinuation { (cont: CheckedContinuation<Void, Never>) in
          DispatchQueue.main.async {
            cont.resume()
          }
        }
        await Task.yield()
        let queuesEmpty =
          store.pendingLoadCallbacks.isEmpty &&
          manager.pendingSaveCallbacks.isEmpty &&
          manager.pendingReloadCallbacks.isEmpty &&
          pendingIpcReplies.isEmpty &&
          manager.fakeSession.pendingDisconnectErrorCallbacks.isEmpty
        if queuesEmpty && completedCount == launchedTasks.count {
          break
        }
      }

      XCTAssertEqual(
        completedCount,
        launchedTasks.count,
        "seed=\(seed) every async call must complete without hanging \(trace)"
      )
      // Every launched async command MUST complete (no unresumed continuations / deadlocks).
      if completedCount == launchedTasks.count {
        for task in launchedTasks {
          await task.value
        }
      } else {
        for task in launchedTasks {
          task.cancel()
        }
      }

      // Final disconnect must clear stale exit metadata.
      manager.fakeSession.status = .disconnected
      bridge.handleStatusChange(session: manager.fakeSession, profileInstalled: true)
      while !manager.fakeSession.pendingDisconnectErrorCallbacks.isEmpty {
        manager.fakeSession.pendingDisconnectErrorCallbacks.removeFirst()(nil)
      }
      await withCheckedContinuation { (cont: CheckedContinuation<Void, Never>) in
        DispatchQueue.main.async {
          cont.resume()
        }
      }
      await Task.yield()
      let finalSnap = bridge.snapshot(status: .disconnected, profileInstalled: true)
      XCTAssertNil(finalSnap.exitNode, "seed=\(seed) disconnected must clear exitNode")
      XCTAssertEqual(finalSnap.exitStatus, "", "seed=\(seed) disconnected must clear exitStatus")
    }
  }

  func testPacketTunnelControllerStatefulPbt() throws {
    let tunnelCmds: [TunnVpnIpcCommandType] = [
      .status, .setExit, .setRoutePolicy, .setRewriteHosts, .updateNodes,
    ]
    let ifIndices: [UInt32?] = [nil, 0, 1, 2, 5, 9]

    for seed in UInt64(1)...UInt64(100) {
      var rng = SplitMix64(seed: seed)
      let engine = FakePacketTunnelEngine()
      let controller = TunnPacketTunnelController(engine: engine)
      var debugLogEvents: [Bool] = []
      controller.onDebugLogStateChanged = { debugLogEvents.append($0) }

      var expectedTunID: String? = nil
      var expectedBoundIf: UInt32 = 0
      var expectedDebugLog = false
      var trace: [String] = []

      for step in 0..<80 {
        let op = rng.nextInt(7)
        switch op {
        case 0:
          // activateTunnel
          let newID = "tun-\(seed)-\(step)"
          let initIf = ifIndices[rng.nextInt(ifIndices.count)]
          let prevIfCalls = engine.defaultInterfaceHistory.count
          let prevDebugCallbacks = debugLogEvents.count
          trace.append("step \(step): activate(\(newID), if=\(initIf.map(String.init) ?? "nil"))")

          controller.activateTunnel(id: newID, initialInterfaceIndex: initIf)
          expectedTunID = newID
          if let idx = initIf, idx > 0 {
            expectedBoundIf = idx
            XCTAssertEqual(engine.defaultInterfaceHistory.count, prevIfCalls + 1, "seed=\(seed) \(trace)")
            XCTAssertEqual(engine.defaultInterfaceHistory.last?.0, newID, "seed=\(seed) \(trace)")
            XCTAssertEqual(engine.defaultInterfaceHistory.last?.1, idx, "seed=\(seed) \(trace)")
          } else {
            expectedBoundIf = 0
            XCTAssertEqual(engine.defaultInterfaceHistory.count, prevIfCalls, "seed=\(seed) \(trace)")
          }
          XCTAssertEqual(controller.tunID, expectedTunID, "seed=\(seed) \(trace)")
          XCTAssertEqual(controller.lastBoundInterfaceIndex, expectedBoundIf, "seed=\(seed) \(trace)")
          XCTAssertEqual(debugLogEvents.count, prevDebugCallbacks + 1, "seed=\(seed) \(trace)")
          XCTAssertEqual(debugLogEvents.last, expectedDebugLog, "seed=\(seed) \(trace)")

        case 1:
          // deactivateTunnel
          let prevDebugCallbacks = debugLogEvents.count
          trace.append("step \(step): deactivate()")
          let prev = controller.deactivateTunnel()
          XCTAssertEqual(prev, expectedTunID, "seed=\(seed) \(trace)")
          expectedTunID = nil
          expectedBoundIf = 0
          XCTAssertNil(controller.tunID, "seed=\(seed) \(trace)")
          XCTAssertEqual(controller.lastBoundInterfaceIndex, 0, "seed=\(seed) \(trace)")
          XCTAssertEqual(debugLogEvents.count, prevDebugCallbacks + 1, "seed=\(seed) \(trace)")

        case 2:
          // resetInterfaceBinding
          trace.append("step \(step): resetInterfaceBinding()")
          controller.resetInterfaceBinding()
          expectedBoundIf = 0
          XCTAssertEqual(controller.lastBoundInterfaceIndex, 0, "seed=\(seed) \(trace)")

        case 3:
          // handleInterfaceChange
          let nextIf = ifIndices[rng.nextInt(ifIndices.count)]
          let prevIfCalls = engine.defaultInterfaceHistory.count
          trace.append("step \(step): handleInterfaceChange(\(nextIf.map(String.init) ?? "nil"))")
          let didBind = controller.handleInterfaceChange(nextIf)

          if let id = expectedTunID, let idx = nextIf, idx > 0, idx != expectedBoundIf {
            XCTAssertTrue(didBind, "seed=\(seed) \(trace)")
            expectedBoundIf = idx
            XCTAssertEqual(engine.defaultInterfaceHistory.count, prevIfCalls + 1, "seed=\(seed) \(trace)")
            XCTAssertEqual(engine.defaultInterfaceHistory.last?.0, id, "seed=\(seed) \(trace)")
            XCTAssertEqual(engine.defaultInterfaceHistory.last?.1, idx, "seed=\(seed) \(trace)")
          } else {
            XCTAssertFalse(didBind, "seed=\(seed) must not call setDefaultInterface when inactive/0/nil/duplicate \(trace)")
            XCTAssertEqual(engine.defaultInterfaceHistory.count, prevIfCalls, "seed=\(seed) \(trace)")
          }
          XCTAssertEqual(controller.lastBoundInterfaceIndex, expectedBoundIf, "seed=\(seed) \(trace)")

        case 4:
          // configureDebugLog
          let enabled = rng.nextBool()
          let prevConfigCalls = engine.debugLogConfigHistory.count
          trace.append("step \(step): configureDebugLog(\(enabled))")
          controller.configureDebugLog(enabled: enabled)
          expectedDebugLog = enabled
          XCTAssertEqual(controller.debugLogEnabled, enabled, "seed=\(seed) \(trace)")
          XCTAssertEqual(engine.debugLogConfigHistory.count, prevConfigCalls + 1, "seed=\(seed) \(trace)")
          XCTAssertEqual(engine.debugLogConfigHistory.last?.1, enabled, "seed=\(seed) \(trace)")
          XCTAssertEqual(debugLogEvents.last, enabled, "seed=\(seed) \(trace)")

        case 5:
          // handleAppMessageData: invalid JSON or debug log commands
          let kind = rng.nextInt(3)
          if kind == 0 {
            let prevCalls = engine.calls.count
            trace.append("step \(step): ipc(invalid-json)")
            let resp = controller.handleAppMessageData(Data("{bad".utf8))
            XCTAssertFalse(resp.ok, "seed=\(seed) \(trace)")
            XCTAssertEqual(engine.calls.count, prevCalls, "seed=\(seed) \(trace)")
          } else if kind == 1 {
            let enabled = rng.nextBool()
            trace.append("step \(step): ipc(setDebugLog=\(enabled))")
            let data = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .setDebugLog, enabled: enabled))
            let resp = controller.handleAppMessageData(data)
            expectedDebugLog = enabled
            XCTAssertTrue(resp.ok, "seed=\(seed) \(trace)")
            XCTAssertEqual(controller.debugLogEnabled, enabled, "seed=\(seed) \(trace)")
          } else {
            let prevClears = engine.clearDebugLogCount
            trace.append("step \(step): ipc(clearDebugLog)")
            let data = try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .clearDebugLog))
            let resp = controller.handleAppMessageData(data)
            XCTAssertTrue(resp.ok, "seed=\(seed) \(trace)")
            XCTAssertEqual(engine.clearDebugLogCount, prevClears + 1, "seed=\(seed) \(trace)")
          }

        default:
          // handleAppMessageData: tunnel commands (active vs inactive, ok vs error reply)
          let cmd = tunnelCmds[rng.nextInt(tunnelCmds.count)]
          let returnError = rng.nextInt(4) == 0
          engine.setExitReply = returnError
            ? #"{"error":"exit-err"}"#
            : #"{"ok":true,"node":"london","status":"peer-relay"}"#
          engine.statusReply = returnError
            ? #"{"error":"status-err"}"#
            : #"{"ok":true,"node":"tokyo","status":"direct-wan","policy":"all"}"#
          engine.setRoutePolicyReply = returnError
            ? #"{"error":"policy-err"}"#
            : #"{"ok":true,"policy":"bypass:86"}"#
          engine.setRewriteHostsReply = returnError ? #"{"error":"rewrite-err"}"# : #"{"ok":true}"#
          engine.updateNodesReply = returnError ? #"{"error":"nodes-err"}"# : #"{"ok":true}"#

          let prevCalls = engine.calls.count
          trace.append("step \(step): ipc(\(cmd.rawValue), tunID=\(expectedTunID ?? "nil"), err=\(returnError))")
          let req = TunnVpnIpcRequest(
            cmd: cmd,
            node: "london",
            policy: "bypass:86",
            nodesJSON: "[]",
            rewriteHostsJSON: "[]"
          )
          let resp = controller.handleAppMessageData(try JSONEncoder().encode(req))

          if let id = expectedTunID {
            XCTAssertEqual(engine.calls.count, prevCalls + 1, "seed=\(seed) \(trace)")
            XCTAssertEqual(engine.calls.last?.tunID, id, "seed=\(seed) \(trace)")
            XCTAssertEqual(resp.ok, !returnError, "seed=\(seed) \(trace)")
          } else {
            XCTAssertFalse(resp.ok, "seed=\(seed) tunnel cmd when tunID==nil must fail \(trace)")
            XCTAssertEqual(engine.calls.count, prevCalls, "seed=\(seed) tunnel cmd when tunID==nil must not call engine \(trace)")
          }
        }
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

    // 1. start replies (parsed by PacketTunnelProvider via TunnPacketTunnelController.parseJSONDict)
    let startRows = try XCTUnwrap(doc["start"] as? [[String: Any]])
    XCTAssertGreaterThanOrEqual(startRows.count, 3)
    for row in startRows {
      let name = row["name"] as? String ?? ""
      let expectOK = try XCTUnwrap(row["expect_ok"] as? Bool)
      let (wireStr, wireObj) = try wireJSONString(row)
      let parsed = try XCTUnwrap(TunnPacketTunnelController.parseJSONDict(wireStr), "start/\(name)")
      if expectOK {
        XCTAssertNil(parsed["error"], "start/\(name)")
        XCTAssertEqual(parsed["id"] as? String, wireObj["id"] as? String, "start/\(name)")
        XCTAssertEqual(parsed["node"] as? String, wireObj["node"] as? String, "start/\(name)")
        let status = try XCTUnwrap(parsed["status"] as? String, "start/\(name)")
        XCTAssertEqual(status, wireObj["status"] as? String, "start/\(name)")
        XCTAssertTrue(validStatuses.contains(status), "start/\(name) status \(status)")
      } else {
        XCTAssertEqual(parsed["error"] as? String, wireObj["error"] as? String, "start/\(name)")
      }
    }

    // 1b. nodes_json input contract (encoded by TunnVpnBridgeState.encodeNodesJSON)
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
}
