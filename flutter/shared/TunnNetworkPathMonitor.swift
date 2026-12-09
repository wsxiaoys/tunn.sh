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
/// VPN tunnel up/down) by fingerprinting the satisfied path's ordered interfaces,
/// gateways, and path flags.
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
      // Skip initial snapshot; record baseline without emitting.
      lastFingerprint = fp
      return
    }
    if path.status != .satisfied {
      // Record unsatisfied so reconnecting to even the same network emits.
      lastFingerprint = "unsatisfied"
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
    let interfaces = path.availableInterfaces
      .map { "\($0.name):\(interfaceTypeName($0.type))" }
      .joined(separator: ",")
    let gateways = path.gateways
      .map { $0.debugDescription }
      .sorted()
      .joined(separator: ",")
    let flags = "exp=\(path.isExpensive ? 1 : 0),con=\(path.isConstrained ? 1 : 0)"
    return "satisfied|if=\(interfaces)|gw=\(gateways)|\(flags)"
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
