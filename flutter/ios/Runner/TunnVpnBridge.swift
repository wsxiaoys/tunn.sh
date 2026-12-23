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
  private var darwinStatusObserverRegistered = false

  private var activeManager: TunnVpnManagerHandle?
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
    managerStore.loadManager { [weak self] manager, _ in
      guard let self = self else { return }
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
      user: user,
      hostKeyLine: hostKeyLine,
      nodesJSON: nodesJSON,
      exitNode: exitNode,
      routePolicy: routePolicy,
      upstreamDNS: upstreamDNS,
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
    try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
      self.sendIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .updateNodes, nodesJSON: nodesJSON)
      ) { response in
        guard let response = response else {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "update_nodes_failed",
              message: "No response from PacketTunnel extension.",
              details: nil
            )
          )
          return
        }
        if !response.ok {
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
    let statusGen = state.statusGeneration
    let cmdGen = state.commandGeneration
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
        let currentStatus = self.activeManager?.session.status ?? .invalid
        let profileInstalled = self.activeManager != nil
        if self.state.statusGeneration == statusGen,
           self.state.commandGeneration == cmdGen,
           currentStatus == .connected
        {
          self.state.applySetExitResponse(response, requestedNode: nodeName)
        }
        continuation.resume(
          returning: self.snapshot(
            status: currentStatus,
            profileInstalled: profileInstalled
          )
        )
      }
    }
  }

  @MainActor
  func setRoutePolicy(policy: String) async throws {
    let session = try await activeSession()
    let statusGen = state.statusGeneration
    let cmdGen = state.commandGeneration
    try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
      self.sendIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .setRoutePolicy, policy: policy)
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
              code: "set_route_policy_failed",
              message: "No response from PacketTunnel extension.",
              details: nil
            )
          )
          return
        }
        if !response.ok {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "set_route_policy_failed",
              message: response.error ?? "Failed to update route policy.",
              details: nil
            )
          )
          return
        }
        if self.state.statusGeneration == statusGen,
           self.state.commandGeneration == cmdGen
        {
          if let responsePolicy = response.policy, !responsePolicy.isEmpty {
            self.state.lastRoutePolicy = responsePolicy
          } else if response.policy == nil || policy.isEmpty {
            self.state.lastRoutePolicy = policy
          }
        }
        continuation.resume()
      }
    }
  }

  @MainActor
  func setRewriteHosts(origins: [String]) async throws {
    let originsJSON = TunnVpnBridgeState.encodeStringArrayJSON(origins)
    let session = try await activeSession()
    try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
      self.sendIpc(
        session: session,
        request: TunnVpnIpcRequest(cmd: .setRewriteHosts, rewriteHostsJSON: originsJSON)
      ) { response in
        guard let response = response else {
          continuation.resume(
            throwing: VpnBridgeError(
              code: "set_rewrite_hosts_failed",
              message: "No response from PacketTunnel extension.",
              details: nil
            )
          )
          return
        }
        if !response.ok {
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

  private func startObservingStatus() {
    stopObservingStatus()
    statusObserver = NotificationCenter.default.addObserver(
      forName: .NEVPNStatusDidChange,
      object: nil,
      queue: .main
    ) { [weak self] notification in
      guard let self = self else { return }
      if let connection = notification.object as? NEVPNConnection {
        if let active = self.activeManager, !active.matches(connection: connection) {
          return
        }
        let session = self.activeManager?.session ?? SystemVpnManagerSession(connection: connection)
        self.handleStatusChange(session: session, profileInstalled: self.activeManager != nil)
        return
      }
      self.emitCurrentState()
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
    if status == .connecting || status == .reasserting {
      // Do not clear stopRequested here: a queued .connecting notification
      // from before stop() must not erase an explicit stop request
      // before the resulting .disconnected arrives.
      state.lastError = nil
      pushSnapshot(snapshot(status: status, profileInstalled: profileInstalled))
      return
    }
    if status == .connected {
      state.stopRequested = false
      state.lastError = nil
      TunnVpnShared.clearLastError()
      if let liveStatus = TunnVpnShared.readLiveStatus() {
        _ = state.applyLiveStatus(liveStatus)
      }
      pushSnapshot(snapshot(status: status, profileInstalled: profileInstalled))
      return
    }
    if status == .disconnected || status == .invalid {
      state.lastExitNode = nil
      state.lastExitStatus = ""
      state.lastLiveLaunchID = nil
      state.lastLiveSeq = 0
      if state.stopRequested {
        state.stopRequested = false
        state.lastError = nil
        TunnVpnShared.clearLastError()
        pushSnapshot(snapshot(status: status, profileInstalled: profileInstalled))
        return
      }
      if let sharedErr = TunnVpnShared.readLastError() {
        state.lastError = sharedErr
        TunnVpnShared.clearLastError()
        pushSnapshot(snapshot(status: status, profileInstalled: profileInstalled))
        return
      }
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
          self.pushSnapshot(
            self.snapshot(status: session.status, profileInstalled: profileInstalled)
          )
        }
      }
      return
    }
    pushSnapshot(snapshot(status: status, profileInstalled: profileInstalled))
  }

  private func stopObservingStatus() {
    if let observer = statusObserver {
      NotificationCenter.default.removeObserver(observer)
      statusObserver = nil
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
    let profileInstalled = activeManager != nil
    let status = activeManager?.session.status ?? .invalid
    reconcileStateForGetState(status: status, profileInstalled: profileInstalled)
    pushSnapshot(snapshot(status: status, profileInstalled: profileInstalled))
  }

  func snapshot(status: NEVPNStatus, profileInstalled: Bool) -> BridgeVpnSnapshot {
    state.snapshot(status: status, profileInstalled: profileInstalled)
  }
}
