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
    completionHandler(reloadError)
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
  var setExitReply = #"{"ok":true,"node":"london","status":"relayed"}"#
  var setRoutePolicyReply = #"{"ok":true,"policy":"bypass:86"}"#
  var setRewriteHostsReply = #"{"ok":true}"#
  var updateNodesReply = #"{"ok":true}"#
  var statusReply = #"{"ok":true,"node":"tokyo","status":"direct_wan","policy":"all"}"#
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
      user: "",
      keyPem: keyPem,
      hostKeyLine: "ssh-ed25519 AAAA",
      nodes: [BridgeVpnNode(name: "tokyo", hostKey: "ssh-ed25519 BBBB")],
      exitNode: exitNode,
      routePolicy: routePolicy,
      upstreamDns: "1.1.1.1:53",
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
    XCTAssertEqual(persisted.user, "tunn.sh")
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
          status: node.isEmpty ? "" : "relayed"
        )
        reply(try? JSONEncoder().encode(resp))
      default:
        reply(try? JSONEncoder().encode(TunnVpnIpcResponse(ok: true)))
      }
    }

    let exitSnap = try await bridge.setExit(nodeName: "london")
    XCTAssertEqual(exitSnap.exitNode, "london")
    XCTAssertEqual(exitSnap.exitStatus, "relayed")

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
    XCTAssertEqual(statusResp.status, "direct_wan")
    XCTAssertEqual(statusResp.policy, "all")

    let exitResp = controller.handleAppMessageData(
      try JSONEncoder().encode(TunnVpnIpcRequest(cmd: .setExit, node: "london"))
    )
    XCTAssertTrue(exitResp.ok)
    XCTAssertEqual(exitResp.node, "london")
    XCTAssertEqual(exitResp.status, "relayed")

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
}
