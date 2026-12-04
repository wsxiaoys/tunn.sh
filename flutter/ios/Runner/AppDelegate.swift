import Flutter
import UIKit
import UserNotifications

@main
@objc class AppDelegate: FlutterAppDelegate, FlutterImplicitEngineDelegate {
  private var pushChannel: FlutterMethodChannel?
  private var apnsTokenHex: String?
  private var pendingInitialBox: String?

  override func application(
    _ application: UIApplication,
    didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]?
  ) -> Bool {
    UNUserNotificationCenter.current().delegate = self
    if let remote = launchOptions?[.remoteNotification] as? [AnyHashable: Any],
      let box = remote["tunn_box"] as? String,
      !box.isEmpty
    {
      pendingInitialBox = box
    }
    return super.application(application, didFinishLaunchingWithOptions: launchOptions)
  }

  func didInitializeImplicitFlutterEngine(_ engineBridge: FlutterImplicitEngineBridge) {
    GeneratedPluginRegistrant.register(with: engineBridge.pluginRegistry)
    TunnBrowserWebView.register(with: engineBridge.pluginRegistry)
    registerExternalUrlChannel(with: engineBridge.pluginRegistry)
    registerPushChannel(with: engineBridge.pluginRegistry)
  }

  /// `sh.tunn/push` (`lib/features/alerts/data/method_channel_push_token_source.dart`):
  /// requests APNs permission, forwards device tokens to Dart, suppresses
  /// foreground banners (so Dart avoids double-alerting), and hands tapped
  /// sealed boxes to Dart for decryption and tab deep-linking.
  private func registerPushChannel(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnPush") else {
      return
    }
    let channel = FlutterMethodChannel(
      name: "sh.tunn/push",
      binaryMessenger: registrar.messenger()
    )
    pushChannel = channel
    channel.setMethodCallHandler { [weak self] call, result in
      guard let self = self else {
        result(nil)
        return
      }
      switch call.method {
      case "requestAuthorization":
        UNUserNotificationCenter.current().requestAuthorization(
          options: [.alert, .badge, .sound]
        ) { granted, _ in
          if granted {
            DispatchQueue.main.async {
              UIApplication.shared.registerForRemoteNotifications()
            }
          }
          DispatchQueue.main.async {
            result(granted)
          }
        }
      case "getToken":
        result(self.apnsTokenHex)
      case "getInitialNotification":
        let box = self.pendingInitialBox
        self.pendingInitialBox = nil
        result(box)
      default:
        result(FlutterMethodNotImplemented)
      }
    }
  }

  override func application(
    _ application: UIApplication,
    didRegisterForRemoteNotificationsWithDeviceToken deviceToken: Data
  ) {
    let hex = deviceToken.map { String(format: "%02x", $0) }.joined()
    apnsTokenHex = hex
    DispatchQueue.main.async { [weak self] in
      self?.pushChannel?.invokeMethod("onToken", arguments: hex)
    }
    super.application(application, didRegisterForRemoteNotificationsWithDeviceToken: deviceToken)
  }

  override func application(
    _ application: UIApplication,
    didFailToRegisterForRemoteNotificationsWithError error: Error
  ) {
    super.application(application, didFailToRegisterForRemoteNotificationsWithError: error)
  }

  override func userNotificationCenter(
    _ center: UNUserNotificationCenter,
    willPresent notification: UNNotification,
    withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void
  ) {
    let userInfo = notification.request.content.userInfo
    if let box = userInfo["tunn_box"] as? String, !box.isEmpty {
      DispatchQueue.main.async { [weak self] in
        self?.pushChannel?.invokeMethod("onNotificationReceived", arguments: box)
      }
      // Suppress system banner while foregrounded: Dart runs the shared
      // suppression/prefs policy so connected-state alerts never double-fire.
      completionHandler([])
      return
    }
    super.userNotificationCenter(center, willPresent: notification, withCompletionHandler: completionHandler)
  }

  override func userNotificationCenter(
    _ center: UNUserNotificationCenter,
    didReceive response: UNNotificationResponse,
    withCompletionHandler completionHandler: @escaping () -> Void
  ) {
    let userInfo = response.notification.request.content.userInfo
    if let box = userInfo["tunn_box"] as? String, !box.isEmpty {
      if pushChannel != nil {
        DispatchQueue.main.async { [weak self] in
          self?.pushChannel?.invokeMethod("onNotificationTapped", arguments: box)
        }
      } else {
        pendingInitialBox = box
      }
      completionHandler()
      return
    }
    super.userNotificationCenter(center, didReceive: response, withCompletionHandler: completionHandler)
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
