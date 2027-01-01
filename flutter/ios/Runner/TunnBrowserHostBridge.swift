import CoreFoundation
import Flutter
import UIKit
import WebKit

/// Weak forwarding adapter so `TunnBrowserHostApiSetup.setUp`'s strong capture
/// of `api` does not retain `TunnBrowserPlatformView` and prevent `deinit`.
final class WeakBrowserHostApiAdapter: TunnBrowserHostApi {
  weak var target: TunnBrowserPlatformView?

  init(target: TunnBrowserPlatformView) {
    self.target = target
  }

  func loadUrl(url: String) throws {
    try target?.loadUrl(url: url)
  }

  func goBack() throws {
    target?.goBack()
  }

  func goForward() throws {
    target?.goForward()
  }

  func reload() throws {
    target?.reload()
  }

  func stopLoading() throws {
    target?.stopLoading()
  }

  func findInPage(query: String, forward: Bool) async throws -> BridgeBrowserFindResult {
    guard let target = target else {
      return BridgeBrowserFindResult(activeMatch: 0, totalMatches: 0)
    }
    return try await target.findInPage(query: query, forward: forward)
  }

  func clearFindInPage() async throws {
    await target?.clearFindInPage()
  }

  func setPageZoom(zoom: Double) throws {
    target?.setPageZoom(zoom: zoom)
  }

  func clearSiteData() async throws {
    await target?.clearSiteData()
  }

  func updateProxy(proxy: BridgeBrowserProxyConfig) async throws {
    try await target?.updateProxy(proxy: proxy)
  }

  func evaluateJavaScript(script: String) async throws -> String? {
    await target?.evaluateJavaScript(script: script)
  }

  func takeSnapshot() async throws -> FlutterStandardTypedData? {
    await target?.takeSnapshot()
  }
}

// MARK: - Host API commands (invoked via WeakBrowserHostApiAdapter)

extension TunnBrowserPlatformView {
  /// Clamps a requested page zoom factor to the supported `[0.5, 3.0]` range.
  static func clampedPageZoom(_ zoom: Double) -> CGFloat {
    CGFloat(min(max(zoom, 0.5), 3.0))
  }

  /// Formats a `WKWebView.evaluateJavaScript` result into the string returned
  /// over Pigeon (or `nil` for `nil` / `NSNull`).
  static func formatJavaScriptResult(_ value: Any?) -> String? {
    guard let value = value, !(value is NSNull) else {
      return nil
    }
    if let str = value as? String {
      return str
    }
    if let num = value as? NSNumber, CFGetTypeID(num) == CFBooleanGetTypeID() {
      return num.boolValue ? "true" : "false"
    }
    if JSONSerialization.isValidJSONObject(value),
      let data = try? JSONSerialization.data(withJSONObject: value),
      let json = String(data: data, encoding: .utf8)
    {
      return json
    }
    return String(describing: value)
  }

  /// Parses the dictionary returned by `window.__tunnFind.search(...)` into a
  /// `BridgeBrowserFindResult`.
  static func parseFindResult(_ value: Any?) -> BridgeBrowserFindResult {
    let reply = value as? [String: Any]
    return BridgeBrowserFindResult(
      activeMatch: (reply?["activeMatch"] as? NSNumber)?.int64Value ?? 0,
      totalMatches: (reply?["totalMatches"] as? NSNumber)?.int64Value ?? 0
    )
  }

  func loadUrl(url urlString: String) throws {
    guard let url = BrowserNavigationPolicy.validLoadUrl(urlString) else {
      throw BrowserBridgeError(
        code: "bad-url",
        message: "loadUrl needs a valid URL string.",
        details: nil
      )
    }
    routeLoadURL(url, urlString: urlString, resetReloadGuard: true)
  }

  func goBack() {
    pendingFragmentTargetURL = nil
    resetReusedFragmentSwitch()
    fragmentNavigationGeneration += 1
    webView.goBack()
  }

  func goForward() {
    pendingFragmentTargetURL = nil
    resetReusedFragmentSwitch()
    fragmentNavigationGeneration += 1
    webView.goForward()
  }

  func reload() {
    requestReload()
  }

  func stopLoading() {
    hasProvisionalNavigation = false
    pendingFragmentTargetURL = nil
    resetReusedFragmentSwitch()
    fragmentNavigationGeneration += 1
    webView.scrollView.refreshControl?.endRefreshing()
    webView.stopLoading()
  }

  /// Runs the find helper against [query], stepping [forward] or back, and
  /// returns `BridgeBrowserFindResult`.
  @MainActor
  func findInPage(
    query: String,
    forward: Bool
  ) async throws -> BridgeBrowserFindResult {
    guard
      let data = try? JSONSerialization.data(withJSONObject: [query, forward]),
      let arguments = String(data: data, encoding: .utf8)
    else {
      return BridgeBrowserFindResult(activeMatch: 0, totalMatches: 0)
    }
    let script =
      "\(TunnBrowserScripts.findHelperScript)\nwindow.__tunnFind.search.apply(null, \(arguments));"
    return try await withCheckedThrowingContinuation { continuation in
      webView.evaluateJavaScript(script) { value, error in
        if let error = error {
          continuation.resume(
            throwing: BrowserBridgeError(
              code: "find-failed",
              message: error.localizedDescription,
              details: nil
            )
          )
          return
        }
        continuation.resume(returning: Self.parseFindResult(value))
      }
    }
  }

  @MainActor
  func clearFindInPage() async {
    await withCheckedContinuation { continuation in
      webView.evaluateJavaScript(TunnBrowserScripts.findClearCall) { _, _ in
        continuation.resume()
      }
    }
  }

  func setPageZoom(zoom: Double) {
    webView.pageZoom = Self.clampedPageZoom(zoom)
  }

  @MainActor
  func clearSiteData() async {
    await withCheckedContinuation { continuation in
      WKWebsiteDataStore.default().removeData(
        ofTypes: WKWebsiteDataStore.allWebsiteDataTypes(),
        modifiedSince: .distantPast
      ) {
        continuation.resume()
      }
    }
  }

  @MainActor
  func updateProxy(proxy: BridgeBrowserProxyConfig) throws {
    guard let portNumber = Int(exactly: proxy.port) else {
      throw BrowserBridgeError(
        code: "bad-proxy",
        message: "updateProxy needs a valid host and port.",
        details: nil
      )
    }
    switch BrowserProxyConfig.proxyDecision(host: proxy.host, portNumber: portNumber) {
    case .direct:
      // An empty host with port 0 clears WKWebsiteDataStore's proxy
      // configuration so traffic flows directly through the OS stack (used when
      // System VPN mode is active and handles routing at L3).
      dataStore.proxyConfigurations = []
      isProxyReady = true
      flushPendingLoadIfReady()
    case .proxy(let proxyConfig):
      // The room's SOCKS5 engine re-bound its loopback listener on a foreground
      // resume and the port may have changed; re-point this view at the new
      // endpoint. WebKit reads the proxy when a load starts, so the new port
      // takes effect on the next navigation (or reload).
      dataStore.proxyConfigurations = [proxyConfig]
      isProxyReady = true
      flushPendingLoadIfReady()
    case .invalid:
      // Reject malformed proxy updates without clearing or modifying the shared
      // WKWebsiteDataStore.default().proxyConfigurations.
      throw BrowserBridgeError(
        code: "bad-proxy",
        message: "updateProxy needs a valid host and port.",
        details: nil
      )
    }
  }

  @MainActor
  func evaluateJavaScript(script: String) async -> String? {
    await withCheckedContinuation { continuation in
      webView.evaluateJavaScript(script) { value, error in
        if error != nil {
          continuation.resume(returning: nil)
          return
        }
        continuation.resume(returning: Self.formatJavaScriptResult(value))
      }
    }
  }

  @MainActor
  func takeSnapshot() async -> FlutterStandardTypedData? {
    guard !webView.bounds.isEmpty else {
      return nil
    }
    return await withCheckedContinuation { continuation in
      webView.takeSnapshot(with: nil) { image, error in
        guard error == nil, let data = image?.pngData() else {
          continuation.resume(returning: nil)
          return
        }
        continuation.resume(returning: FlutterStandardTypedData(bytes: data))
      }
    }
  }
}
