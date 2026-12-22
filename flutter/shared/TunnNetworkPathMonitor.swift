#if os(macOS)
import FlutterMacOS
#else
import Flutter
#endif
import Foundation
import Network

/// Streams raw OS network path snapshots to Dart over Pigeon's
/// `TunnNetworkEventApi.networkPathEvents` using `NWPathMonitor`.
///
/// Canonicalization (interface-set deduplication, link-local/multicast/
/// unspecified address stripping, and churn filtering) lives solely in Dart
/// (`network_path_fingerprint.dart`) so iOS, macOS, and Android share a single
/// source of truth.
final class TunnNetworkPathMonitor: NetworkPathEventsStreamHandler {
  private let queue = DispatchQueue(label: "sh.tunn.network-path")
  private let generationLock = NSLock()
  private var activeGeneration: UInt64 = 0
  private var channel: NetworkPathEventsEventChannel?
  private var monitor: NWPathMonitor?
  private var eventSink: PigeonEventSink<BridgeNetworkPathSnapshot>?

  #if os(macOS)
  func register(binaryMessenger: FlutterBinaryMessenger) {
    channel?.setStreamHandler(nil)
    channel = NetworkPathEventsStreamHandler.register(
      with: binaryMessenger,
      streamHandler: self
    )
  }
  #else
  func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnNetworkPathMonitor") else {
      return
    }
    channel?.setStreamHandler(nil)
    channel = NetworkPathEventsStreamHandler.register(
      with: registrar.messenger(),
      streamHandler: self
    )
  }
  #endif

  override func onListen(
    withArguments arguments: Any?,
    sink: PigeonEventSink<BridgeNetworkPathSnapshot>
  ) {
    let generation = stopMonitor()
    eventSink = sink

    let pathMonitor = NWPathMonitor()
    pathMonitor.pathUpdateHandler = { [weak self] path in
      guard let self, self.isCurrentGeneration(generation) else { return }
      self.handlePathUpdate(path, generation: generation)
    }
    monitor = pathMonitor
    pathMonitor.start(queue: queue)
  }

  override func onCancel(withArguments arguments: Any?) {
    _ = stopMonitor()
    eventSink = nil
  }

  @discardableResult
  private func stopMonitor() -> UInt64 {
    let nextGeneration = advanceGeneration()
    monitor?.cancel()
    monitor = nil
    return nextGeneration
  }

  func advanceGeneration() -> UInt64 {
    generationLock.lock()
    defer { generationLock.unlock() }
    activeGeneration &+= 1
    return activeGeneration
  }

  func isCurrentGeneration(_ generation: UInt64) -> Bool {
    generationLock.lock()
    defer { generationLock.unlock() }
    return activeGeneration == generation
  }

  private func handlePathUpdate(_ path: NWPath, generation: UInt64) {
    let raw = Self.snapshot(for: path)
    DispatchQueue.main.async { [weak self] in
      guard let self, self.isCurrentGeneration(generation) else { return }
      self.eventSink?.success(raw)
    }
  }

  static func snapshot(for path: NWPath) -> BridgeNetworkPathSnapshot {
    let interfaces = path.availableInterfaces.map {
      (name: $0.name, type: $0.type)
    }
    let gateways = path.gateways.map { $0.debugDescription }
    return makeSnapshot(
      isSatisfied: path.status == .satisfied,
      interfaces: interfaces,
      gateways: gateways,
      isExpensive: path.isExpensive,
      isConstrained: path.isConstrained
    )
  }

  static func makeSnapshot(
    isSatisfied: Bool,
    interfaces: [(name: String, type: NWInterface.InterfaceType)],
    gateways: [String],
    isExpensive: Bool,
    isConstrained: Bool
  ) -> BridgeNetworkPathSnapshot {
    guard isSatisfied else {
      return BridgeNetworkPathSnapshot(
        status: .unsatisfied,
        networkHandle: nil,
        primaryInterface: nil,
        interfaces: [],
        gateways: [],
        linkAddresses: [],
        routes: [],
        capabilities: [],
        isExpensive: nil,
        isConstrained: nil,
        interfacesSnapshot: nil
      )
    }
    let ifaceEntries = interfaces.map { "\($0.name):\(interfaceTypeName($0.type))" }
    // availableInterfaces is ordered by system route preference (index 0 is
    // the active primary interface). Emit it separately as `primaryInterface`
    // so Dart preserves primary Wi-Fi <-> cellular handoffs while canonicalizing
    // secondary interface reordering as a set.
    return BridgeNetworkPathSnapshot(
      status: .satisfied,
      networkHandle: nil,
      primaryInterface: ifaceEntries.first,
      interfaces: ifaceEntries,
      gateways: gateways,
      linkAddresses: [],
      routes: [],
      capabilities: [],
      isExpensive: isExpensive,
      isConstrained: isConstrained,
      interfacesSnapshot: nil
    )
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
