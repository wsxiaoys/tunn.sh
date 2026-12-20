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

  var onDebugLogStateChanged: ((Bool) -> Void)?

  init(engine: TunnPacketTunnelEngine) {
    self.engine = engine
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
    let previous = tunID
    tunID = nil
    lastBoundInterfaceIndex = 0
    onDebugLogStateChanged?(debugLogEnabled)
    return previous
  }

  func resetInterfaceBinding() {
    lastBoundInterfaceIndex = 0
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

    let dict = Self.parseJSONDict(rawJSON)
    if let errMsg = dict["error"] as? String, !errMsg.isEmpty {
      return TunnVpnIpcResponse(ok: false, error: errMsg)
    }
    return TunnVpnIpcResponse(
      ok: (dict["ok"] as? Bool) ?? true,
      node: dict["node"] as? String,
      status: dict["status"] as? String,
      policy: dict["policy"] as? String
    )
  }

  static func parseJSONDict(_ raw: String) -> [String: Any] {
    guard let data = raw.data(using: .utf8),
          let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
    else {
      return [:]
    }
    return obj
  }
}
