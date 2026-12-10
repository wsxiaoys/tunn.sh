import Flutter
import UIKit
import UserNotifications

@main
@objc class AppDelegate: FlutterAppDelegate, FlutterImplicitEngineDelegate {
  /// Short background grace window so a brief app switch (~30 s) keeps the live
  /// terminal socket warm without dropping and rebuilding it. The keepalive
  /// cadence (`PingInterval` in `internal/dial`) is intentionally unchanged:
  /// keeping the process unsuspended for this bounded window lets existing
  /// keepalives hold the socket open without scheduling reconnect or probe work
  /// during the grace, before handing off to the 15-minute resume grace once
  /// the window elapses or iOS expires the task.
  private let backgroundGraceSeconds: TimeInterval = 30

  private let pushBridge = TunnPushBridge()
  private let networkPathMonitor = TunnNetworkPathMonitor()
  private let feedbackBridge = TunnFeedbackBridge()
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
  }

  func handleSceneDidBecomeActive() {
    endBackgroundGraceTask(on: .shared)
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
    if pushBridge.handleDeepLink(url) {
      return true
    }
    return super.application(app, open: url, options: options)
  }

  func handleDeepLink(_ url: URL) {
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

/// Bridges iOS screenshot notifications (`sh.tunn.app/screenshot_events`) and
/// redacted device metadata (`sh.tunn.app/feedback_device_info`) to Flutter.
private final class TunnFeedbackBridge: NSObject, FlutterStreamHandler {
  private var eventChannel: FlutterEventChannel?
  private var methodChannel: FlutterMethodChannel?
  private var eventSink: FlutterEventSink?
  private var screenshotObserver: NSObjectProtocol?

  deinit {
    stopObservingScreenshots()
  }

  func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnFeedbackBridge") else {
      return
    }
    let messenger = registrar.messenger()

    let events = FlutterEventChannel(
      name: "sh.tunn.app/screenshot_events",
      binaryMessenger: messenger
    )
    events.setStreamHandler(self)
    eventChannel = events

    let methods = FlutterMethodChannel(
      name: "sh.tunn.app/feedback_device_info",
      binaryMessenger: messenger
    )
    methods.setMethodCallHandler { [weak self] call, result in
      guard call.method == "getDeviceInfo" else {
        result(FlutterMethodNotImplemented)
        return
      }
      result(self?.deviceInfoDictionary() ?? [:])
    }
    methodChannel = methods
  }

  func onListen(
    withArguments arguments: Any?,
    eventSink events: @escaping FlutterEventSink
  ) -> FlutterError? {
    stopObservingScreenshots()
    eventSink = events
    screenshotObserver = NotificationCenter.default.addObserver(
      forName: UIApplication.userDidTakeScreenshotNotification,
      object: nil,
      queue: .main
    ) { [weak self] _ in
      self?.eventSink?(true)
    }
    return nil
  }

  func onCancel(withArguments arguments: Any?) -> FlutterError? {
    stopObservingScreenshots()
    eventSink = nil
    return nil
  }

  private func stopObservingScreenshots() {
    if let observer = screenshotObserver {
      NotificationCenter.default.removeObserver(observer)
      screenshotObserver = nil
    }
  }

  private func deviceInfoDictionary() -> [String: String] {
    let info = Bundle.main.infoDictionary
    let appVersion = (info?["CFBundleShortVersionString"] as? String) ?? ""
    let buildNumber = (info?["CFBundleVersion"] as? String) ?? ""
    let osVersion = UIDevice.current.systemVersion
    let deviceModel = hardwareModelIdentifier() ?? UIDevice.current.model
    return [
      "platform": "ios",
      "appVersion": appVersion,
      "buildNumber": buildNumber,
      "osVersion": osVersion,
      "deviceModel": deviceModel,
    ]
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
