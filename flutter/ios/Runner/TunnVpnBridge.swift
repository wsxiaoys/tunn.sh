import CoreFoundation
import Flutter
import Foundation
import NetworkExtension
import Security

private func tunnVpnDarwinStatusCallback(
  _ center: CFNotificationCenter?,
  _ observer: UnsafeMutableRawPointer?,
  _ name: CFNotificationName?,
  _ object: UnsafeRawPointer?,
  _ userInfo: CFDictionary?
) {
  guard let observer = observer else { return }
  let bridge = Unmanaged<TunnVpnBridge>.fromOpaque(observer).takeUnretainedValue()
  DispatchQueue.main.async { [weak bridge] in
    bridge?.handleDarwinLiveStatusNotification()
  }
}

/// Bridges Flutter's Pigeon `TunnVpnHostApi` / `TunnVpnFlutterApi` contract to
/// iOS `NETunnelProviderManager`.
final class TunnVpnBridge: NSObject, TunnVpnHostApi {
  private let managerStore: TunnVpnManagerStore
  private let writeKeyPEM: (String, String) -> OSStatus
  private let onStateChangedOverride: ((BridgeVpnSnapshot) -> Void)?

  private var flutterApi: TunnVpnFlutterApi?
  private var statusObserver: NSObjectProtocol?
  private var configObserver: NSObjectProtocol?
  private var darwinStatusObserverRegistered = false

  private var activeManager: TunnVpnManagerHandle?
  private var configReloadGeneration: UInt64 = 0
  private var state = TunnVpnBridgeState()

  override convenience init() {
    self.init(
      managerStore: SystemVpnManagerStore(),
      writeKeyPEM: TunnVpnKeychainStore.writeKeyPEM,
      onStateChanged: nil
    )
  }

  init(
    managerStore: TunnVpnManagerStore,
    writeKeyPEM: @escaping (String, String) -> OSStatus = TunnVpnKeychainStore.writeKeyPEM,
    onStateChanged: ((BridgeVpnSnapshot) -> Void)? = nil
  ) {
    self.managerStore = managerStore
    self.writeKeyPEM = writeKeyPEM
    self.onStateChangedOverride = onStateChanged
    super.init()
  }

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
    let reloadGen = configReloadGeneration
    let cmdGen = state.commandGeneration
    managerStore.loadManager { [weak self] manager, loadError in
      guard let self = self else { return }
      guard self.configReloadGeneration == reloadGen,
            self.state.commandGeneration == cmdGen,
            loadError == nil
      else {
        return
      }
      self.activeManager = manager
    }
  }

  // MARK: - TunnVpnHostApi

  @MainActor
  func getState() async throws -> BridgeVpnSnapshot {
    await withCheckedContinuation { continuation in
      managerStore.loadManager { [weak self] manager, _ in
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
        self.configReloadGeneration &+= 1
        guard let manager = manager else {
          self.reconcileStateForGetState(status: .invalid, profileInstalled: false)
          continuation.resume(
            returning: self.snapshot(status: .invalid, profileInstalled: false)
          )
          return
        }
        let status = manager.session.status
        self.reconcileStateForGetState(status: status, profileInstalled: true)
        if status == .connected, manager.session.canSendProviderMessages {
          let statusGen = self.state.statusGeneration
          let cmdGen = self.state.commandGeneration
          self.sendIpc(
            session: manager.session,
            request: TunnVpnIpcRequest(cmd: .status)
          ) { [weak self] response in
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
            let currentStatus = self.activeManager?.session.status ?? .invalid
            let profileInstalled = self.activeManager != nil
            if let response = response,
               self.state.statusGeneration == statusGen,
               self.state.commandGeneration == cmdGen,
               currentStatus == .connected
            {
              self.state.applyStatusIpcResponse(response)
            }
            continuation.resume(
              returning: self.snapshot(status: currentStatus, profileInstalled: profileInstalled)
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

  func reconcileStateForGetState(status: NEVPNStatus, profileInstalled: Bool) {
    state.reconcile(status: status, profileInstalled: profileInstalled)
  }

  @MainActor
  func installProfile() async throws -> BridgeVpnInstallResult {
    try await withCheckedThrowingContinuation { continuation in
      managerStore.loadManager { [weak self] existing, loadError in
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
          self.configReloadGeneration &+= 1
          continuation.resume(returning: .alreadyInstalled)
          return
        }

        let manager = self.managerStore.makeNewManager()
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
                self.configReloadGeneration &+= 1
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
    let keyPEM = config.keyPem
    let hostKeyLine = config.hostKeyLine
    let exitNode = config.exitNode
    let routePolicy = config.routePolicy
    let nodesJSON = TunnVpnBridgeState.encodeNodesJSON(config.nodes)
    let rewriteHosts = config.rewriteHosts

    guard !keyPEM.isEmpty else {
      throw VpnBridgeError(code: "bad_args", message: "Missing VPN SSH key.", details: nil)
    }

    let cmdGen = state.beginCommand()
    state.stopRequested = false
    state.startPending = false
    state.lastError = nil
    TunnVpnShared.clearLastError()
    TunnVpnShared.removeLiveStatus()

    let launchID = UUID().uuidString
    let startConfig = TunnVpnStartConfig(
      launchID: launchID,
      relay: relay,
      hostKeyLine: hostKeyLine,
      nodesJSON: nodesJSON,
      exitNode: exitNode,
      routePolicy: routePolicy,
      rewriteHosts: rewriteHosts
    )

    return try await withCheckedThrowingContinuation { continuation in
      managerStore.loadManager { [weak self] manager, loadError in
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
        guard self.state.commandGeneration == cmdGen else {
          continuation.resume(
            returning: self.snapshot(
              status: manager?.session.status ?? .invalid,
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
          self.activeManager = nil
          self.configReloadGeneration &+= 1
          self.emitCurrentState()
          continuation.resume(
            throwing: VpnBridgeError(
              code: "not_installed",
              message: "VPN profile is not installed.",
              details: nil
            )
          )
          return
        }

        let keyStatus = self.writeKeyPEM(keyPEM, launchID)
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
        self.configReloadGeneration &+= 1
        self.state.lastExitNode = exitNode.isEmpty ? nil : exitNode
        self.state.lastRoutePolicy = routePolicy
        self.state.lastExitStatus = ""
        self.state.lastLiveLaunchID = nil
        self.state.lastLiveSeq = 0

        let clearFailedStartState = {
          TunnVpnShared.clearStartState(matchingLaunchID: launchID)
          if self.state.commandGeneration == cmdGen,
             !TunnVpnBridgeState.isTunnelProcessActive(manager.session.status)
          {
            self.state.lastExitNode = nil
            self.state.lastExitStatus = ""
          }
        }

        let startTunnel = {
          guard self.state.commandGeneration == cmdGen else {
            TunnVpnShared.clearStartState(matchingLaunchID: launchID)
            continuation.resume(
              returning: self.snapshot(status: manager.session.status, profileInstalled: true)
            )
            return
          }
          do {
            try manager.session.startVPNTunnel(options: [
              "exitNode": exitNode as NSObject,
            ])
            // On real iOS, NEVPNConnection.startVPNTunnel(options:) returns
            // asynchronously before session.status transitions from
            // .disconnected to .connecting. Report .connecting until the
            // system posts .NEVPNStatusDidChange so Flutter doesn't flash a
            // transient startup failure.
            let isActive = TunnVpnBridgeState.isTunnelProcessActive(manager.session.status)
            self.state.startPending = !isActive
            let reportedStatus: NEVPNStatus = isActive ? manager.session.status : .connecting
            continuation.resume(
              returning: self.snapshot(status: reportedStatus, profileInstalled: true)
            )
          } catch {
            clearFailedStartState()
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
              guard self.state.commandGeneration == cmdGen else {
                TunnVpnShared.clearStartState(matchingLaunchID: launchID)
                continuation.resume(
                  returning: self.snapshot(status: manager.session.status, profileInstalled: true)
                )
                return
              }
              if let saveError = saveError {
                clearFailedStartState()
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
                  guard self.state.commandGeneration == cmdGen else {
                    TunnVpnShared.clearStartState(matchingLaunchID: launchID)
                    continuation.resume(
                      returning: self.snapshot(status: manager.session.status, profileInstalled: true)
                    )
                    return
                  }
                  if let reloadError = reloadError {
                    clearFailedStartState()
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
    let cmdGen = state.beginCommand()
    let wasStartPending = state.startPending
    state.startPending = false
    state.stopRequested = true
    state.lastError = nil
    TunnVpnShared.clearLastError()
    TunnVpnShared.clearAllStartState()

    await withCheckedContinuation { continuation in
      managerStore.loadManager { [weak self] manager, _ in
        guard let self = self else {
          continuation.resume()
          return
        }
        guard self.state.commandGeneration == cmdGen else {
          continuation.resume()
          return
        }
        self.activeManager = manager
        self.configReloadGeneration &+= 1
        self.state.lastExitNode = nil
        self.state.lastExitStatus = ""
        let status = manager?.session.status ?? .invalid
        if status == .invalid || (status == .disconnected && !wasStartPending) {
          self.state.stopRequested = false
        } else {
          manager?.session.stopVPNTunnel()
        }
        continuation.resume()
      }
    }
  }

  @MainActor
  func updateNodes(nodes: [BridgeVpnNode]) async throws {
    let nodesJSON = TunnVpnBridgeState.encodeNodesJSON(nodes)
    let session = try await activeSession()
    try await sendCheckedIpc(
      session: session,
      request: TunnVpnIpcRequest(cmd: .updateNodes, nodesJSON: nodesJSON),
      errorCode: "update_nodes_failed",
      fallbackMessage: "Failed to update tunnel nodes."
    )
  }

  @MainActor
  func setExit(nodeName: String) async throws -> BridgeVpnSnapshot {
    let session = try await activeSession()
    let statusGen = state.statusGeneration
    let cmdGen = state.commandGeneration
    do {
      let response = try await sendCheckedIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .setExit, node: nodeName),
        errorCode: "set_exit_failed",
        fallbackMessage: "Failed to switch exit node."
      )
      let currentStatus = activeManager?.session.status ?? .invalid
      let profileInstalled = activeManager != nil
      if state.statusGeneration == statusGen,
         state.commandGeneration == cmdGen,
         currentStatus == .connected
      {
        state.applySetExitResponse(response, requestedNode: nodeName)
      }
      return snapshot(status: currentStatus, profileInstalled: profileInstalled)
    } catch {
      await reconcileAfterSetExitFailure(
        session: session,
        statusGen: statusGen,
        cmdGen: cmdGen,
        fallbackClearToDirect: !nodeName.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
      )
      throw error
    }
  }

  @MainActor
  private func reconcileAfterSetExitFailure(
    session: TunnVpnManagerSession,
    statusGen: UInt64,
    cmdGen: UInt64,
    fallbackClearToDirect: Bool
  ) async {
    guard state.statusGeneration == statusGen,
          state.commandGeneration == cmdGen,
          activeManager?.session.status == .connected,
          session.canSendProviderMessages
    else {
      return
    }
    let statusResponse: TunnVpnIpcResponse? = await withCheckedContinuation { continuation in
      sendIpc(session: session, request: TunnVpnIpcRequest(cmd: .status)) { response in
        continuation.resume(returning: response)
      }
    }
    guard state.statusGeneration == statusGen,
          state.commandGeneration == cmdGen,
          activeManager?.session.status == .connected
    else {
      return
    }
    if state.applySetExitFailureReconciliation(
      statusResponse: statusResponse,
      fallbackClearToDirect: fallbackClearToDirect
    ) {
      pushSnapshot(snapshot(status: .connected, profileInstalled: activeManager != nil))
    }
  }

  @MainActor
  func setRoutePolicy(policy: String) async throws {
    let session = try await activeSession()
    let statusGen = state.statusGeneration
    let cmdGen = state.commandGeneration
    let response = try await sendCheckedIpc(
      session: session,
      request: TunnVpnIpcRequest(cmd: .setRoutePolicy, policy: policy),
      errorCode: "set_route_policy_failed",
      fallbackMessage: "Failed to update route policy."
    )
    if state.statusGeneration == statusGen,
       state.commandGeneration == cmdGen
    {
      state.lastRoutePolicy = response.policy ?? policy
    }
  }

  @MainActor
  func setRewriteHosts(origins: [String]) async throws {
    let originsJSON = TunnVpnBridgeState.encodeStringArrayJSON(origins)
    let session = try await activeSession()
    try await sendCheckedIpc(
      session: session,
      request: TunnVpnIpcRequest(cmd: .setRewriteHosts, rewriteHostsJSON: originsJSON),
      errorCode: "set_rewrite_hosts_failed",
      fallbackMessage: "Failed to update rewrite hosts."
    )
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
          TunnVpnShared.removeAllDebugLogFiles()
        }
        continuation.resume()
      }
    }
  }

  @MainActor
  private func sendBestEffortIpc(
    _ makeRequest: @escaping () -> TunnVpnIpcRequest,
    completion: @escaping (Bool) -> Void
  ) {
    if let manager = activeManager,
       manager.session.canSendProviderMessages,
       TunnVpnBridgeState.isTunnelProcessActive(manager.session.status)
    {
      sendIpc(session: manager.session, request: makeRequest()) { response in
        completion(response?.ok == true)
      }
      return
    }
    if activeManager == nil {
      managerStore.loadManager { [weak self] manager, _ in
        guard let self = self else {
          completion(false)
          return
        }
        self.activeManager = manager
        if let manager = manager,
           manager.session.canSendProviderMessages,
           TunnVpnBridgeState.isTunnelProcessActive(manager.session.status)
        {
          self.sendIpc(session: manager.session, request: makeRequest()) { response in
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

  // MARK: - Session & IPC helpers

  @MainActor
  private func activeSession() async throws -> TunnVpnManagerSession {
    if let manager = activeManager,
       manager.session.canSendProviderMessages,
       manager.session.status == .connected || manager.session.status == .connecting
    {
      return manager.session
    }
    return try await withCheckedThrowingContinuation { continuation in
      managerStore.loadManager { [weak self] manager, _ in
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
              manager.session.canSendProviderMessages,
              manager.session.status == .connected || manager.session.status == .connecting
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
        continuation.resume(returning: manager.session)
      }
    }
  }

  @MainActor
  @discardableResult
  private func sendCheckedIpc(
    session: TunnVpnManagerSession,
    request: TunnVpnIpcRequest,
    errorCode: String,
    fallbackMessage: String
  ) async throws -> TunnVpnIpcResponse {
    try await withCheckedThrowingContinuation { continuation in
      sendIpc(session: session, request: request) { response in
        guard let response = response, response.ok else {
          let message = response == nil
            ? "No response from PacketTunnel extension."
            : (response?.error ?? fallbackMessage)
          continuation.resume(
            throwing: VpnBridgeError(code: errorCode, message: message, details: nil)
          )
          return
        }
        continuation.resume(returning: response)
      }
    }
  }

  private func sendIpc(
    session: TunnVpnManagerSession,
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

  func startObservingStatus() {
    stopObservingStatus()
    statusObserver = NotificationCenter.default.addObserver(
      forName: .NEVPNStatusDidChange,
      object: nil,
      queue: .main
    ) { [weak self] notification in
      self?.handleStatusNotification(connection: notification.object as? NEVPNConnection)
    }
    configObserver = NotificationCenter.default.addObserver(
      forName: .NEVPNConfigurationChange,
      object: nil,
      queue: .main
    ) { [weak self] _ in
      self?.handleConfigurationChange()
    }
    let center = CFNotificationCenterGetDarwinNotifyCenter()
    let observer = Unmanaged.passUnretained(self).toOpaque()
    let name = TunnVpnShared.liveStatusNotificationName as CFString
    CFNotificationCenterAddObserver(
      center,
      observer,
      tunnVpnDarwinStatusCallback,
      name,
      nil,
      .deliverImmediately
    )
    darwinStatusObserverRegistered = true
  }

  func handleStatusNotification(connection: NEVPNConnection?) {
    if let connection = connection {
      if let active = activeManager {
        guard active.matches(connection: connection) else {
          return
        }
        handleStatusChange(session: active.session, profileInstalled: true)
        return
      }
      // activeManager is nil (e.g. cold-start race before initial loadManager
      // completes): reload via managerStore instead of blindly emitting
      // profileInstalled: false for an unverified connection.
      configReloadGeneration &+= 1
      let reloadGen = configReloadGeneration
      let cmdGen = state.commandGeneration
      managerStore.loadManager { [weak self] manager, loadError in
        guard let self = self else { return }
        guard self.configReloadGeneration == reloadGen,
              self.state.commandGeneration == cmdGen,
              loadError == nil
        else {
          return
        }
        self.activeManager = manager
        guard let manager = manager else {
          self.emitCurrentState()
          return
        }
        guard manager.matches(connection: connection) else {
          return
        }
        self.handleStatusChange(session: manager.session, profileInstalled: true)
      }
      return
    }
    if activeManager == nil {
      handleConfigurationChange()
      return
    }
    emitCurrentState()
  }

  func handleConfigurationChange() {
    configReloadGeneration &+= 1
    let reloadGen = configReloadGeneration
    let cmdGen = state.commandGeneration
    managerStore.loadManager { [weak self] manager, loadError in
      guard let self = self else { return }
      guard self.configReloadGeneration == reloadGen,
            self.state.commandGeneration == cmdGen,
            loadError == nil
      else {
        return
      }
      self.activeManager = manager
      guard let manager = manager else {
        self.emitCurrentState()
        return
      }
      if manager.session.status == .invalid {
        self.activeManager = nil
        self.emitCurrentState()
        return
      }
      if self.state.startPending && manager.session.status == .disconnected {
        return
      }
      self.emitCurrentState()
    }
  }

  func handleDarwinLiveStatusNotification() {
    refreshLiveStatus()
  }

  /// Re-reads the shared live exit status when connected and pushes a snapshot
  /// if `(lastExitNode, lastExitStatus)` changed. Called on Darwin notifications
  /// and when returning to the foreground in case iOS dropped a notification
  /// while the app was suspended.
  func refreshLiveStatus() {
    guard let manager = activeManager,
          manager.session.status == .connected,
          let liveStatus = TunnVpnShared.readLiveStatus()
    else {
      return
    }
    if state.applyLiveStatus(liveStatus) {
      pushSnapshot(snapshot(status: .connected, profileInstalled: true))
    }
  }

  func handleStatusChange(session: TunnVpnManagerSession, profileInstalled: Bool) {
    let gen = state.nextStatusGeneration()
    state.startPending = false
    let status = session.status
    let effectiveInstalled: Bool
    if status == .invalid {
      activeManager = nil
      configReloadGeneration &+= 1
      effectiveInstalled = false
    } else {
      effectiveInstalled = profileInstalled
    }
    let shouldFetchDisconnectError = state.reconcile(
      status: status,
      profileInstalled: effectiveInstalled
    )
    if effectiveInstalled && status == .connected,
       let liveStatus = TunnVpnShared.readLiveStatus()
    {
      _ = state.applyLiveStatus(liveStatus)
    }
    if shouldFetchDisconnectError {
      session.fetchLastDisconnectError { [weak self] err in
        DispatchQueue.main.async {
          guard let self = self else { return }
          guard self.state.statusGeneration == gen,
                !self.state.stopRequested,
                session.status == .disconnected || session.status == .invalid
          else {
            return
          }
          if let err = err {
            let desc = err.localizedDescription.trimmingCharacters(in: .whitespacesAndNewlines)
            if !desc.isEmpty {
              self.state.lastError = desc
            }
          }
          let finalStatus = session.status
          let finalInstalled: Bool
          if finalStatus == .invalid {
            self.activeManager = nil
            self.configReloadGeneration &+= 1
            finalInstalled = false
          } else {
            finalInstalled = effectiveInstalled
          }
          self.pushSnapshot(
            self.snapshot(status: finalStatus, profileInstalled: finalInstalled)
          )
        }
      }
      return
    }
    pushSnapshot(snapshot(status: status, profileInstalled: effectiveInstalled))
  }

  func stopObservingStatus() {
    if let observer = statusObserver {
      NotificationCenter.default.removeObserver(observer)
      statusObserver = nil
    }
    if let observer = configObserver {
      NotificationCenter.default.removeObserver(observer)
      configObserver = nil
    }
    if darwinStatusObserverRegistered {
      let center = CFNotificationCenterGetDarwinNotifyCenter()
      let observer = Unmanaged.passUnretained(self).toOpaque()
      let name = CFNotificationName(TunnVpnShared.liveStatusNotificationName as CFString)
      CFNotificationCenterRemoveObserver(center, observer, name, nil)
      darwinStatusObserverRegistered = false
    }
  }

  private func pushSnapshot(_ snapshot: BridgeVpnSnapshot) {
    if let override = onStateChangedOverride {
      override(snapshot)
      return
    }
    guard let api = flutterApi else { return }
    Task { @MainActor in
      try? await api.onStateChanged(snapshot: snapshot)
    }
  }

  private func emitCurrentState() {
    let status = activeManager?.session.status ?? .invalid
    let profileInstalled = activeManager != nil && status != .invalid
    if !profileInstalled {
      activeManager = nil
    }
    reconcileStateForGetState(status: status, profileInstalled: profileInstalled)
    pushSnapshot(snapshot(status: status, profileInstalled: profileInstalled))
  }

  func snapshot(status: NEVPNStatus, profileInstalled: Bool) -> BridgeVpnSnapshot {
    state.snapshot(status: status, profileInstalled: profileInstalled)
  }
}
