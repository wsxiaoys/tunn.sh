import Foundation

/// Shared constants, configuration payload, and IPC message definitions
/// compiled into both the host `Runner` app and the `PacketTunnel` extension.
enum TunnVpnShared {
  static let packetTunnelSuffix = ".PacketTunnel"
  static let defaultBundleIdentifier = "sh.tunn.app"
  static let startConfigFileName = "vpn_start_config.json"
  static let lastErrorFileName = "vpn_last_error.txt"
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
}

/// IPC command keys exchanged between `Runner` (`sendProviderMessage`) and
/// `PacketTunnelProvider` (`handleAppMessage`).
enum TunnVpnIpcCommandType: String, Codable {
  case setExit
  case setRoutePolicy
  case updateNodes
  case status
}

struct TunnVpnIpcRequest: Codable {
  let cmd: TunnVpnIpcCommandType
  let node: String?
  let policy: String?
  let nodesJSON: String?

  init(
    cmd: TunnVpnIpcCommandType,
    node: String? = nil,
    policy: String? = nil,
    nodesJSON: String? = nil
  ) {
    self.cmd = cmd
    self.node = node
    self.policy = policy
    self.nodesJSON = nodesJSON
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
