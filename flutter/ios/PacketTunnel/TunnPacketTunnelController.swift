import Darwin
import Foundation
import NetworkExtension

/// Abstraction over the C FFI `tunn_tun_*` / `tunn_debug_log_*` runtime calls
/// used by `PacketTunnelProvider` so startup ordering, network-config parsing,
/// IPC message dispatch, and interface-roam deduplication can be unit-tested
/// without linking NetworkExtension or utun fds.
protocol TunnPacketTunnelEngine {
  func networkConfig() -> String
  func startJSON(fd: Int32, keyPEM: String, configJSON: String) -> String
  func setExit(tunID: String, nodeName: String) -> String
  func setRoutePolicy(tunID: String, policy: String) -> String
  func setRewriteHosts(tunID: String, originsJSON: String) -> String
  func updateNodes(tunID: String, nodesJSON: String) -> String
  func status(tunID: String) -> String
  func setDefaultInterface(tunID: String, ifIndex: UInt32) -> String
  func configureDebugLog(dirPath: String, enabled: Bool) -> String
  func clearDebugLog() -> String
}

/// Authoritative L3 TUN parameters decoded from Go `tunn_tun_network_config()`.
struct TunnNetworkConfig: Equatable {
  struct IPv4Route: Equatable {
    let destinationAddress: String
    let subnetMask: String
  }

  let mtu: Int32
  let localAddress: String
  let prefixLength: Int
  let subnetMask: String
  let dnsAddress: String
  let excludedIPv4CIDRs: [String]
  let excludedIPv4Routes: [IPv4Route]
}

/// Unified decoded response for `tunn_tun_*` C FFI JSON replies
/// (`tunn_tun_start_json`, `set_exit`, `set_route_policy`, `status`, etc.).
struct TunnEngineResponse: Equatable {
  var ok: Bool
  var id: String? = nil
  var node: String? = nil
  var status: String? = nil
  var policy: String? = nil
  var error: String? = nil

  var ipcResponse: TunnVpnIpcResponse {
    TunnVpnIpcResponse(ok: ok, node: node, status: status, policy: policy, error: error)
  }
}

/// Manages active tunnel state, startup orchestration, IPC message dispatch
/// (`handleAppMessage`), debug log configuration, and default-interface binding
/// deduplication for `PacketTunnelProvider`. All methods are expected to be
/// called on the provider's serialized work queue.
final class TunnPacketTunnelController {
  private struct RawNetworkConfig: Decodable {
    let ok: Bool?
    let error: String?
    let mtu: Int32?
    let localAddress: String?
    let prefixLength: Int?
    let subnetMask: String?
    let dnsAddress: String?
    let excludedIpv4Cidrs: [String]?
  }

  private let engine: TunnPacketTunnelEngine

  private(set) var tunID: String?
  private(set) var lastBoundInterfaceIndex: UInt32 = 0
  private(set) var debugLogEnabled: Bool = false
  private(set) var startGeneration: UInt64 = 0

  var onDebugLogStateChanged: ((Bool) -> Void)?
  var onRegisterLiveStatusCallback: (() -> Void)?
  var onClearLiveStatusCallback: (() -> Void)?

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

  /// Queries Go's pure stateless `tunn_tun_network_config()` and decodes the
  /// authoritative iOS TUN L3 parameters (MTU, addresses, DNS, excluded routes).
  func networkConfig() -> TunnNetworkConfig? {
    Self.decodeNetworkConfig(engine.networkConfig())
  }

  /// Registers the live status callback BEFORE invoking atomic
  /// `tunn_tun_start_json` (which flushes initial exit status events before
  /// returning), decodes the reply via `decodeEngineResponse`, activates the
  /// tunnel on success, and clears the live status callback on any error.
  func startJSON(
    fd: Int32,
    keyPEM: String,
    configJSON: String,
    initialInterfaceIndex: UInt32? = nil
  ) -> TunnEngineResponse {
    onRegisterLiveStatusCallback?()
    let rawReply = engine.startJSON(fd: fd, keyPEM: keyPEM, configJSON: configJSON)
    let response = Self.decodeEngineResponse(rawReply)
    guard response.ok, let id = response.id, !id.isEmpty else {
      onClearLiveStatusCallback?()
      return response.ok
        ? TunnEngineResponse(ok: false, error: "tunn_tun_start_json returned no tunnel id.")
        : response
    }
    activateTunnel(id: id, initialInterfaceIndex: initialInterfaceIndex)
    return response
  }

  /// Records the active tunnel ID and initial bound physical interface index
  /// without re-invoking `setDefaultInterface` (already bound inside
  /// `tunsession.Start` via `initial_if_index`), preventing a redundant FFI
  /// call on `NWPathMonitor`'s first event.
  func activateTunnel(id: String, initialInterfaceIndex: UInt32?) {
    tunID = id
    lastBoundInterfaceIndex = initialInterfaceIndex ?? 0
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
    guard let id = tunID, let ifIndex = ifIndex, ifIndex > 0, ifIndex != lastBoundInterfaceIndex else {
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

    return Self.decodeEngineResponse(rawJSON).ipcResponse
  }

  /// Decodes a JSON response from `tunn_tun_*` FFI calls, failing closed
  /// (`ok: false`) whenever the payload is empty, malformed, not a JSON object,
  /// carries a non-empty `error`, or omits explicit `ok == true`.
  static func decodeEngineResponse(_ raw: String) -> TunnEngineResponse {
    guard let dict = parseJSONDict(raw) else {
      return TunnEngineResponse(ok: false, error: "Invalid JSON response from tunnel engine.")
    }
    if let errMsg = dict["error"] as? String, !errMsg.isEmpty {
      return TunnEngineResponse(ok: false, error: errMsg)
    }
    guard let ok = dict["ok"] as? Bool, ok else {
      return TunnEngineResponse(ok: false, error: "Tunnel engine did not confirm success.")
    }
    return TunnEngineResponse(
      ok: true,
      id: dict["id"] as? String,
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

  static func decodeNetworkConfig(_ raw: String) -> TunnNetworkConfig? {
    let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
    let decoder = JSONDecoder()
    decoder.keyDecodingStrategy = .convertFromSnakeCase
    guard !trimmed.isEmpty,
          let data = trimmed.data(using: .utf8),
          let decoded = try? decoder.decode(RawNetworkConfig.self, from: data),
          (decoded.error ?? "").isEmpty,
          decoded.ok == true,
          let mtu = decoded.mtu, mtu > 0,
          let localAddress = decoded.localAddress, !localAddress.isEmpty,
          let prefixLength = decoded.prefixLength, (0...32).contains(prefixLength),
          let subnetMask = decoded.subnetMask, !subnetMask.isEmpty,
          let dnsAddress = decoded.dnsAddress, !dnsAddress.isEmpty,
          let excludedCIDRs = decoded.excludedIpv4Cidrs
    else {
      return nil
    }
    var routes: [TunnNetworkConfig.IPv4Route] = []
    routes.reserveCapacity(excludedCIDRs.count)
    for cidr in excludedCIDRs {
      guard let route = parseIPv4CIDR(cidr) else { return nil }
      routes.append(route)
    }
    return TunnNetworkConfig(
      mtu: mtu,
      localAddress: localAddress,
      prefixLength: prefixLength,
      subnetMask: subnetMask,
      dnsAddress: dnsAddress,
      excludedIPv4CIDRs: excludedCIDRs,
      excludedIPv4Routes: routes
    )
  }

  static func parseIPv4CIDR(_ cidr: String) -> TunnNetworkConfig.IPv4Route? {
    let parts = cidr.split(separator: "/", omittingEmptySubsequences: false)
    guard parts.count == 2, let prefixLen = Int(parts[1]), (0...32).contains(prefixLen) else {
      return nil
    }
    let ip = String(parts[0])
    var addr = in_addr()
    guard ip.withCString({ inet_pton(AF_INET, $0, &addr) }) == 1 else {
      return nil
    }
    let mask: UInt32 = prefixLen == 0 ? 0 : (~UInt32(0) << UInt32(32 - prefixLen))
    let maskStr = "\((mask >> 24) & 0xff).\((mask >> 16) & 0xff).\((mask >> 8) & 0xff).\(mask & 0xff)"
    return TunnNetworkConfig.IPv4Route(destinationAddress: ip, subnetMask: maskStr)
  }

  /// Builds `NEPacketTunnelNetworkSettings` purely from Go's `TunnNetworkConfig`.
  /// Routing stays on `NEIPv4Route.default()` minus Go's excluded CIDRs, keeping
  /// `includeAllNetworks` disabled on `NETunnelProviderProtocol` (on iOS
  /// `NEPacketTunnelNetworkSettings.includeAllNetworks` is API_UNAVAILABLE).
  static func buildNetworkSettings(from config: TunnNetworkConfig) -> NEPacketTunnelNetworkSettings {
    let settings = NEPacketTunnelNetworkSettings(tunnelRemoteAddress: "127.0.0.1")

    let ipv4 = NEIPv4Settings(addresses: [config.localAddress], subnetMasks: [config.subnetMask])
    ipv4.includedRoutes = [NEIPv4Route.default()]
    ipv4.excludedRoutes = config.excludedIPv4Routes.map {
      NEIPv4Route(destinationAddress: $0.destinationAddress, subnetMask: $0.subnetMask)
    }
    settings.ipv4Settings = ipv4

    let dns = NEDNSSettings(servers: [config.dnsAddress])
    dns.matchDomains = [""]
    settings.dnsSettings = dns

    settings.mtu = NSNumber(value: config.mtu)
    return settings
  }

  /// Encodes the non-secret `configJSON` payload for `tunn_tun_start_json`.
  /// `keyPEM` is strictly passed as a separate FFI argument from Keychain and
  /// MUST NEVER be placed into this JSON object.
  static func encodeStartConfigJSON(
    config: TunnVpnStartConfig,
    mtu: Int32,
    upstreamDNS: String,
    initialInterfaceIndex: UInt32?
  ) -> String? {
    let nodes: [Any]
    let trimmedNodes = config.nodesJSON.trimmingCharacters(in: .whitespacesAndNewlines)
    if trimmedNodes.isEmpty {
      nodes = []
    } else if let data = trimmedNodes.data(using: .utf8),
              let parsed = try? JSONSerialization.jsonObject(with: data) as? [Any]
    {
      nodes = parsed
    } else {
      return nil
    }

    let payload: [String: Any] = [
      "mtu": Int(mtu),
      "relay": config.relay,
      "host_key": config.hostKeyLine,
      "nodes": nodes,
      "exit_node": config.exitNode.trimmingCharacters(in: .whitespacesAndNewlines),
      "route_policy": config.routePolicy,
      "upstream_dns": upstreamDNS,
      "initial_if_index": Int(initialInterfaceIndex ?? 0),
      "rewrite_hosts": config.rewriteHosts,
    ]
    guard let data = try? JSONSerialization.data(withJSONObject: payload),
          let json = String(data: data, encoding: .utf8)
    else {
      return nil
    }
    return json
  }
}
