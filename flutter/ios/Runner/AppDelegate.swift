import Flutter
import UIKit
import UserNotifications

@main
@objc class AppDelegate: FlutterAppDelegate, FlutterImplicitEngineDelegate {
  /// Short background grace window so a brief app switch (~30 s) keeps the live
  /// terminal socket warm without dropping and rebuilding it. The keepalive
  /// cadence (`PingInterval` in `internal/x/link/dial`) is intentionally unchanged:
  /// keeping the process unsuspended for this bounded window lets existing
  /// keepalives hold the socket open without scheduling reconnect or probe work
  /// during the grace, before handing off to the 15-minute resume grace once
  /// the window elapses or iOS expires the task.
  private let backgroundGraceSeconds: TimeInterval = 30

  private let pushBridge = TunnPushBridge()
  private let externalUrlBridge = TunnExternalUrlBridge()
  private let networkPathMonitor = TunnNetworkPathMonitor()
  private let feedbackBridge = TunnFeedbackBridge()
  private let shareBridge = TunnShareBridge()
  private let vpnBridge = TunnVpnBridge()
  private var backgroundGraceTask: UIBackgroundTaskIdentifier = .invalid
  private var backgroundGraceEndWorkItem: DispatchWorkItem?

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

  // MARK: - Scene life-cycle grace hooks
  //
  // The app adopts the UIKit scene life cycle (Info.plist `UIApplicationSceneManifest` ->
  // `SceneDelegate`), so UIKit does NOT call the UIApplicationDelegate
  // background/foreground/active overrides on iOS 13+. SceneDelegate forwards the scene
  // transitions here instead.
  func handleSceneDidEnterBackground() {
    beginBackgroundGraceTask(on: .shared)
  }

  func handleSceneWillEnterForeground() {
    endBackgroundGraceTask(on: .shared)
    vpnBridge.refreshLiveStatus()
  }

  func handleSceneDidBecomeActive() {
    endBackgroundGraceTask(on: .shared)
    vpnBridge.refreshLiveStatus()
  }

  private func beginBackgroundGraceTask(on application: UIApplication) {
    var newTaskID: UIBackgroundTaskIdentifier = .invalid
    newTaskID = application.beginBackgroundTask(
      withName: "sh.tunn.backgroundGrace"
    ) { [weak self] in
      let expiredID = newTaskID
      if Thread.isMainThread {
        self?.endBackgroundGraceTask(on: application, matching: expiredID)
      } else {
        DispatchQueue.main.sync {
          self?.endBackgroundGraceTask(on: application, matching: expiredID)
        }
      }
    }
    guard newTaskID != .invalid else {
      return
    }
    let oldTaskID = backgroundGraceTask
    backgroundGraceEndWorkItem?.cancel()
    backgroundGraceTask = newTaskID
    let workItem = DispatchWorkItem { [weak self] in
      self?.endBackgroundGraceTask(on: application, matching: newTaskID)
    }
    backgroundGraceEndWorkItem = workItem
    DispatchQueue.main.asyncAfter(deadline: .now() + backgroundGraceSeconds, execute: workItem)
    if oldTaskID != .invalid {
      application.endBackgroundTask(oldTaskID)
    }
  }

  private func endBackgroundGraceTask(
    on application: UIApplication,
    matching expectedID: UIBackgroundTaskIdentifier? = nil
  ) {
    let currentID = backgroundGraceTask
    guard currentID != .invalid else {
      backgroundGraceEndWorkItem?.cancel()
      backgroundGraceEndWorkItem = nil
      return
    }
    if let expectedID = expectedID, expectedID != currentID {
      return
    }
    backgroundGraceEndWorkItem?.cancel()
    backgroundGraceEndWorkItem = nil
    backgroundGraceTask = .invalid
    application.endBackgroundTask(currentID)
  }

  override func application(
    _ app: UIApplication,
    open url: URL,
    options: [UIApplication.OpenURLOptionsKey: Any] = [:]
  ) -> Bool {
    if shareBridge.handleDeepLink(url) {
      return true
    }
    if pushBridge.handleDeepLink(url) {
      return true
    }
    return super.application(app, open: url, options: options)
  }

  func handleDeepLink(_ url: URL) {
    if shareBridge.handleDeepLink(url) {
      return
    }
    _ = pushBridge.handleDeepLink(url)
  }

  func handleUserActivity(_ userActivity: NSUserActivity) {
    guard userActivity.activityType == NSUserActivityTypeBrowsingWeb,
          let url = userActivity.webpageURL else { return }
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
    networkPathMonitor.register(with: engineBridge.pluginRegistry)
    feedbackBridge.register(with: engineBridge.pluginRegistry)
    shareBridge.register(with: engineBridge.pluginRegistry)
    vpnBridge.register(with: engineBridge.pluginRegistry)
  }

  /// Registers Pigeon's `TunnExternalUrlHostApi` (`lib/core/platform/external_url_opener.dart`):
  /// hands a tapped terminal link to the system browser — the same
  /// `UIApplication.shared.open` handoff the in-app Browser uses for
  /// `mailto:`/`tel:` (TunnBrowserWebView.swift). Only http/https is accepted.
  private func registerExternalUrlChannel(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnExternalUrl") else {
      return
    }
    TunnExternalUrlHostApiSetup.setUp(
      binaryMessenger: registrar.messenger(),
      api: externalUrlBridge
    )
  }
}

private final class TunnExternalUrlBridge: TunnExternalUrlHostApi {
  func open(url raw: String) async throws -> Bool {
    guard let url = URL(string: raw),
      let scheme = url.scheme?.lowercased(),
      scheme == "http" || scheme == "https"
    else {
      return false
    }
    return await withCheckedContinuation { continuation in
      DispatchQueue.main.async {
        UIApplication.shared.open(url, options: [:]) { opened in
          continuation.resume(returning: opened)
        }
      }
    }
  }
}

/// Bridges iOS screenshot notifications and redacted device metadata to Flutter
/// via Pigeon's `TunnFeedbackHostApi` and `TunnFeedbackEventApi`.
private final class TunnFeedbackBridge: ScreenshotEventsStreamHandler, TunnFeedbackHostApi {
  private var eventChannel: ScreenshotEventsEventChannel?
  private var eventSink: PigeonEventSink<Bool>?
  private var screenshotObserver: NSObjectProtocol?

  deinit {
    stopObservingScreenshots()
  }

  func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnFeedbackBridge") else {
      return
    }
    let messenger = registrar.messenger()
    eventChannel?.setStreamHandler(nil)
    eventChannel = ScreenshotEventsStreamHandler.register(
      with: messenger,
      streamHandler: self
    )
    TunnFeedbackHostApiSetup.setUp(binaryMessenger: messenger, api: self)
  }

  override func onListen(
    withArguments arguments: Any?,
    sink: PigeonEventSink<Bool>
  ) {
    stopObservingScreenshots()
    eventSink = sink
    screenshotObserver = NotificationCenter.default.addObserver(
      forName: UIApplication.userDidTakeScreenshotNotification,
      object: nil,
      queue: .main
    ) { [weak self] _ in
      self?.eventSink?.success(true)
    }
  }

  override func onCancel(withArguments arguments: Any?) {
    stopObservingScreenshots()
    eventSink = nil
  }

  func getDeviceInfo() throws -> BridgeFeedbackDeviceInfo {
    let info = Bundle.main.infoDictionary
    let appVersion = (info?["CFBundleShortVersionString"] as? String) ?? ""
    let buildNumber = (info?["CFBundleVersion"] as? String) ?? ""
    let osVersion = UIDevice.current.systemVersion
    let deviceModel = hardwareModelIdentifier() ?? UIDevice.current.model
    return BridgeFeedbackDeviceInfo(
      platform: "ios",
      appVersion: appVersion,
      buildNumber: buildNumber,
      osVersion: osVersion,
      deviceModel: deviceModel
    )
  }

  private func stopObservingScreenshots() {
    if let observer = screenshotObserver {
      NotificationCenter.default.removeObserver(observer)
      screenshotObserver = nil
    }
  }

  private func hardwareModelIdentifier() -> String? {
    var systemInfo = utsname()
    guard uname(&systemInfo) == 0 else {
      return nil
    }
    let identifier = withUnsafePointer(to: &systemInfo.machine) {
      $0.withMemoryRebound(to: CChar.self, capacity: Int(_SYS_NAMELEN)) {
        String(cString: $0)
      }
    }
    let trimmed = identifier.trimmingCharacters(in: .whitespacesAndNewlines)
    return trimmed.isEmpty ? nil : trimmed
  }
}
