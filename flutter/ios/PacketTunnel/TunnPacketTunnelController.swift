import Darwin
import Foundation

/// Abstraction over the C FFI `tunn_tun_*` / `tunn_debug_log_*` runtime calls
/// used by `PacketTunnelProvider` so IPC message dispatch and interface-roam
/// deduplication can be unit-tested without linking NetworkExtension or utun fds.
protocol TunnPacketTunnelEngine {
  func setExit(tunID: String, nodeName: String) -> String
  func setRoutePolicy(tunID: String, policy: String) -> String
  func setRewriteHosts(tunID: String, originsJSON: String) -> String
  func updateNodes(tunID: String, nodesJSON: String) -> String
  func status(tunID: String) -> String
  func setDefaultInterface(tunID: String, ifIndex: UInt32) -> String
  func configureDebugLog(dirPath: String, enabled: Bool) -> String
  func clearDebugLog() -> String
}

/// Manages active tunnel state, IPC message dispatch (`handleAppMessage`),
/// debug log configuration, and default-interface binding deduplication for
/// `PacketTunnelProvider`. All methods are expected to be called on the
/// provider's serialized work queue.
final class TunnPacketTunnelController {
  private let engine: TunnPacketTunnelEngine

  private(set) var tunID: String?
  private(set) var lastBoundInterfaceIndex: UInt32 = 0
  private(set) var debugLogEnabled: Bool = false
  private(set) var startGeneration: UInt64 = 0

  var onDebugLogStateChanged: ((Bool) -> Void)?

  init(engine: TunnPacketTunnelEngine) {
    self.engine = engine
  }

  @discardableResult
  func beginStart() -> UInt64 {
    startGeneration &+= 1
    return startGeneration
  }

  func isStartGenerationCurrent(_ generation: UInt64) -> Bool {
    startGeneration == generation
  }

  func activateTunnel(id: String, initialInterfaceIndex: UInt32?) {
    tunID = id
    if let ifIndex = initialInterfaceIndex, ifIndex > 0 {
      lastBoundInterfaceIndex = ifIndex
      _ = engine.setDefaultInterface(tunID: id, ifIndex: ifIndex)
    } else {
      lastBoundInterfaceIndex = 0
    }
    onDebugLogStateChanged?(debugLogEnabled)
  }

  @discardableResult
  func deactivateTunnel() -> String? {
    startGeneration &+= 1
    let previous = tunID
    tunID = nil
    lastBoundInterfaceIndex = 0
    onDebugLogStateChanged?(debugLogEnabled)
    return previous
  }

  /// Updates the bound physical interface index when it changes.
  /// Returns `true` if `setDefaultInterface` was invoked on the engine.
  @discardableResult
  func handleInterfaceChange(_ ifIndex: UInt32?) -> Bool {
    guard let id = tunID, let ifIndex = ifIndex, ifIndex > 0 else {
      return false
    }
    if ifIndex == lastBoundInterfaceIndex {
      return false
    }
    lastBoundInterfaceIndex = ifIndex
    _ = engine.setDefaultInterface(tunID: id, ifIndex: ifIndex)
    return true
  }

  func configureDebugLog(enabled: Bool) {
    debugLogEnabled = enabled
    if enabled, let dirPath = TunnVpnShared.debugLogDirURL?.path, !dirPath.isEmpty {
      _ = engine.configureDebugLog(dirPath: dirPath, enabled: true)
    } else {
      _ = engine.configureDebugLog(dirPath: "", enabled: false)
    }
    onDebugLogStateChanged?(enabled)
  }

  func handleAppMessageData(_ messageData: Data) -> TunnVpnIpcResponse {
    guard let request = try? JSONDecoder().decode(TunnVpnIpcRequest.self, from: messageData) else {
      return TunnVpnIpcResponse(ok: false, error: "Invalid IPC request payload.")
    }
    switch request.cmd {
    case .setDebugLog:
      configureDebugLog(enabled: request.enabled ?? false)
      return TunnVpnIpcResponse(ok: true)
    case .clearDebugLog:
      _ = engine.clearDebugLog()
      TunnVpnShared.clearExtDebugLogs()
      return TunnVpnIpcResponse(ok: true)
    case .setExit, .setRoutePolicy, .setRewriteHosts, .updateNodes, .status:
      break
    }

    guard let id = tunID else {
      return TunnVpnIpcResponse(ok: false, error: "Tunnel engine is not running.")
    }

    let rawJSON: String
    switch request.cmd {
    case .setExit:
      rawJSON = engine.setExit(tunID: id, nodeName: request.node ?? "")
    case .setRoutePolicy:
      rawJSON = engine.setRoutePolicy(tunID: id, policy: request.policy ?? "")
    case .setRewriteHosts:
      rawJSON = engine.setRewriteHosts(tunID: id, originsJSON: request.rewriteHostsJSON ?? "[]")
    case .updateNodes:
      rawJSON = engine.updateNodes(tunID: id, nodesJSON: request.nodesJSON ?? "[]")
    case .status:
      rawJSON = engine.status(tunID: id)
    case .setDebugLog, .clearDebugLog:
      return TunnVpnIpcResponse(ok: true)
    }

    return Self.decodeEngineResponse(rawJSON)
  }

  /// Decodes a JSON response from `tunn_tun_*` FFI calls, failing closed
  /// (`ok: false`) whenever the payload is empty, malformed, not a JSON object,
  /// carries a non-empty `error`, or omits explicit `ok == true`.
  static func decodeEngineResponse(_ raw: String) -> TunnVpnIpcResponse {
    guard let dict = parseJSONDict(raw) else {
      return TunnVpnIpcResponse(
        ok: false,
        error: "Invalid JSON response from tunnel engine."
      )
    }
    if let errMsg = dict["error"] as? String, !errMsg.isEmpty {
      return TunnVpnIpcResponse(ok: false, error: errMsg)
    }
    guard let ok = dict["ok"] as? Bool, ok else {
      return TunnVpnIpcResponse(
        ok: false,
        error: "Tunnel engine did not confirm success."
      )
    }
    return TunnVpnIpcResponse(
      ok: true,
      node: dict["node"] as? String,
      status: dict["status"] as? String,
      policy: dict["policy"] as? String
    )
  }

  static func parseJSONDict(_ raw: String) -> [String: Any]? {
    let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !trimmed.isEmpty,
          let data = trimmed.data(using: .utf8),
          let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
    else {
      return nil
    }
    return obj
  }

  /// Normalizes and filters OS-reported physical DNS servers for `tunn_tun_start`.
  /// Skips the TUN interface's own virtual DNS IP (`198.18.0.1`), Fake-IP subnet
  /// (`198.18.0.0/15`), loopback, unspecified, link-local, and multicast addresses,
  /// deduplicates while preserving order, and appends `"default"` so Go's
  /// dual-stack policy defaults remain available as fallbacks across roams.
  static func formatUpstreamDNS(
    _ rawServers: [String],
    tunnelDNSIP: String = "198.18.0.1"
  ) -> String {
    let trimmedTunnelDNS = tunnelDNSIP.trimmingCharacters(in: .whitespacesAndNewlines)
    var seen = Set<String>()
    var out: [String] = []
    out.reserveCapacity(rawServers.count + 1)

    for raw in rawServers {
      guard let normalized = normalizeUpstreamDNSEntry(raw, tunnelDNSIP: trimmedTunnelDNS) else {
        continue
      }
      if seen.insert(normalized).inserted {
        out.append(normalized)
      }
    }
    if out.isEmpty {
      return ""
    }
    out.append("default")
    return out.joined(separator: ",")
  }

  private static func normalizeUpstreamDNSEntry(_ raw: String, tunnelDNSIP: String) -> String? {
    let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !trimmed.isEmpty else {
      return nil
    }

    var host = trimmed
    var port: UInt16 = 53

    if host.hasPrefix("[") {
      guard let closeIdx = host.firstIndex(of: "]") else {
        return nil
      }
      let inner = String(host[host.index(after: host.startIndex)..<closeIdx])
      let rest = String(host[host.index(after: closeIdx)...])
      if !rest.isEmpty {
        guard rest.hasPrefix(":"), let parsedPort = UInt16(rest.dropFirst()), parsedPort > 0 else {
          return nil
        }
        port = parsedPort
      }
      host = inner
    } else {
      let colonCount = host.filter { $0 == ":" }.count
      if colonCount == 1, let colonIdx = host.lastIndex(of: ":") {
        let portPart = String(host[host.index(after: colonIdx)...])
        guard let parsedPort = UInt16(portPart), parsedPort > 0 else {
          return nil
        }
        host = String(host[..<colonIdx])
        port = parsedPort
      }
    }

    if let pctIdx = host.firstIndex(of: "%") {
      host = String(host[..<pctIdx])
    }
    guard !host.isEmpty else {
      return nil
    }

    // Try IPv4 first.
    var addr4 = in_addr()
    if host.withCString({ inet_pton(AF_INET, $0, &addr4) }) == 1 {
      let bytes: (UInt8, UInt8, UInt8, UInt8) = withUnsafeBytes(of: &addr4) { rawBytes in
        (rawBytes[0], rawBytes[1], rawBytes[2], rawBytes[3])
      }
      guard isUsableUpstreamIPv4(bytes) else {
        return nil
      }
      var buf = [CChar](repeating: 0, count: Int(INET_ADDRSTRLEN))
      let formatted: String? = withUnsafePointer(to: &addr4) { ptr in
        guard inet_ntop(AF_INET, ptr, &buf, socklen_t(buf.count)) != nil else {
          return nil
        }
        return String(cString: buf)
      }
      guard let ip = formatted, !ip.isEmpty, ip != tunnelDNSIP else {
        return nil
      }
      return "\(ip):\(port)"
    }

    // Try IPv6.
    var addr6 = in6_addr()
    if host.withCString({ inet_pton(AF_INET6, $0, &addr6) }) == 1 {
      let bytes: [UInt8] = withUnsafeBytes(of: &addr6) { Array($0) }
      guard bytes.count == 16 else {
        return nil
      }
      // Unmap IPv4-mapped IPv6 (::ffff:a.b.c.d) and apply IPv4 rules.
      let isV4Mapped =
        bytes[0...9].allSatisfy { $0 == 0 } && bytes[10] == 0xff && bytes[11] == 0xff
      if isV4Mapped {
        let v4 = (bytes[12], bytes[13], bytes[14], bytes[15])
        guard isUsableUpstreamIPv4(v4) else {
          return nil
        }
        let ip = "\(v4.0).\(v4.1).\(v4.2).\(v4.3)"
        guard ip != tunnelDNSIP else {
          return nil
        }
        return "\(ip):\(port)"
      }
      guard isUsableUpstreamIPv6(bytes) else {
        return nil
      }
      var buf = [CChar](repeating: 0, count: Int(INET6_ADDRSTRLEN))
      let formatted: String? = withUnsafePointer(to: &addr6) { ptr in
        guard inet_ntop(AF_INET6, ptr, &buf, socklen_t(buf.count)) != nil else {
          return nil
        }
        return String(cString: buf)
      }
      guard let ip = formatted, !ip.isEmpty, ip != tunnelDNSIP else {
        return nil
      }
      return "[\(ip)]:\(port)"
    }

    return nil
  }

  private static func isUsableUpstreamIPv4(_ b: (UInt8, UInt8, UInt8, UInt8)) -> Bool {
    // Unspecified 0.0.0.0/8
    if b.0 == 0 {
      return false
    }
    // Loopback 127.0.0.0/8
    if b.0 == 127 {
      return false
    }
    // Link-local 169.254.0.0/16
    if b.0 == 169 && b.1 == 254 {
      return false
    }
    // TUN Fake-IP & virtual DNS range 198.18.0.0/15
    if b.0 == 198 && (b.1 & 0xfe) == 18 {
      return false
    }
    // Multicast & reserved 224.0.0.0/3
    if b.0 >= 224 {
      return false
    }
    return true
  }

  private static func isUsableUpstreamIPv6(_ b: [UInt8]) -> Bool {
    // Unspecified ::
    if b.allSatisfy({ $0 == 0 }) {
      return false
    }
    // Loopback ::1
    if b[0...14].allSatisfy({ $0 == 0 }) && b[15] == 1 {
      return false
    }
    // Link-local fe80::/10
    if b[0] == 0xfe && (b[1] & 0xc0) == 0x80 {
      return false
    }
    // Multicast ff00::/8
    if b[0] == 0xff {
      return false
    }
    return true
  }
}
