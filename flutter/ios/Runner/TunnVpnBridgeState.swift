import Foundation
import NetworkExtension

/// Pure state & reconciliation model owned by `TunnVpnBridge`.
///
/// Tracks cached exit/route metadata, sticky error consumption, and monotonic
/// command/status generation counters used to guard against overlapping async
/// `start`, `stop`, and `NEVPNStatusDidChange` callbacks.
struct TunnVpnBridgeState {
  var lastExitNode: String?
  var lastExitStatus: String = ""
  var lastRoutePolicy: String = ""
  var lastError: String?
  var stopRequested: Bool = false
  var startPending: Bool = false
  var statusGeneration: UInt64 = 0
  var commandGeneration: UInt64 = 0
  var lastLiveLaunchID: String?
  var lastLiveSeq: UInt64 = 0

  @discardableResult
  mutating func beginCommand() -> UInt64 {
    statusGeneration &+= 1
    commandGeneration &+= 1
    return commandGeneration
  }

  @discardableResult
  mutating func nextStatusGeneration() -> UInt64 {
    statusGeneration &+= 1
    return statusGeneration
  }

  /// Updates cached bridge state (`lastError`, `lastExitNode`, `lastExitStatus`,
  /// `stopRequested`) to reflect an observed `NEVPNStatus` during `getState` or
  /// status notification handling.
  ///
  /// Consumes `TunnVpnShared.readLastError()` once (clearing the shared file)
  /// when disconnected without a pending stop, and clears stale errors when the
  /// tunnel is active or no profile is installed. Does not clear `startPending`
  /// on `.disconnected`/`.disconnecting` so `getState()` polling preserves the
  /// pending-start window until a real `.NEVPNStatusDidChange` arrives.
  ///
  /// Returns `true` when the caller should query `fetchLastDisconnectError`.
  @discardableResult
  mutating func reconcile(status: NEVPNStatus, profileInstalled: Bool) -> Bool {
    guard profileInstalled else {
      stopRequested = false
      startPending = false
      lastError = nil
      lastExitNode = nil
      lastExitStatus = ""
      lastLiveLaunchID = nil
      lastLiveSeq = 0
      TunnVpnShared.clearLastError()
      return false
    }
    switch status {
    case .connected:
      stopRequested = false
      startPending = false
      lastError = nil
      TunnVpnShared.clearLastError()
      return false
    case .connecting, .reasserting:
      // Do not clear stopRequested here: a queued .connecting notification
      // from before stop() must not erase an explicit stop request
      // before the resulting .disconnected arrives.
      startPending = false
      lastError = nil
      return false
    case .disconnected, .invalid:
      lastExitNode = nil
      lastExitStatus = ""
      lastLiveLaunchID = nil
      lastLiveSeq = 0
      if stopRequested {
        stopRequested = false
        lastError = nil
        TunnVpnShared.clearLastError()
        return false
      }
      if let sharedErr = TunnVpnShared.readLastError() {
        lastError = sharedErr
        TunnVpnShared.clearLastError()
        return false
      }
      return true
    case .disconnecting:
      return false
    @unknown default:
      return false
    }
  }

  /// Reconciles cached exit/route fields from a `PacketTunnel` `.status` IPC reply.
  /// In Direct mode, an empty `node` / `status` clears any stale exit state.
  mutating func applyStatusIpcResponse(_ response: TunnVpnIpcResponse) {
    guard response.ok else { return }
    if let rawNode = response.node {
      let trimmed = rawNode.trimmingCharacters(in: .whitespacesAndNewlines)
      lastExitNode = trimmed.isEmpty ? nil : trimmed
    }
    if let status = response.status {
      lastExitStatus = status
    }
    if let policy = response.policy {
      lastRoutePolicy = policy
    }
  }

  /// Updates cached exit metadata after a successful `.setExit` IPC call.
  mutating func applySetExitResponse(_ response: TunnVpnIpcResponse, requestedNode: String) {
    let rawNode = (response.node ?? requestedNode).trimmingCharacters(in: .whitespacesAndNewlines)
    lastExitNode = rawNode.isEmpty ? nil : rawNode
    lastExitStatus = response.status ?? ""
  }

  /// Reconciles cached exit/route metadata after a failed `.setExit` IPC call.
  /// Applies a successful `.status` IPC reply when available, or falls back to
  /// clearing cached exit state to Direct mode when `fallbackClearToDirect` is
  /// true. Returns `true` only when `(lastExitNode, lastExitStatus, lastRoutePolicy)`
  /// changed.
  @discardableResult
  mutating func applySetExitFailureReconciliation(
    statusResponse: TunnVpnIpcResponse?,
    fallbackClearToDirect: Bool
  ) -> Bool {
    let prevExitNode = lastExitNode
    let prevExitStatus = lastExitStatus
    let prevRoutePolicy = lastRoutePolicy

    if let statusResponse = statusResponse, statusResponse.ok {
      applyStatusIpcResponse(statusResponse)
    } else if fallbackClearToDirect {
      lastExitNode = nil
      lastExitStatus = ""
    } else {
      return false
    }

    return lastExitNode != prevExitNode ||
      lastExitStatus != prevExitStatus ||
      lastRoutePolicy != prevRoutePolicy
  }

  /// Applies a live status payload pushed from `PacketTunnel` via the shared App
  /// Group file + Darwin notification. Drops stale reads with `seq <= lastLiveSeq`
  /// for the same `launchID`, adopts a new `launchID` (resetting seq tracking),
  /// and returns `true` only when the visible `(lastExitNode, lastExitStatus)`
  /// changed.
  @discardableResult
  mutating func applyLiveStatus(_ liveStatus: TunnVpnLiveStatus) -> Bool {
    if liveStatus.launchID == lastLiveLaunchID, liveStatus.seq <= lastLiveSeq {
      return false
    }
    lastLiveLaunchID = liveStatus.launchID
    lastLiveSeq = liveStatus.seq
    let trimmed = liveStatus.node.trimmingCharacters(in: .whitespacesAndNewlines)
    let nextNode: String? = trimmed.isEmpty ? nil : trimmed
    let nextStatus = liveStatus.status
    if nextNode == lastExitNode && nextStatus == lastExitStatus {
      return false
    }
    lastExitNode = nextNode
    lastExitStatus = nextStatus
    return true
  }

  func snapshot(status: NEVPNStatus, profileInstalled: Bool) -> BridgeVpnSnapshot {
    let exitNode: String? = (lastExitNode?.isEmpty == false) ? lastExitNode : nil
    let err: String? = (!Self.isTunnelProcessActive(status) && lastError?.isEmpty == false)
      ? lastError
      : nil
    return BridgeVpnSnapshot(
      status: Self.bridgeStatus(status),
      profileInstalled: profileInstalled,
      exitNode: exitNode,
      exitStatus: lastExitStatus,
      routePolicy: lastRoutePolicy,
      lastError: err
    )
  }

  static func isTunnelProcessActive(_ status: NEVPNStatus) -> Bool {
    status == .connected || status == .connecting || status == .reasserting
  }

  static func bridgeStatus(_ status: NEVPNStatus) -> BridgeVpnStatus {
    switch status {
    case .invalid:
      return .invalid
    case .disconnected:
      return .disconnected
    case .connecting:
      return .connecting
    case .connected:
      return .connected
    case .reasserting:
      return .reasserting
    case .disconnecting:
      return .disconnecting
    @unknown default:
      return .disconnected
    }
  }

  static func encodeNodesJSON(_ nodes: [BridgeVpnNode]) -> String {
    let payload: [[String: String]] = nodes.map { node in
      ["name": node.name, "host_key": node.hostKey]
    }
    guard let data = try? JSONSerialization.data(withJSONObject: payload),
          let str = String(data: data, encoding: .utf8)
    else {
      return "[]"
    }
    return str
  }

  static func encodeStringArrayJSON(_ array: [String]) -> String {
    guard let data = try? JSONEncoder().encode(array),
          let str = String(data: data, encoding: .utf8)
    else {
      return "[]"
    }
    return str
  }
}
