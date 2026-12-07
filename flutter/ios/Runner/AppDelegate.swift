import Flutter
import UIKit
import UserNotifications

@main
@objc class AppDelegate: FlutterAppDelegate, FlutterImplicitEngineDelegate {
  private let pushBridge = TunnPushBridge()

  override func application(
    _ application: UIApplication,
    didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]?
  ) -> Bool {
    // Assign the notification center delegate before the first runloop turn so
    // cold-launch notification taps are never dropped under SceneDelegate +
    // FlutterImplicitEngineDelegate.
    UNUserNotificationCenter.current().delegate = pushBridge
    pushBridge.startLiveActivityObservers()
    return super.application(application, didFinishLaunchingWithOptions: launchOptions)
  }

  override func application(
    _ app: UIApplication,
    open url: URL,
    options: [UIApplication.OpenURLOptionsKey: Any] = [:]
  ) -> Bool {
    if pushBridge.handleDeepLink(url) {
      return true
    }
    return super.application(app, open: url, options: options)
  }

  func handleDeepLink(_ url: URL) {
    _ = pushBridge.handleDeepLink(url)
  }

  override func application(
    _ application: UIApplication,
    didRegisterForRemoteNotificationsWithDeviceToken deviceToken: Data
  ) {
    pushBridge.handleDeviceToken(deviceToken)
    super.application(application, didRegisterForRemoteNotificationsWithDeviceToken: deviceToken)
  }

  override func application(
    _ application: UIApplication,
    didFailToRegisterForRemoteNotificationsWithError error: Error
  ) {
    super.application(application, didFailToRegisterForRemoteNotificationsWithError: error)
  }

  override func application(
    _ application: UIApplication,
    didReceiveRemoteNotification userInfo: [AnyHashable: Any],
    fetchCompletionHandler completionHandler: @escaping (UIBackgroundFetchResult) -> Void
  ) {
    pushBridge.handleRemoteNotification(
      userInfo: userInfo,
      application: application,
      completionHandler: completionHandler
    )
  }

  func didInitializeImplicitFlutterEngine(_ engineBridge: FlutterImplicitEngineBridge) {
    GeneratedPluginRegistrant.register(with: engineBridge.pluginRegistry)
    TunnBrowserWebView.register(with: engineBridge.pluginRegistry)
    registerExternalUrlChannel(with: engineBridge.pluginRegistry)
    pushBridge.register(with: engineBridge.pluginRegistry)
  }

  /// `sh.tunn/external_url` (`lib/core/platform/external_url_opener.dart`):
  /// hands a tapped terminal link to the system browser — the same
  /// `UIApplication.shared.open` handoff the in-app Browser uses for
  /// `mailto:`/`tel:` (TunnBrowserWebView.swift). Only http/https is accepted.
  private func registerExternalUrlChannel(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnExternalUrl") else {
      return
    }
    let channel = FlutterMethodChannel(
      name: "sh.tunn/external_url",
      binaryMessenger: registrar.messenger()
    )
    channel.setMethodCallHandler { call, result in
      guard call.method == "open" else {
        result(FlutterMethodNotImplemented)
        return
      }
      guard let args = call.arguments as? [String: Any],
        let raw = args["url"] as? String,
        let url = URL(string: raw),
        let scheme = url.scheme?.lowercased(),
        scheme == "http" || scheme == "https"
      else {
        result(false)
        return
      }
      DispatchQueue.main.async {
        UIApplication.shared.open(url, options: [:]) { opened in
          result(opened)
        }
      }
    }
  }
}

/// Bridges APNs registration, notification presentation/taps, and shared
/// keychain writes over the `sh.tunn/push` MethodChannel.
///
/// Dart -> Native methods:
/// - `requestPermission()` -> `{"granted": Bool, "status": String}`
/// - `getStatus()` -> `{"status": String, "env": "sandbox"|"prod", "token"?: String}`
/// - `getInitialNotification()` -> `[String: Any]?` (one-shot consume of cold-launch tap)
/// - `syncSharedPushKeychain(args)` -> `Bool` (writes JSON blob to shared keychain)
/// - `clearSharedPushKeychain()` -> `Bool`
/// - `clearDeliveredNotifications(args?)` -> `nil` (optional `node` / `tab` filters)
/// - `reconcileDeliveredNotifications(args)` -> `nil` (removes stale delivered notifications for online nodes)
/// - `drainDeliveredAlerts()` -> `[[String: Any]]` (drains shared keychain inbox queue)
/// - `drainDismissedAlerts()` -> `[[String: Any]]` (drains shared keychain dismissed queue)
/// - `clearBadge()` -> `nil`
/// - `openSettings()` -> `Bool`
/// - `isLiveActivitySupported()` -> `Bool`
/// - `setLiveActivityEnabled(args)` -> `nil`
/// - `syncLiveActivity(args)` -> `nil`
/// - `endLiveActivity(args)` -> `nil`
/// - `getInitialDeepLink()` -> `String?`
///
/// Native -> Dart callbacks:
/// - `onToken({"token": String, "env": "sandbox"|"prod"})`
/// - `onNotificationTap(payload)`
/// - `onAlertDismiss({"id": String, "room": String, "node": String, "dismissed_at": String})`
/// - `onLiveActivityToken({"kind": "start"|"update"|"clear_update", "token"?: String, "env": "sandbox"|"prod"})`
/// - `onDeepLink("tunn://inbox")`
private final class TunnPushBridge: NSObject, UNUserNotificationCenterDelegate {
  private var channel: FlutterMethodChannel?
  private var cachedToken: String?
  private var pendingInitialNotification: [String: Any]?
  private var initialNotificationConsumed = false
  private var pendingInitialDeepLink: String?
  private var initialDeepLinkConsumed = false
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
          scheme == "tunn",
          let host = url.host?.lowercased(),
          host == "inbox"
    else {
      return false
    }
    let normalized = "tunn://inbox"
    if initialDeepLinkConsumed, let channel = channel {
      DispatchQueue.main.async {
        channel.invokeMethod("onDeepLink", arguments: normalized)
      }
    } else {
      pendingInitialDeepLink = normalized
    }
    return true
  }

  private func emitLiveActivityToken(kind: String, token: String?) {
    guard let channel = channel else { return }
    var payload: [String: Any] = [
      "kind": kind,
      "env": apnsEnvironment,
    ]
    if let token = token, !token.isEmpty {
      payload["token"] = token
    }
    DispatchQueue.main.async {
      channel.invokeMethod("onLiveActivityToken", arguments: payload)
    }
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
    let channel = FlutterMethodChannel(
      name: "sh.tunn/push",
      binaryMessenger: registrar.messenger()
    )
    self.channel = channel
    channel.setMethodCallHandler { [weak self] call, result in
      self?.handleMethodCall(call, result: result)
    }
  }

  func handleDeviceToken(_ deviceToken: Data) {
    let hexToken = deviceToken.map { String(format: "%02x", $0) }.joined()
    cachedToken = hexToken
    guard let channel = channel else { return }
    let payload: [String: String] = [
      "token": hexToken,
      "env": apnsEnvironment,
    ]
    DispatchQueue.main.async {
      channel.invokeMethod("onToken", arguments: payload)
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

    // Only deliver live over the MethodChannel (and remove the tombstone on
    // ack) when the app is actively foregrounded; while backgrounded/inactive,
    // leave the tombstone in PushDismissedQueueStore so foreground resume
    // drains and persists it deterministically without suspension loss.
    if let channel = self.channel {
      DispatchQueue.main.async {
        guard application.applicationState == .active else {
          return
        }
        channel.invokeMethod("onAlertDismiss", arguments: record.toWireDictionary()) { result in
          if (result as? Bool) == true {
            _ = PushDismissedQueueStore.remove(
              id: record.id,
              node: record.node,
              room: record.room
            )
          }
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
    // Suppress system banners whenever the app is foregrounded.
    completionHandler([])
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
    guard let payload = extractTapPayload(from: response.notification.request.content.userInfo)
    else {
      return
    }
    if initialNotificationConsumed, let channel = channel {
      DispatchQueue.main.async {
        channel.invokeMethod("onNotificationTap", arguments: payload)
      }
    } else {
      pendingInitialNotification = payload
    }
  }

  // MARK: - MethodChannel dispatch

  private func handleMethodCall(_ call: FlutterMethodCall, result: @escaping FlutterResult) {
    switch call.method {
    case "requestPermission":
      requestPermission(result: result)
    case "getStatus":
      getStatus(result: result)
    case "getInitialNotification":
      initialNotificationConsumed = true
      let payload = pendingInitialNotification
      pendingInitialNotification = nil
      result(payload)
    case "syncSharedPushKeychain":
      syncSharedPushKeychain(arguments: call.arguments, result: result)
    case "clearSharedPushKeychain":
      let status = PushKeychainStore.clear()
      _ = PushInboxQueueStore.clear()
      _ = PushDismissedQueueStore.clear()
      if status == errSecSuccess {
        result(true)
      } else {
        result(
          FlutterError(
            code: "keychain_clear_failed",
            message: "SecItemDelete failed with status \(status)",
            details: Int(status)
          )
        )
      }
    case "drainDeliveredAlerts":
      let alerts = PushInboxQueueStore.drainAll()
      result(alerts.map { $0.toWireDictionary() })
    case "drainDismissedAlerts":
      let dismissed = PushDismissedQueueStore.drainAll()
      result(dismissed.map { $0.toWireDictionary() })
    case "clearDeliveredNotifications":
      clearDeliveredNotifications(arguments: call.arguments, result: result)
    case "reconcileDeliveredNotifications":
      reconcileDeliveredNotifications(arguments: call.arguments, result: result)
    case "clearBadge":
      clearBadge(result: result)
    case "openSettings":
      openSettings(result: result)
    case "isLiveActivitySupported":
      result(liveActivityManager.isSupported)
    case "setLiveActivityEnabled":
      let args = call.arguments as? [String: Any]
      let enabled = (args?["enabled"] as? Bool) ?? false
      liveActivityManager.setEnabled(enabled)
      result(nil)
    case "syncLiveActivity":
      let args = call.arguments as? [String: Any]
      let working = (args?["working"] as? NSNumber)?.intValue ?? 0
      let blocked = (args?["blocked"] as? NSNumber)?.intValue ?? 0
      let error = (args?["error"] as? NSNumber)?.intValue ?? 0
      let done = (args?["done"] as? NSNumber)?.intValue ?? 0
      liveActivityManager.sync(
        working: working,
        blocked: blocked,
        error: error,
        done: done
      )
      result(nil)
    case "endLiveActivity":
      let args = call.arguments as? [String: Any]
      let dismissImmediately = (args?["dismiss_immediately"] as? Bool) ?? false
      liveActivityManager.end(dismissImmediately: dismissImmediately)
      result(nil)
    case "getInitialDeepLink":
      initialDeepLinkConsumed = true
      let deepLink = pendingInitialDeepLink
      pendingInitialDeepLink = nil
      result(deepLink)
    default:
      result(FlutterMethodNotImplemented)
    }
  }

  private func requestPermission(result: @escaping FlutterResult) {
    let center = UNUserNotificationCenter.current()
    center.requestAuthorization(options: [.alert, .sound, .badge]) { granted, error in
      if let error = error {
        DispatchQueue.main.async {
          result(
            FlutterError(
              code: "permission_error",
              message: error.localizedDescription,
              details: nil
            )
          )
        }
        return
      }
      if granted {
        DispatchQueue.main.async {
          UIApplication.shared.registerForRemoteNotifications()
        }
      }
      center.getNotificationSettings { settings in
        let response: [String: Any] = [
          "granted": granted,
          "status": self.authorizationStatusString(settings.authorizationStatus),
        ]
        DispatchQueue.main.async {
          result(response)
        }
      }
    }
  }

  private func getStatus(result: @escaping FlutterResult) {
    UNUserNotificationCenter.current().getNotificationSettings { settings in
      var response: [String: Any] = [
        "status": self.authorizationStatusString(settings.authorizationStatus),
        "env": self.apnsEnvironment,
      ]
      if let token = self.cachedToken {
        response["token"] = token
      }
      DispatchQueue.main.async {
        result(response)
      }
    }
  }

  private func syncSharedPushKeychain(arguments: Any?, result: @escaping FlutterResult) {
    let data: Data?
    if let jsonString = arguments as? String {
      data = jsonString.data(using: .utf8)
    } else if let typed = arguments as? FlutterStandardTypedData {
      data = typed.data
    } else if let map = arguments as? [String: Any], let blob = map["blob"] as? String {
      data = blob.data(using: .utf8)
    } else {
      data = TunnPushBridge.normalizeKeychainBlob(arguments as Any)
    }

    guard let payloadData = data, !payloadData.isEmpty else {
      result(
        FlutterError(
          code: "invalid_arguments",
          message: "Expected shared push keychain JSON payload",
          details: nil
        )
      )
      return
    }

    let status = PushKeychainStore.writeData(payloadData)
    if status == errSecSuccess {
      result(true)
    } else {
      result(
        FlutterError(
          code: "keychain_write_failed",
          message: "SecItem write failed with status \(status)",
          details: Int(status)
        )
      )
    }
  }

  private func clearDeliveredNotifications(arguments: Any?, result: @escaping FlutterResult) {
    let args = arguments as? [String: Any]
    let node = (args?["node"] as? String).flatMap { $0.isEmpty ? nil : $0 }
    let tab = (args?["tab"] as? String).flatMap { $0.isEmpty ? nil : $0 }
    let center = UNUserNotificationCenter.current()

    if node == nil && tab == nil {
      center.removeAllDeliveredNotifications()
      result(nil)
      return
    }

    center.getDeliveredNotifications { notifications in
      let matchingIDs = notifications.compactMap { notification -> String? in
        let content = notification.request.content
        let target = content.userInfo["tunn_target"] as? [String: Any]
        let targetNode = target?["node"] as? String
        let targetTab = target?["tab"] as? String
        let threadID = content.threadIdentifier

        if let node = node, let tab = tab {
          if (targetNode == node && targetTab == tab) || threadID == "\(node):\(tab)" {
            return notification.request.identifier
          }
          return nil
        }
        if let node = node {
          if targetNode == node || threadID.hasPrefix("\(node):") {
            return notification.request.identifier
          }
          return nil
        }
        if let tab = tab {
          if targetTab == tab {
            return notification.request.identifier
          }
          return nil
        }
        return nil
      }
      if !matchingIDs.isEmpty {
        center.removeDeliveredNotifications(withIdentifiers: matchingIDs)
      }
      DispatchQueue.main.async {
        result(nil)
      }
    }
  }

  private func reconcileDeliveredNotifications(arguments: Any?, result: @escaping FlutterResult) {
    guard let args = arguments as? [String: Any],
          let roomID = args["room"] as? String,
          !roomID.isEmpty,
          let onlineNodesList = args["online_nodes"] as? [String],
          !onlineNodesList.isEmpty
    else {
      result(nil)
      return
    }
    let onlineNodes = Set(onlineNodesList.filter { !$0.isEmpty })
    guard !onlineNodes.isEmpty else {
      result(nil)
      return
    }
    let activeAlertIDsList = args["active_alert_ids"] as? [String] ?? []
    let activeAlertIDs = Set(activeAlertIDsList.filter { !$0.isEmpty })
    let center = UNUserNotificationCenter.current()

    center.getDeliveredNotifications { notifications in
      let matchingIDs = notifications.compactMap { notification -> String? in
        let request = notification.request
        if deliveredNotificationShouldRemoveForRoomReconcile(
          userInfo: request.content.userInfo,
          requestIdentifier: request.identifier,
          roomID: roomID,
          onlineNodes: onlineNodes,
          activeAlertIDs: activeAlertIDs
        ) {
          return request.identifier
        }
        return nil
      }
      guard !matchingIDs.isEmpty else {
        DispatchQueue.main.async {
          result(nil)
        }
        return
      }
      center.removeDeliveredNotifications(withIdentifiers: matchingIDs)
      let remainingCount = max(0, notifications.count - matchingIDs.count)
      DispatchQueue.main.async {
        let currentBadge = UIApplication.shared.applicationIconBadgeNumber
        if let targetBadge = desiredBadgeCountAfterRemoval(
          currentBadge: currentBadge,
          removedCount: matchingIDs.count,
          remainingCount: remainingCount
        ) {
          center.setBadgeCount(targetBadge) { _ in
            DispatchQueue.main.async {
              result(nil)
            }
          }
        } else {
          result(nil)
        }
      }
    }
  }

  private func clearBadge(result: @escaping FlutterResult) {
    UNUserNotificationCenter.current().setBadgeCount(0) { _ in
      DispatchQueue.main.async {
        result(nil)
      }
    }
  }

  private func openSettings(result: @escaping FlutterResult) {
    guard let url = URL(string: UIApplication.openSettingsURLString) else {
      result(false)
      return
    }
    DispatchQueue.main.async {
      UIApplication.shared.open(url, options: [:]) { opened in
        result(opened)
      }
    }
  }

  private func extractTapPayload(from userInfo: [AnyHashable: Any]) -> [String: Any]? {
    if let target = userInfo["tunn_target"] as? [String: Any] {
      return target
    }
    if let tunn = userInfo["tunn"] as? [String: Any] {
      var fallback: [String: Any] = [:]
      if let room = tunn["room"] as? String { fallback["room"] = room }
      if let node = tunn["node"] as? String { fallback["node"] = node }
      if let id = tunn["id"] as? String { fallback["id"] = id }
      return fallback.isEmpty ? nil : fallback
    }
    return nil
  }

  /// Accepts the shared-keychain blob in any of the shapes a Dart caller may
  /// send and returns the canonical JSON bytes the extension decodes:
  /// - a positional `[x25519Priv, roomId, nodes]` list (Dart's
  ///   `syncSharedPushKeychain(x25519Priv, roomId, nodes)`),
  /// - a map with camelCase (`x25519Priv` / `roomId`) or the canonical
  ///   snake_case (`x25519_priv` / `room_id`) keys.
  private static func normalizeKeychainBlob(_ object: Any) -> Data? {
    if let list = object as? [Any], list.count == 3,
      let x25519Priv = list[0] as? String,
      let roomID = list[1] as? String,
      let nodes = list[2] as? [String: String]
    {
      return try? JSONSerialization.data(withJSONObject: [
        "x25519_priv": x25519Priv,
        "room_id": roomID,
        "nodes": nodes,
      ])
    }
    guard var map = object as? [String: Any] else { return nil }
    if let value = map.removeValue(forKey: "x25519Priv") { map["x25519_priv"] = value }
    if let value = map.removeValue(forKey: "roomId") { map["room_id"] = value }
    guard JSONSerialization.isValidJSONObject(map) else { return nil }
    return try? JSONSerialization.data(withJSONObject: map)
  }

  private func authorizationStatusString(_ status: UNAuthorizationStatus) -> String {
    switch status {
    case .notDetermined:
      return "notDetermined"
    case .denied:
      return "denied"
    case .authorized:
      return "authorized"
    case .provisional:
      return "provisional"
    case .ephemeral:
      return "ephemeral"
    @unknown default:
      return "unknown"
    }
  }
}
