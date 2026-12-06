import Foundation
import Security

/// Reads and writes the single shared-keychain item used to pass the push
/// decryption key material from the main Runner app to the NotificationService
/// extension.
///
/// The item lives in keychain access group
/// `$(AppIdentifierPrefix)$(TUNN_BUNDLE_ID).shared` with
/// `kSecAttrAccessibleAfterFirstUnlock` so the extension can decrypt pushes
/// while the device is locked after first unlock.
enum PushKeychainStore {
  static let service = "sh.tunn.push"
  static let account = "shared"

  private static let nseSuffix = ".NotificationService"
  private static let sharedSuffix = ".shared"
  private static let probeService = "sh.tunn.push.group-probe"
  private static let probeAccount = "prefix"

  private static let resolvedAccessGroup: String? = resolveSharedAccessGroup()

  @discardableResult
  static func writeData(_ data: Data) -> OSStatus {
    let query = baseQuery()
    let updateAttributes: [String: Any] = [
      kSecValueData as String: data,
      kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlock,
    ]
    let updateStatus = SecItemUpdate(query as CFDictionary, updateAttributes as CFDictionary)
    if updateStatus == errSecSuccess {
      return errSecSuccess
    }
    if updateStatus != errSecItemNotFound {
      return updateStatus
    }
    var addQuery = query
    addQuery[kSecValueData as String] = data
    addQuery[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
    return SecItemAdd(addQuery as CFDictionary, nil)
  }

  static func readData() -> Data? {
    var query = baseQuery()
    query[kSecReturnData as String] = true
    query[kSecMatchLimit as String] = kSecMatchLimitOne
    var result: AnyObject?
    let status = SecItemCopyMatching(query as CFDictionary, &result)
    guard status == errSecSuccess, let data = result as? Data else {
      return nil
    }
    return data
  }

  @discardableResult
  static func clear() -> OSStatus {
    let status = SecItemDelete(baseQuery() as CFDictionary)
    return status == errSecItemNotFound ? errSecSuccess : status
  }

  private static func baseQuery() -> [String: Any] {
    var query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccount as String: account,
    ]
    if let group = resolvedAccessGroup {
      query[kSecAttrAccessGroup as String] = group
    }
    return query
  }

  /// Resolves `<AppIdentifierPrefix><TUNN_BUNDLE_ID>.shared` at runtime without
  /// embedding a team id or bundle id in source.
  private static func resolveSharedAccessGroup() -> String? {
    guard let bundleID = Bundle.main.bundleIdentifier, !bundleID.isEmpty else {
      return nil
    }
    let baseBundleID: String
    if bundleID.hasSuffix(nseSuffix) {
      baseBundleID = String(bundleID.dropLast(nseSuffix.count))
    } else {
      baseBundleID = bundleID
    }
    guard let teamPrefix = discoverAppIdentifierPrefix() else {
      return nil
    }
    return "\(teamPrefix)\(baseBundleID)\(sharedSuffix)"
  }

  /// Discovers `<TeamID>.` by probing the default keychain access group
  /// assigned by iOS from this binary's entitlements.
  private static func discoverAppIdentifierPrefix() -> String? {
    let base: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: probeService,
      kSecAttrAccount as String: probeAccount,
    ]
    var readQuery = base
    readQuery[kSecReturnAttributes as String] = true
    readQuery[kSecMatchLimit as String] = kSecMatchLimitOne

    var item: AnyObject?
    var status = SecItemCopyMatching(readQuery as CFDictionary, &item)
    if status == errSecItemNotFound {
      var addQuery = base
      addQuery[kSecValueData as String] = Data([0])
      addQuery[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
      addQuery[kSecReturnAttributes as String] = true
      status = SecItemAdd(addQuery as CFDictionary, &item)
    }
    defer {
      SecItemDelete(base as CFDictionary)
    }
    guard status == errSecSuccess,
          let attrs = item as? [String: Any],
          let accessGroup = attrs[kSecAttrAccessGroup as String] as? String,
          let dotIndex = accessGroup.firstIndex(of: ".")
    else {
      return nil
    }
    return String(accessGroup[...dotIndex])
  }
}
