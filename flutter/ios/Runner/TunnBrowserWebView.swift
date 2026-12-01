import Flutter
import Network
import UIKit
import WebKit

/// A thin `WKWebView` exposed to Flutter as a platform view, configured to dial
/// through the room's in-process SOCKS5 proxy.
///
/// The stock `webview_flutter` plugin does not surface
/// `WKWebsiteDataStore.proxyConfigurations`, so the browser view is built here
/// directly: one `WKWebView` per Flutter view id, a `ProxyConfiguration`
/// carrying the loopback SOCKS5 endpoint and its per-run credentials, and a
/// per-view method channel (`sh.tunn/browser_webview_<id>`) for navigation
/// commands and events.
enum TunnBrowserWebView {
  /// The factory id the Dart side asks for.
  static let viewType = "sh.tunn/browser_webview"

  /// Registers the factory on the engine behind [registry].
  static func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnBrowserWebView") else {
      return
    }
    registrar.register(
      TunnBrowserViewFactory(messenger: registrar.messenger()),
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

/// Owns one `WKWebView` and the method channel that drives it.
final class TunnBrowserPlatformView: NSObject, FlutterPlatformView {
  init(
    frame: CGRect,
    viewId: Int64,
    arguments: Any?,
    messenger: FlutterBinaryMessenger
  ) {
    let params = arguments as? [String: Any] ?? [:]

    let configuration = WKWebViewConfiguration()
    // The default data store keeps cookies and logins on internal dev apps
    // across visits; route its requests through the room's SOCKS5 proxy. The
    // proxy is only configurable from iOS 17 (the deployment target).
    let store = WKWebsiteDataStore.default()
    if let proxy = Self.socksProxy(from: params) {
      store.proxyConfigurations = [proxy]
    }
    configuration.websiteDataStore = store

    webView = WKWebView(frame: frame, configuration: configuration)
    channel = FlutterMethodChannel(
      name: "sh.tunn/browser_webview_\(viewId)",
      binaryMessenger: messenger
    )

    super.init()

    webView.autoresizingMask = [.flexibleWidth, .flexibleHeight]
    // Edge-swipe back/forward, as in every other iOS browser.
    webView.allowsBackForwardNavigationGestures = true
    webView.navigationDelegate = self
    webView.uiDelegate = self
    observeNavigation()

    channel.setMethodCallHandler { [weak self] call, result in
      self?.handle(call, result: result)
    }

    if let initialUrl = params["initialUrl"] as? String,
      let url = URL(string: initialUrl)
    {
      webView.load(URLRequest(url: url))
    }
  }

  private let webView: WKWebView
  private let channel: FlutterMethodChannel
  private var observations: [NSKeyValueObservation] = []

  func view() -> UIView { webView }

  /// Builds the SOCKS5 `ProxyConfiguration` from the creation params, or nil
  /// when no proxy was supplied (the view then dials directly).
  private static func socksProxy(from params: [String: Any]) -> ProxyConfiguration? {
    guard let host = params["proxyHost"] as? String,
      let portNumber = params["proxyPort"] as? Int,
      let port = NWEndpoint.Port(rawValue: UInt16(portNumber))
    else {
      return nil
    }
    let configuration = ProxyConfiguration(
      socksv5Proxy: NWEndpoint.hostPort(host: NWEndpoint.Host(host), port: port)
    )
    if let user = params["proxyUser"] as? String,
      let password = params["proxyPass"] as? String
    {
      configuration.applyCredential(username: user, password: password)
    }
    return configuration
  }

  /// Coalesces every navigation-relevant `WKWebView` property into one
  /// `onNavigationState` event; the Dart controller keeps only the latest.
  private func observeNavigation() {
    observe(\.url)
    observe(\.title)
    observe(\.estimatedProgress)
    observe(\.canGoBack)
    observe(\.canGoForward)
    observe(\.isLoading)
  }

  private func observe<Value>(_ keyPath: KeyPath<WKWebView, Value>) {
    observations.append(
      webView.observe(keyPath, options: [.new]) { [weak self] _, _ in
        self?.emitNavigationState()
      }
    )
  }

  private func emitNavigationState() {
    channel.invokeMethod(
      "onNavigationState",
      arguments: [
        "url": webView.url?.absoluteString ?? "",
        "title": webView.title ?? "",
        "canGoBack": webView.canGoBack,
        "canGoForward": webView.canGoForward,
        "isLoading": webView.isLoading,
        "progress": webView.estimatedProgress,
      ]
    )
  }

  private func emitLoadError(url: String, error: Error) {
    let nsError = error as NSError
    // A cancelled navigation (-999) is what a superseded load reports; it is not
    // a failure the user should see.
    if nsError.code == NSURLErrorCancelled {
      return
    }
    channel.invokeMethod(
      "onLoadError",
      arguments: [
        "url": url,
        "code": nsError.code,
        "message": nsError.localizedDescription,
      ]
    )
  }

  private func handle(_ call: FlutterMethodCall, result: @escaping FlutterResult) {
    switch call.method {
    case "loadUrl":
      guard let args = call.arguments as? [String: Any],
        let urlString = args["url"] as? String,
        let url = URL(string: urlString)
      else {
        result(
          FlutterError(
            code: "bad-url",
            message: "loadUrl needs a {\"url\": String} argument.",
            details: nil
          )
        )
        return
      }
      webView.load(URLRequest(url: url))
      result(nil)
    case "goBack":
      webView.goBack()
      result(nil)
    case "goForward":
      webView.goForward()
      result(nil)
    case "reload":
      webView.reload()
      result(nil)
    case "stopLoading":
      webView.stopLoading()
      result(nil)
    default:
      result(FlutterMethodNotImplemented)
    }
  }
}

extension TunnBrowserPlatformView: WKNavigationDelegate {
  func webView(_ webView: WKWebView, didStartProvisionalNavigation navigation: WKNavigation!) {
    emitNavigationState()
  }

  func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {
    emitNavigationState()
  }

  func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
    emitNavigationState()
  }

  func webView(
    _ webView: WKWebView,
    didFailProvisionalNavigation navigation: WKNavigation!,
    withError error: Error
  ) {
    emitLoadError(url: webView.url?.absoluteString ?? "", error: error)
  }

  func webView(
    _ webView: WKWebView,
    didFail navigation: WKNavigation!,
    withError error: Error
  ) {
    emitLoadError(url: webView.url?.absoluteString ?? "", error: error)
  }
}

extension TunnBrowserPlatformView: WKUIDelegate {
  /// Routes a `target="_blank"` request to the Dart side as an `onOpenNewTab`
  /// event, so the workspace can open (and activate) a real new tab backed by
  /// its own `WKWebView`. A request carrying no URL falls back to loading in
  /// place, since there is nothing to open.
  func webView(
    _ webView: WKWebView,
    createWebViewWith configuration: WKWebViewConfiguration,
    for navigationAction: WKNavigationAction,
    windowFeatures: WKWindowFeatures
  ) -> WKWebView? {
    if navigationAction.targetFrame == nil {
      if let url = navigationAction.request.url {
        channel.invokeMethod("onOpenNewTab", arguments: ["url": url.absoluteString])
      } else {
        webView.load(navigationAction.request)
      }
    }
    return nil
  }

  /// Shows `window.alert(message)` as a native alert. Without this WebKit
  /// silently dismisses the dialog and `alert()` returns immediately.
  func webView(
    _ webView: WKWebView,
    runJavaScriptAlertPanelWithMessage message: String,
    initiatedByFrame frame: WKFrameInfo,
    completionHandler: @escaping () -> Void
  ) {
    let completion = JavaScriptDialogCompletion<Void> { _ in completionHandler() }
    let alert = UIAlertController(
      title: Self.dialogTitle(for: frame),
      message: message,
      preferredStyle: .alert
    )
    alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in
      completion.resolve(())
    })
    present(alert, orResolve: { completion.resolve(()) })
  }

  /// Shows `window.confirm(message)` as a native alert with Cancel/OK, so a
  /// destructive button guarded by `confirm()` no longer gets a silent `false`.
  func webView(
    _ webView: WKWebView,
    runJavaScriptConfirmPanelWithMessage message: String,
    initiatedByFrame frame: WKFrameInfo,
    completionHandler: @escaping (Bool) -> Void
  ) {
    let completion = JavaScriptDialogCompletion(completionHandler)
    let alert = UIAlertController(
      title: Self.dialogTitle(for: frame),
      message: message,
      preferredStyle: .alert
    )
    alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in
      completion.resolve(false)
    })
    alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in
      completion.resolve(true)
    })
    present(alert, orResolve: { completion.resolve(false) })
  }

  /// Shows `window.prompt(prompt, defaultText)` as a native alert with a text
  /// field, so interactive admin panels that ask for a value keep working.
  func webView(
    _ webView: WKWebView,
    runJavaScriptTextInputPanelWithPrompt prompt: String,
    defaultText: String?,
    initiatedByFrame frame: WKFrameInfo,
    completionHandler: @escaping (String?) -> Void
  ) {
    let completion = JavaScriptDialogCompletion(completionHandler)
    let alert = UIAlertController(
      title: Self.dialogTitle(for: frame),
      message: prompt,
      preferredStyle: .alert
    )
    alert.addTextField { textField in
      textField.text = defaultText
    }
    alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in
      completion.resolve(nil)
    })
    alert.addAction(UIAlertAction(title: "OK", style: .default) { [weak alert] _ in
      completion.resolve(alert?.textFields?.first?.text)
    })
    present(alert, orResolve: { completion.resolve(nil) })
  }

  /// The origin to show as the dialog title: the frame's host, or a generic
  /// label when the frame has no URL yet (e.g. `about:blank`).
  private static func dialogTitle(for frame: WKFrameInfo) -> String {
    frame.request.url?.host ?? "Page"
  }

  /// Presents `alert`, resolving the JS dialog completion with its safe default
  /// when no controller can present it.
  ///
  /// WebKit raises an uncatchable `NSInternalInconsistencyException` if a JS
  /// dialog's completion handler is never called, so every path — including
  /// "the web view is not in a window" — must resolve it exactly once.
  private func present(_ alert: UIAlertController, orResolve fallback: () -> Void) {
    guard let presenter = topmostViewController() else {
      fallback()
      return
    }
    presenter.present(alert, animated: true)
  }

  /// The topmost controller that can present an alert, walking any controllers
  /// already presented on the web view's window.
  private func topmostViewController() -> UIViewController? {
    var controller = webView.window?.rootViewController
    while let presented = controller?.presentedViewController {
      controller = presented
    }
    return controller
  }
}

/// Wraps a WebKit JavaScript-dialog completion handler so it can be invoked at
/// most once: WebKit throws an uncatchable `NSInternalInconsistencyException`
/// when a handler is called twice, and equally when it is never called.
private final class JavaScriptDialogCompletion<Value> {
  private var handler: ((Value) -> Void)?

  init(_ handler: @escaping (Value) -> Void) {
    self.handler = handler
  }

  /// Runs the wrapped handler, ignoring any later call.
  func resolve(_ value: Value) {
    guard let handler = handler else { return }
    self.handler = nil
    handler(value)
  }
}
