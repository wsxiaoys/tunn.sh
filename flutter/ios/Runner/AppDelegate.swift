import Flutter
import UIKit

@main
@objc class AppDelegate: FlutterAppDelegate, FlutterImplicitEngineDelegate {
  override func application(
    _ application: UIApplication,
    didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]?
  ) -> Bool {
    return super.application(application, didFinishLaunchingWithOptions: launchOptions)
  }

  func didInitializeImplicitFlutterEngine(_ engineBridge: FlutterImplicitEngineBridge) {
    GeneratedPluginRegistrant.register(with: engineBridge.pluginRegistry)
    TunnBrowserWebView.register(with: engineBridge.pluginRegistry)
    registerExternalUrlChannel(with: engineBridge.pluginRegistry)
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
