import Foundation
import Security

/// Single source of truth for iOS host app bundle identity, extension suffix
/// stripping, and App Group derivation across `Runner`, `PacketTunnel`,
/// `NotificationService`, `TunnShareExtension`, and `RunnerTests`.
enum TunnAppIdentity {
  static let defaultHostBundleIdentifier = "sh.tunn.ios-app"

  static let packetTunnelSuffix = ".PacketTunnel"
  static let shareExtensionSuffix = ".ShareExtension"
  static let notificationServiceSuffix = ".NotificationService"
  static let liveActivitySuffix = ".LiveActivity"

  static let extensionSuffixes = [
    packetTunnelSuffix,
    shareExtensionSuffix,
    notificationServiceSuffix,
    liveActivitySuffix,
  ]

  /// Resolves the host bundle identifier from either the host app or any
  /// embedded app extension.
  static var hostBundleIdentifier: String {
    hostBundleIdentifier(forBundleIdentifier: Bundle.main.bundleIdentifier)
  }

  /// Strips a known extension suffix from `bundleID`, falling back to
  /// `defaultHostBundleIdentifier` when `bundleID` is `nil` or empty.
  static func hostBundleIdentifier(forBundleIdentifier bundleID: String?) -> String {
    guard let resolved = bundleID, !resolved.isEmpty else {
      return defaultHostBundleIdentifier
    }
    for suffix in extensionSuffixes {
      if resolved.count > suffix.count && resolved.hasSuffix(suffix) {
        return String(resolved.dropLast(suffix.count))
      }
    }
    return resolved
  }

  /// Resolves the shared App Group identifier (`group.<hostBundleID>`).
  static var appGroupID: String {
    appGroupID(forBundleIdentifier: Bundle.main.bundleIdentifier)
  }

  static func appGroupID(forBundleIdentifier bundleID: String?) -> String {
    "group.\(hostBundleIdentifier(forBundleIdentifier: bundleID))"
  }
}

/// Single source of truth for resolving and caching the shared Keychain access
/// group (`$(AppIdentifierPrefix)$(TUNN_BUNDLE_ID).shared`) across `Runner`
/// and its extensions (`NotificationService`, `PacketTunnel`).
///
/// Fails closed (`nil`) whenever the bundle identifier or team prefix cannot be
/// determined, so callers never silently fall back to the process-default
/// access group.
enum TunnSharedKeychain {
  static let sharedSuffix = ".shared"

  private static let probeService = "sh.tunn.shared.group-probe"
  private static let probeAccountPrefix = "prefix"

  private static let cacheLock = NSLock()
  private static var cachedAccessGroup: String?

  /// Source of the shared access-group string. In production this probes the
  /// binary's entitlements; tests override it to force fail-closed paths or
  /// supply an entitled test group.
  static var accessGroupResolver: () -> String? = { resolveSharedAccessGroup() }

  /// Resolves the shared access group, caching only a *successful* resolution so
  /// a transient failure (e.g. probing before first unlock, which returns
  /// `errSecInteractionNotAllowed`) is retried on subsequent calls instead of
  /// being cached for the whole process lifetime.
  static func sharedAccessGroup() -> String? {
    cacheLock.lock()
    defer { cacheLock.unlock() }
    if let cached = cachedAccessGroup {
      return cached
    }
    guard let resolved = accessGroupResolver() else {
      return nil
    }
    cachedAccessGroup = resolved
    return resolved
  }

  /// Test seam: clears the cached access group so a test can re-drive resolution.
  static func resetCacheForTesting() {
    cacheLock.lock()
    cachedAccessGroup = nil
    cacheLock.unlock()
  }

  /// Test seam: returns the process default keychain access group iOS assigns
  /// this binary (the group it is genuinely entitled to), or `nil` when it
  /// cannot be probed. Uses a unique per-probe UUID account so concurrent
  /// probes from `Runner` and extensions never collide with
  /// `errSecDuplicateItem`.
  static func defaultAccessGroupForTesting() -> String? {
    let probeAccountName = "\(probeAccountPrefix)-\(UUID().uuidString)"
    let base: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: probeService,
      kSecAttrAccount as String: probeAccountName,
    ]
    var addQuery = base
    addQuery[kSecValueData as String] = Data([0])
    addQuery[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
    addQuery[kSecReturnAttributes as String] = true

    var item: AnyObject?
    let status = SecItemAdd(addQuery as CFDictionary, &item)
    defer {
      SecItemDelete(base as CFDictionary)
    }
    guard status == errSecSuccess,
          let attrs = item as? [String: Any],
          let group = attrs[kSecAttrAccessGroup as String] as? String
    else {
      return nil
    }
    return group
  }

  /// Composes `<appIdentifierPrefix><hostBundleID>.shared`, returning `nil`
  /// (fail-closed) if either `bundleID` or `appIdentifierPrefix` is missing.
  static func sharedAccessGroup(
    forBundleIdentifier bundleID: String?,
    appIdentifierPrefix: String?
  ) -> String? {
    guard let bundleID = bundleID, !bundleID.isEmpty,
          let teamPrefix = appIdentifierPrefix, !teamPrefix.isEmpty
    else {
      return nil
    }
    let baseBundleID = TunnAppIdentity.hostBundleIdentifier(forBundleIdentifier: bundleID)
    return "\(teamPrefix)\(baseBundleID)\(sharedSuffix)"
  }

  /// Resolves `<AppIdentifierPrefix><TUNN_BUNDLE_ID>.shared` at runtime without
  /// embedding a team id or bundle id in source.
  private static func resolveSharedAccessGroup() -> String? {
    guard let bundleID = Bundle.main.bundleIdentifier, !bundleID.isEmpty else {
      return nil
    }
    return sharedAccessGroup(
      forBundleIdentifier: bundleID,
      appIdentifierPrefix: discoverAppIdentifierPrefix()
    )
  }

  /// Discovers `<TeamID>.` by probing the default keychain access group
  /// assigned by iOS from this binary's entitlements.
  private static func discoverAppIdentifierPrefix() -> String? {
    guard let accessGroup = defaultAccessGroupForTesting(),
          let dotIndex = accessGroup.firstIndex(of: ".")
    else {
      return nil
    }
    return String(accessGroup[...dotIndex])
  }
}
