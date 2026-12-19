import Foundation

/// Shared constants, configuration payload, and IPC message definitions
/// compiled into both the host `Runner` app and the `PacketTunnel` extension.
enum TunnVpnShared {
  static let packetTunnelSuffix = ".PacketTunnel"
  static let defaultBundleIdentifier = "sh.tunn.app"
  static let startConfigFileName = "vpn_start_config.json"
  static let lastErrorFileName = "vpn_last_error.txt"
  static let debugLogDirName = "tun-logs"
  static let debugLogEnabledFileName = "debug_log_enabled.txt"
  static let profileLocalizedDescription = "tunn.sh"
  static let tunnelServerAddress = "tunn.sh"

  /// Resolves the host bundle identifier from either the host app or the
  /// `PacketTunnel` extension.
  static var hostBundleIdentifier: String {
    hostBundleIdentifier(forBundleIdentifier: Bundle.main.bundleIdentifier)
  }

  static func hostBundleIdentifier(forBundleIdentifier bundleID: String?) -> String {
    let resolved = bundleID ?? defaultBundleIdentifier
    if resolved.hasSuffix(packetTunnelSuffix) {
      return String(resolved.dropLast(packetTunnelSuffix.count))
    }
    return resolved
  }

  /// Resolves the shared App Group identifier (`group.<hostBundleID>`).
  static var appGroupID: String {
    appGroupID(forBundleIdentifier: Bundle.main.bundleIdentifier)
  }

  static func appGroupID(forBundleIdentifier bundleID: String?) -> String {
    "group.\(hostBundleIdentifier(forBundleIdentifier: bundleID))"
  }

  /// Resolves the `PacketTunnel` extension bundle identifier (`<hostBundleID>.PacketTunnel`).
  static var providerBundleIdentifier: String {
    "\(hostBundleIdentifier)\(packetTunnelSuffix)"
  }

  /// Returns the URL of the shared App Group container directory, if available.
  static var appGroupContainerURL: URL? {
    FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: appGroupID)
  }

  /// Returns the URL of the start configuration JSON file in the App Group container.
  static var startConfigFileURL: URL? {
    appGroupContainerURL?.appendingPathComponent(startConfigFileName)
  }

  /// Returns the URL of the last tunnel startup/disconnect error file in the App Group container.
  static var lastErrorFileURL: URL? {
    appGroupContainerURL?.appendingPathComponent(lastErrorFileName)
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

  /// Persists whether tunnel debug logging is enabled in the App Group container.
  static func writeDebugLogEnabled(_ enabled: Bool) {
    guard let url = debugLogEnabledFileURL,
          let data = (enabled ? "true" : "false").data(using: .utf8)
    else {
      return
    }
    try? data.write(to: url, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
    try? FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
  }

  /// Reads whether tunnel debug logging is enabled from the App Group container.
  static func readDebugLogEnabled() -> Bool {
    guard let url = debugLogEnabledFileURL,
          let data = try? Data(contentsOf: url),
          let raw = String(data: data, encoding: .utf8)
    else {
      return false
    }
    return raw.trimmingCharacters(in: .whitespacesAndNewlines) == "true"
  }

  /// Appends a timestamped `[tun-ext]` diagnostic line to `tun-logs/debug.log`
  /// when debug logging is enabled.
  static func appendDebugLog(_ line: String) {
    guard readDebugLogEnabled() else {
      return
    }
    let trimmed = line.trimmingCharacters(in: .whitespacesAndNewlines)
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

    let fileURL = dirURL.appendingPathComponent("debug.log")
    let ts = debugLogTimestampFormatter.string(from: Date())
    guard let data = "\(ts) [tun-ext] \(trimmed)\n".data(using: .utf8) else {
      return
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

  /// Writes [message] as trimmed UTF-8 text to the shared App Group container
  /// with atomic write and mode `0600`.
  static func writeLastError(_ message: String) {
    let trimmed = message.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !trimmed.isEmpty,
          let url = lastErrorFileURL,
          let data = trimmed.data(using: .utf8)
    else {
      return
    }
    try? data.write(to: url, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
    try? FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
  }

  /// Reads the last tunnel error from the shared App Group container, or `nil`
  /// if missing or empty.
  static func readLastError() -> String? {
    guard let url = lastErrorFileURL,
          let data = try? Data(contentsOf: url),
          let raw = String(data: data, encoding: .utf8)
    else {
      return nil
    }
    let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
    return trimmed.isEmpty ? nil : trimmed
  }

  /// Removes any persisted last error file from the App Group container.
  static func clearLastError() {
    guard let url = lastErrorFileURL else {
      return
    }
    try? FileManager.default.removeItem(at: url)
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
    let data = try JSONEncoder().encode(config)
    try data.write(to: url, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
    try? FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
  }

  /// Reads the start configuration JSON file from the shared App Group container.
  static func readStartConfig() -> TunnVpnStartConfig? {
    guard let url = startConfigFileURL,
          let data = try? Data(contentsOf: url)
    else {
      return nil
    }
    return try? JSONDecoder().decode(TunnVpnStartConfig.self, from: data)
  }

  /// Removes any persisted start configuration file from the App Group container.
  static func removeStartConfig() {
    guard let url = startConfigFileURL else {
      return
    }
    try? FileManager.default.removeItem(at: url)
  }
}

/// Start configuration written by `Runner` and read by `PacketTunnelProvider`.
struct TunnVpnStartConfig: Codable, Equatable {
  let relay: String
  let user: String
  let keyPEM: String
  let hostKeyLine: String
  let nodesJSON: String
  let exitNode: String
  let routePolicy: String
  let upstreamDNS: String
  let rewriteHosts: [String]

  init(
    relay: String,
    user: String,
    keyPEM: String,
    hostKeyLine: String,
    nodesJSON: String,
    exitNode: String,
    routePolicy: String,
    upstreamDNS: String,
    rewriteHosts: [String] = []
  ) {
    self.relay = relay
    self.user = user
    self.keyPEM = keyPEM
    self.hostKeyLine = hostKeyLine
    self.nodesJSON = nodesJSON
    self.exitNode = exitNode
    self.routePolicy = routePolicy
    self.upstreamDNS = upstreamDNS
    self.rewriteHosts = rewriteHosts
  }

  init(from decoder: Decoder) throws {
    let container = try decoder.container(keyedBy: CodingKeys.self)
    self.relay = try container.decode(String.self, forKey: .relay)
    self.user = try container.decode(String.self, forKey: .user)
    self.keyPEM = try container.decode(String.self, forKey: .keyPEM)
    self.hostKeyLine = try container.decode(String.self, forKey: .hostKeyLine)
    self.nodesJSON = try container.decode(String.self, forKey: .nodesJSON)
    self.exitNode = try container.decode(String.self, forKey: .exitNode)
    self.routePolicy = try container.decode(String.self, forKey: .routePolicy)
    self.upstreamDNS = try container.decode(String.self, forKey: .upstreamDNS)
    self.rewriteHosts = try container.decodeIfPresent([String].self, forKey: .rewriteHosts) ?? []
  }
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
