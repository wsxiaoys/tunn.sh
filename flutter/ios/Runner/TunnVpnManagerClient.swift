import Foundation
import NetworkExtension

/// Abstraction over `NEVPNConnection` / `NETunnelProviderSession` so
/// `TunnVpnBridge` can be unit-tested without instantiating Apple's concrete
/// NetworkExtension session internals.
protocol TunnVpnManagerSession: AnyObject {
  var status: NEVPNStatus { get }
  var canSendProviderMessages: Bool { get }
  func startVPNTunnel(options: [String: NSObject]?) throws
  func stopVPNTunnel()
  func sendProviderMessage(_ messageData: Data, responseHandler: ((Data?) -> Void)?) throws
  func fetchLastDisconnectError(completionHandler: @escaping (Error?) -> Void)
}

/// Abstraction over `NETunnelProviderManager` for `TunnVpnBridge`.
protocol TunnVpnManagerHandle: AnyObject {
  var isEnabled: Bool { get set }
  var session: TunnVpnManagerSession { get }
  func matches(connection: NEVPNConnection) -> Bool
  func saveToPreferences(completionHandler: @escaping (Error?) -> Void)
  func loadFromPreferences(completionHandler: @escaping (Error?) -> Void)
}

/// Abstraction over `NETunnelProviderManager.loadAllFromPreferences` and profile creation.
protocol TunnVpnManagerStore {
  func loadManager(completion: @escaping (TunnVpnManagerHandle?, Error?) -> Void)
  func makeNewManager() -> TunnVpnManagerHandle
}

// MARK: - Production NetworkExtension adapters

final class SystemVpnManagerSession: TunnVpnManagerSession {
  private let connection: NEVPNConnection

  init(connection: NEVPNConnection) {
    self.connection = connection
  }

  var status: NEVPNStatus {
    connection.status
  }

  var canSendProviderMessages: Bool {
    connection is NETunnelProviderSession
  }

  func startVPNTunnel(options: [String: NSObject]?) throws {
    try connection.startVPNTunnel(options: options)
  }

  func stopVPNTunnel() {
    connection.stopVPNTunnel()
  }

  func sendProviderMessage(_ messageData: Data, responseHandler: ((Data?) -> Void)?) throws {
    guard let tunnelSession = connection as? NETunnelProviderSession else {
      throw NSError(
        domain: "sh.tunn.vpn",
        code: 2,
        userInfo: [NSLocalizedDescriptionKey: "PacketTunnel session is unavailable."]
      )
    }
    try tunnelSession.sendProviderMessage(messageData, responseHandler: responseHandler)
  }

  func fetchLastDisconnectError(completionHandler: @escaping (Error?) -> Void) {
    if #available(iOS 16.0, *) {
      connection.fetchLastDisconnectError(completionHandler: completionHandler)
    } else {
      completionHandler(nil)
    }
  }
}

final class SystemVpnManagerHandle: TunnVpnManagerHandle {
  private let manager: NETunnelProviderManager

  init(manager: NETunnelProviderManager) {
    self.manager = manager
  }

  var isEnabled: Bool {
    get { manager.isEnabled }
    set { manager.isEnabled = newValue }
  }

  var session: TunnVpnManagerSession {
    SystemVpnManagerSession(connection: manager.connection)
  }

  func matches(connection: NEVPNConnection) -> Bool {
    manager.connection === connection
  }

  func saveToPreferences(completionHandler: @escaping (Error?) -> Void) {
    manager.saveToPreferences(completionHandler: completionHandler)
  }

  func loadFromPreferences(completionHandler: @escaping (Error?) -> Void) {
    manager.loadFromPreferences(completionHandler: completionHandler)
  }
}

struct SystemVpnManagerStore: TunnVpnManagerStore {
  func loadManager(completion: @escaping (TunnVpnManagerHandle?, Error?) -> Void) {
    NETunnelProviderManager.loadAllFromPreferences { managers, error in
      if let error = error {
        DispatchQueue.main.async {
          completion(nil, error)
        }
        return
      }
      let expectedBundleID = TunnVpnShared.providerBundleIdentifier
      let match = managers?.first { manager in
        guard let proto = manager.protocolConfiguration as? NETunnelProviderProtocol else {
          return false
        }
        return proto.providerBundleIdentifier == expectedBundleID
      }
      DispatchQueue.main.async {
        completion(match.map(SystemVpnManagerHandle.init(manager:)), nil)
      }
    }
  }

  func makeNewManager() -> TunnVpnManagerHandle {
    let manager = NETunnelProviderManager()
    manager.localizedDescription = TunnVpnShared.profileLocalizedDescription
    let proto = NETunnelProviderProtocol()
    proto.providerBundleIdentifier = TunnVpnShared.providerBundleIdentifier
    proto.serverAddress = TunnVpnShared.tunnelServerAddress
    manager.protocolConfiguration = proto
    manager.isEnabled = true
    return SystemVpnManagerHandle(manager: manager)
  }
}
