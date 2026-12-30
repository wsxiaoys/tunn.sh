import Foundation
import Security

/// Shared constants, configuration payload, and IPC message definitions
/// compiled into both the host `Runner` app and the `PacketTunnel` extension.
enum TunnVpnShared {
  static let packetTunnelSuffix = TunnAppIdentity.packetTunnelSuffix
  static let startConfigFileName = "vpn_start_config.json"
  static let lastErrorFileName = "vpn_last_error.txt"
  static let liveStatusFileName = "vpn_live_status.json"
  static let debugLogDirName = "tun-logs"
  static let debugLogEnabledFileName = "debug_log_enabled.txt"
  static let extDebugLogFileName = "ext.log"
  static let extDebugLogRotatedFileName = "ext.1.log"
  static let extDebugLogMaxBytes: UInt64 = 256 * 1024
  static let tunnelDebugLogFileNames = [
    "debug.log",
    "debug.1.log",
    "debug.2.log",
    extDebugLogFileName,
    extDebugLogRotatedFileName,
  ]
  static let profileLocalizedDescription = "tunn.sh"
  static let tunnelServerAddress = "tunn.sh"

  /// Test seam for overriding the App Group container directory in unit tests.
  static var appGroupContainerURLResolver: () -> URL? = {
    FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: appGroupID)
  }

  /// Test seam for overriding `ext.log` rotation threshold in unit tests.
  static var extDebugLogMaxBytesForTesting: UInt64?

  static func resetTestSeamsForTesting() {
    appGroupContainerURLResolver = {
      FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: appGroupID)
    }
    extDebugLogMaxBytesForTesting = nil
  }

  /// Resolves the host bundle identifier from either the host app or the
  /// `PacketTunnel` extension.
  static var hostBundleIdentifier: String {
    TunnAppIdentity.hostBundleIdentifier
  }

  /// Resolves the shared App Group identifier (`group.<hostBundleID>`).
  static var appGroupID: String {
    TunnAppIdentity.appGroupID
  }

  /// Resolves the `PacketTunnel` extension bundle identifier (`<hostBundleID>.PacketTunnel`).
  static var providerBundleIdentifier: String {
    "\(hostBundleIdentifier)\(packetTunnelSuffix)"
  }

  /// Returns the URL of the shared App Group container directory, if available.
  static var appGroupContainerURL: URL? {
    appGroupContainerURLResolver()
  }

  /// Returns the URL of the start configuration JSON file in the App Group container.
  static var startConfigFileURL: URL? {
    appGroupContainerURL?.appendingPathComponent(startConfigFileName)
  }

  /// Returns the URL of the last tunnel startup/disconnect error file in the App Group container.
  static var lastErrorFileURL: URL? {
    appGroupContainerURL?.appendingPathComponent(lastErrorFileName)
  }

  /// Returns the URL of the live exit-status JSON file written by `PacketTunnel`.
  static var liveStatusFileURL: URL? {
    appGroupContainerURL?.appendingPathComponent(liveStatusFileName)
  }

  /// Darwin notification name posted by `PacketTunnel` after updating `liveStatusFileURL`.
  static var liveStatusNotificationName: String {
    "\(appGroupID).vpnStatusChanged"
  }

  /// Returns the URL of the shared tunnel debug log directory in the App Group container.
  static var debugLogDirURL: URL? {
    appGroupContainerURL?.appendingPathComponent(debugLogDirName, isDirectory: true)
  }

  /// Returns the URL of the persisted debug-log enabled flag file in the App Group container.
  static var debugLogEnabledFileURL: URL? {
    appGroupContainerURL?.appendingPathComponent(debugLogEnabledFileName)
  }

  private static let debugLogLock = NSLock()
  private static let debugLogTimestampFormatter: DateFormatter = {
    let formatter = DateFormatter()
    formatter.locale = Locale(identifier: "en_US_POSIX")
    formatter.dateFormat = "HH:mm:ss.SSS"
    return formatter
  }()

  private static func writeProtectedFile(_ data: Data, to url: URL) throws {
    try data.write(to: url, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
    try? FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
  }

  private static func readUTF8File(at url: URL?) -> String? {
    guard let url, let data = try? Data(contentsOf: url) else { return nil }
    return String(data: data, encoding: .utf8)
  }

  private static func readJSONFile<T: Decodable>(_ type: T.Type, at url: URL?) -> T? {
    guard let url, let data = try? Data(contentsOf: url) else { return nil }
    return try? JSONDecoder().decode(type, from: data)
  }

  private static func removeFile(at url: URL?) {
    guard let url else { return }
    try? FileManager.default.removeItem(at: url)
  }

  private static func removeDebugLogFiles(_ fileNames: [String]) {
    guard let dirURL = debugLogDirURL else { return }
    debugLogLock.lock()
    defer { debugLogLock.unlock() }
    for name in fileNames {
      try? FileManager.default.removeItem(at: dirURL.appendingPathComponent(name))
    }
  }

  /// Persists whether tunnel debug logging is enabled in the App Group container.
  static func writeDebugLogEnabled(_ enabled: Bool) {
    guard let url = debugLogEnabledFileURL else { return }
    try? writeProtectedFile(Data((enabled ? "true" : "false").utf8), to: url)
  }

  /// Reads whether tunnel debug logging is enabled from the App Group container.
  static func readDebugLogEnabled() -> Bool {
    readUTF8File(at: debugLogEnabledFileURL)?.trimmingCharacters(in: .whitespacesAndNewlines) == "true"
  }

  /// Appends a timestamped `[tun-ext]` diagnostic line to `tun-logs/ext.log`
  /// when debug logging is enabled, rotating `ext.log` -> `ext.1.log` when it
  /// exceeds `extDebugLogMaxBytes`.
  ///
  /// Uses a dedicated file separate from Go's rolling `debug.log` series so
  /// Swift extension lifecycle logs never race with Go's open file descriptor
  /// or log rotation.
  static func appendDebugLog(_ line: @autoclosure () -> String) {
    guard readDebugLogEnabled() else {
      return
    }
    let trimmed = line().trimmingCharacters(in: .whitespacesAndNewlines)
    guard !trimmed.isEmpty,
          let dirURL = debugLogDirURL
    else {
      return
    }

    debugLogLock.lock()
    defer { debugLogLock.unlock() }

    let fm = FileManager.default
    if !fm.fileExists(atPath: dirURL.path) {
      try? fm.createDirectory(
        at: dirURL,
        withIntermediateDirectories: true,
        attributes: [.posixPermissions: 0o700]
      )
    }

    let fileURL = dirURL.appendingPathComponent(extDebugLogFileName)
    let rotatedURL = dirURL.appendingPathComponent(extDebugLogRotatedFileName)
    let ts = debugLogTimestampFormatter.string(from: Date())
    guard let data = "\(ts) [tun-ext] \(trimmed)\n".data(using: .utf8) else {
      return
    }

    let maxBytes = extDebugLogMaxBytesForTesting ?? extDebugLogMaxBytes
    if fm.fileExists(atPath: fileURL.path),
       let attrs = try? fm.attributesOfItem(atPath: fileURL.path),
       let currentSize = (attrs[.size] as? NSNumber)?.uint64Value,
       currentSize > 0,
       currentSize + UInt64(data.count) > maxBytes
    {
      try? fm.removeItem(at: rotatedURL)
      try? fm.moveItem(at: fileURL, to: rotatedURL)
    }

    if !fm.fileExists(atPath: fileURL.path) {
      fm.createFile(
        atPath: fileURL.path,
        contents: data,
        attributes: [.posixPermissions: 0o600]
      )
      return
    }

    if let handle = try? FileHandle(forWritingTo: fileURL) {
      defer { try? handle.close() }
      _ = try? handle.seekToEnd()
      try? handle.write(contentsOf: data)
    }
    try? fm.setAttributes([.posixPermissions: 0o600], ofItemAtPath: fileURL.path)
  }

  /// Removes only Swift's extension log files (`ext.log`, `ext.1.log`) under
  /// `debugLogLock`. Used by `PacketTunnelProvider`'s `.clearDebugLog` IPC
  /// handler alongside `tunn_debug_log_clear()`.
  static func clearExtDebugLogs() {
    removeDebugLogFiles([extDebugLogFileName, extDebugLogRotatedFileName])
  }

  /// Removes all tunnel debug log files (`debug*.log` and `ext*.log`) from
  /// `tun-logs/`.
  static func removeAllDebugLogFiles() {
    removeDebugLogFiles(tunnelDebugLogFileNames)
  }

  /// Writes [message] as trimmed UTF-8 text to the shared App Group container
  /// with atomic write and mode `0600`.
  static func writeLastError(_ message: String) {
    let trimmed = message.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !trimmed.isEmpty, let url = lastErrorFileURL else { return }
    try? writeProtectedFile(Data(trimmed.utf8), to: url)
  }

  /// Reads the last tunnel error from the shared App Group container, or `nil`
  /// if missing or empty.
  static func readLastError() -> String? {
    guard let raw = readUTF8File(at: lastErrorFileURL) else { return nil }
    let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
    return trimmed.isEmpty ? nil : trimmed
  }

  /// Removes any persisted last error file from the App Group container.
  static func clearLastError() {
    removeFile(at: lastErrorFileURL)
  }

  /// Atomically writes [liveStatus] to the shared App Group container with
  /// `completeFileProtectionUntilFirstUserAuthentication` and mode `0600`.
  static func writeLiveStatus(_ liveStatus: TunnVpnLiveStatus) {
    guard let url = liveStatusFileURL,
          let data = try? JSONEncoder().encode(liveStatus)
    else { return }
    try? writeProtectedFile(data, to: url)
  }

  /// Reads the latest live exit-status payload written by `PacketTunnel`, or `nil`
  /// if missing or unreadable.
  static func readLiveStatus() -> TunnVpnLiveStatus? {
    readJSONFile(TunnVpnLiveStatus.self, at: liveStatusFileURL)
  }

  /// Removes `vpn_live_status.json` only if its `launchID` matches [launchID].
  static func clearLiveStatus(matchingLaunchID launchID: String) {
    guard !launchID.isEmpty else { return }
    if readLiveStatus()?.launchID == launchID {
      removeLiveStatus()
    }
  }

  /// Removes any persisted live exit-status file from the App Group container.
  static func removeLiveStatus() {
    removeFile(at: liveStatusFileURL)
  }

  /// Writes [config] to the shared App Group container with
  /// `completeFileProtectionUntilFirstUserAuthentication` and mode `0600`.
  static func writeStartConfig(_ config: TunnVpnStartConfig) throws {
    guard let url = startConfigFileURL else {
      throw NSError(
        domain: "sh.tunn.vpn",
        code: 1,
        userInfo: [NSLocalizedDescriptionKey: "App Group container unavailable for \(appGroupID)"]
      )
    }
    try writeProtectedFile(try JSONEncoder().encode(config), to: url)
  }

  /// Reads the start configuration JSON file from the shared App Group container.
  static func readStartConfig() -> TunnVpnStartConfig? {
    readJSONFile(TunnVpnStartConfig.self, at: startConfigFileURL)
  }

  /// Removes any persisted start configuration file from the App Group container.
  static func removeStartConfig() {
    removeFile(at: startConfigFileURL)
  }

  /// Removes the Keychain key for `launchID` and removes `vpn_start_config.json`
  /// only if the file on disk still belongs to `launchID`. If `launchID` is
  /// empty, nothing is removed so an uninitialized extension can never clobber
  /// a newer launch's config or key.
  static func clearStartState(matchingLaunchID launchID: String) {
    guard !launchID.isEmpty else {
      return
    }
    _ = TunnVpnKeychainStore.clear(launchID: launchID)
    if readStartConfig()?.launchID == launchID {
      removeStartConfig()
    }
  }

  /// Removes `vpn_start_config.json` and all VPN SSH keys under
  /// `TunnVpnKeychainStore.service`. Safe to call from `Runner`'s serialized
  /// `handleStop` path because any subsequent `handleStart` uses a fresh
  /// `launchID`.
  static func clearAllStartState() {
    removeStartConfig()
    removeLiveStatus()
    _ = TunnVpnKeychainStore.clearAll()
  }
}

/// Reads and writes the VPN SSH private key PEM in the shared Keychain access
/// group (`$(AppIdentifierPrefix)$(TUNN_BUNDLE_ID).shared`) keyed by per-launch
/// `launchID`, so keys are shared between `Runner` and `PacketTunnel` without
/// ever touching disk in plaintext and without cross-launch cleanup races.
///
/// Uses `kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly` and fails closed
/// when the shared access group cannot be resolved.
enum TunnVpnKeychainStore {
  static let service = "sh.tunn.vpn"

  /// Source of the shared access-group string. Delegates to `TunnSharedKeychain`
  /// so `Runner` and all extensions share a single cached resolver.
  static var accessGroupResolver: () -> String? {
    get { TunnSharedKeychain.accessGroupResolver }
    set { TunnSharedKeychain.accessGroupResolver = newValue }
  }

  @discardableResult
  static func writeKeyPEM(_ keyPEM: String, launchID: String) -> OSStatus {
    guard let group = sharedAccessGroup() else {
      return errSecMissingEntitlement
    }
    guard !launchID.isEmpty, !keyPEM.isEmpty, let data = keyPEM.data(using: .utf8) else {
      return errSecParam
    }
    let query = itemQuery(group: group, launchID: launchID)
    let updateAttributes: [String: Any] = [
      kSecValueData as String: data,
      kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
    ]
    let updateStatus = SecItemUpdate(query as CFDictionary, updateAttributes as CFDictionary)
    if updateStatus == errSecSuccess {
      return errSecSuccess
    }
    if updateStatus != errSecItemNotFound {
      return updateStatus
    }
    var addQuery = query
    addQuery[kSecValueData as String] = data
    addQuery[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
    return SecItemAdd(addQuery as CFDictionary, nil)
  }

  static func readKeyPEM(launchID: String) -> String? {
    guard !launchID.isEmpty, let group = sharedAccessGroup() else {
      return nil
    }
    var query = itemQuery(group: group, launchID: launchID)
    query[kSecReturnData as String] = true
    query[kSecMatchLimit as String] = kSecMatchLimitOne
    var result: AnyObject?
    let status = SecItemCopyMatching(query as CFDictionary, &result)
    guard status == errSecSuccess,
          let data = result as? Data,
          let keyPEM = String(data: data, encoding: .utf8),
          !keyPEM.isEmpty
    else {
      return nil
    }
    return keyPEM
  }

  @discardableResult
  static func clear(launchID: String) -> OSStatus {
    guard let group = sharedAccessGroup() else { return errSecMissingEntitlement }
    guard !launchID.isEmpty else { return errSecParam }
    return deleteItems(group: group, launchID: launchID)
  }

  @discardableResult
  static func clearAll() -> OSStatus {
    guard let group = sharedAccessGroup() else { return errSecMissingEntitlement }
    return deleteItems(group: group)
  }

  /// Resolves the shared access group via `TunnSharedKeychain`.
  static func sharedAccessGroup() -> String? {
    TunnSharedKeychain.sharedAccessGroup()
  }

  /// Test seam: clears the cached access group so a test can re-drive resolution.
  static func resetCacheForTesting() {
    TunnSharedKeychain.resetCacheForTesting()
  }

  /// Test seam: returns the process default keychain access group iOS assigns
  /// this binary, or `nil` when it cannot be probed.
  static func defaultAccessGroupForTesting() -> String? {
    TunnSharedKeychain.defaultAccessGroupForTesting()
  }

  private static func deleteItems(group: String, launchID: String? = nil) -> OSStatus {
    let status = SecItemDelete(itemQuery(group: group, launchID: launchID) as CFDictionary)
    return status == errSecItemNotFound ? errSecSuccess : status
  }

  private static func itemQuery(group: String, launchID: String? = nil) -> [String: Any] {
    var query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccessGroup as String: group,
    ]
    if let launchID {
      query[kSecAttrAccount as String] = launchID
    }
    return query
  }
}

/// Non-secret start configuration written by `Runner` and read by
/// `PacketTunnelProvider`. The SSH private key is stored separately in
/// `TunnVpnKeychainStore` keyed by `launchID`.
struct TunnVpnStartConfig: Codable, Equatable {
  let launchID: String
  let relay: String
  let hostKeyLine: String
  let nodesJSON: String
  let exitNode: String
  let routePolicy: String
  let rewriteHosts: [String]

  init(
    launchID: String = "",
    relay: String,
    hostKeyLine: String,
    nodesJSON: String,
    exitNode: String,
    routePolicy: String,
    rewriteHosts: [String] = []
  ) {
    self.launchID = launchID
    self.relay = relay
    self.hostKeyLine = hostKeyLine
    self.nodesJSON = nodesJSON
    self.exitNode = exitNode
    self.routePolicy = routePolicy
    self.rewriteHosts = rewriteHosts
  }

  init(from decoder: Decoder) throws {
    let container = try decoder.container(keyedBy: CodingKeys.self)
    self.launchID = try container.decodeIfPresent(String.self, forKey: .launchID) ?? ""
    self.relay = try container.decode(String.self, forKey: .relay)
    self.hostKeyLine = try container.decode(String.self, forKey: .hostKeyLine)
    self.nodesJSON = try container.decode(String.self, forKey: .nodesJSON)
    self.exitNode = try container.decode(String.self, forKey: .exitNode)
    self.routePolicy = try container.decode(String.self, forKey: .routePolicy)
    self.rewriteHosts = try container.decodeIfPresent([String].self, forKey: .rewriteHosts) ?? []
  }
}

/// Latest live exit status published atomically by `PacketTunnelProvider` into
/// the shared App Group container (`vpn_live_status.json`) and signaled via
/// `TunnVpnShared.liveStatusNotificationName`.
struct TunnVpnLiveStatus: Codable, Equatable {
  let launchID: String
  let tunID: String
  let seq: UInt64
  let node: String
  let status: String
}

/// IPC command keys exchanged between `Runner` (`sendProviderMessage`) and
/// `PacketTunnelProvider` (`handleAppMessage`).
enum TunnVpnIpcCommandType: String, Codable {
  case setExit
  case setRoutePolicy
  case setRewriteHosts
  case updateNodes
  case status
  case setDebugLog
  case clearDebugLog
}

struct TunnVpnIpcRequest: Codable {
  let cmd: TunnVpnIpcCommandType
  let node: String?
  let policy: String?
  let nodesJSON: String?
  let enabled: Bool?
  let rewriteHostsJSON: String?

  init(
    cmd: TunnVpnIpcCommandType,
    node: String? = nil,
    policy: String? = nil,
    nodesJSON: String? = nil,
    enabled: Bool? = nil,
    rewriteHostsJSON: String? = nil
  ) {
    self.cmd = cmd
    self.node = node
    self.policy = policy
    self.nodesJSON = nodesJSON
    self.enabled = enabled
    self.rewriteHostsJSON = rewriteHostsJSON
  }
}

struct TunnVpnIpcResponse: Codable {
  let ok: Bool
  let node: String?
  let status: String?
  let policy: String?
  let error: String?

  init(
    ok: Bool,
    node: String? = nil,
    status: String? = nil,
    policy: String? = nil,
    error: String? = nil
  ) {
    self.ok = ok
    self.node = node
    self.status = status
    self.policy = policy
    self.error = error
  }
}
