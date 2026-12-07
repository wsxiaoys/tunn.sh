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

  private static let cacheLock = NSLock()
  private static var cachedAccessGroup: String?

  /// Source of the shared access-group string. In production this probes the
  /// binary's entitlements; tests override it to force the fail-closed paths.
  static var accessGroupResolver: () -> String? = { resolveSharedAccessGroup() }

  @discardableResult
  static func writeData(_ data: Data) -> OSStatus {
    // Fail closed rather than write to the process default access group: an item
    // stored there is invisible to the NotificationService extension, so the
    // shipped symptom is "notifications silently never arrive".
    guard let query = baseQuery() else {
      return errSecMissingEntitlement
    }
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
    guard var query = baseQuery() else {
      return nil
    }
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
    guard let query = baseQuery() else {
      return errSecMissingEntitlement
    }
    let status = SecItemDelete(query as CFDictionary)
    return status == errSecItemNotFound ? errSecSuccess : status
  }

  /// Base query for the shared item. Returns `nil` — never a query that omits
  /// `kSecAttrAccessGroup` — when the shared group cannot be resolved, so every
  /// caller fails closed instead of silently touching the process default group.
  private static func baseQuery() -> [String: Any]? {
    guard let group = sharedAccessGroup() else {
      return nil
    }
    return [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccount as String: account,
      kSecAttrAccessGroup as String: group,
    ]
  }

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

  /// Test seam: the process default keychain access group iOS assigns this
  /// binary (the group it is genuinely entitled to), or `nil` when it cannot be
  /// probed. Lets the round-trip test drive the write/read path with a real
  /// group instead of the `.shared` group, which the simulator does not entitle.
  static func defaultAccessGroupForTesting() -> String? {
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
      let group = attrs[kSecAttrAccessGroup as String] as? String
    else {
      return nil
    }
    return group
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

/// Shared-keychain queue storing decrypted push alerts written by the
/// NotificationService extension so the main app can ingest them into the
/// persistent Inbox on next launch or foreground resume.
///
/// Reuses `PushKeychainStore.sharedAccessGroup()` so it shares the exact same
/// keychain access group and fail-closed entitlement behavior.
enum PushInboxQueueStore {
  static let service = "sh.tunn.push.inbox"
  static let defaultMaxItems = 100

  @discardableResult
  static func enqueue(
    _ alert: DeliveredPushAlert,
    maxItems: Int = defaultMaxItems
  ) -> OSStatus {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return errSecMissingEntitlement
    }
    guard !alert.id.isEmpty, let data = try? JSONEncoder().encode(alert) else {
      return errSecParam
    }
    let query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccount as String: alert.id,
      kSecAttrAccessGroup as String: group,
    ]
    let updateAttributes: [String: Any] = [
      kSecValueData as String: data,
      kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlock,
    ]
    var status = SecItemUpdate(query as CFDictionary, updateAttributes as CFDictionary)
    if status == errSecItemNotFound {
      var addQuery = query
      addQuery[kSecValueData as String] = data
      addQuery[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
      status = SecItemAdd(addQuery as CFDictionary, nil)
    }
    if status == errSecSuccess && maxItems > 0 {
      pruneExcess(group: group, maxItems: maxItems)
    }
    return status
  }

  /// Reads all queued alerts and deletes ONLY the exact accounts that were
  /// read, so concurrent writes from the NotificationService extension are
  /// never lost.
  static func drainAll() -> [DeliveredPushAlert] {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return []
    }
    let items = readAllRaw(group: group)
    if items.isEmpty {
      return []
    }
    var alerts: [DeliveredPushAlert] = []
    var accountsToDelete: [String] = []
    let decoder = JSONDecoder()
    for item in items {
      accountsToDelete.append(item.account)
      if let decoded = try? decoder.decode(DeliveredPushAlert.self, from: item.data) {
        alerts.append(decoded)
      }
    }
    for account in accountsToDelete {
      deleteAccount(account, group: group)
    }
    alerts.sort { lhs, rhs in
      let lDate = DeliveredPushAlert.parseTimestamp(lhs.receivedAt) ?? .distantPast
      let rDate = DeliveredPushAlert.parseTimestamp(rhs.receivedAt) ?? .distantPast
      if lDate != rDate {
        return lDate < rDate
      }
      return lhs.id < rhs.id
    }
    return alerts
  }

  @discardableResult
  static func remove(
    id: String,
    node: String? = nil,
    room: String? = nil
  ) -> OSStatus {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return errSecMissingEntitlement
    }
    guard !id.isEmpty else {
      return errSecParam
    }
    let query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccount as String: id,
      kSecAttrAccessGroup as String: group,
    ]
    if node != nil || room != nil {
      var readQuery = query
      readQuery[kSecReturnData as String] = true
      readQuery[kSecMatchLimit as String] = kSecMatchLimitOne
      var result: AnyObject?
      let readStatus = SecItemCopyMatching(readQuery as CFDictionary, &result)
      if readStatus == errSecItemNotFound {
        return errSecSuccess
      }
      guard readStatus == errSecSuccess else {
        return readStatus
      }
      guard let data = result as? Data,
            let decoded = try? JSONDecoder().decode(DeliveredPushAlert.self, from: data)
      else {
        return errSecSuccess
      }
      if let node = node, decoded.node != node {
        return errSecSuccess
      }
      if let room = room, decoded.room != room {
        return errSecSuccess
      }
    }
    let status = SecItemDelete(query as CFDictionary)
    return status == errSecItemNotFound ? errSecSuccess : status
  }

  @discardableResult
  static func clear() -> OSStatus {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return errSecMissingEntitlement
    }
    let query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccessGroup as String: group,
    ]
    let status = SecItemDelete(query as CFDictionary)
    return status == errSecItemNotFound ? errSecSuccess : status
  }

  private struct RawQueueItem {
    let account: String
    let data: Data
  }

  private static func readAllRaw(group: String) -> [RawQueueItem] {
    let query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccessGroup as String: group,
      kSecReturnAttributes as String: true,
      kSecReturnData as String: true,
      kSecMatchLimit as String: kSecMatchLimitAll,
    ]
    var result: AnyObject?
    let status = SecItemCopyMatching(query as CFDictionary, &result)
    guard status == errSecSuccess else {
      return []
    }
    let rows: [[String: Any]]
    if let array = result as? [[String: Any]] {
      rows = array
    } else if let single = result as? [String: Any] {
      rows = [single]
    } else {
      return []
    }
    var out: [RawQueueItem] = []
    for row in rows {
      guard let account = row[kSecAttrAccount as String] as? String,
            let data = row[kSecValueData as String] as? Data
      else {
        continue
      }
      out.append(RawQueueItem(account: account, data: data))
    }
    return out
  }

  private static func pruneExcess(group: String, maxItems: Int) {
    let items = readAllRaw(group: group)
    guard items.count > maxItems else { return }
    let decoder = JSONDecoder()
    let sorted = items.sorted { lhs, rhs in
      let lDate = (try? decoder.decode(DeliveredPushAlert.self, from: lhs.data))
        .flatMap { DeliveredPushAlert.parseTimestamp($0.receivedAt) } ?? .distantPast
      let rDate = (try? decoder.decode(DeliveredPushAlert.self, from: rhs.data))
        .flatMap { DeliveredPushAlert.parseTimestamp($0.receivedAt) } ?? .distantPast
      if lDate != rDate {
        return lDate < rDate
      }
      return lhs.account < rhs.account
    }
    let dropCount = items.count - maxItems
    for item in sorted.prefix(dropCount) {
      deleteAccount(item.account, group: group)
    }
  }

  private static func deleteAccount(_ account: String, group: String) {
    let query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccount as String: account,
      kSecAttrAccessGroup as String: group,
    ]
    SecItemDelete(query as CFDictionary)
  }
}

/// Shared-keychain queue storing verified silent alert dismissals so the main
/// app can reconcile its persistent Inbox and the NotificationService
/// extension can suppress out-of-order alerts for already-dismissed IDs.
enum PushDismissedQueueStore {
  static let service = "sh.tunn.push.dismissed"
  static let defaultMaxItems = 100

  @discardableResult
  static func enqueue(
    _ dismiss: DismissedPushAlert,
    maxItems: Int = defaultMaxItems
  ) -> OSStatus {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return errSecMissingEntitlement
    }
    guard !dismiss.id.isEmpty, let data = try? JSONEncoder().encode(dismiss) else {
      return errSecParam
    }
    let query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccount as String: dismiss.id,
      kSecAttrAccessGroup as String: group,
    ]
    let updateAttributes: [String: Any] = [
      kSecValueData as String: data,
      kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlock,
    ]
    var status = SecItemUpdate(query as CFDictionary, updateAttributes as CFDictionary)
    if status == errSecItemNotFound {
      var addQuery = query
      addQuery[kSecValueData as String] = data
      addQuery[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
      status = SecItemAdd(addQuery as CFDictionary, nil)
    }
    if status == errSecSuccess && maxItems > 0 {
      pruneExcess(group: group, maxItems: maxItems)
    }
    return status
  }

  static func contains(
    id: String,
    node: String? = nil,
    room: String? = nil
  ) -> Bool {
    guard !id.isEmpty, let group = PushKeychainStore.sharedAccessGroup() else {
      return false
    }
    var query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccount as String: id,
      kSecAttrAccessGroup as String: group,
      kSecMatchLimit as String: kSecMatchLimitOne,
    ]
    if node == nil && room == nil {
      return SecItemCopyMatching(query as CFDictionary, nil) == errSecSuccess
    }
    query[kSecReturnData as String] = true
    var result: AnyObject?
    let status = SecItemCopyMatching(query as CFDictionary, &result)
    guard status == errSecSuccess,
          let data = result as? Data,
          let decoded = try? JSONDecoder().decode(DismissedPushAlert.self, from: data)
    else {
      return false
    }
    if let node = node, decoded.node != node {
      return false
    }
    if let room = room, decoded.room != room {
      return false
    }
    return true
  }

  @discardableResult
  static func remove(
    id: String,
    node: String? = nil,
    room: String? = nil
  ) -> OSStatus {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return errSecMissingEntitlement
    }
    guard !id.isEmpty else {
      return errSecParam
    }
    let query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccount as String: id,
      kSecAttrAccessGroup as String: group,
    ]
    if node != nil || room != nil {
      var readQuery = query
      readQuery[kSecReturnData as String] = true
      readQuery[kSecMatchLimit as String] = kSecMatchLimitOne
      var result: AnyObject?
      let readStatus = SecItemCopyMatching(readQuery as CFDictionary, &result)
      if readStatus == errSecItemNotFound {
        return errSecSuccess
      }
      guard readStatus == errSecSuccess else {
        return readStatus
      }
      guard let data = result as? Data,
            let decoded = try? JSONDecoder().decode(DismissedPushAlert.self, from: data)
      else {
        return errSecSuccess
      }
      if let node = node, decoded.node != node {
        return errSecSuccess
      }
      if let room = room, decoded.room != room {
        return errSecSuccess
      }
    }
    let status = SecItemDelete(query as CFDictionary)
    return status == errSecItemNotFound ? errSecSuccess : status
  }

  /// Reads all queued dismissals and deletes ONLY the exact accounts read, so
  /// concurrent writes are never lost.
  static func drainAll() -> [DismissedPushAlert] {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return []
    }
    let items = readAllRaw(group: group)
    if items.isEmpty {
      return []
    }
    var records: [DismissedPushAlert] = []
    var accountsToDelete: [String] = []
    let decoder = JSONDecoder()
    for item in items {
      accountsToDelete.append(item.account)
      if let decoded = try? decoder.decode(DismissedPushAlert.self, from: item.data) {
        records.append(decoded)
      }
    }
    for account in accountsToDelete {
      deleteAccount(account, group: group)
    }
    records.sort { lhs, rhs in
      let lDate = DeliveredPushAlert.parseTimestamp(lhs.dismissedAt) ?? .distantPast
      let rDate = DeliveredPushAlert.parseTimestamp(rhs.dismissedAt) ?? .distantPast
      if lDate != rDate {
        return lDate < rDate
      }
      return lhs.id < rhs.id
    }
    return records
  }

  @discardableResult
  static func clear() -> OSStatus {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return errSecMissingEntitlement
    }
    let query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccessGroup as String: group,
    ]
    let status = SecItemDelete(query as CFDictionary)
    return status == errSecItemNotFound ? errSecSuccess : status
  }

  private struct RawQueueItem {
    let account: String
    let data: Data
  }

  private static func readAllRaw(group: String) -> [RawQueueItem] {
    let query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccessGroup as String: group,
      kSecReturnAttributes as String: true,
      kSecReturnData as String: true,
      kSecMatchLimit as String: kSecMatchLimitAll,
    ]
    var result: AnyObject?
    let status = SecItemCopyMatching(query as CFDictionary, &result)
    guard status == errSecSuccess else {
      return []
    }
    let rows: [[String: Any]]
    if let array = result as? [[String: Any]] {
      rows = array
    } else if let single = result as? [String: Any] {
      rows = [single]
    } else {
      return []
    }
    var out: [RawQueueItem] = []
    for row in rows {
      guard let account = row[kSecAttrAccount as String] as? String,
            let data = row[kSecValueData as String] as? Data
      else {
        continue
      }
      out.append(RawQueueItem(account: account, data: data))
    }
    return out
  }

  private static func pruneExcess(group: String, maxItems: Int) {
    let items = readAllRaw(group: group)
    guard items.count > maxItems else { return }
    let decoder = JSONDecoder()
    let sorted = items.sorted { lhs, rhs in
      let lDate = (try? decoder.decode(DismissedPushAlert.self, from: lhs.data))
        .flatMap { DeliveredPushAlert.parseTimestamp($0.dismissedAt) } ?? .distantPast
      let rDate = (try? decoder.decode(DismissedPushAlert.self, from: rhs.data))
        .flatMap { DeliveredPushAlert.parseTimestamp($0.dismissedAt) } ?? .distantPast
      if lDate != rDate {
        return lDate < rDate
      }
      return lhs.account < rhs.account
    }
    let dropCount = items.count - maxItems
    for item in sorted.prefix(dropCount) {
      deleteAccount(item.account, group: group)
    }
  }

  private static func deleteAccount(_ account: String, group: String) {
    let query: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecAttrService as String: service,
      kSecAttrAccount as String: account,
      kSecAttrAccessGroup as String: group,
    ]
    SecItemDelete(query as CFDictionary)
  }
}
