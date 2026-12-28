import Foundation
import NetworkExtension
import Security
import XCTest

final class TunnVpnTests: XCTestCase {
  private var tempDir: URL!
  private var savedKeychainResolver: (() -> String?)!

  override func setUpWithError() throws {
    try super.setUpWithError()
    tempDir = FileManager.default.temporaryDirectory
      .appendingPathComponent("tunn-vpn-tests-\(UUID().uuidString)", isDirectory: true)
    try FileManager.default.createDirectory(at: tempDir, withIntermediateDirectories: true)
    TunnVpnShared.appGroupContainerURLResolver = { [weak self] in
      self?.tempDir
    }
    TunnVpnShared.extDebugLogMaxBytesForTesting = nil
    savedKeychainResolver = TunnVpnKeychainStore.accessGroupResolver
    TunnVpnKeychainStore.resetCacheForTesting()
  }

  override func tearDownWithError() throws {
    TunnVpnShared.resetTestSeamsForTesting()
    TunnVpnKeychainStore.accessGroupResolver = savedKeychainResolver
    TunnVpnKeychainStore.resetCacheForTesting()
    if let tempDir = tempDir {
      try? FileManager.default.removeItem(at: tempDir)
    }
    try super.tearDownWithError()
  }

  // MARK: - Bundle & App Group resolution

  func testHostBundleIdentifierStripsPacketTunnelSuffix() {
    XCTAssertEqual(
      TunnVpnShared.hostBundleIdentifier(forBundleIdentifier: "sh.tunn.app"),
      "sh.tunn.app"
    )
    XCTAssertEqual(
      TunnVpnShared.hostBundleIdentifier(forBundleIdentifier: "sh.tunn.app.PacketTunnel"),
      "sh.tunn.app"
    )
    XCTAssertEqual(
      TunnVpnShared.appGroupID(forBundleIdentifier: "sh.tunn.app.PacketTunnel"),
      "group.sh.tunn.app"
    )
  }

  // MARK: - Start config (zero secrets on disk)

  func testStartConfigWriteReadRemoveContainsNoPrivateKeyAndPreservesRewriteHosts() throws {
    let config = TunnVpnStartConfig(
      launchID: "launch-1",
      relay: "relay.tunn.sh:443",
      user: "tunn.sh",
      hostKeyLine: "relay.tunn.sh ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA",
      nodesJSON: "[{\"name\":\"mac-mini\"}]",
      exitNode: "mac-mini",
      routePolicy: "all",
      rewriteHosts: ["localhost:3000", "127.0.0.1:8080"]
    )

    try TunnVpnShared.writeStartConfig(config)
    let readBack = TunnVpnShared.readStartConfig()
    XCTAssertEqual(readBack, config)
    XCTAssertEqual(readBack?.launchID, "launch-1")
    XCTAssertEqual(readBack?.rewriteHosts, ["localhost:3000", "127.0.0.1:8080"])

    let configURL = try XCTUnwrap(TunnVpnShared.startConfigFileURL)
    let rawJSON = try String(contentsOf: configURL, encoding: .utf8)
    XCTAssertFalse(rawJSON.contains("keyPEM"))
    XCTAssertFalse(rawJSON.contains("PRIVATE KEY"))

    // Missing launchID / rewriteHosts decode cleanly to empty defaults.
    let minimalJSON = """
      {"relay":"relay.tunn.sh:443","user":"tunn.sh","hostKeyLine":"","nodesJSON":"[]","exitNode":"","routePolicy":""}
      """
    let decodedMinimal = try JSONDecoder().decode(
      TunnVpnStartConfig.self,
      from: Data(minimalJSON.utf8)
    )
    XCTAssertEqual(decodedMinimal.launchID, "")
    XCTAssertEqual(decodedMinimal.rewriteHosts, [])

    // Scoped cleanup with empty or non-matching launchID leaves config intact.
    TunnVpnShared.clearStartState(matchingLaunchID: "")
    XCTAssertEqual(TunnVpnShared.readStartConfig(), config)
    TunnVpnShared.clearStartState(matchingLaunchID: "launch-other")
    XCTAssertEqual(TunnVpnShared.readStartConfig(), config)

    // Matching launchID removes the config.
    TunnVpnShared.clearStartState(matchingLaunchID: "launch-1")
    XCTAssertNil(TunnVpnShared.readStartConfig())
    XCTAssertFalse(FileManager.default.fileExists(atPath: configURL.path))
  }

  // MARK: - Shared Keychain store for SSH private key

  func testVpnKeychainStoreUnresolvedGroupFailsClosed() {
    TunnVpnKeychainStore.accessGroupResolver = { nil }

    XCTAssertEqual(
      TunnVpnKeychainStore.writeKeyPEM(
        "-----BEGIN OPENSSH PRIVATE KEY-----\ntest\n-----END OPENSSH PRIVATE KEY-----\n",
        launchID: "launch-1"
      ),
      errSecMissingEntitlement
    )
    XCTAssertNil(TunnVpnKeychainStore.readKeyPEM(launchID: "launch-1"))
    XCTAssertEqual(TunnVpnKeychainStore.clear(launchID: "launch-1"), errSecMissingEntitlement)
    XCTAssertEqual(TunnVpnKeychainStore.clearAll(), errSecMissingEntitlement)
  }

  func testVpnKeychainStoreRejectsEmptyKeyOrLaunchID() {
    TunnVpnKeychainStore.accessGroupResolver = { "TEAM.sh.tunn.app.shared" }
    XCTAssertEqual(TunnVpnKeychainStore.writeKeyPEM("", launchID: "launch-1"), errSecParam)
    XCTAssertEqual(TunnVpnKeychainStore.writeKeyPEM("secret-key", launchID: ""), errSecParam)
    XCTAssertNil(TunnVpnKeychainStore.readKeyPEM(launchID: ""))
    XCTAssertEqual(TunnVpnKeychainStore.clear(launchID: ""), errSecParam)
  }

  func testVpnKeychainStoreScopedLaunchCleanupPreventsCrossLaunchClobber() throws {
    guard let group = TunnVpnKeychainStore.defaultAccessGroupForTesting() else {
      throw XCTSkip("no entitled keychain access group available in this environment")
    }
    TunnVpnKeychainStore.accessGroupResolver = { group }
    _ = TunnVpnKeychainStore.clearAll()
    defer { _ = TunnVpnKeychainStore.clearAll() }

    let key1 = "-----BEGIN OPENSSH PRIVATE KEY-----\nkey-one\n-----END OPENSSH PRIVATE KEY-----\n"
    let key2 = "-----BEGIN OPENSSH PRIVATE KEY-----\nkey-two\n-----END OPENSSH PRIVATE KEY-----\n"

    XCTAssertEqual(TunnVpnKeychainStore.writeKeyPEM(key1, launchID: "launch-old"), errSecSuccess)
    XCTAssertEqual(TunnVpnKeychainStore.writeKeyPEM(key2, launchID: "launch-new"), errSecSuccess)
    XCTAssertEqual(TunnVpnKeychainStore.readKeyPEM(launchID: "launch-old"), key1)
    XCTAssertEqual(TunnVpnKeychainStore.readKeyPEM(launchID: "launch-new"), key2)

    let newConfig = TunnVpnStartConfig(
      launchID: "launch-new",
      relay: "relay.tunn.sh:443",
      user: "tunn.sh",
      hostKeyLine: "",
      nodesJSON: "[]",
      exitNode: "mac-mini",
      routePolicy: "all",
      rewriteHosts: ["localhost:8080"]
    )
    try TunnVpnShared.writeStartConfig(newConfig)

    // Dying old extension cleaning up "launch-old" deletes only launch-old's
    // key and MUST NOT touch launch-new's config or key.
    TunnVpnShared.clearStartState(matchingLaunchID: "launch-old")
    XCTAssertNil(TunnVpnKeychainStore.readKeyPEM(launchID: "launch-old"))
    XCTAssertEqual(TunnVpnKeychainStore.readKeyPEM(launchID: "launch-new"), key2)
    XCTAssertEqual(TunnVpnShared.readStartConfig(), newConfig)

    // Empty launchID cleanup is a no-op.
    TunnVpnShared.clearStartState(matchingLaunchID: "")
    XCTAssertEqual(TunnVpnKeychainStore.readKeyPEM(launchID: "launch-new"), key2)
    XCTAssertEqual(TunnVpnShared.readStartConfig(), newConfig)

    // clearAllStartState removes both the JSON config and all Keychain keys.
    TunnVpnShared.clearAllStartState()
    XCTAssertNil(TunnVpnShared.readStartConfig())
    XCTAssertNil(TunnVpnKeychainStore.readKeyPEM(launchID: "launch-new"))
  }

  // MARK: - Isolated extension debug log (no race with Go debug.log)

  func testAppendDebugLogWritesOnlyToExtLogAndRotatesIndependently() throws {
    let dirURL = try XCTUnwrap(TunnVpnShared.debugLogDirURL)
    try FileManager.default.createDirectory(at: dirURL, withIntermediateDirectories: true)

    // Pre-populate Go's rolling log file; Swift writes must never touch it.
    let goLogURL = dirURL.appendingPathComponent("debug.log")
    try Data("12:00:00.000 [tun] go line\n".utf8).write(to: goLogURL)

    // Disabled by default: appendDebugLog must be a no-op.
    TunnVpnShared.appendDebugLog("ignored while disabled")
    XCTAssertFalse(
      FileManager.default.fileExists(
        atPath: dirURL.appendingPathComponent(TunnVpnShared.extDebugLogFileName).path
      )
    )

    TunnVpnShared.writeDebugLogEnabled(true)
    TunnVpnShared.extDebugLogMaxBytesForTesting = 64

    TunnVpnShared.appendDebugLog("first extension lifecycle line")
    TunnVpnShared.appendDebugLog("second extension lifecycle line that triggers rotation")

    let logs = TunnVpnShared.readDebugLogs()
    XCTAssertEqual(logs["debug.log"], "12:00:00.000 [tun] go line\n")
    XCTAssertTrue(logs[TunnVpnShared.extDebugLogRotatedFileName]?.contains("first extension lifecycle line") == true)
    XCTAssertTrue(logs[TunnVpnShared.extDebugLogFileName]?.contains("second extension lifecycle line") == true)

    // clearExtDebugLogs removes only ext*.log, leaving Go's debug.log intact.
    TunnVpnShared.clearExtDebugLogs()
    let afterExtClear = TunnVpnShared.readDebugLogs()
    XCTAssertEqual(afterExtClear["debug.log"], "12:00:00.000 [tun] go line\n")
    XCTAssertNil(afterExtClear[TunnVpnShared.extDebugLogFileName])
    XCTAssertNil(afterExtClear[TunnVpnShared.extDebugLogRotatedFileName])

    // removeAllDebugLogFiles clears both Go and Swift log files.
    TunnVpnShared.appendDebugLog("line before full clear")
    TunnVpnShared.removeAllDebugLogFiles()
    XCTAssertTrue(TunnVpnShared.readDebugLogs().isEmpty)
  }

  // MARK: - TunnVpnBridge sticky lastError reconciliation

  func testBridgeGetStateConsumesLastErrorOnceAndClearsOnReconnect() {
    let bridge = TunnVpnBridge()

    TunnVpnShared.writeLastError("exit dial timed out")
    bridge.reconcileStateForGetState(status: .disconnected, profileInstalled: true)

    // Shared file must be consumed so it cannot resurface later.
    XCTAssertNil(TunnVpnShared.readLastError())

    let disconnectedSnap = bridge.snapshot(status: .disconnected, profileInstalled: true)
    XCTAssertEqual(disconnectedSnap.status, .disconnected)
    XCTAssertEqual(disconnectedSnap.lastError, "exit dial timed out")

    // Transitioning to connecting/connected clears the stale error.
    bridge.reconcileStateForGetState(status: .connecting, profileInstalled: true)
    let connectingSnap = bridge.snapshot(status: .connecting, profileInstalled: true)
    XCTAssertEqual(connectingSnap.status, .connecting)
    XCTAssertNil(connectingSnap.lastError)

    TunnVpnShared.writeLastError("stale file error")
    bridge.reconcileStateForGetState(status: .connected, profileInstalled: true)
    XCTAssertNil(TunnVpnShared.readLastError())
    let connectedSnap = bridge.snapshot(status: .connected, profileInstalled: true)
    XCTAssertEqual(connectedSnap.status, .connected)
    XCTAssertNil(connectedSnap.lastError)
  }

  func testBridgeGetStateClearsLastErrorWhenProfileNotInstalled() {
    let bridge = TunnVpnBridge()

    TunnVpnShared.writeLastError("old error")
    bridge.reconcileStateForGetState(status: .disconnected, profileInstalled: true)
    XCTAssertEqual(
      bridge.snapshot(status: .disconnected, profileInstalled: true).lastError,
      "old error"
    )

    TunnVpnShared.writeLastError("stale error after removal")
    bridge.reconcileStateForGetState(status: .invalid, profileInstalled: false)
    XCTAssertNil(TunnVpnShared.readLastError())
    XCTAssertNil(bridge.snapshot(status: .invalid, profileInstalled: false).lastError)
  }

  // MARK: - Live status file (App Group JSON)

  func testLiveStatusWriteReadAndClearMatchingLaunchID() {
    XCTAssertNil(TunnVpnShared.readLiveStatus())

    let first = TunnVpnLiveStatus(
      launchID: "launch-1",
      tunID: "tun-1",
      seq: 1,
      node: "tokyo",
      status: "direct-wan"
    )
    TunnVpnShared.writeLiveStatus(first)
    XCTAssertEqual(TunnVpnShared.readLiveStatus(), first)

    // Mismatched launchID must not clobber a newer launch's live status file.
    TunnVpnShared.clearLiveStatus(matchingLaunchID: "launch-old")
    XCTAssertEqual(TunnVpnShared.readLiveStatus(), first)

    // Empty launchID is a no-op.
    TunnVpnShared.clearLiveStatus(matchingLaunchID: "")
    XCTAssertEqual(TunnVpnShared.readLiveStatus(), first)

    // Matching launchID removes the file.
    TunnVpnShared.clearLiveStatus(matchingLaunchID: "launch-1")
    XCTAssertNil(TunnVpnShared.readLiveStatus())
  }

  func testBridgeStateApplyLiveStatusSeqAndLaunchIDAdoption() {
    var state = TunnVpnBridgeState()

    // Initial live status is adopted.
    XCTAssertTrue(
      state.applyLiveStatus(
        TunnVpnLiveStatus(
          launchID: "launch-1",
          tunID: "tun-1",
          seq: 2,
          node: "tokyo",
          status: "direct-wan"
        )
      )
    )
    XCTAssertEqual(state.lastExitNode, "tokyo")
    XCTAssertEqual(state.lastExitStatus, "direct-wan")
    XCTAssertEqual(state.lastLiveLaunchID, "launch-1")
    XCTAssertEqual(state.lastLiveSeq, 2)

    // Stale seq (<= lastLiveSeq) for the same launchID is dropped.
    XCTAssertFalse(
      state.applyLiveStatus(
        TunnVpnLiveStatus(
          launchID: "launch-1",
          tunID: "tun-1",
          seq: 2,
          node: "tokyo",
          status: "peer-relay"
        )
      )
    )
    XCTAssertFalse(
      state.applyLiveStatus(
        TunnVpnLiveStatus(
          launchID: "launch-1",
          tunID: "tun-1",
          seq: 1,
          node: "",
          status: "idle"
        )
      )
    )
    XCTAssertEqual(state.lastExitNode, "tokyo")
    XCTAssertEqual(state.lastExitStatus, "direct-wan")

    // Higher seq for the same launchID updates state.
    XCTAssertTrue(
      state.applyLiveStatus(
        TunnVpnLiveStatus(
          launchID: "launch-1",
          tunID: "tun-1",
          seq: 3,
          node: "tokyo",
          status: "peer-relay"
        )
      )
    )
    XCTAssertEqual(state.lastExitStatus, "peer-relay")
    XCTAssertEqual(state.lastLiveSeq, 3)

    // New launchID (extension restarted) adopts seq 1 even though 1 < 3.
    XCTAssertTrue(
      state.applyLiveStatus(
        TunnVpnLiveStatus(
          launchID: "launch-2",
          tunID: "tun-2",
          seq: 1,
          node: "london",
          status: "direct"
        )
      )
    )
    XCTAssertEqual(state.lastExitNode, "london")
    XCTAssertEqual(state.lastExitStatus, "direct")
    XCTAssertEqual(state.lastLiveLaunchID, "launch-2")
    XCTAssertEqual(state.lastLiveSeq, 1)

    // Disconnected clears launchID/seq tracking so future reads start fresh.
    state.reconcile(status: .disconnected, profileInstalled: true)
    XCTAssertNil(state.lastLiveLaunchID)
    XCTAssertEqual(state.lastLiveSeq, 0)
    XCTAssertNil(state.lastExitNode)
    XCTAssertEqual(state.lastExitStatus, "")
  }

  // MARK: - System upstream DNS formatting

  func testFormatUpstreamDNSFiltersLoopAndPreservesDualStackOrder() {
    let formatted = TunnPacketTunnelController.formatUpstreamDNS([
      "198.18.0.1:53",          // TUN virtual DNS -> skip
      "198.18.0.2",             // TUN local IP -> skip
      "198.19.10.20:53",        // Fake-IP subnet -> skip
      "::ffff:198.18.0.1",      // v4-mapped TUN DNS -> skip
      "127.0.0.1:53",           // loopback -> skip
      "::1",                    // IPv6 loopback -> skip
      "0.0.0.0:53",             // unspecified -> skip
      "::",                     // unspecified -> skip
      "fe80::1%en0",            // link-local -> skip
      "169.254.1.1",            // IPv4 link-local -> skip
      "224.0.0.251:53",         // multicast -> skip
      "192.168.1.1",            // keep #1
      "2606:4700:4700::1111",   // keep #2
      "[2001:4860:4860::8888]:5353", // keep #3 with custom port
      "192.168.1.1:53",         // duplicate -> skip
      "not-an-ip",              // invalid -> skip
    ])
    XCTAssertEqual(
      formatted,
      "192.168.1.1:53,[2606:4700:4700::1111]:53,[2001:4860:4860::8888]:5353,default"
    )
    XCTAssertEqual(
      TunnPacketTunnelController.formatUpstreamDNS(["198.18.0.1", "127.0.0.1", "fe80::1"]),
      ""
    )
    XCTAssertEqual(TunnPacketTunnelController.formatUpstreamDNS([]), "")
  }
}
