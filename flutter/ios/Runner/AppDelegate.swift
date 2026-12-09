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

  override func applicationDidEnterBackground(_ application: UIApplication) {
    beginBackgroundGraceTask(on: application)
    // Must call super: FlutterAppDelegate forwards lifecycle transitions to
    // Flutter's engine (didChangeAppLifecycleState); skipping it silently
    // breaks the Dart resume path.
    super.applicationDidEnterBackground(application)
  }

  override func applicationWillEnterForeground(_ application: UIApplication) {
    endBackgroundGraceTask(on: application)
    // Must call super so FlutterAppDelegate delivers foreground notifications
    // to the Flutter engine and plugins.
    super.applicationWillEnterForeground(application)
  }

  override func applicationDidBecomeActive(_ application: UIApplication) {
    endBackgroundGraceTask(on: application)
    // Must call super so FlutterAppDelegate delivers active-state
    // notifications to the Flutter engine and plugins.
    super.applicationDidBecomeActive(application)
  }

  override func applicationWillTerminate(_ application: UIApplication) {
    endBackgroundGraceTask(on: application)
    // Must call super so FlutterAppDelegate delivers termination notifications
    // to the Flutter engine and plugins.
    super.applicationWillTerminate(application)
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
        DispatchQueue.main.async {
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
