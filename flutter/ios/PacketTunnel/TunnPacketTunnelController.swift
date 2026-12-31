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
  func setUpstreamDNS(tunID: String, upstreamDNS: String) -> String
  func setDefaultInterface(tunID: String, ifIndex: UInt32) -> String
  func notifyNetworkChange(tunID: String) -> String
  func setPlatformInterfaces(json: String) -> String
  func setPlatformNAT64Prefix(prefix: String) -> String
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

/// One-shot async priming coordinator for `NWPathMonitor` on a serial work
/// queue. Advances startup on the first path callback or after `timeout`,
/// whichever happens first, without blocking the queue, and guarantees
/// `onFinish` is invoked at most once (including on explicit `cancel()`).
final class TunnPathPrimeSession<Path> {
  enum Result {
    case primed(Path)
    case timedOut
    case cancelled
  }

  private var completed = false
  private var timeoutWorkItem: DispatchWorkItem?
  private var onFinish: ((Result) -> Void)?

  init(
    queue: DispatchQueue,
    timeout: DispatchTimeInterval,
    onFinish: @escaping (Result) -> Void
  ) {
    self.onFinish = onFinish
    let item = DispatchWorkItem { [weak self] in
      self?.complete(.timedOut)
    }
    self.timeoutWorkItem = item
    queue.asyncAfter(deadline: .now() + timeout, execute: item)
  }

  /// Consumes the first path update for priming. Returns `true` if this call
  /// completed priming; returns `false` once priming has already finished so
  /// the caller can route subsequent updates to normal roam handling.
  @discardableResult
  func receivePath(_ path: Path) -> Bool {
    guard !completed else {
      return false
    }
    complete(.primed(path))
    return true
  }

  func cancel() {
    complete(.cancelled)
  }

  private func complete(_ result: Result) {
    guard !completed else {
      return
    }
    completed = true
    timeoutWorkItem?.cancel()
    timeoutWorkItem = nil
    let handler = onFinish
    onFinish = nil
    handler?(result)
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

  enum PhysicalInterfaceKind: Equatable {
    case wifi
    case wiredEthernet
    case cellular
    case loopback
    case other
  }

  struct PathInterfaceCandidate: Equatable {
    let name: String
    let kind: PhysicalInterfaceKind
  }

  struct InterfaceAddressEntry: Equatable {
    let name: String
    let address: String
  }

  struct PlatformInterfaceSnapshot: Equatable {
    let name: String
    let addrs: [String]
    let isDefault: Bool
    let isUp: Bool
    let isLoopback: Bool
    let isPointToPoint: Bool
  }

  enum PlatformInterfacesSyncResult: Equatable {
    case unchanged
    case updated(hasIPv4: Bool, needsNAT64Probe: Bool)
  }

  enum NetworkPathAction: Equatable, CustomStringConvertible {
    case none
    case boundInterfaceChanged(UInt32)
    case notifiedNetworkChange

    var description: String {
      switch self {
      case .none:
        return "none"
      case .boundInterfaceChanged(let ifIndex):
        return "bound(\(ifIndex))"
      case .notifiedNetworkChange:
        return "notifyNetworkChange"
      }
    }
  }

  private let engine: TunnPacketTunnelEngine

  private(set) var tunID: String?
  private(set) var lastBoundInterfaceIndex: UInt32 = 0
  private(set) var lastLinkSignature: String?
  private var lastSatisfiedLinkSignature: String?
  private(set) var lostConnectivitySinceLastActive: Bool = false
  private(set) var debugLogEnabled: Bool = false
  private(set) var startGeneration: UInt64 = 0
  private(set) var lastPlatformInterfacesJSON: String?
  private(set) var lastPlatformHasIPv4: Bool?

  var onDebugLogStateChanged: ((Bool) -> Void)?
  var onRegisterLiveStatusCallback: (() -> Void)?
  var onClearLiveStatusCallback: (() -> Void)?
  var onBeforePlatformInterfacesMutate: (() -> Void)?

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
    initialInterfaceIndex: UInt32? = nil,
    initialLinkSignature: String? = nil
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
    activateTunnel(
      id: id,
      initialInterfaceIndex: initialInterfaceIndex,
      initialLinkSignature: initialLinkSignature
    )
    return response
  }

  /// Records the active tunnel ID, initial bound physical interface index, and
  /// optional primed link signature baseline without re-invoking
  /// `setDefaultInterface` or `notifyNetworkChange` (already bound inside
  /// `tunsession.Start` via `initial_if_index`), preventing a redundant FFI
  /// reset on `NWPathMonitor`'s startup events.
  func activateTunnel(
    id: String,
    initialInterfaceIndex: UInt32?,
    initialLinkSignature: String? = nil
  ) {
    let boundIndex = initialInterfaceIndex ?? 0
    let normalizedSig: String?
    if boundIndex > 0,
       let raw = initialLinkSignature?.trimmingCharacters(in: .whitespacesAndNewlines),
       !raw.isEmpty
    {
      normalizedSig = raw
    } else {
      normalizedSig = nil
    }
    tunID = id
    lastBoundInterfaceIndex = boundIndex
    lastLinkSignature = normalizedSig
    lastSatisfiedLinkSignature = normalizedSig
    lostConnectivitySinceLastActive = false
    onDebugLogStateChanged?(debugLogEnabled)
  }

  @discardableResult
  func deactivateTunnel() -> String? {
    startGeneration &+= 1
    let previous = tunID
    tunID = nil
    lastBoundInterfaceIndex = 0
    lastLinkSignature = nil
    lastSatisfiedLinkSignature = nil
    lostConnectivitySinceLastActive = false
    clearPlatformNetworkState()
    onDebugLogStateChanged?(debugLogEnabled)
    return previous
  }

  /// Pushes the active physical interface snapshot to Go's `netiface` via
  /// `tunn_netiface_set` whenever it changes, and clears any stale platform
  /// NAT64 prefix on change. Duplicate snapshots are deduplicated so benign
  /// `NWPath` refreshes do not cancel in-flight NAT64 probes or wipe cached
  /// prefixes.
  @discardableResult
  func syncPlatformInterfaces(
    _ interfaces: [PlatformInterfaceSnapshot]
  ) -> PlatformInterfacesSyncResult {
    let encoded = Self.encodePlatformInterfacesJSON(interfaces)
    if encoded.json == lastPlatformInterfacesJSON {
      return .unchanged
    }
    onBeforePlatformInterfacesMutate?()
    lastPlatformInterfacesJSON = encoded.json
    lastPlatformHasIPv4 = encoded.hasIPv4
    _ = engine.setPlatformInterfaces(json: encoded.json)
    _ = engine.setPlatformNAT64Prefix(prefix: "")
    let needsProbe = !encoded.hasIPv4 && encoded.json != "[]"
    return .updated(hasIPv4: encoded.hasIPv4, needsNAT64Probe: needsProbe)
  }

  /// Forwards a probed NAT64 CIDR prefix or RFC 7050 synthesized IPv6 address
  /// to Go when the active physical interface snapshot is still IPv6-only.
  @discardableResult
  func applyProbedNAT64Prefix(_ prefixOrSynthesizedIPv6: String) -> Bool {
    let trimmed = prefixOrSynthesizedIPv6.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !trimmed.isEmpty,
          lastPlatformHasIPv4 == false,
          let json = lastPlatformInterfacesJSON,
          json != "[]"
    else {
      return false
    }
    _ = engine.setPlatformNAT64Prefix(prefix: trimmed)
    return true
  }

  /// Clears Go's platform interface snapshot and platform NAT64 prefix back to
  /// defaults (called on tunnel stop or failed start).
  func clearPlatformNetworkState() {
    onBeforePlatformInterfacesMutate?()
    lastPlatformInterfacesJSON = nil
    lastPlatformHasIPv4 = nil
    _ = engine.setPlatformNAT64Prefix(prefix: "")
    _ = engine.setPlatformInterfaces(json: "")
  }

  /// Evaluates a physical network path update against the active tunnel's bound
  /// interface index and canonical link signature.
  ///
  /// - Unsatisfied paths (or missing physical interfaces) latch
  ///   `lostConnectivitySinceLastActive` so returning on the same interface
  ///   triggers `notifyNetworkChange`.
  /// - Interface index changes call `setDefaultInterface` ONLY (Go's
  ///   `Session.SetDefaultInterface` already invokes `NotifyNetworkChange()`
  ///   when `prev != 0 && prev != ifIndex`).
  /// - Same-interface updates call `notifyNetworkChange` only after offline
  ///   recovery or when a non-empty `linkSignature` changes; the first
  ///   non-empty signature is adopted silently as baseline.
  @discardableResult
  func handleNetworkPathUpdate(
    isSatisfied: Bool,
    ifIndex: UInt32?,
    linkSignature: String? = nil
  ) -> NetworkPathAction {
    guard let id = tunID else {
      return .none
    }
    guard isSatisfied, let ifIndex = ifIndex, ifIndex > 0 else {
      if lastBoundInterfaceIndex > 0 || lastLinkSignature != nil {
        lostConnectivitySinceLastActive = true
      }
      lastLinkSignature = nil
      return .none
    }

    let normalizedSig: String?
    if let raw = linkSignature?.trimmingCharacters(in: .whitespacesAndNewlines), !raw.isEmpty {
      normalizedSig = raw
    } else {
      normalizedSig = nil
    }

    if ifIndex != lastBoundInterfaceIndex {
      let prevIfIndex = lastBoundInterfaceIndex
      lastBoundInterfaceIndex = ifIndex
      lastLinkSignature = normalizedSig
      lastSatisfiedLinkSignature = normalizedSig
      lostConnectivitySinceLastActive = false
      // Clear stale startup OS DNS back to policy defaults ONLY on an actual
      // physical interface switch (prev != 0), BEFORE setDefaultInterface
      // triggers Go's NotifyNetworkChange() -> RefreshDirectHosts().
      if prevIfIndex != 0 {
        _ = engine.setUpstreamDNS(tunID: id, upstreamDNS: "")
      }
      _ = engine.setDefaultInterface(tunID: id, ifIndex: ifIndex)
      return .boundInterfaceChanged(ifIndex)
    }

    if lostConnectivitySinceLastActive {
      let prevSatisfiedSig = lastSatisfiedLinkSignature
      lastLinkSignature = normalizedSig
      if let nextSig = normalizedSig {
        lastSatisfiedLinkSignature = nextSig
      }
      lostConnectivitySinceLastActive = false
      // Brief same-network offline->online recovery preserves valid startup OS
      // resolvers; only clear when a distinct linkSignature confirms the
      // underlying network actually changed across the offline gap.
      if let prevSig = prevSatisfiedSig, let nextSig = normalizedSig, prevSig != nextSig {
        _ = engine.setUpstreamDNS(tunID: id, upstreamDNS: "")
      }
      _ = engine.notifyNetworkChange(tunID: id)
      return .notifiedNetworkChange
    }

    if let nextSig = normalizedSig {
      if let prevSig = lastLinkSignature {
        if prevSig != nextSig {
          lastLinkSignature = nextSig
          lastSatisfiedLinkSignature = nextSig
          _ = engine.setUpstreamDNS(tunID: id, upstreamDNS: "")
          _ = engine.notifyNetworkChange(tunID: id)
          return .notifiedNetworkChange
        }
      } else {
        lastLinkSignature = nextSig
        if let prevSatisfiedSig = lastSatisfiedLinkSignature, prevSatisfiedSig != nextSig {
          lastSatisfiedLinkSignature = nextSig
          _ = engine.setUpstreamDNS(tunID: id, upstreamDNS: "")
          _ = engine.notifyNetworkChange(tunID: id)
          return .notifiedNetworkChange
        }
        lastSatisfiedLinkSignature = nextSig
      }
    }

    return .none
  }

  /// Convenience wrapper over `handleNetworkPathUpdate` for callers providing
  /// only a physical interface index.
  /// Returns `true` if `setDefaultInterface` or `notifyNetworkChange` was invoked.
  @discardableResult
  func handleInterfaceChange(_ ifIndex: UInt32?) -> Bool {
    handleNetworkPathUpdate(
      isSatisfied: (ifIndex ?? 0) > 0,
      ifIndex: ifIndex,
      linkSignature: nil
    ) != .none
  }

  /// Returns `true` for virtual/tunnel/peer-to-peer interface names that must
  /// never be selected as the underlying physical interface.
  static func isIgnoredPhysicalInterfaceName(_ name: String) -> Bool {
    name.isEmpty ||
      name.hasPrefix("utun") ||
      name.hasPrefix("lo") ||
      name.hasPrefix("awdl") ||
      name.hasPrefix("llw")
  }

  /// Selects the first usable physical interface from `NWPath.availableInterfaces`
  /// strictly preserving iOS's routing-priority order (e.g. Wi-Fi Assist puts
  /// `.cellular` ahead of degraded `.wifi`; wired Ethernet ahead of `.wifi`).
  static func selectPhysicalInterface(
    from candidates: [PathInterfaceCandidate],
    resolveIfIndex: (String) -> UInt32
  ) -> (index: UInt32, name: String)? {
    for candidate in candidates {
      if candidate.kind == .loopback || isIgnoredPhysicalInterfaceName(candidate.name) {
        continue
      }
      let idx = resolveIfIndex(candidate.name)
      if idx > 0 {
        return (index: idx, name: candidate.name)
      }
    }
    return nil
  }

  /// Selects a fallback physical interface index from `getifaddrs()` address
  /// entries when `NWPathMonitor` priming timed out or is not yet satisfied.
  /// Skips ignored interfaces and non-actionable link-local/unspecified/
  /// multicast addresses (`fe80::/10`, `169.254.0.0/16`, etc.), and prefers
  /// `pdp_ip*` over `en*` when `preferCellular` is true (e.g.
  /// `defaultPath?.isExpensive == true`).
  static func selectFallbackPhysicalInterface(
    from entries: [InterfaceAddressEntry],
    preferCellular: Bool,
    resolveIfIndex: (String) -> UInt32
  ) -> (index: UInt32, name: String)? {
    var firstEn: (index: UInt32, name: String)?
    var firstCellular: (index: UInt32, name: String)?
    var firstOther: (index: UInt32, name: String)?

    for entry in entries {
      if isIgnoredPhysicalInterfaceName(entry.name) {
        continue
      }
      if isNonActionableLinkAddress(entry.address) {
        continue
      }
      let idx = resolveIfIndex(entry.name)
      guard idx > 0 else {
        continue
      }
      let match = (index: idx, name: entry.name)
      if entry.name.hasPrefix("pdp_ip") {
        if preferCellular {
          return match
        }
        if firstCellular == nil {
          firstCellular = match
        }
      } else if entry.name.hasPrefix("en") {
        if !preferCellular {
          return match
        }
        if firstEn == nil {
          firstEn = match
        }
      } else if firstOther == nil {
        firstOther = match
      }
    }

    if preferCellular {
      return firstCellular ?? firstEn ?? firstOther
    }
    return firstEn ?? firstCellular ?? firstOther
  }

  static func selectFallbackPhysicalInterfaceIndex(
    from entries: [InterfaceAddressEntry],
    preferCellular: Bool,
    resolveIfIndex: (String) -> UInt32
  ) -> UInt32? {
    selectFallbackPhysicalInterface(
      from: entries,
      preferCellular: preferCellular,
      resolveIfIndex: resolveIfIndex
    )?.index
  }

  /// Strips optional brackets, CIDR prefix length, and `%zone` scope from an
  /// address literal so IPv4/IPv6 family and loopback/benchmark checks operate
  /// on the bare IP string.
  private static func stripAddressDecorations(_ raw: String) -> String {
    var candidate = raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    if candidate.hasPrefix("["), let closeIdx = candidate.firstIndex(of: "]") {
      candidate = String(candidate[candidate.index(after: candidate.startIndex)..<closeIdx])
    }
    if let slashIdx = candidate.firstIndex(of: "/") {
      candidate = String(candidate[..<slashIdx])
    }
    if let pctIdx = candidate.firstIndex(of: "%") {
      candidate = String(candidate[..<pctIdx])
    }
    return candidate
  }

  /// Returns `true` when `raw` is a usable physical interface address (excluding
  /// link-local, loopback, unspecified, multicast, and Fake-IP `198.18.0.0/15`).
  static func isUsablePlatformAddress(_ raw: String) -> Bool {
    guard !isNonActionableLinkAddress(raw) else {
      return false
    }
    let bare = stripAddressDecorations(raw)
    guard !bare.isEmpty else {
      return false
    }
    var addr4 = in_addr()
    if bare.withCString({ inet_pton(AF_INET, $0, &addr4) }) == 1 {
      let hostOrder = UInt32(bigEndian: addr4.s_addr)
      let b0 = (hostOrder >> 24) & 0xff
      let b1 = (hostOrder >> 16) & 0xff
      // Exclude loopback 127.0.0.0/8 and RFC 2544 / Fake-IP 198.18.0.0/15.
      if b0 == 127 || (b0 == 198 && (b1 & 0xfe) == 18) {
        return false
      }
      return true
    }
    var addr6 = in6_addr()
    if bare.withCString({ inet_pton(AF_INET6, $0, &addr6) }) == 1 {
      let bytes = withUnsafeBytes(of: &addr6) { Array($0) }
      // Exclude IPv6 loopback ::1.
      let isLoopback6 = bytes[0..<15].allSatisfy { $0 == 0 } && bytes[15] == 1
      return !isLoopback6
    }
    return false
  }

  /// Returns `true` when `raw` parses as an IPv4 address or IPv4 CIDR prefix.
  static func isIPv4Address(_ raw: String) -> Bool {
    let bare = stripAddressDecorations(raw)
    guard !bare.isEmpty else {
      return false
    }
    var addr4 = in_addr()
    return bare.withCString({ inet_pton(AF_INET, $0, &addr4) }) == 1
  }

  /// Filters and deterministically encodes physical interface snapshots into
  /// the JSON array schema expected by Go's `tunn_netiface_set`, returning both
  /// the JSON string (`"[]"` when offline/empty) and whether any usable IPv4
  /// address is present.
  static func encodePlatformInterfacesJSON(
    _ interfaces: [PlatformInterfaceSnapshot]
  ) -> (json: String, hasIPv4: Bool) {
    var filtered: [PlatformInterfaceSnapshot] = []
    filtered.reserveCapacity(interfaces.count)
    var hasIPv4 = false

    for ifc in interfaces {
      if !ifc.isUp || ifc.isLoopback || isIgnoredPhysicalInterfaceName(ifc.name) {
        continue
      }
      let usableAddrs = Array(
        Set(
          ifc.addrs
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { isUsablePlatformAddress($0) }
        )
      ).sorted()
      guard !usableAddrs.isEmpty else {
        continue
      }
      if usableAddrs.contains(where: { isIPv4Address($0) }) {
        hasIPv4 = true
      }
      filtered.append(
        PlatformInterfaceSnapshot(
          name: ifc.name,
          addrs: usableAddrs,
          isDefault: ifc.isDefault,
          isUp: true,
          isLoopback: false,
          isPointToPoint: ifc.isPointToPoint
        )
      )
    }

    filtered.sort { lhs, rhs in
      if lhs.isDefault != rhs.isDefault {
        return lhs.isDefault && !rhs.isDefault
      }
      return lhs.name < rhs.name
    }

    if filtered.isEmpty {
      return ("[]", false)
    }

    let payload: [[String: Any]] = filtered.map { ifc in
      [
        "name": ifc.name,
        "addrs": ifc.addrs,
        "is_default": ifc.isDefault,
        "is_up": ifc.isUp,
        "is_loopback": ifc.isLoopback,
        "is_point_to_point": ifc.isPointToPoint,
      ]
    }
    guard let data = try? JSONSerialization.data(
            withJSONObject: payload,
            options: [.sortedKeys]
          ),
          let json = String(data: data, encoding: .utf8)
    else {
      return ("[]", false)
    }
    return (json, hasIPv4)
  }

  /// Returns `true` for link-local (`fe80::/10`, `169.254.0.0/16`),
  /// unspecified (`::`, `0.0.0.0`), multicast (`ff00::/8`), or empty literals
  /// filtered out when building a roam `linkSignature`.
  static func isNonActionableLinkAddress(_ raw: String) -> Bool {
    var candidate = raw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    if candidate.isEmpty {
      return true
    }
    // Unwrap bracketed IPv6 literal with optional :port suffix (e.g. [fe80::1%en0]:0).
    if candidate.hasPrefix("["), let closeIdx = candidate.firstIndex(of: "]") {
      let innerStart = candidate.index(after: candidate.startIndex)
      let trailingStart = candidate.index(after: closeIdx)
      let trailing = candidate[trailingStart...]
      if trailing.isEmpty ||
         (trailing.hasPrefix(":") && !trailing.dropFirst().isEmpty && trailing.dropFirst().allSatisfy(\.isNumber))
      {
        candidate = String(candidate[innerStart..<closeIdx])
      }
    }
    // Strip optional /prefix CIDR length.
    if let slashIdx = candidate.firstIndex(of: "/") {
      let prefixPart = candidate[candidate.index(after: slashIdx)...]
      if !prefixPart.isEmpty && prefixPart.allSatisfy(\.isNumber) {
        candidate = String(candidate[..<slashIdx])
      }
    }
    // Strip optional %zone scope identifier (e.g. fe80::1%en0).
    if let pctIdx = candidate.firstIndex(of: "%") {
      candidate = String(candidate[..<pctIdx])
    }
    // Strip optional IPv4 :port suffix (single colon only).
    if let firstColon = candidate.firstIndex(of: ":"),
       firstColon == candidate.lastIndex(of: ":")
    {
      let portPart = candidate[candidate.index(after: firstColon)...]
      if !portPart.isEmpty && portPart.allSatisfy(\.isNumber) {
        candidate = String(candidate[..<firstColon])
      }
    }
    if candidate.isEmpty {
      return true
    }
    if candidate == "0.0.0.0" || candidate.hasPrefix("169.254.") {
      return true
    }
    if candidate.contains(":") {
      if candidate == "::" || candidate.hasPrefix("ff") {
        return true
      }
      // RFC 4291 IPv6 link-local fe80::/10 (fe80..febf).
      if candidate.hasPrefix("fe") {
        let firstGroup = candidate.split(separator: ":", maxSplits: 1, omittingEmptySubsequences: false).first ?? ""
        if firstGroup.count == 4,
           let val = UInt16(firstGroup, radix: 16),
           (val & 0xffc0) == 0xfe80
        {
          return true
        }
      }
    }
    return false
  }

  /// Builds a canonical link signature for an active physical interface from
  /// its interface index, non-link-local IPv4/IPv6 addresses, and `NWPath`
  /// gateways. Returns `nil` when `ifIndex == 0` or neither addresses nor
  /// gateways contain an actionable literal.
  static func buildLinkSignature(
    ifIndex: UInt32,
    addresses: [String],
    gateways: [String]
  ) -> String? {
    guard ifIndex > 0 else {
      return nil
    }
    let canonicalAddrs = Array(
      Set(
        addresses
          .map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }
          .filter { !isNonActionableLinkAddress($0) }
      )
    ).sorted()
    let canonicalGateways = Array(
      Set(
        gateways
          .map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }
          .filter { !isNonActionableLinkAddress($0) }
      )
    ).sorted()
    guard !canonicalAddrs.isEmpty || !canonicalGateways.isEmpty else {
      return nil
    }
    return "\(ifIndex)|\(canonicalAddrs.joined(separator: ","))|\(canonicalGateways.joined(separator: ","))"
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
