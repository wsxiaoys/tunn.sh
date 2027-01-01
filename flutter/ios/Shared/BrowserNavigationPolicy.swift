import Foundation

/// Pure navigation policy decision for a URL scheme.
enum BrowserSchemeDecision: Equatable {
  case allowInWebView
  case openExternally
  case block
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

  /// Validates a URL passed to `TunnBrowserHostApi.loadUrl`, matching Android's
  /// `TunnBrowserPolicies.isValidLoadUrl`.
  static func isValidLoadUrl(_ urlString: String) -> Bool {
    validLoadUrl(urlString) != nil
  }

  /// Returns `true` iff both URLs are valid `http`/`https` URLs with identical
  /// origin (scheme, host, effective port, user/password), path, and query, AND
  /// `targetURL` has a non-empty `#` fragment that differs from `currentURL`'s
  /// fragment.
  ///
  /// Matches Android's `TunnBrowserPolicies.isSameDocumentFragmentChange`.
  static func isSameDocumentFragmentChange(from currentURL: String?, to targetURL: String?) -> Bool {
    guard let currentRaw = currentURL,
      let targetRaw = targetURL,
      let currentParsed = validLoadUrl(currentRaw),
      let targetParsed = validLoadUrl(targetRaw),
      let current = URLComponents(url: currentParsed, resolvingAgainstBaseURL: false),
      let target = URLComponents(url: targetParsed, resolvingAgainstBaseURL: false)
    else {
      return false
    }
    guard let currentScheme = current.scheme?.lowercased(),
      let targetScheme = target.scheme?.lowercased(),
      currentScheme == targetScheme,
      currentScheme == "http" || currentScheme == "https"
    else {
      return false
    }
    guard let currentHost = current.host?.lowercased(),
      let targetHost = target.host?.lowercased(),
      !currentHost.isEmpty,
      currentHost == targetHost
    else {
      return false
    }
    guard effectivePort(for: current.port, scheme: currentScheme)
      == effectivePort(for: target.port, scheme: targetScheme)
    else {
      return false
    }
    guard current.percentEncodedUser == target.percentEncodedUser,
      current.percentEncodedPassword == target.percentEncodedPassword,
      current.percentEncodedPath == target.percentEncodedPath,
      current.percentEncodedQuery == target.percentEncodedQuery
    else {
      return false
    }
    guard let targetFragment = target.percentEncodedFragment, !targetFragment.isEmpty else {
      return false
    }
    return current.percentEncodedFragment != targetFragment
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
