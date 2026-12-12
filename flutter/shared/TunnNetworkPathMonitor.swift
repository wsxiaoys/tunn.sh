#if os(macOS)
import FlutterMacOS
#else
import Flutter
#endif
import Foundation
import Network

/// Streams OS network path changes to Dart over `sh.tunn/network_path` using
/// `NWPathMonitor`. Unlike coarse interface-type reachability plugins, this
/// detects same-type roams (Wi-Fi AP/gateway changes, cellular tower/IP handoff,
/// VPN tunnel up/down) by fingerprinting the satisfied path's canonicalized
/// interfaces, actionable gateways, and path flags.
final class TunnNetworkPathMonitor: NSObject, FlutterStreamHandler {
  static let channelName = "sh.tunn/network_path"

  private let queue = DispatchQueue(label: "sh.tunn.network-path")
  private var channel: FlutterEventChannel?
  private var monitor: NWPathMonitor?
  private var eventSink: FlutterEventSink?
  private var lastFingerprint: String?

  #if os(macOS)
  func register(binaryMessenger: FlutterBinaryMessenger) {
    let eventChannel = FlutterEventChannel(
      name: Self.channelName,
      binaryMessenger: binaryMessenger
    )
    eventChannel.setStreamHandler(self)
    channel = eventChannel
  }
  #else
  func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnNetworkPathMonitor") else {
      return
    }
    let eventChannel = FlutterEventChannel(
      name: Self.channelName,
      binaryMessenger: registrar.messenger()
    )
    eventChannel.setStreamHandler(self)
    channel = eventChannel
  }
  #endif

  func onListen(withArguments arguments: Any?, eventSink events: @escaping FlutterEventSink) -> FlutterError? {
    stopMonitor()
    eventSink = events

    let pathMonitor = NWPathMonitor()
    pathMonitor.pathUpdateHandler = { [weak self, weak pathMonitor] path in
      guard let self, let pathMonitor, self.monitor === pathMonitor else { return }
      self.handlePathUpdate(path)
    }
    monitor = pathMonitor
    pathMonitor.start(queue: queue)
    return nil
  }

  func onCancel(withArguments arguments: Any?) -> FlutterError? {
    stopMonitor()
    eventSink = nil
    return nil
  }

  private func stopMonitor() {
    monitor?.cancel()
    monitor = nil
    queue.async { [weak self] in
      self?.lastFingerprint = nil
    }
  }

  private func handlePathUpdate(_ path: NWPath) {
    let fp = Self.fingerprint(for: path)
    if lastFingerprint == nil {
      // Skip the initial snapshot; record the baseline without emitting.
      lastFingerprint = fp
      return
    }
    if fp != lastFingerprint {
      lastFingerprint = fp
      DispatchQueue.main.async { [weak self] in
        self?.eventSink?(fp)
      }
    }
  }

  static func fingerprint(for path: NWPath) -> String {
    guard path.status == .satisfied else {
      return "unsatisfied"
    }
    let ifaceEntries = path.availableInterfaces
      .map { "\($0.name):\(interfaceTypeName($0.type))" }
    // availableInterfaces is ordered by system route preference (index 0 is
    // the active primary interface). Emit it separately as `primary=` so a
    // primary Wi-Fi <-> cellular handoff always changes the canonical
    // fingerprint even when both interfaces remain available, while benign
    // secondary-interface reordering in `if=` still canonicalizes as a set.
    let primary = ifaceEntries.first ?? ""
    let interfaces = ifaceEntries.joined(separator: ",")
    let gateways = path.gateways
      .map { $0.debugDescription }
      .joined(separator: ",")
    let flags = "exp=\(path.isExpensive ? 1 : 0),con=\(path.isConstrained ? 1 : 0)"
    return canonicalFingerprint("satisfied|primary=\(primary)|if=\(interfaces)|gw=\(gateways)|\(flags)")
  }

  /// Normalizes a raw network path fingerprint using the same canonicalization
  /// rules as Dart's `canonicalNetworkPathFingerprint`: keeps the status token
  /// first, sorts/dedupes items within each remaining token while dropping
  /// non-actionable IPv6 address literals (link-local `fe80:…`, multicast
  /// `ff…`, bare unspecified `::`), drops tokens whose items all vanish, and
  /// sorts/dedupes the remaining tokens.
  static func canonicalFingerprint(_ raw: String) -> String {
    let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
    if trimmed.isEmpty {
      return ""
    }

    let rawTokens = trimmed
      .split(separator: "|", omittingEmptySubsequences: false)
      .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
      .filter { !$0.isEmpty }
    guard let firstToken = rawTokens.first else {
      return ""
    }
    if rawTokens.count == 1 {
      return firstToken
    }

    var normalizedRest = Set<String>()
    for token in rawTokens.dropFirst() {
      if let canonicalToken = canonicalizeToken(token) {
        normalizedRest.insert(canonicalToken)
      }
    }
    if normalizedRest.isEmpty {
      return firstToken
    }
    let sortedRest = normalizedRest.sorted()
    return "\(firstToken)|\(sortedRest.joined(separator: "|"))"
  }

  private static func canonicalizeToken(_ token: String) -> String? {
    let commaParts = token
      .split(separator: ",", omittingEmptySubsequences: false)
      .map(String.init)
    let nonEmptyParts = commaParts
      .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
      .filter { !$0.isEmpty }

    let isBareKeyValueList =
      commaParts.count > 1 &&
      !nonEmptyParts.isEmpty &&
      nonEmptyParts.allSatisfy { $0.contains("=") }

    var prefix = ""
    let rawItems: [String]

    if isBareKeyValueList {
      rawItems = commaParts
    } else if let eqIndex = token.firstIndex(of: "="),
              eqIndex > token.startIndex,
              (token.firstIndex(of: ",").map { eqIndex < $0 } ?? true)
    {
      let key = token[..<eqIndex].trimmingCharacters(in: .whitespacesAndNewlines)
      if !key.isEmpty {
        prefix = "\(key)="
        let valueStart = token.index(after: eqIndex)
        rawItems = token[valueStart...]
          .split(separator: ",", omittingEmptySubsequences: false)
          .map(String.init)
      } else {
        rawItems = commaParts
      }
    } else {
      rawItems = commaParts
    }

    var keptItems = Set<String>()
    for rawItem in rawItems {
      let item = rawItem.trimmingCharacters(in: .whitespacesAndNewlines)
      if item.isEmpty || isNonActionableAddressLiteral(item) {
        continue
      }
      keptItems.insert(item)
    }
    if keptItems.isEmpty {
      return nil
    }
    let sortedItems = keptItems.sorted()
    return "\(prefix)\(sortedItems.joined(separator: ","))"
  }

  private static func isNonActionableAddressLiteral(_ item: String) -> Bool {
    var candidate = item.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    if candidate.isEmpty {
      return false
    }

    // Unwrap bracketed IPv6 literal with optional :port suffix (e.g. [fe80::1%en0]:0).
    if candidate.hasPrefix("[") {
      guard let closeBracket = candidate.firstIndex(of: "]") else {
        return false
      }
      let innerStart = candidate.index(after: candidate.startIndex)
      if closeBracket <= innerStart {
        return false
      }
      let trailingStart = candidate.index(after: closeBracket)
      let trailing = String(candidate[trailingStart...])
      if !trailing.isEmpty && !isPortSuffix(trailing) {
        return false
      }
      candidate = String(candidate[innerStart..<closeBracket])
    }

    // Strip optional CIDR prefix length (e.g. fe80::1/64).
    if let slashIndex = candidate.firstIndex(of: "/") {
      let prefixStart = candidate.index(after: slashIndex)
      let prefixLen = String(candidate[prefixStart...])
      if !isDigits(prefixLen) {
        return false
      }
      candidate = String(candidate[..<slashIndex])
    }

    // Strip optional IPv6 %zone suffix (e.g. fe80::1%en0).
    if let percentIndex = candidate.firstIndex(of: "%") {
      let zoneStart = candidate.index(after: percentIndex)
      let zone = String(candidate[zoneStart...])
      if zone.isEmpty || containsWhitespace(zone) {
        return false
      }
      candidate = String(candidate[..<percentIndex])
    }

    if candidate.isEmpty {
      return false
    }

    var hasSeparator = false
    var hasColon = false
    for scalar in candidate.unicodeScalars {
      let v = scalar.value
      let isDigit = v >= 0x30 && v <= 0x39
      let isHexLower = v >= 0x61 && v <= 0x66
      let isColon = v == 0x3A
      let isDot = v == 0x2E
      if !isDigit && !isHexLower && !isColon && !isDot {
        return false
      }
      if isColon {
        hasColon = true
        hasSeparator = true
      } else if isDot {
        hasSeparator = true
      }
    }
    if !hasSeparator || !hasColon {
      return false
    }

    if candidate == "::" {
      return true
    }
    if candidate.hasPrefix("fe80:") {
      return true
    }
    if candidate.hasPrefix("ff") {
      return true
    }
    return false
  }

  private static func isPortSuffix(_ trailing: String) -> Bool {
    guard trailing.hasPrefix(":"), trailing.count >= 2 else {
      return false
    }
    let digitsStart = trailing.index(after: trailing.startIndex)
    return isDigits(String(trailing[digitsStart...]))
  }

  private static func isDigits(_ value: String) -> Bool {
    guard !value.isEmpty else {
      return false
    }
    return value.unicodeScalars.allSatisfy { $0.value >= 0x30 && $0.value <= 0x39 }
  }

  private static func containsWhitespace(_ value: String) -> Bool {
    value.unicodeScalars.contains { v in
      v.value == 0x20 || v.value == 0x09 || v.value == 0x0A || v.value == 0x0D
    }
  }

  private static func interfaceTypeName(_ type: NWInterface.InterfaceType) -> String {
    switch type {
    case .wifi:
      return "wifi"
    case .cellular:
      return "cellular"
    case .wiredEthernet:
      return "ethernet"
    case .loopback:
      return "loopback"
    case .other:
      return "other"
    @unknown default:
      return "unknown"
    }
  }
}
