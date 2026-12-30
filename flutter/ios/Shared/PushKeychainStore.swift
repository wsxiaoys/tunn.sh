import Foundation
import Security

private func genericPasswordQuery(service: String, group: String) -> [String: Any] {
  [
    kSecClass as String: kSecClassGenericPassword,
    kSecAttrService as String: service,
    kSecAttrAccessGroup as String: group,
  ]
}

private func genericPasswordItemQuery(
  service: String,
  account: String,
  group: String
) -> [String: Any] {
  var query = genericPasswordQuery(service: service, group: group)
  query[kSecAttrAccount as String] = account
  return query
}

private func upsertGenericPassword(
  query: [String: Any],
  data: Data,
  accessible: CFString
) -> OSStatus {
  let updateAttributes: [String: Any] = [
    kSecValueData as String: data,
    kSecAttrAccessible as String: accessible,
  ]
  let updateStatus = SecItemUpdate(query as CFDictionary, updateAttributes as CFDictionary)
  if updateStatus != errSecItemNotFound {
    return updateStatus
  }
  var addQuery = query
  addQuery[kSecValueData as String] = data
  addQuery[kSecAttrAccessible as String] = accessible
  return SecItemAdd(addQuery as CFDictionary, nil)
}

private func readGenericPassword(query: [String: Any]) -> (status: OSStatus, data: Data?) {
  var readQuery = query
  readQuery[kSecReturnData as String] = true
  readQuery[kSecMatchLimit as String] = kSecMatchLimitOne
  var result: AnyObject?
  let status = SecItemCopyMatching(readQuery as CFDictionary, &result)
  return (status, status == errSecSuccess ? result as? Data : nil)
}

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

  /// Source of the shared access-group string. Delegates to `TunnSharedKeychain`
  /// so `Runner` and all extensions share a single cached resolver.
  static var accessGroupResolver: () -> String? {
    get { TunnSharedKeychain.accessGroupResolver }
    set { TunnSharedKeychain.accessGroupResolver = newValue }
  }

  @discardableResult
  static func writeData(_ data: Data) -> OSStatus {
    // Fail closed rather than write to the process default access group: an item
    // stored there is invisible to the NotificationService extension, so the
    // shipped symptom is "notifications silently never arrive".
    guard let query = baseQuery() else {
      return errSecMissingEntitlement
    }
    return upsertGenericPassword(
      query: query,
      data: data,
      accessible: kSecAttrAccessibleAfterFirstUnlock
    )
  }

  static func readData() -> Data? {
    guard let query = baseQuery() else {
      return nil
    }
    return readGenericPassword(query: query).data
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
    sharedAccessGroup().map {
      genericPasswordItemQuery(service: service, account: account, group: $0)
    }
  }

  /// Resolves the shared access group via `TunnSharedKeychain`.
  static func sharedAccessGroup() -> String? {
    TunnSharedKeychain.sharedAccessGroup()
  }

  /// Test seam: clears the cached access group so a test can re-drive resolution.
  static func resetCacheForTesting() {
    TunnSharedKeychain.resetCacheForTesting()
  }

  /// Test seam: returns the process default keychain access group iOS assigns
  /// this binary, or `nil` when it cannot be probed.
  static func defaultAccessGroupForTesting() -> String? {
    TunnSharedKeychain.defaultAccessGroupForTesting()
  }
}

/// Item stored in a shared-keychain push queue (`PushQueueStore`).
protocol PushQueueItem: Codable {
  var id: String { get }
  var node: String { get }
  var room: String { get }
  var queueTimestamp: String { get }
}

extension DeliveredPushAlert: PushQueueItem {
  var queueTimestamp: String { receivedAt }
}

extension DismissedPushAlert: PushQueueItem {
  var queueTimestamp: String { dismissedAt }
}

private struct PushQueueRawItem {
  let account: String
  let data: Data
}

/// Shared-keychain queue implementation parameterized by item type and keychain
/// service string. Reuses `PushKeychainStore.sharedAccessGroup()` so every
/// queue shares the exact same keychain access group and fail-closed
/// entitlement behavior.
enum PushQueueStore<Item: PushQueueItem> {
  @discardableResult
  static func enqueue(
    _ item: Item,
    service: String,
    maxItems: Int
  ) -> OSStatus {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return errSecMissingEntitlement
    }
    guard !item.id.isEmpty, let data = try? JSONEncoder().encode(item) else {
      return errSecParam
    }
    let status = upsertGenericPassword(
      query: genericPasswordItemQuery(service: service, account: item.id, group: group),
      data: data,
      accessible: kSecAttrAccessibleAfterFirstUnlock
    )
    if status == errSecSuccess && maxItems > 0 {
      pruneExcess(service: service, group: group, maxItems: maxItems)
    }
    return status
  }

  static func contains(
    id: String,
    node: String? = nil,
    room: String? = nil,
    service: String
  ) -> Bool {
    guard !id.isEmpty, let group = PushKeychainStore.sharedAccessGroup() else {
      return false
    }
    var query = genericPasswordItemQuery(service: service, account: id, group: group)
    if node == nil && room == nil {
      query[kSecMatchLimit as String] = kSecMatchLimitOne
      return SecItemCopyMatching(query as CFDictionary, nil) == errSecSuccess
    }
    let (status, data) = readGenericPassword(query: query)
    guard status == errSecSuccess, let data = data else {
      return false
    }
    return matchesScope(data: data, node: node, room: room)
  }

  @discardableResult
  static func remove(
    id: String,
    node: String? = nil,
    room: String? = nil,
    service: String
  ) -> OSStatus {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return errSecMissingEntitlement
    }
    guard !id.isEmpty else {
      return errSecParam
    }
    let query = genericPasswordItemQuery(service: service, account: id, group: group)
    if node != nil || room != nil {
      let (readStatus, data) = readGenericPassword(query: query)
      if readStatus == errSecItemNotFound {
        return errSecSuccess
      }
      guard readStatus == errSecSuccess else {
        return readStatus
      }
      guard let data = data, matchesScope(data: data, node: node, room: room) else {
        return errSecSuccess
      }
    }
    let status = SecItemDelete(query as CFDictionary)
    return status == errSecItemNotFound ? errSecSuccess : status
  }

  /// Reads all queued items and deletes ONLY the exact accounts that were
  /// read, so concurrent writes from the NotificationService extension are
  /// never lost.
  static func drainAll(service: String) -> [Item] {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return []
    }
    let items = readAllRaw(service: service, group: group)
    if items.isEmpty {
      return []
    }
    var decodedItems: [(item: Item, timestamp: Date)] = []
    decodedItems.reserveCapacity(items.count)
    let decoder = JSONDecoder()
    for raw in items {
      deleteAccount(raw.account, service: service, group: group)
      if let decoded = try? decoder.decode(Item.self, from: raw.data) {
        let timestamp = DeliveredPushAlert.parseTimestamp(decoded.queueTimestamp) ?? .distantPast
        decodedItems.append((decoded, timestamp))
      }
    }
    decodedItems.sort {
      $0.timestamp != $1.timestamp ? $0.timestamp < $1.timestamp : $0.item.id < $1.item.id
    }
    return decodedItems.map(\.item)
  }

  @discardableResult
  static func clear(service: String) -> OSStatus {
    guard let group = PushKeychainStore.sharedAccessGroup() else {
      return errSecMissingEntitlement
    }
    let query = genericPasswordQuery(service: service, group: group)
    let status = SecItemDelete(query as CFDictionary)
    return status == errSecItemNotFound ? errSecSuccess : status
  }

  private static func matchesScope(data: Data, node: String?, room: String?) -> Bool {
    guard let decoded = try? JSONDecoder().decode(Item.self, from: data) else {
      return false
    }
    return (node == nil || decoded.node == node) && (room == nil || decoded.room == room)
  }

  private static func readAllRaw(service: String, group: String) -> [PushQueueRawItem] {
    var query = genericPasswordQuery(service: service, group: group)
    query[kSecReturnAttributes as String] = true
    query[kSecReturnData as String] = true
    query[kSecMatchLimit as String] = kSecMatchLimitAll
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
    var out: [PushQueueRawItem] = []
    for row in rows {
      guard let account = row[kSecAttrAccount as String] as? String,
            let data = row[kSecValueData as String] as? Data
      else {
        continue
      }
      out.append(PushQueueRawItem(account: account, data: data))
    }
    return out
  }

  private static func pruneExcess(service: String, group: String, maxItems: Int) {
    let items = readAllRaw(service: service, group: group)
    guard items.count > maxItems else { return }
    let decoder = JSONDecoder()
    let sorted = items.map { raw -> (account: String, timestamp: Date) in
      let timestamp = (try? decoder.decode(Item.self, from: raw.data))
        .flatMap { DeliveredPushAlert.parseTimestamp($0.queueTimestamp) } ?? .distantPast
      return (raw.account, timestamp)
    }.sorted {
      $0.timestamp != $1.timestamp ? $0.timestamp < $1.timestamp : $0.account < $1.account
    }
    for entry in sorted.prefix(items.count - maxItems) {
      deleteAccount(entry.account, service: service, group: group)
    }
  }

  private static func deleteAccount(_ account: String, service: String, group: String) {
    SecItemDelete(
      genericPasswordItemQuery(service: service, account: account, group: group) as CFDictionary
    )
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
    PushQueueStore<DeliveredPushAlert>.enqueue(alert, service: service, maxItems: maxItems)
  }

  /// Reads all queued alerts and deletes ONLY the exact accounts that were
  /// read, so concurrent writes from the NotificationService extension are
  /// never lost.
  static func drainAll() -> [DeliveredPushAlert] {
    PushQueueStore<DeliveredPushAlert>.drainAll(service: service)
  }

  @discardableResult
  static func remove(
    id: String,
    node: String? = nil,
    room: String? = nil
  ) -> OSStatus {
    PushQueueStore<DeliveredPushAlert>.remove(id: id, node: node, room: room, service: service)
  }

  @discardableResult
  static func clear() -> OSStatus {
    PushQueueStore<DeliveredPushAlert>.clear(service: service)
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
    PushQueueStore<DismissedPushAlert>.enqueue(dismiss, service: service, maxItems: maxItems)
  }

  static func contains(
    id: String,
    node: String? = nil,
    room: String? = nil
  ) -> Bool {
    PushQueueStore<DismissedPushAlert>.contains(id: id, node: node, room: room, service: service)
  }

  @discardableResult
  static func remove(
    id: String,
    node: String? = nil,
    room: String? = nil
  ) -> OSStatus {
    PushQueueStore<DismissedPushAlert>.remove(id: id, node: node, room: room, service: service)
  }

  /// Reads all queued dismissals and deletes ONLY the exact accounts read, so
  /// concurrent writes are never lost.
  static func drainAll() -> [DismissedPushAlert] {
    PushQueueStore<DismissedPushAlert>.drainAll(service: service)
  }

  @discardableResult
  static func clear() -> OSStatus {
    PushQueueStore<DismissedPushAlert>.clear(service: service)
  }
}
