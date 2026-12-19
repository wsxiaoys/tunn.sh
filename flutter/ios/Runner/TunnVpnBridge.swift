import Flutter
import Foundation
import NetworkExtension
import Security

/// Bridges Flutter's `tunn.sh/system_vpn` MethodChannel and
/// `tunn.sh/system_vpn/events` EventChannel to iOS `NETunnelProviderManager`.
final class TunnVpnBridge: NSObject, FlutterStreamHandler {
  private static let methodChannelName = "tunn.sh/system_vpn"
  private static let eventChannelName = "tunn.sh/system_vpn/events"

  private var methodChannel: FlutterMethodChannel?
  private var eventChannel: FlutterEventChannel?
  private var eventSink: FlutterEventSink?
  private var statusObserver: NSObjectProtocol?

  private var activeManager: NETunnelProviderManager?
  private var lastExitNode: String?
  private var lastExitStatus: String = ""
  private var lastRoutePolicy: String = ""
  private var lastError: String?
  private var stopRequested: Bool = false
  private var statusGeneration: UInt64 = 0
  private var commandGeneration: UInt64 = 0

  deinit {
    stopObservingStatus()
  }

  func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnVpnBridge") else {
      return
    }
    let messenger = registrar.messenger()

    methodChannel?.setMethodCallHandler(nil)
    let mChannel = FlutterMethodChannel(
      name: Self.methodChannelName,
      binaryMessenger: messenger
    )
    mChannel.setMethodCallHandler { [weak self] call, result in
      self?.handleMethodCall(call, result: result)
    }
    methodChannel = mChannel

    eventChannel?.setStreamHandler(nil)
    let eChannel = FlutterEventChannel(
      name: Self.eventChannelName,
      binaryMessenger: messenger
    )
    eChannel.setStreamHandler(self)
    eventChannel = eChannel
  }

  // MARK: - FlutterStreamHandler

  func onListen(withArguments arguments: Any?, eventSink events: @escaping FlutterEventSink) -> FlutterError? {
    eventSink = events
    startObservingStatus()
    loadManager { [weak self] manager, _ in
      guard let self = self else { return }
      self.activeManager = manager
      self.emitCurrentState()
    }
    return nil
  }

  func onCancel(withArguments arguments: Any?) -> FlutterError? {
    stopObservingStatus()
    eventSink = nil
    return nil
  }

  // MARK: - MethodChannel dispatch

  private func handleMethodCall(_ call: FlutterMethodCall, result: @escaping FlutterResult) {
    switch call.method {
    case "getState":
      handleGetState(result: result)
    case "installProfile":
      handleInstallProfile(result: result)
    case "start":
      handleStart(arguments: call.arguments, result: result)
    case "stop":
      handleStop(result: result)
    case "updateNodes":
      handleUpdateNodes(arguments: call.arguments, result: result)
    case "setExit":
      handleSetExit(arguments: call.arguments, result: result)
    case "setRoutePolicy":
      handleSetRoutePolicy(arguments: call.arguments, result: result)
    case "configureDebugLog":
      handleConfigureDebugLog(arguments: call.arguments, result: result)
    case "clearDebugLog":
      handleClearDebugLog(result: result)
    case "setRewriteHosts":
      handleSetRewriteHosts(arguments: call.arguments, result: result)
    default:
      result(FlutterMethodNotImplemented)
    }
  }

  private func handleGetState(result: @escaping FlutterResult) {
    loadManager { [weak self] manager, _ in
      guard let self = self else { return }
      self.activeManager = manager
      guard let manager = manager else {
        self.reconcileStateForGetState(status: .invalid, profileInstalled: false)
        result(self.snapshotMap(status: .invalid, profileInstalled: false))
        return
      }
      let status = manager.connection.status
      self.reconcileStateForGetState(status: status, profileInstalled: true)
      if status == .connected, let session = manager.connection as? NETunnelProviderSession {
        self.sendIpc(
          session: session,
          request: TunnVpnIpcRequest(cmd: .status)
        ) { response in
          if let response = response, response.ok {
            self.lastExitNode = response.node ?? self.lastExitNode
            self.lastExitStatus = response.status ?? self.lastExitStatus
            self.lastRoutePolicy = response.policy ?? self.lastRoutePolicy
          }
          result(self.snapshotMap(status: status, profileInstalled: true))
        }
        return
      }
      result(self.snapshotMap(status: status, profileInstalled: true))
    }
  }

  /// Updates cached bridge state (`lastError`, `lastExitNode`, `lastExitStatus`,
  /// `stopRequested`) to reflect an observed `NEVPNStatus` during `getState` or
  /// initial event-stream attachment.
  ///
  /// Consumes `TunnVpnShared.readLastError()` once (clearing the shared file)
  /// when disconnected without a pending stop, and clears stale errors when the
  /// tunnel is active or no profile is installed.
  func reconcileStateForGetState(status: NEVPNStatus, profileInstalled: Bool) {
    guard profileInstalled else {
      stopRequested = false
      lastError = nil
      lastExitNode = nil
      lastExitStatus = ""
      TunnVpnShared.clearLastError()
      return
    }
    switch status {
    case .connected:
      stopRequested = false
      lastError = nil
      TunnVpnShared.clearLastError()
    case .connecting, .reasserting:
      lastError = nil
    case .disconnected, .invalid:
      lastExitNode = nil
      lastExitStatus = ""
      if stopRequested {
        stopRequested = false
        lastError = nil
        TunnVpnShared.clearLastError()
      } else if let sharedErr = TunnVpnShared.readLastError() {
        lastError = sharedErr
        TunnVpnShared.clearLastError()
      }
    case .disconnecting:
      break
    @unknown default:
      break
    }
  }

  private func handleInstallProfile(result: @escaping FlutterResult) {
    loadManager { [weak self] existing, loadError in
      guard let self = self else { return }
      if let loadError = loadError {
        result(
          FlutterError(
            code: "load_failed",
            message: loadError.localizedDescription,
            details: nil
          )
        )
        return
      }
      if let existing = existing {
        self.activeManager = existing
        result("already_installed")
        return
      }

      let manager = NETunnelProviderManager()
      manager.localizedDescription = TunnVpnShared.profileLocalizedDescription
      let proto = NETunnelProviderProtocol()
      proto.providerBundleIdentifier = TunnVpnShared.providerBundleIdentifier
      proto.serverAddress = TunnVpnShared.tunnelServerAddress
      manager.protocolConfiguration = proto
      manager.isEnabled = true

      manager.saveToPreferences { saveError in
        DispatchQueue.main.async {
          if let saveError = saveError as NSError? {
            if saveError.domain == NEVPNErrorDomain &&
               (saveError.code == NEVPNError.configurationReadWriteFailed.rawValue ||
                saveError.code == NEVPNError.configurationInvalid.rawValue)
            {
              result("denied")
              return
            }
            result(
              FlutterError(
                code: "save_failed",
                message: saveError.localizedDescription,
                details: nil
              )
            )
            return
          }

          // Apple requires loadFromPreferences after saveToPreferences before
          // calling startVPNTunnel().
          manager.loadFromPreferences { reloadError in
            DispatchQueue.main.async {
              if let reloadError = reloadError {
                result(
                  FlutterError(
                    code: "reload_failed",
                    message: reloadError.localizedDescription,
                    details: nil
                  )
                )
                return
              }
              self.activeManager = manager
              self.emitCurrentState()
              result("installed")
            }
          }
        }
      }
    }
  }

  private func handleStart(arguments: Any?, result: @escaping FlutterResult) {
    guard let args = arguments as? [String: Any] else {
      result(FlutterError(code: "bad_args", message: "Missing start arguments.", details: nil))
      return
    }

    let relay = (args["relay"] as? String) ?? ""
    let user = (args["user"] as? String) ?? "tunn.sh"
    let keyPEM = (args["keyPEM"] as? String) ?? ""
    let hostKeyLine = (args["hostKeyLine"] as? String) ?? ""
    let exitNode = (args["exitNode"] as? String) ?? ""
    let routePolicy = (args["routePolicy"] as? String) ?? ""
    let upstreamDNS = (args["upstreamDNS"] as? String) ?? ""
    let nodesJSON = Self.encodeNodesJSON(args["nodes"])
    let rewriteHosts = (args["rewriteHosts"] as? [String]) ?? []

    guard !keyPEM.isEmpty else {
      result(FlutterError(code: "bad_args", message: "Missing VPN SSH key.", details: nil))
      return
    }

    statusGeneration &+= 1
    commandGeneration &+= 1
    let cmdGen = commandGeneration
    stopRequested = false
    lastError = nil
    TunnVpnShared.clearLastError()

    let launchID = UUID().uuidString
    let config = TunnVpnStartConfig(
      launchID: launchID,
      relay: relay,
      user: user,
      hostKeyLine: hostKeyLine,
      nodesJSON: nodesJSON,
      exitNode: exitNode,
      routePolicy: routePolicy,
      upstreamDNS: upstreamDNS,
      rewriteHosts: rewriteHosts
    )

    loadManager { [weak self] manager, loadError in
      guard let self = self else { return }
      guard self.commandGeneration == cmdGen else {
        result(self.snapshotMap(status: manager?.connection.status ?? .invalid, profileInstalled: manager != nil))
        return
      }
      if let loadError = loadError {
        result(
          FlutterError(
            code: "load_failed",
            message: loadError.localizedDescription,
            details: nil
          )
        )
        return
      }
      guard let manager = manager else {
        result(
          FlutterError(
            code: "not_installed",
            message: "VPN profile is not installed.",
            details: nil
          )
        )
        return
      }

      let keyStatus = TunnVpnKeychainStore.writeKeyPEM(keyPEM, launchID: launchID)
      guard keyStatus == errSecSuccess else {
        TunnVpnShared.clearStartState(matchingLaunchID: launchID)
        result(
          FlutterError(
            code: "key_write_failed",
            message: "Failed to store VPN key in shared keychain (OSStatus \(keyStatus)).",
            details: nil
          )
        )
        return
      }

      do {
        try TunnVpnShared.writeStartConfig(config)
      } catch {
        TunnVpnShared.clearStartState(matchingLaunchID: launchID)
        result(
          FlutterError(
            code: "config_write_failed",
            message: error.localizedDescription,
            details: nil
          )
        )
        return
      }

      self.activeManager = manager
      self.lastExitNode = exitNode.isEmpty ? nil : exitNode
      self.lastRoutePolicy = routePolicy
      self.lastExitStatus = ""

      let startTunnel = {
        guard self.commandGeneration == cmdGen else {
          TunnVpnShared.clearStartState(matchingLaunchID: launchID)
          result(self.snapshotMap(status: manager.connection.status, profileInstalled: true))
          return
        }
        do {
          try manager.connection.startVPNTunnel(options: [
            "exitNode": exitNode as NSObject,
          ])
          result(self.snapshotMap(status: manager.connection.status, profileInstalled: true))
        } catch {
          TunnVpnShared.clearStartState(matchingLaunchID: launchID)
          result(
            FlutterError(
              code: "start_failed",
              message: error.localizedDescription,
              details: nil
            )
          )
        }
      }

      if !manager.isEnabled {
        manager.isEnabled = true
        manager.saveToPreferences { saveError in
          DispatchQueue.main.async {
            guard self.commandGeneration == cmdGen else {
              TunnVpnShared.clearStartState(matchingLaunchID: launchID)
              result(self.snapshotMap(status: manager.connection.status, profileInstalled: true))
              return
            }
            if let saveError = saveError {
              TunnVpnShared.clearStartState(matchingLaunchID: launchID)
              result(
                FlutterError(
                  code: "enable_failed",
                  message: saveError.localizedDescription,
                  details: nil
                )
              )
              return
            }
            manager.loadFromPreferences { reloadError in
              DispatchQueue.main.async {
                guard self.commandGeneration == cmdGen else {
                  TunnVpnShared.clearStartState(matchingLaunchID: launchID)
                  result(self.snapshotMap(status: manager.connection.status, profileInstalled: true))
                  return
                }
                if let reloadError = reloadError {
                  TunnVpnShared.clearStartState(matchingLaunchID: launchID)
                  result(
                    FlutterError(
                      code: "reload_failed",
                      message: reloadError.localizedDescription,
                      details: nil
                    )
                  )
                  return
                }
                startTunnel()
              }
            }
          }
        }
      } else {
        startTunnel()
      }
    }
  }

  private func handleStop(result: @escaping FlutterResult) {
    statusGeneration &+= 1
    commandGeneration &+= 1
    let cmdGen = commandGeneration
    stopRequested = true
    lastError = nil
    TunnVpnShared.clearLastError()
    TunnVpnShared.clearAllStartState()
    loadManager { [weak self] manager, _ in
      guard let self = self else { return }
      guard self.commandGeneration == cmdGen else {
        result(nil)
        return
      }
      self.activeManager = manager
      self.lastExitNode = nil
      self.lastExitStatus = ""
      let status = manager?.connection.status ?? .invalid
      if status == .disconnected || status == .invalid {
        self.stopRequested = false
      } else {
        manager?.connection.stopVPNTunnel()
      }
      result(nil)
    }
  }

  private func handleUpdateNodes(arguments: Any?, result: @escaping FlutterResult) {
    let args = arguments as? [String: Any]
    let nodesJSON = Self.encodeNodesJSON(args?["nodes"])
    withActiveSession(result: result) { [weak self] session in
      guard let self = self else { return }
      self.sendIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .updateNodes, nodesJSON: nodesJSON)
      ) { response in
        if let response = response, !response.ok {
          result(
            FlutterError(
              code: "update_nodes_failed",
              message: response.error ?? "Failed to update tunnel nodes.",
              details: nil
            )
          )
          return
        }
        result(nil)
      }
    }
  }

  private func handleSetExit(arguments: Any?, result: @escaping FlutterResult) {
    let args = arguments as? [String: Any]
    let node = (args?["node"] as? String) ?? ""
    withActiveSession(result: result) { [weak self] session in
      guard let self = self else { return }
      self.sendIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .setExit, node: node)
      ) { response in
        guard let response = response else {
          result(
            FlutterError(
              code: "set_exit_failed",
              message: "No response from PacketTunnel extension.",
              details: nil
            )
          )
          return
        }
        if !response.ok {
          result(
            FlutterError(
              code: "set_exit_failed",
              message: response.error ?? "Failed to switch exit node.",
              details: nil
            )
          )
          return
        }
        self.lastExitNode = response.node ?? (node.isEmpty ? nil : node)
        self.lastExitStatus = response.status ?? ""
        result(
          self.snapshotMap(
            status: self.activeManager?.connection.status ?? .connected,
            profileInstalled: true
          )
        )
      }
    }
  }

  private func handleSetRoutePolicy(arguments: Any?, result: @escaping FlutterResult) {
    let args = arguments as? [String: Any]
    let policy = (args?["policy"] as? String) ?? ""
    lastRoutePolicy = policy
    withActiveSession(result: result) { [weak self] session in
      guard let self = self else { return }
      self.sendIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .setRoutePolicy, policy: policy)
      ) { response in
        if let response = response, !response.ok {
          result(
            FlutterError(
              code: "set_route_policy_failed",
              message: response.error ?? "Failed to update route policy.",
              details: nil
            )
          )
          return
        }
        result(nil)
      }
    }
  }

  private func handleConfigureDebugLog(arguments: Any?, result: @escaping FlutterResult) {
    let args = arguments as? [String: Any]
    let enabled = (args?["enabled"] as? Bool) ?? false
    TunnVpnShared.writeDebugLogEnabled(enabled)
    let logDirPath = TunnVpnShared.debugLogDirURL?.path
    sendBestEffortIpc({
      // Read the latest persisted setting at dispatch time so out-of-order
      // loadManager callbacks cannot deliver a stale toggle to PacketTunnel.
      TunnVpnIpcRequest(cmd: .setDebugLog, enabled: TunnVpnShared.readDebugLogEnabled())
    }) { _ in
      result(logDirPath)
    }
  }

  private func handleClearDebugLog(result: @escaping FlutterResult) {
    sendBestEffortIpc({ TunnVpnIpcRequest(cmd: .clearDebugLog) }) { clearedByExtension in
      if !clearedByExtension {
        Self.removeTunnelDebugLogFiles()
      }
      result(true)
    }
  }

  private func handleSetRewriteHosts(arguments: Any?, result: @escaping FlutterResult) {
    let args = arguments as? [String: Any]
    let origins = (args?["origins"] as? [String]) ?? []
    let originsJSON = Self.encodeStringArrayJSON(origins)
    withActiveSession(result: result) { [weak self] session in
      guard let self = self else { return }
      self.sendIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .setRewriteHosts, rewriteHostsJSON: originsJSON)
      ) { response in
        if let response = response, !response.ok {
          result(
            FlutterError(
              code: "set_rewrite_hosts_failed",
              message: response.error ?? "Failed to update rewrite hosts.",
              details: nil
            )
          )
          return
        }
        result(nil)
      }
    }
  }

  private static func isTunnelProcessActive(_ status: NEVPNStatus) -> Bool {
    status == .connected || status == .connecting || status == .reasserting
  }

  private func sendBestEffortIpc(
    _ makeRequest: @escaping () -> TunnVpnIpcRequest,
    completion: @escaping (Bool) -> Void
  ) {
    if let manager = activeManager,
       let session = manager.connection as? NETunnelProviderSession,
       Self.isTunnelProcessActive(manager.connection.status)
    {
      sendIpc(session: session, request: makeRequest()) { response in
        completion(response?.ok == true)
      }
      return
    }
    if activeManager == nil {
      loadManager { [weak self] manager, _ in
        guard let self = self else {
          completion(false)
          return
        }
        self.activeManager = manager
        if let manager = manager,
           let session = manager.connection as? NETunnelProviderSession,
           Self.isTunnelProcessActive(manager.connection.status)
        {
          self.sendIpc(session: session, request: makeRequest()) { response in
            completion(response?.ok == true)
          }
          return
        }
        completion(false)
      }
      return
    }
    completion(false)
  }

  private static func removeTunnelDebugLogFiles() {
    TunnVpnShared.removeAllDebugLogFiles()
  }

  // MARK: - NETunnelProviderManager helpers

  private func loadManager(
    completion: @escaping (NETunnelProviderManager?, Error?) -> Void
  ) {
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
        completion(match, nil)
      }
    }
  }

  private func withActiveSession(
    result: @escaping FlutterResult,
    action: @escaping (NETunnelProviderSession) -> Void
  ) {
    if let session = activeManager?.connection as? NETunnelProviderSession,
       activeManager?.connection.status == .connected || activeManager?.connection.status == .connecting
    {
      action(session)
      return
    }
    loadManager { [weak self] manager, _ in
      guard let self = self else { return }
      self.activeManager = manager
      guard let manager = manager,
            let session = manager.connection as? NETunnelProviderSession,
            manager.connection.status == .connected || manager.connection.status == .connecting
      else {
        result(
          FlutterError(
            code: "not_running",
            message: "System VPN tunnel is not active.",
            details: nil
          )
        )
        return
      }
      action(session)
    }
  }

  private func sendIpc(
    session: NETunnelProviderSession,
    request: TunnVpnIpcRequest,
    completion: @escaping (TunnVpnIpcResponse?) -> Void
  ) {
    guard let payload = try? JSONEncoder().encode(request) else {
      completion(nil)
      return
    }
    do {
      try session.sendProviderMessage(payload) { data in
        DispatchQueue.main.async {
          guard let data = data,
                let decoded = try? JSONDecoder().decode(TunnVpnIpcResponse.self, from: data)
          else {
            completion(nil)
            return
          }
          completion(decoded)
        }
      }
    } catch {
      completion(TunnVpnIpcResponse(ok: false, error: error.localizedDescription))
    }
  }

  // MARK: - Status observation

  private func startObservingStatus() {
    stopObservingStatus()
    statusObserver = NotificationCenter.default.addObserver(
      forName: .NEVPNStatusDidChange,
      object: nil,
      queue: .main
    ) { [weak self] notification in
      guard let self = self else { return }
      if let connection = notification.object as? NEVPNConnection {
        if let active = self.activeManager?.connection, active !== connection {
          return
        }
        self.statusGeneration &+= 1
        let gen = self.statusGeneration
        if connection.status == .connecting || connection.status == .reasserting {
          // Do not clear stopRequested here: a queued .connecting notification
          // from before handleStop() must not erase an explicit stop request
          // before the resulting .disconnected arrives.
          self.lastError = nil
          self.eventSink?(
            self.snapshotMap(
              status: connection.status,
              profileInstalled: self.activeManager != nil
            )
          )
          return
        }
        if connection.status == .connected {
          self.stopRequested = false
          self.lastError = nil
          TunnVpnShared.clearLastError()
          self.eventSink?(
            self.snapshotMap(
              status: connection.status,
              profileInstalled: self.activeManager != nil
            )
          )
          return
        }
        if connection.status == .disconnected || connection.status == .invalid {
          self.lastExitNode = nil
          self.lastExitStatus = ""
          if self.stopRequested {
            self.stopRequested = false
            self.lastError = nil
            TunnVpnShared.clearLastError()
            self.eventSink?(
              self.snapshotMap(
                status: connection.status,
                profileInstalled: self.activeManager != nil
              )
            )
            return
          }
          if let sharedErr = TunnVpnShared.readLastError() {
            self.lastError = sharedErr
            TunnVpnShared.clearLastError()
            self.eventSink?(
              self.snapshotMap(
                status: connection.status,
                profileInstalled: self.activeManager != nil
              )
            )
            return
          }
          if #available(iOS 16.0, *) {
            connection.fetchLastDisconnectError { [weak self] err in
              DispatchQueue.main.async {
                guard let self = self else { return }
                guard self.statusGeneration == gen,
                      !self.stopRequested,
                      connection.status == .disconnected || connection.status == .invalid
                else {
                  return
                }
                if let err = err {
                  let desc = err.localizedDescription.trimmingCharacters(in: .whitespacesAndNewlines)
                  if !desc.isEmpty {
                    self.lastError = desc
                  }
                }
                self.eventSink?(
                  self.snapshotMap(
                    status: connection.status,
                    profileInstalled: self.activeManager != nil
                  )
                )
              }
            }
            return
          }
          self.eventSink?(
            self.snapshotMap(
              status: connection.status,
              profileInstalled: self.activeManager != nil
            )
          )
          return
        }
        self.eventSink?(
          self.snapshotMap(
            status: connection.status,
            profileInstalled: self.activeManager != nil
          )
        )
        return
      }
      self.emitCurrentState()
    }
  }

  private func stopObservingStatus() {
    if let observer = statusObserver {
      NotificationCenter.default.removeObserver(observer)
      statusObserver = nil
    }
  }

  private func emitCurrentState() {
    guard let sink = eventSink else { return }
    let profileInstalled = activeManager != nil
    let status = activeManager?.connection.status ?? .invalid
    reconcileStateForGetState(status: status, profileInstalled: profileInstalled)
    sink(snapshotMap(status: status, profileInstalled: profileInstalled))
  }

  func snapshotMap(status: NEVPNStatus, profileInstalled: Bool) -> [String: Any] {
    var map: [String: Any] = [
      "status": Self.wireStatus(status),
      "profileInstalled": profileInstalled,
      "exitStatus": lastExitStatus,
      "routePolicy": lastRoutePolicy,
    ]
    if let exitNode = lastExitNode, !exitNode.isEmpty {
      map["exitNode"] = exitNode
    }
    if !Self.isTunnelProcessActive(status),
       let lastError = lastError,
       !lastError.isEmpty
    {
      map["lastError"] = lastError
    }
    return map
  }

  private static func wireStatus(_ status: NEVPNStatus) -> String {
    switch status {
    case .invalid:
      return "invalid"
    case .disconnected:
      return "disconnected"
    case .connecting:
      return "connecting"
    case .connected:
      return "connected"
    case .reasserting:
      return "connecting"
    case .disconnecting:
      return "disconnecting"
    @unknown default:
      return "disconnected"
    }
  }

  private static func encodeNodesJSON(_ raw: Any?) -> String {
    guard let array = raw as? [[String: Any]],
          let data = try? JSONSerialization.data(withJSONObject: array),
          let str = String(data: data, encoding: .utf8)
    else {
      return "[]"
    }
    return str
  }

  private static func encodeStringArrayJSON(_ array: [String]) -> String {
    guard let data = try? JSONEncoder().encode(array),
          let str = String(data: data, encoding: .utf8)
    else {
      return "[]"
    }
    return str
  }
}
