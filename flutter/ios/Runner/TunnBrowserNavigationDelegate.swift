import CoreFoundation
import Foundation
import Network
import UIKit
import WebKit

/// Tri-state decision for proxy parameters supplied at platform-view creation
/// or updated over the host bridge.
enum BrowserInitialProxyDecision {
  /// Explicit direct mode (no proxy supplied, or empty host with port 0).
  case direct
  /// Valid SOCKS5 proxy configuration to install on `WKWebsiteDataStore`.
  case proxy(ProxyConfiguration)
  /// Malformed proxy parameters; callers must fail closed without touching
  /// shared `WKWebsiteDataStore.default().proxyConfigurations`.
  case invalid
}

/// Builds the SOCKS5 `ProxyConfiguration` used by `WKWebsiteDataStore`.
enum BrowserProxyConfig {
  /// Parses platform-view creation params into `.direct`, `.proxy`, or
  /// `.invalid` (mirroring Android's `TunnBrowserWebView.parseInitialProxyParams`).
  ///
  /// Rejects non-string hosts, non-integer or `CFBoolean`/`Bool` ports bridged
  /// from `NSNumber`, interior whitespace in the host, and half-specified or
  /// out-of-range host/port pairs.
  static func initialProxyDecision(from params: [String: Any]) -> BrowserInitialProxyDecision {
    let host: String
    if let rawHost = params["proxyHost"], !(rawHost is NSNull) {
      guard let stringHost = rawHost as? String else {
        return .invalid
      }
      host = stringHost
    } else {
      host = ""
    }

    let portNumber: Int
    if let rawPort = params["proxyPort"], !(rawPort is NSNull) {
      guard let parsedPort = parsePortNumber(rawPort) else {
        return .invalid
      }
      portNumber = parsedPort
    } else {
      portNumber = 0
    }

    return proxyDecision(host: host, portNumber: portNumber)
  }

  /// Classifies an explicit `(host, portNumber)` pair (from `creationParams`
  /// or `updateProxy`) into `.direct`, `.proxy`, or `.invalid`.
  static func proxyDecision(
    host: String,
    portNumber: Int
  ) -> BrowserInitialProxyDecision {
    let trimmedHost = host.trimmingCharacters(in: .whitespacesAndNewlines)
    if trimmedHost.isEmpty && portNumber == 0 {
      return .direct
    }
    guard let config = socksProxy(host: trimmedHost, portNumber: portNumber) else {
      return .invalid
    }
    return .proxy(config)
  }

  /// Applies an initial proxy decision to `store` and returns whether the view
  /// is proxy-ready. On `.invalid`, `store.proxyConfigurations` is left
  /// untouched so malformed params on one tab never strip the SOCKS5 proxy from
  /// other active tabs sharing `WKWebsiteDataStore.default()`.
  static func applyInitialProxyDecision(
    _ decision: BrowserInitialProxyDecision,
    to store: WKWebsiteDataStore
  ) -> Bool {
    switch decision {
    case .direct:
      store.proxyConfigurations = []
      return true
    case .proxy(let config):
      store.proxyConfigurations = [config]
      return true
    case .invalid:
      return false
    }
  }

  /// Builds the SOCKS5 `ProxyConfiguration` from the creation params, or nil
  /// when no proxy was supplied or the params are invalid.
  static func socksProxy(from params: [String: Any]) -> ProxyConfiguration? {
    switch initialProxyDecision(from: params) {
    case .proxy(let config):
      return config
    case .direct, .invalid:
      return nil
    }
  }

  static func socksProxy(
    host: String,
    portNumber: Int
  ) -> ProxyConfiguration? {
    let trimmedHost = host.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !trimmedHost.isEmpty,
      trimmedHost.rangeOfCharacter(from: .whitespacesAndNewlines) == nil,
      let rawPort = UInt16(exactly: portNumber),
      rawPort > 0,
      let port = NWEndpoint.Port(rawValue: rawPort)
    else {
      return nil
    }
    return ProxyConfiguration(
      socksv5Proxy: NWEndpoint.hostPort(host: NWEndpoint.Host(trimmedHost), port: port)
    )
  }

  /// Parses an integer port value from Flutter's `StandardMessageCodec`,
  /// explicitly rejecting `Bool` / `CFBoolean` (`NSNumber(value: true)` would
  /// otherwise bridge as `Int(1)`) and floating-point numbers.
  private static func parsePortNumber(_ raw: Any) -> Int? {
    guard let num = raw as? NSNumber else {
      return nil
    }
    guard CFGetTypeID(num) != CFBooleanGetTypeID(),
      !CFNumberIsFloatType(num)
    else {
      return nil
    }
    return Int(exactly: num)
  }
}

/// Pure decision for how a newly recreated `WKWebView` recovers after its
/// parked WebContent process was terminated.
enum BrowserRecreateDecision {
  case restoreInteractionState(state: Any, lastRequestedURL: String)
  case loadURL(url: URL, urlString: String)
  case none

  /// A snapshot is only usable when the parked view had committed a URL, we
  /// know which one, and it is the one being opened now; otherwise load the
  /// first non-empty of `initialUrl` or `savedLastURL` if it passes
  /// `BrowserNavigationPolicy.validLoadUrl(_:)`.
  static func decide(
    savedInteractionState: Any?,
    savedLastURL: String,
    initialUrl: String?
  ) -> BrowserRecreateDecision {
    if let savedState = savedInteractionState,
      !savedLastURL.isEmpty,
      initialUrl == nil || initialUrl?.isEmpty == true || initialUrl == savedLastURL
    {
      let requested = (initialUrl?.isEmpty == false ? initialUrl! : savedLastURL)
      return .restoreInteractionState(state: savedState, lastRequestedURL: requested)
    }
    if let urlString = (initialUrl?.isEmpty == false ? initialUrl : nil)
      ?? (savedLastURL.isEmpty ? nil : savedLastURL),
      let url = BrowserNavigationPolicy.validLoadUrl(urlString)
    {
      return .loadURL(url: url, urlString: urlString)
    }
    return .none
  }
}

/// Crash-loop guard for the WebContent process-termination recovery. A
/// backgrounded app gets its WebContent process reclaimed by iOS, and the view
/// keeps the dead process's blank snapshot; reloading restores the page.
/// Consecutive terminations closer together than
/// `processTerminationReloadWindow` are treated as a crash-loop; at most
/// `maxConsecutiveTerminationReloads` automatic reloads fire in that window
/// without an intervening successful load (`recordDidFinish()`).
struct BrowserTerminationReloadGuard {
  static let processTerminationReloadWindow: TimeInterval = 30
  static let maxConsecutiveTerminationReloads = 2

  private(set) var lastProcessTerminationReload: Date?
  private(set) var consecutiveTerminationReloads = 0

  mutating func shouldReload(hasURL: Bool, now: Date = Date()) -> Bool {
    guard hasURL else { return false }

    let cooledDown =
      lastProcessTerminationReload == nil
      || now.timeIntervalSince(lastProcessTerminationReload!)
        > Self.processTerminationReloadWindow
    if cooledDown {
      consecutiveTerminationReloads = 0
    }
    guard consecutiveTerminationReloads < Self.maxConsecutiveTerminationReloads else {
      return false
    }

    consecutiveTerminationReloads += 1
    lastProcessTerminationReload = now
    return true
  }

  mutating func recordDidFinish() {
    consecutiveTerminationReloads = 0
  }

  mutating func reset() {
    consecutiveTerminationReloads = 0
    lastProcessTerminationReload = nil
  }
}

/// Tracks the scroll direction and emits `chromeCollapsed` transitions:
/// collapsed once the page has scrolled down past `collapseThreshold`,
/// expanded once it has scrolled up past `expandThreshold` (or bounced at the
/// top). Programmatic scrolls (a load, find-in-page) are ignored because no
/// drag or deceleration is in flight.
struct BrowserScrollChromeTracker {
  /// How far the page must scroll down before the chrome collapses, and up
  /// before it expands again. Asymmetric, so a small upward nudge restores the
  /// bars (as Safari does).
  static let collapseThreshold: CGFloat = 28
  static let expandThreshold: CGFloat = 16

  /// Whether the browser chrome is currently collapsed, so only state
  /// transitions are emitted.
  private(set) var chromeCollapsed: Bool

  /// The content offset at the previous KVO callback, and the distance scrolled
  /// in the current direction since the last transition.
  var lastScrollOffset: CGFloat
  private(set) var scrollAccumulator: CGFloat

  init(
    chromeCollapsed: Bool = false,
    lastScrollOffset: CGFloat = 0,
    scrollAccumulator: CGFloat = 0
  ) {
    self.chromeCollapsed = chromeCollapsed
    self.lastScrollOffset = lastScrollOffset
    self.scrollAccumulator = scrollAccumulator
  }

  /// Processes a scroll-offset sample and returns the new `chromeCollapsed`
  /// state only when a transition occurred, else `nil`.
  mutating func handleScroll(y: CGFloat, isDraggingOrDecelerating: Bool) -> Bool? {
    guard isDraggingOrDecelerating else {
      lastScrollOffset = y
      return nil
    }
    let delta = y - lastScrollOffset
    lastScrollOffset = y

    // At the top (including a pull-to-refresh rubber-band, where y < 0) the
    // chrome is always expanded.
    if y <= 0 {
      scrollAccumulator = 0
      return transition(to: false)
    }

    // A change of direction restarts the distance tally.
    if (delta > 0 && scrollAccumulator < 0)
      || (delta < 0 && scrollAccumulator > 0)
    {
      scrollAccumulator = 0
    }
    scrollAccumulator += delta

    if scrollAccumulator > Self.collapseThreshold {
      scrollAccumulator = 0
      return transition(to: true)
    } else if scrollAccumulator < -Self.expandThreshold {
      scrollAccumulator = 0
      return transition(to: false)
    }
    return nil
  }

  private mutating func transition(to collapsed: Bool) -> Bool? {
    guard chromeCollapsed != collapsed else {
      return nil
    }
    chromeCollapsed = collapsed
    return collapsed
  }
}

/// Pure helpers for classifying and attributing WebKit navigation errors.
enum BrowserNavigationHelpers {
  /// The URL a load failure is attributed to: the URL WebKit names in the
  /// error, then the URL this view was last asked to load, then whatever
  /// `webView.url` reports. Keeping a non-empty failing URL avoids a blank
  /// "Could not load " and keeps the offline-node / closed-port hints working.
  static func failingUrl(
    for error: Error,
    lastRequestedURL: String,
    webViewURL: URL?
  ) -> String {
    let nsError = error as NSError
    if let failing = nsError.userInfo[NSURLErrorFailingURLStringErrorKey] as? String,
      !failing.isEmpty
    {
      return failing
    }
    if !lastRequestedURL.isEmpty {
      return lastRequestedURL
    }
    return webViewURL?.absoluteString ?? ""
  }

  /// A cancelled navigation (-999) is what a superseded load reports; it is not
  /// a failure the user should see.
  static func shouldIgnoreLoadError(_ error: Error) -> Bool {
    (error as NSError).code == NSURLErrorCancelled
  }
}

extension TunnBrowserPlatformView: WKNavigationDelegate {
  /// Lets WebKit load web content, hands off allowlisted external schemes
  /// (`mailto:`, `tel:`, `sms:`) to the system so links open Mail/Phone rather
  /// than failing with `NSURLErrorUnsupportedURL` (-1002), and cancels every
  /// other non-web scheme without handing it off.
  func webView(
    _ webView: WKWebView,
    decidePolicyFor navigationAction: WKNavigationAction,
    decisionHandler: @escaping (WKNavigationActionPolicy) -> Void
  ) {
    guard let url = navigationAction.request.url else {
      // No URL: nothing to hand off, let WebKit decide.
      decisionHandler(.allow)
      return
    }
    switch BrowserNavigationPolicy.schemeDecision(forScheme: url.scheme) {
    case .allowInWebView:
      decisionHandler(.allow)
    case .openExternally:
      // Cancel first, then open externally on the main thread. `open` needs no
      // `LSApplicationQueriesSchemes` entries (unlike `canOpenURL`), so this
      // works for `mailto:`/`tel:`/`sms:` without an Info.plist allowlist.
      decisionHandler(.cancel)
      externalUrlOpener(url)
    case .block:
      decisionHandler(.cancel)
    }
  }

  func webView(_ webView: WKWebView, didStartProvisionalNavigation navigation: WKNavigation!) {
    // A new navigation invalidates the previous page's favicon (and any probe
    // still in flight for it) as well as any in-flight JS fragment replacement.
    hasProvisionalNavigation = true
    mainFrameLoadFailed = false
    pendingFragmentTargetURL = nil
    fragmentNavigationGeneration += 1
    navigationGeneration += 1
    emitFavicon(nil)
    emitNavigationState()
  }

  func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {
    hasProvisionalNavigation = false
    emitNavigationState()
  }

  func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
    hasProvisionalNavigation = false
    mainFrameLoadFailed = false
    resetReusedFragmentSwitch()
    webView.scrollView.refreshControl?.endRefreshing()
    // A page that finished loading is no longer crash-looping, so the next
    // WebContent termination gets a fresh automatic reload.
    terminationReloadGuard.recordDidFinish()
    emitNavigationState()
    // The document is ready: probe it for its favicon.
    probeFavicon()
  }

  func webView(
    _ webView: WKWebView,
    didFailProvisionalNavigation navigation: WKNavigation!,
    withError error: Error
  ) {
    handleNavigationFailure(webView, error: error)
  }

  func webView(
    _ webView: WKWebView,
    didFail navigation: WKNavigation!,
    withError error: Error
  ) {
    handleNavigationFailure(webView, error: error)
  }

  private func handleNavigationFailure(_ webView: WKWebView, error: Error) {
    hasProvisionalNavigation = false
    if !BrowserNavigationHelpers.shouldIgnoreLoadError(error) {
      mainFrameLoadFailed = true
      pendingFragmentTargetURL = nil
      resetReusedFragmentSwitch()
      fragmentNavigationGeneration += 1
    }
    webView.scrollView.refreshControl?.endRefreshing()
    emitLoadError(
      url: BrowserNavigationHelpers.failingUrl(
        for: error,
        lastRequestedURL: lastRequestedURL,
        webViewURL: webView.url
      ),
      error: error
    )
  }

  /// iOS reclaims the WebContent process under memory pressure, most often
  /// while the app is backgrounded, leaving the view with the dead process's
  /// (blank) snapshot. Reload the page the user was on so returning to the
  /// browser does not show a permanently blank screen — but not forever: once
  /// the same page has terminated `maxConsecutiveTerminationReloads` times
  /// inside `processTerminationReloadWindow`, leave it to a manual reload.
  func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
    hasProvisionalNavigation = false
    pendingFragmentTargetURL = nil
    resetReusedFragmentSwitch()
    fragmentNavigationGeneration += 1
    guard isProxyReady,
      terminationReloadGuard.shouldReload(hasURL: webView.url != nil)
    else {
      return
    }
    webView.reload()
  }
}
