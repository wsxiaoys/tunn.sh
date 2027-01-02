import CoreFoundation
import Foundation

/// Pure 8-bit ARGB color components parsed from Flutter's `Color.toARGB32()`
/// (`0xAARRGGBB`) platform-view creation parameter.
struct BrowserArgbColor: Equatable {
  let alpha: UInt8
  let red: UInt8
  let green: UInt8
  let blue: UInt8

  init(argb32: UInt32) {
    alpha = UInt8((argb32 >> 24) & 0xFF)
    red = UInt8((argb32 >> 16) & 0xFF)
    green = UInt8((argb32 >> 8) & 0xFF)
    blue = UInt8(argb32 & 0xFF)
  }

  /// Whether the color has non-zero opacity and can visually mask stale pixels.
  var isVisible: Bool { alpha > 0 }
}

/// Pure navigation policy decision for a URL scheme.
enum BrowserSchemeDecision: Equatable {
  case allowInWebView
  case openExternally
  case block
}

/// Pure execution decision for an allowed in-WebView `loadUrl` request against
/// the live WebView's committed/in-flight navigation state.
enum BrowserLoadUrlAction: Equatable {
  /// Target URL is already committed (or already in flight as a same-document
  /// fragment switch); skip loading so WebKit never forces a full HTTP reload.
  case noop
  /// Target URL differs from the currently committed `http`/`https` document
  /// only in its non-empty `#` fragment; update the fragment in-document via
  /// `window.history.replaceState` + `hashchange` (zero reload, no history
  /// entry).
  case replaceFragment(hash: String)
  /// Perform a standard full navigation (`webView.load(URLRequest)`).
  case loadRequest
}

/// Tracks an active `.reused` same-document `#` fragment switch on iOS so stale
/// pre-switch navigation states (e.g. Pane A) are suppressed until the WebView
/// leaves `staleURL` (settling onto `targetURL`, an SPA-normalized/redirected
/// fragment, or another document) or the switch is superseded/cancelled/settled.
///
/// Mirrors Android's `TunnBrowserReusedInitCoordinator` stale-navigation
/// suppression guarantee.
struct BrowserReusedFragmentSwitchState: Equatable {
  private(set) var staleURL: String?
  private(set) var targetURL: String?

  var isPending: Bool { targetURL != nil }

  mutating func beginSwitch(from staleURL: String?, to targetURL: String) {
    self.staleURL = (staleURL?.isEmpty == false) ? staleURL : nil
    self.targetURL = targetURL
  }

  mutating func updateTarget(_ targetURL: String) {
    guard isPending else { return }
    self.targetURL = targetURL
  }

  mutating func reset() {
    staleURL = nil
    targetURL = nil
  }

  /// Returns `true` when emitting `liveURL` should be suppressed because the
  /// WebView is still empty or on the pre-switch `staleURL` (unless `targetURL`
  /// itself now matches `liveURL`, e.g. rapid `A -> B -> A`). Any other
  /// non-empty `liveURL` — including `targetURL`, an SPA-normalized/redirected
  /// hash, or a different document — clears pending state and emits immediately.
  mutating func shouldSuppressNavigationEmit(liveURL: String?) -> Bool {
    guard let target = targetURL else {
      return false
    }
    guard let live = liveURL, !live.isEmpty else {
      return true
    }
    if BrowserNavigationPolicy.isSameNormalizedURL(live, target) {
      reset()
      return false
    }
    if let stale = staleURL, BrowserNavigationPolicy.isSameNormalizedURL(live, stale) {
      return true
    }
    reset()
    return false
  }
}

/// Pure navigation policy for deciding how the in-app browser handles URL schemes.
enum BrowserNavigationPolicy {
  /// Schemes rendered inside the WebView itself.
  static let webSchemes: Set<String> = [
    "http", "https", "about", "data", "blob", "javascript",
  ]

  /// Schemes allowed to hand off to an external app via
  /// `UIApplication.shared.open`. Mirrors Android's `ALLOWED_EXTERNAL_SCHEMES`.
  static let externalSchemes: Set<String> = [
    "mailto", "tel", "sms",
  ]

  /// Classifies a URL scheme into in-WebView load, external handoff, or block.
  /// A `nil` scheme lets WebKit decide.
  static func schemeDecision(forScheme scheme: String?) -> BrowserSchemeDecision {
    guard let normalized = scheme?.lowercased() else {
      return .allowInWebView
    }
    if webSchemes.contains(normalized) {
      return .allowInWebView
    }
    if externalSchemes.contains(normalized) {
      return .openExternally
    }
    return .block
  }

  /// Validates and parses a URL for loading in the in-app browser, matching
  /// Android's `TunnBrowserPolicies.isValidLoadUrl`: rejects empty strings,
  /// whitespace, invalid characters, missing schemes, and `http`/`https` URLs
  /// with no host.
  static func validLoadUrl(_ urlString: String) -> URL? {
    guard !urlString.isEmpty,
      urlString.rangeOfCharacter(from: .whitespacesAndNewlines) == nil
    else {
      return nil
    }
    let parsed: URL?
    if #available(iOS 17.0, *) {
      parsed = URL(string: urlString, encodingInvalidCharacters: false)
    } else {
      parsed = URL(string: urlString)
    }
    guard let url = parsed,
      let scheme = url.scheme?.lowercased(),
      !scheme.isEmpty
    else {
      return nil
    }
    if scheme == "http" || scheme == "https" {
      guard let host = url.host, !host.isEmpty else {
        return nil
      }
    }
    return url
  }

  /// Returns `true` iff both URLs are valid `http`/`https` URLs with identical
  /// origin (scheme, host, effective port, user/password), normalized path, and
  /// query (ignoring `#` fragments).
  static func isSameDocumentBase(_ lhs: String?, _ rhs: String?) -> Bool {
    sameDocumentComponents(from: lhs, to: rhs) != nil
  }

  /// Returns `true` iff both URLs are valid `http`/`https` URLs with identical
  /// origin, normalized path, query, and `#` fragment.
  static func isSameNormalizedURL(_ lhs: String?, _ rhs: String?) -> Bool {
    guard let pair = sameDocumentComponents(from: lhs, to: rhs) else {
      return false
    }
    return pair.current.percentEncodedFragment == pair.target.percentEncodedFragment
  }

  /// Returns `true` iff both URLs are valid `http`/`https` URLs with identical
  /// origin (scheme, host, effective port, user/password), path, and query, AND
  /// `targetURL` has a non-empty `#` fragment that differs from `currentURL`'s
  /// fragment.
  ///
  /// Matches Android's `TunnBrowserPolicies.isSameDocumentFragmentChange`.
  static func isSameDocumentFragmentChange(from currentURL: String?, to targetURL: String?) -> Bool {
    guard let pair = sameDocumentComponents(from: currentURL, to: targetURL) else {
      return false
    }
    guard let targetFragment = pair.target.percentEncodedFragment, !targetFragment.isEmpty else {
      return false
    }
    return pair.current.percentEncodedFragment != targetFragment
  }

  /// Classifies an allowed in-WebView `loadUrl` request against the live
  /// WebView's committed/in-flight URL state:
  /// - `.noop`: `targetURL` is already committed (or already in flight as a
  ///   same-document fragment switch) with no error or provisional full load.
  /// - `.replaceFragment(hash:)`: `targetURL` differs only in a non-empty `#`
  ///   fragment from the live committed `http`/`https` document.
  /// - `.loadRequest`: full navigation required (different origin/path/query,
  ///   uncommitted view, active load error, or provisional full navigation).
  static func classifyLoadUrl(
    targetURL: String,
    committedURL: String?,
    pendingFragmentTargetURL: String? = nil,
    hasProvisionalNavigation: Bool = false,
    hasLoadError: Bool = false
  ) -> BrowserLoadUrlAction {
    if hasLoadError || hasProvisionalNavigation {
      return .loadRequest
    }
    guard let committed = committedURL, !committed.isEmpty else {
      return .loadRequest
    }
    let effectiveCurrentURL: String
    if let pending = pendingFragmentTargetURL, !pending.isEmpty {
      effectiveCurrentURL = pending
    } else {
      effectiveCurrentURL = committed
    }
    if isSameNormalizedURL(effectiveCurrentURL, targetURL) {
      return .noop
    }
    if isSameDocumentBase(committed, targetURL)
      && (isSameDocumentFragmentChange(from: committed, to: targetURL)
        || isSameDocumentFragmentChange(from: effectiveCurrentURL, to: targetURL))
    {
      let hash = hashFragment(of: targetURL)
      if !hash.isEmpty {
        return .replaceFragment(hash: hash)
      }
    }
    return .loadRequest
  }

  private static func sameDocumentComponents(
    from currentURL: String?,
    to targetURL: String?
  ) -> (current: URLComponents, target: URLComponents)? {
    guard let currentRaw = currentURL,
      let targetRaw = targetURL,
      let currentParsed = validLoadUrl(currentRaw),
      let targetParsed = validLoadUrl(targetRaw),
      let current = URLComponents(url: currentParsed, resolvingAgainstBaseURL: false),
      let target = URLComponents(url: targetParsed, resolvingAgainstBaseURL: false)
    else {
      return nil
    }
    guard let currentScheme = current.scheme?.lowercased(),
      let targetScheme = target.scheme?.lowercased(),
      currentScheme == targetScheme,
      currentScheme == "http" || currentScheme == "https"
    else {
      return nil
    }
    guard let currentHost = current.host?.lowercased(),
      let targetHost = target.host?.lowercased(),
      !currentHost.isEmpty,
      currentHost == targetHost
    else {
      return nil
    }
    guard effectivePort(for: current.port, scheme: currentScheme)
      == effectivePort(for: target.port, scheme: targetScheme)
    else {
      return nil
    }
    let currentPath = current.percentEncodedPath.isEmpty ? "/" : current.percentEncodedPath
    let targetPath = target.percentEncodedPath.isEmpty ? "/" : target.percentEncodedPath
    guard current.percentEncodedUser == target.percentEncodedUser,
      current.percentEncodedPassword == target.percentEncodedPassword,
      currentPath == targetPath,
      current.percentEncodedQuery == target.percentEncodedQuery
    else {
      return nil
    }
    return (current, target)
  }

  /// Extracts the `#`-prefixed percent-encoded fragment from `urlString`, or
  /// `""` when absent or invalid.
  static func hashFragment(of urlString: String?) -> String {
    guard let raw = urlString,
      let parsed = validLoadUrl(raw),
      let components = URLComponents(url: parsed, resolvingAgainstBaseURL: false),
      let fragment = components.percentEncodedFragment,
      !fragment.isEmpty
    else {
      return ""
    }
    return "#\(fragment)"
  }

  /// Parses an optional 32-bit ARGB integer (`0x00000000...0xFFFFFFFF`) from
  /// Flutter's `StandardMessageCodec`, rejecting booleans, floating-point
  /// numbers, strings, out-of-range integers, `NSNull`, and `nil`.
  static func parseBackgroundColorArgb(_ raw: Any?) -> BrowserArgbColor? {
    guard let raw = raw, !(raw is NSNull), let num = raw as? NSNumber else {
      return nil
    }
    guard CFGetTypeID(num) != CFBooleanGetTypeID(),
      !CFNumberIsFloatType(num),
      let value = Int64(exactly: num),
      value >= 0 && value <= 0xFFFF_FFFF
    else {
      return nil
    }
    return BrowserArgbColor(argb32: UInt32(value))
  }

  /// Parses the optional `allowsBackForwardNavigationGestures` creation param
  /// from Flutter's `StandardMessageCodec`, defaulting to `true` when omitted
  /// or non-boolean (rejecting numeric `NSNumber`s like `0`/`1`, strings, and
  /// `NSNull`).
  static func parseAllowsBackForwardNavigationGestures(_ raw: Any?) -> Bool {
    parseBooleanParam(raw, defaultValue: true)
  }

  /// Parses the optional `pullToRefreshEnabled` creation param from Flutter's
  /// `StandardMessageCodec`, defaulting to `true` when omitted or non-boolean
  /// (rejecting numeric `NSNumber`s like `0`/`1`, strings, and `NSNull`).
  static func parsePullToRefreshEnabled(_ raw: Any?) -> Bool {
    parseBooleanParam(raw, defaultValue: true)
  }

  private static func parseBooleanParam(_ raw: Any?, defaultValue: Bool) -> Bool {
    guard let raw = raw, !(raw is NSNull),
      let num = raw as? NSNumber,
      CFGetTypeID(num) == CFBooleanGetTypeID()
    else {
      return defaultValue
    }
    return num.boolValue
  }

  /// Returns `true` iff a transient sibling transition cover should mask stale
  /// pixels on a reused WebView: ONLY when the view is `.reused`, its proxy is
  /// ready, a visible `backgroundColor` was provided, and `targetURL` is a
  /// same-document `#` fragment change from `currentURL`.
  static func shouldShowFragmentTransitionCover(
    isReused: Bool,
    isProxyReady: Bool,
    currentURL: String?,
    targetURL: String?,
    backgroundColor: BrowserArgbColor?
  ) -> Bool {
    guard isReused,
      isProxyReady,
      let color = backgroundColor,
      color.isVisible
    else {
      return false
    }
    return isSameDocumentFragmentChange(from: currentURL, to: targetURL)
  }

  private static func effectivePort(for port: Int?, scheme: String) -> Int? {
    if let port = port {
      return port
    }
    switch scheme {
    case "http": return 80
    case "https": return 443
    default: return nil
    }
  }
}

/// Wraps a WebKit JavaScript-dialog completion handler so it is invoked
/// exactly once: WebKit throws an uncatchable `NSInternalInconsistencyException`
/// when a handler is called twice, and equally when it is never called.
///
/// If the completion is released without an explicit `resolve(_:)` call (for
/// example when `UIViewController.present(_:animated:)` silently fails to show
/// the alert), `deinit` resolves it with `defaultValue`.
final class JavaScriptDialogCompletion<Value> {
  private var handler: ((Value) -> Void)?
  private let defaultValue: Value

  init(defaultValue: Value, _ handler: @escaping (Value) -> Void) {
    self.defaultValue = defaultValue
    self.handler = handler
  }

  deinit {
    resolve(defaultValue)
  }

  /// Runs the wrapped handler, ignoring any later call.
  func resolve(_ value: Value) {
    guard let handler = handler else { return }
    self.handler = nil
    handler(value)
  }
}
