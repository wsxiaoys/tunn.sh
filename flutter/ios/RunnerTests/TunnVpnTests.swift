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
      {"relay":"relay.tunn.sh:443","hostKeyLine":"","nodesJSON":"[]","exitNode":"","routePolicy":""}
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

  // MARK: - TUN network config & start_json payload encoding

  func testDecodeNetworkConfigAndBuildNetworkSettingsFromGoJSON() throws {
    let raw = #"{"ok":true,"mtu":4064,"local_address":"198.18.0.2","prefix_length":15,"subnet_mask":"255.254.0.0","dns_address":"198.18.0.1","excluded_ipv4_cidrs":["10.0.0.0/8","172.16.0.0/12","192.168.0.0/16","127.0.0.0/8","169.254.0.0/16"]}"#
    let cfg = try XCTUnwrap(TunnPacketTunnelController.decodeNetworkConfig(raw))
    XCTAssertEqual(cfg.mtu, 4064)
    XCTAssertEqual(cfg.localAddress, "198.18.0.2")
    XCTAssertEqual(cfg.prefixLength, 15)
    XCTAssertEqual(cfg.subnetMask, "255.254.0.0")
    XCTAssertEqual(cfg.dnsAddress, "198.18.0.1")
    XCTAssertEqual(cfg.excludedIPv4Routes, [
      .init(destinationAddress: "10.0.0.0", subnetMask: "255.0.0.0"),
      .init(destinationAddress: "172.16.0.0", subnetMask: "255.240.0.0"),
      .init(destinationAddress: "192.168.0.0", subnetMask: "255.255.0.0"),
      .init(destinationAddress: "127.0.0.0", subnetMask: "255.0.0.0"),
      .init(destinationAddress: "169.254.0.0", subnetMask: "255.255.0.0"),
    ])

    let settings = TunnPacketTunnelController.buildNetworkSettings(from: cfg)
    XCTAssertEqual(settings.tunnelRemoteAddress, "127.0.0.1")
    XCTAssertEqual(settings.mtu, NSNumber(value: Int32(4064)))
    XCTAssertEqual(settings.ipv4Settings?.addresses, ["198.18.0.2"])
    XCTAssertEqual(settings.ipv4Settings?.subnetMasks, ["255.254.0.0"])
    XCTAssertEqual(settings.ipv4Settings?.includedRoutes?.count, 1)
    XCTAssertEqual(
      settings.ipv4Settings?.excludedRoutes?.map { "\($0.destinationAddress)/\($0.destinationSubnetMask)" },
      [
        "10.0.0.0/255.0.0.0",
        "172.16.0.0/255.240.0.0",
        "192.168.0.0/255.255.0.0",
        "127.0.0.0/255.0.0.0",
        "169.254.0.0/255.255.0.0",
      ]
    )
    XCTAssertEqual(settings.dnsSettings?.servers, ["198.18.0.1"])
    XCTAssertEqual(settings.dnsSettings?.matchDomains, [""])

    // Malformed, error, non-ok, non-positive MTU, and bad CIDR payloads fail closed.
    for bad in [
      "",
      "{bad",
      #"{"error":"boom"}"#,
      #"{"ok":false,"mtu":4064,"local_address":"198.18.0.2","prefix_length":15,"subnet_mask":"255.254.0.0","dns_address":"198.18.0.1","excluded_ipv4_cidrs":[]}"#,
      #"{"ok":true,"mtu":0,"local_address":"198.18.0.2","prefix_length":15,"subnet_mask":"255.254.0.0","dns_address":"198.18.0.1","excluded_ipv4_cidrs":[]}"#,
      #"{"ok":true,"mtu":4064,"local_address":"","prefix_length":15,"subnet_mask":"255.254.0.0","dns_address":"198.18.0.1","excluded_ipv4_cidrs":[]}"#,
      #"{"ok":true,"mtu":4064,"local_address":"198.18.0.2","prefix_length":15,"subnet_mask":"255.254.0.0","dns_address":"198.18.0.1","excluded_ipv4_cidrs":["10.0.0.0/33"]}"#,
      #"{"ok":true,"mtu":4064,"local_address":"198.18.0.2","prefix_length":15,"subnet_mask":"255.254.0.0","dns_address":"198.18.0.1","excluded_ipv4_cidrs":["not-a-cidr"]}"#,
    ] {
      XCTAssertNil(TunnPacketTunnelController.decodeNetworkConfig(bad), "must fail closed for \(bad)")
    }
  }

  func testEncodeStartConfigJSONOmitsSecretsAndHandlesEmptyOrMalformedNodes() throws {
    let config = TunnVpnStartConfig(
      launchID: "launch-1",
      relay: "tunn.sh",
      hostKeyLine: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA",
      nodesJSON: #"[{"name":"tokyo","host_key":"ssh-ed25519 AAAA"}]"#,
      exitNode: "  tokyo ",
      routePolicy: "bypass:86",
      rewriteHosts: ["laptop.tunn:22879"]
    )
    let encoded = try XCTUnwrap(
      TunnPacketTunnelController.encodeStartConfigJSON(
        config: config,
        mtu: 4064,
        upstreamDNS: "192.168.1.1:53,[2606:4700:4700::1111]:53",
        initialInterfaceIndex: 7
      )
    )
    XCTAssertFalse(encoded.contains("keyPEM"))
    XCTAssertFalse(encoded.contains("PRIVATE KEY"))

    let dict = try XCTUnwrap(TunnPacketTunnelController.parseJSONDict(encoded))
    XCTAssertEqual(dict["mtu"] as? Int, 4064)
    XCTAssertEqual(dict["relay"] as? String, "tunn.sh")
    XCTAssertEqual(dict["host_key"] as? String, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA")
    XCTAssertEqual(dict["exit_node"] as? String, "tokyo")
    XCTAssertEqual(dict["route_policy"] as? String, "bypass:86")
    XCTAssertEqual(dict["upstream_dns"] as? String, "192.168.1.1:53,[2606:4700:4700::1111]:53")
    XCTAssertEqual(dict["initial_if_index"] as? Int, 7)
    XCTAssertEqual(dict["rewrite_hosts"] as? [String], ["laptop.tunn:22879"])
    let nodes = try XCTUnwrap(dict["nodes"] as? [[String: String]])
    XCTAssertEqual(nodes, [["name": "tokyo", "host_key": "ssh-ed25519 AAAA"]])

    // Empty nodesJSON defaults to [] and nil initialInterfaceIndex encodes as 0.
    let emptyNodesConfig = TunnVpnStartConfig(
      relay: "tunn.sh",
      hostKeyLine: "",
      nodesJSON: "",
      exitNode: "",
      routePolicy: "all"
    )
    let emptyEncoded = try XCTUnwrap(
      TunnPacketTunnelController.encodeStartConfigJSON(
        config: emptyNodesConfig,
        mtu: 4064,
        upstreamDNS: "",
        initialInterfaceIndex: nil
      )
    )
    let emptyDict = try XCTUnwrap(TunnPacketTunnelController.parseJSONDict(emptyEncoded))
    XCTAssertEqual((emptyDict["nodes"] as? [Any])?.count, 0)
    XCTAssertEqual(emptyDict["initial_if_index"] as? Int, 0)

    // Invalid nodesJSON fails closed.
    let badNodesConfig = TunnVpnStartConfig(
      relay: "tunn.sh",
      hostKeyLine: "",
      nodesJSON: "{not-an-array}",
      exitNode: "",
      routePolicy: "all"
    )
    XCTAssertNil(
      TunnPacketTunnelController.encodeStartConfigJSON(
        config: badNodesConfig,
        mtu: 4064,
        upstreamDNS: "",
        initialInterfaceIndex: nil
      )
    )
  }
}
