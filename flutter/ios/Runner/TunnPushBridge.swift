import Flutter
import UIKit
import UserNotifications

/// Bridges APNs registration, notification presentation/taps, ActivityKit Live
/// Activity tokens, and shared Keychain writes over the Pigeon-generated
/// `TunnPushHostApi` / `TunnPushFlutterApi` contract.
final class TunnPushBridge: NSObject, UNUserNotificationCenterDelegate, TunnPushHostApi {
  private struct PendingLiveActivityTokenEvent {
    let kind: BridgeLiveActivityTokenKind
    let token: String?
  }

  private var flutterApi: TunnPushFlutterApi?
  private var cachedToken: String?
  private var pendingInitialNotification: BridgePushTapPayload?
  private var initialNotificationConsumed = false
  private var pendingInitialDeepLink: String?
  private var initialDeepLinkConsumed = false
  private var pendingStartTokenEvent: PendingLiveActivityTokenEvent?
  private var pendingUpdateTokenEvent: PendingLiveActivityTokenEvent?
  private var tokenSyncBackgroundTask: UIBackgroundTaskIdentifier = .invalid
  private var tokenSyncBackgroundEndWorkItem: DispatchWorkItem?
  private let liveActivityManager = TunnLiveActivityManager()

  override init() {
    super.init()
    liveActivityManager.onTokenEvent = { [weak self] kind, token in
      self?.emitLiveActivityToken(kind: kind, token: token)
    }
  }

  func startLiveActivityObservers() {
    liveActivityManager.startObserving()
  }

  @discardableResult
  func handleDeepLink(_ url: URL) -> Bool {
    guard let scheme = url.scheme?.lowercased(),
          let host = url.host?.lowercased()
    else {
      return false
    }
    let outgoing: String
    if scheme == "tunn" && host == "inbox" {
      outgoing = "tunn://inbox"
    } else if scheme == "tunn" && host == "network-diagnostic" && (url.path.isEmpty || url.path == "/") {
      outgoing = url.absoluteString
    } else if scheme == "https" && host == "tunn.sh" && (url.path == "/app" || url.path == "/app/") {
      outgoing = url.absoluteString
    } else {
      return false
    }
    if initialDeepLinkConsumed, let api = flutterApi {
      Task { @MainActor in
        try? await api.onDeepLink(url: outgoing)
      }
    } else {
      pendingInitialDeepLink = outgoing
    }
    return true
  }

  private func liveActivityTokenKind(from raw: String) -> BridgeLiveActivityTokenKind? {
    switch raw {
    case "start":
      return .start
    case "update":
      return .update
    case "clear_update":
      return .clearUpdate
    default:
      return nil
    }
  }

  private func emitLiveActivityToken(kind rawKind: String, token: String?) {
    guard let kind = liveActivityTokenKind(from: rawKind) else { return }
    DispatchQueue.main.async { [weak self] in
      guard let self = self else { return }
      self.beginTokenSyncBackgroundTaskIfNeeded()
      guard let api = self.flutterApi else {
        let event = PendingLiveActivityTokenEvent(kind: kind, token: token)
        if kind == .start {
          self.pendingStartTokenEvent = event
        } else {
          self.pendingUpdateTokenEvent = event
        }
        return
      }
      self.invokeLiveActivityToken(on: api, kind: kind, token: token)
    }
  }

  private func flushPendingLiveActivityTokens(on api: TunnPushFlutterApi) {
    DispatchQueue.main.async { [weak self] in
      guard let self = self else { return }
      let startEvent = self.pendingStartTokenEvent
      let updateEvent = self.pendingUpdateTokenEvent
      self.pendingStartTokenEvent = nil
      self.pendingUpdateTokenEvent = nil
      if startEvent != nil || updateEvent != nil {
        self.beginTokenSyncBackgroundTaskIfNeeded()
      }
      if let startEvent = startEvent {
        self.invokeLiveActivityToken(
          on: api,
          kind: startEvent.kind,
          token: startEvent.token
        )
      }
      if let updateEvent = updateEvent {
        self.invokeLiveActivityToken(
          on: api,
          kind: updateEvent.kind,
          token: updateEvent.token
        )
      }
    }
  }

  private func invokeLiveActivityToken(
    on api: TunnPushFlutterApi,
    kind: BridgeLiveActivityTokenKind,
    token: String?
  ) {
    let normalizedToken = (token?.isEmpty == false) ? token : nil
    let event = BridgeLiveActivityTokenEvent(
      kind: kind,
      token: normalizedToken,
      env: apnsEnvironment
    )
    Task { @MainActor in
      try? await api.onLiveActivityToken(event: event)
    }
  }

  private func beginTokenSyncBackgroundTaskIfNeeded() {
    guard UIApplication.shared.applicationState == .background else {
      return
    }
    var newTaskID: UIBackgroundTaskIdentifier = .invalid
    newTaskID = UIApplication.shared.beginBackgroundTask(
      withName: "tunn.liveActivityTokenSync"
    ) { [weak self] in
      let expiredID = newTaskID
      if Thread.isMainThread {
        self?.endTokenSyncBackgroundTask(matching: expiredID)
      } else {
        DispatchQueue.main.async {
          self?.endTokenSyncBackgroundTask(matching: expiredID)
        }
      }
    }
    guard newTaskID != .invalid else {
      return
    }
    let oldTaskID = tokenSyncBackgroundTask
    tokenSyncBackgroundEndWorkItem?.cancel()
    tokenSyncBackgroundTask = newTaskID
    let workItem = DispatchWorkItem { [weak self] in
      self?.endTokenSyncBackgroundTask(matching: newTaskID)
    }
    tokenSyncBackgroundEndWorkItem = workItem
    DispatchQueue.main.asyncAfter(deadline: .now() + 15, execute: workItem)
    if oldTaskID != .invalid {
      UIApplication.shared.endBackgroundTask(oldTaskID)
    }
  }

  private func endTokenSyncBackgroundTask(matching expectedID: UIBackgroundTaskIdentifier? = nil) {
    let currentID = tokenSyncBackgroundTask
    guard currentID != .invalid else {
      tokenSyncBackgroundEndWorkItem?.cancel()
      tokenSyncBackgroundEndWorkItem = nil
      return
    }
    if let expectedID = expectedID, expectedID != currentID {
      return
    }
    tokenSyncBackgroundEndWorkItem?.cancel()
    tokenSyncBackgroundEndWorkItem = nil
    tokenSyncBackgroundTask = .invalid
    UIApplication.shared.endBackgroundTask(currentID)
  }

  /// The APNs environment reported to Dart must always agree with the
  /// `aps-environment` entitlement Xcode signs: a sandbox token sent to the
  /// production APNs (or vice versa) is rejected as `BadDeviceToken`. Deriving it
  /// from `$(APS_ENVIRONMENT)` (surfaced as `TunnAPNsEnvironment` in Info.plist)
  /// keeps the report and the entitlement on the same source of truth. `#if DEBUG`
  /// is unusable here: `Runner`'s Debug/Profile configs carry no Swift
  /// compilation condition, so it is false in every configuration.
  private var apnsEnvironment: String {
    let configured = Bundle.main.object(forInfoDictionaryKey: "TunnAPNsEnvironment") as? String
    return configured == "development" ? "sandbox" : "prod"
  }

  func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnPush") else {
      return
    }
    let messenger = registrar.messenger()
    TunnPushHostApiSetup.setUp(binaryMessenger: messenger, api: self)
    let api = TunnPushFlutterApi(binaryMessenger: messenger)
    self.flutterApi = api
    flushPendingLiveActivityTokens(on: api)
  }

  func handleDeviceToken(_ deviceToken: Data) {
    let hexToken = deviceToken.map { String(format: "%02x", $0) }.joined()
    cachedToken = hexToken
    guard let api = flutterApi else { return }
    let event = BridgePushTokenEvent(
      token: hexToken,
      env: apnsEnvironment,
      platform: "ios"
    )
    Task { @MainActor in
      try? await api.onToken(event: event)
    }
  }

  func handleRemoteNotification(
    userInfo: [AnyHashable: Any],
    application: UIApplication,
    completionHandler: @escaping (UIBackgroundFetchResult) -> Void
  ) {
    guard let dismiss = PushAlertDismiss.from(userInfo: userInfo) else {
      completionHandler(.noData)
      return
    }
    guard let keychainData = PushKeychainStore.readData(),
          let keychain = SharedPushKeychain.decode(from: keychainData),
          verifyAlertDismiss(dismiss: dismiss, keychain: keychain)
    else {
      completionHandler(.noData)
      return
    }

    // Write the tombstone before deleting from the inbox queue so a concurrent
    // NotificationService wake cannot re-enqueue the alert between steps.
    let record = DismissedPushAlert(
      id: dismiss.id,
      room: dismiss.room,
      node: dismiss.node,
      dismissedAt: DeliveredPushAlert.formatTimestamp(Date())
    )
    _ = PushDismissedQueueStore.enqueue(record)
    _ = PushInboxQueueStore.remove(id: dismiss.id, node: dismiss.node, room: dismiss.room)

    // Only deliver live over the bridge (and remove the tombstone on ack) when
    // the app is actively foregrounded; while backgrounded/inactive, leave the
    // tombstone in PushDismissedQueueStore so foreground resume drains and
    // persists it deterministically without suspension loss.
    if let api = self.flutterApi {
      let event = BridgePushAlertDismissEvent(
        id: record.id,
        room: record.room,
        node: record.node,
        dismissedAt: record.dismissedAt
      )
      Task { @MainActor in
        guard application.applicationState == .active else {
          return
        }
        if (try? await api.onAlertDismiss(event: event)) == true {
          _ = PushDismissedQueueStore.remove(
            id: record.id,
            node: record.node,
            room: record.room
          )
        }
      }
    }

    let center = UNUserNotificationCenter.current()
    center.getDeliveredNotifications { notifications in
      let matchingIDs = notifications.compactMap { notification -> String? in
        let request = notification.request
        if deliveredNotificationMatchesDismiss(
          userInfo: request.content.userInfo,
          requestIdentifier: request.identifier,
          dismiss: dismiss
        ) {
          return request.identifier
        }
        return nil
      }
      if !matchingIDs.isEmpty {
        center.removeDeliveredNotifications(withIdentifiers: matchingIDs)
      }
      let remainingCount = max(0, notifications.count - matchingIDs.count)
      DispatchQueue.main.async {
        let currentBadge = application.applicationIconBadgeNumber
        if let targetBadge = desiredBadgeCountAfterRemoval(
          currentBadge: currentBadge,
          removedCount: matchingIDs.count,
          remainingCount: remainingCount
        ) {
          center.setBadgeCount(targetBadge) { _ in
            DispatchQueue.main.async {
              completionHandler(.newData)
            }
          }
        } else {
          completionHandler(.newData)
        }
      }
    }
  }

  // MARK: - UNUserNotificationCenterDelegate

  func userNotificationCenter(
    _ center: UNUserNotificationCenter,
    willPresent notification: UNNotification,
    withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void
  ) {
    // Suppress system banners whenever the app is foregrounded, and notify
    // Dart so any alert queued by the NotificationService extension is drained
    // immediately.
    completionHandler([])
    if let api = flutterApi {
      Task { @MainActor in
        try? await api.onDeliveredAlert()
      }
    }
  }

  func userNotificationCenter(
    _ center: UNUserNotificationCenter,
    didReceive response: UNNotificationResponse,
    withCompletionHandler completionHandler: @escaping () -> Void
  ) {
    defer { completionHandler() }
    guard response.actionIdentifier == UNNotificationDefaultActionIdentifier else {
      return
    }
    guard let payload = Self.extractTapPayload(from: response.notification.request.content.userInfo)
    else {
      return
    }
    if initialNotificationConsumed, let api = flutterApi {
      Task { @MainActor in
        try? await api.onNotificationTap(payload: payload)
      }
    } else {
      pendingInitialNotification = payload
    }
  }

  // MARK: - TunnPushHostApi

  func requestPermission() async throws -> BridgePushPermissionResult {
    let center = UNUserNotificationCenter.current()
    let granted: Bool
    do {
      granted = try await center.requestAuthorization(options: [.alert, .sound, .badge])
    } catch {
      throw PushBridgeError(
        code: "permission_error",
        message: error.localizedDescription,
        details: nil
      )
    }
    if granted {
      await MainActor.run {
        UIApplication.shared.registerForRemoteNotifications()
      }
    }
    let settings = await center.notificationSettings()
    return BridgePushPermissionResult(
      granted: granted,
      status: authorizationStatus(settings.authorizationStatus)
    )
  }

  func getStatus() async throws -> BridgePushStatus {
    let settings = await UNUserNotificationCenter.current().notificationSettings()
    return BridgePushStatus(
      status: authorizationStatus(settings.authorizationStatus),
      platform: "ios",
      env: apnsEnvironment,
      token: cachedToken
    )
  }

  func getInitialNotification() throws -> BridgePushTapPayload? {
    initialNotificationConsumed = true
    let payload = pendingInitialNotification
    pendingInitialNotification = nil
    return payload
  }

  func syncSharedPushKeychain(keychain: BridgeSharedPushKeychain) throws -> Bool {
    guard !keychain.x25519Priv.isEmpty, !keychain.roomId.isEmpty else {
      throw PushBridgeError(
        code: "invalid_arguments",
        message: "Expected non-empty x25519Priv and roomId in shared push keychain",
        details: nil
      )
    }
    let model = SharedPushKeychain(
      x25519Priv: keychain.x25519Priv,
      roomID: keychain.roomId,
      nodes: keychain.nodes
    )
    guard let payloadData = model.encode(), !payloadData.isEmpty else {
      throw PushBridgeError(
        code: "invalid_arguments",
        message: "Expected shared push keychain JSON payload",
        details: nil
      )
    }
    let status = PushKeychainStore.writeData(payloadData)
    if status == errSecSuccess {
      return true
    }
    throw PushBridgeError(
      code: "keychain_write_failed",
      message: "SecItem write failed with status \(status)",
      details: Int(status)
    )
  }

  func clearSharedPushKeychain() throws -> Bool {
    let status = PushKeychainStore.clear()
    _ = PushInboxQueueStore.clear()
    _ = PushDismissedQueueStore.clear()
    if status == errSecSuccess {
      return true
    }
    throw PushBridgeError(
      code: "keychain_clear_failed",
      message: "SecItemDelete failed with status \(status)",
      details: Int(status)
    )
  }

  func drainDeliveredAlerts() throws -> [BridgeDeliveredPushAlert] {
    PushInboxQueueStore.drainAll().map { alert in
      BridgeDeliveredPushAlert(
        id: alert.id,
        room: alert.room,
        node: alert.node,
        tab: alert.tab,
        state: alert.state,
        kind: alert.kind.flatMap { $0.isEmpty ? nil : $0 },
        title: alert.title,
        app: alert.app,
        workspace: alert.workspace,
        workspaceLabel: alert.workspaceLabel,
        cwd: alert.cwd,
        cwdLabel: alert.cwdLabel,
        msg: alert.msg,
        snippet: alert.snippet,
        since: alert.since,
        receivedAt: alert.receivedAt
      )
    }
  }

  func drainDismissedAlerts() throws -> [BridgePushAlertDismissEvent] {
    PushDismissedQueueStore.drainAll().map { record in
      BridgePushAlertDismissEvent(
        id: record.id,
        room: record.room,
        node: record.node,
        dismissedAt: record.dismissedAt
      )
    }
  }

  func clearDeliveredNotifications(node rawNode: String?, tab rawTab: String?) async throws {
    let node = rawNode.flatMap { $0.isEmpty ? nil : $0 }
    let tab = rawTab.flatMap { $0.isEmpty ? nil : $0 }
    let center = UNUserNotificationCenter.current()

    if node == nil && tab == nil {
      center.removeAllDeliveredNotifications()
      return
    }

    let notifications = await center.deliveredNotifications()
    let matchingIDs = notifications.compactMap { notification -> String? in
      let content = notification.request.content
      if Self.deliveredNotificationMatchesClearFilter(
        userInfo: content.userInfo,
        threadIdentifier: content.threadIdentifier,
        node: node,
        tab: tab
      ) {
        return notification.request.identifier
      }
      return nil
    }
    if !matchingIDs.isEmpty {
      center.removeDeliveredNotifications(withIdentifiers: matchingIDs)
    }
  }

  static func deliveredNotificationMatchesClearFilter(
    userInfo: [AnyHashable: Any],
    threadIdentifier: String,
    node: String?,
    tab: String?
  ) -> Bool {
    let target = userInfo["tunn_target"] as? [String: Any]
    let rawTargetNode = (target?["node"] as? String).flatMap { $0.isEmpty ? nil : $0 }
    let targetNode = rawTargetNode ?? extractAlertNode(from: userInfo)
    let targetTab = (target?["tab"] as? String).flatMap { $0.isEmpty ? nil : $0 }

    if let node = node, let tab = tab {
      return (targetNode == node && targetTab == tab) || threadIdentifier == "\(node):\(tab)"
    }
    if let node = node {
      return targetNode == node || threadIdentifier.hasPrefix("\(node):")
    }
    if let tab = tab {
      return targetTab == tab
    }
    return false
  }

  func reconcileDeliveredNotifications(
    roomId: String,
    onlineNodes onlineNodesList: [String],
    activeAlertIds activeAlertIDsList: [String]
  ) async throws {
    guard !roomId.isEmpty else { return }
    let onlineNodes = Set(onlineNodesList.filter { !$0.isEmpty })
    guard !onlineNodes.isEmpty else { return }
    let activeAlertIDs = Set(activeAlertIDsList.filter { !$0.isEmpty })
    let center = UNUserNotificationCenter.current()

    let notifications = await center.deliveredNotifications()
    let matchingIDs = notifications.compactMap { notification -> String? in
      let request = notification.request
      if deliveredNotificationShouldRemoveForRoomReconcile(
        userInfo: request.content.userInfo,
        requestIdentifier: request.identifier,
        roomID: roomId,
        onlineNodes: onlineNodes,
        activeAlertIDs: activeAlertIDs
      ) {
        return request.identifier
      }
      return nil
    }
    guard !matchingIDs.isEmpty else { return }
    center.removeDeliveredNotifications(withIdentifiers: matchingIDs)
    let remainingCount = max(0, notifications.count - matchingIDs.count)
    let currentBadge = await MainActor.run {
      UIApplication.shared.applicationIconBadgeNumber
    }
    if let targetBadge = desiredBadgeCountAfterRemoval(
      currentBadge: currentBadge,
      removedCount: matchingIDs.count,
      remainingCount: remainingCount
    ) {
      try? await center.setBadgeCount(targetBadge)
    }
  }

  func clearBadge() async throws {
    try? await UNUserNotificationCenter.current().setBadgeCount(0)
  }

  func openSettings() async throws -> Bool {
    guard let url = URL(string: UIApplication.openSettingsURLString) else {
      return false
    }
    return await openURLOnMainActor(url)
  }

  @MainActor
  private func openURLOnMainActor(_ url: URL) async -> Bool {
    await UIApplication.shared.open(url, options: [:])
  }

  func isLiveActivitySupported() throws -> Bool {
    liveActivityManager.isSupported
  }

  func setLiveActivityEnabled(enabled: Bool) throws {
    liveActivityManager.setEnabled(enabled)
  }

  func syncLiveActivity(counts: BridgeLiveActivityCounts) throws {
    liveActivityManager.sync(
      working: Int(counts.working),
      blocked: Int(counts.blocked),
      error: Int(counts.error),
      done: Int(counts.done)
    )
  }

  func endLiveActivity(dismissImmediately: Bool) throws {
    liveActivityManager.end(dismissImmediately: dismissImmediately)
  }

  func getInitialDeepLink() throws -> String? {
    initialDeepLinkConsumed = true
    let deepLink = pendingInitialDeepLink
    pendingInitialDeepLink = nil
    return deepLink
  }

  // MARK: - Helpers

  static func extractTapPayload(from userInfo: [AnyHashable: Any]) -> BridgePushTapPayload? {
    if let target = userInfo["tunn_target"] as? [String: Any] {
      let targetRoom = (target["room"] as? String).flatMap { $0.isEmpty ? nil : $0 }
      return BridgePushTapPayload(
        node: target["node"] as? String,
        tab: target["tab"] as? String,
        state: target["state"] as? String,
        since: target["since"] as? String,
        snippet: target["snippet"] as? String,
        room: targetRoom ?? extractAlertRoom(from: userInfo),
        id: target["id"] as? String
      )
    }
    if let tunn = userInfo["tunn"] as? [String: Any] {
      let room = tunn["room"] as? String
      let node = tunn["node"] as? String
      let id = tunn["id"] as? String
      if room == nil && node == nil && id == nil {
        return nil
      }
      return BridgePushTapPayload(
        node: node,
        tab: nil,
        state: nil,
        since: nil,
        snippet: nil,
        room: room,
        id: id
      )
    }
    return nil
  }

  private func authorizationStatus(_ status: UNAuthorizationStatus) -> BridgePushAuthorizationStatus {
    switch status {
    case .notDetermined:
      return .notDetermined
    case .denied:
      return .denied
    case .authorized:
      return .authorized
    case .provisional:
      return .provisional
    case .ephemeral:
      return .ephemeral
    @unknown default:
      return .unknown
    }
  }
}
