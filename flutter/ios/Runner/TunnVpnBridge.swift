import Flutter
import Foundation
import NetworkExtension
import Security

/// Bridges Flutter's Pigeon `TunnVpnHostApi` / `TunnVpnFlutterApi` contract to
/// iOS `NETunnelProviderManager`.
final class TunnVpnBridge: NSObject, TunnVpnHostApi {
  private var flutterApi: TunnVpnFlutterApi?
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
    TunnVpnHostApiSetup.setUp(binaryMessenger: messenger, api: self)
    flutterApi = TunnVpnFlutterApi(binaryMessenger: messenger)
    startObservingStatus()
    loadManager { [weak self] manager, _ in
      guard let self = self else { return }
      self.activeManager = manager
    }
  }

  // MARK: - TunnVpnHostApi

  @MainActor
  func getState() async throws -> BridgeVpnSnapshot {
    await withCheckedContinuation { continuation in
      loadManager { [weak self] manager, _ in
        guard let self = self else {
          continuation.resume(
            returning: BridgeVpnSnapshot(
              status: .invalid,
              profileInstalled: false,
              exitNode: nil,
              exitStatus: "",
              routePolicy: "",
              lastError: nil
            )
          )
          return
        }
        self.activeManager = manager
        guard let manager = manager else {
          self.reconcileStateForGetState(status: .invalid, profileInstalled: false)
          continuation.resume(
            returning: self.snapshot(status: .invalid, profileInstalled: false)
          )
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
              if let rawNode = response.node {
                let trimmed = rawNode.trimmingCharacters(in: .whitespacesAndNewlines)
                self.lastExitNode = trimmed.isEmpty ? nil : trimmed
              }
              self.lastExitStatus = response.status ?? self.lastExitStatus
              self.lastRoutePolicy = response.policy ?? self.lastRoutePolicy
            }
            continuation.resume(
              returning: self.snapshot(status: status, profileInstalled: true)
            )
          }
          return
        }
        continuation.resume(
          returning: self.snapshot(status: status, profileInstalled: true)
        )
      }
    }
  }

  /// Updates cached bridge state (`lastError`, `lastExitNode`, `lastExitStatus`,
  /// `stopRequested`) to reflect an observed `NEVPNStatus` during `getState` or
  /// status notification handling.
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

  @MainActor
  func installProfile() async throws -> BridgeVpnInstallResult {
    try await withCheckedThrowingContinuation { continuation in
      loadManager { [weak self] existing, loadError in
        guard let self = self else {
          continuation.resume(returning: .unavailable)
          return
        }
        if let loadError = loadError {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "load_failed",
              message: loadError.localizedDescription,
              details: nil
            )
          )
          return
        }
        if let existing = existing {
          self.activeManager = existing
          continuation.resume(returning: .alreadyInstalled)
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
                continuation.resume(returning: .denied)
                return
              }
              continuation.resume(
                throwing: VpnBridgeError(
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
                  continuation.resume(
                    throwing: VpnBridgeError(
                      code: "reload_failed",
                      message: reloadError.localizedDescription,
                      details: nil
                    )
                  )
                  return
                }
                self.activeManager = manager
                self.emitCurrentState()
                continuation.resume(returning: .installed)
              }
            }
          }
        }
      }
    }
  }

  @MainActor
  func start(config: BridgeVpnStartConfig) async throws -> BridgeVpnSnapshot {
    let relay = config.relay
    let user = config.user.isEmpty ? "tunn.sh" : config.user
    let keyPEM = config.keyPem
    let hostKeyLine = config.hostKeyLine
    let exitNode = config.exitNode
    let routePolicy = config.routePolicy
    let upstreamDNS = config.upstreamDns
    let nodesJSON = Self.encodeNodesJSON(config.nodes)
    let rewriteHosts = config.rewriteHosts

    guard !keyPEM.isEmpty else {
      throw VpnBridgeError(code: "bad_args", message: "Missing VPN SSH key.", details: nil)
    }

    statusGeneration &+= 1
    commandGeneration &+= 1
    let cmdGen = commandGeneration
    stopRequested = false
    lastError = nil
    TunnVpnShared.clearLastError()

    let launchID = UUID().uuidString
    let startConfig = TunnVpnStartConfig(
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

    return try await withCheckedThrowingContinuation { continuation in
      loadManager { [weak self] manager, loadError in
        guard let self = self else {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "cancelled",
              message: "VPN bridge was deallocated.",
              details: nil
            )
          )
          return
        }
        guard self.commandGeneration == cmdGen else {
          continuation.resume(
            returning: self.snapshot(
              status: manager?.connection.status ?? .invalid,
              profileInstalled: manager != nil
            )
          )
          return
        }
        if let loadError = loadError {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "load_failed",
              message: loadError.localizedDescription,
              details: nil
            )
          )
          return
        }
        guard let manager = manager else {
          continuation.resume(
            throwing: VpnBridgeError(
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
          continuation.resume(
            throwing: VpnBridgeError(
              code: "key_write_failed",
              message: "Failed to store VPN key in shared keychain (OSStatus \(keyStatus)).",
              details: nil
            )
          )
          return
        }

        do {
          try TunnVpnShared.writeStartConfig(startConfig)
        } catch {
          TunnVpnShared.clearStartState(matchingLaunchID: launchID)
          continuation.resume(
            throwing: VpnBridgeError(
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
            continuation.resume(
              returning: self.snapshot(status: manager.connection.status, profileInstalled: true)
            )
            return
          }
          do {
            try manager.connection.startVPNTunnel(options: [
              "exitNode": exitNode as NSObject,
            ])
            continuation.resume(
              returning: self.snapshot(status: manager.connection.status, profileInstalled: true)
            )
          } catch {
            TunnVpnShared.clearStartState(matchingLaunchID: launchID)
            continuation.resume(
              throwing: VpnBridgeError(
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
                continuation.resume(
                  returning: self.snapshot(status: manager.connection.status, profileInstalled: true)
                )
                return
              }
              if let saveError = saveError {
                TunnVpnShared.clearStartState(matchingLaunchID: launchID)
                continuation.resume(
                  throwing: VpnBridgeError(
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
                    continuation.resume(
                      returning: self.snapshot(status: manager.connection.status, profileInstalled: true)
                    )
                    return
                  }
                  if let reloadError = reloadError {
                    TunnVpnShared.clearStartState(matchingLaunchID: launchID)
                    continuation.resume(
                      throwing: VpnBridgeError(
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
  }

  @MainActor
  func stop() async throws {
    statusGeneration &+= 1
    commandGeneration &+= 1
    let cmdGen = commandGeneration
    stopRequested = true
    lastError = nil
    TunnVpnShared.clearLastError()
    TunnVpnShared.clearAllStartState()

    await withCheckedContinuation { continuation in
      loadManager { [weak self] manager, _ in
        guard let self = self else {
          continuation.resume()
          return
        }
        guard self.commandGeneration == cmdGen else {
          continuation.resume()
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
        continuation.resume()
      }
    }
  }

  @MainActor
  func updateNodes(nodes: [BridgeVpnNode]) async throws {
    let nodesJSON = Self.encodeNodesJSON(nodes)
    let session = try await activeSession()
    try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
      self.sendIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .updateNodes, nodesJSON: nodesJSON)
      ) { response in
        if let response = response, !response.ok {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "update_nodes_failed",
              message: response.error ?? "Failed to update tunnel nodes.",
              details: nil
            )
          )
          return
        }
        continuation.resume()
      }
    }
  }

  @MainActor
  func setExit(nodeName: String) async throws -> BridgeVpnSnapshot {
    let session = try await activeSession()
    return try await withCheckedThrowingContinuation { continuation in
      self.sendIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .setExit, node: nodeName)
      ) { [weak self] response in
        guard let self = self else {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "cancelled",
              message: "VPN bridge was deallocated.",
              details: nil
            )
          )
          return
        }
        guard let response = response else {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "set_exit_failed",
              message: "No response from PacketTunnel extension.",
              details: nil
            )
          )
          return
        }
        if !response.ok {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "set_exit_failed",
              message: response.error ?? "Failed to switch exit node.",
              details: nil
            )
          )
          return
        }
        let rawNode = (response.node ?? nodeName).trimmingCharacters(in: .whitespacesAndNewlines)
        self.lastExitNode = rawNode.isEmpty ? nil : rawNode
        self.lastExitStatus = response.status ?? ""
        continuation.resume(
          returning: self.snapshot(
            status: self.activeManager?.connection.status ?? .connected,
            profileInstalled: true
          )
        )
      }
    }
  }

  @MainActor
  func setRoutePolicy(policy: String) async throws {
    lastRoutePolicy = policy
    let session = try await activeSession()
    try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
      self.sendIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .setRoutePolicy, policy: policy)
      ) { response in
        if let response = response, !response.ok {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "set_route_policy_failed",
              message: response.error ?? "Failed to update route policy.",
              details: nil
            )
          )
          return
        }
        continuation.resume()
      }
    }
  }

  @MainActor
  func setRewriteHosts(origins: [String]) async throws {
    let originsJSON = Self.encodeStringArrayJSON(origins)
    let session = try await activeSession()
    try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
      self.sendIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .setRewriteHosts, rewriteHostsJSON: originsJSON)
      ) { response in
        if let response = response, !response.ok {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "set_rewrite_hosts_failed",
              message: response.error ?? "Failed to update rewrite hosts.",
              details: nil
            )
          )
          return
        }
        continuation.resume()
      }
    }
  }

  @MainActor
  func configureDebugLog(enabled: Bool) async throws -> String? {
    TunnVpnShared.writeDebugLogEnabled(enabled)
    let logDirPath = TunnVpnShared.debugLogDirURL?.path
    return await withCheckedContinuation { continuation in
      sendBestEffortIpc({
        // Read the latest persisted setting at dispatch time so out-of-order
        // loadManager callbacks cannot deliver a stale toggle to PacketTunnel.
        TunnVpnIpcRequest(cmd: .setDebugLog, enabled: TunnVpnShared.readDebugLogEnabled())
      }) { _ in
        continuation.resume(returning: logDirPath)
      }
    }
  }

  @MainActor
  func clearDebugLog() async throws {
    await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
      sendBestEffortIpc({ TunnVpnIpcRequest(cmd: .clearDebugLog) }) { clearedByExtension in
        if !clearedByExtension {
          Self.removeTunnelDebugLogFiles()
        }
        continuation.resume()
      }
    }
  }

  private static func isTunnelProcessActive(_ status: NEVPNStatus) -> Bool {
    status == .connected || status == .connecting || status == .reasserting
  }

  @MainActor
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

  @MainActor
  private func activeSession() async throws -> NETunnelProviderSession {
    if let session = activeManager?.connection as? NETunnelProviderSession,
       activeManager?.connection.status == .connected || activeManager?.connection.status == .connecting
    {
      return session
    }
    return try await withCheckedThrowingContinuation { continuation in
      loadManager { [weak self] manager, _ in
        guard let self = self else {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "not_running",
              message: "System VPN tunnel is not active.",
              details: nil
            )
          )
          return
        }
        self.activeManager = manager
        guard let manager = manager,
              let session = manager.connection as? NETunnelProviderSession,
              manager.connection.status == .connected || manager.connection.status == .connecting
        else {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "not_running",
              message: "System VPN tunnel is not active.",
              details: nil
            )
          )
          return
        }
        continuation.resume(returning: session)
      }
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
          // from before stop() must not erase an explicit stop request
          // before the resulting .disconnected arrives.
          self.lastError = nil
          self.pushSnapshot(
            self.snapshot(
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
          self.pushSnapshot(
            self.snapshot(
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
            self.pushSnapshot(
              self.snapshot(
                status: connection.status,
                profileInstalled: self.activeManager != nil
              )
            )
            return
          }
          if let sharedErr = TunnVpnShared.readLastError() {
            self.lastError = sharedErr
            TunnVpnShared.clearLastError()
            self.pushSnapshot(
              self.snapshot(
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
                self.pushSnapshot(
                  self.snapshot(
                    status: connection.status,
                    profileInstalled: self.activeManager != nil
                  )
                )
              }
            }
            return
          }
          self.pushSnapshot(
            self.snapshot(
              status: connection.status,
              profileInstalled: self.activeManager != nil
            )
          )
          return
        }
        self.pushSnapshot(
          self.snapshot(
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

  private func pushSnapshot(_ snapshot: BridgeVpnSnapshot) {
    guard let api = flutterApi else { return }
    Task { @MainActor in
      try? await api.onStateChanged(snapshot: snapshot)
    }
  }

  private func emitCurrentState() {
    let profileInstalled = activeManager != nil
    let status = activeManager?.connection.status ?? .invalid
    reconcileStateForGetState(status: status, profileInstalled: profileInstalled)
    pushSnapshot(snapshot(status: status, profileInstalled: profileInstalled))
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

  private static func bridgeStatus(_ status: NEVPNStatus) -> BridgeVpnStatus {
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

  private static func encodeNodesJSON(_ nodes: [BridgeVpnNode]) -> String {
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

  private static func encodeStringArrayJSON(_ array: [String]) -> String {
    guard let data = try? JSONEncoder().encode(array),
          let str = String(data: data, encoding: .utf8)
    else {
      return "[]"
    }
    return str
  }
}
