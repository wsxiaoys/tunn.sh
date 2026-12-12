import Flutter
import UIKit

/// A thin `WKWebView` exposed to Flutter as a platform view, configured to dial
/// through the room's in-process SOCKS5 proxy.
///
/// The stock `webview_flutter` plugin does not surface
/// `WKWebsiteDataStore.proxyConfigurations`, so the browser view is built here
/// directly: one `WKWebView` per Flutter view id, a `ProxyConfiguration`
/// carrying the loopback SOCKS5 endpoint and its per-run credentials, and
/// per-view Pigeon channels (`TunnBrowserHostApi` / `TunnBrowserFlutterApi`
/// suffixed by `viewId`) for navigation commands and events.
enum TunnBrowserWebView {
  /// The factory id the Dart side asks for.
  static let viewType = "sh.tunn/browser_webview"

  /// Registers the factory and the Dev Preview view-pool host channel on the
  /// engine behind [registry].
  static func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnBrowserWebView") else {
      return
    }
    let messenger = registrar.messenger()
    TunnBrowserViewPool.shared.attach(messenger: messenger)
    TunnBrowserViewPoolHostApiSetup.setUp(
      binaryMessenger: messenger,
      api: TunnBrowserViewPool.shared
    )
    registrar.register(
      TunnBrowserViewFactory(messenger: messenger),
      withId: viewType
    )
  }
}

/// Creates one `TunnBrowserPlatformView` per requested view id.
final class TunnBrowserViewFactory: NSObject, FlutterPlatformViewFactory {
  init(messenger: FlutterBinaryMessenger) {
    self.messenger = messenger
    super.init()
  }

  private let messenger: FlutterBinaryMessenger

  func create(
    withFrame frame: CGRect,
    viewIdentifier viewId: Int64,
    arguments args: Any?
  ) -> FlutterPlatformView {
    TunnBrowserPlatformView(
      frame: frame,
      viewId: viewId,
      arguments: args,
      messenger: messenger
    )
  }

  func createArgsCodec() -> FlutterMessageCodec & NSObjectProtocol {
    FlutterStandardMessageCodec.sharedInstance()
  }
}
